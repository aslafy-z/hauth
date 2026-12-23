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

// link is one connection to the server, with the requests it has not answered.
type link struct {
	conn    net.Conn
	ended   bool
	pending map[string]json.RawMessage
	done    chan struct{}
}

// Bridge carries a client's messages to a server whose connections may drop,
// as they do when hauth is updated: it connects again for the next message,
// and tells the client which requests were lost.
func Bridge(ctx context.Context, in io.Reader, out io.Writer, dial func(context.Context) (net.Conn, error)) error {
	var mu sync.Mutex // guards out, and every link's ended and pending
	refuse := func(id json.RawMessage, why string) {
		data, _ := json.Marshal(reply{JSONRPC: "2.0", ID: id, Error: &failure{-32000, why}})
		_, _ = out.Write(append(data, '\n'))
	}
	receive := func(l *link) {
		defer close(l.done)
		lines := bufio.NewScanner(l.conn)
		lines.Buffer(make([]byte, 0, 4096), maxMessage)
		for lines.Scan() {
			var m message
			_ = json.Unmarshal(lines.Bytes(), &m)
			mu.Lock()
			delete(l.pending, string(m.ID))
			_, _ = out.Write(append(lines.Bytes(), '\n'))
			mu.Unlock()
		}
		_ = l.conn.Close()
		mu.Lock()
		defer mu.Unlock()
		l.ended = true
		for _, id := range l.pending {
			refuse(id, "the connection to hauth was lost: check what was done, then try again")
		}
	}
	// expect records a request on a link that can still answer it, or report
	// that it cannot.
	expect := func(l *link, m message) bool {
		mu.Lock()
		defer mu.Unlock()
		if l == nil || l.ended {
			return false
		}
		if len(m.ID) > 0 && m.Method != "" {
			l.pending[string(m.ID)] = m.ID
		}
		return true
	}
	var current *link
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 0, 4096), maxMessage)
	for lines.Scan() {
		line := append(append([]byte(nil), lines.Bytes()...), '\n')
		var m message
		_ = json.Unmarshal(line, &m)
		for !expect(current, m) {
			c, err := dial(ctx)
			if err != nil {
				if len(m.ID) > 0 && m.Method != "" {
					mu.Lock()
					refuse(m.ID, "hauth does not answer: "+err.Error())
					mu.Unlock()
				}
				line = nil
				break
			}
			current = &link{conn: c, pending: map[string]json.RawMessage{}, done: make(chan struct{})}
			go receive(current)
		}
		if line == nil {
			continue
		}
		if _, err := current.conn.Write(line); err != nil {
			_ = current.conn.Close() // receive reports what is lost
		}
	}
	if current != nil {
		// Let the last answers come.
		if u, ok := current.conn.(*net.UnixConn); ok {
			_ = u.CloseWrite()
		}
		select {
		case <-current.done:
		case <-time.After(2 * time.Second):
		}
		_ = current.conn.Close()
	}
	return lines.Err()
}
