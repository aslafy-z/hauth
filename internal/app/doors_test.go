package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
)

func TestDoorOpensOnlyForAgentsThatMay(t *testing.T) {
	// A socket's path is limited to 107 characters, 103 on macOS, where the
	// usual temporary directory takes half of them.
	home, err := os.MkdirTemp("/tmp", "h")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(home) }()
	m := remote.New(remote.Config{Home: home})
	a := newApp(t, Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf, Remotes: m})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	boss, other := remote.Remote{ID: "claude-boss-1", StartsAgents: true}, remote.Remote{ID: "claude-other-1"}
	a.openDoors(ctx, []remote.Remote{boss, other})
	if _, err := os.Stat(m.Door(other.ID)); err == nil {
		t.Error("an agent that may not start others has a socket")
	}
	conn, err := net.Dial("unix", m.Door(boss.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	answers := bufio.NewReader(conn)
	ask := func(method, params string) string {
		t.Helper()
		if _, err := fmt.Fprintf(conn, `{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`+"\n", method, params); err != nil {
			t.Fatal(err)
		}
		line, err := answers.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return line
	}
	if got := ask("tools/list", "{}"); !strings.Contains(got, "start_agent") {
		t.Errorf("tools: %s", got)
	}
	// The unit is what gives the right: there is none here.
	if got := ask("tools/call", `{"name":"start_agent","arguments":{"project":"shop"}}`); !strings.Contains(got, `"isError":true`) {
		t.Errorf("started an agent for nobody: %s", got)
	}

	// Removed and added again, it has a new folder, and gets a new socket.
	if err := os.RemoveAll(m.DoorDir(boss.ID)); err != nil {
		t.Fatal(err)
	}
	a.openDoors(ctx, []remote.Remote{boss, other})
	if conn, err = net.Dial("unix", m.Door(boss.ID)); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	answers = bufio.NewReader(conn)
	if got := ask("tools/call", `{"name":"list_projects"}`); !strings.Contains(got, `"isError":true`) {
		t.Errorf("listed the projects for an agent without the right: %s", got)
	}

	// A second hauth leaves the first one its socket.
	second := newApp(t, Config{Home: home, StateDir: t.TempDir(), Remotes: m})
	second.openDoors(ctx, []remote.Remote{boss})
	if len(second.doors) != 0 {
		t.Error("took the socket of a running hauth")
	}

	boss.StartsAgents = false
	a.openDoors(ctx, []remote.Remote{boss, other})
	if _, err := answers.ReadString('\n'); !errors.Is(err, io.EOF) {
		t.Errorf("an open connection survives: %v", err)
	}
	if c, err := net.Dial("unix", m.Door(boss.ID)); err == nil {
		_ = c.Close()
		t.Error("still answers an agent that may no longer start others")
	}
}

// An agent is on record only once it is prepared: those on their way count.
func TestAgentsBeingPreparedTakeRoom(t *testing.T) {
	home := t.TempDir()
	units := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	m := remote.New(remote.Config{Home: home, Self: "/usr/bin/true"})
	const boss = "claude-boss-1"
	unit := "[X-Hauth]\nHarness=claude\nName=boss\nDir=" + home + "/boss\nPlace=container\nAccess=ask\nStartsAgents=yes\n"
	if err := os.WriteFile(filepath.Join(units, "hauth-remote-"+boss+".service"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	a := newApp(t, Config{Home: home, StateDir: t.TempDir(), Remotes: m})
	if _, err := a.startChild(context.Background(), boss, "shop", strings.Repeat("a", maxTask+1)); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a task without end: %v", err)
	}
	for i := range remote.MaxChildren {
		if err := a.reserve(boss); err != nil {
			t.Fatalf("number %d: %v", i+1, err)
		}
	}
	if err := a.reserve(boss); err == nil {
		t.Error("room for one more")
	}
	a.release(boss, "claude-x-1", session.StateFailed)
	if err := a.reserve(boss); err != nil {
		t.Errorf("no room after one ended: %v", err)
	}
	// The page keeps the last failure, and never loses the owner's own.
	a.byHarness["claude-x-1"], a.failed[boss] = "mine", failedChild{"claude-x-1", "theirs"}
	a.byHarness["claude-y-1"] = "next"
	a.release(boss, "claude-y-1", session.StateFailed)
	if a.byHarness["claude-x-1"] != "mine" || a.failed[boss].session != "next" {
		t.Errorf("kept %v, last failure %v", a.byHarness, a.failed)
	}
	if err := a.reserve("claude-other-1"); err == nil {
		t.Error("room for an agent that may not start others")
	}
}
