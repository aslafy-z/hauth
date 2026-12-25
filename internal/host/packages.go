package host

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/aslafy-z/hauth/internal/adapter/common"
)

// PackagesEnv names the packages of the system that agents need in a container:
// what `apt` adds to one by hand ends with it.
const PackagesEnv = "HAUTH_PACKAGES"

var packageName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)

// missingPackages are those of a list, separated by commas or spaces, that are
// not installed.
func missingPackages(ctx context.Context, run common.Runner, list string) ([]string, error) {
	names := strings.FieldsFunc(list, func(r rune) bool { return strings.ContainsRune(", \t\n", r) })
	for _, name := range names {
		if !packageName.MatchString(name) {
			return nil, fmt.Errorf("%q is not the name of a package", name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	// It fails when it does not know one of them, and still tells the others.
	out, _, _, err := run(ctx, "dpkg-query", append([]string{"-W", "-f", "${db:Status-Status} ${Package}\n"}, names...)...)
	if err != nil {
		return nil, errors.New("this works on Debian and Ubuntu only")
	}
	installed := strings.Split(out, "\n")
	return slices.DeleteFunc(names, func(name string) bool { return slices.Contains(installed, "installed "+name) }), nil
}

// InstallPackages installs what is missing of a list of packages.
func InstallPackages(ctx context.Context, run common.Runner, list string, logf func(string, ...any)) {
	missing, err := missingPackages(ctx, run, list)
	if err != nil {
		logf("packages: %v", err)
		return
	}
	if len(missing) == 0 {
		return
	}
	logf("packages: installing %s", strings.Join(missing, " "))
	// A container that was stopped meanwhile leaves some unpacked only, and apt
	// then refuses to work.
	_, _, _, _ = run(ctx, "sudo", "-n", "env", "DEBIAN_FRONTEND=noninteractive", "dpkg", "--configure", "-a")
	// An agent may be using apt too: wait for it.
	apt := []string{"-n", "env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "-q", "-y", "-o", "DPkg::Lock::Timeout=600"}
	for _, args := range [][]string{{"-o", "APT::Update::Error-Mode=any", "update"}, append([]string{"install", "--fix-broken", "--no-install-recommends"}, missing...)} {
		_, stderr, code, err := run(ctx, "sudo", slices.Concat(apt, args)...)
		if err == nil && code != 0 {
			err = errors.New(aptError(stderr))
		}
		if err != nil {
			logf("packages: not installed: %v", err)
			return
		}
	}
	logf("packages: installed")
}

// aptError is the first thing that went wrong, without the warnings before it.
func aptError(stderr string) string {
	for line := range strings.Lines(stderr) {
		if e, ok := strings.CutPrefix(strings.TrimSpace(line), "E: "); ok {
			return e
		}
	}
	return strings.TrimSpace(stderr)
}
