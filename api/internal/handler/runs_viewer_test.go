package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// viewerOverlayDB is a store.DBTX answering the four owner-scoped overlay reads the run list makes
// through Handler.q: account cooldown, forge-origin cooldown, publication intent and queue reason.
// Like the SQL behind each read it returns a row only for a run it was asked about AND only when
// the user id it was given is the owner's, so a read made without the viewer bound into ctx (a zero
// user id, or no overlay read at all) finds nothing. Any other statement fails with an error.
type viewerOverlayDB struct {
	owner     uuid.UUID
	cooldowns []store.ListRunAccountCooldownsRow
	forge     []store.ListOwnerRunForgeOriginCooldownsRow
	intents   []store.ListOwnerRunPublicationIntentsRow
	queue     []store.ListRunAdmissionQueueReasonsRow
}

func (db *viewerOverlayDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("viewerOverlayDB: unexpected Exec")
}

func (db *viewerOverlayDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return fakeScanRow{scan: func(...any) error { return errors.New("viewerOverlayDB: unexpected QueryRow") }}
}

func (db *viewerOverlayDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	var scans []func(...any) error
	switch {
	case containsName(sql, "ListRunAccountCooldowns"):
		ids, viewer := args[0].([]uuid.UUID), args[1].(uuid.UUID)
		for i := range db.cooldowns {
			row := db.cooldowns[i]
			if viewer != db.owner || !slices.Contains(ids, row.RunID) {
				continue
			}
			scans = append(scans, func(dest ...any) error {
				*dest[0].(*uuid.UUID) = row.RunID
				*dest[1].(*string) = row.AccountCooldownClass
				*dest[2].(*pgtype.Timestamptz) = row.AccountCooldownEligibleAt
				return nil
			})
		}
	case containsName(sql, "ListOwnerRunForgeOriginCooldowns"):
		viewer, ids := args[0].(uuid.UUID), args[1].([]uuid.UUID)
		for i := range db.forge {
			row := db.forge[i]
			if viewer != db.owner || !slices.Contains(ids, row.RunID) {
				continue
			}
			scans = append(scans, func(dest ...any) error {
				*dest[0].(*uuid.UUID) = row.RunID
				*dest[1].(*string) = row.Origin
				*dest[2].(*pgtype.Timestamptz) = row.CooledUntil
				*dest[3].(*bool) = row.GitUnverified
				*dest[4].(*bool) = row.ApiUnverified
				*dest[5].(*bool) = row.SuccessReporting
				*dest[6].(*bool) = row.Reserved
				*dest[7].(*string) = row.HalfOpenRunID
				return nil
			})
		}
	case containsName(sql, "ListOwnerRunPublicationIntents"):
		viewer, ids := args[0].(uuid.UUID), args[1].([]uuid.UUID)
		for i := range db.intents {
			row := db.intents[i]
			if viewer != db.owner || !slices.Contains(ids, row.RunID) {
				continue
			}
			scans = append(scans, func(dest ...any) error {
				*dest[0].(*uuid.UUID) = row.RunID
				*dest[1].(*int32) = row.EnrollmentSeq
				*dest[2].(*string) = row.State
				*dest[3].(*pgtype.Timestamptz) = row.WaitStartedAt
				*dest[4].(*pgtype.Timestamptz) = row.FirstWaitAt
				*dest[5].(*int32) = row.ParkTotal
				*dest[6].(*int32) = row.Episode
				*dest[7].(*pgtype.Text) = row.HoldReason
				*dest[8].(*string) = row.Branch
				*dest[9].(*string) = row.OriginalHead
				*dest[10].(*string) = row.Candidate
				return nil
			})
		}
	case containsName(sql, "ListRunAdmissionQueueReasons"):
		viewer, ids := args[0].(uuid.UUID), args[1].([]uuid.UUID)
		for i := range db.queue {
			row := db.queue[i]
			if viewer != db.owner || !slices.Contains(ids, row.RunID) {
				continue
			}
			scans = append(scans, func(dest ...any) error {
				*dest[0].(*uuid.UUID) = row.RunID
				*dest[1].(*string) = row.QueueReason
				*dest[2].(*pgtype.Text) = row.CodexAdmissionClass
				*dest[3].(*pgtype.Timestamptz) = row.CodexAdmissionEligibleAt
				return nil
			})
		}
	default:
		return nil, fmt.Errorf("viewerOverlayDB: unexpected statement %.60q", sql)
	}
	return &fakeNotifRows{scans: scans}, nil
}

// containsName reports whether sql is the sqlc statement of the named query.
func containsName(sql, name string) bool {
	return strings.Contains(sql, "-- name: "+name+" ")
}

// viewerWeeklyLimit is a weeklyLimitSource that gives every run of the owner it is asked about the
// same block and records the owners it was asked for.
type viewerWeeklyLimit struct{ owners []uuid.UUID }

func (w *viewerWeeklyLimit) ForRuns(_ context.Context, owner uuid.UUID, runs []store.Run) map[uuid.UUID]*apitypes.WeeklyLimitDTO {
	w.owners = append(w.owners, owner)
	out := make(map[uuid.UUID]*apitypes.WeeklyLimitDTO, len(runs))
	for _, r := range runs {
		out[r.ID] = &apitypes.WeeklyLimitDTO{ //nolint:gosec // G101: a credential label and key NAME fixture for the overlay parity test, not a credential.
			CredentialLabel: "work", CredentialKey: "anthropic:work", Harness: "claude",
			EffectiveLimit: 90, Tier: "notice", Reason: "weekly_limit",
			FutureRuns: []apitypes.WeeklyLimitFixDTO{}, Fix: []apitypes.WeeklyLimitFixDTO{}, Wait: "waits",
		}
	}
	return out
}

// firstByteDifference names where two encoded bodies part ways, with a window of each, so a
// failing comparison prints a bounded excerpt rather than both bodies.
func firstByteDifference(a, b []byte) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	lo := max(0, i-60)
	return fmt.Sprintf("first difference at byte %d (lengths %d and %d): %q vs %q",
		i, len(a), len(b), a[lo:min(len(a), i+60)], b[lo:min(len(b), i+60)])
}

// encodeRunList is the body writeRunList serves for items.
func encodeRunList(items []apitypes.RunListItemDTO) []byte {
	rec := httptest.NewRecorder()
	writeRunList(rec, httptest.NewRequest(http.MethodGet, "/api/runs", nil), items)
	return rec.Body.Bytes()
}

// R23: the Slack App Home reads the run list without a request, so the viewer is bound into ctx by
// the core. The overlays (account cooldown, forge-origin cooldown, publication intent, queue
// reason) read the authenticated user from ctx and, with none, quietly decorate nothing: this test
// fails if the request-free path ever stops binding the viewer.
func TestRunListForViewerMatchesListRuns(t *testing.T) {
	viewer := store.User{ID: uuid.New(), IsActive: true}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	created := pgconv.Time(now.Add(-time.Hour))
	running := store.Run{ID: uuid.New(), UserID: viewer.ID, Kind: "issue", Status: "running", Health: "ok", CreatedAt: created,
		Branch: pgtype.Text{String: "agent/issue-9", Valid: true}}
	queued := store.Run{ID: uuid.New(), UserID: viewer.ID, Kind: "issue", Status: "queued", Health: "ok", CreatedAt: created}
	done := store.Run{ID: uuid.New(), UserID: viewer.ID, Kind: "issue", Status: "completed", Health: "ok", CreatedAt: created}
	repo := pgtype.Text{String: "grp/repo", Valid: true}
	st := &runsStore{
		userRuns: []store.ListRunsForUserRow{
			{Run: running, RepoPath: repo, WorkerName: pgtype.Text{String: "laptop", Valid: true}},
			{Run: queued, RepoPath: repo},
			{Run: done, RepoPath: repo},
		},
		runUsageTotals: []store.RunUsageTotal{{RunID: done.ID, InputTokens: 1200, OutputTokens: 800, CostUsd: numericFor(0.05), CostStatus: "metered"}},
	}
	db := &viewerOverlayDB{
		owner: viewer.ID,
		cooldowns: []store.ListRunAccountCooldownsRow{{RunID: running.ID, AccountCooldownClass: "rate_limit",
			AccountCooldownEligibleAt: pgconv.Time(time.Now().Add(time.Hour))}},
		forge: []store.ListOwnerRunForgeOriginCooldownsRow{{RunID: running.ID, Origin: "https://forge.example",
			CooledUntil: pgconv.Time(now.Add(10 * time.Minute)), GitUnverified: true}},
		intents: []store.ListOwnerRunPublicationIntentsRow{{RunID: running.ID, EnrollmentSeq: 3, State: "active",
			WaitStartedAt: pgconv.Time(now.Add(-time.Minute)), FirstWaitAt: pgconv.Time(now.Add(-time.Minute)), ParkTotal: 2, Episode: 1,
			HoldReason: pgtype.Text{String: "forge_unavailable", Valid: true}, Branch: "agent/issue-9",
			OriginalHead: "0123456789abcdef0123", Candidate: "fedcba9876543210fedc"}},
		queue: []store.ListRunAdmissionQueueReasonsRow{{RunID: queued.ID, QueueReason: "maintenance"}},
	}
	weekly := &viewerWeeklyLimit{}
	h := newRunsHandler(t, st)
	h.q = store.New(db)
	h.now = func() time.Time { return now }
	h.SetWeeklyLimit(weekly)

	// ListRuns: the viewer rides the request's context.
	req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
	httpRec := httptest.NewRecorder()
	h.ListRuns(httpRec, req.WithContext(mw.ContextWithUser(req.Context(), viewer)))
	if httpRec.Code != http.StatusOK {
		t.Fatalf("ListRuns = %d: %s", httpRec.Code, httpRec.Body)
	}

	// The fixtures must reach the wire, or equality below proves nothing.
	var body struct {
		Runs []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(httpRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode ListRuns body: %v", err)
	}
	byID := make(map[string]map[string]any, len(body.Runs))
	for _, r := range body.Runs {
		byID[r["id"].(string)] = r
	}
	if len(byID) != 3 {
		t.Fatalf("ListRuns served %d runs, want 3", len(byID))
	}
	r := byID[running.ID.String()]
	if r["health"] != "waiting_account_cooldown" || r["account_cooldown_class"] != "rate_limit" {
		t.Errorf("account cooldown overlay missing on the running run: health=%v class=%v", r["health"], r["account_cooldown_class"])
	}
	if fc, _ := r["forge_origin_cooldown"].(map[string]any); fc["state"] != "cooling" {
		t.Errorf("forge-origin cooldown overlay missing on the running run: %v", r["forge_origin_cooldown"])
	}
	if pi, _ := r["publication_intent"].(map[string]any); pi["branch"] != "agent/issue-9" {
		t.Errorf("publication intent overlay missing on the running run: %v", r["publication_intent"])
	}
	if r["weekly_limit"] == nil {
		t.Errorf("weekly limit overlay missing on the running run")
	}
	if q := byID[queued.ID.String()]["queue_reason"]; q != "maintenance" {
		t.Errorf("queue reason overlay missing on the queued run: %v", q)
	}
	if byID[done.ID.String()]["usage"] == nil {
		t.Errorf("usage missing on the completed run")
	}

	// RunListForViewer with a context that carries no user at all.
	st.lastRunsArg = nil
	items, err := h.RunListForViewer(context.Background(), viewer)
	if err != nil {
		t.Fatalf("RunListForViewer: %v", err)
	}
	if got := encodeRunList(items); !bytes.Equal(got, httpRec.Body.Bytes()) {
		t.Fatalf("RunListForViewer differs from ListRuns: %s", firstByteDifference(httpRec.Body.Bytes(), got))
	}
	// The same unnarrowed page of the viewer's own runs.
	if st.lastRunsArg == nil || st.lastRunsArg.UserID != viewer.ID || st.lastRunsArg.RepoID.Valid || st.lastRunsArg.IssueIid.Valid {
		t.Fatalf("RunListForViewer must read the viewer's unnarrowed list, got %+v", st.lastRunsArg)
	}

	// A context that already carries some other user (an admin session, say) does not leak into the
	// read: the viewer argument is the identity the overlays see.
	other := store.User{ID: uuid.New(), IsAdmin: true}
	items, err = h.RunListForViewer(mw.ContextWithUser(context.Background(), other), viewer)
	if err != nil {
		t.Fatalf("RunListForViewer under another user's context: %v", err)
	}
	if got := encodeRunList(items); !bytes.Equal(got, httpRec.Body.Bytes()) {
		t.Fatalf("RunListForViewer under another user's context differs from ListRuns: %s", firstByteDifference(httpRec.Body.Bytes(), got))
	}
	for _, owner := range weekly.owners {
		if owner != viewer.ID {
			t.Fatalf("weekly limit loaded for %s, want only the viewer %s", owner, viewer.ID)
		}
	}
}

// The usage read is not best-effort decoration (a dropped map would render every run as "no
// usage"), so the request-free list fails with it instead of serving a fake answer.
func TestRunListForViewerReturnsUsageReadError(t *testing.T) {
	boom := errors.New("usage totals unavailable")
	st := &runsStore{
		userRuns:          []store.ListRunsForUserRow{{Run: store.Run{ID: uuid.New(), Status: "completed"}}},
		runUsageTotalsErr: boom,
	}
	items, err := newRunsHandler(t, st).RunListForViewer(context.Background(), store.User{ID: uuid.New()})
	if !errors.Is(err, boom) || items != nil {
		t.Fatalf("RunListForViewer = (%v, %v), want (nil, %v)", items, err, boom)
	}
}

// homeDecisionStore scripts the two reads OpenDecisionsForViewer makes beyond the run list's own
// (the waiting ids and the by-ids rows) and answers the plan-revising read per call, so a test can
// make a gate start revising between the two reads. The by-ids read answers like its SQL: the
// asked-for runs of the asked-for user, newest first.
type homeDecisionStore struct {
	*runsStore

	openIDs    []uuid.UUID
	openIDsErr error
	openUsers  []uuid.UUID

	byIDsRows []store.ListRunsForUserByIDsRow
	byIDsErr  error
	byIDsArgs []store.ListRunsForUserByIDsParams

	// revisingByCall[n] is the plan-ish message rows the n-th plan-revising read returns.
	revisingByCall [][]store.ListPlanRevisionStateForRunsRow
	revisingCalls  int
}

func (s *homeDecisionStore) ListOpenDecisionRunIDsForUser(_ context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	s.openUsers = append(s.openUsers, userID)
	return s.openIDs, s.openIDsErr
}

func (s *homeDecisionStore) ListRunsForUserByIDs(_ context.Context, arg store.ListRunsForUserByIDsParams) ([]store.ListRunsForUserByIDsRow, error) {
	s.byIDsArgs = append(s.byIDsArgs, arg)
	if s.byIDsErr != nil {
		return nil, s.byIDsErr
	}
	var out []store.ListRunsForUserByIDsRow
	for _, row := range s.byIDsRows {
		if row.Run.UserID == arg.UserID && slices.Contains(arg.Ids, row.Run.ID) {
			out = append(out, row)
		}
	}
	slices.SortStableFunc(out, func(a, b store.ListRunsForUserByIDsRow) int {
		return b.Run.CreatedAt.Time.Compare(a.Run.CreatedAt.Time)
	})
	return out, nil
}

func (s *homeDecisionStore) ListPlanRevisionStateForRuns(context.Context, []uuid.UUID) ([]store.ListPlanRevisionStateForRunsRow, error) {
	call := s.revisingCalls
	s.revisingCalls++
	if call < len(s.revisingByCall) {
		return s.revisingByCall[call], nil
	}
	return nil, nil
}

// revisingRows is the plan-ish message rows that make each run read as revising.
func revisingRows(ids ...uuid.UUID) []store.ListPlanRevisionStateForRunsRow {
	rows := make([]store.ListPlanRevisionStateForRunsRow, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, store.ListPlanRevisionStateForRunsRow{RunID: id, Seq: 2, Kind: "plan_revising"})
	}
	return rows
}

// decisionRun is a run row of owner in the shape the by-ids read returns.
func decisionRun(owner uuid.UUID, status string, created time.Time) store.ListRunsForUserByIDsRow {
	return store.ListRunsForUserByIDsRow(store.ListRunsForUserRow{
		Run:      store.Run{ID: uuid.New(), UserID: owner, Kind: "issue", Status: status, Health: "ok", CreatedAt: pgconv.Time(created)},
		RepoPath: pgtype.Text{String: "grp/repo", Valid: true},
	})
}

func runIDsOf(rows []store.ListRunsForUserByIDsRow) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.Run.ID)
	}
	return ids
}

func itemIDs(items []apitypes.RunListItemDTO) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

// firstIndexMismatch is the first index at which a and b differ (or the shorter length).
func firstIndexMismatch(a, b []string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return i
}

func idStrings(ids ...uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// The Home wants the longest wait first: the order is the ids' (OpenDecisionRunIDs's), not the
// newest-first order the by-ids read answers in. Every read is scoped to the viewer.
func TestOpenDecisionsForViewerKeepsOldestWaitFirst(t *testing.T) {
	viewer := store.User{ID: uuid.New()}
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	// Created oldest to newest, so the by-ids read answers r3, r2, r1.
	r1 := decisionRun(viewer.ID, "awaiting_approval", base)
	r2 := decisionRun(viewer.ID, "awaiting_input", base.Add(time.Minute))
	r3 := decisionRun(viewer.ID, "awaiting_approval", base.Add(2*time.Minute))
	// Another user's run named in the ids is not the viewer's to read.
	foreign := decisionRun(uuid.New(), "awaiting_approval", base.Add(3*time.Minute))
	st := &homeDecisionStore{
		runsStore: &runsStore{},
		openIDs:   []uuid.UUID{r2.Run.ID, r3.Run.ID, foreign.Run.ID, r1.Run.ID},
		byIDsRows: []store.ListRunsForUserByIDsRow{r1, r2, r3, foreign},
	}
	items, more, err := newRunsHandler(t, st).OpenDecisionsForViewer(context.Background(), viewer)
	if err != nil {
		t.Fatalf("OpenDecisionsForViewer: %v", err)
	}
	if want := idStrings(r2.Run.ID, r3.Run.ID, r1.Run.ID); !slices.Equal(itemIDs(items), want) {
		t.Fatalf("items = %v, want the ids' order %v", itemIDs(items), want)
	}
	if more {
		t.Errorf("more = true for three decisions that all survived")
	}
	if !slices.Equal(st.openUsers, []uuid.UUID{viewer.ID}) {
		t.Errorf("waiting ids read for %v, want only the viewer %v", st.openUsers, viewer.ID)
	}
	if len(st.byIDsArgs) != 1 || st.byIDsArgs[0].UserID != viewer.ID {
		t.Errorf("by-ids read args = %+v, want one read for the viewer %v", st.byIDsArgs, viewer.ID)
	}
	if arg := st.judgeTriageRunArg; arg == nil || arg.UserID != viewer.ID {
		t.Errorf("owner-only decorations read for %+v, want the viewer %v", arg, viewer.ID)
	}
}

// A row whose status moved on between the ids read and the rows read, one that began revising in
// that window, and one the rows read no longer returns are all dropped, not shown as waiting.
func TestOpenDecisionsForViewerDropsRunsThatMovedOn(t *testing.T) {
	viewer := store.User{ID: uuid.New()}
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	moved := decisionRun(viewer.ID, "running", base)
	revising := decisionRun(viewer.ID, "awaiting_approval", base.Add(time.Minute))
	gate := decisionRun(viewer.ID, "awaiting_approval", base.Add(2*time.Minute))
	question := decisionRun(viewer.ID, "awaiting_input", base.Add(3*time.Minute))
	finished := decisionRun(viewer.ID, "completed", base.Add(4*time.Minute))
	gone := decisionRun(viewer.ID, "awaiting_approval", base.Add(5*time.Minute))
	st := &homeDecisionStore{
		runsStore: &runsStore{},
		openIDs:   runIDsOf([]store.ListRunsForUserByIDsRow{moved, revising, gate, question, finished, gone}),
		// gone is in the ids but the rows read does not return it.
		byIDsRows: []store.ListRunsForUserByIDsRow{moved, revising, gate, question, finished},
		// Nothing is revising when the ids are read; revising starts before the rows are decorated.
		revisingByCall: [][]store.ListPlanRevisionStateForRunsRow{nil, revisingRows(revising.Run.ID)},
	}
	items, more, err := newRunsHandler(t, st).OpenDecisionsForViewer(context.Background(), viewer)
	if err != nil {
		t.Fatalf("OpenDecisionsForViewer: %v", err)
	}
	if want := idStrings(gate.Run.ID, question.Run.ID); !slices.Equal(itemIDs(items), want) {
		t.Fatalf("items = %v, want only the runs still waiting %v", itemIDs(items), want)
	}
	if more {
		t.Errorf("more = true although only two decisions survived")
	}
	if st.revisingCalls != 2 {
		t.Errorf("plan-revising reads = %d, want 2 (the ids read and the decoration)", st.revisingCalls)
	}
}

// more is true when more than ten decisions survive, or when the store read its whole limit of
// ids (so decisions beyond it may exist); otherwise false. The read returns at most eleven.
func TestOpenDecisionsForViewerMore(t *testing.T) {
	cases := []struct {
		name string
		// waiting runs are genuinely waiting; moved runs are in the ids but now running;
		// droppedAtRead runs are revising when the ids are read, so the ids never name them.
		waiting, moved, droppedAtRead int
		wantItems                     int
		wantMore                      bool
		wantRowsRead                  bool
	}{
		{name: "none waiting", wantRowsRead: false},
		{name: "ten waiting", waiting: 10, wantItems: 10, wantRowsRead: true},
		{name: "eleven waiting", waiting: 11, wantItems: 11, wantMore: true, wantRowsRead: true},
		{name: "twelve waiting, read capped at eleven", waiting: 12, wantItems: 11, wantMore: true, wantRowsRead: true},
		{name: "eleven ids, one moved on", waiting: 10, moved: 1, wantItems: 10, wantRowsRead: true},
		{name: "one under the fetch limit", waiting: 5, droppedAtRead: 44, wantItems: 5, wantRowsRead: true},
		{name: "fetch limit reached, five survive", waiting: 5, droppedAtRead: 45, wantItems: 5, wantMore: true, wantRowsRead: true},
		{name: "fetch limit reached, none survive", droppedAtRead: 50, wantMore: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viewer := store.User{ID: uuid.New()}
			base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
			var raw []uuid.UUID
			var dropped []uuid.UUID
			for range tc.droppedAtRead {
				id := uuid.New()
				raw, dropped = append(raw, id), append(dropped, id)
			}
			var rows []store.ListRunsForUserByIDsRow
			var wantIDs []string
			for i := range tc.waiting {
				row := decisionRun(viewer.ID, "awaiting_approval", base.Add(time.Duration(i)*time.Minute))
				rows, raw = append(rows, row), append(raw, row.Run.ID)
				if len(wantIDs) < tc.wantItems {
					wantIDs = append(wantIDs, row.Run.ID.String())
				}
			}
			for i := range tc.moved {
				row := decisionRun(viewer.ID, "running", base.Add(time.Duration(100+i)*time.Minute))
				rows, raw = append(rows, row), append(raw, row.Run.ID)
			}
			st := &homeDecisionStore{
				runsStore:      &runsStore{},
				openIDs:        raw,
				byIDsRows:      rows,
				revisingByCall: [][]store.ListPlanRevisionStateForRunsRow{revisingRows(dropped...)},
			}
			items, more, err := newRunsHandler(t, st).OpenDecisionsForViewer(context.Background(), viewer)
			if err != nil {
				t.Fatalf("OpenDecisionsForViewer: %v", err)
			}
			if got := itemIDs(items); !slices.Equal(got, wantIDs) {
				t.Fatalf("got %d items, want the %d oldest waits in order (first mismatch at index %d)",
					len(got), len(wantIDs), firstIndexMismatch(got, wantIDs))
			}
			if more != tc.wantMore {
				t.Fatalf("more = %v, want %v", more, tc.wantMore)
			}
			if read := len(st.byIDsArgs) > 0; read != tc.wantRowsRead {
				t.Fatalf("by-ids read made = %v, want %v (an empty id list reads nothing)", read, tc.wantRowsRead)
			}
		})
	}
}

// A failed read is returned, not swallowed into an empty (or partial) list, and nothing else is
// reported alongside it.
func TestOpenDecisionsForViewerReturnsReadErrors(t *testing.T) {
	boom := errors.New("read failed")
	viewer := store.User{ID: uuid.New()}
	gate := decisionRun(viewer.ID, "awaiting_approval", time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name string
		st   *homeDecisionStore
	}{
		{"ids read", &homeDecisionStore{runsStore: &runsStore{}, openIDsErr: boom}},
		{"rows read", &homeDecisionStore{runsStore: &runsStore{}, openIDs: []uuid.UUID{gate.Run.ID}, byIDsRows: []store.ListRunsForUserByIDsRow{gate}, byIDsErr: boom}},
		{"usage read", &homeDecisionStore{runsStore: &runsStore{runUsageTotalsErr: boom}, openIDs: []uuid.UUID{gate.Run.ID}, byIDsRows: []store.ListRunsForUserByIDsRow{gate}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, more, err := newRunsHandler(t, tc.st).OpenDecisionsForViewer(context.Background(), viewer)
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v", err, boom)
			}
			if items != nil || more {
				t.Fatalf("a failed read returned items=%v more=%v", items, more)
			}
		})
	}
}

// The decisions are decorated as the run list is: a question's excerpt and the viewer-scoped
// account cooldown reach the items although the context the Home passes carries no user.
func TestOpenDecisionsForViewerDecoratesLikeTheRunList(t *testing.T) {
	viewer := store.User{ID: uuid.New()}
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	gate := decisionRun(viewer.ID, "awaiting_approval", base)
	question := decisionRun(viewer.ID, "awaiting_input", base.Add(time.Minute))
	st := &homeDecisionStore{
		runsStore: &runsStore{pendingQuestionRows: []store.PendingQuestionsForRunsRow{
			pendingQuestionRow(question.Run.ID, `{"question_id":"q-1","questions":[{"question":"Which branch should I target?"}]}`),
		}},
		openIDs:   []uuid.UUID{gate.Run.ID, question.Run.ID},
		byIDsRows: []store.ListRunsForUserByIDsRow{gate, question},
	}
	db := &viewerOverlayDB{owner: viewer.ID, cooldowns: []store.ListRunAccountCooldownsRow{{
		RunID: gate.Run.ID, AccountCooldownClass: "overload", AccountCooldownEligibleAt: pgconv.Time(time.Now().Add(time.Hour)),
	}}}
	h := newRunsHandler(t, st)
	h.q = store.New(db)
	items, _, err := h.OpenDecisionsForViewer(context.Background(), viewer)
	if err != nil || len(items) != 2 {
		t.Fatalf("OpenDecisionsForViewer = (%d items, %v), want 2 items", len(items), err)
	}
	if items[0].Health != "waiting_account_cooldown" || items[0].AccountCooldownClass == nil {
		t.Errorf("the viewer's account cooldown did not reach the gate: health=%q class=%v", items[0].Health, items[0].AccountCooldownClass)
	}
	if items[1].PendingQuestion != "Which branch should I target?" {
		t.Errorf("pending question excerpt = %q, want the question run's own", items[1].PendingQuestion)
	}
}
