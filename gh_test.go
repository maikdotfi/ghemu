package ghemu_test

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maikdotfi/ghemu"
	"github.com/maikdotfi/ghemu/ghemutest"
)

// TestGHCLI drives the real gh CLI through an agent's everyday work: issues,
// labels, a PR from push to merge, and Actions runs with their logs. gh
// reaches ghemu over a Unix socket (http_unix_socket), so it talks plain
// HTTP to a portless host; git goes over TCP.
func TestGHCLI(t *testing.T) {
	ghBin, err := exec.LookPath("gh")
	if err != nil {
		t.Skip("gh is not installed")
	}
	dir := t.TempDir()
	sofa := filepath.Join(dir, "sofa")
	if err := os.WriteFile(sofa, []byte("#!/bin/sh\necho \"sofa says: $*\"\n[ \"$1\" = fail ] && exit 3\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner, err := ghemu.ExecRunner(sofa, nil)
	if err != nil {
		t.Fatal(err)
	}
	emu := ghemutest.New(t, ghemu.Options{Runner: runner})
	err = emu.CreateRepo(repoName, ghemu.RepoOptions{
		Collaborators:  map[string]string{"alice": "write", "bob": "write"},
		RequiredChecks: []string{"ci"},
		Files: map[string]string{
			"README.md": "# sopiix\n",
			".github/workflows/build.yml": "name: build\non:\n  workflow_dispatch:\n    inputs:\n      mode:\n        default: ok\n" +
				"jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - name: Run tests\n        run: sofa ${{ inputs.mode }}\n",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	emu.PersonalToken("alice", "ghp_alice")
	emu.PersonalToken("bob", "ghp_bob")

	sock := filepath.Join(dir, "gh.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: emu.Handler()}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	cfg := filepath.Join(dir, "gh")
	host := strings.TrimPrefix(emu.URL(), "http://")
	hostname, _, _ := net.SplitHostPort(host)
	work := filepath.Join(dir, "w")
	env := append(os.Environ(), "GH_CONFIG_DIR="+cfg, "GH_HOST="+hostname, "GH_ENTERPRISE_TOKEN=ghp_alice",
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1", "GH_PAGER=cat", "GH_TOKEN=", "GITHUB_TOKEN=",
		"GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.com", "GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.com")
	run := func(token string, name string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir, cmd.Env = work, env
		if token != "" {
			cmd.Env = append(cmd.Env, "GH_ENTERPRISE_TOKEN="+token)
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	gh := func(args ...string) string {
		t.Helper()
		out, err := run("", ghBin, args...)
		if err != nil {
			t.Fatalf("gh %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := run("", "git", args...); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	want := func(what, out string, subs ...string) {
		t.Helper()
		for _, s := range subs {
			if !strings.Contains(out, s) {
				t.Errorf("%s: want %q in\n%s", what, s, out)
			}
		}
	}

	cmd := exec.Command("git", "clone", "-q", "http://alice:ghp_alice@"+host+"/"+repoName+".git", work)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	if out, err := run("", ghBin, "config", "set", "http_unix_socket", sock); err != nil {
		t.Fatalf("gh config: %v\n%s", err, out)
	}

	// Issues and labels.
	gh("label", "create", "bug", "--color", "ff0000", "--description", "Something broke")
	want("issue create", gh("issue", "create", "--title", "It breaks", "--body", "see @bob", "--label", "bug", "--assignee", "bob"), "/issues/1")
	want("issue list --label", gh("issue", "list", "--label", "bug"), "It breaks")
	want("issue list --search", gh("issue", "list", "--search", "breaks"), "It breaks")
	gh("issue", "comment", "1", "--body", "looking")
	gh("issue", "close", "1", "--reason", "not planned")
	want("issue view", gh("issue", "view", "1", "--json", "state,stateReason,labels,assignees,comments"),
		`"state":"CLOSED"`, `"stateReason":"NOT_PLANNED"`, `"name":"bug"`, `"login":"bob"`, `"body":"looking"`)
	issue, _ := emu.Issue(repoName, 1)
	if issue.State != "closed" || len(issue.Comments) != 1 {
		t.Errorf("issue 1 = %+v, want closed with a comment", issue)
	}

	// A PR: push, open, review, check, merge.
	git("checkout", "-q", "-b", "feat")
	if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "Add hello")
	git("push", "-q", "-u", "origin", "feat")
	want("pr create", gh("pr", "create", "--title", "Add hello", "--body", "Fixes #1", "--reviewer", "bob"), "/pull/2")
	want("pr diff", gh("pr", "diff", "2"), "+++ b/hello.txt", "+hello")
	if out, err := run("ghp_bob", ghBin, "pr", "review", "2", "--approve", "--body", "ship it"); err != nil {
		t.Fatalf("pr review: %v\n%s", err, out)
	}
	want("pr view", gh("pr", "view", "2", "--json", "reviewDecision,mergeStateStatus,files"),
		`"reviewDecision":"APPROVED"`, `"mergeStateStatus":"BLOCKED"`, `"path":"hello.txt"`)
	if out, err := run("", ghBin, "pr", "checks", "2"); err == nil || !strings.Contains(out, "pending") {
		t.Errorf("pr checks with ci queued: err %v, want pending in\n%s", err, out)
	}
	if err := emu.CompleteChecks(repoName, "feat", "success"); err != nil {
		t.Fatal(err)
	}
	gh("pr", "merge", "2", "--squash", "--delete-branch")
	pr, _ := emu.Issue(repoName, 2)
	if pr.PR == nil || !pr.PR.Merged {
		t.Errorf("PR 2 = %+v, want merged", pr)
	}
	if b, _ := emu.Branches(repoName); b["feat"] != "" {
		t.Errorf("branch feat still exists after --delete-branch")
	}

	// Actions: dispatch a failing run, read its log.
	gh("workflow", "run", "build.yml", "-f", "mode=fail")
	var id string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		out := gh("run", "list", "--workflow", "build.yml", "--json", "databaseId,status", "--jq", `.[] | select(.status == "completed") | .databaseId`)
		if id = strings.TrimSpace(out); id != "" {
			break
		}
	}
	if id == "" {
		t.Fatal("the dispatched run did not complete")
	}
	want("run view --log-failed", gh("run", "view", id, "--log-failed"), "sofa says: fail", "Process completed with exit code 3")
}
