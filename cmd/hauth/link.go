package main

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/kiosk"
)

func newLinkCmd(f *rootFlags) *cobra.Command {
	var (
		at    string
		renew bool
	)
	cmd := &cobra.Command{
		Use:   "link",
		Short: "Print the link that opens the page from another device",
		Long: "A page that listens outside this host (`hauth setup --listen 0.0.0.0:43117`)\n" +
			"only opens with its access key. This prints the link that carries it: who\n" +
			"has the link can run commands here.\n\n" +
			"With --new, a page on 127.0.0.1 asks for a key too, as one shown by a proxy\n" +
			"should: hauth link --new --at https://hauth.example.com",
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
			if owner := envOr("HAUTH_OWNER", h.Owner()); owner != "" {
				return fmt.Errorf("the page asks for no key: it checks the Tailscale login of %s. `hauth setup --listen 0.0.0.0:43117` has it take a key", owner)
			}
			listen := envOr("HAUTH_LISTEN", h.Listen())
			file := kiosk.KeyFile(e.home)
			key, err := kiosk.ReadKey(file)
			if renew {
				key, err = kiosk.NewKey(file)
			}
			if errors.Is(err, fs.ErrNotExist) {
				if local, err := kiosk.IsLoopback(listen); err == nil && !local {
					return errors.New("the access key is lost: `hauth link --new` makes one")
				}
				return errors.New("the page asks for no key: only this host reaches it. `hauth setup --listen 0.0.0.0:43117` opens it to other devices with a key, and `hauth link --new` makes one for a page behind a proxy")
			}
			if err != nil {
				return err
			}
			if at == "" {
				at = listen
			}
			here := h.Address(cmd.Context())
			fmt.Fprintln(cmd.OutOrStdout(), kiosk.Link(at, here, key))
			return nil
		},
	}
	cmd.Flags().StringVar(&at, "at", "", "address that opens the page: host:port, or https:// and the name a proxy gives it (default: where it listens)")
	cmd.Flags().BoolVar(&renew, "new", false, "make a new key: the link before and the browsers it opened stop working")
	return cmd
}
