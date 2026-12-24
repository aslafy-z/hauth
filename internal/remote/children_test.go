package remote

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/all"
	"github.com/aslafy-z/hauth/internal/adapter/common"
)

// record writes the unit of an agent, as Add would.
func record(t *testing.T, m *Manager, s Spec) string {
	t.Helper()
	s, err := m.Resolve(s)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := m.render(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.unitDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.unitDir(), unitName(s.ID())), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	return s.ID()
}

func TestChild(t *testing.T) {
	m, _, home := newTest(t)
	for _, p := range []string{"boss", "plain", "shop", "api", "work/api"} {
		dir := "projects/" + p
		if strings.HasPrefix(p, "work/") {
			dir = p
		}
		mkdir(t, home, dir, ".git")
	}
	mkdir(t, home, "secrets")
	boss := record(t, m, Spec{Harness: "claude", Dir: "~/projects/boss", Place: PlaceContainer, Access: AccessAsk, StartsAgents: true})
	plain := record(t, m, Spec{Harness: "claude", Dir: "~/projects/plain", Place: PlaceContainer, Access: AccessFull})

	s, err := m.Child(boss, "projects/shop")
	if err != nil {
		t.Fatal(err)
	}
	if s.Dir != filepath.Join(home, "projects/shop") || s.Place != PlaceContainer || s.Access != AccessAsk || s.Parent != boss || s.StartsAgents {
		t.Errorf("unexpected child: %+v", s)
	}
	if s, err = m.Child(boss, "shop"); err != nil || filepath.Base(s.Dir) != "shop" {
		t.Errorf("short name: %+v, %v", s, err)
	}
	if s, err = m.Child(boss, "new-idea"); err != nil || s.Dir != filepath.Join(home, "projects/new-idea") {
		t.Errorf("new project: %+v, %v", s, err)
	}
	if s, err = m.Child(boss, "https://github.com/you/site"); err != nil || s.Repo == "" {
		t.Errorf("repository: %+v, %v", s, err)
	}
	if _, err = m.Child(boss, "https://gitlab.com/you/group/site"); err != nil {
		t.Errorf("gitlab.com: %v", err)
	}
	own := "https://gitlab.example.com:8443/web/site"
	if _, err = m.Child(boss, own); err == nil {
		t.Error("a server this host is not signed in to")
	}
	writeUnder(t, glabFile, home, ".config", "glab-cli", "config.yml")
	if _, err = m.Child(boss, own); err != nil {
		t.Errorf("a server this host is signed in to: %v", err)
	}
	for name, c := range map[string]struct{ parent, project string }{
		"another port":      {boss, "https://gitlab.example.com/web/site"},
		"plain http":        {boss, "http://gitlab.example.com:8443/web/site"},
		"not allowed":       {plain, "shop"},
		"unknown parent":    {"claude-ghost-1", "shop"},
		"itself":            {boss, "boss"},
		"has an agent":      {boss, "plain"},
		"ambiguous":         {boss, "api"},
		"not a project":     {boss, filepath.Join(home, "secrets")},
		"home":              {boss, "~"},
		"a way out":         {boss, "../secrets"},
		"hidden":            {boss, ".ssh"},
		"a local address":   {boss, "https://127.0.0.1:8443/a/b"},
		"a look-alike":      {boss, "https://github.com.evil.example/a/b"},
		"a file":            {boss, "file:///etc"},
		"address and login": {boss, "https://x:y@github.com/a/b"},
	} {
		if s, err := m.Child(c.parent, c.project); err == nil {
			t.Errorf("%s: allowed %+v", name, s)
		}
	}
}

func TestChildrenAreCounted(t *testing.T) {
	m, _, home := newTest(t)
	boss := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/boss"), Place: PlaceContainer, StartsAgents: true})
	for _, p := range []string{"a", "b", "c", "d", "e"} {
		record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects", p), Place: PlaceContainer, Parent: boss})
	}
	if _, err := m.Child(boss, "f"); err == nil || !strings.Contains(err.Error(), "already has 5") {
		t.Errorf("a sixth child: %v", err)
	}
	// Requests made at the same time each find room: the last word is Add's.
	s := Spec{Harness: "claude", Dir: mkdir(t, home, "projects/f"), Place: PlaceHost, Parent: boss}
	if _, err := m.Add(context.Background(), s, io.Discard); err == nil || !strings.Contains(err.Error(), "already has 5") {
		t.Errorf("a sixth child was added: %v", err)
	}
	// The owner's own agents do not count, and one of them cannot be taken over.
	mine := Spec{Harness: "claude", Dir: mkdir(t, home, "projects/mine"), Place: PlaceHost}
	record(t, m, mine)
	mine.Parent = boss
	if _, err := m.Add(context.Background(), mine, io.Discard); err == nil || !strings.Contains(err.Error(), "already has an agent") {
		t.Errorf("took over the owner's agent: %v", err)
	}
}

func TestStopChild(t *testing.T) {
	m, _, home := newTest(t)
	boss := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/boss"), Place: PlaceContainer, StartsAgents: true})
	child := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/a"), Place: PlaceContainer, Parent: boss})
	other := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/b"), Place: PlaceContainer})
	for _, id := range []string{other, boss, "nothing"} {
		if err := m.StopChild(context.Background(), boss, id); err == nil {
			t.Errorf("stopped %s", id)
		}
	}
	if err := m.StopChild(context.Background(), boss, child); err != nil {
		t.Fatal(err)
	}
	if _, err := m.known(child); err == nil {
		t.Error("the child is still on record")
	}
}

func TestStartsAgentsRules(t *testing.T) {
	m, _, home := newTest(t)
	dir := mkdir(t, home, "projects/a")
	for _, s := range []Spec{
		{Harness: "claude", Dir: dir, Place: PlaceHost, StartsAgents: true},
		{Harness: "claude", Dir: dir, Place: PlaceMicroVM, StartsAgents: true},
		{Harness: "claude", Dir: dir, Place: PlaceContainer, StartsAgents: true, Parent: "claude-b-1"},
	} {
		if _, err := m.Resolve(s); err == nil {
			t.Errorf("allowed %+v", s)
		}
	}
	s, err := m.Resolve(Spec{Harness: "claude", Dir: dir, Place: PlaceContainer, StartsAgents: true})
	if err != nil {
		t.Fatal(err)
	}
	door := m.DoorDir(s.ID()) + ":" + doorMount + ":ro"
	if args := strings.Join(m.containerArgs(s), " "); !strings.Contains(args, door) {
		t.Errorf("no way to ask: %s", args)
	}
	s.StartsAgents = false
	if args := strings.Join(m.containerArgs(s), " "); strings.Contains(args, doorMount) {
		t.Errorf("a way to ask for an agent that may not: %s", args)
	}
	if n := len(m.Door("claude-" + strings.Repeat("x", 200))); n > 100+len(home) {
		t.Errorf("the socket's path is too long: %d", n)
	}
	// A child changed on the page stays its parent's.
	parent := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/p"), Place: PlaceContainer, StartsAgents: true})
	record(t, m, Spec{Harness: "claude", Dir: dir, Place: PlaceContainer, Parent: parent})
	changed, err := m.ResolveChange(Spec{Harness: "claude", Dir: dir, Place: PlaceHost})
	if err != nil || changed.Parent != parent {
		t.Errorf("changed child: %+v, %v", changed, err)
	}
}

func TestStartTask(t *testing.T) {
	var calls []string
	refuse := false
	m, _, home := newTest(t)
	m.cfg.Runner = func(_ context.Context, name string, args ...string) (string, string, int, error) {
		call := name + " " + strings.Join(args, " ")
		calls = append(calls, call)
		if refuse && strings.Contains(call, "bypassPermissions --") {
			return "", "--bg with bypassPermissions requires accepting the disclaimer first.", 1, nil
		}
		return "", "", 0, nil
	}
	full := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/full"), Place: PlaceContainer, Access: AccessFull})
	ask := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/ask"), Place: PlaceContainer})
	host := record(t, m, Spec{Harness: "claude", Dir: mkdir(t, home, "projects/host"), Place: PlaceHost})
	const task = "--permission-mode bypassPermissions"
	for _, c := range []struct {
		id     string
		refuse bool
		asks   bool
		calls  int
	}{{full, false, false, 1}, {full, true, true, 2}, {ask, false, true, 1}} {
		calls, refuse = nil, c.refuse
		asks, err := m.StartTask(context.Background(), c.id, task)
		if err != nil || asks != c.asks || len(calls) != c.calls {
			t.Errorf("%s refuse=%v: asks=%v err=%v calls=%q", c.id, c.refuse, asks, err, calls)
		}
		for _, call := range calls {
			if !strings.HasSuffix(call, " -- "+task) {
				t.Errorf("the task can pass for an option: %s", call)
			}
		}
	}
	calls, refuse = nil, false
	if _, err := m.StartTask(context.Background(), ask, "x"); err != nil || strings.Contains(calls[0], "ypass") {
		t.Errorf("an agent that asks was started without asking: %q %v", calls, err)
	}
	if _, err := m.StartTask(context.Background(), host, "x"); err == nil {
		t.Error("gave a task to an agent on the host")
	}
}

// The owner may change the parent while its child is being downloaded.
func TestChildFollowsItsParentsRights(t *testing.T) {
	m, _, home := newTest(t)
	parent := Spec{Harness: "claude", Dir: mkdir(t, home, "projects/boss"), Place: PlaceContainer, Access: AccessFull, StartsAgents: true}
	boss := record(t, m, parent)
	mkdir(t, home, "projects/shop")
	child, err := m.Child(boss, "shop")
	if err != nil || child.Access != AccessFull {
		t.Fatalf("%+v, %v", child, err)
	}
	parent.Access = AccessAsk
	record(t, m, parent)
	if s, err := m.settleChild(child); err != nil || s.Access != AccessAsk {
		t.Errorf("more rights than its parent: %+v, %v", s, err)
	}
	parent.StartsAgents = false
	record(t, m, parent)
	if _, err := m.settleChild(child); err == nil {
		t.Error("its parent may no longer start others")
	}
}

// What a sandbox can reach is not trusted further than it has to be. Whoever
// writes in the folder that the home's own files come from has the
// host.
func TestChildLeavesDotfiles(t *testing.T) {
	m, _, home := newTest(t)
	mkdir(t, home, "projects/boss")
	boss := record(t, m, Spec{Harness: "claude", Dir: "~/projects/boss", Place: PlaceContainer, StartsAgents: true})
	registerCLIs(home)
	if got, err := m.Login(boss, SignIn{CLI: "gh", Host: "github.com", Method: "device"}); err != nil || strings.Join(got.Links, " ") != "github.com" {
		t.Errorf("links = %q, %v", got.Links, err)
	}
	for dir, link := range map[string]string{"dotfiles": ".bashrc", "conf": ".config/nvim", "tools": ".local/bin/deploy"} {
		file := filepath.Join(mkdir(t, home, "projects/"+dir), "file")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, link)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(file, filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Child(boss, "projects/"+dir); err == nil {
			t.Errorf("%s is where %s leads", dir, link)
		}
	}
	// The address of the repository leads to the same folder.
	git := mkdir(t, home, "projects/dotfiles/.git")
	if err := os.WriteFile(filepath.Join(git, "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/you/dotfiles.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s, err := m.Child(boss, "https://github.com/you/dotfiles"); err == nil {
		t.Errorf("opened %s through its address", s.Dir)
	}
	mkdir(t, home, "projects/plain")
	if _, err := m.Child(boss, "projects/plain"); err != nil {
		t.Error(err)
	}
}

// registerCLIs makes the vendors' CLIs known, once for all tests.
func registerCLIs(home string) {
	if _, ok := adapter.Get("claude"); !ok {
		all.Register(common.Config{Home: home})
	}
}
