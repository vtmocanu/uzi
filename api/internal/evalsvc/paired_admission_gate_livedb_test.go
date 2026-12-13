package evalsvc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// paired_admission_gate_livedb_test.go drives 00614's eval_trials_running_gate trigger and the per-candidate
// unique index with raw SQL, below the service: a sequential eval admits one running trial, a paired eval the
// two trials of one ordinal, and every transition into running serializes on the eval row.

const (
	gateName      = "eval_trials_running_gate"
	candidateName = "eval_trials_one_running_per_candidate_idx"
)

// gateEval is an eval and its two candidates created with raw SQL and no trial rows.
type gateEval struct {
	env    *opEnv
	id     uuid.UUID
	cand   map[string]uuid.UUID
	paired bool
}

func (e *opEnv) newGateEval(t *testing.T, paired bool) *gateEval {
	t.Helper()
	owner, repo := e.newOwner(t)
	g := &gateEval{env: e, id: uuid.New(), cand: map[string]uuid.UUID{"a": uuid.New(), "b": uuid.New()}, paired: paired}
	e.exec(t, `INSERT INTO evals (id, owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body, issue_digest, base_sha,
		max_trials, trial_settings, admission_summary, paired)
		VALUES ($1, $2, $3, $4, 9, 'issue', 'body', $5, $6, 6, '{"version":1}'::jsonb, '{}'::jsonb, $7)`,
		g.id, owner, repo, "gate-"+g.id.String(), strings.Repeat("a", 64), strings.Repeat("a", 40), paired)
	for label, id := range g.cand {
		e.exec(t, `INSERT INTO eval_candidates (id, eval_id, label, harness, model, effort, trials) VALUES ($1, $2, $3, 'claude', 'sonnet', 'medium', 3)`,
			id, g.id, label)
	}
	return g
}

// insert writes one trial row directly, in the given status, and returns the database's answer.
func (g *gateEval) insert(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, label string, ordinal int, status string) (uuid.UUID, error) {
	var id uuid.UUID
	err := db.QueryRow(ctx, `INSERT INTO eval_trials (eval_id, candidate_id, ordinal, base_sha, status) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		g.id, g.cand[label], ordinal, strings.Repeat("a", 40), status).Scan(&id)
	return id, err
}

func (g *gateEval) mustInsert(t *testing.T, label string, ordinal int, status string) uuid.UUID {
	t.Helper()
	id, err := g.insert(t.Context(), g.env.pool, label, ordinal, status)
	if err != nil {
		t.Fatalf("insert %s@%d %s: %v", label, ordinal, status, err)
	}
	return id
}

const setRunning = `UPDATE eval_trials SET status = 'running' WHERE id = $1`

// wantRefused asserts a write was refused with SQLSTATE 23505 under the named constraint.
func wantRefused(t *testing.T, err error, constraint string) {
	t.Helper()
	e := pgErrOf(err)
	if e == nil || e.Code != "23505" || e.ConstraintName != constraint {
		t.Fatalf("error = %v, want 23505 under %s", err, constraint)
	}
}

func wantSQLState(t *testing.T, err error, code string) {
	t.Helper()
	if e := pgErrOf(err); e == nil || e.Code != code {
		t.Fatalf("error = %v, want SQLSTATE %s", err, code)
	}
}

func TestEvalPairedRunningGateLiveDB(t *testing.T) {
	env := newOpEnv(t)
	ctx := t.Context()

	// Case 20: the gate on INSERT.
	t.Run("insert", func(t *testing.T) {
		t.Run("sequential admits one running trial", func(t *testing.T) {
			g := env.newGateEval(t, false)
			g.mustInsert(t, "a", 1, "running")
			_, err := g.insert(ctx, env.pool, "b", 1, "running")
			wantRefused(t, err, gateName)
		})
		t.Run("paired refuses another ordinal of the same candidate", func(t *testing.T) {
			g := env.newGateEval(t, true)
			g.mustInsert(t, "a", 1, "running")
			_, err := g.insert(ctx, env.pool, "a", 2, "running")
			wantRefused(t, err, gateName)
		})
		t.Run("paired refuses the other candidate at another ordinal", func(t *testing.T) {
			g := env.newGateEval(t, true)
			g.mustInsert(t, "a", 1, "running")
			_, err := g.insert(ctx, env.pool, "b", 2, "running")
			wantRefused(t, err, gateName)
		})
		t.Run("paired admits the partner of the same ordinal", func(t *testing.T) {
			g := env.newGateEval(t, true)
			g.mustInsert(t, "a", 1, "running")
			g.mustInsert(t, "b", 1, "running")
		})
	})

	// Case 21: with the trigger off, the per-candidate index alone refuses a second running trial of one candidate.
	t.Run("per-candidate backstop", func(t *testing.T) {
		env.exec(t, `ALTER TABLE eval_trials DISABLE TRIGGER `+gateName)
		t.Cleanup(func() {
			if _, err := env.pool.Exec(context.Background(), `ALTER TABLE eval_trials ENABLE TRIGGER `+gateName); err != nil {
				t.Errorf("re-enable the running gate: %v", err)
			}
		})
		g := env.newGateEval(t, true)
		g.mustInsert(t, "a", 1, "running")
		// The control: with the trigger off the cross-ordinal write it would refuse goes through.
		g.mustInsert(t, "b", 2, "running")
		_, err := g.insert(ctx, env.pool, "a", 2, "running")
		wantRefused(t, err, candidateName)
	})

	// Case 22: the gate on UPDATE into running.
	t.Run("update", func(t *testing.T) {
		seed := func(t *testing.T, paired bool, trials ...[2]any) (*gateEval, map[string]uuid.UUID) {
			t.Helper()
			g := env.newGateEval(t, paired)
			ids := map[string]uuid.UUID{}
			for _, tr := range trials {
				label, ordinal := tr[0].(string), tr[1].(int)
				ids[fmt.Sprintf("%s%d", label, ordinal)] = g.mustInsert(t, label, ordinal, "not_started")
			}
			return g, ids
		}
		set := func(id uuid.UUID) error {
			_, err := env.pool.Exec(ctx, setRunning, id)
			return err
		}
		t.Run("sequential", func(t *testing.T) {
			_, ids := seed(t, false, [2]any{"a", 1}, [2]any{"b", 1})
			if err := set(ids["a1"]); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, set(ids["b1"]), gateName)
		})
		t.Run("paired", func(t *testing.T) {
			_, ids := seed(t, true, [2]any{"a", 1}, [2]any{"a", 2}, [2]any{"b", 1}, [2]any{"b", 2})
			if err := set(ids["a1"]); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, set(ids["a2"]), gateName)
			wantRefused(t, set(ids["b2"]), gateName)
			if err := set(ids["b1"]); err != nil {
				t.Fatalf("the partner of the same ordinal: %v", err)
			}
		})
	})

	// Case 23: REPEATABLE READ. The trigger's eval-row UPDATE makes a writer whose snapshot predates a concurrent
	// update of that row fail with 40001, even on a legal first transition.
	t.Run("repeatable read", func(t *testing.T) {
		begin := func(t *testing.T) pgx.Tx {
			t.Helper()
			tx, err := env.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			if _, err := tx.Exec(ctx, `SELECT 1`); err != nil { // take the snapshot
				t.Fatal(err)
			}
			return tx
		}
		t.Run("a legal first transition with no concurrent eval update", func(t *testing.T) {
			g := env.newGateEval(t, false)
			a := g.mustInsert(t, "a", 1, "not_started")
			tx := begin(t)
			if _, err := tx.Exec(ctx, setRunning, a); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("a snapshot older than a concurrent eval-row update", func(t *testing.T) {
			g := env.newGateEval(t, true)
			a := g.mustInsert(t, "a", 1, "not_started")
			tx := begin(t)
			env.exec(t, `UPDATE evals SET paired = paired WHERE id = $1`, g.id)
			_, err := tx.Exec(ctx, setRunning, a)
			wantSQLState(t, err, "40001")
		})
		t.Run("two sessions racing a@1 against b@2", func(t *testing.T) {
			g := env.newGateEval(t, true)
			a1 := g.mustInsert(t, "a", 1, "not_started")
			b2 := g.mustInsert(t, "b", 2, "not_started")
			first, second := begin(t), begin(t)
			if _, err := first.Exec(ctx, setRunning, a1); err != nil {
				t.Fatal(err)
			}
			if err := first.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			_, err := second.Exec(ctx, setRunning, b2)
			wantSQLState(t, err, "40001")
		})
	})

	// Case 24: READ COMMITTED. The second writer waits on the eval row the first one's trigger updated, and when the
	// first commits the trigger's next statement sees it.
	t.Run("read committed interleaving", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			paired       bool
			first, other [2]any
		}{
			{"paired a@1 then b@2", true, [2]any{"a", 1}, [2]any{"b", 2}},
			{"sequential a@1 then b@1", false, [2]any{"a", 1}, [2]any{"b", 1}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := env.newGateEval(t, tc.paired)
				first := g.mustInsert(t, tc.first[0].(string), tc.first[1].(int), "not_started")
				other := g.mustInsert(t, tc.other[0].(string), tc.other[1].(int), "not_started")
				s1, err := env.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s1.Rollback(context.Background()) })
				if _, err := s1.Exec(ctx, setRunning, first); err != nil {
					t.Fatal(err)
				}
				conn, err := env.pool.Acquire(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Release()
				var pid int32
				if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					_, err := conn.Exec(ctx, setRunning, other)
					done <- err
				}()
				waitBackendLock(t, env.pool, pid, done)
				if err := s1.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				wantRefused(t, opWait(t, done), gateName)
			})
		}
	})
}

// waitBackendLock blocks until the backend is waiting on a heavyweight lock. A call that finished first never waited.
func waitBackendLock(t *testing.T, pool *pgxpool.Pool, pid int32, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("the second writer returned (%v) instead of waiting on the first one's lock", err)
		default:
		}
		var waiting bool
		if err := pool.QueryRow(t.Context(), `SELECT COALESCE((SELECT wait_event_type = 'Lock' FROM pg_stat_activity WHERE pid = $1), false)`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("backend %d never waited on a lock", pid)
}
