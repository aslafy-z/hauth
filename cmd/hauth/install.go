package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/installer"
)

func newInstallCmd(f *rootFlags) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "install [cli...]",
		Short: "Install Claude Code, Codex and the others",
		Long: "Installs the CLIs you name, or every missing one, into ~/.local/bin: from\n" +
			"their published binaries, or with their official install script.",
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := setup(f, nil)
			if err != nil {
				return err
			}
			todo := args
			if len(todo) == 0 {
				for _, ad := range adapter.All() {
					name := ad.Name()
					if installer.Known(name) && (force || !installer.Installed(name)) {
						todo = append(todo, name)
					}
				}
			} else {
				kept := todo[:0]
				for _, name := range todo {
					if !installer.Known(name) {
						return fmt.Errorf("hauth cannot install %q, only: %s", name, strings.Join(installer.Names(), ", "))
					}
					if !force && installer.Installed(name) {
						fmt.Fprintf(cmd.OutOrStdout(), "%s already installed\n", name)
						continue
					}
					kept = append(kept, name)
				}
				todo = kept
			}
			if len(todo) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "nothing to install")
				return nil
			}
			logf := func(format string, args ...any) {
				fmt.Fprintf(cmd.OutOrStdout(), format+"\n", args...)
			}
			return installer.InstallAll(cmd.Context(), e.home, todo, force, logf)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "reinstall even when the CLI is already present")
	return cmd
}
