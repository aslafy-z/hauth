package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aslafy-z/hauth/internal/remote"
)

// launchd stands in for launchctl: a page it starts prints log.
type launchd struct {
	home   string
	log    string
	away   bool // nobody is logged in
	loaded bool
	calls  []string
}

func (l *launchd) run(_ context.Context, name string, args ...string) (string, string, int, error) {
	if name != "launchctl" {
		return "", name + " not found", 127, nil
	}
	l.calls = append(l.calls, args[0])
	switch {
	case args[0] == "print" && args[1] == "gui/501" && l.away,
		args[0] == "print" && strings.HasSuffix(args[1], agentLabel) && !l.loaded:
		return "", "Could not find", 113, nil
	case args[0] == "bootout":
		l.loaded = false
	case args[0] == "bootstrap":
		l.loaded = true
		return "", "", 0, os.WriteFile(filepath.Join(l.home, "Library/Logs/hauth.log"), []byte(l.log), 0o600)
	}
	return "", "", 0, nil
}

func newMac(t *testing.T) (*Host, *launchd) {
	t.Helper()
	l := &launchd{home: t.TempDir(), log: "2026/12/25 05:00:00 the page listens on http://127.0.0.1:43117\n"}
	return New(Config{Home: l.home, Self: "/Users/me & co/hauth", UID: 501, Runner: l.run, OS: "darwin",
		Remotes: remote.New(remote.Config{Home: l.home, Runner: l.run})}), l
}

func TestSetupOnMac(t *testing.T) {
	ctx := context.Background()
	h, l := newMac(t)
	notes, err := h.Setup(ctx, "", "", "false")
	if err != nil {
		t.Fatal(err)
	}
	if said := strings.Join(notes, "\n"); !strings.Contains(said, "todo  open it: http://localhost:43117") || strings.Contains(said, "ssh") {
		t.Errorf("notes: %s", said)
	}
	plist, err := os.ReadFile(h.plistPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<string>/Users/me &amp; co/hauth</string><string>agent</string>", "<key>HAUTH_STORE</key><string>none</string>"} {
		if !strings.Contains(string(plist), want) {
			t.Errorf("no %s in\n%s", want, plist)
		}
	}

	if _, err := h.Setup(ctx, "me&you@example.com", "", ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(l.calls, " "); !strings.Contains(got, "bootout") {
		t.Errorf("the page of before was not stopped: %s", got)
	}
	if h.Owner() != "me&you@example.com" || h.setting("HAUTH_CHECK_UPDATES") != "false" || h.Listen() != "127.0.0.1:43117" {
		t.Errorf("settings: %q, %q, %q", h.Owner(), h.setting("HAUTH_CHECK_UPDATES"), h.Listen())
	}
}

func TestSetupOnMacRefuses(t *testing.T) {
	ctx := context.Background()
	h, l := newMac(t)
	l.away = true
	if _, err := h.Setup(ctx, "", "", ""); err == nil || !strings.Contains(err.Error(), "log in on its screen") {
		t.Errorf("without a session: %v", err)
	}
	if _, err := os.Stat(h.plistPath()); err == nil {
		t.Error("a refused setup wrote its file")
	}
	l.away, l.log = false, "error: listen tcp 127.0.0.1:43117: bind: address already in use\n"
	if _, err := h.Setup(ctx, "", "", ""); err == nil || !strings.Contains(err.Error(), "Another program has that port") {
		t.Errorf("with a port in use: %v", err)
	}
	for _, c := range h.Doctor(ctx) {
		if c.Name == "page" && (c.Level != Fail || !strings.Contains(c.Detail, "address already in use")) {
			t.Errorf("doctor: %+v", c)
		}
	}
	if err := h.Provision(ctx, "agent", "", "", "", false, nil); err == nil || !strings.Contains(err.Error(), "Linux") {
		t.Errorf("--as: %v", err)
	}
}
