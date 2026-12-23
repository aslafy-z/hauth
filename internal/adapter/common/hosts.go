package common

import (
	"context"
	"fmt"
	"regexp"
	"strings"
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
			name := strings.ToLower(unquote(strings.TrimSuffix(text, ":")))
			if !strings.HasSuffix(text, ":") || !hostKey.MatchString(name) {
				name = ""
			}
			out = append(out, HostEntry{Host: name, Fields: map[string]string{}})
		case len(out) == 0:
		case inner < 0 || indent == inner:
			inner = indent
			if k, v, ok := strings.Cut(text, ":"); ok {
				out[len(out)-1].Fields[k] = unquote(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "!!null ")))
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
// It is never all at once: a CLI may renew a token at any call, and then
// writes the file that has them all.
const PerHost = 7 * time.Second

// CheckHosts runs check for each server.
func CheckHosts(ctx context.Context, hosts []adapter.HostStatus, check func(context.Context, *adapter.HostStatus)) {
	for i := range hosts {
		one, cancel := context.WithTimeout(ctx, PerHost)
		check(one, &hosts[i])
		cancel()
	}
}

// LogoutHost runs a CLI's own sign-out of one server.
func (c Config) LogoutHost(ctx context.Context, cli, host string) error {
	_, stderr, code, err := c.Run(ctx, cli, "auth", "logout", "--hostname", host)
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
