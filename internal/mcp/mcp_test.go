package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testTools() []Tool {
	return []Tool{
		{Name: "echo", Description: "Say it back.", InputSchema: map[string]any{"type": "object"},
			Call: func(_ context.Context, args json.RawMessage) (string, error) { return string(args), nil }},
		{Name: "fail", InputSchema: map[string]any{"type": "object"},
			Call: func(context.Context, json.RawMessage) (string, error) { return "", errors.New("no room") }},
		{Name: "wait", InputSchema: map[string]any{"type": "object"},
			Call: func(ctx context.Context, _ json.RawMessage) (string, error) { <-ctx.Done(); return "", ctx.Err() }},
	}
}

func TestServe(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"known version":   {`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, `"protocolVersion":"2025-06-18"`},
		"unknown version": {`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, `"protocolVersion":"` + versions[0] + `"`},
		"ping":            {`{"jsonrpc":"2.0","id":"a","method":"ping"}`, `{"jsonrpc":"2.0","id":"a","result":{}}`},
		"list":            {`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, `"name":"echo"`},
		"call":            {`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}`, `{\"a\":1}`},
		"no arguments":    {`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo"}}`, `"text":"{}"`},
		"failed call":     {`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"fail"}}`, `"isError":true`},
		"unknown tool":    {`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"rm"}}`, `"code":-32602`},
		"unknown method":  {`{"jsonrpc":"2.0","id":6,"method":"resources/list"}`, `"code":-32601`},
		"not JSON":        {`hello`, `"code":-32700`},
	} {
		var out strings.Builder
		// The notification must get no answer.
		in := `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + c.in + "\n"
		if err := Serve(context.Background(), strings.NewReader(in), &out, "hauth", "1", testTools()); err != nil {
			t.Fatal(name, err)
		}
		if !strings.Contains(out.String(), c.want) || strings.Count(out.String(), "\n") != 1 {
			t.Errorf("%s: got %s", name, out.String())
		}
	}
}

// A client that goes away ends the calls it was waiting for.
func TestServeEndsWithItsClient(t *testing.T) {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), r, io.Discard, "hauth", "1", testTools()) }()
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait"}}`+"\n")
	_ = w.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
}

func TestBridgeSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	serve := func() (stop func()) {
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				context.AfterFunc(ctx, func() { _ = c.Close() })
				go func() { _ = Serve(ctx, c, c, "hauth", "1", testTools()) }()
			}
		}()
		return func() { _ = l.Close(); cancel() }
	}
	stop := serve()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- Bridge(context.Background(), inR, outW, func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		})
	}()
	lines := make(chan string, 8)
	go func() {
		s := bufio.NewScanner(outR)
		for s.Scan() {
			lines <- s.Text()
		}
	}()
	say := func(msg, want string) {
		t.Helper()
		if msg != "" {
			_, _ = io.WriteString(inW, msg+"\n")
		}
		select {
		case got := <-lines:
			if !strings.Contains(got, want) {
				t.Fatalf("%s: got %s", msg, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no answer", msg)
		}
	}
	say(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, `"id":1,"result"`)
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wait"}}`+"\n")
	time.Sleep(100 * time.Millisecond)
	stop()
	say("", `"id":2`) // told, one way or the other, that it is over
	say(`{"jsonrpc":"2.0","id":3,"method":"ping"}`, `hauth does not answer`)
	stop = serve()
	defer stop()
	say(`{"jsonrpc":"2.0","id":4,"method":"ping"}`, `"id":4,"result"`)
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge outlives its client")
	}
}

// A server that goes away after each answer: every request still gets one.
func TestBridgeAnswersEveryRequest(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		_ = Bridge(context.Background(), inR, outW, func(context.Context) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				line, _ := bufio.NewReader(server).ReadString('\n')
				var m message
				_ = json.Unmarshal([]byte(line), &m)
				_, _ = fmt.Fprintf(server, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", m.ID)
				_ = server.Close()
			}()
			return client, nil
		})
	}()
	lines := make(chan string)
	go func() {
		s := bufio.NewScanner(outR)
		for s.Scan() {
			lines <- s.Text()
		}
	}()
	for i := range 20000 {
		_, _ = fmt.Fprintf(inW, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`+"\n", i)
		select {
		case got := <-lines:
			if !strings.Contains(got, fmt.Sprintf(`"id":%d,`, i)) {
				t.Fatalf("request %d: got %s", i, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d has no answer", i)
		}
	}
	_ = inW.Close()
}
