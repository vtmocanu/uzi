package main

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func newEvalPublicationCmd(env Env, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{Use: "publication", Short: "Manage eval draft publication"}
	cmd.AddCommand(newEvalPublicationPolicyCmd(env, gf, false), newEvalPublicationPolicyCmd(env, gf, true))
	cmd.AddCommand(&cobra.Command{
		Use: "verify-cleanup <publication-id>", Short: "Verify cleanup and release publication custody", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := evalUUID(args[0], "publication-id")
			if err != nil {
				return err
			}
			return requestEval(cmd, env, gf, http.MethodPost, evalPath+"/publication/verify-cleanup/"+id, nil)
		},
	})
	return cmd
}

type evalExpectedCheck struct {
	AppID int64  `json:"app_id"`
	Name  string `json:"name"`
}

func newEvalPublicationPolicyCmd(env Env, gf *globalFlags, configure bool) *cobra.Command {
	var repo string
	var checkFlags []string
	var policy struct {
		Revision       int64                `json:"revision"`
		DraftPREnabled bool                 `json:"draft_pr_enabled"`
		ExpectedChecks *[]evalExpectedCheck `json:"expected_checks,omitempty"`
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
			if cmd.Flags().Changed("check") {
				checks, err := parseEvalCheckFlags(checkFlags)
				if err != nil {
					return err
				}
				policy.ExpectedChecks = &checks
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
		cmd.Flags().StringArrayVar(&checkFlags, "check", nil, "expected check as APP_ID:NAME (repeat to replace the list, use --check= to clear)")
	}
	return cmd
}

func parseEvalCheckFlags(flags []string) ([]evalExpectedCheck, error) {
	checks := make([]evalExpectedCheck, 0, len(flags))
	if len(flags) == 1 && flags[0] == "" {
		return checks, nil
	}
	for _, flag := range flags {
		id, name, found := strings.Cut(flag, ":")
		appID, err := strconv.ParseInt(id, 10, 64)
		if !found || err != nil || appID <= 0 || name == "" {
			return nil, uzicli.Exitf(uzicli.ExitUsage, "--check requires APP_ID:NAME with a positive app ID")
		}
		checks = append(checks, evalExpectedCheck{AppID: appID, Name: name})
	}
	return checks, nil
}
