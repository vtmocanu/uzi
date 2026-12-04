package store

import (
	"context"
	"reflect"
	"regexp"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PRD #4848: the Slack App Home's open-decision list (ListOpenDecisionRunIDsForUser) and the by-ids
// decoration read (ListRunsForUserByIDs). The users, repos and runs are real rows owned by fresh
// users; deleting the user at cleanup cascades to its repos and runs.

var slackHomeIID int64 = 4_848_000

// slackHomeSeedRun inserts one run of the given kind and status, shaped as runs_kind_shape requires.
// target is the run a judge or cross_check run points at; statusSince is when it entered its status.
func slackHomeSeedRun(ctx context.Context, t *testing.T, pool *pgxpool.Pool, user, repo uuid.UUID, kind, status string, statusSince time.Time, target uuid.UUID) uuid.UUID {
	t.Helper()
	return slackHomeSeedRunWithID(ctx, t, pool, uuid.New(), user, repo, kind, status, statusSince, target)
}

func slackHomeSeedRunWithID(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id, user, repo uuid.UUID, kind, status string, statusSince time.Time, target uuid.UUID) uuid.UUID {
	t.Helper()
	slackHomeIID++
	iid := slackHomeIID
	var sql string
	args := []any{id, user, status, statusSince}
	switch kind {
	case "issue":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, repo_id, issue_iid, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'issue', $5, $6, 't', 'd')`
		args = append(args, repo, iid)
	case "prompt":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, repo_id, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'prompt', $5, 't', 'd')`
		args = append(args, repo)
	case "chat":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'chat', 't', 'd')`
	case "judge":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, target_run_id, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'judge', $5, 't', 'd')`
		args = append(args, target)
	case "cross_check":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, repo_id, target_run_id, harness, report_only, budget_wall_seconds, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'cross_check', $5, $6, 'claude', true, 600, 't', 'd')`
		args = append(args, repo, target)
	case "eval_trial":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, repo_id, report_only, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'eval_trial', $5, true, 't', 'd')`
		args = append(args, repo)
	case "eval_grade":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, repo_id, harness, report_only, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'eval_grade', $5, 'claude', true, 't', 'd')`
		args = append(args, repo)
	case "eval_holdout":
		sql = `INSERT INTO runs (id, user_id, status, status_since, kind, repo_id, report_only, issue_title, issue_description)
		       VALUES ($1, $2, $3, $4, 'eval_holdout', $5, true, 't', 'd')`
		args = append(args, repo)
	default:
		t.Fatalf("slackHomeSeedRun: unknown kind %q", kind)
	}
	raExec(ctx, t, pool, sql, args...)
	return id
}

func sortedIDs(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	sort.Strings(out)
	return out
}

// the kinds the Runs page never lists, and so no Slack surface may list.
var slackHomeHiddenKinds = []string{"chat", "judge", "cross_check", "eval_trial", "eval_grade", "eval_holdout"}

// Every value runs.status allows (runs_status_check), split by whether the Home lists the run as an
// open decision: only a run waiting on its owner is one.
var (
	slackHomeDecisionStatuses    = []string{"awaiting_approval", "awaiting_input"}
	slackHomeNonDecisionStatuses = []string{"queued", "claimed", "running", "limit_wait", "completed", "failed", "cancelled",
		"awaiting_followup", "pool_wait", "paused", "recovery_wait"}
)

var slackHomeQuotedValue = regexp.MustCompile(`'([a-z_]+)'`)

// slackHomeRunsStatusDomain is the set of statuses the live runs_status_check constraint allows.
func slackHomeRunsStatusDomain(ctx context.Context, t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'runs_status_check' AND conrelid = 'runs'::regclass`).Scan(&def); err != nil {
		t.Fatalf("read runs_status_check: %v", err)
	}
	var out []string
	for _, m := range slackHomeQuotedValue.FindAllStringSubmatch(def, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

func TestListOpenDecisionRunIDsForUserLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	ctx, pool, q := f.ctx, f.pool, f.q
	user1, conn1 := raSeedUserConn(ctx, t, pool, true)
	user2, conn2 := raSeedUserConn(ctx, t, pool, true)
	repo1 := raSeedRepo(ctx, t, pool, conn1, "sh4848-"+uuid.NewString()[:8]+"/r1", true)
	repo2 := raSeedRepo(ctx, t, pool, conn2, "sh4848-"+uuid.NewString()[:8]+"/r2", true)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// The open decisions of user 1, with distinct wait starts except one tie group.
	waitedLongest := slackHomeSeedRun(ctx, t, pool, user1, repo1, "issue", "awaiting_input", now.Add(-5*time.Hour), uuid.Nil)
	secondLongest := slackHomeSeedRun(ctx, t, pool, user1, repo1, "issue", "awaiting_approval", now.Add(-3*time.Hour), uuid.Nil)
	// Six decisions that began waiting at the same instant, inserted in descending id order: only the
	// query's own tie-break, not insertion order, can return them ascending.
	tieIDs := make([]uuid.UUID, 6)
	for i := range tieIDs {
		tieIDs[i] = uuid.New()
	}
	sort.Slice(tieIDs, func(i, j int) bool { return tieIDs[i].String() > tieIDs[j].String() })
	for _, id := range tieIDs {
		slackHomeSeedRunWithID(ctx, t, pool, id, user1, repo1, "issue", "awaiting_approval", now.Add(-2*time.Hour), uuid.Nil)
	}
	newest := slackHomeSeedRun(ctx, t, pool, user1, repo1, "prompt", "awaiting_input", now.Add(-time.Hour), uuid.Nil)

	// Older than every decision, so any of these slipping through would come first: one run in every
	// status that is not a decision. The domain check makes a status added to runs_status_check fail
	// here until it is classified, so the IN list cannot silently gain a hole.
	domain := append(append([]string{}, slackHomeDecisionStatuses...), slackHomeNonDecisionStatuses...)
	sort.Strings(domain)
	if got := slackHomeRunsStatusDomain(ctx, t, pool); !reflect.DeepEqual(got, domain) {
		t.Fatalf("runs_status_check allows %v, but this test classifies %v: classify the new or removed status as a decision or not", got, domain)
	}
	for _, st := range slackHomeNonDecisionStatuses {
		slackHomeSeedRun(ctx, t, pool, user1, repo1, "issue", st, now.Add(-30*time.Hour), uuid.Nil)
	}
	for _, kind := range slackHomeHiddenKinds {
		slackHomeSeedRun(ctx, t, pool, user1, repo1, kind, "awaiting_approval", now.Add(-20*time.Hour), secondLongest)
	}
	// Another owner's decision, the oldest of all.
	slackHomeSeedRun(ctx, t, pool, user2, repo2, "issue", "awaiting_approval", now.Add(-40*time.Hour), uuid.Nil)

	got, err := q.ListOpenDecisionRunIDsForUser(ctx, user1)
	if err != nil {
		t.Fatal(err)
	}
	want := []uuid.UUID{waitedLongest, secondLongest}
	for i := len(tieIDs) - 1; i >= 0; i-- {
		want = append(want, tieIDs[i])
	}
	want = append(want, newest)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("open decisions of user 1 = %v\nwant (oldest wait first, id breaking the tie; owner, status and kind filters applied) %v", got, want)
	}

	// Control for the owner scope: user 2 sees only its own decision.
	other, err := q.ListOpenDecisionRunIDsForUser(ctx, user2)
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 1 {
		t.Errorf("open decisions of user 2 = %v, want exactly its own one", other)
	}
	none, err := q.ListOpenDecisionRunIDsForUser(ctx, uuid.New())
	if err != nil || len(none) != 0 {
		t.Errorf("open decisions of an unknown user = %v, %v, want none", none, err)
	}
}

func TestListOpenDecisionRunIDsForUserCapsAtFiftyLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	ctx, pool, q := f.ctx, f.pool, f.q
	user, conn := raSeedUserConn(ctx, t, pool, true)
	repo := raSeedRepo(ctx, t, pool, conn, "sh4848-"+uuid.NewString()[:8]+"/cap", true)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 60 decisions inserted newest first, so insertion order is not the answer.
	ids := make([]uuid.UUID, 60)
	for i := 59; i >= 0; i-- {
		ids[i] = slackHomeSeedRun(ctx, t, pool, user, repo, "issue", "awaiting_approval", now.Add(-time.Duration(60-i)*time.Minute), uuid.Nil)
	}
	// ids[0] waited longest (-60m); ids[59] the shortest (-1m).
	got, err := q.ListOpenDecisionRunIDsForUser(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 50 || !reflect.DeepEqual(got, ids[:50]) {
		t.Errorf("got %d ids, want the 50 longest-waiting (first %v, last %v)", len(got), firstID(got), lastID(got))
	}
}

func firstID(ids []uuid.UUID) any {
	if len(ids) == 0 {
		return nil
	}
	return ids[0]
}

func lastID(ids []uuid.UUID) any {
	if len(ids) == 0 {
		return nil
	}
	return ids[len(ids)-1]
}

func TestListRunsForUserByIDsLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	ctx, pool, q := f.ctx, f.pool, f.q
	user1, conn1 := raSeedUserConn(ctx, t, pool, true)
	user2, conn2 := raSeedUserConn(ctx, t, pool, true)
	repo1 := raSeedRepo(ctx, t, pool, conn1, "sh4848-"+uuid.NewString()[:8]+"/b1", true)
	repo2 := raSeedRepo(ctx, t, pool, conn2, "sh4848-"+uuid.NewString()[:8]+"/b2", true)
	now := time.Now().UTC().Truncate(time.Microsecond)

	done := slackHomeSeedRun(ctx, t, pool, user1, repo1, "issue", "completed", now.Add(-4*time.Hour), uuid.Nil)
	waiting := slackHomeSeedRun(ctx, t, pool, user1, repo1, "issue", "awaiting_approval", now.Add(-3*time.Hour), uuid.Nil)
	running := slackHomeSeedRun(ctx, t, pool, user1, repo1, "prompt", "running", now.Add(-2*time.Hour), uuid.Nil)
	notRequested := slackHomeSeedRun(ctx, t, pool, user1, repo1, "issue", "awaiting_input", now.Add(-time.Hour), uuid.Nil)
	hidden := make([]uuid.UUID, 0, len(slackHomeHiddenKinds))
	for _, kind := range slackHomeHiddenKinds {
		hidden = append(hidden, slackHomeSeedRun(ctx, t, pool, user1, repo1, kind, "awaiting_approval", now.Add(-time.Hour), waiting))
	}
	foreign := slackHomeSeedRun(ctx, t, pool, user2, repo2, "issue", "awaiting_approval", now.Add(-time.Hour), uuid.Nil)

	cutoff := pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true}
	byIDs := func(user uuid.UUID, ids []uuid.UUID) []ListRunsForUserByIDsRow {
		t.Helper()
		rows, err := q.ListRunsForUserByIDs(ctx, ListRunsForUserByIDsParams{BackgroundGraceCutoff: cutoff, UserID: user, Ids: ids})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	idsOf := func(rows []ListRunsForUserByIDsRow) []uuid.UUID {
		out := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			out[i] = r.Run.ID
		}
		return out
	}

	// Everything asked for at once: another owner's run, the hidden kinds and an unknown id are
	// refused, a run that is not a decision (completed, running) is served, one not asked is not.
	asked := append([]uuid.UUID{done, waiting, running, foreign, uuid.New()}, hidden...)
	rows := byIDs(user1, asked)
	if got, want := sortedIDs(idsOf(rows)), sortedIDs([]uuid.UUID{done, waiting, running}); !reflect.DeepEqual(got, want) {
		t.Errorf("ListRunsForUserByIDs = %v, want exactly the requested runs of this owner in listed kinds %v", got, want)
	}
	for _, r := range rows {
		if r.Run.ID == notRequested {
			t.Error("a run that was not requested was returned")
		}
	}
	if got := byIDs(user1, []uuid.UUID{foreign}); len(got) != 0 {
		t.Errorf("another owner's run was returned: %v", idsOf(got))
	}
	if got := byIDs(user2, []uuid.UUID{foreign}); len(got) != 1 {
		t.Errorf("control: the owner's own run was not returned (%d rows)", len(got))
	}
	for i, kind := range slackHomeHiddenKinds {
		if got := byIDs(user1, []uuid.UUID{hidden[i]}); len(got) != 0 {
			t.Errorf("a %s run was returned", kind)
		}
	}
	if got := byIDs(user1, []uuid.UUID{}); len(got) != 0 {
		t.Errorf("an empty id set returned %d rows", len(got))
	}

	// The by-ids row is the list row: the same run through both queries converts to equal values.
	list, err := q.ListRunsForUser(ctx, ListRunsForUserParams{BackgroundGraceCutoff: cutoff, UserID: user1})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[uuid.UUID]ListRunsForUserRow{}
	for _, r := range list {
		byID[r.Run.ID] = r
	}
	for _, r := range rows {
		want, ok := byID[r.Run.ID]
		if !ok {
			t.Fatalf("run %s is in the by-ids result but not in ListRunsForUser", r.Run.ID)
		}
		if got := ListRunsForUserRow(r); !reflect.DeepEqual(got, want) {
			t.Errorf("run %s: the by-ids row differs from the list row\n by ids: %+v\n   list: %+v", r.Run.ID, got, want)
		}
	}
	if len(list) != 4 {
		t.Errorf("fixture: ListRunsForUser returned %d runs for user 1, want its 4 listed ones", len(list))
	}
}
