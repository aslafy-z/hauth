package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/host"
)

func absFromCwd(p string) (string, error) { return filepath.Abs(p) }

func newHost(home string) (*host.Host, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate hauth binary: %w", err)
	}
	remotes, err := newRemoteManager(home)
	if err != nil {
		return nil, err
	}
	return host.New(host.Config{Home: home, Self: self, UID: os.Getuid(), Remotes: remotes}), nil
}

func newSetupCmd(f *rootFlags) *cobra.Command {
	var (
		owner, user, listen string
		podman, updates     bool
	)
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Start hauth now and at every boot",
		Long: "Makes hauth and its agents start at boot as systemd user services of\n" +
			"the current user, or on a Mac when that user logs in. Credentials stay\n" +
			"where each CLI keeps them: the store is off. Safe to run again.\n\n" +
			"With --as, run by root (an install script, cloud-init), it first\n" +
			"prepares that user.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			h, err := newHost(e.home)
			if err != nil {
				return err
			}
			check := os.Getenv("HAUTH_CHECK_UPDATES")
			if cmd.Flags().Changed("check-updates") {
				check = strconv.FormatBool(updates)
			}
			if user != "" {
				return h.Provision(cmd.Context(), user, owner, listen, check, podman, cmd.OutOrStdout())
			}
			notes, err := h.Setup(cmd.Context(), owner, listen, check)
			if err != nil {
				return err
			}
			for _, n := range notes {
				fmt.Fprintln(cmd.OutOrStdout(), n)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&owner, "owner", os.Getenv("HAUTH_OWNER"), "Tailscale login allowed to open the page, e.g. you@example.com; \"none\" drops the one there was")
	cmd.Flags().StringVar(&listen, "listen", "", "address and port of the page, e.g. 0.0.0.0:43117 to open it from your network with an access key")
	cmd.Flags().BoolVar(&updates, "check-updates", true, "ask GitHub once a day whether a newer hauth is out, to say so on the page; what was chosen last stays")
	cmd.Flags().StringVar(&user, "as", "", "as root: create this user if needed and set hauth up for it")
	cmd.Flags().BoolVar(&podman, "podman", false, "with --as: also install Podman, for sandboxes")
	return cmd
}

func newDoctorCmd(f *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check this host and say how to fix what is wrong",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			h, err := newHost(e.home)
			if err != nil {
				return err
			}
			failed := false
			for _, c := range h.Doctor(cmd.Context()) {
				fmt.Fprintf(cmd.OutOrStdout(), "%-4s  %s: %s\n", c.Level, c.Name, c.Detail)
				if c.Fix != "" {
					fmt.Fprintf(cmd.OutOrStdout(), "      fix: %s\n", c.Fix)
				}
				failed = failed || c.Level == host.Fail
			}
			if failed {
				return errors.New("some checks failed")
			}
			return nil
		},
	}
}
