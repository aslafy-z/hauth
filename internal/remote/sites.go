package remote

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"

	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/gh"
	"github.com/aslafy-z/hauth/internal/adapter/glab"
)

// Site is a server that holds repositories, with who is signed in to it: a
// GitHub or a GitLab, the vendor's own or one run by others.
type Site struct {
	CLI     string `json:"cli"` // "gh" or "glab"
	Host    string `json:"host"`
	Account string `json:"account,omitempty"`
	SSH     string `json:"-"` // its server for ssh, when that is another one
}

// SignIn chooses a site to sign in to, and how. Without a host it is the
// vendor's own, without a method the usual one.
type SignIn struct {
	CLI    string `json:"cli"`
	Host   string `json:"host"`
	Method string `json:"method"`
}

// siteCLIs are the CLIs that sign in to sites, with where they write it.
var siteCLIs = []struct {
	name, file string
	logins     func([]byte) []common.HostEntry
}{
	{"gh", ".config/gh/hosts.yml", gh.Logins},
	{"glab", ".config/glab-cli/config.yml", glab.Logins},
}

func isSiteCLI(name string) bool {
	for _, c := range siteCLIs {
		if c.name == name {
			return true
		}
	}
	return false
}

// sitesIn reads the sites a home directory is signed in to.
func sitesIn(home string) []Site {
	sites := []Site{}
	for _, c := range siteCLIs {
		data, err := readSmall(filepath.Join(home, filepath.FromSlash(c.file)))
		if err != nil {
			continue
		}
		for _, e := range c.logins(data) {
			sites = append(sites, Site{CLI: c.name, Host: e.Host, Account: e.Fields["user"], SSH: e.Fields["ssh_host"]})
		}
	}
	return sites
}

// Sites are those this host is signed in to, by a file or the environment.
func (m *Manager) Sites() []Site {
	sites := sitesIn(m.cfg.Home)
	add := func(cli, host string) {
		if !slices.ContainsFunc(sites, func(s Site) bool { return s.Host == host }) {
			sites = append(sites, Site{CLI: cli, Host: host})
		}
	}
	if cmp.Or(os.Getenv("GH_TOKEN"), os.Getenv("GITHUB_TOKEN")) != "" {
		add("gh", gh.DefaultHost)
	}
	if cmp.Or(os.Getenv("GITLAB_TOKEN"), os.Getenv("GITLAB_ACCESS_TOKEN"), os.Getenv("OAUTH_TOKEN")) != "" {
		// glab would give this token to any server it is asked about.
		sites = slices.DeleteFunc(sites, func(s Site) bool { return s.CLI == "glab" })
		if host := glab.EnvHost(m.cfg.Home); host != "" {
			add("glab", host)
		}
	}
	return sites
}
