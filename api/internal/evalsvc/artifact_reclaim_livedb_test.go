package evalsvc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #4900: a trial reclaimed at generation 2 is the one live claim; its artifact route and the production
// settlement follow the current generation, and a released-queued trial is ended by its wall alone. Run via
// ./e2e/run-store-it.sh.

func TestEvalReclaimedTrialArtifactLiveDB(t *testing.T) {
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, 0)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `UPDATE runs SET claim_generation = 2 WHERE id = $1`, f.runID); err != nil {
		t.Fatal(err)
	}
	// The generation-1 flight's upload is stale and settles nothing.
	if _, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req); !errors.Is(err, ErrStaleClaim) {
		t.Fatalf("generation-1 upload against a generation-2 claim: %v, want ErrStaleClaim", err)
	}
	trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
	if err != nil || trial.Status != "running" || trial.ArtifactReceiptID.Valid || trial.UsageFinalizedAt.Valid {
		t.Fatalf("stale upload changed the trial: %+v, %v", trial, err)
	}
	// The reclaiming flight's upload is accepted and settles the trial.
	req.ClaimGeneration = 2
	receipt, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, req)
	if err != nil || receipt.ID.String() == "" {
		t.Fatalf("generation-2 upload: %v, %v", receipt, err)
	}
	run, err := f.q.GetRunByIDForUpdate(ctx, f.runID)
	if err != nil || run.Status != "completed" || !run.ClaimReleasedAt.Valid || run.ClaimGeneration != 2 {
		t.Fatalf("run after the generation-2 upload: %s generation %d released=%t, %v", run.Status, run.ClaimGeneration, run.ClaimReleasedAt.Valid, err)
	}
	trial, err = f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
	if err != nil || trial.Status != "completed" || !trial.UsageFinalizedAt.Valid {
		t.Fatalf("trial after the generation-2 upload: %+v, %v", trial, err)
	}
}

func TestEvalQueuedReleaseWallSweepLiveDB(t *testing.T) {
	sweep := func(t *testing.T, claimAgeSeconds int32) artifactFixture {
		t.Helper()
		req := testArtifact(t)
		f := newArtifactFixture(t, req.BaseSHA, claimAgeSeconds)
		ctx := t.Context()
		// The undelivered release: queued at its claimed generation, worker kept, never started.
		if _, err := f.pool.Exec(ctx, `UPDATE runs SET status = 'queued', status_since = now(), started_at = NULL,
			first_started_at = NULL WHERE id = $1`, f.runID); err != nil {
			t.Fatal(err)
		}
		// A stale worker heartbeat under a real stale window: were the release not exempt from the
		// heartbeat branch, the sweep would fail the queued trial as worker_lost even inside its wall.
		if _, err := f.pool.Exec(ctx, `UPDATE workers SET last_heartbeat_at = now() - interval '1 hour' WHERE id = $1`, f.worker.ID); err != nil {
			t.Fatal(err)
		}
		runs := workersvc.New(f.q, nil, workersvc.Params{WorkerHeartbeatStale: time.Minute})
		runs.SetTxBeginner(f.pool)
		runs.SetEvalTrialSettler(f.svc.SettleWorkerTrial)
		if _, err := runs.Sweep(ctx); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		return f
	}

	t.Run("past its wall the production sweep and settler fail it as wall_exceeded", func(t *testing.T) {
		f := sweep(t, trialWallSeconds+1)
		ctx := t.Context()
		run, err := f.q.GetRunByIDForUpdate(ctx, f.runID)
		if err != nil || run.Status != "failed" || run.FailureReason.String != "wall_exceeded" || !run.ClaimReleasedAt.Valid {
			t.Fatalf("run = %s reason %q released=%t (%v), want failed/wall_exceeded with the claim closed",
				run.Status, run.FailureReason.String, run.ClaimReleasedAt.Valid, err)
		}
		trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
		if err != nil || trial.Status != "failed" || trial.FailureReason.String != "wall_exceeded" || !trial.UsageFinalizedAt.Valid {
			t.Fatalf("trial = %+v (%v), want failed/wall_exceeded and finalized", trial, err)
		}
	})
	// Two guards cover the release exemption: the sweep's candidate SQL and the released early return in
	// sweepEvalTrial. This subtest fails only if both are removed.
	t.Run("inside its wall the sweep leaves it queued", func(t *testing.T) {
		f := sweep(t, 0)
		run, err := f.q.GetRunByIDForUpdate(t.Context(), f.runID)
		if err != nil || run.Status != "queued" || run.ClaimReleasedAt.Valid {
			t.Fatalf("run = %s released=%t (%v), want untouched queued", run.Status, run.ClaimReleasedAt.Valid, err)
		}
	})
}

func TestCodexOrganizationEvalTrialCommittedPrefixLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		age                  int32
		lostReply            bool
	}{
		{name: "wall", status: "failed", reason: "wall_exceeded", age: trialWallSeconds - 3},
		{name: "worker loss", status: "infra_failure", reason: "worker_lost"},
		{name: "worker loss after a lost reply", status: "infra_failure", reason: "worker_lost", lostReply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newArtifactFixture(t, testArtifact(t).BaseSHA, tc.age)
			// Start at the post-delivery boundary. These are server-side frozen
			// binding fields, not part of a worker's usage request.
			provider, custody := uuid.New(), uuid.New()
			if _, err := f.pool.Exec(ctx, `UPDATE runs SET harness='codex', model_provider_id=$2,
				model_provider_revision=1, model_provider_key_mode='operator_key', model_provider_key_secret_id=$3,
				model_provider_key_rev=1 WHERE id=$1`, f.runID, provider, custody); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `UPDATE eval_candidates SET harness='codex', provider_id=$2,
				provider_revision=1, provider_key_mode='operator_key', provider_key_secret_id=$3, provider_key_rev=1
				WHERE eval_id=$1`, f.evalID, provider, custody); err != nil {
				t.Fatal(err)
			}
			runs := workersvc.New(f.q, nil, workersvc.Params{WorkerHeartbeatStale: time.Minute})
			runs.SetTxBeginner(f.pool)
			runs.SetEvalTrialSettler(f.svc.SettleWorkerTrial)
			generation := int64(1)
			appendFrame := func(seq int32, payload string) error {
				return runs.AppendMessagesForClaim(ctx, f.worker, f.runID, []workersvc.IncomingMessage{
					{Seq: seq, Kind: "status", Agent: "worker", Payload: []byte(payload)},
				}, &generation)
			}
			const prefix = `{"text":"committed prefix"}`
			if tc.lostReply {
				delivery := make(chan error, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if err := appendFrame(1, prefix); err != nil {
						delivery <- err
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					// PostgreSQL has committed before the worker loses this reply.
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						err = conn.Close()
					} else {
						w.WriteHeader(http.StatusInternalServerError)
					}
					delivery <- err
				}))
				defer server.Close()
				client := server.Client()
				client.Timeout = 5 * time.Second
				resp, err := client.Post(server.URL, "application/json", nil)
				if resp != nil {
					_ = resp.Body.Close()
				}
				select {
				case writeErr := <-delivery:
					if writeErr != nil || !errors.Is(err, io.EOF) {
						t.Fatalf("want committed write and lost HTTP acknowledgment: write=%v reply=%v", writeErr, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the test transport did not report settlement")
				}
			} else if err := appendFrame(1, prefix); err != nil {
				t.Fatal(err)
			}
			if tc.age > 0 {
				trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
				if err != nil || !trial.WallDeadlineAt.Valid {
					t.Fatalf("read claim-stamped trial wall: %v", err)
				}
				wait, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if _, err := f.pool.Exec(wait, "SELECT pg_sleep_until($1)", trial.WallDeadlineAt.Time); err != nil {
					t.Fatal(err)
				}
			} else if _, err := f.pool.Exec(ctx, `UPDATE workers SET last_heartbeat_at = now() - interval '1 hour' WHERE id = $1`, f.worker.ID); err != nil {
				t.Fatal(err)
			}

			if _, err := runs.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
			run, err := f.q.GetRunByID(ctx, f.runID)
			if err != nil || run.Status != "failed" || run.FailureReason.String != tc.reason ||
				run.ClaimGeneration != generation || !run.ClaimReleasedAt.Valid {
				t.Fatalf("swept run: %s/%s generation=%d released=%t err=%v",
					run.Status, run.FailureReason.String, run.ClaimGeneration, run.ClaimReleasedAt.Valid, err)
			}
			trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
			if err != nil || trial.Status != tc.status || trial.FailureReason.String != tc.reason ||
				!trial.UsageFinalizedAt.Valid || trial.ArtifactReceiptID.Valid {
				t.Fatalf("swept trial: %s/%s finalized=%t artifact=%t err=%v",
					trial.Status, trial.FailureReason.String, trial.UsageFinalizedAt.Valid, trial.ArtifactReceiptID.Valid, err)
			}
			if err := appendFrame(2, `{"text":"old generation tail"}`); !errors.Is(err, workersvc.ErrStaleClaim) {
				t.Fatalf("append after the claim closed: %v", err)
			}
			var intact bool
			if err := f.pool.QueryRow(ctx, `SELECT count(*) = 1 AND bool_and(seq=1 AND claim_generation=$2 AND payload->>'text'='committed prefix')
				FROM run_messages WHERE run_id=$1`, f.runID, generation).Scan(&intact); err != nil || !intact {
				t.Fatalf("settlement did not preserve the committed prefix: %v", err)
			}
		})
	}
}

func TestEvalCancelQueuedReleaseLiveDB(t *testing.T) {
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, 0)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `UPDATE runs SET status = 'queued', status_since = now(), started_at = NULL,
		first_started_at = NULL WHERE id = $1`, f.runID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Cancel(ctx, f.worker.UserID, f.evalID); err != nil {
		t.Fatalf("cancel with an undelivered release: %v", err)
	}
	run, err := f.q.GetRunByIDForUpdate(ctx, f.runID)
	if err != nil || run.Status != "cancelled" || !run.ClaimReleasedAt.Valid {
		t.Fatalf("run = %s released=%t (%v), want cancelled with the claim closed", run.Status, run.ClaimReleasedAt.Valid, err)
	}
	trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
	if err != nil || trial.Status != "cancelled" || !trial.UsageFinalizedAt.Valid {
		t.Fatalf("trial = %+v (%v), want cancelled and finalized", trial, err)
	}
}

func TestEvalCancelReclaimedRunningTrialLiveDB(t *testing.T) {
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, 0)
	ctx := t.Context()
	// The reclaimed flight: generation 2, running, never released.
	if _, err := f.pool.Exec(ctx, `UPDATE runs SET claim_generation = 2 WHERE id = $1`, f.runID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Cancel(ctx, f.worker.UserID, f.evalID); err != nil {
		t.Fatalf("cancel of a running generation-2 trial: %v", err)
	}
	run, err := f.q.GetRunByIDForUpdate(ctx, f.runID)
	if err != nil || run.Status != "cancelled" || !run.ClaimReleasedAt.Valid {
		t.Fatalf("run = %s released=%t (%v), want cancelled with the claim closed", run.Status, run.ClaimReleasedAt.Valid, err)
	}
	trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
	if err != nil || trial.Status != "cancelled" || !trial.UsageFinalizedAt.Valid {
		t.Fatalf("trial = %+v (%v), want cancelled and finalized", trial, err)
	}
}
