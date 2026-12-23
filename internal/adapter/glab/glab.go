// Package glab adapts the GitLab CLI. Credentials live in its configuration
// file, next to its settings; device flow is the default login, and an access
// token the way in for servers that do not offer it.
package glab

import (
	"context"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/source"
)

// DefaultHost is GitLab's own site.
const DefaultHost = "gitlab.com"

const configPath = ".config/glab-cli/config.yml"

type glabAdapter struct {
	cfg common.Config
}

// New returns the glab adapter.
func New(cfg common.Config) adapter.Adapter {
	return &glabAdapter{cfg: cfg.Complete()}
}

func (g *glabAdapter) Name() string            { return "glab" }
func (g *glabAdapter) Paths() []string         { return []string{configPath} }
func (g *glabAdapter) IdentityPaths() []string { return g.Paths() }
func (g *glabAdapter) DefaultHost() string     { return DefaultHost }

func (g *glabAdapter) EnvAuth() []adapter.EnvAuthSpec {
	return []adapter.EnvAuthSpec{
		{Var: "GITLAB_TOKEN", Kind: adapter.LongLivedToken},
		{Var: "GITLAB_ACCESS_TOKEN", Kind: adapter.LongLivedToken},
		{Var: "OAUTH_TOKEN", Kind: adapter.LongLivedToken},
	}
}

func (g *glabAdapter) EnvOverridesFiles() bool { return true }

// Refresh is rotating: the browser sign-in gives a token of two hours, which
// glab replaces by itself with one that works only once.
func (g *glabAdapter) Refresh() adapter.RefreshPolicy { return adapter.RefreshRotating }

func (g *glabAdapter) Methods() []adapter.Method {
	methods, _ := g.MethodsFor(DefaultHost)
	return methods
}

func (g *glabAdapter) MethodsFor(host string) ([]adapter.Method, error) {
	return []adapter.Method{
		{
			ID:    "device",
			Title: "Sign in with your browser",
			Site:  host,
			Argv: []string{
				"glab", "auth", "login", "--device",
				"--hostname", host, "--api-protocol", "https", "--git-protocol", "https",
				"--setup-git-credential-helper",
			},
			// Its questions all have an answer above, or a default.
			Env: map[string]string{"GLAB_NO_PROMPT": "true"},
			Detect: func() adapter.Detector {
				return adapter.NewLineDetector(
					adapter.Rule{Pattern: regexp.MustCompile(`one-time code: (?P<code>[A-Za-z0-9-]{6,})`), Kind: adapter.EventCode, Once: true},
					adapter.Rule{Pattern: regexp.MustCompile(`to authorize: (?P<url>https://[^\s"']+)`), Kind: adapter.EventURL, Once: true},
					adapter.Rule{Pattern: regexp.MustCompile(`Logged in as \S+`), Kind: adapter.EventSuccess, Once: true},
				)
			},
			Input:   adapter.InputNone,
			Timeout: 15 * time.Minute,
		},
		// glab stores any token it is given, so it is tried first.
		common.TokenMethod(host, "https://"+host+"/-/user_settings/personal_access_tokens?name=hauth&scopes=api,write_repository",
			`GITLAB_HOST="$1" GITLAB_TOKEN="$t" glab api user >/dev/null || exit 1
printf %s "$t" | glab auth login --hostname "$1" --api-protocol https --git-protocol https --setup-git-credential-helper --stdin`),
	}, nil
}

// Logins reads the servers signed in to in glab's file, which also lists
// those that only have settings.
func Logins(data []byte) []common.HostEntry {
	var out []common.HostEntry
	for _, e := range common.HostEntries(data, "hosts") {
		inKeyring := e.Fields["use_keyring"] == "true" && e.Fields["user"] != ""
		if e.Fields["token"] != "" || inKeyring {
			out = append(out, e)
		}
	}
	return out
}

func (g *glabAdapter) logins() []common.HostEntry {
	data, _ := os.ReadFile(g.cfg.Abs(configPath))
	return Logins(data)
}

func (g *glabAdapter) Hosts() []string { return common.HostNames(g.logins()) }

// FilterFile keeps a file without any token out of the store: there is no
// login, or it is in this machine's keyring.
func (g *glabAdapter) FilterFile(_ string, content []byte) ([]byte, bool) {
	return content, slices.ContainsFunc(Logins(content), func(e common.HostEntry) bool { return e.Fields["token"] != "" })
}

var statusAcctRe = regexp.MustCompile(`Logged in to \S+ as (\S+)`)

func (g *glabAdapter) Probe(ctx context.Context, cheap bool) (adapter.Status, error) {
	src, detail := source.Resolve(g, g.cfg.Home, g.cfg.StateDir)
	st := adapter.Status{Source: src, Detail: detail, Valid: adapter.ValidityUnknown, CheckedAt: time.Now()}
	if src == adapter.SourceNone {
		return st, nil
	}
	for _, e := range g.logins() {
		st.Hosts = append(st.Hosts, adapter.HostStatus{Host: e.Host, Account: e.Fields["user"]})
	}
	if src == adapter.SourceEnv {
		host := DefaultHost
		if h, err := adapter.CleanHost(os.Getenv("GITLAB_HOST")); err == nil {
			host = h
		}
		st.Hosts = []adapter.HostStatus{{Host: host}}
	}
	if !cheap {
		common.CheckHosts(ctx, st.Hosts, func(ctx context.Context, h *adapter.HostStatus) {
			stdout, stderr, code, err := g.cfg.Run(ctx, "glab", "auth", "status", "--hostname", h.Host)
			if err != nil || ctx.Err() != nil {
				return // glab is not installed, or the server does not answer
			}
			h.Valid = adapter.ValidityInvalid
			if code == 0 {
				h.Valid = adapter.ValidityValid
				if m := statusAcctRe.FindStringSubmatch(stdout + stderr); m != nil {
					h.Account = m[1]
				}
			}
		})
		st.Valid = common.Worst(st.Hosts)
	}
	st.Account = common.Accounts(st.Hosts)
	return st, nil
}

func (g *glabAdapter) LogoutHost(ctx context.Context, host string) error {
	return g.cfg.LogoutHost(ctx, "glab", host)
}

func (g *glabAdapter) Logout(ctx context.Context, src adapter.Source) error {
	switch src {
	case adapter.SourceEnv:
		return common.EnvManagedError(adapter.EnvVars(g))
	case adapter.SourceNone:
		return nil
	}
	for _, host := range g.Hosts() {
		_, _, _, _ = g.cfg.Run(ctx, "glab", "auth", "logout", "--hostname", host)
	}
	// The file also holds settings, which are lost only if glab could not do
	// its part.
	if len(g.Hosts()) > 0 {
		if err := common.RemoveFiles(g.cfg.Home, g.Paths()); err != nil {
			return err
		}
	}
	source.ClearRestored(g.cfg.StateDir, g.Name())
	return nil
}
