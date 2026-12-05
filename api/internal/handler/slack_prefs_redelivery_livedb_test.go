package handler

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// prefsRedeliveryPoster is the Slack surface the notifier needs to resolve and post a DM. The
// embedded interface is nil on purpose: a method this test does not expect fails loudly.
type prefsRedeliveryPoster struct {
	slacksvc.Poster
	mu    sync.Mutex
	posts map[string]int // DM channel -> messages posted
}

func (p *prefsRedeliveryPoster) OpenDM(_ context.Context, slackUserID string) (string, error) {
	return "D-" + slackUserID, nil
}

func (p *prefsRedeliveryPoster) PostBlocks(_ context.Context, channel, _, _ string, _ []slack.Block) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.posts == nil {
		p.posts = map[string]int{}
	}
	p.posts[channel]++
	return "1.0", nil
}

func (p *prefsRedeliveryPoster) PostThreadBroadcast(ctx context.Context, channel, thread, fallback string, blocks []slack.Block) (string, error) {
	return p.PostBlocks(ctx, channel, thread, fallback, blocks)
}

func (p *prefsRedeliveryPoster) postsTo(channel string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.posts[channel]
}

// prefsRecordingSlacker wraps a real Notifier and records every DeliveryID handed to it, so the
// test can tell "the redeliverer re-enqueued the row" from "the claim never selected it".
type prefsRecordingSlacker struct {
	inner notifysvc.Slacker
	mu    sync.Mutex
	ids   []uuid.UUID
}

func (s *prefsRecordingSlacker) PublishNotification(userID uuid.UUID, r notifysvc.SlackRender) {
	s.mu.Lock()
	s.ids = append(s.ids, r.DeliveryID)
	s.mu.Unlock()
	s.inner.PublishNotification(userID, r)
}

func (s *prefsRecordingSlacker) saw(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.ids, id)
}

// startPrefsNotifier builds a Notifier on the live store with the preferences wired and runs it
// until the test ends. Each call is a new instance with an empty DM cache, which is how a
// process restart looks to the redelivery pass.
func startPrefsNotifier(t *testing.T, q *store.Queries, poster slacksvc.Poster) *prefsRecordingSlacker {
	t.Helper()
	n := slacksvc.NewNotifier(q, poster, func(context.Context) (string, error) { return "http://uzi.test", nil }, nil,
		slacksvc.WithNotifyPrefs(q))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); n.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return &prefsRecordingSlacker{inner: n}
}

// waitForSettled polls until the notification's slack_delivered_at is set, bounded at 10s.
func waitForSettled(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (reason *string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var delivered pgtype.Timestamptz
		if err := pool.QueryRow(context.Background(),
			`SELECT slack_delivered_at, slack_suppressed_reason FROM notifications WHERE id = $1`, id).Scan(&delivered, &reason); err != nil {
			t.Fatalf("read notification %s: %v", id, err)
		}
		if delivered.Valid {
			return reason
		}
		if time.Now().After(deadline) {
			t.Fatalf("notification %s was not settled within 10s", id)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// isolateForeignClaims keeps the durable claim (Redeliverer.Pass and the store's
// ClaimPendingSlackNotifications are global, oldest-first and limited) away from every other
// user's pending rows. It locks them FOR UPDATE on a separate transaction so the claim's FOR UPDATE
// SKIP LOCKED skips them, and leaves the owner's rows free. The returned release rolls the
// transaction back; it is idempotent and also registered with t.Cleanup. The lock query uses SKIP
// LOCKED itself, so a row another session holds never blocks this helper, and a context bounds it.
func isolateForeignClaims(t *testing.T, pool *pgxpool.Pool, owner uuid.UUID) (release func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin isolation tx: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer rollbackCancel()
			if err := tx.Rollback(rollbackCtx); err != nil {
				t.Errorf("isolation rollback: %v", err)
			}
		})
	}
	t.Cleanup(release)
	rows, err := tx.Query(ctx, `SELECT id FROM notifications
WHERE user_id <> $1 AND slack_render IS NOT NULL AND slack_delivered_at IS NULL FOR UPDATE SKIP LOCKED`, owner)
	if err != nil {
		t.Fatalf("lock foreign pending rows: %v", err)
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan locked foreign row: %v", err)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("lock foreign pending rows: %v", err)
	}
	return release
}

// TestSlackAutomationOffRedeliveryLiveDB proves the durable Slack path honours an owner's
// automation=off preference end to end (PRD #4849 Example 3), against real notifysvc, a real
// Redeliverer and a real slacksvc.Notifier on a live database: a halt notification is settled
// with reason 'preference' and posts nothing; a pre-upgrade-shaped row that only the redelivery
// pass can reach is settled the same way after a restart; a settled row is never claimed again;
// the in-app rows survive; and an unknown notification kind still posts.
func TestSlackAutomationOffRedeliveryLiveDB(t *testing.T) {
	_, _, pool := cliLiveDB(t)
	ctx := context.Background()
	q := store.New(pool)

	owner := cliSeedUser(t, pool, false)
	slackID := "U" + uuid.NewString()[:10]
	channel := "D-" + slackID
	cliMustExec(t, pool, `UPDATE users SET slack_member_id = $2, slack_resolved_id = $2, slack_link_confirmed_at = now(), slack_notify = true WHERE id = $1`, owner, slackID)
	if _, err := q.UpsertSlackNotifyPrefs(ctx, store.UpsertSlackNotifyPrefsParams{
		UserID: owner, Automation: pgtype.Text{String: apitypes.SlackNotifyOff, Valid: true},
	}); err != nil {
		t.Fatalf("set automation off: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM notifications WHERE user_id = $1`, owner)
		_, _ = pool.Exec(ctx, `DELETE FROM slack_notify_prefs WHERE user_id = $1`, owner)
	})

	const renderJSON = `{"title":"CI auto-fix halted","body":"stopped","link":"","link_label":"","emoji":"","facts":[]}`
	// insertDurable inserts a durable row shaped like a pre-upgrade one: kind and slack_render,
	// no suppression reason, and a last attempt long enough ago to be claimable again.
	insertDurable := func(t *testing.T, kind string, createdAt string) uuid.UUID {
		t.Helper()
		row, err := q.InsertNotification(ctx, store.InsertNotificationParams{
			UserID: owner, Kind: kind, Payload: []byte("{}"), SlackRender: []byte(renderJSON),
		})
		if err != nil {
			t.Fatalf("insert notification: %v", err)
		}
		cliMustExec(t, pool, `UPDATE notifications SET created_at = $2::timestamptz, slack_attempted_at = now() - interval '2 days' WHERE id = $1`, row.ID, createdAt)
		return row.ID
	}
	makeStale := func(t *testing.T, ids ...uuid.UUID) {
		t.Helper()
		cliMustExec(t, pool, `UPDATE notifications SET slack_attempted_at = now() - interval '2 days' WHERE id = ANY($1)`, ids)
	}
	claimOne := func(t *testing.T) []store.ClaimPendingSlackNotificationsRow {
		t.Helper()
		// Other users' pending rows are locked for the duration of the claim, so it can only
		// select (and bump the attempts of) this test's own rows.
		defer isolateForeignClaims(t, pool, owner)()
		rows, err := q.ClaimPendingSlackNotifications(ctx, store.ClaimPendingSlackNotificationsParams{
			RetryAfterSecs: int32(notifysvc.SlackRetryAfter / time.Second), MaxAttempts: notifysvc.MaxSlackAttempts, Lim: 1,
		})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return rows
	}

	// (1) The live path: a halt notification with automation off posts nothing and records why.
	poster1 := &prefsRedeliveryPoster{}
	rec1 := startPrefsNotifier(t, q, poster1)
	svc := notifysvc.New(q, rec1, 0, nil)
	liveRow, err := svc.Notify(ctx, notifysvc.Notification{
		UserID: owner, Kind: "ci_autofix_halted", Payload: map[string]string{"why": "test"},
		Slack:        &notifysvc.SlackRender{Title: "CI auto-fix halted", Body: "stopped"},
		DurableSlack: true,
	})
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if reason := waitForSettled(t, pool, liveRow.ID); reason == nil || *reason != notifysvc.SlackSuppressedReasonPreference {
		t.Fatalf("live halt notification reason = %v, want %q", reason, notifysvc.SlackSuppressedReasonPreference)
	}
	if n := poster1.postsTo(channel); n != 0 {
		t.Fatalf("live halt notification posted %d DMs with automation off, want 0", n)
	}

	// (2) A lone stale control row, the oldest of this test's pending rows (every other user's
	// pending rows are locked out of the claim): the claim must select exactly it, which shows the
	// claim query and the fixture ordering work, then settle it.
	control := insertDurable(t, "ci_autofix_halted", "1990-01-01")
	rows := claimOne(t)
	if len(rows) != 1 || rows[0].ID != control {
		t.Fatalf("claim of the lone stale control row = %v, want exactly %s", rows, control)
	}
	if err := q.MarkNotificationSlackDelivered(ctx, control); err != nil {
		t.Fatalf("settle control: %v", err)
	}

	// (3) A pre-upgrade-shaped row is redelivered by a fresh Redeliverer over a fresh Notifier (a
	// restart) with automation off: it is re-enqueued, then settled with 'preference', no DM.
	fixture := insertDurable(t, "ci_autofix_halted", "1990-01-02")
	poster2 := &prefsRedeliveryPoster{}
	rec2 := startPrefsNotifier(t, q, poster2)
	// The settled live row and the control row are made stale first: a claim that stopped
	// filtering on slack_delivered_at would then hand them to the Slacker, so the assertion below
	// can fail. Other users' pending rows are locked out of the pass.
	makeStale(t, liveRow.ID, control)
	releaseIsolation := isolateForeignClaims(t, pool, owner)
	published, err := notifysvc.NewRedeliverer(q, rec2, nil).Pass(ctx)
	releaseIsolation()
	if err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if published < 1 || !rec2.saw(fixture) {
		t.Fatalf("redelivery pass published %d and saw fixture=%v, want the fixture re-enqueued", published, rec2.saw(fixture))
	}
	if rec2.saw(control) || rec2.saw(liveRow.ID) {
		t.Fatalf("redelivery pass re-enqueued an already settled row")
	}
	if reason := waitForSettled(t, pool, fixture); reason == nil || *reason != notifysvc.SlackSuppressedReasonPreference {
		t.Fatalf("redelivered fixture reason = %v, want %q", reason, notifysvc.SlackSuppressedReasonPreference)
	}
	if n := poster2.postsTo(channel); n != 0 {
		t.Fatalf("redelivered fixture posted %d DMs with automation off, want 0", n)
	}

	// (4) Settled rows are never claimed again, however stale their last attempt. All three are
	// the only unlocked candidates, so a claim that dropped the delivered filter would return one
	// of them.
	makeStale(t, liveRow.ID, control, fixture)
	for _, r := range claimOne(t) {
		if r.ID == liveRow.ID || r.ID == control || r.ID == fixture {
			t.Fatalf("claim returned the settled notification %s", r.ID)
		}
	}

	// (5) The in-app rows are kept: suppression settles the Slack delivery, it deletes nothing.
	var kept int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE id = ANY($1)`, []uuid.UUID{liveRow.ID, control, fixture}).Scan(&kept); err != nil {
		t.Fatalf("count: %v", err)
	}
	if kept != 3 {
		t.Fatalf("in-app notification rows kept = %d, want 3", kept)
	}

	// (6) An unknown kind is an account notice: it posts even with automation off, and is stamped
	// delivered with no suppression reason.
	unknown, err := svc.Notify(ctx, notifysvc.Notification{
		UserID: owner, Kind: fmt.Sprintf("zz_unknown_kind_%s", uuid.NewString()[:8]),
		Slack:        &notifysvc.SlackRender{Title: "Heads up", Body: "an unclassified notice"},
		DurableSlack: true,
	})
	if err != nil {
		t.Fatalf("Notify unknown kind: %v", err)
	}
	if reason := waitForSettled(t, pool, unknown.ID); reason != nil {
		t.Fatalf("unknown-kind notification reason = %q, want NULL (it was posted)", *reason)
	}
	if n := poster1.postsTo(channel); n != 1 {
		t.Fatalf("unknown-kind notification posted %d DMs, want exactly 1", n)
	}
}
