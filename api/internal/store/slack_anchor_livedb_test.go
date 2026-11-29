package store_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 M2 store seam, against a REAL Postgres (skipped unless UZI_TEST_DATABASE_URL is set;
// ./e2e/run-store-it.sh provides one): the is_active delivery gates, the insert-only run anchor,
// the (channel_id, root_ts, not-invalidated) fence on every per-run write, invalidate/swap, the
// gate-close bindings and the card render bookkeeping.

// saUser inserts a confirmed, opted-in Slack user; inactive flips is_active off.
func saUser(fx *wpFixture, active bool) uuid.UUID {
	fx.t.Helper()
	id := uuid.New()
	mustExec(fx.ctx, fx.t, fx.pool, `INSERT INTO users (id, email, password_hash, slack_notify, slack_resolved_id, slack_link_confirmed_at, is_active)
		VALUES ($1, $2, 'x', true, $3, now(), $4)`, id, "sa-"+id.String()+"@e2e", "U"+id.String()[:8], active)
	fx.t.Cleanup(func() { dropFixtureUser(fx.ctx, fx.pool, id) })
	return id
}

func TestSlackDeliveryInactiveOwnerLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	active, inactive := saUser(fx, true), saUser(fx, false)
	if row, err := fx.q.GetSlackDeliveryForUser(fx.ctx, active); err != nil || !row.Valid {
		t.Fatalf("active owner must have a delivery target, got %v err=%v", row, err)
	}
	if _, err := fx.q.GetSlackDeliveryForUser(fx.ctx, inactive); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("inactive owner must have no delivery target, got err=%v", err)
	}
}

func TestVaultLockNoticeInactiveOwnerLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	listed := func(id uuid.UUID) bool {
		rows, err := fx.q.ListUsersNeedingVaultLockNotice(fx.ctx)
		if err != nil {
			t.Fatalf("ListUsersNeedingVaultLockNotice: %v", err)
		}
		for _, r := range rows {
			if r.ID == id {
				return true
			}
		}
		return false
	}
	qualifying := func(active bool) uuid.UUID {
		id := saUser(fx, active)
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO user_vaults (user_id, kek_salt, wrapped_dek) VALUES ($1, $2, $3)`,
			id, []byte("saltsaltsaltsalt"), []byte("wrapped-dek-bytes"))
		fx.iid++
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status)
			VALUES ($1, $2, $3, $4, 't', 'd', 'queued')`, uuid.New(), id, fx.repoID, fx.iid)
		return id
	}
	a, i := qualifying(true), qualifying(false)
	if !listed(a) {
		t.Fatal("active qualifying user must be listed")
	}
	if listed(i) {
		t.Fatal("inactive user must not be listed")
	}
}

// saAnchor seeds a run and its anchor at (D-<run>, root-<run>).
func saAnchor(fx *wpFixture) (uuid.UUID, string, string, store.SlackRunMessage) {
	fx.t.Helper()
	id := fx.run(wpRun{status: "awaiting_approval"})
	ch, root := "D-"+id.String(), "root-"+id.String()
	row, err := fx.q.InsertSlackRunAnchor(fx.ctx, store.InsertSlackRunAnchorParams{RunID: id, ChannelID: ch, RootTs: root})
	if err != nil {
		fx.t.Fatalf("InsertSlackRunAnchor: %v", err)
	}
	return id, ch, root, row
}

func saGet(fx *wpFixture, id uuid.UUID) store.SlackRunMessage {
	fx.t.Helper()
	row, err := fx.q.GetSlackRunMessage(fx.ctx, id)
	if err != nil {
		fx.t.Fatalf("GetSlackRunMessage: %v", err)
	}
	return row
}

func saNoRows(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("%s: want ErrNoRows, got %v", what, err)
	}
}

func saOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func fixedAt() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }

func saTxt(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func TestSlackAnchorFencesLiveDB(t *testing.T) {
	fx := newWPFixture(t)

	// Every fenced write, as call(runID, channel, root). seed puts the row in the state the
	// write's own guard needs, so the fence is the only thing that can refuse it.
	type fenced struct {
		name string
		seed string // SQL with $1 = run id
		call func(id uuid.UUID, ch, root string) error
	}
	cases := []fenced{
		{"SetSlackRunGateGen", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunGateGen(fx.ctx, store.SetSlackRunGateGenParams{RunID: id, ChannelID: ch, RootTs: root,
				GateTs: saTxt("g1"), GateState: saTxt("open"), GateGeneration: pgtype.Int4{Int32: 1, Valid: true}})
			return err
		}},
		{"SetSlackRunGateIf", `UPDATE slack_run_messages SET gate_ts = 'g1', gate_state = 'open' WHERE run_id = $1`, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunGateIf(fx.ctx, store.SetSlackRunGateIfParams{RunID: id, ChannelID: ch, RootTs: root,
				GateTs: saTxt("g1"), GateState: saTxt("revise_pending"), ExpectedGateTs: saTxt("g1"), ExpectedGateState: saTxt("open")})
			return err
		}},
		{"SetSlackRunMilestoneNotified", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunMilestoneNotified(fx.ctx, store.SetSlackRunMilestoneNotifiedParams{RunID: id, ChannelID: ch, RootTs: root,
				Count: pgtype.Int4{Int32: 1, Valid: true}})
			return err
		}},
		{"SetSlackRunLimitPause", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunLimitPause(fx.ctx, store.SetSlackRunLimitPauseParams{RunID: id, ChannelID: ch, RootTs: root,
				At: pgtype.Timestamptz{Time: fixedAt(), Valid: true}})
			return err
		}},
		{"ClearSlackRunLimitPause", `UPDATE slack_run_messages SET limit_paused_at = '2026-01-02T03:04:05Z' WHERE run_id = $1`, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.ClearSlackRunLimitPause(fx.ctx, store.ClearSlackRunLimitPauseParams{RunID: id, ChannelID: ch, RootTs: root,
				At: pgtype.Timestamptz{Time: fixedAt(), Valid: true}})
			return err
		}},
		{"SetSlackRunQuestion", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunQuestion(fx.ctx, store.SetSlackRunQuestionParams{RunID: id, ChannelID: ch, RootTs: root,
				QuestionID: saTxt("q1"), QuestionTs: saTxt("qts1")})
			return err
		}},
		{"ClearSlackRunGateIf", `UPDATE slack_run_messages SET gate_ts = 'g1', gate_state = 'open', gate_generation = 2 WHERE run_id = $1`, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.ClearSlackRunGateIf(fx.ctx, store.ClearSlackRunGateIfParams{RunID: id, ChannelID: ch, RootTs: root,
				ExpectedGateTs: saTxt("g1"), ExpectedGateGeneration: pgtype.Int4{Int32: 2, Valid: true}})
			return err
		}},
		{"SetSlackGateClosePendingIf", `UPDATE slack_run_messages SET gate_ts = 'g1', gate_state = 'open', gate_generation = 2 WHERE run_id = $1`, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackGateClosePendingIf(fx.ctx, store.SetSlackGateClosePendingIfParams{RunID: id, ChannelID: ch, RootTs: root,
				ExpectedGateTs: saTxt("g1"), ExpectedGateGeneration: pgtype.Int4{Int32: 2, Valid: true}})
			return err
		}},
		{"RecordSlackCardRender", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.RecordSlackCardRender(fx.ctx, store.RecordSlackCardRenderParams{RunID: id, ChannelID: ch, RootTs: root,
				CardFingerprint: saTxt("fp"), CardSeq: pgtype.Int8{Int64: 1, Valid: true}, CardRenderedStatus: saTxt("running|ok")})
			return err
		}},
		{"RecordSlackCardCheck", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.RecordSlackCardCheck(fx.ctx, store.RecordSlackCardCheckParams{RunID: id, ChannelID: ch, RootTs: root,
				CardSeq: pgtype.Int8{Int64: 1, Valid: true}, CardRenderedStatus: saTxt("running|ok")})
			return err
		}},
	}
	for _, c := range cases {
		t.Run("fence/"+c.name, func(t *testing.T) {
			// Positive control on its own anchor: the write is valid with the right coordinates.
			okID, okCh, okRoot, _ := saAnchor(fx)
			if c.seed != "" {
				mustExec(fx.ctx, t, fx.pool, c.seed, okID)
			}
			saOK(t, "right coordinates", c.call(okID, okCh, okRoot))

			id, ch, root, _ := saAnchor(fx)
			if c.seed != "" {
				mustExec(fx.ctx, t, fx.pool, c.seed, id)
			}
			before := saGet(fx, id)
			saNoRows(t, "wrong channel", c.call(id, ch+"x", root))
			saNoRows(t, "wrong root_ts", c.call(id, ch, root+"x"))
			if after := saGet(fx, id); !reflect.DeepEqual(before, after) {
				t.Fatalf("a refused write changed the row:\nbefore %+v\nafter  %+v", before, after)
			}
			if _, err := fx.q.InvalidateSlackRunDelivery(fx.ctx, store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: ch, RootTs: root}); err != nil {
				t.Fatalf("invalidate: %v", err)
			}
			saNoRows(t, "invalidated row", c.call(id, ch, root))
		})
	}

	t.Run("guards/gate generation and revision", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		w := func(gen int32, rev int64) error {
			p := store.SetSlackRunGateGenParams{RunID: id, ChannelID: ch, RootTs: root, GateTs: saTxt("g"), GateState: saTxt("open"),
				GateGeneration: pgtype.Int4{Int32: gen, Valid: true}}
			if rev > 0 {
				p.GateRevision = pgtype.Int8{Int64: rev, Valid: true}
			}
			_, err := fx.q.SetSlackRunGateGen(fx.ctx, p)
			return err
		}
		saOK(t, "gen 2 rev 5", w(2, 5))
		saNoRows(t, "older generation", w(1, 9))
		saNoRows(t, "equal gen, equal revision", w(2, 5))
		saNoRows(t, "equal gen, NULL revision", w(2, 0))
		saOK(t, "equal gen, higher revision", w(2, 6))
		mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_close_pending = true WHERE run_id = $1`, id)
		row, err := fx.q.SetSlackRunGateGen(fx.ctx, store.SetSlackRunGateGenParams{RunID: id, ChannelID: ch, RootTs: root, GateTs: saTxt("g3"),
			GateState: saTxt("open"), GateGeneration: pgtype.Int4{Int32: 3, Valid: true}})
		saOK(t, "newer generation", err)
		if row.GateClosePending {
			t.Fatal("a fresh gate card must clear gate_close_pending")
		}
	})

	t.Run("guards/gate CAS", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_ts = 'g1', gate_state = 'open', gate_generation = 4 WHERE run_id = $1`, id)
		cas := func(ts, state string) (store.SlackRunMessage, error) {
			return fx.q.SetSlackRunGateIf(fx.ctx, store.SetSlackRunGateIfParams{RunID: id, ChannelID: ch, RootTs: root,
				GateTs: saTxt("g1"), GateState: saTxt("reject_pending"), ExpectedGateTs: saTxt(ts), ExpectedGateState: saTxt(state)})
		}
		_, err := cas("other", "open")
		saNoRows(t, "wrong expected gate_ts", err)
		_, err = cas("g1", "reject_pending")
		saNoRows(t, "wrong expected gate_state", err)
		row, err := cas("g1", "open")
		saOK(t, "matching CAS", err)
		if row.GateState.String != "reject_pending" || row.GateGeneration.Int32 != 4 {
			t.Fatalf("CAS must set the state and preserve the generation: %+v", row)
		}
		_, err = cas("g1", "open")
		saNoRows(t, "second CAS (state moved)", err)
	})

	t.Run("guards/milestone count monotonic", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		w := func(n int32) error {
			_, err := fx.q.SetSlackRunMilestoneNotified(fx.ctx, store.SetSlackRunMilestoneNotifiedParams{RunID: id, ChannelID: ch, RootTs: root, Count: pgtype.Int4{Int32: n, Valid: true}})
			return err
		}
		saOK(t, "first count 2", w(2))
		saNoRows(t, "equal count", w(2))
		saNoRows(t, "lower count", w(1))
		saOK(t, "higher count", w(3))
		if got := saGet(fx, id).MilestonesNotifiedCompleted.Int32; got != 3 {
			t.Fatalf("notified count = %d, want 3", got)
		}
	})

	t.Run("guards/limit pause clear at", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		at1, at2 := fixedAt(), fixedAt().Add(time.Hour)
		_, err := fx.q.SetSlackRunLimitPause(fx.ctx, store.SetSlackRunLimitPauseParams{RunID: id, ChannelID: ch, RootTs: root, At: pgtype.Timestamptz{Time: at1, Valid: true}, ParkKind: saTxt("paused")})
		saOK(t, "set", err)
		_, err = fx.q.ClearSlackRunLimitPause(fx.ctx, store.ClearSlackRunLimitPauseParams{RunID: id, ChannelID: ch, RootTs: root, At: pgtype.Timestamptz{Time: at2, Valid: true}})
		saNoRows(t, "stale @at", err)
		if !saGet(fx, id).LimitPausedAt.Valid {
			t.Fatal("a stale clear must leave the marker")
		}
		_, err = fx.q.ClearSlackRunLimitPause(fx.ctx, store.ClearSlackRunLimitPauseParams{RunID: id, ChannelID: ch, RootTs: root, At: pgtype.Timestamptz{Time: at1, Valid: true}})
		saOK(t, "matching @at", err)
		if saGet(fx, id).LimitPausedAt.Valid {
			t.Fatal("the matching clear must clear the marker")
		}
	})

	t.Run("insert is conflict-safe", func(t *testing.T) {
		id, ch, root, orig := saAnchor(fx)
		_, err := fx.q.InsertSlackRunAnchor(fx.ctx, store.InsertSlackRunAnchorParams{RunID: id, ChannelID: "D-other", RootTs: "root-other"})
		saNoRows(t, "second insert for the run", err)
		if after := saGet(fx, id); !reflect.DeepEqual(orig, after) || after.ChannelID != ch || after.RootTs != root {
			t.Fatalf("a conflicting insert must leave the anchor unchanged: %+v vs %+v", orig, after)
		}
		// Render metadata is stored on first insert.
		id2 := fx.run(wpRun{status: "running"})
		row, err := fx.q.InsertSlackRunAnchor(fx.ctx, store.InsertSlackRunAnchorParams{RunID: id2, ChannelID: "D2", RootTs: "r2",
			CardFingerprint: saTxt("fp"), CardSeq: pgtype.Int8{Int64: 7, Valid: true}, CardRenderedStatus: saTxt("running|ok")})
		saOK(t, "insert with metadata", err)
		if row.CardFingerprint.String != "fp" || row.CardSeq.Int64 != 7 || row.CardRenderedStatus.String != "running|ok" {
			t.Fatalf("metadata not stored: %+v", row)
		}
	})

	t.Run("invalidate is idempotent", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		p := store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: ch, RootTs: root}
		_, err := fx.q.InvalidateSlackRunDelivery(fx.ctx, store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: ch + "x", RootTs: root})
		saNoRows(t, "wrong channel", err)
		first, err := fx.q.InvalidateSlackRunDelivery(fx.ctx, p)
		saOK(t, "first", err)
		if !first.DeliveryInvalidatedAt.Valid {
			t.Fatal("first invalidate must stamp delivery_invalidated_at")
		}
		second, err := fx.q.InvalidateSlackRunDelivery(fx.ctx, p)
		saOK(t, "second (already invalidated)", err)
		if !second.DeliveryInvalidatedAt.Time.Equal(first.DeliveryInvalidatedAt.Time) {
			t.Fatalf("second invalidate moved the timestamp: %v -> %v", first.DeliveryInvalidatedAt.Time, second.DeliveryInvalidatedAt.Time)
		}
	})

	t.Run("swap", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_ts='g', gate_state='open', gate_generation=3, gate_revision=4,
			question_id='q', question_ts='qt', card_checked_at=now(), gate_close_pending=true, milestones_notified_completed=2,
			limit_paused_at='2026-01-02T03:04:05Z', park_kind='paused', status_ts='st' WHERE run_id = $1`, id)
		swap := store.SwapSlackRunAnchorParams{RunID: id, OldChannelID: ch, OldRootTs: root, NewChannelID: "D-new", NewRootTs: "root-new",
			CardFingerprint: saTxt("fp2"), CardSeq: pgtype.Int8{Int64: 9, Valid: true}, CardRenderedStatus: saTxt("completed|ok")}

		_, err := fx.q.SwapSlackRunAnchor(fx.ctx, swap)
		saNoRows(t, "swap of a live (not invalidated) anchor", err)
		_, err = fx.q.InvalidateSlackRunDelivery(fx.ctx, store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: ch, RootTs: root})
		saOK(t, "invalidate", err)
		bad := swap
		bad.OldChannelID = ch + "x"
		_, err = fx.q.SwapSlackRunAnchor(fx.ctx, bad)
		saNoRows(t, "wrong old channel", err)
		bad = swap
		bad.OldRootTs = root + "x"
		_, err = fx.q.SwapSlackRunAnchor(fx.ctx, bad)
		saNoRows(t, "wrong old root_ts", err)

		row, err := fx.q.SwapSlackRunAnchor(fx.ctx, swap)
		saOK(t, "swap", err)
		if row.ChannelID != "D-new" || row.RootTs != "root-new" || row.CardFingerprint.String != "fp2" || row.CardSeq.Int64 != 9 || row.CardRenderedStatus.String != "completed|ok" {
			t.Fatalf("new anchor and render metadata not installed: %+v", row)
		}
		if row.GateTs.Valid || row.GateState.Valid || row.GateGeneration.Valid || row.GateRevision.Valid || row.QuestionID.Valid ||
			row.QuestionTs.Valid || row.CardCheckedAt.Valid || row.GateClosePending || row.DeliveryInvalidatedAt.Valid || row.CardFinalAt.Valid {
			t.Fatalf("swap must reset the message-bound state: %+v", row)
		}
		if row.MilestonesNotifiedCompleted.Int32 != 2 || !row.LimitPausedAt.Valid || row.ParkKind.String != "paused" || row.StatusTs.String != "st" {
			t.Fatalf("swap must keep milestones, park marker/kind and status_ts: %+v", row)
		}
		// The swapped anchor is live again, and the old coordinates no longer fence in.
		_, err = fx.q.SetSlackRunQuestion(fx.ctx, store.SetSlackRunQuestionParams{RunID: id, ChannelID: "D-new", RootTs: "root-new", QuestionID: saTxt("q"), QuestionTs: saTxt("t")})
		saOK(t, "write on the new anchor", err)
		_, err = fx.q.SetSlackRunQuestion(fx.ctx, store.SetSlackRunQuestionParams{RunID: id, ChannelID: ch, RootTs: root, QuestionID: saTxt("q"), QuestionTs: saTxt("t")})
		saNoRows(t, "write on the old anchor", err)
	})

	t.Run("gate close bindings", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		i2 := pgtype.Int4{Int32: 2, Valid: true}
		clear := func(ts string, gen pgtype.Int4) (store.SlackRunMessage, error) {
			return fx.q.ClearSlackRunGateIf(fx.ctx, store.ClearSlackRunGateIfParams{RunID: id, ChannelID: ch, RootTs: root, ExpectedGateTs: saTxt(ts), ExpectedGateGeneration: gen})
		}
		pend := func(ts string, gen pgtype.Int4) (store.SlackRunMessage, error) {
			return fx.q.SetSlackGateClosePendingIf(fx.ctx, store.SetSlackGateClosePendingIfParams{RunID: id, ChannelID: ch, RootTs: root, ExpectedGateTs: saTxt(ts), ExpectedGateGeneration: gen})
		}
		mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_ts='g1', gate_state='open', gate_generation=2, gate_revision=8 WHERE run_id = $1`, id)

		_, err := pend("other", i2)
		saNoRows(t, "pending: other gate_ts", err)
		_, err = pend("g1", pgtype.Int4{Int32: 3, Valid: true})
		saNoRows(t, "pending: other generation", err)
		_, err = pend("g1", pgtype.Int4{})
		saNoRows(t, "pending: NULL generation vs stored 2", err)
		row, err := pend("g1", i2)
		saOK(t, "pending: bound gate", err)
		if !row.GateClosePending {
			t.Fatal("gate_close_pending not set")
		}

		_, err = clear("other", i2)
		saNoRows(t, "clear: other gate_ts", err)
		_, err = clear("g1", pgtype.Int4{Int32: 3, Valid: true})
		saNoRows(t, "clear: other generation", err)
		row, err = clear("g1", i2)
		saOK(t, "clear: bound gate", err)
		if row.GateTs.Valid || row.GateState.Valid || row.GateClosePending || row.GateGeneration.Int32 != 2 || row.GateRevision.Int64 != 8 {
			t.Fatalf("clear must null gate_ts/state and pending, keeping generation and revision: %+v", row)
		}

		// A legacy gate (NULL generation) is cleared by a NULL expectation, not by a number.
		mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_ts='g9', gate_state='open', gate_generation=NULL WHERE run_id = $1`, id)
		_, err = clear("g9", i2)
		saNoRows(t, "clear legacy: numeric expectation vs NULL", err)
		_, err = clear("g9", pgtype.Int4{})
		saOK(t, "clear legacy: NULL expectation", err)
	})

	t.Run("card render and check", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		one := pgtype.Int8{Int64: 1, Valid: true}
		row, err := fx.q.RecordSlackCardRender(fx.ctx, store.RecordSlackCardRenderParams{RunID: id, ChannelID: ch, RootTs: root,
			CardFingerprint: saTxt("fp"), CardSeq: one, CardRenderedStatus: saTxt("running|ok")})
		saOK(t, "render", err)
		if !row.CardCheckedAt.Valid || row.CardFinalAt.Valid || row.CardFingerprint.String != "fp" {
			t.Fatalf("non-final render: %+v", row)
		}
		row, err = fx.q.RecordSlackCardCheck(fx.ctx, store.RecordSlackCardCheckParams{RunID: id, ChannelID: ch, RootTs: root,
			CardSeq: pgtype.Int8{Int64: 2, Valid: true}, CardRenderedStatus: saTxt("completed|ok"), Final: true})
		saOK(t, "final check", err)
		if row.CardSeq.Int64 != 2 || row.CardFingerprint.String != "fp" || !row.CardFinalAt.Valid {
			t.Fatalf("check must advance seq/status, keep the fingerprint and stamp final: %+v", row)
		}
		finalAt := row.CardFinalAt.Time
		row, err = fx.q.RecordSlackCardRender(fx.ctx, store.RecordSlackCardRenderParams{RunID: id, ChannelID: ch, RootTs: root,
			CardFingerprint: saTxt("fp2"), CardSeq: pgtype.Int8{Int64: 3, Valid: true}, CardRenderedStatus: saTxt("completed|ok"), Final: true})
		saOK(t, "second final render", err)
		if !row.CardFinalAt.Time.Equal(finalAt) {
			t.Fatalf("card_final_at must keep its first value: %v -> %v", finalAt, row.CardFinalAt.Time)
		}
	})
}

// ListSlackCardRunsForUser backs the link-confirmed hook: the user's own non-terminal repo-backed
// runs of a kind that gets a card, newest first and bounded.
func TestListSlackCardRunsForUserLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	excluded := []string{"chat", "cross_check", "judge", "self_improve"}
	live := fx.run(wpRun{status: "running"})
	waiting := fx.run(wpRun{status: "awaiting_approval"})
	queued := fx.run(wpRun{status: "queued"})
	fx.run(wpRun{status: "completed"})
	fx.run(wpRun{status: "failed"})
	fx.run(wpRun{status: "cancelled"})
	fx.run(wpRun{status: "running", kind: "self_improve"})

	// Another user's live run on the same repo is never listed.
	other := saUser(fx, true)
	fx.iid++
	mustExec(fx.ctx, t, fx.pool, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status)
		VALUES ($1, $2, $3, $4, 't', 'd', 'running')`, uuid.New(), other, fx.repoID, fx.iid)

	ids, err := fx.q.ListSlackCardRunsForUser(fx.ctx, store.ListSlackCardRunsForUserParams{UserID: fx.userID, ExcludedKinds: excluded})
	if err != nil {
		t.Fatalf("ListSlackCardRunsForUser: %v", err)
	}
	got := map[uuid.UUID]bool{}
	for _, id := range ids {
		got[id] = true
	}
	if len(ids) != 3 || !got[live] || !got[waiting] || !got[queued] {
		t.Fatalf("want exactly the three non-terminal issue runs of the user, got %v", ids)
	}

	// The exclusion list is the caller's: without self_improve in it the run is listed.
	ids, err = fx.q.ListSlackCardRunsForUser(fx.ctx, store.ListSlackCardRunsForUserParams{UserID: fx.userID, ExcludedKinds: []string{"chat"}})
	if err != nil || len(ids) != 4 {
		t.Fatalf("a kind the caller does not exclude must be listed: %v err=%v", ids, err)
	}

	// Bounded.
	for i := 0; i < 205; i++ {
		fx.run(wpRun{status: "queued"})
	}
	ids, err = fx.q.ListSlackCardRunsForUser(fx.ctx, store.ListSlackCardRunsForUserParams{UserID: fx.userID, ExcludedKinds: excluded})
	if err != nil || len(ids) != 200 {
		t.Fatalf("the list is bounded to 200, got %d err=%v", len(ids), err)
	}
}

// ---- PRD #4845 M4: the card reconcile sweep's claim -------------------------------------------

var sweepExcludedKinds = []string{"chat", "cross_check", "judge", "self_improve"}

// swRun seeds a run of the given status and kind with its anchor and no card state: a legacy row.
func swRun(fx *wpFixture, status, kind string) uuid.UUID {
	fx.t.Helper()
	id := fx.run(wpRun{status: status, kind: kind})
	if _, err := fx.q.InsertSlackRunAnchor(fx.ctx, store.InsertSlackRunAnchorParams{
		RunID: id, ChannelID: "D-" + id.String(), RootTs: "root-" + id.String(),
	}); err != nil {
		fx.t.Fatalf("InsertSlackRunAnchor: %v", err)
	}
	return id
}

// swQuiet makes the anchor's card current: the run's seq and `status|health` rendered, checked now.
func swQuiet(fx *wpFixture, id uuid.UUID) {
	fx.t.Helper()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE slack_run_messages m
		SET card_fingerprint = 'fp', card_seq = r.last_seq, card_rendered_status = r.status || '|' || r.health, card_checked_at = now()
		FROM runs r WHERE r.id = m.run_id AND m.run_id = $1`, id)
}

func swSet(fx *wpFixture, id uuid.UUID, set string, args ...any) {
	fx.t.Helper()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE slack_run_messages SET `+set+` WHERE run_id = $1`, append([]any{id}, args...)...)
}

func swRunSet(fx *wpFixture, id uuid.UUID, set string, args ...any) {
	fx.t.Helper()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET `+set+` WHERE id = $1`, append([]any{id}, args...)...)
}

func swMsg(fx *wpFixture, id uuid.UUID, seq int, kind, payload string) {
	fx.t.Helper()
	mustExec(fx.ctx, fx.t, fx.pool, `INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, $2, $3, $4::jsonb)`, id, seq, kind, payload)
}

func swClaim(fx *wpFixture) map[uuid.UUID]store.ClaimSlackCardSweepRow {
	fx.t.Helper()
	rows, err := fx.q.ClaimSlackCardSweep(fx.ctx, sweepExcludedKinds)
	if err != nil {
		fx.t.Fatalf("ClaimSlackCardSweep: %v", err)
	}
	out := map[uuid.UUID]store.ClaimSlackCardSweepRow{}
	for _, r := range rows {
		out[r.RunID] = r
	}
	return out
}

// swWant asserts the claim returned the run with exactly these flags.
func swWant(t *testing.T, got map[uuid.UUID]store.ClaimSlackCardSweepRow, id uuid.UUID, card, thread, invalidated bool) {
	t.Helper()
	r, ok := got[id]
	if !ok {
		t.Fatalf("run %s must be claimed", id)
	}
	if r.NeedsCard != card || r.NeedsThread != thread || r.Invalidated != invalidated {
		t.Fatalf("flags for %s: card=%v thread=%v invalidated=%v, want %v %v %v", id, r.NeedsCard, r.NeedsThread, r.Invalidated, card, thread, invalidated)
	}
}

func swNot(t *testing.T, got map[uuid.UUID]store.ClaimSlackCardSweepRow, what string, id uuid.UUID) {
	t.Helper()
	if _, ok := got[id]; ok {
		t.Fatalf("%s must not be claimed", what)
	}
}

func TestClaimSlackCardSweepLiveDB(t *testing.T) {
	t.Run("a current quiet card is not selected", func(t *testing.T) {
		fx := newWPFixture(t)
		id := swRun(fx, "running", "issue")
		swQuiet(fx, id)
		swNot(t, swClaim(fx), "a current card", id)
	})

	t.Run("card clauses", func(t *testing.T) {
		fx := newWPFixture(t)
		mk := func(mod func(id uuid.UUID)) uuid.UUID {
			id := swRun(fx, "running", "issue")
			swRunSet(fx, id, "last_seq = 5")
			swQuiet(fx, id)
			mod(id)
			return id
		}
		noSeq := mk(func(id uuid.UUID) { swSet(fx, id, "card_seq = NULL") })
		behind := mk(func(id uuid.UUID) { swSet(fx, id, "card_seq = 4") })
		statusDiff := mk(func(id uuid.UUID) { swSet(fx, id, "card_rendered_status = 'queued|ok'") })
		healthDiff := mk(func(id uuid.UUID) { swRunSet(fx, id, "health = 'stalled'") })
		neverChecked := mk(func(id uuid.UUID) { swSet(fx, id, "card_checked_at = NULL") })
		stale := mk(func(id uuid.UUID) { swSet(fx, id, "card_checked_at = now() - interval '11 minutes'") })
		recent := mk(func(id uuid.UUID) { swSet(fx, id, "card_checked_at = now() - interval '9 minutes'") })
		got := swClaim(fx)
		for name, id := range map[string]uuid.UUID{"card_seq NULL": noSeq, "seq behind": behind, "status differs": statusDiff,
			"health differs": healthDiff, "never checked": neverChecked, "checked over 10 minutes ago": stale} {
			t.Run(name, func(t *testing.T) { swWant(t, got, id, true, false, false) })
		}
		swNot(t, got, "a card checked 9 minutes ago", recent)
	})

	t.Run("managed terminal not final is a card candidate", func(t *testing.T) {
		fx := newWPFixture(t)
		id := swRun(fx, "completed", "issue")
		swQuiet(fx, id)
		swSet(fx, id, "card_rendered_status = 'running|ok'") // the final edit never landed
		swWant(t, swClaim(fx), id, true, false, false)
	})

	t.Run("invalidated is always selected", func(t *testing.T) {
		fx := newWPFixture(t)
		live := swRun(fx, "running", "issue")
		swQuiet(fx, live)
		finalCard := swRun(fx, "completed", "issue")
		swQuiet(fx, finalCard)
		swSet(fx, finalCard, "card_final_at = now()")
		neverCarded := swRun(fx, "failed", "issue") // terminal, legacy: no fingerprint
		for _, id := range []uuid.UUID{live, finalCard, neverCarded} {
			swSet(fx, id, "delivery_invalidated_at = now()")
		}
		got := swClaim(fx)
		for _, id := range []uuid.UUID{live, finalCard, neverCarded} {
			swWant(t, got, id, true, false, true)
		}
	})

	t.Run("exclusions", func(t *testing.T) {
		fx := newWPFixture(t)
		target := fx.run(wpRun{status: "running"})
		for _, kind := range sweepExcludedKinds {
			// An issue-shaped run reshaped to the kind, every other selection clause set: only the kind excludes it.
			id := swRun(fx, "running", "issue")
			swSet(fx, id, "delivery_invalidated_at = now(), gate_close_pending = true")
			switch kind {
			case "chat":
				swRunSet(fx, id, "kind = 'chat', repo_id = NULL, issue_iid = NULL")
			case "judge":
				swRunSet(fx, id, "kind = 'judge', repo_id = NULL, issue_iid = NULL, target_run_id = $2", target)
			case "cross_check":
				swRunSet(fx, id, "kind = 'cross_check', issue_iid = NULL, target_run_id = $2, report_only = true, budget_wall_seconds = 600", target)
			default:
				swRunSet(fx, id, "kind = $2", kind)
			}
		}
		swRun(fx, "completed", "issue") // a historical terminal anchor, never carded
		finalQuiet := swRun(fx, "completed", "issue")
		swQuiet(fx, finalQuiet)
		swSet(fx, finalQuiet, "card_final_at = now(), card_seq = 0, card_rendered_status = 'running|ok', card_checked_at = now() - interval '1 hour'")
		if got := swClaim(fx); len(got) != 0 {
			t.Fatalf("nothing here may be claimed, got %d rows", len(got))
		}
	})

	t.Run("the excluded kinds are the caller's list", func(t *testing.T) {
		fx := newWPFixture(t)
		id := swRun(fx, "running", "issue")
		rows, err := fx.q.ClaimSlackCardSweep(fx.ctx, []string{"issue"})
		if err != nil || len(rows) != 0 {
			t.Fatalf("a kind in the caller's list is excluded: %v err=%v", rows, err)
		}
		swWant(t, swClaim(fx), id, true, false, false)
	})

	t.Run("a legacy row of a non-terminal run is selected, a terminal one is not", func(t *testing.T) {
		fx := newWPFixture(t)
		live := swRun(fx, "awaiting_input", "issue")
		done := swRun(fx, "cancelled", "issue")
		got := swClaim(fx)
		swWant(t, got, live, true, false, false)
		swNot(t, got, "a never-carded terminal anchor", done)
	})

	t.Run("thread clauses", func(t *testing.T) {
		fx := newWPFixture(t)
		quiet := func(status string) uuid.UUID {
			id := swRun(fx, status, "issue")
			swQuiet(fx, id)
			return id
		}
		// Missing gate, arm 1: more plan messages than the card's generation (NULL counts as 0).
		gateNew := quiet("awaiting_approval")
		swMsg(fx, gateNew, 1, "plan", `{}`)
		gateNext := quiet("awaiting_approval")
		swMsg(fx, gateNext, 1, "plan", `{}`)
		swMsg(fx, gateNext, 2, "plan", `{}`)
		swSet(fx, gateNext, "gate_ts = 'g', gate_generation = 1")
		// Arm 2: the run's gate revision is above the card's stamped one.
		gateRev := quiet("awaiting_approval")
		swMsg(fx, gateRev, 1, "plan", `{}`)
		swRunSet(fx, gateRev, "gate_revision = 3")
		swSet(fx, gateRev, "gate_ts = 'g', gate_generation = 1, gate_revision = 2")
		// Not missing: the card carries the generation and revision; a legacy NULL revision never counts.
		gateCurrent := quiet("awaiting_approval")
		swMsg(fx, gateCurrent, 1, "plan", `{}`)
		swRunSet(fx, gateCurrent, "gate_revision = 3")
		swSet(fx, gateCurrent, "gate_ts = 'g', gate_generation = 1, gate_revision = 3")
		gateLegacyRev := quiet("awaiting_approval")
		swMsg(fx, gateLegacyRev, 1, "plan", `{}`)
		swRunSet(fx, gateLegacyRev, "gate_revision = 3")
		swSet(fx, gateLegacyRev, "gate_ts = 'g', gate_generation = 1")
		noPlan := quiet("awaiting_approval") // no plan message yet: nothing to post
		// Missing question.
		qNew := quiet("awaiting_input")
		swMsg(fx, qNew, 1, "question", `{"question_id":"q2"}`)
		swSet(fx, qNew, "question_id = 'q1', question_ts = 't'")
		qFirst := quiet("awaiting_input")
		swMsg(fx, qFirst, 1, "question", `{"question_id":"q1"}`)
		qCurrent := quiet("awaiting_input")
		swMsg(fx, qCurrent, 1, "question", `{"question_id":"q1"}`)
		swSet(fx, qCurrent, "question_id = 'q1', question_ts = 't'")
		qNone := quiet("awaiting_input") // no question message: the notifier waits for a later event
		// Close pending and an open gate while not awaiting approval; both on a FINAL card.
		closePending := swRun(fx, "completed", "issue")
		swQuiet(fx, closePending)
		swSet(fx, closePending, "card_final_at = now(), gate_close_pending = true")
		openGate := swRun(fx, "failed", "issue")
		swQuiet(fx, openGate)
		swSet(fx, openGate, "card_final_at = now(), gate_ts = 'g'")
		openGateLive := quiet("running")
		swSet(fx, openGateLive, "gate_ts = 'g'")

		got := swClaim(fx)
		for name, id := range map[string]uuid.UUID{"plan newer than a NULL generation": gateNew, "plan newer than generation 1": gateNext,
			"revision advanced": gateRev, "new question": qNew, "first question": qFirst,
			"close pending (final card)": closePending, "open gate on a final card": openGate, "open gate while running": openGateLive} {
			t.Run(name, func(t *testing.T) { swWant(t, got, id, false, true, false) })
		}
		for name, id := range map[string]uuid.UUID{"gate current": gateCurrent, "legacy NULL revision": gateLegacyRev,
			"no plan message": noPlan, "question current": qCurrent, "no question message": qNone} {
			swNot(t, got, name, id)
		}
	})

	t.Run("the claim marks every returned row and a second claim moves on", func(t *testing.T) {
		fx := newWPFixture(t)
		before := time.Now().Add(-time.Second)
		var ids []uuid.UUID
		for i := 0; i < 3; i++ {
			ids = append(ids, swRun(fx, "running", "issue"))
		}
		got := swClaim(fx)
		for _, id := range ids {
			swWant(t, got, id, true, false, false)
			row := saGet(fx, id)
			if !row.CardCheckedAt.Valid || row.CardCheckedAt.Time.Before(before) {
				t.Fatalf("the claim must stamp card_checked_at on every returned row: %+v", row.CardCheckedAt)
			}
		}
	})

	t.Run("ordered by card_checked_at NULLS FIRST, at most 100, two ticks cover all", func(t *testing.T) {
		fx := newWPFixture(t)
		var ids []uuid.UUID
		for i := 0; i < 102; i++ {
			ids = append(ids, swRun(fx, "running", "issue"))
		}
		// ids[0]: never checked. ids[1..100]: checked i hours ago (older = earlier). ids[101]: just now.
		for i := 1; i <= 100; i++ {
			swSet(fx, ids[i], fmt.Sprintf("card_checked_at = now() - interval '%d hours'", i+1))
		}
		swSet(fx, ids[101], "card_checked_at = now()")
		// ids[1] is the second newest: both it and ids[101] are the ones a 100-row claim leaves out.
		swSet(fx, ids[1], "card_checked_at = now() - interval '30 minutes'")
		first := swClaim(fx)
		if len(first) != 100 {
			t.Fatalf("a claim is bounded to 100 rows, got %d", len(first))
		}
		swWant(t, first, ids[0], true, false, false)
		swNot(t, first, "the newest-checked row", ids[101])
		swNot(t, first, "the second newest-checked row", ids[1])
		second := swClaim(fx)
		swWant(t, second, ids[101], true, false, false)
		swWant(t, second, ids[1], true, false, false)
		seen := map[uuid.UUID]bool{}
		for id := range first {
			seen[id] = true
		}
		for id := range second {
			seen[id] = true
		}
		if len(seen) != 102 {
			t.Fatalf("two ticks must cover all 102 rows, covered %d", len(seen))
		}
	})
}
