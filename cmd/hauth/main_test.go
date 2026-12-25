package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/aslafy-z/hauth/internal/kiosk"
)

func TestFindSession(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", "")
	findSession(root)
	if got := os.Getenv("XDG_RUNTIME_DIR"); got != "" {
		t.Errorf("no session, got %q", got)
	}
	dir := filepath.Join(root, strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	findSession(root)
	if got := os.Getenv("XDG_RUNTIME_DIR"); got != dir {
		t.Errorf("got %q", got)
	}
	t.Setenv("XDG_RUNTIME_DIR", "/kept")
	if findSession(root); os.Getenv("XDG_RUNTIME_DIR") != "/kept" {
		t.Error("the session's own value was replaced")
	}
}

// cloud-init runs commands without HOME.
func TestSetupWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("PATH", os.Getenv("PATH")) // setup changes it
	e, err := setup(&rootFlags{user: "agent", storeKind: "none"}, nil)
	if err != nil || e.home == "" {
		t.Errorf("home %+v, %v", e, err)
	}
}

// The key that counts is the one of the user that hauth runs as.
func TestLinkChecksThePage(t *testing.T) {
	home := t.TempDir()
	file := kiosk.KeyFile(home)
	var page http.HandlerFunc
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { page(w, r) }))
	defer ts.Close()
	for k, v := range map[string]string{"HOME": home, "HAUTH_OWNER": "", "HAUTH_LISTEN": ts.Listener.Addr().String(), "PATH": os.Getenv("PATH")} {
		t.Setenv(k, v)
	}
	link := func(args ...string) (string, error) {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"link"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	for name, code := range map[string]int{"another key": http.StatusUnauthorized, "no key": http.StatusOK} {
		page = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
		if out, err := link("--new"); err == nil || !strings.Contains(err.Error(), "as the user that hauth runs as") {
			t.Errorf("a page with %s: %q, %v", name, out, err)
		}
		if _, err := os.Stat(file); err == nil {
			t.Errorf("a page with %s: a key stays behind", name)
		}
	}
	// The page of this user.
	page = func(w http.ResponseWriter, r *http.Request) {
		if key, err := kiosk.ReadKey(file); err == nil {
			with := httptest.NewRequest("GET", "/", nil)
			kiosk.AddKey(with, key)
			if r.Header.Get("Cookie") != with.Header.Get("Cookie") {
				w.WriteHeader(http.StatusUnauthorized)
			}
		}
	}
	first, err := link("--new")
	if err != nil || !strings.Contains(first, "/#") {
		t.Fatalf("first link: %q, %v", first, err)
	}
	if again, err := link(); again != first || err != nil {
		t.Errorf("the same link again: %q, %v", again, err)
	}
	if other, err := link("--new"); other == first || err != nil {
		t.Errorf("a new link: %q, %v", other, err)
	}
	ts.Close()
	if out, err := link(); err != nil {
		t.Errorf("hauth is not running: %q, %v", out, err)
	}
}

func TestHelp(t *testing.T) {
	run := func(args ...string) string {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	if a, b := run("--version"), run("version"); a != b || a == "" {
		t.Errorf("--version prints %q, version %q", a, b)
	}
	if help := run("--help"); !strings.Contains(help, "Agents:") || !strings.Contains(help, "--store-path") {
		t.Errorf("groups or flags are missing:\n%s", help)
	}
	if help := run("remote", "add", "--help"); strings.Contains(help, "--store-path") || !strings.Contains(help, "hauth --help") {
		t.Errorf("the flags of every command are in the way:\n%s", help)
	}
}

func TestWritable(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, ".local", "share", "hauth")
	if err := writable(home); err != nil {
		t.Error(err)
	}
	if left, err := os.ReadDir(data); err != nil || len(left) != 0 {
		t.Errorf("it left %v, %v", left, err)
	}
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) }) // so that it can be deleted
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := writable(home); err != nil {
		t.Errorf("only the data directory has to be writable: %v", err)
	}
	if err := os.Chmod(data, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := writable(home); err == nil || !strings.Contains(err.Error(), "chmod u+rwx "+data) {
		t.Errorf("a folder closed to its owner: %v", err)
	}
}

func TestStopSignals(t *testing.T) {
	if !slices.Contains(stopSignals(), os.Signal(syscall.SIGHUP)) {
		t.Error("a terminal that closes leaves the agents alone")
	}
	signal.Ignore(syscall.SIGHUP)
	defer signal.Reset(syscall.SIGHUP)
	if slices.Contains(stopSignals(), os.Signal(syscall.SIGHUP)) {
		t.Error("nohup has no effect")
	}
}

func TestListColumns(t *testing.T) {
	for in, want := range map[string]string{"shop": "shop", "déjà-vu": "déjà-vu", "déjà-vu-again": "déjà-vu…"} {
		if got := cut(in, 8); got != want {
			t.Errorf("cut(%q) = %q", in, got)
		}
	}
	for in, want := range map[string]string{"/home/me/projects/shop": "~/projects/shop", "/home/meg/shop": "/home/meg/shop", "/srv/shop": "/srv/shop", "": ""} {
		if got := tilde("/home/me", in); got != want {
			t.Errorf("tilde(%q) = %q", in, got)
		}
	}
}

func TestMistakesSayWhatToDo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", os.Getenv("PATH"))
	for args, want := range map[string]string{
		"remote add":       "hauth remote add claude <folder>",
		"remote add a b c": `"c" is one more`,
		"remote nope":      `hauth remote has no command "nope", only: add, connect`,
		"remote logs":      "no agents yet: hauth remote add claude <folder>",
		"list":             "\tremote",
		"store nope":       "hauth store has no command",
	} {
		cmd := newRootCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(strings.Fields(args))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("hauth %s: %v", args, err)
		}
	}
}
