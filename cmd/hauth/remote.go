package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/mcp"
	"github.com/aslafy-z/hauth/internal/remote"
)

func newRemoteManager(home string) (*remote.Manager, error) {
	return remoteManager(home, func() error {
		_, err := kiosk.ReadKey(kiosk.KeyFile(home))
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("agents could open the page, which has no access key: `hauth link --new` gives it one")
		}
		return err
	})
}

// remoteManager takes what says whether agents are kept out of the page.
func remoteManager(home string, pageLocked func() error) (*remote.Manager, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate hauth binary: %w", err)
	}
	return remote.New(remote.Config{Home: home, Self: self, PageLocked: pageLocked}), nil
}

func newRemoteCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "Run agents that you reach from the Claude or Codex app",
		Long: "Runs `claude remote-control`, `codex remote-control` and `opencode serve`\n" +
			"as systemd user services, restarted when they exit and started at boot,\n" +
			"so the agents on this host stay reachable from the vendors' own apps.\n" +
			"Without systemd, `hauth agent` runs them for as long as it runs itself.",
		Example: "  hauth remote add claude ~/projects/shop\n" +
			"  hauth remote list\n" +
			"  hauth remote logs shop",
		SuggestFor: []string{"agents", "list", "ls", "add", "logs", "start", "stop", "restart", "remove"},
	}
	manager := func() (*remote.Manager, error) {
		e, err := setup(f, nil)
		if err != nil {
			return nil, err
		}
		return newRemoteManager(e.home)
	}

	var asJSON bool
	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "Show every agent and its state",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager()
			if err != nil {
				return err
			}
			remotes, err := m.List(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				if remotes == nil {
					remotes = []remote.Remote{}
				}
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(remotes)
			}
			if len(remotes) == 0 {
				fmt.Fprintln(out, "no agents yet: hauth remote add claude <folder>")
				return nil
			}
			home, _ := homeDir()
			w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tSTATE\tNAME\tFOLDER\tLAST OUTPUT")
			for _, r := range remotes {
				last := r.Why
				state := string(r.State)
				switch {
				case r.Stopping:
					state = "stopping"
				case r.NeedsLogin:
					state, last = "needs sign-in", "hauth remote login "+r.ID
				case r.AsksConsent:
					state, last = "needs your yes", "hauth remote connect "+r.ID
				case r.State == remote.StateStopped:
					last = "hauth remote start " + r.ID
				case r.Offline:
					state, last = "reconnecting", r.Link
				case r.Link != "":
					last = r.Link
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.ID, state, cut(r.Name, 30), tilde(home, r.Dir), last)
			}
			return w.Flush()
		},
	}
	list.Flags().BoolVar(&asJSON, "json", false, "output JSON")

	var (
		spec remote.Spec
		yes  bool
	)
	add := &cobra.Command{
		Use:   "add <claude|codex|opencode> [folder or repository URL]",
		Short: "Start an agent now and at every boot",
		Long: "Claude serves one project folder per agent; an https:// repository is\n" +
			"cloned into ~/projects first. Codex and opencode serve\n" +
			"the whole host and take no folder. Adding the same one again updates it.",
		Example: "  hauth remote add claude ~/projects/shop\n" +
			"  hauth remote add claude https://github.com/you/shop --in container --access full\n" +
			"  hauth remote add codex",
		Args: func(_ *cobra.Command, args []string) error {
			switch {
			case len(args) == 0:
				return errors.New("add which agent? hauth remote add claude <folder>, codex or opencode")
			case len(args) > 2:
				return fmt.Errorf("one folder at a time, and %q is one more", args[2])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := manager()
			if err != nil {
				return err
			}
			s := spec
			s.Harness = args[0]
			if len(args) == 2 {
				s.Dir = args[1]
				if !strings.HasPrefix(s.Dir, "~/") && !remote.IsAddress(s.Dir) {
					// The shell user means a path relative to where they are.
					if abs, err := absFromCwd(s.Dir); err == nil {
						s.Dir = abs
					}
				}
			}
			if s.Place == remote.PlaceKubernetes {
				if err := s.FindKubectl(m.Home()); err != nil {
					return err
				}
			}
			if s, err = m.Resolve(s); err != nil {
				return err
			}
			if s.Harness == "claude" && !yes {
				out := cmd.OutOrStdout()
				if _, err := os.Stat(s.Dir); errors.Is(err, os.ErrNotExist) && s.Place != remote.PlaceKubernetes {
					fmt.Fprintf(out, "%s does not exist: it will be created.\n", s.Dir)
				}
				fmt.Fprintf(out, "Claude will trust %s: the hooks and settings in that folder will run without asking.\nYou will be able to use it from your claude.ai account (Remote Control).\n", s.Dir)
				if s.Access == remote.AccessFull && s.Place == remote.PlaceHost {
					fmt.Fprintln(out, "With full access on this host, it can do everything your user can, without asking.")
				}
				fmt.Fprint(out, "Continue? [y/N] ")
				answer, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
					return errors.New("nothing changed")
				}
			}
			// An interrupted change starts the previous agent again on its way
			// out. A second Ctrl-C ends hauth at once.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			context.AfterFunc(ctx, stop)
			id, err := m.Add(ctx, s, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			if fix := remote.ReadOnly(s.Dir); fix != "" && s.Place != remote.PlaceKubernetes {
				fmt.Fprintf(cmd.OutOrStdout(), "It can change nothing in %s. To let it: %s\n", s.Dir, fix)
			}
			if m.Stopped(cmd.Context(), id) {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is saved, and stays stopped. To start it: hauth remote start %s\n", id, id)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s started. State: hauth remote list. Connect a phone: hauth remote connect %s\n", id, id)
			return nil
		},
	}
	add.Flags().StringVar(&spec.Name, "name", "", "name shown on the phone (default: the folder's name)")
	add.Flags().StringVar(&spec.URL, "url", "", "opencode only: address the phone uses to reach it")
	add.Flags().StringVar(&spec.Place, "in", remote.PlaceHost, "where it runs: host, container (rootless Podman, sees only the folder), microvm (same, with its own kernel), fence (sees only the folder, without Podman or systemd) or kubernetes")
	add.Flags().StringVar(&spec.Access, "access", remote.AccessAsk, "what it may do: ask (it asks you first) or full (it never asks)")
	add.Flags().StringVar(&spec.Repo, "repo", "", "repository to clone when the folder is empty")
	add.Flags().StringVar(&spec.Image, "image", "", "container image to use instead of hauth's own")
	add.Flags().BoolVar(&spec.StartsAgents, "can-start-agents", false, "let it start others on your projects, with its own rights at most (container only)")
	add.Flags().StringVar(&spec.Parent, "parent", "", "the agent that asked for this one")
	_ = add.Flags().MarkHidden("parent")
	add.Flags().StringVar(&spec.Context, "context", "", "kubernetes only: kubectl context of the cluster")
	add.Flags().StringVar(&spec.Namespace, "namespace", "", "kubernetes only: existing namespace (default \"default\")")
	add.Flags().StringVar(&spec.Runtime, "runtime-class", "", "kubernetes only: runtime class, e.g. gvisor or kata")
	add.Flags().BoolVarP(&yes, "yes", "y", false, "trust the folder and allow Remote Control without asking")

	byID := func(use, short string, run func(ctx context.Context, m *remote.Manager, id string) error) *cobra.Command {
		return &cobra.Command{
			Use:   use + " <name or id>",
			Short: short,
			Args:  cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				m, err := manager()
				if err != nil {
					return err
				}
				id, err := m.Find(strings.Join(args, ""))
				if err != nil {
					return err
				}
				return run(cmd.Context(), m, id)
			},
		}
	}

	force := false
	remove := byID("remove", "Stop an agent and forget it; the project is untouched", func(ctx context.Context, m *remote.Manager, id string) error {
		err := m.Remove(ctx, id, force)
		if _, kept := errors.AsType[*remote.LeftError](err); kept && !force {
			err = fmt.Errorf("%w (to forget it anyway: hauth remote remove --force %s)", err, id)
		}
		return said(id, "removed", err)
	})
	remove.Aliases = []string{"rm"}
	remove.Flags().BoolVar(&force, "force", false, "forget it even if its container or pod cannot be removed")

	var to remote.SignIn
	login := byID("login", "Sign in to the CLI used by sandboxes, or to GitHub or GitLab for them", func(ctx context.Context, m *remote.Manager, id string) error {
		am, err := m.Login(id, to)
		if err := runMethod(ctx, am, err); err != nil || to.CLI != "" {
			return err
		}
		return m.Wake(ctx, func(r remote.Remote) bool { return r.SharesLogin() || r.ID == id })
	})
	login.Flags().StringVar(&to.CLI, "with", "", "gh for GitHub, glab for GitLab")
	signInFlags(login, &to)

	var from remote.SignIn
	logout := byID("logout", "Sign the sandboxes out of their CLI, or of GitHub or GitLab", func(ctx context.Context, m *remote.Manager, id string) error {
		am, err := m.Logout(id, from)
		if err != nil {
			return err
		}
		if err := runMethod(ctx, am, nil); err != nil {
			return m.NotLoggedOut(id, err)
		}
		fmt.Printf("signed out of %s\n", cmp.Or(from.Host, from.CLI, "claude"))
		return m.LoggedOut(ctx, id, from)
	})
	logout.Flags().StringVar(&from.CLI, "with", "", "gh for GitHub, glab for GitLab")
	logout.Flags().StringVar(&from.Host, "host", "", "GitHub Enterprise or GitLab Self-Managed server")

	cmd.AddCommand(list, add,
		byID("stop", "Stop an agent until you start it again", func(ctx context.Context, m *remote.Manager, id string) error {
			return said(id, "stopped", m.Stop(ctx, id))
		}),
		byID("start", "Start a stopped agent", func(ctx context.Context, m *remote.Manager, id string) error {
			return said(id, "started", m.Start(ctx, id))
		}),
		byID("restart", "Restart an agent", func(ctx context.Context, m *remote.Manager, id string) error {
			return said(id, "restarted", m.Restart(ctx, id))
		}),
		remove,
		byID("logs", "Print the last output of an agent", func(ctx context.Context, m *remote.Manager, id string) error {
			lines, err := m.Logs(ctx, id, 100)
			for _, line := range lines {
				fmt.Println(line)
			}
			return err
		}),
		byID("connect", "Pair a phone, or answer Claude's one-time confirmation", func(ctx context.Context, m *remote.Manager, id string) error {
			am, err := m.Connect(id)
			return runMethod(ctx, am, err)
		}),
		login,
		logout,
		byID("update", "Update Claude, then restart this agent if it ran an older one", func(ctx context.Context, m *remote.Manager, id string) error {
			am, err := m.Update(id)
			if err := runMethod(ctx, am, err); err != nil {
				return err
			}
			known, err := m.CatchUp(ctx, id)
			if err == nil && !known {
				fmt.Printf("To move this agent to a new version: hauth remote restart %s\n", id)
			}
			return err
		}),
		byID("shell", "Open a terminal in a sandbox", func(ctx context.Context, m *remote.Manager, id string) error {
			am, err := m.Shell(ctx, id)
			return runMethod(ctx, am, err)
		}),
		newServeCmd(f),
		newInsideCmd(f, "login-inside", "Sign in to a CLI (used inside containers)", (*remote.Manager).ServeLogin),
		newInsideCmd(f, "logout-inside", "Sign out of a CLI (used inside containers)", (*remote.Manager).ServeLogout),
		newQuietlyCmd(),
		newSetAuthorsCmd(manager),
		newFencedCmd(manager),
		newAskCmd(),
		newWatchCmd(manager),
		newEnsureCmd(manager),
		&cobra.Command{
			Use:   "containerfile",
			Short: "Print the Containerfile of the sandbox image, to publish it for a cluster",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, err := fmt.Fprint(cmd.OutOrStdout(), remote.Containerfile())
				return err
			},
		},
		newHoldCodexCmd(),
	)
	return onlyCommands(cmd)
}

// said tells what was done to which agent, since a name can stand for its id.
func said(id, what string, err error) error {
	if err == nil {
		fmt.Printf("%s %s\n", id, what)
	}
	return err
}

// onlyCommands has a command that does nothing alone refuse what is not one of
// its own.
func onlyCommands(cmd *cobra.Command) *cobra.Command {
	cmd.DisableFlagsInUseLine = true
	cmd.Args = cobra.ArbitraryArgs
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return cmd.Help()
		}
		var names []string
		for _, c := range cmd.Commands() {
			if c.IsAvailableCommand() {
				names = append(names, c.Name())
			}
		}
		return fmt.Errorf("%s has no command %q, only: %s", cmd.CommandPath(), args[0], strings.Join(names, ", "))
	}
	return cmd
}

// runMethod runs an interactive command in the user's own terminal.
func runMethod(ctx context.Context, am adapter.Method, err error) error {
	if err != nil {
		return err
	}
	c := exec.CommandContext(ctx, am.Argv[0], am.Argv[1:]...)
	c.Dir = am.Cwd
	c.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(am.Unset, name)
	})
	for k, v := range am.Env {
		c.Env = append(c.Env, k+"="+v)
	}
	if am.Untrusted {
		return runApart(c)
	}
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

func newServeCmd(f *rootFlags) *cobra.Command {
	var (
		s  remote.Spec
		as remote.ServeAs
	)
	cmd := &cobra.Command{
		Use:    "serve <harness>",
		Short:  "Run a remote in the foreground (used inside containers)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			m, err := newRemoteManager(e.home)
			if err != nil {
				return err
			}
			s.Harness = args[0]
			return m.Serve(cmd.Context(), s, as, cmd.OutOrStdout(), func(format string, args ...any) {
				fmt.Fprintf(cmd.OutOrStdout(), format+"\n", args...)
			})
		},
	}
	cmd.Flags().StringVar(&s.Dir, "dir", "", "project folder")
	cmd.Flags().StringVar(&s.Name, "name", "", "name shown on the phone")
	cmd.Flags().StringVar(&s.Access, "access", remote.AccessAsk, "ask or full")
	cmd.Flags().StringVar(&s.Repo, "repo", "", "repository to clone into an empty folder")
	cmd.Flags().BoolVar(&s.StartsAgents, "can-start-agents", false, "offer it hauth's tools")
	cmd.Flags().BoolVar(&as.Pod, "keep", false, "stay up and try again when the server ends")
	cmd.Flags().BoolVar(&as.Beside, "beside", false, "leave what belongs to the agent's own server alone")
	return cmd
}

func newQuietlyCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "quietly -- <command>...",
		Short:  "Run a server without the repeats of its status (used by units)",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			useAuthors()
			return remote.ServeQuietly(args)
		},
	}
}

// useAuthors is for the servers that a unit starts. They run without it too.
func useAuthors() {
	home, err := os.UserHomeDir()
	if err == nil {
		err = remote.UseAuthors(home)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "who makes commits:", err)
	}
}

func newSetAuthorsCmd(manager func() (*remote.Manager, error)) *cobra.Command {
	return &cobra.Command{
		Use:    "set-authors",
		Short:  "Have git make commits as the accounts signed in to (used in sandboxes)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := manager()
			if err != nil {
				return err
			}
			if _, err = m.SetAuthors(cmd.Context()); err != nil {
				return fmt.Errorf("who makes commits: %w", err)
			}
			return nil
		},
	}
}

func newFencedCmd(manager func() (*remote.Manager, error)) *cobra.Command {
	tmp := ""
	cmd := &cobra.Command{
		Use:    "fenced <id> -- <command>...",
		Short:  "Run a command kept to the folder of an agent (used by hauth agent)",
		Hidden: true,
		Args:   cobra.MinimumNArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			m, err := manager()
			if err != nil {
				return err
			}
			if tmp != "" {
				return m.EnterFence(args[0], tmp, args[1:])
			}
			err = m.HoldFence(args[0], args[1:])
			if code, ended := err.(remote.ExitCode); ended {
				os.Exit(int(code)) // the command has said why
			}
			return err
		},
	}
	cmd.Flags().StringVar(&tmp, "inside", "", "become the command, with this folder for its temporary files")
	return cmd
}

func newAskCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "ask",
		Short:  "Pass an agent's requests to hauth (used inside containers)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return mcp.Bridge(cmd.Context(), os.Stdin, os.Stdout, func(ctx context.Context) (net.Conn, error) {
				// hauth may be restarting, or not have seen this agent yet.
				ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				for {
					var d net.Dialer
					conn, err := d.DialContext(ctx, "unix", remote.DoorPath)
					if err == nil {
						return conn, nil
					}
					select {
					case <-ctx.Done():
						return nil, err
					case <-time.After(500 * time.Millisecond):
					}
				}
			})
		},
	}
}

func newInsideCmd(f *rootFlags, use, short string, run func(*remote.Manager, context.Context, remote.SignIn, func(string, ...any)) error) *cobra.Command {
	var to remote.SignIn
	cmd := &cobra.Command{
		Use:    use + " <cli>",
		Short:  short,
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			m, err := newRemoteManager(e.home)
			if err != nil {
				return err
			}
			to.CLI = args[0]
			return run(m, cmd.Context(), to, func(format string, args ...any) {
				fmt.Fprintf(cmd.OutOrStdout(), format+"\n", args...)
			})
		},
	}
	signInFlags(cmd, &to)
	return cmd
}

func signInFlags(cmd *cobra.Command, to *remote.SignIn) {
	cmd.Flags().StringVar(&to.Host, "host", "", "GitHub Enterprise or GitLab Self-Managed server")
	cmd.Flags().StringVar(&to.Method, "method", "", "login method id (default: the first one)")
}

func newHoldCodexCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "hold-codex",
		Short:  "Run the codex daemon in the foreground (used by its service)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			useAuthors()
			return remote.HoldCodex(ctx, func(ctx context.Context, args ...string) (int, error) {
				c := exec.CommandContext(ctx, "codex", args...)
				if args[len(args)-1] == "start" {
					c.Stdout, c.Stderr = os.Stdout, os.Stderr
				}
				err := c.Run()
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					return ee.ExitCode(), nil
				}
				return 0, err
			}, 0)
		},
	}
}

func newEnsureCmd(manager func() (*remote.Manager, error)) *cobra.Command {
	return &cobra.Command{
		Use:    "ensure <id>",
		Short:  "Create a sandbox's container again if it is gone (used by its service)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := manager()
			if err != nil {
				return err
			}
			return m.EnsureContainer(cmd.Context(), args[0], cmd.OutOrStdout())
		},
	}
}

func newWatchCmd(manager func() (*remote.Manager, error)) *cobra.Command {
	return &cobra.Command{
		Use:    "watch <id>",
		Short:  "Follow a remote that runs in a cluster (used by its service)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := manager()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return m.Watch(ctx, args[0], sdNotify, cmd.OutOrStdout())
		},
	}
}

// cut keeps a column narrow.
func cut(s string, most int) string {
	if r := []rune(s); len(r) > most {
		return string(r[:most-1]) + "…"
	}
	return s
}

// tilde writes a folder the short way that a shell takes.
func tilde(home, dir string) string {
	if rest, ok := strings.CutPrefix(dir, home+"/"); ok && home != "" {
		return "~/" + rest
	}
	return dir
}

// sdNotify sends a state to systemd; it does nothing outside a unit.
func sdNotify(state string) {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	conn, err := net.Dial("unixgram", addr)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte(state))
}
