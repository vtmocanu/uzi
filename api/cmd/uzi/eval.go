package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

const evalPath = "/api/evals"

type evalCandidateRequest struct {
	Label      string `json:"label"`
	Harness    string `json:"harness"`
	Model      string `json:"model"`
	Effort     string `json:"effort,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
	Trials     int    `json:"trials"`
}

type evalReviewerRequest struct {
	Harness    string `json:"harness,omitempty"`
	Model      string `json:"model"`
	Effort     string `json:"effort,omitempty"`
	ProviderID string `json:"provider,omitempty"`
}

type evalCreateRequest struct {
	Publish           string                 `json:"publish,omitempty"`
	RepoID            string                 `json:"repo_id"`
	IssueIID          int64                  `json:"issue_iid"`
	BaseSHA           string                 `json:"base_sha,omitempty"`
	IdempotencyKey    string                 `json:"idempotency_key"`
	SpendThresholdUSD *float64               `json:"spend_threshold_usd,omitempty"`
	Candidates        []evalCandidateRequest `json:"candidates"`
	LeadReviewer      *evalReviewerRequest   `json:"lead_reviewer,omitempty"`
	CrossReviewer     *evalReviewerRequest   `json:"cross_reviewer,omitempty"`
	// Paired is omitted when false so a sequential create stays valid against an
	// older server that rejects unknown fields.
	Paired bool `json:"paired,omitempty"`
	// TrialWallSeconds nil means the server default; an older server rejects the
	// field, so it is sent only when --trial-wall is given.
	TrialWallSeconds *int64 `json:"trial_wall_seconds,omitempty"`
}

type evalConfirmRequest struct {
	Revision               int32 `json:"revision"`
	ConfirmGrading         bool  `json:"confirm_grading,omitempty"`
	ConfirmPairwiseGrading bool  `json:"confirm_pairwise_grading,omitempty"`
	ConfirmCrossGrading    bool  `json:"confirm_cross_grading,omitempty"`
}

func newEvalCmd(env Env, gf *globalFlags) *cobra.Command {
	eval := &cobra.Command{Use: "eval", Short: "Evaluate a run configuration on an open issue"}
	eval.AddCommand(newEvalCreateCmd(env, gf), newEvalConfirmCmd(env, gf), newEvalGetCmd(env, gf), newEvalPatchCmd(env, gf),
		newEvalListCmd(env, gf), newEvalHoldoutCmd(env, gf), newEvalPublicationCmd(env, gf), newEvalCompareCmd(env, gf), newEvalWeightsCmd(env, gf),
		newEvalExtendCmd(env, gf),
		newEvalActionCmd(env, gf, "report", "Report trials and candidate outcomes", http.MethodGet, "/report"),
		newEvalActionCmd(env, gf, "cancel", "Stop this eval or revoke its draft publication", http.MethodPost, "/cancel"),
		newEvalActionCmd(env, gf, "delete", "Delete a draft or finished eval", http.MethodDelete, ""))
	return eval
}

func newEvalCreateCmd(env Env, gf *globalFlags) *cobra.Command {
	var req evalCreateRequest
	var specs, efforts, providers []string
	var trials int
	var threshold float64
	var reviewerSpec, reviewerEffort, reviewerProvider string
	var crossModel, crossEffort, crossProvider string
	var noCross bool
	var trialWall time.Duration
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create an eval draft for review before confirming",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req := req
			if cmd.Flags().Changed("trial-wall") {
				if trialWall <= 0 || trialWall%time.Second != 0 {
					return uzicli.Exitf(uzicli.ExitUsage, "--trial-wall must be a positive whole number of seconds, e.g. 5h")
				}
				seconds := int64(trialWall / time.Second)
				req.TrialWallSeconds = &seconds
			}
			if cmd.Flags().Changed("publish") && req.Publish != "local" && req.Publish != "draft-pr" {
				return uzicli.Exitf(uzicli.ExitUsage, "--publish must be local or draft-pr")
			}
			if cmd.Flags().Changed("lead-reviewer") {
				harness, model, ok := strings.Cut(reviewerSpec, ":")
				harness, model = strings.TrimSpace(harness), strings.TrimSpace(model)
				if !ok || harness == "" || model == "" {
					return uzicli.Exitf(uzicli.ExitUsage, "--lead-reviewer requires harness:model")
				}
				req.LeadReviewer = &evalReviewerRequest{Harness: harness, Model: model, Effort: reviewerEffort}
			} else if cmd.Flags().Changed("lead-reviewer-effort") || cmd.Flags().Changed("lead-reviewer-provider") {
				return uzicli.Exitf(uzicli.ExitUsage, "lead reviewer overrides require --lead-reviewer")
			}
			if cmd.Flags().Changed("cross-reviewer") {
				crossModel := strings.TrimSpace(crossModel)
				if noCross || req.LeadReviewer == nil || crossModel == "" {
					return uzicli.Exitf(uzicli.ExitUsage, "--cross-reviewer requires a model, --lead-reviewer, and no --no-cross-reviewer")
				}
				req.CrossReviewer = &evalReviewerRequest{Model: crossModel, Effort: crossEffort}
			} else if cmd.Flags().Changed("cross-reviewer-effort") || cmd.Flags().Changed("cross-reviewer-provider") {
				return uzicli.Exitf(uzicli.ExitUsage, "cross reviewer overrides require --cross-reviewer")
			}
			if err := req.prepare(specs, efforts, providers, trials, cmd.Flags().Changed("spend-threshold"), threshold); err != nil {
				return err
			}
			for _, reviewer := range []struct {
				request *evalReviewerRequest
				value   string
				flag    string
			}{
				{req.LeadReviewer, reviewerProvider, "lead-reviewer-provider"},
				{req.CrossReviewer, crossProvider, "cross-reviewer-provider"},
			} {
				if !cmd.Flags().Changed(reviewer.flag) {
					continue
				}
				id, err := resolveEvalReviewerProvider(cmd, env, gf, reviewer.value)
				if err != nil {
					return err
				}
				reviewer.request.ProviderID = id
			}
			return requestEval(cmd, env, gf, http.MethodPost, evalPath, req)
		},
	}
	f := cmd.Flags()
	f.StringVar(&req.RepoID, "repo", "", "repository UUID")
	f.Int64Var(&req.IssueIID, "issue", 0, "open issue number")
	f.StringVar(&req.Publish, "publish", "", "publication mode (local or draft-pr)")
	f.StringVar(&req.BaseSHA, "base", "", "base commit SHA (defaults to the default branch head)")
	f.StringArrayVar(&specs, "candidate", nil, "candidate as label=harness:model")
	f.StringVar(&reviewerSpec, "lead-reviewer", "", "lead reviewer as harness:model (required for a new eval)")
	f.StringVar(&reviewerEffort, "lead-reviewer-effort", "", "lead reviewer reasoning effort")
	f.StringVar(&reviewerProvider, "lead-reviewer-provider", "", "lead reviewer provider name or UUID")
	f.StringVar(&crossModel, "cross-reviewer", "", "reviewer model on the opposite harness")
	f.BoolVar(&noCross, "no-cross-reviewer", false, "disable the cross reviewer (the default)")
	f.StringVar(&crossProvider, "cross-reviewer-provider", "", "cross reviewer provider name or UUID")
	f.StringVar(&crossEffort, "cross-reviewer-effort", "", "cross reviewer reasoning effort")
	f.IntVar(&trials, "trials", 1, "trials per candidate (1–3)")
	f.StringArrayVar(&efforts, "effort", nil, "candidate reasoning effort as label=value")
	f.StringArrayVar(&providers, "provider-id", nil, "candidate custom provider as label=UUID")
	f.StringVar(&req.IdempotencyKey, "idempotency-key", "", "reuse this key to retry draft creation (defaults to a generated UUID)")
	f.Float64Var(&threshold, "spend-threshold", 0, "optional spend threshold in USD")
	f.BoolVar(&req.Paired, "paired", false, "admit each round's A and B trials together (needs an instance with paired admission enabled)")
	f.DurationVar(&trialWall, "trial-wall", 0, "per-trial time limit, e.g. 5h (server default 2h; at least 30m, at most the instance's run timeout)")
	return cmd
}

func resolveEvalReviewerProvider(cmd *cobra.Command, env Env, gf *globalFlags, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", uzicli.Exitf(uzicli.ExitUsage, "reviewer provider requires a name or UUID")
	}
	if id, err := uuid.Parse(raw); err == nil {
		if id == uuid.Nil {
			return "", uzicli.Exitf(uzicli.ExitUsage, "reviewer provider requires a nonzero UUID")
		}
		return id.String(), nil
	}
	client, err := env.client(gf)
	if err != nil {
		return "", err
	}
	target, err := resolveProvider(cmd, client, raw, resolveVisible)
	if err != nil {
		return "", err
	}
	return target.ID, nil
}

func (req *evalCreateRequest) prepare(specs, efforts, providers []string, trials int, hasThreshold bool, threshold float64) error {
	repo, err := evalUUID(req.RepoID, "--repo")
	if err != nil {
		return err
	}
	req.RepoID = repo
	if req.IssueIID <= 0 {
		return uzicli.Exitf(uzicli.ExitUsage, "--issue must be a positive issue number")
	}
	explicitKey := strings.TrimSpace(req.IdempotencyKey) != ""
	if req.LeadReviewer == nil && !explicitKey {
		return uzicli.Exitf(uzicli.ExitUsage, "--lead-reviewer is required for a new eval")
	}
	legacy := len(specs) == 1 && trials == 1 && explicitKey && req.LeadReviewer == nil
	if (!legacy && len(specs) != 2) || trials < 1 || trials > 3 {
		return uzicli.Exitf(uzicli.ExitUsage, "eval create requires candidates a and b and 1–3 trials each")
	}
	indices := make(map[string]int, len(specs))
	req.Candidates = make([]evalCandidateRequest, 0, len(specs))
	for _, spec := range specs {
		label, config, hasLabel := strings.Cut(spec, "=")
		harness, model, hasModel := strings.Cut(config, ":")
		label, harness, model = strings.TrimSpace(label), strings.TrimSpace(harness), strings.TrimSpace(model)
		_, duplicate := indices[label]
		if !hasLabel || !hasModel || (label != "a" && label != "b") || duplicate || harness == "" || model == "" {
			return uzicli.Exitf(uzicli.ExitUsage, "--candidate requires a distinct a or b label in label=harness:model format")
		}
		indices[label] = len(req.Candidates)
		req.Candidates = append(req.Candidates, evalCandidateRequest{Label: label, Harness: harness, Model: model, Trials: trials})
	}
	effort, err := evalCandidateOverrides(efforts, indices, req.Candidates[0].Label, legacy, "--effort")
	if err != nil {
		return err
	}
	provider, err := evalCandidateOverrides(providers, indices, req.Candidates[0].Label, legacy, "--provider-id")
	if err != nil {
		return err
	}
	for i := range req.Candidates {
		req.Candidates[i].Effort = effort[i]
		if provider[i] != "" {
			req.Candidates[i].ProviderID, err = evalUUID(provider[i], "--provider-id")
			if err != nil {
				return err
			}
		}
	}
	if hasThreshold {
		if threshold < 0 || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
			return uzicli.Exitf(uzicli.ExitUsage, "--spend-threshold must be a finite non-negative USD amount")
		}
		req.SpendThresholdUSD = &threshold
	}
	if req.IdempotencyKey == "" {
		key, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("generate eval idempotency key: %w", err)
		}
		req.IdempotencyKey = key.String()
	}
	return nil
}

func evalCandidateOverrides(values []string, indices map[string]int, firstLabel string, legacy bool, flag string) (map[int]string, error) {
	out := make(map[int]string, len(values))
	for _, raw := range values {
		label, value, keyed := strings.Cut(raw, "=")
		if !keyed && legacy {
			label, value = firstLabel, raw
		}
		index, known := indices[label]
		_, duplicate := out[index]
		if !known || duplicate || (strings.TrimSpace(value) == "" && (keyed || !legacy)) {
			return nil, uzicli.Exitf(uzicli.ExitUsage, "%s requires one label=value override per configured candidate", flag)
		}
		out[index] = value
	}
	return out, nil
}

func newEvalConfirmCmd(env Env, gf *globalFlags) *cobra.Command {
	var req evalConfirmRequest
	cmd := &cobra.Command{
		Use:   "confirm <eval>",
		Short: "Confirm the reviewed eval draft revision",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := evalUUID(args[0], "eval")
			if err != nil {
				return err
			}
			if req.Revision <= 0 {
				return uzicli.Exitf(uzicli.ExitUsage, "--revision must be a positive revision")
			}
			consent := req
			if env.StdinTTY || req.ConfirmGrading || req.ConfirmPairwiseGrading {
				proceed, preview, err := previewEvalGrading(cmd, env, gf, id, req)
				if err != nil || !proceed {
					return err
				}
				consent = preview
			}
			body, requestErr := evalRequest(cmd.Context(), env, gf, http.MethodPost, evalPath+"/"+id+"/confirm", consent, false)
			var result struct {
				Status   string `json:"status"`
				Revision int32  `json:"revision"`
			}
			refreshed := json.Unmarshal(body, &result) == nil && result.Status == "draft" && result.Revision > req.Revision
			if requestErr != nil && !refreshed {
				return requestErr
			}
			if err := renderEvalResponse(env, gf, body); err != nil {
				return err
			}
			if refreshed {
				return uzicli.Exitf(uzicli.ExitConflict, "publication admission changed. Review the refreshed summary before confirming its revision")
			}
			return nil
		},
	}
	cmd.Flags().Int32Var(&req.Revision, "revision", 0, "reviewed draft revision (required)")
	cmd.Flags().BoolVar(&req.ConfirmGrading, "confirm-grading", false, "consent to the reviewed grading runs and sending trial diffs to the listed endpoint")
	cmd.Flags().BoolVar(&req.ConfirmPairwiseGrading, "confirm-pairwise-grading", false, "consent to the previewed pairwise grading runs")
	return cmd
}

func previewEvalGrading(cmd *cobra.Command, env Env, gf *globalFlags, id string, consent evalConfirmRequest) (bool, evalConfirmRequest, error) {
	rev := consent.Revision
	body, err := evalRequest(cmd.Context(), env, gf, http.MethodGet, evalPath+"/"+id, nil, false)
	if err != nil {
		return false, consent, err
	}
	var draft struct {
		Revision  int32 `json:"revision"`
		Admission struct {
			Grading *struct {
				Endpoint        string `json:"endpoint"`
				CrossEndpoint   string `json:"cross_endpoint"`
				MaxPairwiseRuns int32  `json:"max_pairwise_runs"`
				MaxRuns         int32  `json:"max_runs"`
				AdmissionNotice string `json:"admission_notice"`
			} `json:"grading"`
		} `json:"admission_summary"`
	}
	if err := json.Unmarshal(body, &draft); err != nil {
		return false, consent, uzicli.Exitf(uzicli.ExitGeneric, "malformed eval draft response")
	}
	if draft.Revision != rev {
		return false, consent, uzicli.Exitf(uzicli.ExitConflict, "draft revision changed")
	}
	grading := draft.Admission.Grading
	if grading == nil {
		return true, evalConfirmRequest{Revision: rev}, nil
	}
	if grading.AdmissionNotice != "" {
		if _, err := fmt.Fprintln(env.Stderr, uzicli.CellText(grading.AdmissionNotice)); err != nil {
			return false, consent, err
		}
	}
	endpoints := uzicli.CellText(grading.Endpoint)
	if grading.CrossEndpoint != "" {
		endpoints += " (lead) and " + uzicli.CellText(grading.CrossEndpoint) + " (cross)"
	}
	suffix := "\n"
	if !consent.ConfirmGrading {
		suffix = " Continue? [y/N] "
	}
	if _, err := fmt.Fprintf(env.Stderr, "Revision %d allows up to %d grading runs and sends trial diffs to %s.%s",
		rev, grading.MaxRuns, endpoints, suffix); err != nil {
		return false, consent, err
	}
	if !consent.ConfirmGrading {
		var answer string
		_, _ = fmt.Fscanln(env.Stdin, &answer)
		consent.ConfirmGrading = strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
	}
	consent.ConfirmCrossGrading = consent.ConfirmGrading && grading.CrossEndpoint != ""
	if !consent.ConfirmGrading || grading.MaxPairwiseRuns <= 0 {
		consent.ConfirmPairwiseGrading = false
		return consent.ConfirmGrading, consent, nil
	}
	if _, err := fmt.Fprintf(env.Stderr, "Revision %d also allows up to %d pairwise grading runs sending both paired diffs to %s.\n",
		rev, grading.MaxPairwiseRuns, endpoints); err != nil {
		return false, consent, err
	}
	if !consent.ConfirmPairwiseGrading {
		if !env.StdinTTY {
			return false, consent, uzicli.Exitf(uzicli.ExitUsage, "--confirm-pairwise-grading is required")
		}
		if _, err := fmt.Fprint(env.Stderr, "Allow pairwise grading? [y/N] "); err != nil {
			return false, consent, err
		}
		var answer string
		_, _ = fmt.Fscanln(env.Stdin, &answer)
		consent.ConfirmPairwiseGrading = strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
	}
	return consent.ConfirmPairwiseGrading, consent, nil
}

func newEvalGetCmd(env Env, gf *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "get <eval>",
		Short: "Show an eval and its trial details",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := evalUUID(args[0], "eval")
			if err != nil {
				return err
			}
			body, err := evalRequest(cmd.Context(), env, gf, http.MethodGet, evalPath+"/"+id, nil, false)
			if err != nil {
				return err
			}
			// Only get shows the eval's repository and issue; the shared create, confirm,
			// report and cancel renderers keep their existing human output.
			return renderEvalResponseWith(env, gf, body, renderEvalOptions{repoAndIssue: true})
		},
	}
}

func newEvalPatchCmd(env Env, gf *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "patch <eval> <trial>",
		Short: "Download a trial's frozen patch to stdout",
		Long:  "Redirect stdout to save the raw patch. Use --json for a JSON object with patch_base64.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := evalUUID(args[0], "eval")
			if err != nil {
				return err
			}
			trial, err := evalUUID(args[1], "trial")
			if err != nil {
				return err
			}
			if env.StdoutTTY && !gf.json {
				return uzicli.Exitf(uzicli.ExitUsage, "redirect stdout to save the raw patch or use --json")
			}
			body, err := evalRequest(cmd.Context(), env, gf, http.MethodGet, evalPath+"/"+id+"/trials/"+trial+"/patch", nil, true)
			if err != nil {
				return err
			}
			if gf.json {
				return env.printer(gf).JSON(struct {
					Patch []byte `json:"patch_base64"`
				}{Patch: body})
			}
			_, err = env.Stdout.Write(body)
			return err
		},
	}
}

func newEvalListCmd(env Env, gf *globalFlags) *cobra.Command {
	var cursor string
	cmd := &cobra.Command{Use: "list", Short: "List your evals", Args: cobra.NoArgs}
	cmd.Flags().StringVar(&cursor, "cursor", "", "continue an earlier list page")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		path := evalPath
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
		}
		body, err := evalRequest(cmd.Context(), env, gf, http.MethodGet, path, nil, false)
		if err != nil {
			return err
		}
		var page struct {
			Evals []struct {
				ID            string `json:"id"`
				RepoID        string `json:"repo_id"`
				IssueIID      *int64 `json:"issue_iid"`
				Status        string `json:"status"`
				FailureReason string `json:"failure_reason"`
				CreatedAt     string `json:"created_at"`
			} `json:"evals"`
			NextCursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return uzicli.Exitf(uzicli.ExitGeneric, "malformed eval list response")
		}
		p := env.printer(gf)
		if gf.json {
			return p.JSON(json.RawMessage(body))
		}
		rows := make([][]string, 0, len(page.Evals))
		for _, item := range page.Evals {
			// An older server omits repo_id and issue_iid: leave those cells empty.
			issue := ""
			if item.IssueIID != nil {
				issue = fmt.Sprint(*item.IssueIID)
			}
			rows = append(rows, []string{item.ID, item.RepoID, issue, item.Status, item.FailureReason, item.CreatedAt})
		}
		if err := p.Table([]string{"Eval", "Repo", "Issue", "Status", "Reason", "Created"}, rows); err != nil {
			return err
		}
		if page.NextCursor != "" {
			p.Printf("Next cursor: %s\n", page.NextCursor)
		}
		return nil
	}
	return cmd
}

func newEvalActionCmd(env Env, gf *globalFlags, name, short, method, suffix string) *cobra.Command {
	return &cobra.Command{
		Use: name + " <eval>", Short: short, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := evalUUID(args[0], "eval")
			if err != nil {
				return err
			}
			path := evalPath + "/" + id + suffix
			if method == http.MethodDelete {
				_, err := evalRequest(cmd.Context(), env, gf, method, path, nil, false)
				return err
			}
			return requestEval(cmd, env, gf, method, path, nil)
		},
	}
}

func evalUUID(raw, name string) (string, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return "", uzicli.Exitf(uzicli.ExitUsage, "%s must be a UUID", name)
	}
	return id.String(), nil
}

func requestEval(cmd *cobra.Command, env Env, gf *globalFlags, method, path string, request any) error {
	body, err := evalRequest(cmd.Context(), env, gf, method, path, request, false)
	if err != nil {
		return err
	}
	return renderEvalResponse(env, gf, body)
}

func renderEvalResponse(env Env, gf *globalFlags, body []byte) error {
	return renderEvalResponseWith(env, gf, body, renderEvalOptions{})
}

// renderEvalOptions are opt-in additions to the shared human eval rendering. The zero
// value is the output create, confirm, report and cancel have always printed.
type renderEvalOptions struct {
	// repoAndIssue adds Repo and Issue rows when the server sent repo_id and issue_iid.
	repoAndIssue bool
}

func renderEvalResponseWith(env Env, gf *globalFlags, body []byte, opts renderEvalOptions) error {
	if !json.Valid(body) {
		return uzicli.Exitf(uzicli.ExitGeneric, "malformed eval JSON response")
	}
	p := env.printer(gf)
	if gf.json {
		return p.JSON(json.RawMessage(body))
	}
	return renderEval(p, body, opts)
}

func renderEval(p *uzicli.Printer, body []byte, opts renderEvalOptions) error {
	var eval struct {
		ID                  string          `json:"id"`
		RepoID              string          `json:"repo_id"`
		IssueIID            *int64          `json:"issue_iid"`
		Status              string          `json:"status"`
		Revision            int64           `json:"revision"`
		Admission           json.RawMessage `json:"admission_summary"`
		TrialID             string          `json:"trial_id"`
		Trials              json.RawMessage `json:"trials"`
		FailureReason       string          `json:"failure_reason"`
		Counts              json.RawMessage `json:"candidate_counts"`
		Grades              json.RawMessage `json:"grades"`
		Preferences         json.RawMessage `json:"preferences"`
		PreferenceTallies   json.RawMessage `json:"preference_tallies"`
		Publications        json.RawMessage `json:"publications"`
		PublicationReason   string          `json:"publication_reason"`
		ReservationPending  bool            `json:"publication_reservation_pending"`
		PublicationCINotice string          `json:"publication_ci_notice"`
		CostNotice          string          `json:"cost_notice"`
		TimingNotice        string          `json:"timing_notice"`
	}
	if json.Unmarshal(body, &eval) != nil || eval.ID == "" || eval.Status == "" || eval.Revision <= 0 {
		return printEvalJSON(p, body)
	}

	rows := [][]string{{"Eval", eval.ID}, {"Status", eval.Status}, {"Revision", fmt.Sprint(eval.Revision)}}
	if opts.repoAndIssue {
		if eval.RepoID != "" {
			rows = append(rows, []string{"Repo", eval.RepoID})
		}
		if eval.IssueIID != nil {
			rows = append(rows, []string{"Issue", fmt.Sprint(*eval.IssueIID)})
		}
	}
	// The label is chosen here, never copied from the server, so it needs no sanitizing.
	// A server that predates paired admission omits "paired" and gets no Admission row.
	// Every eval-capable server sends trial_wall_seconds (2h before per-eval limits existed).
	var admission struct {
		Paired           *bool  `json:"paired"`
		TrialWallSeconds *int64 `json:"trial_wall_seconds"`
	}
	if len(eval.Admission) > 0 && json.Unmarshal(eval.Admission, &admission) == nil {
		if admission.Paired != nil {
			mode := "sequential"
			if *admission.Paired {
				mode = "paired (A and B together)"
			}
			rows = append(rows, []string{"Admission", mode})
		}
		if admission.TrialWallSeconds != nil {
			rows = append(rows, []string{"Trial time limit", (time.Duration(*admission.TrialWallSeconds) * time.Second).String()})
		}
	}
	// The limit after the owner's extensions, each extension, and each running trial's use of its limit.
	rows = append(rows, evalWallRows(body, eval.ID)...)
	if eval.FailureReason != "" {
		rows = append(rows, []string{"Reason", eval.FailureReason})
	}
	if eval.TrialID != "" {
		rows = append(rows, []string{"Trial", eval.TrialID})
	}
	if err := p.Table(nil, rows); err != nil {
		return err
	}
	// Preserve all admission fields so newly added consent details are visible.
	if len(eval.Admission) > 0 && string(eval.Admission) != "null" {
		p.Println("Admission summary")
		var admission map[string]json.RawMessage
		if json.Unmarshal(eval.Admission, &admission) == nil && string(admission["estimated_spend_usd"]) == "null" {
			p.Println("Estimated spend: no estimate")
		}
		if err := printEvalJSON(p, eval.Admission); err != nil {
			return err
		}
	}
	if len(eval.Trials) > 0 && string(eval.Trials) != "null" {
		p.Println("Trials")
		if err := printEvalJSON(p, eval.Trials); err != nil {
			return err
		}
	}
	if len(eval.Counts) > 0 && string(eval.Counts) != "null" {
		p.Println("Candidate outcomes")
		if err := printEvalJSON(p, eval.Counts); err != nil {
			return err
		}
	}
	if len(eval.Grades) > 0 && string(eval.Grades) != "null" {
		p.Println("Grades and reviewer spend")
		if err := printEvalJSON(p, eval.Grades); err != nil {
			return err
		}
	}
	for _, section := range []struct {
		label string
		data  json.RawMessage
	}{
		{"Pairwise preference tallies", eval.PreferenceTallies},
		{"Pairwise preferences and reviewer spend", eval.Preferences},
	} {
		if len(section.data) > 0 && string(section.data) != "null" {
			p.Println(section.label)
			if err := printEvalJSON(p, section.data); err != nil {
				return err
			}
		}
	}
	var publicationRows [][]string
	if eval.PublicationReason != "" {
		publicationRows = append(publicationRows, []string{"Publication reason", eval.PublicationReason})
	}
	if eval.ReservationPending {
		publicationRows = append(publicationRows, []string{"Publication reservation", "pending"})
	}
	if len(publicationRows) > 0 {
		if err := p.Table(nil, publicationRows); err != nil {
			return err
		}
	}
	if len(eval.Publications) > 0 && string(eval.Publications) != "null" {
		p.Println("Draft publications")
		if err := printEvalJSON(p, eval.Publications); err != nil {
			return err
		}
	}
	for _, notice := range []string{eval.PublicationCINotice, eval.CostNotice, eval.TimingNotice} {
		if notice != "" {
			p.Println(uzicli.CellText(notice))
		}
	}
	return nil
}

func printEvalJSON(p *uzicli.Printer, body []byte) error {
	// JSON can contain raw Unicode format controls.
	// Replace non-printing runes before forwarding the JSON to the human channel.
	safe := strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) || r == '\n' || r == '\r' || r == '\t' {
			return r
		}
		return unicode.ReplacementChar
	}, string(body))
	// Re-encode as RawMessage to indent while retaining exact numbers and unknown keys.
	return p.JSON(json.RawMessage(safe))
}
