package remote

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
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
	sessionLink = regexp.MustCompile(`\x1b\]8;;(https://claude\.ai/code/session_[A-Za-z0-9]+)[^\x07\x1b]*(?:\x07|\x1b\\)([^\x07\x1b]*)`)
	folderLink  = regexp.MustCompile(`https://claude\.ai/code\?environment=env_[A-Za-z0-9]+`)
)

// claudeLink finds where to talk to an agent in what its server printed: its
// conversation when there is one to choose, otherwise its folder.
func claudeLink(out, name string) string {
	current := out
	if i := strings.LastIndex(out, "\x1b[J"); i >= 0 {
		current = out[i:]
	}
	found := sessionLink.FindAllStringSubmatch(current, -1)
	for _, f := range found {
		if len(found) == 1 || f[2] == name {
			return f[1]
		}
	}
	links := folderLink.FindAllString(out, -1)
	if len(links) == 0 {
		return ""
	}
	return links[len(links)-1]
}

// link reads the address of an agent from its output since it started.
func (m *Manager) link(ctx context.Context, r Remote) string {
	args := []string{"--lines=200"}
	// In a cluster, the agent prints before its unit counts as started.
	if r.Place != PlaceKubernetes && !r.Since.IsZero() {
		args = append(args, fmt.Sprintf("--since=@%d", r.Since.Unix()))
	}
	return claudeLink(m.journal(ctx, r.ID, args...), r.Name)
}

// journal returns what a server printed, as it printed it.
func (m *Manager) journal(ctx context.Context, id string, args ...string) string {
	if !idPattern.MatchString(id) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// These two fields select what the server printed, without the messages
	// systemd and Podman log about it.
	args = append([]string{"--user", "--quiet", "--no-pager", "--output=cat"}, args...)
	out, _, code, err := m.cfg.Runner(ctx, "journalctl", append(args, "_SYSTEMD_USER_UNIT="+unitName(id), "_TRANSPORT=stdout")...)
	if err != nil || code != 0 {
		return ""
	}
	return out
}
