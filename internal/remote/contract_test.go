//go:build contract

// These tests run the real vendor CLIs, without any account, to notice when a
// release changes a command hauth depends on. They run daily in CI:
//
//	go run ./cmd/hauth install claude codex opencode gh glab --force
//	go test -tags contract -run Contract ./internal/remote
package remote

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/all"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/session"
)

func init() { all.Register(common.Config{}) }

func vendor(t *testing.T, name string, args ...string) (string, int) {
	t.Helper()
	bin := lookVendor(t, name)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s %q did not end", name, args)
	}
	if err != nil && cmd.ProcessState == nil {
		t.Fatalf("%s %q: %v", name, args, err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func lookVendor(t *testing.T, name string) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := New(Config{Home: home}).lookPath(name)
	if err != nil {
		t.Fatalf("%v: run `hauth install %s` first", err, name)
	}
	return bin
}

// checkHelp asks a command for its help and looks for every flag in it.
func checkHelp(t *testing.T, argv []string) {
	t.Helper()
	var path, flags []string
	for _, a := range argv[1:] {
		switch {
		case strings.HasPrefix(a, "-"):
			flags = append(flags, a)
		case len(flags) == 0:
			path = append(path, a)
		}
	}
	help, code := vendor(t, argv[0], append(slices.Clone(path), "--help")...)
	if code != 0 {
		t.Errorf("%s %s --help exited with %d:\n%s", argv[0], strings.Join(path, " "), code, help)
	}
	for _, f := range flags {
		if !strings.Contains(help, f) {
			t.Errorf("%s %s has no %s any more:\n%s", argv[0], strings.Join(path, " "), f, help)
		}
	}
}

func TestContractCommands(t *testing.T) {
	cmds := [][]string{
		append([]string{"claude"}, claudeArgs(Spec{Harness: "claude", Name: "x", Dir: t.TempDir(), Access: AccessFull})...),
		{"codex", "remote-control", "start"},
		{"codex", "remote-control", "stop"},
		{"codex", "remote-control", "pair"},
		{"codex", "app-server", "daemon", "version"},
		{"opencode", "serve", "--service", "--hostname", "--port"},
		{"opencode", "pair", "--url"},
		{"gh", "auth", "git-credential"},
		{"gh", "auth", "setup-git", "--hostname"},
		{"gh", "auth", "login", "--with-token", "--hostname", "--git-protocol"},
		{"gh", "api", "--hostname"},
		{"glab", "auth", "git-credential"},
		{"glab", "auth", "login", "--stdin", "--hostname", "--api-protocol", "--git-protocol", "--setup-git-credential-helper"},
		{"glab", "api"},
	}
	for _, name := range []string{"claude", "codex", "gh", "glab"} {
		am, err := loginMethod(SignIn{CLI: name})
		if err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, am.Argv)
	}
	for _, argv := range cmds {
		t.Run(strings.ReplaceAll(strings.Join(argv, " "), "/", "_"), func(t *testing.T) {
			t.Parallel()
			checkHelp(t, argv)
		})
	}
}

func TestContractClaudeModes(t *testing.T) {
	help, _ := vendor(t, "claude", "remote-control", "--help")
	for _, value := range []string{"bypassPermissions", "worktree", "same-dir"} {
		if !strings.Contains(help, value) {
			t.Errorf("%s is not offered any more:\n%s", value, help)
		}
	}
}

func TestContractClaudeStatus(t *testing.T) {
	out, _ := vendor(t, "claude", "auth", "status", "--json")
	if !strings.Contains(out, `"loggedIn": false`) {
		t.Errorf("status without a login:\n%s", out)
	}
}

// The sign-in link has to be recognized in what the CLI really prints.
func TestContractSignInLinks(t *testing.T) {
	for _, name := range []string{"claude", "codex", "gh", "glab"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			am, _ := loginMethod(SignIn{CLI: name})
			am.Argv = append([]string{lookVendor(t, name)}, am.Argv[1:]...)
			found := make(chan string, 1)
			var mu sync.Mutex
			last := ""
			home := t.TempDir()
			s, err := session.Start(context.Background(), name, am, session.Options{
				Home: home, StateDir: home,
				OnEvent: func(ev adapter.Event) {
					if ev.Kind == adapter.EventURL {
						mu.Lock()
						last = ev.URL
						mu.Unlock()
						select {
						case found <- ev.URL:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Cancel(); <-s.Done() }()
			select {
			case link := <-found:
				if !strings.HasPrefix(link, "https://") {
					t.Errorf("link = %q", link)
				}
				// Another one may follow; the page shows the last.
				time.Sleep(3 * time.Second)
				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(last, "localhost") || strings.Contains(last, "127.0.0.1") {
					t.Errorf("the last link only works on this machine: %q", last)
				}
			case <-s.Done():
				t.Error("the sign-in ended without a link")
			case <-time.After(45 * time.Second):
				t.Error("no link after 45 s")
			}
		})
	}
}
