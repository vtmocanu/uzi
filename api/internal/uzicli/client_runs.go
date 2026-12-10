package uzicli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// client_runs.go holds the run-lifecycle verbs (uzi run / uzi handoff) of the
// Client/HTTPClient split out of client.go (PRD #1017).

func (c *HTTPClient) ListRuns(ctx context.Context) ([]apitypes.RunListItemDTO, error) {
	var env struct {
		Runs []apitypes.RunListItemDTO `json:"runs"`
	}
	if err := c.get(ctx, "/api/runs", &env); err != nil {
		return nil, err
	}
	return env.Runs, nil
}

// ListRunSummaries is the compact run list (issue #2661): GET /api/runs?view=summary.
func (c *HTTPClient) ListRunSummaries(ctx context.Context) ([]apitypes.RunSummaryItemDTO, error) {
	var env struct {
		Runs []apitypes.RunSummaryItemDTO `json:"runs"`
	}
	if err := c.get(ctx, "/api/runs?view=summary", &env); err != nil {
		return nil, err
	}
	return env.Runs, nil
}

func (c *HTTPClient) GetRun(ctx context.Context, id string) (apitypes.RunDTO, error) {
	return c.GetRunWithOptions(ctx, id, RunReadOptions{})
}

func (c *HTTPClient) GetRunWithOptions(ctx context.Context, id string, opts RunReadOptions) (apitypes.RunDTO, error) {
	if opts.ReconciliationBeforeGateRevision != nil && *opts.ReconciliationBeforeGateRevision <= 0 {
		return apitypes.RunDTO{}, Exitf(ExitUsage, "reconciliation cursor must be positive")
	}
	path := "/api/runs/" + url.PathEscape(id)
	if opts.ReconciliationBeforeGateRevision != nil {
		path += "?reconciliation_before_gate_revision=" + strconv.FormatInt(*opts.ReconciliationBeforeGateRevision, 10)
	}
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	resp, body, err := c.doJSONReadOwner(ctx, "GET", path, nil, true)
	if err != nil {
		return apitypes.RunDTO{}, err
	}
	if err := decode2xx(resp, body, path, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	if err := validateOwnerRunTransport(resp, body, env.Run); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

// RunLogs fetches a run's messages after `after` in bounded pages (?after=&limit=)
// and reassembles them, so a large history cannot die mid-body on one unbounded
// request (issue #160). Paging is internal and transparent: callers still get one
// complete slice or an error. The contract is ALL-OR-NOTHING — if any page fails,
// everything accumulated so far is discarded and (nil, err) is returned, so a
// caller never mistakes a partial history for a complete one.
//
// The loop stops ONLY on an empty page, never on a merely-short one: the server
// clamps ?limit= to its own maxRunMessagesPage, so a short page can mean the server
// capped the request below logsPageSize rather than "this is the last page". Treating
// a short page as terminal would silently truncate the history yet return it with a
// nil error — a partial that looks complete, which this contract forbids. Stopping on
// empty is correct regardless of how the server clamps limit, at the cost of one extra
// trailing (empty) request. maxLogsMessages is the backstop: a hostile server that
// never returns an empty page cannot grow the accumulator without bound.
func (c *HTTPClient) RunLogs(ctx context.Context, id string, after int32) ([]apitypes.MessageDTO, error) {
	var all []apitypes.MessageDTO
	seq := after
	for {
		var env struct {
			Messages []apitypes.MessageDTO `json:"messages"`
		}
		path := fmt.Sprintf("/api/runs/%s/messages?after=%d&limit=%d", url.PathEscape(id), seq, logsPageSize)
		if err := c.get(ctx, path, &env); err != nil {
			// All-or-nothing: discard partial history so an error can never look
			// like a complete fetch.
			return nil, err
		}
		if len(env.Messages) == 0 {
			// An empty page is the last page — robust to the server clamping ?limit=
			// below logsPageSize, where a short page is NOT necessarily the end.
			return all, nil
		}
		all = append(all, env.Messages...)
		if len(all) > maxLogsMessages {
			// Hostile/compromised-server backstop: a server that always returns a full
			// page with strictly-increasing seqs never returns an empty page and keeps
			// advancing. Abort all-or-nothing rather than accumulate toward OOM.
			return nil, Exitf(ExitGeneric, "run logs: history exceeded %d messages; aborting", maxLogsMessages)
		}
		// Advance past the last message. On the real server seq is gapless and the
		// query is seq > @after, so max seq is the last element's; the guard below
		// only trips against a misbehaving server that would otherwise loop forever.
		next := env.Messages[len(env.Messages)-1].Seq
		if next <= seq {
			return nil, Exitf(ExitGeneric, "run logs: server returned a page that did not advance past seq %d", seq)
		}
		seq = next
	}
}

// validate mirrors the server's exclusivity matrix (runs_lifecycle.go
// ListRunMessages) client-side, so a forbidden combination is an ExitUsage error
// before any request leaves the process. It does NOT clamp Tail/Limit — the server
// clamps to maxRunMessagesPage; the client forwards what the caller asked.
func (q LogsPageQuery) validate() error {
	hasAfter := q.After > 0
	hasTail := q.Tail != 0
	hasBefore := q.Before != 0
	hasLimit := q.Limit != 0
	if q.After < 0 {
		return Exitf(ExitUsage, "after must be a non-negative integer")
	}
	if hasTail && q.Tail < 1 {
		return Exitf(ExitUsage, "tail must be a positive integer")
	}
	if hasBefore && q.Before < 1 {
		return Exitf(ExitUsage, "before must be a positive integer")
	}
	if hasLimit && q.Limit < 1 {
		return Exitf(ExitUsage, "limit must be a positive integer")
	}
	if q.PayloadMax < 0 {
		return Exitf(ExitUsage, "payload_max must be a positive integer")
	}
	if hasTail && (hasAfter || hasBefore || hasLimit) {
		return Exitf(ExitUsage, "tail cannot be combined with after, before or limit")
	}
	if hasBefore {
		if hasAfter || hasTail {
			return Exitf(ExitUsage, "before cannot be combined with after or tail")
		}
		if !hasLimit {
			return Exitf(ExitUsage, "before requires limit")
		}
	}
	return nil
}

// RunLogsPage fetches exactly ONE page of a run's messages per q (?after / ?tail /
// ?before+?limit, plus the combinable ?payload_max), unlike RunLogs' internal loop
// (D10). The query is validated client-side against the server's mutual-exclusion
// rules first, so a forbidden combination returns ExitUsage before any request.
func (c *HTTPClient) RunLogsPage(ctx context.Context, id string, q LogsPageQuery) ([]apitypes.MessageDTO, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	vals := url.Values{}
	if q.After > 0 {
		vals.Set("after", strconv.FormatInt(int64(q.After), 10))
	}
	if q.Before != 0 {
		vals.Set("before", strconv.FormatInt(int64(q.Before), 10))
	}
	if q.Tail != 0 {
		vals.Set("tail", strconv.FormatInt(int64(q.Tail), 10))
	}
	if q.Limit != 0 {
		vals.Set("limit", strconv.FormatInt(int64(q.Limit), 10))
	}
	if q.PayloadMax != 0 {
		vals.Set("payload_max", strconv.FormatInt(int64(q.PayloadMax), 10))
	}
	path := "/api/runs/" + url.PathEscape(id) + "/messages"
	if enc := vals.Encode(); enc != "" {
		path += "?" + enc
	}
	var env struct {
		Messages []apitypes.MessageDTO `json:"messages"`
	}
	if err := c.get(ctx, path, &env); err != nil {
		return nil, err
	}
	return env.Messages, nil
}

func (c *HTTPClient) RunReview(ctx context.Context, id string) (*apitypes.ReviewDTO, *apitypes.PendingJudgeDTO, *apitypes.JudgeSkipDTO, error) {
	// The envelope is {"review": <dto>|null, "pending_judge": <dto>|null} — both keys
	// always present, either nullable (PRD #119 M1). A 200 with review:null is a
	// visible-but-unjudged run — return a nil review so the command exits 0 rather
	// than inventing a 404, which arrives here as *ExitError{ExitNotFound} from get.
	//
	// pending_judge is decoded as a SECOND return rather than folded into the review
	// because review:null is two states, not one: a run nobody ever judged, and a run
	// whose auto-enqueued judge is still queued or running. The CLI printed "not
	// judged" for both. A pre-#119 server omits the key, which decodes to nil — the
	// same value it sends for "no judge in flight", and the same output as before.
	var env struct {
		Review       *apitypes.ReviewDTO       `json:"review"`
		PendingJudge *apitypes.PendingJudgeDTO `json:"pending_judge"`
		Skip         *apitypes.JudgeSkipDTO    `json:"skip"`
	}
	if err := c.get(ctx, "/api/runs/"+url.PathEscape(id)+"/review", &env); err != nil {
		return nil, nil, nil, err
	}
	return env.Review, env.PendingJudge, env.Skip, nil
}

func (c *HTTPClient) RunInputs(ctx context.Context, id string) ([]apitypes.SteerInputDTO, error) {
	inputs, _, err := c.RunInputsMeta(ctx, id)
	return inputs, err
}

// RunInputsMeta decodes the typed envelope so the admin_debug_read marker (issue #4198) rides
// along with the queue.
func (c *HTTPClient) RunInputsMeta(ctx context.Context, id string) ([]apitypes.SteerInputDTO, bool, error) {
	var env apitypes.RunInputsEnvelopeDTO
	if err := c.get(ctx, "/api/runs/"+url.PathEscape(id)+"/inputs", &env); err != nil {
		return nil, false, err
	}
	return env.Inputs, env.AdminDebugRead, nil
}

func (c *HTTPClient) RunLeadConfigHistory(ctx context.Context, id string) (apitypes.LeadConfigHistoryDTO, error) {
	var out apitypes.LeadConfigHistoryDTO
	if err := c.get(ctx, "/api/runs/"+url.PathEscape(id)+"/lead-config", &out); err != nil {
		return apitypes.LeadConfigHistoryDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) SetRunPriority(ctx context.Context, id string, expedite bool) (apitypes.RunDTO, error) {
	body := struct {
		Expedite bool `json:"expedite"`
	}{Expedite: expedite}
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	if err := c.patch(ctx, "/api/runs/"+url.PathEscape(id)+"/priority", body, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

func (c *HTTPClient) ResumeRunNow(ctx context.Context, id string) (apitypes.RunDTO, error) {
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	// No request body — resume-now is a payload-less POST verb.
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(id)+"/resume-now", nil, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

// ResumePolicyHold resumes a run held by a Codex policy hold (issue #3607): POST
// /api/runs/{id}/resume-now {mode, expected_episode_id, guidance}. Unlike ResumeRunNow it carries
// a body; guidance is always sent (an empty guidance is valid). replay is true when the server
// reports the same request was already applied. The exit-code mapping (409 messages such as a
// changed hold or different guidance included) comes from statusError/postJSON.
func (c *HTTPClient) ResumePolicyHold(ctx context.Context, id, mode, episodeID, guidance string) (apitypes.RunDTO, bool, error) {
	body := struct {
		Mode              string `json:"mode"`
		ExpectedEpisodeID string `json:"expected_episode_id"`
		Guidance          string `json:"guidance"`
	}{Mode: mode, ExpectedEpisodeID: episodeID, Guidance: guidance}
	var env struct {
		Run    apitypes.RunDTO `json:"run"`
		Replay bool            `json:"replay"`
	}
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(id)+"/resume-now", body, &env); err != nil {
		return apitypes.RunDTO{}, false, err
	}
	return env.Run, env.Replay, nil
}

// SetRunCredentialOverride is the wire shape of PRD #1247 M4's `uzi run set-token` body:
// {mode, secret_id?}. Mode is one of "pinned"/"auto"/"default"/"inherit"; SecretID is set
// ONLY for a pinned choice (the label is resolved to an anthropic_token id CLIENT-SIDE,
// mirroring `uzi run create --token`) and empty for the other three modes. It mirrors the
// server's inline request struct and the create path's CreateRunCredentialOverride.
type SetRunCredentialOverride struct {
	Mode     string
	SecretID string
}

// setRunCredentialBody is the JSON wire body. secret_id is a `*string` with `omitempty` so
// it rides only for a pinned choice; the keyword modes send `mode` alone.
type setRunCredentialBody struct {
	Mode     string  `json:"mode"`
	SecretID *string `json:"secret_id,omitempty"`
}

// SetRunCredential POSTs the set-token override to /api/runs/{id}/credential and unwraps
// the {run: RunDTO, warning?: string} envelope, returning the run and the (possibly empty)
// D6 warning (PRD #1247 M4). The exit-code mapping (404→ExitNotFound, 409→ExitConflict,
// 422/400→ExitUsage) comes for free through statusError/postJSON.
func (c *HTTPClient) SetRunCredential(ctx context.Context, id string, override SetRunCredentialOverride) (apitypes.RunDTO, string, error) {
	body := setRunCredentialBody{Mode: override.Mode}
	if override.SecretID != "" {
		sid := override.SecretID
		body.SecretID = &sid
	}
	var env struct {
		Run     apitypes.RunDTO `json:"run"`
		Warning string          `json:"warning"`
	}
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(id)+"/credential", body, &env); err != nil {
		return apitypes.RunDTO{}, "", err
	}
	return env.Run, env.Warning, nil
}

func (c *HTTPClient) SetRunMrRework(ctx context.Context, id string, enabled *bool) (apitypes.RunDTO, error) {
	// `enabled` is a *bool with NO omitempty, deliberately: this endpoint's null is
	// meaningful — a nil pointer marshals `"enabled": null`, which the server reads as
	// "clear the override back to inherit". &false must marshal `"enabled": false` (explicit
	// opt-out), and omitempty on a pointer drops only nil, so both cases survive. This is the
	// inverse of CreateRun's mr_rework_enabled, where absence (not null) means inherit.
	body := struct {
		Enabled *bool `json:"enabled"`
	}{Enabled: enabled}
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	if err := c.put(ctx, "/api/runs/"+url.PathEscape(id)+"/mr-rework", body, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

// SetRunCIAutofixResult is the PUT /api/runs/{id}/ci-autofix reply: the updated run plus
// which run governs automatic CI fixes on its branch (nil when none) and the caller's own
// in-flight ci_fix run ids on that branch (always a list, possibly empty). The ids are
// server-supplied strings; print them through the sanitizing Printer.
type SetRunCIAutofixResult struct {
	Run               apitypes.RunDTO `json:"run"`
	GoverningRunID    *string         `json:"ci_autofix_governing_run_id"`
	InflightFixRunIDs []string        `json:"ci_autofix_inflight_fix_run_ids"`
}

// SetRunCIAutofix sets the per-run CI-autofix override. enabled is tri-state with NO
// omitempty, like SetRunMrRework: nil marshals as `"enabled":null` (clear to inherit).
func (c *HTTPClient) SetRunCIAutofix(ctx context.Context, id string, enabled *bool) (SetRunCIAutofixResult, error) {
	body := struct {
		Enabled *bool `json:"enabled"`
	}{Enabled: enabled}
	var res SetRunCIAutofixResult
	if err := c.put(ctx, "/api/runs/"+url.PathEscape(id)+"/ci-autofix", body, &res); err != nil {
		return SetRunCIAutofixResult{}, err
	}
	return res, nil
}

// RunRework triggers one on-demand MR-rework cycle (PRD #1202 M1). guidance rides the
// body verbatim (NO omitempty — an empty guidance is a valid trigger, so the key is
// always sent); the server unwraps to the created `mr_rework` run. The exit-code mapping
// (404→ExitNotFound, 409→ExitConflict, 400→ExitUsage) comes for free through
// statusError/postJSON, so it is not hand-rolled here.
func (c *HTTPClient) RunRework(ctx context.Context, runID, guidance string) (CreatedRunResult, error) {
	body := struct {
		Guidance string `json:"guidance"`
	}{Guidance: guidance}
	var env struct {
		Run    apitypes.RunDTO `json:"run"`
		Notice string          `json:"notice"`
	}
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(runID)+"/rework", body, &env); err != nil {
		return CreatedRunResult{}, err
	}
	return CreatedRunResult{RunDTO: env.Run, Notice: env.Notice}, nil
}

// completionDecisionRequest is the POST /api/runs/{id}/completion/decision body (PRD #1226 M5, D7 +
// #1227 M5): the owner's decision on a completion-blocked run. Decision is one of "continue"
// (#1226), "partial" or "accept" (#1227), set per-method rather than taken as a parameter.
//
// Guidance rides verbatim like RunRework's, with NO omitempty: an empty guidance is a valid
// continue (resume with no note), so the key is always sent as `"guidance":""` rather than dropped.
// The #1227 fields are ALL omitempty so a CONTINUE body stays byte-identical to before this change
// (only `decision`+`guidance` on the wire): Keep/Criteria are the partial/accept id sets, Reason is
// the required owner note, and ContractRevision is the run's current contract revision the server
// fences on. A partial/accept always sends a non-empty Reason and a >0 ContractRevision, so
// omitempty never drops a field those decisions need.
type completionDecisionRequest struct {
	Decision         string   `json:"decision"`
	Guidance         string   `json:"guidance"`
	Keep             []string `json:"keep,omitempty"`
	Criteria         []string `json:"criteria,omitempty"`
	Reason           string   `json:"reason,omitempty"`
	ContractRevision int      `json:"contract_revision,omitempty"`
}

// ContinueCompletionDecision records the owner's CONTINUE decision on a completion-blocked run
// and resumes it (PRD #1226 M5, D7): POST /api/runs/{id}/completion/decision
// {decision:"continue", guidance}, unwrapping the {run: RunDTO} envelope. It is the sibling of
// ResumeRunNow but body-carrying (like RunRework). The exit-code mapping comes for free through
// statusError/postJSON: a foreign/unknown run is 404 → ExitNotFound (4); a run that is NOT
// completion-blocked is 409 → ExitConflict (5); guidance too long / a bad decision is 400 →
// ExitUsage (2).
func (c *HTTPClient) ContinueCompletionDecision(ctx context.Context, id string, guidance string) (apitypes.RunDTO, error) {
	body := completionDecisionRequest{Decision: "continue", Guidance: guidance}
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(id)+"/completion/decision", body, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

// PartialCompletionDecision records the owner's PARTIAL (scope-reduced) decision on a
// completion-blocked run and resumes it to deliver the kept scope (PRD #1227 M5): POST
// /api/runs/{id}/completion/decision {decision:"partial", keep, reason, contract_revision},
// unwrapping the {run: RunDTO} envelope. keep is the milestone-id set to KEEP in scope (the rest
// are deferred); reason is the required owner note; contractRevision is the run's CURRENT contract
// revision, which the server fences (a stale revision is a 409). The exit-code mapping comes for
// free through statusError/postJSON: a foreign/unknown run is 404 → ExitNotFound (4); a run that is
// NOT completion-blocked or a stale revision is 409 → ExitConflict (5); a missing/oversized reason,
// a non-positive revision or an unknown milestone id is 400 → ExitUsage (2).
func (c *HTTPClient) PartialCompletionDecision(ctx context.Context, id string, keep []string, reason string, contractRevision int) (apitypes.RunDTO, error) {
	body := completionDecisionRequest{Decision: "partial", Keep: keep, Reason: reason, ContractRevision: contractRevision}
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(id)+"/completion/decision", body, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

// AcceptCompletionDecision records the owner's ACCEPT (criteria-waived) decision on a
// completion-blocked run and resumes it to deliver against the accepted criteria (PRD #1227 M5):
// POST /api/runs/{id}/completion/decision {decision:"accept", criteria, reason, contract_revision},
// unwrapping the {run: RunDTO} envelope. criteria is the criterion-id set to ACCEPT as met; reason
// is the required owner note; contractRevision is the run's CURRENT contract revision the server
// fences on. It shares PartialCompletionDecision's exit-code mapping: 404 (4) for a
// foreign/unknown run, 409 (5) for a run not completion-blocked or a stale revision, 400 (2) for a
// missing/oversized reason, a non-positive revision or an unknown criterion id.
func (c *HTTPClient) AcceptCompletionDecision(ctx context.Context, id string, criteria []string, reason string, contractRevision int) (apitypes.RunDTO, error) {
	body := completionDecisionRequest{Decision: "accept", Criteria: criteria, Reason: reason, ContractRevision: contractRevision}
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(id)+"/completion/decision", body, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

type CreateRunSeed struct {
	// PlanMD is the plan text, forwarded verbatim. Empty is a valid value to SEND —
	// the server returns 422 on an empty/whitespace plan, and letting it decide keeps
	// the scrub-and-empty rule in one place rather than duplicated client-side.
	PlanMD string
	// Selection is the run's roster, or nil for "no selection" (the worker then applies
	// its default: repo agents when the clone has a roster, else own — Success Criterion 5).
	Selection *apitypes.AgentSelection
	// PlannedCommit is the commit the plan was written against (PRD #209 M4), forwarded on
	// `--planned-commit`. Empty ⇒ not sent, so the worker's staleness compare stays inert.
	PlannedCommit string
	// RequireBase makes a base-commit divergence FAIL the run rather than warn
	// (`--require-base`). Only meaningful with a PlannedCommit; the CLI and the server both
	// reject it otherwise.
	RequireBase bool
}

// createRunCredentialOverride is the wire shape of PRD #1247's credential_override create
// field, matching the server's inline req struct. SecretID is a `*string` with `omitempty`
// so it is sent only for a pinned choice; the auto/default/inherit modes carry `mode` alone.
type createRunCredentialOverride struct {
	Mode     string  `json:"mode"`
	SecretID *string `json:"secret_id,omitempty"`
}

// CreateRunCredentialOverride is PRD #1247 M2's create-time per-run Anthropic credential
// choice, forwarded by `uzi run create --token`. Nil ⇒ no credential_override key is sent
// (inherit the worker binding, byte-identical to a pre-#1247 create). Mode is one of
// "auto"/"default"/"inherit"/"pinned"; SecretID is set ONLY for "pinned" (the label is
// resolved to an anthropic_token id CLIENT-SIDE, mirroring `uzi token pool`) and empty for
// the other three modes.
type CreateRunCredentialOverride struct {
	Mode     string
	SecretID string
}

// CreatedRunResult is a run-create reply: the run plus the server's optional notice (PRD
// #3454), set while instance maintenance mode holds the new run in the queue. Notice is
// server-authored text and must be sanitized before it reaches a terminal.
type CreatedRunResult struct {
	apitypes.RunDTO
	Notice string
}

// UnmarshalJSON decodes the embedded run and outer notice separately so
// RunDTO.UnmarshalJSON does not swallow Notice.
func (r *CreatedRunResult) UnmarshalJSON(data []byte) error {
	var run apitypes.RunDTO
	if err := json.Unmarshal(data, &run); err != nil {
		return err
	}
	notice := struct {
		Notice string
	}{Notice: r.Notice}
	if err := json.Unmarshal(data, &notice); err != nil {
		return err
	}
	*r = CreatedRunResult{RunDTO: run, Notice: notice.Notice}
	return nil
}

func (c *HTTPClient) CreateRun(ctx context.Context, repoID string, issueIID int64, waitOnLimit *bool, mrReworkEnabled *bool, force bool, seed *CreateRunSeed, agentSource string, credOverride *CreateRunCredentialOverride, harness, model, effort string) (CreatedRunResult, error) {
	return c.CreateRunWithProvider(ctx, repoID, issueIID, waitOnLimit, mrReworkEnabled, force, seed, agentSource, credOverride, harness, model, effort, nil)
}

func (c *HTTPClient) CreateRunWithProvider(ctx context.Context, repoID string, issueIID int64, waitOnLimit *bool, mrReworkEnabled *bool, force bool, seed *CreateRunSeed, agentSource string, credOverride *CreateRunCredentialOverride, harness, model, effort string, provider *string) (CreatedRunResult, error) {
	var env struct {
		Run    apitypes.RunDTO `json:"run"`
		Notice string          `json:"notice"`
	}
	// A struct rather than the map this used to build, because the map could not
	// express the tri-state: `omitempty` on a POINTER omits only nil, so a non-nil
	// false still marshals as `"wait_on_limit": false`. That is the whole contract —
	// omitted means "inherit my default", present-and-false means "explicitly not this
	// run". A `map[string]any` with an `if != nil` guard would work too and is worse:
	// it puts the rule in a conditional instead of in the type.
	//
	// plan_md/agent_selection stay `omitempty` so a nil seed sends NEITHER key and the
	// body is byte-identical to a pre-#209 create (Success Criterion 2). A non-nil seed
	// always sets plan_md (via &PlanMD, so even an empty plan is SENT and the server's
	// 422 fires) and rides the selection only when one was chosen.
	//
	// planned_commit/require_base (M4) are `omitempty` for the same reason — a nil seed,
	// AND a seed that set neither, sends neither key, so the byte-identical guarantee
	// holds for a plain --plan-file create too. planned_commit rides only when non-empty
	// (a *string so omitempty drops it); require_base only when true.
	//
	// mr_rework_enabled (PRD #841 M3) rides the SAME tri-state contract as wait_on_limit: a
	// `*bool` with `omitempty`, so a nil pointer omits the key (the server inherits the
	// account default) while a non-nil &false still marshals `"mr_rework_enabled": false`
	// (explicit opt-out for this run). A bare create sends neither, byte-identical to before.
	//
	// force (issue #856) is a plain `omitempty` bool: a false force sends NO `force` key, so
	// a plain create stays byte-identical to before, while `force:true` (only ever set on
	// --force) asks the server to bypass ONLY the open-MR guard — a run already in progress
	// is never bypassed. false is the common, correct value, so omitempty is the whole point.
	// credential_override (PRD #1247 M2) is a `*struct` with `omitempty`, so a nil override
	// omits the key entirely and a bare create stays byte-identical to before (the server
	// then inherits the worker binding). A present override always sends `mode`; `secret_id`
	// is itself `omitempty` on a `*string`, so it rides only for a pinned choice and the
	// auto/default/inherit modes send `mode` alone. This mirrors the server's inline req
	// struct `{mode, secret_id?}`.
	// harness (PRD #1429 M5, D2) is a plain `omitempty` string, mirroring the server's own
	// `Harness string` field: an empty value (the CLI's --harness omitted) sends no
	// meaningful key, byte-identical to a pre-#1429 create, and the server resolves the
	// effective harness itself; "claude"/"codex" (validated client-side before this call)
	// rides as an explicit selection.
	reqBody := struct {
		IssueIID           int64                        `json:"issue_iid"`
		WaitOnLimit        *bool                        `json:"wait_on_limit,omitempty"`
		MrReworkEnabled    *bool                        `json:"mr_rework_enabled,omitempty"`
		Force              bool                         `json:"force,omitempty"`
		PlanMD             *string                      `json:"plan_md,omitempty"`
		Selection          *apitypes.AgentSelection     `json:"agent_selection,omitempty"`
		PlannedCommit      *string                      `json:"planned_commit,omitempty"`
		RequireBase        bool                         `json:"require_base,omitempty"`
		CredentialOverride *createRunCredentialOverride `json:"credential_override,omitempty"`
		Harness            string                       `json:"harness,omitempty"`
		// PRD #3250: the start-time model and effort; "" (flag omitted) sends no key.
		Model    string  `json:"model,omitempty"`
		Effort   string  `json:"effort,omitempty"`
		Provider *string `json:"provider,omitempty"`
	}{IssueIID: issueIID, WaitOnLimit: waitOnLimit, MrReworkEnabled: mrReworkEnabled, Force: force, Harness: harness, Model: model, Effort: effort, Provider: provider}
	if seed != nil {
		reqBody.PlanMD = &seed.PlanMD
		reqBody.Selection = seed.Selection
		if seed.PlannedCommit != "" {
			reqBody.PlannedCommit = &seed.PlannedCommit
		}
		reqBody.RequireBase = seed.RequireBase
	} else if agentSource != "" {
		reqBody.Selection = &apitypes.AgentSelection{Source: agentSource, Exclusions: []string{}}
	}
	if credOverride != nil {
		ov := &createRunCredentialOverride{Mode: credOverride.Mode}
		if credOverride.SecretID != "" {
			sid := credOverride.SecretID
			ov.SecretID = &sid
		}
		reqBody.CredentialOverride = ov
	}
	if err := c.postJSON(ctx, "/api/repos/"+url.PathEscape(repoID)+"/runs", reqBody, &env); err != nil {
		return CreatedRunResult{}, err
	}
	return CreatedRunResult{RunDTO: env.Run, Notice: env.Notice}, nil
}

func (c *HTTPClient) CreateTaskRun(ctx context.Context, repoID, taskContext, baseBranch string, openMR, reviewRequested, thenFixRequested, interactive bool, continuedIssueIID *int64) (CreatedRunResult, error) {
	var env struct {
		Run    apitypes.RunDTO `json:"run"`
		Notice string          `json:"notice"`
	}
	// base_branch is `omitempty` so an unset --base sends no key and the worker
	// branches from the caller's seeded HEAD — the CreateRun tri-state convention: an
	// omitted field means "use the default", present means "this, explicitly". open_mr,
	// review_requested and then_fix_requested are plain bools (a task defaults to no MR,
	// no review, no fix; false is the common, correct value to send).
	reqBody := struct {
		ContinuedIssueIID *int64 `json:"continued_issue_iid,omitempty"`
		Context           string `json:"context"`
		BaseBranch        string `json:"base_branch,omitempty"`
		OpenMr            bool   `json:"open_mr"`
		Interactive       bool   `json:"interactive"`
		ReviewRequested   bool   `json:"review_requested"`
		ThenFixRequested  bool   `json:"then_fix_requested"`
	}{ContinuedIssueIID: continuedIssueIID, Context: taskContext, BaseBranch: baseBranch, OpenMr: openMR, Interactive: interactive, ReviewRequested: reviewRequested, ThenFixRequested: thenFixRequested}
	if err := c.postJSON(ctx, "/api/repos/"+url.PathEscape(repoID)+"/task-runs", reqBody, &env); err != nil {
		return CreatedRunResult{}, err
	}
	return CreatedRunResult{RunDTO: env.Run, Notice: env.Notice}, nil
}

func (c *HTTPClient) GetTaskReview(ctx context.Context, id string) (*apitypes.TaskReviewDTO, error) {
	// The envelope is {"task_review": <dto>|null} — a 200 with task_review:null is a
	// visible-but-unreviewed task, so a nil DTO is returned (the command exits 0 and
	// prints the "no review yet" hint); a 404 arrives as *ExitError{ExitNotFound} from get.
	var env struct {
		TaskReview *apitypes.TaskReviewDTO `json:"task_review"`
	}
	if err := c.get(ctx, "/api/runs/"+url.PathEscape(id)+"/task-review", &env); err != nil {
		return nil, err
	}
	return env.TaskReview, nil
}

func (c *HTTPClient) DispatchTaskRun(ctx context.Context, runID string) (apitypes.RunDTO, error) {
	var env struct {
		Run apitypes.RunDTO `json:"run"`
	}
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(runID)+"/dispatch", nil, &env); err != nil {
		return apitypes.RunDTO{}, err
	}
	return env.Run, nil
}

func (c *HTTPClient) SubmitRunInput(ctx context.Context, runID, kind, body string, sel *apitypes.AgentSelection, discardPendingOutcome bool, expectedGateRevision *int64) (apitypes.RunInputResponse, error) {
	reqBody := apitypes.RunInputRequest{
		Kind:                  kind,
		Body:                  body,
		Selection:             sel,
		DiscardPendingOutcome: discardPendingOutcome,
		ExpectedGateRevision:  expectedGateRevision,
	}
	return c.SubmitRunInputWithOptions(ctx, runID, reqBody)
}

func (c *HTTPClient) SubmitRunInputWithOptions(ctx context.Context, runID string, opts RunInputOptions) (apitypes.RunInputResponse, error) {
	var out apitypes.RunInputResponse
	if err := c.postJSON(ctx, "/api/runs/"+url.PathEscape(runID)+"/inputs", opts, &out); err != nil {
		return apitypes.RunInputResponse{}, err
	}
	return out, nil
}
