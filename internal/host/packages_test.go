package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestInstallPackages(t *testing.T) {
	const update, install = "sudo -n env DEBIAN_FRONTEND=noninteractive apt-get -q -y -o DPkg::Lock::Timeout=600 -o APT::Update::Error-Mode=any update", "sudo -n env DEBIAN_FRONTEND=noninteractive apt-get -q -y -o DPkg::Lock::Timeout=600 install --fix-broken --no-install-recommends "
	for name, tc := range map[string]struct {
		list      string
		fails     string // the command that fails
		noDpkg    bool
		runs      []string
		lastWords string
	}{
		"nothing asked":     {},
		"all there":         {list: "git"},
		"some missing":      {list: "git, nodejs\nnpm", runs: []string{update, install + "nodejs npm"}, lastWords: "packages: installed"},
		"removed, not gone": {list: "nano", runs: []string{update, install + "nano"}, lastWords: "packages: installed"},
		"no network":        {list: "nodejs", fails: "update", runs: []string{update}, lastWords: "packages: not installed: update"},
		"unknown":           {list: "nodejsx", fails: "install", runs: []string{update, install + "nodejsx"}, lastWords: "packages: not installed: install"},
		"an option":         {list: "git,--allow-downgrades", lastWords: `packages: "--allow-downgrades" is not the name of a package`},
		"another system":    {list: "nodejs", noDpkg: true, lastWords: "packages: this works on Debian and Ubuntu only"},
	} {
		var runs []string
		finished := false
		run := func(_ context.Context, name string, args ...string) (string, string, int, error) {
			if name == "dpkg-query" {
				if tc.noDpkg {
					return "", "", -1, errors.New("not found")
				}
				return "installed git\nconfig-files nano\n", "no packages found", 1, nil
			}
			if slices.Contains(args, "dpkg") {
				if len(runs) != 0 {
					t.Errorf("%s: finished after %q what was cut short", name, runs)
				}
				finished = true
				return "", "", 1, nil // whatever it says
			}
			runs = append(runs, name+" "+strings.Join(args, " "))
			if tc.fails != "" && slices.Contains(args, tc.fails) {
				return "", "sudo: unable to resolve host\nE: " + tc.fails + "\nE: more\n", 100, nil
			}
			return "", "", 0, nil
		}
		last := ""
		InstallPackages(t.Context(), run, tc.list, func(f string, a ...any) { last = fmt.Sprintf(f, a...) })
		if !slices.Equal(runs, tc.runs) || last != tc.lastWords || finished != (len(runs) > 0) {
			t.Errorf("%s: ran %q, and said %q", name, runs, last)
		}
	}
}
