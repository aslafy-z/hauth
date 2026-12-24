// Package gh adapts the GitHub CLI. Credentials live in hosts.yml; device
// flow is the default login; GH_TOKEN and GITHUB_TOKEN short-circuit it.
package gh

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/source"
)

type ghAdapter struct {
	cfg common.Config
}

// New returns the gh adapter.
func New(cfg common.Config) adapter.Adapter {
	return &ghAdapter{cfg: cfg.Complete()}
}

func (g *ghAdapter) Name() string            { return "gh" }
func (g *ghAdapter) Paths() []string         { return []string{".config/gh/hosts.yml"} }
func (g *ghAdapter) IdentityPaths() []string { return g.Paths() }

func (g *ghAdapter) EnvAuth() []adapter.EnvAuthSpec {
	return []adapter.EnvAuthSpec{
		{Var: "GH_TOKEN", Kind: adapter.LongLivedToken},
		{Var: "GITHUB_TOKEN", Kind: adapter.LongLivedToken},
	}
}

func (g *ghAdapter) EnvOverridesFiles() bool        { return true }
func (g *ghAdapter) Refresh() adapter.RefreshPolicy { return adapter.RefreshStable }

// DefaultHost is GitHub's own site.
const DefaultHost = "github.com"

func (g *ghAdapter) DefaultHost() string { return DefaultHost }

func (g *ghAdapter) Methods() []adapter.Method {
	methods, _ := g.MethodsFor(DefaultHost)
	return methods
}

func (g *ghAdapter) MethodsFor(host string) ([]adapter.Method, error) {
	if strings.Contains(host, ":") {
		return nil, errors.New("gh only signs in to servers on the usual https port")
	}
	return []adapter.Method{
		{
			ID:    "device",
			Title: "Sign in with your browser",
			Site:  host,
			Argv: []string{
				"gh", "auth", "login",
				"--hostname", host,
				"--web", "--git-protocol", "https", "--skip-ssh-key",
			},
			Detect: func() adapter.Detector {
				return adapter.NewLineDetector(
					adapter.Rule{Pattern: regexp.MustCompile(`one-time code: (?P<code>[A-Z0-9]{4}-[A-Z0-9]{4})`), Kind: adapter.EventCode, Once: true},
					// gh gates the device flow behind an Enter press;
					// answer it so the flow proceeds without the user
					// having to open the terminal (the "browser" it then
					// opens is the session's shim).
					adapter.Rule{Pattern: regexp.MustCompile(`Press Enter to open .* in your browser`), Kind: adapter.EventPrompt, Once: true, Respond: "\r"},
					// gh asks whether to configure the git credential
					// helper before starting the flow; accept the default
					// Yes, which a workspace wants anyway.
					adapter.Rule{Pattern: regexp.MustCompile(`Authenticate Git with your GitHub credentials`), Kind: adapter.EventPrompt, Once: true, Respond: "\r"},
					// Since 2.108 gh asks the same as a list, whose first and
					// recommended entry is that Yes.
					adapter.Rule{Pattern: regexp.MustCompile(`> Set up gh as your Git credential helper`), Kind: adapter.EventPrompt, Once: true, Respond: "\r"},
					adapter.Rule{Pattern: regexp.MustCompile(`(?P<url>https://` + regexp.QuoteMeta(host) + `/login/device[^\s"']*)`), Kind: adapter.EventURL, Once: true},
					adapter.Rule{Pattern: regexp.MustCompile(`Logged in as \S+`), Kind: adapter.EventSuccess, Once: true},
					adapter.Rule{Pattern: regexp.MustCompile(`authorization request was denied|Authentication failed`), Kind: adapter.EventFailure, Once: true},
				)
			},
			Input:   adapter.InputNone,
			Timeout: 15 * time.Minute,
		},
		common.TokenMethod(host, "https://"+host+"/settings/tokens/new?description=hauth&scopes=repo,read:org,gist,workflow",
			`printf %s "$t" | gh auth login --hostname "$1" --git-protocol https --with-token && gh auth setup-git --hostname "$1"`),
	}, nil
}

// Logins reads the servers signed in to in gh's file, which also lists those
// that only have settings. A token in the keyring leaves the name here.
func Logins(data []byte) []common.HostEntry {
	return slices.DeleteFunc(common.HostEntries(data, ""), func(e common.HostEntry) bool {
		return e.Fields["user"] == "" && e.Fields["oauth_token"] == ""
	})
}

func (g *ghAdapter) logins() []common.HostEntry {
	data, _ := os.ReadFile(g.cfg.Abs(".config/gh/hosts.yml"))
	return Logins(data)
}

func (g *ghAdapter) Logins(_ string, content []byte) map[string]string {
	return common.HostLogins(content, "", "oauth_token", func(e common.HostEntry) bool { return e.Fields["user"] != "" })
}

func (g *ghAdapter) SetLogins(_ string, content, from []byte, names []string) []byte {
	return common.SetHosts(content, from, "", names)
}

func (g *ghAdapter) Hosts() []string { return common.HostNames(g.logins()) }

var statusAcctRe = regexp.MustCompile(`account (\S+)|Logged in to \S+ as (\S+)`)

func (g *ghAdapter) Probe(ctx context.Context, cheap bool) (adapter.Status, error) {
	src, detail := source.Resolve(g, g.cfg.Home, g.cfg.StateDir)
	st := adapter.Status{Source: src, Detail: detail, Valid: adapter.ValidityUnknown, CheckedAt: time.Now()}
	if src == adapter.SourceNone {
		return st, nil
	}
	for _, e := range g.logins() {
		st.Hosts = append(st.Hosts, adapter.HostStatus{Host: e.Host, Account: e.Fields["user"]})
	}
	if src == adapter.SourceEnv {
		st.Hosts = []adapter.HostStatus{{Host: DefaultHost}}
	}
	if !cheap {
		g.cfg.CheckHosts(ctx, g.Name(), st.Hosts, statusAcctRe)
		st.Valid = common.Worst(st.Hosts)
	}
	st.Account = common.Accounts(st.Hosts)
	return st, nil
}

func (g *ghAdapter) LogoutHost(ctx context.Context, host string) error {
	err := g.cfg.LogoutHost(ctx, "gh", host)
	if err == nil {
		return nil
	}
	// With several accounts on a server, gh wants to be told which one, and
	// makes another the current one.
	for range 10 {
		logins := g.logins()
		i := slices.IndexFunc(logins, func(e common.HostEntry) bool { return e.Host == host })
		if i < 0 {
			return nil
		}
		user := logins[i].Fields["user"]
		if user == "" || g.cfg.LogoutHost(ctx, "gh", host, "--user", user) != nil {
			break
		}
	}
	return err
}

func (g *ghAdapter) Logout(ctx context.Context, src adapter.Source) error {
	switch src {
	case adapter.SourceEnv:
		return common.EnvManagedError([]string{"GH_TOKEN", "GITHUB_TOKEN"})
	case adapter.SourceNone:
		return nil
	}
	// Provider-side revocation first, while the token is still readable.
	for _, host := range g.Hosts() {
		_ = g.LogoutHost(ctx, host)
	}
	if err := common.RemoveFiles(g.cfg.Home, g.Paths()); err != nil {
		return err
	}
	source.ClearRestored(g.cfg.StateDir, g.Name())
	return nil
}
