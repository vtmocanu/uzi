package workersvc

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Issue #5338: a proceeded run, or one holding a live proceed grant with no plan stored, publishes
// no checkpoint; a proceeded run and a typed-stop failure publish no held or terminal ref.

// fencePublishFix is the exhausted fixture with a working checkpoint publisher.
type fencePublishFix struct {
	exhaustedProceedFixture
	forge *memForge

	// gate runs once inside the next SSRF check: after admission, before the attempt row.
	gate func()
	// send runs once inside the next push: after the attempt row committed.
	send    func() error
	gateHit sync.Once
	sendHit sync.Once
}

const fenceTip = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func newFencePublishFix(t *testing.T) *fencePublishFix {
	t.Helper()
	f := &fencePublishFix{exhaustedProceedFixture: newExhaustedProceedFixture(t, 0), forge: newMemForge()}
	sealed, err := f.env.box.Seal([]byte(strings.Join([]string{"bot", "pat", "fence", uuid.NewString()}, "-")))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	f.env.exec(`UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1`, f.worker.UserID, sealed)
	f.env.exec(`UPDATE repos SET default_branch='main' WHERE id=(SELECT repo_id FROM runs WHERE id=$1)`, f.lead)
	t.Cleanup(func() { f.env.exec(`DELETE FROM checkpoint_publish_attempts WHERE run_id=$1`, f.lead) })
	f.svc.SetForgeBaseURLAllowed(func(u string) bool {
		if f.gate != nil {
			f.gateHit.Do(f.gate)
		}
		return u == "https://forge.e2e"
	})
	f.svc.SetPublishFn(func(ctx context.Context, o pushbroker.Options) (pushbroker.Result, error) {
		var err error
		if f.send != nil {
			f.sendHit.Do(func() { err = f.send() })
		}
		if err != nil {
			return pushbroker.Result{}, err
		}
		return f.forge.publish(ctx, o)
	})
	f.decideRounds(t, 1, exhaustedFindings)
	return f
}

func (f *fencePublishFix) publish() (PublishResult, error) {
	return f.svc.Publish(f.env.ctx, f.worker, f.lead, fenceTip, []byte("pack"))
}

func (f *fencePublishFix) attempts(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*) FROM checkpoint_publish_attempts WHERE run_id=$1`, f.lead).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *fencePublishFix) assertSkipped(t *testing.T, step string) {
	t.Helper()
	res, err := f.publish()
	if calls, _ := f.forge.calls(); err != nil || res.Published || res.Skipped != "unsupported" || calls != 0 || f.attempts(t) != 0 {
		t.Fatalf("%s: result=%+v err=%v publisher calls=%d attempts=%d, want an unsupported skip", step, res, err, calls, f.attempts(t))
	}
}

func (f *fencePublishFix) assertPublished(t *testing.T, step string) {
	t.Helper()
	res, err := f.publish()
	if calls, _ := f.forge.calls(); err != nil || !res.Published || calls != 1 {
		t.Fatalf("%s: result=%+v err=%v publisher calls=%d, want published", step, res, err, calls)
	}
}

// gateReport is the worker's report that parks the run at the human gate with the checked plan.
func (f *fencePublishFix) gateReport(t *testing.T) {
	t.Helper()
	c := f.candidate
	generation, presentation, reason := int64(1), uuid.New(), "revisions_exhausted"
	gate, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.worker, f.lead, StateRequest{
		State: "awaiting_approval", ClaimGeneration: &generation, PlanMd: &c.PlanMd, SizeClass: &c.SizeClass,
		Milestones: &[]Milestone{}, RequiredCapabilities: &c.RequiredCapabilities, RequiredTools: &c.RequiredTools,
		PresentationID: &presentation, PlanCrossCheckGateReason: &reason,
	})
	if err != nil || !gate.Applied {
		t.Fatalf("gate report: applied=%v err=%v", gate.Applied, err)
	}
}

func TestProceededCheckpointFenceLiveDB(t *testing.T) {
	t.Run("no grant publishes", func(t *testing.T) {
		newFencePublishFix(t).assertPublished(t, "before any grant")
	})
	t.Run("granted and proceeded", func(t *testing.T) {
		f := newFencePublishFix(t)
		if !f.status(t, 1, 1).ProceedOnExhausted {
			t.Fatal("not granted")
		}
		f.assertSkipped(t, "granted")
		if result, err := f.report(t, 1); err != nil || !result.Applied {
			t.Fatalf("plan write: applied=%v err=%v", result.Applied, err)
		}
		f.assertSkipped(t, "proceeded")
		f.env.exec(`UPDATE runs SET claim_generation=2 WHERE id=$1`, f.lead)
		f.assertSkipped(t, "proceeded, after a reclaim")
	})
	t.Run("lifts once a plan is stored at the human gate", func(t *testing.T) {
		f := newFencePublishFix(t)
		if !f.status(t, 1, 1).ProceedOnExhausted {
			t.Fatal("not granted")
		}
		f.assertSkipped(t, "granted")
		f.gateReport(t)
		f.assertPublished(t, "parked at the gate")
	})
	t.Run("a grant of an earlier claim does not fence", func(t *testing.T) {
		f := newFencePublishFix(t)
		if !f.status(t, 1, 1).ProceedOnExhausted {
			t.Fatal("not granted")
		}
		f.env.exec(`UPDATE runs SET claim_generation=2 WHERE id=$1`, f.lead)
		f.assertPublished(t, "reclaimed before proceeding")
	})
}

// blockAt returns a hook that signals reached and waits for release.
func blockAt() (hook func(), reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	return func() { close(reached); <-release }, reached, release
}

type fenceOut struct {
	res PublishResult
	err error
}

// The attempt row commits first: the grant is refused and the run keeps its human gate.
func TestProceededFenceAttemptFirstRefusesGrantLiveDB(t *testing.T) {
	f := newFencePublishFix(t)
	hook, reached, release := blockAt()
	f.send = func() error { hook(); return nil }
	done := make(chan fenceOut, 1)
	go func() { res, err := f.publish(); done <- fenceOut{res, err} }()
	<-reached
	attempts := f.attempts(t)
	proceed := f.status(t, 1, 1).ProceedOnExhausted
	f.gateReport(t)
	close(release)
	out := <-done
	if attempts != 1 || proceed || f.state(t).granted.Valid {
		t.Fatalf("attempts=%d proceed=%v, want one attempt and no grant", attempts, proceed)
	}
	if out.err != nil || !out.res.Published {
		t.Fatalf("publish = %+v, %v", out.res, out.err)
	}
}

// The grant commits between admission and the attempt row: the publisher is never called.
func TestProceededFenceGrantFirstRefusesAttemptLiveDB(t *testing.T) {
	f := newFencePublishFix(t)
	hook, reached, release := blockAt()
	f.gate = hook
	done := make(chan fenceOut, 1)
	go func() { res, err := f.publish(); done <- fenceOut{res, err} }()
	<-reached
	proceed := f.status(t, 1, 1).ProceedOnExhausted
	close(release)
	out := <-done
	if !proceed {
		t.Fatal("not granted")
	}
	if calls, _ := f.forge.calls(); out.err != nil || out.res.Published || calls != 0 || f.attempts(t) != 0 {
		t.Fatalf("publish = %+v, %v; publisher calls=%d attempts=%d", out.res, out.err, calls, f.attempts(t))
	}
	if result, err := f.report(t, 1); err != nil || !result.Applied {
		t.Fatalf("plan write: applied=%v err=%v", result.Applied, err)
	}
}

// A push whose outcome is unknown keeps its row, which keeps the gate across a reclaim.
func TestProceededFenceUnknownOutcomeKeepsGateLiveDB(t *testing.T) {
	f := newFencePublishFix(t)
	f.send = func() error { return errors.New("connection reset") }
	if res, err := f.publish(); err == nil && res.Published {
		t.Fatalf("publish = %+v, want an unknown outcome", res)
	}
	if n := f.attempts(t); n != 1 {
		t.Fatalf("attempt rows = %d, want 1", n)
	}
	if f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("granted over an unfinished publication")
	}
	f.env.exec(`UPDATE runs SET claim_generation=2 WHERE id=$1`, f.lead)
	f.hold(2, true)
	if f.status(t, 2, 1).ProceedOnExhausted {
		t.Fatal("granted over an earlier claim's unfinished publication")
	}
}

// insertProceededRound marks runID's plan cross-check with a grant and, when proceeded, the stored
// mark, for fixtures that do not drive the checker.
func insertProceededRound(t *testing.T, e interlockLiveDB, runID uuid.UUID, proceeded bool) {
	t.Helper()
	e.exec(t, `INSERT INTO cross_checks(lead_run_id,stage,round,lead_claim_generation,plan_md,milestones,size_class,base_commit,
 candidate_digest,verdict,reason_class,deadline_at,proceed_granted_at,proceeded_at)
 VALUES($1,'plan',1,1,'plan','[]','s',repeat('a',40),'\x01','revise','revise',now(),now(),CASE WHEN $2 THEN now() END)`, runID, proceeded)
	t.Cleanup(func() { e.exec(t, `DELETE FROM cross_checks WHERE lead_run_id=$1`, runID) })
}

const typedStop = `UPDATE runs SET fail_origin='prompt_publication_unverified' WHERE id=$1`

// addProceedCap makes f's worker (row and caller value) advertise issues_mode_proceed_v1.
func (f *heldFix) addProceedCap() {
	f.worker.ProtocolCapabilities = append(f.worker.ProtocolCapabilities, capability.IssuesModeProceedV1)
	f.e.exec(f.t, `UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, f.worker.ID, f.worker.ProtocolCapabilities)
}

func TestProceededHeldPublicationExcludedLiveDB(t *testing.T) {
	assertExcluded := func(t *testing.T, f *heldFix) {
		t.Helper()
		_, gateErr := f.svc.HeldPublishGate(f.e.ctx, f.worker, f.run, f.req())
		_, publishErr := f.publish(f.req())
		for _, err := range []error{gateErr, publishErr} {
			if got := heldReason(t, err); got != HeldReasonExcludedOrigin {
				t.Fatalf("reason = %s", got)
			}
		}
		prepares, sends, _ := f.fake.counts()
		if _, ok := f.row(); ok || prepares != 0 || sends != 0 {
			t.Fatalf("row=%v prepares=%d sends=%d, want nothing", ok, prepares, sends)
		}
	}
	assertSends := func(t *testing.T, f *heldFix) {
		t.Helper()
		if _, err := f.publish(f.req()); err != nil {
			t.Fatalf("publish: %v", err)
		}
		if _, sends, _ := f.fake.counts(); sends != 1 {
			t.Fatalf("sends = %d, want 1", sends)
		}
	}

	t.Run("proceeded", func(t *testing.T) {
		f := newHeldFix(t)
		insertProceededRound(t, f.e, f.run, true)
		assertExcluded(t, f)
	})
	t.Run("typed stop", func(t *testing.T) {
		f := newHeldFix(t)
		f.addProceedCap()
		f.e.exec(t, typedStop, f.run)
		assertExcluded(t, f)
	})
	t.Run("typed stop on an older worker is unchanged", func(t *testing.T) {
		f := newHeldFix(t)
		f.e.exec(t, typedStop, f.run)
		assertSends(t, f)
	})
	t.Run("granted only is not excluded", func(t *testing.T) {
		f := newHeldFix(t)
		f.addProceedCap()
		insertProceededRound(t, f.e, f.run, false)
		assertSends(t, f)
	})
	t.Run("asked again under the run lock", func(t *testing.T) {
		f := newHeldFix(t)
		f.fake.prepareFn = func(pushbroker.HeldPackOptions) error {
			insertProceededRound(t, f.e, f.run, true)
			return nil
		}
		_, err := f.publish(f.req())
		if got := heldReason(t, err); got != HeldReasonExcludedOrigin {
			t.Fatalf("reason = %s", got)
		}
		prepares, sends, _ := f.fake.counts()
		if _, ok := f.row(); ok || prepares != 1 || sends != 0 {
			t.Fatalf("row=%v prepares=%d sends=%d, want a prepared pack and no row or send", ok, prepares, sends)
		}
	})
	t.Run("a sent create still reconciles", func(t *testing.T) {
		f := newHeldFix(t)
		assertSends(t, f)
		insertProceededRound(t, f.e, f.run, true)
		res, err := f.svc.HeldPublishGate(f.e.ctx, f.worker, f.run, f.req())
		if err != nil || res == nil || res.State != "created" {
			t.Fatalf("gate = %+v, %v", res, err)
		}
		again, err := f.publish(f.req())
		if err != nil || again.State != "created" {
			t.Fatalf("publish = %+v, %v", again, err)
		}
	})
}

func TestProceededTerminalPublicationLiveDB(t *testing.T) {
	addProceedCap := func(t *testing.T, f *termFix) {
		t.Helper()
		f.worker.ProtocolCapabilities = append(f.worker.ProtocolCapabilities, capability.IssuesModeProceedV1)
		f.e.exec(t, `UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, f.worker.ID, f.worker.ProtocolCapabilities)
	}
	toPrompt := func(t *testing.T, f *termFix, mode any) {
		t.Helper()
		f.e.exec(t, `UPDATE runs SET kind='prompt', issue_iid=NULL, output_mode=$2 WHERE id=$1`, f.run, mode)
	}
	assertRefused := func(t *testing.T, f *termFix, want string) {
		t.Helper()
		_, err := f.publish(f.req(1, termTip1, ""))
		if got := termReason(t, err); got != want {
			t.Fatalf("reason = %s, want %s", got, want)
		}
		f.assertNothing(want)
	}
	assertPublished := func(t *testing.T, f *termFix) {
		t.Helper()
		res, err := f.publish(f.req(1, termTip1, ""))
		if err != nil || res.State != "published" {
			t.Fatalf("result = %+v, %v", res, err)
		}
	}

	t.Run("running issues-mode run", func(t *testing.T) {
		f := newTermFix(t, "flight")
		toPrompt(t, f, "issues")
		assertRefused(t, f, apitypes.TerminalReasonUnsupported)
	})
	for _, mode := range []any{"mr", nil} {
		t.Run("running prompt run in another mode", func(t *testing.T) {
			f := newTermFix(t, "flight")
			toPrompt(t, f, mode)
			assertPublished(t, f)
		})
	}
	t.Run("proceeded", func(t *testing.T) {
		f := newTermFix(t, "hold")
		toPrompt(t, f, "issues")
		insertProceededRound(t, f.e, f.run, true)
		assertRefused(t, f, apitypes.TerminalReasonExcludedOrigin)
	})
	t.Run("typed stop", func(t *testing.T) {
		f := newTermFix(t, "hold")
		addProceedCap(t, f)
		f.e.exec(t, typedStop, f.run)
		assertRefused(t, f, apitypes.TerminalReasonExcludedOrigin)
	})
	t.Run("typed stop on an older worker is unchanged", func(t *testing.T) {
		f := newTermFix(t, "hold")
		f.e.exec(t, typedStop, f.run)
		assertPublished(t, f)
	})
	t.Run("asked again under the run lock", func(t *testing.T) {
		f := newTermFix(t, "hold")
		f.svc.terminal.beforeBind = func() { insertProceededRound(t, f.e, f.run, true) }
		_, err := f.publish(f.req(1, termTip1, ""))
		if got := termReason(t, err); got != apitypes.TerminalReasonExcludedOrigin {
			t.Fatalf("reason = %s", got)
		}
		_, ok := f.con(1)
		if _, sends, _ := f.fake.counts(); ok || sends != 0 {
			t.Fatalf("contribution=%v sends=%d, want neither", ok, sends)
		}
	})
	t.Run("a sent create still reconciles", func(t *testing.T) {
		f := newTermFix(t, "hold")
		assertPublished(t, f)
		insertProceededRound(t, f.e, f.run, true)
		assertPublished(t, f)
		if _, sends, _ := f.fake.counts(); sends != 1 {
			t.Fatalf("sends = %d, want 1", sends)
		}
	})
}
