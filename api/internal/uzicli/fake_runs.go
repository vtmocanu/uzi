package uzicli

import (
	"context"
	"sort"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// fake_runs.go holds the FakeClient run-lifecycle methods (uzi run / uzi handoff)
// split out of fake.go (PRD #1017).

func (f *FakeClient) ListRuns(ctx context.Context) ([]apitypes.RunListItemDTO, error) {
	f.LastListRunsCtx = ctx
	f.ListRunsCalls++
	if f.Err != nil {
		return nil, f.Err
	}
	return f.Runs, nil
}

// ListRunSummaries mirrors ListRuns over the same seeded f.Runs, projected through
// apitypes.RunSummaryOf, with its own counter and recorded ctx (issue #2661).
func (f *FakeClient) ListRunSummaries(ctx context.Context) ([]apitypes.RunSummaryItemDTO, error) {
	f.LastListRunSummariesCtx = ctx
	f.ListRunSummariesCalls++
	if f.Err != nil {
		return nil, f.Err
	}
	return summariesOf(f.Runs), nil
}

func summariesOf(items []apitypes.RunListItemDTO) []apitypes.RunSummaryItemDTO {
	if items == nil {
		return nil
	}
	out := make([]apitypes.RunSummaryItemDTO, len(items))
	for i, it := range items {
		out[i] = apitypes.RunSummaryOf(it)
	}
	return out
}

func (f *FakeClient) GetRunWithOptions(ctx context.Context, id string, opts RunReadOptions) (apitypes.RunDTO, error) {
	f.LastRunReadOptions = opts
	return f.GetRun(ctx, id)
}

func (f *FakeClient) GetRun(ctx context.Context, id string) (apitypes.RunDTO, error) {
	f.LastGetRunCtx = ctx
	f.RunVerbCalls = append(f.RunVerbCalls, "get_run")
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	// The hook wins over the static map so a sequencing test drives the poll loop
	// directly; it also takes precedence over RunByID for the same reason a test
	// would set it — to return something the static lookup cannot express (a changing
	// status, a transient error).
	if f.GetRunHook != nil {
		return f.GetRunHook(id)
	}
	if r, ok := f.RunByID[id]; ok {
		return r, nil
	}
	return apitypes.RunDTO{}, Exitf(ExitNotFound, "run %s not found", id)
}

func (f *FakeClient) RunLogs(_ context.Context, id string, after int32) ([]apitypes.MessageDTO, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	// The hook wins over the static map so a sequencing test drives the poll loop
	// directly, for the same reason GetRunHook exists — to return something the
	// static filter cannot express (a changing message set across calls).
	if f.RunLogsHook != nil {
		return f.RunLogsHook(id, after)
	}
	msgs := f.LogsByID[id]
	out := make([]apitypes.MessageDTO, 0, len(msgs))
	for _, m := range msgs {
		if m.Seq > after {
			out = append(out, m)
		}
	}
	return out, nil
}

// RunLogsPage mirrors the live single-request paging verb: it runs the SAME
// client-side exclusivity validation as the real client (a forbidden combination
// returns ExitUsage and is NOT recorded, matching the real client which validates
// before the request), then records the query in RunLogsPageCalls and filters the
// seeded LogsByID[id] slice — the same source RunLogs filters — by the query window.
// PayloadMax has no fake behaviour: the fake returns untrimmed DTOs (a test that
// cares seeds PayloadTruncated itself).
func (f *FakeClient) RunLogsPage(_ context.Context, id string, q LogsPageQuery) ([]apitypes.MessageDTO, error) {
	if err := q.validate(); err != nil {
		// A forbidden combination is rejected before any request would be made, so it
		// is NOT recorded — a test asserts zero calls on the bad combo.
		return nil, err
	}
	f.RunLogsPageCalls = append(f.RunLogsPageCalls, q)
	if f.Err != nil {
		return nil, f.Err
	}
	// Work on a seq-sorted copy so the tail / before windows are correct regardless of
	// the seeded order.
	src := f.LogsByID[id]
	sorted := make([]apitypes.MessageDTO, len(src))
	copy(sorted, src)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Seq < sorted[j].Seq })

	var out []apitypes.MessageDTO
	switch {
	case q.Tail > 0:
		// The newest Tail messages, ascending.
		start := len(sorted) - int(q.Tail)
		if start < 0 {
			start = 0
		}
		out = append(out, sorted[start:]...)
	case q.Before > 0:
		// The newest Limit messages with seq < Before, ascending.
		var below []apitypes.MessageDTO
		for _, m := range sorted {
			if m.Seq < q.Before {
				below = append(below, m)
			}
		}
		start := 0
		if q.Limit > 0 && len(below) > int(q.Limit) {
			start = len(below) - int(q.Limit)
		}
		out = append(out, below[start:]...)
	default:
		// After path: messages with seq > After, ascending, capped to Limit if set.
		for _, m := range sorted {
			if m.Seq > q.After {
				out = append(out, m)
			}
			if q.Limit > 0 && len(out) >= int(q.Limit) {
				break
			}
		}
	}
	return out, nil
}

func (f *FakeClient) RunReview(_ context.Context, id string) (*apitypes.ReviewDTO, *apitypes.PendingJudgeDTO, *apitypes.JudgeSkipDTO, error) {
	if f.Err != nil {
		return nil, nil, nil, f.Err
	}
	if r, ok := f.Reviews[id]; ok {
		// r may be nil: a visible-but-unjudged run. The pending judge is looked up
		// independently and may be set alongside either — a nil review with a pending
		// judge is "a verdict is on its way", a non-nil one with a pending judge is a
		// re-judge in flight.
		return r, f.PendingJudges[id], f.JudgeSkips[id], nil
	}
	return nil, nil, nil, Exitf(ExitNotFound, "run %s not found", id)
}

// RunInputs mirrors the live owner-only endpoint: a key present in InputsByID is
// the caller's own run (return its queue, possibly empty); a key absent is a
// non-owner / unknown run → ExitNotFound (exit 4), matching the server's 404.
func (f *FakeClient) RunInputs(_ context.Context, id string) ([]apitypes.SteerInputDTO, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	if in, ok := f.InputsByID[id]; ok {
		return in, nil
	}
	return nil, Exitf(ExitNotFound, "run %s not found", id)
}

// RunInputsMeta is RunInputs plus the canned admin_debug_read marker: RunInputsAdminDebug[id]
// true models a foreign run served under admin run debug. RunInputsMetaCalls counts calls.
func (f *FakeClient) RunInputsMeta(ctx context.Context, id string) ([]apitypes.SteerInputDTO, bool, error) {
	f.RunInputsMetaCalls++
	in, err := f.RunInputs(ctx, id)
	if err != nil {
		return nil, false, err
	}
	return in, f.RunInputsAdminDebug[id], nil
}

// RunLeadConfigHistory mirrors the owner-or-admin endpoint: a key present in LeadConfigHistoryByID
// is a visible run (return its history, possibly empty); a key absent is a non-owner / unknown run
// -> ExitNotFound (exit 4), matching the server's 404. Entries is never nil on the way out.
func (f *FakeClient) RunLeadConfigHistory(_ context.Context, id string) (apitypes.LeadConfigHistoryDTO, error) {
	if f.Err != nil {
		return apitypes.LeadConfigHistoryDTO{}, f.Err
	}
	h, ok := f.LeadConfigHistoryByID[id]
	if !ok {
		return apitypes.LeadConfigHistoryDTO{}, Exitf(ExitNotFound, "run %s not found", id)
	}
	if h.Entries == nil {
		h.Entries = []apitypes.LeadConfigHistoryEntryDTO{}
	}
	return h, nil
}

// SetRunPriority records the (run id, expedite) it was called with and returns the
// canned run. SetRunPriorityErr wins over the blanket Err — mirroring SetDispositionErr
// — so a test can model the non-queued 409 on the WRITE while the capture still proves
// the write was REACHED with the right args.
func (f *FakeClient) SetRunPriority(_ context.Context, id string, expedite bool) (apitypes.RunDTO, error) {
	f.LastPriorityRunID = id
	f.LastPriorityExpedite = expedite
	if f.SetRunPriorityErr != nil {
		return apitypes.RunDTO{}, f.SetRunPriorityErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	return f.PriorityRun, nil
}

// ResumeRunNow records the run id it was called with and returns the canned run.
// ResumeRunNowErr wins over the blanket Err — mirroring SetRunPriorityErr — so a test can
// model the non-held 409 on the write while the capture still proves it was REACHED.
func (f *FakeClient) ResumeRunNow(_ context.Context, id string) (apitypes.RunDTO, error) {
	f.LastResumeRunID = id
	if f.ResumeRunNowErr != nil {
		return apitypes.RunDTO{}, f.ResumeRunNowErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	return f.ResumedRun, nil
}

// PolicyResumeCall records one FakeClient.ResumePolicyHold invocation.
type PolicyResumeCall struct {
	Called                        bool
	ID, Mode, EpisodeID, Guidance string
}

// ResumePolicyHold captures its arguments before the error branch, like ResumeRunNow.
func (f *FakeClient) ResumePolicyHold(_ context.Context, id, mode, episodeID, guidance string) (apitypes.RunDTO, bool, error) {
	f.LastPolicyResume = PolicyResumeCall{Called: true, ID: id, Mode: mode, EpisodeID: episodeID, Guidance: guidance}
	if f.ResumeRunNowErr != nil {
		return apitypes.RunDTO{}, false, f.ResumeRunNowErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, false, f.Err
	}
	return f.ResumedRun, f.PolicyResumeReplay, nil
}

// SetRunCredential records the run id and the resolved override it was called with and
// returns the canned run + warning. It captures BEFORE the error branch (mirroring
// ResumeRunNow) so a test asserting a 409/404/422 still proves the write was reached with
// the right args; SetRunCredentialErr wins over the blanket Err.
func (f *FakeClient) SetRunCredential(_ context.Context, id string, override SetRunCredentialOverride) (apitypes.RunDTO, string, error) {
	f.LastSetTokenRunID = id
	f.RunVerbCalls = append(f.RunVerbCalls, "set_run_credential")
	ov := override
	f.LastSetTokenOverride = &ov
	if f.SetRunCredentialErr != nil {
		return apitypes.RunDTO{}, "", f.SetRunCredentialErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, "", f.Err
	}
	return f.SetTokenRun, f.SetTokenWarning, nil
}

// SetRunMrRework records the run id and the tri-state pointer it was called with and
// returns the canned run. It captures BEFORE the error branch (mirroring SetRunPriority)
// so a test asserting a 404 still proves the write was reached; SetRunMrReworkErr wins
// over the blanket Err.
func (f *FakeClient) SetRunMrRework(_ context.Context, id string, enabled *bool) (apitypes.RunDTO, error) {
	f.LastMrReworkRunID = id
	f.LastMrReworkEnabled = enabled
	if f.SetRunMrReworkErr != nil {
		return apitypes.RunDTO{}, f.SetRunMrReworkErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	return f.MrReworkRun, nil
}

// SetRunCIAutofix records the run id and tri-state pointer before any error branch
// (like SetRunMrRework) and returns the canned result.
func (f *FakeClient) SetRunCIAutofix(_ context.Context, id string, enabled *bool) (SetRunCIAutofixResult, error) {
	f.LastCIAutofixRunID = id
	f.LastCIAutofixEnabled = enabled
	if f.SetRunCIAutofixErr != nil {
		return SetRunCIAutofixResult{}, f.SetRunCIAutofixErr
	}
	if f.Err != nil {
		return SetRunCIAutofixResult{}, f.Err
	}
	return f.CIAutofixResult, nil
}

// RunRework records the run id and guidance it was called with and returns the canned
// run. It captures BEFORE the error branch (mirroring SetRunMrRework) so a test asserting
// a 409/404/400 still proves the write was reached with the right args; RunReworkErr wins
// over the blanket Err. With no explicit error set, an id absent from the run map is a
// 404 (ExitNotFound), matching GetRun/RunInputs' 404 shape.
func (f *FakeClient) RunRework(_ context.Context, runID, guidance string) (CreatedRunResult, error) {
	f.LastReworkRunID = runID
	f.LastReworkGuidance = guidance
	if f.RunReworkErr != nil {
		return CreatedRunResult{}, f.RunReworkErr
	}
	if f.Err != nil {
		return CreatedRunResult{}, f.Err
	}
	if _, ok := f.RunByID[runID]; !ok {
		return CreatedRunResult{}, Exitf(ExitNotFound, "run %s not found", runID)
	}
	return CreatedRunResult{RunDTO: f.ReworkRun, Notice: f.CreatedNotice}, nil
}

// ContinueCompletionDecision records the run id and guidance it was called with and returns the
// canned run. It captures BEFORE the error branch (mirroring RunRework) so a test asserting a
// 409/404/400 still proves the write was reached with the right args; ContinueCompletionDecisionErr
// wins over the blanket Err.
func (f *FakeClient) ContinueCompletionDecision(_ context.Context, id string, guidance string) (apitypes.RunDTO, error) {
	f.LastDecideRunID = id
	f.LastDecideGuidance = guidance
	if f.ContinueCompletionDecisionErr != nil {
		return apitypes.RunDTO{}, f.ContinueCompletionDecisionErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	return f.DecideRun, nil
}

// PartialCompletionDecision records the run id, the keep id set, the (trimmed) reason and the
// fenced contract_revision it was called with and returns the canned DecideRun. It captures BEFORE
// the error branch (mirroring ContinueCompletionDecision) so a test asserting a 409/404/400 still
// proves the write was reached with the right args; PartialCompletionDecisionErr wins over the
// blanket Err.
func (f *FakeClient) PartialCompletionDecision(_ context.Context, id string, keep []string, reason string, contractRevision int) (apitypes.RunDTO, error) {
	f.LastDecideRunID = id
	f.LastDecideKeep = keep
	f.LastDecideReason = reason
	f.LastDecideRevision = contractRevision
	if f.PartialCompletionDecisionErr != nil {
		return apitypes.RunDTO{}, f.PartialCompletionDecisionErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	return f.DecideRun, nil
}

// AcceptCompletionDecision records the run id, the criteria id set, the (trimmed) reason and the
// fenced contract_revision it was called with and returns the canned DecideRun. It captures BEFORE
// the error branch (mirroring PartialCompletionDecision) so a test asserting a 409/404/400 still
// proves the write was reached with the right args; AcceptCompletionDecisionErr wins over the
// blanket Err.
func (f *FakeClient) AcceptCompletionDecision(_ context.Context, id string, criteria []string, reason string, contractRevision int) (apitypes.RunDTO, error) {
	f.LastDecideRunID = id
	f.LastDecideCriteria = criteria
	f.LastDecideReason = reason
	f.LastDecideRevision = contractRevision
	if f.AcceptCompletionDecisionErr != nil {
		return apitypes.RunDTO{}, f.AcceptCompletionDecisionErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	return f.DecideRun, nil
}

func (f *FakeClient) CreateRun(ctx context.Context, repoID string, issueIID int64, waitOnLimit *bool, mrReworkEnabled *bool, force bool, seed *CreateRunSeed, agentSource string, credOverride *CreateRunCredentialOverride, harness, model, effort string) (CreatedRunResult, error) {
	return f.CreateRunWithProvider(ctx, repoID, issueIID, waitOnLimit, mrReworkEnabled, force, seed, agentSource, credOverride, harness, model, effort, nil)
}

func (f *FakeClient) CreateRunWithProvider(_ context.Context, repoID string, issueIID int64, waitOnLimit *bool, mrReworkEnabled *bool, force bool, seed *CreateRunSeed, agentSource string, credOverride *CreateRunCredentialOverride, harness, model, effort string, provider *string) (CreatedRunResult, error) {
	f.LastCreateProvider = provider
	f.LastCreateRepoID = repoID
	f.LastCreateIssueIID = issueIID
	f.LastCreateWaitOnLimit = waitOnLimit
	f.LastCreateMrRework = mrReworkEnabled
	f.LastCreateForce = force
	f.LastCreateSeed = seed
	f.LastCreateAgentSource = agentSource
	f.LastCreateCredOverride = credOverride
	f.LastCreateHarness = harness
	f.LastCreateModel = model
	f.LastCreateEffort = effort
	if f.Err != nil {
		return CreatedRunResult{}, f.Err
	}
	return CreatedRunResult{RunDTO: f.CreatedRun, Notice: f.CreatedNotice}, nil
}

// CreateTaskRun records the handoff-create args and returns CreatedTaskRun. It
// captures BEFORE the error branch (mirroring CreateRun) so a test asserting a
// refusal still proves the write was reached; CreateTaskRunErr wins over Err so a
// 422 can be modelled on this verb alone. It appends "create" to TaskCalls so the
// create → push → dispatch ordering is observable.
func (f *FakeClient) CreateTaskRun(_ context.Context, repoID, taskContext, baseBranch string, openMR, reviewRequested, thenFixRequested, interactive bool, continuedIssueIID *int64) (CreatedRunResult, error) {
	f.LastCreateTaskContinuedIssueIID = continuedIssueIID
	f.LastCreateTaskRepoID = repoID
	f.LastCreateTaskContext = taskContext
	f.LastCreateTaskBaseBranch = baseBranch
	f.LastCreateTaskOpenMr = openMR
	f.LastCreateTaskInteractive = interactive
	f.LastCreateTaskReview = reviewRequested
	f.LastCreateTaskThenFix = thenFixRequested
	f.TaskCalls = append(f.TaskCalls, "create")
	if f.CreateTaskRunErr != nil {
		return CreatedRunResult{}, f.CreateTaskRunErr
	}
	if f.Err != nil {
		return CreatedRunResult{}, f.Err
	}
	return CreatedRunResult{RunDTO: f.CreatedTaskRun, Notice: f.CreatedNotice}, nil
}

// GetTaskReview returns the canned TaskReview (nil ⇒ "no review yet"). GetTaskReviewErr
// wins over Err so a 404 can be modelled on this verb alone; LastTaskReviewID records the
// requested target run id.
func (f *FakeClient) GetTaskReview(_ context.Context, id string) (*apitypes.TaskReviewDTO, error) {
	f.LastTaskReviewID = id
	if f.GetTaskReviewErr != nil {
		return nil, f.GetTaskReviewErr
	}
	if f.Err != nil {
		return nil, f.Err
	}
	return f.TaskReview, nil
}

// DispatchTaskRun records the run id it was asked to dispatch and returns
// DispatchedRun. DispatchTaskRunErr wins over Err so a 404 can be modelled on this
// verb alone; it appends "dispatch" to TaskCalls (after the create and any push)
// so a test can assert the Decision-6 ordering.
func (f *FakeClient) DispatchTaskRun(_ context.Context, runID string) (apitypes.RunDTO, error) {
	f.LastDispatchRunID = runID
	f.TaskCalls = append(f.TaskCalls, "dispatch")
	if f.DispatchTaskRunErr != nil {
		return apitypes.RunDTO{}, f.DispatchTaskRunErr
	}
	if f.Err != nil {
		return apitypes.RunDTO{}, f.Err
	}
	return f.DispatchedRun, nil
}

func (f *FakeClient) SubmitRunInput(ctx context.Context, runID, kind, body string, sel *apitypes.AgentSelection, discardPendingOutcome bool, expectedGateRevision *int64) (apitypes.RunInputResponse, error) {
	return f.SubmitRunInputWithOptions(ctx, runID, RunInputOptions{Kind: kind, Body: body, Selection: sel, DiscardPendingOutcome: discardPendingOutcome, ExpectedGateRevision: expectedGateRevision})
}

func (f *FakeClient) SubmitRunInputWithOptions(_ context.Context, runID string, opts RunInputOptions) (apitypes.RunInputResponse, error) {
	f.LastInputOptions = opts
	kind, body, sel := opts.Kind, opts.Body, opts.Selection
	discardPendingOutcome, expectedGateRevision := opts.DiscardPendingOutcome, opts.ExpectedGateRevision
	f.LastInputRunID = runID
	f.RunVerbCalls = append(f.RunVerbCalls, "submit_run_input")
	f.LastInputKind = kind
	f.LastInputBody = body
	f.LastInputSelection = sel
	f.LastInputDiscardPendingOutcome = discardPendingOutcome
	f.LastInputExpectedGateRevision = expectedGateRevision
	if f.SubmitRunInputErr != nil {
		return apitypes.RunInputResponse{}, f.SubmitRunInputErr
	}
	if f.Err != nil {
		return apitypes.RunInputResponse{}, f.Err
	}
	return f.InputResp, nil
}

// StreamRun replays StreamEvents to a subscriber and then holds the stream open
// until the caller cancels, mirroring a live socket that has simply gone quiet
// rather than one that ended. StreamErr models an unusable socket (the D8
// fall-back-to-polling path); it is returned in preference to Err so a test can
// have the REST reads succeed while only the stream fails, which is exactly the
// degradation the TUI has to handle and which a global Err cannot express.
//
// The events go through NormalizeRunEvent, like the live decode boundary, so a
// fake cannot deliver a frame shape the real client would have made inert.
func (f *FakeClient) StreamRun(ctx context.Context, runID string) (*RunStream, error) {
	f.LastStreamRunID = runID
	if f.StreamErr != nil {
		return nil, f.StreamErr
	}
	if f.Err != nil {
		return nil, f.Err
	}
	return NewRunStream(ctx, f.StreamEvents), nil
}
