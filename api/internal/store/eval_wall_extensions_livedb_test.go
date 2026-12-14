package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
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

// Issue #5142: the eval_wall_extensions ledger, eval_trials.wall_extension_seconds and the
// replacement of fn_eval_trial_immutable_deadline. Every test stands its own database from the
// head-query template (or a template at the migration's exact version for the Down tests), so run
// via ./e2e/run-store-it.sh. The migration is found by name: its number changes at landing.

const (
	wallBaseSeconds = 7200

	wallMoveRefused         = "eval trial deadline may only move forward through a recorded eval extension"
	wallInsertRefused       = "eval trial deadline is set at first claim, not at insert"
	wallAnchorRefused       = "eval trial deadline must be first claim time plus the trial limit and its extensions"
	wallCounterMismatch     = "eval trial extension counter does not match the extension ledger"
	wallNotRunningRefused   = "eval trial deadline may only be set on a running trial"
	wallLedgerAppendOnly    = "eval wall extensions are append-only"
	wallLedgerDeleteRefused = "eval wall extensions cannot be deleted while the eval is unfinished or has a running trial"
	wallStrictImmutable     = "eval trial deadline is immutable"
)

// wallDownRefusal matches the Down guard's message whatever number the migration carries.
var wallDownRefusal = regexp.MustCompile(`refusing to roll back \d{5}: an eval with an extended trial time limit is unfinished or has a running trial`)

type wallFx struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	owner   uuid.UUID
	repo    uuid.UUID
	claimed time.Time
}

func newWallFx(d *evalOpDB) *wallFx {
	return &wallFx{
		t: d.t, ctx: d.ctx, pool: d.pool, owner: d.owner, repo: d.repo,
		claimed: time.Now().UTC().Truncate(time.Second).Add(-time.Hour),
	}
}

// wallHeadFx is a head-schema fixture; the migration under test is part of it.
func wallHeadFx(t *testing.T, prefix string) *wallFx {
	t.Helper()
	return newWallFx(newEvalOpDB(t, prefix, 0))
}

// at returns the fixture bound to a subtest, so a failure is reported on the right *testing.T.
func (f *wallFx) at(t *testing.T) *wallFx {
	c := *f
	c.t = t
	return &c
}

type wallEval struct {
	id    uuid.UUID
	cands [2]uuid.UUID
}

type wallTrial struct{ id, run uuid.UUID }

func (f *wallFx) eval(status string, paired bool) wallEval {
	return f.evalIn(f.repo, status, paired)
}

// evalIn seeds an eval with candidates a and b. Raw SQL names only columns that exist at the
// migration below the one under test, so it also works on the Down tests' schema.
func (f *wallFx) evalIn(repo uuid.UUID, status string, paired bool) wallEval {
	f.t.Helper()
	e := wallEval{id: uuid.New(), cands: [2]uuid.UUID{uuid.New(), uuid.New()}}
	finished := status == "completed" || status == "failed" || status == "cancelled"
	mustExec(f.ctx, f.t, f.pool, `INSERT INTO evals (id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
		issue_digest,base_sha,status,max_trials,trial_settings,admission_summary,finished_at,trial_wall_seconds,paired)
		VALUES ($1,$2,$3,$4,1,'Fixture','',repeat('b',64),repeat('a',40),$5::text,4,'{"version":1}','{}',
		        CASE WHEN $6::boolean THEN now() END,$7,$8)`,
		e.id, f.owner, repo, "wall-"+e.id.String(), status, finished, wallBaseSeconds, paired)
	for i, label := range []string{"a", "b"} {
		mustExec(f.ctx, f.t, f.pool, `INSERT INTO eval_candidates (id,eval_id,label,harness,model,effort,trials)
			VALUES ($1,$2,$3,'claude','m','high',2)`, e.cands[i], e.id, label)
	}
	return e
}

// trial seeds a trial and its run, claimed at f.claimed.
func (f *wallFx) trial(e wallEval, cand, ordinal int, status string) wallTrial {
	return f.trialAt(e, cand, ordinal, status, &f.claimed)
}

func (f *wallFx) trialAt(e wallEval, cand, ordinal int, status string, claimed *time.Time) wallTrial {
	f.t.Helper()
	tr := wallTrial{id: uuid.New(), run: uuid.New()}
	mustExec(f.ctx, f.t, f.pool, `INSERT INTO runs (id,user_id,repo_id,kind,issue_title,issue_description,report_only,harness,claimed_at)
		SELECT $1,$2,repo_id,'eval_trial','','',true,'claude',$3 FROM evals WHERE id = $4`, tr.run, f.owner, claimed, e.id)
	mustExec(f.ctx, f.t, f.pool, `INSERT INTO eval_trials (id,eval_id,candidate_id,ordinal,run_id,status,base_sha,finished_at)
		VALUES ($1,$2,$3,$4,$5,$6::text,repeat('a',40),
		        CASE WHEN $6::text IN ('completed','failed','infra_failure','cancelled') THEN now() END)`,
		tr.id, e.id, e.cands[cand], ordinal, tr.run, status)
	return tr
}

func (f *wallFx) deadline(total int) time.Time {
	return f.claimed.Add(time.Duration(wallBaseSeconds+total) * time.Second)
}

// stampAt writes a first stamp: the deadline claimed + base + total, and the given counter.
func (f *wallFx) stampAt(db store.DBTX, tr wallTrial, total, counter int) error {
	_, err := db.Exec(f.ctx, `UPDATE eval_trials SET wall_deadline_at=$2, wall_extension_seconds=$3 WHERE id=$1`,
		tr.id, f.deadline(total), counter)
	return err
}

func (f *wallFx) stamp(tr wallTrial) {
	f.t.Helper()
	if err := f.stampAt(f.pool, tr, 0, 0); err != nil {
		f.t.Fatalf("base stamp: %v", err)
	}
}

func (f *wallFx) appendExt(db store.DBTX, e wallEval, seconds int) error {
	_, err := db.Exec(f.ctx, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
		VALUES ($1,$2,$3,$4,$5)`, e.id, seconds, wallBaseSeconds+seconds, uuid.NewString(), f.owner)
	return err
}

func (f *wallFx) moveBy(db store.DBTX, tr wallTrial, counterDelta, deadlineDelta int) error {
	_, err := db.Exec(f.ctx, `UPDATE eval_trials SET wall_extension_seconds = wall_extension_seconds + $2::int,
		wall_deadline_at = wall_deadline_at + make_interval(secs => $3::int) WHERE id = $1`, tr.id, counterDelta, deadlineDelta)
	return err
}

func (f *wallFx) inTx(fn func(tx pgx.Tx) error) error {
	f.t.Helper()
	tx, err := f.pool.BeginTx(f.ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(f.ctx)
}

// extend is the shape the owner's extend writer takes: one ledger row and the move it pays for.
func (f *wallFx) extend(e wallEval, seconds int, trials ...wallTrial) error {
	f.t.Helper()
	return f.inTx(func(tx pgx.Tx) error {
		if err := f.appendExt(tx, e, seconds); err != nil {
			return err
		}
		for _, tr := range trials {
			if err := f.moveBy(tx, tr, seconds, seconds); err != nil {
				return err
			}
		}
		return nil
	})
}

func (f *wallFx) mustExtend(e wallEval, seconds int, trials ...wallTrial) {
	f.t.Helper()
	if err := f.extend(e, seconds, trials...); err != nil {
		f.t.Fatalf("extend by %d: %v", seconds, err)
	}
}

// wantState asserts the stamped deadline is claimed + base + total and the counter equals total.
func (f *wallFx) wantState(what string, tr wallTrial, total int) {
	f.t.Helper()
	var deadline pgtype.Timestamptz
	var counter int32
	if err := f.pool.QueryRow(f.ctx, `SELECT wall_deadline_at, wall_extension_seconds FROM eval_trials WHERE id=$1`, tr.id).
		Scan(&deadline, &counter); err != nil {
		f.t.Fatal(err)
	}
	if !deadline.Valid || !deadline.Time.Equal(f.deadline(total)) || int(counter) != total {
		f.t.Fatalf("%s: deadline=%v counter=%d, want deadline %v counter %d",
			what, deadline, counter, f.deadline(total), total)
	}
}

func (f *wallFx) ledgerCount(e wallEval) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM eval_wall_extensions WHERE eval_id=$1`, e.id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func wallRequire(t *testing.T, what string, err error, code, message string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("%s: want SQLSTATE %s %q, got %v", what, code, message, err)
	}
	if pgErr.Code != code || !strings.Contains(pgErr.Message, message) {
		t.Fatalf("%s: want SQLSTATE %s %q, got %s %q (constraint %q)", what, code, message, pgErr.Code, pgErr.Message, pgErr.ConstraintName)
	}
}

func TestEvalWallExtensionDeadlineAuthorizationLiveDB(t *testing.T) {
	base := wallHeadFx(t, "evwall_auth_")

	t.Run("row_backed_move_accepted", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		f.wantState("after the first stamp", tr, 0)
		f.mustExtend(e, 900, tr)
		f.wantState("after one extension", tr, 900)
		// The second move is backed by its own row alone: the first row's created_txid is another transaction.
		f.mustExtend(e, 600, tr)
		f.wantState("after two extensions", tr, 1500)
		if n := f.ledgerCount(e); n != 2 {
			t.Fatalf("ledger rows = %d, want 2", n)
		}
	})

	t.Run("paired_moves_accepted", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", true)
		a := f.trial(e, 0, 1, "running")
		b := f.trial(e, 1, 1, "running")
		f.stamp(a)
		f.stamp(b)
		// One ledger row pays for the move of both running trials in its transaction.
		f.mustExtend(e, 600, a, b)
		f.wantState("trial a", a, 600)
		f.wantState("trial b", b, 600)
	})

	t.Run("unbacked_move_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		wallRequire(t, "move with no ledger row", f.moveBy(f.pool, tr, 900, 900), "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 0)
	})

	t.Run("other_evals_row_refused", func(t *testing.T) {
		f := base.at(t)
		e, other := f.eval("running", false), f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		err := f.inTx(func(tx pgx.Tx) error {
			if err := f.appendExt(tx, other, 900); err != nil {
				return err
			}
			return f.moveBy(tx, tr, 900, 900)
		})
		wallRequire(t, "move backed by another eval's row", err, "23514", wallMoveRefused)
	})

	t.Run("wrong_amount_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		for _, c := range []struct {
			name              string
			counter, deadline int
		}{
			{"deadline moves further than the row", 600, 601},
			{"counter moves further than the row", 601, 600},
			{"counter without a deadline move", 600, 0},
		} {
			err := f.inTx(func(tx pgx.Tx) error {
				if err := f.appendExt(tx, e, 600); err != nil {
					return err
				}
				return f.moveBy(tx, tr, c.counter, c.deadline)
			})
			wallRequire(t, c.name, err, "23514", wallMoveRefused)
		}
		f.wantState("after the refusals", tr, 0)
		if n := f.ledgerCount(e); n != 0 {
			t.Fatalf("refused transactions left %d ledger rows", n)
		}
	})

	t.Run("settled_trial_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		f.mustExtend(e, 300, tr)
		// The trial settles after its last extension. A later append and move in one transaction cannot touch it.
		mustExec(f.ctx, t, f.pool, `UPDATE eval_trials SET status='completed', finished_at=now() WHERE id=$1`, tr.id)
		wallRequire(t, "move of a settled trial", f.extend(e, 300, tr), "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 300)
	})

	t.Run("settled_peer_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", true)
		running := f.trial(e, 0, 1, "running")
		f.stamp(running)
		peer := f.trial(e, 1, 1, "running")
		f.stamp(peer)
		mustExec(f.ctx, t, f.pool, `UPDATE eval_trials SET status='failed', finished_at=now() WHERE id=$1`, peer.id)
		wallRequire(t, "paired move including a settled peer", f.extend(e, 300, running, peer), "23514", wallMoveRefused)
		f.wantState("running trial after the refusal", running, 0)
		f.mustExtend(e, 300, running)
		f.wantState("running trial moved alone", running, 300)
	})

	t.Run("counter_drift_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		// A row committed without its move leaves the counter behind the ledger.
		if err := f.inTx(func(tx pgx.Tx) error { return f.appendExt(tx, e, 300) }); err != nil {
			t.Fatal(err)
		}
		// Appending a different amount and moving by it must not hide the drift.
		wallRequire(t, "move over a drifted counter", f.extend(e, 600, tr), "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 0)
	})

	t.Run("earlier_row_does_not_back_a_move", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		if err := f.inTx(func(tx pgx.Tx) error { return f.appendExt(tx, e, 500) }); err != nil {
			t.Fatal(err)
		}
		// The ledger total equals the new counter, yet the row was created by another transaction.
		wallRequire(t, "direct move by an earlier row's amount", f.moveBy(f.pool, tr, 500, 500), "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 0)
	})

	t.Run("second_append_in_one_transaction_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		err := f.inTx(func(tx pgx.Tx) error {
			if err := f.appendExt(tx, e, 300); err != nil {
				return err
			}
			if err := f.moveBy(tx, tr, 300, 300); err != nil {
				t.Fatalf("the first row's move must be accepted: %v", err)
			}
			if err := f.appendExt(tx, e, 200); err != nil {
				return err
			}
			// 200 is only part of what this transaction appended (500).
			return f.moveBy(tx, tr, 200, 200)
		})
		wallRequire(t, "move by the second row alone", err, "23514", wallMoveRefused)
		f.wantState("after the rollback", tr, 0)
	})

	t.Run("first_stamp_wrong_deadline_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		_, err := f.pool.Exec(f.ctx, `UPDATE eval_trials SET wall_deadline_at=$2 WHERE id=$1`,
			tr.id, f.deadline(0).Add(time.Second))
		wallRequire(t, "stamp one second late", err, "23514", wallAnchorRefused)
		_, err = f.pool.Exec(f.ctx, `UPDATE eval_trials SET wall_deadline_at=$2 WHERE id=$1`,
			tr.id, f.deadline(0).Add(-time.Second))
		wallRequire(t, "stamp one second early", err, "23514", wallAnchorRefused)
		f.stamp(tr)
		f.wantState("correct stamp", tr, 0)
		f.mustExtend(e, 900, tr)
		f.wantState("extension after the refused stamps", tr, 900)
	})

	t.Run("first_stamp_without_claim_time_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trialAt(e, 0, 1, "running", nil)
		// The counter is right (the ledger is empty); the anchor does not exist.
		err := f.stampAt(f.pool, tr, 0, 0)
		wallRequire(t, "stamp of a run that was never claimed", err, "23514", wallAnchorRefused)
	})

	t.Run("first_stamp_requires_running_trial", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "not_started")
		wallRequire(t, "stamp of a trial that is not running", f.stampAt(f.pool, tr, 0, 0), "23514", wallNotRunningRefused)
	})

	t.Run("first_stamp_counter_mismatch_retryable", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		if err := f.inTx(func(tx pgx.Tx) error { return f.appendExt(tx, e, 600) }); err != nil {
			t.Fatal(err)
		}
		// A replica that stamps the base limit only: serialization_failure, which the claim retries.
		wallRequire(t, "base-only stamp over a ledger with a row", f.stampAt(f.pool, tr, 0, 0), "40001", wallCounterMismatch)
		wallRequire(t, "counter ahead of the ledger", f.stampAt(f.pool, tr, 900, 900), "40001", wallCounterMismatch)
		if err := f.stampAt(f.pool, tr, 600, 600); err != nil {
			t.Fatalf("stamp that folds the ledger total: %v", err)
		}
		f.wantState("after the folded stamp", tr, 600)
	})

	t.Run("counter_change_on_unstamped_trial_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		_, err := f.pool.Exec(f.ctx, `UPDATE eval_trials SET wall_extension_seconds = 5 WHERE id=$1`, tr.id)
		wallRequire(t, "counter without a deadline", err, "23514", wallMoveRefused)
	})

	t.Run("insert_with_deadline_or_counter_refused", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		_, err := f.pool.Exec(f.ctx, `INSERT INTO eval_trials (id,eval_id,candidate_id,ordinal,base_sha,wall_deadline_at)
			VALUES ($1,$2,$3,2,repeat('a',40),now())`, uuid.New(), e.id, e.cands[0])
		wallRequire(t, "insert with a deadline and a zero counter", err, "23514", wallInsertRefused)
		_, err = f.pool.Exec(f.ctx, `INSERT INTO eval_trials (id,eval_id,candidate_id,ordinal,base_sha,wall_extension_seconds)
			VALUES ($1,$2,$3,2,repeat('a',40),5)`, uuid.New(), e.id, e.cands[0])
		wallRequire(t, "insert with a counter and no deadline", err, "23514", wallInsertRefused)
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO eval_trials (id,eval_id,candidate_id,ordinal,base_sha)
			VALUES ($1,$2,$3,2,repeat('a',40))`, uuid.New(), e.id, e.cands[0]); err != nil {
			t.Fatalf("an ordinary insert must still work: %v", err)
		}
	})

	t.Run("cross_eval_delivery_refused", func(t *testing.T) {
		f := base.at(t)
		a, b := f.eval("running", false), f.eval("running", false)
		trialA := f.trial(a, 0, 1, "running")
		var extB uuid.UUID
		if err := f.pool.QueryRow(f.ctx, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
			VALUES ($1,300,7500,'k',$2) RETURNING id`, b.id, f.owner).Scan(&extB); err != nil {
			t.Fatal(err)
		}
		insert := func(evalID, ext uuid.UUID, tr wallTrial) error {
			_, err := f.pool.Exec(f.ctx, `INSERT INTO eval_wall_extension_deliveries (eval_id,extension_id,trial_id,claim_generation,target_deadline_at)
				VALUES ($1,$2,$3,1,now())`, evalID, ext, tr.id)
			return err
		}
		wallRequire(t, "extension of another eval", insert(a.id, extB, trialA), "23503", "eval_wall_extension_deliveries_eval_id_extension_id_fkey")
		wallRequire(t, "trial of another eval", insert(b.id, extB, trialA), "23503", "eval_wall_extension_deliveries_eval_id_trial_id_fkey")
		var extA uuid.UUID
		if err := f.pool.QueryRow(f.ctx, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
			VALUES ($1,300,7500,'k',$2) RETURNING id`, a.id, f.owner).Scan(&extA); err != nil {
			t.Fatal(err)
		}
		if err := insert(a.id, extA, trialA); err != nil {
			t.Fatalf("a delivery inside one eval: %v", err)
		}
	})

	// Each half of "both rows running" and the counter check behind a correct anchor are pinned on their own.
	t.Run("first_stamp_right_deadline_wrong_counter_retryable", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		if err := f.inTx(func(tx pgx.Tx) error { return f.appendExt(tx, e, 600) }); err != nil {
			t.Fatal(err)
		}
		// The anchor is right (claim + base + 600); only the counter lags the ledger.
		wallRequire(t, "deadline folds the total, counter does not", f.stampAt(f.pool, tr, 600, 0), "40001", wallCounterMismatch)
	})

	t.Run("settling_update_cannot_carry_a_move", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		err := f.inTx(func(tx pgx.Tx) error {
			if err := f.appendExt(tx, e, 300); err != nil {
				return err
			}
			_, err := tx.Exec(f.ctx, `UPDATE eval_trials SET status='completed', finished_at=now(),
				wall_extension_seconds = wall_extension_seconds + 300,
				wall_deadline_at = wall_deadline_at + make_interval(secs => 300) WHERE id = $1`, tr.id)
			return err
		})
		wallRequire(t, "one UPDATE that settles the trial and moves its deadline", err, "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 0)
	})

	t.Run("reopening_update_cannot_carry_a_move", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		mustExec(f.ctx, t, f.pool, `UPDATE eval_trials SET status='completed', finished_at=now() WHERE id=$1`, tr.id)
		err := f.inTx(func(tx pgx.Tx) error {
			if err := f.appendExt(tx, e, 300); err != nil {
				return err
			}
			_, err := tx.Exec(f.ctx, `UPDATE eval_trials SET status='running', finished_at=NULL,
				wall_extension_seconds = wall_extension_seconds + 300,
				wall_deadline_at = wall_deadline_at + make_interval(secs => 300) WHERE id = $1`, tr.id)
			return err
		})
		wallRequire(t, "one UPDATE that reopens a settled trial and moves its deadline", err, "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 0)
	})
}

// A same-name table in pg_temp or a SET LOCAL search_path schema must not stand in for the ledger,
// runs or evals. The functions pin their own search_path.
func TestEvalWallExtensionSearchPathShadowsLiveDB(t *testing.T) {
	base := wallHeadFx(t, "evwall_shadow_")

	t.Run("temp_ledger_cannot_back_a_move", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		err := f.inTx(func(tx pgx.Tx) error {
			if _, err := tx.Exec(f.ctx, `CREATE TEMP TABLE eval_wall_extensions (eval_id uuid, seconds integer, created_txid xid8) ON COMMIT DROP`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(f.ctx, `INSERT INTO eval_wall_extensions VALUES ($1, 900, pg_current_xact_id())`, e.id); err != nil {
				t.Fatal(err)
			}
			return f.moveBy(tx, tr, 900, 900)
		})
		wallRequire(t, "move backed by a temp table", err, "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 0)
	})

	t.Run("search_path_ledger_cannot_back_a_move", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		f.stamp(tr)
		err := f.inTx(func(tx pgx.Tx) error {
			for _, sql := range []string{
				`CREATE SCHEMA wall_shadow`,
				`CREATE TABLE wall_shadow.eval_wall_extensions (eval_id uuid, seconds integer, created_txid xid8)`,
				`INSERT INTO wall_shadow.eval_wall_extensions VALUES ('` + e.id.String() + `', 900, pg_current_xact_id())`,
				`SET LOCAL search_path = wall_shadow, public`,
			} {
				if _, err := tx.Exec(f.ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			return f.moveBy(tx, tr, 900, 900)
		})
		wallRequire(t, "move backed by a shadow schema", err, "23514", wallMoveRefused)
		f.wantState("after the refusal", tr, 0)
	})

	t.Run("temp_evals_cannot_hide_an_unfinished_eval_from_the_delete_guard", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		var id uuid.UUID
		if err := f.pool.QueryRow(f.ctx, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
			VALUES ($1,300,7500,'k',$2) RETURNING id`, e.id, f.owner).Scan(&id); err != nil {
			t.Fatal(err)
		}
		err := f.inTx(func(tx pgx.Tx) error {
			for _, sql := range []string{
				`CREATE TEMP TABLE evals (id uuid, finished_at timestamptz) ON COMMIT DROP`,
				`INSERT INTO evals VALUES ('` + e.id.String() + `', now())`,
			} {
				if _, err := tx.Exec(f.ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			_, err := tx.Exec(f.ctx, `DELETE FROM eval_wall_extensions WHERE id = $1`, id)
			return err
		})
		wallRequire(t, "delete with a temp evals table that says the eval finished", err, "23514", wallLedgerDeleteRefused)
		if n := f.ledgerCount(e); n != 1 {
			t.Fatalf("ledger rows after the refusal = %d, want 1", n)
		}
	})

	t.Run("temp_runs_and_evals_cannot_anchor_a_stamp", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		fake := f.claimed.Add(-24 * time.Hour)
		err := f.inTx(func(tx pgx.Tx) error {
			for _, sql := range []string{
				`CREATE TEMP TABLE runs (id uuid, claimed_at timestamptz) ON COMMIT DROP`,
				`CREATE TEMP TABLE evals (id uuid, trial_wall_seconds integer) ON COMMIT DROP`,
			} {
				if _, err := tx.Exec(f.ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			if _, err := tx.Exec(f.ctx, `INSERT INTO runs VALUES ($1, $2)`, tr.run, fake); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(f.ctx, `INSERT INTO evals VALUES ($1, 60)`, e.id); err != nil {
				t.Fatal(err)
			}
			_, err := tx.Exec(f.ctx, `UPDATE eval_trials SET wall_deadline_at = $2 WHERE id = $1`, tr.id, fake.Add(60*time.Second))
			return err
		})
		wallRequire(t, "stamp anchored on temp runs and evals", err, "23514", wallAnchorRefused)
	})
}

// The 40001 contract: an old or repeatable-read stamper never commits a short wall. The extend writer's
// backstop touches every unstamped running trial after appending, so a stamper whose snapshot predates
// the append conflicts on the row instead of folding a stale ledger total.
func TestEvalWallExtensionRepeatableReadStamperLiveDB(t *testing.T) {
	base := wallHeadFx(t, "evwall_rr_")
	const backstop = `UPDATE eval_trials SET wall_extension_seconds = wall_extension_seconds
		WHERE eval_id = $1 AND status = 'running' AND wall_deadline_at IS NULL`

	rrStamp := func(t *testing.T, f *wallFx, tr wallTrial, concurrent func()) error {
		t.Helper()
		rr, err := f.pool.BeginTx(f.ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rr.Rollback(f.ctx) }()
		var one int
		if err := rr.QueryRow(f.ctx, `SELECT 1`).Scan(&one); err != nil {
			t.Fatal(err)
		}
		concurrent()
		if err := f.stampAt(rr, tr, 0, 0); err != nil {
			return err
		}
		return rr.Commit(f.ctx)
	}

	t.Run("backstop_makes_the_stale_stamper_fail", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		err := rrStamp(t, f, tr, func() {
			if err := f.inTx(func(tx pgx.Tx) error {
				if err := f.appendExt(tx, e, 300); err != nil {
					return err
				}
				tag, err := tx.Exec(f.ctx, backstop, e.id)
				if err == nil && tag.RowsAffected() != 1 {
					t.Errorf("backstop touched %d rows, want 1", tag.RowsAffected())
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
			t.Fatalf("repeatable read stamper after an append and backstop: want 40001, got %v", err)
		}
		// The READ COMMITTED claim path stamps the full total afterwards.
		if err := f.stampAt(f.pool, tr, 300, 300); err != nil {
			t.Fatal(err)
		}
		f.wantState("stamp after the retry", tr, 300)
	})

	t.Run("without_the_backstop_the_stale_stamper_commits_a_short_wall", func(t *testing.T) {
		// Control: the append alone does not stop a stamper whose snapshot predates it. The backstop,
		// not the trigger, is what refuses it, so the backstop statement cannot be dropped.
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		err := rrStamp(t, f, tr, func() {
			if err := f.inTx(func(tx pgx.Tx) error { return f.appendExt(tx, e, 300) }); err != nil {
				t.Fatal(err)
			}
		})
		if err != nil {
			t.Fatalf("control stamp without a backstop: %v", err)
		}
		f.wantState("control stamp", tr, 0)
	})
}

func TestEvalWallExtensionLedgerLiveDB(t *testing.T) {
	base := wallHeadFx(t, "evwall_ledger_")

	row := func(f *wallFx, e wallEval, seconds int) uuid.UUID {
		f.t.Helper()
		var id uuid.UUID
		if err := f.pool.QueryRow(f.ctx, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
			VALUES ($1,$2,$3,$4,$5) RETURNING id`, e.id, seconds, wallBaseSeconds+seconds, uuid.NewString(), f.owner).Scan(&id); err != nil {
			f.t.Fatal(err)
		}
		return id
	}

	t.Run("created_txid_is_stamped_by_the_trigger", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		var same bool
		var id uuid.UUID
		err := f.inTx(func(tx pgx.Tx) error {
			if err := tx.QueryRow(f.ctx, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by,created_txid)
				VALUES ($1,300,7500,'k',$2,'1'::xid8) RETURNING id`, e.id, f.owner).Scan(&id); err != nil {
				return err
			}
			return tx.QueryRow(f.ctx, `SELECT created_txid = pg_current_xact_id() FROM eval_wall_extensions WHERE id = $1`, id).Scan(&same)
		})
		if err != nil || !same {
			t.Fatalf("a supplied created_txid must be replaced by the writer's transaction id: same=%t err=%v", same, err)
		}
		var kept bool
		if err := f.pool.QueryRow(f.ctx, `SELECT created_txid <> '1'::xid8 FROM eval_wall_extensions WHERE id = $1`, id).Scan(&kept); err != nil || !kept {
			t.Fatalf("committed created_txid kept the supplied value: kept=%t err=%v", kept, err)
		}
	})

	t.Run("rows_are_append_only", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		id := row(f, e, 300)
		for _, sql := range []string{
			`UPDATE eval_wall_extensions SET seconds = seconds + 1 WHERE id = $1`,
			`UPDATE eval_wall_extensions SET seconds = seconds WHERE id = $1`,
			`UPDATE eval_wall_extensions SET created_txid = pg_current_xact_id() WHERE id = $1`,
		} {
			_, err := f.pool.Exec(f.ctx, sql, id)
			wallRequire(t, sql, err, "23514", wallLedgerAppendOnly)
		}
	})

	t.Run("delete_refused_while_the_eval_is_unfinished_or_has_a_running_trial", func(t *testing.T) {
		f := base.at(t)
		for _, c := range []struct {
			name, status string
			runningTrial bool
		}{
			{"draft", "draft", false},
			{"running", "running", false},
			{"grading", "grading", false},
			{"finished with a running peer", "cancelled", true},
		} {
			e := f.eval(c.status, c.runningTrial)
			if c.runningTrial {
				f.trial(e, 0, 1, "running")
			}
			id := row(f, e, 300)
			_, err := f.pool.Exec(f.ctx, `DELETE FROM eval_wall_extensions WHERE id = $1`, id)
			wallRequire(t, c.name, err, "23514", wallLedgerDeleteRefused)
			if n := f.ledgerCount(e); n != 1 {
				t.Fatalf("%s: ledger rows after the refusal = %d, want 1", c.name, n)
			}
		}
		e := f.eval("completed", false)
		f.trial(e, 0, 1, "completed")
		id := row(f, e, 300)
		if tag, err := f.pool.Exec(f.ctx, `DELETE FROM eval_wall_extensions WHERE id = $1`, id); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("delete from a finished eval with no running trial: rows=%d err=%v", tag.RowsAffected(), err)
		}
	})

	t.Run("eval_delete_cascades", func(t *testing.T) {
		f := base.at(t)
		for _, c := range []struct{ status, trial string }{
			{"completed", "completed"}, {"running", "running"}, {"draft", "not_started"},
		} {
			status := c.status
			e := f.eval(status, false)
			tr := f.trial(e, 0, 1, c.trial)
			ext := row(f, e, 300)
			mustExec(f.ctx, t, f.pool, `INSERT INTO eval_wall_extension_deliveries (eval_id,extension_id,trial_id,claim_generation,target_deadline_at)
				VALUES ($1,$2,$3,1,now())`, e.id, ext, tr.id)
			if tag, err := f.pool.Exec(f.ctx, `DELETE FROM evals WHERE id = $1`, e.id); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("delete %s eval: rows=%d err=%v", status, tag.RowsAffected(), err)
			}
			var left int
			if err := f.pool.QueryRow(f.ctx, `SELECT (SELECT count(*) FROM eval_wall_extensions WHERE eval_id=$1)
				+ (SELECT count(*) FROM eval_wall_extension_deliveries WHERE eval_id=$1)`, e.id).Scan(&left); err != nil || left != 0 {
				t.Fatalf("%s eval: ledger and delivery rows left after the cascade: %d, err=%v", status, left, err)
			}
		}
	})

	t.Run("repo_and_connection_delete_cascade", func(t *testing.T) {
		f := base.at(t)
		for _, byConnection := range []bool{false, true} {
			// A connection of its own: one user cannot hold two connections to the same forge URL.
			conn, repo := uuid.New(), uuid.New()
			mustExec(f.ctx, t, f.pool, `INSERT INTO forge_connections(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
				VALUES ($1,$2,'github',$3,'bot',1,'x')`, conn, f.owner, "https://"+conn.String()+".example.test")
			mustExec(f.ctx, t, f.pool, `INSERT INTO repos(id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch)
				VALUES ($1,$2,1,'example/cascade','https://example.test/cascade','main')`, repo, conn)
			finished := f.evalIn(repo, "completed", false)
			f.trial(finished, 0, 1, "completed")
			row(f, finished, 300)
			unfinished := f.evalIn(repo, "running", false)
			row(f, unfinished, 300)
			sql, arg := `DELETE FROM repos WHERE id = $1`, repo
			if byConnection {
				sql, arg = `DELETE FROM forge_connections WHERE id = $1`, conn
			}
			if _, err := f.pool.Exec(f.ctx, sql, arg); err != nil {
				t.Fatalf("%s (by connection %t): %v", sql, byConnection, err)
			}
			for name, e := range map[string]wallEval{"finished": finished, "unfinished": unfinished} {
				if n := f.ledgerCount(e); n != 0 {
					t.Fatalf("%s eval (by connection %t): %d ledger rows left after the cascade", name, byConnection, n)
				}
			}
		}
	})
}

// Preservation, not new behaviour: the 00562 trigger already refused both of these, and the
// replacement must keep refusing them. A move to an earlier time or to NULL is never a backed extension.
func TestEvalWallExtensionDeadlinePreservationLiveDB(t *testing.T) {
	f := wallHeadFx(t, "evwall_keep_")
	e := f.eval("running", false)
	tr := f.trial(e, 0, 1, "running")
	f.stamp(tr)
	f.mustExtend(e, 300, tr)

	_, err := f.pool.Exec(f.ctx, `UPDATE eval_trials SET wall_deadline_at = wall_deadline_at - interval '1 second' WHERE id = $1`, tr.id)
	wallRequire(t, "move earlier", err, "23514", wallMoveRefused)
	_, err = f.pool.Exec(f.ctx, `UPDATE eval_trials SET wall_deadline_at = NULL, wall_extension_seconds = 0 WHERE id = $1`, tr.id)
	wallRequire(t, "move to NULL", err, "23514", wallMoveRefused)
	_, err = f.pool.Exec(f.ctx, `UPDATE eval_trials SET wall_deadline_at = NULL WHERE id = $1`, tr.id)
	wallRequire(t, "clear the deadline alone", err, "23514", wallMoveRefused)
	// Backed by a row of its own, an earlier move is still refused: only a forward move by the row's amount is paid for.
	err = f.inTx(func(tx pgx.Tx) error {
		if err := f.appendExt(tx, e, 300); err != nil {
			return err
		}
		return f.moveBy(tx, tr, 300, -300)
	})
	wallRequire(t, "counter forward, deadline backward", err, "23514", wallMoveRefused)
	f.wantState("after the refusals", tr, 300)
}

// The generated first-stamp query folds the ledger total into the deadline and the counter, and a
// reclaim stamp changes nothing.
func TestStampEvalTrialDeadlineExtensionsLiveDB(t *testing.T) {
	base := wallHeadFx(t, "evwall_stamp_")
	q := store.New(base.pool)
	stamp := func(f *wallFx, tr wallTrial) (time.Time, error) {
		f.t.Helper()
		got, err := q.StampEvalTrialDeadline(f.ctx, pgtype.UUID{Bytes: tr.run, Valid: true})
		return got.Time, err
	}

	t.Run("empty_ledger_stamps_the_base_limit", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		got, err := stamp(f, tr)
		if err != nil || !got.Equal(f.deadline(0)) {
			t.Fatalf("stamp = %v, %v; want %v", got, err, f.deadline(0))
		}
		f.wantState("after the stamp", tr, 0)
	})

	t.Run("ledger_total_folds_into_the_first_stamp", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		for _, seconds := range []int{300, 600} {
			if err := f.inTx(func(tx pgx.Tx) error { return f.appendExt(tx, e, seconds) }); err != nil {
				t.Fatal(err)
			}
		}
		got, err := stamp(f, tr)
		if err != nil || !got.Equal(f.deadline(900)) {
			t.Fatalf("stamp = %v, %v; want %v", got, err, f.deadline(900))
		}
		f.wantState("after the stamp", tr, 900)
	})

	t.Run("reclaim_stamp_is_a_no_op", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		tr := f.trial(e, 0, 1, "running")
		if _, err := stamp(f, tr); err != nil {
			t.Fatal(err)
		}
		again, err := stamp(f, tr)
		if err != nil || !again.Equal(f.deadline(0)) {
			t.Fatalf("reclaim stamp = %v, %v; want %v", again, err, f.deadline(0))
		}
		f.mustExtend(e, 900, tr)
		again, err = stamp(f, tr)
		if err != nil || !again.Equal(f.deadline(900)) {
			t.Fatalf("reclaim stamp after an extension = %v, %v; want the extended %v", again, err, f.deadline(900))
		}
		f.wantState("after the reclaim stamps", tr, 900)
	})

	t.Run("unclaimed_or_not_running_stamps_nothing", func(t *testing.T) {
		f := base.at(t)
		e := f.eval("running", false)
		unclaimed := f.trialAt(e, 0, 1, "running", nil)
		if _, err := stamp(f, unclaimed); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("unclaimed run: %v, want no rows", err)
		}
		notRunning := f.trial(e, 1, 1, "not_started")
		if _, err := stamp(f, notRunning); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("not running: %v, want no rows", err)
		}
	})
}

// wallMigration is an isolated database at exactly the migration under test, cloned from a template.
type wallMigration struct {
	*wallFx
	dsn      string
	version  int64
	baseline int64
}

func wallMigrationVersion(t *testing.T) int64 {
	t.Helper()
	return pairedMigrationVersion(t, "eval_wall_extensions.sql")
}

// wallPriorHead is the highest migration number below version, read from the migration files.
func wallPriorHead(t *testing.T, version int64) int64 {
	t.Helper()
	files, err := filepath.Glob("migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("list migrations: %v %v", files, err)
	}
	var prior int64
	for _, file := range files {
		numeric, _, _ := strings.Cut(filepath.Base(file), "_")
		n, err := strconv.ParseInt(numeric, 10, 64)
		if err != nil {
			t.Fatalf("migration %s: %v", file, err)
		}
		if n < version && n > prior {
			prior = n
		}
	}
	return prior
}

func newWallMigrations(t *testing.T) (evalOpVersions, int64) {
	t.Helper()
	version := wallMigrationVersion(t)
	return newEvalOpVersions(t, version), version
}

func (versions evalOpVersions) wall(t *testing.T, prefix string, version int64) wallMigration {
	t.Helper()
	d := versions.db(t, prefix, version)
	m := wallMigration{wallFx: newWallFx(d), dsn: d.dsn, version: version}
	if err := d.pool.QueryRow(d.ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied AND version_id < $1`, version).Scan(&m.baseline); err != nil {
		t.Fatal(err)
	}
	if want := wallPriorHead(t, version); m.baseline != want {
		t.Fatalf("goose's applied version below %d is %d, the migration files say %d", version, m.baseline, want)
	}
	return m
}

type wallSchema struct {
	applied                              int64
	column, extensions, deliveries       bool
	appendOnlyFn, appendOnlyTrigger      bool
	deadlineTrigger                      string
	deadlineFnConfig, appendOnlyFnConfig []string
	deadlineFnVolatility                 string
}

func (m wallMigration) schema() wallSchema {
	m.t.Helper()
	var s wallSchema
	if err := m.pool.QueryRow(m.ctx, `SELECT
		(SELECT max(version_id) FROM goose_db_version WHERE is_applied),
		EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema()
		        AND table_name = 'eval_trials' AND column_name = 'wall_extension_seconds'),
		to_regclass('eval_wall_extensions') IS NOT NULL,
		to_regclass('eval_wall_extension_deliveries') IS NOT NULL,
		to_regprocedure('fn_eval_wall_extension_append_only()') IS NOT NULL,
		EXISTS (SELECT 1 FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		        WHERE c.relname = 'eval_wall_extensions' AND t.tgname = 'eval_wall_extensions_append_only' AND NOT t.tgisinternal),
		COALESCE((SELECT pg_get_triggerdef(t.oid) FROM pg_trigger t
		          WHERE t.tgrelid = 'eval_trials'::regclass AND t.tgname = 'eval_trials_immutable_deadline'), ''),
		(SELECT proconfig FROM pg_proc WHERE oid = 'fn_eval_trial_immutable_deadline()'::regprocedure),
		(SELECT proconfig FROM pg_proc WHERE oid = to_regprocedure('fn_eval_wall_extension_append_only()')),
		(SELECT provolatile::text FROM pg_proc WHERE oid = 'fn_eval_trial_immutable_deadline()'::regprocedure)`).
		Scan(&s.applied, &s.column, &s.extensions, &s.deliveries, &s.appendOnlyFn, &s.appendOnlyTrigger,
			&s.deadlineTrigger, &s.deadlineFnConfig, &s.appendOnlyFnConfig, &s.deadlineFnVolatility); err != nil {
		m.t.Fatal(err)
	}
	return s
}

func wallPinned(config []string) bool {
	return len(config) == 1 && regexp.MustCompile(`^search_path=pg_catalog, "?\w+"?, pg_temp$`).MatchString(config[0])
}

func (m wallMigration) requireSchema(up bool) {
	m.t.Helper()
	s := m.schema()
	want := m.baseline
	if up {
		want = m.version
	}
	deadlineTrigger := "BEFORE UPDATE OF wall_deadline_at ON"
	if up {
		deadlineTrigger = "BEFORE INSERT OR UPDATE OF wall_deadline_at, wall_extension_seconds ON"
	}
	ok := s.applied == want && s.column == up && s.extensions == up && s.deliveries == up &&
		s.appendOnlyFn == up && s.appendOnlyTrigger == up &&
		strings.Contains(s.deadlineTrigger, deadlineTrigger) &&
		wallPinned(s.deadlineFnConfig) == up && wallPinned(s.appendOnlyFnConfig) == up
	if up {
		// VOLATILE is load-bearing: a READ COMMITTED stamp that waited on a row lock while an
		// extension committed must see that ledger row (fresh snapshot per statement) and
		// raise 40001. Under STABLE it would commit a short wall.
		ok = ok && s.deadlineFnVolatility == "v"
	} else {
		ok = ok && s.deadlineFnConfig == nil && s.appendOnlyFnConfig == nil
	}
	if !ok {
		m.t.Fatalf("schema mismatch (want up=%t at version %d): %+v", up, want, s)
	}
}

func (m wallMigration) requireDownRefused() {
	m.t.Helper()
	err := store.MigrateDownTo(m.ctx, m.dsn, m.baseline)
	if err == nil || !wallDownRefusal.MatchString(err.Error()) {
		m.t.Fatalf("Down was not refused by the extension guard: %.400v", err)
	}
	m.requireSchema(true)
}

func (m wallMigration) down() {
	m.t.Helper()
	if err := store.MigrateDownTo(m.ctx, m.dsn, m.baseline); err != nil {
		m.t.Fatalf("Down: %v", err)
	}
}

func (m wallMigration) up() {
	m.t.Helper()
	if err := store.MigrateTo(m.ctx, m.dsn, m.version); err != nil {
		m.t.Fatalf("Up: %v", err)
	}
}

func TestEvalWallExtensionsDownLiveDB(t *testing.T) {
	versions, version := newWallMigrations(t)

	t.Run("fresh_stand_has_the_schema", func(t *testing.T) {
		versions.wall(t, "evwall_up_", version).requireSchema(true)
	})

	// Each unfinished shape refuses while it holds an extension row.
	for _, c := range []struct {
		name  string
		build func(m wallMigration)
	}{
		{"running_eval_with_a_running_trial", func(m wallMigration) {
			e := m.eval("running", false)
			tr := m.trial(e, 0, 1, "running")
			m.stamp(tr)
			m.mustExtend(e, 600, tr)
		}},
		{"eval_between_rounds_has_no_running_trial", func(m wallMigration) {
			e := m.eval("running", false)
			tr := m.trial(e, 0, 1, "running")
			m.stamp(tr)
			m.mustExtend(e, 600, tr)
			mustExec(m.ctx, m.t, m.pool, `UPDATE eval_trials SET status='completed', finished_at=now() WHERE id=$1`, tr.id)
		}},
		{"grading_eval", func(m wallMigration) {
			e := m.eval("grading", false)
			m.trial(e, 0, 1, "completed")
			mustExec(m.ctx, m.t, m.pool, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
				VALUES ($1,600,7800,'k',$2)`, e.id, m.owner)
		}},
		{"draft_eval", func(m wallMigration) {
			e := m.eval("draft", false)
			mustExec(m.ctx, m.t, m.pool, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
				VALUES ($1,600,7800,'k',$2)`, e.id, m.owner)
		}},
		{"stopped_eval_with_a_running_trial", func(m wallMigration) {
			e := m.eval("failed", true)
			m.trial(e, 0, 1, "running")
			mustExec(m.ctx, m.t, m.pool, `INSERT INTO eval_wall_extensions (eval_id,seconds,wall_seconds_after,idempotency_key,created_by)
				VALUES ($1,600,7800,'k',$2)`, e.id, m.owner)
		}},
	} {
		t.Run("refuses_"+c.name, func(t *testing.T) {
			m := versions.wall(t, "evwall_dn_", version)
			c.build(m)
			m.requireDownRefused()
			if n := m.ledgerRows(); n != 1 {
				t.Fatalf("the refused Down left %d ledger rows, want 1", n)
			}
		})
	}

	t.Run("allows_after_finish_and_restores_the_strict_trigger", func(t *testing.T) {
		m := versions.wall(t, "evwall_fin_", version)
		e := m.eval("running", false)
		tr := m.trial(e, 0, 1, "running")
		m.stamp(tr)
		m.mustExtend(e, 600, tr)
		m.requireDownRefused()

		mustExec(m.ctx, t, m.pool, `UPDATE eval_trials SET status='completed', finished_at=now() WHERE id=$1`, tr.id)
		mustExec(m.ctx, t, m.pool, `UPDATE evals SET status='completed', finished_at=now() WHERE id=$1`, e.id)
		m.down()
		m.requireSchema(false)
		var deadline time.Time
		if err := m.pool.QueryRow(m.ctx, `SELECT wall_deadline_at FROM eval_trials WHERE id=$1`, tr.id).Scan(&deadline); err != nil || !deadline.Equal(m.deadline(600)) {
			t.Fatalf("Down changed the extended deadline: %v, %v", deadline, err)
		}
		_, err := m.pool.Exec(m.ctx, `UPDATE eval_trials SET wall_deadline_at = wall_deadline_at + interval '1 second' WHERE id = $1`, tr.id)
		wallRequire(t, "deadline change after Down", err, "23514", wallStrictImmutable)
		// The restored function still lets an unset deadline be stamped.
		other := m.trialAt(m.eval("running", false), 0, 1, "running", &m.claimed)
		if _, err := m.pool.Exec(m.ctx, `UPDATE eval_trials SET wall_deadline_at = $2 WHERE id = $1`, other.id, m.deadline(0)); err != nil {
			t.Fatalf("first stamp after Down: %v", err)
		}
	})

	t.Run("round_trip_up_down_up", func(t *testing.T) {
		m := versions.wall(t, "evwall_rt_", version)
		e := m.eval("completed", false)
		tr := m.trial(e, 0, 1, "running")
		m.stamp(tr)
		m.mustExtend(e, 600, tr)
		mustExec(m.ctx, t, m.pool, `UPDATE eval_trials SET status='completed', finished_at=now() WHERE id=$1`, tr.id)
		m.down()
		m.requireSchema(false)
		m.up()
		m.requireSchema(true)
		if n := m.ledgerRows(); n != 0 {
			t.Fatalf("ledger rows after Up = %d, want a fresh empty table", n)
		}
		var counter int32
		if err := m.pool.QueryRow(m.ctx, `SELECT wall_extension_seconds FROM eval_trials WHERE id=$1`, tr.id).Scan(&counter); err != nil || counter != 0 {
			t.Fatalf("counter of a trial stamped before the second Up = %d, %v; want the new column's default", counter, err)
		}
		// The re-applied trigger works end to end.
		fresh := m.eval("running", false)
		freshTrial := m.trial(fresh, 0, 1, "running")
		m.stamp(freshTrial)
		m.mustExtend(fresh, 300, freshTrial)
		m.wantState("extension after the round trip", freshTrial, 300)
	})
}

func (m wallMigration) ledgerRows() int {
	m.t.Helper()
	var n int
	if err := m.pool.QueryRow(m.ctx, `SELECT count(*) FROM eval_wall_extensions`).Scan(&n); err != nil {
		m.t.Fatal(err)
	}
	return n
}

// The statements below are the previous release's, copied from the tree before this change. After
// a Down they must keep working against the older schema: stamp, lock, read, list and settle.
const (
	prevStampEvalTrialDeadline = `UPDATE eval_trials t SET wall_deadline_at = COALESCE(t.wall_deadline_at,
    r.claimed_at + make_interval(secs => e.trial_wall_seconds))
FROM runs r, evals e
WHERE t.run_id = r.id AND e.id = t.eval_id AND t.run_id = $1
  AND t.status = 'running' AND r.claimed_at IS NOT NULL
RETURNING t.wall_deadline_at`

	prevGetEvalTrialByRun = `SELECT id, eval_id, candidate_id, ordinal, run_id, status, failure_reason, base_sha, wall_deadline_at, finished_at, artifact_receipt_id, artifact_worker_id, artifact_claim_generation, artifact_digest, head_sha, tree_sha, patch, patch_sha256, patch_size, neutral_pack, artifacts_purged_at, queue_ms, active_ms, elapsed_ms, limit_wait_count, usage_finalized_at, usage_snapshot, cost_usd, cost_status, publication_scan_digest, publication_scanned_at FROM eval_trials WHERE run_id = $1`

	prevLockEvalTrialByRun = `SELECT id, eval_id, candidate_id, ordinal, run_id, status, failure_reason, base_sha, wall_deadline_at, finished_at, artifact_receipt_id, artifact_worker_id, artifact_claim_generation, artifact_digest, head_sha, tree_sha, patch, patch_sha256, patch_size, neutral_pack, artifacts_purged_at, queue_ms, active_ms, elapsed_ms, limit_wait_count, usage_finalized_at, usage_snapshot, cost_usd, cost_status, publication_scan_digest, publication_scanned_at FROM eval_trials WHERE run_id = $1 FOR UPDATE`

	prevGetEvalForOwner = `SELECT id, owner_user_id, repo_id, idempotency_key, revision, issue_iid, issue_title, issue_body, issue_digest, base_sha, status, max_trials, trial_settings, failure_reason, trial_wall_seconds, spend_threshold_usd, publish_mode, admission_summary, created_at, confirmed_at, finished_at, grade_config, holdout_version, holdout_verification_attempt_id, paired FROM evals WHERE id = $1 AND owner_user_id = $2`

	prevListTrialViews = `SELECT t.id,c.label,t.ordinal,t.run_id,t.status,t.failure_reason,
		t.queue_ms,t.active_ms,t.elapsed_ms,t.limit_wait_count,t.cost_status,t.cost_usd::text,t.patch_size
		FROM eval_trials t JOIN eval_candidates c ON c.id=t.candidate_id AND c.eval_id=t.eval_id
		WHERE t.eval_id=$1 ORDER BY t.ordinal,c.label`

	prevSnapshotTrial = `WITH usage AS (
		SELECT u.input_tokens, u.cache_read_tokens, u.cache_creation_tokens, u.output_tokens,
		    CASE WHEN u.cost_status='metered' THEN u.cost_usd END AS cost_usd,
		    COALESCE(u.cost_status,'unreported') AS cost_status
		FROM (SELECT $2::uuid AS id) target LEFT JOIN run_usage_totals u ON u.run_id=target.id
	)
	UPDATE eval_trials t SET status=$3, failure_reason=NULLIF($4,''), finished_at=r.finished_at,
	    queue_ms=CASE WHEN r.first_started_at IS NOT NULL
	        THEN GREATEST(0, (EXTRACT(EPOCH FROM r.first_started_at-r.created_at)*1000)::bigint) END,
	    elapsed_ms=CASE WHEN r.first_started_at IS NOT NULL
	        THEN GREATEST(0, (EXTRACT(EPOCH FROM r.finished_at-r.first_started_at)*1000)::bigint) END,
	    active_ms=CASE WHEN r.first_started_at IS NOT NULL
	        THEN GREATEST(0, (EXTRACT(EPOCH FROM r.finished_at-r.first_started_at)*1000)::bigint
	            - r.budget_paused_seconds::bigint*1000) END,
	    limit_wait_count=(SELECT count(*)::int FROM run_messages m
        WHERE m.run_id=r.id AND m.claim_generation=r.claim_generation AND m.kind='limit_wait' AND m.agent='worker'),
    usage_finalized_at=r.finished_at,
	    usage_snapshot=to_jsonb(usage), cost_status=usage.cost_status, cost_usd=usage.cost_usd
	FROM runs r CROSS JOIN usage
	WHERE t.id=$1 AND t.run_id=r.id AND r.id=$2
	    AND (r.claim_released_at IS NOT NULL OR (r.claim_generation=0 AND r.status='cancelled'))
	    AND t.status='running' AND t.usage_finalized_at IS NULL`

	prevFinishEval = `UPDATE evals SET
	status = CASE WHEN grade_config IS NULL AND holdout_version IS NULL THEN 'completed' ELSE 'grading' END,
	finished_at = CASE WHEN grade_config IS NULL AND holdout_version IS NULL THEN $2::timestamptz END
	WHERE id=$1 AND status='running' AND NOT EXISTS (
	    SELECT 1 FROM eval_trials WHERE eval_id=$1
	    AND ((status = 'running' OR (status = 'not_started' AND failure_reason IS NULL)) OR (run_id IS NOT NULL AND usage_finalized_at IS NULL))
	)`
)

func TestEvalWallExtensionsRollbackKeepsPreviousReleaseWorkingLiveDB(t *testing.T) {
	versions, version := newWallMigrations(t)
	m := versions.wall(t, "evwall_prev_", version)

	// A running eval whose trial is claimed and not yet stamped: the state a rollback meets mid-run.
	e := m.eval("running", false)
	tr := m.trial(e, 0, 1, "running")
	m.down()
	m.requireSchema(false)
	prior := wallPriorHead(t, version)
	var applied int64
	if err := m.pool.QueryRow(m.ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&applied); err != nil || applied != prior {
		t.Fatalf("applied version after Down = %d, %v; want the prior head %d", applied, err, prior)
	}

	// read runs a previous-release query that returns one row and gives back its first column.
	read := func(what string, q store.DBTX, sql string, args ...any) any {
		t.Helper()
		rows, err := q.Query(m.ctx, sql, args...)
		if err != nil {
			t.Fatalf("previous release %s: %v", what, err)
		}
		vals, err := pgx.CollectOneRow(rows, func(r pgx.CollectableRow) ([]any, error) { return r.Values() })
		if err != nil {
			t.Fatalf("previous release %s: %v", what, err)
		}
		return vals[0]
	}
	run := pgtype.UUID{Bytes: tr.run, Valid: true}
	if got := read("StampEvalTrialDeadline", m.pool, prevStampEvalTrialDeadline, run); !got.(time.Time).Equal(m.deadline(0)) {
		t.Fatalf("previous release stamp = %v, want %v", got, m.deadline(0))
	}
	if got := read("GetEvalTrialByRun", m.pool, prevGetEvalTrialByRun, run); got != [16]byte(tr.id) {
		t.Fatalf("previous release GetEvalTrialByRun id = %v, want %v", got, tr.id)
	}
	lockTx, err := m.pool.Begin(m.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockTx.Rollback(m.ctx) }()
	if got := read("LockEvalTrialByRun", lockTx, prevLockEvalTrialByRun, run); got != [16]byte(tr.id) {
		t.Fatalf("previous release LockEvalTrialByRun id = %v, want %v", got, tr.id)
	}
	if err := lockTx.Rollback(m.ctx); err != nil {
		t.Fatal(err)
	}
	if got := read("GetEvalForOwner", m.pool, prevGetEvalForOwner, e.id, m.owner); got != [16]byte(e.id) {
		t.Fatalf("previous release GetEvalForOwner id = %v, want %v", got, e.id)
	}
	if got := read("trial views", m.pool, prevListTrialViews, e.id); got != [16]byte(tr.id) {
		t.Fatalf("previous release trial views first id = %v, want %v", got, tr.id)
	}

	// Settle as the previous release does: the run ends cancelled, then the trial and the eval close.
	mustExec(m.ctx, t, m.pool, `UPDATE runs SET status='cancelled', finished_at=now() WHERE id=$1`, tr.run)
	if tag, err := m.pool.Exec(m.ctx, prevSnapshotTrial, tr.id, tr.run, "cancelled", ""); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("previous release settlement: rows=%d err=%v", tag.RowsAffected(), err)
	}
	if tag, err := m.pool.Exec(m.ctx, prevFinishEval, e.id, time.Now().UTC()); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("previous release eval finish: rows=%d err=%v", tag.RowsAffected(), err)
	}
	var evalStatus string
	if err := m.pool.QueryRow(m.ctx, `SELECT status FROM evals WHERE id=$1`, e.id).Scan(&evalStatus); err != nil || evalStatus != "completed" {
		t.Fatalf("eval after the previous release settled it: %q, %v", evalStatus, err)
	}
}
