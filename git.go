package ghemu

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Git: one bare repo per emulated repo, written to with git's plumbing and
// served over smart HTTP by running git upload-pack and receive-pack
// directly (git http-backend through net/http/cgi refuses chunked request
// bodies, which git uses for large pushes).

// preReceive refuses pushes that create or change files under
// .github/workflows/ when the pusher's token has no workflows permission,
// as GitHub does. ghemu sets GHEMU_DENY_WORKFLOWS for such tokens.
var preReceive = strings.ReplaceAll(`#!/bin/sh
[ "$GHEMU_DENY_WORKFLOWS" = 1 ] || exit 0
status=0
while read old new ref; do
	case "$new" in *[!0]*) ;; *) continue ;; esac
	for c in $(git rev-list "$new" --not --all); do
		f=$(git diff-tree --root --no-commit-id --name-only -r "$c" -- .github/workflows | head -n 1)
		if [ -n "$f" ]; then
			bq='BQ'
			echo "refusing to allow a GitHub App to create or update workflow ${bq}$f${bq} without ${bq}workflows${bq} permission" >&2
			status=1
			break
		fi
	done
done
exit $status
`, "BQ", "`")

func (e *Emulator) checkGit() error {
	out, err := exec.Command(e.git, "version").Output()
	if err != nil {
		return fmt.Errorf("ghemu needs git: %w", err)
	}
	m := regexp.MustCompile(`(\d+)\.(\d+)`).FindStringSubmatch(string(out))
	if m == nil {
		return fmt.Errorf("ghemu: cannot read git version from %q", out)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 2 || major == 2 && minor < 40 {
		return fmt.Errorf("ghemu needs git 2.40 or newer (for merge-tree --merge-base), found %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// gitEnv is the environment for every git command ghemu runs: the user's
// own git config (signing, hooks, aliases) must not leak in.
func gitEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	return append(env, extra...)
}

type gitError struct {
	args   []string
	err    error
	stderr string
}

func (g *gitError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(g.args, " "), g.err, strings.TrimSpace(g.stderr))
}

// runGit runs git in dir and returns its stdout with trailing newlines trimmed.
func (e *Emulator) runGit(dir string, env []string, stdin io.Reader, args ...string) (string, error) {
	out, err := e.runGitRaw(dir, env, stdin, args...)
	return strings.TrimRight(string(out), "\n"), err
}

// runGitRaw runs git in dir and returns its stdout as it is.
func (e *Emulator) runGitRaw(dir string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.Command(e.git, args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(env...)
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), &gitError{args: args, err: err, stderr: errb.String()}
	}
	return out.Bytes(), nil
}

func exitCode(err error) int {
	if g, ok := err.(*gitError); ok {
		if x, ok := g.err.(*exec.ExitError); ok {
			return x.ExitCode()
		}
	}
	return -1
}

// identity is a git author or committer.
type identity struct {
	name, email string
	when        time.Time
}

func (e *Emulator) userIdentity(u *user) identity {
	return identity{name: u.login, email: fmt.Sprintf("%d+%s@users.noreply.%s", u.id, u.login, e.hostname()), when: e.clock.Now()}
}

func (e *Emulator) githubIdentity() identity {
	return identity{name: "GitHub", email: "noreply@" + e.hostname(), when: e.clock.Now()}
}

func identityEnv(author, committer identity) []string {
	date := func(t time.Time) string { return fmt.Sprintf("@%d +0000", t.Unix()) }
	return []string{
		"GIT_AUTHOR_NAME=" + author.name, "GIT_AUTHOR_EMAIL=" + author.email, "GIT_AUTHOR_DATE=" + date(author.when),
		"GIT_COMMITTER_NAME=" + committer.name, "GIT_COMMITTER_EMAIL=" + committer.email, "GIT_COMMITTER_DATE=" + date(committer.when),
	}
}

func (e *Emulator) initBare(dir, defaultBranch string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := e.runGit(dir, nil, nil, "init", "--bare", "--quiet", "--initial-branch="+defaultBranch); err != nil {
		return err
	}
	for _, kv := range [][2]string{
		{"uploadpack.allowFilter", "true"},
		{"uploadpack.allowAnySHA1InWant", "true"},
		{"uploadpack.allowReachableSHA1InWant", "true"},
		{"receive.denyNonFastForwards", "true"},
		{"gc.auto", "0"},
		{"core.logAllRefUpdates", "false"},
	} {
		if _, err := e.runGit(dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "hooks", "pre-receive"), []byte(preReceive), 0o755)
}

// commitFiles makes a commit on top of parent ("" for a root commit) that
// writes files and deletes the paths in del, and returns its sha.
func (e *Emulator) commitFiles(dir, parent string, files map[string]string, del []string, message string, author, committer identity) (string, error) {
	idx, err := os.CreateTemp("", "ghemu-index-")
	if err != nil {
		return "", err
	}
	idx.Close()
	os.Remove(idx.Name()) // git wants to create it itself
	defer os.Remove(idx.Name())
	env := []string{"GIT_INDEX_FILE=" + idx.Name()}
	if parent != "" {
		if _, err := e.runGit(dir, env, nil, "read-tree", parent); err != nil {
			return "", err
		}
	} else if _, err := e.runGit(dir, env, nil, "read-tree", "--empty"); err != nil {
		return "", err
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		sha, err := e.runGit(dir, nil, strings.NewReader(files[p]), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		mode := "100644"
		if strings.HasSuffix(p, ".sh") {
			mode = "100755"
		}
		if _, err := e.runGit(dir, env, nil, "update-index", "--add", "--cacheinfo", mode+","+sha+","+p); err != nil {
			return "", err
		}
	}
	for _, p := range del {
		if _, err := e.runGit(dir, env, nil, "update-index", "--force-remove", p); err != nil {
			return "", err
		}
	}
	tree, err := e.runGit(dir, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	var parents []string
	if parent != "" {
		parents = []string{parent}
	}
	return e.commitTree(dir, tree, parents, message, author, committer)
}

func (e *Emulator) commitTree(dir, tree string, parents []string, message string, author, committer identity) (string, error) {
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return e.runGit(dir, identityEnv(author, committer), strings.NewReader(message), args...)
}

// resolve returns the commit sha that rev names, or "".
func (e *Emulator) resolve(dir, rev string) string {
	out, err := e.runGit(dir, nil, nil, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return out
}

func (e *Emulator) branchSHA(dir, branch string) string {
	return e.resolve(dir, "refs/heads/"+branch)
}

// refs returns every branch and its sha.
func (e *Emulator) refs(dir string) map[string]string {
	out, err := e.runGit(dir, nil, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/")
	m := map[string]string{}
	if err != nil {
		return m
	}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(line, " ")
		if ok {
			m[strings.TrimPrefix(ref, "refs/heads/")] = sha
		}
	}
	return m
}

func (e *Emulator) updateRef(dir, branch, newSHA, oldSHA string) error {
	_, err := e.runGit(dir, nil, nil, "update-ref", "refs/heads/"+branch, newSHA, oldSHA)
	return err
}

func (e *Emulator) mergeBase(dir, a, b string) string {
	out, err := e.runGit(dir, nil, nil, "merge-base", a, b)
	if err != nil {
		return ""
	}
	return out
}

// mergeTrees merges ours and theirs (with base as the merge base when given)
// and returns the tree, or ok=false on a conflict.
func (e *Emulator) mergeTrees(dir, base, ours, theirs string) (tree string, ok bool, err error) {
	args := []string{"merge-tree", "--write-tree", "--no-messages"}
	if base != "" {
		args = append(args, "--merge-base="+base)
	}
	args = append(args, ours, theirs)
	out, err := e.runGit(dir, nil, nil, args...)
	if err != nil {
		if exitCode(err) == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	tree, _, _ = strings.Cut(out, "\n")
	return tree, true, nil
}

// showFile returns the contents of path at rev.
func (e *Emulator) showFile(dir, rev, path string) ([]byte, bool) {
	out, err := e.runGitRaw(dir, nil, nil, "cat-file", "blob", rev+":"+path)
	if err != nil {
		return nil, false
	}
	return out, true
}

type commitInfo struct {
	sha, tree, subject, message string
	parents                     []string
	author, committer           identity
}

func (e *Emulator) commitInfo(dir, sha string) (commitInfo, error) {
	out, err := e.runGit(dir, nil, nil, "show", "-s", "--format=%H%x00%T%x00%P%x00%an%x00%ae%x00%at%x00%cn%x00%ce%x00%ct%x00%s%x00%B", sha)
	if err != nil {
		return commitInfo{}, err
	}
	f := strings.SplitN(out, "\x00", 11)
	if len(f) != 11 {
		return commitInfo{}, fmt.Errorf("git show %s: unexpected output", sha)
	}
	unix := func(s string) time.Time { n, _ := strconv.ParseInt(s, 10, 64); return time.Unix(n, 0).UTC() }
	return commitInfo{
		sha: f[0], tree: f[1], parents: strings.Fields(f[2]),
		author:    identity{f[3], f[4], unix(f[5])},
		committer: identity{f[6], f[7], unix(f[8])},
		subject:   f[9], message: f[10],
	}, nil
}

// fileChange is one entry of a PR's files.
type fileChange struct {
	sha, filename, previous, status string
	additions, deletions            int
	patch                           string
	binary                          bool
}

// diffFiles lists the files changed between from and to, as GitHub's
// pulls/{n}/files does.
func (e *Emulator) diffFiles(dir, from, to string) ([]fileChange, error) {
	out, err := e.runGit(dir, nil, nil, "diff", "--raw", "-z", "-M", "--no-abbrev", from, to)
	if err != nil {
		return nil, err
	}
	num, err := e.runGit(dir, nil, nil, "diff", "--numstat", "-z", "-M", from, to)
	if err != nil {
		return nil, err
	}
	// --numstat -z: "add\tdel\tpath\0" or, for renames, "add\tdel\t\0old\0new\0".
	counts := map[string][2]int{}
	binary := map[string]bool{}
	nf := strings.Split(num, "\x00")
	for i := 0; i < len(nf); i++ {
		parts := strings.SplitN(nf[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		path := parts[2]
		if path == "" && i+2 < len(nf) {
			path = nf[i+2]
			i += 2
		}
		a, errA := strconv.Atoi(parts[0])
		d, _ := strconv.Atoi(parts[1])
		if errA != nil {
			binary[path] = true
		}
		counts[path] = [2]int{a, d}
	}
	var files []fileChange
	rf := strings.Split(out, "\x00")
	for i := 0; i+1 < len(rf); i++ {
		meta := strings.Fields(rf[i])
		if len(meta) < 5 {
			continue
		}
		f := fileChange{sha: meta[3]}
		st := meta[4]
		f.filename = rf[i+1]
		i++
		switch st[0] {
		case 'A':
			f.status = "added"
		case 'D':
			f.status = "removed"
			f.sha = meta[2]
		case 'R':
			f.status = "renamed"
			f.previous = f.filename
			if i+1 < len(rf) {
				f.filename = rf[i+1]
				i++
			}
		case 'C':
			f.status = "copied"
			if i+1 < len(rf) {
				f.filename = rf[i+1]
				i++
			}
		default:
			f.status = "modified"
		}
		c := counts[f.filename]
		f.additions, f.deletions, f.binary = c[0], c[1], binary[f.filename]
		if !f.binary {
			paths := []string{f.filename}
			if f.previous != "" {
				paths = append(paths, f.previous)
			}
			patch, err := e.runGit(dir, nil, nil, append([]string{"diff", "-M", from, to, "--"}, paths...)...)
			if err == nil {
				if j := strings.Index(patch, "\n@@"); j >= 0 {
					f.patch = patch[j+1:]
				}
			}
		}
		files = append(files, f)
	}
	return files, nil
}

// ---- smart HTTP ----

var gitPath = regexp.MustCompile(`^/([^/]+)/([^/]+?)(?:\.git)?/(info/refs|git-upload-pack|git-receive-pack)$`)

func (e *Emulator) serveGit(w http.ResponseWriter, r *http.Request) {
	m := gitPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	owner, name, op := m[1], m[2], m[3]
	service := op
	if op == "info/refs" {
		service = r.URL.Query().Get("service")
		if r.Method != http.MethodGet || (service != "git-upload-pack" && service != "git-receive-pack") {
			http.Error(w, "dumb http is not supported", http.StatusForbidden)
			return
		}
	} else if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	push := service == "git-receive-pack"

	e.mu.Lock()
	tok, aerr := e.tokenFromRequest(r, true)
	if aerr != nil || tok == nil {
		e.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "Invalid username or token. Password authentication is not supported for Git operations.", http.StatusUnauthorized)
		return
	}
	rp := e.repoFor(owner, name)
	if rp == nil || !tok.canSee(rp) {
		e.mu.Unlock()
		http.Error(w, "Repository not found.", http.StatusNotFound)
		return
	}
	tok = tok.on(rp)
	level := "read"
	if push {
		level = "write"
	}
	if !tok.perms.allows("contents", level) {
		e.mu.Unlock()
		http.Error(w, fmt.Sprintf("Permission to %s/%s.git denied to %s.", rp.owner.login, rp.name, tok.user.login), http.StatusForbidden)
		return
	}
	act := actor{user: tok.user, tok: tok}
	denyWorkflows := !tok.perms.allows("workflows", "write")
	dir := rp.gitDir
	e.mu.Unlock()

	env := []string{}
	if p := r.Header.Get("Git-Protocol"); p != "" && !push {
		env = append(env, "GIT_PROTOCOL="+p)
	}
	if denyWorkflows {
		env = append(env, "GHEMU_DENY_WORKFLOWS=1")
	}
	svc := strings.TrimPrefix(service, "git-")
	w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")

	if op == "info/refs" {
		w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
		var buf bytes.Buffer
		if !strings.Contains(r.Header.Get("Git-Protocol"), "version=2") || push {
			pkt := fmt.Sprintf("# service=%s\n", service)
			fmt.Fprintf(&buf, "%04x%s0000", len(pkt)+4, pkt)
		}
		out, err := e.runGitRaw(dir, env, nil, svc, "--stateless-rpc", "--advertise-refs", ".")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		buf.Write(out)
		_, _ = w.Write(buf.Bytes())
		return
	}

	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer gz.Close()
		body = gz
	}
	w.Header().Set("Content-Type", "application/x-"+service+"-result")
	if !push {
		cmd := exec.Command(e.git, svc, "--stateless-rpc", ".")
		cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout = dir, gitEnv(env...), body, w
		_ = cmd.Run()
		return
	}

	rp.gitMu.Lock()
	defer rp.gitMu.Unlock()
	before := e.refs(dir)
	cmd := exec.Command(e.git, svc, "--stateless-rpc", ".")
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout = dir, gitEnv(env...), body, w
	_ = cmd.Run()
	after := e.refs(dir)
	e.mu.Lock()
	e.refsChanged(rp, act, before, after)
	e.mu.Unlock()
}
