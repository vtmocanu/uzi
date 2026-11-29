package workersvc

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_provider_claim_livedb_test.go is PRD #4540 M2 m3b against a real Postgres: the claim of an
// organization-funded run (issue, chat, judge, job) through the actual claim path (ClaimRun or ClaimChat,
// assembly, finisher). The preliminary decision (identity, then the grant, then the destination, then ONE
// open), the final decision under the run lock and the definition-row fence, the no-bypass shapes, the
// early key change (Example 3), the precedence, READ COMMITTED under a repeatable-read default, fresh
// resume, and the finishers' bounded 55P03 retry. The oracle for "zero opens" is the statement trace of
// the sealed-key read, which precedes each open one-to-one. Skipped unless UZI_TEST_DATABASE_URL points at
// a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name ends LiveDB.

// opClaim is a provider claim fixture (a worker advertising claude_provider_v1, a pinned owner) with an
// organization-funded definition the owner is NOT yet granted, and a statement trace on the service.
type opClaim struct {
	*pcFix
	d     *opDef
	trace *queryTrace
}

func newOpClaim(t *testing.T) *opClaim {
	t.Helper()
	pf := newPCFix(t)
	f := &opClaim{pcFix: pf, d: newOpDef(t, pf.env, pf.userID)}
	f.trace = traceService(t, pf.env, pf.svc, false, nil)
	return f
}

// issue seeds a queued organization-bound issue run frozen at the definition's CURRENT custody row.
func (f *opClaim) issue(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.env.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description,
	    status, status_since, worker_id, started_at, budget_wall_seconds, session_id, harness,
	    model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
	    VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'queued', now(), $5, now() - interval '15 minutes', 3600, 'sess-op', 'claude',
	            $6, 1, 'operator_key', $7, $8)`,
		id, f.userID, f.repoID, int64(binary.BigEndian.Uint32(id[:4])), f.workerID, f.d.op, f.d.custody, f.d.custRev)
	return id
}

// chatRun seeds a queued organization-bound chat.
func (f *opClaim) chatRun(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.env.exec(`INSERT INTO runs (id, user_id, kind, issue_title, issue_description, title, trigger_source, harness, status,
	    model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
	    VALUES ($1, $2, 'chat', 'hi', 'hi', 'hi', 'chat', 'claude', 'queued', $3, 1, 'operator_key', $4, $5)`,
		id, f.userID, f.d.op, f.d.custody, f.d.custRev)
	return id
}

// chatClaimParams are the parameters ClaimChat passes to claimChatRun.
func (f *opClaim) chatClaimParams(wkr store.Worker) store.ClaimChatRunParams {
	return store.ClaimChatRunParams{
		WorkerID: pgconv.UUID(wkr.ID), UserID: wkr.UserID, IsEphemeral: wkr.Ephemeral,
		AffinityCutoff:     pgconv.Time(f.svc.now().Add(-f.svc.p.WorkerAffinityGrace)),
		WorkerProtocolCaps: wkr.ProtocolCapabilities,
	}
}

func (f *opClaim) claim(t *testing.T) (*ClaimPayload, error) {
	t.Helper()
	return f.svc.Claim(f.env.ctx, f.worker(t), nil)
}

func (f *opClaim) claimChat(t *testing.T) (*ChatClaimPayload, error) {
	t.Helper()
	return f.svc.ClaimChat(f.env.ctx, f.worker(t))
}

// afterAssembly installs fn between the run lane's assembly and its finisher.
func (f *opClaim) afterAssembly(fn func()) {
	f.svc.claimHooks = &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) { fn() }}
}

// wantOrgBinding asserts a delivered organization claim: a provider object with the org key, no vendor token.
func wantOrgBinding(t *testing.T, b *ClaimProviderBinding, token string, d *opDef) {
	t.Helper()
	if b == nil || token != "" {
		t.Fatalf("secrets = (%+v, token %q), want a provider binding and no Anthropic token", b, token)
	}
	if b.ProviderID != d.op.String() || b.Revision != 1 || b.Engine != "claude" || b.Protocol != "anthropic_messages" ||
		b.BaseURL != pvBase || b.AuthStyle != "bearer" || b.Credential != d.plain || b.ModelMap["haiku"].Model != "corp-haiku" {
		t.Fatalf("binding = %+v, want the organization key %q for %s", b, "(hidden)", d.op)
	}
}

// TestOperatorGrantedClaimDeliversOrgKeyLiveDB: a granted recipient's claim delivers the organization key as
// a provider object with no vendor token, through exactly one sealed-key read and open, with no fallback to
// the per-user-key tables, and the claim wire shape is the per-user-key shape.
func TestOperatorGrantedClaimDeliversOrgKeyLiveDB(t *testing.T) {
	t.Run("issue", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		payload, err := f.claim(t)
		if err != nil || payload == nil || payload.RunID != runID.String() {
			t.Fatalf("Claim = (%+v, %v), want the run", payload, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, f.d)
		if n := sinkReads(f.trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want exactly one open", n)
		}
		wantNoFallback(t, f.trace)
		if r := mustRun(t, f.env, runID); r.Status != "claimed" {
			t.Fatalf("status = %s, want claimed", r.Status)
		} else {
			f.wantNoVendorWrites(t, r)
		}
		// The wire shape is unchanged: the opened facts are never serialized.
		raw, err := json.Marshal(payload.Secrets.Provider)
		if err != nil {
			t.Fatal(err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(raw, &keys); err != nil {
			t.Fatal(err)
		}
		var got []string
		for k := range keys {
			got = append(got, k)
		}
		sort.Strings(got)
		want := []string{"auth_style", "base_url", "credential", "engine", "model_map", "protocol", "provider_id", "revision"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("provider object keys = %v, want %v", got, want)
		}
		if strings.Contains(string(raw), f.d.custody.String()) {
			t.Fatal("the custody id reached the wire")
		}
	})
	t.Run("chat", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.chatRun(t)
		payload, err := f.claimChat(t)
		if err != nil || payload == nil || payload.RunID != runID.String() {
			t.Fatalf("ClaimChat = (%+v, %v), want the chat", payload, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, f.d)
		if n := sinkReads(f.trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want exactly one open", n)
		}
		wantNoFallback(t, f.trace)
		f.wantNoVendorWrites(t, mustRun(t, f.env, runID))
	})
	t.Run("all-users instead of a named grant", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.setAllUsers(true)
		f.issue(t)
		payload, err := f.claim(t)
		if err != nil || payload == nil {
			t.Fatalf("Claim = (%+v, %v)", payload, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, f.d)
	})
	t.Run("judge", func(t *testing.T) {
		p := newPJFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		judge := p.createdJudge()
		d.bindRun(judge.ID)
		trace := traceService(t, p.env, p.svc, false, nil)
		payload, err := p.svc.Claim(p.env.ctx, p.worker(), nil)
		if err != nil || payload == nil || payload.RunID != judge.ID.String() {
			t.Fatalf("Claim = (%+v, %v), want the organization judge", payload, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, d)
		if n := sinkReads(trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want exactly one open", n)
		}
		wantNoFallback(t, trace)
		p.wantNoVendor(judge)
	})
	t.Run("job", func(t *testing.T) {
		p := newPJobFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		job := p.mustCreate()
		d.bindRun(job.ID)
		trace := traceService(t, p.env, p.svc, false, nil)
		payload, err := p.claim(p.jobWorker(pjobWorkerCaps...))
		if err != nil || payload == nil || payload.RunID != job.ID.String() || payload.Job == nil {
			t.Fatalf("Claim = (%+v, %v), want the organization job", payload, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, d)
		if n := sinkReads(trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want exactly one open", n)
		}
		wantNoFallback(t, trace)
		p.wantNoVendor(job.ID)
	})
}

// TestOperatorUngrantedClaimDeniedAtPreliminaryDecisionLiveDB: with no grant at the preliminary decision an
// issue run and a chat park on provider_not_granted, a judge and a job fail terminally with the typed reason,
// nothing is delivered and the sealed key is never read, so never opened.
func TestOperatorUngrantedClaimDeniedAtPreliminaryDecisionLiveDB(t *testing.T) {
	t.Run("issue parks", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.issue(t)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v), want an idle claim", p != nil, err)
		}
		r := f.wantParked(t, runID, "provider_not_granted")
		if !r.ClaimReleasedAt.Valid {
			t.Fatal("the park must release the claim")
		}
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens on a denial", n)
		}
		f.wantBindingUnchanged(t, runID)
	})
	t.Run("chat parks", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.chatRun(t)
		if p, err := f.claimChat(t); err != nil || p != nil {
			t.Fatalf("ClaimChat = (%v, %v), want an idle claim", p != nil, err)
		}
		f.wantParked(t, runID, "provider_not_granted")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens on a denial", n)
		}
	})
	t.Run("judge fails terminally", func(t *testing.T) {
		p := newPJFix(t)
		d := newOpDef(t, p.env, p.userID)
		judge := p.createdJudge()
		d.bindRun(judge.ID)
		trace := traceService(t, p.env, p.svc, false, nil)
		if payload, err := p.svc.Claim(p.env.ctx, p.worker(), nil); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want nothing delivered", payload != nil, err)
		}
		p.wantFailedTerminally(judge.ID, "provider_not_granted")
		if n := sinkReads(trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero", n)
		}
	})
	t.Run("job fails terminally", func(t *testing.T) {
		p := newPJobFix(t)
		d := newOpDef(t, p.env, p.userID)
		job := p.mustCreate()
		d.bindRun(job.ID)
		trace := traceService(t, p.env, p.svc, false, nil)
		if payload, err := p.claim(p.jobWorker(pjobWorkerCaps...)); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want nothing delivered", payload != nil, err)
		}
		p.wantFailedTerminally(job.ID, "provider_not_granted")
		if n := sinkReads(trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero", n)
		}
	})
	t.Run("an owner Resume re-queues and the next claim decides again", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.issue(t)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v)", p != nil, err)
		}
		f.wantParked(t, runID, "provider_not_granted")
		// The promoter never releases it, even with a pass requested.
		f.svc.RequestCredentialDisabledPromotion(f.userID)
		f.wantParked(t, runID, "provider_not_granted")
		// Granted again plus an owner resume: the next claim delivers.
		f.d.grant()
		f.env.exec(`UPDATE runs SET status = 'queued', hold_reason = NULL WHERE id = $1`, runID)
		payload, err := f.claim(t)
		if err != nil || payload == nil || payload.Secrets.Provider == nil || payload.Secrets.Provider.Credential != f.d.plain {
			t.Fatalf("Claim after the re-grant = (%+v, %v)", payload, err)
		}
	})
}

func (f *opClaim) wantBindingUnchanged(t *testing.T, runID uuid.UUID) {
	t.Helper()
	f.d.wantBound(runID, f.d.custody, f.d.custRev)
}

// TestOperatorChangeBetweenAssemblyAndFinalCheckLiveDB: a revoke or a key rotation that commits after the
// payload was assembled (the key opened) and before the finisher's final decision gives ZERO deliveries: the
// run parks (issue and chat) or settles terminally (judge, job) with the reason the change implies.
func TestOperatorChangeBetweenAssemblyAndFinalCheckLiveDB(t *testing.T) {
	changes := []struct {
		name   string
		change func(d *opDef)
		reason string
	}{
		{"revoke", func(d *opDef) { d.revoke() }, "provider_not_granted"},
		{"key rotation", func(d *opDef) { d.replaceKey() }, "provider_binding_stale"},
		{"key disabled", func(d *opDef) { d.disableKey() }, "provider_binding_stale"},
		{"key deleted", func(d *opDef) { d.deleteKey() }, "provider_binding_stale"},
	}
	for _, c := range changes {
		t.Run("issue/"+c.name, func(t *testing.T) {
			f := newOpClaim(t)
			f.d.grant()
			runID := f.issue(t)
			ran := 0
			f.afterAssembly(func() { ran++; c.change(f.d) })
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
			}
			if ran != 1 {
				t.Fatalf("the change hook ran %d times", ran)
			}
			f.wantParked(t, runID, c.reason)
			if n := sinkReads(f.trace); n != 1 {
				t.Fatalf("sealed-key reads = %d, want the one open that assembly made", n)
			}
		})
	}
	t.Run("chat/revoke", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.chatRun(t)
		f.svc.claimHooks = &claimTestHooks{afterChatAssembly: func(context.Context, store.Run) { f.d.revoke() }}
		if p, err := f.claimChat(t); err != nil || p != nil {
			t.Fatalf("ClaimChat = (%v, %v), want zero deliveries", p != nil, err)
		}
		f.wantParked(t, runID, "provider_not_granted")
	})
	t.Run("chat/key rotation", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.chatRun(t)
		f.svc.claimHooks = &claimTestHooks{afterChatAssembly: func(context.Context, store.Run) { f.d.replaceKey() }}
		if p, err := f.claimChat(t); err != nil || p != nil {
			t.Fatalf("ClaimChat = (%v, %v), want zero deliveries", p != nil, err)
		}
		f.wantParked(t, runID, "provider_binding_stale")
	})
	t.Run("judge/revoke", func(t *testing.T) {
		p := newPJFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		judge := p.createdJudge()
		d.bindRun(judge.ID)
		p.svc.claimHooks = &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) { d.revoke() }}
		if payload, err := p.svc.Claim(p.env.ctx, p.worker(), nil); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", payload != nil, err)
		}
		p.wantFailedTerminally(judge.ID, "provider_not_granted")
	})
	t.Run("job/key rotation", func(t *testing.T) {
		p := newPJobFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		job := p.mustCreate()
		d.bindRun(job.ID)
		p.svc.claimHooks = &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) { d.replaceKey() }}
		if payload, err := p.claim(p.jobWorker(pjobWorkerCaps...)); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", payload != nil, err)
		}
		p.wantFailedTerminally(job.ID, "provider_binding_stale")
	})
}

// TestOperatorSplitGrantReadMutantsLiveDB: the test hook runs immediately before the preliminary decision's
// grant read, after its identity reads. A revoke committed there is seen by the grant read (one statement,
// fresh snapshot): the claim denies with zero opens. An all-users switch-off combined with a revoke is read
// together, never as a stale flag plus a fresh list.
func TestOperatorSplitGrantReadMutantsLiveDB(t *testing.T) {
	t.Run("revoke at the hook", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		ran := 0
		f.svc.operatorGrantCheckHook = func(context.Context) { ran++; f.d.revoke() }
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v)", p != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the grant-check hook ran %d times, want 1", ran)
		}
		f.wantParked(t, runID, "provider_not_granted")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens", n)
		}
	})
	t.Run("all-users off and the named grant gone at the hook", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.setAllUsers(true)
		runID := f.issue(t)
		f.svc.operatorGrantCheckHook = func(context.Context) { f.d.setAllUsers(false) }
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v)", p != nil, err)
		}
		f.wantParked(t, runID, "provider_not_granted")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens", n)
		}
	})
	t.Run("a key change at the hook is stale at the final decision", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		f.svc.operatorGrantCheckHook = func(context.Context) { f.d.replaceKey() }
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v)", p != nil, err)
		}
		f.wantParked(t, runID, "provider_binding_stale")
	})
}

// TestOperatorNoBypassAtTheFinisherLiveDB drives the finishers with payload shapes that would skip the final
// decision: a payload provider binding on an unbound run, a bound run whose payload carries none, a binding
// of another provider, and opened facts that do not equal the frozen binding. Each refuses as stale and
// delivers nothing.
func TestOperatorNoBypassAtTheFinisherLiveDB(t *testing.T) {
	t.Run("run lane: a payload binding on an unbound run", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		vendor := f.queuedRun(t, "issue")
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil {
				t.Errorf("assembly = (%v, %v), want a vendor payload", p != nil, err)
				return
			}
			p.Secrets.Provider = &ClaimProviderBinding{ProviderID: f.d.op.String(), Revision: 1, Engine: "claude", Credential: "smuggled",
				KeyMode: providerKeyModeOperator, CustodyID: f.d.custody, KeyRev: f.d.custRev}
		}}
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
		}
		// The vendor run recorded its credential at assembly, so check the park directly.
		if r := mustRun(t, f.env, vendor); r.Status != "paused" || r.HoldReason.String != "provider_binding_stale" {
			t.Fatalf("run %s: status=%s hold=%v, want paused/provider_binding_stale", vendor, r.Status, r.HoldReason)
		}
	})
	t.Run("run lane: a bound run whose payload carries no binding", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, _ error) { p.Secrets.Provider = nil }}
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
		}
		f.wantParked(t, runID, "provider_binding_stale")
	})
	t.Run("run lane: opened facts that differ from the frozen binding", func(t *testing.T) {
		mutations := map[string]func(b *ClaimProviderBinding, d *opDef){
			"another custody id":         func(b *ClaimProviderBinding, _ *opDef) { b.CustodyID = uuid.New() },
			"another key_rev":            func(b *ClaimProviderBinding, d *opDef) { b.KeyRev = d.custRev + 1 },
			"no key mode":                func(b *ClaimProviderBinding, _ *opDef) { b.KeyMode = "" },
			"the per-user-key mode":      func(b *ClaimProviderBinding, _ *opDef) { b.KeyMode = providerKeyModeUser },
			"another provider":           func(b *ClaimProviderBinding, _ *opDef) { b.ProviderID = uuid.NewString() },
			"another revision":           func(b *ClaimProviderBinding, _ *opDef) { b.Revision = 2 },
			"a nil custody id":           func(b *ClaimProviderBinding, _ *opDef) { b.CustodyID = uuid.Nil },
			"another engine":             func(b *ClaimProviderBinding, _ *opDef) { b.Engine = "codex" },
			"every opened fact stripped": func(b *ClaimProviderBinding, _ *opDef) { b.KeyMode, b.CustodyID, b.KeyRev = "", uuid.Nil, 0 },
		}
		for name, mutate := range mutations {
			t.Run(name, func(t *testing.T) {
				f := newOpClaim(t)
				f.d.grant()
				runID := f.issue(t)
				f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, _ error) { mutate(p.Secrets.Provider, f.d) }}
				if p, err := f.claim(t); err != nil || p != nil {
					t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
				}
				f.wantParked(t, runID, "provider_binding_stale")
			})
		}
	})
	t.Run("chat finisher: the same shapes", func(t *testing.T) {
		shapes := map[string]func(b *ClaimProviderBinding, d *opDef) *ClaimProviderBinding{
			"no payload binding":  func(*ClaimProviderBinding, *opDef) *ClaimProviderBinding { return nil },
			"another custody id":  func(b *ClaimProviderBinding, _ *opDef) *ClaimProviderBinding { b.CustodyID = uuid.New(); return b },
			"another key_rev":     func(b *ClaimProviderBinding, d *opDef) *ClaimProviderBinding { b.KeyRev = d.custRev + 1; return b },
			"missing opened mode": func(b *ClaimProviderBinding, _ *opDef) *ClaimProviderBinding { b.KeyMode = ""; return b },
			"another provider": func(b *ClaimProviderBinding, _ *opDef) *ClaimProviderBinding {
				b.ProviderID = uuid.NewString()
				return b
			},
		}
		for name, shape := range shapes {
			t.Run(name, func(t *testing.T) {
				f := newOpClaim(t)
				f.d.grant()
				runID := f.chatRun(t)
				wkr := f.worker(t)
				run, err := f.svc.claimChatRun(f.env.ctx, wkr, f.chatClaimParams(wkr))
				if err != nil || run.ID != runID {
					t.Fatalf("claimChat = (%v, %v)", run.ID, err)
				}
				payload, err := f.svc.assembleChatClaim(f.env.ctx, wkr, run)
				if err != nil {
					t.Fatal(err)
				}
				payload.Secrets.Provider = shape(payload.Secrets.Provider, f.d)
				if got, err := f.svc.finishChatClaim(f.env.ctx, wkr, run, payload); err != nil || got != nil {
					t.Fatalf("finishChatClaim = (%v, %v), want zero deliveries", got != nil, err)
				}
				f.wantParked(t, runID, "provider_binding_stale")
			})
		}
	})
	t.Run("chat finisher: a payload binding on an unbound chat", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		vendor := uuid.New()
		f.env.exec(`INSERT INTO runs (id, user_id, kind, issue_title, issue_description, title, trigger_source, harness, status)
		    VALUES ($1, $2, 'chat', 'hi', 'hi', 'hi', 'chat', 'claude', 'queued')`, vendor, f.userID)
		wkr := f.worker(t)
		run, err := f.svc.claimChatRun(f.env.ctx, wkr, f.chatClaimParams(wkr))
		if err != nil || run.ID != vendor {
			t.Fatalf("claimChat = (%v, %v)", run.ID, err)
		}
		payload := &ChatClaimPayload{RunID: run.ID.String(), Secrets: ChatClaimSecrets{Provider: &ClaimProviderBinding{
			ProviderID: f.d.op.String(), Revision: 1, Engine: "claude", Credential: "smuggled",
			KeyMode: providerKeyModeOperator, CustodyID: f.d.custody, KeyRev: f.d.custRev}}}
		if got, err := f.svc.finishChatClaim(f.env.ctx, wkr, run, payload); err != nil || got != nil {
			t.Fatalf("finishChatClaim = (%v, %v), want zero deliveries", got != nil, err)
		}
		if r := mustRun(t, f.env, vendor); r.Status != "paused" || r.HoldReason.String != "provider_binding_stale" {
			t.Fatalf("chat %s: status=%s hold=%v, want paused/provider_binding_stale", vendor, r.Status, r.HoldReason)
		}
	})
}

// TestOperatorEarlyKeyChangeIsStaleLiveDB is PRD Example 3: the key changes AFTER a run froze its binding and
// BEFORE its first claim. A replace, a disable then enable, and a delete then restore each leave the frozen
// (custody id, key_rev) pair unmatched, so the claim parks provider_binding_stale with zero opens.
func TestOperatorEarlyKeyChangeIsStaleLiveDB(t *testing.T) {
	changes := map[string]func(d *opDef){
		"replace":                func(d *opDef) { d.replaceKey() },
		"disable then enable":    func(d *opDef) { d.disableKey(); d.enableKey() },
		"delete then restore":    func(d *opDef) { d.deleteKey(); d.restoreKey() },
		"disabled and left that": func(d *opDef) { d.disableKey() },
	}
	for name, change := range changes {
		t.Run("issue/"+name, func(t *testing.T) {
			f := newOpClaim(t)
			f.d.grant()
			runID := f.issue(t)
			frozenID, frozenRev := f.d.custody, f.d.custRev
			change(f.d)
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
			}
			f.wantParked(t, runID, "provider_binding_stale")
			if n := sinkReads(f.trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens", n)
			}
			f.d.wantBound(runID, frozenID, frozenRev)
		})
	}
	t.Run("chat/replace", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.chatRun(t)
		f.d.replaceKey()
		if p, err := f.claimChat(t); err != nil || p != nil {
			t.Fatalf("ClaimChat = (%v, %v)", p != nil, err)
		}
		f.wantParked(t, runID, "provider_binding_stale")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens", n)
		}
	})
}

// TestOperatorClaimDecisionPrecedenceLiveDB: stale, then provider_not_granted, then
// provider_destination_not_allowed, at both decisions. The final column makes the change after assembly.
func TestOperatorClaimDecisionPrecedenceLiveDB(t *testing.T) {
	type step func(f *opClaim)
	revoke := func(f *opClaim) { f.d.revoke() }
	rotate := func(f *opClaim) { f.d.replaceKey() }
	urlOff := func(f *opClaim) { f.svc.p.ProviderAllowedBaseURLs = []string{pcOtherURL} }
	cases := []struct {
		name   string
		steps  []step
		reason string
	}{
		{"stale and revoked: stale", []step{rotate, revoke}, "provider_binding_stale"},
		{"stale and destination off: stale", []step{rotate, urlOff}, "provider_binding_stale"},
		{"stale, revoked and destination off: stale", []step{rotate, revoke, urlOff}, "provider_binding_stale"},
		{"revoked and destination off: not granted", []step{revoke, urlOff}, "provider_not_granted"},
		{"revoked alone: not granted", []step{revoke}, "provider_not_granted"},
		{"destination off alone: destination", []step{urlOff}, "provider_destination_not_allowed"},
	}
	for _, c := range cases {
		t.Run("preliminary/"+c.name, func(t *testing.T) {
			f := newOpClaim(t)
			f.d.grant()
			runID := f.issue(t)
			for _, s := range c.steps {
				s(f)
			}
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("Claim = (%v, %v)", p != nil, err)
			}
			f.wantParked(t, runID, c.reason)
			if n := sinkReads(f.trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens on a denial", n)
			}
		})
		t.Run("final/"+c.name, func(t *testing.T) {
			f := newOpClaim(t)
			f.d.grant()
			runID := f.issue(t)
			f.afterAssembly(func() {
				for _, s := range c.steps {
					s(f)
				}
			})
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("Claim = (%v, %v)", p != nil, err)
			}
			f.wantParked(t, runID, c.reason)
		})
	}
}

// TestOperatorRevisionTwinsAndOriginalsLiveDB: the two operator twins find an organization-funded revision by
// identity (no grant term, a user the definition is not granted to included), the per-user-key originals do
// not, the twins miss a personal definition's revision, and each twin holds the lock strength of its
// original.
func TestOperatorRevisionTwinsAndOriginalsLiveDB(t *testing.T) {
	f := newOpClaim(t)
	env, ctx := f.env, f.env.ctx
	pid, rev := f.d.op, int32(1)

	got, err := env.q.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{ProviderID: pid, Revision: rev})
	if err != nil || got.ProviderID != pid || got.Engine != "claude" || got.BaseUrl != pvBase {
		t.Fatalf("GetOperatorBindingRevision = (%+v, %v), want the organization revision", got, err)
	}
	if _, err := env.q.GetModelProviderRevisionForOwner(ctx, store.GetModelProviderRevisionForOwnerParams{ProviderID: pid, Revision: rev, OwnerUserID: f.userID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the per-user-key GetModelProviderRevisionForOwner err = %v, want no rows for an operator revision", err)
	}
	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(tx).LockProviderBindingRevisionForKeyShareNowait(ctx, store.LockProviderBindingRevisionForKeyShareNowaitParams{ProviderID: pid, Revision: rev, OwnerUserID: f.userID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the per-user-key LockProviderBindingRevisionForKeyShareNowait err = %v, want no rows for an operator revision", err)
	}
	_ = tx.Rollback(ctx)

	// A personal definition's revision is invisible to both twins.
	personal := f.provider
	if _, err := env.q.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{ProviderID: personal, Revision: 1}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("GetOperatorBindingRevision on a personal definition err = %v, want no rows", err)
	}
	if _, err := env.q.GetModelProviderRevisionForOwner(ctx, store.GetModelProviderRevisionForOwnerParams{ProviderID: personal, Revision: 1, OwnerUserID: f.userID}); err != nil {
		t.Fatalf("the original must still read a personal revision: %v", err)
	}

	// The NOWAIT twin: found under a transaction, and holds FOR KEY SHARE (a FOR UPDATE on the revision conflicts,
	// a FOR NO KEY UPDATE does not).
	holder, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	locked, err := store.New(holder).LockOperatorBindingRevisionForKeyShareNowait(ctx, store.LockOperatorBindingRevisionForKeyShareNowaitParams{ProviderID: pid, Revision: rev})
	if err != nil || locked.ProviderID != pid {
		t.Fatalf("LockOperatorBindingRevisionForKeyShareNowait = (%+v, %v)", locked, err)
	}
	tryLock := func(sql string) error {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		other, err := env.pool.Begin(c)
		if err != nil {
			return err
		}
		defer func() { _ = other.Rollback(c) }()
		_, err = other.Exec(c, sql, pid)
		return err
	}
	if err := tryLock(`SELECT 1 FROM model_provider_revisions WHERE provider_id = $1 AND revision = 1 FOR NO KEY UPDATE NOWAIT`); err != nil {
		t.Fatalf("a FOR NO KEY UPDATE conflicted with the revision twin's lock, which must be FOR KEY SHARE: %v", err)
	}
	if err := tryLock(`SELECT 1 FROM model_provider_revisions WHERE provider_id = $1 AND revision = 1 FOR UPDATE NOWAIT`); !isLockNotAvailable(err) {
		t.Fatalf("a FOR UPDATE on the revision err = %v, want 55P03 against the twin's FOR KEY SHARE", err)
	}
	// The definition fence holds FOR SHARE: an edit (FOR NO KEY UPDATE) conflicts, a KEY SHARE does not.
	if _, err := store.New(holder).LockOperatorBindingDefinitionForShareNowait(ctx, pid); err != nil {
		t.Fatalf("LockOperatorBindingDefinitionForShareNowait: %v", err)
	}
	if err := tryLock(`SELECT 1 FROM model_providers WHERE id = $1 FOR KEY SHARE NOWAIT`); err != nil {
		t.Fatalf("a FOR KEY SHARE conflicted with the definition fence: %v", err)
	}
	if err := tryLock(`SELECT 1 FROM model_providers WHERE id = $1 FOR NO KEY UPDATE NOWAIT`); !isLockNotAvailable(err) {
		t.Fatalf("an edit lock err = %v, want 55P03 against the fence's FOR SHARE", err)
	}
	_ = holder.Rollback(ctx)

	// An admin edit in flight (FOR NO KEY UPDATE) makes the definition fence 55P03.
	release := f.d.holdEdit()
	defer release()
	tx2, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback(ctx) }()
	if _, err := store.New(tx2).LockOperatorBindingDefinitionForShareNowait(ctx, pid); !isLockNotAvailable(err) {
		t.Fatalf("the definition fence under an admin edit err = %v, want 55P03", err)
	}
}

// TestOperatorChatGrantReadUnderRepeatableReadDefaultLiveDB is RC row (a): a chat claim whose pool defaults to
// REPEATABLE READ. A named-grant DELETE (it locks the definition row without updating it) commits after the
// finisher transaction took its snapshot (its first statement) and before its grant check. finishChatClaimTx
// begins READ COMMITTED itself, so the grant read sees the revoke: the chat parks provider_not_granted and
// delivers nothing.
func TestOperatorChatGrantReadUnderRepeatableReadDefaultLiveDB(t *testing.T) {
	f := newOpClaim(t)
	f.d.grant()
	runID := f.chatRun(t)
	revoked := 0
	hook := &opHookTracer{prefix: "-- name: GetRunOwnedByWorkerForUpdate", fn: func(error) { revoked++; f.d.revoke() }}
	f.trace = traceService(t, f.env, f.svc, true, hook)
	if p, err := f.claimChat(t); err != nil || p != nil {
		t.Fatalf("ClaimChat = (%v, %v), want zero deliveries", p != nil, err)
	}
	if revoked != 1 {
		t.Fatalf("the revoke hook ran %d times, want once after the finisher's first statement", revoked)
	}
	if n := sinkReads(f.trace); n != 1 {
		t.Fatalf("sealed-key reads = %d, want the one open assembly made before the revoke (the denial is the final decision's)", n)
	}
	f.wantParked(t, runID, "provider_not_granted")
}

// TestOperatorFinalDecisionRetriesLockNotAvailableLiveDB: an admin edit holds the definition row FOR NO KEY
// UPDATE during the final decision. The definition fence is NOWAIT, so the finisher's whole-transaction retry
// runs (finishRunClaim, finishChatClaim): once the edit ends, a later attempt delivers. While it is held past
// the bound the claim returns the 55P03 with no delivery and no mutation (the run stays claimed for the
// never-started sweeper), after exactly finishRunClaimAttempts attempts.
func TestOperatorFinalDecisionRetriesLockNotAvailableLiveDB(t *testing.T) {
	const fence = "-- name: LockOperatorBindingDefinitionForShareNowait"
	attempts := func(tr *queryTrace) (n, failed int) {
		for _, r := range tr.named(fence) {
			n++
			if r.err != nil {
				failed++
			}
		}
		return n, failed
	}
	t.Run("issue: the edit ends during the retries", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		release := f.d.holdEdit()
		defer release()
		hook := &opHookTracer{prefix: fence, fn: func(err error) {
			if !isLockNotAvailable(err) {
				t.Errorf("the first fence attempt err = %v, want 55P03", err)
			}
			release()
		}}
		f.trace = traceService(t, f.env, f.svc, false, hook)
		payload, err := f.claim(t)
		if err != nil || payload == nil || payload.RunID != runID.String() {
			t.Fatalf("Claim = (%+v, %v), want the retry to deliver", payload, err)
		}
		if n, failed := attempts(f.trace); n != 2 || failed != 1 {
			t.Fatalf("fence attempts = %d (%d failed), want 2 with the first refused", n, failed)
		}
	})
	t.Run("issue: held past the bound", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		release := f.d.holdEdit()
		defer release()
		payload, err := f.claim(t)
		if payload != nil || !isLockNotAvailable(err) {
			t.Fatalf("Claim = (%v, %v), want no delivery and the 55P03", payload != nil, err)
		}
		if n, failed := attempts(f.trace); n != finishRunClaimAttempts || failed != finishRunClaimAttempts {
			t.Fatalf("fence attempts = %d (%d failed), want %d", n, failed, finishRunClaimAttempts)
		}
		if r := mustRun(t, f.env, runID); r.Status != "claimed" || r.HoldReason.Valid {
			t.Fatalf("run after exhaustion = %s hold=%v, want untouched claimed", r.Status, r.HoldReason)
		}
	})
	t.Run("chat: the edit ends during the retries", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		f.chatRun(t)
		release := f.d.holdEdit()
		defer release()
		hook := &opHookTracer{prefix: fence, fn: func(error) { release() }}
		f.trace = traceService(t, f.env, f.svc, false, hook)
		payload, err := f.claimChat(t)
		if err != nil || payload == nil {
			t.Fatalf("ClaimChat = (%+v, %v), want the retry to deliver", payload, err)
		}
		if n, failed := attempts(f.trace); n != 2 || failed != 1 {
			t.Fatalf("fence attempts = %d (%d failed), want 2 with the first refused", n, failed)
		}
	})
	t.Run("chat: held past the bound", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.chatRun(t)
		release := f.d.holdEdit()
		defer release()
		payload, err := f.claimChat(t)
		if payload != nil || !isLockNotAvailable(err) {
			t.Fatalf("ClaimChat = (%v, %v), want no delivery and the 55P03", payload != nil, err)
		}
		if n, _ := attempts(f.trace); n != finishRunClaimAttempts {
			t.Fatalf("fence attempts = %d, want %d", n, finishRunClaimAttempts)
		}
		if r := mustRun(t, f.env, runID); r.Status != "claimed" {
			t.Fatalf("chat after exhaustion = %s, want untouched claimed", r.Status)
		}
	})
}

// TestOperatorFreshResumeTransferRefusedWhenNotGrantedLiveDB: the fresh claim of a transfer of an
// organization-bound run, denied at the preliminary decision (never granted) and between assembly and the
// final decision (revoked), refuses the transfer with credential_disabled and restores the held state: the
// frozen binding and every column the refusal puts back are unchanged, and no provider_not_granted park is
// written.
func TestOperatorFreshResumeTransferRefusedWhenNotGrantedLiveDB(t *testing.T) {
	for _, c := range []struct {
		name         string
		grantFirst   bool
		revokeAtHook bool
	}{
		{"denied at the preliminary decision", false, false},
		{"revoked between assembly and the final decision", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFCFix(t, true)
			f.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
			d := newOpDef(t, f.env, f.user)
			if c.grantFirst {
				d.grant()
			}
			f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, f.w2, []string{capability.ClaudeProviderV1})
			d.bindRun(f.run)
			frid := f.pending()
			trace := traceService(t, f.env, f.svc, false, nil)
			if c.revokeAtHook {
				f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
					if err != nil || p == nil || p.Secrets.Provider == nil {
						t.Errorf("assembly = (%v, %v), want a payload with the organization binding", p != nil, err)
					}
					d.revoke()
				}}
			}
			before := f.fcTuple()
			if p, err := f.claimAs(f.w2); err != nil || p != nil {
				t.Fatalf("Claim = (%v, %v), want an idle poll", p != nil, err)
			}
			row := f.transfer(frid)
			if row.State != "refused" || row.RefusalReason.String != freshRefusalCredentialDisabled {
				t.Fatalf("transfer = %q/%q, want refused credential_disabled", row.State, row.RefusalReason.String)
			}
			if after := f.fcTuple(); after != before {
				t.Fatalf("the run did not return to its held state:\nbefore %s\nafter  %s", before, after)
			}
			var hold *string
			if err := f.env.pool.QueryRow(f.env.ctx, `SELECT hold_reason FROM runs WHERE id = $1`, f.run).Scan(&hold); err != nil || hold != nil {
				t.Fatalf("hold_reason = %v (%v), want none: no provider_not_granted park", hold, err)
			}
			d.wantBound(f.run, d.custody, d.custRev)
			f.wantOnlyRecoveryWaitPublished()
			if c.revokeAtHook {
				if n := sinkReads(trace); n != 1 {
					t.Fatalf("sealed-key reads = %d, want the one open assembly made", n)
				}
			} else if n := sinkReads(trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens on a preliminary denial", n)
			}
		})
	}
}

// TestOperatorClaimFinishWithoutTransactionRefusesChatLiveDB: a chat claim finisher with no transaction
// source cannot take the definition-row fence, so it never delivers an organization key; a per-user-key chat
// keeps today's no-transaction behavior.
func TestOperatorClaimFinishWithoutTransactionRefusesChatLiveDB(t *testing.T) {
	f := newOpClaim(t)
	f.d.grant()
	runID := f.chatRun(t)
	wkr := f.worker(t)
	run, err := f.svc.claimChatRun(f.env.ctx, wkr, f.chatClaimParams(wkr))
	if err != nil || run.ID != runID {
		t.Fatalf("claimChat = (%v, %v)", run.ID, err)
	}
	payload, err := f.svc.assembleChatClaim(f.env.ctx, wkr, run)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.txBeginner = nil
	got, err := f.svc.finishChatClaim(f.env.ctx, wkr, run, payload)
	if got != nil || !errors.Is(err, errClaimRecoveryNoTx) {
		t.Fatalf("finishChatClaim without a transaction = (%v, %v), want a refusal", got != nil, err)
	}
}

// TestOperatorInheritAndPromotionStillRefuseAsStaleLiveDB: the inherit and promotion decisions are not this
// unit's (they learn the organization mode later), and until then they must keep refusing an organization
// binding as stale, never open or accept it through the per-user-key tables.
func TestOperatorInheritAndPromotionStillRefuseAsStaleLiveDB(t *testing.T) {
	f := newOpClaim(t)
	f.d.grant()
	run := mustRun(t, f.env, f.issue(t))
	tx, err := f.env.pool.Begin(f.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.env.ctx) }()
	q := store.New(tx)
	if _, err := f.svc.inheritProviderBinding(f.env.ctx, tx, q, run); !errors.Is(err, ErrProviderBindingStale) {
		t.Fatalf("inheritProviderBinding err = %v, want provider_binding_stale", err)
	}
	if reason, err := f.svc.providerHoldRefusal(f.env.ctx, q, run); err != nil || reason != holdProviderBindingStale {
		t.Fatalf("providerHoldRefusal = (%q, %v), want provider_binding_stale", reason, err)
	}
}
