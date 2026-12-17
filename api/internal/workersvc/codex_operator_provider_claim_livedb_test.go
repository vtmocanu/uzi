package workersvc

import (
	"encoding/binary"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_provider_claim_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the claim of an
// organization-funded Codex run through the actual creation and claim paths, for every run kind that freezes
// the owner's Codex source (issue, task, prompt, self_improve, ci_fix) and every kind that inherits a binding
// (mr_rework, task review, then-fix), for a named grant and for all-users alone. The Codex twins of
// operator_provider_claim_livedb_test.go: a delivered claim carries the organization key as the provider
// credential through exactly one sealed-key read and no fallback, a custody id is never read as a
// user_secrets row, a binding whose definition belongs to the other engine is stale, an ungranted owner is
// refused at the freeze (not_granted, never provider_missing) and parked at the claim, and a revoke is
// honoured up to the final decision and not after delivery. Skipped unless UZI_TEST_DATABASE_URL points at a
// throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name ends LiveDB.

const (
	codexAdmitNamed    = "named grant"
	codexAdmitAllUsers = "all-users"
)

// codexAdmissions are the two ways an owner is admitted to an organization-funded definition. Every positive
// case runs for both.
var codexAdmissions = []string{codexAdmitNamed, codexAdmitAllUsers}

// admit admits d's owner by the named grant or through all-users alone.
func (d *opDef) admit(admission string) {
	d.t.Helper()
	switch admission {
	case codexAdmitNamed:
		d.grant()
	case codexAdmitAllUsers:
		d.setAllUsers(true)
	default:
		d.t.Fatalf("unknown admission %q", admission)
	}
}

// unadmit removes exactly the authority admit gave.
func (d *opDef) unadmit(admission string) {
	d.t.Helper()
	switch admission {
	case codexAdmitNamed:
		d.revoke()
	case codexAdmitAllUsers:
		d.setAllUsers(false)
	default:
		d.t.Fatalf("unknown admission %q", admission)
	}
}

// newCodexKindFix is the fixture of the per-kind tests: the owner selects an organization-funded Codex
// definition and is admitted to it by `admission`, the worker carries the Codex provider set and
// codex_provider_operator_v1, a native credential a vendor fallback could use is present, and the service
// has the forge fake the issue creation path reads.
func newCodexKindFix(t *testing.T, admission string) *opClaim {
	t.Helper()
	f := newOpClaimFor(t, harnessCodex)
	f.svc.SetForges(originDriftForges{f: &originDriftForge{}})
	f.d.admit(admission)
	return f
}

// freshIID is an issue iid no other fixture uses.
func freshIID() int64 {
	id := uuid.New()
	return 1_000_000 + int64(binary.BigEndian.Uint32(id[:4])>>1)
}

// codexOpFresh is one run kind created through its production path from the owner's CURRENT Codex source: a
// fresh freeze, never a successor.
type codexOpFresh struct {
	kind   string
	create func(t *testing.T, f *opClaim) (store.Run, error)
}

func codexOpFreshKinds() []codexOpFresh {
	return []codexOpFresh{
		{runkind.Issue, func(t *testing.T, f *opClaim) (store.Run, error) {
			iid := freshIID()
			seedEligibleIssue(t, f.env, f.repoID, iid)
			return f.svc.CreateRun(f.env.ctx, f.userID, f.repoID, iid, "codex organization issue", nil, nil, false, nil, nil, nil, nil, nil, nil)
		}},
		{runkind.Task, func(t *testing.T, f *opClaim) (store.Run, error) {
			created, err := f.svc.CreateTaskRun(f.env.ctx, f.userID, f.repoID, "codex organization task", "main", false, false, false, false, nil)
			if err != nil {
				return created, err
			}
			return f.svc.DispatchTaskRun(f.env.ctx, f.userID, created.ID)
		}},
		{runkind.Prompt, func(t *testing.T, f *opClaim) (store.Run, error) {
			schedID := seedPromptScheduleRow(t, f.env, f.userID, f.repoID)
			return f.svc.CreatePromptRun(f.env.ctx, f.userID, f.repoID, schedID, "codex organization prompt", "do the thing", false, false, nil, nil, false, nil, nil, "")
		}},
		{runkind.SelfImprove, func(t *testing.T, f *opClaim) (store.Run, error) {
			return f.svc.CreateSelfImproveRun(f.env.ctx, f.userID, f.repoID, freshIID(), "codex organization self-improve", "d", nil, nil, false, nil)
		}},
		{runkind.CIFix, func(t *testing.T, f *opClaim) (store.Run, error) {
			// The owner's current source, never a successor: no source run is named, and the ref has no recorded
			// pull request, so the create needs no forge answer (the binding resolves unbound).
			return f.svc.CreateCIFixRun(f.env.ctx, f.userID, f.repoID, "codex-organization-cifix-"+uuid.NewString(), "Fix CI", "desc", sampleSnapshot(), nil)
		}},
	}
}

// codexOpInheritKinds are the run kinds that INHERIT the source run's binding (inheritProviderBinding) and so
// never read the owner's current source.
type codexOpInherit struct {
	kind   string
	create func(t *testing.T, f *opClaim, src store.Run) (store.Run, error)
}

func codexOpInheritKinds() []codexOpInherit {
	return []codexOpInherit{
		{runkind.MRRework, func(t *testing.T, f *opClaim, src store.Run) (store.Run, error) {
			return f.svc.CreateAutoMRReworkRun(f.env.ctx, f.userID, f.repoID, "codex-organization-rework-"+uuid.NewString(), 7000+freshIID()%1000, src.ID, "Rework", "desc", nil)
		}},
		{"task review", func(t *testing.T, f *opClaim, src store.Run) (store.Run, error) {
			return f.svc.CreateTaskReviewRun(f.env.ctx, f.userID, f.repoID, src.ID, src.Branch.String, "main", HarnessCodex)
		}},
		{"then-fix", func(t *testing.T, f *opClaim, src store.Run) (store.Run, error) {
			return f.svc.CreateThenFixRun(f.env.ctx, f.userID, f.repoID, src.ID, src.Branch.String, "main", "findings to fix", pgtype.Int4{}, pgtype.Int4{}, HarnessCodex)
		}},
	}
}

// codexFreshKind is the fresh kind of that name.
func codexFreshKind(t *testing.T, kind string) codexOpFresh {
	t.Helper()
	for _, k := range codexOpFreshKinds() {
		if k.kind == kind {
			return k
		}
	}
	t.Fatalf("no fresh kind %q", kind)
	return codexOpFresh{}
}

// codexInheritKind is the inheriting kind of that name.
func codexInheritKind(t *testing.T, kind string) codexOpInherit {
	t.Helper()
	for _, k := range codexOpInheritKinds() {
		if k.kind == kind {
			return k
		}
	}
	t.Fatalf("no inheriting kind %q", kind)
	return codexOpInherit{}
}

// inheritSource creates the organization-funded Codex task a successor inherits from (through the real freeze)
// and ends it, so it is not claimable and the successor is the only queued run of the owner.
func (f *opClaim) inheritSource(t *testing.T) store.Run {
	t.Helper()
	src := f.codexTask(t)
	f.wantCodexOperatorBound(t, src)
	f.env.exec(`UPDATE runs SET status = 'completed', finished_at = now() WHERE id = $1`, src.ID)
	return mustRun(t, f.env, src.ID)
}

// wantCodexClaimDelivers claims on the fixture's worker and asserts the delivery of runID: the claim is that
// run's, its provider credential is the organization key (a plaintext only the custody row holds), it came
// through exactly one sealed-key read and no per-user-key or vendor fallback, and the run row is claimed,
// still bound operator_key to the frozen custody row and key_rev, with no vendor credential.
func (f *opClaim) wantCodexClaimDelivers(t *testing.T, runID uuid.UUID) *ClaimPayload {
	t.Helper()
	payload, err := f.claim(t)
	if err != nil || payload == nil || payload.RunID != runID.String() {
		t.Fatalf("claim = (delivered %t, %v), want the organization-funded Codex run %s", payload != nil, err, runID)
	}
	wantCodexOrgBinding(t, payload, f.d)
	if payload.Secrets.Provider.Credential != f.d.plain {
		t.Fatal("claim.secrets.provider.credential is not the organization key")
	}
	if n := sinkReads(f.trace); n != 1 {
		t.Fatalf("sealed-key reads = %d, want exactly one open", n)
	}
	wantNoFallback(t, f.trace)
	claimed := mustRun(t, f.env, runID)
	if claimed.Status != "claimed" {
		t.Fatalf("status = %s, want claimed", claimed.Status)
	}
	f.wantNoVendorWrites(t, claimed)
	f.wantCodexOperatorBound(t, claimed)
	return payload
}

// TestCodexOperatorFreshKindsFreezeAndClaimLiveDB: every run kind that freezes the owner's current Codex
// source (issue, task, prompt, self_improve, ci_fix, each through its production create path) binds the
// organization-funded definition's custody identity with no vendor credential, and its claim on a worker with
// codex_provider_operator_v1 delivers the organization key, for a named grant and for all-users alone.
func TestCodexOperatorFreshKindsFreezeAndClaimLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		for _, k := range codexOpFreshKinds() {
			t.Run(admission+"/"+k.kind, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				created, err := k.create(t, f)
				if err != nil {
					t.Fatalf("create a %s run on a granted Codex organization source: %v", k.kind, err)
				}
				run := mustRun(t, f.env, created.ID)
				if run.Kind != k.kind {
					t.Fatalf("created kind = %q, want %q", run.Kind, k.kind)
				}
				f.wantCodexOperatorBound(t, run)
				f.wantCodexClaimDelivers(t, run.ID)
			})
		}
	}
}

// TestCodexOperatorInheritingKindsClaimLiveDB: a successor of an organization-funded Codex run (mr_rework, a
// task review, a then-fix) copies the source's binding through inheritProviderBinding and its claim delivers
// the organization key through one sealed-key read, for a named grant and for all-users alone.
func TestCodexOperatorInheritingKindsClaimLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		for _, k := range codexOpInheritKinds() {
			t.Run(admission+"/"+k.kind, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				src := f.inheritSource(t)
				created, err := k.create(t, f, src)
				if err != nil {
					t.Fatalf("create a %s successor of a granted Codex organization run: %v", k.kind, err)
				}
				successor := mustRun(t, f.env, created.ID)
				f.wantCodexOperatorBound(t, successor)
				if bindingOfRun(successor) != bindingOfRun(src) {
					t.Fatalf("successor binding %+v != source %+v", bindingOfRun(successor), bindingOfRun(src))
				}
				f.wantCodexClaimDelivers(t, successor.ID)
			})
		}
	}
}

// TestCodexOperatorUngrantedFreshKindsAreRefusedNotGrantedLiveDB: the owner's seeded Codex selection is an
// organization-funded definition the owner is NOT admitted to. Every fresh kind is refused at the freeze as
// provider_source_unusable (not_granted), never provider_missing and never a vendor fallback (a native Codex
// credential is present), and inserts no run.
func TestCodexOperatorUngrantedFreshKindsAreRefusedNotGrantedLiveDB(t *testing.T) {
	for _, k := range codexOpFreshKinds() {
		t.Run(k.kind, func(t *testing.T) {
			f := newOpClaimFor(t, harnessCodex)
			f.svc.SetForges(originDriftForges{f: &originDriftForge{}})
			before := f.env.countRunsForUser(t, f.userID)
			_, err := k.create(t, f)
			if !isUnusable(err, SourceUnusableNotGranted) {
				t.Fatalf("create a %s run on an ungranted Codex organization source err = %v, want provider_source_unusable (not_granted)", k.kind, err)
			}
			if f.env.countRunsForUser(t, f.userID) != before {
				t.Fatal("a refused creation inserted a run")
			}
		})
	}
}

// TestCodexOperatorUngrantedBindingParksNotGrantedLiveDB: a run seeded bound to an organization-funded Codex
// definition its owner is not admitted to never opens the sealed key and parks as provider_not_granted, and
// a grant held by ANOTHER user of the definition does not admit it.
func TestCodexOperatorUngrantedBindingParksNotGrantedLiveDB(t *testing.T) {
	f := newOpClaimFor(t, harnessCodex)
	other := newOpClaimFor(t, harnessCodex)
	d2 := *f.d
	d2.userID = other.userID
	d2.grant() // another user holds a named grant of the same definition
	runID := f.issue(t)
	if p, err := f.claim(t); err != nil || p != nil {
		t.Fatalf("claim = (delivered %t, %v), want an idle claim", p != nil, err)
	}
	r := f.wantParked(t, runID, "provider_not_granted")
	if !r.ClaimReleasedAt.Valid {
		t.Fatal("the park must release the claim")
	}
	if n := sinkReads(f.trace); n != 0 {
		t.Fatalf("sealed-key reads = %d, want zero opens on a denial", n)
	}
	wantNoFallback(t, f.trace)
	f.d.wantBound(runID, f.d.custody, f.d.custRev)
}

// seedPersonalCodexProvider seeds a per-user-key Codex definition of the owner (revision 1 at pvBase) with its
// own enabled key, without selecting it.
func seedPersonalCodexProvider(t *testing.T, env codexTestEnv, userID uuid.UUID) (provider, key uuid.UUID) {
	t.Helper()
	p, err := env.q.InsertModelProvider(env.ctx, store.InsertModelProviderParams{OwnerUserID: userID, Name: "codex-personal-" + uuid.NewString()[:8], Engine: harnessCodex})
	if err != nil {
		t.Fatalf("insert the personal Codex provider: %v", err)
	}
	if err := env.q.InsertModelProviderRevision(env.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "openai_responses", BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(codexOperatorModelMap),
	}); err != nil {
		t.Fatalf("insert the personal Codex revision: %v", err)
	}
	sealed, err := env.box.Seal([]byte("personal-key-" + uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	k, err := env.q.InsertProviderKeySecret(env.ctx, store.InsertProviderKeySecretParams{
		UserID: userID, Label: p.ID.String(), Ciphertext: sealed, SealedWith: "master", ProviderID: pgtype.UUID{Bytes: p.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("insert the personal Codex key: %v", err)
	}
	return p.ID, k.ID
}

// TestCodexOperatorCustodyIdIsNeverReadAsUserSecretLiveDB is the Codex twin of
// TestOperatorCollidingIdentityIsStaleLiveDB. The binding is a TAGGED identity (mode plus id), so an id that
// collides with a row of the other credential table never opens it. A decoy personal key (a user_secrets row)
// whose id EQUALS the custody row id sits beside the organization key: the claim delivers the organization
// key, never the decoy, and the statement trace never names the per-user sealed read. The three mismatched
// shapes each refuse as provider_binding_stale with zero opens of either table's key.
func TestCodexOperatorCustodyIdIsNeverReadAsUserSecretLiveDB(t *testing.T) {
	const perUserSealedReadMarker = "-- name: GetUserSecretCiphertextByID"
	// seedDecoy inserts a personal Codex key row with the given id and returns its plaintext.
	seedDecoy := func(t *testing.T, f *opClaim, id uuid.UUID) string {
		t.Helper()
		plain := "decoy-personal-key-" + uuid.NewString()
		sealed, err := f.env.box.Seal([]byte(plain))
		if err != nil {
			t.Fatal(err)
		}
		f.env.exec(`INSERT INTO user_secrets (id, user_id, kind, label, ciphertext, sealed_with)
		    VALUES ($1, $2, 'openai_api_key', $3, $4, 'master')`, id, f.userID, "decoy-"+id.String()[:8], sealed)
		return plain
	}
	t.Run("a decoy personal key with the custody id is never opened: the organization key is delivered", func(t *testing.T) {
		for _, admission := range codexAdmissions {
			t.Run(admission, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				decoy := seedDecoy(t, f, f.d.custody)
				created, err := f.codexTaskErr(t)
				if err != nil {
					t.Fatal(err)
				}
				payload := f.wantCodexClaimDelivers(t, created.ID)
				if payload.Secrets.Provider.Credential == decoy {
					t.Fatal("the claim delivered the decoy personal key")
				}
				if f.trace.anyMentions(perUserSealedReadMarker) {
					t.Fatal("the custody id was read as a user_secrets row")
				}
			})
		}
	})
	t.Run("operator_key run whose key id is a real user_secrets row of the same user", func(t *testing.T) {
		f := newCodexKindFix(t, codexAdmitNamed)
		decoyID := uuid.New()
		seedDecoy(t, f, decoyID)
		runID := f.issue(t)
		f.env.exec(`UPDATE runs SET model_provider_key_secret_id = $2 WHERE id = $1`, runID, decoyID)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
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
		f := newCodexKindFix(t, codexAdmitNamed)
		personal, _ := seedPersonalCodexProvider(t, f.env, f.userID)
		runID := f.issue(t)
		f.env.exec(`UPDATE runs SET model_provider_id = $2, model_provider_key_mode = 'user_key', model_provider_key_secret_id = $3, model_provider_key_rev = 1 WHERE id = $1`,
			runID, personal, f.d.custody)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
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
		f := newCodexKindFix(t, codexAdmitNamed)
		personal, _ := seedPersonalCodexProvider(t, f.env, f.userID)
		runID := f.issue(t)
		f.env.exec(`UPDATE runs SET model_provider_id = $2 WHERE id = $1`, runID, personal)
		if p, err := f.claim(t); err != nil || p != nil {
			t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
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

// codexTaskErr is codexTask that reports the creation error instead of failing the test.
func (f *opClaim) codexTaskErr(t *testing.T) (store.Run, error) {
	t.Helper()
	created, err := f.svc.CreateTaskRun(f.env.ctx, f.userID, f.repoID, "codex organization task", "main", false, false, false, false, nil)
	if err != nil {
		return created, err
	}
	return f.svc.DispatchTaskRun(f.env.ctx, f.userID, created.ID)
}

// TestCodexOperatorCrossEngineBindingIsStaleLiveDB: a Codex run bound to a Claude organization-funded
// definition, and a Claude run bound to a Codex one, are refused provider_binding_stale at the claim with
// zero sealed-key reads, even with BOTH definitions granted to the owner and the worker able to carry both
// engines: a key of one engine is never delivered to a run of the other. The same-engine control, claimed first
// on the same fixture, is delivered. Here the refusal is both the engine comparison and the profile check, since
// the database refuses a revision whose protocol is not its engine's (model_provider_revisions_protocol_check);
// the engine comparison alone, over a profile valid for the run's own engine, is pinned without a database in
// TestOperatorIdentityIsStaleOnAnEngineMismatch.
func TestCodexOperatorCrossEngineBindingIsStaleLiveDB(t *testing.T) {
	cases := []struct{ name, runHarness, defEngine string }{
		{"a Codex run over a Claude definition", harnessCodex, harnessClaude},
		{"a Claude run over a Codex definition", harnessClaude, harnessCodex},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newOpClaimFor(t, harnessCodex)
			f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, f.workerID, []string{capability.ClaudeProviderV1})
			claude := newOpDefFor(t, f.env, f.userID, harnessClaude)
			claude.grant()
			f.d.grant()
			def := f.d
			if c.defEngine == harnessClaude {
				def = claude
			}
			// The control: a Codex run over the Codex definition is delivered through its one open.
			control := f.issue(t)
			f.wantCodexClaimDelivers(t, control)
			f.env.exec(`UPDATE runs SET status = 'completed', worker_id = NULL WHERE id = $1`, control)

			runID := f.issueOf(t, c.runHarness, def)
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
			}
			f.wantParked(t, runID, "provider_binding_stale")
			if n := sinkReads(f.trace); n != 1 {
				t.Fatalf("sealed-key reads = %d, want only the control's one open (zero for the cross-engine run)", n)
			}
			def.wantBound(runID, def.custody, def.custRev)
		})
	}
}

// TestCodexOperatorRevocationTimingLiveDB: a revoke (the named grant deleted, or all-users switched off) of a
// run created through the production freeze. Before assembly: no open and the run parks provider_not_granted.
// After the open and before the final decision: exactly one open, nothing delivered, the same park. After
// delivery: the delivered claim keeps its key and the run keeps its claim; nothing is retracted.
func TestCodexOperatorRevocationTimingLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission+"/before assembly", func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			run := f.codexTask(t)
			f.d.unadmit(admission)
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("claim = (delivered %t, %v), want an idle claim", p != nil, err)
			}
			f.wantParked(t, run.ID, "provider_not_granted")
			if n := sinkReads(f.trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens", n)
			}
			wantNoFallback(t, f.trace)
			f.wantCodexOperatorBound(t, mustRun(t, f.env, run.ID))
		})
		t.Run(admission+"/after the open, before the final fence", func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			run := f.codexTask(t)
			ran := 0
			f.afterAssembly(func() { ran++; f.d.unadmit(admission) })
			if p, err := f.claim(t); err != nil || p != nil {
				t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
			}
			if ran != 1 {
				t.Fatalf("the revoke hook ran %d times, want once (between assembly and the finisher)", ran)
			}
			f.wantParked(t, run.ID, "provider_not_granted")
			if n := sinkReads(f.trace); n != 1 {
				t.Fatalf("sealed-key reads = %d, want the one open assembly made", n)
			}
			f.wantCodexOperatorBound(t, mustRun(t, f.env, run.ID))
		})
		t.Run(admission+"/after delivery", func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			run := f.codexTask(t)
			payload := f.wantCodexClaimDelivers(t, run.ID)
			f.d.unadmit(admission)
			// Nothing is retracted: the delivered claim still holds the key, and the run keeps its claim.
			if payload.Secrets.Provider == nil || payload.Secrets.Provider.Credential != f.d.plain {
				t.Fatal("the delivered claim lost its key")
			}
			r := mustRun(t, f.env, run.ID)
			if r.Status != "claimed" || r.HoldReason.Valid || r.FailureReason.Valid || r.ClaimReleasedAt.Valid {
				t.Fatalf("run after the revoke: status=%s hold=%v failure=%v released=%v, want the untouched claim", r.Status, r.HoldReason, r.FailureReason, r.ClaimReleasedAt)
			}
			f.wantCodexOperatorBound(t, r)
			if n := sinkReads(f.trace); n != 1 {
				t.Fatalf("sealed-key reads = %d, want the delivery's one open and no other", n)
			}
		})
	}
}
