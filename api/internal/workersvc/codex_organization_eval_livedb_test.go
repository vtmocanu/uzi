package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func addOrganizationEvalCaps(f *pcFix) {
	caps := append([]string{capability.CodexProviderOperatorV1, capability.CodexProviderOperatorEvalV1,
		capability.CodexProviderCheckerV1, capability.CodexCustomModelV1}, codexOperatorFloorCaps...)
	f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, f.workerID, caps)
}

func removeOrganizationEvalCapability(f *pcFix) {
	f.env.exec(`UPDATE workers SET protocol_capabilities = array_remove(protocol_capabilities, $2) WHERE id = $1`,
		f.workerID, capability.CodexProviderOperatorEvalV1)
}

func assertOrganizationEvalSignal(t *testing.T, payload *ClaimPayload, d *opDef) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(encoded)
	if !payload.OrganizationOutputGuardRequired || !strings.Contains(wire, `"organization_output_guard_required":true`) {
		t.Fatal("organization-funded eval payload is missing the output guard signal")
	}
	if strings.Contains(wire, d.custody.String()) || strings.Contains(wire, `"key_mode"`) {
		t.Fatal("claim includes custody metadata")
	}
}

func TestCodexOrganizationEvalTrialClaimLiveDB(t *testing.T) {
	t.Run("capability and delivery", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		removeOrganizationEvalCapability(f.pcFix)
		p, err := f.claim(t)
		run := mustRun(t, f.env, f.runID())
		if p != nil || err != nil || run.Status != "queued" || run.ClaimGeneration != 0 {
			t.Fatalf("worker without output guard obtained a claim: payload=%t, status=%s, generation=%d, error=%v", p != nil, run.Status, run.ClaimGeneration, err)
		}
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads before eligible claim = %d, want zero", n)
		}
		addOrganizationEvalCaps(f.pcFix)
		p, err = f.claim(t)
		f.wantDelivered(t, p, err)
		assertOrganizationEvalSignal(t, p, f.d)
		generation, nextSeq := p.ClaimGeneration, p.LastSeq+1
		appendFrame := func(body string) error {
			return f.svc.AppendMessagesForClaim(f.env.ctx, f.worker(t), f.runID(), []IncomingMessage{
				{Seq: nextSeq, Kind: "status", Agent: "worker", Payload: json.RawMessage(body)},
			}, &generation)
		}
		if err := appendFrame(`{"text":"two\u0000fragments"}`); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("post-scan character removal = %v, want invalid-message refusal", err)
		}
		if err := appendFrame(`{"text":"clean trial progress"}`); err != nil {
			t.Fatalf("safe frame at the same sequence: %v", err)
		}
		var payloadText string
		if err := f.env.pool.QueryRow(f.env.ctx, `SELECT payload ->> 'text' FROM run_messages WHERE run_id=$1 AND seq=$2`,
			f.runID(), nextSeq).Scan(&payloadText); err != nil || payloadText != "clean trial progress" {
			t.Fatalf("safe frame was not persisted after refusal: %v", err)
		}
	})
	for _, tc := range []struct {
		name, missing string
		expired       bool
	}{
		{name: "lost screening", missing: capability.CodexProviderOperatorEvalV1},
		{name: "lost trial protocol", missing: capability.EvalTrialV1},
		{name: "lost reclaim protocol", missing: capability.EvalTrialReclaimV1},
		{name: "wall expired with lost screening", missing: capability.CodexProviderOperatorEvalV1, expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpEvalClaimFor(t, harnessCodex)
			if tc.expired {
				f.env.exec("UPDATE evals SET trial_wall_seconds = 2 WHERE id = $1", f.trial.EvalID)
			}
			f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
				if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
					t.Fatalf("expected a fully assembled marked claim: %v", err)
				}
				f.env.exec(`UPDATE workers SET protocol_capabilities = array_remove(protocol_capabilities, $2) WHERE id = $1`,
					f.workerID, tc.missing)
				if tc.expired {
					ctx, cancel := context.WithTimeout(f.env.ctx, 5*time.Second)
					defer cancel()
					if _, err := f.env.pool.Exec(ctx, "SELECT pg_sleep_until($1)", p.EvalTrial.WallDeadlineAt); err != nil {
						t.Fatal(err)
					}
				}
			}}
			p, err := f.claim(t)
			if !tc.expired {
				f.wantRefused(t, p, err, EvalConfigurationInvalidated)
				return
			}
			if p != nil || err != nil {
				t.Fatalf("expired claim: delivered=%t error=%v", p != nil, err)
			}
			run := mustRun(t, f.env, f.runID())
			if run.Status != "failed" || run.FailureReason.String != evalWallExceeded || !run.ClaimReleasedAt.Valid {
				t.Fatalf("expired claim = %s/%s released=%t", run.Status, run.FailureReason.String, run.ClaimReleasedAt.Valid)
			}
			eval, err := f.env.q.GetEvalForOwner(f.env.ctx, store.GetEvalForOwnerParams{ID: f.trial.EvalID, OwnerUserID: f.userID})
			if err != nil || eval.Status != "running" {
				t.Fatalf("wall expiry changed the eval admission: %s (%v)", eval.Status, err)
			}
		})
	}
	t.Run("missing signal at delivery", func(t *testing.T) {
		f := newOpEvalClaimFor(t, harnessCodex)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
				t.Fatalf("expected a fully assembled marked claim: %v", err)
			}
			p.OrganizationOutputGuardRequired = false
		}}
		p, err := f.claim(t)
		f.wantRefused(t, p, err, EvalConfigurationInvalidated)
	})
	for _, key := range []string{"1234567890123456", "synthetic:key-shape"} {
		t.Run("D38 "+key, func(t *testing.T) {
			f := newOpEvalClaimFor(t, harnessCodex)
			f.env.exec(`UPDATE model_provider_operator_keys SET ciphertext=$2 WHERE id=$1`, f.d.custody, f.d.seal(key))
			p, err := f.claim(t)
			f.wantRefused(t, p, err, EvalConfigurationInvalidated)
		})
	}
}

func TestCodexOrganizationEvalQueueHealthLiveDB(t *testing.T) {
	f := newOpEvalClaimFor(t, harnessCodex)
	f.svc.p.WorkerHeartbeatStale = time.Minute
	f.env.exec("UPDATE workers SET last_heartbeat_at = now() WHERE id = $1", f.workerID)
	now := time.Now()
	row := store.ListActiveRunsForHealthRow{
		ID: f.runID(), UserID: f.userID, Kind: runkind.EvalTrial, Harness: harnessCodex,
		Status: "queued", StatusSince: pgconv.Time(now.Add(-time.Hour)),
		ModelProviderKeyMode: pgconv.TextOrNull(providerKeyModeOperator),
	}
	caps := append([]string{capability.CodexProviderOperatorV1, capability.CodexProviderCheckerV1,
		capability.EvalTrialV1, capability.EvalTrialReclaimV1, capability.EvalGradeV1,
		capability.EvalGradeProviderV1, capability.EvalGradePairwiseV1}, codexOperatorFloorCaps...)
	for _, tc := range []struct {
		name, missing, want string
	}{
		{name: "trial needs only screening", want: reasonNoOrganizationEvalOutputGuardWorker},
		{name: "trial also needs M2 operator", missing: capability.CodexProviderOperatorV1, want: reasonNoCodexProviderOperatorCapableWorker},
		{name: "trial also needs current runtime", missing: capability.CodexRuntimeV3, want: reasonNoCurrentCodexRuntime},
		{name: "trial also needs base eval", missing: capability.EvalTrialV1, want: reasonNoEvalTrialCapableWorker},
		{name: "trial also needs reclaim", missing: capability.EvalTrialReclaimV1, want: reasonNoEvalTrialReclaimWorker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.env.exec(`UPDATE workers SET protocol_capabilities = array_remove($2::text[], $3) WHERE id = $1`,
				f.workerID, caps, tc.missing)
			got := f.svc.queuedReasonAfterPrerequisites(f.env.ctx, now, row, nil, false)
			if got != tc.want {
				t.Fatalf("health reason = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("protocol cannot be split across workers", func(t *testing.T) {
		f.env.exec("UPDATE workers SET protocol_capabilities = $2 WHERE id = $1", f.workerID,
			[]string{capability.EvalTrialV1, capability.EvalTrialReclaimV1})
		other := uuid.New()
		providerCaps := slices.DeleteFunc(slices.Clone(caps), func(cap string) bool {
			return cap == capability.EvalTrialV1 || cap == capability.EvalTrialReclaimV1
		})
		providerCaps = append(providerCaps, capability.CodexProviderOperatorEvalV1)
		f.env.exec(`INSERT INTO workers (id, user_id, name, token_hash, status, last_heartbeat_at, protocol_capabilities)
			VALUES ($1, $2, 'provider-only', $3, 'online', now(), $4)`, other, f.userID, other[:], providerCaps)
		check := func(stage string) {
			t.Helper()
			if got := f.svc.queuedReasonAfterPrerequisites(f.env.ctx, now, row, nil, false); got != reasonNoProviderCapableWorker {
				t.Fatalf("%s: health reason = %q, want %q", stage, got, reasonNoProviderCapableWorker)
			}
		}
		check("split capabilities")
		fenced := uuid.New()
		f.env.exec(`INSERT INTO workers (id, user_id, name, token_hash, status, last_heartbeat_at, protocol_capabilities, maintenance_fenced)
			VALUES ($1, $2, 'fenced', $3, 'online', now(), $4, true)`, fenced, f.userID, fenced[:], caps)
		check("worker missing the screen is fenced")
		otherRun := uuid.New()
		f.env.exec(`INSERT INTO runs (id, user_id, repo_id, kind, branch, issue_title, issue_description)
			SELECT $1, user_id, repo_id, 'task', 'other-run', 'Other task', '' FROM runs WHERE id = $2`, otherRun, row.ID)
		f.env.exec(`UPDATE workers SET kind='hosted', hosted_size='m', template_declared='base',
			ephemeral=true, ephemeral_run_id=$2, maintenance_fenced=false, protocol_capabilities=array_append(protocol_capabilities, $3) WHERE id=$1`,
			fenced, otherRun, capability.CodexProviderOperatorEvalV1)
		check("screened worker is bound to another run")
		f.env.exec(`UPDATE workers SET ephemeral=false, ephemeral_run_id=NULL,
			last_heartbeat_at=now()-interval '1 hour', protocol_capabilities=$2 WHERE id=$1`, fenced, caps)
		check("worker missing the screen has a stale heartbeat")

		f.env.exec(`UPDATE workers SET ephemeral=true, ephemeral_run_id=$2, maintenance_fenced=true,
			last_heartbeat_at=now(), protocol_capabilities=array_append(protocol_capabilities, $3) WHERE id=$1`,
			fenced, row.ID, capability.CodexProviderOperatorEvalV1)
		f.env.exec("UPDATE workers SET protocol_capabilities = $2 WHERE id = $1", f.workerID, caps)
		if got := f.svc.queuedReasonAfterPrerequisites(f.env.ctx, now, row, nil, false); got != reasonNoOrganizationEvalOutputGuardWorker {
			t.Fatalf("the fenced worker masked the eligible peer's missing screen: %q", got)
		}
		f.env.exec(`UPDATE workers SET ephemeral=false, ephemeral_run_id=NULL, maintenance_fenced=false,
			docker_enabled=true WHERE id=$1`, fenced)
		if got := f.svc.queuedReasonAfterPrerequisites(f.env.ctx, now, row, nil, false); got != reasonNoOrganizationEvalOutputGuardWorker {
			t.Fatalf("the Docker-ineligible worker masked the eligible peer's missing screen: %q", got)
		}
	})
}

func TestCodexOrganizationPairwiseGradeHealthLiveDB(t *testing.T) {
	f := newOpGradeClaimFor(t, harnessCodex)
	f.svc.p.WorkerHeartbeatStale = time.Minute
	f.enablePairwise()
	f.env.exec(`UPDATE workers SET last_heartbeat_at=now() WHERE id=$1`, f.workerID)
	removeOrganizationEvalCapability(f.pcFix)
	now := time.Now()
	row := store.ListActiveRunsForHealthRow{
		ID: f.run, UserID: f.userID, Kind: runkind.EvalGrade, Harness: harnessCodex,
		Status: "queued", StatusSince: pgconv.Time(now.Add(-time.Hour)),
		ModelProviderKeyMode: pgconv.TextOrNull(providerKeyModeOperator), EvalGradePairwise: true,
	}
	reason := func() string {
		return f.svc.queuedReasonAfterPrerequisites(f.env.ctx, now, row, nil, false)
	}
	if got := reason(); got != reasonNoOrganizationEvalOutputGuardWorker {
		t.Fatalf("pairwise grade missing only screening: %q", got)
	}
	f.env.exec(`UPDATE eval_gradings SET deadline_at=clock_timestamp()-interval '1 second' WHERE run_id=$1`, f.run)
	if got := reason(); got != "waiting for eval grade settlement" {
		t.Fatalf("expired pairwise grade: %q", got)
	}
	// A draining worker with the full capability set cannot make an expired grade runnable.
	addOrganizationEvalCaps(f.pcFix)
	f.env.exec(`UPDATE workers SET draining_since=clock_timestamp() WHERE id=$1`, f.workerID)
	if got := reason(); got != "waiting for eval grade settlement" {
		t.Fatalf("expired pairwise grade with a draining worker: %q", got)
	}

	f.env.exec(`UPDATE eval_gradings SET deadline_at=clock_timestamp()+interval '1 hour' WHERE run_id=$1`, f.run)
	f.env.exec(`UPDATE workers SET draining_since=NULL, protocol_capabilities=array_remove(protocol_capabilities, $2) WHERE id=$1`,
		f.workerID, capability.EvalGradePairwiseV1)
	if got := reason(); got != "no worker that supports eval grading is online" {
		t.Fatalf("pairwise grade missing its protocol: %q", got)
	}

	counts := 0
	f.svc.q = store.New(&evalHealthCountDB{
		DBTX: f.env.pool,
		afterCount: func() {
			counts++
			if counts == 1 {
				f.env.exec(`UPDATE eval_gradings SET deadline_at=clock_timestamp()-interval '1 second' WHERE run_id=$1`, f.run)
			}
		},
	})
	if got := reason(); got != "waiting for eval grade settlement" || counts != 2 {
		t.Fatalf("pairwise grade expiring between the exact and relaxed reads: reason=%q, reads=%d", got, counts)
	}
}

type evalHealthCountDB struct {
	store.DBTX
	afterCount func()
}

func (db *evalHealthCountDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := db.DBTX.QueryRow(ctx, sql, args...)
	if strings.HasPrefix(sql, "-- name: CountOnlineWorkersClaimableForRun :one\n") {
		return evalHealthCountRow{Row: row, afterCount: db.afterCount}
	}
	return row
}

type evalHealthCountRow struct {
	pgx.Row
	afterCount func()
}

func (r evalHealthCountRow) Scan(dest ...any) error {
	if err := r.Row.Scan(dest...); err != nil {
		return err
	}
	r.afterCount()
	return nil
}

func TestCodexOrganizationEvalGradeClaimLiveDB(t *testing.T) {
	t.Run("capability and delivery", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessCodex)
		removeOrganizationEvalCapability(f.pcFix)
		p, err := f.claim(t)
		run := mustRun(t, f.env, f.run)
		if p != nil || err != nil || run.Status != "queued" || run.ClaimGeneration != 0 {
			t.Fatalf("worker without output guard obtained a claim: payload=%t, status=%s, generation=%d, error=%v", p != nil, run.Status, run.ClaimGeneration, err)
		}
		f.wantOpens(t, 0, 0)
		addOrganizationEvalCaps(f.pcFix)
		p, err = f.claim(t)
		f.wantDelivered(t, p, err)
		assertOrganizationEvalSignal(t, p, f.d)
	})
	t.Run("capability lost before delivery", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessCodex)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
				t.Fatalf("expected a fully assembled marked claim: %v", err)
			}
			removeOrganizationEvalCapability(f.pcFix)
		}}
		p, err := f.claim(t)
		if p != nil || err != nil {
			t.Fatalf("grade with lost eligibility: delivered=%t, err=%v", p != nil, err)
		}
		f.gw.wantRequests(t, 0, f.d.plain)
	})
	t.Run("missing signal at delivery", func(t *testing.T) {
		f := newOpGradeClaimFor(t, harnessCodex)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || !p.OrganizationOutputGuardRequired {
				t.Fatalf("expected a fully assembled marked claim: %v", err)
			}
			p.OrganizationOutputGuardRequired = false
		}}
		p, err := f.claim(t)
		f.wantRefused(t, p, err)
	})
	for _, key := range []string{"1234567890123456", "synthetic:key-shape"} {
		t.Run("D38 "+key, func(t *testing.T) {
			f := newOpGradeClaimFor(t, harnessCodex)
			f.env.exec(`UPDATE model_provider_operator_keys SET ciphertext=$2 WHERE id=$1`, f.d.custody, f.d.seal(key))
			p, err := f.claim(t)
			f.wantRefused(t, p, err)
		})
	}
}

func TestCodexOrganizationPairwiseGradeKeyShapeLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, refusedKey string
	}{
		{name: "supported key"},
		{name: "numeric-only key", refusedKey: "1234567890123456"},
		{name: "JSON structural character", refusedKey: "synthetic:key-shape"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOpGradeClaimFor(t, harnessCodex)
			f.enablePairwise()
			if tc.refusedKey != "" {
				f.env.exec(`UPDATE model_provider_operator_keys SET ciphertext=$2 WHERE id=$1`,
					f.d.custody, f.d.seal(tc.refusedKey))
			}
			p, err := f.claim(t)
			if tc.refusedKey != "" {
				f.wantRefused(t, p, err)
			} else {
				f.wantDelivered(t, p, err)
				assertOrganizationEvalSignal(t, p, f.d)
				if p.EvalGrade.Mode != "pairwise" || p.EvalGrade.Harness != harnessCodex {
					t.Fatalf("grade claim mode=%q harness=%q, want pairwise Codex", p.EvalGrade.Mode, p.EvalGrade.Harness)
				}
				f.gw.wantRequests(t, 1, f.d.plain)
			}
			f.wantOpens(t, 1, 1)
			f.wantContained(t)
		})
	}
}
