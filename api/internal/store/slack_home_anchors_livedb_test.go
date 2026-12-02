package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PRD #4848 (module 3, D4, D8): the Slack App Home resolves a notifier change mark to its owner
// (GetRunOwnerForSlackHome) and links into the owner's own live DM threads (ListSlackHomeAnchors).
// The users, runs and anchors are real rows owned by fresh users; deleting the user at cleanup
// cascades to its runs and from there to their slack_run_messages rows.

var slackHomeAnchorSeq int

// slackHomeSeedAnchor inserts the run's DM anchor with a channel and a root that no other row has,
// and returns the row ListSlackHomeAnchors must hand back for it. invalidated stamps
// delivery_invalidated_at, as InvalidateSlackRunDelivery does.
func slackHomeSeedAnchor(ctx context.Context, t *testing.T, pool *pgxpool.Pool, run uuid.UUID, invalidated bool) ListSlackHomeAnchorsRow {
	t.Helper()
	slackHomeAnchorSeq++
	row := ListSlackHomeAnchorsRow{
		RunID:     run,
		ChannelID: "D" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:10],
		RootTs:    fmt.Sprintf("1760000000.%06d", slackHomeAnchorSeq),
	}
	var invalidatedAt pgtype.Timestamptz
	if invalidated {
		invalidatedAt = pgtype.Timestamptz{Time: time.Now().UTC().Truncate(time.Microsecond), Valid: true}
	}
	raExec(ctx, t, pool, `INSERT INTO slack_run_messages (run_id, channel_id, root_ts, updated_at, delivery_invalidated_at)
	                      VALUES ($1, $2, $3, now(), $4)`, row.RunID, row.ChannelID, row.RootTs, invalidatedAt)
	return row
}

func TestGetRunOwnerForSlackHomeLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	ctx, pool, q := f.ctx, f.pool, f.q
	user1, conn1 := raSeedUserConn(ctx, t, pool, true)
	user2, conn2 := raSeedUserConn(ctx, t, pool, true)
	repo1 := raSeedRepo(ctx, t, pool, conn1, "sh4848-"+uuid.NewString()[:8]+"/o1", true)
	repo2 := raSeedRepo(ctx, t, pool, conn2, "sh4848-"+uuid.NewString()[:8]+"/o2", true)
	now := time.Now().UTC().Truncate(time.Microsecond)

	issue := slackHomeSeedRun(ctx, t, pool, user1, repo1, "issue", "running", now, uuid.Nil)
	// Kinds the Home never lists still resolve: the caller, not this read, applies runkind.Listed.
	chat := slackHomeSeedRun(ctx, t, pool, user1, repo1, "chat", "running", now, uuid.Nil)
	judge := slackHomeSeedRun(ctx, t, pool, user1, repo1, "judge", "completed", now, issue)
	// A second owner's run must resolve to that owner, not to whoever asks first.
	prompt := slackHomeSeedRun(ctx, t, pool, user2, repo2, "prompt", "running", now, uuid.Nil)

	for _, c := range []struct {
		name string
		want GetRunOwnerForSlackHomeRow
	}{
		{"issue", GetRunOwnerForSlackHomeRow{ID: issue, UserID: user1, Kind: "issue"}},
		{"chat", GetRunOwnerForSlackHomeRow{ID: chat, UserID: user1, Kind: "chat"}},
		{"judge", GetRunOwnerForSlackHomeRow{ID: judge, UserID: user1, Kind: "judge"}},
		{"prompt of another owner", GetRunOwnerForSlackHomeRow{ID: prompt, UserID: user2, Kind: "prompt"}},
	} {
		got, err := q.GetRunOwnerForSlackHome(ctx, c.want.ID)
		if err != nil {
			t.Errorf("%s: GetRunOwnerForSlackHome(%s): %v", c.name, c.want.ID, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: GetRunOwnerForSlackHome = %+v, want %+v", c.name, got, c.want)
		}
	}

	if _, err := q.GetRunOwnerForSlackHome(ctx, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("an unknown run id: err = %v, want pgx.ErrNoRows", err)
	}
}

func TestListSlackHomeAnchorsLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	ctx, pool, q := f.ctx, f.pool, f.q
	userA, connA := raSeedUserConn(ctx, t, pool, true)
	userB, connB := raSeedUserConn(ctx, t, pool, true)
	repoA := raSeedRepo(ctx, t, pool, connA, "sh4848-"+uuid.NewString()[:8]+"/aa", true)
	repoB := raSeedRepo(ctx, t, pool, connB, "sh4848-"+uuid.NewString()[:8]+"/ab", true)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Owner A: a live anchor, an invalidated one, a run that was never notified, and a second live
	// anchor that is never asked for.
	liveA := slackHomeSeedRun(ctx, t, pool, userA, repoA, "issue", "running", now, uuid.Nil)
	invalidatedA := slackHomeSeedRun(ctx, t, pool, userA, repoA, "issue", "completed", now, uuid.Nil)
	unanchoredA := slackHomeSeedRun(ctx, t, pool, userA, repoA, "prompt", "running", now, uuid.Nil)
	notAskedA := slackHomeSeedRun(ctx, t, pool, userA, repoA, "issue", "running", now, uuid.Nil)
	liveAnchorA := slackHomeSeedAnchor(ctx, t, pool, liveA, false)
	slackHomeSeedAnchor(ctx, t, pool, invalidatedA, true)
	slackHomeSeedAnchor(ctx, t, pool, notAskedA, false)
	// Owner B: a live anchor.
	liveB := slackHomeSeedRun(ctx, t, pool, userB, repoB, "issue", "running", now, uuid.Nil)
	liveAnchorB := slackHomeSeedAnchor(ctx, t, pool, liveB, false)

	anchors := func(user uuid.UUID, ids []uuid.UUID) []ListSlackHomeAnchorsRow {
		t.Helper()
		rows, err := q.ListSlackHomeAnchors(ctx, ListSlackHomeAnchorsParams{UserID: user, RunIds: ids})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}

	// A asks for all four ids (including B's run): only its own live anchor comes back. B's run is
	// excluded by the owner filter, the invalidated one by the live filter, the un-anchored one has no
	// row, and the live anchor that was not asked for is not returned.
	asked := []uuid.UUID{liveA, invalidatedA, unanchoredA, liveB}
	if got, want := anchors(userA, asked), []ListSlackHomeAnchorsRow{liveAnchorA}; !reflect.DeepEqual(got, want) {
		t.Errorf("anchors of A for %v = %+v, want exactly its live anchor %+v", asked, got, want)
	}

	// B asks for A's runs: none of them is B's, so nothing comes back.
	if got := anchors(userB, []uuid.UUID{liveA, invalidatedA, unanchoredA, notAskedA}); len(got) != 0 {
		t.Errorf("anchors of B for A's runs = %+v, want none: another owner's anchor was returned", got)
	}

	// Control for the owner scope: the same ids as B's own return B's anchor, and an unknown owner
	// gets nothing even for runs that have live anchors.
	if got, want := anchors(userB, []uuid.UUID{liveB, liveA}), []ListSlackHomeAnchorsRow{liveAnchorB}; !reflect.DeepEqual(got, want) {
		t.Errorf("anchors of B for its own run (and A's) = %+v, want %+v", got, want)
	}
	if got := anchors(uuid.New(), []uuid.UUID{liveA, liveB}); len(got) != 0 {
		t.Errorf("anchors of an unknown user = %+v, want none", got)
	}

	// The invalidated anchor is excluded only by the live filter: asked for alone, as its own owner.
	if got := anchors(userA, []uuid.UUID{invalidatedA}); len(got) != 0 {
		t.Errorf("an invalidated anchor was returned: %+v", got)
	}

	// An empty or missing id set asks for nothing.
	if got := anchors(userA, []uuid.UUID{}); len(got) != 0 {
		t.Errorf("an empty id set returned %+v", got)
	}
	if got := anchors(userA, nil); len(got) != 0 {
		t.Errorf("a nil id set returned %+v", got)
	}
}

func TestListSlackHomeAnchorsOrdersByRunIDLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	ctx, pool, q := f.ctx, f.pool, f.q
	user, conn := raSeedUserConn(ctx, t, pool, true)
	repo := raSeedRepo(ctx, t, pool, conn, "sh4848-"+uuid.NewString()[:8]+"/ord", true)
	now := time.Now().UTC().Truncate(time.Microsecond)

	ids := make([]uuid.UUID, 6)
	for i := range ids {
		ids[i] = uuid.New()
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })

	// Seed and ask in descending id order: only the query's own ORDER BY returns them ascending.
	byRun := map[uuid.UUID]ListSlackHomeAnchorsRow{}
	asked := make([]uuid.UUID, 0, len(ids))
	for i := len(ids) - 1; i >= 0; i-- {
		slackHomeSeedRunWithID(ctx, t, pool, ids[i], user, repo, "issue", "running", now, uuid.Nil)
		byRun[ids[i]] = slackHomeSeedAnchor(ctx, t, pool, ids[i], false)
		asked = append(asked, ids[i])
	}
	want := make([]ListSlackHomeAnchorsRow, len(ids))
	for i, id := range ids {
		want[i] = byRun[id]
	}

	got, err := q.ListSlackHomeAnchors(ctx, ListSlackHomeAnchorsParams{UserID: user, RunIds: asked})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("anchors = %+v\nwant every asked anchor, run id ascending: %+v", got, want)
	}
}
