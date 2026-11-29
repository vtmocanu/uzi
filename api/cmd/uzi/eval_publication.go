package main

import (
	"net/http"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func newEvalPublicationCmd(env Env, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{Use: "publication", Short: "Manage repository eval publication policy"}
	cmd.AddCommand(newEvalPublicationPolicyCmd(env, gf, false), newEvalPublicationPolicyCmd(env, gf, true))
	return cmd
}

func newEvalPublicationPolicyCmd(env Env, gf *globalFlags, configure bool) *cobra.Command {
	var repo string
	var policy struct {
		Revision       int64 `json:"revision"`
		DraftPREnabled bool  `json:"draft_pr_enabled"`
	}
	cmd := &cobra.Command{
		Use: "get", Short: "Show the repository publication policy", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := evalUUID(repo, "--repo")
			if err != nil {
				return err
			}
			path := evalPath + "/publication/" + id
			if !configure {
				return requestEval(cmd, env, gf, http.MethodGet, path, nil)
			}
			if !cmd.Flags().Changed("revision") || policy.Revision < 0 || !cmd.Flags().Changed("draft-pr-enabled") {
				return uzicli.Exitf(uzicli.ExitUsage, "configure requires --revision from publication get and --draft-pr-enabled=true|false")
			}
			return requestEval(cmd, env, gf, http.MethodPut, path, policy)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "repository UUID")
	if configure {
		cmd.Use = "configure"
		cmd.Short = "Update the repository publication policy at the supplied revision"
		cmd.Flags().Int64Var(&policy.Revision, "revision", 0, "current policy revision")
		cmd.Flags().BoolVar(&policy.DraftPREnabled, "draft-pr-enabled", true, "enable drafts by default")
	}
	return cmd
}
