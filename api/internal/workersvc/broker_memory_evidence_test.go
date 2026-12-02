//go:build brokermemevidence

package workersvc

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/memevidence"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Broker memory evidence, service level (issue #4910, D5): the service term P_svc. The broker-level
// series is api/internal/pushbroker/memory_evidence_test.go and the handler-level one is
// api/internal/handler/broker_memory_evidence_test.go; this file measures what the SERVICE adds
// around the broker, with the broker replaced by stubs, against a real Postgres that runs outside
// the measured cgroup. It runs through scripts/broker-mem-evidence.sh like them: built only with the
// brokermemevidence tag and a no-op unless UZI_BROKER_MEM_EVIDENCE=1.
//
// It is in package workersvc because the held and terminal broker seams (heldPrepareFn,
// heldSendFn, heldListFn and terminalHooks) are unexported: no production seam was added for it.
// The live seam is the exported SetPublishFn.
//
// Cases (ids are stable):
//
//	svc-live   PublishAttested alone         the stub publisher answers advanced
//	svc-held   HeldPublishGate + PublishHeld  the stub prepare, send and list answer created
//	svc-term   TerminalPreservationGate + PublishTerminal  the stub prepare, create and list answer applied
//	svc-mix    one of each live call, two held and two terminal at once (the stubbed mix)
//
// Each request loads a near-cap worker pack as its body (the route reads one before it calls the
// service), into one slice of exactly the pack's size (Env.PackExact: no io.ReadAll growth garbage),
// so a copy the service might make of the pack would show; the stubs never touch it. The loaded
// bodies are in the cgroup figures: the record's packs carry their capacity (cap_bytes), and the
// case's notes say what they sum to, so the service's own share is the delta less that sum.
// In the mix every request opens its window, loads its body, and reaches its stub before any of
// them proceeds (two rendezvous points), and none of them closes its window until every call has
// returned (a third), so all five are active when the cgroup peaks. Without the last one a request
// that finished a few milliseconds ahead of the others could close its window before the sampler
// read the plateau's highest sample, and the case would fail the all-active rule on timing alone;
// the bodies stay held by the requests until their windows close, so what the cgroup holds at that
// instant is still all five.

func TestBrokerMemEvidence(t *testing.T) {
	memevidence.HarnessWith(t, bmevSvcCases(t), memevidence.Hooks{Migrate: store.Migrate})
}

const (
	bmevSvcLive = "live"
	bmevSvcHeld = "held"
	bmevSvcTerm = "terminal"

	bmevSvcFixture = "O64"
	// bmevSvcLinger is how long every request stays at its stub once all of them are there, so the
	// 10 ms cgroup sampler reads the plateau with every request active.
	bmevSvcLinger = 150 * time.Millisecond
)

func bmevSvcCases(t *testing.T) []memevidence.Case {
	var cs []memevidence.Case
	for _, c := range []struct {
		id    string
		kinds []string
		note  string
	}{
		{"svc-live", []string{bmevSvcLive}, "PublishAttested with a stub publisher, against Postgres"},
		{"svc-held", []string{bmevSvcHeld}, "HeldPublishGate and PublishHeld with stub prepare/send/list, against Postgres"},
		{"svc-term", []string{bmevSvcTerm}, "TerminalPreservationGate and PublishTerminal with stub prepare/create/list, against Postgres"},
		{"svc-mix", []string{bmevSvcLive, bmevSvcHeld, bmevSvcHeld, bmevSvcTerm, bmevSvcTerm}, "the stubbed mix: 1 live + 2 held + 2 terminal service calls at once, against Postgres"},
	} {
		b := &bmevSvc{t: t, kinds: c.kinds}
		path := "svc"
		if len(c.kinds) > 1 {
			path = "mix"
		}
		cs = append(cs, memevidence.Case{
			Spec: memevidence.CaseSpec{
				// The svc cases are the P_svc term of the owner gate: matrix cases, not smoke.
				ID: c.id, Group: "svc", Path: path, Requests: len(c.kinds), RequireAllActive: true, Postgres: true,
				Fixtures: []memevidence.FixtureUse{{Fixture: bmevSvcFixture, Pack: memevidence.PackNearCap}},
				Note:     c.note + "; the loaded near-cap bodies are in the figures (see packs[].cap_bytes and notes.bodies_cap_bytes)",
			},
			Setup: b.setup, Run: b.run, Teardown: b.teardown,
		})
	}
	return cs
}

// bmevRendezvous holds each caller until n have arrived, then keeps them there for linger.
type bmevRendezvous struct {
	n      int
	linger time.Duration
	mu     sync.Mutex
	in     int
	ch     chan struct{}
	closed bool
}

func newBmevRendezvous(n int, linger time.Duration) *bmevRendezvous {
	return &bmevRendezvous{n: n, linger: linger, ch: make(chan struct{})}
}

// abort releases every waiter: a request failed, and the case is failing already.
func (r *bmevRendezvous) abort() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		close(r.ch)
	}
}

func (r *bmevRendezvous) wait() error {
	r.mu.Lock()
	r.in++
	if r.in == r.n && !r.closed {
		r.closed = true
		close(r.ch)
	}
	r.mu.Unlock()
	select {
	case <-r.ch:
	case <-time.After(60 * time.Second):
		return errors.New("rendezvous: not every request arrived within 60 s")
	}
	time.Sleep(r.linger)
	return nil
}

// bmevSvcActor is one seeded caller: the worker as the route would load it, and its run.
type bmevSvcActor struct {
	kind   string
	worker store.Worker
	run    uuid.UUID
}

// bmevSvc is one case's state.
type bmevSvc struct {
	t     *testing.T
	kinds []string

	e      interlockLiveDB
	svc    *Service
	actors []bmevSvcActor
	open   *bmevRendezvous // every request's window is open
	stub   *bmevRendezvous // every request is at its stub, body loaded
	done   *bmevRendezvous // every call has returned
	capSum atomic.Int64    // the capacity of the bodies the requests loaded
}

func (b *bmevSvc) setup(env *memevidence.Env) error {
	t := b.t
	dsn := env.DatabaseURL()
	if dsn == "" {
		return errors.New("no database URL: the case needs CaseSpec.Postgres")
	}
	ctx := context.Background()
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		return fmt.Errorf("open pool: %w", err)
	}
	// The database is a copy of the migrated template that the driver drops after the case, so the
	// user is not tracked for cleanup (seedInterlockOn's track=false).
	b.e = seedInterlockOn(t, ctx, pool, false)
	e := b.e
	box := newBox(t)
	pat := strings.Join([]string{"bot", "pat", "bme", uuid.NewString()}, "-")
	sealed, err := box.Seal([]byte(pat))
	if err != nil {
		return err
	}
	e.exec(t, `UPDATE forge_connections SET token_ciphertext = $1
	           WHERE id = (SELECT connection_id FROM repos WHERE id = $2)`, sealed, e.repoID)

	p := testParams()
	p.HeldPublication = true
	svc := New(e.q, box, p)
	svc.SetTxBeginner(e.pool)
	svc.SetRetentionLockPool(e.pool)
	svc.SetForgeBaseURLAllowed(func(u string) bool { return u == "https://forge.e2e" })
	svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error { return nil })
	svc.SetForges(&termForges{issue: forge.Issue{State: "opened"}, mr: forge.MergeRequestSummary{State: forge.MRStateOpened}})
	b.svc = svc

	b.open = newBmevRendezvous(len(b.kinds), 0)
	b.stub = newBmevRendezvous(len(b.kinds), bmevSvcLinger)
	b.done = newBmevRendezvous(len(b.kinds), 0)
	svc.SetPublishFn(func(_ context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		if err := b.stub.wait(); err != nil {
			return pushbroker.Result{}, err
		}
		return pushbroker.Result{Ref: "refs/uzi-checkpoints/" + o.CheckpointKey, Disposition: pushbroker.PublishAdvanced}, nil
	})
	hf := &heldFake{refs: map[string]string{}, byPrepared: map[*pushbroker.PreparedHeldPack]pushbroker.HeldPackOptions{}}
	hf.prepareFn = func(pushbroker.HeldPackOptions) error { return b.stub.wait() }
	svc.heldPrepareFn, svc.heldSendFn, svc.heldListFn = hf.prepare, hf.send, hf.list
	tf := &termFake{refs: map[uuid.UUID]string{}, byPrepared: map[*pushbroker.PreparedTerminalPack]pushbroker.TerminalPackOptions{}}
	tf.prepareFn = func(pushbroker.TerminalPackOptions) error { return b.stub.wait() }
	svc.terminal = terminalHooks{prepare: tf.prepare, sendCreate: tf.create, sendUpdate: tf.update, list: tf.list}

	for _, kind := range b.kinds {
		a, err := b.seed(kind)
		if err != nil {
			return err
		}
		b.actors = append(b.actors, a)
	}
	return nil
}

// seed seeds one worker and the run its call acts on, the way the interlock fixtures do.
func (b *bmevSvc) seed(kind string) (bmevSvcActor, error) {
	t, e := b.t, b.e
	var caps []string
	switch kind {
	case bmevSvcHeld:
		caps = []string{capability.RecoveryHeldPublicationV1}
	case bmevSvcTerm:
		caps = []string{capability.RecoveryTerminalPreservationV1}
	}
	wid := e.seedWorker(t, caps)
	a := bmevSvcActor{kind: kind, worker: store.Worker{ID: wid, UserID: e.userID, ProtocolCapabilities: caps}}
	a.run = e.seedLegacyRunningRun(t, wid)
	e.exec(t, `UPDATE runs SET claim_generation=1 WHERE id=$1`, a.run)
	if kind == bmevSvcHeld {
		// A failed run with an open inventory-guarded custody hold at generation 1.
		e.exec(t, `INSERT INTO recovery_custody_holds
			(id,user_id,repo_id,run_id,generation,state,original_worker_id,original_worker_identity,live_worker_id,live_run_id,inventory_guarded)
			VALUES ($1,$2,$3,$4,1,'open',$5,'bme-ident',$5,$4,true)`, uuid.New(), e.userID, e.repoID, a.run, wid)
		e.exec(t, `UPDATE runs SET status='failed', fail_origin='agent_failure', claim_generation=1 WHERE id=$1`, a.run)
	}
	return a, nil
}

func (b *bmevSvc) teardown(*memevidence.Env) error {
	if b.e.pool != nil {
		b.e.pool.Close()
	}
	return nil
}

// run calls the service once per actor, all at once, and checks every call succeeded.
func (b *bmevSvc) run(env *memevidence.Env) error {
	errs := make([]error, len(b.actors))
	var wg sync.WaitGroup
	for i, a := range b.actors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = env.Request(fmt.Sprintf("req/%s-%d", a.kind, i), func() error { return b.call(env, a) })
		}()
	}
	wg.Wait()
	env.Note("bodies_cap_bytes", b.capSum.Load())
	return errors.Join(errs...)
}

// call is one request: the body is loaded after every window is open, then the service call runs,
// and the window closes once every call has returned.
func (b *bmevSvc) call(env *memevidence.Env, a bmevSvcActor) (err error) {
	defer func() {
		if err != nil {
			b.open.abort()
			b.stub.abort()
			b.done.abort()
		}
	}()
	if err := b.open.wait(); err != nil {
		return err
	}
	pack, _, err := env.PackExact(bmevSvcFixture, memevidence.PackNearCap)
	if err != nil {
		return err
	}
	b.capSum.Add(int64(cap(pack)))
	if err := b.serve(a, pack); err != nil {
		return err
	}
	err = b.done.wait()
	runtime.KeepAlive(pack) // the body is held until the window closes
	return err
}

// serve makes the request's service call with its body.
func (b *bmevSvc) serve(a bmevSvcActor, pack []byte) error {
	ctx := context.Background()
	switch a.kind {
	case bmevSvcLive:
		gen := int64(1)
		res, err := b.svc.PublishAttested(ctx, a.worker, a.run, termTip1, nil, pack, &gen)
		if err != nil || !res.Published || res.Skipped != "" {
			return fmt.Errorf("live publish: %+v, %v", res, err)
		}
	case bmevSvcHeld:
		req := HeldPublishRequest{Tip: heldTestTip, Generation: 1, Coverage: heldTestCov}
		if done, err := b.svc.HeldPublishGate(ctx, a.worker, a.run, req); err != nil || done != nil {
			return fmt.Errorf("held gate: %+v, %v", done, err)
		}
		res, err := b.svc.PublishHeld(ctx, a.worker, a.run, req, pack)
		if err != nil || res.State != "created" {
			return fmt.Errorf("held publish: %+v, %v", res, err)
		}
	case bmevSvcTerm:
		if err := b.svc.TerminalPreservationGate(ctx, a.worker, a.run); err != nil {
			return fmt.Errorf("terminal gate: %w", err)
		}
		req := TerminalPublishRequest{Generation: 1, Tip: termTip1, Pack: pack}
		req.Manifest.RunID, req.Manifest.Generation, req.Manifest.WorkerID = a.run.String(), 1, a.worker.ID.String()
		res, err := b.svc.PublishTerminal(ctx, a.worker, a.run, req)
		if err != nil || res.State != "published" {
			return fmt.Errorf("terminal publish: %+v, %v", res, err)
		}
	default:
		return fmt.Errorf("unknown kind %q", a.kind)
	}
	return nil
}
