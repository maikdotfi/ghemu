// Command ghemu serves an emulated GitHub for end-to-end tests of Sofa.
//
//	ghemu serve --listen 127.0.0.1:3000 --setup ghemu.yaml
//
// See the README for the setup file and the control API.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/maikdotfi/ghemu"
	"gopkg.in/yaml.v3"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		if err := serve(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "ghemu:", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version())
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
}

// version is the module version the go command stamped into the binary: the
// tag for "go install ...@v0.1.0" or a "go build" on a tagged commit, a
// pseudo-version (with +dirty for uncommitted changes) elsewhere in a checkout.
func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: ghemu serve [flags]   serve an emulated GitHub
       ghemu version

Run "ghemu serve -h" for the flags.
`)
}

// setup is the --setup file.
type setup struct {
	Users []string `yaml:"users"`
	Orgs  []string `yaml:"orgs"`
	Repos []struct {
		Name           string            `yaml:"name"`
		DefaultBranch  string            `yaml:"default_branch"`
		Public         bool              `yaml:"public"`
		Source         string            `yaml:"source"`
		Files          map[string]string `yaml:"files"`
		Collaborators  map[string]string `yaml:"collaborators"`
		RequiredChecks []string          `yaml:"required_checks"`
		Secrets        map[string]string `yaml:"secrets"`
	} `yaml:"repos"`
	Apps []struct {
		Slug          string            `yaml:"slug"`
		KeyFile       string            `yaml:"key_file"`
		Permissions   ghemu.Permissions `yaml:"permissions"`
		Install       []string          `yaml:"install"`
		WebhookURL    string            `yaml:"webhook_url"`
		WebhookSecret string            `yaml:"webhook_secret"`
		Events        []string          `yaml:"events"`
	} `yaml:"apps"`
	Tokens []struct {
		Login string `yaml:"login"`
		Value string `yaml:"value"`
	} `yaml:"tokens"`
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:3000", "address to listen on")
	extURL := fs.String("url", "", "external base URL (default http://<listen address>)")
	data := fs.String("data", "", "directory for the bare git repos (default: a temporary one, removed on exit)")
	setupFile := fs.String("setup", "", "YAML file of users, repos, Apps and tokens to create at start")
	perPage := fs.Int("max-per-page", 0, "cap per_page on paged lists, to force paging (0: GitHub's 100)")
	clock := fs.String("clock", "real", "real, or manual: stopped until POST /_ghemu/clock moves it")
	seed := fs.Uint64("seed", 0, "seed for minted tokens, delays and faults (0: random)")
	sofa := fs.String("sofa", "", "the sofa binary: run workflows, starting it for each `sofa ...` step (default: workflows don't run)")
	faults := fs.String("faults", "", "faults to inject, as kind=probability,... (see the README)")
	socket := fs.String("socket", "", "also serve on this Unix socket, for the gh CLI's http_unix_socket (see the README)")
	speed := fs.Float64("speed", 1, "divide ghemu's own waits (queue, job start, cron lateness, Retry-After) by this")
	_ = fs.Parse(args)

	opts := ghemu.Options{DataDir: *data, MaxPerPage: *perPage, Seed: *seed, Speed: *speed}
	if *sofa != "" {
		r, err := ghemu.ExecRunner(*sofa, os.Stderr)
		if err != nil {
			return fmt.Errorf("--sofa: %w", err)
		}
		opts.Runner = r
	}
	if *faults != "" {
		f, err := ghemu.ParseFaults(*faults)
		if err != nil {
			return fmt.Errorf("--faults: %w", err)
		}
		opts.Faults = f
	}
	switch *clock {
	case "real":
	case "manual":
		opts.Clock = ghemu.NewManualClock(time.Now().UTC().Truncate(time.Second))
	default:
		return fmt.Errorf("--clock is real or manual")
	}
	emu, err := ghemu.New(opts)
	if err != nil {
		return err
	}
	defer emu.Close()

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	base := *extURL
	if base == "" {
		base = "http://" + l.Addr().String()
	}
	emu.SetURL(base)

	if *setupFile != "" {
		if err := applySetup(emu, *setupFile); err != nil {
			return fmt.Errorf("setup %s: %w", *setupFile, err)
		}
	}
	fmt.Printf("ghemu %s\n  web and git  %s\n  REST API     %s\n  control API  %s/_ghemu/\n", version(), base, emu.APIURL(), base)

	srv := &http.Server{Handler: emu.Handler(), ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()
	if *socket != "" {
		_ = os.Remove(*socket)
		ul, err := net.Listen("unix", *socket)
		if err != nil {
			return fmt.Errorf("--socket: %w", err)
		}
		defer os.Remove(*socket)
		go func() { errc <- srv.Serve(ul) }()
		fmt.Printf("  gh socket    %s\n", *socket)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-sig:
		_ = srv.Close()
	}
	return nil
}

func applySetup(emu *ghemu.Emulator, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var s setup
	if err := yaml.Unmarshal(b, &s); err != nil {
		return err
	}
	rel := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(filepath.Dir(path), p)
	}
	for _, o := range s.Orgs {
		emu.CreateOrg(o)
	}
	for _, u := range s.Users {
		emu.CreateUser(u)
	}
	for _, r := range s.Repos {
		err := emu.CreateRepo(r.Name, ghemu.RepoOptions{
			DefaultBranch: r.DefaultBranch, Public: r.Public, Source: rel(r.Source), Files: r.Files,
			Collaborators: r.Collaborators, RequiredChecks: r.RequiredChecks, Secrets: r.Secrets,
		})
		if err != nil {
			return err
		}
		fmt.Printf("repo %s: %s\n", r.Name, emu.CloneURL(r.Name))
	}
	for _, a := range s.Apps {
		opts := ghemu.AppOptions{Slug: a.Slug, Permissions: a.Permissions, WebhookURL: a.WebhookURL, WebhookSecret: a.WebhookSecret, Events: a.Events}
		keyPath := rel(a.KeyFile)
		if keyPath != "" {
			if k, err := os.ReadFile(keyPath); err == nil {
				opts.PrivateKeyPEM = k
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		app, err := emu.CreateApp(opts)
		if err != nil {
			return err
		}
		if keyPath != "" && opts.PrivateKeyPEM == nil {
			if err := os.WriteFile(keyPath, app.PrivateKeyPEM, 0o600); err != nil {
				return err
			}
		}
		fmt.Printf("app %s: SOFA_GITHUB_APP_ID=%d", app.Slug, app.ID)
		if keyPath != "" {
			fmt.Printf(" key %s", keyPath)
		}
		fmt.Println()
		// Group "owner" and "owner/repo" entries by account.
		accounts := map[string][]string{}
		all := map[string]bool{}
		var order []string
		for _, target := range a.Install {
			acct, repo, one := strings.Cut(target, "/")
			if _, seen := accounts[acct]; !seen {
				order = append(order, acct)
				accounts[acct] = []string{}
			}
			if one {
				accounts[acct] = append(accounts[acct], repo)
			} else {
				all[acct] = true
			}
		}
		for _, acct := range order {
			repos := accounts[acct]
			if all[acct] {
				repos = nil
			}
			id, err := emu.Install(app.ID, acct, repos...)
			if err != nil {
				return err
			}
			fmt.Printf("  installed on %s: installation %d\n", acct, id)
		}
	}
	for _, t := range s.Tokens {
		tok := emu.PersonalToken(t.Login, t.Value)
		fmt.Printf("token for %s: %s\n", t.Login, tok)
	}
	return nil
}
