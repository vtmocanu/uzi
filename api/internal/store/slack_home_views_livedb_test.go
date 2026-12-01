package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PRD #4848: the Slack App Home ledger (slack_home_views) and its fence. These run against a real
// Postgres: the fence is one statement whose behaviour is its snapshot, locks and constraints, which
// no fake reproduces. Every test uses fresh ids (users, Slack ids, install keys) and deletes its own
// rows, so the shared test database is left as found.

// slackHomeSendWindow is the W the tests pass as @send_window_seconds. It is long enough that no
// test reaches the end of a window by waiting: a test that needs a window to have passed moves
// latest_send_at in SQL instead (see TestSlackHomeWindowRemainingAndReadAtLiveDB).
const slackHomeSendWindow = 60 * time.Second

type slackHomeFx struct {
	t    *testing.T
	ctx  context.Context
	dsn  string
	pool *pgxpool.Pool
	q    *Queries
}

func openSlackHomeLiveDB(t *testing.T) *slackHomeFx {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}
	if err := Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return &slackHomeFx{t: t, ctx: ctx, dsn: dsn, pool: pool, q: New(pool)}
}

// with rebinds the fixture to a subtest, so its cleanups and failures belong to that subtest.
func (f *slackHomeFx) with(t *testing.T) *slackHomeFx {
	c := *f
	c.t = t
	return &c
}

func (f *slackHomeFx) exec(sql string, args ...any) int64 {
	f.t.Helper()
	return raExec(f.ctx, f.t, f.pool, sql, args...)
}

// install returns a fresh install key; its ledger rows are deleted when the test ends.
func (f *slackHomeFx) install() string {
	f.t.Helper()
	key := "E0|T" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:10] + "|A0"
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM slack_home_views WHERE install_key = $1`, key)
	})
	return key
}

func slackHomeRandomSlackID() string {
	return "UH" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:12]
}

// user inserts a user and, when linked, a confirmed link to a fresh Slack id (returned either way).
func (f *slackHomeFx) user(linked bool) (uuid.UUID, string) {
	f.t.Helper()
	id := uuid.New()
	slack := slackHomeRandomSlackID()
	if linked {
		f.exec(`INSERT INTO users (id, email, password_hash, slack_resolved_id, slack_link_confirmed_at)
		        VALUES ($1, $2, 'x', $3, clock_timestamp())`, id, "sh-"+id.String()+"@e2e", slack)
	} else {
		f.exec(`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, id, "sh-"+id.String()+"@e2e")
	}
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id)
	})
	return id, slack
}

// linkUser points the user's confirmed link at the Slack id, releasing it from whoever held it.
func (f *slackHomeFx) linkUser(user uuid.UUID, slack string) {
	f.t.Helper()
	f.exec(`UPDATE users SET slack_resolved_id = NULL, slack_link_confirmed_at = NULL WHERE slack_resolved_id = $1`, slack)
	f.exec(`UPDATE users SET slack_resolved_id = $2, slack_link_confirmed_at = clock_timestamp() WHERE id = $1`, user, slack)
}

// generation reads the link generation the way the publisher does: from the current confirmed link.
func (f *slackHomeFx) generation(slack string) (uuid.UUID, string) {
	f.t.Helper()
	r, err := f.q.ResolveSlackHomeLink(f.ctx, slack)
	if err != nil {
		f.t.Fatalf("ResolveSlackHomeLink(%s): %v", slack, err)
	}
	return r.UserID, r.LinkGeneration
}

func (f *slackHomeFx) fence(install, slack string, user uuid.UUID, gen string) (int64, error) {
	return f.q.UpsertSlackHomeViewPopulated(f.ctx, UpsertSlackHomeViewPopulatedParams{
		InstallKey: install, SlackUserID: slack, UserID: user, LinkGeneration: gen,
		SendWindowSeconds: slackHomeSendWindow.Seconds(),
	})
}

func (f *slackHomeFx) mustFence(install, slack string, user uuid.UUID, gen string) int64 {
	f.t.Helper()
	seq, err := f.fence(install, slack, user, gen)
	if err != nil {
		f.t.Fatalf("fence(%s): %v", slack, err)
	}
	return seq
}

func (f *slackHomeFx) wantNoFence(install, slack string, user uuid.UUID, gen string, why string) {
	f.t.Helper()
	seq, err := f.fence(install, slack, user, gen)
	if !errors.Is(err, pgx.ErrNoRows) {
		f.t.Fatalf("%s: fence returned seq=%d err=%v, want pgx.ErrNoRows", why, seq, err)
	}
}

func (f *slackHomeFx) view(install, slack string) GetSlackHomeViewRow {
	f.t.Helper()
	v, err := f.q.GetSlackHomeView(f.ctx, GetSlackHomeViewParams{InstallKey: install, SlackUserID: slack})
	if err != nil {
		f.t.Fatalf("GetSlackHomeView(%s): %v", slack, err)
	}
	return v
}

func (f *slackHomeFx) wantNoView(install, slack string) {
	f.t.Helper()
	if _, err := f.q.GetSlackHomeView(f.ctx, GetSlackHomeViewParams{InstallKey: install, SlackUserID: slack}); !errors.Is(err, pgx.ErrNoRows) {
		f.t.Fatalf("GetSlackHomeView(%s) err = %v, want pgx.ErrNoRows (no ledger row)", slack, err)
	}
}

func (f *slackHomeFx) mark(install, slack string, seq int64, readAt time.Time) (bool, error) {
	return f.q.MarkSlackHomeViewCleared(f.ctx, MarkSlackHomeViewClearedParams{
		InstallKey: install, SlackUserID: slack, PublishSeq: seq,
		ClearReadAt: pgtype.Timestamptz{Time: readAt, Valid: true},
	})
}

func (f *slackHomeFx) settle(install, slack string, seq int64) int64 {
	f.t.Helper()
	n, err := f.q.ResolveSlackHomePublish(f.ctx, ResolveSlackHomePublishParams{InstallKey: install, SlackUserID: slack, PublishSeq: seq})
	if err != nil {
		f.t.Fatalf("ResolveSlackHomePublish: %v", err)
	}
	return n
}

func (f *slackHomeFx) dbNow() time.Time {
	f.t.Helper()
	var now time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		f.t.Fatal(err)
	}
	return now
}

// The migration's own Down section, run as shipped inside a transaction that is rolled back: it
// removes the table, both indexes and the function, and states the rollback precondition. The file
// is found by name, not number, so the draft number can be renumbered at landing.
func TestSlackHomeViewsMigrationDownLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	files, err := fs.Glob(migrationFS, "migrations/*_slack_home_views.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("migration files named *_slack_home_views.sql = %v (err %v), want exactly one", files, err)
	}
	raw, err := migrationFS.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	_, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatalf("%s has no Down section", files[0])
	}
	if !strings.Contains(down, "SELECT count(*) FROM slack_home_views WHERE has_run_data") {
		t.Errorf("the Down section does not state the precondition query (count of has_run_data rows must be 0)")
	}
	var sql strings.Builder
	for _, line := range strings.Split(down, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			sql.WriteString(line + "\n")
		}
	}
	objects := func() (table, recheck, owner, fn bool) {
		t.Helper()
		if err := f.pool.QueryRow(f.ctx, `SELECT to_regclass('slack_home_views') IS NOT NULL,
			to_regclass('slack_home_views_recheck_idx') IS NOT NULL, to_regclass('slack_home_views_owner_idx') IS NOT NULL,
			to_regprocedure('fn_slack_link_generation(text, timestamptz)') IS NOT NULL`).Scan(&table, &recheck, &owner, &fn); err != nil {
			t.Fatal(err)
		}
		return
	}
	if a, b, c, d := objects(); !a || !b || !c || !d {
		t.Fatalf("before the Down: table=%v recheck index=%v owner index=%v function=%v, want all present", a, b, c, d)
	}

	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, stmt := range strings.Split(sql.String(), ";") {
		if stmt = strings.TrimSpace(stmt); stmt == "" {
			continue
		}
		if _, err := tx.Exec(f.ctx, stmt); err != nil {
			t.Fatalf("Down statement %q: %v", stmt, err)
		}
	}
	var table, recheck, owner, fn bool
	if err := tx.QueryRow(f.ctx, `SELECT to_regclass('slack_home_views') IS NOT NULL,
		to_regclass('slack_home_views_recheck_idx') IS NOT NULL, to_regclass('slack_home_views_owner_idx') IS NOT NULL,
		to_regprocedure('fn_slack_link_generation(text, timestamptz)') IS NOT NULL`).Scan(&table, &recheck, &owner, &fn); err != nil {
		t.Fatal(err)
	}
	if table || recheck || owner || fn {
		t.Errorf("after the Down: table=%v recheck index=%v owner index=%v function=%v, want all gone", table, recheck, owner, fn)
	}
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if a, b, c, d := objects(); !a || !b || !c || !d {
		t.Errorf("the rollback did not restore the schema: table=%v recheck index=%v owner index=%v function=%v", a, b, c, d)
	}
}

// ---------------------------------------------------------------------------------------------
// The link generation and the resolve query.

func TestSlackLinkGenerationLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	// A fixed confirmation instant with sub-second digits: the generation is the Slack id and the
	// microseconds since the epoch, whatever the session time zone.
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	for _, zone := range []string{"UTC", "Pacific/Auckland", "America/St_Johns"} {
		t.Run(zone, func(t *testing.T) {
			tx, err := f.pool.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Released on every path, including a Fatal below, so pool.Close never waits on it.
			defer func() { _ = tx.Rollback(f.ctx) }()
			// Transaction-local, so the pooled connection's zone is untouched.
			if _, err := tx.Exec(f.ctx, `SELECT set_config('TimeZone', $1, true)`, zone); err != nil {
				t.Fatalf("zone %s: %v", zone, err)
			}
			var got string
			if err := tx.QueryRow(f.ctx, `SELECT fn_slack_link_generation('USLACK1', $1::timestamptz)`, at).Scan(&got); err != nil {
				t.Fatalf("zone %s: %v", zone, err)
			}
			if want := fmt.Sprintf("USLACK1|%d", at.UnixMicro()); got != want {
				t.Errorf("zone %s: generation = %q, want %q", zone, got, want)
			}
		})
	}
	var unconfirmed *string
	if err := f.pool.QueryRow(f.ctx, `SELECT fn_slack_link_generation('USLACK1', NULL)`).Scan(&unconfirmed); err != nil {
		t.Fatal(err)
	}
	if unconfirmed != nil {
		t.Errorf("generation of an unconfirmed link = %q, want NULL", *unconfirmed)
	}
}

func TestResolveSlackHomeLinkMatchesConfirmedUserLookupLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	states := []struct {
		name  string
		setup func(f *slackHomeFx, u uuid.UUID, slack string)
		found bool
	}{
		{"confirmed and active", func(*slackHomeFx, uuid.UUID, string) {}, true},
		{"unconfirmed", func(f *slackHomeFx, u uuid.UUID, _ string) {
			f.exec(`UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`, u)
		}, false},
		{"deactivated", func(f *slackHomeFx, u uuid.UUID, _ string) {
			f.exec(`UPDATE users SET is_active = false WHERE id = $1`, u)
		}, false},
		{"link cleared (Not me)", func(f *slackHomeFx, _ uuid.UUID, s string) {
			if _, err := f.q.ClearUserSlackLink(f.ctx, pgtype.Text{String: s, Valid: true}); err != nil {
				f.t.Fatal(err)
			}
		}, false},
	}
	for _, st := range states {
		t.Run(st.name, func(t *testing.T) {
			f := f.with(t)
			u, slack := f.user(true)
			st.setup(f, u, slack)

			got, gotErr := f.q.ResolveSlackHomeLink(f.ctx, slack)
			ref, refErr := f.q.GetConfirmedUserBySlackID(f.ctx, pgtype.Text{String: slack, Valid: true})
			if gotFound, refFound := gotErr == nil, refErr == nil; gotFound != refFound || gotFound != st.found {
				t.Fatalf("ResolveSlackHomeLink found=%v (err %v), GetConfirmedUserBySlackID found=%v (err %v), want both %v",
					gotFound, gotErr, refFound, refErr, st.found)
			}
			if st.found {
				if got.UserID != u || ref.ID != u {
					t.Errorf("resolved user %s / reference %s, want %s", got.UserID, ref.ID, u)
				}
				if !strings.HasPrefix(got.LinkGeneration, slack+"|") {
					t.Errorf("generation %q does not start with the Slack id %q", got.LinkGeneration, slack+"|")
				}
			} else if !errors.Is(gotErr, pgx.ErrNoRows) {
				t.Errorf("ResolveSlackHomeLink err = %v, want pgx.ErrNoRows", gotErr)
			}
		})
	}
}

// ---------------------------------------------------------------------------------------------
// The fence: the final read of the link and the durable ledger write in one statement.

func TestSlackHomeFenceLinkMovedLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	moves := []struct {
		name string
		move func(f *slackHomeFx, a uuid.UUID, slack string)
	}{
		{"Not me clears the link", func(f *slackHomeFx, _ uuid.UUID, s string) {
			if _, err := f.q.ClearUserSlackLink(f.ctx, pgtype.Text{String: s, Valid: true}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"relinked to another user", func(f *slackHomeFx, _ uuid.UUID, s string) {
			b, _ := f.user(false)
			f.linkUser(b, s)
		}},
		{"deactivated", func(f *slackHomeFx, a uuid.UUID, _ string) {
			f.exec(`UPDATE users SET is_active = false WHERE id = $1`, a)
		}},
		{"unconfirmed", func(f *slackHomeFx, a uuid.UUID, _ string) {
			f.exec(`UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`, a)
		}},
	}
	for _, m := range moves {
		t.Run(m.name, func(t *testing.T) {
			f := f.with(t)
			a, s := f.user(true)
			_, gen := f.generation(s)
			install := f.install()

			// Control: before the move the same tuple is admitted and recorded.
			if seq := f.mustFence(install, s, a, gen); seq != 1 {
				t.Fatalf("control fence seq = %d, want 1", seq)
			}

			m.move(f, a, s)

			f.wantNoFence(install, s, a, gen, "existing row, link moved")
			if v := f.view(install, s); v.PublishSeq != 1 {
				t.Errorf("a refused fence changed the row: seq = %d, want 1", v.PublishSeq)
			}
			fresh := f.install()
			f.wantNoFence(fresh, s, a, gen, "no row yet, link moved")
			f.wantNoView(fresh, s)
		})
	}
}

func TestSlackHomeFenceReadsPreChangeTupleOfUncommittedWriterLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()

	// A link writer that has updated the row and not committed.
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `UPDATE users SET slack_resolved_id = NULL, slack_link_confirmed_at = NULL WHERE id = $1`, a); err != nil {
		t.Fatal(err)
	}

	// The fence must neither wait for the writer nor see its change: it answers from the pre-change
	// tuple within the deadline.
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	seq, err := f.q.UpsertSlackHomeViewPopulated(ctx, UpsertSlackHomeViewPopulatedParams{
		InstallKey: install, SlackUserID: s, UserID: a, LinkGeneration: gen, SendWindowSeconds: slackHomeSendWindow.Seconds(),
	})
	if err != nil {
		t.Fatalf("fence with an uncommitted link writer: %v (it must read the pre-change tuple and return a row)", err)
	}
	if seq != 1 {
		t.Errorf("seq = %d, want 1", seq)
	}

	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.wantNoFence(install, s, a, gen, "after the writer committed")
}

// The fence reads users, so it holds an AccessShareLock on the table until its transaction ends;
// that lock conflicts only with ACCESS EXCLUSIVE. What it must not take is a row lock on the user
// (no FOR SHARE or FOR UPDATE): a link writer locks and updates that row, and must never wait
// behind a fence whose transaction a caller left open.
func TestSlackHomeFenceTakesNoUsersRowLockLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()

	// A fence inside an open transaction, kept open while another session locks and writes the user.
	fenceTx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fenceTx.Rollback(f.ctx) }()
	if _, err := f.q.WithTx(fenceTx).UpsertSlackHomeViewPopulated(f.ctx, UpsertSlackHomeViewPopulatedParams{
		InstallKey: install, SlackUserID: s, UserID: a, LinkGeneration: gen, SendWindowSeconds: slackHomeSendWindow.Seconds(),
	}); err != nil {
		t.Fatalf("fence in a transaction: %v", err)
	}

	other, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(f.ctx) }()
	var one int
	if err := other.QueryRow(f.ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE NOWAIT`, a).Scan(&one); err != nil {
		t.Fatalf("SELECT ... FOR UPDATE NOWAIT on the user while a fence transaction is open: %v (the fence must hold no row lock on users)", err)
	}
	if _, err := other.Exec(f.ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(f.ctx, `UPDATE users SET slack_notify = slack_notify WHERE id = $1`, a); err != nil {
		t.Fatalf("UPDATE users while a fence transaction is open: %v (a link write must never wait for a fence)", err)
	}
}

func TestSlackHomeFenceStampsStatementTimeNotTransactionTimeLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()

	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	var txStart time.Time
	if err := tx.QueryRow(f.ctx, `SELECT now()`).Scan(&txStart); err != nil {
		t.Fatal(err)
	}
	// A transaction-time stamp would read ~0 here; the statement's own time reads the whole sleep.
	const idle, minAge = 200 * time.Millisecond, 150 * time.Millisecond
	time.Sleep(idle)
	if _, err := f.q.WithTx(tx).UpsertSlackHomeViewPopulated(f.ctx, UpsertSlackHomeViewPopulatedParams{
		InstallKey: install, SlackUserID: s, UserID: a, LinkGeneration: gen, SendWindowSeconds: slackHomeSendWindow.Seconds(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	v := f.view(install, s)
	if age := v.PublishedAt.Time.Sub(txStart); age < minAge {
		t.Errorf("published_at is %v after the transaction began, want >= %v after an idle %v: the fence time must be the statement's, so a transaction caller cannot backdate the send window", age, minAge, idle)
	}
}

func TestSlackHomeFenceConjunctsLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)

	// Each fixture is admitted by a control fence on a throwaway install first, so a refusal below
	// is the named conjunct and not a broken fixture.
	t.Run("the user id must be the link's user", func(t *testing.T) {
		f := f.with(t)
		a, _ := f.user(false)
		b, s := f.user(true)
		_, genBS := f.generation(s)
		install := f.install()
		f.wantNoFence(install, s, a, genBS, "(A, S, gen(B,S)) with S linked to B")
		f.wantNoView(install, s)
		if seq := f.mustFence(f.install(), s, b, genBS); seq != 1 {
			t.Errorf("control fence for the linked user: seq = %d", seq)
		}
	})
	t.Run("the Slack id must be the user's resolved id", func(t *testing.T) {
		f := f.with(t)
		a, sPrime := f.user(true)
		_, genASPrime := f.generation(sPrime)
		other := slackHomeRandomSlackID() // S: not A's link
		install := f.install()
		f.wantNoFence(install, other, a, genASPrime, "(A, S, gen(A,S')) with A linked to S'")
		f.wantNoView(install, other)
		if seq := f.mustFence(install, sPrime, a, genASPrime); seq != 1 {
			t.Errorf("control fence for the linked pair: seq = %d", seq)
		}
	})
	t.Run("the user must be active", func(t *testing.T) {
		f := f.with(t)
		a, s := f.user(true)
		_, gen := f.generation(s)
		if seq := f.mustFence(f.install(), s, a, gen); seq != 1 {
			t.Fatalf("control fence: seq = %d", seq)
		}
		f.exec(`UPDATE users SET is_active = false WHERE id = $1`, a)
		install := f.install()
		f.wantNoFence(install, s, a, gen, "deactivated user")
		f.wantNoView(install, s)
	})
	t.Run("the generation must be the current confirmation", func(t *testing.T) {
		f := f.with(t)
		a, s := f.user(true)
		_, stale := f.generation(s)
		// The same user unconfirms and re-confirms the same Slack id: only the confirmation moment
		// differs, so only the generation can refuse the stale fence.
		f.exec(`UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`, a)
		if n, err := f.q.ConfirmUserSlackLink(f.ctx, pgtype.Text{String: s, Valid: true}); err != nil || n != 1 {
			t.Fatalf("re-confirm: rows=%d err=%v", n, err)
		}
		_, fresh := f.generation(s)
		if fresh == stale {
			t.Fatalf("fixture: the re-confirm did not change the generation (%q)", fresh)
		}
		install := f.install()
		f.wantNoFence(install, s, a, stale, "same-user re-confirm, stale generation")
		f.wantNoView(install, s)
		if seq := f.mustFence(install, s, a, fresh); seq != 1 {
			t.Errorf("control fence with the fresh generation: seq = %d", seq)
		}
	})
}

// ---------------------------------------------------------------------------------------------
// The ledger.

func TestSlackHomeLedgerInsertAndRepublishLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()

	if seq := f.mustFence(install, s, a, gen); seq != 1 {
		t.Fatalf("first fence seq = %d, want 1", seq)
	}
	v := f.view(install, s)
	if !v.HasRunData || !v.PendingPublish || v.PublishSeq != 1 || v.UserID != a || v.LinkGeneration != gen || v.ClearAttempts != 0 {
		t.Errorf("new row = %+v, want populated, pending, seq 1, owner %s, generation %q, 0 clear attempts", v, a, gen)
	}
	if v.LastClearAt.Valid || v.AmbiguousUntil.Valid || v.CheckedAt.Valid {
		t.Errorf("new row has last_clear_at=%v ambiguous_until=%v checked_at=%v, want all NULL", v.LastClearAt, v.AmbiguousUntil, v.CheckedAt)
	}
	if got := v.LatestSendAt.Time.Sub(v.PublishedAt.Time); got != slackHomeSendWindow {
		t.Errorf("INSERT path: latest_send_at - published_at = %v, want %v", got, slackHomeSendWindow)
	}
	firstPublishedAt := v.PublishedAt.Time

	if err := f.q.RecordSlackHomeClearFailed(f.ctx, RecordSlackHomeClearFailedParams{InstallKey: install, SlackUserID: s}); err != nil {
		t.Fatal(err)
	}
	if got := f.view(install, s).ClearAttempts; got != 1 {
		t.Fatalf("clear_attempts after a failed clear = %d, want 1", got)
	}

	// Same owner and generation re-publishes: seq moves on, the window restarts, attempts reset.
	if seq := f.mustFence(install, s, a, gen); seq != 2 {
		t.Fatalf("re-publish seq = %d, want 2", seq)
	}
	v = f.view(install, s)
	if v.PublishSeq != 2 || v.ClearAttempts != 0 || !v.PendingPublish {
		t.Errorf("re-published row = %+v, want seq 2, 0 attempts, pending", v)
	}
	if got := v.LatestSendAt.Time.Sub(v.PublishedAt.Time); got != slackHomeSendWindow {
		t.Errorf("UPDATE path: latest_send_at - published_at = %v, want %v", got, slackHomeSendWindow)
	}
	if !v.PublishedAt.Time.After(firstPublishedAt) {
		t.Errorf("published_at did not advance on re-publish: %v then %v", firstPublishedAt, v.PublishedAt.Time)
	}
}

func TestSlackHomeLedgerBlocksOtherOwnerAndGenerationLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)

	t.Run("another owner", func(t *testing.T) {
		f := f.with(t)
		a, s := f.user(true)
		_, genA := f.generation(s)
		install := f.install()
		f.mustFence(install, s, a, genA)

		// The Slack id moves to B. B's link is valid, but A's Home may still show run data.
		b, _ := f.user(false)
		f.linkUser(b, s)
		_, genB := f.generation(s)
		f.wantNoFence(install, s, b, genB, "B's fence while A's populated row stands")
		if v := f.view(install, s); v.UserID != a || v.PublishSeq != 1 || v.LinkGeneration != genA {
			t.Errorf("a blocked fence changed the row: %+v", v)
		}
	})
	t.Run("same owner, new generation", func(t *testing.T) {
		f := f.with(t)
		a, s := f.user(true)
		_, genOld := f.generation(s)
		install := f.install()
		f.mustFence(install, s, a, genOld)

		f.exec(`UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`, a)
		if _, err := f.q.ConfirmUserSlackLink(f.ctx, pgtype.Text{String: s, Valid: true}); err != nil {
			t.Fatal(err)
		}
		_, genNew := f.generation(s)
		f.wantNoFence(install, s, a, genNew, "a re-confirmed link while the old generation's row stands")
	})
}

func TestSlackHomeLedgerInstallIsolationLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, genA := f.generation(s)
	install1, install2 := f.install(), f.install()

	f.mustFence(install1, s, a, genA)
	if seq := f.mustFence(install2, s, a, genA); seq != 1 {
		t.Fatalf("the same Slack id under another install: seq = %d, want its own seq 1", seq)
	}
	f.settle(install1, s, 1)
	if v := f.view(install2, s); !v.PendingPublish {
		t.Error("settling the request under install 1 settled install 2's")
	}
	if _, err := f.mark(install1, s, 1, f.dbNow()); err != nil {
		t.Fatal(err)
	}
	if v := f.view(install1, s); v.HasRunData {
		t.Error("install 1's row was not retired by its own settled clear")
	}
	if v := f.view(install2, s); !v.HasRunData || v.LastClearAt.Valid {
		t.Errorf("clearing install 1 touched install 2's row: %+v", v)
	}

	// A third install never published to this Slack id: an owner change blocks nothing there.
	b, _ := f.user(false)
	f.linkUser(b, s)
	_, genB := f.generation(s)
	install3 := f.install()
	if seq := f.mustFence(install3, s, b, genB); seq != 1 {
		t.Errorf("B's fence under an install with no row: seq = %d, want 1", seq)
	}
	f.wantNoFence(install2, s, b, genB, "install 2 still holds A's populated row")
}

func TestSlackHomeLedgerRowVisibleToIndependentConnectionLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()

	seq := f.mustFence(install, s, a, gen)

	// A connection that is not the pool's: if the statement had not committed, it could not see the row.
	conn, err := pgx.Connect(f.ctx, f.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var gotSeq int64
	var hasRunData bool
	if err := conn.QueryRow(f.ctx, `SELECT publish_seq, has_run_data FROM slack_home_views WHERE install_key = $1 AND slack_user_id = $2`,
		install, s).Scan(&gotSeq, &hasRunData); err != nil {
		t.Fatalf("an independent connection cannot see the fenced row once the fence returned: %v", err)
	}
	if gotSeq != seq || !hasRunData {
		t.Errorf("independent connection read seq=%d has_run_data=%v, want %d true", gotSeq, hasRunData, seq)
	}
}

func TestSlackHomeLedgerAmbiguousCarryLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)

	t.Run("an unresolved request is carried into the next fence", func(t *testing.T) {
		f := f.with(t)
		a, s := f.user(true)
		_, gen := f.generation(s)
		install := f.install()

		f.mustFence(install, s, a, gen)
		seq1SendAt := f.view(install, s).LatestSendAt.Time
		seq2 := f.mustFence(install, s, a, gen) // seq 1 never resolved
		if seq2 != 2 {
			t.Fatalf("seq = %d, want 2", seq2)
		}
		v := f.view(install, s)
		if want := seq1SendAt.Add(24 * time.Hour); !v.AmbiguousUntil.Valid || !v.AmbiguousUntil.Time.Equal(want) {
			t.Fatalf("ambiguous_until = %v, want seq 1's latest_send_at + 24h = %v", v.AmbiguousUntil, want)
		}
		if n := f.settle(install, s, seq2); n != 1 {
			t.Fatalf("settle seq 2 affected %d rows", n)
		}
		still, err := f.mark(install, s, seq2, f.dbNow())
		if err != nil {
			t.Fatal(err)
		}
		if !still {
			t.Error("a definite seq 2 retired the row although seq 1 is still ambiguous: the hold must outlive later definite publishes")
		}
		if !f.view(install, s).HasRunData {
			t.Error("row not populated after the clear")
		}

		// The hold survives a further fence while nothing is pending, and is not shortened by it.
		seq3 := f.mustFence(install, s, a, gen)
		if got := f.view(install, s); got.PublishSeq != seq3 || !got.AmbiguousUntil.Time.Equal(seq1SendAt.Add(24*time.Hour)) {
			t.Errorf("after seq 3: %+v, want the same ambiguous_until %v", got, seq1SendAt.Add(24*time.Hour))
		}
	})
	t.Run("a longer earlier hold is never shortened", func(t *testing.T) {
		f := f.with(t)
		a, s := f.user(true)
		_, gen := f.generation(s)
		install := f.install()

		f.mustFence(install, s, a, gen)
		// A hold that outlasts the new request's own 24 hours, as after a database clock step back.
		long := f.dbNow().Add(72 * time.Hour).Truncate(time.Microsecond)
		f.exec(`UPDATE slack_home_views SET ambiguous_until = $2 WHERE install_key = $1`, install, long)
		f.mustFence(install, s, a, gen) // the request of seq 1 is still unresolved
		if v := f.view(install, s); !v.AmbiguousUntil.Valid || !v.AmbiguousUntil.Time.Equal(long) {
			t.Errorf("ambiguous_until = %v, want the longer earlier hold %v kept", v.AmbiguousUntil, long)
		}
	})
	t.Run("a resolved request is not carried", func(t *testing.T) {
		f := f.with(t)
		a, s := f.user(true)
		_, gen := f.generation(s)
		install := f.install()

		seq1 := f.mustFence(install, s, a, gen)
		f.settle(install, s, seq1)
		seq2 := f.mustFence(install, s, a, gen)
		if v := f.view(install, s); v.AmbiguousUntil.Valid || !v.PendingPublish {
			t.Errorf("after a settled seq 1 and a new fence: ambiguous_until=%v pending_publish=%v, want NULL and true (the new request is unresolved)", v.AmbiguousUntil, v.PendingPublish)
		}
		f.settle(install, s, seq2)
		if still, err := f.mark(install, s, seq2, f.dbNow()); err != nil || still {
			t.Errorf("mark = (%v, %v), want (false, nil): nothing is ambiguous, the row retires", still, err)
		}
	})
}

func TestSlackHomeWindowRemainingAndReadAtLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()
	f.mustFence(install, s, a, gen)

	v := f.view(install, s)
	if !v.ReadAt.Valid || v.ReadAt.Time.Before(v.PublishedAt.Time) {
		t.Errorf("read_at = %v, want set and not before published_at %v", v.ReadAt, v.PublishedAt.Time)
	}
	if v.WindowRemaining <= 0 || v.WindowRemaining > slackHomeSendWindow.Seconds() {
		t.Errorf("window_remaining right after the fence = %v, want in (0, %v]", v.WindowRemaining, slackHomeSendWindow.Seconds())
	}

	// Close the window by moving it a second into the past, not by waiting it out. The unclamped
	// distance is now about -1s, so only the GREATEST clamp can make window_remaining 0.
	if n := f.exec(`UPDATE slack_home_views SET latest_send_at = statement_timestamp() - interval '1 second'
	                WHERE install_key = $1 AND slack_user_id = $2`, install, s); n != 1 {
		t.Fatalf("moving latest_send_at affected %d rows, want 1", n)
	}
	v = f.view(install, s)
	if v.WindowRemaining != 0 {
		t.Errorf("window_remaining after the window = %v, want 0 (clamped, never negative)", v.WindowRemaining)
	}
	if v.ReadAt.Time.Before(v.LatestSendAt.Time) {
		t.Errorf("read_at %v is before latest_send_at %v after the window closed", v.ReadAt.Time, v.LatestSendAt.Time)
	}
}

func TestSlackHomeOwnerTakeoverNeedsClearAfterSendWindowLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, genA := f.generation(s)
	install := f.install()
	seqA := f.mustFence(install, s, a, genA)
	latestSend := f.view(install, s).LatestSendAt.Time

	// S is now B's. B's link is valid; A's request is still unresolved.
	b, _ := f.user(false)
	f.linkUser(b, s)
	_, genB := f.generation(s)
	f.wantNoFence(install, s, b, genB, "no clear yet")

	// A clear whose database time was read before the send window closed proves nothing about a
	// request still allowed to start: the row stays populated and B stays blocked.
	still, err := f.mark(install, s, seqA, latestSend.Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !still {
		t.Fatal("an unresolved request's row was retired by a clear")
	}
	f.wantNoFence(install, s, b, genB, "clear read 1s before latest_send_at")

	// A clear read at or after latest_send_at went out after no request of that seq can start.
	if _, err := f.mark(install, s, seqA, latestSend); err != nil {
		t.Fatal(err)
	}
	seqB := f.mustFence(install, s, b, genB)
	if seqB != seqA+1 {
		t.Errorf("B's fence seq = %d, want %d", seqB, seqA+1)
	}
	v := f.view(install, s)
	if v.UserID != b || v.LinkGeneration != genB || v.LastClearAt.Valid || !v.HasRunData || !v.PendingPublish {
		t.Errorf("after B's takeover: %+v, want B's generation, last_clear_at NULL, populated, pending", v)
	}
	if want := latestSend.Add(24 * time.Hour); !v.AmbiguousUntil.Valid || !v.AmbiguousUntil.Time.Equal(want) {
		t.Errorf("ambiguous_until = %v, want A's hold %v carried over", v.AmbiguousUntil, want)
	}
}

func TestSlackHomeStaleSeqLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()
	seq1 := f.mustFence(install, s, a, gen)
	seq2 := f.mustFence(install, s, a, gen)

	if _, err := f.mark(install, s, seq1, f.dbNow()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("mark with the stale seq %d: err = %v, want pgx.ErrNoRows", seq1, err)
	}
	if v := f.view(install, s); v.LastClearAt.Valid || !v.HasRunData {
		t.Errorf("a stale mark changed the row: %+v", v)
	}
	if n := f.settle(install, s, seq1); n != 0 {
		t.Errorf("settle with the stale seq affected %d rows, want 0", n)
	}
	if v := f.view(install, s); !v.PendingPublish {
		t.Error("a stale settle cleared pending_publish")
	}
	if n := f.settle(install, s, seq2); n != 1 {
		t.Errorf("settle with the current seq affected %d rows, want 1", n)
	}
	if n := f.settle(install, "UNOSUCHSLACKID", seq2); n != 0 {
		t.Errorf("settle for an unknown Slack id affected %d rows, want 0", n)
	}
}

func TestSlackHomeDefiniteRetirementLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	cases := []struct {
		name    string
		settle  bool
		setup   string // run against the fenced row, before the mark
		retired bool
	}{
		{"settled, no earlier hold", true, ``, true},
		{"settled, hold still in the future", true, `UPDATE slack_home_views SET ambiguous_until = now() + interval '1 hour' WHERE install_key = $1`, false},
		{"settled, hold already passed", true, `UPDATE slack_home_views SET ambiguous_until = now() - interval '1 second' WHERE install_key = $1`, true},
		{"unsettled, sent over 24 hours ago", false, `UPDATE slack_home_views SET latest_send_at = now() - interval '25 hours' WHERE install_key = $1`, true},
		{"unsettled, sent 23 hours ago", false, `UPDATE slack_home_views SET latest_send_at = now() - interval '23 hours' WHERE install_key = $1`, false},
		{"unsettled, old, hold in the future", false, `UPDATE slack_home_views SET latest_send_at = now() - interval '25 hours', ambiguous_until = now() + interval '1 hour' WHERE install_key = $1`, false},
		{"unsettled, just sent", false, ``, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := f.with(t)
			a, s := f.user(true)
			_, gen := f.generation(s)
			install := f.install()
			seq := f.mustFence(install, s, a, gen)
			if tc.settle {
				f.settle(install, s, seq)
			}
			if tc.setup != "" {
				f.exec(tc.setup, install)
			}
			if err := f.q.RecordSlackHomeClearFailed(f.ctx, RecordSlackHomeClearFailedParams{InstallKey: install, SlackUserID: s}); err != nil {
				t.Fatal(err)
			}
			readAt := f.dbNow()
			still, err := f.mark(install, s, seq, readAt)
			if err != nil {
				t.Fatal(err)
			}
			if still == tc.retired {
				t.Errorf("mark returned has_run_data=%v, want %v", still, !tc.retired)
			}
			v := f.view(install, s)
			if v.HasRunData == tc.retired {
				t.Errorf("row has_run_data=%v after the mark, want %v", v.HasRunData, !tc.retired)
			}
			if !v.LastClearAt.Valid || !v.LastClearAt.Time.Equal(readAt.Truncate(time.Microsecond)) {
				t.Errorf("last_clear_at = %v, want the read time %v the caller passed", v.LastClearAt, readAt)
			}
			if v.ClearAttempts != 0 {
				t.Errorf("clear_attempts = %d after a clear, want 0", v.ClearAttempts)
			}
			// A retired row has nothing left to mark.
			if tc.retired {
				if _, err := f.mark(install, s, seq, readAt); !errors.Is(err, pgx.ErrNoRows) {
					t.Errorf("a second mark of a retired row: err = %v, want pgx.ErrNoRows", err)
				}
			}
		})
	}
}

func TestSlackHomeRetiredRowRepopulatedForAnotherOwnerLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, genA := f.generation(s)
	install := f.install()
	seq1 := f.mustFence(install, s, a, genA)
	f.settle(install, s, seq1)
	if still, err := f.mark(install, s, seq1, f.dbNow()); err != nil || still {
		t.Fatalf("mark = (%v, %v), want the row retired", still, err)
	}
	retired := f.view(install, s)
	if retired.HasRunData || !retired.LastClearAt.Valid {
		t.Fatalf("fixture: retired row = %+v", retired)
	}

	b, _ := f.user(false)
	f.linkUser(b, s)
	_, genB := f.generation(s)
	seq2 := f.mustFence(install, s, b, genB)
	if seq2 != seq1+1 {
		t.Errorf("seq = %d, want %d", seq2, seq1+1)
	}
	v := f.view(install, s)
	if !v.HasRunData || !v.PendingPublish || v.UserID != b || v.LinkGeneration != genB || v.LastClearAt.Valid || v.ClearAttempts != 0 {
		t.Errorf("repopulated row = %+v, want populated, pending, owner %s, generation %q, last_clear_at NULL", v, b, genB)
	}
	window := v.LatestSendAt.Time.Sub(v.PublishedAt.Time)
	if !v.PublishedAt.Time.After(retired.PublishedAt.Time) || window != slackHomeSendWindow {
		t.Errorf("fence times not refreshed: published %v (was %v), window %v", v.PublishedAt.Time, retired.PublishedAt.Time, window)
	}
}

func TestSlackHomeRecordClearFailedLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	a, s := f.user(true)
	_, gen := f.generation(s)
	install := f.install()
	seq := f.mustFence(install, s, a, gen)
	arg := RecordSlackHomeClearFailedParams{InstallKey: install, SlackUserID: s}

	for want := int32(1); want <= 2; want++ {
		if err := f.q.RecordSlackHomeClearFailed(f.ctx, arg); err != nil {
			t.Fatal(err)
		}
		if got := f.view(install, s).ClearAttempts; got != want {
			t.Fatalf("clear_attempts = %d, want %d", got, want)
		}
	}
	f.settle(install, s, seq)
	if _, err := f.mark(install, s, seq, f.dbNow()); err != nil {
		t.Fatal(err)
	}
	if err := f.q.RecordSlackHomeClearFailed(f.ctx, arg); err != nil {
		t.Fatal(err)
	}
	if v := f.view(install, s); v.HasRunData || v.ClearAttempts != 0 {
		t.Errorf("retired row = %+v: a retired row has nothing to clear, so its attempts must not count", v)
	}
}

func TestListSlackHomeViewsForOwnerLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	install, otherInstall := f.install(), f.install()
	a, _ := f.user(false)
	b, _ := f.user(false)
	prefix := slackHomeRandomSlackID()
	sB, sA, sRetired, sOther := prefix+"-b", prefix+"-a", prefix+"-r", prefix+"-o"

	// A's two populated Homes, created in reverse order of their Slack ids, plus one that retired.
	for _, s := range []string{sB, sA} {
		f.linkUser(a, s)
		_, gen := f.generation(s)
		f.mustFence(install, s, a, gen)
	}
	f.linkUser(a, sRetired)
	_, genR := f.generation(sRetired)
	seqR := f.mustFence(install, sRetired, a, genR)
	f.settle(install, sRetired, seqR)
	if still, err := f.mark(install, sRetired, seqR, f.dbNow()); err != nil || still {
		t.Fatalf("mark = (%v, %v), want retired", still, err)
	}
	// The same owner under another install, and another owner under this install.
	f.mustFence(otherInstall, sRetired, a, genR)
	f.linkUser(b, sOther)
	_, genO := f.generation(sOther)
	f.mustFence(install, sOther, b, genO)

	rows, err := f.q.ListSlackHomeViewsForOwner(f.ctx, ListSlackHomeViewsForOwnerParams{InstallKey: install, UserID: a})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		if r.UserID != a || !r.HasRunData || r.InstallKey != install {
			t.Errorf("row %+v leaked into A's list", r)
		}
		got = append(got, r.SlackUserID)
	}
	if want := []string{sA, sB}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("owner list = %v, want %v (populated only, this owner, this install, ordered by Slack id)", got, want)
	}

	// A user with many populated rows gets one page of 50.
	many := f.install()
	big, _ := f.user(false)
	f.exec(`INSERT INTO slack_home_views (install_key, slack_user_id, user_id, link_generation, published_at, latest_send_at)
	        SELECT $1, 'M' || lpad(i::text, 3, '0'), $2, 'g', now(), now() FROM generate_series(1, 51) i`, many, big)
	rows, err = f.q.ListSlackHomeViewsForOwner(f.ctx, ListSlackHomeViewsForOwnerParams{InstallKey: many, UserID: big})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 50 || rows[0].SlackUserID != "M001" || rows[49].SlackUserID != "M050" {
		first, last := "", ""
		if len(rows) > 0 {
			first, last = rows[0].SlackUserID, rows[len(rows)-1].SlackUserID
		}
		t.Errorf("owner list of 51 rows: %d rows from %q to %q, want the first 50 (M001..M050)", len(rows), first, last)
	}
}

// ---------------------------------------------------------------------------------------------
// The recheck claim.

// seedClaimRows inserts n populated rows C0001..Cnnnn whose user does not exist. Rows 1..nullN are
// never checked; rows nullN+1..tieFrom-1 were checked at base + i seconds; rows tieFrom..n were all
// checked at the same instant, base + tieFrom seconds (pass tieFrom > n for no ties).
func (f *slackHomeFx) seedClaimRows(install string, n, nullN, tieFrom int, base time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO slack_home_views (install_key, slack_user_id, user_id, link_generation, pending_publish, published_at, latest_send_at, checked_at)
	        SELECT $1, 'C' || lpad(i::text, 4, '0'), gen_random_uuid(), 'g', false, now(), now(),
	               CASE WHEN i <= $3 THEN NULL ELSE $5::timestamptz + least(i, $4) * interval '1 second' END
	        FROM generate_series(1, $2) i
	        ORDER BY md5(i::text)`, install, n, nullN, tieFrom, base) // physical order is not the claim order
}

func claimIDs(rows []ClaimSlackHomeRecheckRow) []string {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.SlackUserID
	}
	return ids
}

func slackHomeSeq(from, to int) []string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("C%04d", i))
	}
	return out
}

func TestClaimSlackHomeRecheckBatchesOldestFirstLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	install, other := f.install(), f.install()
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	f.seedClaimRows(install, 250, 50, 151, base) // C0151..C0250 tie, so the 200-row limit falls inside a tie
	// Noise the claim must not touch: retired rows of this install, and another install's row.
	f.exec(`INSERT INTO slack_home_views (install_key, slack_user_id, user_id, link_generation, has_run_data, published_at, latest_send_at)
	        SELECT $1, 'R' || i::text, gen_random_uuid(), 'g', false, now(), now() FROM generate_series(1, 3) i`, install)
	f.exec(`INSERT INTO slack_home_views (install_key, slack_user_id, user_id, link_generation, published_at, latest_send_at)
	        VALUES ($1, 'C0001', gen_random_uuid(), 'g', now(), now())`, other)

	seeded := map[string]time.Time{}
	rows, err := f.pool.Query(f.ctx, `SELECT slack_user_id, checked_at FROM slack_home_views WHERE install_key = $1 AND checked_at IS NOT NULL`, install)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			t.Fatal(err)
		}
		seeded[id] = at
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	before := f.dbNow()
	first, err := f.q.ClaimSlackHomeRecheck(f.ctx, ClaimSlackHomeRecheckParams{InstallKey: install, MaxRows: 200})
	if err != nil {
		t.Fatal(err)
	}
	// The 50 never-checked rows (by Slack id), then the 150 longest-unchecked of the rest.
	if want := slackHomeSeq(1, 200); fmt.Sprint(claimIDs(first)) != fmt.Sprint(want) {
		t.Fatalf("first claim returned %d rows %v, want exactly C0001..C0200 in that order", len(first), firstN(claimIDs(first), 3))
	}
	claimedAt := first[0].ClaimedAt
	for i, r := range first {
		if !r.ClaimedAt.Valid || !r.ClaimedAt.Time.Equal(claimedAt.Time) || r.ClaimedAt.Time.Before(before) {
			t.Fatalf("row %s claimed_at = %v, want one statement time after %v", r.SlackUserID, r.ClaimedAt, before)
		}
		if i < 50 && r.PrevCheckedAt.Valid {
			t.Errorf("row %s prev_checked_at = %v, want NULL (never checked)", r.SlackUserID, r.PrevCheckedAt)
		}
		if i >= 50 && (!r.PrevCheckedAt.Valid || !r.PrevCheckedAt.Time.Equal(seeded[r.SlackUserID])) {
			t.Errorf("row %s prev_checked_at = %v, want its previous value %v", r.SlackUserID, r.PrevCheckedAt, seeded[r.SlackUserID])
		}
		if !r.Mismatch {
			t.Errorf("row %s mismatch = false, want true: its user does not exist", r.SlackUserID)
		}
	}
	var advanced, untouched, retiredTouched int
	if err := f.pool.QueryRow(f.ctx, `SELECT
		count(*) FILTER (WHERE has_run_data AND checked_at = $2),
		count(*) FILTER (WHERE has_run_data AND checked_at IS DISTINCT FROM $2),
		count(*) FILTER (WHERE NOT has_run_data AND checked_at IS NOT NULL)
		FROM slack_home_views WHERE install_key = $1`, install, claimedAt.Time).Scan(&advanced, &untouched, &retiredTouched); err != nil {
		t.Fatal(err)
	}
	if advanced != 200 || untouched != 50 || retiredTouched != 0 {
		t.Errorf("after the claim: %d rows advanced, %d not, %d retired rows touched; want 200, 50, 0", advanced, untouched, retiredTouched)
	}
	var otherTouched int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM slack_home_views WHERE install_key = $1 AND checked_at IS NOT NULL`, other).Scan(&otherTouched); err != nil || otherTouched != 0 {
		t.Errorf("another install's row was touched by the claim (checked_at set on %d rows, err %v)", otherTouched, err)
	}

	// The next claim starts with the 50 rows the first one left, then the earliest-claimed ones.
	second, err := f.q.ClaimSlackHomeRecheck(f.ctx, ClaimSlackHomeRecheckParams{InstallKey: install, MaxRows: 200})
	if err != nil {
		t.Fatal(err)
	}
	want := append(slackHomeSeq(201, 250), slackHomeSeq(1, 150)...)
	if fmt.Sprint(claimIDs(second)) != fmt.Sprint(want) {
		t.Fatalf("second claim returned %d rows starting %v, want C0201..C0250 then C0001..C0150", len(second), firstN(claimIDs(second), 3))
	}
}

func firstN(s []string, n int) []string {
	if len(s) < n {
		return s
	}
	return s[:n]
}

func TestClaimSlackHomeRecheckMismatchLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	install := f.install()

	fenced := func() (uuid.UUID, string) {
		u, s := f.user(true)
		_, gen := f.generation(s)
		f.mustFence(install, s, u, gen)
		return u, s
	}
	_, matching := fenced()

	_, notMe := fenced()
	if _, err := f.q.ClearUserSlackLink(f.ctx, pgtype.Text{String: notMe, Valid: true}); err != nil {
		t.Fatal(err)
	}

	reconfirmed, sRe := fenced()
	f.exec(`UPDATE users SET slack_link_confirmed_at = NULL WHERE id = $1`, reconfirmed)
	if _, err := f.q.ConfirmUserSlackLink(f.ctx, pgtype.Text{String: sRe, Valid: true}); err != nil {
		t.Fatal(err)
	}

	deactivated, sDe := fenced()
	f.exec(`UPDATE users SET is_active = false WHERE id = $1`, deactivated)

	_, sRelinked := fenced()
	other, _ := f.user(false)
	f.linkUser(other, sRelinked)

	deleted, sDel := fenced()
	f.exec(`DELETE FROM users WHERE id = $1`, deleted)

	// Rows the fence can never write, pinning each part of the definition on its own: the claim's
	// match is the same user, the same Slack id, confirmed, active and the same generation.
	insertRaw := func(slack string, user uuid.UUID, gen string) {
		f.exec(`INSERT INTO slack_home_views (install_key, slack_user_id, user_id, link_generation, published_at, latest_send_at)
		        VALUES ($1, $2, $3, $4, now(), now())`, install, slack, user, gen)
	}
	// S is linked to a user at some generation; the row names a different (unknown) user with that same generation.
	_, sHeld := f.user(true)
	_, genHeld := f.generation(sHeld)
	insertRaw(sHeld, uuid.New(), genHeld)
	// The row names the right user and generation, under a Slack id that is not the user's resolved id.
	owner, sOwn := f.user(true)
	_, genOwn := f.generation(sOwn)
	sWrongSlack := sOwn + "-other"
	insertRaw(sWrongSlack, owner, genOwn)
	// Control: the same user and generation under the user's own Slack id matches.
	insertRaw(sOwn, owner, genOwn)

	rows, err := f.q.ClaimSlackHomeRecheck(f.ctx, ClaimSlackHomeRecheckParams{InstallKey: install, MaxRows: 200})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.SlackUserID] = r.Mismatch
	}
	want := map[string]bool{
		matching:  false,
		notMe:     true,
		sRe:       true,
		sDe:       true,
		sRelinked: true,
		sDel:      true,

		sHeld:       true,
		sWrongSlack: true,
		sOwn:        false,
	}
	if len(got) != len(want) {
		t.Fatalf("claim returned %d rows, want %d", len(got), len(want))
	}
	for id, wantMismatch := range want {
		gotMismatch, ok := got[id]
		if !ok || gotMismatch != wantMismatch {
			t.Errorf("row %s: mismatch = %v (present %v), want %v", id, gotMismatch, ok, wantMismatch)
		}
	}
}

// slackHomeClaimResult is what a claim run on its own goroutine hands back.
type slackHomeClaimResult struct {
	rows []ClaimSlackHomeRecheckRow
	err  error
}

// claimBlockedBy starts ClaimSlackHomeRecheck on a dedicated connection and returns only once
// Postgres itself reports that connection's backend blocked by the holder's (pg_blocking_pids), so
// whatever the caller does next happens to a claim that is provably waiting on the holder, not to
// one that merely has not returned yet. A claim that returns before that point (a claim that skips
// the held row instead of waiting for it, say) fails the test, and so does one that is not blocked
// within the deadline: the check cannot pass without the wait having been observed.
func (f *slackHomeFx) claimBlockedBy(holder pgx.Tx, arg ClaimSlackHomeRecheckParams) <-chan slackHomeClaimResult {
	f.t.Helper()
	var holderPid, claimPid int32
	if err := holder.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&holderPid); err != nil {
		f.t.Fatal(err)
	}
	conn, err := f.pool.Acquire(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := conn.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&claimPid); err != nil {
		conn.Release()
		f.t.Fatal(err)
	}
	if claimPid == holderPid {
		conn.Release()
		f.t.Fatalf("fixture: the claim and the lock holder share backend %d", claimPid)
	}

	done := make(chan slackHomeClaimResult, 1)
	go func() {
		defer conn.Release()
		ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
		defer cancel()
		rows, err := New(conn).ClaimSlackHomeRecheck(ctx, arg)
		done <- slackHomeClaimResult{rows, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case r := <-done:
			f.t.Fatalf("the claim returned (%d rows, err %v) while another session held a row it needs: it must wait for the row, not skip it", len(r.rows), r.err)
		default:
		}
		var blocked bool
		if err := f.pool.QueryRow(f.ctx, `SELECT $1::int = ANY(pg_blocking_pids($2::int))`, holderPid, claimPid).Scan(&blocked); err != nil {
			f.t.Fatal(err)
		}
		if blocked {
			return done
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("the claim (backend %d) was not blocked by the lock holder (backend %d) within 10s", claimPid, holderPid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *slackHomeFx) awaitClaim(done <-chan slackHomeClaimResult) []ClaimSlackHomeRecheckRow {
	f.t.Helper()
	select {
	case r := <-done:
		if r.err != nil {
			f.t.Fatal(r.err)
		}
		return r.rows
	case <-time.After(20 * time.Second):
		f.t.Fatal("the claim did not return after the lock was released")
		return nil
	}
}

func TestClaimSlackHomeRecheckWaitsForLockedRowLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	install := f.install()
	f.seedClaimRows(install, 3, 3, 4, time.Now().UTC())

	// Another session holds the middle row.
	holder, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var locked string
	if err := holder.QueryRow(f.ctx, `SELECT slack_user_id FROM slack_home_views WHERE install_key = $1 AND slack_user_id = 'C0002' FOR UPDATE`, install).Scan(&locked); err != nil {
		t.Fatal(err)
	}

	done := f.claimBlockedBy(holder, ClaimSlackHomeRecheckParams{InstallKey: install, MaxRows: 200})
	// The claim is now observed waiting on the holder; only then is the row released.
	if err := holder.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	rows := f.awaitClaim(done)
	if want := slackHomeSeq(1, 3); fmt.Sprint(claimIDs(rows)) != fmt.Sprint(want) {
		t.Errorf("claim returned %v, want %v (the locked row included)", claimIDs(rows), want)
	}
	var unchecked int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM slack_home_views WHERE install_key = $1 AND checked_at IS NULL`, install).Scan(&unchecked); err != nil || unchecked != 0 {
		t.Errorf("%d claimed rows were not advanced (err %v)", unchecked, err)
	}
}

// A claim that waited for a row and found it retired by the time the lock came free does not claim
// it, and takes the next row in its place: the batch is the oldest MaxRows rows that are still
// populated, not the rows that were populated when the statement began.
func TestClaimSlackHomeRecheckRefillsPastRowRetiredWhileWaitingLiveDB(t *testing.T) {
	f := openSlackHomeLiveDB(t)
	install := f.install()
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	f.seedClaimRows(install, 3, 0, 4, base) // C0001..C0003 checked in that order

	checkedAt := func(id string) time.Time {
		t.Helper()
		var at time.Time
		if err := f.pool.QueryRow(f.ctx, `SELECT checked_at FROM slack_home_views WHERE install_key = $1 AND slack_user_id = $2`, install, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	seeded := map[string]time.Time{"C0001": checkedAt("C0001"), "C0002": checkedAt("C0002"), "C0003": checkedAt("C0003")}

	// Another session retires the second-oldest row and holds its lock until it commits.
	holder, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(f.ctx, `UPDATE slack_home_views SET has_run_data = false WHERE install_key = $1 AND slack_user_id = 'C0002'`, install); err != nil {
		t.Fatal(err)
	}

	done := f.claimBlockedBy(holder, ClaimSlackHomeRecheckParams{InstallKey: install, MaxRows: 2})
	if err := holder.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	rows := f.awaitClaim(done)

	if want := []string{"C0001", "C0003"}; fmt.Sprint(claimIDs(rows)) != fmt.Sprint(want) {
		t.Fatalf("claim of 2 returned %v, want the oldest and the third row %v: the retired row must be replaced, not left as a short batch", claimIDs(rows), want)
	}
	for _, r := range rows {
		if !r.PrevCheckedAt.Valid || !r.PrevCheckedAt.Time.Equal(seeded[r.SlackUserID]) {
			t.Errorf("row %s prev_checked_at = %v, want its previous value %v", r.SlackUserID, r.PrevCheckedAt, seeded[r.SlackUserID])
		}
		if got := checkedAt(r.SlackUserID); !r.ClaimedAt.Valid || !got.Equal(r.ClaimedAt.Time) {
			t.Errorf("row %s checked_at = %v, want the claim's time %v", r.SlackUserID, got, r.ClaimedAt)
		}
	}
	if got := checkedAt("C0002"); !got.Equal(seeded["C0002"]) {
		t.Errorf("the retired row's checked_at = %v, want it unchanged at %v: a retired row is not advanced", got, seeded["C0002"])
	}
	var populated bool
	if err := f.pool.QueryRow(f.ctx, `SELECT has_run_data FROM slack_home_views WHERE install_key = $1 AND slack_user_id = 'C0002'`, install).Scan(&populated); err != nil || populated {
		t.Errorf("the retired row has_run_data = %v (err %v), want false", populated, err)
	}
}
