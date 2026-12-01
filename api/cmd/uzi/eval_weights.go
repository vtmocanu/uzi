package main

import (
	"net/http"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func newEvalWeightsCmd(env Env, gf *globalFlags) *cobra.Command {
	weights := &cobra.Command{Use: "weights", Short: "Manage your comparison weights"}
	var quality, cost, activeTime string
	set := &cobra.Command{
		Use:   "set",
		Short: "Save quality, cost and active-time weights (0–100 each, up to two decimal places)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if quality == "" || cost == "" || activeTime == "" {
				return uzicli.Exitf(uzicli.ExitUsage, "provide all three eval comparison weights")
			}
			req := apitypes.EvalWeightRequest{
				Quality: apitypes.EvalWeightNumber(quality), Cost: apitypes.EvalWeightNumber(cost), ActiveTime: apitypes.EvalWeightNumber(activeTime),
			}
			_, err := evalRequest(cmd.Context(), env, gf, http.MethodPut, evalPath+"/weights", req, false)
			if err != nil {
				return err
			}
			if gf.json {
				return env.printer(gf).JSON(struct {
					Saved bool `json:"saved"`
				}{Saved: true})
			}
			env.printer(gf).Printf("Saved eval comparison weights\n")
			return nil
		},
	}
	set.Flags().StringVar(&quality, "quality", "", "quality weight")
	set.Flags().StringVar(&cost, "cost", "", "cost weight")
	set.Flags().StringVar(&activeTime, "active-time", "", "active-time weight")
	for _, name := range []string{"quality", "cost", "active-time"} {
		_ = set.MarkFlagRequired(name)
	}
	weights.AddCommand(set)
	return weights
}
