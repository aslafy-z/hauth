package remote

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Claude's server draws its status again every second, terminal or not: it
// moves the cursor up over the last one and clears it.
var redraw = regexp.MustCompile(`^\x1b\[\d+A\x1b\[J`)

// frames copies a server's output line by line and leaves out each redraw
// that shows the same as the one before, which would fill the journal.
type frames struct {
	out     io.Writer
	partial []byte
	last    []string // the frame shown last
	now     []string // the current frame so far
	inFrame bool
	held    bool // now has only repeated last so far, and is not written yet
}

func (f *frames) Write(p []byte) (int, error) {
	f.partial = append(f.partial, p...)
	for {
		i := bytes.IndexByte(f.partial, '\n')
		if i < 0 {
			break
		}
		if err := f.line(string(f.partial[:i+1])); err != nil {
			return 0, err
		}
		f.partial = f.partial[i+1:]
	}
	if len(f.partial) > 64<<10 {
		return len(p), f.Close()
	}
	return len(p), nil
}

// Close writes what is left of an unfinished line.
func (f *frames) Close() error {
	rest := string(f.partial)
	f.partial = nil
	if rest == "" {
		return nil
	}
	return f.line(rest)
}

func (f *frames) line(l string) error {
	if redraw.MatchString(l) {
		if f.held && len(f.now) != len(f.last) {
			if err := f.release(); err != nil {
				return err
			}
		}
		if f.inFrame {
			f.last = f.now
		}
		f.now, f.inFrame, f.held = nil, true, true
	}
	if !f.inFrame {
		_, err := io.WriteString(f.out, l)
		return err
	}
	f.now = append(f.now, l)
	if f.held {
		if n := len(f.now); n <= len(f.last) && f.last[n-1] == l {
			return nil
		}
		return f.release()
	}
	_, err := io.WriteString(f.out, l)
	return err
}

func (f *frames) release() error {
	f.held = false
	_, err := io.WriteString(f.out, strings.Join(f.now, ""))
	return err
}

// ServeQuietly runs a server in the foreground without the repeats of its
// status.
func ServeQuietly(argv []string) error { return runAsInit(argv[0], argv, true) }

var (
	sessionLink  = regexp.MustCompile(`\x1b\]8;;(https://claude\.ai/code/session_[A-Za-z0-9]+)[^\x07\x1b]*(?:\x07|\x1b\\)([^\x07\x1b]*)`)
	folderLink   = regexp.MustCompile(`https://claude\.ai/code\?environment=env_[A-Za-z0-9]+`)
	reconnecting = regexp.MustCompile(`^\W*Reconnecting\b`)
)

// claudeLink finds where to talk to an agent in what its server printed: its
// conversation when there is one to choose, otherwise its folder.
func claudeLink(out, name string) string {
	// The server does not draw its status again once it is back from a cut of
	// the network: the last one that has a link counts.
	for _, status := range slices.Backward(strings.Split(out, clearDown)) {
		found := sessionLink.FindAllStringSubmatch(status, -1)
		for _, f := range found {
			if len(found) == 1 || f[2] == name {
				return f[1]
			}
		}
		if links := folderLink.FindAllString(status, -1); len(links) > 0 {
			return links[len(links)-1]
		}
	}
	return ""
}

// clearDown clears the screen from the cursor on.
const clearDown = "\x1b[J"

// lostClaude tells whether a server said last that it is cut off from Claude.
func lostClaude(out string) bool {
	out = strings.TrimSpace(out)
	last := out[strings.LastIndexByte(out, '\n')+1:]
	if i := strings.LastIndex(last, clearDown); i >= 0 {
		last = last[i+len(clearDown):]
	}
	return reconnecting.MatchString(last)
}

// seenLink is the address that an agent printed in its run since then.
type seenLink struct {
	since time.Time
	url   string
}

// reach reads from an agent's output since it started where to talk to it, and
// whether it is cut off from Claude.
func (m *Manager) reach(ctx context.Context, r Remote) (link string, offline bool) {
	out := m.output(ctx, r.ID, r.Since, 200)
	link = claudeLink(out, r.Name)
	if settled := time.Since(r.Since) > startingFor; link == "" && settled {
		// Each cut of the network adds lines, until the link is far above.
		if seen, ok := m.links.Load(r.ID); ok && seen.(seenLink).since.Equal(r.Since) {
			return seen.(seenLink).url, lostClaude(out)
		}
		all := m.output(ctx, r.ID, r.Since, 20000)
		if all == "" { // it printed nothing, or its output cannot be read now
			return "", lostClaude(out)
		}
		link = claudeLink(all, r.Name)
	} else if link == "" {
		return "", lostClaude(out)
	}
	m.links.Store(r.ID, seenLink{r.Since, link})
	return link, lostClaude(out)
}

// output returns the last lines a server printed, as it printed them.
func (m *Manager) output(ctx context.Context, id string, since time.Time, lines int) string {
	if !idPattern.MatchString(id) {
		return ""
	}
	s, err := m.services(ctx)
	if err != nil {
		return ""
	}
	return s.output(ctx, id, since, lines)
}
