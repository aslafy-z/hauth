package main

import (
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/store"
)

func newStoreCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "store",
		Short: "Manage the copy of your sign-ins, for workspaces that start empty",
	}
	cmd.AddCommand(
		newStoreListCmd(f),
		newStoreRestoreCmd(f),
		newStorePushCmd(f),
		newStoreAdoptCmd(f),
		newStoreDeleteCmd(f),
	)
	return cmd
}

func storeEnv(f *rootFlags) (*env, error) {
	e, err := setup(f, nil)
	if err != nil {
		return nil, err
	}
	if e.store == nil {
		return nil, errors.New("no store configured (--store none)")
	}
	return e, nil
}

func newStoreListCmd(f *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the sign-ins in the store and which host holds each",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := storeEnv(f)
			if err != nil {
				return err
			}
			entries, err := e.store.List(cmd.Context(), e.user)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
			fmt.Fprintln(w, "CLI\tREV\tUPDATED\tBY\tLEASE")
			for _, en := range entries {
				lease := ""
				if en.Lease.Live(time.Now()) {
					lease = fmt.Sprintf("%s (until %s)", en.Lease.Holder, en.Lease.ExpiresAt.Local().Format(time.TimeOnly))
				}
				updated := ""
				if !en.UpdatedAt.IsZero() {
					updated = en.UpdatedAt.Local().Format(time.DateTime)
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", en.Harness, en.Rev, updated, en.Instance, lease)
			}
			return w.Flush()
		},
	}
}

func newStoreRestoreCmd(f *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "restore",
		Short: "Put the sign-ins of the store in this home directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := storeEnv(f)
			if err != nil {
				return err
			}
			return e.syncer.RestoreAll(cmd.Context())
		},
	}
}

func newStorePushCmd(f *rootFlags) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "push [cli]",
		Short: "Copy the sign-ins of this host to the store",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := storeEnv(f)
			if err != nil {
				return err
			}
			names := args
			if len(names) == 0 {
				for _, ad := range adapter.All() {
					names = append(names, ad.Name())
				}
			}
			for _, name := range names {
				pushed, err := e.syncer.PushHarness(cmd.Context(), name, force)
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				if pushed {
					fmt.Println("pushed", name)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "store the sign-ins of this host in the place of the stored ones, wherever they come from")
	return cmd
}

func newStoreAdoptCmd(f *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "adopt <cli>",
		Short: "Copy a sign-in made without hauth to the store",
		Long: "Pushes credential files that hauth did not create into the store and\n" +
			"marks them as store-managed on this machine. Adoption is always an\n" +
			"explicit action so a personal token never syncs unnoticed.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := storeEnv(f)
			if err != nil {
				return err
			}
			if err := e.syncer.Adopt(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Println("adopted", args[0])
			return nil
		},
	}
}

func newStoreDeleteCmd(f *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <cli>",
		Short: "Delete a sign-in from the store",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := storeEnv(f)
			if err != nil {
				return err
			}
			if err := e.syncer.DeleteHarness(cmd.Context(), args[0]); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("nothing is stored for %q: `hauth store list` shows what is", args[0])
				}
				return err
			}
			fmt.Println("deleted", args[0])
			return nil
		},
	}
}
