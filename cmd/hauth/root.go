package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/all"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/installer"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store"
	filestore "github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

type rootFlags struct {
	user      string
	instance  string
	storeKind string
	storePath string
	stateDir  string
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func newRootCmd() *cobra.Command {
	f := &rootFlags{}
	cmd := &cobra.Command{
		Use:           "hauth",
		Short:         "Sign in and remote control for AI coding CLIs on hosts without a browser",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := cmd.PersistentFlags()
	pf.StringVar(&f.user, "user", envOr("HAUTH_USER", os.Getenv("USER")), "store identity of the human user")
	pf.StringVar(&f.instance, "instance", os.Getenv("HAUTH_INSTANCE"), "identity of this workspace (default user@hostname)")
	pf.StringVar(&f.storeKind, "store", envOr("HAUTH_STORE", "file"), "store backend: file or none")
	pf.StringVar(&f.storePath, "store-path", os.Getenv("HAUTH_STORE_PATH"), "file store root (default ~/.local/share/hauth/store)")
	pf.StringVar(&f.stateDir, "state-dir", os.Getenv("HAUTH_STATE_DIR"), "restored-state directory (default ~/.local/state/hauth)")

	cmd.AddCommand(newAgentCmd(f), newLoginCmd(f), newStatusCmd(f), newStoreCmd(f), newInstallCmd(f),
		newSetupCmd(f), newDoctorCmd(f), newRemoteCmd(f), newAlertsCmd(f), newLinkCmd(f), newVersionCmd())
	return cmd
}

type env struct {
	flags    *rootFlags
	user     string
	instance string
	home     string
	stateDir string
	store    store.Store    // nil when --store none
	syncer   *syncer.Syncer // nil when store is nil
}

// setup resolves identity and paths, registers adapters, and builds the
// store and syncer. Every subcommand starts here.
func setup(f *rootFlags, logf func(string, ...any)) (*env, error) {
	home, err := homeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home: %w", err)
	}
	if err := installer.UsePath(home); err != nil {
		return nil, fmt.Errorf("find the CLIs: %w", err)
	}
	e := &env{flags: f, user: f.user, instance: f.instance, home: home, stateDir: f.stateDir}
	if e.user == "" {
		// Containers and services often have no USER.
		if u, err := user.Current(); err == nil {
			e.user = u.Username
		}
	}
	if e.user == "" {
		return nil, fmt.Errorf("no user identity: set --user or HAUTH_USER")
	}
	if e.instance == "" {
		host, _ := os.Hostname()
		e.instance = e.user + "@" + host
	}
	if e.stateDir == "" {
		e.stateDir = source.StateDir()
	}

	cfg := common.Config{Home: home, StateDir: e.stateDir}
	registerAdapters(cfg)

	switch f.storeKind {
	case "none":
	case "file":
		root := f.storePath
		if root == "" {
			root = filepath.Join(home, ".local", "share", "hauth", "store")
		}
		e.store = filestore.New(root)
	default:
		return nil, fmt.Errorf("unknown store backend %q", f.storeKind)
	}
	if e.store != nil {
		e.syncer = syncer.New(syncer.Config{
			Store:    e.store,
			User:     e.user,
			Instance: e.instance,
			Home:     home,
			StateDir: e.stateDir,
			Logf:     logf,
		})
	}
	return e, nil
}

var adaptersRegistered bool

func registerAdapters(cfg common.Config) {
	if adaptersRegistered {
		return
	}
	adaptersRegistered = true
	all.Register(cfg)
	if os.Getenv("HAUTH_ENABLE_FAKE") == "1" {
		cli := os.Getenv("HAUTH_FAKE_CLI")
		if cli == "" {
			cli, _ = exec.LookPath("fakecli")
		}
		if cli != "" {
			adapter.Register(fake.New(cfg, cli))
		}
	}
}

func splitOrigins(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// homeDir works without HOME too, which cloud-init does not set.
func homeDir() (string, error) {
	if home, err := os.UserHomeDir(); err == nil {
		return home, nil
	}
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}
