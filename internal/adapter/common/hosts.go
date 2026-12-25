package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
)

// HostEntry is what a CLI's file says about one server.
type HostEntry struct {
	Host   string
	Fields map[string]string
}

var hostKey = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)

// HostEntries reads the servers of a YAML file written by gh or glab: a
// mapping of hosts, at the top or under a key, each with plain fields. Deeper
// levels are left out, and so is anything that is not a host name: the file
// may come from a sandbox.
func HostEntries(data []byte, under string) []HostEntry {
	var out []HostEntry
	inside, base, inner := under == "", -1, -1
	for line := range strings.Lines(string(data)) {
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if under != "" && indent == 0 {
			inside = text == under+":"
			base, inner = -1, -1
			continue
		}
		if !inside {
			continue
		}
		if base < 0 {
			base = indent
		}
		switch {
		case indent == base:
			inner = -1
			out = append(out, HostEntry{Host: hostOf(text), Fields: map[string]string{}})
		case len(out) == 0:
		case inner < 0 || indent == inner:
			inner = indent
			if k, v, ok := strings.Cut(text, ":"); ok {
				out[len(out)-1].Fields[k] = fieldValue(v)
			}
		}
	}
	kept := out[:0]
	for _, e := range out {
		if e.Host != "" {
			kept = append(kept, e)
		}
	}
	return kept
}

// hostOf reads the server that a line opens, or "".
func hostOf(line string) string {
	name := strings.ToLower(unquote(strings.TrimSuffix(line, ":")))
	if !strings.HasSuffix(line, ":") || !hostKey.MatchString(name) {
		return ""
	}
	return name
}

// hostSettings are the fields of a server that say nothing of the login to it.
var hostSettings = []string{"git_protocol", "api_protocol", "ssh_host", "container_registry_domains"}

// HostLogins returns what a file as HostEntries reads it says of the login to
// each server: its lines but the settings, whatever their form. token is the field that has it;
// signedIn tells a login whose token is not in the file.
func HostLogins(data []byte, under, token string, signedIn func(HostEntry) bool) map[string]string {
	out := map[string]string{}
	for _, e := range HostEntries(data, under) {
		switch {
		case e.Fields[token] != "":
			out[e.Host] = ""
		case signedIn(e):
			out[e.Host] = adapter.InKeyring
		}
	}
	_, blocks := hostBlocks(section(data, under), under != "")
	for _, b := range blocks {
		if said, ok := out[b.host]; !ok || said == adapter.InKeyring {
			continue
		}
		var lines []string
		for line := range strings.Lines(string(b.lines)) {
			line = strings.TrimSpace(line)
			if k, v, ok := strings.Cut(line, ":"); ok && line[0] != '#' && !slices.Contains(hostSettings, unquote(k)) {
				lines = append(lines, unquote(k)+":"+fieldValue(v))
			}
		}
		out[b.host] = strings.Join(lines, "\n")
	}
	return out
}

// SetHosts returns a file with the named servers as from has them, and without
// those that it does not have. What is beside them stays.
func SetHosts(data, from []byte, under string, names []string) []byte {
	theirs := map[string][]byte{}
	_, blocks := hostBlocks(section(from, under), under != "")
	for _, b := range blocks {
		theirs[b.host] = b.lines
	}
	i, j := keyLines(data, under)
	var head []byte
	var ours []hostBlock
	if i < 0 {
		data = endLine(data)
		i, j = len(data), len(data)
	} else {
		head, ours = hostBlocks(endLine(data[i:j]), under != "")
	}
	pad := ""
	if under != "" {
		pad = "    "
		if len(ours) == 0 {
			head = []byte(under + ":\n")
		}
	}
	out := bytes.NewBuffer(slices.Concat(data[:i], head))
	write := func(lines []byte) {
		for line := range bytes.Lines(endLine(lines)) {
			if len(bytes.TrimSpace(line)) > 0 {
				out.WriteString(pad)
			}
			out.Write(line)
		}
	}
	done := map[string]bool{}
	for _, b := range ours {
		lines, there := theirs[b.host]
		switch {
		case b.host != "" && slices.Contains(names, b.host):
			if there && !done[b.host] {
				write(lines)
			}
			done[b.host] = true
		case string(bytes.TrimSpace(b.lines)) != "{}": // what is left once signed out
			write(b.lines)
		}
	}
	for _, name := range names {
		if lines, there := theirs[name]; there && !done[name] {
			write(lines)
		}
	}
	out.Write(data[j:])
	return out.Bytes()
}

type hostBlock struct {
	host  string
	lines []byte // without the indentation of its first line
}

// hostBlocks cuts a mapping of servers, and gives apart what comes before the
// first one: the key above them when they are nested.
func hostBlocks(data []byte, nested bool) (head []byte, out []hostBlock) {
	base := -1
	for line := range bytes.Lines(data) {
		text := string(bytes.TrimSpace(line))
		indent := len(line) - len(bytes.TrimLeft(line, " "))
		plain := text != "" && text[0] != '#'
		if plain && base < 0 && (indent > 0 || !nested) {
			base = indent
		}
		if base < 0 {
			head = append(head, line...)
			continue
		}
		if plain && indent == base {
			out = append(out, hostBlock{host: hostOf(text)})
		}
		b := &out[len(out)-1]
		b.lines = append(b.lines, line[min(base, indent):]...)
	}
	return head, out
}

func endLine(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] != '\n' {
		return append(slices.Clone(data), '\n')
	}
	return data
}

// section is the part of a file that has the servers.
func section(data []byte, under string) []byte {
	i, j := keyLines(data, under)
	if i < 0 {
		return nil
	}
	return data[i:j]
}

// keyLines is where the lines of a top key start and end, or -1. Without a key,
// it is the whole file. Comments and empty lines before the next key are its.
func keyLines(data []byte, key string) (start, end int) {
	if key == "" {
		return 0, len(data)
	}
	start = -1
	at := 0
	for line := range bytes.Lines(data) {
		text := bytes.TrimSpace(line)
		plain := len(text) > 0 && text[0] != '#'
		if start >= 0 && plain && line[0] != ' ' {
			return start, end
		}
		if start < 0 && bytes.HasPrefix(line, []byte(key+":")) {
			start = at
		}
		at += len(line)
		if plain {
			end = at
		}
	}
	return start, end
}

// fieldValue is a plain value, whatever way it is written.
func fieldValue(v string) string {
	return unquote(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "!!null ")))
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// HostNames are the servers of entries.
func HostNames(entries []HostEntry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Host)
	}
	return out
}

// Accounts names who is signed in, and where when there are several servers.
func Accounts(hosts []adapter.HostStatus) string {
	if len(hosts) == 1 {
		return hosts[0].Account
	}
	var out []string
	for _, h := range hosts {
		if h.Account != "" {
			out = append(out, h.Account+" on "+h.Host)
		}
	}
	return strings.Join(out, ", ")
}

// PerHost is how long to wait for one server when several are asked in turn.
const PerHost = 7 * time.Second

// LockCLI keeps the calls hauth makes to a CLI from running at the same time,
// in this process or another: any of them may renew a token that works only
// once, and then writes the file that has the logins to all servers.
func LockCLI(ctx context.Context, home, cli string) (unlock func(), err error) {
	return LockFile(ctx, home, cli+".lock")
}

// LockFile takes a lock between the hauth processes of a user.
func LockFile(ctx context.Context, home, name string) (unlock func(), err error) {
	dir := filepath.Join(home, ".local", "share", "hauth")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		// Locks belong to the open file, so this also holds between the
		// requests of one process.
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("another change is still going on: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// answers reports whether a server works, whatever it says of a page asked
// without a login. A proxy may answer in the place of one that is down.
func answers(ctx context.Context, host string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+"/", nil)
	if err != nil {
		return false
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return false
	}
	_ = res.Body.Close()
	return res.StatusCode < 500
}

// CheckHosts asks each server whether its login still works, and as whom:
// account finds the name in what the CLI says. One that cannot be reached
// stays unknown, since its login may be fine.
func (c Config) CheckHosts(ctx context.Context, cli string, hosts []adapter.HostStatus, account *regexp.Regexp) {
	for i := range hosts {
		c.checkHost(ctx, cli, &hosts[i], account)
	}
}

func (c Config) checkHost(ctx context.Context, cli string, h *adapter.HostStatus, account *regexp.Regexp) {
	unlock, err := LockCLI(ctx, c.Home, cli)
	if err != nil {
		return
	}
	defer unlock()
	if ctx.Err() != nil {
		return
	}
	// Not stopped when the page that asked goes away: the CLI may be about to
	// write a token that works once.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), PerHost)
	defer cancel()
	stdout, stderr, code, err := c.Run(ctx, cli, "auth", "status", "--hostname", h.Host)
	switch {
	case err != nil: // not installed
	case code == 0:
		h.Valid = adapter.ValidityValid
		if m := account.FindStringSubmatch(stdout + stderr); m != nil {
			h.Account = strings.Join(m[1:], "")
		}
	case c.Answers(ctx, h.Host):
		h.Valid = adapter.ValidityInvalid
	}
}

// LogoutHost runs a CLI's own sign-out of one server.
func (c Config) LogoutHost(ctx context.Context, cli, host string, more ...string) error {
	unlock, err := LockCLI(ctx, c.Home, cli)
	if err != nil {
		return err
	}
	defer unlock()
	_, stderr, code, err := c.Run(ctx, cli, append([]string{"auth", "logout", "--hostname", host}, more...)...)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("%s: %s", cli, strings.TrimSpace(stderr))
	}
	return nil
}

// tokenScript reads a pasted token without showing it, checks it, and hands
// it to the CLI. $1 is the server.
const tokenScript = `stty -echo 2>/dev/null
echo "Paste your token"
t=$(cat | tr -d '[:space:]')
[ -n "$t" ] || { echo "No token was given" >&2; exit 1; }
`

// TokenMethod signs in with a token that the user creates on page. script
// finds the token in $t and the server in $1.
func TokenMethod(host, page, script string) adapter.Method {
	return adapter.Method{
		ID:    "token",
		Title: "Use an access token",
		Site:  host,
		Page:  page,
		Argv:  []string{"sh", "-c", tokenScript + script, "sh", host},
		Detect: func() adapter.Detector {
			return adapter.NewLineDetector(
				adapter.Rule{Pattern: regexp.MustCompile(`Paste your token`), Kind: adapter.EventPrompt, Once: true},
			)
		},
		Input:   adapter.InputToken,
		Timeout: 15 * time.Minute,
	}
}

// Worst sums up the logins to several servers: one that no longer works needs
// attention, whatever the others say.
func Worst(hosts []adapter.HostStatus) adapter.Validity {
	v := adapter.ValidityUnknown
	for _, h := range hosts {
		switch h.Valid {
		case adapter.ValidityInvalid:
			return h.Valid
		case adapter.ValidityValid:
			v = h.Valid
		}
	}
	return v
}
