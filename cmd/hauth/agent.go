package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/app"
	"github.com/aslafy-z/hauth/internal/host"
	"github.com/aslafy-z/hauth/internal/installer"
	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/version"
)

func newAgentCmd(f *rootFlags) *cobra.Command {
	var (
		listen   string
		noUI     bool
		origins  string
		install  string
		packages string
		owner    string
		local    bool
		updates  bool
	)
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Serve the page and keep agents up; `hauth setup` runs it for you",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Getpid() == 1 {
				// A container has nobody else to collect orphaned processes.
				return remote.RunAsInit(os.Args)
			}
			logf := log.New(os.Stderr, "", log.LstdFlags).Printf
			home, err := nameUser("/etc/passwd", os.Getuid(), os.Getgid(), func(home string) bool {
				return os.Getenv("HOME") != home || remote.OnVolume(home) // somebody chose it
			})
			if err != nil {
				logf("%v", err)
			}
			if home != "" {
				if err := errors.Join(os.Setenv("HOME", home), os.Setenv("USER", containerUser)); err != nil {
					return err
				}
			}
			e, err := setup(f, logf)
			if err != nil {
				return err
			}
			if err := writable(e.home); err != nil {
				return err
			}
			if err := remote.UseAuthors(e.home); err != nil {
				logf("who makes commits: %v", err)
			}
			remotes, err := newRemoteManager(e.home)
			switch {
			case noUI:
				remotes, err = remoteManager(e.home, func() error { return nil }) // no page, nothing to open
			case owner != "":
				remotes, err = remoteManager(e.home, func() error {
					return errors.New("agents could open the page, which asks for its owner and not for an access key")
				})
			}
			if err != nil {
				return err
			}
			var latest func(context.Context) (string, error)
			if updates && version.IsRelease(version.Version) {
				latest = version.Latest
			}
			a := app.New(app.Config{
				User:     e.user,
				Instance: e.instance,
				Home:     e.home,
				StateDir: e.stateDir,
				Syncer:   e.syncer,
				Shared:   e.shared,
				Remotes:  remotes,
				Logf:     logf,
				Latest:   latest,
				Ready:    func() { sdNotify("READY=1") },
			})
			keyFile := ""
			if owner == "" && !noUI {
				keyFile = kiosk.KeyFile(e.home)
				loopback, err := kiosk.IsLoopback(listen)
				if err != nil {
					return err
				}
				if !loopback {
					key, created, err := kiosk.EnsureKey(keyFile)
					if err != nil {
						logf("the page stays closed: %v", err) // the agents still run
					} else if created {
						logf("open the page: %s (from another device, put the address of this machine for localhost)", kiosk.Link(listen, "localhost", key))
					}
				}
				if _, err := os.Stat(keyFile); err == nil {
					logf("the page asks for its access key: `hauth link` prints the link that opens it")
				}
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), stopSignals()...)
			defer stop()
			if install != "" {
				// Installation must not delay the kiosk: logins for
				// already-present CLIs work while the rest download.
				go installHarnesses(ctx, e.home, install, logf)
			}
			go host.InstallPackages(ctx, common.ExecRunner, packages, logf)
			// Signals stay caught until the agents are stopped: a second one
			// would leave them running with nobody to look after them.
			work, end := context.WithCancel(ctx)
			defer end()
			if remotes.Unkept() {
				logf("sign-ins, agents and projects are lost with this container; to keep them, run it with a volume: -v hauth:%s", e.home)
			}
			agentsDone := remotes.Supervise(work, logf)
			err = a.RunAgent(work, kiosk.Options{
				Listen:         listen,
				KeyFile:        keyFile,
				AllowedOrigins: splitOrigins(origins),
				Owner:          owner,
				LocalOnly:      local,
			}, noUI)
			end()
			<-agentsDone
			return err
		},
	}
	cmd.Flags().StringVar(&listen, "listen", envOr("HAUTH_LISTEN", kiosk.DefaultListen), "address of the page; outside loopback, it asks for the access key that 'hauth link' prints")
	cmd.Flags().BoolVar(&noUI, "no-ui", false, "run without the page")
	cmd.Flags().StringVar(&origins, "allowed-origins", os.Getenv("HAUTH_ALLOWED_ORIGINS"), "extra allowed origins, comma separated")
	cmd.Flags().StringVar(&install, "install", os.Getenv("HAUTH_INSTALL"), "CLIs to install at start, comma separated, or \"all\"")
	cmd.Flags().StringVar(&packages, "packages", os.Getenv(host.PackagesEnv), "Debian packages that agents need, comma separated; for a container")
	cmd.Flags().StringVar(&owner, "owner", os.Getenv("HAUTH_OWNER"), "Tailscale login allowed to open the page through tailscale serve")
	cmd.Flags().BoolVar(&local, "local-only", os.Getenv("HAUTH_LOCAL_ONLY") == "true", "refuse requests that do not come through localhost or an allowed origin")
	cmd.Flags().BoolVar(&updates, "check-updates", os.Getenv("HAUTH_CHECK_UPDATES") != "false", "ask GitHub once a day whether a newer hauth is out, to say so on the page")
	return cmd
}

// stopSignals are those that stop hauth after its agents. Without systemd, the
// ones it does not catch would leave them running alone: a terminal that
// closes, or a log that nobody reads any more.
func stopSignals() []os.Signal {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) // only fails the write
	if signal.Ignored(syscall.SIGHUP) {
		return []os.Signal{os.Interrupt, syscall.SIGTERM} // started with nohup
	}
	return []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
}

// writable refuses a home directory that hauth cannot keep its data in, such as
// a folder mounted in a container that belongs to somebody else. Other failures
// can pass, a full disk for example.
func writable(home string) error {
	dir := filepath.Join(home, ".local", "share", "hauth")
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		var f *os.File
		if f, err = os.CreateTemp(dir, ".writable-*"); err == nil {
			return errors.Join(f.Close(), os.Remove(f.Name()))
		}
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("hauth cannot save anything: %w. %s", err, whoseHome(home, dir))
	case errors.Is(err, syscall.EROFS):
		return fmt.Errorf("hauth cannot save anything: %w. In a container, mount a volume on %s", err, home)
	}
	return nil
}

// whoseHome says how to make a home directory writable, where hauth cannot
// save in dir.
func whoseHome(home, dir string) string {
	var st syscall.Stat_t
	for syscall.Stat(dir, &st) != nil && dir != home {
		dir = filepath.Dir(dir)
	}
	uid, gid := os.Getuid(), os.Getgid()
	switch keep := remote.KeepID(); {
	case int(st.Uid) == uid && st.Mode&0o300 != 0o300:
		return fmt.Sprintf("To allow it: chmod u+rwx %s", dir)
	case int(st.Uid) == uid:
		return fmt.Sprintf("%s belongs to hauth's user, so something else refuses. With SELinux, mount it with :Z, as in -v <folder>:%s:Z", dir, home)
	case st.Uid == 0 && keep != "":
		return fmt.Sprintf("%s is yours and not hauth's: start the container with %s", dir, keep)
	case st.Uid == 0, st.Uid == remote.Unmapped:
		return fmt.Sprintf("%s has to belong to hauth's user: sudo chown %s <folder>, on the machine it is mounted from if this is a container", home, remote.OnMachine())
	case remote.IsStarter():
		return fmt.Sprintf("%s has files of the user %d. To hand them over, end its mount with :U once, as in -v hauth:%s:U", home, st.Uid, home)
	case dir != home:
		return fmt.Sprintf("%s belongs to the user %d, and hauth runs as %d: as root, chown -R %d:%d %s", dir, st.Uid, uid, uid, gid, home)
	}
	return fmt.Sprintf("%s belongs to the user %d, and hauth runs as %d. In a container, run it as its owner: --user %d:%d", home, st.Uid, uid, st.Uid, st.Gid)
}

// installHarnesses resolves the --install flag value and installs the
// missing CLIs in the background.
func installHarnesses(ctx context.Context, home, spec string, logf func(string, ...any)) {
	var names []string
	if spec == "all" {
		for _, ad := range adapter.All() {
			if installer.Known(ad.Name()) && !installer.Installed(ad.Name()) {
				names = append(names, ad.Name())
			}
		}
	} else {
		for _, name := range splitOrigins(spec) { // same csv splitting rules
			if !installer.Known(name) {
				logf("install: hauth cannot install %q, only: %s", name, strings.Join(installer.Names(), ", "))
				continue
			}
			if installer.Installed(name) {
				logf("install: %s already installed", name)
				continue
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		logf("install: nothing to do")
		return
	}
	if err := installer.InstallAll(ctx, home, names, false, logf); err != nil {
		logf("install: %v", err)
	}
}
