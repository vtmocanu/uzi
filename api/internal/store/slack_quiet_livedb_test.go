package store_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4850 M1 store seam, against a REAL Postgres: migration 00598 (round trip and constraints),
// the quiet-hours preference writes, the Slack zone fence, the deferred-item store with its bound,
// the scheduled-send claims, finishes and recovery, the decision statements and the retention
// deletes. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres
// (./e2e/run-store-it.sh).

// quietFx is one test's database handle. Every test starts with empty slack_deferred_items and
// slack_scheduled_sends: only these tests touch the pair, and several statements under test scan
// every owner.
type quietFx struct {
	ctx  context.Context
	dsn  string
	pool *pgxpool.Pool
	q    *store.Queries
	boot uuid.UUID
}

func newQuietFx(t *testing.T) *quietFx {
	t.Helper()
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
	t.Cleanup(pool.Close)
	fx := &quietFx{ctx: ctx, dsn: dsn, pool: pool, q: store.New(pool), boot: uuid.New()}
	mustExec(ctx, t, pool, `DELETE FROM slack_deferred_items`)
	mustExec(ctx, t, pool, `DELETE FROM slack_scheduled_sends`)
	return fx
}

func (fx *quietFx) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	mustExec(fx.ctx, t, fx.pool, sql, args...)
}

// quietScalar runs a one-row, one-column query and returns the value.
func quietScalar[T any](t *testing.T, fx *quietFx, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := fx.pool.QueryRow(fx.ctx, sql, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return v
}

// user inserts a user with a confirmed Slack link (a deliverable owner) and removes it (cascading
// its rows) when the test ends.
func (fx *quietFx) user(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	fx.exec(t, `INSERT INTO users (id, email, password_hash, slack_notify, slack_resolved_id, slack_link_confirmed_at)
		VALUES ($1, $2, 'x', true, $3, now())`,
		id, fmt.Sprintf("slackquiet-%s@e2e", id), "U"+strings.ToUpper(strings.ReplaceAll(id.String(), "-", ""))[:18])
	t.Cleanup(func() { _, _ = fx.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return id
}

// run inserts a repo-less (chat-shaped) run in the given status; gateRevision and openQuestion fill the columns the
// decision statements compare against.
func (fx *quietFx) run(t *testing.T, owner uuid.UUID, status string, gateRevision int64, openQuestion string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var q any
	if openQuestion != "" {
		q = openQuestion
	}
	fx.exec(t, `INSERT INTO runs (id, user_id, kind, issue_title, issue_description, status, gate_revision, open_question_id)
		VALUES ($1, $2, 'chat', 't', 'd', $3, $4, $5)`, id, owner, status, gateRevision, q)
	return id
}

// anchor inserts a run's Slack anchor; gateTs/questionTs and their revision/id may be empty.
func (fx *quietFx) anchor(t *testing.T, runID uuid.UUID, gateTs string, gateRevision int64, questionID, questionTs string) {
	t.Helper()
	var gts, gr, qid, qts any
	if gateTs != "" {
		gts, gr = gateTs, gateRevision
	}
	if questionID != "" {
		qid = questionID
	}
	if questionTs != "" {
		qts = questionTs
	}
	fx.exec(t, `INSERT INTO slack_run_messages (run_id, channel_id, root_ts, gate_ts, gate_revision, question_id, question_ts, updated_at)
		VALUES ($1, 'D1', $2, $3, $4, $5, $6, now())`, runID, "1."+runID.String(), gts, gr, qid, qts)
}

func quietTS(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func quietUUID(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

func quietTxt(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

// tm is a wall-clock time of day for the quiet columns.
func quietTime(h, m int) pgtype.Time {
	return pgtype.Time{Microseconds: (int64(h)*3600 + int64(m)*60) * 1_000_000, Valid: true}
}

func quietSQLState(t *testing.T, what string, err error, code, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code || (constraint != "" && pgErr.ConstraintName != constraint) {
		t.Fatalf("%s: want SQLSTATE %s %s, got %v", what, code, constraint, err)
	}
}

// deferItem defers one quiet-route item for the owner (a decision when class is "decision").
func (fx *quietFx) deferItem(t *testing.T, owner uuid.UUID, runID pgtype.UUID, class, key string, windowEnd time.Time) store.DeferSlackItemRow {
	t.Helper()
	row, err := fx.q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{
		UserID: owner, RunID: runID, Class: class, ItemKey: key, Route: "quiet", Kind: "k", WindowEnd: quietTS(windowEnd),
	})
	if err != nil {
		t.Fatalf("DeferSlackItem(%s): %v", key, err)
	}
	return row
}

// claim claims the quiet-flush slot for the owner at fx.boot, owning every row up to slotEnd.
func (fx *quietFx) claim(t *testing.T, owner uuid.UUID, slot string, slotEnd time.Time) store.ClaimAndOwnSlackSendRow {
	t.Helper()
	row, err := fx.q.ClaimAndOwnSlackSend(fx.ctx, store.ClaimAndOwnSlackSendParams{
		UserID: owner, Kind: "quiet_flush", Slot: slot, Boot: fx.boot, SlotEnd: quietTS(slotEnd),
	})
	if err != nil {
		t.Fatalf("ClaimAndOwnSlackSend(%s): %v", slot, err)
	}
	return row
}

func (fx *quietFx) start(t *testing.T, id uuid.UUID, listed []uuid.UUID, overflow int32) {
	t.Helper()
	// A message that carries an overflow count also records the id of the counter row it read (the
	// owner's live overflow row of the claim's route), as the notifier does.
	var counter pgtype.UUID
	if overflow > 0 {
		counter = quietScalar[pgtype.UUID](t, fx, `SELECT d.id FROM slack_scheduled_sends s
			JOIN slack_deferred_items d ON d.user_id = s.user_id AND d.class = 'overflow' AND d.consumed_at IS NULL
			 AND d.route = CASE s.kind WHEN 'digest' THEN 'digest' ELSE 'quiet' END
			WHERE s.id = $1`, id)
	}
	n, err := fx.q.MarkSlackSendStarted(fx.ctx, store.MarkSlackSendStartedParams{ID: id, Boot: fx.boot, ListedDecisions: listed, OverflowReported: overflow, OverflowItemID: counter})
	if err != nil || n != 1 {
		t.Fatalf("MarkSlackSendStarted: n=%d err=%v", n, err)
	}
}

func (fx *quietFx) sendState(t *testing.T, id uuid.UUID) (string, int32) {
	t.Helper()
	var state string
	var attempts int32
	if err := fx.pool.QueryRow(fx.ctx, `SELECT state, attempts FROM slack_scheduled_sends WHERE id = $1`, id).Scan(&state, &attempts); err != nil {
		t.Fatalf("send %s: %v", id, err)
	}
	return state, attempts
}

func (fx *quietFx) owner(t *testing.T, item uuid.UUID) pgtype.UUID {
	t.Helper()
	return quietScalar[pgtype.UUID](t, fx, `SELECT summary_claim_id FROM slack_deferred_items WHERE id = $1`, item)
}

func (fx *quietFx) consumed(t *testing.T, item uuid.UUID) bool {
	t.Helper()
	return quietScalar[bool](t, fx, `SELECT consumed_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, item)
}

func (fx *quietFx) exists(t *testing.T, item uuid.UUID) bool {
	t.Helper()
	return quietScalar[bool](t, fx, `SELECT EXISTS (SELECT 1 FROM slack_deferred_items WHERE id = $1)`, item)
}

func (fx *quietFx) state(t *testing.T, item uuid.UUID) string {
	t.Helper()
	return quietScalar[string](t, fx, `SELECT COALESCE(decision_state, '') FROM slack_deferred_items WHERE id = $1`, item)
}

func (fx *quietFx) folded(t *testing.T, owner uuid.UUID, route string) int32 {
	t.Helper()
	var n int32
	err := fx.pool.QueryRow(fx.ctx, `SELECT folded FROM slack_deferred_items
		WHERE user_id = $1 AND item_key = $2 AND consumed_at IS NULL`, owner, "overflow:"+route).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatalf("overflow count: %v", err)
	}
	return n
}

// backdate moves a deferred row's timestamps into the past.
func (fx *quietFx) backdate(t *testing.T, item uuid.UUID, column string, age time.Duration) {
	t.Helper()
	fx.exec(t, fmt.Sprintf(`UPDATE slack_deferred_items SET %s = now() - make_interval(secs => $2) WHERE id = $1`, column), item, age.Seconds())
}

func quietIDSet(ids []uuid.UUID) map[uuid.UUID]bool {
	m := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func quietSlotText(w time.Time) string { return w.UTC().Format("2006-01-02T15:04:05Z") }

// ---------------------------------------------------------------------------------------------

// quietMigrationVersion returns the goose version of the 00598 migration by its file name, so a
// renumber at landing needs no edit here.
func quietMigrationVersion(t *testing.T) int64 {
	t.Helper()
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_slack_quiet_hours.sql") {
			var v int64
			if _, err := fmt.Sscanf(e.Name(), "%d_", &v); err != nil {
				t.Fatalf("parse %s: %v", e.Name(), err)
			}
			return v
		}
	}
	t.Fatal("no migration named *_slack_quiet_hours.sql")
	return 0
}

// quietScratchDB creates an empty database next to the test database and returns its DSN.
func quietScratchDB(t *testing.T, adminDSN string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := store.OpenPool(ctx, adminDSN)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer admin.Close()
	name := "slack_quiet_mig_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		p, err := store.OpenPool(ctx, adminDSN)
		if err != nil {
			t.Errorf("cleanup: open admin pool: %v", err)
			return
		}
		defer p.Close()
		if _, err := p.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("cleanup: drop %s: %v", name, err)
		}
	})
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

func TestSlackQuietMigrationRoundTripLiveDB(t *testing.T) {
	adminDSN := os.Getenv("UZI_TEST_DATABASE_URL")
	if adminDSN == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	version := quietMigrationVersion(t)
	dsn := quietScratchDB(t, adminDSN)
	if err := store.MigrateTo(ctx, dsn, version-1); err != nil {
		t.Fatalf("MigrateTo(%d): %v", version-1, err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()

	// A pre-existing user with a prefs row must survive both directions untouched.
	owner := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, owner, owner.String()+"@e2e")
	mustExec(ctx, t, pool, `INSERT INTO slack_notify_prefs (user_id, progress) VALUES ($1, 'card_only')`, owner)

	columns := []struct{ table, column string }{
		{"users", "slack_tz"}, {"users", "slack_tz_fetched_at"}, {"users", "slack_tz_for_id"},
		{"slack_notify_prefs", "quiet_start"}, {"slack_notify_prefs", "quiet_end"}, {"slack_notify_prefs", "decisions_respect_quiet"},
	}
	tables := []string{"slack_scheduled_sends", "slack_deferred_items"}
	constraints := []string{
		"slack_notify_prefs_quiet_pair_check", "slack_notify_prefs_quiet_distinct_check",
		"slack_notify_prefs_quiet_start_range_check", "slack_notify_prefs_quiet_end_range_check",
		"slack_scheduled_sends_kind_check", "slack_scheduled_sends_state_check", "slack_scheduled_sends_attempts_check",
		"slack_scheduled_sends_overflow_reported_check", "slack_scheduled_sends_slot_key",
		"slack_deferred_items_class_check", "slack_deferred_items_item_key_check", "slack_deferred_items_route_check",
		"slack_deferred_items_folded_check", "slack_deferred_items_decision_state_check",
		"slack_deferred_items_attempts_check", "slack_deferred_items_decision_state_class_check",
		"slack_deferred_items_owned_class_check", "slack_deferred_items_overflow_key_check",
	}
	indexes := []string{
		"slack_scheduled_sends_inflight_idx", "slack_deferred_items_live_key_idx", "slack_deferred_items_user_route_idx",
		"slack_deferred_items_pending_decision_idx", "slack_deferred_items_unsummarized_decision_idx",
		"slack_deferred_items_summary_claim_idx", "slack_deferred_items_run_idx", "slack_deferred_items_consumed_idx",
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	present := func(want bool, when string) {
		t.Helper()
		w := 0
		if want {
			w = 1
		}
		for _, c := range columns {
			if n := count(`SELECT count(*) FROM information_schema.columns WHERE table_name = $1 AND column_name = $2`, c.table, c.column); n != w {
				t.Errorf("%s: column %s.%s present=%d, want %d", when, c.table, c.column, n, w)
			}
		}
		for _, tb := range tables {
			if n := count(`SELECT count(*) FROM pg_class WHERE relname = $1 AND relkind = 'r'`, tb); n != w {
				t.Errorf("%s: table %s present=%d, want %d", when, tb, n, w)
			}
		}
		for _, c := range constraints {
			if n := count(`SELECT count(*) FROM pg_constraint WHERE conname = $1`, c); n != w {
				t.Errorf("%s: constraint %s present=%d, want %d", when, c, n, w)
			}
		}
		for _, ix := range indexes {
			if n := count(`SELECT count(*) FROM pg_indexes WHERE indexname = $1`, ix); n != w {
				t.Errorf("%s: index %s present=%d, want %d", when, ix, n, w)
			}
		}
	}
	present(false, "before Up")

	if err := store.MigrateTo(ctx, dsn, version); err != nil {
		t.Fatalf("Up: %v", err)
	}
	present(true, "after Up")

	// The existing row keeps its values and gets the new defaults.
	var progress string
	var decisions bool
	var quietStart, quietEnd pgtype.Time
	if err := pool.QueryRow(ctx, `SELECT progress, decisions_respect_quiet, quiet_start, quiet_end FROM slack_notify_prefs WHERE user_id = $1`, owner).
		Scan(&progress, &decisions, &quietStart, &quietEnd); err != nil {
		t.Fatalf("read prefs after Up: %v", err)
	}
	if progress != "card_only" || decisions || quietStart.Valid || quietEnd.Valid {
		t.Fatalf("prefs after Up = %s/%v/%v/%v, want card_only/false/NULL/NULL", progress, decisions, quietStart, quietEnd)
	}

	// Structure that matters to the statements: the unique live-key index, the partial expression
	// index recovery uses, and the delete rule of every foreign key.
	var def string
	if err := pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'slack_deferred_items_live_key_idx'`).Scan(&def); err != nil ||
		!strings.Contains(def, "UNIQUE") || !strings.Contains(def, "(user_id, item_key)") || !strings.Contains(def, "consumed_at IS NULL") {
		t.Fatalf("live key index = %q (%v), want a partial unique (user_id, item_key) index", def, err)
	}
	if err := pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'slack_scheduled_sends_inflight_idx'`).Scan(&def); err != nil ||
		!strings.Contains(def, "COALESCE(send_started_at, claimed_at)") || !strings.Contains(def, "claimed") || !strings.Contains(def, "sending") {
		t.Fatalf("inflight index = %q (%v), want a partial index on COALESCE(send_started_at, claimed_at)", def, err)
	}
	rows, err := pool.Query(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE contype = 'f' AND conrelid IN ('slack_deferred_items'::regclass, 'slack_scheduled_sends'::regclass)`)
	if err != nil {
		t.Fatalf("foreign keys: %v", err)
	}
	fks := map[string]string{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		fks[d] = d
	}
	rows.Close()
	wantFK := map[string]string{
		"FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE":                           "user cascade",
		"FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE SET NULL":                            "run set null",
		"FOREIGN KEY (summary_claim_id) REFERENCES slack_scheduled_sends(id) ON DELETE SET NULL": "claim set null",
	}
	for def, what := range wantFK {
		if _, ok := fks[def]; !ok {
			t.Errorf("missing foreign key (%s): %s; have %v", what, def, fks)
		}
	}

	// Down removes everything and keeps the existing row; Up again is clean.
	if err := store.MigrateDownTo(ctx, dsn, version-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	present(false, "after Down")
	if err := pool.QueryRow(ctx, `SELECT progress FROM slack_notify_prefs WHERE user_id = $1`, owner).Scan(&progress); err != nil || progress != "card_only" {
		t.Fatalf("prefs after Down = %q (%v), want the row kept", progress, err)
	}
	if err := store.MigrateTo(ctx, dsn, version); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	present(true, "after Up again")
}

func TestSlackQuietChecksLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u := fx.user(t)

	// slack_notify_prefs: pair, distinct, 24:00 and whole-minute CHECKs, on the raw table and through the upsert.
	insertPrefs := func(owner uuid.UUID, start, end any) error {
		_, err := fx.pool.Exec(fx.ctx, `INSERT INTO slack_notify_prefs (user_id, quiet_start, quiet_end) VALUES ($1, $2::time, $3::time)`, owner, start, end)
		return err
	}
	for _, c := range []struct {
		name       string
		start, end any
		constraint string
	}{
		{"start without end", "22:00", nil, "slack_notify_prefs_quiet_pair_check"},
		{"end without start", nil, "08:00", "slack_notify_prefs_quiet_pair_check"},
		{"equal times", "22:00", "22:00", "slack_notify_prefs_quiet_distinct_check"},
		{"start 24:00", "24:00", "08:00", "slack_notify_prefs_quiet_start_range_check"},
		{"end 24:00", "22:00", "24:00", "slack_notify_prefs_quiet_end_range_check"},
		{"start with seconds", "22:00:30", "08:00", "slack_notify_prefs_quiet_start_range_check"},
		{"end with a fraction", "22:00", "08:00:00.5", "slack_notify_prefs_quiet_end_range_check"},
	} {
		quietSQLState(t, c.name, insertPrefs(fx.user(t), c.start, c.end), "23514", c.constraint)
	}
	for _, c := range []struct {
		name       string
		start, end any
	}{
		{"overnight", "22:00", "08:00"}, {"same day", "09:00", "17:30"}, {"midnight end", "23:59", "00:00"}, {"off", nil, nil},
	} {
		if err := insertPrefs(fx.user(t), c.start, c.end); err != nil {
			t.Errorf("%s must be accepted: %v", c.name, err)
		}
	}
	// The same rules through the upsert, which merges against the stored row.
	_, err := fx.q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: quietTime(24, 0), QuietEnd: quietTime(8, 0)})
	quietSQLState(t, "upsert start 24:00", err, "23514", "slack_notify_prefs_quiet_start_range_check")
	_, err = fx.q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: quietTime(22, 0)})
	quietSQLState(t, "upsert start only", err, "23514", "slack_notify_prefs_quiet_pair_check")
	_, err = fx.q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: quietTime(9, 0), QuietEnd: quietTime(9, 0)})
	quietSQLState(t, "upsert equal", err, "23514", "slack_notify_prefs_quiet_distinct_check")
	secs := pgtype.Time{Microseconds: (22*3600 + 30) * 1_000_000, Valid: true}
	_, err = fx.q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: secs, QuietEnd: quietTime(8, 0)})
	quietSQLState(t, "upsert seconds", err, "23514", "slack_notify_prefs_quiet_start_range_check")
	// A refused upsert leaves no row behind.
	if _, err := fx.q.GetSlackNotifyPrefs(fx.ctx, u); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a refused upsert created a row: %v", err)
	}

	// slack_scheduled_sends.
	insertSend := func(kind, slot, state string, attempts int, owner uuid.UUID) error {
		_, err := fx.pool.Exec(fx.ctx, `INSERT INTO slack_scheduled_sends (user_id, kind, slot, state, attempts, owner_instance) VALUES ($1, $2, $3, $4, $5, $6)`,
			owner, kind, slot, state, attempts, uuid.New())
		return err
	}
	if err := insertSend("quiet_flush", "s1", "claimed", 3, u); err != nil {
		t.Fatalf("attempts 3 must be accepted: %v", err)
	}
	quietSQLState(t, "duplicate slot", insertSend("quiet_flush", "s1", "claimed", 1, u), "23505", "slack_scheduled_sends_slot_key")
	if err := insertSend("digest", "s1", "claimed", 0, u); err != nil {
		t.Fatalf("another kind with the same slot and attempts 0 must be accepted: %v", err)
	}
	quietSQLState(t, "attempts 4", insertSend("quiet_flush", "s2", "claimed", 4, u), "23514", "slack_scheduled_sends_attempts_check")
	quietSQLState(t, "attempts -1", insertSend("quiet_flush", "s3", "claimed", -1, u), "23514", "slack_scheduled_sends_attempts_check")
	quietSQLState(t, "unknown state", insertSend("quiet_flush", "s4", "bogus", 1, u), "23514", "slack_scheduled_sends_state_check")
	quietSQLState(t, "unknown kind", insertSend("weekly", "s5", "claimed", 1, u), "23514", "slack_scheduled_sends_kind_check")
	_, err = fx.pool.Exec(fx.ctx, `INSERT INTO slack_scheduled_sends (user_id, kind, slot, state, attempts) VALUES ($1, 'digest', 's6', 'claimed', 1)`, u)
	quietSQLState(t, "no owner instance", err, "23502", "")

	// slack_deferred_items.
	insertItem := func(class, key, route string, decisionState, claim any) error {
		_, err := fx.pool.Exec(fx.ctx, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, decision_state, summary_claim_id)
			VALUES ($1, $2, $3, $4, $5, $6)`, u, class, key, route, decisionState, claim)
		return err
	}
	sendID := quietScalar[uuid.UUID](t, fx, `SELECT id FROM slack_scheduled_sends WHERE user_id = $1 AND kind = 'digest' AND slot = 's1'`, u)
	quietSQLState(t, "unknown class", insertItem("bogus", "k1", "quiet", nil, nil), "23514", "slack_deferred_items_class_check")
	quietSQLState(t, "unknown route", insertItem("progress", "k2", "weekly", nil, nil), "23514", "slack_deferred_items_route_check")
	quietSQLState(t, "empty key", insertItem("progress", "", "quiet", nil, nil), "23514", "slack_deferred_items_item_key_check")
	quietSQLState(t, "unknown decision state", insertItem("decision", "k3", "quiet", "bogus", nil), "23514", "slack_deferred_items_decision_state_check")
	quietSQLState(t, "decision without a state", insertItem("decision", "k4", "quiet", nil, nil), "23514", "slack_deferred_items_decision_state_class_check")
	quietSQLState(t, "state on a non-decision", insertItem("progress", "k5", "quiet", "pending", nil), "23514", "slack_deferred_items_decision_state_class_check")
	quietSQLState(t, "owned decision", insertItem("decision", "k6", "quiet", "pending", sendID), "23514", "slack_deferred_items_owned_class_check")
	quietSQLState(t, "owned overflow", insertItem("overflow", "overflow:quiet", "quiet", nil, sendID), "23514", "slack_deferred_items_owned_class_check")
	// The overflow key is reserved for the overflow row of its own route, both ways.
	quietSQLState(t, "overflow class under a plain key", insertItem("overflow", "k9", "quiet", nil, nil), "23514", "slack_deferred_items_overflow_key_check")
	quietSQLState(t, "overflow class under another route's key", insertItem("overflow", "overflow:digest", "quiet", nil, nil), "23514", "slack_deferred_items_overflow_key_check")
	quietSQLState(t, "overflow key on another class", insertItem("progress", "overflow:quiet", "quiet", nil, nil), "23514", "slack_deferred_items_overflow_key_check")
	quietSQLState(t, "overflow key on a decision", insertItem("decision", "overflow:quiet", "quiet", "pending", nil), "23514", "slack_deferred_items_overflow_key_check")
	quietSQLState(t, "another route's overflow key on another class", insertItem("progress", "overflow:digest", "quiet", nil, nil), "23514", "slack_deferred_items_overflow_key_check")
	quietSQLState(t, "any overflow: prefix on another class", insertItem("health", "overflow:other", "quiet", nil, nil), "23514", "slack_deferred_items_overflow_key_check")
	if err := insertItem("overflow", "overflow:digest", "digest", nil, nil); err != nil {
		t.Fatalf("the digest overflow row must be accepted: %v", err)
	}
	if err := insertItem("progress", "k7", "quiet", nil, sendID); err != nil {
		t.Fatalf("an owned progress row must be accepted: %v", err)
	}
	if err := insertItem("decision", "k8", "quiet", "pending", nil); err != nil {
		t.Fatalf("a pending decision must be accepted: %v", err)
	}
	// The live-key index: a second UNCONSUMED row of a key is refused, a consumed one is not.
	quietSQLState(t, "duplicate live key", insertItem("progress", "k7", "digest", nil, nil), "23505", "slack_deferred_items_live_key_idx")
	fx.exec(t, `UPDATE slack_deferred_items SET consumed_at = now() WHERE user_id = $1 AND item_key = 'k7'`, u)
	if err := insertItem("progress", "k7", "quiet", nil, nil); err != nil {
		t.Fatalf("a key whose earlier row is consumed must be accepted: %v", err)
	}

	// Foreign keys: a deleted run keeps its deferred row (run_id NULL); a deleted user takes its rows and sends.
	runID := fx.run(t, u, "running", 0, "")
	row := fx.deferItem(t, u, quietUUID(runID), "progress", "progress:"+runID.String(), time.Now())
	fx.exec(t, `DELETE FROM runs WHERE id = $1`, runID)
	if runValid := quietScalar[bool](t, fx, `SELECT run_id IS NOT NULL FROM slack_deferred_items WHERE id = $1`, row.ID); runValid {
		t.Fatal("deleting the run left a dangling run_id")
	}
	victim := fx.user(t)
	fx.deferItem(t, victim, pgtype.UUID{}, "progress", "k", time.Now())
	fx.exec(t, `INSERT INTO slack_scheduled_sends (user_id, kind, slot, state, owner_instance) VALUES ($1, 'digest', 's', 'claimed', $2)`, victim, uuid.New())
	fx.exec(t, `DELETE FROM users WHERE id = $1`, victim)
	if n := quietScalar[int](t, fx, `SELECT (SELECT count(*) FROM slack_deferred_items WHERE user_id = $1) + (SELECT count(*) FROM slack_scheduled_sends WHERE user_id = $1)`, victim); n != 0 {
		t.Fatalf("%d rows survived the user's deletion", n)
	}
}

func TestSlackQuietPrefsUpsertLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)

	// Set quiet hours on a new row: the classes take their defaults.
	row, err := q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: quietTime(22, 0), QuietEnd: quietTime(8, 0)})
	if err != nil {
		t.Fatalf("set quiet: %v", err)
	}
	if row.QuietStart != quietTime(22, 0) || row.QuietEnd != quietTime(8, 0) || row.DecisionsRespectQuiet || row.Outcome != "ping" || row.Automation != "ping" {
		t.Fatalf("after set quiet: %+v", row)
	}

	// A write that names only a class keeps the quiet pair and the opt-in.
	row, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Progress: quietTxt("card_only"), DecisionsRespectQuiet: pgtype.Bool{Bool: true, Valid: true}})
	if err != nil {
		t.Fatalf("class + opt-in: %v", err)
	}
	if row.QuietStart != quietTime(22, 0) || row.QuietEnd != quietTime(8, 0) || !row.DecisionsRespectQuiet || row.Progress != "card_only" {
		t.Fatalf("after class + opt-in: %+v", row)
	}
	row, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, Health: quietTxt("card_only")})
	if err != nil {
		t.Fatalf("omitting quiet and the opt-in: %v", err)
	}
	if row.QuietStart != quietTime(22, 0) || row.QuietEnd != quietTime(8, 0) || !row.DecisionsRespectQuiet || row.Progress != "card_only" || row.Health != "card_only" {
		t.Fatalf("omitted fields moved: %+v", row)
	}

	// Change the window, then clear it with set_quiet and no times; the opt-in and the classes stay.
	row, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: quietTime(23, 30), QuietEnd: quietTime(6, 15)})
	if err != nil || row.QuietStart != quietTime(23, 30) || row.QuietEnd != quietTime(6, 15) {
		t.Fatalf("change window: %+v %v", row, err)
	}
	row, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true})
	if err != nil {
		t.Fatalf("clear quiet: %v", err)
	}
	if row.QuietStart.Valid || row.QuietEnd.Valid || !row.DecisionsRespectQuiet || row.Progress != "card_only" {
		t.Fatalf("after clear: %+v", row)
	}
	row, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, DecisionsRespectQuiet: pgtype.Bool{Bool: false, Valid: true}})
	if err != nil || row.DecisionsRespectQuiet {
		t.Fatalf("opt-in off: %+v %v", row, err)
	}

	// Clearing on a user with no row creates the default row; a refused write on a stored row changes nothing.
	fresh := fx.user(t)
	row, err = q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: fresh, SetQuiet: true})
	if err != nil || row.QuietStart.Valid || row.Outcome != "ping" {
		t.Fatalf("clear on a new user: %+v %v", row, err)
	}
	if _, err := q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: quietTime(22, 0)}); err == nil {
		t.Fatal("a start without an end must be refused")
	}
	got, err := q.GetSlackNotifyPrefs(fx.ctx, u)
	if err != nil || got.QuietStart.Valid || got.Progress != "card_only" {
		t.Fatalf("a refused write changed the row: %+v %v", got, err)
	}

	// The conflict arm merges against the LOCKED row, not the statement's snapshot: a concurrent
	// writer's committed change to a field this upsert does not name is kept.
	racer := fx.user(t)
	if _, err := q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: racer}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	// Registered after the fixture's, so it runs first: a failed setup below must hand the pooled
	// connection back before pool.Close waits for it. A rollback after commit is a no-op.
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(fx.ctx, `UPDATE slack_notify_prefs SET progress = 'card_only', quiet_start = '22:00', quiet_end = '08:00' WHERE user_id = $1`, racer); err != nil {
		t.Fatalf("hold the row: %v", err)
	}
	type result struct {
		row store.SlackNotifyPref
		err error
	}
	var holderPID int32
	if err := tx.QueryRow(fx.ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		_ = tx.Rollback(fx.ctx)
		t.Fatalf("holder pid: %v", err)
	}
	done := make(chan result, 1)
	go func() {
		r, err := q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: racer, Health: quietTxt("card_only")})
		done <- result{r, err}
	}()
	// Wait until another session is blocked on the holder's row lock (bounded), instead of a fixed sleep.
	blockedBy := time.Now().Add(15 * time.Second)
	for {
		select {
		case r := <-done:
			_ = tx.Rollback(fx.ctx)
			t.Fatalf("the upsert did not wait for the row lock: %+v", r)
		default:
		}
		var blocked int
		if err := fx.pool.QueryRow(fx.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND $1::int = ANY (pg_blocking_pids(pid))`, holderPID).Scan(&blocked); err != nil {
			_ = tx.Rollback(fx.ctx)
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if blocked > 0 {
			break
		}
		if time.Now().After(blockedBy) {
			_ = tx.Rollback(fx.ctx)
			t.Fatal("no session showed wait_event_type = 'Lock' behind the held row within 15s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(fx.ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("raced upsert: %v", r.err)
	}
	if r.row.Progress != "card_only" || r.row.QuietStart != quietTime(22, 0) || r.row.QuietEnd != quietTime(8, 0) || r.row.Health != "card_only" {
		t.Fatalf("the raced upsert lost the concurrent change: %+v", r.row)
	}
}

func TestSlackQuietTZLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	link := func() (resolved string, confirmed pgtype.Timestamptz) {
		var id string
		if err := fx.pool.QueryRow(fx.ctx, `SELECT slack_resolved_id, slack_link_confirmed_at FROM users WHERE id = $1`, u).Scan(&id, &confirmed); err != nil {
			t.Fatalf("read link: %v", err)
		}
		return id, confirmed
	}
	resolved, confirmed := link()

	// No prefs row: the defaults; no zone yet.
	c, err := q.GetSlackNotifyContext(fx.ctx, u)
	if err != nil {
		t.Fatalf("context: %v", err)
	}
	if c.Outcome != "ping" || c.Progress != "ping" || c.Health != "ping" || c.Automation != "ping" || c.QuietStart.Valid || c.QuietEnd.Valid ||
		c.DecisionsRespectQuiet || c.FencedTz != "" || c.SlackTzFetchedAt.Valid || c.SlackTzForID.Valid || c.SlackResolvedID.String != resolved || !c.SlackLinkConfirmedAt.Valid {
		t.Fatalf("default context = %+v", c)
	}
	if _, err := q.GetSlackNotifyContext(fx.ctx, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("unknown user: want pgx.ErrNoRows, got %v", err)
	}
	if _, err := q.UpsertSlackNotifyPrefs(fx.ctx, store.UpsertSlackNotifyPrefsParams{UserID: u, SetQuiet: true, QuietStart: quietTime(22, 0), QuietEnd: quietTime(8, 0), Automation: quietTxt("off"),
		DecisionsRespectQuiet: pgtype.Bool{Bool: true, Valid: true}}); err != nil {
		t.Fatalf("prefs: %v", err)
	}

	set := func(tz, forID string, at pgtype.Timestamptz) int64 {
		t.Helper()
		n, err := q.SetUserSlackTZ(fx.ctx, store.SetUserSlackTZParams{SlackTz: quietTxt(tz), ForID: forID, ID: u, ConfirmedAt: at})
		if err != nil {
			t.Fatalf("SetUserSlackTZ: %v", err)
		}
		return n
	}
	// A different confirmation generation, or another id, writes nothing.
	other := pgtype.Timestamptz{Time: confirmed.Time.Add(time.Second), Valid: true}
	if n := set("Europe/Bucharest", resolved, other); n != 0 {
		t.Fatalf("a different confirmed_at wrote %d rows", n)
	}
	if n := set("Europe/Bucharest", "UOTHER", confirmed); n != 0 {
		t.Fatalf("a different id wrote %d rows", n)
	}
	if got := quietScalar[bool](t, fx, `SELECT slack_tz IS NULL AND slack_tz_fetched_at IS NULL AND slack_tz_for_id IS NULL FROM users WHERE id = $1`, u); !got {
		t.Fatal("a fenced-out write changed the user")
	}
	if n := set("Europe/Bucharest", resolved, confirmed); n != 1 {
		t.Fatalf("the matching write wrote %d rows", n)
	}
	c, err = q.GetSlackNotifyContext(fx.ctx, u)
	if err != nil || c.FencedTz != "Europe/Bucharest" || !c.SlackTzFetchedAt.Valid || c.SlackTzForID.String != resolved ||
		c.QuietStart != quietTime(22, 0) || c.QuietEnd != quietTime(8, 0) || !c.DecisionsRespectQuiet || c.Automation != "off" {
		t.Fatalf("context after the write = %+v (%v)", c, err)
	}

	// An empty answer is stored as asked (the reader falls back to UTC); a failed attempt keeps the zone and moves the stamp.
	if n := set("", resolved, confirmed); n != 1 {
		t.Fatalf("empty answer wrote %d rows", n)
	}
	if c, _ = q.GetSlackNotifyContext(fx.ctx, u); c.FencedTz != "" || !c.SlackTzFetchedAt.Valid {
		t.Fatalf("empty answer context = %+v", c)
	}
	set("America/New_York", resolved, confirmed)
	fx.exec(t, `UPDATE users SET slack_tz_fetched_at = now() - interval '2 days' WHERE id = $1`, u)
	if ts, err := q.RecordSlackTZAttempt(fx.ctx, store.RecordSlackTZAttemptParams{ID: u, ForID: resolved, ConfirmedAt: other}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("RecordSlackTZAttempt with another generation: ts=%+v err=%v, want no row", ts, err)
	}
	if ts, err := q.RecordSlackTZAttempt(fx.ctx, store.RecordSlackTZAttemptParams{ID: u, ForID: resolved, ConfirmedAt: confirmed}); err != nil || !ts.Valid {
		t.Fatalf("RecordSlackTZAttempt: ts=%+v err=%v", ts, err)
	}
	c, _ = q.GetSlackNotifyContext(fx.ctx, u)
	if c.FencedTz != "America/New_York" || time.Since(c.SlackTzFetchedAt.Time) > time.Minute {
		t.Fatalf("a failed attempt must keep the zone and stamp the attempt: %+v", c)
	}
	// A zone stored for another id is dropped by a failed attempt for this one.
	fx.exec(t, `UPDATE users SET slack_tz_for_id = 'UOLD' WHERE id = $1`, u)
	if c, _ = q.GetSlackNotifyContext(fx.ctx, u); c.FencedTz != "" {
		t.Fatalf("a zone fetched for another id must not be trusted: %+v", c)
	}
	if ts, err := q.RecordSlackTZAttempt(fx.ctx, store.RecordSlackTZAttemptParams{ID: u, ForID: resolved, ConfirmedAt: confirmed}); err != nil || !ts.Valid {
		t.Fatalf("RecordSlackTZAttempt after for-id drift: ts=%+v err=%v", ts, err)
	}
	if got := quietScalar[bool](t, fx, `SELECT slack_tz IS NULL AND slack_tz_for_id = slack_resolved_id FROM users WHERE id = $1`, u); !got {
		t.Fatal("a failed attempt kept a zone fetched for another id")
	}

	// An unconfirmed link is not trusted either.
	set("Asia/Tokyo", resolved, confirmed)
	fx.exec(t, `UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`, u)
	if c, _ = q.GetSlackNotifyContext(fx.ctx, u); c.FencedTz != "" || c.SlackLinkConfirmedAt.Valid {
		t.Fatalf("an unconfirmed link must not expose the zone: %+v", c)
	}
	// An unlink and re-confirm of the same id during a fetch: the old generation writes nothing.
	if n, err := q.ConfirmUserSlackLink(fx.ctx, quietTxt(resolved)); err != nil || n != 1 {
		t.Fatalf("re-confirm: n=%d err=%v", n, err)
	}
	if n := set("Europe/Paris", resolved, confirmed); n != 0 {
		t.Fatalf("the old confirmation generation wrote %d rows after a re-confirm", n)
	}
}

func TestSlackQuietLinkWritersClearTZLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	seed := func(t *testing.T) (uuid.UUID, string) {
		t.Helper()
		u := fx.user(t)
		id := quietScalar[string](t, fx, `SELECT slack_resolved_id FROM users WHERE id = $1`, u)
		fx.exec(t, `UPDATE users SET slack_tz = 'Europe/Bucharest', slack_tz_fetched_at = now(), slack_tz_for_id = slack_resolved_id WHERE id = $1`, u)
		return u, id
	}
	cleared := func(t *testing.T, u uuid.UUID, what string) {
		t.Helper()
		if !quietScalar[bool](t, fx, `SELECT slack_tz IS NULL AND slack_tz_fetched_at IS NULL AND slack_tz_for_id IS NULL FROM users WHERE id = $1`, u) {
			t.Fatalf("%s left the cached zone behind", what)
		}
	}
	t.Run("SetUserSlackOverride", func(t *testing.T) {
		u, _ := seed(t)
		newID := "UNEW" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:12]
		row, err := q.SetUserSlackOverride(fx.ctx, store.SetUserSlackOverrideParams{ID: u, SlackMemberID: quietTxt(newID), SlackResolvedID: quietTxt(newID)})
		if err != nil || row.SlackResolvedID.String != newID || row.SlackLinkConfirmedAt.Valid {
			t.Fatalf("override: %+v %v", row, err)
		}
		cleared(t, u, "SetUserSlackOverride")
	})
	t.Run("SetUserSlackResolvedID", func(t *testing.T) {
		u, _ := seed(t)
		newID := "UNEW" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:12]
		row, err := q.SetUserSlackResolvedID(fx.ctx, store.SetUserSlackResolvedIDParams{ID: u, SlackResolvedID: quietTxt(newID)})
		if err != nil || row.SlackResolvedID.String != newID {
			t.Fatalf("resolved id: %+v %v", row, err)
		}
		cleared(t, u, "SetUserSlackResolvedID")
	})
	t.Run("ClearUserSlackLink", func(t *testing.T) {
		u, id := seed(t)
		if n, err := q.ClearUserSlackLink(fx.ctx, quietTxt(id)); err != nil || n != 1 {
			t.Fatalf("clear: n=%d err=%v", n, err)
		}
		cleared(t, u, "ClearUserSlackLink")
		if c, err := q.GetSlackNotifyContext(fx.ctx, u); err != nil || c.FencedTz != "" || c.SlackResolvedID.Valid {
			t.Fatalf("context after unlink = %+v (%v)", c, err)
		}
	})
	t.Run("a confirmation alone keeps the zone", func(t *testing.T) {
		u, id := seed(t)
		fx.exec(t, `UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`, u)
		if n, err := q.ConfirmUserSlackLink(fx.ctx, quietTxt(id)); err != nil || n != 1 {
			t.Fatalf("confirm: n=%d err=%v", n, err)
		}
		if quietScalar[bool](t, fx, `SELECT slack_tz IS NULL FROM users WHERE id = $1`, u) {
			t.Fatal("ConfirmUserSlackLink cleared a zone that is still for the same id")
		}
	})
}

func TestSlackQuietDeferLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	w1 := time.Now().Add(-3 * time.Hour).Truncate(time.Minute)
	w2 := w1.Add(24 * time.Hour)

	t.Run("insert, then latest wins", func(t *testing.T) {
		first := fx.deferItem(t, u, pgtype.UUID{}, "progress", "progress:r1", w1)
		if !first.Inserted {
			t.Fatal("the first deferral must report an insert")
		}
		item, err := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: "progress:r1"})
		if err != nil || item.ID != first.ID || item.Class != "progress" || item.Route != "quiet" || item.Kind != "k" || item.DecisionState.Valid ||
			item.ConsumedAt.Valid || item.SummaryClaimID.Valid || !item.WindowEnd.Time.Equal(w1) {
			t.Fatalf("stored row = %+v (%v)", item, err)
		}
		fx.backdate(t, first.ID, "created_at", time.Hour)
		before := quietScalar[time.Time](t, fx, `SELECT created_at FROM slack_deferred_items WHERE id = $1`, first.ID)
		again := fx.deferItem(t, u, pgtype.UUID{}, "progress", "progress:r1", w2)
		if again.Inserted || again.ID != first.ID {
			t.Fatalf("a repeated key must update the same row: %+v vs %+v", again, first)
		}
		item, _ = q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: "progress:r1"})
		if !item.CreatedAt.Time.After(before) || !item.WindowEnd.Time.Equal(w2) {
			t.Fatalf("latest-wins did not bump created_at/window_end: %+v", item)
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = 'progress:r1'`, u); n != 1 {
			t.Fatalf("%d rows for one key", n)
		}
	})

	// The kind is what the summary renders the row by, so the latest deferral's kind must be the one
	// that is kept (a milestone line and then a park line under progress:<run> read as the park).
	t.Run("a repeated key takes the latest kind", func(t *testing.T) {
		o := fx.user(t)
		deferKind := func(kind string, window time.Time) store.DeferSlackItemRow {
			row, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{
				UserID: o, Class: "progress", ItemKey: "progress:kind", Route: "quiet", Kind: kind, WindowEnd: quietTS(window),
			})
			if err != nil {
				t.Fatalf("DeferSlackItem(%s): %v", kind, err)
			}
			return row
		}
		first := deferKind("milestone", w1)
		again := deferKind("limit_wait", w2)
		if !first.Inserted || again.Inserted || again.ID != first.ID {
			t.Fatalf("a repeated key must update the same row: %+v vs %+v", again, first)
		}
		item, err := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: o, ItemKey: "progress:kind"})
		if err != nil || item.Kind != "limit_wait" || !item.WindowEnd.Time.Equal(w2) {
			t.Fatalf("stored row = %+v (%v), want the second deferral's kind and window end", item, err)
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = 'progress:kind'`, o); n != 1 {
			t.Fatalf("%d rows for one key", n)
		}
	})

	t.Run("a repeated decision key returns no row and writes nothing", func(t *testing.T) {
		key := "gate:" + uuid.NewString() + ":2"
		first := fx.deferItem(t, u, pgtype.UUID{}, "decision", key, w1)
		if !first.Inserted || fx.state(t, first.ID) != "pending" {
			t.Fatalf("decision insert: %+v state %q", first, fx.state(t, first.ID))
		}
		xminBefore := quietScalar[string](t, fx, `SELECT xmin::text FROM slack_deferred_items WHERE id = $1`, first.ID)
		_, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "decision", ItemKey: key, Route: "quiet", Kind: "k", WindowEnd: quietTS(w2)})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a repeated decision key: want pgx.ErrNoRows, got %v", err)
		}
		if got := quietScalar[string](t, fx, `SELECT xmin::text FROM slack_deferred_items WHERE id = $1`, first.ID); got != xminBefore {
			t.Fatalf("a repeated decision key wrote a new tuple (xmin %s -> %s)", xminBefore, got)
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = $2`, u, key); n != 1 {
			t.Fatalf("%d rows for the decision key", n)
		}
		item, _ := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: key})
		if !item.WindowEnd.Time.Equal(w1) {
			t.Fatalf("a repeated decision key moved the row: %+v", item)
		}
	})

	t.Run("an upsert on a row owned by a sending claim releases ownership", func(t *testing.T) {
		o := fx.user(t)
		a := fx.deferItem(t, o, pgtype.UUID{}, "outcome", "terminal:a", w1)
		b := fx.deferItem(t, o, pgtype.UUID{}, "outcome", "terminal:b", w1)
		cl := fx.claim(t, o, quietSlotText(w1), w1)
		if got := quietIDSet(cl.OwnedIds); len(got) != 2 || !got[a.ID] || !got[b.ID] {
			t.Fatalf("owned = %v", cl.OwnedIds)
		}
		fx.start(t, cl.ClaimID, nil, 0)
		again := fx.deferItem(t, o, pgtype.UUID{}, "outcome", "terminal:a", w2)
		if again.Inserted || again.ID != a.ID || fx.owner(t, a.ID).Valid {
			t.Fatalf("the upsert did not release the sending claim's row: %+v owner=%v", again, fx.owner(t, a.ID))
		}
		res, err := q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: cl.ClaimID, Boot: fx.boot})
		if err != nil || res.Fenced != 1 || res.Consumed != 1 {
			t.Fatalf("finish: %+v %v (only the still-owned row is consumed)", res, err)
		}
		if fx.consumed(t, a.ID) || !fx.consumed(t, b.ID) {
			t.Fatalf("a consumed=%v b consumed=%v: the re-deferred row must stay for the next slot", fx.consumed(t, a.ID), fx.consumed(t, b.ID))
		}
	})

	t.Run("a consumed key can be deferred again", func(t *testing.T) {
		o := fx.user(t)
		a := fx.deferItem(t, o, pgtype.UUID{}, "outcome", "terminal:x", w1)
		fx.exec(t, `UPDATE slack_deferred_items SET consumed_at = now() WHERE id = $1`, a.ID)
		b := fx.deferItem(t, o, pgtype.UUID{}, "outcome", "terminal:x", w1)
		if !b.Inserted || b.ID == a.ID {
			t.Fatalf("a consumed key must insert a new row: %+v", b)
		}
		item, _ := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: o, ItemKey: "terminal:x"})
		if item.ID != b.ID {
			t.Fatalf("GetSlackDeferredItemByKey must prefer the live row: got %s want %s", item.ID, b.ID)
		}
	})

	t.Run("a deleted run leaves a row without a run link", func(t *testing.T) {
		o := fx.user(t)
		runID := fx.run(t, o, "completed", 0, "")
		r := fx.deferItem(t, o, quietUUID(runID), "outcome", "terminal:"+runID.String(), w1)
		fx.exec(t, `DELETE FROM runs WHERE id = $1`, runID)
		item, err := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: o, ItemKey: "terminal:" + runID.String()})
		if err != nil || item.ID != r.ID || item.RunID.Valid {
			t.Fatalf("after run deletion: %+v (%v)", item, err)
		}
	})
}

func TestSlackQuietBoundLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w := time.Now().Add(-2 * time.Hour).Truncate(time.Minute)

	t.Run("250 progress keys and 30 decisions keep 200 + 30 and count 50 in the overflow row", func(t *testing.T) {
		u := fx.user(t)
		for i := 1; i <= 250; i++ {
			fx.deferItem(t, u, pgtype.UUID{}, "progress", fmt.Sprintf("progress:%03d", i), w)
			if i%8 == 0 && i/8 <= 30 {
				fx.deferItem(t, u, pgtype.UUID{}, "decision", fmt.Sprintf("gate:run%03d:1", i/8), w)
			}
		}
		// Checked from a separate connection, as the notifier's reader would see it.
		other, err := pgx.Connect(fx.ctx, fx.dsn)
		if err != nil {
			t.Fatalf("second connection: %v", err)
		}
		defer func() { _ = other.Close(fx.ctx) }()
		var counted, decisions, overflow int
		var folded int32
		if err := other.QueryRow(fx.ctx, `SELECT
			count(*) FILTER (WHERE class NOT IN ('decision', 'overflow')),
			count(*) FILTER (WHERE class = 'decision'),
			count(*) FILTER (WHERE class = 'overflow'),
			COALESCE(sum(folded) FILTER (WHERE class = 'overflow'), 0)
			FROM slack_deferred_items WHERE user_id = $1 AND consumed_at IS NULL`, u).Scan(&counted, &decisions, &overflow, &folded); err != nil {
			t.Fatalf("count: %v", err)
		}
		if counted != 200 || decisions != 30 || overflow != 1 || folded != 50 {
			t.Fatalf("counted=%d decisions=%d overflow rows=%d folded=%d, want 200/30/1/50", counted, decisions, overflow, folded)
		}
		// The newest 200 survive: 51..250.
		var oldest, newest string
		if err := other.QueryRow(fx.ctx, `SELECT min(item_key), max(item_key) FROM slack_deferred_items WHERE user_id = $1 AND class = 'progress'`, u).Scan(&oldest, &newest); err != nil ||
			oldest != "progress:051" || newest != "progress:250" {
			t.Fatalf("survivors %s..%s (%v), want progress:051..progress:250", oldest, newest, err)
		}
		// The overflow row is never owned: a claim owns the 200 counted rows only.
		cl := fx.claim(t, u, "bound", w)
		if len(cl.OwnedIds) != 200 {
			t.Fatalf("owned %d rows, want 200", len(cl.OwnedIds))
		}
		if fx.folded(t, u, "quiet") != 50 {
			t.Fatalf("overflow count = %d before the finish", fx.folded(t, u, "quiet"))
		}
		// The overflow row is read with the owned rows.
		listed, err := q.ListSlackOwnedItems(fx.ctx, cl.ClaimID)
		if err != nil || len(listed) != 201 || listed[200].Class != "overflow" || listed[200].Folded != 50 {
			t.Fatalf("ListSlackOwnedItems: %d rows (%v), want 200 + the overflow row (50)", len(listed), err)
		}
	})

	t.Run("owned rows are never deleted by a later deferral", func(t *testing.T) {
		u := fx.user(t)
		for i := 1; i <= 200; i++ {
			fx.deferItem(t, u, pgtype.UUID{}, "progress", fmt.Sprintf("p:%03d", i), w)
		}
		cl := fx.claim(t, u, "owned", w)
		if len(cl.OwnedIds) != 200 {
			t.Fatalf("owned %d, want 200", len(cl.OwnedIds))
		}
		fx.start(t, cl.ClaimID, nil, 0)
		for i := 201; i <= 210; i++ {
			fx.deferItem(t, u, pgtype.UUID{}, "progress", fmt.Sprintf("p:%03d", i), w)
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE summary_claim_id = $1 AND consumed_at IS NULL`, cl.ClaimID); n != 200 {
			t.Fatalf("%d owned rows left, want all 200", n)
		}
		// Only the newest unowned row survives beside them; the other nine were folded.
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND summary_claim_id IS NULL AND class = 'progress'`, u); n != 1 {
			t.Fatalf("%d unowned rows, want 1", n)
		}
		if got := fx.folded(t, u, "quiet"); got != 9 {
			t.Fatalf("overflow count = %d, want 9", got)
		}
	})

	t.Run("RepairSlackDeferredBound restores the bound after unfolded inserts", func(t *testing.T) {
		u := fx.user(t)
		for i := 1; i <= 260; i++ {
			fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, window_end, created_at)
				VALUES ($1, 'progress', $2, 'quiet', 'k', $3, now() - make_interval(secs => $4))`, u, fmt.Sprintf("raw:%03d", i), w, float64(300-i))
		}
		// 10 of them belong to an in-flight claim (the oldest-created 10 are NOT eligible to be dropped).
		fx.exec(t, `INSERT INTO slack_scheduled_sends (id, user_id, kind, slot, state, owner_instance) VALUES ($1, $2, 'quiet_flush', 'repair', 'sending', $3)`,
			uuid.New(), u, fx.boot)
		sendID := quietScalar[uuid.UUID](t, fx, `SELECT id FROM slack_scheduled_sends WHERE user_id = $1`, u)
		fx.exec(t, `UPDATE slack_deferred_items SET summary_claim_id = $2 WHERE user_id = $1 AND item_key IN (SELECT item_key FROM slack_deferred_items WHERE user_id = $1 ORDER BY created_at LIMIT 10)`, u, sendID)

		over, err := q.ListSlackUsersOverDeferredBound(fx.ctx, 100)
		if err != nil || !quietIDSet(over)[u] {
			t.Fatalf("over-bound owners = %v (%v), want %s", over, err, u)
		}
		n, err := q.RepairSlackDeferredBound(fx.ctx, u)
		if err != nil || n != 60 {
			t.Fatalf("repair folded %d (%v), want 60", n, err)
		}
		if got := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND class = 'progress' AND consumed_at IS NULL`, u); got != 200 {
			t.Fatalf("%d counted rows after repair, want 200", got)
		}
		if got := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE summary_claim_id = $1`, sendID); got != 10 {
			t.Fatalf("repair deleted owned rows: %d left of 10", got)
		}
		if got := fx.folded(t, u, "quiet"); got != 60 {
			t.Fatalf("overflow count = %d, want 60", got)
		}
		again, err := q.RepairSlackDeferredBound(fx.ctx, u)
		if err != nil {
			t.Fatalf("second repair: %v", err)
		}
		if again != 0 {
			t.Fatalf("a second repair folded %d rows", again)
		}
		over, err = q.ListSlackUsersOverDeferredBound(fx.ctx, 100)
		if err != nil {
			t.Fatalf("list owners over the bound after the repair: %v", err)
		}
		if quietIDSet(over)[u] {
			t.Fatal("the owner is still listed as over the bound after the repair")
		}
	})

	t.Run("the overflow row accumulates per route", func(t *testing.T) {
		u := fx.user(t)
		for i := 1; i <= 205; i++ {
			route := "quiet"
			if i <= 3 {
				route = "digest"
			}
			if _, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "automation", ItemKey: fmt.Sprintf("notif:%03d", i), Route: route, Kind: "k"}); err != nil {
				t.Fatalf("defer %d: %v", i, err)
			}
		}
		// The 5 oldest rows: 3 digest (1..3) and 2 quiet (4, 5).
		if d, qn := fx.folded(t, u, "digest"), fx.folded(t, u, "quiet"); d != 3 || qn != 2 {
			t.Fatalf("overflow per route = digest %d quiet %d, want 3 and 2", d, qn)
		}
	})

	// full is an owner at the bound: 200 counted rows, no overflow row yet.
	counted := func(t *testing.T, u uuid.UUID) int {
		t.Helper()
		return quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND class NOT IN ('decision', 'overflow') AND consumed_at IS NULL`, u)
	}
	full := func(t *testing.T) uuid.UUID {
		t.Helper()
		u := fx.user(t)
		for i := 1; i <= 200; i++ {
			fx.deferItem(t, u, pgtype.UUID{}, "progress", fmt.Sprintf("p:%03d", i), w)
		}
		if got := counted(t, u); got != 200 || fx.folded(t, u, "quiet") != 0 {
			t.Fatalf("setup: %d counted rows, overflow %d, want 200 and 0", got, fx.folded(t, u, "quiet"))
		}
		return u
	}

	t.Run("a new decision key at 200 counted rows folds nothing", func(t *testing.T) {
		u := full(t)
		d := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:"+uuid.NewString()+":1", w)
		if !d.Inserted {
			t.Fatalf("the decision was not inserted: %+v", d)
		}
		if got := counted(t, u); got != 200 {
			t.Fatalf("%d counted rows after a decision, want 200 (a decision is not counted)", got)
		}
		if got := fx.folded(t, u, "quiet"); got != 0 {
			t.Fatalf("overflow count = %d after a decision, want 0", got)
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = 'p:001'`, u); n != 1 {
			t.Fatal("the oldest counted row was evicted for a decision")
		}
	})

	t.Run("a new overflow row at 200 counted rows folds nothing", func(t *testing.T) {
		u := full(t)
		o := fx.deferItem(t, u, pgtype.UUID{}, "overflow", "overflow:quiet", w)
		if !o.Inserted {
			t.Fatalf("the overflow row was not inserted: %+v", o)
		}
		if got := counted(t, u); got != 200 || fx.folded(t, u, "quiet") != 0 {
			t.Fatalf("%d counted rows, overflow count %d after an overflow row, want 200 and 0", got, fx.folded(t, u, "quiet"))
		}
	})

	t.Run("a repeated counted key at 200 counted rows folds nothing", func(t *testing.T) {
		u := full(t)
		// Refresh a row that is NOT the oldest: p:001 is the row an ungated bound would evict (refreshing
		// the victim itself would hide that, the update and the delete hitting one row).
		again := fx.deferItem(t, u, pgtype.UUID{}, "progress", "p:100", w.Add(time.Hour))
		if again.Inserted {
			t.Fatalf("a repeated key reported an insert: %+v", again)
		}
		if got := counted(t, u); got != 200 {
			t.Fatalf("%d counted rows after a refresh, want 200", got)
		}
		if got := fx.folded(t, u, "quiet"); got != 0 {
			t.Fatalf("overflow count = %d after a refresh, want 0", got)
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = 'p:001'`, u); n != 1 {
			t.Fatal("a refresh evicted the oldest counted row")
		}
		// The next NEW key does fold exactly one row (the oldest).
		fx.deferItem(t, u, pgtype.UUID{}, "progress", "p:201", w)
		if got, folded := counted(t, u), fx.folded(t, u, "quiet"); got != 200 || folded != 1 {
			t.Fatalf("after a new key: %d counted rows, overflow %d, want 200 and 1", got, folded)
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = 'p:001'`, u); n != 0 {
			t.Fatal("the new key did not evict the oldest counted row")
		}
	})

	t.Run("the durable path folds nothing for an overflow row at 200 counted rows", func(t *testing.T) {
		u := full(t)
		n := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, n, u)
		rows, err := q.DeferSlackNotificationDurable(fx.ctx, store.DeferSlackNotificationDurableParams{
			Reason: "preference_quiet", NotificationID: n, UserID: u, Class: "overflow", ItemKey: "overflow:quiet", Route: "quiet", Kind: "k", WindowEnd: quietTS(w),
		})
		if err != nil || len(rows) != 1 || !rows[0].Inserted {
			t.Fatalf("durable overflow row: %+v (%v)", rows, err)
		}
		if got := counted(t, u); got != 200 || fx.folded(t, u, "quiet") != 0 {
			t.Fatalf("%d counted rows, overflow count %d after a durable overflow row, want 200 and 0", got, fx.folded(t, u, "quiet"))
		}
	})

	t.Run("a reserved overflow key collision is refused by the CHECK, not by a statement error", func(t *testing.T) {
		u := full(t)
		_, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "progress", ItemKey: "overflow:quiet", Route: "quiet", Kind: "k", WindowEnd: quietTS(w)})
		quietSQLState(t, "a counted class on the overflow key", err, "23514", "slack_deferred_items_overflow_key_check")
		_, err = q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "overflow", ItemKey: "plain", Route: "quiet", Kind: "k", WindowEnd: quietTS(w)})
		quietSQLState(t, "the overflow class on a plain key", err, "23514", "slack_deferred_items_overflow_key_check")
		n := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, n, u)
		_, err = q.DeferSlackNotificationDurable(fx.ctx, store.DeferSlackNotificationDurableParams{
			Reason: "preference_quiet", NotificationID: n, UserID: u, Class: "progress", ItemKey: "overflow:quiet", Route: "quiet", Kind: "k", WindowEnd: quietTS(w),
		})
		quietSQLState(t, "a durable counted class on the overflow key", err, "23514", "slack_deferred_items_overflow_key_check")
		if got := counted(t, u); got != 200 || fx.folded(t, u, "quiet") != 0 {
			t.Fatalf("%d counted rows, overflow count %d after refused deferrals, want 200 and 0", got, fx.folded(t, u, "quiet"))
		}
	})
}

func TestSlackQuietDurableNotificationLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	w := time.Now().Add(-time.Hour).Truncate(time.Minute)
	notification := func(owner uuid.UUID, reason string) uuid.UUID {
		id := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, id, owner)
		if reason != "" {
			fx.exec(t, `UPDATE notifications SET slack_delivered_at = now(), slack_suppressed_reason = $2 WHERE id = $1`, id, reason)
		}
		return id
	}
	runID := fx.run(t, u, "completed", 0, "")
	params := func(n uuid.UUID, owner uuid.UUID) store.DeferSlackNotificationDurableParams {
		return store.DeferSlackNotificationDurableParams{
			Reason: "preference_quiet", NotificationID: n, UserID: owner, RunID: quietUUID(runID), Class: "automation",
			ItemKey: "notif:" + n.String(), Route: "quiet", Kind: "schedule_fired", WindowEnd: quietTS(w),
		}
	}

	n1 := notification(u, "")
	rows, err := q.DeferSlackNotificationDurable(fx.ctx, params(n1, u))
	if err != nil || len(rows) != 1 || !rows[0].Inserted {
		t.Fatalf("settle + defer: %+v (%v)", rows, err)
	}
	var reason string
	if err := fx.pool.QueryRow(fx.ctx, `SELECT slack_suppressed_reason FROM notifications WHERE id = $1 AND slack_delivered_at IS NOT NULL`, n1).Scan(&reason); err != nil || reason != "preference_quiet" {
		t.Fatalf("notification settle = %q (%v)", reason, err)
	}
	item, err := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: "notif:" + n1.String()})
	if err != nil || item.ID != rows[0].ID || item.Kind != "schedule_fired" || item.RunID != quietUUID(runID) || item.Class != "automation" || item.Route != "quiet" {
		t.Fatalf("deferred row = %+v (%v): kind and run come from the arguments", item, err)
	}

	// Already settled (the first writer won): nothing inserted, the reason untouched.
	n2 := notification(u, "preference")
	rows, err = q.DeferSlackNotificationDurable(fx.ctx, params(n2, u))
	if err != nil || len(rows) != 0 {
		t.Fatalf("settled notification: %+v (%v), want zero rows", rows, err)
	}
	if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = $2`, u, "notif:"+n2.String()); n != 0 {
		t.Fatalf("an already-settled notification inserted %d rows", n)
	}
	if got := quietScalar[string](t, fx, `SELECT slack_suppressed_reason FROM notifications WHERE id = $1`, n2); got != "preference" {
		t.Fatalf("the settled reason was rewritten to %q", got)
	}
	// Re-running the same call is also a no-op (settled by the first).
	if rows, err = q.DeferSlackNotificationDurable(fx.ctx, params(n1, u)); err != nil || len(rows) != 0 {
		t.Fatalf("second settle: %+v (%v), want zero rows", rows, err)
	}
	// Another owner's id never settles the row.
	other := fx.user(t)
	n3 := notification(u, "")
	if rows, err = q.DeferSlackNotificationDurable(fx.ctx, params(n3, other)); err != nil || len(rows) != 0 {
		t.Fatalf("wrong owner: %+v (%v), want zero rows", rows, err)
	}
	if quietScalar[bool](t, fx, `SELECT slack_delivered_at IS NOT NULL FROM notifications WHERE id = $1`, n3) {
		t.Fatal("a wrong owner settled the notification")
	}
	// The deferred row outlives its notification row: nothing in it depends on the notification.
	fx.exec(t, `DELETE FROM notifications WHERE id = $1`, n1)
	if _, err := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: "notif:" + n1.String()}); err != nil {
		t.Fatalf("the deferred row must survive its notification: %v", err)
	}
	// The durable path holds the bound like DeferSlackItem.
	for i := 0; i < 205; i++ {
		n := notification(u, "")
		p := params(n, u)
		p.Class = "progress"
		if rows, err := q.DeferSlackNotificationDurable(fx.ctx, p); err != nil || len(rows) != 1 {
			t.Fatalf("bound %d: %+v (%v)", i, rows, err)
		}
	}
	if got := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND class NOT IN ('decision', 'overflow') AND consumed_at IS NULL`, u); got != 200 {
		t.Fatalf("%d counted rows, want 200", got)
	}
	if got := fx.folded(t, u, "quiet"); got != 6 { // 1 earlier + 205 = 206 rows, 200 kept
		t.Fatalf("overflow count = %d, want 6", got)
	}
}

// The states the notifications row can be in when DeferSlackNotificationDurable runs. The
// redeliverer prunes before it publishes on a notification's last attempt, so the row can be gone
// by the time the drain reaches it; that must still defer (a hold with nothing deferred would lose
// the DM), while a row someone else already settled must still hold.
func TestSlackQuietDurableNotificationRowStatesLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w := time.Now().Add(-time.Hour).Truncate(time.Minute)
	params := func(owner, notification uuid.UUID, kind string) store.DeferSlackNotificationDurableParams {
		return store.DeferSlackNotificationDurableParams{
			Reason: "preference_quiet", NotificationID: notification, UserID: owner, Class: "automation",
			ItemKey: "notif:" + notification.String(), Route: "quiet", Kind: kind, WindowEnd: quietTS(w),
		}
	}
	deferred := func(t *testing.T, owner uuid.UUID, key string) int {
		t.Helper()
		return quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE user_id = $1 AND item_key = $2`, owner, key)
	}

	t.Run("the notification row is gone: the deferred row is inserted", func(t *testing.T) {
		u := fx.user(t)
		n := uuid.New() // never inserted: pruned by the redeliverer before this publish
		rows, err := q.DeferSlackNotificationDurable(fx.ctx, params(u, n, "schedule_error"))
		if err != nil || len(rows) != 1 || !rows[0].Inserted {
			t.Fatalf("a pruned notification: %+v (%v), want one inserted row", rows, err)
		}
		item, err := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: "notif:" + n.String()})
		if err != nil || item.ID != rows[0].ID || item.Kind != "schedule_error" || item.Class != "automation" || item.Route != "quiet" || !item.WindowEnd.Time.Equal(w) {
			t.Fatalf("deferred row = %+v (%v)", item, err)
		}
		if got := quietScalar[int](t, fx, `SELECT count(*) FROM notifications WHERE id = $1`, n); got != 0 {
			t.Fatalf("the statement created %d notification rows", got)
		}
	})

	t.Run("a row someone else already settled still holds", func(t *testing.T) {
		u := fx.user(t)
		n := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind, slack_delivered_at, slack_suppressed_reason) VALUES ($1, $2, 'schedule_fired', now(), 'preference')`, n, u)
		rows, err := q.DeferSlackNotificationDurable(fx.ctx, params(u, n, "schedule_error"))
		if err != nil || len(rows) != 0 {
			t.Fatalf("a settled notification: %+v (%v), want zero rows", rows, err)
		}
		if got := deferred(t, u, "notif:"+n.String()); got != 0 {
			t.Fatalf("an already-settled notification inserted %d rows", got)
		}
		if got := quietScalar[string](t, fx, `SELECT slack_suppressed_reason FROM notifications WHERE id = $1`, n); got != "preference" {
			t.Fatalf("the settled reason was rewritten to %q", got)
		}
	})

	t.Run("a row that is unsettled is settled with the reason and inserted", func(t *testing.T) {
		u := fx.user(t)
		n := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, n, u)
		rows, err := q.DeferSlackNotificationDurable(fx.ctx, params(u, n, "schedule_error"))
		if err != nil || len(rows) != 1 || !rows[0].Inserted {
			t.Fatalf("an unsettled notification: %+v (%v), want one inserted row", rows, err)
		}
		if got := quietScalar[string](t, fx, `SELECT slack_suppressed_reason FROM notifications WHERE id = $1 AND slack_delivered_at IS NOT NULL`, n); got != "preference_quiet" {
			t.Fatalf("the notification was settled with %q", got)
		}
		if got := deferred(t, u, "notif:"+n.String()); got != 1 {
			t.Fatalf("%d deferred rows, want 1", got)
		}
	})

	t.Run("a row of another owner is not settled and still holds", func(t *testing.T) {
		u, other := fx.user(t), fx.user(t)
		n := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, n, u)
		rows, err := q.DeferSlackNotificationDurable(fx.ctx, params(other, n, "schedule_error"))
		if err != nil || len(rows) != 0 {
			t.Fatalf("another owner's notification: %+v (%v), want zero rows", rows, err)
		}
		if quietScalar[bool](t, fx, `SELECT slack_delivered_at IS NOT NULL FROM notifications WHERE id = $1`, n) || deferred(t, other, "notif:"+n.String()) != 0 {
			t.Fatal("a wrong owner settled the notification or deferred a row")
		}
	})

	// The conflict update of the durable statement carries the same latest-wins contract as
	// DeferSlackItem: one row per key, the kind and window end of the newest deferral.
	t.Run("a repeated key takes the latest kind", func(t *testing.T) {
		u := fx.user(t)
		key := "notif:shared"
		first := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, first, u)
		p := params(u, first, "milestone")
		p.ItemKey = key
		a, err := q.DeferSlackNotificationDurable(fx.ctx, p)
		if err != nil || len(a) != 1 || !a[0].Inserted {
			t.Fatalf("first durable deferral: %+v (%v)", a, err)
		}
		second := uuid.New()
		fx.exec(t, `INSERT INTO notifications (id, user_id, kind) VALUES ($1, $2, 'schedule_fired')`, second, u)
		p = params(u, second, "limit_wait")
		p.ItemKey = key
		p.WindowEnd = quietTS(w.Add(24 * time.Hour))
		b, err := q.DeferSlackNotificationDurable(fx.ctx, p)
		if err != nil || len(b) != 1 || b[0].Inserted || b[0].ID != a[0].ID {
			t.Fatalf("second durable deferral: %+v (%v), want the same row refreshed", b, err)
		}
		item, err := q.GetSlackDeferredItemByKey(fx.ctx, store.GetSlackDeferredItemByKeyParams{UserID: u, ItemKey: key})
		if err != nil || item.Kind != "limit_wait" || !item.WindowEnd.Time.Equal(w.Add(24*time.Hour)) {
			t.Fatalf("stored row = %+v (%v), want the second deferral's kind and window end", item, err)
		}
		if got := deferred(t, u, key); got != 1 {
			t.Fatalf("%d rows for one key", got)
		}
	})
}

func TestSlackQuietClaimLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w := time.Now().Add(-3 * time.Hour).Truncate(time.Minute)

	t.Run("owns only eligible rows", func(t *testing.T) {
		u := fx.user(t)
		slot := quietSlotText(w)
		a := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:a", w)
		b := fx.deferItem(t, u, pgtype.UUID{}, "health", "health:b:x", w.Add(-time.Hour))
		later := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:later", w.Add(time.Minute))
		dec := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:"+uuid.NewString()+":1", w)
		consumed := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:done", w)
		fx.exec(t, `UPDATE slack_deferred_items SET consumed_at = now() WHERE id = $1`, consumed.ID)
		digest, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "automation", ItemKey: "notif:d", Route: "digest", Kind: "k", WindowEnd: quietTS(w)})
		if err != nil {
			t.Fatalf("digest row: %v", err)
		}
		noWindow, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "automation", ItemKey: "notif:nw", Route: "quiet", Kind: "k"})
		if err != nil {
			t.Fatalf("row without a window: %v", err)
		}
		fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, folded) VALUES ($1, 'overflow', 'overflow:quiet', 'quiet', 'overflow', 4)`, u)

		cl := fx.claim(t, u, slot, w)
		if cl.Attempts != 1 || !cl.ClaimedAt.Valid {
			t.Fatalf("claim = %+v", cl)
		}
		got := quietIDSet(cl.OwnedIds)
		for id, want := range map[uuid.UUID]bool{a.ID: true, b.ID: true, noWindow.ID: true, later.ID: false, dec.ID: false, consumed.ID: false, digest.ID: false} {
			if got[id] != want {
				t.Errorf("row %s owned=%v, want %v", id, got[id], want)
			}
		}
		if len(cl.OwnedIds) != 3 {
			t.Errorf("owned %d rows, want 3", len(cl.OwnedIds))
		}
		for id := range got {
			if o := fx.owner(t, id); !o.Valid || o.Bytes != cl.ClaimID {
				t.Errorf("row %s summary_claim_id = %v, want the claim", id, o)
			}
		}
		if quietScalar[bool](t, fx, `SELECT summary_claim_id IS NOT NULL FROM slack_deferred_items WHERE user_id = $1 AND class = 'overflow'`, u) {
			t.Error("the overflow row was owned")
		}
		send, err := q.GetSlackScheduledSend(fx.ctx, store.GetSlackScheduledSendParams{UserID: u, Kind: "quiet_flush", Slot: slot})
		if err != nil || send.ID != cl.ClaimID || send.State != "claimed" || send.Attempts != 1 || send.OwnerInstance != fx.boot || send.SendStartedAt.Valid {
			t.Fatalf("send row = %+v (%v)", send, err)
		}
		if _, err := q.GetSlackScheduledSend(fx.ctx, store.GetSlackScheduledSendParams{UserID: u, Kind: "quiet_flush", Slot: "nope"}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("an unclaimed slot: want pgx.ErrNoRows, got %v", err)
		}

		// A second claim of the same slot is not eligible and owns nothing.
		if _, err := q.ClaimAndOwnSlackSend(fx.ctx, store.ClaimAndOwnSlackSendParams{UserID: u, Kind: "quiet_flush", Slot: slot, Boot: uuid.New(), SlotEnd: quietTS(w.Add(time.Hour))}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("second claim: want pgx.ErrNoRows, got %v", err)
		}
		if fx.owner(t, later.ID).Valid {
			t.Fatal("an ineligible claim owned a row")
		}
		if n := quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE summary_claim_id = $1`, cl.ClaimID); n != 3 {
			t.Fatalf("the first claim owns %d rows after the refused second claim, want 3", n)
		}
		if state, attempts := fx.sendState(t, cl.ClaimID); state != "claimed" || attempts != 1 {
			t.Fatalf("the refused claim changed the send: %s/%d", state, attempts)
		}

		// The listing: owned rows, then the overflow row; a digest-kind claim reads the digest overflow only.
		listed, err := q.ListSlackOwnedItems(fx.ctx, cl.ClaimID)
		if err != nil || len(listed) != 4 || listed[3].Class != "overflow" || listed[3].Folded != 4 {
			t.Fatalf("listing = %d rows (%v)", len(listed), err)
		}
		for _, r := range listed[:3] {
			if r.Class == "overflow" {
				t.Fatalf("overflow row sorted before an owned row: %+v", listed)
			}
		}
	})

	t.Run("a claim owns and lists only its kind's route", func(t *testing.T) {
		u := fx.user(t)
		quietRow := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:q", w)
		digestRow, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "outcome", ItemKey: "terminal:d", Route: "digest", Kind: "k", WindowEnd: quietTS(w)})
		if err != nil {
			t.Fatalf("digest row: %v", err)
		}
		fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, folded) VALUES
			($1, 'overflow', 'overflow:quiet', 'quiet', 'overflow', 4), ($1, 'overflow', 'overflow:digest', 'digest', 'overflow', 7)`, u)

		// A digest-kind claim owns the digest row alone and reads the digest overflow row alone.
		dg, err := q.ClaimAndOwnSlackSend(fx.ctx, store.ClaimAndOwnSlackSendParams{UserID: u, Kind: "digest", Slot: "dg", Boot: fx.boot, SlotEnd: quietTS(w)})
		if err != nil {
			t.Fatalf("digest claim: %v", err)
		}
		if len(dg.OwnedIds) != 1 || dg.OwnedIds[0] != digestRow.ID || fx.owner(t, quietRow.ID).Valid {
			t.Fatalf("digest claim owns %v (quiet row owned=%v), want only %s", dg.OwnedIds, fx.owner(t, quietRow.ID), digestRow.ID)
		}
		listed, err := q.ListSlackOwnedItems(fx.ctx, dg.ClaimID)
		if err != nil || len(listed) != 2 || listed[0].ID != digestRow.ID || listed[1].Class != "overflow" || listed[1].Route != "digest" || listed[1].Folded != 7 {
			t.Fatalf("digest listing = %+v (%v), want the digest row then the digest overflow row (7)", listed, err)
		}

		// A quiet_flush claim of the same owner takes the quiet row and reads the quiet overflow row alone.
		qf := fx.claim(t, u, "qf", w)
		if len(qf.OwnedIds) != 1 || qf.OwnedIds[0] != quietRow.ID || fx.owner(t, digestRow.ID).Bytes != dg.ClaimID {
			t.Fatalf("quiet claim owns %v (digest row owner %v), want only %s", qf.OwnedIds, fx.owner(t, digestRow.ID), quietRow.ID)
		}
		listed, err = q.ListSlackOwnedItems(fx.ctx, qf.ClaimID)
		if err != nil || len(listed) != 2 || listed[0].ID != quietRow.ID || listed[1].Class != "overflow" || listed[1].Route != "quiet" || listed[1].Folded != 4 {
			t.Fatalf("quiet listing = %+v (%v), want the quiet row then the quiet overflow row (4)", listed, err)
		}
	})

	t.Run("an empty claim returns an empty array", func(t *testing.T) {
		u := fx.user(t)
		cl := fx.claim(t, u, "empty", w)
		if cl.OwnedIds == nil || len(cl.OwnedIds) != 0 {
			t.Fatalf("owned_ids = %#v, want an empty array", cl.OwnedIds)
		}
		if state, attempts := fx.sendState(t, cl.ClaimID); state != "claimed" || attempts != 1 {
			t.Fatalf("empty claim = %s/%d", state, attempts)
		}
	})

	t.Run("re-claim from failed_definite counts attempts and stops at 3", func(t *testing.T) {
		u := fx.user(t)
		a := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:a", w)
		var last uuid.UUID
		for attempt := int32(1); attempt <= 3; attempt++ {
			cl := fx.claim(t, u, "retry", w)
			if cl.Attempts != attempt || len(cl.OwnedIds) != 1 || cl.OwnedIds[0] != a.ID {
				t.Fatalf("attempt %d: %+v", attempt, cl)
			}
			if last != uuid.Nil && cl.ClaimID != last {
				t.Fatalf("a re-claim must reuse the slot's row: %s vs %s", cl.ClaimID, last)
			}
			last = cl.ClaimID
			res, err := q.FinishSlackSendFailedBeforeCall(fx.ctx, store.FinishSlackSendFailedBeforeCallParams{ID: cl.ClaimID, Boot: fx.boot})
			if err != nil || res.Fenced != 1 || res.Released != 1 {
				t.Fatalf("fail before the call: %+v %v", res, err)
			}
			if fx.owner(t, a.ID).Valid {
				t.Fatalf("attempt %d: the failed claim kept the row", attempt)
			}
		}
		if _, err := q.ClaimAndOwnSlackSend(fx.ctx, store.ClaimAndOwnSlackSendParams{UserID: u, Kind: "quiet_flush", Slot: "retry", Boot: fx.boot, SlotEnd: quietTS(w)}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("a 4th claim: want pgx.ErrNoRows, got %v", err)
		}
		if fx.owner(t, a.ID).Valid {
			t.Fatal("a refused 4th claim owned the row")
		}
		if state, attempts := fx.sendState(t, last); state != "failed_definite" || attempts != 3 {
			t.Fatalf("exhausted send = %s/%d", state, attempts)
		}
	})

	t.Run("a posted, ambiguous or skipped slot is never re-claimed", func(t *testing.T) {
		for _, final := range []string{"posted", "ambiguous", "skipped_empty", "skipped_late"} {
			u := fx.user(t)
			fx.exec(t, `INSERT INTO slack_scheduled_sends (user_id, kind, slot, state, owner_instance) VALUES ($1, 'quiet_flush', 'final', $2, $3)`, u, final, fx.boot)
			if _, err := q.ClaimAndOwnSlackSend(fx.ctx, store.ClaimAndOwnSlackSendParams{UserID: u, Kind: "quiet_flush", Slot: "final", Boot: fx.boot, SlotEnd: quietTS(w)}); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("%s: want pgx.ErrNoRows, got %v", final, err)
			}
		}
	})

	t.Run("a later slot does not take rows an earlier live claim still owns", func(t *testing.T) {
		u := fx.user(t)
		a := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:a", w)
		first := fx.claim(t, u, "s1", w)
		if len(first.OwnedIds) != 1 || first.OwnedIds[0] != a.ID {
			t.Fatalf("first claim = %+v", first)
		}
		b := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:b", w.Add(time.Hour))
		second := fx.claim(t, u, "s2", w.Add(time.Hour))
		if len(second.OwnedIds) != 1 || second.OwnedIds[0] != b.ID {
			t.Fatalf("second claim owns %v, want only the new row %s", second.OwnedIds, b.ID)
		}
		if o := fx.owner(t, a.ID); !o.Valid || o.Bytes != first.ClaimID {
			t.Fatalf("the first claim's row moved to %v", o)
		}
	})

	t.Run("the rows of one owner are not taken by another owner's claim", func(t *testing.T) {
		u, v := fx.user(t), fx.user(t)
		a := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:a", w)
		b := fx.deferItem(t, v, pgtype.UUID{}, "outcome", "terminal:b", w)
		cl := fx.claim(t, u, "scope", w)
		if len(cl.OwnedIds) != 1 || cl.OwnedIds[0] != a.ID || fx.owner(t, b.ID).Valid {
			t.Fatalf("claim for u owned %v (b owned=%v)", cl.OwnedIds, fx.owner(t, b.ID))
		}
	})
}

func TestSlackQuietFinishLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w := time.Now().Add(-3 * time.Hour).Truncate(time.Minute)
	wrongBoot := uuid.New()

	// scene claims a slot owning three informational rows, with two pending decisions and an overflow row of 5.
	type scene struct {
		u        uuid.UUID
		claim    uuid.UUID
		owned    []uuid.UUID
		decision [2]uuid.UUID
	}
	build := func(t *testing.T) scene {
		t.Helper()
		u := fx.user(t)
		for i := 0; i < 3; i++ {
			fx.deferItem(t, u, pgtype.UUID{}, "progress", fmt.Sprintf("progress:%d", i), w)
		}
		var d [2]uuid.UUID
		for i := range d {
			d[i] = fx.deferItem(t, u, pgtype.UUID{}, "decision", fmt.Sprintf("gate:%s:%d", uuid.NewString(), i), w).ID
		}
		fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, folded) VALUES ($1, 'overflow', 'overflow:quiet', 'quiet', 'overflow', 5)`, u)
		cl := fx.claim(t, u, "slot", w)
		if len(cl.OwnedIds) != 3 {
			t.Fatalf("owned %d rows, want 3", len(cl.OwnedIds))
		}
		return scene{u: u, claim: cl.ClaimID, owned: cl.OwnedIds, decision: d}
	}
	ownedBy := func(s scene) int {
		return quietScalar[int](t, fx, `SELECT count(*) FROM slack_deferred_items WHERE summary_claim_id = $1 AND consumed_at IS NULL`, s.claim)
	}

	t.Run("MarkSlackSendStarted is fenced on the boot id and the claimed state", func(t *testing.T) {
		s := build(t)
		if n, err := q.MarkSlackSendStarted(fx.ctx, store.MarkSlackSendStartedParams{ID: s.claim, Boot: wrongBoot, ListedDecisions: s.decision[:], OverflowReported: 5}); err != nil || n != 0 {
			t.Fatalf("wrong boot: n=%d err=%v", n, err)
		}
		if state, _ := fx.sendState(t, s.claim); state != "claimed" {
			t.Fatalf("a wrong boot moved the send to %s", state)
		}
		fx.start(t, s.claim, s.decision[:1], 5)
		send, err := q.GetSlackScheduledSend(fx.ctx, store.GetSlackScheduledSendParams{UserID: s.u, Kind: "quiet_flush", Slot: "slot"})
		if err != nil || send.State != "sending" || !send.SendStartedAt.Valid || send.OverflowReported != 5 || len(send.ListedDecisions) != 1 || send.ListedDecisions[0] != s.decision[0] {
			t.Fatalf("started send = %+v (%v)", send, err)
		}
		if n, _ := q.MarkSlackSendStarted(fx.ctx, store.MarkSlackSendStartedParams{ID: s.claim, Boot: fx.boot}); n != 0 {
			t.Fatalf("a second start changed %d rows", n)
		}
	})

	t.Run("every finish with a wrong boot id or state changes nothing", func(t *testing.T) {
		type finish struct {
			name string
			from string // the state the send must be in
			call func(s scene, boot uuid.UUID) (fenced int32, err error)
		}
		finishes := []finish{
			{"skipped", "claimed", func(s scene, b uuid.UUID) (int32, error) {
				r, err := q.FinishSlackSendSkipped(fx.ctx, store.FinishSlackSendSkippedParams{ID: s.claim, Boot: b, State: "skipped_empty"})
				return r.Fenced, err
			}},
			{"failed before the call", "claimed", func(s scene, b uuid.UUID) (int32, error) {
				r, err := q.FinishSlackSendFailedBeforeCall(fx.ctx, store.FinishSlackSendFailedBeforeCallParams{ID: s.claim, Boot: b})
				return r.Fenced, err
			}},
			{"posted", "sending", func(s scene, b uuid.UUID) (int32, error) {
				r, err := q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: s.claim, Boot: b})
				return r.Fenced, err
			}},
			{"ambiguous", "sending", func(s scene, b uuid.UUID) (int32, error) {
				r, err := q.FinishSlackSendAmbiguous(fx.ctx, store.FinishSlackSendAmbiguousParams{ID: s.claim, Boot: b})
				return r.Fenced, err
			}},
			{"failed definite", "sending", func(s scene, b uuid.UUID) (int32, error) {
				r, err := q.FinishSlackSendFailedDefinite(fx.ctx, store.FinishSlackSendFailedDefiniteParams{ID: s.claim, Boot: b})
				return r.Fenced, err
			}},
			{"release unsent", "sending", func(s scene, b uuid.UUID) (int32, error) {
				r, err := q.ReleaseSlackSendUnsent(fx.ctx, store.ReleaseSlackSendUnsentParams{ID: s.claim, Boot: b})
				return r.Fenced, err
			}},
		}
		for _, f := range finishes {
			for _, bad := range []string{"boot", "state"} {
				s := build(t)
				if f.from == "sending" {
					fx.start(t, s.claim, s.decision[:], 5)
				}
				boot := fx.boot
				if bad == "boot" {
					boot = wrongBoot
				} else {
					// The right boot, but the send is in the other state.
					switch {
					case f.name == "release unsent":
						// It takes a claimed or a sending send: any other state is the wrong one.
						fx.exec(t, `UPDATE slack_scheduled_sends SET state = 'failed_definite' WHERE id = $1`, s.claim)
					case f.from == "claimed":
						fx.start(t, s.claim, s.decision[:], 5)
					default:
						fx.exec(t, `UPDATE slack_scheduled_sends SET state = 'claimed', send_started_at = NULL WHERE id = $1`, s.claim)
					}
				}
				stateBefore, attemptsBefore := fx.sendState(t, s.claim)
				fenced, err := f.call(s, boot)
				if err != nil || fenced != 0 {
					t.Errorf("%s with a wrong %s: fenced=%d err=%v", f.name, bad, fenced, err)
				}
				if state, attempts := fx.sendState(t, s.claim); state != stateBefore || attempts != attemptsBefore {
					t.Errorf("%s with a wrong %s moved the send %s/%d -> %s/%d", f.name, bad, stateBefore, attemptsBefore, state, attempts)
				}
				if got := ownedBy(s); got != 3 {
					t.Errorf("%s with a wrong %s changed ownership: %d rows owned, want 3", f.name, bad, got)
				}
				if got := fx.folded(t, s.u, "quiet"); got != 5 {
					t.Errorf("%s with a wrong %s changed the overflow count to %d", f.name, bad, got)
				}
				if quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, s.decision[0]) {
					t.Errorf("%s with a wrong %s summarized a decision", f.name, bad)
				}
			}
		}
	})

	for _, outcome := range []string{"posted", "ambiguous"} {
		t.Run(outcome+" consumes, summarizes listed decisions and subtracts the reported overflow", func(t *testing.T) {
			s := build(t)
			// The message listed decision 0 and carried 3 of the 5 overflowed rows; 2 more were folded after the render.
			fx.start(t, s.claim, s.decision[:1], 3)
			var consumed, summarized, fenced int32
			var err error
			if outcome == "posted" {
				var r store.FinishSlackSendPostedRow
				r, err = q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: s.claim, Boot: fx.boot})
				fenced, consumed, summarized = r.Fenced, r.Consumed, r.Summarized
			} else {
				var r store.FinishSlackSendAmbiguousRow
				r, err = q.FinishSlackSendAmbiguous(fx.ctx, store.FinishSlackSendAmbiguousParams{ID: s.claim, Boot: fx.boot})
				fenced, consumed, summarized = r.Fenced, r.Consumed, r.Summarized
			}
			if err != nil || fenced != 1 || consumed != 3 || summarized != 1 {
				t.Fatalf("finish: fenced=%d consumed=%d summarized=%d err=%v", fenced, consumed, summarized, err)
			}
			for _, id := range s.owned {
				if !fx.consumed(t, id) || quietScalar[uuid.UUID](t, fx, `SELECT consumed_by FROM slack_deferred_items WHERE id = $1`, id) != s.claim {
					t.Errorf("owned row %s not consumed by the claim", id)
				}
			}
			if !quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, s.decision[0]) ||
				quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, s.decision[1]) {
				t.Error("exactly the listed decision must get summarized_at")
			}
			if fx.consumed(t, s.decision[0]) || fx.state(t, s.decision[0]) != "pending" {
				t.Error("listing a decision must not consume it")
			}
			if got := fx.folded(t, s.u, "quiet"); got != 2 {
				t.Errorf("overflow count = %d, want 2 (5 - 3 reported)", got)
			}
			state, _ := fx.sendState(t, s.claim)
			sent := quietScalar[bool](t, fx, `SELECT sent_at IS NOT NULL FROM slack_scheduled_sends WHERE id = $1`, s.claim)
			if state != outcome || sent != (outcome == "posted") {
				t.Errorf("send = %s sent_at=%v", state, sent)
			}
			// A second finish of the same send does nothing.
			if again, _ := q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: s.claim, Boot: fx.boot}); again.Fenced != 0 {
				t.Error("a finished send was finished again")
			}
		})
	}

	t.Run("the overflow subtraction floors at zero", func(t *testing.T) {
		s := build(t)
		fx.start(t, s.claim, nil, 9)
		if r, err := q.FinishSlackSendPosted(fx.ctx, store.FinishSlackSendPostedParams{ID: s.claim, Boot: fx.boot}); err != nil || r.Fenced != 1 {
			t.Fatalf("finish: %+v %v", r, err)
		}
		if got := fx.folded(t, s.u, "quiet"); got != 0 {
			t.Fatalf("overflow count = %d, want 0", got)
		}
	})

	t.Run("failed_definite from sending releases the rows with the failure stamped and leaves the overflow", func(t *testing.T) {
		s := build(t)
		fx.start(t, s.claim, s.decision[:], 5)
		r, err := q.FinishSlackSendFailedDefinite(fx.ctx, store.FinishSlackSendFailedDefiniteParams{ID: s.claim, Boot: fx.boot})
		if err != nil || r.Fenced != 1 || r.Released != 3 {
			t.Fatalf("finish: %+v %v", r, err)
		}
		for _, id := range s.owned {
			if fx.owner(t, id).Valid || fx.consumed(t, id) {
				t.Errorf("row %s not released unconsumed", id)
			}
			if !quietScalar[bool](t, fx, `SELECT attempts = 1 AND last_failed_at IS NOT NULL AND first_failed_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, id) {
				t.Errorf("row %s has no failure stamp", id)
			}
		}
		if got := fx.folded(t, s.u, "quiet"); got != 5 {
			t.Errorf("overflow count = %d after a definite failure, want 5", got)
		}
		if quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, s.decision[0]) {
			t.Error("a definite failure summarized a decision")
		}
		if state, attempts := fx.sendState(t, s.claim); state != "failed_definite" || attempts != 1 {
			t.Errorf("send = %s/%d", state, attempts)
		}
	})

	t.Run("failed before the call releases without a failure stamp", func(t *testing.T) {
		s := build(t)
		r, err := q.FinishSlackSendFailedBeforeCall(fx.ctx, store.FinishSlackSendFailedBeforeCallParams{ID: s.claim, Boot: fx.boot})
		if err != nil || r.Fenced != 1 || r.Released != 3 {
			t.Fatalf("finish: %+v %v", r, err)
		}
		for _, id := range s.owned {
			if fx.owner(t, id).Valid || quietScalar[bool](t, fx, `SELECT attempts <> 0 OR last_failed_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, id) {
				t.Errorf("row %s released with a stamp or still owned", id)
			}
		}
	})

	t.Run("ReleaseSlackSendUnsent gives a claimed send's attempt back", func(t *testing.T) {
		s := build(t)
		r, err := q.ReleaseSlackSendUnsent(fx.ctx, store.ReleaseSlackSendUnsentParams{ID: s.claim, Boot: fx.boot})
		if err != nil || r.Fenced != 1 || r.Released != 3 {
			t.Fatalf("release: %+v %v", r, err)
		}
		if state, attempts := fx.sendState(t, s.claim); state != "failed_definite" || attempts != 0 {
			t.Fatalf("send = %s/%d, want failed_definite/0", state, attempts)
		}
		for _, id := range s.owned {
			if fx.owner(t, id).Valid || quietScalar[bool](t, fx, `SELECT consumed_at IS NOT NULL OR attempts <> 0 OR last_failed_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, id) {
				t.Errorf("row %s must be released unconsumed and failure-free", id)
			}
		}
	})

	t.Run("ReleaseSlackSendUnsent gives the attempt back", func(t *testing.T) {
		s := build(t)
		fx.start(t, s.claim, s.decision[:], 5)
		r, err := q.ReleaseSlackSendUnsent(fx.ctx, store.ReleaseSlackSendUnsentParams{ID: s.claim, Boot: fx.boot})
		if err != nil || r.Fenced != 1 || r.Released != 3 {
			t.Fatalf("release: %+v %v", r, err)
		}
		if state, attempts := fx.sendState(t, s.claim); state != "failed_definite" || attempts != 0 {
			t.Fatalf("send = %s/%d, want failed_definite/0", state, attempts)
		}
		for _, id := range s.owned {
			if fx.owner(t, id).Valid || quietScalar[bool](t, fx, `SELECT attempts <> 0 OR last_failed_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, id) {
				t.Errorf("row %s must be released unchanged", id)
			}
		}
		// The slot is claimable again at attempt 1: the refusal burned nothing.
		again := fx.claim(t, s.u, "slot", w)
		if again.Attempts != 1 || again.ClaimID != s.claim || len(again.OwnedIds) != 3 {
			t.Fatalf("re-claim = %+v", again)
		}
		send, _ := q.GetSlackScheduledSend(fx.ctx, store.GetSlackScheduledSendParams{UserID: s.u, Kind: "quiet_flush", Slot: "slot"})
		if len(send.ListedDecisions) != 0 || send.OverflowReported != 0 || send.SendStartedAt.Valid {
			t.Fatalf("a re-claim kept the previous attempt's record: %+v", send)
		}
	})

	t.Run("skipped consumes, or releases for a late digest", func(t *testing.T) {
		s := build(t)
		r, err := q.FinishSlackSendSkipped(fx.ctx, store.FinishSlackSendSkippedParams{ID: s.claim, Boot: fx.boot, State: "skipped_empty"})
		if err != nil || r.Fenced != 1 || r.Consumed != 3 || r.Released != 0 {
			t.Fatalf("skipped_empty: %+v %v", r, err)
		}
		s2 := build(t)
		r, err = q.FinishSlackSendSkipped(fx.ctx, store.FinishSlackSendSkippedParams{ID: s2.claim, Boot: fx.boot, State: "skipped_late", Release: true})
		if err != nil || r.Fenced != 1 || r.Consumed != 0 || r.Released != 3 {
			t.Fatalf("skipped_late release: %+v %v", r, err)
		}
		for _, id := range s2.owned {
			if fx.owner(t, id).Valid || fx.consumed(t, id) {
				t.Errorf("row %s not released", id)
			}
		}
		if state, _ := fx.sendState(t, s2.claim); state != "skipped_late" {
			t.Errorf("state = %s", state)
		}
		s3 := build(t)
		if r, err = q.FinishSlackSendSkipped(fx.ctx, store.FinishSlackSendSkippedParams{ID: s3.claim, Boot: fx.boot, State: "posted"}); err != nil || r.Fenced != 0 {
			t.Fatalf("skipped with a non-skip state: %+v %v", r, err)
		}
	})
}

func TestSlackQuietRecoverLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w := time.Now().Add(-3 * time.Hour).Truncate(time.Minute)
	oldBoot := uuid.New()

	// send plants one in-flight claim of boot owning two rows (and optionally a listed decision and overflow).
	type planted struct {
		u     uuid.UUID
		send  uuid.UUID
		rows  []uuid.UUID
		dec   uuid.UUID
		state string
	}
	plant := func(state string, boot uuid.UUID, age time.Duration) planted {
		u := fx.user(t)
		p := planted{u: u, state: state}
		for i := 0; i < 2; i++ {
			p.rows = append(p.rows, fx.deferItem(t, u, pgtype.UUID{}, "progress", fmt.Sprintf("progress:%d", i), w).ID)
		}
		p.dec = fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:"+uuid.NewString()+":1", w).ID
		fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, folded) VALUES ($1, 'overflow', 'overflow:quiet', 'quiet', 'overflow', 7)`, u)
		p.send = uuid.New()
		var started any
		if state == "sending" {
			started = time.Now().Add(-age)
		}
		fx.exec(t, `INSERT INTO slack_scheduled_sends (id, user_id, kind, slot, state, owner_instance, claimed_at, send_started_at, listed_decisions, overflow_reported)
			VALUES ($1, $2, 'quiet_flush', 'slot', $3, $4, $5, $6, $7, 4)`, p.send, u, state, boot, time.Now().Add(-age), started, []uuid.UUID{p.dec})
		fx.exec(t, `UPDATE slack_deferred_items SET summary_claim_id = $2 WHERE id = ANY($1)`, p.rows, p.send)
		return p
	}
	oldClaimed := plant("claimed", oldBoot, time.Minute)
	oldSending := plant("sending", oldBoot, time.Minute)
	staleClaimed := plant("claimed", fx.boot, 20*time.Minute)
	staleSending := plant("sending", fx.boot, 20*time.Minute)
	freshClaimed := plant("claimed", fx.boot, time.Minute)
	freshSending := plant("sending", fx.boot, time.Minute)

	res, err := q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if res.FailedDefinite != 2 || res.Ambiguous != 2 || res.Released != 4 || res.Consumed != 4 {
		t.Fatalf("recover result = %+v, want 2 failed_definite, 2 ambiguous, 4 released, 4 consumed", res)
	}
	check := func(name string, p planted, wantState string, released, consumed, summarized bool, folded int32) {
		t.Helper()
		if got, _ := fx.sendState(t, p.send); got != wantState {
			t.Errorf("%s: state = %s, want %s", name, got, wantState)
		}
		for _, id := range p.rows {
			switch {
			case consumed && (!fx.consumed(t, id) || quietScalar[uuid.UUID](t, fx, `SELECT consumed_by FROM slack_deferred_items WHERE id = $1`, id) != p.send):
				t.Errorf("%s: row %s not consumed by the send", name, id)
			case released && (fx.owner(t, id).Valid || fx.consumed(t, id)):
				t.Errorf("%s: row %s not released unconsumed", name, id)
			case !released && !consumed && (!fx.owner(t, id).Valid || fx.consumed(t, id)):
				t.Errorf("%s: row %s must stay owned", name, id)
			}
		}
		if got := quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, p.dec); got != summarized {
			t.Errorf("%s: listed decision summarized = %v, want %v", name, got, summarized)
		}
		if got := fx.folded(t, p.u, "quiet"); got != folded {
			t.Errorf("%s: overflow count = %d, want %d", name, got, folded)
		}
	}
	check("old boot claimed", oldClaimed, "failed_definite", true, false, false, 7)
	check("old boot sending", oldSending, "ambiguous", false, true, true, 3)
	check("same boot stale claimed", staleClaimed, "failed_definite", true, false, false, 7)
	check("same boot stale sending", staleSending, "ambiguous", false, true, true, 3)
	check("same boot fresh claimed", freshClaimed, "claimed", false, false, false, 7)
	check("same boot fresh sending", freshSending, "sending", false, false, false, 7)

	// A recovered failed_definite slot is claimable again; an ambiguous one is final.
	again := fx.claim(t, oldClaimed.u, "slot", w)
	if again.Attempts != 2 || len(again.OwnedIds) != 2 {
		t.Fatalf("re-claim after recovery = %+v", again)
	}
	if _, err := q.ClaimAndOwnSlackSend(fx.ctx, store.ClaimAndOwnSlackSendParams{UserID: oldSending.u, Kind: "quiet_flush", Slot: "slot", Boot: fx.boot, SlotEnd: quietTS(w)}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an ambiguous slot was re-claimed: %v", err)
	}
	// Recovery with the same inputs again changes nothing.
	if res, err = q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600}); err != nil || res.FailedDefinite != 0 || res.Ambiguous != 0 {
		t.Fatalf("second recovery = %+v (%v)", res, err)
	}

	// Two recovered sends of one owner subtract their reported overflow together.
	u := fx.user(t)
	fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, folded) VALUES ($1, 'overflow', 'overflow:quiet', 'quiet', 'overflow', 10)`, u)
	for _, slot := range []string{"a", "b"} {
		fx.exec(t, `INSERT INTO slack_scheduled_sends (user_id, kind, slot, state, owner_instance, send_started_at, overflow_reported) VALUES ($1, 'quiet_flush', $2, 'sending', $3, now(), 3)`, u, slot, oldBoot)
	}
	if res, err = q.RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600}); err != nil || res.Ambiguous != 2 {
		t.Fatalf("recover two: %+v (%v)", res, err)
	}
	if got := fx.folded(t, u, "quiet"); got != 4 {
		t.Fatalf("overflow count = %d, want 4 (10 - 3 - 3)", got)
	}
}

// quietRecordingDB captures the SQL and arguments of the most recent statement a Queries method runs.
type quietRecordingDB struct {
	store.DBTX
	sql  string
	args []any
}

func (r *quietRecordingDB) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	r.sql, r.args = sql, args
	return r.DBTX.Exec(ctx, sql, args...)
}

func (r *quietRecordingDB) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	r.sql, r.args = sql, args
	return r.DBTX.Query(ctx, sql, args...)
}

func (r *quietRecordingDB) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	r.sql, r.args = sql, args
	return r.DBTX.QueryRow(ctx, sql, args...)
}

// The recovery scan must be able to use the partial expression index (a plan property, not a timing
// one): with sequential scans disabled the plan reads slack_scheduled_sends through it.
func TestSlackQuietRecoveryPlanUsesInflightIndexLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	rec := &quietRecordingDB{DBTX: fx.pool}
	if _, err := store.New(rec).RecoverSlackSends(fx.ctx, store.RecoverSlackSendsParams{Boot: fx.boot, StaleSecs: 600}); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if rec.sql == "" {
		t.Fatal("the statement was not captured")
	}
	conn, err := fx.pool.Acquire(fx.ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(fx.ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatalf("set: %v", err)
	}
	rows, err := conn.Query(fx.ctx, "EXPLAIN (COSTS OFF) "+rec.sql, rec.args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows: %v", err)
	}
	if !strings.Contains(plan.String(), "slack_scheduled_sends_inflight_idx") {
		t.Fatalf("the recovery plan does not use slack_scheduled_sends_inflight_idx:\n%s", plan.String())
	}
}

func TestSlackQuietDecisionAnchoredLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	w := time.Now().Add(-time.Hour).Truncate(time.Minute)
	gateKey := func(run uuid.UUID, rev int64) string { return fmt.Sprintf("gate:%s:%d", run, rev) }
	markGate := func(run uuid.UUID, key string, rev int64) int64 {
		t.Helper()
		n, err := q.MarkSlackDecisionAnchored(fx.ctx, store.MarkSlackDecisionAnchoredParams{UserID: u, ItemKey: key, RunID: run, GateRevision: pgtype.Int8{Int64: rev, Valid: true}})
		if err != nil {
			t.Fatalf("MarkSlackDecisionAnchored: %v", err)
		}
		return n
	}

	t.Run("a live anchor anchors and consumes", func(t *testing.T) {
		run := fx.run(t, u, "awaiting_approval", 2, "")
		fx.anchor(t, run, "1.1", 2, "", "")
		d := fx.deferItem(t, u, quietUUID(run), "decision", gateKey(run, 2), w)
		if n := markGate(run, gateKey(run, 2), 2); n != 1 {
			t.Fatalf("live anchor: %d rows changed", n)
		}
		if fx.state(t, d.ID) != "anchored" || !fx.consumed(t, d.ID) {
			t.Fatalf("state=%s consumed=%v", fx.state(t, d.ID), fx.consumed(t, d.ID))
		}
		if n := markGate(run, gateKey(run, 2), 2); n != 0 {
			t.Fatalf("an anchored row was anchored again: %d", n)
		}
		// The key is free again for a later deferral (a relink re-posts the card).
		if again := fx.deferItem(t, u, quietUUID(run), "decision", gateKey(run, 2), w); !again.Inserted || again.ID == d.ID {
			t.Fatalf("a consumed decision key must accept a new pending row: %+v", again)
		}
	})

	t.Run("an invalidated anchor changes nothing", func(t *testing.T) {
		run := fx.run(t, u, "awaiting_approval", 2, "")
		fx.anchor(t, run, "1.2", 2, "", "")
		fx.exec(t, `UPDATE slack_run_messages SET delivery_invalidated_at = now() WHERE run_id = $1`, run)
		d := fx.deferItem(t, u, quietUUID(run), "decision", gateKey(run, 2), w)
		if n := markGate(run, gateKey(run, 2), 2); n != 0 {
			t.Fatalf("invalidated anchor: %d rows changed", n)
		}
		if fx.state(t, d.ID) != "pending" || fx.consumed(t, d.ID) {
			t.Fatalf("state=%s consumed=%v", fx.state(t, d.ID), fx.consumed(t, d.ID))
		}
	})

	t.Run("a wrong revision, a missing anchor or a gate-less anchor changes nothing", func(t *testing.T) {
		run := fx.run(t, u, "awaiting_approval", 3, "")
		d3 := fx.deferItem(t, u, quietUUID(run), "decision", gateKey(run, 3), w)
		if n := markGate(run, gateKey(run, 3), 3); n != 0 { // no anchor at all
			t.Fatalf("no anchor: %d rows changed", n)
		}
		fx.anchor(t, run, "1.3", 2, "", "") // the anchor still shows revision 2
		if n := markGate(run, gateKey(run, 3), 3); n != 0 {
			t.Fatalf("anchor at revision 2: %d rows changed for revision 3", n)
		}
		// The parameters must name the row's own key: revision 2 params against the revision 3 key.
		if n := markGate(run, gateKey(run, 3), 2); n != 0 {
			t.Fatalf("a key and revision that disagree: %d rows changed", n)
		}
		if n := markGate(uuid.New(), gateKey(run, 3), 3); n != 0 {
			t.Fatalf("another run id: %d rows changed", n)
		}
		fx.exec(t, `UPDATE slack_run_messages SET gate_ts = NULL WHERE run_id = $1`, run)
		if n := markGate(run, gateKey(run, 3), 3); n != 0 {
			t.Fatalf("an anchor without a gate: %d rows changed", n)
		}
		if fx.state(t, d3.ID) != "pending" {
			t.Fatalf("state = %s", fx.state(t, d3.ID))
		}
		fx.exec(t, `UPDATE slack_run_messages SET gate_ts = '1.3', gate_revision = 3 WHERE run_id = $1`, run)
		if n := markGate(run, gateKey(run, 3), 3); n != 1 {
			t.Fatalf("the anchor now shows revision 3: %d rows changed", n)
		}
	})

	t.Run("a question anchors only with its id and a question ts", func(t *testing.T) {
		run := fx.run(t, u, "awaiting_input", 0, "q-1")
		key := "question:" + run.String() + ":q-1"
		d := fx.deferItem(t, u, quietUUID(run), "decision", key, w)
		mark := func(qid string) int64 {
			t.Helper()
			n, err := q.MarkSlackDecisionAnchored(fx.ctx, store.MarkSlackDecisionAnchoredParams{UserID: u, ItemKey: key, RunID: run, QuestionID: quietTxt(qid)})
			if err != nil {
				t.Fatalf("mark: %v", err)
			}
			return n
		}
		fx.anchor(t, run, "", 0, "q-1", "")
		if n := mark("q-1"); n != 0 {
			t.Fatalf("a question id without its ts: %d rows changed", n)
		}
		fx.exec(t, `UPDATE slack_run_messages SET question_ts = '2.0' WHERE run_id = $1`, run)
		if n := mark("q-2"); n != 0 {
			t.Fatalf("another question id: %d rows changed", n)
		}
		// Neither a gate revision nor a question id: nothing to compare.
		if n, err := q.MarkSlackDecisionAnchored(fx.ctx, store.MarkSlackDecisionAnchoredParams{UserID: u, ItemKey: key, RunID: run}); err != nil || n != 0 {
			t.Fatalf("no revision and no question: n=%d err=%v", n, err)
		}
		if n := mark("q-1"); n != 1 || fx.state(t, d.ID) != "anchored" {
			t.Fatalf("live question anchor: %d rows, state %s", n, fx.state(t, d.ID))
		}
	})

	t.Run("the gate and question arms are exclusive: passing both anchors nothing", func(t *testing.T) {
		run := fx.run(t, u, "awaiting_approval", 3, "")
		key := gateKey(run, 3)
		d := fx.deferItem(t, u, quietUUID(run), "decision", key, w)
		both := func() int64 {
			t.Helper()
			n, err := q.MarkSlackDecisionAnchored(fx.ctx, store.MarkSlackDecisionAnchoredParams{
				UserID: u, ItemKey: key, RunID: run, GateRevision: pgtype.Int8{Int64: 3, Valid: true}, QuestionID: quietTxt("q-1"),
			})
			if err != nil {
				t.Fatalf("mark: %v", err)
			}
			return n
		}
		// The gate key against an anchor that shows a LIVE QUESTION and no gate: the question arm must not carry a gate key.
		fx.anchor(t, run, "", 0, "q-1", "2.0")
		if n := both(); n != 0 || fx.state(t, d.ID) != "pending" {
			t.Fatalf("a gate key anchored off a live question: %d rows, state %s", n, fx.state(t, d.ID))
		}
		// Even with the gate live too, naming both anchors nothing; the gate alone anchors.
		fx.exec(t, `UPDATE slack_run_messages SET gate_ts = '1.3', gate_revision = 3 WHERE run_id = $1`, run)
		if n := both(); n != 0 || fx.state(t, d.ID) != "pending" {
			t.Fatalf("both arguments anchored: %d rows, state %s", n, fx.state(t, d.ID))
		}
		if n := markGate(run, key, 3); n != 1 || fx.state(t, d.ID) != "anchored" {
			t.Fatalf("the gate alone: %d rows, state %s", n, fx.state(t, d.ID))
		}
	})

	t.Run("a non-decision row is never anchored", func(t *testing.T) {
		run := fx.run(t, u, "awaiting_approval", 5, "")
		fx.anchor(t, run, "1.5", 5, "", "")
		key := gateKey(run, 5)
		if _, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, RunID: quietUUID(run), Class: "attention", ItemKey: key, Route: "quiet", Kind: "k", WindowEnd: quietTS(w)}); err != nil {
			t.Fatalf("defer: %v", err)
		}
		if n := markGate(run, key, 5); n != 0 {
			t.Fatalf("an attention row was anchored: %d", n)
		}
	})
}

func TestSlackQuietDecisionStaleLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	w := time.Now().Add(-time.Hour).Truncate(time.Minute)

	t.Run("MarkSlackDecisionStale", func(t *testing.T) {
		pending := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:x:1", w)
		other := fx.user(t)
		if n, err := q.MarkSlackDecisionStale(fx.ctx, store.MarkSlackDecisionStaleParams{ID: pending.ID, UserID: other}); err != nil || n != 0 {
			t.Fatalf("another owner: n=%d err=%v", n, err)
		}
		if n, err := q.MarkSlackDecisionStale(fx.ctx, store.MarkSlackDecisionStaleParams{ID: pending.ID, UserID: u}); err != nil || n != 1 {
			t.Fatalf("pending: n=%d err=%v", n, err)
		}
		if fx.state(t, pending.ID) != "stale" || !fx.consumed(t, pending.ID) || quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, pending.ID) {
			t.Fatalf("stale row: state=%s consumed=%v", fx.state(t, pending.ID), fx.consumed(t, pending.ID))
		}
		if n, _ := q.MarkSlackDecisionStale(fx.ctx, store.MarkSlackDecisionStaleParams{ID: pending.ID, UserID: u}); n != 0 {
			t.Fatalf("a stale row was changed again: %d", n)
		}
		// An anchored row keeps its state and gets summarized_at.
		anchored := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:y:1", w)
		fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now() WHERE id = $1`, anchored.ID)
		if n, err := q.MarkSlackDecisionStale(fx.ctx, store.MarkSlackDecisionStaleParams{ID: anchored.ID, UserID: u}); err != nil || n != 1 {
			t.Fatalf("anchored: n=%d err=%v", n, err)
		}
		if fx.state(t, anchored.ID) != "anchored" || !quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, anchored.ID) {
			t.Fatalf("anchored row after: state=%s", fx.state(t, anchored.ID))
		}
		// An informational row is not a decision.
		info := fx.deferItem(t, u, pgtype.UUID{}, "progress", "progress:z", w)
		if n, _ := q.MarkSlackDecisionStale(fx.ctx, store.MarkSlackDecisionStaleParams{ID: info.ID, UserID: u}); n != 0 || fx.consumed(t, info.ID) {
			t.Fatalf("an informational row was retired: n=%d", n)
		}
	})

	t.Run("MarkStaleSlackDecisions sweeps every owner", func(t *testing.T) {
		o := fx.user(t)
		defer1 := func(owner uuid.UUID, run pgtype.UUID, key string) uuid.UUID {
			return fx.deferItem(t, owner, run, "decision", key, w).ID
		}
		// 1. pending, live anchor shows the gate -> anchored.
		runShown := fx.run(t, o, "awaiting_approval", 2, "")
		fx.anchor(t, runShown, "1.1", 2, "", "")
		shown := defer1(o, quietUUID(runShown), fmt.Sprintf("gate:%s:2", runShown))
		// 2. pending, no anchor, the run left the gate -> stale.
		runGone := fx.run(t, o, "running", 2, "")
		gone := defer1(o, quietUUID(runGone), fmt.Sprintf("gate:%s:2", runGone))
		// 3. pending, no anchor, the run still awaits it -> stays pending.
		runWaiting := fx.run(t, o, "awaiting_approval", 4, "")
		waiting := defer1(o, quietUUID(runWaiting), fmt.Sprintf("gate:%s:4", runWaiting))
		// 4. pending revision 2 while the run is at revision 3, anchor shows revision 1 -> stale.
		runSuperseded := fx.run(t, o, "awaiting_approval", 3, "")
		fx.anchor(t, runSuperseded, "1.0", 1, "", "")
		superseded := defer1(o, quietUUID(runSuperseded), fmt.Sprintf("gate:%s:2", runSuperseded))
		// 5. pending, the run is gone -> stale.
		deletedRun := fx.run(t, o, "running", 0, "")
		orphan := defer1(o, quietUUID(deletedRun), fmt.Sprintf("gate:%s:1", deletedRun))
		fx.exec(t, `DELETE FROM runs WHERE id = $1`, deletedRun)
		// 6. a question that was answered (the run is running) -> stale; one still open -> pending.
		runAnswered := fx.run(t, o, "running", 0, "")
		answered := defer1(o, quietUUID(runAnswered), fmt.Sprintf("question:%s:q1", runAnswered))
		runAsking := fx.run(t, o, "awaiting_input", 0, "q9")
		asking := defer1(o, quietUUID(runAsking), fmt.Sprintf("question:%s:q9", runAsking))
		// 7. anchored, unsummarized: summarized once the run moved on, untouched while it awaits.
		runDone := fx.run(t, o, "running", 0, "")
		anchoredDone := defer1(o, quietUUID(runDone), fmt.Sprintf("gate:%s:1", runDone))
		runStill := fx.run(t, o, "awaiting_approval", 1, "")
		anchoredStill := defer1(o, quietUUID(runStill), fmt.Sprintf("gate:%s:1", runStill))
		fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now() WHERE id = ANY($1)`, []uuid.UUID{anchoredDone, anchoredStill})
		// 8. pending although a summary already listed it (its card post failed): swept like any pending row.
		runListedGone := fx.run(t, o, "running", 0, "")
		listedGone := defer1(o, quietUUID(runListedGone), fmt.Sprintf("gate:%s:1", runListedGone))
		runListedShown := fx.run(t, o, "awaiting_approval", 5, "")
		fx.anchor(t, runListedShown, "1.5", 5, "", "")
		listedShown := defer1(o, quietUUID(runListedShown), fmt.Sprintf("gate:%s:5", runListedShown))
		runListedWaiting := fx.run(t, o, "awaiting_approval", 6, "")
		listedWaiting := defer1(o, quietUUID(runListedWaiting), fmt.Sprintf("gate:%s:6", runListedWaiting))
		fx.exec(t, `UPDATE slack_deferred_items SET summarized_at = now() WHERE id = ANY($1)`, []uuid.UUID{listedGone, listedShown, listedWaiting})

		res, err := q.MarkStaleSlackDecisions(fx.ctx)
		if err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if res.Anchored != 2 || res.Stale != 5 || res.Summarized != 1 {
			t.Fatalf("sweep = %+v, want 2 anchored, 5 stale, 1 summarized", res)
		}
		for name, want := range map[string]struct {
			id    uuid.UUID
			state string
		}{
			"shown": {shown, "anchored"}, "gone": {gone, "stale"}, "waiting": {waiting, "pending"}, "superseded": {superseded, "stale"},
			"orphan": {orphan, "stale"}, "answered": {answered, "stale"}, "asking": {asking, "pending"},
			"anchoredDone": {anchoredDone, "anchored"}, "anchoredStill": {anchoredStill, "anchored"},
			"listedGone": {listedGone, "stale"}, "listedShown": {listedShown, "anchored"}, "listedWaiting": {listedWaiting, "pending"},
		} {
			if got := fx.state(t, want.id); got != want.state {
				t.Errorf("%s: state = %s, want %s", name, got, want.state)
			}
		}
		summarized := func(id uuid.UUID) bool {
			return quietScalar[bool](t, fx, `SELECT summarized_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, id)
		}
		if !summarized(anchoredDone) || summarized(anchoredStill) || summarized(waiting) {
			t.Errorf("summarized: done=%v still=%v waiting=%v", summarized(anchoredDone), summarized(anchoredStill), summarized(waiting))
		}
		for _, id := range []uuid.UUID{shown, gone, superseded, orphan, answered, listedGone, listedShown} {
			if !fx.consumed(t, id) {
				t.Errorf("row %s must be consumed", id)
			}
		}
		for _, id := range []uuid.UUID{waiting, asking, listedWaiting} {
			if fx.consumed(t, id) {
				t.Errorf("row %s must stay pending and unconsumed", id)
			}
		}
		// A second sweep has nothing left to do.
		if res, err = q.MarkStaleSlackDecisions(fx.ctx); err != nil || res.Anchored != 0 || res.Stale != 0 || res.Summarized != 0 {
			t.Fatalf("second sweep = %+v (%v)", res, err)
		}
	})
}

func TestSlackQuietPendingDecisionRetryLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	w := time.Now().Add(-time.Hour).Truncate(time.Minute)
	dec := func(owner uuid.UUID, key string) uuid.UUID {
		return fx.deferItem(t, owner, pgtype.UUID{}, "decision", key, w).ID
	}
	a, b, c := dec(u, "gate:a:1"), dec(u, "gate:b:1"), dec(u, "gate:c:1")
	fx.backdate(t, a, "created_at", 3*time.Minute)
	fx.backdate(t, b, "created_at", 2*time.Minute)
	fx.backdate(t, c, "created_at", time.Minute)

	// Undeliverable owners, non-pending rows and informational rows are never selected.
	for name, setup := range map[string]string{
		"notify off":  `UPDATE users SET slack_notify = false WHERE id = $1`,
		"unconfirmed": `UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`,
		"unresolved":  `UPDATE users SET slack_resolved_id = NULL WHERE id = $1`,
		"deactivated": `UPDATE users SET is_active = false WHERE id = $1`,
	} {
		o := fx.user(t)
		dec(o, "gate:"+name+":1")
		fx.exec(t, setup, o)
	}
	anchored := dec(u, "gate:anch:1")
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now() WHERE id = $1`, anchored)
	fx.deferItem(t, u, pgtype.UUID{}, "progress", "progress:x", w)

	// The rows come back in the update's order, not the selection's: compare each pass as a set.
	want := func(name string, got []store.ClaimPendingSlackDecisionsRow, expect ...uuid.UUID) {
		t.Helper()
		g := map[uuid.UUID]bool{}
		for _, r := range got {
			g[r.ID] = true
		}
		if len(got) != len(expect) || len(g) != len(expect) {
			t.Fatalf("%s: got %d rows, want %d", name, len(got), len(expect))
		}
		for _, id := range expect {
			if !g[id] {
				t.Fatalf("%s: row %s missing from %v", name, id, g)
			}
		}
	}

	// Rotation: oldest-created first while nothing was checked, then the unchecked before the checked.
	first, err := q.ClaimPendingSlackDecisions(fx.ctx, 2)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	want("first pass", first, a, b)
	second, _ := q.ClaimPendingSlackDecisions(fx.ctx, 2)
	want("second pass", second, c, a)
	third, _ := q.ClaimPendingSlackDecisions(fx.ctx, 3)
	want("third pass", third, b, c, a)
	// Selecting stamps only checked_at: no attempt, no failure.
	if !quietScalar[bool](t, fx, `SELECT checked_at IS NOT NULL AND attempts = 0 AND attempted_at IS NULL AND last_failed_at IS NULL AND first_failed_at IS NULL FROM slack_deferred_items WHERE id = $1`, a) {
		t.Fatal("a selection must stamp only checked_at")
	}
	for _, r := range first {
		if r.UserID != u || (r.ID == a && r.ItemKey != "gate:a:1") || (r.ID == b && r.ItemKey != "gate:b:1") {
			t.Fatalf("returned row = %+v", r)
		}
	}

	// Backoff on last_failed_at: least(2^(attempts-1), 15) minutes.
	if n, err := q.RecordSlackDeferredFailure(fx.ctx, []uuid.UUID{a, b, anchored}); err != nil || n != 2 {
		t.Fatalf("RecordSlackDeferredFailure = %d (%v), want 2 (the anchored row is spent)", n, err)
	}
	if !quietScalar[bool](t, fx, `SELECT attempts = 1 AND last_failed_at IS NOT NULL AND first_failed_at = last_failed_at FROM slack_deferred_items WHERE id = $1`, a) {
		t.Fatal("the failure stamp is wrong")
	}
	fx.exec(t, `UPDATE slack_deferred_items SET checked_at = NULL WHERE class = 'decision'`)
	got, _ := q.ClaimPendingSlackDecisions(fx.ctx, 10)
	want("fresh failures are backed off", got, c)

	fx.exec(t, `UPDATE slack_deferred_items SET last_failed_at = now() - interval '2 minutes' WHERE id = ANY($1)`, []uuid.UUID{a, b})
	fx.exec(t, `UPDATE slack_deferred_items SET checked_at = NULL WHERE class = 'decision'`)
	got, _ = q.ClaimPendingSlackDecisions(fx.ctx, 10)
	want("attempt 1 waits one minute", got, a, b, c)

	// Attempt 3 waits four minutes; attempt 6 is capped at 15.
	fx.exec(t, `UPDATE slack_deferred_items SET attempts = 3, last_failed_at = now() - interval '2 minutes' WHERE id = $1`, a)
	fx.exec(t, `UPDATE slack_deferred_items SET attempts = 9, last_failed_at = now() - interval '14 minutes' WHERE id = $1`, b)
	fx.exec(t, `UPDATE slack_deferred_items SET checked_at = NULL WHERE class = 'decision'`)
	got, _ = q.ClaimPendingSlackDecisions(fx.ctx, 10)
	want("backoff grows and caps", got, c)
	fx.exec(t, `UPDATE slack_deferred_items SET last_failed_at = now() - interval '5 minutes' WHERE id = $1`, a)
	fx.exec(t, `UPDATE slack_deferred_items SET last_failed_at = now() - interval '16 minutes' WHERE id = $1`, b)
	fx.exec(t, `UPDATE slack_deferred_items SET checked_at = NULL WHERE class = 'decision'`)
	got, _ = q.ClaimPendingSlackDecisions(fx.ctx, 10)
	want("backoff elapsed", got, a, b, c)
}

// flush_slot_end is the owner's flush slot when that flush is due and claimable now, so the retry
// pass yields a decision only to a flush that will attempt it.
func TestSlackQuietPendingDecisionFlushSlotEndLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	past := time.Now().Add(-24 * time.Hour).Truncate(time.Minute)
	gate := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:fs:1", past).ID
	slotEnd := func(name string) pgtype.Timestamptz {
		t.Helper()
		fx.exec(t, `UPDATE slack_deferred_items SET checked_at = NULL WHERE class = 'decision'`)
		got, err := q.ClaimPendingSlackDecisions(fx.ctx, 10)
		if err != nil || len(got) != 1 || got[0].ID != gate {
			t.Fatalf("%s: claim = %+v (%v), want the gate alone", name, got, err)
		}
		return got[0].FlushSlotEnd
	}
	if got := slotEnd("only the overdue gate"); !got.Valid || !got.Time.Equal(past) {
		t.Fatalf("flush_slot_end = %+v, want the gate's window end %v", got, past)
	}

	// A newer quiet row whose window ends later holds the flush slot open: no due flush.
	later := fx.deferItem(t, u, pgtype.UUID{}, "progress", "progress:fs", time.Now().Add(12*time.Hour)).ID
	if got := slotEnd("a later window end is outstanding"); got.Valid {
		t.Fatalf("flush_slot_end = %+v, want NULL while a later window is outstanding", got)
	}
	// Consumed, overflow and other owners' rows do not hold it.
	fx.exec(t, `UPDATE slack_deferred_items SET consumed_at = now() WHERE id = $1`, later)
	fx.deferItem(t, u, pgtype.UUID{}, "overflow", "overflow:quiet", time.Now().Add(12*time.Hour))
	fx.deferItem(t, fx.user(t), pgtype.UUID{}, "progress", "progress:other", time.Now().Add(12*time.Hour))
	if got := slotEnd("overflow and another owner's rows"); !got.Valid || !got.Time.Equal(past) {
		t.Fatalf("flush_slot_end = %+v, want %v", got, past)
	}

	// A slot already claimed (in flight or final) is not claimable: no due flush will attempt the gate.
	fx.claim(t, u, past.UTC().Format("2006-01-02T15:04:05Z"), past)
	if got := slotEnd("the slot is claimed"); got.Valid {
		t.Fatalf("flush_slot_end = %+v, want NULL for a claimed slot", got)
	}
}

func TestSlackQuietDecisionAttemptedLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	d := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:att:1", time.Now().Add(-time.Hour)).ID

	first, err := q.SetSlackDecisionAttempted(fx.ctx, store.SetSlackDecisionAttemptedParams{ID: d, UserID: u})
	if err != nil || first.PreviousAttemptedAt.Valid || !first.AttemptedAt.Valid {
		t.Fatalf("first attempt = %+v (%v), want no previous value", first, err)
	}
	// Another owner, or a non-pending row, has no attempt to stamp.
	if _, err := q.SetSlackDecisionAttempted(fx.ctx, store.SetSlackDecisionAttemptedParams{ID: d, UserID: fx.user(t)}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another owner: want pgx.ErrNoRows, got %v", err)
	}
	// A refused re-post restores the previous (NULL) value, fenced on the stamp it wrote.
	if n, err := q.RestoreSlackDecisionAttempted(fx.ctx, store.RestoreSlackDecisionAttemptedParams{ID: d, UserID: u, Stamped: quietTS(first.AttemptedAt.Time.Add(time.Second))}); err != nil || n != 0 {
		t.Fatalf("restore with another stamp: n=%d err=%v", n, err)
	}
	if n, err := q.RestoreSlackDecisionAttempted(fx.ctx, store.RestoreSlackDecisionAttemptedParams{ID: d, UserID: u, Stamped: first.AttemptedAt, Previous: first.PreviousAttemptedAt}); err != nil || n != 1 {
		t.Fatalf("restore: n=%d err=%v", n, err)
	}
	if quietScalar[bool](t, fx, `SELECT attempted_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, d) {
		t.Fatal("restore did not put NULL back")
	}
	// With an earlier attempt on record, Set returns it and restore puts it back.
	earlier := time.Now().Add(-2 * time.Hour).Truncate(time.Microsecond)
	fx.exec(t, `UPDATE slack_deferred_items SET attempted_at = $2 WHERE id = $1`, d, earlier)
	again, err := q.SetSlackDecisionAttempted(fx.ctx, store.SetSlackDecisionAttemptedParams{ID: d, UserID: u})
	if err != nil || !again.PreviousAttemptedAt.Time.Equal(earlier) {
		t.Fatalf("second attempt = %+v (%v), want previous %s", again, err, earlier)
	}
	if n, err := q.RestoreSlackDecisionAttempted(fx.ctx, store.RestoreSlackDecisionAttemptedParams{ID: d, UserID: u, Stamped: again.AttemptedAt, Previous: again.PreviousAttemptedAt}); err != nil || n != 1 {
		t.Fatalf("restore previous: n=%d err=%v", n, err)
	}
	if got := quietScalar[time.Time](t, fx, `SELECT attempted_at FROM slack_deferred_items WHERE id = $1`, d); !got.Equal(earlier) {
		t.Fatalf("attempted_at = %s, want %s", got, earlier)
	}
	// A retry attempt re-checks the failure backoff the selection checked (a failure recorded since
	// the selection); a flush attempt keeps its per-slot attempt regardless.
	fx.exec(t, `UPDATE slack_deferred_items SET attempts = 1, last_failed_at = now() WHERE id = $1`, d)
	if _, err := q.SetSlackDecisionAttempted(fx.ctx, store.SetSlackDecisionAttemptedParams{ID: d, UserID: u, Retry: true}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("retry inside the backoff: want pgx.ErrNoRows, got %v", err)
	}
	if _, err := q.SetSlackDecisionAttempted(fx.ctx, store.SetSlackDecisionAttemptedParams{ID: d, UserID: u}); err != nil {
		t.Fatalf("flush attempt inside the backoff: %v", err)
	}
	fx.exec(t, `UPDATE slack_deferred_items SET last_failed_at = now() - interval '2 minutes' WHERE id = $1`, d)
	if _, err := q.SetSlackDecisionAttempted(fx.ctx, store.SetSlackDecisionAttemptedParams{ID: d, UserID: u, Retry: true}); err != nil {
		t.Fatalf("retry after the backoff: %v", err)
	}
	// An anchored row has no re-post to attempt.
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now() WHERE id = $1`, d)
	if _, err := q.SetSlackDecisionAttempted(fx.ctx, store.SetSlackDecisionAttemptedParams{ID: d, UserID: u}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("anchored row: want pgx.ErrNoRows, got %v", err)
	}
}

func TestSlackQuietFlushCandidatesLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w1 := time.Now().Add(-5 * time.Hour).Truncate(time.Minute)
	w2 := w1.Add(3 * time.Hour)
	future := time.Now().Add(2 * time.Hour).Truncate(time.Minute)

	candidates := func() map[uuid.UUID]store.ClaimSlackFlushCandidatesRow {
		t.Helper()
		rows, err := q.ClaimSlackFlushCandidates(fx.ctx, 1000)
		if err != nil {
			t.Fatalf("ClaimSlackFlushCandidates: %v", err)
		}
		m := map[uuid.UUID]store.ClaimSlackFlushCandidatesRow{}
		for _, r := range rows {
			m[r.UserID] = r
		}
		return m
	}

	// (a) informational rows: the slot is the latest window_end, as UTC RFC3339 text and a timestamptz.
	a := fx.user(t)
	fx.deferItem(t, a, pgtype.UUID{}, "outcome", "terminal:1", w1)
	fx.deferItem(t, a, pgtype.UUID{}, "health", "health:1:x", w2)
	// A window still open: not due yet.
	notDue := fx.user(t)
	fx.deferItem(t, notDue, pgtype.UUID{}, "outcome", "terminal:1", future)
	// A decision pending in a window that ended: (b) on its own.
	pend := fx.user(t)
	fx.deferItem(t, pend, pgtype.UUID{}, "decision", "gate:p:1", w1)
	// Anchored and unsummarized while the run still awaits the gate: candidate; once resolved: not.
	runAwait := fx.run(t, fx.user(t), "awaiting_approval", 1, "")
	awaitOwner := quietScalar[uuid.UUID](t, fx, `SELECT user_id FROM runs WHERE id = $1`, runAwait)
	anchoredAwait := fx.deferItem(t, awaitOwner, quietUUID(runAwait), "decision", fmt.Sprintf("gate:%s:1", runAwait), w1).ID
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now() WHERE id = $1`, anchoredAwait)
	runDone := fx.run(t, fx.user(t), "running", 1, "")
	doneOwner := quietScalar[uuid.UUID](t, fx, `SELECT user_id FROM runs WHERE id = $1`, runDone)
	anchoredDone := fx.deferItem(t, doneOwner, quietUUID(runDone), "decision", fmt.Sprintf("gate:%s:1", runDone), w1).ID
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now() WHERE id = $1`, anchoredDone)
	// Anchored and already summarized, a stale decision, overflow-only, an owned row and a consumed row: none count.
	summarized := fx.user(t)
	sd := fx.deferItem(t, summarized, pgtype.UUID{}, "decision", "gate:s:1", w1).ID
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now(), summarized_at = now() WHERE id = $1`, sd)
	stale := fx.user(t)
	st := fx.deferItem(t, stale, pgtype.UUID{}, "decision", "gate:t:1", w1).ID
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'stale', consumed_at = now() WHERE id = $1`, st)
	overflowOnly := fx.user(t)
	fx.exec(t, `INSERT INTO slack_deferred_items (user_id, class, item_key, route, kind, folded) VALUES ($1, 'overflow', 'overflow:quiet', 'quiet', 'overflow', 9)`, overflowOnly)
	owned := fx.user(t)
	ow := fx.deferItem(t, owned, pgtype.UUID{}, "outcome", "terminal:o", w1).ID
	ownedClaim := fx.claim(t, owned, "elsewhere", w1)
	if len(ownedClaim.OwnedIds) != 1 || ownedClaim.OwnedIds[0] != ow {
		t.Fatalf("setup claim = %+v", ownedClaim)
	}
	spent := fx.user(t)
	fx.exec(t, `UPDATE slack_deferred_items SET consumed_at = now() WHERE id = $1`, fx.deferItem(t, spent, pgtype.UUID{}, "outcome", "terminal:c", w1).ID)
	digestOnly := fx.user(t)
	if _, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: digestOnly, Class: "automation", ItemKey: "notif:d", Route: "digest", Kind: "k", WindowEnd: quietTS(w1)}); err != nil {
		t.Fatalf("digest row: %v", err)
	}
	// Undeliverable owner.
	undeliverable := fx.user(t)
	fx.deferItem(t, undeliverable, pgtype.UUID{}, "outcome", "terminal:u", w1)
	fx.exec(t, `UPDATE users SET slack_notify = false WHERE id = $1`, undeliverable)

	got := candidates()
	for name, want := range map[string]bool{
		"a": true, "notDue": false, "pend": true, "anchoredAwait": true, "anchoredDone": false, "summarized": false, "stale": false,
		"overflowOnly": false, "owned": false, "spent": false, "digestOnly": false, "undeliverable": false,
	} {
		owner := map[string]uuid.UUID{
			"a": a, "notDue": notDue, "pend": pend, "anchoredAwait": awaitOwner, "anchoredDone": doneOwner, "summarized": summarized, "stale": stale,
			"overflowOnly": overflowOnly, "owned": owned, "spent": spent, "digestOnly": digestOnly, "undeliverable": undeliverable,
		}[name]
		if _, ok := got[owner]; ok != want {
			t.Errorf("%s: candidate=%v, want %v", name, ok, want)
		}
	}
	if r := got[a]; r.Slot != quietSlotText(w2) || !r.SlotEnd.Time.Equal(w2) {
		t.Errorf("slot of a = %q / %s, want %s (the latest window_end)", r.Slot, r.SlotEnd.Time, quietSlotText(w2))
	}
	if r := got[pend]; r.Slot != quietSlotText(w1) {
		t.Errorf("slot of a decision-only owner = %q, want %s", r.Slot, quietSlotText(w1))
	}
	// A window end with a sub-second part still compares <= the slot_end it produces.
	frac := fx.user(t)
	fracEnd := w1.Add(500 * time.Millisecond)
	fx.deferItem(t, frac, pgtype.UUID{}, "outcome", "terminal:f", fracEnd)
	if r := candidates()[frac]; r.Slot != quietSlotText(w1.Add(time.Second)) || r.SlotEnd.Time.Before(fracEnd) {
		t.Errorf("fractional window slot = %q / %s", r.Slot, r.SlotEnd.Time)
	}

	// Selection stamps checked_at on the candidates' rows, not on the others.
	if !quietScalar[bool](t, fx, `SELECT count(*) FILTER (WHERE checked_at IS NULL) = 0 FROM slack_deferred_items WHERE user_id = $1`, a) {
		t.Error("a candidate's rows were not stamped")
	}
	if quietScalar[bool](t, fx, `SELECT checked_at IS NOT NULL FROM slack_deferred_items WHERE user_id = $1`, notDue) {
		t.Error("a non-candidate was stamped")
	}
	// A resolved anchored decision does not re-trigger a flush, once its run moved on.
	fx.exec(t, `UPDATE runs SET status = 'running' WHERE id = $1`, runAwait)
	if _, ok := candidates()[awaitOwner]; ok {
		t.Error("an anchored decision whose run moved on made its owner a candidate")
	}

	// Slot claimability: final, in-flight and exhausted slots are skipped, a retryable one is not.
	slotOf := func(owner uuid.UUID) string { return quietSlotText(w2) }
	fx.exec(t, `INSERT INTO slack_scheduled_sends (user_id, kind, slot, state, attempts, owner_instance) VALUES ($1, 'quiet_flush', $2, 'posted', 1, $3)`, a, slotOf(a), fx.boot)
	if _, ok := candidates()[a]; ok {
		t.Error("an owner whose slot is posted was a candidate")
	}
	for _, c := range []struct {
		state    string
		attempts int
		want     bool
	}{
		{"ambiguous", 1, false}, {"skipped_empty", 1, false}, {"skipped_late", 1, false}, {"claimed", 1, false}, {"sending", 1, false},
		{"failed_definite", 3, false}, {"failed_definite", 1, true}, {"failed_definite", 2, true},
	} {
		fx.exec(t, `UPDATE slack_scheduled_sends SET state = $2, attempts = $3 WHERE user_id = $1`, a, c.state, c.attempts)
		if _, ok := candidates()[a]; ok != c.want {
			t.Errorf("slot in %s/%d: candidate=%v, want %v", c.state, c.attempts, ok, c.want)
		}
	}
	// Rows of a LATER window carry a later slot: the owner is a candidate again for it.
	fx.exec(t, `UPDATE slack_scheduled_sends SET state = 'posted', attempts = 1 WHERE user_id = $1`, a)
	w3 := w2.Add(time.Hour)
	fx.deferItem(t, a, pgtype.UUID{}, "outcome", "terminal:3", w3)
	if r, ok := candidates()[a]; !ok || r.Slot != quietSlotText(w3) {
		t.Errorf("after a later window: %+v candidate=%v, want slot %s", r, ok, quietSlotText(w3))
	}

	// The limit holds and unchecked owners come first.
	fx.exec(t, `UPDATE slack_deferred_items SET checked_at = now() WHERE class <> 'overflow'`)
	late := fx.user(t)
	fx.deferItem(t, late, pgtype.UUID{}, "outcome", "terminal:late", w1) // never checked: sorts first
	rows, err := q.ClaimSlackFlushCandidates(fx.ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].UserID != late {
		t.Fatalf("limit 1 = %+v (%v), want the never-checked owner %s", rows, err, late)
	}
}

// A row another transaction holds FOR UPDATE must not stall the claim: the owner is still returned,
// the held row keeps its rotation stamp, and its siblings are stamped.
func TestSlackQuietFlushCandidatesSkipHeldRowsLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w := time.Now().Add(-2 * time.Hour).Truncate(time.Minute)
	u := fx.user(t)
	held := fx.deferItem(t, u, pgtype.UUID{}, "outcome", "terminal:held", w).ID
	sibA := fx.deferItem(t, u, pgtype.UUID{}, "health", "health:a:x", w).ID
	sibB := fx.deferItem(t, u, pgtype.UUID{}, "progress", "progress:b", w).ID
	checked := func(id uuid.UUID) bool {
		return quietScalar[bool](t, fx, `SELECT checked_at IS NOT NULL FROM slack_deferred_items WHERE id = $1`, id)
	}

	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(fx.ctx) }()
	var lockedID uuid.UUID
	if err := tx.QueryRow(fx.ctx, `SELECT id FROM slack_deferred_items WHERE id = $1 FOR UPDATE`, held).Scan(&lockedID); err != nil {
		t.Fatalf("hold the row: %v", err)
	}

	// A short deadline: a claim that waited for the held row would run out of it.
	ctx, cancel := context.WithTimeout(fx.ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	rows, err := q.ClaimSlackFlushCandidates(ctx, 1000)
	if err != nil {
		t.Fatalf("ClaimSlackFlushCandidates with a row held by another transaction: %v (after %s)", err, time.Since(start))
	}
	found := false
	for _, r := range rows {
		found = found || r.UserID == u
	}
	if !found {
		t.Fatalf("the owner with a held row was not returned: %+v", rows)
	}
	if checked(held) {
		t.Error("the held row was stamped (the claim waited for or overrode another transaction's lock)")
	}
	if !checked(sibA) || !checked(sibB) {
		t.Errorf("siblings stamped = %v, %v, want both stamped", checked(sibA), checked(sibB))
	}

	// Once the other transaction lets go, the next claim stamps the row too.
	if err := tx.Rollback(fx.ctx); err != nil {
		t.Fatalf("release the row: %v", err)
	}
	if _, err := q.ClaimSlackFlushCandidates(fx.ctx, 1000); err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if !checked(held) {
		t.Error("the released row was never stamped")
	}
}

func TestSlackQuietSummaryDecisionsLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	u := fx.user(t)
	w := time.Now().Add(-3 * time.Hour).Truncate(time.Minute)
	pending := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:l:1", w).ID
	later := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:l:2", w.Add(time.Hour)).ID
	anchored := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:l:3", w).ID
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now() WHERE id = $1`, anchored)
	summarized := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:l:4", w).ID
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', consumed_at = now(), summarized_at = now() WHERE id = $1`, summarized)
	stale := fx.deferItem(t, u, pgtype.UUID{}, "decision", "gate:l:5", w).ID
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'stale', consumed_at = now() WHERE id = $1`, stale)
	// A decision on the digest route is not a quiet summary line.
	if _, err := q.DeferSlackItem(fx.ctx, store.DeferSlackItemParams{UserID: u, Class: "decision", ItemKey: "gate:l:6", Route: "digest", Kind: "k", WindowEnd: quietTS(w)}); err != nil {
		t.Fatalf("a decision row on the digest route: %v", err)
	}
	rows, err := q.ListSlackSummaryDecisions(fx.ctx, store.ListSlackSummaryDecisionsParams{UserID: u, SlotEnd: quietTS(w)})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[uuid.UUID]bool{}
	for _, r := range rows {
		got[r.ID] = true
	}
	if len(rows) != 2 || !got[pending] || !got[anchored] {
		t.Fatalf("listed %d rows %v, want the pending and the anchored-unsummarized decision of this slot", len(rows), got)
	}
	rows, err = q.ListSlackSummaryDecisions(fx.ctx, store.ListSlackSummaryDecisionsParams{UserID: u, SlotEnd: quietTS(w.Add(time.Hour))})
	if err != nil {
		t.Fatalf("list with the later slot: %v", err)
	}
	got = map[uuid.UUID]bool{}
	for _, r := range rows {
		got[r.ID] = true
	}
	if len(rows) != 3 || !got[pending] || !got[later] || !got[anchored] {
		t.Fatalf("with the later slot: listed %d rows %v, want exactly the pending, later and anchored-unsummarized decisions", len(rows), got)
	}
	rows, err = q.ListSlackSummaryDecisions(fx.ctx, store.ListSlackSummaryDecisionsParams{UserID: fx.user(t), SlotEnd: quietTS(w.Add(time.Hour))})
	if err != nil {
		t.Fatalf("list another owner's decisions: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("another owner's decisions were listed: %d", len(rows))
	}
}

func TestSlackQuietRetentionLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	q := fx.q
	w := time.Now().Add(-10 * 24 * time.Hour)
	deliverable, undeliverable := fx.user(t), fx.user(t)
	fx.exec(t, `UPDATE users SET slack_notify = false WHERE id = $1`, undeliverable)
	old := 8 * 24 * time.Hour
	fresh := 6 * 24 * time.Hour

	item := func(owner uuid.UUID, class, key string, created time.Duration) uuid.UUID {
		id := fx.deferItem(t, owner, pgtype.UUID{}, class, key, w).ID
		fx.backdate(t, id, "created_at", created)
		return id
	}
	consume := func(id uuid.UUID, age time.Duration) {
		fx.exec(t, `UPDATE slack_deferred_items SET consumed_at = now() - make_interval(secs => $2) WHERE id = $1`, id, age.Seconds())
	}

	// Unconsumed rows.
	undelOld := item(undeliverable, "outcome", "terminal:1", old)     // deleted: owner undeliverable, > 7 days
	undelFresh := item(undeliverable, "outcome", "terminal:2", fresh) // kept: not old enough
	delivOld := item(deliverable, "outcome", "terminal:3", old)       // kept: deliverable owner, never failed
	failedOld := item(deliverable, "health", "health:1:x", fresh)     // deleted: first_failed_at > 7 days
	fx.exec(t, `UPDATE slack_deferred_items SET first_failed_at = now() - interval '8 days' WHERE id = $1`, failedOld)
	failedFresh := item(deliverable, "health", "health:2:x", fresh) // kept: failed 6 days ago
	fx.exec(t, `UPDATE slack_deferred_items SET first_failed_at = now() - interval '6 days' WHERE id = $1`, failedFresh)
	undelPending := item(undeliverable, "decision", "gate:u:1", old) // kept: pending decisions are never deleted
	delivPending := item(deliverable, "decision", "gate:d:1", old)
	// An owned row of an undeliverable owner past 7 days is untouched while the send owns it.
	ownedOld := item(undeliverable, "outcome", "terminal:owned", old)
	fx.exec(t, `INSERT INTO slack_scheduled_sends (id, user_id, kind, slot, state, owner_instance) VALUES ($1, $2, 'quiet_flush', 'ret', 'sending', $3)`, uuid.New(), undeliverable, fx.boot)
	sendID := quietScalar[uuid.UUID](t, fx, `SELECT id FROM slack_scheduled_sends WHERE user_id = $1`, undeliverable)
	fx.exec(t, `UPDATE slack_deferred_items SET summary_claim_id = $2 WHERE id = $1`, ownedOld, sendID)
	ownedFailed := item(deliverable, "outcome", "terminal:ownedfail", old)
	fx.exec(t, `INSERT INTO slack_scheduled_sends (id, user_id, kind, slot, state, owner_instance) VALUES ($1, $2, 'quiet_flush', 'ret', 'sending', $3)`, uuid.New(), deliverable, fx.boot)
	deliverableSend := quietScalar[uuid.UUID](t, fx, `SELECT id FROM slack_scheduled_sends WHERE user_id = $1`, deliverable)
	fx.exec(t, `UPDATE slack_deferred_items SET summary_claim_id = $2, first_failed_at = now() - interval '9 days' WHERE id = $1`, ownedFailed, deliverableSend)

	// Consumed rows.
	consumedOld := item(deliverable, "outcome", "terminal:4", 9*24*time.Hour)
	consume(consumedOld, old) // deleted
	consumedFresh := item(deliverable, "outcome", "terminal:5", 9*24*time.Hour)
	consume(consumedFresh, fresh) // kept
	staleOld := item(deliverable, "decision", "gate:s:1", 9*24*time.Hour)
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'stale' WHERE id = $1`, staleOld)
	consume(staleOld, old) // deleted
	anchoredUnsummDeliv := item(deliverable, "decision", "gate:a:1", 9*24*time.Hour)
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored' WHERE id = $1`, anchoredUnsummDeliv)
	consume(anchoredUnsummDeliv, old) // kept: a summary may still list it
	anchoredUnsummUndel := item(undeliverable, "decision", "gate:a:2", 9*24*time.Hour)
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored' WHERE id = $1`, anchoredUnsummUndel)
	consume(anchoredUnsummUndel, old) // deleted: its owner cannot be messaged
	anchoredSumm := item(deliverable, "decision", "gate:a:3", 9*24*time.Hour)
	fx.exec(t, `UPDATE slack_deferred_items SET decision_state = 'anchored', summarized_at = now() WHERE id = $1`, anchoredSumm)
	consume(anchoredSumm, old) // deleted

	// Deletes happen in bounded batches.
	if n, err := q.DeleteExpiredSlackDeferredItems(fx.ctx, store.DeleteExpiredSlackDeferredItemsParams{IncludeOverflow: true, Lim: 1}); err != nil || n != 1 {
		t.Fatalf("batch of one: n=%d err=%v", n, err)
	}
	if n, err := q.DeleteExpiredSlackDeferredItems(fx.ctx, store.DeleteExpiredSlackDeferredItemsParams{IncludeOverflow: true, Lim: 100}); err != nil || n != 1 {
		t.Fatalf("expired: n=%d err=%v, want the second of the two expired rows", n, err)
	}
	if n, err := q.DeleteConsumedSlackDeferredItems(fx.ctx, 100); err != nil || n != 4 {
		t.Fatalf("consumed: n=%d err=%v, want 4", n, err)
	}
	for name, want := range map[string]struct {
		id   uuid.UUID
		kept bool
	}{
		"undeliverable owner > 7 days": {undelOld, false}, "undeliverable owner < 7 days": {undelFresh, true},
		"deliverable owner > 7 days, never failed": {delivOld, true}, "first failure > 7 days": {failedOld, false},
		"first failure < 7 days": {failedFresh, true}, "pending decision, undeliverable owner": {undelPending, true},
		"pending decision, deliverable owner": {delivPending, true}, "owned row of an undeliverable owner": {ownedOld, true},
		"owned row past its failure expiry": {ownedFailed, true}, "consumed > 7 days": {consumedOld, false}, "consumed < 7 days": {consumedFresh, true},
		"stale decision > 7 days": {staleOld, false}, "anchored unsummarized, deliverable": {anchoredUnsummDeliv, true},
		"anchored unsummarized, undeliverable": {anchoredUnsummUndel, false}, "anchored summarized": {anchoredSumm, false},
	} {
		if got := fx.exists(t, want.id); got != want.kept {
			t.Errorf("%s: kept=%v, want %v", name, got, want.kept)
		}
	}
	// Nothing left to delete.
	if n, err := q.DeleteExpiredSlackDeferredItems(fx.ctx, store.DeleteExpiredSlackDeferredItemsParams{IncludeOverflow: true, Lim: 100}); err != nil || n != 0 {
		t.Errorf("second expired pass: n=%d err=%v", n, err)
	}
	if n, err := q.DeleteConsumedSlackDeferredItems(fx.ctx, 100); err != nil || n != 0 {
		t.Errorf("second consumed pass: n=%d err=%v", n, err)
	}
	// When the claim ends the released row is deleted like any other expired row.
	fx.exec(t, `UPDATE slack_deferred_items SET summary_claim_id = NULL WHERE id = $1`, ownedOld)
	if n, _ := q.DeleteExpiredSlackDeferredItems(fx.ctx, store.DeleteExpiredSlackDeferredItemsParams{IncludeOverflow: true, Lim: 100}); n != 1 || fx.exists(t, ownedOld) {
		t.Errorf("a released expired row was not deleted (n=%d)", n)
	}
}

// The title a summary prints for a deferred notification: the stored render's title alone, owner
// scoped, empty when the notification carries no stored render, no row once it was pruned. The
// payload and the render's body never leave the statement.
func TestSlackQuietSummaryNotificationTitleLiveDB(t *testing.T) {
	fx := newQuietFx(t)
	u, other := fx.user(t), fx.user(t)
	title := func(owner, id uuid.UUID) (string, error) {
		return fx.q.GetSlackSummaryNotificationTitle(fx.ctx, store.GetSlackSummaryNotificationTitleParams{ID: id, UserID: owner})
	}

	withRender, plain := uuid.New(), uuid.New()
	fx.exec(t, `INSERT INTO notifications (id, user_id, kind, payload, slack_render) VALUES ($1, $2, 'schedule_error', '{"secret":"payload text"}'::jsonb,
		'{"title":"Nightly sync failed","body":"body text","link":"https://example.test","link_label":"","emoji":"","facts":[]}'::jsonb)`, withRender, u)
	fx.exec(t, `INSERT INTO notifications (id, user_id, kind, payload) VALUES ($1, $2, 'schedule_error', '{"secret":"payload text"}'::jsonb)`, plain, u)

	if got, err := title(u, withRender); err != nil || got != "Nightly sync failed" {
		t.Fatalf("a stored render: %q (%v), want its title and nothing of the body or the payload", got, err)
	}
	if got, err := title(u, plain); err != nil || got != "" {
		t.Fatalf("a notification with no stored render: %q (%v), want an empty title", got, err)
	}
	if got, err := title(other, withRender); !errors.Is(err, pgx.ErrNoRows) || got != "" {
		t.Fatalf("another owner's notification: %q (%v), want no row", got, err)
	}
	if got, err := title(u, uuid.New()); !errors.Is(err, pgx.ErrNoRows) || got != "" {
		t.Fatalf("a pruned notification: %q (%v), want no row", got, err)
	}
}
