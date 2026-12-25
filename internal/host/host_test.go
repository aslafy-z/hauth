package host

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
)

type machine struct {
	calls  []string
	linger bool // current state
	polkit bool // enable-linger allowed without sudo
	active bool
	broken string // what the page logs when it fails to start
}

func (m *machine) run(_ context.Context, name string, args ...string) (string, string, int, error) {
	call := name + " " + strings.Join(args, " ")
	m.calls = append(m.calls, call)
	switch {
	case strings.HasPrefix(call, "loginctl show-user"):
		if m.linger {
			return "Linger=yes\n", "", 0, nil
		}
		return "Linger=no\n", "", 0, nil
	case call == "loginctl enable-linger":
		if !m.polkit {
			return "", "Access denied", 1, nil
		}
		m.linger = true
	case strings.Contains(call, " restart ") && m.broken != "":
		return "", "Job for hauth.service failed.", 1, nil
	case strings.HasPrefix(call, "journalctl"):
		return m.broken, "", 0, nil
	case strings.Contains(call, "is-active") && !m.active:
		return "inactive", "", 3, nil
	}
	return "", "", 0, nil
}

func newHost(t *testing.T, m *machine, uid int) (*Host, string) {
	t.Helper()
	home := t.TempDir()
	mem := filepath.Join(home, "meminfo")
	if err := os.WriteFile(mem, []byte("MemTotal: 1000000 kB\nSwapTotal: 0 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return New(Config{Home: home, Self: "/usr/local/bin/hauth", UID: uid, Runner: m.run, MemInfo: mem, OS: "linux",
		Remotes: remote.New(remote.Config{Home: home, Self: "/usr/local/bin/hauth", Runner: m.run})}), home
}

func TestSetup(t *testing.T) {
	ctx := context.Background()
	t.Setenv("USER", "agent")
	m := &machine{}
	h, home := newHost(t, m, 1000)
	notes, err := h.Setup(ctx, "me@example.com", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "sudo loginctl enable-linger agent") {
		t.Errorf("no linger hint: %v", notes)
	}
	unitPath := filepath.Join(home, ".config/systemd/user/hauth.service")
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HAUTH_STORE=none", `"HAUTH_OWNER=me@example.com"`, `ExecStart="/usr/local/bin/hauth" agent`} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit misses %s:\n%s", want, unit)
		}
	}

	m.polkit = true
	if notes, err = h.Setup(ctx, "", "", ""); err != nil || strings.Contains(strings.Join(notes, "\n"), "enable-linger") {
		t.Errorf("second setup: %v, %v", notes, err)
	}
	if again, _ := os.ReadFile(unitPath); string(again) != string(unit) {
		t.Errorf("running setup again lost the owner:\n%s", again)
	}
}

func TestSetupKeepsTheUpdateCheckOff(t *testing.T) {
	h, home := newHost(t, &machine{}, 1000)
	for _, step := range []struct {
		asked string
		off   bool
	}{{"", false}, {"false", true}, {"", true}, {"true", false}, {"", false}} {
		if _, err := h.Setup(context.Background(), "", "", step.asked); err != nil {
			t.Fatal(err)
		}
		unit, err := os.ReadFile(filepath.Join(home, ".config/systemd/user/hauth.service"))
		if err != nil {
			t.Fatal(err)
		}
		if off := strings.Contains(string(unit), `"HAUTH_CHECK_UPDATES=false"`); off != step.off {
			t.Errorf("after setup with %q: off = %v", step.asked, off)
		}
	}
}

func TestSetupSaysWhyThePageDoesNotStart(t *testing.T) {
	ctx := context.Background()
	m := &machine{broken: "error: an older one\nthe page asks for its access key\nerror: listen tcp 127.0.0.1:43117: bind: address already in use\n"}
	h, _ := newHost(t, m, 1000)
	if notes, err := h.Setup(ctx, "", "", ""); err == nil || !strings.Contains(err.Error(), "bind: address already in use. Another program") {
		t.Errorf("setup: %v, %v", notes, err)
	}
	for _, c := range h.Doctor(ctx) {
		if c.Name == "page" && !strings.Contains(c.Detail, "address already in use") {
			t.Errorf("doctor: %+v", c)
		}
	}
	m.broken = "no reason in the log\n"
	if _, err := h.Setup(ctx, "", "", ""); err == nil || !strings.Contains(err.Error(), "Job for hauth.service failed") {
		t.Errorf("without a reason: %v", err)
	}
}

func TestSetupRefusals(t *testing.T) {
	m := &machine{}
	h, home := newHost(t, m, 0)
	if _, err := h.Setup(context.Background(), "", "", ""); err == nil {
		t.Error("root accepted")
	}
	h, home2 := newHost(t, m, 1000)
	if _, err := h.Setup(context.Background(), "a\"\nExecStart=evil", "", ""); err == nil {
		t.Error("owner with a line break accepted")
	}
	for _, d := range []string{home, home2} {
		if _, err := os.Stat(filepath.Join(d, ".config")); !os.IsNotExist(err) {
			t.Error("a refused setup wrote files")
		}
	}
}

func TestDoctor(t *testing.T) {
	m := &machine{}
	h, _ := newHost(t, m, 1000)
	got := map[string]Check{}
	for _, c := range h.Doctor(context.Background()) {
		got[c.Name] = c
	}
	for name, want := range map[string]Level{"systemd": OK, "boot": Fail, "page": Fail, "memory": Warn} {
		if got[name].Level != want {
			t.Errorf("%s = %+v, want %s", name, got[name], want)
		}
		if want == Fail && got[name].Fix == "" {
			t.Errorf("%s has no fix", name)
		}
	}
	m.linger, m.active = true, true
	for _, c := range h.Doctor(context.Background()) {
		if c.Level == Fail {
			t.Errorf("healthy host: %+v", c)
		}
	}
}

func TestDoctorDisk(t *testing.T) {
	h, _ := newHost(t, &machine{}, 1000)
	for free, want := range map[uint64]Level{0: Fail, 1e9: Warn, 50e9: OK} {
		h.cfg.FreeBytes = func(string) (uint64, error) { return free, nil }
		if c, ok := h.disk(); !ok || c.Level != want {
			t.Errorf("%d free: %+v", free, c)
		}
	}
}

func TestDoctorUserRanges(t *testing.T) {
	t.Setenv("USER", "agent")
	h, _ := newHost(t, &machine{}, 1000)
	h.cfg.Root = t.TempDir()
	if err := os.MkdirAll(filepath.Join(h.cfg.Root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for content, want := range map[string]bool{"": false, "agents:1:2\n": false, "agent:100000:65536\n": true, "1000:100000:65536\n": true} {
		if err := os.WriteFile(filepath.Join(h.cfg.Root, "etc/subuid"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, got := h.mapsUsers(); got != want {
			t.Errorf("%q: %v", content, got)
		}
	}
	if err := os.WriteFile(filepath.Join(h.cfg.Root, "etc/subuid"), []byte("you:100000:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if free, ok := h.mapsUsers(); ok || free != 165536 {
		t.Errorf("next to someone else's: %d, %v", free, ok)
	}
}

func TestDoctorAsRoot(t *testing.T) {
	h, _ := newHost(t, &machine{}, 0)
	if got := h.Doctor(context.Background()); len(got) != 1 || !strings.Contains(got[0].Fix, "sudo -iu") {
		t.Errorf("%+v", got)
	}
}

func TestProvision(t *testing.T) {
	m := &machine{}
	h, home := newHost(t, m, 0)
	h.cfg.Root = home
	bus := filepath.Join(home, "run/user/1001")
	if err := os.MkdirAll(bus, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bus, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	created := false
	h.cfg.Runner = func(_ context.Context, name string, args ...string) (string, string, int, error) {
		m.calls = append(m.calls, name+" "+strings.Join(args, " "))
		switch {
		case name == "useradd":
			created = true
		case name == "id" && !created:
			return "", "no such user", 1, nil
		case name == "id":
			return "1001\n", "", 0, nil
		}
		return "", "", 0, nil
	}
	var ran string
	h.cfg.Stream = func(_ context.Context, _ io.Writer, name string, args ...string) error {
		ran = name + " " + strings.Join(args, " ")
		return nil
	}
	ctx := context.Background()
	if err := h.Provision(ctx, "agent", "me@example.com", "", "", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(m.calls, "\n")
	for _, want := range []string{"useradd --create-home", "loginctl enable-linger agent"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in:\n%s", want, calls)
		}
	}
	if !strings.HasPrefix(ran, "runuser --user agent -- env XDG_RUNTIME_DIR=/run/user/1001 ") ||
		!strings.HasSuffix(ran, "/usr/local/bin/hauth setup --owner me@example.com") {
		t.Errorf("setup ran as: %s", ran)
	}
	for _, bad := range []string{"root", "", "-x", "a b", "a;b"} {
		if err := h.Provision(ctx, bad, "", "", "", false, io.Discard); err == nil {
			t.Errorf("user %q accepted", bad)
		}
	}
	h.cfg.UID = 1000
	if err := h.Provision(ctx, "agent", "", "", "", false, io.Discard); err == nil {
		t.Error("accepted without root")
	}
}

func TestDoctorSeesTheLimitOfAContainer(t *testing.T) {
	h, home := newHost(t, &machine{}, 1000)
	h.cfg.Root = home
	limit := filepath.Join(home, "sys/fs/cgroup/memory.max")
	if err := os.MkdirAll(filepath.Dir(limit), 0o755); err != nil {
		t.Fatal(err)
	}
	for content, want := range map[string]string{"max\n": "976 MB", "536870912\n": "512 MB of memory, 0 MB of swap", "8589934592\n": "976 MB"} {
		if err := os.WriteFile(limit, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if c, ok := h.memory(); !ok || !strings.HasPrefix(c.Detail, want) {
			t.Errorf("limit %q: %+v", content, c)
		}
	}
}

func TestSetupListen(t *testing.T) {
	ctx := context.Background()
	h, home := newHost(t, &machine{linger: true, active: true}, 1000)
	unit := func() string {
		data, err := os.ReadFile(filepath.Join(home, ".config/systemd/user/hauth.service"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, step := range []struct {
		owner, listen string
		want          []string
		without       []string
	}{
		{"", "", []string{`"HAUTH_LISTEN=127.0.0.1:43117"`, "HAUTH_LOCAL_ONLY=true"}, []string{"HAUTH_OWNER"}},
		{"me@example.com", "", []string{"HAUTH_OWNER=me@example.com", "127.0.0.1:43117"}, []string{"HAUTH_LOCAL_ONLY"}},
		{"", "0.0.0.0:43117", []string{`"HAUTH_LISTEN=0.0.0.0:43117"`}, []string{"HAUTH_OWNER", "HAUTH_LOCAL_ONLY"}},
		{"", "", []string{`"HAUTH_LISTEN=0.0.0.0:43117"`}, []string{"HAUTH_OWNER", "HAUTH_LOCAL_ONLY"}}, // running it again
		{"me@example.com", "", []string{"HAUTH_OWNER=me@example.com", "127.0.0.1:43117"}, []string{"0.0.0.0"}},
		{"", "127.0.0.1:8080", []string{"HAUTH_OWNER=me@example.com", "127.0.0.1:8080"}, []string{"HAUTH_LOCAL_ONLY"}},
		{"none", "", []string{"HAUTH_LOCAL_ONLY=true", "127.0.0.1:8080"}, []string{"HAUTH_OWNER"}},
	} {
		notes, err := h.Setup(ctx, step.owner, step.listen, "")
		if err != nil {
			t.Fatalf("setup %+v: %v", step, err)
		}
		got := unit()
		for _, want := range step.want {
			if !strings.Contains(got, want) {
				t.Errorf("setup %q %q: no %s in\n%s", step.owner, step.listen, want, got)
			}
		}
		for _, not := range step.without {
			if strings.Contains(got, not) {
				t.Errorf("setup %q %q: %s in\n%s", step.owner, step.listen, not, got)
			}
		}
		if keyed := strings.Contains(got, "0.0.0.0") || step.owner == "none"; strings.Contains(strings.Join(notes, "\n"), "/#") != keyed {
			t.Errorf("setup %q %q: link given is not %v: %v", step.owner, step.listen, keyed, notes)
		}
	}
	// Back on loopback without an owner, the key stays.
	if err := os.Remove(filepath.Join(home, ".config/systemd/user/hauth.service")); err != nil {
		t.Fatal(err)
	}
	if notes, err := h.Setup(ctx, "", "", ""); err != nil || !strings.Contains(strings.Join(notes, "\n"), "http://localhost:43117/#") {
		t.Errorf("on loopback with a key: %v, %v", notes, err)
	}
	for _, bad := range [][2]string{{"me@example.com", "0.0.0.0:43117"}, {"", "0.0.0.0"}, {"", "0.0.0.0:99999"}, {"", "0.0.0.0:0"}, {"", "0.0.0.0:1\"\nExecStart=evil"}} {
		if _, err := h.Setup(ctx, bad[0], bad[1], ""); err == nil {
			t.Errorf("setup %q accepted", bad)
		}
	}
}

func TestIsPublic(t *testing.T) {
	for host, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "192.168.1.4": false, "100.101.1.2": false,
		"127.0.0.1": false, "fe80::1": false, "fd00::1": false, "localhost": false, "": false} {
		if got := isPublic(host); got != want {
			t.Errorf("isPublic(%q) = %v", host, got)
		}
	}
}

func TestDoctorReadsTheKey(t *testing.T) {
	ctx := context.Background()
	h, home := newHost(t, &machine{linger: true, active: true}, 1000)
	if _, err := h.Setup(ctx, "", "0.0.0.0:43117", ""); err != nil {
		t.Fatal(err)
	}
	access := func() Level {
		for _, c := range h.Doctor(ctx) {
			if c.Name == "access" {
				return c.Level
			}
		}
		return ""
	}
	if got := access(); got != OK {
		t.Errorf("with a key: %q", got)
	}
	file := kiosk.KeyFile(home)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := access(); got != Fail {
		t.Errorf("with an empty key file: %q", got)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if got := access(); got != Fail {
		t.Errorf("with a lost key: %q", got)
	}
}

func TestUserWithoutUSER(t *testing.T) {
	t.Setenv("USER", "")
	h, _ := newHost(t, &machine{}, 0)
	if got := h.user(); got != "root" {
		t.Errorf("uid 0 is %q", got)
	}
	if h, _ = newHost(t, &machine{}, 987654321); h.user() != "987654321" {
		t.Errorf("an unknown uid is %q", h.user())
	}
}
