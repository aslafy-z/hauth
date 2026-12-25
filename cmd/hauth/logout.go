package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/app"
	"github.com/aslafy-z/hauth/internal/source"
)

func newLogoutCmd(f *rootFlags) *cobra.Command {
	var host string
	cmd := &cobra.Command{
		Use:   "logout <cli>",
		Short: "Sign out of a CLI, here and in the store",
		Long: "Ends the login with the CLI, removes its file here, and takes it out of the\n" +
			"store if hauth keeps it there: no other workspace puts it back.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				return fmt.Errorf("sign out of which CLI? One of %s", names())
			}
			harness := args[0]
			ad, ok := adapter.Get(harness)
			if !ok {
				return fmt.Errorf("no CLI is named %q, only: %s", harness, names())
			}
			from := harness
			var hosts []string
			if h, ok := ad.(adapter.Hosted); ok {
				hosts = h.Hosts()
			}
			switch src, _ := source.Resolve(ad, e.home, e.stateDir); {
			case host != "":
				from = host
			case src == adapter.SourceNone:
				return fmt.Errorf("%s is not signed in", harness)
			case len(hosts) > 1 && src != adapter.SourceEnv:
				return fmt.Errorf("%s is signed in to %s: name one with --host", harness, strings.Join(hosts, ", "))
			}
			agents, err := newRemoteManager(e.home)
			if err != nil {
				return err
			}
			a := app.New(app.Config{User: e.user, Instance: e.instance, Home: e.home, StateDir: e.stateDir, Syncer: e.syncer, Remotes: agents})
			if host != "" {
				err = a.LogoutHost(cmd.Context(), harness, host)
			} else {
				err = a.Logout(cmd.Context(), harness)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "signed out of %s\n", from)
			return nil
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "server to sign out of, for a CLI that is signed in to several")
	return cmd
}
