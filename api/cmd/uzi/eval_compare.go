package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/termsafe"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func newEvalCompareCmd(env Env, gf *globalFlags) *cobra.Command {
	var fingerprint string
	cmd := &cobra.Command{
		Use:   "compare <eval>... | --fingerprint <fp>",
		Short: "Compare matching configurations across evals",
		RunE: func(cmd *cobra.Command, args []string) error {
			query, err := evalCompareQuery(args, fingerprint, cmd.Flags().Changed("fingerprint"))
			if err != nil {
				return err
			}
			body, err := evalRequest(cmd.Context(), env, gf, http.MethodGet, evalPath+"/compare?"+query.Encode(), nil, false)
			if err != nil {
				return err
			}
			if !json.Valid(body) {
				return uzicli.Exitf(uzicli.ExitGeneric, "malformed eval comparison response")
			}
			printer := env.printer(gf)
			if gf.json {
				return printer.JSON(json.RawMessage(body))
			}
			return renderEvalComparison(printer, body)
		},
	}
	cmd.Flags().StringVar(&fingerprint, "fingerprint", "", "find matching evals by configuration fingerprint")
	return cmd
}

func evalCompareQuery(args []string, fingerprint string, hasFingerprint bool) (url.Values, error) {
	query := make(url.Values)
	if hasFingerprint {
		_, err := hex.DecodeString(fingerprint)
		if len(args) != 0 || len(fingerprint) != 64 || err != nil {
			return nil, uzicli.Exitf(uzicli.ExitUsage, "provide one SHA-256 fingerprint without eval IDs")
		}
		query.Set("fingerprint", strings.ToLower(fingerprint))
		return query, nil
	}
	if len(args) == 0 || len(args) > 50 {
		return nil, uzicli.Exitf(uzicli.ExitUsage, "provide 1 to 50 eval IDs or --fingerprint")
	}
	ids := make([]string, 0, len(args))
	seen := make(map[string]bool, len(args))
	for _, arg := range args {
		id, err := evalUUID(arg, "eval ID")
		if err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	query.Set("ids", strings.Join(ids, ","))
	return query, nil
}

func renderEvalComparison(p *uzicli.Printer, body []byte) error {
	var view evalsvc.Comparison
	if err := json.Unmarshal(body, &view); err != nil {
		return uzicli.Exitf(uzicli.ExitGeneric, "malformed eval comparison response")
	}
	if view.Fingerprint != "" {
		p.Printf("Fingerprint %s\n", termsafe.CellText(view.Fingerprint))
	}
	for _, candidate := range view.Candidates {
		if candidate.Fingerprint == "" {
			continue
		}
		p.Printf("%s  %d/%d passes", termsafe.CellText(candidate.Label), candidate.Passes, candidate.N)
		if candidate.PassInterval != nil && candidate.PassRate != nil {
			p.Printf(" (%.1f%%, 95%% Wilson %.1f%% to %.1f%%)", *candidate.PassRate*100,
				candidate.PassInterval.Lower*100, candidate.PassInterval.Upper*100)
		}
		p.Printf(", %d ungraded, %d pending\n", candidate.Ungraded, candidate.Pending)
		for _, id := range candidate.InfrastructureFailures {
			p.Printf("  Infrastructure failure %s\n", id)
		}
		for _, trial := range candidate.StoppedTrials {
			p.Printf("  Stopped trial %s  %s\n", trial.ID, termsafe.CellText(trial.Reason))
		}
		for _, id := range candidate.QualityExcludedTrials {
			p.Printf("  Quality excluded %s\n", id)
		}
	}
	if view.PassRateDifferenceStatus != "" {
		p.Printf("Pass-rate difference  %s\n", termsafe.CellText(view.PassRateDifferenceStatus))
	}
	for _, item := range []struct {
		name   string
		metric evalsvc.ComparisonMetric
	}{
		{"Quality", view.Quality}, {"Cost (USD)", view.CostUSD}, {"Active time (ms)", view.ActiveMS},
	} {
		metric := item.metric
		difference := ""
		if metric.Mean != nil {
			difference = fmt.Sprintf(", mean difference %.4g", *metric.Mean)
			a, b := termsafe.CellText(view.Candidates[0].Label), termsafe.CellText(view.Candidates[1].Label)
			if a != "" && b != "" {
				difference = fmt.Sprintf(", mean difference (%s minus %s) %.4g", a, b, *metric.Mean)
			}
		}
		if metric.Interval != nil {
			difference += fmt.Sprintf(", 95%% bootstrap %.4g to %.4g", metric.Interval.Lower, metric.Interval.Upper)
		}
		decision := termsafe.CellText(metric.Status)
		if metric.BetterCandidate != "" {
			decision = "better candidate " + termsafe.CellText(metric.BetterCandidate)
		}
		if decision != "" {
			p.Printf("%s  %s (%d paired issues%s)\n", item.name, decision, metric.N, difference)
		}
	}
	for _, excluded := range view.ExcludedEvals {
		p.Printf("Excluded eval %s  %s\n", excluded.EvalID, termsafe.CellText(excluded.Reason))
	}
	return nil
}
