package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
)

type fakeSystemd struct {
	calls []string
	show  string
	log   string
	down  bool
	fails string // the systemctl command that does
}

func (f *fakeSystemd) run(_ context.Context, name string, args ...string) (string, string, int, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if f.down {
		return "", "Failed to connect to bus", 1, nil
	}
	if f.fails != "" && slices.Contains(args, f.fails) {
		return "", "interrupted", 1, nil
	}
	if name == "journalctl" && f.log != "" {
		lines := strings.SplitAfter(f.log, "\n")
		for _, a := range args {
			var n int
			if _, err := fmt.Sscanf(a, "--lines=%d", &n); err == nil && len(lines) > n {
				lines = lines[len(lines)-n:]
			}
		}
		return strings.Join(lines, ""), "", 0, nil
	}
	if name == "journalctl" {
		return "first\n\nlast line\n", "", 0, nil
	}
	if len(args) > 1 && args[1] == "show" && len(args) > 3 {
		return f.show, "", 0, nil
	}
	return "", "", 0, nil
}

func (f *fakeSystemd) called(s string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, s) {
			return true
		}
	}
	return false
}

func newTest(t *testing.T) (*Manager, *fakeSystemd, string) {
	t.Helper()
	// Short, for the path of the socket in it: macOS has a long t.TempDir.
	home, err := os.MkdirTemp("/tmp", "h")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if home, err = filepath.EvalSymlinks(home); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, h := range Harnesses {
		if err := os.WriteFile(filepath.Join(bin, h), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The machine that runs the tests may have neither.
	old := systemdDir
	systemdDir = home
	t.Cleanup(func() { systemdDir = old })
	t.Setenv(gitSystem, "") // set by what serves an agent
	stubs := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubs, "podman"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", os.Getenv("PATH")+":"+stubs)
	f := &fakeSystemd{}
	// Nothing may reach the podman of the machine that runs the tests.
	stream := func(context.Context, io.Writer, string, string, ...string) error { return nil }
	// Nor may a vendor's installer: it works in the home of who runs them.
	install := func(_ context.Context, harness string, _ func(string, ...any)) error {
		return fmt.Errorf("a test tried to install %s", harness)
	}
	return New(Config{Home: home, Self: "/usr/local/bin/hauth", Runner: f.run, Stream: stream, Install: install}), f, home
}

func only(t *testing.T, m *Manager) Remote {
	t.Helper()
	list, err := m.List(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v, %v", list, err)
	}
	return list[0]
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	p := filepath.Join(parts...)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// What a page does with an agent that is gone must not happen to one whose
// record cannot be read right now.
func TestListSaysWhatItCannotRead(t *testing.T) {
	m, _, home := newTest(t)
	if list, err := m.List(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("nothing yet: %v, %v", list, err)
	}
	if _, err := m.Add(t.Context(), Spec{Harness: "claude", Dir: mkdir(t, home, "shop")}, io.Discard); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(m.unitDir(), unitName("claude-blog-123456"))
	mkdir(t, broken+".d")
	if list, err := m.List(t.Context()); err != nil || len(list) != 1 {
		t.Fatalf("%v, %v", list, err)
	}
	if err := os.Symlink(broken, broken); err != nil {
		t.Fatal(err)
	}
	if list, err := m.List(t.Context()); err == nil {
		t.Errorf("only %v", list)
	}
}

func TestAddInstallsAMissingCLI(t *testing.T) {
	m, _, home := newTest(t)
	bin := filepath.Join(home, ".local", "bin", "claude")
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	host := Spec{Harness: "claude", Dir: mkdir(t, home, "shop"), Place: PlaceHost}
	if !m.NeedsInstall(host) || m.NeedsInstall(Spec{Harness: "claude", Place: PlaceContainer}) {
		t.Error("only an agent on the host needs the host's CLI")
	}
	m.cfg.Install = func(context.Context, string, func(string, ...any)) error { return errors.New("no network") }
	if _, err := m.Add(context.Background(), host, io.Discard); err == nil || !strings.Contains(err.Error(), "no network") {
		t.Errorf("got %v", err)
	}
	m.cfg.Install = func(_ context.Context, harness string, _ func(string, ...any)) error {
		return os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	}
	if _, err := m.Add(context.Background(), host, io.Discard); err != nil || m.NeedsInstall(host) {
		t.Errorf("got %v", err)
	}
}

func TestAddClaudeWritesUnitTrustsAndStarts(t *testing.T) {
	m, f, home := newTest(t)
	dir := mkdir(t, home, "projects", `50% $HOME "x"`)
	id, err := m.Add(context.Background(), Spec{Harness: "claude", Dir: dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".config/systemd/user", unitName(id)))
	if err != nil {
		t.Fatal(err)
	}
	unit := string(data)
	for _, want := range []string{
		`"remote-control" "--name" "50%% $$HOME \"x\"" "--spawn" "same-dir"`,
		"WorkingDirectory=" + strings.ReplaceAll(dir, "%", "%%") + "\n",
		"Restart=always", "RestartSec=90", "UMask=0022", "OOMPolicy=continue",
		"UnsetEnvironment=CLAUDE_CODE_OAUTH_TOKEN",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit misses %q:\n%s", want, unit)
		}
	}
	if s, ok := parseSpec(unit); !ok || s.Dir != dir || s.Name != filepath.Base(dir) {
		t.Errorf("parseSpec = %+v, %v", s, ok)
	}
	var settings struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	raw, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	if !settings.Projects[dir].HasTrustDialogAccepted {
		t.Errorf("folder not trusted: %s", raw)
	}
	for _, want := range []string{"daemon-reload", "enable " + unitName(id), "restart --no-block " + unitName(id)} {
		if !f.called(want) {
			t.Errorf("no call %q in %v", want, f.calls)
		}
	}
	again, err := m.Add(context.Background(), Spec{Harness: "claude", Dir: "projects/" + filepath.Base(dir), Name: "other"}, io.Discard)
	if err != nil || again != id {
		t.Errorf("adding the same folder again = %q, %v; want %q", again, err, id)
	}
}

func TestWorktreeModeNeedsACommit(t *testing.T) {
	m, _, home := newTest(t)
	dir := mkdir(t, home, "repo")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		for i, e := range cmd.Env {
			if strings.HasPrefix(e, "GIT_DIR=") || strings.HasPrefix(e, "GIT_INDEX_FILE=") {
				cmd.Env[i] = "HAUTH_TEST_UNSET=1"
			}
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	spawn := func() string {
		argv, err := m.command(Spec{Harness: "claude", Dir: dir, Name: "repo"})
		if err != nil {
			t.Fatal(err)
		}
		return argv[len(argv)-1]
	}
	git("init", "-q")
	if got := spawn(); got != "same-dir" {
		t.Errorf("empty repository: spawn = %q", got)
	}
	git("commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "x")
	if got := spawn(); got != "worktree" {
		t.Errorf("repository with a commit: spawn = %q", got)
	}
}

func TestResolveRefusesUnsafeRequests(t *testing.T) {
	m, _, home := newTest(t)
	mkdir(t, home, "ok")
	mkdir(t, home, ".ssh")
	if err := os.Symlink("/etc", filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	mkdir(t, home, "repo", ".git")
	mkdir(t, home, "repo", "pkg")
	newline := mkdir(t, home, "a\nExecStartPre=evil")
	for name, s := range map[string]Spec{
		"unknown harness": {Harness: "gh"},
		"no folder":       {Harness: "claude"},
		"home":            {Harness: "claude", Dir: home},
		"home by dots":    {Harness: "claude", Dir: "ok/.."},
		"outside":         {Harness: "claude", Dir: "/etc"},
		"parent":          {Harness: "claude", Dir: "../"},
		"symlink outside": {Harness: "claude", Dir: "link"},
		"hidden":          {Harness: "claude", Dir: ".ssh"},
		"inside a repo":   {Harness: "claude", Dir: "repo/pkg"},
		"newline folder":  {Harness: "claude", Dir: newline},
		"newline name":    {Harness: "claude", Dir: "ok", Name: "a\n[Service]"},
		"option name":     {Harness: "claude", Dir: "ok", Name: "--dangerously"},
		"backslash name":  {Harness: "claude", Dir: "ok", Name: `a\`},
		"codex folder":    {Harness: "codex", Dir: filepath.Join(home, "ok")},
		"bad url":         {Harness: "opencode", URL: "javascript:alert(1)"},
		"claude url":      {Harness: "claude", Dir: "ok", URL: "https://x.example"},
	} {
		if got, err := m.Resolve(s); err == nil {
			t.Errorf("%s: accepted as %+v", name, got)
		}
	}
	if s, err := m.Resolve(Spec{Harness: "claude", Dir: "~/ok"}); err != nil || s.Dir != filepath.Join(home, "ok") || s.Name != "ok" {
		t.Errorf("~/ok = %+v, %v", s, err)
	}
}

func TestListMapsStates(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	dir := mkdir(t, home, "web")
	cl, err := m.Add(ctx, Spec{Harness: "claude", Dir: dir}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(ctx, Spec{Harness: "codex"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	f.show = "Id=" + unitName(cl) + "\nActiveState=activating\nSubState=auto-restart\nStateChangeTimestamp=@1766000000\n\n" +
		"Id=" + unitName("codex") + "\nActiveState=active\nSubState=running\nStateChangeTimestamp=@1766000000\n"
	list, err := m.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if r := list[0]; r.State != StateRetrying || strings.Join(r.Log, "|") != "first|last line" || r.Since.Unix() != 1766000000 {
		t.Errorf("claude = %+v", r)
	}
	if r := list[1]; r.State != StateRunning || r.Log != nil {
		t.Errorf("codex = %+v", r)
	}

	f.calls = nil
	if err := m.Wake(ctx, func(r Remote) bool { return r.Harness == "claude" }); err != nil {
		t.Fatal(err)
	}
	if !f.called("restart --no-block " + unitName(cl)) {
		t.Errorf("Wake did not restart the retrying remote: %v", f.calls)
	}
	f.calls = nil
	if err := m.Wake(ctx, func(r Remote) bool { return r.Harness == "codex" }); err != nil {
		t.Fatal(err)
	}
	if f.called("restart") {
		t.Errorf("Wake restarted a running remote: %v", f.calls)
	}
	if err := m.DropLogin(ctx, func(r Remote) bool { return r.Harness == "codex" }); err != nil {
		t.Fatal(err)
	}
	if !f.called("restart --no-block "+unitName("codex")) || f.called("restart --no-block "+unitName(cl)) {
		t.Errorf("DropLogin did not restart the running remote alone: %v", f.calls)
	}
}

func TestRefreshFollowsTheBinary(t *testing.T) {
	m, _, home := newTest(t)
	ctx := context.Background()
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: mkdir(t, home, "web"), Place: PlaceContainer}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.unitDir(), unitName(id))
	then := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
	m.cfg.Self = "/opt/hauth"
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	unit, _ := os.ReadFile(path)
	info, _ := os.Stat(path)
	if !strings.Contains(string(unit), `"/opt/hauth" remote ensure`) || !info.ModTime().Equal(then) {
		t.Errorf("changed at %v:\n%s", info.ModTime(), unit)
	}
	s, _ := parseSpec(string(unit))
	for source, want := range map[string]bool{"/opt/hauth": true, "/usr/local/bin/hauth": false} {
		m.cfg.Runner = func(context.Context, string, ...string) (string, string, int, error) {
			return s.sum() + " " + source + "\n", "", 0, nil
		}
		if got := m.hasContainer(ctx, s); got != want {
			t.Errorf("container with %s: %v", source, got)
		}
	}
}

func TestOldImagesGo(t *testing.T) {
	m, _, _ := newTest(t)
	m.cfg.Runner = func(context.Context, string, ...string) (string, string, int, error) {
		return defaultImage() + "\nlocalhost/hauth-sandbox:0123456789ab\nlocalhost/hauth-sandbox:mine\nlocalhost/hauth-sandbox-mine:1\n", "", 0, nil
	}
	var calls []string
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, _ string, args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return nil
	}
	if err := m.removeContainers(t.Context(), "0", "hauth-x-tool-AAAAAAAA"); err != nil || slices.ContainsFunc(calls, isImageRemoval) {
		t.Errorf("the end of a terminal: %q, %v", calls, err)
	}
	s, err := m.Resolve(Spec{Harness: "claude", Dir: "web", Place: PlaceContainer})
	if err != nil {
		t.Fatal(err)
	}
	// The container that goes may have been the last to need one.
	for name, do := range map[string]func() error{
		"replaced": func() error { return m.createContainer(t.Context(), s, io.Discard) },
		"removed":  func() error { return m.removeContainer(t.Context(), s.ID()) },
	} {
		calls = nil
		if err := do(); err != nil {
			t.Fatal(err)
		}
		if n := len(calls); n < 2 || calls[n-1] != "image rm localhost/hauth-sandbox:0123456789ab" || isImageRemoval(calls[n-2]) {
			t.Errorf("%s: %q", name, calls)
		}
	}
}

func isImageRemoval(call string) bool { return strings.HasPrefix(call, "image rm") }

func TestStoppedStaysStopped(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	dir := mkdir(t, home, "web")
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: dir, Place: PlaceContainer}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(ctx, id); err != nil || !f.called("disable --now "+unitName(id)) || !f.called("reset-failed "+unitName(id)) {
		t.Errorf("Stop: %v, %v", err, f.calls)
	}
	f.show = "Id=" + unitName(id) + "\nActiveState=inactive\nSubState=dead\n"
	list, err := m.List(ctx)
	if err != nil || list[0].State != StateStopped || list[0].NeedsLogin {
		t.Errorf("a stopped agent waits for nothing: %+v, %v", list, err)
	}
	f.calls = nil
	if err := m.Wake(ctx, func(Remote) bool { return true }); err != nil || f.called("restart") {
		t.Errorf("a sign-in started it: %v, %v", err, f.calls)
	}
	f.show, f.calls = "disabled\n", nil
	if _, err := m.Add(ctx, Spec{Harness: "claude", Dir: dir, Name: "Site", Place: PlaceContainer}, io.Discard); err != nil || f.called("enable") || f.called("restart") || f.called("--user start") {
		t.Errorf("a new name started it: %v, %v", err, f.calls)
	}
	if s, err := m.known(id); err != nil || s.Name != "Site" {
		t.Errorf("name = %q, %v", s.Name, err)
	}
	f.calls = nil
	if err := m.Restart(ctx, id); err != nil || !f.called("enable "+unitName(id)) || !f.called("restart --no-block "+unitName(id)) {
		t.Errorf("Restart must also bring it back after a reboot: %v, %v", err, f.calls)
	}
	f.show = "Id=" + unitName(id) + "\nActiveState=inactive\nSubState=dead\n"
	if err := m.Start(ctx, id); err != nil || !f.called("enable --now --no-block "+unitName(id)) {
		t.Errorf("Start: %v, %v", err, f.calls)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if list, _ = m.List(ctx); len(list[0].Log) != 1 || !strings.Contains(list[0].Log[0], "folder is gone") {
		t.Errorf("log %q", list[0].Log)
	}
}

// A first setup cut short leaves nothing that looks like a stopped agent.
func TestFirstSetupCutShort(t *testing.T) {
	for _, step := range []string{"daemon-reload", "enable"} {
		m, f, home := newTest(t)
		s := Spec{Harness: "claude", Dir: mkdir(t, home, "web")}
		f.fails, f.show = step, "disabled\n"
		if _, err := m.Add(t.Context(), s, io.Discard); err == nil {
			t.Fatalf("%s: no error", step)
		}
		f.fails, f.calls = "", nil
		id, err := m.Add(t.Context(), s, io.Discard)
		if err != nil || !f.called("enable "+unitName(id)) || !f.called("restart --no-block "+unitName(id)) {
			t.Errorf("%s: the next try did not start it: %v, %v", step, err, f.calls)
		}
	}
}

func TestRemoveOnlyKnownRemotes(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	if _, err := m.Add(ctx, Spec{Harness: "codex"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	for _, id := range []string{"../../x", "sshd", ""} {
		if m.Remove(ctx, id, false) == nil || m.Restart(ctx, id) == nil {
			t.Errorf("%q accepted", id)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("systemctl called for unknown remotes: %v", f.calls)
	}
	if err := m.Remove(ctx, "codex", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config/systemd/user", unitName("codex"))); !os.IsNotExist(err) {
		t.Errorf("unit still there: %v", err)
	}
}

func TestOpencodePasswordIsPrivateAndStable(t *testing.T) {
	m, _, home := newTest(t)
	ctx := context.Background()
	if _, err := m.Add(ctx, Spec{Harness: "opencode"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".config/hauth/opencode.env")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stat = %v, %v", info, err)
	}
	before, _ := os.ReadFile(path)
	if _, err := m.Connect("opencode"); err == nil {
		t.Error("pairing offered without a URL")
	}
	if _, err := m.Add(ctx, Spec{Harness: "opencode", URL: "https://box.example.ts.net:8443"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) || len(after) < 60 {
		t.Error("password changed or too short")
	}
	am, err := m.Connect("opencode")
	if err != nil || am.Env["OPENCODE_PASSWORD"] == "" || strings.Contains(strings.Join(am.Argv, " "), am.Env["OPENCODE_PASSWORD"]) {
		t.Errorf("Method = %v, %v", am.Argv, err)
	}
}

func TestAddNeedsSystemd(t *testing.T) {
	m, f, home := newTest(t)
	f.down = true
	mkdir(t, home, "ok")
	if _, err := m.Add(context.Background(), Spec{Harness: "claude", Dir: "ok"}, io.Discard); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); !os.IsNotExist(err) {
		t.Error("folder trusted although nothing was started")
	}
}

func TestProjects(t *testing.T) {
	m, _, home := newTest(t)
	mkdir(t, home, "a", ".git")
	mkdir(t, home, "a", "vendor", "b", ".git")
	mkdir(t, home, "src", "org", "c", ".git")
	mkdir(t, home, "src", "org", "deep", "d", ".git")
	mkdir(t, home, ".cache", "e", ".git")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(home, "a", ".git"), old, old); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range m.Folders() {
		got = append(got, p.Name)
	}
	if strings.Join(got, " ") != "src/org/c a" {
		t.Errorf("Folders = %q, want the last used first", got)
	}

	if os.Getuid() == 0 {
		return // root writes anywhere
	}
	if err := os.Chmod(filepath.Join(home, "a"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(home, "a"), 0o755) }) // to be removed
	for _, p := range m.Folders() {
		if p.ReadOnly != (p.Name == "a") {
			t.Errorf("%s: read-only = %v", p.Name, p.ReadOnly)
		}
	}
	if fix := ReadOnly(filepath.Join(home, "to be created")); fix != "" {
		t.Errorf("a new project counts as read-only: %s", fix)
	}
	if err := makeDir(filepath.Join(home, "a", "new", "one")); err == nil || !strings.HasSuffix(err.Error(), " '"+filepath.Join(home, "a")+"'") {
		t.Errorf("a project in a folder of somebody else: %v", err)
	}
	odd := filepath.Join(home, "it's mine")
	if err := os.Mkdir(odd, 0o555); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-c", strings.Replace(ReadOnly(odd), "chmod u+w", "echo", 1)).Output(); err != nil || string(out) != odd+"\n" {
		t.Errorf("the command for %s names %q, %v", odd, out, err)
	}
	// Of somebody else: a new project takes the folder alone, not what others
	// have in it.
	theirs := "/usr"
	if runtime.GOOS == "darwin" {
		theirs = "/Library" // nobody can write in the other
	}
	if fix := ReadOnly(theirs); !strings.HasPrefix(fix, "sudo chown -R ") {
		t.Errorf("for a project of root: %q", fix)
	}
	if err := creating(theirs, os.ErrPermission); !strings.Contains(err.Error(), "sudo chown ") || strings.Contains(err.Error(), "-R") {
		t.Errorf("for a new project beside those of root: %v", err)
	}
}

func TestRepositoryFolders(t *testing.T) {
	m, _, home := newTest(t)
	repo := func(address, folder string) {
		t.Helper()
		s, err := m.Resolve(Spec{Harness: "claude", Dir: address})
		if err != nil || s.Dir != filepath.Join(home, "projects", folder) {
			t.Errorf("%s goes to %s (%v), want %s", address, s.Dir, err, folder)
		}
	}
	repo("https://github.com/me/shop", "shop")
	mkdir(t, home, "projects", "shop", ".git")
	config := "[core]\n\turl = https://github.com/other/thing\n[remote \"origin\"]\n\turl = git@github.com:Me/shop.git\n"
	if err := os.WriteFile(filepath.Join(home, "projects", "shop", ".git", "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	repo("https://github.com/me/shop.git", "shop")
	// The same name from someone else must not land in my folder.
	repo("https://github.com/you/shop", "you-shop")
	mkdir(t, home, "projects", "you-shop", ".git")
	repo("https://gitlab.com/web/you/shop", "web-you-shop")
}

func writeUnder(t *testing.T, content string, parts ...string) {
	t.Helper()
	path := filepath.Join(parts...)
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

const (
	ghFile   = "github.com:\n    user: me\n    oauth_token: x\nghe.example.com:\n    user: jo\n"
	glabFile = "git_protocol: https\nhosts:\n    gitlab.com:\n        api_protocol: https\n        token:\n" +
		"    gitlab.example.com:8443:\n        token: x\n        user: jo\nhost: gitlab.com\n"
)

func noSiteEnv(t *testing.T) {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "GITLAB_HOST", "GL_HOST"} {
		t.Setenv(k, "")
	}
}

func TestSites(t *testing.T) {
	noSiteEnv(t)
	m, _, home := newTest(t)
	if got := m.Sites(); len(got) != 0 {
		t.Errorf("signed out: %+v", got)
	}
	writeUnder(t, ghFile, home, ".config", "gh", "hosts.yml")
	writeUnder(t, glabFile, home, ".config", "glab-cli", "config.yml")
	want := []Site{{CLI: "gh", Host: "github.com", Account: "me"}, {CLI: "gh", Host: "ghe.example.com", Account: "jo"}, {CLI: "glab", Host: "gitlab.example.com:8443", Account: "jo"}}
	if got := m.Sites(); !slices.Equal(got, want) {
		t.Errorf("Sites = %+v", got)
	}
	t.Setenv("GITLAB_TOKEN", "x")
	t.Setenv("GITHUB_TOKEN", "x")
	// glab would send this token to the server of its file too.
	if got := m.Sites(); !slices.Equal(got, append(want[:2:2], Site{CLI: "glab", Host: "gitlab.com"})) {
		t.Errorf("with the environment: %+v", got)
	}
	writeUnder(t, strings.Replace(glabFile, "\nhost: gitlab.com", "\nhost: gitlab.example.com:8443", 1), home, ".config", "glab-cli", "config.yml")
	if got := m.Sites(); !slices.Equal(got, append(want[:2:2], Site{CLI: "glab", Host: "gitlab.example.com:8443"})) {
		t.Errorf("with a default server in the file: %+v", got)
	}
	t.Setenv("GITLAB_HOST", "https://gitlab.example.com:8443")
	if got := m.Sites(); !slices.Equal(got, append(want[:2:2], Site{CLI: "glab", Host: "gitlab.example.com:8443"})) {
		t.Errorf("with a server in the environment: %+v", got)
	}
}

func TestOnline(t *testing.T) {
	noSiteEnv(t)
	m, _, home := newTest(t)
	ctx := context.Background()
	if got, err := m.Online(ctx, nil); len(got) != 0 || err != nil {
		t.Errorf("signed out: %+v, %v", got, err)
	}
	m.cfg.Runner = func(_ context.Context, name string, args ...string) (string, string, int, error) {
		who := filepath.Base(name) + " " + args[2]
		if name == "env" {
			who = filepath.Base(args[1]) + " " + strings.TrimPrefix(args[0], "GITLAB_HOST=")
		}
		switch who {
		case "gh github.com":
			return `[{"full_name":"me/new","clone_url":"https://github.com/me/new.git","private":true,"pushed_at":"2026-01-01T00:00:00Z"},
				{"full_name":"me/old","clone_url":"https://github.com/me/old.git","archived":true},
				{"full_name":"me/shop","clone_url":"https://github.com/me/shop.git"}]`, "", 0, nil
		case "glab gitlab.example.com:8443":
			return `[{"path_with_namespace":"web/front/site","http_url_to_repo":"https://gitlab.example.com:8443/web/front/site.git",
				"visibility":"private","last_activity_at":"2026-02-01T00:00:00Z"},
				{"path_with_namespace":"web/plain","http_url_to_repo":"http://gitlab.example.com/web/plain.git"}]`, "", 0, nil
		}
		return "", "\n   ERROR  \n\n  it is down\nmore", 1, nil
	}
	writeUnder(t, "", home, ".local", "bin", "gh")
	writeUnder(t, "", home, ".local", "bin", "glab")
	writeUnder(t, ghFile, home, ".config", "gh", "hosts.yml")
	writeUnder(t, glabFile, home, ".config", "glab-cli", "config.yml")
	writeUnder(t, "[remote \"origin\"]\nurl = https://github.com/me/shop\n", home, "shop", ".git", "config")
	got, err := m.Online(ctx, m.Folders())
	if err == nil || err.Error() != "ghe.example.com: it is down" {
		t.Errorf("err = %v", err)
	}
	if len(got) != 2 || got[0].Name != "web/front/site" || got[0].Host != "gitlab.example.com:8443" || !got[0].Private ||
		got[1].Name != "me/new" || got[1].Host != "github.com" || !got[1].Private {
		t.Errorf("Online = %+v", got)
	}
}

// The clone of a private repository uses the login of its own site only.
func TestCloneUsesTheSiteLogin(t *testing.T) {
	noSiteEnv(t)
	m, _, home := newTest(t)
	writeUnder(t, "", home, ".local", "bin", "gh")
	writeUnder(t, "", home, ".local", "bin", "glab")
	writeUnder(t, ghFile, home, ".config", "gh", "hosts.yml")
	writeUnder(t, glabFile, home, ".config", "glab-cli", "config.yml")
	writeUnder(t, "#!/bin/sh\necho \"$@\"\n", home, "bin", "git")
	t.Setenv("PATH", filepath.Join(home, "bin")+":/usr/bin:/bin")
	for repo, helper := range map[string]string{
		"https://github.com/a/b":              "https://github.com.helper=!'" + home + "/.local/bin/gh' auth git-credential",
		"https://ghe.example.com/a/b":         "https://ghe.example.com.helper=!'" + home + "/.local/bin/gh' auth git-credential",
		"https://gitlab.example.com:8443/a/b": "https://gitlab.example.com:8443.helper=!'" + home + "/.local/bin/glab' auth git-credential",
		"https://gitlab.com/a/b":              "",
	} {
		var out strings.Builder
		if err := m.gitClone(context.Background(), Spec{Repo: repo}, "dir", &out); err != nil {
			t.Fatal(err)
		}
		if helper == "" && strings.Contains(out.String(), "credential") || !strings.Contains(out.String(), helper) || strings.Count(out.String(), "auth git-credential") > 1 {
			t.Errorf("%s: %s", repo, out.String())
		}
	}
}

// The page offers a sign-in only where one can help.
func TestFailedCloneSaysWhatToDo(t *testing.T) {
	noSiteEnv(t)
	m, _, home := newTest(t)
	writeUnder(t, "", home, ".local", "bin", "gh")
	writeUnder(t, ghFile, home, ".config", "gh", "hosts.yml")
	const signIn = "or sign in to gitlab.com if it is private"
	for _, c := range []struct{ repo, git, want string }{
		{"https://gitlab.com/a/b", "fatal: could not read Username for 'https://gitlab.com': terminal prompts disabled", signIn},
		{"https://gitlab.com/a/b", "fatal: repository 'https://gitlab.com/a/b/' not found", signIn},
		{"https://github.com/a/b", "fatal: repository 'https://github.com/a/b/' not found", "what your account on github.com can open"},
		{"https://github.com/a/b", "remote: Invalid username or token.\nfatal: Authentication failed for 'https://github.com/a/b/'", ": sign in to github.com again"},
		{"https://gitlab.com/a/b", "fatal: unable to access 'https://gitlab.com/a/b/': Could not resolve host: gitlab.com", ": unable to access 'https://gitlab.com/a/b/': Could not resolve host: gitlab.com"},
		{"https://gitlab.com/a/b", "", ": exit status 128"},
	} {
		fakeGit(t, home, "cat <<'E' >&2\n"+c.git+"\nE\nexit 128")
		err := m.gitClone(context.Background(), Spec{Repo: c.repo}, "dir", io.Discard)
		if err == nil || !strings.HasSuffix(err.Error(), c.want) {
			t.Errorf("git said %q, hauth %v", c.git, err)
		}
	}
}

func TestHoldCodex(t *testing.T) {
	run := func(ctx context.Context, start int, checks []int) ([]string, error) {
		var calls []string
		err := HoldCodex(ctx, func(_ context.Context, args ...string) (int, error) {
			c := strings.Join(args, " ")
			calls = append(calls, c)
			switch c {
			case "remote-control start":
				return start, nil
			case "app-server daemon version":
				if len(checks) == 0 {
					return 1, nil
				}
				code := checks[0]
				checks = checks[1:]
				return code, nil
			}
			return 0, nil
		}, time.Millisecond)
		return calls, err
	}
	ctx := context.Background()
	if calls, err := run(ctx, 1, nil); err == nil || calls[len(calls)-1] != "remote-control stop" {
		t.Errorf("failed start: %v, %v", err, calls)
	}
	// Two misses during a self-update, back, then gone for good.
	if calls, err := run(ctx, 0, []int{1, 1, 0}); err == nil || len(calls) != 1+3+3+1 {
		t.Errorf("dead daemon: %v, %v", err, calls)
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if calls, err := run(ended, 0, nil); err != nil || calls[len(calls)-1] != "remote-control stop" {
		t.Errorf("stopped by systemd: %v, %v", err, calls)
	}
}

func TestContainerRemote(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	t.Setenv("PATH", filepath.Join(home, ".local", "bin"))
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "podman"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var podman []string
	built := false
	m.cfg.Stream = func(_ context.Context, _ io.Writer, stdin, name string, args ...string) error {
		podman = append(podman, name+" "+strings.Join(args, " "))
		switch {
		case args[0] == "image" && !built:
			return errors.New("no such image")
		case args[0] == "build":
			built = strings.Contains(stdin, "FROM ")
		}
		return nil
	}
	dir := mkdir(t, home, "web")
	s := Spec{Harness: "claude", Dir: dir, Place: PlaceContainer, Access: AccessFull}
	id, err := m.Add(ctx, s, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !built {
		t.Error("image not built")
	}
	create := podman[len(podman)-1]
	for _, want := range []string{
		"create --replace --label io.hauth.spec=", "--name hauth-" + id, "--userns=keep-id",
		"--volume " + dir + ":" + dir, filepath.Join(home, ".local/share/hauth/sandbox") + ":" + home,
		"/usr/local/bin/hauth:/usr/local/bin/hauth:ro", "--access full",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("create misses %q: %s", want, create)
		}
	}
	if strings.Count(create, "--volume") != 3 {
		t.Errorf("the container must see the sandbox home, the project and hauth only: %s", create)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); !os.IsNotExist(err) {
		t.Error("a container remote changed the host's Claude settings")
	}
	unit, _ := os.ReadFile(filepath.Join(home, ".config/systemd/user", unitName(id)))
	if !strings.Contains(string(unit), `"start" "--attach" "hauth-`+id) || !strings.Contains(string(unit), "ExecStop=") {
		t.Errorf("unit:\n%s", unit)
	}
	am, err := m.Shell(ctx, id)
	if err != nil || !strings.HasPrefix(strings.Join(am.Argv, " "), "podman run --rm") {
		t.Errorf("Shell = %v, %v", am.Argv, err)
	}

	// The same folder moved back to the host drops the container.
	podman, f.calls = nil, nil
	s.Place = PlaceHost
	if again, err := m.Add(ctx, s, io.Discard); err != nil || again != id {
		t.Fatalf("back to host: %q, %v", again, err)
	}
	if len(podman) != 2 || !strings.HasPrefix(podman[1], "podman rm --force") {
		t.Errorf("podman = %v", podman)
	}
	if _, err := m.Shell(ctx, id); err == nil {
		t.Error("a shell on the host was offered")
	}
	unit, _ = os.ReadFile(filepath.Join(home, ".config/systemd/user", unitName(id)))
	if !strings.Contains(string(unit), `"--permission-mode" "bypassPermissions"`) {
		t.Errorf("full access lost:\n%s", unit)
	}
}

func TestResolvePlaceAndAccess(t *testing.T) {
	m, _, home := newTest(t)
	mkdir(t, home, "ok")
	mkdir(t, home, "a:b")
	if s, err := m.Resolve(Spec{Harness: "claude", Dir: "ok"}); err != nil || s.Place != PlaceHost || s.Access != AccessAsk {
		t.Errorf("defaults = %+v, %v", s, err)
	}
	for name, s := range map[string]Spec{
		"codex container": {Harness: "codex", Place: PlaceContainer},
		"codex full":      {Harness: "codex", Access: AccessFull},
		"unknown place":   {Harness: "claude", Dir: "ok", Place: "moon"},
		"unknown access":  {Harness: "claude", Dir: "ok", Access: "root"},
		"colon in folder": {Harness: "claude", Dir: "a:b", Place: PlaceContainer},
		"image on host":   {Harness: "claude", Dir: "ok", Image: "debian"},
		"option as image": {Harness: "claude", Dir: "ok", Place: PlaceContainer, Image: "--privileged"},
	} {
		if got, err := m.Resolve(s); err == nil {
			t.Errorf("%s accepted: %+v", name, got)
		}
	}
}

func TestCloneOnHost(t *testing.T) {
	m, _, home := newTest(t)
	for name, repo := range map[string]string{
		"plain http":  "http://example.com/a/b",
		"file":        "file:///etc",
		"helper":      "ext::sh -c evil://x",
		"credentials": "https://me:secret@example.com/a/b",
		"and a typo":  "https://me:secret@example.com/%zz",
		"no name":     "https://example.com/",
	} {
		if got, err := m.Resolve(Spec{Harness: "claude", Dir: repo}); err == nil {
			t.Errorf("%s accepted: %+v", name, got)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// What people copy from a browser, or from "Clone".
	for repo, want := range map[string]string{
		"https://github.com/a/b?tab=readme-ov-file#top":  "https://github.com/a/b",
		"https://github.com/a/b/tree/main/docs":          "https://github.com/a/b",
		"https://git.example.com/a/b/c/-/issues?x=token": "https://git.example.com/a/b/c",
		"https://git.example.com/a/b/c/":                 "https://git.example.com/a/b/c/",
		"git@github.com:a/b.git":                         "https://github.com/a/b.git",
		"ssh://git@git.example.com:2222/a/b.git":         "https://git.example.com/a/b.git",
	} {
		if s, err := m.Resolve(Spec{Harness: "claude", Dir: repo}); err != nil || s.Repo != want {
			t.Errorf("%s is %q, %v", repo, s.Repo, err)
		}
	}
	s, err := m.Resolve(Spec{Harness: "claude", Dir: "https://example.com/me/shop.git"})
	if err != nil || s.Dir != filepath.Join(home, "projects", "shop") || s.Name != "shop" || s.Repo == "" {
		t.Fatalf("Resolve = %+v, %v", s, err)
	}
	if !s.needsClone() {
		t.Error("a missing folder needs no clone")
	}
	mkdir(t, s.Dir, ".git")
	if s.needsClone() {
		t.Error("an existing repository would be cloned over")
	}
}

// fakeGit puts a git in the PATH that runs script with the folder it is asked
// to clone into as $dir.
func fakeGit(t *testing.T, home, script string) {
	t.Helper()
	bin := filepath.Join(home, ".local", "bin")
	script = "#!/bin/sh\nfor dir; do :; done\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
}

func TestCloneStaysAwayFromTheSandbox(t *testing.T) {
	m, _, home := newTest(t)
	ctx := context.Background()
	target := filepath.Join(home, "projects", "shop")
	add := func() error {
		_, err := m.Add(ctx, Spec{Harness: "claude", Dir: "https://example.com/me/shop"}, io.Discard)
		return err
	}
	// An interrupted download is not a project, and the next try repairs it.
	fakeGit(t, home, `mkdir "$dir/.git"; exit 1`)
	if err := add(); err == nil {
		t.Fatal("a failed clone was accepted")
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("a failed clone left a project folder")
	}
	// The agent can write to the project folder during the clone.
	mkdir(t, target)
	fakeGit(t, home, `case "$dir" in `+target+`*) exit 3;; esac; mkdir "$dir/.git"; echo hi > "$dir/README"`)
	if err := add(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "README")); err != nil {
		t.Error(err)
	}
	if left, _ := filepath.Glob(filepath.Join(home, "projects", ".*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	// Something appeared in the folder meanwhile: keep it, refuse.
	if err := os.RemoveAll(filepath.Join(target, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(ctx, Spec{Harness: "claude", Dir: target, Repo: "https://example.com/me/shop"}, io.Discard); err == nil {
		t.Error("a folder with files was cloned over")
	}
}

func TestNestedProjects(t *testing.T) {
	m, _, home := newTest(t)
	ctx := context.Background()
	mkdir(t, home, "work", "app", ".git")
	mkdir(t, home, "work-notes")
	mkdir(t, home, "other")
	if _, err := m.Add(ctx, Spec{Harness: "claude", Dir: "work/app"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(ctx, Spec{Harness: "codex"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dir, place string
		ok         bool
	}{
		{"work", PlaceContainer, false},
		{"work", PlaceHost, true},
		{"work-notes", PlaceContainer, true},
		{"other", PlaceContainer, true},
		{"work/app", PlaceContainer, true},
	} {
		if _, err := m.Resolve(Spec{Harness: "claude", Dir: tc.dir, Place: tc.place}); (err == nil) != tc.ok {
			t.Errorf("%s in %s: %v", tc.dir, tc.place, err)
		}
	}
}

// What can fail comes before the running agent is touched.
func TestFailedUpdateKeepsTheAgent(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	mkdir(t, home, "web")
	var podman []string
	pull := error(nil)
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, _ string, args ...string) error {
		podman = append(podman, strings.Join(args, " "))
		switch args[0] {
		case "image":
			return errors.New("no such image")
		case "pull":
			return pull
		}
		return nil
	}
	fakeGit(t, home, "")
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "podman"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := Spec{Harness: "claude", Dir: "web", Place: PlaceContainer, Image: "registry.example/one"}
	id, err := m.Add(ctx, s, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	podman, f.calls, pull = nil, nil, errors.New("not found")
	s.Image = "registry.example/typo"
	if _, err := m.Add(ctx, s, io.Discard); err == nil {
		t.Fatal("a missing image was accepted")
	}
	if f.called("stop") || strings.Contains(strings.Join(podman, "\n"), "rm ") {
		t.Errorf("the running agent was touched: %v %v", f.calls, podman)
	}

	// Removing keeps the record until the container is gone.
	m.cfg.Stream = func(context.Context, io.Writer, string, string, ...string) error { return errors.New("busy") }
	if err := m.Remove(ctx, id, false); err == nil {
		t.Fatal("the container is still there")
	}
	if _, err := m.known(id); err != nil {
		t.Errorf("forgotten: %v", err)
	}
	if err := m.Remove(ctx, id, true); err == nil || !strings.Contains(err.Error(), containerName(id)) {
		t.Errorf("what is left behind is not named: %v", err)
	}
	if _, err := m.known(id); err == nil {
		t.Error("still there after --force")
	}
	if _, err := m.Logs(t.Context(), id, 10); err == nil {
		t.Error("the log of an agent that is gone is not an error")
	}
}

func TestEnsureContainer(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	mkdir(t, home, "web")
	t.Setenv("PATH", filepath.Join(home, ".local", "bin"))
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "podman"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	label, created := "", 0
	m.cfg.Runner = func(ctx context.Context, name string, args ...string) (string, string, int, error) {
		if name == "podman" && label == "" {
			return "", "no such container", 125, nil
		}
		if name == "podman" {
			return label + " " + m.cfg.Self + "\n", "", 0, nil
		}
		return f.run(ctx, name, args...)
	}
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, _ string, args ...string) error {
		if args[0] == "create" {
			created++
			label = strings.TrimPrefix(args[slices.Index(args, "--label")+1], specLabel+"=")
		}
		return nil
	}
	s := Spec{Harness: "claude", Dir: "web", Place: PlaceContainer, Access: AccessFull}
	id, err := m.Add(ctx, s, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(home, ".config/systemd/user", unitName(id))
	unit, _ := os.ReadFile(unitPath)
	if !strings.Contains(string(unit), `ExecStartPre="/usr/local/bin/hauth" remote ensure `+id+"\n") {
		t.Errorf("unit:\n%s", unit)
	}
	ensure := func(want int, why string) {
		t.Helper()
		if err := m.EnsureContainer(ctx, id, io.Discard); err != nil {
			t.Fatal(err)
		}
		if created != want {
			t.Errorf("%s: created %d times, want %d", why, created, want)
		}
	}
	ensure(1, "nothing changed")
	label = ""
	ensure(2, "container gone")
	// A change cut short before its record was written does not count.
	s.Access = AccessAsk
	if _, err := m.Add(ctx, s, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, unit, 0o644); err != nil {
		t.Fatal(err)
	}
	ensure(4, "container of another version")
}

// An update that fails late starts the previous agent again.
func TestFailedMoveRestartsTheAgent(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	mkdir(t, home, "web")
	t.Setenv("PATH", filepath.Join(home, ".local", "bin"))
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "podman"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fail := false
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, _ string, args ...string) error {
		if fail && args[0] == "create" {
			return errors.New("disk full")
		}
		return nil
	}
	s := Spec{Harness: "claude", Dir: "web", Place: PlaceContainer}
	if _, err := m.Add(ctx, s, io.Discard); err != nil {
		t.Fatal(err)
	}
	fail, f.calls = true, nil
	if _, err := m.Add(ctx, s, io.Discard); err == nil || !f.called("start --no-block") {
		t.Errorf("%v, %v", err, f.calls)
	}
	// Not even stopped when the new place cannot work.
	f.calls = nil
	if err := os.Remove(filepath.Join(home, ".local", "bin", "claude")); err != nil {
		t.Fatal(err)
	}
	s.Place = PlaceHost
	if _, err := m.Add(ctx, s, io.Discard); err == nil || f.called(" stop ") {
		t.Errorf("%v, %v", err, f.calls)
	}
}

func TestLock(t *testing.T) {
	m, _, home := newTest(t)
	other := New(m.cfg)
	unlock, err := m.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []*Manager{m, other} {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		if _, err := x.lock(ctx); err == nil {
			t.Error("locked twice")
		}
		cancel()
	}
	unlock()
	if again, err := other.lock(context.Background()); err != nil {
		t.Error(err, home)
	} else {
		again()
	}
}

func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"plain é":                            "plain é",
		"\x1b[1;31mred\x1b[0m":               "red",
		"a\x1b]52;c;c2VjcmV0\x07b":           "ab",
		"a\x1b]0;title\x1b\\b\r\x08\u009b2J": "ab2J",
		"\x1b]52;c;never ends":               "",
	} {
		if got := printable(in); got != want {
			t.Errorf("printable(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMicroVM(t *testing.T) {
	m, _, home := newTest(t)
	dir := filepath.Join(home, "app")
	mkdir(t, dir, ".git")
	s, err := m.Resolve(Spec{Harness: "claude", Dir: dir, Place: PlaceMicroVM, Access: AccessFull})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(m.runArgs(s, "bash"), " ")
	if !strings.HasPrefix(args, "podman --runtime krun run --rm") || !strings.Contains(args, "krun.ram_mib=") ||
		!strings.Contains(args, " setpriv --reuid ") {
		t.Errorf("args = %s", args)
	}
	// Sharing the host's network would open its loopback services.
	if strings.Contains(args, "--network") {
		t.Errorf("a sandbox must keep its own network: %s", args)
	}
	s.Place = PlaceContainer
	if args := strings.Join(m.runArgs(s, "bash"), " "); strings.Contains(args, "krun") {
		t.Errorf("container args = %s", args)
	}
}

func TestEndTool(t *testing.T) {
	m, _, home := newTest(t)
	dir := filepath.Join(home, "app")
	mkdir(t, dir, ".git")
	s, err := m.Resolve(Spec{Harness: "claude", Dir: dir, Place: PlaceContainer})
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil
	}
	am := adapter.Method{Argv: m.runArgs(s, "bash")}
	if err := m.EndTool(context.Background(), am); err != nil {
		t.Fatal(err)
	}
	want := am.Argv[slices.Index(am.Argv, "--name")+1]
	if len(calls) != 2 || !strings.HasSuffix(calls[1], " "+want) || want == containerName(s.ID()) {
		t.Errorf("calls = %q, want the removal of %s", calls, want)
	}
	// Leaving a terminal of the agent's own container must not stop it, even
	// when the project's name looks like a temporary one.
	calls = nil
	for _, id := range []string{s.ID(), "claude-dev-tool-kit-1333c9", "claude-x-tool-abcdefgh"} {
		_ = m.EndTool(context.Background(), adapter.Method{Argv: []string{"podman", "exec", containerName(id), "bash"}})
	}
	if len(calls) != 0 {
		t.Errorf("calls = %q", calls)
	}
}

func TestNewFolder(t *testing.T) {
	m, _, home := newTest(t)
	want := filepath.Join(home, "projects", "idea", "app")
	s, err := m.Resolve(Spec{Harness: "claude", Dir: "~/projects/idea/app"})
	if err != nil || s.Dir != want {
		t.Fatalf("Resolve = %+v, %v", s, err)
	}
	if _, err := os.Stat(want); err == nil {
		t.Error("asking created the folder")
	}
	if err := makeDir(s.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(home, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nowhere", filepath.Join(home, "broken")); err != nil {
		t.Fatal(err)
	}
	mkdir(t, home, "repo", ".git")
	for _, dir := range []string{"~/out/new", "~/broken", "~/broken/new", "/srv/new", "~/.ssh/new", "~/a/.b", "~/repo/new", "~/../x"} {
		if s, err := m.Resolve(Spec{Harness: "claude", Dir: dir}); err == nil {
			t.Errorf("%s accepted as %s", dir, s.Dir)
		}
	}
}

// With its container in place, an agent starts without its image: a new hauth
// may want another one, and the network may be down.
func TestEnsureContainerSkipsTheImage(t *testing.T) {
	m, f, home := newTest(t)
	ctx := context.Background()
	mkdir(t, home, "web")
	t.Setenv("PATH", filepath.Join(home, ".local", "bin"))
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "podman"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.cfg.Stream = func(context.Context, io.Writer, string, string, ...string) error { return nil }
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: "web", Place: PlaceContainer}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s, err := m.known(id)
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.Runner = func(ctx context.Context, name string, args ...string) (string, string, int, error) {
		if name == "podman" {
			return s.sum() + " " + m.cfg.Self, "", 0, nil
		}
		return f.run(ctx, name, args...)
	}
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, _ string, args ...string) error {
		t.Errorf("podman %v", args)
		return errors.New("offline")
	}
	if err := m.EnsureContainer(ctx, id, io.Discard); err != nil {
		t.Error(err)
	}
}

func TestStreamErrorsSayWhy(t *testing.T) {
	m := New(Config{Home: t.TempDir()})
	err := m.stream(context.Background(), io.Discard, "", "sh", "-c", "echo 'namespaces \"typo\" not found' >&2; exit 1")
	if err == nil || !strings.Contains(err.Error(), `namespaces "typo" not found`) {
		t.Error(err)
	}
}

func TestSandboxLogin(t *testing.T) {
	m, _, _ := newTest(t)
	home := m.sandboxHome()
	note := loginNotePath(home)
	for _, dir := range []string{filepath.Join(home, ".claude"), filepath.Dir(note)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if in, _ := m.sandboxLogin(); in {
		t.Error("signed in without credentials")
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	for name, c := range map[string]struct {
		note string
		in   bool
		ends time.Time
	}{
		"unknown":    {"", true, time.Time{}},
		"garbage":    {"{", true, time.Time{}},
		"ends soon":  {`{"ends_at":"` + soon.Format(time.RFC3339) + `"}`, true, soon},
		"ended":      {`{"ends_at":"2020-01-01T00:00:00Z"}`, false, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		"signed out": {`{"signed_out":true}`, false, time.Time{}},
	} {
		_ = os.Remove(note)
		if c.note != "" {
			if err := os.WriteFile(note, []byte(c.note), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if in, ends := m.sandboxLogin(); in != c.in || !ends.Equal(c.ends) {
			t.Errorf("%s: %v %v", name, in, ends)
		}
	}
	// A sandbox can put anything there: neither followed nor waited for.
	_ = os.Remove(note)
	if err := os.Symlink("/dev/zero", note); err != nil {
		t.Fatal(err)
	}
	if in, _ := m.sandboxLogin(); !in {
		t.Error("link")
	}
	_ = os.Remove(note)
	if err := syscall.Mkfifo(note, 0o600); err != nil {
		t.Fatal(err)
	}
	if in, _ := m.sandboxLogin(); !in {
		t.Error("fifo")
	}
}

func TestSharedSites(t *testing.T) {
	m, _, _ := newTest(t)
	for content, want := range map[string]int{"": 0, "{}\n": 0, ghFile: 2, "../../x:\n    user: me\n": 0} {
		writeUnder(t, content, m.sandboxHome(), ".config", "gh", "hosts.yml")
		if got := m.SharedLogins().Sites; len(got) != want {
			t.Errorf("%q: %+v", content, got)
		}
	}
	// What a sandbox left there is not read by this host's own listing.
	noSiteEnv(t)
	if got := m.Sites(); len(got) != 0 {
		t.Errorf("host: %+v", got)
	}
}

func TestSandboxTrustsAddedAuthorities(t *testing.T) {
	m, _, home := newTest(t)
	added, all := addedCAs, allCAs
	t.Cleanup(func() { addedCAs, allCAs = added, all })
	addedCAs, allCAs = []string{filepath.Join(home, "added", "*.crt")}, []string{filepath.Join(home, "none"), filepath.Join(home, "all.crt")}
	writeUnder(t, "", home, "all.crt")
	s := Spec{Harness: "claude", Dir: home, Place: PlaceContainer}
	mount := home + "/all.crt:" + sandboxCAs + ":ro"
	if slices.Contains(m.containerArgs(s), mount) {
		t.Error("mounted without an added authority")
	}
	writeUnder(t, "", home, "added", "company.crt")
	if !slices.Contains(m.containerArgs(s), mount) {
		t.Errorf("not mounted: %q", m.containerArgs(s))
	}
}

// Several agents started at once build the image once.
func TestImageIsBuiltOnce(t *testing.T) {
	m, _, _ := newTest(t)
	var mu sync.Mutex
	built, builds := false, 0
	m.cfg.Stream = func(_ context.Context, _ io.Writer, _, _ string, args ...string) error {
		mu.Lock()
		if args[0] == "image" {
			defer mu.Unlock()
			if built {
				return nil
			}
			return errors.New("no such image")
		}
		builds++
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		built = true
		mu.Unlock()
		return nil
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := m.ensureImage(context.Background(), Spec{Place: PlaceContainer}, io.Discard); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if builds != 1 {
		t.Errorf("%d builds", builds)
	}
}

func TestWhy(t *testing.T) {
	const end = "error: /home/agent/.local/bin/claude exited with 1"
	for want, log := range map[string][]string{
		"": nil,
		"This folder is already served by another machine": {"Error: This folder is already served by another machine", end},
		"/home/agent/.local/bin/claude exited with 1":      {"Error: of the run before", end, "https://claude.ai/code?environment=env_a", end},
		"claude ended by killed":                           {"Ready", "error: claude ended by killed"},
		"Its folder is gone: /srv/shop":                    {"Its folder is gone: /srv/shop"},
		"claude ended by terminated":                       {"No sessions yet", "error: claude ended by terminated"},
		"claude exited with 1":                             {"[12:01] Connection error, reconnecting", "[12:01] Reconnected", "error: claude exited with 1"},
		"You are not signed in":                            {"Ready", "You are not signed in", "error: claude exited with 1"},
		"fatal: no space left":                             {"fatal: no space left", "Bye", "error: claude exited with 1"},
	} {
		if got := why(log); got != want {
			t.Errorf("why(%q) = %q, want %q", log, got, want)
		}
	}
}

// Its service is active only once its container is there, which may take the
// time to build an image.
func TestStartingWhileItsContainerIsMade(t *testing.T) {
	m, f, home := newTest(t)
	mkdir(t, home, "web")
	id, err := m.Add(t.Context(), Spec{Harness: "claude", Dir: "web"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-5 * time.Minute).Unix()
	for state, starting := range map[string]bool{"activating\nSubState=start-pre": true, "active\nSubState=running": false} {
		f.show = fmt.Sprintf("Id=%s\nActiveState=%s\nStateChangeTimestamp=@%d\n", unitName(id), state, long)
		if r := only(t, m); r.State != StateRunning || r.Starting != starting {
			t.Errorf("%q: %+v", state, r)
		}
	}
}

func TestFind(t *testing.T) {
	m, _, _ := newTest(t)
	if _, err := m.Find("shop"); err == nil || !strings.Contains(err.Error(), "no agents yet") {
		t.Errorf("without agents: %v", err)
	}
	ids := map[string]string{}
	for _, dir := range []string{"shop", "shop-api", "work/blog", "blog"} {
		id, err := m.Add(t.Context(), Spec{Harness: "claude", Dir: dir}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		ids[dir] = id
	}
	for which, want := range map[string]string{
		"shop": ids["shop"], "Shop": ids["shop"], ids["shop"]: ids["shop"], "shop-api": ids["shop-api"], ids["shop-api"][:15]: ids["shop-api"],
	} {
		if got, err := m.Find(which); err != nil || got != want {
			t.Errorf("%q is %q, %v", which, got, err)
		}
	}
	for which, want := range map[string]string{
		"": "which agent? " + ids["blog"][:11], "blog": `"blog" is several agents: `, "claude": "is several agents", "nope": `no agent is called "nope", only: claude-`,
	} {
		if got, err := m.Find(which); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q is %q, %v", which, got, err)
		}
	}
}

func TestLogout(t *testing.T) {
	m, _, home := newTest(t)
	mkdir(t, home, "projects/shop")
	mkdir(t, home, "projects/blog")
	shop := record(t, m, Spec{Harness: "claude", Dir: "~/projects/shop", Place: PlaceContainer})
	blog := record(t, m, Spec{Harness: "claude", Dir: "~/projects/blog"})
	registerCLIs(home)
	for want, to := range map[string]SignIn{
		"hauth remote logout-inside claude --host=":              {},
		"hauth remote logout-inside gh --host=github.com":        {CLI: "gh"},
		"hauth remote logout-inside glab --host=git.example.com": {CLI: "glab", Host: "https://git.example.com/me"},
	} {
		am, err := m.Logout(shop, to)
		if err != nil || am.Argv[0] != "podman" || !strings.HasSuffix(strings.Join(am.Argv, " "), " "+want) {
			t.Errorf("%+v runs %q, %v", to, am.Argv, err)
		}
	}
	for what, err := range map[string]error{
		"the login of the server": second(m.Logout(blog, SignIn{})),
		"a CLI without a site":    second(m.Logout(shop, SignIn{CLI: "codex"})),
		"no agent":                second(m.Logout("claude-x", SignIn{})),
	} {
		if err == nil {
			t.Errorf("signed out through %s", what)
		}
	}
}

func TestLoggedOut(t *testing.T) {
	m, f, home := newTest(t)
	registerCLIs(home)
	ids := map[string]string{
		"host": record(t, m, Spec{Harness: "claude", Dir: "~/" + strings.TrimPrefix(mkdir(t, home, "projects/host"), home+"/")}),
		"shop": record(t, m, Spec{Harness: "claude", Dir: "~/" + strings.TrimPrefix(mkdir(t, home, "projects/shop"), home+"/"), Place: PlaceContainer}),
		"blog": record(t, m, Spec{Harness: "claude", Dir: "~/" + strings.TrimPrefix(mkdir(t, home, "projects/blog"), home+"/"), Place: PlaceContainer}),
		"pod":  record(t, m, Spec{Harness: "claude", Dir: "https://example.com/me/pod", Place: PlaceKubernetes, Context: "home", Image: "example.com/sandbox"}),
	}
	for _, id := range ids {
		f.show += "Id=" + unitName(id) + "\nActiveState=active\nSubState=running\n\n"
	}
	for _, c := range []struct {
		from string
		to   SignIn
		want string
	}{
		{"shop", SignIn{}, "blog shop"},
		{"shop", SignIn{CLI: "claude"}, "blog shop"},
		{"shop", SignIn{CLI: "gh"}, ""},
		{"pod", SignIn{}, "pod"},
	} {
		f.calls = nil
		if err := m.LoggedOut(t.Context(), ids[c.from], c.to); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
		var got []string
		for name, id := range ids {
			if f.called("restart --no-block " + unitName(id)) {
				got = append(got, name)
			}
		}
		slices.Sort(got)
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s signs out of %q: restarted %q", c.from, c.to.CLI, got)
		}
	}
	f.down = true
	if err := m.LoggedOut(t.Context(), ids["shop"], SignIn{}); err == nil || !strings.Contains(err.Error(), "may go on until you restart them") {
		t.Errorf("nobody is told that they go on: %v", err)
	}
	if err := m.NotLoggedOut(ids["pod"], errors.New("exit status 1")); !strings.Contains(err.Error(), "older hauth") {
		t.Errorf("a pod: %v", err)
	}
}

func second[T any](_ T, err error) error { return err }
