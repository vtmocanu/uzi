package workersvc

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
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
	return newOpClaimFor(t, harnessClaude)
}

// newOpClaimFor is newOpClaim for either engine. A Codex fixture is newCodexOpClaim (the owner selects the
// organization-funded Codex definition, a native credential a vendor fallback could use is present) whose
// worker also advertises codex_provider_operator_v1, so a claim of an organization-funded Codex run can be
// delivered; the capability-less worker is what newCodexOpClaim alone gives.
func newOpClaimFor(t *testing.T, engine string) *opClaim {
	t.Helper()
	if engine == harnessCodex {
		f := newCodexOpClaim(t)
		f.withOperatorCapability()
		return f
	}
	pf := newPCFix(t)
	f := &opClaim{pcFix: pf, d: newOpDef(t, pf.env, pf.userID)}
	f.trace = traceService(t, pf.env, pf.svc, false, nil)
	return f
}

// harness is the engine of the fixture's organization-funded definition, the harness its runs freeze.
func (f *opClaim) harness() string {
	if f.d.engine == harnessCodex {
		return harnessCodex
	}
	return harnessClaude
}

// issue seeds a queued organization-bound issue run frozen at the definition's CURRENT custody row.
func (f *opClaim) issue(t *testing.T) uuid.UUID { return f.issueOf(t, f.harness(), f.d) }

// issueOf seeds a queued issue run of the given harness frozen at d's CURRENT custody row, whatever d's
// engine: the cross-engine shapes (a Codex run over a Claude definition and the reverse) are made with it.
func (f *opClaim) issueOf(t *testing.T, harness string, d *opDef) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.env.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description,
	    status, status_since, worker_id, started_at, budget_wall_seconds, session_id, harness,
	    model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
	    VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'queued', now(), $5, now() - interval '15 minutes', 3600, 'sess-op', $9,
	            $6, 1, 'operator_key', $7, $8)`,
		id, f.userID, f.repoID, int64(binary.BigEndian.Uint32(id[:4])), f.workerID, d.op, d.custody, d.custRev, harness)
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
// The engine, protocol and model map expected are the definition's own (d.engine: Claude unless Codex).
func wantOrgBinding(t *testing.T, b *ClaimProviderBinding, token string, d *opDef) {
	t.Helper()
	if b == nil || token != "" {
		t.Fatalf("secrets = (binding present %t, token present %t), want a provider binding and no Anthropic token", b != nil, token != "")
	}
	engine, protocol, alias, model := harnessClaude, "anthropic_messages", "haiku", "corp-haiku"
	if d.engine == harnessCodex {
		engine, protocol, alias, model = harnessCodex, "openai_responses", "default", "gateway-default"
	}
	// Failure messages name only non-secret fields: the credential never reaches test output.
	if b.ProviderID != d.op.String() || b.Revision != 1 || b.Engine != engine || b.Protocol != protocol ||
		b.BaseURL != pvBase || b.AuthStyle != "bearer" || b.Credential != d.plain || b.ModelMap[alias].Model != model {
		t.Fatalf("binding = provider %s revision %d engine %q protocol %q base %q auth %q (credential matches %t), want the %s organization key of %s",
			b.ProviderID, b.Revision, b.Engine, b.Protocol, b.BaseURL, b.AuthStyle, b.Credential == d.plain, engine, d.op)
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
			t.Fatalf("Claim = (delivered=%t, %v), want the run", payload != nil, err)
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
		// Zero vendor release on the delivered claim itself: the whole secrets object has the forge pair, the
		// empty vendor token and the provider object, and nothing else (no codex, no run_env).
		whole, err := json.Marshal(payload.Secrets)
		if err != nil {
			t.Fatal(err)
		}
		var secretKeys map[string]json.RawMessage
		if err := json.Unmarshal(whole, &secretKeys); err != nil {
			t.Fatal(err)
		}
		var gotSecretKeys []string
		for k := range secretKeys {
			gotSecretKeys = append(gotSecretKeys, k)
		}
		sort.Strings(gotSecretKeys)
		if got, want := strings.Join(gotSecretKeys, ","), "anthropic_oauth_token,forge_pat,forge_username,provider"; got != want {
			t.Fatalf("delivered secrets keys = %s, want %s", got, want)
		}
		if tok := string(secretKeys["anthropic_oauth_token"]); tok != `""` {
			t.Fatalf("delivered anthropic_oauth_token = %s, want the empty string", tok)
		}
	})
	t.Run("chat", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.chatRun(t)
		payload, err := f.claimChat(t)
		if err != nil || payload == nil || payload.RunID != runID.String() {
			t.Fatalf("ClaimChat = (delivered=%t, %v), want the chat", payload != nil, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, f.d)
		wantUserKeyWireShape(t, payload.Secrets.Provider, f.d.custody)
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
			t.Fatalf("Claim = (delivered=%t, %v)", payload != nil, err)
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
			t.Fatalf("Claim = (delivered=%t, %v), want the organization judge", payload != nil, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, d)
		wantUserKeyWireShape(t, payload.Secrets.Provider, d.custody)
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
			t.Fatalf("Claim = (delivered=%t, %v), want the organization job", payload != nil, err)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, d)
		wantUserKeyWireShape(t, payload.Secrets.Provider, d.custody)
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
		// That the promoter never releases this park is a property of the worklist query, pinned in the store
		// package (TestCredentialDisabledWorklistExcludesProviderParksLiveDB), not asserted through the
		// background promotion pass here. Granted again plus an owner resume: the next claim delivers.
		f.d.grant()
		f.env.exec(`UPDATE runs SET status = 'queued', hold_reason = NULL WHERE id = $1`, runID)
		payload, err := f.claim(t)
		if err != nil || payload == nil || payload.Secrets.Provider == nil || payload.Secrets.Provider.Credential != f.d.plain {
			t.Fatalf("Claim after the re-grant = (delivered=%t, %v)", payload != nil, err)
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

// TestOperatorSplitGrantReadMutantsLiveDB: operatorGrantCheckHook runs immediately before the preliminary
// decision's grant read (GetOperatorBindingGrant, ONE statement over all-users and the named grant), after
// its identity reads. Subtests 1 and 2 are denials the real read reaches (a named grant revoked, or
// all-users switched off with no named grant): zero opens. Subtests 3 and 4 are CONTINUOUSLY AUTHORIZED
// cases: one admin transaction (the definition row FOR NO KEY UPDATE first, as admin writers take it)
// swaps one authority for the other, so the user is granted before and after it and the claim must
// DELIVER. The mutation proof: a mutant that splits GetOperatorBindingGrant into two reads (all-users, then
// the named grant, or the named grant, then all-users) with the hook moved between them makes subtest 3 (the
// all-users read first sees "off", the named grant read then sees "deleted") or subtest 4 (the named grant
// read first sees "none", the all-users read then sees "off") wrongly deny; the real single read cannot.
// Subtest 5 is not a grant case: a key rotation at the hook is caught by the sealed-key read.
func TestOperatorSplitGrantReadMutantsLiveDB(t *testing.T) {
	// swapAccess is the admin transaction at the hook: one definition lock, one commit.
	swapAccess := func(t *testing.T, f *opClaim, allUsers, namedGrant bool) {
		t.Helper()
		ctx := f.env.ctx
		tx, err := f.env.pool.Begin(ctx)
		if err != nil {
			t.Errorf("begin the admin transaction: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := store.New(tx).LockSharedModelProviderForEdit(ctx, f.d.op); err != nil {
			t.Errorf("lock the definition for edit: %v", err)
			return
		}
		if _, err := tx.Exec(ctx, `UPDATE model_providers SET operator_all_users = $2 WHERE id = $1`, f.d.op, allUsers); err != nil {
			t.Errorf("set all-users: %v", err)
			return
		}
		grantSQL := `DELETE FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`
		if namedGrant {
			grantSQL = `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`
		}
		if _, err := tx.Exec(ctx, grantSQL, f.d.op, f.userID); err != nil {
			t.Errorf("write the named grant: %v", err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("commit the admin transaction: %v", err)
		}
	}
	t.Run("1 named grant revoked at the hook: denied", func(t *testing.T) {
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
	t.Run("2 all-users switched off at the hook with no named grant: denied", func(t *testing.T) {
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
	t.Run("3 all-users on and the named grant deleted in one transaction at the hook: delivered", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant() // the user starts authorized by the named grant alone, all-users off
		runID := f.issue(t)
		ran := 0
		f.svc.operatorGrantCheckHook = func(context.Context) { ran++; swapAccess(t, f, true, false) }
		payload, err := f.claim(t)
		if err != nil || payload == nil || payload.RunID != runID.String() {
			t.Fatalf("Claim = (delivered=%t, %v), want delivery: the user was authorized before and after the swap", payload != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the grant-check hook ran %d times, want 1", ran)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, f.d)
		if n := sinkReads(f.trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want exactly one open", n)
		}
	})
	t.Run("4 named grant added and all-users off in one transaction at the hook: delivered", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.setAllUsers(true) // the user starts authorized by all-users alone, no named grant
		runID := f.issue(t)
		ran := 0
		f.svc.operatorGrantCheckHook = func(context.Context) { ran++; swapAccess(t, f, false, true) }
		payload, err := f.claim(t)
		if err != nil || payload == nil || payload.RunID != runID.String() {
			t.Fatalf("Claim = (delivered=%t, %v), want delivery: the user was authorized before and after the swap", payload != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the grant-check hook ran %d times, want 1", ran)
		}
		wantOrgBinding(t, payload.Secrets.Provider, payload.Secrets.AnthropicOAuthToken, f.d)
		if n := sinkReads(f.trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want exactly one open", n)
		}
	})
	t.Run("5 key rotated at the hook: refused by the sealed-key read (stale, no open)", func(t *testing.T) {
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
			t.Fatalf("Claim = (delivered=%t, %v), want the retry to deliver", payload != nil, err)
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
			t.Fatalf("ClaimChat = (delivered=%t, %v), want the retry to deliver", payload != nil, err)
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
		rotateKey    bool // the key is replaced after the run froze its binding and before the transfer's claim
	}{
		{"denied at the preliminary decision", false, false, false},
		{"revoked between assembly and the final decision", true, true, false},
		{"key rotated after the freeze", true, false, true},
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
			frozenCustody, frozenRev := d.custody, d.custRev
			if c.rotateKey {
				d.replaceKey()
			}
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
			d.wantBound(f.run, frozenCustody, frozenRev)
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
	t.Run("organization chat is refused", func(t *testing.T) {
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
	})
	t.Run("per-user-key chat is delivered as assembled", func(t *testing.T) {
		f := newOpClaim(t)
		runID := f.chat(t) // the personal provider's chat (the pcFix seeder), not the organization one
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
		if err != nil || got == nil || got.Secrets.Provider == nil {
			t.Fatalf("finishChatClaim without a transaction = (delivered=%t, %v), want the per-user-key chat delivered", got != nil, err)
		}
		if got.Secrets.Provider.Credential != f.plain || got.Secrets.Provider.KeyMode != "" {
			t.Fatal("the per-user-key chat did not deliver its own key, or carried organization facts")
		}
	})
}

// opTwoRecipients is two owners of two fixtures sharing ONE organization-funded definition (f1's), each
// granted by name, each with a queued run frozen at the definition's current custody row.
func opTwoRecipients(t *testing.T) (f1, f2 *opClaim, r1, r2 uuid.UUID) {
	t.Helper()
	f1 = newOpClaim(t)
	f2 = newOpClaim(t)
	d2 := *f1.d
	d2.userID = f2.userID
	f1.d.grant()
	d2.grant()
	r1 = f1.issue(t)
	r2 = f2.issue(t)
	d2.bindRun(r2)
	return f1, f2, r1, r2
}

// TestOperatorTwoRecipientsAndAnAdminBothOrdersLiveDB: recipients U1 and U2 are granted; an admin revokes U1
// only. Order 1: the revoke commits after both claims assembled and before either finisher decides, so U1 is
// refused (zero deliveries, park provider_not_granted) and U2 is delivered. Order 2: both claims finish
// first and are delivered (a delivered claim keeps its authority), the revoke commits afterwards, and U1's
// NEXT claim is refused.
func TestOperatorTwoRecipientsAndAnAdminBothOrdersLiveDB(t *testing.T) {
	t.Run("revoke commits before both finishers decide", func(t *testing.T) {
		f1, f2, r1, r2 := opTwoRecipients(t)
		w1, w2 := f1.worker(t), f2.worker(t)
		assembled := make(chan string, 2)
		release := make(chan struct{})
		hold := func(who string) *claimTestHooks {
			return &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) {
				assembled <- who
				<-release
			}}
		}
		f1.svc.claimHooks, f2.svc.claimHooks = hold("u1"), hold("u2")
		type result struct {
			p   *ClaimPayload
			err error
		}
		c1, c2 := make(chan result, 1), make(chan result, 1)
		go func() { p, err := f1.svc.Claim(f1.env.ctx, w1, nil); c1 <- result{p, err} }()
		go func() { p, err := f2.svc.Claim(f2.env.ctx, w2, nil); c2 <- result{p, err} }()
		for i := 0; i < 2; i++ {
			select {
			case <-assembled:
			case <-time.After(30 * time.Second):
				close(release)
				t.Fatal("a claim never reached its finisher")
			}
		}
		f1.d.revoke() // U1's named grant only; U2's stays
		close(release)
		var got1, got2 result
		for i := 0; i < 2; i++ {
			select {
			case got1 = <-c1:
			case got2 = <-c2:
			case <-time.After(30 * time.Second):
				t.Fatal("a claim never finished")
			}
		}
		if got1.err != nil || got1.p != nil {
			t.Fatalf("U1 Claim = (delivered=%t, %v), want zero deliveries", got1.p != nil, got1.err)
		}
		f1.wantParked(t, r1, "provider_not_granted")
		if got2.err != nil || got2.p == nil || got2.p.RunID != r2.String() {
			t.Fatalf("U2 Claim = (delivered=%t, %v), want delivery", got2.p != nil, got2.err)
		}
		wantOrgBinding(t, got2.p.Secrets.Provider, got2.p.Secrets.AnthropicOAuthToken, f1.d)
		if r := mustRun(t, f2.env, r2); r.Status != "claimed" {
			t.Fatalf("U2 run status = %s, want claimed", r.Status)
		}
	})
	t.Run("claims finish before the revoke commits", func(t *testing.T) {
		f1, f2, r1, r2 := opTwoRecipients(t)
		p1, err1 := f1.claim(t)
		p2, err2 := f2.claim(t)
		if err1 != nil || p1 == nil || p1.RunID != r1.String() || err2 != nil || p2 == nil || p2.RunID != r2.String() {
			t.Fatalf("claims = (U1 delivered=%t %v) (U2 delivered=%t %v), want both delivered", p1 != nil, err1, p2 != nil, err2)
		}
		f1.d.revoke()
		// A delivered claim keeps its authority: the revoke does not touch it.
		for id, f := range map[uuid.UUID]*opClaim{r1: f1, r2: f2} {
			if r := mustRun(t, f.env, id); r.Status != "claimed" || r.HoldReason.Valid {
				t.Fatalf("delivered run %s after the revoke = %s hold=%v, want untouched claimed", id, r.Status, r.HoldReason)
			}
		}
		// U1's NEXT claim is refused. The worker is freed first, as the delivered run ends.
		f1.env.exec(`UPDATE runs SET status = 'completed', worker_id = NULL WHERE id = $1`, r1)
		next := f1.issue(t)
		if p, err := f1.claim(t); err != nil || p != nil {
			t.Fatalf("U1 next Claim = (delivered=%t, %v), want refused", p != nil, err)
		}
		f1.wantParked(t, next, "provider_not_granted")
	})
}

// opAdminDelete is the admin delete's transaction (AdminDeleteSharedProvider): the definition FOR UPDATE
// first, then the selection count, the custody presence read, the keys, the definition.
type opAdminDelete struct {
	tx pgx.Tx
	q  *store.Queries
	id uuid.UUID
}

func beginOpAdminDelete(ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, id uuid.UUID) (*opAdminDelete, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	q := store.New(tx)
	if _, err := q.LockSharedModelProviderForDelete(ctx, id); err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("lock the definition for delete: %w", err)
	}
	return &opAdminDelete{tx: tx, q: q, id: id}, nil
}

// finish runs the rest of the handler's sequence and commits.
func (a *opAdminDelete) finish(ctx context.Context) error {
	defer func() { _ = a.tx.Rollback(ctx) }()
	if n, err := a.q.CountSharedProviderSelections(ctx, a.id); err != nil || n != 0 {
		return fmt.Errorf("selections = %d, err %v: the delete is refused while selected", n, err)
	}
	if _, err := a.q.LockOperatorProviderKeyForWrite(ctx, a.id); err != nil {
		return fmt.Errorf("lock the custody row: %w", err)
	}
	if _, err := a.q.DeleteSharedProviderKeys(ctx, a.id); err != nil {
		return fmt.Errorf("delete the keys: %w", err)
	}
	if n, err := a.q.DeleteSharedModelProvider(ctx, a.id); err != nil || n != 1 {
		return fmt.Errorf("delete the definition: n=%d err=%v", n, err)
	}
	return a.tx.Commit(ctx)
}

func (a *opAdminDelete) abort(ctx context.Context) { _ = a.tx.Rollback(ctx) }

// clearSelections is the precondition the delete handler imposes (ADR-4324 D8): nobody selects the
// definition. The frozen run is kept: runs carry no foreign key to the definition.
func (f *opClaim) clearSelections() {
	f.env.exec(`UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE claude_provider_id = $1`, f.d.op)
}

// TestOperatorFinalDecisionAgainstAdminDeleteLiveDB: the final decision's definition fence is NOWAIT, and the
// admin delete takes the definition FOR UPDATE. (a) The delete holds the row while the finisher decides: 55P03,
// the bounded retry, and once the delete commits the claim refuses as stale with zero deliveries (the frozen
// run is kept). (b) The finisher holds its locks first: the delete waits until the finisher commits, then
// completes.
func TestOperatorFinalDecisionAgainstAdminDeleteLiveDB(t *testing.T) {
	const fence = "-- name: LockOperatorBindingDefinitionForShareNowait"
	t.Run("a: the delete holds the definition first", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		f.clearSelections()
		runID := f.issue(t)
		del, err := beginOpAdminDelete(f.env.ctx, f.env.pool, f.d.op)
		if err != nil {
			t.Fatal(err)
		}
		defer del.abort(f.env.ctx)
		hook := &opHookTracer{prefix: fence, fn: func(err error) {
			if !isLockNotAvailable(err) {
				t.Errorf("the first fence attempt err = %v, want 55P03", err)
			}
			if err := del.finish(f.env.ctx); err != nil {
				t.Errorf("the admin delete: %v", err)
			}
		}}
		f.trace = traceService(t, f.env, f.svc, false, hook)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (delivered=%t, %v), want zero deliveries", p != nil, err)
		}
		var n, failed int
		for _, r := range f.trace.named(fence) {
			n++
			if r.err != nil {
				failed++
			}
		}
		if n != 2 || failed != 1 {
			t.Fatalf("fence attempts = %d (%d failed), want 2 with the first refused", n, failed)
		}
		f.wantParked(t, runID, "provider_binding_stale")
		f.wantBindingUnchanged(t, runID) // the frozen run is kept
		var defs int
		if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*) FROM model_providers WHERE id = $1`, f.d.op).Scan(&defs); err != nil || defs != 0 {
			t.Fatalf("definition rows after the delete = %d (%v), want 0", defs, err)
		}
	})
	t.Run("b: the finisher holds its locks first", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		f.clearSelections()
		runID := f.issue(t)
		var wg sync.WaitGroup
		var delErr error
		hook := &opHookTracer{prefix: fence, fn: func(err error) {
			if err != nil {
				t.Errorf("the finisher's fence err = %v, want it taken", err)
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				del, err := beginOpAdminDelete(f.env.ctx, f.env.pool, f.d.op) // blocks on the finisher's FOR SHARE
				if err != nil {
					delErr = err
					return
				}
				delErr = del.finish(f.env.ctx)
			}()
			waitOpBlocked(t, f.env, "LockSharedModelProviderForDelete")
		}}
		f.trace = traceService(t, f.env, f.svc, false, hook)
		payload, err := f.claim(t)
		if err != nil || payload == nil || payload.RunID != runID.String() {
			t.Fatalf("Claim = (delivered=%t, %v), want delivery: the finisher held the fence first", payload != nil, err)
		}
		wg.Wait()
		if delErr != nil {
			t.Fatalf("the admin delete that waited for the finisher: %v", delErr)
		}
		var defs int
		if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*) FROM model_providers WHERE id = $1`, f.d.op).Scan(&defs); err != nil || defs != 0 {
			t.Fatalf("definition rows after the waiting delete = %d (%v), want 0", defs, err)
		}
		if r := mustRun(t, f.env, runID); r.Status != "claimed" {
			t.Fatalf("delivered run after the delete = %s, want claimed", r.Status)
		}
	})
}

// TestOperatorCollidingIdentityIsStaleLiveDB: the binding is a TAGGED identity (mode plus id), so an id that
// collides with a row of the other credential table never opens it. Each shape refuses at claim as
// provider_binding_stale with zero opens of either table's key.
func TestOperatorCollidingIdentityIsStaleLiveDB(t *testing.T) {
	const perUserSealedReadMarker = "-- name: GetUserSecretCiphertextByID"
	t.Run("operator_key run whose key id is a real user_secrets row of the same user", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		f.env.exec(`UPDATE runs SET model_provider_key_secret_id = $2 WHERE id = $1`, runID, f.key)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (delivered=%t, %v), want zero deliveries", p != nil, err)
		}
		f.wantParked(t, runID, "provider_binding_stale")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("custody key reads = %d, want zero", n)
		}
		if f.trace.anyMentions(perUserSealedReadMarker) {
			t.Fatal("the user_secrets key was opened for an organization binding")
		}
	})
	t.Run("user_key run whose key id is the custody row id", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.run(t)
		f.env.exec(`UPDATE runs SET model_provider_key_secret_id = $2 WHERE id = $1`, runID, f.d.custody)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (delivered=%t, %v), want zero deliveries", p != nil, err)
		}
		f.wantParked(t, runID, "provider_binding_stale")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("custody key reads = %d, want zero", n)
		}
		if f.trace.anyMentions(perUserSealedReadMarker) {
			t.Fatal("a user_secrets key was opened for a colliding custody id")
		}
	})
	t.Run("operator_key binding whose provider is a per-user-key definition", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		runID := f.issue(t)
		f.env.exec(`UPDATE runs SET model_provider_id = $2 WHERE id = $1`, runID, f.provider)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("Claim = (delivered=%t, %v), want zero deliveries", p != nil, err)
		}
		f.wantParked(t, runID, "provider_binding_stale")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("custody key reads = %d, want zero", n)
		}
		if f.trace.anyMentions(perUserSealedReadMarker) {
			t.Fatal("the per-user key was opened for an operator_key binding")
		}
	})
}

// TestOperatorInheritAcceptsAnIntactBindingAndPromotionDecidesByOperatorArmLiveDB: inherited creation
// decides an intact, granted organization binding by the operator arm (PRD #4540 m4) and returns the
// operator-mode source carrying the frozen custody id and key_rev, never through the per-user-key tables; the
// promoter's hold decision (m3c) decides the same binding by the same arm and finds it intact.
func TestOperatorInheritAcceptsAnIntactBindingAndPromotionDecidesByOperatorArmLiveDB(t *testing.T) {
	f := newOpClaim(t)
	f.d.grant()
	run := mustRun(t, f.env, f.issue(t))
	tx, err := f.env.pool.Begin(f.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.env.ctx) }()
	q := store.New(tx)
	got, err := f.svc.inheritProviderBinding(f.env.ctx, tx, q, run)
	if err != nil {
		t.Fatalf("inheritProviderBinding err = %v, want an intact organization binding accepted", err)
	}
	if !got.Operator || got.ProviderID != f.d.op || got.OperatorKeyID != f.d.custody || got.OperatorKeyRev != f.d.custRev || got.KeySecretID != uuid.Nil || got.KeyRev != 0 {
		t.Fatalf("inherited source = %+v, want operator mode provider %s custody %s key_rev %d and no personal key", got, f.d.op, f.d.custody, f.d.custRev)
	}
	if reason, err := f.svc.providerHoldRefusal(f.env.ctx, q, run); err != nil || reason != "" {
		t.Fatalf("providerHoldRefusal = (%q, %v), want an intact binding (empty)", reason, err)
	}
}

// TestOperatorChatStaleClaimGenerationDoesNothingLiveDB: a same-worker reclaim (the never-started sweep
// requeues while keeping affinity, and ClaimChatRun bumps claim_generation) between assembly and the finisher
// leaves the earlier request holding an obsolete claim. Its finisher delivers nothing and neither parks nor
// otherwise touches the newer claim, whether the stale payload is still valid or the grant was revoked, and
// the preliminary-refusal park is fenced to the claim generation it was issued for.
func TestOperatorChatStaleClaimGenerationDoesNothingLiveDB(t *testing.T) {
	setup := func(t *testing.T) (f *opClaim, wkr store.Worker, run store.Run, payload *ChatClaimPayload, runID uuid.UUID) {
		t.Helper()
		f = newOpClaim(t)
		f.d.grant()
		runID = f.chatRun(t)
		wkr = f.worker(t)
		var err error
		run, err = f.svc.claimChatRun(f.env.ctx, wkr, f.chatClaimParams(wkr))
		if err != nil || run.ID != runID {
			t.Fatalf("claimChat = (%v, %v)", run.ID, err)
		}
		payload, err = f.svc.assembleChatClaim(f.env.ctx, wkr, run)
		if err != nil {
			t.Fatal(err)
		}
		return f, wkr, run, payload, runID
	}
	// reclaim is the newer claim: same worker, same status, claim_generation bumped.
	reclaim := func(f *opClaim, runID uuid.UUID) {
		f.env.exec(`UPDATE runs SET claim_generation = claim_generation + 1 WHERE id = $1`, runID)
	}
	wantNewerClaimUntouched := func(t *testing.T, f *opClaim, runID uuid.UUID, staleGen int64) {
		t.Helper()
		r := mustRun(t, f.env, runID)
		if r.Status != "claimed" || r.HoldReason.Valid || r.ClaimGeneration != staleGen+1 {
			t.Fatalf("newer claim: status=%s hold=%v generation=%d, want claimed with no hold at generation %d", r.Status, r.HoldReason, r.ClaimGeneration, staleGen+1)
		}
	}
	t.Run("finisher with a valid stale payload delivers nothing", func(t *testing.T) {
		f, wkr, run, payload, runID := setup(t)
		reclaim(f, runID)
		if got, err := f.svc.finishChatClaim(f.env.ctx, wkr, run, payload); err != nil || got != nil {
			t.Fatalf("finishChatClaim = (%v, %v), want zero deliveries", got != nil, err)
		}
		wantNewerClaimUntouched(t, f, runID, run.ClaimGeneration)
	})
	t.Run("finisher after a revoke does not park the newer claim", func(t *testing.T) {
		f, wkr, run, payload, runID := setup(t)
		f.d.revoke()
		reclaim(f, runID)
		if got, err := f.svc.finishChatClaim(f.env.ctx, wkr, run, payload); err != nil || got != nil {
			t.Fatalf("finishChatClaim = (%v, %v), want zero deliveries", got != nil, err)
		}
		wantNewerClaimUntouched(t, f, runID, run.ClaimGeneration)
	})
	t.Run("preliminary-refusal park does not park the newer claim", func(t *testing.T) {
		f, wkr, run, _, runID := setup(t)
		reclaim(f, runID)
		if err := f.svc.parkChatCredentialDisabled(f.env.ctx, wkr, run, "provider_not_granted"); err != nil {
			t.Fatal(err)
		}
		wantNewerClaimUntouched(t, f, runID, run.ClaimGeneration)
	})
}

// opLaneFix is one terminal-settling lane (judge or job) of an organization-bound run, claimed through its
// real claim path, with a hook seam between assembly and the finisher.
type opLaneFix struct {
	d      *opDef
	runID  uuid.UUID
	env    codexTestEnv
	hook   func(func(*ClaimPayload))
	claim  func() (*ClaimPayload, error)
	unbind func()
}

func newOpLane(t *testing.T, lane string) *opLaneFix {
	t.Helper()
	switch lane {
	case "judge":
		p := newPJFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		judge := p.createdJudge()
		d.bindRun(judge.ID)
		return &opLaneFix{d: d, runID: judge.ID, env: p.env,
			hook: func(fn func(*ClaimPayload)) {
				p.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, pl *ClaimPayload, _ error) { fn(pl) }}
			},
			claim:  func() (*ClaimPayload, error) { return p.svc.Claim(p.env.ctx, p.worker(), nil) },
			unbind: func() { unbindRun(p.env, judge.ID) }}
	default:
		p := newPJobFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		job := p.mustCreate()
		d.bindRun(job.ID)
		w := p.jobWorker(pjobWorkerCaps...)
		return &opLaneFix{d: d, runID: job.ID, env: p.env,
			hook: func(fn func(*ClaimPayload)) {
				p.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, pl *ClaimPayload, _ error) { fn(pl) }}
			},
			claim:  func() (*ClaimPayload, error) { return p.claim(w) },
			unbind: func() { unbindRun(p.env, job.ID) }}
	}
}

// unbindRun makes the run an unbound (vendor) row.
func unbindRun(env codexTestEnv, id uuid.UUID) {
	env.exec(`UPDATE runs SET model_provider_id = NULL, model_provider_revision = NULL, model_provider_key_mode = NULL,
	    model_provider_key_secret_id = NULL, model_provider_key_rev = NULL WHERE id = $1`, id)
}

// wantSettledStale asserts the run failed terminally as provider_binding_stale and was never paused.
func (l *opLaneFix) wantSettledStale(t *testing.T) {
	t.Helper()
	r := mustRun(t, l.env, l.runID)
	if r.Status != "failed" || !strings.Contains(r.FailureReason.String, "provider_binding_stale") || r.HoldReason.Valid {
		t.Fatalf("run %s: status=%s reason=%q hold=%v, want failed with provider_binding_stale and no hold", l.runID, r.Status, r.FailureReason.String, r.HoldReason)
	}
}

// TestOperatorNoBypassJudgeAndJobLanesLiveDB: the judge and job lanes settle through finishRunClaim like the
// issue lane, so each payload shape that would skip the final decision (a binding missing opened facts, a
// mismatched custody id or key_rev, an unexpected binding on an unbound row, a bound row with no payload
// binding) refuses with zero deliveries and a terminal provider_binding_stale settlement.
func TestOperatorNoBypassJudgeAndJobLanesLiveDB(t *testing.T) {
	mutations := map[string]func(b *ClaimProviderBinding, d *opDef){
		"another custody id":         func(b *ClaimProviderBinding, _ *opDef) { b.CustodyID = uuid.New() },
		"another key_rev":            func(b *ClaimProviderBinding, d *opDef) { b.KeyRev = d.custRev + 1 },
		"no key mode":                func(b *ClaimProviderBinding, _ *opDef) { b.KeyMode = "" },
		"every opened fact stripped": func(b *ClaimProviderBinding, _ *opDef) { b.KeyMode, b.CustodyID, b.KeyRev = "", uuid.Nil, 0 },
	}
	for _, lane := range []string{"judge", "job"} {
		for name, mutate := range mutations {
			t.Run(lane+"/"+name, func(t *testing.T) {
				l := newOpLane(t, lane)
				ran := 0
				l.hook(func(p *ClaimPayload) {
					ran++
					if p == nil || p.Secrets.Provider == nil {
						t.Errorf("assembly delivered no organization binding to mutate")
						return
					}
					mutate(p.Secrets.Provider, l.d)
				})
				if p, err := l.claim(); err != nil || p != nil {
					t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
				}
				if ran != 1 {
					t.Fatalf("the hook ran %d times", ran)
				}
				l.wantSettledStale(t)
			})
		}
		t.Run(lane+"/a bound row whose payload carries no binding", func(t *testing.T) {
			l := newOpLane(t, lane)
			l.hook(func(p *ClaimPayload) { p.Secrets.Provider = nil })
			if p, err := l.claim(); err != nil || p != nil {
				t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
			}
			l.wantSettledStale(t)
		})
		t.Run(lane+"/an unexpected binding on an unbound row", func(t *testing.T) {
			l := newOpLane(t, lane)
			l.unbind()
			l.hook(func(p *ClaimPayload) {
				if p == nil {
					t.Errorf("assembly delivered no payload")
					return
				}
				p.Secrets.Provider = &ClaimProviderBinding{ProviderID: l.d.op.String(), Revision: 1, Engine: "claude", Credential: "smuggled",
					KeyMode: providerKeyModeOperator, CustodyID: l.d.custody, KeyRev: l.d.custRev}
			})
			if p, err := l.claim(); err != nil || p != nil {
				t.Fatalf("Claim = (%v, %v), want zero deliveries", p != nil, err)
			}
			l.wantSettledStale(t)
		})
	}
}

// TestOperatorFailureBeforeFinishCommitLeavesOnlyTheClaimLiveDB: an error injected inside the finisher after
// its write (the park of a revoked grant, or a delivery's last statement) and before its commit rolls the
// finisher back whole. Only the step-1 claimed row survives: nothing is delivered, nothing settles, and no
// hold or failure is recorded.
func TestOperatorFailureBeforeFinishCommitLeavesOnlyTheClaimLiveDB(t *testing.T) {
	boom := errors.New("injected failure before the finisher commit")
	for _, c := range []struct {
		name   string
		revoke bool
	}{{"settlement write", true}, {"delivery", false}} {
		t.Run(c.name, func(t *testing.T) {
			f := newOpClaim(t)
			f.d.grant()
			runID := f.issue(t)
			ran := 0
			f.svc.claimHooks = &claimTestHooks{
				afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) {
					if c.revoke {
						f.d.revoke()
					}
				},
				beforeFinishCommit: func(context.Context) error { ran++; return boom },
			}
			p, err := f.claim(t)
			if !errors.Is(err, boom) || p != nil {
				t.Fatalf("Claim = (%v, %v), want zero deliveries and the injected error", p != nil, err)
			}
			if ran != 1 {
				t.Fatalf("the injected failure ran %d times", ran)
			}
			r := mustRun(t, f.env, runID)
			if r.Status != "claimed" || r.HoldReason.Valid || r.FailureReason.Valid || r.FailOrigin.Valid || r.ClaimReleasedAt.Valid {
				t.Fatalf("run %s: status=%s hold=%v failure=%v released=%v, want only the step-1 claimed row", runID, r.Status, r.HoldReason, r.FailureReason, r.ClaimReleasedAt)
			}
			f.wantBindingUnchanged(t, runID)
		})
	}
}
