package store_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// prdPatchWholeRange pages the whole eligible set at once: the -infinity/nil-uuid
// sentinel below every key, and +infinity with the largest uuid above every key.
func prdPatchWholeRange(repo uuid.UUID, lim int32) store.ListPRDLinkPatchCandidatesParams {
	return store.ListPRDLinkPatchCandidatesParams{
		RepoID:         repo,
		AfterCreatedAt: pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true},
		AfterID:        uuid.Nil,
		HwCreatedAt:    pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true},
		HwID:           uuid.UUID{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		Lim:            lim,
	}
}

// The SQL half of PRD #72 M5. The forgesvc tests drive the watcher against a fake
// store and so cannot see what the candidate query MATCHES.
//
// THE FIXTURE CARRIES TWO REPOS SHARING AN ISSUE IID, and that is the point rather
// than thoroughness. On a single-repo fixture `r.repo_id = @repo_id` is UNPINNED —
// every row passes with or without it, so deleting the predicate leaves the suite
// green. The blast radius here is not a wrong badge: the watcher holds ONE repo's
// PAT and performs a description WRITE, so a mis-scoped candidate is a cross-tenant
// forge write.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres.
func TestListPRDLinkPatchCandidatesLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()
	q := store.New(pool)

	userID, connID := uuid.New(), uuid.New()
	repoA, repoB := uuid.New(), uuid.New()
	mustExec(ctx, t, pool,
		`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`,
		userID, fmt.Sprintf("prdpatch-%s@e2e", userID))
	mustExec(ctx, t, pool,
		`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		 VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`,
		connID, userID, []byte{0x1})
	for i, r := range []uuid.UUID{repoA, repoB} {
		mustExec(ctx, t, pool,
			`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, enabled)
			 VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', true)`,
			r, connID, 1000+i, fmt.Sprintf("g/r%d", i))
	}

	base := time.Now().Add(-time.Hour)
	// THE SAME ISSUE IID IN BOTH REPOS. issues.forge_issue_iid is unique only per
	// repo, so this is legal — and it is what makes the scope predicate observable.
	const sharedIID = int64(7)
	mkRun := func(repo uuid.UUID, kind, prdPath string, mrIID *int64, settled bool, offset time.Duration) uuid.UUID {
		t.Helper()
		id := uuid.New()
		var settledAt any
		if settled {
			settledAt = time.Now()
		}
		var path any
		if prdPath != "" {
			path = prdPath
		}
		mustExec(ctx, t, pool,
			`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description,
			                   status, mr_iid, prd_done_path, prd_patch_settled_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, 't', 'links prds/72-x.md', 'completed', $6, $7, $8, $9)`,
			id, userID, repo, kind, sharedIID, mrIID, path, settledAt, base.Add(offset))
		return id
	}
	mr := int64(99)

	// wantA is the NEWEST repo-A row on purpose: `superseded` is EXISTS(a newer run
	// on the same repo+issue), and the exclusion rows below are themselves runs on
	// this issue — so ordering wantA first would make it superseded by its own
	// fixture and the flag assertion below would be measuring the fixture, not the
	// query. (Caught by the assertion failing; the first draft had it at offset 0.)
	wantA := mkRun(repoA, "issue", "prds/done/72-x.md", &mr, false, 7*time.Minute)
	// Repo B's run is identical in every way except its repo, and it sits LATER than
	// wantA deliberately. Two predicates depend on that placement:
	//   * the OUTER r.repo_id — dropping it makes this row appear in A's scan;
	//   * the EXISTS's OWN n.repo_id — dropping THAT makes this row supersede wantA,
	//     which the outer predicate cannot catch because an EXISTS does not inherit
	//     the outer WHERE.
	// At an EARLIER offset it pinned only the first: being older, it could not
	// supersede anything, so the subquery's repo predicate was unpinned by the
	// fixture and pinned only by RESIDUE on a reused database — which fails for a
	// reason unrelated to any deliberate row, reads as flakiness, and invites
	// "more isolation" as the fix, deleting the accidental coverage outright.
	crossTenant := mkRun(repoB, "issue", "prds/done/72-x.md", &mr, false, 9*time.Minute)
	// Excluded rows, one per predicate, all in repo A.
	settled := mkRun(repoA, "issue", "prds/done/72-x.md", &mr, true, 2*time.Minute)
	selfImprove := mkRun(repoA, "self_improve", "prds/done/72-x.md", &mr, false, 3*time.Minute)
	// NO `judge` ROW HERE, and the reason is a finding rather than an omission:
	// `runs_kind_shape` (00058) requires kind='judge' to have repo_id IS NULL AND
	// issue_iid IS NULL, so a judge run cannot physically satisfy this query's
	// repo/issue predicates — the fixture cannot even insert one. The `= 'issue'`
	// form is still the right predicate (closed by construction against a future
	// kind, and self_improve above IS reachable and IS the dangerous one), but the
	// specific "an exclusion list would admit judge" hazard is already shut by the
	// CHECK constraint. Recorded so nobody re-adds an uninsertable row.
	//
	// Note also the DB knows a FIFTH kind, `chat`, which protocol.ts's RunKind does
	// not list; it too has repo_id IS NULL and so is unreachable here.
	noPath := mkRun(repoA, "issue", "", &mr, false, 5*time.Minute)
	noMR := mkRun(repoA, "issue", "prds/done/72-x.md", nil, false, 6*time.Minute)

	rows, err := q.ListPRDLinkPatchCandidates(ctx, prdPatchWholeRange(repoA, 50))
	if err != nil {
		t.Fatalf("ListPRDLinkPatchCandidates: %v", err)
	}

	got := map[uuid.UUID]store.ListPRDLinkPatchCandidatesRow{}
	for _, r := range rows {
		got[r.ID] = r
	}
	if _, ok := got[wantA]; !ok {
		t.Errorf("repo A's pending issue run is missing from its own scan")
	}
	// BY IDENTITY, per exclusion, so a failure says which predicate went.
	for _, c := range []struct {
		id  uuid.UUID
		why string
	}{
		{crossTenant, "another repo's run (the r.repo_id scope predicate)"},
		{settled, "an already-settled edge (prd_patch_settled_at IS NULL)"},
		{selfImprove, "a self_improve run (the kind = 'issue' predicate); its issue is a reused backlog container and a LIVE control document"},
		{noPath, "a run that declared no path (prd_done_path IS NOT NULL)"},
		{noMR, "a run with no MR (mr_iid IS NOT NULL)"},
	} {
		if _, present := got[c.id]; present {
			t.Errorf("candidate scan returned %s", c.why)
		}
	}
	if len(rows) != 1 {
		t.Errorf("expected exactly repo A's one candidate, got %d", len(rows))
	}

	// The snapshot rides the candidate row, so the watcher needs no second read.
	if r := got[wantA]; r.IssueDescription != "links prds/72-x.md" {
		t.Errorf("issue_description = %q, want the queue-time snapshot", r.IssueDescription)
	}

	// --- superseded ----------------------------------------------------------
	// A newer run on the SAME issue in the SAME repo flips the flag. Asserted as a
	// transition on one row rather than as a second fixture, so nothing else varies.
	if r := got[wantA]; r.Superseded {
		t.Errorf("no newer run exists yet; superseded must be false")
	}
	mkRun(repoA, "issue", "", &mr, true, 10*time.Minute) // newer, settled so it is not itself a candidate
	rows2, err := q.ListPRDLinkPatchCandidates(ctx, prdPatchWholeRange(repoA, 50))
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if len(rows2) != 1 || !rows2[0].Superseded {
		t.Errorf("a newer run on the same issue must set superseded; got %+v", rows2)
	}

	// --- settle is edge-guarded ----------------------------------------------
	n, err := q.SettlePRDLinkPatch(ctx, wantA)
	if err != nil {
		t.Fatalf("SettlePRDLinkPatch: %v", err)
	}
	if n != 1 {
		t.Errorf("first settle affected %d rows, want 1", n)
	}
	// Guarded on IS NULL so two concurrent pollers cannot both consume one edge.
	if n, err = q.SettlePRDLinkPatch(ctx, wantA); err != nil || n != 0 {
		t.Errorf("second settle affected %d rows (err %v), want 0", n, err)
	}
	rows3, err := q.ListPRDLinkPatchCandidates(ctx, prdPatchWholeRange(repoA, 50))
	if err != nil {
		t.Fatalf("rescan after settle: %v", err)
	}
	if len(rows3) != 0 {
		t.Errorf("a settled edge must not re-enumerate; got %d rows", len(rows3))
	}
}

// Pins the keyset window and high-water read the bounded rotation depends on:
// paging order across equal created_at, the inclusive upper bound, and repo scope.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres.
func TestPRDLinkPatchCandidatesKeysetLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()
	q := store.New(pool)

	userID, connID := uuid.New(), uuid.New()
	repoA, repoB := uuid.New(), uuid.New()
	mustExec(ctx, t, pool,
		`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`,
		userID, fmt.Sprintf("prdpatch-keyset-%s@e2e", userID))
	mustExec(ctx, t, pool,
		`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		 VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`,
		connID, userID, []byte{0x1})
	for i, r := range []uuid.UUID{repoA, repoB} {
		mustExec(ctx, t, pool,
			`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, enabled)
			 VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', true)`,
			r, connID, 2000+i, fmt.Sprintf("g/keyset%d", i))
	}

	base := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	mr := int64(99)
	mk := func(id, repo uuid.UUID, issueIID int64, at time.Time) {
		t.Helper()
		mustExec(ctx, t, pool,
			`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description,
			                   status, mr_iid, prd_done_path, created_at)
			 VALUES ($1, $2, $3, 'issue', $4, 't', 'links prds/72-x.md', 'completed', $5, 'prds/done/72-x.md', $6)`,
			id, userID, repo, issueIID, mr, at)
	}
	// Distinct issue IIDs per row in repo A, so none supersedes another by accident.
	// Rows 1 and 2 share created_at exactly; their ids are chosen so id order is known.
	t0, t1, t2, t3 := base, base.Add(time.Minute), base.Add(2*time.Minute), base.Add(3*time.Minute)
	// Fresh ids each invocation (runs.id is a global primary key and the rows are not
	// cleaned up), ordered bytewise so the expected id order is still known.
	idLow, idHigh := uuid.New(), uuid.New()
	if bytes.Compare(idLow[:], idHigh[:]) > 0 {
		idLow, idHigh = idHigh, idLow
	}
	first, newest := uuid.New(), uuid.New()
	mk(first, repoA, 11, t0)
	mk(idHigh, repoA, 12, t1) // inserted before idLow so insertion order is not id order
	mk(idLow, repoA, 13, t1)
	mk(newest, repoA, 14, t3)
	// Repo B: a row NEWER than every repo-A row (the high-water must ignore it), and
	// one sharing repo A's issue IID 12 with a created_at INSIDE A's window.
	bNewer, bInside := uuid.New(), uuid.New()
	mk(bNewer, repoB, 21, t3.Add(time.Minute))
	mk(bInside, repoB, 12, t2)
	// Repo A rows NEWER than `newest` that are not eligible: one already settled, one
	// with no declared PRD path. The high-water must be the newest ELIGIBLE key, not
	// the newest repo-A key, so dropping the settled or prd_done_path predicate fails here.
	aSettled, aNoPath := uuid.New(), uuid.New()
	mk(aSettled, repoA, 15, t3.Add(30*time.Second))
	mustExec(ctx, t, pool, `UPDATE runs SET prd_patch_settled_at = now() WHERE id = $1`, aSettled)
	mk(aNoPath, repoA, 16, t3.Add(40*time.Second))
	mustExec(ctx, t, pool, `UPDATE runs SET prd_done_path = NULL WHERE id = $1`, aNoPath)

	ids := func(rows []store.ListPRDLinkPatchCandidatesRow) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	eq := func(got, want []uuid.UUID) bool { return slices.Equal(got, want) }

	// High-water: repo A's newest eligible row, ignoring repo B's newer one.
	hw, err := q.GetPRDLinkPatchHighWater(ctx, repoA)
	if err != nil {
		t.Fatalf("GetPRDLinkPatchHighWater: %v", err)
	}
	if hw.ID != newest || !hw.CreatedAt.Time.Equal(t3) {
		t.Fatalf("high-water = (%v, %v), want repo A's newest row (%v, %v)", hw.CreatedAt.Time, hw.ID, t3, newest)
	}

	// First page, bounded by that high-water: ordered by (created_at, id).
	p := prdPatchWholeRange(repoA, 3)
	p.HwCreatedAt, p.HwID = hw.CreatedAt, hw.ID
	page1, err := q.ListPRDLinkPatchCandidates(ctx, p)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if want := []uuid.UUID{first, idLow, idHigh}; !eq(ids(page1), want) {
		t.Fatalf("page 1 = %v, want %v (equal created_at ordered by id)", ids(page1), want)
	}

	// Page 2 resumes strictly after the last key, across the equal-created_at pair,
	// and includes the row equal to the high-water.
	last := page1[len(page1)-1]
	p.AfterCreatedAt, p.AfterID = last.CreatedAt, last.ID
	page2, err := q.ListPRDLinkPatchCandidates(ctx, p)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if want := []uuid.UUID{newest}; !eq(ids(page2), want) {
		t.Fatalf("page 2 = %v, want %v (the row equal to hw is included)", ids(page2), want)
	}

	// Paging inside the equal-created_at pair: after idLow only idHigh (then newest).
	mid := prdPatchWholeRange(repoA, 10)
	mid.AfterCreatedAt, mid.AfterID = pgtype.Timestamptz{Time: t1, Valid: true}, idLow
	midRows, err := q.ListPRDLinkPatchCandidates(ctx, mid)
	if err != nil {
		t.Fatalf("mid page: %v", err)
	}
	if want := []uuid.UUID{idHigh, newest}; !eq(ids(midRows), want) {
		t.Fatalf("mid page = %v, want %v", ids(midRows), want)
	}

	// A newer eligible row above the high-water is excluded from the bounded window.
	above := uuid.New()
	mk(above, repoA, 15, t3.Add(2*time.Minute))
	all, err := q.ListPRDLinkPatchCandidates(ctx, func() store.ListPRDLinkPatchCandidatesParams {
		x := prdPatchWholeRange(repoA, 50)
		x.HwCreatedAt, x.HwID = hw.CreatedAt, hw.ID
		return x
	}())
	if err != nil {
		t.Fatalf("bounded scan: %v", err)
	}
	if want := []uuid.UUID{first, idLow, idHigh, newest}; !eq(ids(all), want) {
		t.Fatalf("bounded scan = %v, want %v (row above hw excluded)", ids(all), want)
	}

	// Repo B's run sharing issue IID 12 with a created_at inside A's window must not
	// appear in A's page, nor mark A's rows superseded.
	for _, r := range all {
		if r.ID == bInside || r.ID == bNewer {
			t.Errorf("repo B's row %v leaked into repo A's bounded page", r.ID)
		}
		if r.ID == idHigh && r.Superseded {
			t.Errorf("repo A's issue-12 row was marked superseded by repo B's run")
		}
	}
}
