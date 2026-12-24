package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/session"
	"github.com/aslafy-z/hauth/internal/source"
)

func newLoginCmd(f *rootFlags) *cobra.Command {
	var (
		method  string
		host    string
		noStore bool
	)
	cmd := &cobra.Command{
		Use:   "login <cli>",
		Short: "Sign in to a CLI from this terminal, without a browser here",
		Long: "Prints the link to open on any device and the code to type there. Paste\n" +
			"what the site gives back here. The sign-in is copied to the store, if\n" +
			"there is one, unless --no-store is set.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				return fmt.Errorf("sign in to which CLI? One of %s", names())
			}
			harness := args[0]
			ad, ok := adapter.Get(harness)
			if !ok {
				return fmt.Errorf("no CLI is named %q, only: %s", harness, names())
			}
			m, err := adapter.FindMethod(ad, host, method)
			if err != nil {
				return err
			}
			return runTerminalLogin(cmd.Context(), e, harness, m, noStore, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&method, "method", "", "way to sign in (default: the first of that CLI)")
	cmd.Flags().StringVar(&host, "host", "", "GitHub Enterprise (gh) or GitLab Self-Managed (glab) server")
	cmd.Flags().BoolVar(&noStore, "no-store", false, "do not copy the sign-in to the store")
	return cmd
}

// names lists the CLIs that hauth can sign in to.
func names() string {
	var list []string
	for _, ad := range adapter.All() {
		list = append(list, ad.Name())
	}
	return strings.Join(list, ", ")
}

// lockedWriter serializes writes: session output and detection events reach
// the terminal from different goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func runTerminalLogin(ctx context.Context, e *env, harness string, m adapter.Method, noStore bool, in io.Reader, rawOut io.Writer) error {
	out := &lockedWriter{w: rawOut}
	opts := session.Options{
		Home:     e.home,
		StateDir: e.stateDir,
		OnEvent: func(ev adapter.Event) {
			switch ev.Kind {
			case adapter.EventURL:
				fmt.Fprintf(out, "\n==> Open: %s\n", ev.URL)
			case adapter.EventCode:
				fmt.Fprintf(out, "\n==> Code: %s\n", ev.Code)
			case adapter.EventPrompt:
				fmt.Fprintf(out, "\n==> Waiting for input (type it here and press Enter)\n")
			}
		},
		OnOutput: func(p []byte) { _, _ = out.Write(p) },
	}
	if a, ok := adapter.Get(harness); ok {
		// Tokens that another machine keeps fresh are not this one's to renew.
		held := true
		if e.syncer != nil && !noStore {
			held, _, _ = e.syncer.Leases().EnsureHolder(ctx, harness)
		}
		if held {
			adapter.RenewOthers(ctx, a, m.Site)
		}
	}
	s, err := session.Start(ctx, harness, m, opts)
	if err != nil {
		return err
	}
	go func() {
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			if err := s.SendLine(scanner.Text()); err != nil {
				return
			}
		}
	}()
	<-s.Done()
	state, code := s.State()
	switch state {
	case session.StateSucceeded:
		fmt.Fprintln(out, "\nlogin succeeded")
	case session.StateCanceled:
		return fmt.Errorf("login canceled")
	default:
		return fmt.Errorf("login failed (exit %d)", code)
	}
	if e.syncer != nil && !noStore {
		if err := e.syncer.Adopt(context.WithoutCancel(ctx), harness); err != nil {
			return fmt.Errorf("login succeeded but store push failed: %w", err)
		}
		said := "credentials pushed to the store"
		if a, ok := adapter.Get(harness); ok {
			if src, _ := source.Resolve(a, e.home, e.stateDir); src == adapter.SourceFileExternal {
				said = "this login stays on this machine: its file has no token to share"
			}
		}
		fmt.Fprintln(out, said)
	}
	return nil
}
