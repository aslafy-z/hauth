// Package mcp is the small part of the Model Context Protocol hauth needs:
// a server that offers tools over a stream of JSON lines.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"slices"
	"sync"
)

// Tool is something the client's model can call.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// Call returns what the model reads. An error is told to the model too.
	Call func(ctx context.Context, args json.RawMessage) (string, error) `json:"-"`
}

const (
	maxMessage = 1 << 20
	maxCalls   = 4 // at the same time, per client
)

// versions are the protocol revisions whose tools work the same here.
var versions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type failure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type reply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *failure        `json:"error,omitempty"`
}

// Serve answers a client until r ends. It keeps no state between messages, so
// a client may go on over a new connection.
func Serve(ctx context.Context, r io.Reader, w io.Writer, name, version string, tools []Tool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu    sync.Mutex
		calls sync.WaitGroup
		slots = make(chan struct{}, maxCalls)
	)
	send := func(id json.RawMessage, result any, fail *failure) {
		data, err := json.Marshal(reply{JSONRPC: "2.0", ID: id, Result: result, Error: fail})
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		_, _ = w.Write(append(data, '\n'))
	}
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 0, 4096), maxMessage)
	for lines.Scan() {
		var m message
		if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
			send(json.RawMessage("null"), nil, &failure{-32700, "not a JSON message"})
			continue
		}
		if len(m.ID) == 0 {
			continue // a notification, or an answer to nothing we asked
		}
		switch m.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(m.Params, &p)
			if !slices.Contains(versions, p.ProtocolVersion) {
				p.ProtocolVersion = versions[0]
			}
			send(m.ID, map[string]any{
				"protocolVersion": p.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": name, "version": version},
			}, nil)
		case "ping":
			send(m.ID, struct{}{}, nil)
		case "tools/list":
			send(m.ID, map[string]any{"tools": tools}, nil)
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(m.Params, &p)
			i := slices.IndexFunc(tools, func(t Tool) bool { return t.Name == p.Name })
			if i < 0 {
				send(m.ID, nil, &failure{-32602, "no such tool"})
				continue
			}
			if len(p.Arguments) == 0 {
				p.Arguments = json.RawMessage("{}")
			}
			slots <- struct{}{}
			calls.Go(func() {
				defer func() { <-slots }()
				text, err := tools[i].Call(ctx, p.Arguments)
				if err != nil {
					text = err.Error()
				}
				send(m.ID, map[string]any{
					"content": []map[string]string{{"type": "text", "text": text}},
					"isError": err != nil,
				}, nil)
			})
		default:
			send(m.ID, nil, &failure{-32601, "unknown method"})
		}
	}
	cancel()
	calls.Wait()
	return lines.Err()
}
