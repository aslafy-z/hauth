package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"
	"time"
)

// Bridge carries a client's messages to a server whose connections may drop,
// as they do when hauth is updated: it connects again for the next message,
// and tells the client which requests were lost.
func Bridge(ctx context.Context, in io.Reader, out io.Writer, dial func(context.Context) (net.Conn, error)) error {
	var (
		mu      sync.Mutex // guards out and pending
		pending = map[string]json.RawMessage{}
		conn    net.Conn
		ended   chan struct{}
	)
	lost := func(why string) {
		mu.Lock()
		defer mu.Unlock()
		for key, id := range pending {
			data, _ := json.Marshal(reply{JSONRPC: "2.0", ID: id, Error: &failure{-32000, why}})
			_, _ = out.Write(append(data, '\n'))
			delete(pending, key)
		}
	}
	receive := func(c net.Conn, ended chan struct{}) {
		defer close(ended)
		lines := bufio.NewScanner(c)
		lines.Buffer(make([]byte, 0, 4096), maxMessage)
		for lines.Scan() {
			var m message
			_ = json.Unmarshal(lines.Bytes(), &m)
			mu.Lock()
			delete(pending, string(m.ID))
			_, _ = out.Write(append(lines.Bytes(), '\n'))
			mu.Unlock()
		}
		_ = c.Close()
		lost("hauth restarted: check what was done, then try again")
	}
	alive := func() bool {
		if conn == nil {
			return false
		}
		select {
		case <-ended:
			return false
		default:
			return true
		}
	}
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 0, 4096), maxMessage)
	for lines.Scan() {
		line := append(append([]byte(nil), lines.Bytes()...), '\n')
		var m message
		_ = json.Unmarshal(line, &m)
		if len(m.ID) > 0 && m.Method != "" {
			mu.Lock()
			pending[string(m.ID)] = m.ID
			mu.Unlock()
		}
		if !alive() {
			c, err := dial(ctx)
			if err != nil {
				lost("hauth does not answer: " + err.Error())
				continue
			}
			conn, ended = c, make(chan struct{})
			go receive(conn, ended)
		}
		if _, err := conn.Write(line); err != nil {
			_ = conn.Close() // receive reports what is lost
		}
	}
	if conn != nil {
		// Let the last answers come.
		if u, ok := conn.(*net.UnixConn); ok {
			_ = u.CloseWrite()
		}
		select {
		case <-ended:
		case <-time.After(2 * time.Second):
		}
		_ = conn.Close()
	}
	return lines.Err()
}
