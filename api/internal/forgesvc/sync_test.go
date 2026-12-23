package forgesvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forge/forgetest"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakeForge is a mocked Forge whose ListIssues and GetMergeRequest are scripted;
// other methods are unused by the sync/watcher paths under test. The MR-watch
// tests (mr_watch_test.go) drive mr/mrErr and updateErr.
type fakeForge struct {
	forgetest.BaseFake

	issues    []forge.Issue
	listErr   error
	listCalls []forge.ListIssuesOptions
	// states scripts the issue tracker State name ListIssuesWithState reports per issue
	// iid (PRD #4173 M5); a missing iid reports "" (no readable State).
	states map[int64]string

	// PRD #102 M6 Decision 9 made both sync paths issue TWO ListIssues calls: the
	// PRD-labelled one (state=all) and an additive open, no-label one. openIssues /
	// openErr script the SECOND; issues / listErr keep scripting the first, so every
	// pre-M6 test reads as "the open fetch returned nothing", which is a legitimate
	// forge answer and leaves those tests' expectations intact.
	//
	// Kept as two independent pairs on purpose: Decision 11's failure modes are
	// asymmetric, and a fake that can only fail both at once cannot express the one
	// that deletes the backlog.
	openIssues []forge.Issue
	openErr    error

	// Finding fetch (PRD #1183 Child B): both sync paths issue a THIRD ListIssues call
	// keyed on the finding marker label (state=all) so a CLOSED finding issue is
	// observed. It is discriminated from the uzi fetch by its LABEL VALUE
	// (findingLabelFor), NOT by call order, so a swap still routes correctly — the same
	// shape-not-index discipline the open fetch uses. findingIssues is what it returns;
	// findingErr forces it to fail. findingLabel overrides the label the fake routes on
	// and defaults to settings.DefaultFindingLabel, which is exactly what a Service with
	// no configured/overridden finding label resolves to — so a pre-#1183 test that
	// never sets findingIssues gets an empty finding fetch rather than a duplicate of the
	// uzi fetch.
	findingLabel  string
	findingIssues []forge.Issue
	findingErr    error
	// allIssues / allErr script the unfiltered complete-set fetch that group-marker
	// reconciliation makes (no label, all states, no UpdatedAfter).
	allIssues []forge.Issue
	allErr    error

	// MR-close watcher (PRD #24) scripting. mr/mrErr are the default GetMergeRequest
	// result; mrByIID/mrErrByIID override per mrIID (for multi-candidate tests).
	mr                  forge.MergeRequest
	mrErr               error
	mrByIID             map[int64]forge.MergeRequest
	mrErrByIID          map[int64]error
	mrCalls             []int64           // mrIIDs GetMergeRequest was asked for
	onGetMR             func(mrIID int64) // optional hook run after GetMergeRequest records the call
	updateErr           error             // makes AutoMove's UpdateIssueLabels fail (forge-move failure)
	remoteLabels        []string          // optional remote state for partial-failure tests
	removeBeforeFailure bool
	updateCalls         []mrUpdateCall
	// PRD #4691 ordering evidence: when GetMergeRequest returned (one per call) and when each
	// UpdateIssueLabels (the board move) started.
	mrReturnedAt    []time.Time
	updateStartedAt []time.Time

	// Pipeline sync (PRD #6) scripting + capture. pipelineByRef keys on a branch
	// ref, pipelineByMR on an MR iid; a missing key returns ErrNoPipeline (the
	// no-CI case). pipelineRefErr/pipelineMRErr force a fetch error for a key.
	// latestPipeRefs/latestPipeMRs record what was queried (branch-vs-MR routing,
	// cap assertions).
	pipelineByRef  map[string]forge.Pipeline
	pipelineByMR   map[int64]forge.Pipeline
	pipelineRefErr map[string]error
	pipelineMRErr  map[int64]error
	latestPipeRefs []string
	latestPipeMRs  []int64

	// SetIssueLabel (PRD #22 M4) scripting + capture.
	ensureErr   error           // makes SetIssueLabel's EnsureLabels fail
	ensureCalls [][]forge.Label // one entry per EnsureLabels call, for the apply path

	// SetIssueState (PRD #1034 M2) scripting + capture. setStateErr forces the forge
	// close/reopen to fail (the snap-back tests); setStateCalls records every call BY
	// IDENTITY (iid + target state) so a test can assert the forge was called with the
	// right state, or NOT called at all (the idempotency tests).
	setStateErr   error
	setStateCalls []setStateCall

	// PRD link patch (PRD #72 M5) scripting + capture. issueByIID is what GetIssue
	// returns (the LIVE description, deliberately distinct from the run's queue-time
	// snapshot so a test can tell which one the watcher read); getIssueErrByIID
	// forces a read error. descriptionUpdates records every write, by identity.
	issueByIID         map[int64]forge.Issue
	getIssueErrByIID   map[int64]error
	getIssueCalls      []int64
	updateDescErr      error
	descriptionUpdates []descUpdateCall
}

// descUpdateCall records one UpdateIssueDescription invocation. Captured whole so
// assertions can be made by IDENTITY (which issue, what text) rather than by a
// tally, which is satisfiable by the wrong write happening the right number of
// times.
type descUpdateCall struct {
	projectID   int64
	issueIID    int64
	description string
}

// mrUpdateCall records one UpdateIssueLabels invocation so the watcher tests can
// assert the exact label swap AutoMove planned.
type mrUpdateCall struct {
	add    []string
	remove []string
}

func (f *fakeForge) UpdateIssueDescription(_ context.Context, projectID, issueIID int64, description string) error {
	if f.updateDescErr != nil {
		return f.updateDescErr
	}
	f.descriptionUpdates = append(f.descriptionUpdates, descUpdateCall{
		projectID: projectID, issueIID: issueIID, description: description,
	})
	return nil
}

func (f *fakeForge) EnsureLabels(_ context.Context, _ int64, labels []forge.Label) error {
	f.ensureCalls = append(f.ensureCalls, labels)
	return f.ensureErr
}

// setStateCall records one SetIssueState invocation whole, so close/reopen tests can
// assert WHICH issue was flipped to WHICH state — a bare tally would pass on the wrong
// state being sent the right number of times.
type setStateCall struct {
	issueIID int64
	state    forge.IssueState
}

func (f *fakeForge) SetIssueState(_ context.Context, _ int64, issueIID int64, state forge.IssueState) error {
	f.setStateCalls = append(f.setStateCalls, setStateCall{issueIID: issueIID, state: state})
	return f.setStateErr
}
func (f *fakeForge) ListIssues(_ context.Context, _ int64, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	f.listCalls = append(f.listCalls, opts)
	// The additive fetch is the one that asks for open issues and names no label;
	// routing on that shape rather than on call ORDER means a test still discriminates
	// if the two calls are ever swapped.
	if opts.State == forge.StateOpened && len(opts.Labels) == 0 {
		if f.openErr != nil {
			return nil, f.openErr
		}
		return f.openIssues, nil
	}
	// The complete-set fetch used by group-marker reconciliation names no label, no
	// state and no lower bound. It must be routed before the fall-through, which would
	// otherwise answer it with the uzi-labelled set.
	if isUnfilteredList(opts) {
		if f.allErr != nil {
			return nil, f.allErr
		}
		return f.allIssues, nil
	}
	// The finding fetch names the finding marker label (state=all). Route on the LABEL
	// VALUE, not call order, so a reorder still discriminates it from the uzi fetch.
	if len(opts.Labels) == 1 && opts.Labels[0] == f.findingLabelFor() {
		if f.findingErr != nil {
			return nil, f.findingErr
		}
		return f.findingIssues, nil
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.issues, nil
}

// isUnfilteredList reports the shape of the complete-set fetch: every state, no label
// and no UpdatedAfter bound.
func isUnfilteredList(opts forge.ListIssuesOptions) bool {
	return len(opts.Labels) == 0 && opts.State == forge.StateAll && opts.UpdatedAfter == nil
}

// unfilteredListCalls returns just the complete-set fetches, so a test can assert
// that a pass made none (or exactly one) by shape, not by index.
func (f *fakeForge) unfilteredListCalls() []forge.ListIssuesOptions {
	var out []forge.ListIssuesOptions
	for _, c := range f.listCalls {
		if isUnfilteredList(c) {
			out = append(out, c)
		}
	}
	return out
}

// findingLabelFor is the label the fake routes the finding fetch on: the explicit
// override when set, else settings.DefaultFindingLabel (what the Service falls back to
// when no finding label is configured), so the fake and the service agree on which
// third-fetch label means "the finding fetch".
func (f *fakeForge) findingLabelFor() string {
	if f.findingLabel != "" {
		return f.findingLabel
	}
	return settings.DefaultFindingLabel
}

// findingListCalls returns just the finding-labelled ListIssues calls, the sibling of
// prdListCalls/openListCalls for the third fetch. Like them it routes on the call's
// SHAPE (its single finding label), never its index.
func (f *fakeForge) findingListCalls() []forge.ListIssuesOptions {
	var out []forge.ListIssuesOptions
	for _, c := range f.listCalls {
		if len(c.Labels) == 1 && c.Labels[0] == f.findingLabelFor() {
			out = append(out, c)
		}
	}
	return out
}

// prdListCalls returns just the uzi-labelled ListIssues calls, so an assertion about
// the uzi fetch's options is not disturbed by the additive open fetch OR the additive
// finding fetch sitting next to it in listCalls. The finding fetch is also label-shaped,
// so it is excluded by its label value (findingLabelFor) — leaving only the uzi fetch.
func (f *fakeForge) prdListCalls() []forge.ListIssuesOptions {
	var out []forge.ListIssuesOptions
	for _, c := range f.listCalls {
		if len(c.Labels) == 1 && c.Labels[0] == f.findingLabelFor() {
			continue // the finding fetch, not the uzi one — see findingListCalls
		}
		if len(c.Labels) > 0 {
			out = append(out, c)
		}
	}
	return out
}

// openListCalls is prdListCalls' sibling for the additive fetch. Both route on the
// call's SHAPE rather than its index, matching ListIssues above: a per-fetch mark
// assertion has to name which fetch it means, and an index would silently follow
// the wrong one if the two calls were ever reordered.
func (f *fakeForge) openListCalls() []forge.ListIssuesOptions {
	var out []forge.ListIssuesOptions
	for _, c := range f.listCalls {
		if c.State == forge.StateOpened && len(c.Labels) == 0 {
			out = append(out, c)
		}
	}
	return out
}
func (f *fakeForge) GetIssue(_ context.Context, _ int64, issueIID int64) (forge.Issue, error) {
	f.getIssueCalls = append(f.getIssueCalls, issueIID)
	if err := f.getIssueErrByIID[issueIID]; err != nil {
		return forge.Issue{}, err
	}
	if i, ok := f.issueByIID[issueIID]; ok {
		return i, nil
	}
	return forge.Issue{}, nil
}
func (f *fakeForge) UpdateIssueLabels(_ context.Context, _, _ int64, add, remove []string) error {
	f.updateCalls = append(f.updateCalls, mrUpdateCall{add: add, remove: remove})
	f.updateStartedAt = append(f.updateStartedAt, time.Now())
	time.Sleep(50 * time.Millisecond) // lets an ordering test tell "before" from "after" the move
	if f.removeBeforeFailure {
		f.remoteLabels = slices.DeleteFunc(f.remoteLabels, func(label string) bool { return slices.Contains(remove, label) })
	}
	return f.updateErr
}

// MoveToColumn performs the label-backed move over this fake's own label
// methods; the embedded BaseFake cannot dispatch to them.
func (f *fakeForge) ListIssuesWithState(ctx context.Context, p int64, opts forge.ListIssuesOptions) ([]issuesource.StatedIssue, error) {
	issues, err := f.ListIssues(ctx, p, opts)
	if err != nil {
		return nil, err
	}
	out := make([]issuesource.StatedIssue, 0, len(issues))
	for _, is := range issues {
		out = append(out, issuesource.StatedIssue{Issue: is, State: f.states[is.IID]})
	}
	return out, nil
}
func (f *fakeForge) MoveToColumn(ctx context.Context, p, i int64, m forge.ColumnMove) error {
	return forge.MoveByLabels(ctx, f, p, i, m)
}
func (f *fakeForge) GetMergeRequest(_ context.Context, _, mrIID int64) (forge.MergeRequest, error) {
	f.mrCalls = append(f.mrCalls, mrIID)
	if f.onGetMR != nil {
		defer f.onGetMR(mrIID)
	}
	if err, ok := f.mrErrByIID[mrIID]; ok {
		return forge.MergeRequest{}, err
	}
	if mr, ok := f.mrByIID[mrIID]; ok {
		f.mrReturnedAt = append(f.mrReturnedAt, time.Now())
		return mr, nil
	}
	if f.mrErr != nil {
		return forge.MergeRequest{}, f.mrErr
	}
	f.mrReturnedAt = append(f.mrReturnedAt, time.Now())
	return f.mr, nil
}

// Pipeline reads (PRD #6). LatestPipeline/LatestMRPipeline are scriptable via the
// pipelineBy* maps; a missing key is the no-CI case (ErrNoPipeline).
func (f *fakeForge) LatestPipeline(_ context.Context, _ int64, ref string) (forge.Pipeline, error) {
	f.latestPipeRefs = append(f.latestPipeRefs, ref)
	if err, ok := f.pipelineRefErr[ref]; ok {
		return forge.Pipeline{}, err
	}
	if p, ok := f.pipelineByRef[ref]; ok {
		return p, nil
	}
	return forge.Pipeline{}, forge.ErrNoPipeline
}
func (f *fakeForge) LatestMRPipeline(_ context.Context, _, mrIID int64) (forge.Pipeline, error) {
	f.latestPipeMRs = append(f.latestPipeMRs, mrIID)
	if err, ok := f.pipelineMRErr[mrIID]; ok {
		return forge.Pipeline{}, err
	}
	if p, ok := f.pipelineByMR[mrIID]; ok {
		return p, nil
	}
	return forge.Pipeline{}, forge.ErrNoPipeline
}

// fakeStore records what the sync writes, standing in for *store.Queries. The
// MR-close watcher fields (candidates/issue/columns/mrStateWrites) are exercised
// by mr_watch_test.go; the sync tests leave them zero.
type fakeStore struct {
	labelRemovals []store.RemoveCachedIssueLabelParams
	upserts       []store.UpsertIssueParams
	// changedUpserts counts the UpsertIssueIfChanged calls (the linked sync's write); they also land in upserts.
	changedUpserts int
	// changedColumns is the issue_tracker_column each UpsertIssueIfChanged call carried (PRD #4173 M5).
	changedColumns []pgtype.Text
	// columnWrites records SetIssueTrackerColumn calls (a linked move's cache write).
	columnWrites []store.SetIssueTrackerColumnParams
	labelUpserts []store.UpsertIssueLabelsParams // AutoMove / SetIssueLabel writes (PRD #767)
	deleteCalls  []store.DeleteIssuesNotInParams

	// Close/reopen state flips (PRD #1034 M2). stateUpdates records UpdateIssueState
	// (bare close) calls, reopens records ReopenIssueState calls — each by identity so a
	// test can assert the cache flip happened (or did not, the snap-back tests).
	// reopenLabels is the Labels JSON the ReopenIssueState fake echoes on its returned
	// row: the real query leaves labels untouched, so a reopen-to-Backlog test sets this
	// to a column label to prove the subsequent AutoMove clears it. Empty (default) mimics
	// a card that carried no column label while closed.
	stateUpdates []store.UpdateIssueStateParams
	reopens      []store.ReopenIssueStateParams
	reopenLabels []byte

	// MR-close watcher (PRD #24) scripting + capture.
	candidates    []store.ListMRWatchCandidatesRow
	candidatesErr error

	boardFreeCandidates    []store.ListBoardFreeMRStateWatchCandidatesRow
	boardFreeCandidatesErr error
	activeTargetRuns       []store.ListActiveMRTargetRunsRow
	activeTargetErr        error
	activeTargetArgs       []store.ListActiveMRTargetRunsParams
	issue                  store.Issue
	issueErr               error
	columns                []store.BoardColumn
	columnsErr             error
	mrStateWrites          []store.SetRunMRStateParams
	mrStateWriteAt         []time.Time // when each SetRunMRState call happened
	mrStateFailOnce        error       // when set, the FIRST SetRunMRState call fails (args still recorded)
	persistMRState         bool        // when set, a successful SetRunMRState updates the matching board-free candidate's mr_state

	// Pipeline sync (PRD #6) scripting + capture.
	watchedRefs      []store.ListWatchedRunRefsForRepoRow
	watchedRefsErr   error
	watchedRefsParam store.ListWatchedRunRefsForRepoParams // last args (cap/window assertions)
	pipelineUpserts  []store.UpsertPipelineStatusParams
	pipelineDeletes  []store.DeletePipelineStatusesNotInParams

	// CI-fix verification (PRD #6) scripting + capture. stampTarget is returned by
	// FindCIFixStampTarget (with stampTargetErr, default pgx.ErrNoRows meaning "no
	// run awaiting verification"); stamps records StampFixVerdict calls.
	stampTarget    store.Run
	stampTargetErr error
	stampParams    []store.FindCIFixStampTargetParams
	stamps         []store.StampFixVerdictParams

	// CI-autofix loop guard (PRD #71 M4) scripting + capture. autofixDeletes records
	// reset-on-green calls (autofixDeleteRows is what each returns); autofixEvicts
	// records reconcile-eviction calls.
	autofixDeletes    []store.DeleteCIAutofixAttemptParams
	autofixDeleteRows int64
	autofixEvicts     []store.DeleteCIAutofixAttemptsNotInParams

	// Filed→Done sync (PRD #98 M6) scripting + capture. The EDGE SEMANTICS are NOT
	// modelled here — a fake replaying a snapshot as events would test the model rather
	// than the mechanism — so once-only / Undo-sticks / not-overwritten live in the
	// live-DB suite (handler/judge_issue_close_livedb_test.go). What these DO cover is
	// wiring, and TestSyncFiledIssueClosesWiring asserts on every one of them: an
	// unasserted capture field is worse than an honest gap, because it looks like
	// coverage (audit B8).
	closeEdges     []store.ListFiledIssueCloseEdgesRow
	closeEdgesErr  error
	closeEdgeArgs  []store.ListFiledIssueCloseEdgesParams
	closeApplied   []store.ApplyFiledIssueCloseEdgeParams
	closeApplyErr  error
	closeApplyRows store.ApplyFiledIssueCloseEdgeRow

	// PRD-link patch (PRD #72 M5) scripting + capture.
	prdCandidates    []store.ListPRDLinkPatchCandidatesRow
	prdCandidatesErr error
	prdCandidateArgs []store.ListPRDLinkPatchCandidatesParams
	prdSettled       []uuid.UUID
	prdSettleErr     error
	prdHWErr         error
	prdHWCalls       int
	prdHWArgs        []uuid.UUID
}

func (s *fakeStore) UpsertIssue(_ context.Context, arg store.UpsertIssueParams) (store.Issue, error) {
	s.upserts = append(s.upserts, arg)
	// Echo the labels back so the full-sync re-cache returns the synced row.
	return store.Issue{RepoID: arg.RepoID, ForgeIssueIid: arg.ForgeIssueIid, State: arg.State, Labels: arg.Labels}, nil
}
func (s *fakeStore) UpsertIssueIfChanged(_ context.Context, arg store.UpsertIssueIfChangedParams) error {
	s.upserts = append(s.upserts, store.UpsertIssueParams{
		RepoID: arg.RepoID, ForgeIssueIid: arg.ForgeIssueIid, Title: arg.Title, State: arg.State,
		Labels: arg.Labels, AssigneeIds: arg.AssigneeIds, WebUrl: arg.WebUrl, Author: arg.Author,
		HasPrdLink: arg.HasPrdLink, ForgeUpdatedAt: arg.ForgeUpdatedAt, IssueKey: arg.IssueKey,
	})
	s.changedColumns = append(s.changedColumns, arg.IssueTrackerColumn)
	s.changedUpserts++
	return nil
}
func (s *fakeStore) RemoveCachedIssueLabel(_ context.Context, arg store.RemoveCachedIssueLabelParams) (store.Issue, error) {
	s.labelRemovals = append(s.labelRemovals, arg)
	return s.issue, s.issueErr
}

func (s *fakeStore) UpsertIssueLabels(_ context.Context, arg store.UpsertIssueLabelsParams) (store.Issue, error) {
	s.labelUpserts = append(s.labelUpserts, arg)
	row := s.issue
	labels := arg.Labels // INSERT seed when no current row was supplied
	if row.RepoID == arg.RepoID && row.ForgeIssueIid == arg.ForgeIssueIid {
		var current, add, remove []string
		if err := json.Unmarshal(row.Labels, &current); err != nil {
			return store.Issue{}, err
		}
		if err := json.Unmarshal(arg.AddLabels, &add); err != nil {
			return store.Issue{}, err
		}
		if err := json.Unmarshal(arg.RemoveLabels, &remove); err != nil {
			return store.Issue{}, err
		}
		next := make([]string, 0, len(current)+len(add))
		for _, label := range current {
			if !slices.Contains(remove, label) {
				next = append(next, label)
			}
		}
		for _, label := range add {
			if !slices.Contains(next, label) {
				next = append(next, label)
			}
		}
		labels, _ = json.Marshal(next)
	}
	row.RepoID, row.ForgeIssueIid, row.Title, row.State = arg.RepoID, arg.ForgeIssueIid, arg.Title, arg.State
	row.Labels, row.WebUrl, row.Author = labels, arg.WebUrl, arg.Author
	row.HasPrdLink, row.ForgeUpdatedAt = arg.HasPrdLink, arg.ForgeUpdatedAt
	s.issue = row
	return row, nil
}
func (s *fakeStore) UpdateIssueState(_ context.Context, arg store.UpdateIssueStateParams) (store.Issue, error) {
	s.stateUpdates = append(s.stateUpdates, arg)
	// Echo the flip back so CloseIssue's returned row reflects the new state.
	return store.Issue{RepoID: arg.RepoID, ForgeIssueIid: arg.ForgeIssueIid, State: arg.State}, nil
}
func (s *fakeStore) ReopenIssueState(_ context.Context, arg store.ReopenIssueStateParams) (store.Issue, error) {
	s.reopens = append(s.reopens, arg)
	// Echo an opened row with board_position nulled (the query's contract), so AutoMove
	// runs against a struct whose State is "opened" — the clobber-regression depends on
	// this being the row the service threads into AutoMove. Labels come from reopenLabels
	// (the real query leaves them untouched); default empty mimics a card with no column.
	return store.Issue{RepoID: arg.RepoID, ForgeIssueIid: arg.ForgeIssueIid, State: string(forge.StateOpened), Labels: s.reopenLabels}, nil
}
func (s *fakeStore) SetIssueTrackerColumn(_ context.Context, arg store.SetIssueTrackerColumnParams) (store.Issue, error) {
	s.columnWrites = append(s.columnWrites, arg)
	row := s.issue
	row.RepoID, row.ForgeIssueIid = arg.RepoID, arg.ForgeIssueIid
	row.IssueTrackerColumn = pgtype.Text{String: arg.IssueTrackerColumn, Valid: arg.IssueTrackerColumn != ""}
	return row, nil
}
func (s *fakeStore) DeleteIssuesNotIn(_ context.Context, arg store.DeleteIssuesNotInParams) (int64, error) {
	s.deleteCalls = append(s.deleteCalls, arg)
	return 0, nil
}
func (s *fakeStore) ListMRWatchCandidates(context.Context, uuid.UUID) ([]store.ListMRWatchCandidatesRow, error) {
	return s.candidates, s.candidatesErr
}
func (s *fakeStore) ListBoardFreeMRStateWatchCandidates(context.Context, uuid.UUID) ([]store.ListBoardFreeMRStateWatchCandidatesRow, error) {
	return s.boardFreeCandidates, s.boardFreeCandidatesErr
}

// ListActiveMRTargetRuns mimics the store query: runs with id > AfterID in id order, LIMIT 33.
// activeTargetRuns must be seeded in ascending id order.
func (s *fakeStore) ListActiveMRTargetRuns(_ context.Context, arg store.ListActiveMRTargetRunsParams) ([]store.ListActiveMRTargetRunsRow, error) {
	s.activeTargetArgs = append(s.activeTargetArgs, arg)
	if s.activeTargetErr != nil {
		return nil, s.activeTargetErr
	}
	var out []store.ListActiveMRTargetRunsRow
	for _, r := range s.activeTargetRuns {
		if bytes.Compare(r.ID[:], arg.AfterID[:]) > 0 {
			out = append(out, r)
		}
	}
	if len(out) > 33 {
		out = out[:33]
	}
	return out, nil
}
func (s *fakeStore) GetIssueByIID(context.Context, store.GetIssueByIIDParams) (store.Issue, error) {
	return s.issue, s.issueErr
}
func (s *fakeStore) ListBoardColumns(context.Context, uuid.UUID) ([]store.BoardColumn, error) {
	return s.columns, s.columnsErr
}
func (s *fakeStore) SetRunMRState(_ context.Context, arg store.SetRunMRStateParams) (int64, error) {
	s.mrStateWrites = append(s.mrStateWrites, arg)
	s.mrStateWriteAt = append(s.mrStateWriteAt, time.Now())
	if s.mrStateFailOnce != nil && len(s.mrStateWrites) == 1 {
		return 0, s.mrStateFailOnce
	}
	if s.persistMRState {
		for i := range s.boardFreeCandidates {
			if s.boardFreeCandidates[i].ID == arg.ID {
				s.boardFreeCandidates[i].MrState = pgtype.Text{String: arg.MrState, Valid: true}
			}
		}
	}
	return 1, nil
}
func (s *fakeStore) ListWatchedRunRefsForRepo(_ context.Context, arg store.ListWatchedRunRefsForRepoParams) ([]store.ListWatchedRunRefsForRepoRow, error) {
	s.watchedRefsParam = arg
	refs := s.watchedRefs
	if arg.MaxRefs > 0 && len(refs) > int(arg.MaxRefs) {
		refs = refs[:arg.MaxRefs] // the query's LIMIT
	}
	return refs, s.watchedRefsErr
}
func (s *fakeStore) UpsertPipelineStatus(_ context.Context, arg store.UpsertPipelineStatusParams) (store.PipelineStatus, error) {
	s.pipelineUpserts = append(s.pipelineUpserts, arg)
	return store.PipelineStatus{RepoID: arg.RepoID, Ref: arg.Ref, PipelineID: arg.PipelineID, Status: arg.Status}, nil
}
func (s *fakeStore) DeletePipelineStatusesNotIn(_ context.Context, arg store.DeletePipelineStatusesNotInParams) (int64, error) {
	s.pipelineDeletes = append(s.pipelineDeletes, arg)
	return 0, nil
}
func (s *fakeStore) FindCIFixStampTarget(_ context.Context, arg store.FindCIFixStampTargetParams) (store.Run, error) {
	s.stampParams = append(s.stampParams, arg)
	if s.stampTargetErr != nil {
		return store.Run{}, s.stampTargetErr
	}
	if s.stampTarget.ID == (uuid.UUID{}) {
		return store.Run{}, pgx.ErrNoRows // no ci_fix run awaiting verification
	}
	return s.stampTarget, nil
}
func (s *fakeStore) StampFixVerdict(_ context.Context, arg store.StampFixVerdictParams) (int64, error) {
	s.stamps = append(s.stamps, arg)
	return 1, nil
}
func (s *fakeStore) DeleteCIAutofixAttempt(_ context.Context, arg store.DeleteCIAutofixAttemptParams) (int64, error) {
	s.autofixDeletes = append(s.autofixDeletes, arg)
	return s.autofixDeleteRows, nil
}
func (s *fakeStore) DeleteCIAutofixAttemptsNotIn(_ context.Context, arg store.DeleteCIAutofixAttemptsNotInParams) (int64, error) {
	s.autofixEvicts = append(s.autofixEvicts, arg)
	return 0, nil
}
func (s *fakeStore) ListFiledIssueCloseEdges(_ context.Context, arg store.ListFiledIssueCloseEdgesParams) ([]store.ListFiledIssueCloseEdgesRow, error) {
	s.closeEdgeArgs = append(s.closeEdgeArgs, arg)
	return s.closeEdges, s.closeEdgesErr
}
func (s *fakeStore) ApplyFiledIssueCloseEdge(_ context.Context, arg store.ApplyFiledIssueCloseEdgeParams) (store.ApplyFiledIssueCloseEdgeRow, error) {
	s.closeApplied = append(s.closeApplied, arg)
	return s.closeApplyRows, s.closeApplyErr
}

// The findings Filed→Done sync (PRD #1183 M3) is covered by a live-DB test against real Postgres
// (finding_issue_close_livedb_test.go), the same way the judge sync's edge semantics live in a
// live-DB test; these stubs exist only so *fakeStore keeps satisfying the widened IssueStore.
func (s *fakeStore) ListFindingIssueCloseEdges(_ context.Context, _ uuid.UUID) ([]store.ListFindingIssueCloseEdgesRow, error) {
	return nil, nil
}
func (s *fakeStore) ApplyFindingIssueCloseEdge(_ context.Context, _ uuid.UUID) (pgtype.Text, error) {
	return pgtype.Text{}, nil
}

// prdKeyCmp orders (created_at, id) keys like Postgres: a NegativeInfinity
// timestamp sorts below every finite one, PositiveInfinity above, and uuids compare
// bytewise.
func prdKeyCmp(aT pgtype.Timestamptz, aID uuid.UUID, bT pgtype.Timestamptz, bID uuid.UUID) int {
	rank := func(t pgtype.Timestamptz) int {
		switch t.InfinityModifier {
		case pgtype.NegativeInfinity:
			return -1
		case pgtype.Infinity:
			return 1
		}
		return 0
	}
	if ra, rb := rank(aT), rank(bT); ra != rb {
		return ra - rb
	}
	if c := aT.Time.Compare(bT.Time); c != 0 {
		return c
	}
	return bytes.Compare(aID[:], bID[:])
}

// ListPRDLinkPatchCandidates mimics the query's keyset window, ordering and LIMIT.
func (s *fakeStore) ListPRDLinkPatchCandidates(_ context.Context, arg store.ListPRDLinkPatchCandidatesParams) ([]store.ListPRDLinkPatchCandidatesRow, error) {
	s.prdCandidateArgs = append(s.prdCandidateArgs, arg)
	if s.prdCandidatesErr != nil {
		return nil, s.prdCandidatesErr
	}
	var out []store.ListPRDLinkPatchCandidatesRow
	for _, c := range s.prdCandidates {
		if prdKeyCmp(c.CreatedAt, c.ID, arg.AfterCreatedAt, arg.AfterID) <= 0 {
			continue
		}
		if prdKeyCmp(c.CreatedAt, c.ID, arg.HwCreatedAt, arg.HwID) > 0 {
			continue
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b store.ListPRDLinkPatchCandidatesRow) int {
		return prdKeyCmp(a.CreatedAt, a.ID, b.CreatedAt, b.ID)
	})
	if int(arg.Lim) < len(out) {
		out = out[:arg.Lim]
	}
	return out, nil
}

// GetPRDLinkPatchHighWater returns the newest unsettled candidate key, or
// pgx.ErrNoRows when none is pending.
func (s *fakeStore) GetPRDLinkPatchHighWater(_ context.Context, repoID uuid.UUID) (store.GetPRDLinkPatchHighWaterRow, error) {
	s.prdHWCalls++
	s.prdHWArgs = append(s.prdHWArgs, repoID)
	if s.prdHWErr != nil {
		return store.GetPRDLinkPatchHighWaterRow{}, s.prdHWErr
	}
	var best *store.ListPRDLinkPatchCandidatesRow
	for i := range s.prdCandidates {
		c := &s.prdCandidates[i]
		if best == nil || prdKeyCmp(c.CreatedAt, c.ID, best.CreatedAt, best.ID) > 0 {
			best = c
		}
	}
	if best == nil {
		return store.GetPRDLinkPatchHighWaterRow{}, pgx.ErrNoRows
	}
	return store.GetPRDLinkPatchHighWaterRow{CreatedAt: best.CreatedAt, ID: best.ID}, nil
}

// SettlePRDLinkPatch ACTUALLY APPLIES the settle by removing the row from the
// candidate set, mimicking the query's `prd_patch_settled_at IS NULL` predicate.
//
// This is not fake-realism for its own sake. §3.7's "run a second tick, expect zero
// further forge calls" passes VACUOUSLY against a fake whose settle is a no-op —
// tick 2 would re-enumerate the same row, re-patch it, and the test would still see
// "no NEW calls" only if it counted wrongly. Applying the settle is what makes tick
// 2 return nothing BECAUSE OF tick 1, which is the property under test.
func (s *fakeStore) SettlePRDLinkPatch(_ context.Context, id uuid.UUID) (int64, error) {
	if s.prdSettleErr != nil {
		return 0, s.prdSettleErr
	}
	s.prdSettled = append(s.prdSettled, id)
	kept := s.prdCandidates[:0]
	var n int64
	for _, c := range s.prdCandidates {
		if c.ID == id {
			n = 1
			continue
		}
		kept = append(kept, c)
	}
	s.prdCandidates = kept
	return n, nil
}

// fakeReworkCanceller is a ReworkCanceller (forgesvc/service.go) stand-in for the
// board-free MR-state recorder tests (PRD #908): it records the mrIIDs it was asked to
// cancel, in order, and can be forced to fail (err) to exercise the leave-unadvanced
// retry contract on the opened->closed / ->merged cancel path.
type fakeReworkCanceller struct {
	calls   []int64     // mrIIDs cancelled, in order
	reasons []string    // the reason passed with each call, in order (issue #4616)
	started []time.Time // when each call started (PRD #4691 ordering evidence)
	err     error       // when non-nil, forces every CancelReworkForMR to fail
}

func (c *fakeReworkCanceller) CancelReworkForMR(_ context.Context, _ uuid.UUID, mrIID int64, reason string) error {
	c.calls = append(c.calls, mrIID)
	c.reasons = append(c.reasons, reason)
	c.started = append(c.started, time.Now())
	time.Sleep(50 * time.Millisecond) // lets an ordering test tell "before" from "after" the cancel
	return c.err
}

// boardFreeCand builds a ListBoardFreeMRStateWatchCandidates row for the board-free
// recorder tests (PRD #908). stored==nil models a NULL mr_state (Valid=false, the
// bootstrap case); a non-nil pointer models a stored value.
func boardFreeCand(runID uuid.UUID, mrIID int64, stored *string) store.ListBoardFreeMRStateWatchCandidatesRow {
	row := store.ListBoardFreeMRStateWatchCandidatesRow{
		ID:    runID,
		MrIid: pgtype.Int8{Int64: mrIID, Valid: true},
	}
	if stored != nil {
		row.MrState = pgtype.Text{String: *stored, Valid: true}
	}
	return row
}

// fakeLabels is a fixed LabelConfig for the sync tests. finding is optional: left
// empty it makes FindingLabel return "", which the Service resolves to
// settings.DefaultFindingLabel — the same value the fakeForge's finding fetch routes
// on by default, so the two agree without either being set explicitly.
type fakeLabels struct{ uzi, finding string }

func (f fakeLabels) UziLabel(context.Context) (string, error)     { return f.uzi, nil }
func (f fakeLabels) FindingLabel(context.Context) (string, error) { return f.finding, nil }

func newTestService(st IssueStore) *Service {
	// box is nil: FullSync/IncrementalSync operate on a passed-in Forge and
	// never touch the encryption box. Labels resolve to the default so the
	// existing filter assertions hold.
	return New(st, nil, time.Second, fakeLabels{uzi: settings.DefaultUziLabel})
}

func issueAt(iid int64, updated time.Time) forge.Issue {
	return forge.Issue{IID: iid, Title: "t", State: "opened", UpdatedAt: updated}
}

func TestFullSyncEvictsAbsent(t *testing.T) {
	st := &fakeStore{}
	svc := newTestService(st)
	f := &fakeForge{issues: []forge.Issue{issueAt(1, time.Unix(100, 0)), issueAt(2, time.Unix(200, 0))}}

	if _, err := svc.FullSync(context.Background(), uuid.New(), 7, f); err != nil {
		t.Fatalf("FullSync: %v", err)
	}
	if len(st.upserts) != 2 {
		t.Fatalf("expected 2 upserts, got %d", len(st.upserts))
	}
	if len(st.deleteCalls) != 1 {
		t.Fatalf("expected exactly one eviction call, got %d", len(st.deleteCalls))
	}
	got := st.deleteCalls[0].KeepIids
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("eviction keep-set = %v, want [1 2]", got)
	}
}

func TestFullSyncNoEvictionOnListError(t *testing.T) {
	st := &fakeStore{}
	svc := newTestService(st)
	f := &fakeForge{listErr: errors.New("forge down")}

	if _, err := svc.FullSync(context.Background(), uuid.New(), 7, f); err == nil {
		t.Fatal("expected FullSync to propagate the list error")
	}
	// The critical guarantee: a failed fetch must not evict the cache.
	if len(st.deleteCalls) != 0 {
		t.Fatalf("eviction ran despite a fetch error: %+v", st.deleteCalls)
	}
	if len(st.upserts) != 0 {
		t.Fatalf("upserts ran despite a fetch error: %+v", st.upserts)
	}
}

func TestFullSyncEmptySuccessEvictsAll(t *testing.T) {
	st := &fakeStore{}
	svc := newTestService(st)
	f := &fakeForge{issues: nil} // clean fetch, zero PRD issues → forge is empty

	if _, err := svc.FullSync(context.Background(), uuid.New(), 7, f); err != nil {
		t.Fatalf("FullSync: %v", err)
	}
	if len(st.deleteCalls) != 1 || len(st.deleteCalls[0].KeepIids) != 0 {
		t.Fatalf("empty clean fetch should evict all (keep=[]), got %+v", st.deleteCalls)
	}
}

// TestIncrementalSyncAdvancesHWM: the PRD fetch's mark advances to its own batch
// max. The caller's two marks DIFFER, and the open fetch returns nothing, so what
// is proven is per-field: PRD moves to 2000 while Open stays at the 900 it was
// given. With one shared mark, or with the open half folded in, Open would move too.
func TestIncrementalSyncAdvancesHWM(t *testing.T) {
	st := &fakeStore{}
	svc := newTestService(st)
	t1 := time.Unix(1000, 0)
	t2 := time.Unix(2000, 0)
	f := &fakeForge{issues: []forge.Issue{issueAt(1, t1), issueAt(2, t2)}}

	start := Marks{PRD: time.Unix(500, 0), Open: time.Unix(900, 0)}
	got, err := svc.IncrementalSync(context.Background(), uuid.New(), 7, f, start)
	if err != nil {
		t.Fatalf("IncrementalSync: %v", err)
	}
	if !got.PRD.Equal(t2) {
		t.Fatalf("PRD mark = %v, want max updated_at %v", got.PRD, t2)
	}
	if !got.Open.Equal(start.Open) {
		t.Fatalf("Open mark = %v, want it held at %v — an empty fetch is no evidence", got.Open, start.Open)
	}
	// A non-zero mark must be sent as updated_after (server-clock boundary).
	prd := f.prdListCalls()
	if len(prd) != 1 || prd[0].UpdatedAfter == nil || !prd[0].UpdatedAfter.Equal(start.PRD) {
		t.Fatalf("expected updated_after=%v, got %+v", start.PRD, prd)
	}
	// The PRD fetch leaves State at its zero value, which is StateAll: the Closed
	// column depends on seeing closed PRD issues, and M6's additive fetch is a
	// SECOND call rather than a narrowing of this one.
	if prd[0].State != forge.StateAll {
		t.Fatalf("PRD fetch state = %q, want StateAll", prd[0].State)
	}
	if len(prd[0].Labels) != 1 || prd[0].Labels[0] != settings.DefaultUziLabel {
		t.Fatalf("expected PRD label filter, got %v", prd[0].Labels)
	}
}

// TestSyncFiltersOnConfiguredLabel proves the sync queries the label the settings
// resolver reports, not a hardcoded constant (PRD #19 M2): a service configured
// with a custom label filters ListIssues on it in both sync paths.
func TestSyncFiltersOnConfiguredLabel(t *testing.T) {
	const custom = "Feature"
	svc := New(&fakeStore{}, nil, time.Second, fakeLabels{uzi: custom})

	full := &fakeForge{}
	if _, err := svc.FullSync(context.Background(), uuid.New(), 7, full); err != nil {
		t.Fatalf("FullSync: %v", err)
	}
	if fc := full.prdListCalls(); len(fc) != 1 || len(fc[0].Labels) != 1 || fc[0].Labels[0] != custom {
		t.Fatalf("FullSync label filter = %+v, want one call with [%s]", fc, custom)
	}

	inc := &fakeForge{}
	if _, err := svc.IncrementalSync(context.Background(), uuid.New(), 7, inc, Marks{}); err != nil {
		t.Fatalf("IncrementalSync: %v", err)
	}
	if ic := inc.prdListCalls(); len(ic) != 1 || len(ic[0].Labels) != 1 || ic[0].Labels[0] != custom {
		t.Fatalf("IncrementalSync label filter = %+v, want one call with [%s]", ic, custom)
	}
}

// TestSyncFallsBackToDefaultLabel proves a nil resolver degrades to the
// compiled-in default rather than filtering on an empty label.
func TestSyncFallsBackToDefaultLabel(t *testing.T) {
	svc := New(&fakeStore{}, nil, time.Second, nil)
	f := &fakeForge{}
	if _, err := svc.FullSync(context.Background(), uuid.New(), 7, f); err != nil {
		t.Fatalf("FullSync: %v", err)
	}
	if fc := f.prdListCalls(); len(fc) != 1 || len(fc[0].Labels) != 1 || fc[0].Labels[0] != settings.DefaultUziLabel {
		t.Fatalf("nil resolver label filter = %+v, want one call with [%s]", fc, settings.DefaultUziLabel)
	}
}

// TestIncrementalSyncKeepsHWMWhenBatchOlder: monotonicity, per field. The two
// caller marks differ so a returned pair that collapsed them (either direction)
// fails here rather than reading as "no regression".
func TestIncrementalSyncKeepsHWMWhenBatchOlder(t *testing.T) {
	st := &fakeStore{}
	svc := newTestService(st)
	f := &fakeForge{issues: []forge.Issue{issueAt(1, time.Unix(100, 0))}}

	start := Marks{PRD: time.Unix(9000, 0), Open: time.Unix(8000, 0)} // newer than anything returned
	got, err := svc.IncrementalSync(context.Background(), uuid.New(), 7, f, start)
	if err != nil {
		t.Fatalf("IncrementalSync: %v", err)
	}
	if !got.PRD.Equal(start.PRD) || !got.Open.Equal(start.Open) {
		t.Fatalf("marks should not regress: got %+v, want %+v", got, start)
	}
}

// TestIncrementalSyncZeroHWMSendsNoLowerBound: the zero guard is PER FIELD, and
// the table runs BOTH mixed directions plus the both-zero base case. The
// symmetry is the point and it is what the docstring on IncrementalSync claims
// ("a zero mark sends no updated_after on ITS OWN fetch and leaves the other's
// bound alone"), so pinning only the PRD direction leaves half a load-bearing
// comment unpinned — and, concretely, leaves `openOpts.UpdatedAfter = &m.Open`
// with no IsZero guard at all indistinguishable from the correct code.
//
// Each mixed row also discriminates a different single-shared-guard bug: with one
// `if !m.PRD.IsZero()` covering both, row 1 drops the open bound and re-reads the
// whole open set; with one `if !m.Open.IsZero()`, row 2 does the same to the PRD
// fetch.
func TestIncrementalSyncZeroHWMSendsNoLowerBound(t *testing.T) {
	set := time.Unix(900, 0)
	cases := []struct {
		name             string
		start            Marks
		wantPRD, wantOpn *time.Time // nil = the fetch must carry NO lower bound
	}{
		{"PRD zero, Open set", Marks{Open: set}, nil, &set},
		{"Open zero, PRD set", Marks{PRD: set}, &set, nil},
		{"both zero: neither fetch is bounded", Marks{}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService(&fakeStore{})
			f := &fakeForge{issues: []forge.Issue{issueAt(1, time.Unix(100, 0))}}

			if _, err := svc.IncrementalSync(context.Background(), uuid.New(), 7, f, tc.start); err != nil {
				t.Fatalf("IncrementalSync: %v", err)
			}
			prd, open := f.prdListCalls(), f.openListCalls()
			if len(prd) != 1 || len(open) != 1 {
				t.Fatalf("expected one PRD and one open fetch, got %d/%d: %+v", len(prd), len(open), f.listCalls)
			}
			assertBound(t, "PRD", prd[0].UpdatedAfter, tc.wantPRD)
			assertBound(t, "open", open[0].UpdatedAfter, tc.wantOpn)
		})
	}
}

// boardColumns builds the []store.BoardColumn AutoMove reads (only LabelName is
// consulted) from the default column names plus any extra custom names a case
// needs. AutoMove's columnSet is what makes a label a "column label", so a target
// must appear here to be planned as a column move.
func boardColumns(extra ...string) []store.BoardColumn {
	names := append([]string{"Planned", "In Progress", "Human Review", "Later"}, extra...)
	cols := make([]store.BoardColumn, 0, len(names))
	for _, n := range names {
		cols = append(cols, store.BoardColumn{LabelName: n})
	}
	return cols
}

// autoMoveIssue builds a cached issue whose Labels JSON is exactly labels, so a
// case controls whether the target column is already present.
func autoMoveIssue(t *testing.T, labels ...string) store.Issue {
	t.Helper()
	raw, err := json.Marshal(labels)
	if err != nil {
		t.Fatalf("marshal labels: %v", err)
	}
	return store.Issue{RepoID: uuid.New(), ForgeIssueIid: 42, Title: "t", State: "opened", Labels: raw}
}

// TestAutoMoveEnsuresTargetColumnLabel proves AutoMove now EnsureLabels the
// target column before writing it (mirroring SetIssueLabel), so a manual drag to
// a column whose forge label is missing or drifted recreates it — with the right
// color — instead of failing the UpdateIssueLabels write. It also pins the cheap
// path: an empty add (already in the target column) ensures nothing.
func TestAutoMoveEnsuresTargetColumnLabel(t *testing.T) {
	t.Run("recreates a default column with its pinned color", func(t *testing.T) {
		st := &fakeStore{}
		svc := newTestService(st)
		f := &fakeForge{}
		issue := autoMoveIssue(t) // no cached labels: the target is absent

		if _, err := svc.AutoMove(context.Background(), f, 7, issue, boardColumns(), "Planned"); err != nil {
			t.Fatalf("AutoMove: %v", err)
		}
		if len(f.ensureCalls) != 1 {
			t.Fatalf("expected exactly one EnsureLabels call, got %d: %+v", len(f.ensureCalls), f.ensureCalls)
		}
		got := f.ensureCalls[0]
		if len(got) != 1 || got[0].Name != "Planned" || got[0].Color != "#6699cc" {
			t.Fatalf("ensured label = %+v, want [{Planned #6699cc}]", got)
		}
		if len(f.updateCalls) != 1 || len(f.updateCalls[0].add) != 1 || f.updateCalls[0].add[0] != "Planned" {
			t.Fatalf("update add = %+v, want [Planned]", f.updateCalls)
		}
	})

	t.Run("custom column falls back to grey", func(t *testing.T) {
		st := &fakeStore{}
		svc := newTestService(st)
		f := &fakeForge{}
		issue := autoMoveIssue(t) // Triage not cached

		if _, err := svc.AutoMove(context.Background(), f, 7, issue, boardColumns("Triage"), "Triage"); err != nil {
			t.Fatalf("AutoMove: %v", err)
		}
		if len(f.ensureCalls) != 1 {
			t.Fatalf("expected exactly one EnsureLabels call, got %d: %+v", len(f.ensureCalls), f.ensureCalls)
		}
		got := f.ensureCalls[0]
		if len(got) != 1 || got[0].Name != "Triage" || got[0].Color != DefaultColumnColor {
			t.Fatalf("ensured label = %+v, want [{Triage %s}]", got, DefaultColumnColor)
		}
	})

	t.Run("an EnsureLabels error blocks the move", func(t *testing.T) {
		st := &fakeStore{}
		svc := newTestService(st)
		f := &fakeForge{ensureErr: errors.New("forge down")}
		issue := autoMoveIssue(t) // target absent, so EnsureLabels runs

		if _, err := svc.AutoMove(context.Background(), f, 7, issue, boardColumns(), "Planned"); err == nil {
			t.Fatal("expected AutoMove to propagate the EnsureLabels error")
		}
		if len(f.updateCalls) != 0 {
			t.Fatalf("UpdateIssueLabels ran despite the ensure error: %+v", f.updateCalls)
		}
		if len(st.labelUpserts) != 0 {
			t.Fatalf("cache upsert ran despite the ensure error: %+v", st.labelUpserts)
		}
	})

	t.Run("no ensure when already in the target column", func(t *testing.T) {
		st := &fakeStore{}
		svc := newTestService(st)
		f := &fakeForge{}
		issue := autoMoveIssue(t, "Planned") // already in target: add is empty

		if _, err := svc.AutoMove(context.Background(), f, 7, issue, boardColumns(), "Planned"); err != nil {
			t.Fatalf("AutoMove: %v", err)
		}
		if len(f.ensureCalls) != 0 {
			t.Fatalf("expected no EnsureLabels call (empty add), got %+v", f.ensureCalls)
		}
	})
}

// moveRecordingForge records the ColumnMove each MoveToColumn receives, then
// delegates to fakeForge's label-backed move.
type moveRecordingForge struct {
	fakeForge
	moves []forge.ColumnMove
}

func (f *moveRecordingForge) MoveToColumn(ctx context.Context, p, i int64, m forge.ColumnMove) error {
	f.moves = append(f.moves, m)
	return f.fakeForge.MoveToColumn(ctx, p, i, m)
}

// TestAutoMovePassesTargetAsMoveColumn pins the Column AutoMove hands to the
// issue tracker: the target column's name, and "" for the Open target. An issue
// tracker with its own workflow field reads only this field.
func TestAutoMovePassesTargetAsMoveColumn(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		labels       []string
	}{
		{"named column", "Planned", nil},
		{"open target", "", []string{"Planned"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService(&fakeStore{})
			f := &moveRecordingForge{}
			if _, err := svc.AutoMove(context.Background(), f, 7, autoMoveIssue(t, tc.labels...), boardColumns(), tc.target); err != nil {
				t.Fatalf("AutoMove: %v", err)
			}
			if len(f.moves) != 1 {
				t.Fatalf("MoveToColumn calls = %d, want 1: %+v", len(f.moves), f.moves)
			}
			if f.moves[0].Column != tc.target {
				t.Fatalf("ColumnMove.Column = %q, want %q", f.moves[0].Column, tc.target)
			}
		})
	}
}

// assertBound compares one fetch's UpdatedAfter against a want, where nil means
// "this fetch must carry no lower bound at all". Split out so the nil case is
// asserted as deliberately as the set case: `got != nil` on its own reads as a
// guard against a crash rather than as the property under test.
func assertBound(t *testing.T, which string, got, want *time.Time) {
	t.Helper()
	switch {
	case want == nil && got != nil:
		t.Errorf("%s fetch updated_after = %v, want NO lower bound — a zero mark must not be sent, and the OTHER field being set must not supply one", which, got)
	case want != nil && got == nil:
		t.Errorf("%s fetch carried no updated_after, want %v — the other field's zero must not unbound this one", which, want)
	case want != nil && got != nil && !got.Equal(*want):
		t.Errorf("%s fetch updated_after = %v, want %v", which, got, want)
	}
}
