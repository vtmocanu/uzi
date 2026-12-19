package workersvc

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5207: a claim that would carry planning_wall_fresh is offered only to a worker that advertises
// planning_wall_fresh_v1. These LiveDB proofs run the real ClaimRun (claimant clause and fleet-spread peer
// clause) against the migrated schema: cases (a), (b), (c) and (e) through Service.Claim, case (d) by calling
// the store's ClaimRun directly. A refusal must leave the refused run's claim-owned state byte-identical: the
// runs row, its recovery_custody_holds, the claimant's forge_origin_cooldowns reservation rows and its
// run_user_inputs.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

// planningWallFreshOlderCaps is a worker image from before #5207: it is receipt-, gate-revision-, wall-park-
// and recovery-archive-capable (so a claim opens a custody hold) and has no memory-authority capability (so a
// bodyless Claim is not refused for lost memory authority), but lacks planning_wall_fresh_v1.
func planningWallFreshOlderCaps() []string {
	return []string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.WallParkV1, capability.RecoveryArchiveV1}
}

// planningWallFreshCapableCaps is planningWallFreshOlderCaps plus the capability under test.
func planningWallFreshCapableCaps() []string {
	return append(planningWallFreshOlderCaps(), capability.PlanningWallFreshV1)
}

// planningWallFreshCooldownOrigin is the repo's authorized forge origin in the gate fixture
// (canonical_forge_origin of the fixture repo's web_url).
const planningWallFreshCooldownOrigin = "https://forge.e2e"

// seedPlanningWallFreshCooldown gives a claimant one uncooled, unreserved cooldown row for the fixture
// repo's origin, so a claim that is not refused would write its reservation.
func (f *gateFix) seedPlanningWallFreshCooldown(claimant uuid.UUID) {
	f.t.Helper()
	f.exec(`INSERT INTO forge_origin_cooldowns (user_id, worker_id, origin, cooled_until, last_reason, observed_at)
	        VALUES ($1, $2, $3, now() - interval '1 hour', 'transient_clone_fetch_exhausted', now())`,
		f.userID, claimant, planningWallFreshCooldownOrigin)
}

// planningWallFreshPeer inserts an online worker of the fixture's owner with a fresh heartbeat, its own
// cooldown row, the given protocol capabilities and (when positive) an advertised slot cap.
func (f *gateFix) planningWallFreshPeer(caps []string, maxConcurrent int32) store.Worker {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO workers (id, user_id, name, token_hash, status) VALUES ($1, $2, $3, $4, 'offline')`,
		id, f.userID, "w-peer-"+id.String(), id[:])
	params := store.RegisterWorkerParams{ID: id, Capabilities: []string{capability.Docker}, ProtocolCapabilities: caps}
	if maxConcurrent > 0 {
		params.MaxConcurrentRuns = pgtype.Int4{Int32: maxConcurrent, Valid: true}
	}
	if _, err := f.q.RegisterWorker(f.ctx, params); err != nil {
		f.t.Fatalf("RegisterWorker(peer): %v", err)
	}
	f.exec(`UPDATE workers SET status = 'online', last_heartbeat_at = now() WHERE id = $1`, id)
	f.seedPlanningWallFreshCooldown(id)
	peer, err := f.q.GetWorkerByID(f.ctx, id)
	if err != nil {
		f.t.Fatalf("GetWorkerByID(peer): %v", err)
	}
	return peer
}

// setWorkerCaps rewrites another worker's stored protocol capabilities (ClaimRun's peer clause reads the row).
func (f *gateFix) setWorkerCaps(w *store.Worker, caps []string) {
	f.t.Helper()
	f.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, w.ID, caps)
	w.ProtocolCapabilities = caps
}

// recordOwnedTip records the run's checkpoint tip through the production writer, as a published checkpoint would.
func (f *gateFix) recordOwnedTip(id uuid.UUID, tip string) {
	f.t.Helper()
	n, err := f.q.SetRunCheckpointTip(f.ctx, store.SetRunCheckpointTipParams{
		ID: id, CheckpointTip: pgconv.TextOrNull(tip), TipGeneration: pgtype.Int8{Int64: 1, Valid: true},
	})
	if err != nil || n != 1 {
		f.t.Fatalf("record the owned tip: rows=%d err=%v", n, err)
	}
}

// planningWallFreshScope reads the claim-owned state a refused claim must not change, as one jsonb document.
func (f *gateFix) planningWallFreshScope(id, claimant uuid.UUID) string {
	f.t.Helper()
	var scope string
	err := f.pool.QueryRow(f.ctx, `SELECT jsonb_build_object(
	    'run', (SELECT to_jsonb(r) FROM runs r WHERE r.id = $1),
	    'holds', (SELECT COALESCE(jsonb_agg(to_jsonb(h) ORDER BY h.id), '[]'::jsonb) FROM recovery_custody_holds h WHERE h.run_id = $1),
	    'reservations', (SELECT COALESCE(jsonb_agg(to_jsonb(c) ORDER BY c.origin), '[]'::jsonb) FROM forge_origin_cooldowns c WHERE c.worker_id = $2),
	    'inputs', (SELECT count(*) FROM run_user_inputs i WHERE i.run_id = $1))::text`, id, claimant).Scan(&scope)
	if err != nil {
		f.t.Fatalf("read refused-claim scope: %v", err)
	}
	return scope
}

// firstScopeMismatch names the first differing key of two scope documents (one level into objects), with
// bounded values, or returns "" when they are equal. A scope holds a whole runs row, so a full diff would be huge.
func firstScopeMismatch(before, after string) string {
	if before == after {
		return ""
	}
	var a, b map[string]any
	if err := json.Unmarshal([]byte(before), &a); err != nil {
		return "before is not JSON: " + err.Error()
	}
	if err := json.Unmarshal([]byte(after), &b); err != nil {
		return "after is not JSON: " + err.Error()
	}
	bounded := func(v any) string {
		raw, _ := json.Marshal(v)
		if len(raw) > 160 {
			return string(raw[:160]) + "..."
		}
		return string(raw)
	}
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if reflect.DeepEqual(a[k], b[k]) {
			continue
		}
		am, aok := a[k].(map[string]any)
		bm, bok := b[k].(map[string]any)
		if aok && bok {
			cols := make([]string, 0, len(am))
			for c := range am {
				cols = append(cols, c)
			}
			sort.Strings(cols)
			for _, c := range cols {
				if !reflect.DeepEqual(am[c], bm[c]) {
					return fmt.Sprintf("%s.%s: before %s, after %s", k, c, bounded(am[c]), bounded(bm[c]))
				}
			}
		}
		return fmt.Sprintf("%s: before %s, after %s", k, bounded(a[k]), bounded(b[k]))
	}
	return "documents differ in a key set"
}

// requirePlanningWallFreshRefused polls as the claimant, requires an idle poll, and requires the run still
// queued at the same claim generation with its claim-owned state byte-identical to before.
func (f *gateFix) requirePlanningWallFreshRefused(step string, id uuid.UUID, claimant store.Worker) {
	f.t.Helper()
	before := f.planningWallFreshScope(id, claimant.ID)
	claim, err := f.svc.Claim(f.ctx, claimant, nil)
	if err != nil || claim != nil {
		f.t.Fatalf("%s: Claim = (delivered=%t, err=%v), want an idle poll", step, claim != nil, err)
	}
	if after := f.planningWallFreshScope(id, claimant.ID); after != before {
		f.t.Fatalf("%s: the refused poll changed the run's claim-owned state: %s", step, firstScopeMismatch(before, after))
	}
	var status string
	var generation int64
	if err := f.pool.QueryRow(f.ctx, `SELECT status, claim_generation FROM runs WHERE id = $1`, id).Scan(&status, &generation); err != nil {
		f.t.Fatal(err)
	}
	if status != "queued" {
		f.t.Fatalf("%s: run status = %q, want queued", step, status)
	}
}

// requirePlanningWallFreshClaimed requires the worker's poll to deliver the run at generation gen as a
// fresh-context planning-wall claim that withholds the session and carries the owned checkpoint tip.
func (f *gateFix) requirePlanningWallFreshClaimed(step string, id uuid.UUID, worker store.Worker, gen int64, tip string) {
	f.t.Helper()
	claim, err := f.svc.Claim(f.ctx, worker, nil)
	if err != nil || claim == nil {
		f.t.Fatalf("%s: Claim = (delivered=%t, err=%v), want the run", step, claim != nil, err)
	}
	if claim.RunID != id.String() || claim.ClaimGeneration != gen {
		f.t.Fatalf("%s: claimed run %s at generation %d, want %s at %d", step, claim.RunID, claim.ClaimGeneration, id, gen)
	}
	requirePlanningWallOffer(f.t, step, claim, "", true)
	if claim.CheckpointTip == nil || *claim.CheckpointTip != tip {
		f.t.Fatalf("%s: claim checkpoint_tip = %v, want the owned tip %s", step, claim.CheckpointTip, tip)
	}
	requirePlanningWallFixture(f.t, claim)
}

// openCustodyHolds counts the run's open custody holds.
func (f *gateFix) openCustodyHolds(id uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM recovery_custody_holds WHERE run_id = $1 AND state = 'open'`, id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestPlanningWallFreshClaimGateLiveDB(t *testing.T) {
	const ownedTip = "5207520752075207520752075207520752075207"

	// (a) A worker-side wall park keeps the owner on the run. A capable owner parks and the run is extended;
	// the owner is then downgraded to an older build. It is the sole online worker, so the older owner has
	// nobody to defer to and is the case the gate exists for.
	t.Run("a_owner_refused_without_capability", func(t *testing.T) {
		f := newGateFix(t, 3)
		f.setCaps(planningWallFreshCapableCaps()...)
		f.liveWorker()
		f.seedPlanningWallFreshCooldown(f.wkr.ID)
		id := f.newRun("issue")
		running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
		f.recordOwnedTip(id, ownedTip)
		f.extendPlanningWall(t, f.planningWallPark(t, running))

		queued := f.planningWallRow(t, id)
		f.requirePlanningWallFenceRow(t, queued, "queued", 1, 1)
		if queued.ReleasedWorkerID.Valid || queued.CheckpointTip.String != ownedTip {
			t.Fatalf("premise: released_worker_id=%v checkpoint_tip=%q, want NULL and the owned tip", queued.ReleasedWorkerID, queued.CheckpointTip.String)
		}
		var online int
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM workers WHERE user_id = $1 AND status = 'online'`, f.userID).Scan(&online); err != nil || online != 1 {
			t.Fatalf("premise: online workers = %d (err %v), want the owner alone", online, err)
		}

		// The rollout downgrade: the owner that parked and was extended now runs an older build.
		f.setCaps(planningWallFreshOlderCaps()...)
		f.requirePlanningWallFreshRefused("older owner", id, f.wkr)
		if got := f.openCustodyHolds(id); got != 0 {
			t.Fatalf("older owner's refused poll left %d open custody holds", got)
		}

		f.setCaps(planningWallFreshCapableCaps()...)
		f.requirePlanningWallFreshClaimed("capable owner", id, f.wkr, 2, ownedTip)
		if got := f.openCustodyHolds(id); got != 1 {
			t.Fatalf("control: the capable owner's claim left %d open custody holds, want 1 (the refusal check can see a claim's writes)", got)
		}
	})

	// (b) A server wall park releases the owner's incarnation, so the owner is stale and an older peer is the
	// only online worker. A capable peer is then registered and claims.
	t.Run("b_peer_refused_without_capability", func(t *testing.T) {
		f := newGateFix(t, 3)
		owner, _, err := f.svc.Register(f.ctx, f.wkr, "", "", nil, []string{capability.Docker}, planningWallFreshOlderCaps(), nil)
		if err != nil {
			t.Fatalf("register owner: %v", err)
		}
		f.wkr = owner
		id := f.newRun("issue")
		f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
		f.recordOwnedTip(id, ownedTip)
		f.exec(`UPDATE runs SET started_at = now() - interval '2 hours', budget_wall_seconds = 60 WHERE id = $1`, id)
		// The owner goes stale and, as the stale-worker sweep would, is marked offline.
		f.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '1 hour', status = 'offline' WHERE id = $1`, owner.ID)
		now := time.Now().UTC()
		parked, err := f.q.ParkRunsAtWall(f.ctx, store.ParkRunsAtWallParams{
			Now: pgconv.Time(now), GlobalTimeoutSeconds: 7200,
			WorkerStaleCutoff: pgconv.Time(now.Add(-45 * time.Second)), GraceSeconds: 600,
		})
		if err != nil || !slices.ContainsFunc(parked, func(r store.ParkRunsAtWallRow) bool { return r.ID == id }) {
			t.Fatalf("ParkRunsAtWall: target %s missing from %v, err=%v", id, parked, err)
		}
		f.extendPlanningWall(t, f.planningWallRow(t, id))

		queued := f.planningWallRow(t, id)
		if queued.Status != "queued" || queued.WorkerID.Valid || queued.ClaimGeneration != 1 ||
			queued.ReleasedWorkerID != pgconv.UUID(owner.ID) || !queued.PlanningWallGeneration.Valid {
			t.Fatalf("premise: status=%q worker=%v generation=%d released=%v marker=%v, want queued, unowned, 1, the owner, marked",
				queued.Status, queued.WorkerID, queued.ClaimGeneration, queued.ReleasedWorkerID, queued.PlanningWallGeneration)
		}

		// The released owner cannot claim, so the older peer below is the sole worker able to: its heartbeat is
		// stale, and the run's released pair names its current register nonce, the exact incarnation ClaimRun
		// refuses to hand its own parked run back to.
		var ownerStale bool
		var ownerNonce pgtype.Text
		if err := f.pool.QueryRow(f.ctx, `SELECT last_heartbeat_at < now() - interval '45 seconds', snapshot_register_nonce FROM workers WHERE id = $1`, owner.ID).
			Scan(&ownerStale, &ownerNonce); err != nil || !ownerStale || !ownerNonce.Valid || queued.ReleasedWorkerNonce != ownerNonce {
			t.Fatalf("premise: released owner stale = %t, register nonce = %v, run's released nonce = %v (err %v), want a stale heartbeat and the released incarnation",
				ownerStale, ownerNonce, queued.ReleasedWorkerNonce, err)
		}

		older := f.planningWallFreshPeer(planningWallFreshOlderCaps(), 0)
		var onlineID uuid.UUID
		var onlineCount int
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*), (array_agg(id))[1] FROM workers WHERE user_id = $1 AND status = 'online'`, f.userID).
			Scan(&onlineCount, &onlineID); err != nil || onlineCount != 1 || onlineID != older.ID {
			t.Fatalf("premise: online workers = %d (first %v, err %v), want the older peer %v alone", onlineCount, onlineID, err, older.ID)
		}
		f.requirePlanningWallFreshRefused("older peer", id, older)
		if got := f.openCustodyHolds(id); got != 0 {
			t.Fatalf("older peer's refused poll left %d open custody holds", got)
		}

		capable := f.planningWallFreshPeer(planningWallFreshCapableCaps(), 0)
		f.requirePlanningWallFreshClaimed("capable peer", id, capable, 2, ownedTip)
	})

	// (c) The fleet-spread peer clause: a busy capable claimant must not defer a marked run to an older idle
	// peer, which the claimant clause would refuse.
	t.Run("c_spread_does_not_defer_to_an_older_peer", func(t *testing.T) {
		f := newGateFix(t, 3)
		f.svc.p.WorkerSpreadGrace = time.Hour
		owner, _, err := f.svc.Register(f.ctx, f.wkr, "", "", nil, []string{capability.Docker}, planningWallFreshOlderCaps(), nil)
		if err != nil {
			t.Fatalf("register owner: %v", err)
		}
		f.wkr = owner
		id := f.newRun("issue")
		f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
		f.recordOwnedTip(id, ownedTip)
		f.exec(`UPDATE runs SET started_at = now() - interval '2 hours', budget_wall_seconds = 60 WHERE id = $1`, id)
		f.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '1 hour' WHERE id = $1`, owner.ID)
		now := time.Now().UTC()
		if _, err := f.q.ParkRunsAtWall(f.ctx, store.ParkRunsAtWallParams{
			Now: pgconv.Time(now), GlobalTimeoutSeconds: 7200,
			WorkerStaleCutoff: pgconv.Time(now.Add(-45 * time.Second)), GraceSeconds: 600,
		}); err != nil {
			t.Fatalf("ParkRunsAtWall: %v", err)
		}
		f.extendPlanningWall(t, f.planningWallRow(t, id))

		// The released owner is never a spread peer: no slot cap and a stale heartbeat.
		var ownerCap pgtype.Int4
		var ownerStale bool
		if err := f.pool.QueryRow(f.ctx, `SELECT max_concurrent_runs, last_heartbeat_at < now() - interval '45 seconds' FROM workers WHERE id = $1`, owner.ID).
			Scan(&ownerCap, &ownerStale); err != nil || ownerCap.Valid || !ownerStale {
			t.Fatalf("premise: released owner slot cap = %v stale = %t (err %v), want NULL and stale", ownerCap, ownerStale, err)
		}

		busy := f.planningWallFreshPeer(planningWallFreshCapableCaps(), 2)
		f.exec(`UPDATE runs SET worker_id = $2 WHERE id = $1`, f.newRun("issue"), busy.ID)
		idle := f.planningWallFreshPeer(planningWallFreshCapableCaps(), 1)

		// Control: an idle capable peer is a deferral target, so the busy claimant is told to wait.
		f.requirePlanningWallFreshRefused("busy claimant with an idle capable peer", id, busy)
		// The idle peer is older: it could never claim the run, so the busy claimant takes it.
		f.setWorkerCaps(&idle, planningWallFreshOlderCaps())
		f.requirePlanningWallFreshClaimed("busy claimant with an idle older peer", id, busy, 2, ownedTip)
	})

	// (d) A kind whose claim payload never reaches the planning_wall_fresh assembly is not gated, whatever the
	// marker columns say.
	t.Run("d_judge_run_is_not_gated", func(t *testing.T) {
		f := newGateFix(t, 3)
		f.liveWorker()
		older := planningWallFreshOlderCaps()
		claim := func(caps []string) (store.Run, error) {
			now := time.Now()
			return f.q.ClaimRun(f.ctx, store.ClaimRunParams{
				Lane: "ordinary", WorkerID: pgconv.UUID(f.wkr.ID), UserID: f.userID,
				HeartbeatCutoff:       pgconv.Time(now.Add(-45 * time.Second)),
				AffinityCutoff:        pgconv.Time(now.Add(-25 * time.Minute)),
				SpreadCutoff:          pgconv.Time(now.Add(-9 * time.Second)),
				BackgroundGraceCutoff: pgconv.Time(now.Add(-15 * time.Minute)),
				WorkerCaps:            []string{}, WorkerProtocolCaps: caps, CodexCuratedModels: codexCuratedModelsSlice(),
			})
		}
		target := f.newRun("issue")
		f.exec(`UPDATE runs SET status = 'completed' WHERE id = $1`, target)
		issue := uuid.New()
		gateIssueSeq++
		f.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status, planning_wall_generation)
		        VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'queued', 1)`, issue, f.userID, f.repoID, gateIssueSeq)
		// Controls: the same query refuses the marked issue run for an older worker and claims it for a capable
		// one, so the judge run below is let through by its kind and by nothing else.
		if run, err := claim(older); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("control: a marked issue run was claimed by an older worker: run=%v err=%v, want pgx.ErrNoRows", run.ID, err)
		}
		if run, err := claim(planningWallFreshCapableCaps()); err != nil || run.ID != issue {
			t.Fatalf("control: a marked issue run for a capable worker: claim = (%v, %v), want %s", run.ID, err, issue)
		}
		judge := uuid.New()
		f.exec(`INSERT INTO runs (id, user_id, kind, issue_title, issue_description, status, target_run_id, planning_wall_generation)
		        VALUES ($1, $2, 'judge', 't', 'd', 'queued', $3, 1)`, judge, f.userID, target)
		got, err := claim(older)
		if err != nil || got.ID != judge {
			t.Fatalf("a marked judge run: claim = (%v, %v), want the judge run %s claimed by the older worker", got.ID, err, judge)
		}
	})

	// (e) A marked run whose replacement session is PROVEN (session_id equals the proof id, proven at a
	// generation after the wall's) is claimed without planning_wall_fresh, so an older worker may take it: the
	// gate must not apply to a resume that does not carry the field.
	t.Run("e_older_worker_claims_a_proven_resume", func(t *testing.T) {
		const proven = "planning-wall-proven-5207"
		f := newGateFix(t, 3)
		f.setCaps(planningWallFreshCapableCaps()...)
		f.liveWorker()
		id := f.newRun("issue")
		running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
		f.recordOwnedTip(id, ownedTip)
		f.extendPlanningWall(t, f.planningWallPark(t, running))

		// A capable worker claims the marked run, then reports its replacement session at its own generation.
		f.requirePlanningWallFreshClaimed("capable owner", id, f.wkr, 2, ownedTip)
		f.obReport(t, id, StateRequest{State: "running", SessionID: ptr(proven), ClaimGeneration: i64(2)})
		f.requeuePlanningWall(t, id)

		queued := f.planningWallRow(t, id)
		requirePlanningWallSessionProof(t, queued, proven, 2)
		if queued.Status != "queued" || !queued.PlanningWallGeneration.Valid ||
			queued.PlanningWallSessionProofGeneration.Int64 <= queued.PlanningWallGeneration.Int64 {
			t.Fatalf("premise: status=%q wall generation=%v proof generation=%v, want queued, marked, and proven after the wall",
				queued.Status, queued.PlanningWallGeneration, queued.PlanningWallSessionProofGeneration)
		}

		// The same worker, now an older image: the run is not gated, and the claim withholds nothing.
		f.setCaps(planningWallFreshOlderCaps()...)
		if stored, err := f.q.GetWorkerByID(f.ctx, f.wkr.ID); err != nil || slices.Contains(stored.ProtocolCapabilities, capability.PlanningWallFreshV1) {
			t.Fatalf("premise: worker capabilities = %v (err %v), want an older worker without %s", stored.ProtocolCapabilities, err, capability.PlanningWallFreshV1)
		}
		claim := f.claimPlanningWall(t, id, 3)
		requirePlanningWallOffer(t, "older worker, proven resume", claim, proven, false)
	})
}
