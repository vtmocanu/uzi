package workersvc

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// ccCheckpointFixture is a Codex cross-check child (claim generation 1, running) under a lead
// run, wired like TestPlanCrossCheckExpiryEventAndSequenceLiveDB. expire() runs the real
// PlanCrossCheckStatus expiry over a deadline already in the past.
type ccCheckpointFixture struct {
	t       *testing.T
	env     codexTestEnv
	svc     *Service
	worker  store.Worker
	leadID  uuid.UUID
	childID uuid.UUID
}

func newCCCheckpointFixture(t *testing.T) *ccCheckpointFixture {
	t.Helper()
	env := setupCodexLiveDB(t)
	userID, workerID, repoID := env.seedCodexInfra(t)
	leadID := env.seedCodexRun(t, userID, workerID, repoID)
	env.exec(`UPDATE runs SET harness='claude',auto_approve=true,plan_cross_check_required=true,
		claim_generation=1,last_seq=7 WHERE id=$1`, leadID)
	env.exec(`INSERT INTO run_messages (run_id,seq,kind,payload,claim_generation)
		VALUES ($1,7,'status','{"text":"before timeout"}',1)`, leadID)
	childID := uuid.New()
	env.exec(`INSERT INTO runs (id,user_id,repo_id,worker_id,kind,target_run_id,harness,report_only,
		budget_wall_seconds,status,claim_generation,issue_title,issue_description)
		VALUES ($1,$2,$3,$4,'cross_check',$5,'codex',true,1800,'running',1,'check','check')`,
		childID, userID, repoID, workerID, leadID)
	env.exec(`INSERT INTO cross_checks (lead_run_id,stage,round,lead_claim_generation,plan_md,milestones,
		required_capabilities,required_tools,size_class,base_commit,planning_diff,candidate_digest,
		checker_run_id,checker_harness,created_at,deadline_at)
		VALUES ($1,'plan',1,1,'plan','[]','{}','{}','s',$2,'',$3,$4,'codex',
		now()-interval '120 seconds',now()-interval '1 second')`,
		leadID, strings.Repeat("a", 40), []byte("digest"), childID)
	svc := New(env.q, env.box, testParams())
	svc.SetTxBeginner(env.pool)
	return &ccCheckpointFixture{t: t, env: env, svc: svc, worker: store.Worker{ID: workerID, UserID: userID}, leadID: leadID, childID: childID}
}

func (f *ccCheckpointFixture) append(gen int64, msgs ...IncomingMessage) error {
	f.t.Helper()
	return f.svc.AppendMessagesForClaim(f.env.ctx, f.worker, f.childID, msgs, i64(gen))
}

func (f *ccCheckpointFixture) mustAppend(gen int64, msgs ...IncomingMessage) {
	f.t.Helper()
	if err := f.append(gen, msgs...); err != nil {
		f.t.Fatalf("append: %v", err)
	}
}

func ccInit(seq int32) IncomingMessage {
	return IncomingMessage{Seq: seq, Kind: "status", Agent: "cross-checker",
		Payload: []byte(`{"event":"init","model":"gpt-x","harness":"codex"}`)}
}

func ccFrame(seq int32, event string, in, out int64, extra string) IncomingMessage {
	return IncomingMessage{Seq: seq, Kind: "status", Agent: "cross-checker", Payload: []byte(fmt.Sprintf(
		`{"event":%q,"subtype":"cross_check","modelUsage":{"gpt-x":{"inputTokens":%d,"outputTokens":%d%s}}}`,
		event, in, out, extra))}
}

func ccCheckpoint(seq int32, in, out int64) IncomingMessage {
	return ccFrame(seq, "codex_usage_checkpoint", in, out, `,"costStatus":"subscription"`)
}

func (f *ccCheckpointFixture) usageRows() []string {
	f.t.Helper()
	rows, err := f.env.pool.Query(f.env.ctx, `SELECT lineage_epoch, model, input_tokens, output_tokens,
		cache_read_tokens, cache_creation_tokens, cost_usd::text, cost_status, COALESCE(claim_generation,-1), harness
		FROM run_usage WHERE run_id=$1 ORDER BY lineage_epoch, model`, f.childID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var epoch int32
		var model, cost, status, harness string
		var in, o, cr, cc, gen int64
		if err := rows.Scan(&epoch, &model, &in, &o, &cr, &cc, &cost, &status, &gen, &harness); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("e%d %s in=%d out=%d cr=%d cc=%d cost=%s %s gen=%d %s", epoch, model, in, o, cr, cc, cost, status, gen, harness))
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *ccCheckpointFixture) wantUsage(want ...string) {
	f.t.Helper()
	got := f.usageRows()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		f.t.Fatalf("run_usage rows = %q, want %q", got, want)
	}
}

func (f *ccCheckpointFixture) frameCount() int {
	f.t.Helper()
	var n int
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*) FROM run_messages WHERE run_id=$1`, f.childID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *ccCheckpointFixture) expire() {
	f.t.Helper()
	cc, _, err := f.svc.PlanCrossCheckStatus(f.env.ctx, f.worker, f.leadID, 1, 1)
	if err != nil || cc.Verdict != "failed" || cc.ReasonClass.String != "timed_out" {
		f.t.Fatalf("expiry status: verdict=%s reason=%s err=%v", cc.Verdict, cc.ReasonClass.String, err)
	}
	child := mustRun(f.t, f.env, f.childID)
	if child.Status != "cancelled" || !child.ClaimReleasedAt.Valid {
		f.t.Fatalf("expired child: status=%s released=%v", child.Status, child.ClaimReleasedAt.Valid)
	}
}

const (
	ccRow15 = "e1 gpt-x in=15 out=5 cr=0 cc=0 cost=0.000000 subscription gen=1 codex"
	ccRow10 = "e1 gpt-x in=10 out=3 cr=0 cc=0 cost=0.000000 subscription gen=1 codex"
	ccRow12 = "e1 gpt-x in=12 out=4 cr=0 cc=0 cost=0.000000 subscription gen=1 codex"
)

func TestCrossCheckUsageCheckpointExpiryLiveDB(t *testing.T) {
	f := newCCCheckpointFixture(t)
	f.mustAppend(1, ccInit(1))
	f.wantUsage()

	// 1. A checkpoint is metered once ACKed.
	f.mustAppend(1, ccCheckpoint(2, 10, 3))
	f.wantUsage(ccRow10)
	// 2. Identical replay.
	f.mustAppend(1, ccCheckpoint(2, 10, 3))
	f.wantUsage(ccRow10)
	// 3. Conflicting resend at the same seq: the stored frame wins.
	f.mustAppend(1, ccCheckpoint(2, 99, 99))
	f.wantUsage(ccRow10)
	// 4. One batch holding a same-seq pair: only the persisted first counts.
	f.mustAppend(1, ccCheckpoint(3, 12, 4), ccCheckpoint(3, 98, 98))
	f.wantUsage(ccRow12)
	// 5. A result frame at an already-stored checkpoint seq is not folded.
	f.mustAppend(1, ccFrame(3, "result", 97, 97, ""))
	f.wantUsage(ccRow12)
	// 6. A later cumulative checkpoint.
	f.mustAppend(1, ccCheckpoint(4, 15, 5))
	f.wantUsage(ccRow15)

	// 7. Expiry cancels and releases the checker; 8. the metered row survives.
	f.expire()
	f.wantUsage(ccRow15)

	// 9. Late writes on the released claim are all refused and change nothing.
	frames := f.frameCount()
	for name, m := range map[string]IncomingMessage{
		"new checkpoint":    ccCheckpoint(5, 500, 500),
		"result":            ccFrame(6, "result", 600, 600, ""),
		"replayed seq":      ccCheckpoint(2, 99, 99),
		"same-seq conflict": ccCheckpoint(4, 700, 700),
	} {
		if err := f.append(1, m); !errors.Is(err, ErrStaleClaim) {
			t.Fatalf("late %s: err = %v, want ErrStaleClaim", name, err)
		}
	}
	if got := f.frameCount(); got != frames {
		t.Fatalf("late writes changed frame count %d -> %d", frames, got)
	}
	f.wantUsage(ccRow15)

	// 10. A refold of the persisted history reproduces the same row.
	if err := RefoldRunUsage(f.env.ctx, f.env.pool, f.env.q, mustRun(t, f.env, f.childID)); err != nil {
		t.Fatalf("refold: %v", err)
	}
	f.wantUsage(ccRow15)
}

func TestCrossCheckUsageCheckpointRollbackLiveDB(t *testing.T) {
	t.Run("unstorable frame after a checkpoint", func(t *testing.T) {
		f := newCCCheckpointFixture(t)
		f.mustAppend(1, ccInit(1))
		before := f.frameCount()
		bad := IncomingMessage{Seq: 3, Kind: "tool_result", Payload: []byte(`{"n":1e1000000}`)}
		if err := f.append(1, ccCheckpoint(2, 10, 3), bad); !errors.Is(err, ErrUnstorableMessage) {
			t.Fatalf("err = %v, want ErrUnstorableMessage", err)
		}
		if got := f.frameCount(); got != before {
			t.Fatalf("frames %d -> %d: the checkpoint at seq 2 must roll back with the batch", before, got)
		}
		f.wantUsage()
	})

	t.Run("failure inside the fold rolls back the whole append", func(t *testing.T) {
		f := newCCCheckpointFixture(t)
		f.mustAppend(1, ccInit(1))
		before := f.frameCount()
		// Test-scoped trigger: refuses only this child's run_usage write carrying the marker count.
		fn := "cdr4842_fail_" + strings.ReplaceAll(f.childID.String(), "-", "")
		// The drops use IF EXISTS in one transaction with a lock timeout, so a half-created
		// trigger is cleaned up and a stuck lock fails the test instead of hanging it.
		drop := func() {
			tx, err := f.env.pool.Begin(f.env.ctx)
			if err != nil {
				t.Errorf("drop begin: %v", err)
				return
			}
			defer func() { _ = tx.Rollback(f.env.ctx) }()
			for _, stmt := range []string{
				`SET LOCAL lock_timeout = '5s'`,
				fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON run_usage`, fn),
				fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn),
			} {
				if _, err := tx.Exec(f.env.ctx, stmt); err != nil {
					t.Errorf("drop %q: %v", stmt, err)
					return
				}
			}
			if err := tx.Commit(f.env.ctx); err != nil {
				t.Errorf("drop commit: %v", err)
			}
		}
		t.Cleanup(drop)
		f.env.exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'cdr4842 injected' USING ERRCODE = 'P4842'; END $$`, fn))
		f.env.exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT OR UPDATE ON run_usage FOR EACH ROW
			WHEN (NEW.run_id = '%s' AND NEW.input_tokens = 424242) EXECUTE FUNCTION %s()`, fn, f.childID, fn))

		err := f.append(1, ccCheckpoint(2, 10, 3), ccCheckpoint(3, 424242, 1))
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P4842" {
			t.Fatalf("err = %v, want SQLSTATE P4842", err)
		}
		if got := f.frameCount(); got != before {
			t.Fatalf("frames %d -> %d: both checkpoints must roll back", before, got)
		}
		f.wantUsage()

		drop()
		f.mustAppend(1, ccCheckpoint(2, 10, 3))
		f.wantUsage(ccRow10)
	})

	t.Run("failure at commit after every upsert succeeded rolls back the whole append", func(t *testing.T) {
		f := newCCCheckpointFixture(t)
		f.mustAppend(1, ccInit(1))
		before := f.frameCount()
		// A deferred constraint trigger runs only at COMMIT, so every frame insert and usage
		// upsert of the batch has already succeeded when it raises.
		fn := "cdr4843_fail_" + strings.ReplaceAll(f.childID.String(), "-", "")
		drop := func() {
			tx, err := f.env.pool.Begin(f.env.ctx)
			if err != nil {
				t.Errorf("drop begin: %v", err)
				return
			}
			defer func() { _ = tx.Rollback(f.env.ctx) }()
			for _, stmt := range []string{
				`SET LOCAL lock_timeout = '5s'`,
				fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON run_usage`, fn),
				fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn),
			} {
				if _, err := tx.Exec(f.env.ctx, stmt); err != nil {
					t.Errorf("drop %q: %v", stmt, err)
					return
				}
			}
			if err := tx.Commit(f.env.ctx); err != nil {
				t.Errorf("drop commit: %v", err)
			}
		}
		t.Cleanup(drop)
		f.env.exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'cdr4843 injected at commit' USING ERRCODE = 'P4843'; END $$`, fn))
		f.env.exec(fmt.Sprintf(`CREATE CONSTRAINT TRIGGER %s AFTER INSERT OR UPDATE ON run_usage
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
			WHEN (NEW.run_id = '%s'::uuid AND NEW.input_tokens = 424243) EXECUTE FUNCTION %s()`, fn, f.childID, fn))
		var deferrable, deferred bool
		if err := f.env.pool.QueryRow(f.env.ctx,
			`SELECT tgdeferrable, tginitdeferred FROM pg_trigger WHERE tgname = $1`, fn).Scan(&deferrable, &deferred); err != nil {
			t.Fatal(err)
		}
		if !deferrable || !deferred {
			t.Fatalf("trigger deferrable=%v initdeferred=%v, want both true (it must fire only at commit)", deferrable, deferred)
		}

		err := f.append(1, ccCheckpoint(2, 10, 3), ccCheckpoint(3, 424243, 1))
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P4843" {
			t.Fatalf("err = %v, want SQLSTATE P4843 from the commit-time trigger", err)
		}
		if got := f.frameCount(); got != before {
			t.Fatalf("frames %d -> %d: both checkpoints must roll back", before, got)
		}
		f.wantUsage()

		drop()
		f.mustAppend(1, ccCheckpoint(2, 10, 3))
		f.wantUsage(ccRow10)
		if got := f.frameCount(); got != before+1 {
			t.Fatalf("frames after retry = %d, want %d", got, before+1)
		}
	})
}

func TestCrossCheckUsageCheckpointSecondLegLiveDB(t *testing.T) {
	f := newCCCheckpointFixture(t)
	f.mustAppend(1, ccInit(1))
	f.mustAppend(1, ccCheckpoint(2, 10, 3))
	// Reclaim to generation 2: a delivered init, then that leg's own cumulative checkpoint.
	f.env.exec(`UPDATE runs SET claim_generation=2, claim_released_at=NULL WHERE id=$1`, f.childID)
	f.mustAppend(2, ccInit(3))
	f.mustAppend(2, ccCheckpoint(4, 4, 1))
	f.wantUsage(ccRow10, "e2 gpt-x in=4 out=1 cr=0 cc=0 cost=0.000000 subscription gen=2 codex")
}

func TestCrossCheckUsageCheckpointMixedVersionLiveDB(t *testing.T) {
	f := newCCCheckpointFixture(t)
	f.mustAppend(1, ccInit(1))
	// An older API stored the checkpoint without folding it.
	f.env.exec(`INSERT INTO run_messages (run_id,seq,kind,agent,payload,claim_generation)
		VALUES ($1,2,'status','cross-checker',$2,1)`, f.childID, string(ccCheckpoint(2, 10, 3).Payload))
	// A lost-ACK retry reaching the updated API inserts nothing, so folds nothing.
	f.mustAppend(1, ccCheckpoint(2, 10, 3))
	f.wantUsage()
	// Only an explicit refold counts it.
	if err := RefoldRunUsage(f.env.ctx, f.env.pool, f.env.q, mustRun(t, f.env, f.childID)); err != nil {
		t.Fatalf("refold: %v", err)
	}
	f.wantUsage(ccRow10)
}

func TestCrossCheckUsageCheckpointThenFailureLiveDB(t *testing.T) {
	f := newCCCheckpointFixture(t)
	f.mustAppend(1, ccInit(1))
	f.mustAppend(1, ccCheckpoint(2, 10, 3))
	f.wantUsage(ccRow10)
	final := IncomingMessage{Seq: 3, Kind: "error", Agent: "cross-checker", Payload: []byte(
		`{"event":"result","is_error":true,"modelUsage":{"gpt-x":{"inputTokens":20,"outputTokens":6,"costStatus":"subscription"}}}`)}
	f.mustAppend(1, final)
	if _, applied, err := f.svc.SetState(f.env.ctx, f.worker, f.childID, StateRequest{State: "failed", ClaimGeneration: i64Ptr(1)}); err != nil || !applied {
		t.Fatalf("failed report: applied=%v err=%v", applied, err)
	}
	f.wantUsage("e1 gpt-x in=20 out=6 cr=0 cc=0 cost=0.000000 subscription gen=1 codex")
	if st := mustRun(t, f.env, f.childID).Status; st != "failed" {
		t.Fatalf("status = %s, want failed", st)
	}
}

func TestCrossCheckUsageCheckpointCostMergeLiveDB(t *testing.T) {
	f := newCCCheckpointFixture(t)
	f.mustAppend(1, ccInit(1))
	// An unreported checkpoint (no cost marker), then a metered final result.
	f.mustAppend(1, ccFrame(2, "codex_usage_checkpoint", 10, 3, ""))
	f.wantUsage("e1 gpt-x in=10 out=3 cr=0 cc=0 cost=0.000000 unreported gen=1 codex")
	f.mustAppend(1, ccFrame(3, "result", 20, 6, `,"costUSD":0.5,"costStatus":"metered"`))
	f.wantUsage("e1 gpt-x in=20 out=6 cr=0 cc=0 cost=0.000000 unreported gen=1 codex")
}

func TestCrossCheckUsageCheckpointCancelBeforeUsageLiveDB(t *testing.T) {
	f := newCCCheckpointFixture(t)
	f.mustAppend(1, ccInit(1))
	f.expire()
	f.wantUsage()
}
