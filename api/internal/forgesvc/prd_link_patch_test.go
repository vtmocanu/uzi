package forgesvc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// THE ONE FIXTURE. Every test below varies exactly ONE field of it.
//
// That discipline is the point, not a style: nearly every assertion here is "no
// write happened" or "a settle happened", and both are satisfiable by a dozen
// states other than the one the test names — the candidate was never enumerated,
// the MR was not merged, the marker was already settled, the kind was wrong, the
// binding gate fired instead of the branch under test. A green from any of those
// looks identical to a green from the property. If a test's fixture differs from
// its twin in a second field, it is not testing what its name says.
const (
	fixProject  = int64(4242)
	fixIssueIID = int64(7)
	fixMRIID    = int64(99)
	fixOldPath  = "prds/72-x.md"
	fixNewPath  = "prds/done/72-x.md"
	// The queue-time snapshot: what the issue linked when the run was created.
	fixSnapshot = "Implements " + fixOldPath + " end to end."
	// The LIVE description, deliberately different text so a test can tell which of
	// the two the watcher actually read.
	fixLive = "Implements " + fixOldPath + " end to end. (edited)"
)

var (
	fixCreatedAt   = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	fixCandidateID = uuid.MustParse("00000000-0000-4000-8000-0000000000f1")
)

func fixCandidate() store.ListPRDLinkPatchCandidatesRow {
	return store.ListPRDLinkPatchCandidatesRow{
		ID:               fixCandidateID,
		CreatedAt:        pgtype.Timestamptz{Time: fixCreatedAt, Valid: true},
		IssueIid:         pgtype.Int8{Int64: fixIssueIID, Valid: true},
		MrIid:            pgtype.Int8{Int64: fixMRIID, Valid: true},
		PrdDonePath:      pgtype.Text{String: fixNewPath, Valid: true},
		IssueDescription: fixSnapshot,
		Superseded:       false,
	}
}

// newPRDFixture wires the shared fixture. mutate() changes exactly one thing.
func newPRDFixture(t *testing.T, mutate func(c *store.ListPRDLinkPatchCandidatesRow, st *fakeStore, f *fakeForge)) (*Service, *fakeStore, *fakeForge, uuid.UUID) {
	t.Helper()
	c := fixCandidate()
	st := &fakeStore{}
	f := &fakeForge{
		mr:         forge.MergeRequest{State: forge.MRStateMerged},
		issueByIID: map[int64]forge.Issue{fixIssueIID: {Description: fixLive}},
	}
	if mutate != nil {
		mutate(&c, st, f)
	}
	st.prdCandidates = []store.ListPRDLinkPatchCandidatesRow{c}
	return newTestService(st), st, f, c.ID
}

// enumerated asserts the candidate scan actually ran and returned the row. EVERY
// "no settle / candidate survives" assertion needs this first, or an empty
// candidate list satisfies it just as well as the property under test.
func enumerated(t *testing.T, st *fakeStore) {
	t.Helper()
	if len(st.prdCandidateArgs) != 1 {
		t.Fatalf("expected exactly one candidate scan, got %d — the outcome below would be satisfied by never enumerating", len(st.prdCandidateArgs))
	}
}

func runPRDPatch(t *testing.T, s *Service, f *fakeForge) {
	t.Helper()
	if err := s.SyncPRDLinkPatches(context.Background(), uuid.New(), fixProject, f, f); err != nil {
		t.Fatalf("SyncPRDLinkPatches: %v", err)
	}
}

// --- The attack case, FIRST -------------------------------------------------

// TestPRDLinkPatchRefusesALinkTheIssueNeverCarried is auditor B's attack, and it
// comes before its honest twin deliberately.
//
// The run's SNAPSHOT links only 72-x. The LIVE description also lists an unrelated
// 40-other. A compromised or prompt-injected agent declares prds/done/40-other.md,
// trying to redirect the unrelated entry. The binding must refuse it with NO forge
// write at all.
//
// Note what the PRD's own Verified line would NOT have caught: "a description
// listing three PRDs has two untouched" pins the COUNT, not the IDENTITY.
func TestPRDLinkPatchRefusesALinkTheIssueNeverCarried(t *testing.T) {
	s, st, f, id := newPRDFixture(t, func(c *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
		c.PrdDonePath = pgtype.Text{String: "prds/done/40-other.md", Valid: true}
		f.issueByIID[fixIssueIID] = forge.Issue{Description: "Implements " + fixOldPath + ". Related: prds/40-other.md."}
	})
	runPRDPatch(t, s, f)
	enumerated(t, st)

	if len(f.descriptionUpdates) != 0 {
		t.Fatalf("the agent redirected a link the issue never carried in ITS OWN snapshot: %+v", f.descriptionUpdates)
	}
	// It must not even reach the network: the gate fires before GetIssue.
	if len(f.getIssueCalls) != 0 {
		t.Errorf("the binding gate must fire BEFORE any network access; GetIssue was called %v", f.getIssueCalls)
	}
	// And the edge is consumed, so it does not retry forever.
	if len(st.prdSettled) != 1 || st.prdSettled[0] != id {
		t.Errorf("expected the edge settled once, got %v", st.prdSettled)
	}
}

// The honest twin, differing from the attack ONLY in the declared path.
func TestPRDLinkPatchAcceptsTheIssuesOwnPRD(t *testing.T) {
	s, st, f, id := newPRDFixture(t, func(_ *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
		f.issueByIID[fixIssueIID] = forge.Issue{Description: "Implements " + fixOldPath + ". Related: prds/40-other.md."}
	})
	runPRDPatch(t, s, f)
	enumerated(t, st)

	if len(f.descriptionUpdates) != 1 {
		t.Fatalf("expected exactly one description update, got %d", len(f.descriptionUpdates))
	}
	got := f.descriptionUpdates[0]
	if got.projectID != fixProject || got.issueIID != fixIssueIID {
		t.Errorf("wrote to the wrong issue: %+v", got)
	}
	// BY IDENTITY, not tally: the unrelated link must be byte-identical.
	want := "Implements " + fixNewPath + ". Related: prds/40-other.md."
	if got.description != want {
		t.Errorf("description = %q, want %q", got.description, want)
	}
	if len(st.prdSettled) != 1 || st.prdSettled[0] != id {
		t.Errorf("expected the edge settled once, got %v", st.prdSettled)
	}
}

// A link-less run's snapshot carries no PRD link, so the binding makes Decision 12's
// no-op MECHANICAL rather than prompt-level — no forge write can happen even if the
// lead declares a path anyway. Differs from the honest twin ONLY in the snapshot.
func TestPRDLinkPatchIsAMechanicalNoOpForALinklessRun(t *testing.T) {
	s, st, f, _ := newPRDFixture(t, func(c *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, _ *fakeForge) {
		c.IssueDescription = "An issue with no spec file for this one."
	})
	runPRDPatch(t, s, f)
	enumerated(t, st)
	if len(f.descriptionUpdates) != 0 {
		t.Fatalf("a link-less run must never rewrite a description: %+v", f.descriptionUpdates)
	}
	if len(f.getIssueCalls) != 0 {
		t.Errorf("no network access for a link-less run; got %v", f.getIssueCalls)
	}
}

// --- The terminal-state family ----------------------------------------------
// One fixture, varying ONLY the MR state (or the injected error).

func TestPRDLinkPatchTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		name       string
		state      string
		superseded bool
		wantWrite  bool
		wantSettle bool
	}{
		{"merged patches and settles", forge.MRStateMerged, false, true, true},
		{"closed unmerged settles without patching", forge.MRStateClosed, false, false, true},
		{"opened and not superseded leaves the marker", forge.MRStateOpened, false, false, false},
		// Differs from the row above in the SUPERSEDED FLAG ONLY. If it also changed
		// the MR state, neither row would be testing supersession.
		{"opened and superseded settles without patching", forge.MRStateOpened, true, false, true},
		// locked is the case that would be wrong if it were folded in with closed:
		// mr_watch.go records it as TRANSIENT DURING MERGE PROCESSING, so settling on
		// it drops the patch for an MR that is about to merge.
		{"locked leaves the marker", forge.MRStateLocked, false, false, false},
		{"an unknown state leaves the marker", "banana", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, f, _ := newPRDFixture(t, func(c *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
				f.mr = forge.MergeRequest{State: tc.state}
				c.Superseded = tc.superseded
			})
			runPRDPatch(t, s, f)
			enumerated(t, st)

			if got := len(f.descriptionUpdates) > 0; got != tc.wantWrite {
				t.Errorf("wrote = %v, want %v (updates: %+v)", got, tc.wantWrite, f.descriptionUpdates)
			}
			if got := len(st.prdSettled) > 0; got != tc.wantSettle {
				t.Errorf("settled = %v, want %v", got, tc.wantSettle)
			}
		})
	}
}

func TestPRDLinkPatchLeavesTheMarkerOnForgeErrors(t *testing.T) {
	t.Run("GetMergeRequest error", func(t *testing.T) {
		s, st, f, _ := newPRDFixture(t, func(_ *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
			f.mrErr = errors.New("forge down")
		})
		runPRDPatch(t, s, f)
		enumerated(t, st)
		if len(st.prdSettled) != 0 {
			t.Errorf("a failed MR read is not evidence about the MR; must not settle")
		}
		if len(f.descriptionUpdates) != 0 {
			t.Errorf("must not write: %+v", f.descriptionUpdates)
		}
	})

	t.Run("GetIssue error", func(t *testing.T) {
		s, st, f, _ := newPRDFixture(t, func(_ *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
			f.getIssueErrByIID = map[int64]error{fixIssueIID: errors.New("forge down")}
		})
		runPRDPatch(t, s, f)
		enumerated(t, st)
		if len(st.prdSettled) != 0 {
			t.Errorf("a failed issue read is not evidence about the description; must not settle")
		}
	})

	t.Run("UpdateIssueDescription error", func(t *testing.T) {
		s, st, f, _ := newPRDFixture(t, func(_ *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
			f.updateDescErr = errors.New("forge down")
		})
		runPRDPatch(t, s, f)
		enumerated(t, st)
		if len(st.prdSettled) != 0 {
			t.Errorf("the write is what we are retrying; must not settle")
		}
	})
}

// --- Rewrite shapes ---------------------------------------------------------
// One fixture, varying ONLY the live description.

func TestPRDLinkPatchRewriteShapes(t *testing.T) {
	for _, tc := range []struct {
		name, live, want string
		wantWrite        bool
	}{
		{
			name:      "a blob URL keeps its prefix",
			live:      "See https://gl.example.com/g/p/-/blob/main/" + fixOldPath + " for the spec.",
			want:      "See https://gl.example.com/g/p/-/blob/main/" + fixNewPath + " for the spec.",
			wantWrite: true,
		},
		{
			name:      "a line anchor survives",
			live:      "See " + fixOldPath + "#L4 please.",
			want:      "See " + fixNewPath + "#L4 please.",
			wantWrite: true,
		},
		{
			name:      "every occurrence of THIS path, or a twice-linked PRD is left half-broken",
			live:      fixOldPath + " and https://gl/-/blob/main/" + fixOldPath,
			want:      fixNewPath + " and https://gl/-/blob/main/" + fixNewPath,
			wantWrite: true,
		},
		{
			// Covers "already patched", "a human edited it", and "already under
			// prds/done/" in one branch, because the action is identical for all three.
			name:      "no match settles without writing",
			live:      "This description no longer mentions any PRD path.",
			wantWrite: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, f, _ := newPRDFixture(t, func(_ *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
				f.issueByIID[fixIssueIID] = forge.Issue{Description: tc.live}
			})
			runPRDPatch(t, s, f)
			enumerated(t, st)

			if !tc.wantWrite {
				if len(f.descriptionUpdates) != 0 {
					t.Fatalf("expected no write, got %+v", f.descriptionUpdates)
				}
				// Distinguish this terminal state from the binding gate's: the binding
				// gate never reaches GetIssue, this one does. Two distinct no-write
				// states, and "no write" alone cannot tell them apart.
				if len(f.getIssueCalls) == 0 {
					t.Errorf("this must be the no-match terminal state (which reads the issue), not the binding gate (which does not)")
				}
				if len(st.prdSettled) != 1 {
					t.Errorf("the no-match state must settle, got %v", st.prdSettled)
				}
				return
			}
			if len(f.descriptionUpdates) != 1 {
				t.Fatalf("expected exactly one write, got %d", len(f.descriptionUpdates))
			}
			if got := f.descriptionUpdates[0].description; got != tc.want {
				t.Errorf("description = %q, want %q", got, tc.want)
			}
		})
	}
}

// The watcher must read the LIVE description, not the run's queue-time snapshot.
// The two fixtures differ in text precisely so this is decidable.
func TestPRDLinkPatchRewritesTheLiveDescriptionNotTheSnapshot(t *testing.T) {
	s, _, f, _ := newPRDFixture(t, nil)
	runPRDPatch(t, s, f)
	if len(f.descriptionUpdates) != 1 {
		t.Fatalf("expected one write, got %d", len(f.descriptionUpdates))
	}
	want := "Implements " + fixNewPath + " end to end. (edited)"
	if got := f.descriptionUpdates[0].description; got != want {
		t.Errorf("description = %q, want %q — the snapshot's text must not be what gets written", got, want)
	}
}

// --- Edge consumption -------------------------------------------------------

// A second tick must make zero further forge calls. This passes VACUOUSLY against a
// fake whose settle is a no-op, which is why fakeStore.SettlePRDLinkPatch actually
// removes the row: tick 2 returns nothing BECAUSE OF tick 1.
func TestPRDLinkPatchConsumesTheEdgeExactlyOnce(t *testing.T) {
	s, st, f, _ := newPRDFixture(t, nil)
	runPRDPatch(t, s, f)
	if len(f.descriptionUpdates) != 1 {
		t.Fatalf("tick 1: expected one write, got %d", len(f.descriptionUpdates))
	}
	writesAfterTick1 := len(f.descriptionUpdates)
	mrCallsAfterTick1 := len(f.mrCalls)

	runPRDPatch(t, s, f)
	// With the settled row gone the second tick's high-water read finds nothing
	// pending, so it makes no page query at all.
	if st.prdHWCalls != 2 || len(st.prdCandidateArgs) != 1 {
		t.Fatalf("expected a second high-water read and no second page query, got hw=%d pages=%d", st.prdHWCalls, len(st.prdCandidateArgs))
	}
	if len(f.descriptionUpdates) != writesAfterTick1 {
		t.Errorf("tick 2 wrote again: %+v", f.descriptionUpdates[writesAfterTick1:])
	}
	if len(f.mrCalls) != mrCallsAfterTick1 {
		t.Errorf("tick 2 made %d further MR reads; the settled edge must not re-enumerate", len(f.mrCalls)-mrCallsAfterTick1)
	}
}

func TestPRDLinkPatchAsksForTheBoundedBatch(t *testing.T) {
	s, st, f, id := newPRDFixture(t, nil)
	runPRDPatch(t, s, f)
	if len(st.prdCandidateArgs) != 1 {
		t.Fatalf("expected one scan, got %d", len(st.prdCandidateArgs))
	}
	a := st.prdCandidateArgs[0]
	if a.Lim != PRDLinkPatchBatch+1 {
		t.Errorf("Lim = %d, want PRDLinkPatchBatch+1 (%d): one extra row detects overflow", a.Lim, PRDLinkPatchBatch+1)
	}
	if a.AfterCreatedAt.InfinityModifier != pgtype.NegativeInfinity || !a.AfterCreatedAt.Valid || a.AfterID != uuid.Nil {
		t.Errorf("first page must start at the -infinity sentinel, got %+v / %v", a.AfterCreatedAt, a.AfterID)
	}
	if !a.HwCreatedAt.Time.Equal(fixCreatedAt) || a.HwID != id {
		t.Errorf("hw = (%v, %v), want the candidate's key (%v, %v)", a.HwCreatedAt.Time, a.HwID, fixCreatedAt, id)
	}
}

func TestPRDLinkPatchReturnsEnumerationErrors(t *testing.T) {
	st := &fakeStore{prdCandidatesErr: errors.New("db down"), prdCandidates: []store.ListPRDLinkPatchCandidatesRow{fixCandidate()}}
	f := &fakeForge{}
	if err := newTestService(st).SyncPRDLinkPatches(context.Background(), uuid.New(), fixProject, f, f); err == nil {
		t.Fatal("an enumeration failure must surface to the poller")
	}
}

// A stored path that does not validate settles without a forge call. It cannot
// happen through clampWirePRDDonePath, so this pins the watcher's own re-check
// rather than inheriting the assumption from M4.
func TestPRDLinkPatchRefusesAStoredPathThatDoesNotValidate(t *testing.T) {
	s, st, f, _ := newPRDFixture(t, func(c *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, _ *fakeForge) {
		c.PrdDonePath = pgtype.Text{String: "prds/../../../etc/passwd", Valid: true}
	})
	runPRDPatch(t, s, f)
	enumerated(t, st)
	if len(f.descriptionUpdates) != 0 || len(f.getIssueCalls) != 0 {
		t.Errorf("a non-validating stored path must not reach the forge")
	}
	if len(st.prdSettled) != 1 {
		t.Errorf("expected the edge settled, got %v", st.prdSettled)
	}
}

// --- Bounded-rotation cursor ------------------------------------------------
//
// These tests drive SyncPRDLinkPatches against the keyset-aware fakeStore with
// fixed timestamps and no timing. One repo ID and one Service span every pass of a
// test, because the rotation state lives on the Service.

// prdRig is one repo's pending set plus the Service that walks it.
type prdRig struct {
	t    *testing.T
	s    *Service
	st   *fakeStore
	f    *fakeForge
	repo uuid.UUID
	rows []store.ListPRDLinkPatchCandidatesRow // by creation order; index i is row i
}

func newPRDRig(t *testing.T) *prdRig {
	t.Helper()
	st := &fakeStore{}
	f := &fakeForge{
		mrByIID:    map[int64]forge.MergeRequest{},
		issueByIID: map[int64]forge.Issue{},
	}
	return &prdRig{t: t, s: newTestService(st), st: st, f: f, repo: uuid.New()}
}

// prdMRIID and prdIssueIID give row i its own MR and issue, so a test can say which
// row a forge call was about.
func prdMRIID(i int) int64    { return int64(1000 + i) }
func prdIssueIID(i int) int64 { return int64(100 + i) }

// add appends the next row (created one minute after the previous) whose MR reports
// state, and returns it.
func (r *prdRig) add(state string) store.ListPRDLinkPatchCandidatesRow {
	r.t.Helper()
	i := len(r.rows)
	c := fixCandidate()
	c.ID = uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-1000%08x", i)) // fixed, unique per row
	c.CreatedAt = pgtype.Timestamptz{Time: fixCreatedAt.Add(time.Duration(i) * time.Minute), Valid: true}
	c.IssueIid = pgtype.Int8{Int64: prdIssueIID(i), Valid: true}
	c.MrIid = pgtype.Int8{Int64: prdMRIID(i), Valid: true}
	r.rows = append(r.rows, c)
	r.st.prdCandidates = append(r.st.prdCandidates, c)
	r.f.mrByIID[prdMRIID(i)] = forge.MergeRequest{State: state}
	r.f.issueByIID[prdIssueIID(i)] = forge.Issue{Description: fixLive}
	return c
}

func (r *prdRig) addN(n int, state string) {
	r.t.Helper()
	for range n {
		r.add(state)
	}
}

// pass runs one SyncPRDLinkPatches and returns its error.
func (r *prdRig) pass(ctx context.Context) error {
	r.t.Helper()
	return r.s.SyncPRDLinkPatches(ctx, r.repo, fixProject, r.f, r.f)
}

func (r *prdRig) mustPass() {
	r.t.Helper()
	if err := r.pass(context.Background()); err != nil {
		r.t.Fatalf("SyncPRDLinkPatches: %v", err)
	}
}

// takeMRReads returns the MR iids read since the last call and forgets them.
func (r *prdRig) takeMRReads() []int64 {
	got := r.f.mrCalls
	r.f.mrCalls = nil
	return got
}

func (r *prdRig) wantMRReads(from, to int) {
	r.t.Helper()
	var want []int64
	for i := from; i < to; i++ {
		want = append(want, prdMRIID(i))
	}
	if got := r.takeMRReads(); !slices.Equal(got, want) {
		r.t.Fatalf("MR reads = %v, want rows [%d,%d) = %v", got, from, to, want)
	}
}

func (r *prdRig) settled(i int) bool {
	return slices.Contains(r.st.prdSettled, r.rows[i].ID)
}

func (r *prdRig) lastPage() store.ListPRDLinkPatchCandidatesParams {
	r.t.Helper()
	if len(r.st.prdCandidateArgs) == 0 {
		r.t.Fatal("no page query was made")
	}
	return r.st.prdCandidateArgs[len(r.st.prdCandidateArgs)-1]
}

func (r *prdRig) wantAfter(a store.ListPRDLinkPatchCandidatesParams, row store.ListPRDLinkPatchCandidatesRow) {
	r.t.Helper()
	if !a.AfterCreatedAt.Time.Equal(row.CreatedAt.Time) || a.AfterID != row.ID {
		r.t.Fatalf("page after = (%v, %v), want row (%v, %v)", a.AfterCreatedAt.Time, a.AfterID, row.CreatedAt.Time, row.ID)
	}
}

func (r *prdRig) wantHW(a store.ListPRDLinkPatchCandidatesParams, row store.ListPRDLinkPatchCandidatesRow) {
	r.t.Helper()
	if !a.HwCreatedAt.Time.Equal(row.CreatedAt.Time) || a.HwID != row.ID {
		r.t.Fatalf("page hw = (%v, %v), want row (%v, %v)", a.HwCreatedAt.Time, a.HwID, row.CreatedAt.Time, row.ID)
	}
}

func (r *prdRig) wantNegInfAfter(a store.ListPRDLinkPatchCandidatesParams) {
	r.t.Helper()
	if a.AfterCreatedAt.InfinityModifier != pgtype.NegativeInfinity || !a.AfterCreatedAt.Valid || a.AfterID != uuid.Nil {
		r.t.Fatalf("page must start at the -infinity sentinel, got (%+v, %v)", a.AfterCreatedAt, a.AfterID)
	}
}

func (r *prdRig) hasRotation() bool {
	_, ok := r.s.prdRotationFor(r.repo)
	return ok
}

// REGRESSION: twenty rows stuck on open MRs used to be reselected every tick, so a
// newer merged run was never patched.
func TestPRDLinkPatchNewerMergedRunIsNotStarvedByStuckRows(t *testing.T) {
	r := newPRDRig(t)
	r.addN(PRDLinkPatchBatch, forge.MRStateOpened)
	merged := r.add(forge.MRStateMerged) // the 21st, newest

	r.mustPass()
	r.wantMRReads(0, PRDLinkPatchBatch) // the 21st's MR was never read
	if len(r.st.prdSettled) != 0 || len(r.f.descriptionUpdates) != 0 {
		t.Fatalf("pass 1 must settle and write nothing, got settled=%v writes=%v", r.st.prdSettled, r.f.descriptionUpdates)
	}

	r.mustPass()
	r.wantMRReads(PRDLinkPatchBatch, PRDLinkPatchBatch+1)
	if len(r.f.descriptionUpdates) != 1 || r.f.descriptionUpdates[0].issueIID != merged.IssueIid.Int64 {
		t.Fatalf("pass 2 must patch the merged run's issue %d, got %+v", merged.IssueIid.Int64, r.f.descriptionUpdates)
	}
	if !r.settled(PRDLinkPatchBatch) {
		t.Fatalf("pass 2 must settle the merged run, settled=%v", r.st.prdSettled)
	}
}

// The oldest row X turns mergeable while newer stuck rows keep arriving. A rotation
// is bounded by its starting high-water, so arrivals cannot keep extending it, and X
// is reached by the next rotation.
func TestPRDLinkPatchRotationIsBoundedUnderArrivals(t *testing.T) {
	r := newPRDRig(t)
	x := r.add(forge.MRStateOpened)
	r.addN(24, forge.MRStateOpened) // rows 1..24; row 24 is the high-water
	hw := r.rows[24]

	r.mustPass()
	r.wantMRReads(0, PRDLinkPatchBatch)
	r.f.mrByIID[prdMRIID(0)] = forge.MergeRequest{State: forge.MRStateMerged}

	r.addN(PRDLinkPatchBatch, forge.MRStateOpened) // newer than the high-water
	r.mustPass()
	r.wantMRReads(PRDLinkPatchBatch, 25) // only the remainder of the original range
	p2 := r.lastPage()
	r.wantHW(p2, hw)
	r.wantAfter(p2, r.rows[PRDLinkPatchBatch-1])
	if r.settled(0) {
		t.Fatal("X sits before the cursor, so pass 2 must not have visited it")
	}

	r.addN(PRDLinkPatchBatch, forge.MRStateOpened)
	r.mustPass() // a new rotation starts from the sentinel and reaches X first
	p3 := r.lastPage()
	r.wantNegInfAfter(p3)
	r.wantHW(p3, r.rows[len(r.rows)-1])
	if !r.settled(0) {
		t.Fatalf("X must be settled after pass 3, settled=%v", r.st.prdSettled)
	}
	if len(r.f.descriptionUpdates) != 1 || r.f.descriptionUpdates[0].issueIID != x.IssueIid.Int64 {
		t.Fatalf("X's issue must be patched, got %+v", r.f.descriptionUpdates)
	}
}

// If the high-water row settles mid-rotation the next page is short and the
// rotation clears; the pass after that reads a fresh high-water.
func TestPRDLinkPatchHighWaterRowSettlingMidRotationEndsTheRotation(t *testing.T) {
	// 21 rows: pass 1 reads rows 0-19 and sees row 20 (the high-water) only as the
	// overflow probe. Row 20 then settles out-of-band, so pass 2's page inside the
	// rotation's range is EMPTY: the rotation must still end, with no MR read, and
	// pass 3 must start a new rotation from a fresh high-water read.
	r := newPRDRig(t)
	r.addN(21, forge.MRStateOpened)
	hw := r.rows[20]

	r.mustPass()
	if r.st.prdHWCalls != 1 {
		t.Fatalf("pass 1 high-water reads = %d, want 1", r.st.prdHWCalls)
	}
	r.takeMRReads()
	r.st.prdCandidates = slices.DeleteFunc(r.st.prdCandidates, func(c store.ListPRDLinkPatchCandidatesRow) bool { return c.ID == hw.ID })

	r.mustPass()
	if r.st.prdHWCalls != 1 {
		t.Fatalf("pass 2 continues the rotation; high-water reads = %d, want 1", r.st.prdHWCalls)
	}
	if got := r.takeMRReads(); len(got) != 0 {
		t.Fatalf("pass 2 page must be empty once the high-water row settled, MR reads = %v", got)
	}
	if r.hasRotation() {
		t.Fatal("an empty page must clear the rotation")
	}

	r.mustPass()
	if r.st.prdHWCalls != 2 {
		t.Fatalf("pass 3 must start a new rotation; high-water reads = %d, want 2", r.st.prdHWCalls)
	}
}

func TestPRDLinkPatchCancelledBeforeAnyAttemptLeavesTheCursor(t *testing.T) {
	r := newPRDRig(t)
	r.addN(25, forge.MRStateOpened)
	r.mustPass()
	r.takeMRReads()
	before, _ := r.s.prdRotationFor(r.repo)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.pass(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := r.takeMRReads(); len(got) != 0 {
		t.Fatalf("no row may be attempted under a cancelled context, got %v", got)
	}
	if after, _ := r.s.prdRotationFor(r.repo); after != before {
		t.Fatalf("cursor moved from %+v to %+v", before, after)
	}

	r.mustPass()
	r.wantAfter(r.lastPage(), r.rows[PRDLinkPatchBatch-1])
	r.wantMRReads(PRDLinkPatchBatch, 25)
}

func TestPRDLinkPatchCancelledAfterKRowsResumesAtTheNext(t *testing.T) {
	const k = 3
	r := newPRDRig(t)
	r.addN(25, forge.MRStateOpened)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.f.onGetMR = func(mrIID int64) {
		if mrIID == prdMRIID(k-1) {
			cancel()
		}
	}

	if err := r.pass(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	r.wantMRReads(0, k)

	r.mustPass()
	r.wantAfter(r.lastPage(), r.rows[k-1])
	r.wantMRReads(k, k+PRDLinkPatchBatch)
}

func TestPRDLinkPatchNothingPendingReadsNoPageAndKeepsNoState(t *testing.T) {
	r := newPRDRig(t)
	r.mustPass()
	if r.st.prdHWCalls != 1 {
		t.Fatalf("high-water reads = %d, want 1", r.st.prdHWCalls)
	}
	if len(r.st.prdCandidateArgs) != 0 {
		t.Fatalf("no page query expected, got %d", len(r.st.prdCandidateArgs))
	}
	if r.hasRotation() {
		t.Fatal("no rotation may be left behind")
	}
}

func TestPRDLinkPatchHighWaterErrorIsReturnedWithoutAPage(t *testing.T) {
	r := newPRDRig(t)
	r.add(forge.MRStateOpened)
	boom := errors.New("db down")
	r.st.prdHWErr = boom
	if err := r.pass(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the high-water error", err)
	}
	if len(r.st.prdCandidateArgs) != 0 {
		t.Fatalf("no page query expected after a high-water error, got %d", len(r.st.prdCandidateArgs))
	}
	if r.hasRotation() {
		t.Fatal("a failed start must leave no rotation")
	}
}

func TestPRDLinkPatchPageErrorKeepsTheCursor(t *testing.T) {
	r := newPRDRig(t)
	r.addN(25, forge.MRStateOpened)
	r.mustPass()
	before, _ := r.s.prdRotationFor(r.repo)

	r.st.prdCandidatesErr = errors.New("db down")
	if err := r.pass(context.Background()); err == nil {
		t.Fatal("a page error must be returned")
	}
	if after, _ := r.s.prdRotationFor(r.repo); after != before {
		t.Fatalf("cursor moved on a page error: %+v -> %+v", before, after)
	}
}

// A rotation is stored only once a page makes progress: on a fresh Service a page
// error, or a cancellation before any attempt, must leave no rotation behind, and the
// next pass re-reads the high-water (for this repo) instead of reusing a captured bound.
func TestPRDLinkPatchFirstPageFailureLeavesNoRotation(t *testing.T) {
	r := newPRDRig(t)
	r.addN(25, forge.MRStateOpened)

	r.st.prdCandidatesErr = errors.New("db down")
	if err := r.pass(context.Background()); err == nil {
		t.Fatal("a page error must be returned")
	}
	if r.hasRotation() {
		t.Fatal("a failed first page must not store a rotation")
	}
	r.st.prdCandidatesErr = nil

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.pass(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := r.takeMRReads(); len(got) != 0 {
		t.Fatalf("no row may be attempted under a cancelled context, got %v", got)
	}
	if r.hasRotation() {
		t.Fatal("a cancellation before any attempt must not store a rotation")
	}

	r.mustPass()
	if r.st.prdHWCalls != 3 {
		t.Fatalf("each pass without a stored rotation reads the high-water; reads = %d, want 3", r.st.prdHWCalls)
	}
	for i, id := range r.st.prdHWArgs {
		if id != r.repo {
			t.Fatalf("high-water read %d for repo %v, want %v", i, id, r.repo)
		}
	}
	if !r.hasRotation() {
		t.Fatal("an overflowing page must store the rotation")
	}
}

func TestPrunePRDLinkRotationDropsOnlyUnseenRepos(t *testing.T) {
	r := newPRDRig(t)
	r.addN(25, forge.MRStateOpened)
	other := uuid.New()
	r.mustPass()
	if err := r.s.SyncPRDLinkPatches(context.Background(), other, fixProject, r.f, r.f); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.s.prdRotationFor(other); !ok || !r.hasRotation() {
		t.Fatal("both repos should hold a rotation before pruning")
	}

	r.s.PrunePRDLinkRotation(map[uuid.UUID]struct{}{r.repo: {}})
	if _, ok := r.s.prdRotationFor(other); ok {
		t.Error("an unseen repo's rotation must be dropped")
	}
	if !r.hasRotation() {
		t.Error("a seen repo's rotation must be kept")
	}
}

// A restart (or any fresh Service) forgets the cursor: it re-reads the high-water and
// starts from the sentinel, so state loss costs a revisit and never a skipped row.
func TestPRDLinkPatchFreshServiceStartsANewRotation(t *testing.T) {
	r := newPRDRig(t)
	r.addN(25, forge.MRStateOpened)
	r.mustPass()
	if r.st.prdHWCalls != 1 {
		t.Fatalf("service A high-water reads = %d, want 1", r.st.prdHWCalls)
	}

	b := newTestService(r.st)
	if err := b.SyncPRDLinkPatches(context.Background(), r.repo, fixProject, r.f, r.f); err != nil {
		t.Fatal(err)
	}
	if r.st.prdHWCalls != 2 {
		t.Fatalf("service B must read a high-water of its own; reads = %d, want 2", r.st.prdHWCalls)
	}
	r.wantNegInfAfter(r.lastPage())
}

// #5270: a replay after a failed settle, on a description the first visit already
// patched, must not write again when the declared path ends with the linked path.
func TestPRDLinkPatchReplayDoesNotNestADeclaredPathEndingWithTheLinkedPath(t *testing.T) {
	const declared = "prds/done/" + fixOldPath
	s, st, f, id := newPRDFixture(t, func(c *store.ListPRDLinkPatchCandidatesRow, _ *fakeStore, f *fakeForge) {
		c.PrdDonePath = pgtype.Text{String: declared, Valid: true}
		f.issueByIID[fixIssueIID] = forge.Issue{Description: "Implements " + declared + " end to end."}
	})
	runPRDPatch(t, s, f)
	enumerated(t, st)

	if len(f.descriptionUpdates) != 0 {
		t.Fatalf("the replay rewrote an already-patched description: %+v", f.descriptionUpdates)
	}
	if len(f.getIssueCalls) == 0 {
		t.Errorf("this must be the no-match terminal state (which reads the issue), not the binding gate")
	}
	if len(st.prdSettled) != 1 || st.prdSettled[0] != id {
		t.Errorf("expected the edge settled once, got %v", st.prdSettled)
	}
}
