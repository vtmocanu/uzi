package main

import (
	"github.com/spf13/cobra"
)

// newEnvCmd is `uzi env`: the user-level run variables every repo of the caller inherits
// (PRD #4416 M4). Read-only by design, like `uzi repo env`: variables are written in the web
// UI, where a secret's value is typed once and never shown again.
func newEnvCmd(env Env, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "env",
		Short: "Inspect your user-level run variables",
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List your user-level run variables, inherited by every repo (secret values are never shown)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			out, err := c.ListMyEnv(cmd.Context())
			if err != nil {
				return err
			}
			return printRunEnvList(env, gf, out)
		},
	}
	cmd.AddCommand(list)
	return cmd
}
