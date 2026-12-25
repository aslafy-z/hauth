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
	"github.com/aslafy-z/hauth/internal/version"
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
		Short:         "Run coding agents on this host and reach them from your phone",
		Version:       version.String(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := cmd.PersistentFlags()
	pf.StringVar(&f.user, "user", envOr("HAUTH_USER", os.Getenv("USER")), "whose sign-ins the store holds")
	pf.StringVar(&f.instance, "instance", os.Getenv("HAUTH_INSTANCE"), "name of this host in the store (default user@hostname)")
	pf.StringVar(&f.storeKind, "store", envOr("HAUTH_STORE", "file"), "where to keep a copy of the sign-ins: file or none")
	pf.StringVar(&f.storePath, "store-path", os.Getenv("HAUTH_STORE_PATH"), "folder of that copy (default ~/.local/share/hauth/store)")
	pf.StringVar(&f.stateDir, "state-dir", os.Getenv("HAUTH_STATE_DIR"), "folder where hauth notes what it restored (default ~/.local/state/hauth)")

	cmd.SetVersionTemplate("{{.Version}}\n")
	cmd.SetUsageTemplate(strings.Replace(cmd.UsageTemplate(),
		"Global Flags:\n{{.InheritedFlags.FlagUsages | trimTrailingWhitespaces}}",
		"The flags of every command: hauth --help", 1))
	for _, g := range []struct {
		title string
		cmds  []*cobra.Command
	}{
		{"This host:", []*cobra.Command{newSetupCmd(f), newLinkCmd(f), newDoctorCmd(f), newAgentCmd(f)}},
		{"Agents:", []*cobra.Command{newRemoteCmd(f), newAlertsCmd(f)}},
		{"CLIs and their sign-ins:", []*cobra.Command{newInstallCmd(f), newLoginCmd(f), newLogoutCmd(f), newStatusCmd(f), newStoreCmd(f)}},
	} {
		cmd.AddGroup(&cobra.Group{ID: g.title, Title: g.title})
		for _, c := range g.cmds {
			c.GroupID = g.title
			cmd.AddCommand(c)
		}
	}
	cmd.AddCommand(newVersionCmd())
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
	shared   bool           // other machines may use the store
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
		return nil, fmt.Errorf("this system has no user with the id %d: run hauth as one it knows (in a container, without --read-only or --user), or say who with HAUTH_USER and HOME", os.Getuid())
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
		e.shared = filestore.Shared(root, home)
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
