package workersvc

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_provider_resume_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the successor claims
// of an organization-funded Codex run, for a named grant and for all-users alone. The Codex twin of the reclaim
// cells of operator_provider_claim_livedb_test.go: a run whose claim was lost (a stale worker reclaimed by a live
// peer, a claimed row reset to queued) re-delivers the organization key through one more sealed-key read under an
// intact grant and the frozen binding, and opens nothing once the grant is revoked, parking provider_not_granted.
// The fresh-resume transfer of TestOperatorFreshResumeTransferRefusedWhenNotGrantedLiveDB has no Codex successor
// (a Codex run is never offered a fresh resume); that is pinned below. Skipped unless UZI_TEST_DATABASE_URL points
// at a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name ends LiveDB.

// peerWorker adds a second live worker of the fixture's owner that carries the Codex provider set and
// codex_provider_operator_v1.
func (f *opClaim) peerWorker(t *testing.T) store.Worker {
	t.Helper()
	id := seedOutageWorker(t, f.env, f.userID, 0)
	f.env.exec(`UPDATE workers SET protocol_capabilities = $2::text[], last_heartbeat_at = now() WHERE id = $1`, id,
		append(append([]string{}, codexOperatorFloorCaps...), capability.CodexProviderOperatorV1))
	return wkrRow(t, f.env, id)
}

// staleRequeue is the stale-worker sweep of the claimed run: its worker goes stale, RequeueRunsOfStaleWorkers
// queues the run again keeping its worker for affinity, the episode ages past the requeue grace, and the worker
// is live again. It is the production statement, not a hand-written requeue.
func (f *opClaim) staleRequeue(t *testing.T, runID uuid.UUID) {
	t.Helper()
	f.env.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '2 hours', status = 'offline' WHERE id = $1`, f.workerID)
	rows, err := f.env.q.RequeueRunsOfStaleWorkers(f.env.ctx, store.RequeueRunsOfStaleWorkersParams{
		MaxRequeues: 5, Cutoff: pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}})
	if err != nil {
		t.Fatal(err)
	}
	requeued := false
	for _, r := range rows {
		requeued = requeued || r.ID == runID
	}
	if !requeued {
		t.Fatal("RequeueRunsOfStaleWorkers did not requeue the run")
	}
	// A requeued run stays pinned to its stale owner for the requeue grace (stale_requeue_generation); age the episode
	// past it, as TestCodexProvenanceRefusesOtherWorkerAfterRequeueLiveDB does, then bring the worker back.
	f.env.exec(`UPDATE runs SET status_since = now() - interval '3 hours', updated_at = now() - interval '3 hours' WHERE id = $1`, runID)
	f.env.exec(`UPDATE workers SET last_heartbeat_at = now(), status = 'online' WHERE id = $1`, f.workerID)
}

// codexReclaim brings the claimed run back to queued; the worker that last ran it claims it next.
type codexReclaim struct {
	name  string
	apply func(t *testing.T, f *opClaim, runID uuid.UUID)
}

func codexReclaims() []codexReclaim {
	return []codexReclaim{
		{"stale worker sweep", func(t *testing.T, f *opClaim, runID uuid.UUID) {
			t.Helper()
			f.staleRequeue(t, runID)
		}},
		{"claimed row reset to queued", func(t *testing.T, f *opClaim, runID uuid.UUID) {
			t.Helper()
			if n, err := f.env.q.RequeueClaimedRunToQueued(f.env.ctx, runID); err != nil || n != 1 {
				t.Fatalf("RequeueClaimedRunToQueued = (%d, %v), want the one claimed row", n, err)
			}
		}},
	}
}

// TestCodexOperatorReclaimLiveDB: a Codex organization-funded run that was claimed (one sealed-key read, the key
// delivered), loses its claim and is queued again. Under an intact grant the next claim, by the worker that last
// ran it (a Codex run is re-claimed only by its recorded worker), re-delivers the same organization key through
// exactly one MORE read, one claim generation later, still bound to the frozen provider, revision, mode, custody
// id and key_rev, with no vendor or per-user-key fallback. After a revoke the next claim opens nothing and parks
// the run provider_not_granted, binding untouched.
func TestCodexOperatorReclaimLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		for _, rc := range codexReclaims() {
			t.Run(admission+"/"+rc.name+"/intact grant re-delivers", func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				run := f.codexTask(t)
				first := f.wantCodexClaimDelivers(t, run.ID)
				rc.apply(t, f, run.ID)
				if r := mustRun(t, f.env, run.ID); r.Status != "queued" {
					t.Fatalf("run after the reclaim = %s, want queued", r.Status)
				}
				base := sinkReads(f.trace)
				p, err := f.claim(t)
				if err != nil || p == nil || p.RunID != run.ID.String() {
					t.Fatalf("reclaim = (delivered %t, %v), want the organization-funded Codex run", p != nil, err)
				}
				if p.ClaimGeneration != first.ClaimGeneration+1 {
					t.Fatalf("claim generation = %d, want %d", p.ClaimGeneration, first.ClaimGeneration+1)
				}
				wantCodexOrgBinding(t, p, f.d)
				if n := sinkReads(f.trace) - base; n != 1 {
					t.Fatalf("sealed-key reads of the reclaim = %d, want exactly one open", n)
				}
				wantNoFallback(t, f.trace)
				r := mustRun(t, f.env, run.ID)
				if r.Status != "claimed" || r.WorkerID.Bytes != f.workerID {
					t.Fatalf("run after the reclaim: status=%s worker=%v, want claimed by %s", r.Status, r.WorkerID, f.workerID)
				}
				f.wantNoVendorWrites(t, r)
				f.wantCodexOperatorBound(t, r)
			})
			t.Run(admission+"/"+rc.name+"/revoked grant parks not granted with no open", func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				run := f.codexTask(t)
				f.wantCodexClaimDelivers(t, run.ID)
				rc.apply(t, f, run.ID)
				f.d.unadmit(admission)
				base := sinkReads(f.trace)
				if p, err := f.claim(t); err != nil || p != nil {
					t.Fatalf("reclaim after the revoke = (delivered %t, %v), want an idle claim", p != nil, err)
				}
				f.wantParked(t, run.ID, "provider_not_granted")
				if n := sinkReads(f.trace) - base; n != 0 {
					t.Fatalf("sealed-key reads of the refused reclaim = %d, want zero opens", n)
				}
				wantNoFallback(t, f.trace)
				f.wantCodexOperatorBound(t, mustRun(t, f.env, run.ID))
			})
		}
	}
}

// TestCodexOperatorReclaimByAnotherWorkerIsRefusedLiveDB: the claim provenance of a Codex run (issue #4476) holds for
// an organization-funded one: after the stale-worker sweep queued it again and aged it past the requeue grace, a live
// peer that carries every capability is delivered nothing, opens no sealed key and parks nothing, and the run stays
// queued for the worker that last ran it, which then claims it (the control) through one open.
func TestCodexOperatorReclaimByAnotherWorkerIsRefusedLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			run := f.codexTask(t)
			f.wantCodexClaimDelivers(t, run.ID)
			peer := f.peerWorker(t)
			f.staleRequeue(t, run.ID)
			base := sinkReads(f.trace)
			if p, err := f.svc.Claim(f.env.ctx, peer, nil); err != nil || p != nil {
				t.Fatalf("a peer's claim of the reclaimed run = (delivered %t, %v), want an idle claim", p != nil, err)
			}
			if r := mustRun(t, f.env, run.ID); r.Status != "queued" || r.HoldReason.Valid || r.WorkerID.Bytes != f.workerID {
				t.Fatalf("run after the peer's poll: status=%s hold=%v worker=%v, want queued, unparked, still on %s", r.Status, r.HoldReason, r.WorkerID, f.workerID)
			}
			if n := sinkReads(f.trace) - base; n != 0 {
				t.Fatalf("the peer's poll caused %d sealed-key reads, want zero", n)
			}
			p, err := f.claim(t)
			if err != nil || p == nil || p.RunID != run.ID.String() {
				t.Fatalf("control: the recorded worker's claim = (delivered %t, %v), want the run", p != nil, err)
			}
			wantCodexOrgBinding(t, p, f.d)
			if n := sinkReads(f.trace) - base; n != 1 {
				t.Fatalf("sealed-key reads after the recorded worker's claim = %d, want exactly one", n)
			}
		})
	}
}

// TestCodexOperatorFreshResumeIsNotOfferedLiveDB: a fresh resume is closed to a Codex run by design
// (fn_fresh_resume_run_base excludes a Codex run that was ever claimed: its recovery is the Codex account and
// policy-hold machinery), and a Codex organization-funded run is no exception. A held, organization-bound Codex run with
// available evidence and a fresh-resume-capable destination previews as ineligible with no selection token, a
// start is refused ineligible and writes nothing (no transfer row, the run's held state untouched), and the
// destination's poll claims nothing and opens no sealed key. The in-claim refusal of
// TestOperatorFreshResumeTransferRefusedWhenNotGrantedLiveDB therefore has no Codex twin: its seam is never reached
// for this engine, and the Codex successor that re-checks the grant is the policy-hold resume
// (TestCodexOperatorPolicyHoldResumeLiveDB). The control: the same held run as a Claude run is offered.
func TestCodexOperatorFreshResumeIsNotOfferedLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newFCFix(t, true)
			f.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
			d := newOpDefFor(t, f.env, f.user, harnessCodex)
			d.admit(admission)
			f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, f.w2,
				append(append([]string{}, codexOperatorFloorCaps...), capability.CodexProviderOperatorV1))
			f.env.exec(`UPDATE runs SET harness = 'codex' WHERE id = $1`, f.run)
			d.bindRun(f.run)
			f.capture(2, "available", freshSha('a'), nil, 2*time.Hour)
			trace := traceService(t, f.env, f.svc, false, nil)

			before := f.fcTuple()
			if dto := f.preview(); dto.Status != apitypes.FreshResumeStatusIneligible || dto.SelectionToken != "" {
				t.Fatalf("preview of an organization-funded Codex run = status %q token %t, want ineligible with no selection token", dto.Status, dto.SelectionToken != "")
			}
			_, err := f.start("", uuid.New())
			var refused *FreshResumeRefused
			if !errors.As(err, &refused) || refused.Reason != apitypes.FreshResumeStatusIneligible {
				t.Fatalf("start = %v, want a fresh resume refusal: ineligible", err)
			}
			if f.rows() != 0 {
				t.Fatalf("a refused start wrote %d transfer row(s)", f.rows())
			}
			f.wantIdle("the destination's poll", f.w2)
			if after := f.fcTuple(); after != before {
				t.Fatalf("the run did not stay in its held state:\nbefore %s\nafter  %s", before, after)
			}
			if n := sinkReads(trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero", n)
			}
			d.wantBound(f.run, d.custody, d.custRev)

			// The control: the same held run as a Claude run is offered a fresh resume.
			f.env.exec(`UPDATE runs SET harness = 'claude' WHERE id = $1`, f.run)
			if dto := f.preview(); dto.Status != apitypes.FreshResumeStatusAvailable || dto.SelectionToken == "" {
				t.Fatalf("control: preview of the same run as a Claude run = status %q token %t, want available with a token", dto.Status, dto.SelectionToken != "")
			}
		})
	}
}
