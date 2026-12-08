package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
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
		{"SetSlackRunGateGenUnclaimed", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunGateGenUnclaimed(fx.ctx, store.SetSlackRunGateGenUnclaimedParams{RunID: id, ChannelID: ch, RootTs: root,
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
		{"SetSlackRunLimitPauseSuppressed", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunLimitPauseSuppressed(fx.ctx, store.SetSlackRunLimitPauseSuppressedParams{RunID: id, ChannelID: ch, RootTs: root,
				At: pgtype.Timestamptz{Time: fixedAt(), Valid: true}, ParkKind: saTxt("limit_wait")})
			return err
		}},
		{"ClearSlackRunLimitPause", `UPDATE slack_run_messages SET limit_paused_at = '2026-01-02T03:04:05Z' WHERE run_id = $1`, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.ClearSlackRunLimitPause(fx.ctx, store.ClearSlackRunLimitPauseParams{RunID: id, ChannelID: ch, RootTs: root,
				At: pgtype.Timestamptz{Time: fixedAt(), Valid: true}})
			return err
		}},
		{"SetSlackRunQuestion", ``, func(id uuid.UUID, ch, root string) error {
			_, err := fx.q.SetSlackRunQuestion(fx.ctx, store.SetSlackRunQuestionParams{RunID: id, ChannelID: ch, RootTs: root,
				QuestionID: saTxt("q1"), QuestionTs: saTxt("qts1"), QuestionDigest: saTxt("abcd0123abcd0123")})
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
			p := store.SetSlackRunGateGenUnclaimedParams{RunID: id, ChannelID: ch, RootTs: root, GateTs: saTxt("g"), GateState: saTxt("open"),
				GateGeneration: pgtype.Int4{Int32: gen, Valid: true}}
			if rev > 0 {
				p.GateRevision = pgtype.Int8{Int64: rev, Valid: true}
			}
			_, err := fx.q.SetSlackRunGateGenUnclaimed(fx.ctx, p)
			return err
		}
		saOK(t, "gen 2 rev 5", w(2, 5))
		saNoRows(t, "older generation", w(1, 9))
		saNoRows(t, "equal gen, equal revision", w(2, 5))
		saNoRows(t, "equal gen, NULL revision", w(2, 0))
		saOK(t, "equal gen, higher revision", w(2, 6))
		mustExec(fx.ctx, t, fx.pool, `UPDATE slack_run_messages SET gate_close_pending = true WHERE run_id = $1`, id)
		row, err := fx.q.SetSlackRunGateGenUnclaimed(fx.ctx, store.SetSlackRunGateGenUnclaimedParams{RunID: id, ChannelID: ch, RootTs: root, GateTs: saTxt("g3"),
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
			question_id='q', question_ts='qt', question_digest='abcd0123abcd0123', card_checked_at=now(), gate_close_pending=true, milestones_notified_completed=2,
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
			row.QuestionTs.Valid || row.QuestionDigest.Valid || row.CardCheckedAt.Valid || row.GateClosePending || row.DeliveryInvalidatedAt.Valid || row.CardFinalAt.Valid {
			t.Fatalf("swap must reset the message-bound state: %+v", row)
		}
		if row.MilestonesNotifiedCompleted.Int32 != 2 || !row.LimitPausedAt.Valid || row.ParkKind.String != "paused" || row.StatusTs.String != "st" {
			t.Fatalf("swap must keep milestones, park marker/kind and status_ts: %+v", row)
		}
		// The swapped anchor is live again, and the old coordinates no longer fence in.
		_, err = fx.q.SetSlackRunQuestion(fx.ctx, store.SetSlackRunQuestionParams{RunID: id, ChannelID: "D-new", RootTs: "root-new", QuestionID: saTxt("q"), QuestionTs: saTxt("t"), QuestionDigest: saTxt("none")})
		saOK(t, "write on the new anchor", err)
		_, err = fx.q.SetSlackRunQuestion(fx.ctx, store.SetSlackRunQuestionParams{RunID: id, ChannelID: ch, RootTs: root, QuestionID: saTxt("q"), QuestionTs: saTxt("t"), QuestionDigest: saTxt("none")})
		saNoRows(t, "write on the old anchor", err)
	})

	t.Run("set stores the digest and clear-if retires all three", func(t *testing.T) {
		id, ch, root, _ := saAnchor(fx)
		set := func(digest string) store.SlackRunMessage {
			row, err := fx.q.SetSlackRunQuestion(fx.ctx, store.SetSlackRunQuestionParams{RunID: id, ChannelID: ch, RootTs: root,
				QuestionID: saTxt("q1"), QuestionTs: saTxt("t1"), QuestionDigest: saTxt(digest)})
			saOK(t, "set "+digest, err)
			return row
		}
		if row := set("0123456789abcdef"); row.QuestionDigest.String != "0123456789abcdef" || !row.QuestionDigest.Valid {
			t.Fatalf("hex digest not stored: %+v", row)
		}
		if row := set(runquestion.NoPayloadDigest); row.QuestionDigest.String != runquestion.NoPayloadDigest || !row.QuestionDigest.Valid {
			t.Fatalf("sentinel not stored: %+v", row)
		}
		clear := func(c, r, qid, qts string) error {
			_, err := fx.q.ClearSlackRunQuestionIf(fx.ctx, store.ClearSlackRunQuestionIfParams{RunID: id, ChannelID: c, RootTs: r, QuestionID: qid, QuestionTs: qts})
			return err
		}
		saNoRows(t, "mismatched question_ts", clear(ch, root, "q1", "other"))
		saNoRows(t, "mismatched question_id", clear(ch, root, "other", "t1"))
		saNoRows(t, "wrong root", clear(ch, root+"x", "q1", "t1"))
		if got := saGet(fx, id); got.QuestionID.String != "q1" || got.QuestionTs.String != "t1" || !got.QuestionDigest.Valid {
			t.Fatalf("a refused clear must leave the card recorded: %+v", got)
		}
		saOK(t, "matching clear", clear(ch, root, "q1", "t1"))
		if got := saGet(fx, id); got.QuestionID.Valid || got.QuestionTs.Valid || got.QuestionDigest.Valid {
			t.Fatalf("clear must null id, ts and digest: %+v", got)
		}
		saNoRows(t, "second clear (already cleared)", clear(ch, root, "q1", "t1"))

		// An invalidated anchor is fenced out.
		set("0123456789abcdef")
		_, err := fx.q.InvalidateSlackRunDelivery(fx.ctx, store.InvalidateSlackRunDeliveryParams{RunID: id, ChannelID: ch, RootTs: root})
		saOK(t, "invalidate", err)
		saNoRows(t, "invalidated anchor", clear(ch, root, "q1", "t1"))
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
// runs of a kind that gets a card, one keyset page (200) at a time.
func TestListSlackCardRunsForUserLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	excluded := []string{"chat", "cross_check", "judge", "self_improve"}
	live := fx.run(wpRun{status: "running"})
	waiting := fx.run(wpRun{status: "awaiting_approval"})
	queued := fx.run(wpRun{status: "queued"})
	fx.run(wpRun{status: "completed"})
	fx.run(wpRun{status: "failed"})
	fx.run(wpRun{status: "cancelled"})
	selfImprove := fx.run(wpRun{status: "running", kind: "self_improve"})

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
	if err != nil {
		t.Fatalf("ListSlackCardRunsForUser: %v", err)
	}
	got = map[uuid.UUID]bool{}
	for _, id := range ids {
		got[id] = true
	}
	if len(ids) != 4 {
		t.Fatalf("want exactly the four non-terminal runs of the user, got %v", ids)
	}
	for name, id := range map[string]uuid.UUID{"live": live, "waiting": waiting, "queued": queued, "self_improve": selfImprove} {
		if !got[id] {
			t.Fatalf("a kind the caller does not exclude must be listed: %s run %s is missing from %v", name, id, ids)
		}
	}

	// Paged by run id, 200 per page: every run is returned exactly once across the pages, however
	// many the user has, in ascending id order.
	want := map[uuid.UUID]bool{live: true, waiting: true, queued: true}
	for i := 0; i < 205; i++ {
		want[fx.run(wpRun{status: "queued"})] = true
	}
	seen := map[uuid.UUID]bool{}
	var after uuid.UUID
	pages := 0
	for {
		ids, err = fx.q.ListSlackCardRunsForUser(fx.ctx, store.ListSlackCardRunsForUserParams{UserID: fx.userID, ExcludedKinds: excluded, AfterID: after})
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if len(ids) == 0 {
			break
		}
		if len(ids) > 200 {
			t.Fatalf("a page is bounded to 200, got %d", len(ids))
		}
		prev := after
		for _, id := range ids {
			if seen[id] || bytes.Compare(id[:], prev[:]) <= 0 {
				t.Fatalf("run %s repeated or out of order after %s", id, prev)
			}
			seen[id] = true
			prev = id
		}
		after = ids[len(ids)-1]
		pages++
	}
	if pages != 2 || len(seen) != len(want) {
		t.Fatalf("208 runs must span two pages with none skipped: pages=%d seen=%d want=%d", pages, len(seen), len(want))
	}
	for id := range want {
		if !seen[id] {
			t.Fatalf("run %s was skipped by the paging", id)
		}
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

// swFixture is a fixture whose owner is deliverable (active, notify on, confirmed link, resolved
// id), so its runs pass the claim's delivery predicate.
func swFixture(t *testing.T) *wpFixture {
	t.Helper()
	fx := newWPFixture(t)
	swOwner(fx, swDeliverable(fx))
	return fx
}

// swDeliverable is the owner update that makes a run deliverable. The resolved Slack id is unique
// on users, so it carries the fixture's own user id: a killed run leaves no id a rerun collides with.
func swDeliverable(fx *wpFixture) string {
	return `slack_notify = true, slack_resolved_id = 'U-sweep-` + fx.userID.String() + `', slack_link_confirmed_at = now(), is_active = true`
}

func swOwner(fx *wpFixture, set string) {
	fx.t.Helper()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE users SET `+set+` WHERE id = $1`, fx.userID)
}

// swClaim runs one claim on the pool and keeps the rows of this fixture's runs: the database is
// shared with other tests, so assertions never read a foreign row.
func swClaim(fx *wpFixture) map[uuid.UUID]store.ClaimSlackCardSweepRow {
	fx.t.Helper()
	return swClaimWith(fx, fx.q)
}

func swClaimWith(fx *wpFixture, q *store.Queries) map[uuid.UUID]store.ClaimSlackCardSweepRow {
	fx.t.Helper()
	rows, err := q.ClaimSlackCardSweep(fx.ctx, sweepExcludedKinds)
	if err != nil {
		fx.t.Fatalf("ClaimSlackCardSweep: %v", err)
	}
	mine := map[uuid.UUID]bool{}
	ids, err := fx.pool.Query(fx.ctx, `SELECT id FROM runs WHERE user_id = $1`, fx.userID)
	if err != nil {
		fx.t.Fatalf("list fixture runs: %v", err)
	}
	for ids.Next() {
		var id uuid.UUID
		if err := ids.Scan(&id); err != nil {
			fx.t.Fatalf("scan: %v", err)
		}
		mine[id] = true
	}
	ids.Close()
	out := map[uuid.UUID]store.ClaimSlackCardSweepRow{}
	for _, r := range rows {
		if mine[r.RunID] {
			out[r.RunID] = r
		}
	}
	return out
}

// swTx opens a transaction on its own pool connection, in which every anchor that is not this
// fixture's is deleted (the delete is rolled back, and its row locks make a concurrent claim skip
// those rows), so a cap or ordering assertion sees only the fixture's anchors. The returned
// Queries run on the transaction; it is rolled back at cleanup. The DELETE takes a row lock on every
// foreign anchor that lasts until that rollback: a claim in another session (a parallel test, a
// running api) skips them under FOR UPDATE SKIP LOCKED, and a writer to one of them waits, so the
// transaction must stay short and always end in the cleanup rollback.
func swTx(fx *wpFixture) *store.Queries {
	fx.t.Helper()
	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		fx.t.Fatalf("begin: %v", err)
	}
	fx.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(fx.ctx, `DELETE FROM slack_run_messages WHERE run_id NOT IN (SELECT id FROM runs WHERE user_id = $1)`, fx.userID); err != nil {
		fx.t.Fatalf("clear foreign anchors: %v", err)
	}
	return store.New(tx)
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
		fx := swFixture(t)
		id := swRun(fx, "running", "issue")
		swQuiet(fx, id)
		swNot(t, swClaim(fx), "a current card", id)
	})

	t.Run("card clauses", func(t *testing.T) {
		fx := swFixture(t)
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
		fx := swFixture(t)
		id := swRun(fx, "completed", "issue")
		swQuiet(fx, id)
		swSet(fx, id, "card_rendered_status = 'running|ok'") // the final edit never landed
		swWant(t, swClaim(fx), id, true, false, false)
	})

	t.Run("invalidated is always selected", func(t *testing.T) {
		fx := swFixture(t)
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
		fx := swFixture(t)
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
		fx := swFixture(t)
		id := swRun(fx, "running", "issue")
		q := swTx(fx)
		rows, err := q.ClaimSlackCardSweep(fx.ctx, []string{"issue"})
		if err != nil {
			t.Fatalf("ClaimSlackCardSweep: %v", err)
		}
		for _, r := range rows {
			if r.RunID == id {
				t.Fatalf("a kind in the caller's list is excluded, but run %s was claimed", id)
			}
		}
		swWant(t, swClaimWith(fx, q), id, true, false, false)
	})

	t.Run("a legacy row of a non-terminal run is selected, a terminal one is not", func(t *testing.T) {
		fx := swFixture(t)
		live := swRun(fx, "awaiting_input", "issue")
		done := swRun(fx, "cancelled", "issue")
		got := swClaim(fx)
		swWant(t, got, live, true, false, false)
		swNot(t, got, "a never-carded terminal anchor", done)
	})

	// The reviewer's probe: a never-carded terminal anchor with a gate still recorded and a pending
	// close is untouched by every clause (its drain would close the gate and mark the card writer into
	// editing the legacy root); the same row once carded, or invalidated, is claimed.
	t.Run("a never-carded terminal anchor is untouched by every clause", func(t *testing.T) {
		fx := swFixture(t)
		ids := map[string]uuid.UUID{}
		for _, status := range []string{"completed", "failed", "cancelled"} {
			id := swRun(fx, status, "issue")
			swSet(fx, id, "gate_ts = 'g', gate_generation = 1, gate_close_pending = true")
			ids[status] = id
		}
		got := swClaim(fx)
		for status, id := range ids {
			swNot(t, got, "a never-carded "+status+" anchor with an open gate and a pending close", id)
		}
		carded := swRun(fx, "completed", "issue")
		swQuiet(fx, carded)
		swSet(fx, carded, "gate_ts = 'g', gate_generation = 1, gate_close_pending = true, card_final_at = now()")
		invalidated := swRun(fx, "failed", "issue")
		swSet(fx, invalidated, "gate_ts = 'g', gate_close_pending = true, delivery_invalidated_at = now()")
		got = swClaim(fx)
		swWant(t, got, carded, false, true, false)
		swWant(t, got, invalidated, true, true, true)
	})

	t.Run("an undeliverable owner's eligible row is not claimed until the owner relinks", func(t *testing.T) {
		fx := swFixture(t)
		id := swRun(fx, "running", "issue")
		swWant(t, swClaim(fx), id, true, false, false)
		for name, set := range map[string]string{
			"unlinked":       `slack_link_confirmed_at = NULL`,
			"opted out":      `slack_notify = false`,
			"no resolved id": `slack_resolved_id = NULL`,
			"deactivated":    `is_active = false`,
		} {
			swOwner(fx, swDeliverable(fx))
			swOwner(fx, set)
			swNot(t, swClaim(fx), name+" owner's row", id)
		}
		swOwner(fx, swDeliverable(fx))
		swWant(t, swClaim(fx), id, true, false, false)
	})

	t.Run("status_changed separates a status or health change from telemetry-only drift", func(t *testing.T) {
		fx := swFixture(t)
		mk := func(mod func(id uuid.UUID)) uuid.UUID {
			id := swRun(fx, "running", "issue")
			swRunSet(fx, id, "last_seq = 5")
			swQuiet(fx, id)
			mod(id)
			return id
		}
		seqBehind := mk(func(id uuid.UUID) { swSet(fx, id, "card_seq = 4") })
		stale := mk(func(id uuid.UUID) { swSet(fx, id, "card_checked_at = now() - interval '11 minutes'") })
		statusDiff := mk(func(id uuid.UUID) { swSet(fx, id, "card_rendered_status = 'queued|ok'") })
		healthDiff := mk(func(id uuid.UUID) { swRunSet(fx, id, "health = 'stalled'") })
		legacy := swRun(fx, "running", "issue")
		got := swClaim(fx)
		for name, c := range map[string]struct {
			id   uuid.UUID
			want bool
		}{"seq behind": {seqBehind, false}, "stale check": {stale, false}, "status differs": {statusDiff, true},
			"health differs": {healthDiff, true}, "never carded": {legacy, true}} {
			if r, ok := got[c.id]; !ok || r.StatusChanged != c.want {
				t.Fatalf("%s: claimed=%v status_changed=%v, want %v", name, ok, r.StatusChanged, c.want)
			}
		}
	})

	t.Run("two concurrent claims never share a row while the first still holds its locks", func(t *testing.T) {
		fx := swFixture(t)
		var ids []uuid.UUID
		for i := 0; i < 120; i++ {
			ids = append(ids, swRun(fx, "running", "issue"))
		}
		q1 := swTx(fx) // holds its 100 claimed rows locked until rollback
		first := swClaimWith(fx, q1)
		tx2, err := fx.pool.Begin(fx.ctx)
		if err != nil {
			t.Fatalf("begin second: %v", err)
		}
		defer func() { _ = tx2.Rollback(context.Background()) }()
		second := swClaimWith(fx, store.New(tx2))
		if len(first) != 100 || len(second) != 20 {
			t.Fatalf("the first claim takes the cap and the second the rest: %d and %d", len(first), len(second))
		}
		for id := range second {
			if _, dup := first[id]; dup {
				t.Fatalf("run %s was claimed by both transactions", id)
			}
		}
		for _, id := range ids {
			_, a := first[id]
			_, b := second[id]
			if !a && !b {
				t.Fatalf("run %s was claimed by neither", id)
			}
		}
	})

	t.Run("thread clauses", func(t *testing.T) {
		fx := swFixture(t)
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
		// Not missing: the card carries the generation and revision. A stored NULL revision reads as 0
		// (gateLegacyRev below is selected: a swapped or legacy anchor still owes the run's gate).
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
		swSet(fx, qCurrent, "question_id = 'q1', question_ts = 't', question_digest = 'abcd0123abcd0123'")
		// Issue #4869: the current question recorded with no digest (legacy) is untrusted and re-carded;
		// one recorded with the no-payload sentinel is trusted as recorded.
		qLegacy := quiet("awaiting_input")
		swMsg(fx, qLegacy, 1, "question", `{"question_id":"q1"}`)
		swSet(fx, qLegacy, "question_id = 'q1', question_ts = 't'")
		qSentinel := quiet("awaiting_input")
		swMsg(fx, qSentinel, 1, "question", `{"question_id":"q1"}`)
		swSet(fx, qSentinel, "question_id = 'q1', question_ts = 't', question_digest = 'none'")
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

		// A FINAL card never needs a card, whatever else drifted (the needs_card lateral's
		// card_final_at IS NULL term), yet its open gate is thread work.
		finalDrifted := swRun(fx, "completed", "issue")
		swRunSet(fx, finalDrifted, "last_seq = 5")
		swQuiet(fx, finalDrifted)
		swSet(fx, finalDrifted, "card_final_at = now(), gate_ts = 'g', card_seq = 0, card_rendered_status = 'running|ok', card_checked_at = now() - interval '1 hour'")

		got := swClaim(fx)
		for name, id := range map[string]uuid.UUID{"plan newer than a NULL generation": gateNew, "plan newer than generation 1": gateNext,
			"revision advanced": gateRev, "legacy NULL revision reads as 0": gateLegacyRev, "new question": qNew, "first question": qFirst, "current question with a NULL digest": qLegacy,
			"close pending (final card)": closePending, "final card behind in seq and status with an open gate": finalDrifted, "open gate on a final card": openGate, "open gate while running": openGateLive} {
			t.Run(name, func(t *testing.T) { swWant(t, got, id, false, true, false) })
		}
		for name, id := range map[string]uuid.UUID{"gate current": gateCurrent,
			"no plan message": noPlan, "question current": qCurrent, "question current with the sentinel digest": qSentinel, "no question message": qNone} {
			swNot(t, got, name, id)
		}
	})

	t.Run("the claim marks every returned row and a second claim moves on", func(t *testing.T) {
		fx := swFixture(t)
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
		fx := swFixture(t)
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
		// Opened after the seeding: the transaction's now() is the claim's stamp, later than every seeded one.
		q := swTx(fx) // only this fixture's anchors compete for the 100 slots
		first := swClaimWith(fx, q)
		if len(first) != 100 {
			t.Fatalf("a claim is bounded to 100 rows, got %d", len(first))
		}
		swWant(t, first, ids[0], true, false, false)
		swNot(t, first, "the newest-checked row", ids[101])
		swNot(t, first, "the second newest-checked row", ids[1])
		second := swClaimWith(fx, q)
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

// A first card is stamped checked now, so the sweep does not read a just-posted card as never
// checked; an anchor posted without render bookkeeping stays unchecked.
func TestInsertSlackRunAnchorStampsCardCheckedLiveDB(t *testing.T) {
	fx := swFixture(t)
	carded, legacy := fx.run(wpRun{status: "running"}), fx.run(wpRun{status: "running"})
	before := time.Now().Add(-time.Second)
	row, err := fx.q.InsertSlackRunAnchor(fx.ctx, store.InsertSlackRunAnchorParams{
		RunID: carded, ChannelID: "D-c", RootTs: "root-c",
		CardFingerprint: saTxt("fp"), CardSeq: pgtype.Int8{Int64: 1, Valid: true}, CardRenderedStatus: saTxt("running|ok"),
	})
	saOK(t, "insert carded anchor", err)
	if !row.CardCheckedAt.Valid || row.CardCheckedAt.Time.Before(before) {
		t.Fatalf("a first card must be stamped checked now: %+v", row.CardCheckedAt)
	}
	row, err = fx.q.InsertSlackRunAnchor(fx.ctx, store.InsertSlackRunAnchorParams{RunID: legacy, ChannelID: "D-l", RootTs: "root-l"})
	saOK(t, "insert legacy anchor", err)
	if row.CardCheckedAt.Valid {
		t.Fatalf("an anchor with no card must stay unchecked: %+v", row.CardCheckedAt)
	}
	if got := swClaim(fx); got[carded].RunID != uuid.Nil {
		t.Fatalf("a just-posted current card is not a sweep candidate: %+v", got[carded])
	}
}

// sweepPlanRows is the part of an EXPLAIN (FORMAT JSON) node the plan guard reads: the planner's
// estimate of the rows one execution of the node returns.
type sweepPlanRows struct {
	NodeType     string          `json:"Node Type"`
	RelationName string          `json:"Relation Name"`
	Alias        string          `json:"Alias"`
	PlanRows     float64         `json:"Plan Rows"`
	Plans        []sweepPlanRows `json:"Plans"`
}

// ---- the claim's plan ---------------------------------------------------------------------------

// TestClaimSlackCardSweepPlanLiveDB: the claim runs every 60 seconds and must never read the whole
// runs table. Over a runs table that is mostly terminal (tens of thousands of terminal runs, a few
// hundred live ones, the rows interleaved in one INSERT so heap order carries no signal), the
// EXPLAIN of the claim under a custom plan, a generic plan and the auto mode after six executions
// (the auto arm asserts only the plan shape, not that the cache switched to a generic plan) has no Seq Scan on runs or on
// slack_run_messages: the claim drives from the anchors' partial work index and the live runs,
// and fetches each run by primary key. About 15 percent of the terminal anchors are legacy
// never-carded rows and some carry an open gate_ts, the skew that once inflated a candidate set.
// The whole seed, its ANALYZE and the EXPLAINs run inside one transaction that is rolled back, so
// nothing is left behind (deleting that many runs through their unindexed foreign keys would take
// minutes).
func TestClaimSlackCardSweepPlanLiveDB(t *testing.T) {
	const total = 40000
	fx := swFixture(t)
	conn, err := fx.pool.Acquire(fx.ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	tx, err := conn.Begin(fx.ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	defer func() { _, _ = conn.Exec(context.Background(), `DEALLOCATE ALL`, pgx.QueryExecModeSimpleProtocol) }()

	owners := []uuid.UUID{fx.userID}
	for i := 0; i < 3; i++ {
		id := uuid.New()
		mustExecTx(fx.ctx, t, tx, `INSERT INTO users (id, email, password_hash, slack_notify, slack_resolved_id, slack_link_confirmed_at, is_active)
			VALUES ($1, $2, 'x', true, $3, now(), true)`, id, "sweep-plan-"+id.String()+"@e2e", "U"+id.String()[:8])
		owners = append(owners, id)
	}
	// One INSERT interleaves owners, statuses and creation times: a run's neighbours in the heap
	// are other owners' runs of other statuses.
	mustExecTx(fx.ctx, t, tx, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, created_at, status_since)
		SELECT gen_random_uuid(), ($1::uuid[])[1 + n % 4], $2, $3::bigint + n, 't', 'd',
		       CASE WHEN n % 100 = 0 THEN 'running' WHEN n % 100 = 50 THEN 'awaiting_input'
		            ELSE (ARRAY['completed', 'failed', 'cancelled'])[1 + n % 3] END,
		       'issue', now() - n * interval '1 minute', now() - n * interval '1 minute'
		FROM generate_series(1, $4::int) n ORDER BY (n * 7919) % 1009, n`, owners, fx.repoID, fx.iid+1000, total)
	// Anchors of every run. Terminal runs: about 15 percent never carded (every card field NULL, a
	// legacy anchor), about 1 percent carded and final with a gate_ts still set; the rest carded and
	// final. Live runs carry a live card.
	mustExecTx(fx.ctx, t, tx, `INSERT INTO slack_run_messages (run_id, channel_id, root_ts, gate_ts, card_fingerprint, card_seq, card_rendered_status, card_final_at, card_checked_at, updated_at)
		SELECT r.id, 'D-' || r.id, 'root-' || r.id,
		       CASE WHEN t.terminal AND t.h = 15 THEN 'gate-' || r.id END,
		       CASE WHEN t.terminal AND t.h < 15 THEN NULL ELSE 'fp' END,
		       CASE WHEN t.terminal AND t.h < 15 THEN NULL ELSE r.last_seq END,
		       CASE WHEN t.terminal AND t.h < 15 THEN NULL ELSE r.status || '|' || r.health END,
		       CASE WHEN t.terminal AND t.h >= 15 THEN now() END,
		       CASE WHEN t.terminal AND t.h < 15 THEN NULL ELSE now() END, now()
		FROM runs r
		CROSS JOIN LATERAL (SELECT r.status IN ('completed', 'failed', 'cancelled') AS terminal,
		                           abs(hashtext(r.id::text)) % 100 AS h) t
		WHERE r.user_id = ANY($1::uuid[])`, owners)
	for _, tbl := range []string{"runs", "slack_run_messages", "users", "repos"} {
		mustExecTx(fx.ctx, t, tx, "ANALYZE "+tbl)
	}

	// Both cost profiles are checked: the default random_page_cost (4) and the SSD-style 1.1. With the
	// work set as one array filtered by a single = ANY, the outer anchor access (alias m2) must not be
	// a Seq Scan under either: a Seq Scan of the anchors would test the array membership once per
	// anchor row. The array's own anchor read (alias m0) is not constrained.
	profiles := []struct {
		name string
		rpc  string
	}{{"default_costs", "4"}, {"ssd_costs", "1.1"}}
	arms := []struct {
		name    string
		mode    string
		execute int // EXPLAIN EXECUTEs before the one inspected
	}{
		{"force_custom_plan", "force_custom_plan", 0},
		{"force_generic_plan", "force_generic_plan", 0},
		{"auto_after_six", "auto", 5},
	}
	for _, arm := range arms {
		for _, prof := range profiles {
			arm, prof := arm, prof
			mode := arm.name + "/" + prof.name
			t.Run(mode, func(t *testing.T) {
				simple := func(sql string) {
					t.Helper()
					if _, err := tx.Exec(fx.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
						t.Fatalf("exec %q: %v", sql, err)
					}
				}
				simple("DEALLOCATE ALL")
				simple("SET LOCAL random_page_cost = " + prof.rpc)
				simple("SET LOCAL plan_cache_mode = " + arm.mode)
				simple("PREPARE sweep_claim_plan AS " + store.ClaimSlackCardSweepSQL)
				explain := func() []byte {
					t.Helper()
					var raw []byte
					if err := tx.QueryRow(fx.ctx, `EXPLAIN (FORMAT JSON) EXECUTE sweep_claim_plan(ARRAY['chat', 'cross_check', 'judge', 'self_improve']::text[])`,
						pgx.QueryExecModeSimpleProtocol).Scan(&raw); err != nil {
						t.Fatalf("EXPLAIN EXECUTE: %v", err)
					}
					return raw
				}
				for i := 0; i < arm.execute; i++ {
					explain()
				}
				raw := explain()
				var generic, custom int64
				if err := tx.QueryRow(fx.ctx, `SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE name = 'sweep_claim_plan'`,
					pgx.QueryExecModeSimpleProtocol).Scan(&generic, &custom); err != nil {
					t.Fatalf("read pg_prepared_statements: %v", err)
				}
				switch arm.mode {
				case "force_custom_plan":
					if generic != 0 || custom == 0 {
						t.Fatalf("%s planned generic=%d custom=%d: the EXPLAIN did not use the plan this test checks", mode, generic, custom)
					}
				case "force_generic_plan":
					if generic < 1 {
						t.Fatalf("%s planned generic=%d custom=%d: no generic plan was used, so the generic plan is unchecked", mode, generic, custom)
					}
				}
				var doc []struct {
					Plan planNode `json:"Plan"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
					t.Fatalf("decode EXPLAIN JSON (%d docs): %v", len(doc), err)
				}
				var estimates []struct {
					Plan sweepPlanRows `json:"Plan"`
				}
				if err := json.Unmarshal(raw, &estimates); err != nil {
					t.Fatalf("decode EXPLAIN row estimates: %v", err)
				}
				root := &doc[0].Plan
				// Every access path of runs: none may be a Seq Scan, and none may expect more than a tenth of
				// the table per execution (an index scan of all of a linked owner's runs, or of the whole
				// table in key order, is the same unbounded read as a Seq Scan). slack_run_messages may not be
				// Seq Scanned either: its work set is read through the partial index.
				var seq, other, anchorSeq int
				var wide []string
				var walk func(n *sweepPlanRows)
				walk = func(n *sweepPlanRows) {
					if n.RelationName == "runs" {
						if n.NodeType == "Seq Scan" {
							seq++
						} else {
							other++
						}
						if n.PlanRows > total/10 {
							wide = append(wide, fmt.Sprintf("%s on runs expects %.0f rows per execution", n.NodeType, n.PlanRows))
						}
					}
					if n.RelationName == "slack_run_messages" && n.Alias == "m2" && n.NodeType == "Seq Scan" {
						anchorSeq++
					}
					for i := range n.Plans {
						walk(&n.Plans[i])
					}
				}
				walk(&estimates[0].Plan)
				if other == 0 {
					t.Errorf("%s: no index scan of runs in the plan; the check is vacuous\n%s", mode, renderPlan(root, 0))
				}
				if seq != 0 || len(wide) != 0 || anchorSeq != 0 {
					t.Errorf("%s: %d Seq Scan node(s) on runs, %d on the outer anchors (m2), wide scans %v; the claim must read only its work set\n%s", mode, seq, anchorSeq, wide, renderPlan(root, 0))
				}
				if arm.mode == "force_generic_plan" {
					// Evidence for the report: the executed generic plan's wall time (rolled back with the seed).
					var out []string
					rows, err := tx.Query(fx.ctx, `EXPLAIN (ANALYZE, COSTS OFF) EXECUTE sweep_claim_plan(ARRAY['chat', 'cross_check', 'judge', 'self_improve']::text[])`, pgx.QueryExecModeSimpleProtocol)
					if err != nil {
						t.Fatalf("EXPLAIN ANALYZE: %v", err)
					}
					for rows.Next() {
						var line string
						if err := rows.Scan(&line); err != nil {
							t.Fatalf("scan: %v", err)
						}
						out = append(out, line)
					}
					rows.Close()
					if len(out) > 1 {
						t.Logf("generic plan EXPLAIN ANALYZE tail: %s | %s", out[len(out)-2], out[len(out)-1])
					}
				}
			})
		}
	}
}

// PRD #4845 / #4847 recovery arms of the card sweep's needs_thread term: a stored NULL revision reads
// as 0, a decided revision suppresses the approval arm, and a stale claim is thread work.
func TestClaimSlackCardSweepGateRecoveryLiveDB(t *testing.T) {
	fx := swFixture(t)
	quiet := func(status string) uuid.UUID {
		id := swRun(fx, status, "issue")
		swQuiet(fx, id)
		return id
	}
	// The columns a held claim carries together (slack_run_messages_gate_submitting_claim_check).
	const held = "gate_claim_kind = 'approve', gate_claim_prior_state = 'open', gate_claim_id = gen_random_uuid()"
	plan := func(id uuid.UUID, runRev int) {
		swMsg(fx, id, 1, "plan", `{}`)
		swRunSet(fx, id, "gate_revision = $2", runRev)
	}

	// (j) A stored NULL revision with the run at revision 1 and the SAME generation is selected.
	nullRev := quiet("awaiting_approval")
	plan(nullRev, 1)
	swSet(fx, nullRev, "gate_ts = 'g', gate_generation = 1")
	// (k) A swapped anchor (no gate card, NULL generation) whose revision is already decided is not.
	decided := quiet("awaiting_approval")
	plan(decided, 1)
	swSet(fx, decided, "gate_decided_revision = 1")
	// ... but a higher run revision than the decided one is selected again.
	decidedLower := quiet("awaiting_approval")
	plan(decidedLower, 2)
	swSet(fx, decidedLower, "gate_decided_revision = 1")
	// A swapped anchor with nothing decided and no gate card is selected (crash after the swap).
	swapped := quiet("awaiting_approval")
	plan(swapped, 1)
	// A swapped anchor with no question card at awaiting_input is selected.
	swappedQ := quiet("awaiting_input")
	swMsg(fx, swappedQ, 1, "question", `{"question_id":"q1"}`)
	// (l) A stale submitting claim is selected, a young one is not.
	staleClaim := quiet("awaiting_approval")
	swSet(fx, staleClaim, "gate_ts = 'g', gate_state = 'submitting', "+held+", gate_claimed_at = now() - interval '31 seconds'")
	youngClaim := quiet("awaiting_approval")
	swSet(fx, youngClaim, "gate_ts = 'g', gate_state = 'submitting', "+held+", gate_claimed_at = now() - interval '5 seconds'")
	// An invalidated anchor is selected whatever else holds.
	invalidated := quiet("awaiting_approval")
	swSet(fx, invalidated, "delivery_invalidated_at = now()")
	// A never-carded terminal anchor with a stale claim stays untouched.
	terminal := swRun(fx, "failed", "issue")
	swSet(fx, terminal, "gate_ts = 'g', gate_state = 'submitting', "+held+", gate_claimed_at = now() - interval '1 hour'")

	got := swClaim(fx)
	swWant(t, got, nullRev, false, true, false)
	swWant(t, got, decidedLower, false, true, false)
	swWant(t, got, swapped, false, true, false)
	swWant(t, got, swappedQ, false, true, false)
	swWant(t, got, staleClaim, false, true, false)
	swWant(t, got, invalidated, true, false, true)
	swNot(t, got, "a decided revision on a swapped anchor", decided)
	swNot(t, got, "a young claim", youngClaim)
	swNot(t, got, "a never-carded terminal anchor with a stale claim", terminal)
}
