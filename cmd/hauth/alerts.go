package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/alert"
)

func newAlertsCmd(f *rootFlags) *cobra.Command {
	var off bool
	cmd := &cobra.Command{
		Use:   "alerts [address]",
		Short: "Write to your phone when an agent needs you",
		Long: "Sends a short message when an agent waits for a sign-in, keeps failing, or\n" +
			"ends a long setup. The address is a topic of an ntfy server, such as\n" +
			"https://ntfy.sh/<a name nobody can guess>, or anything that takes a POST.\n" +
			"A first message proves that it works.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			alerts := alert.New(e.home)
			switch {
			case off && len(args) > 0:
				return errors.New("give an address or --off, not both")
			case off:
				err = alerts.Set(cmd.Context(), "")
			case len(args) > 0:
				err = alerts.Set(cmd.Context(), args[0])
			}
			if err != nil {
				return err
			}
			state := "off"
			if to := alerts.Address(); to != "" {
				state = "on, to " + to
			}
			fmt.Fprintln(cmd.OutOrStdout(), "alerts are "+state)
			return nil
		},
	}
	cmd.Flags().BoolVar(&off, "off", false, "stop writing")
	return cmd
}
