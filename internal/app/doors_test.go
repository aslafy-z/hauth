package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/remote"
)

func TestDoorOpensOnlyForAgentsThatMay(t *testing.T) {
	// A socket's path is limited to 107 characters.
	home, err := os.MkdirTemp("", "h")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(home) }()
	m := remote.New(remote.Config{Home: home})
	a := New(Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf, Remotes: m})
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
	if got := ask("tools/call", `{"name":"start_agent","arguments":{"project":"shop","task":"`+strings.Repeat("a", maxTask+1)+`"}}`); !strings.Contains(got, "too long") {
		t.Errorf("long task: %s", got)
	}

	// A second hauth leaves the first one its socket.
	second := New(Config{Home: home, StateDir: t.TempDir(), Remotes: m})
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
