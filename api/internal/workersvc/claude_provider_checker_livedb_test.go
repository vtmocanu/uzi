package workersvc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// claude_provider_checker_livedb_test.go is PRD #4322 M2 against a real Postgres: a Codex lead's Claude
// plan and code checker (the pairs XV/CP, XP/CP and XP/CV) end to end through the real submit path and
// the real claim path. The fixture is a Codex lead running on the contention fixture's worker, whose owner
// also holds a vendor Anthropic token and a vendor Codex credential, so an unintended vendor fallback
// would succeed and fail the test. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres;
// run via ./e2e/run-store-it.sh. Every test name ends LiveDB.

// cpcLeadModel is the vendor Codex lead's requested model. It resolves to no entry of any Claude provider
// map these tests use, so the same-model guard reads the pair as independent. Only a vendor lead reports it:
// it is a slot KEY of smLiveCodexMap, and a provider-bound Codex lead reports a TARGET of its frozen map
// (cpcProviderLeadTarget), so the same value read from a provider-bound lead is unresolved (PRD #4322 D24).
const cpcLeadModel = "gpt-6-sol"

// cpcProviderLeadTarget is what a Codex lead stamped by cpcStampCodexLead reports: the target of
// smLiveCodexMap's gpt-6-sol slot. It is no target of the Claude checker's pvDefaultMap, so the pair reads
// as independent.
const cpcProviderLeadTarget = "gw-gpt-6-sol"

// cpcProviderCaps are the worker capabilities a provider-bound Claude checker needs on top of the
// cross-check fixture's own (the fixture already advertises the plan and code checker protocol).
var cpcProviderCaps = []string{capability.ClaudeProviderV1, capability.ClaudeProviderCheckerV1}

// newCPCBase builds the fixture for one stage: the fixture's lead is converted to a Codex lead on the
// fixture worker, which also advertises the Codex-lead protocol, and no checker child exists yet.
func newCPCBase(t *testing.T, stage string) *smLive {
	t.Helper()
	var f crossCheckContentionFixture
	if stage == "code" {
		f = codeFixture(t)
	} else {
		f = laneFixture(t)
		f.env.exec("DELETE FROM cross_checks WHERE lead_run_id=$1", f.lead)
		f.env.exec("DELETE FROM runs WHERE id=$1", f.runID)
		f.env.exec("UPDATE user_secrets SET is_default=true WHERE id=$1", f.aliasID)
		f.env.exec("UPDATE runs SET worker_id=$2 WHERE id=$1", f.lead, f.workerID)
	}
	f.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
	f.env.exec(`UPDATE runs SET harness='codex' WHERE id=$1`, f.lead)
	f.env.exec(`UPDATE workers SET protocol_capabilities = array_cat(protocol_capabilities, $2) WHERE id = $1`, f.workerID,
		[]string{capability.CrossCheckCodexLeadV1, capability.CrossCheckPinsV1})
	return &smLive{crossCheckContentionFixture: f, t: t, stage: stage}
}

// cpcCaps adds and removes protocol capabilities on the fixture worker (a capability already present is
// not duplicated).
func (s *smLive) cpcCaps(add []string, remove ...string) {
	s.t.Helper()
	var caps []string
	for _, c := range wkrRow(s.t, s.env, s.workerID).ProtocolCapabilities {
		if !slices.Contains(remove, c) {
			caps = append(caps, c)
		}
	}
	for _, c := range add {
		if !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	s.env.exec(`UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, s.workerID, caps)
}

// cpcLeadRow inserts the Codex lead's reported config for the check's generation (1) and this stage's
// phase, so the same-model guard can read it when either side is provider-bound.
func (s *smLive) cpcLeadRow(requested string) {
	s.t.Helper()
	s.cpcLeadRowAt(1, s.phase(), requested)
}

// cpcLeadRowAt inserts the Codex lead's reported config for an explicit generation and phase. A Codex row
// always carries a model (run_lead_configs_requested_model_check refuses a NULL one and
// run_lead_configs_requested_model_length_check an empty one), so a lead that reported nothing is a missing
// row, which a test models by inserting none.
func (s *smLive) cpcLeadRowAt(generation int64, phase, requested string) {
	s.t.Helper()
	s.env.exec(`INSERT INTO run_lead_configs (run_id, claim_generation, phase, phase_entry, seq, harness,
		requested_model, requested_model_source, requested_effort_mode, requested_effort_source)
		VALUES ($1,$2,$3,1,1,'codex',$4,'builtin','runtime_default','builtin')`, s.lead, generation, phase, requested)
}

// cpcSelectClaude seeds a personal Claude provider whose key is really sealed (a claim can open it) and
// selects it as the owner's Claude source.
func (s *smLive) cpcSelectClaude() (provider, key uuid.UUID, plain string) {
	s.t.Helper()
	plain = "cpc-gw-key-" + uuid.NewString()
	provider, key = seedPersonalSealed(s.t, s.env, s.userID, plain)
	s.selectClaudeSource(s.t, provider)
	return provider, key, plain
}

// cpcStampCodexLead makes the Codex lead provider-bound on a fresh Codex provider (revision 1 at pvBase).
func (s *smLive) cpcStampCodexLead() {
	s.t.Helper()
	s.cpcStampCodexLeadAt(smLiveCodexMap, 1)
}

// cpcStampCodexLeadAt makes the Codex lead provider-bound on a fresh Codex provider whose revision 1
// (at pvBase) carries modelMap, with the lead's binding frozen at revision, which need not exist.
func (s *smLive) cpcStampCodexLeadAt(modelMap string, revision int32) {
	s.t.Helper()
	p, err := s.env.q.InsertModelProvider(s.env.ctx, store.InsertModelProviderParams{OwnerUserID: s.userID, Name: "cpc-codex-" + uuid.NewString()[:8], Engine: harnessCodex})
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.env.q.InsertModelProviderRevision(s.env.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "openai_responses", BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(modelMap)}); err != nil {
		s.t.Fatal(err)
	}
	sealed, err := s.env.box.Seal([]byte("cpc-codex-lead-key-" + uuid.NewString()))
	if err != nil {
		s.t.Fatal(err)
	}
	k, err := s.env.q.InsertProviderKeySecret(s.env.ctx, store.InsertProviderKeySecretParams{
		UserID: s.userID, Label: p.ID.String(), Ciphertext: sealed, SealedWith: "master", ProviderID: pgtype.UUID{Bytes: p.ID, Valid: true}})
	if err != nil {
		s.t.Fatal(err)
	}
	s.stamp(s.lead, p.ID, revision, k.ID)
}

// cpcSubmit creates the checker through the real SubmitPlanCrossCheck / SubmitCodeCrossCheck, at the
// lead's first claim generation.
func (s *smLive) cpcSubmit() (store.CrossCheck, error) {
	s.t.Helper()
	return s.cpcSubmitAt(1)
}

// cpcSubmitAt is cpcSubmit for the lead's claim generation (the lead's runs.claim_generation must match).
func (s *smLive) cpcSubmitAt(generation int64) (store.CrossCheck, error) {
	s.t.Helper()
	w := wkrRow(s.t, s.env, s.workerID)
	if s.stage == "code" {
		return s.svc.SubmitCodeCrossCheck(s.env.ctx, w, s.lead, generation, strings.Repeat("a", 40), strings.Repeat("b", 40))
	}
	return s.svc.SubmitPlanCrossCheck(s.env.ctx, w, s.lead, generation, s.candidate)
}

// cpcWantChild asserts the creation made a Claude child, records it as the fixture's child and returns its row.
func (s *smLive) cpcWantChild(cc store.CrossCheck, err error) store.Run {
	s.t.Helper()
	if err != nil || !cc.CheckerRunID.Valid || cc.CheckerHarness.String != "claude" {
		s.t.Fatalf("submit %s checker: checker=%v harness=%q err=%v, want a Claude child", s.stage, cc.CheckerRunID.Valid, cc.CheckerHarness.String, err)
	}
	s.child = uuid.UUID(cc.CheckerRunID.Bytes)
	s.runID = s.child
	return mustRun(s.t, s.env, s.child)
}

// cpcWantProviderBinding asserts the child's five binding columns are the user-key binding of (provider,
// key) at revision 1 and that it holds no vendor credential.
func (s *smLive) cpcWantProviderBinding(child store.Run, provider, key uuid.UUID) {
	s.t.Helper()
	want := bindingParams{
		ProviderID: pgtype.UUID{Bytes: provider, Valid: true}, Revision: pgtype.Int4{Int32: 1, Valid: true},
		KeyMode: pgtype.Text{String: "user_key", Valid: true}, KeySecret: pgtype.UUID{Bytes: key, Valid: true},
		KeyRev: pgtype.Int8{Int64: s.keyRev(key), Valid: true},
	}
	if child.Kind != "cross_check" || child.Harness != "claude" || bindingOfRun(child) != want ||
		child.AnthropicSecretID.Valid || child.CodexSecretID.Valid || child.CodexAuthMode.Valid || child.CredentialOverrideSecretID.Valid {
		s.t.Fatalf("child = kind %s harness %s binding %+v anthropic=%v codex=%v, want a claude provider child bound to %+v with no vendor credential",
			child.Kind, child.Harness, bindingOfRun(child), child.AnthropicSecretID, child.CodexSecretID, want)
	}
}

// cpcWantVendorClaude asserts the child is an unbound vendor Claude checker: all five binding columns NULL.
func (s *smLive) cpcWantVendorClaude(child store.Run) {
	s.t.Helper()
	if child.Kind != "cross_check" || child.Harness != "claude" || bindingOfRun(child) != (bindingParams{}) {
		s.t.Fatalf("child = kind %s harness %s binding %+v, want an unbound vendor Claude checker", child.Kind, child.Harness, bindingOfRun(child))
	}
}

// cpcWantDelivered asserts the claim delivered this Claude checker with exactly one credential family:
// the provider binding alone, or (vendor) the Anthropic token alone.
func (s *smLive) cpcWantDelivered(p *ClaimPayload, provider bool) {
	s.t.Helper()
	if p == nil || p.RunID != s.child.String() || p.CrossCheck == nil || p.CrossCheck.Stage != s.stage {
		s.t.Fatalf("Claude checker %s not delivered: %+v", s.child, p)
	}
	if provider && (p.Secrets.Provider == nil || p.Secrets.Provider.Engine != harnessClaude || p.Secrets.Codex != nil || p.Secrets.AnthropicOAuthToken != "") {
		s.t.Fatalf("provider Claude checker secrets: provider=%v codex=%v anthropic token set=%v, want only a claude provider binding",
			p.Secrets.Provider != nil, p.Secrets.Codex != nil, p.Secrets.AnthropicOAuthToken != "")
	}
	if !provider && (p.Secrets.Provider != nil || p.Secrets.Codex != nil || p.Secrets.AnthropicOAuthToken == "") {
		s.t.Fatalf("vendor Claude checker secrets: provider=%v codex=%v anthropic token set=%v, want only the Anthropic token",
			p.Secrets.Provider != nil, p.Secrets.Codex != nil, p.Secrets.AnthropicOAuthToken != "")
	}
	if got := mustRun(s.t, s.env, s.child); got.Status != "claimed" {
		s.t.Fatalf("child status = %s, want claimed", got.Status)
	}
}

// cpcWantNoChild asserts the stage's unavailable sink: no checker child, and no run left behind.
func (s *smLive) cpcWantNoChild(cc store.CrossCheck, err error, runsBefore int) {
	s.t.Helper()
	if s.stage == "plan" {
		if !errors.Is(err, ErrCrossCheckUnavailable) {
			s.t.Fatalf("plan err = %v, want ErrCrossCheckUnavailable", err)
		}
	} else if err != nil || cc.Outcome.String != "failed" || cc.ReasonClass.String != "checker_unavailable" || cc.CheckerRunID.Valid {
		s.t.Fatalf("code sink: outcome=%q reason=%q checker=%v err=%v, want failed/checker_unavailable with no child", cc.Outcome.String, cc.ReasonClass.String, cc.CheckerRunID.Valid, err)
	}
	if got := s.env.countRunsForUser(s.t, s.userID); got != runsBefore {
		s.t.Fatalf("run count = %d, want %d (a refusal left a run)", got, runsBefore)
	}
}

// cpcPlacementAdmits calls fn_placement_admitting_workers directly and reports whether it lists the
// fixture worker for the child.
func (s *smLive) cpcPlacementAdmits() bool {
	s.t.Helper()
	var n int
	if err := s.env.pool.QueryRow(s.env.ctx, `SELECT count(*) FROM runs r
 CROSS JOIN LATERAL fn_placement_admitting_workers(r, 'gpt-5', now(), now()-interval '2 minutes', interval '1 hour', false, ARRAY['gpt-5']::text[]) p
 WHERE r.id=$1 AND p.worker_id=$2`, s.child, s.workerID).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n > 0
}

// cpcSatisfying is CountOnlineWorkersSatisfyingProvider for a Claude cross_check run of the owner.
func (s *smLive) cpcSatisfying() int64 {
	s.t.Helper()
	n, err := s.env.q.CountOnlineWorkersSatisfyingProvider(s.env.ctx, store.CountOnlineWorkersSatisfyingProviderParams{UserID: s.userID, Engine: "claude", Kind: "cross_check"})
	if err != nil {
		s.t.Fatalf("CountOnlineWorkersSatisfyingProvider: %v", err)
	}
	return n
}

// cpcWantHealth asserts the child's queued reason.
func (s *smLive) cpcWantHealth(want string) {
	s.t.Helper()
	rows, err := s.env.q.ListActiveRunsForHealth(s.env.ctx, CodexCuratedModels())
	if err != nil {
		s.t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == s.child {
			if got := s.svc.queuedReason(s.env.ctx, time.Now(), row, thWithLimit(testCustodyLimit)); got != want {
				s.t.Fatalf("health reason = %q, want %q", got, want)
			}
			return
		}
	}
	s.t.Fatalf("child %s is not an active run for health", s.child)
}

// TestClaudeProviderCheckerClaimLiveDB: the claim, the counts, the placement function and the health reason
// of a provider-bound Claude checker, with claude_provider_checker_v1 as the ONLY variable and a positive
// control, at both stages; the custody of the delivered claim; and the guarded code-stage write across
// engines.
func TestClaudeProviderCheckerClaimLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		t.Run(stage+"/the checker capability is the only variable", func(t *testing.T) {
			s := newCPCBase(t, stage)
			provider, key, plain := s.cpcSelectClaude()
			s.cpcLeadRow(cpcLeadModel)
			s.cpcCaps(cpcProviderCaps)
			cc, err := s.cpcSubmit()
			child := s.cpcWantChild(cc, err)
			s.cpcWantProviderBinding(child, provider, key)

			// Without the checker capability (claude_provider_v1 stays): not claimable, not counted, not placeable.
			s.cpcCaps(nil, capability.ClaudeProviderCheckerV1)
			if p := s.claim(t); p != nil {
				t.Fatalf("a worker with only claude_provider_v1 claimed the provider Claude checker: %+v", p)
			}
			if got := mustRun(t, s.env, s.child); got.Status != "queued" {
				t.Fatalf("child status = %s after the refused claim, want queued", got.Status)
			}
			counts, err := s.svc.WorkerEligibilityForHealth(s.env.ctx, time.Now(), s.child)
			if err != nil || counts.StrictEligible != 0 || counts.Claimable != 0 {
				t.Fatalf("without the capability: strict=%d claimable=%d err=%v, want 0 and 0", counts.StrictEligible, counts.Claimable, err)
			}
			if n := s.cpcSatisfying(); n != 0 {
				t.Fatalf("without the capability: CountOnlineWorkersSatisfyingProvider = %d, want 0", n)
			}
			if s.cpcPlacementAdmits() {
				t.Fatal("without the capability: fn_placement_admitting_workers lists the worker")
			}
			s.cpcWantHealth(reasonNoProviderCapableWorker)

			// Positive control: the same child, the same worker, the capability added.
			s.cpcCaps([]string{capability.ClaudeProviderCheckerV1})
			counts, err = s.svc.WorkerEligibilityForHealth(s.env.ctx, time.Now(), s.child)
			if err != nil || counts.Claimable != 1 {
				t.Fatalf("with the capability: claimable=%d err=%v, want 1", counts.Claimable, err)
			}
			if n := s.cpcSatisfying(); n != 1 {
				t.Fatalf("with the capability: CountOnlineWorkersSatisfyingProvider = %d, want 1", n)
			}
			if !s.cpcPlacementAdmits() {
				t.Fatal("with the capability: fn_placement_admitting_workers does not list the worker")
			}
			s.freshRecorder()
			p := s.claim(t)
			s.cpcWantDelivered(p, true)
			if p.Secrets.Provider.Credential != plain {
				t.Fatal("the delivered binding does not carry the owner's own provider key")
			}
			// Custody: the child holds no vendor credential record, and no credential epoch was written.
			got := mustRun(t, s.env, s.child)
			if got.AnthropicSecretID.Valid || got.CodexSecretID.Valid || len(got.CodexCapHash) != 0 {
				t.Fatalf("claimed child records a vendor credential: anthropic=%v codex=%v capability minted=%v", got.AnthropicSecretID, got.CodexSecretID, len(got.CodexCapHash) != 0)
			}
			var epochs int
			if err := s.env.pool.QueryRow(s.env.ctx, `SELECT count(*) FROM run_credential_epochs WHERE run_id=$1`, s.child).Scan(&epochs); err != nil || epochs != 0 {
				t.Fatalf("credential epochs for the provider checker = %d (err %v), want 0", epochs, err)
			}
			if bindingOfRun(got) != bindingOfRun(child) {
				t.Fatal("the claim changed the frozen binding")
			}
		})
	}

	for _, stage := range []string{"plan", "code"} {
		t.Run(stage+"/a vendor Claude checker needs neither checker capability", func(t *testing.T) {
			s := newCPCBase(t, stage)
			s.cpcLeadRow(cpcLeadModel)
			cc, err := s.cpcSubmit()
			s.cpcWantVendorClaude(s.cpcWantChild(cc, err))
			s.cpcCaps(nil, capability.ClaudeProviderV1, capability.ClaudeProviderCheckerV1)
			s.cpcWantDelivered(s.claim(t), false)
		})
	}

	// The code stage's guarded write: CreateCodeCrossCheckChild admits a provider-bound stamp only on a
	// lead worker carrying its CHILD engine's provider capabilities, whatever the other engine's.
	t.Run("guarded CreateCodeCrossCheckChild write across engines", func(t *testing.T) {
		fx := newCLFix(t)
		// Both leads are created vendor, BEFORE the sources are selected (a selected Claude source would
		// bind a Claude lead); the stamps below only need the sources' ids.
		codexLead := fx.codexLead("code")
		claudeLead := fx.lead("code", false)
		fx.selectClaude()
		fx.selectCodex()
		claudeBind, codexBind := fx.claudeBinding(), fx.codexBinding()
		call := func(lead store.Run, harness string, b bindingParams) error {
			_, err := fx.env.q.CreateCodeCrossCheckChild(fx.env.ctx, store.CreateCodeCrossCheckChildParams{
				ChildID: uuid.New(), ChildHarness: harness, LeadRunID: lead.ID, UserID: fx.userID, WorkerID: pgtype.UUID{Bytes: fx.workerID, Valid: true},
				ClaimGeneration: 1, BudgetWallSeconds: 300,
				ModelProviderID: b.ProviderID, ModelProviderRevision: b.Revision, ModelProviderKeyMode: b.KeyMode, ModelProviderKeySecretID: b.KeySecret, ModelProviderKeyRev: b.KeyRev})
			return err
		}
		codexSet := append(append([]string{}, clProviderCaps...), clCheckerCap)
		for _, tc := range []struct {
			name   string
			caps   []string
			lead   store.Run
			child  string
			bind   bindingParams
			wantOK bool
		}{
			{"claude stamp, only claude_provider_v1", clCaps("claude_provider_v1"), codexLead, "claude", claudeBind, false},
			{"claude stamp, only claude_provider_checker_v1", clCaps("claude_provider_checker_v1"), codexLead, "claude", claudeBind, false},
			{"claude stamp, the full Codex checker set", clCaps(codexSet...), codexLead, "claude", claudeBind, false},
			{"claude stamp, both Claude capabilities", clCaps(clClaudeCaps...), codexLead, "claude", claudeBind, true},
			{"codex stamp on a Claude-only worker", clCaps(clClaudeCaps...), claudeLead, "codex", codexBind, false},
			{"codex stamp, the full Codex checker set", clCaps(codexSet...), claudeLead, "codex", codexBind, true},
			{"claude vendor stamp is unaffected on a worker with no provider capability", clCaps(), codexLead, "claude", bindingParams{}, true},
		} {
			fx.worker(tc.caps)
			before := fx.runCount()
			err := call(tc.lead, tc.child, tc.bind)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("%s: err = %v, want the row", tc.name, err)
				}
				if fx.runCount() != before+1 {
					t.Fatalf("%s: created %d runs, want 1", tc.name, fx.runCount()-before)
				}
				// A lead takes one code check: remove the row so the next case starts clean.
				fx.env.exec(`DELETE FROM runs WHERE target_run_id=$1 AND kind='cross_check'`, tc.lead.ID)
				continue
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("%s: err = %v, want pgx.ErrNoRows", tc.name, err)
			}
			if fx.runCount() != before {
				t.Fatalf("%s: the guarded write inserted a run", tc.name)
			}
		}
	})
}

// TestClaudeProviderCheckerPairsLiveDB: the lane decision end to end at both stages for the pairs M2 lifts.
// A provider Claude checker freezes all five binding columns from the owner's Claude source whether the
// Codex lead is vendor (XV/CP) or provider-bound (XP/CP); a provider-bound Codex lead with no Claude source
// gets a vendor Claude checker (XP/CV); a selected but unusable Claude source is refused and never runs
// as a vendor checker although the owner holds a usable Anthropic token; and a shared per_user_key
// definition uses the recipient's own enabled key, never another user's, and is refused for a recipient
// with none.
func TestClaudeProviderCheckerPairsLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, tc := range []struct {
			name      string
			leadBound bool
		}{{"XV/CP", false}, {"XP/CP", true}} {
			t.Run(stage+"/"+tc.name+" freezes the owner's Claude source and delivers its key", func(t *testing.T) {
				s := newCPCBase(t, stage)
				if tc.leadBound {
					s.cpcStampCodexLead()
				}
				provider, key, plain := s.cpcSelectClaude()
				// A provider-bound Codex lead reports a target of its frozen map, a vendor lead its model id.
				reported := cpcLeadModel
				if tc.leadBound {
					reported = cpcProviderLeadTarget
				}
				s.cpcLeadRow(reported)
				s.cpcCaps(cpcProviderCaps)
				cc, err := s.cpcSubmit()
				child := s.cpcWantChild(cc, err)
				s.cpcWantProviderBinding(child, provider, key)
				if got := providerBoundRun(mustRun(t, s.env, s.lead)); got != tc.leadBound {
					t.Fatalf("lead provider-bound = %t, want %t", got, tc.leadBound)
				}
				p := s.claim(t)
				s.cpcWantDelivered(p, true)
				if p.Secrets.Provider.Credential != plain || p.Secrets.Provider.ProviderID != provider.String() {
					t.Fatal("the delivered binding is not the owner's Claude source with its own key")
				}
			})
		}
		t.Run(stage+"/XP/CV is a vendor Claude checker", func(t *testing.T) {
			s := newCPCBase(t, stage)
			s.cpcStampCodexLead()
			s.env.exec(`UPDATE users SET default_claude_model='opus' WHERE id=$1`, s.userID)
			// The provider-bound lead reports a target of its frozen map; the vendor checker runs opus.
			s.cpcLeadRow(cpcProviderLeadTarget)
			cc, err := s.cpcSubmit()
			s.cpcWantVendorClaude(s.cpcWantChild(cc, err))
			s.freshRecorder()
			s.cpcWantDelivered(s.claim(t), false)
			if !s.rec.saw(smLiveLeadReads) || !s.rec.saw(smLiveRevReads) {
				t.Fatalf("a provider-bound lead must be read by the guard: lead config=%v revision=%v", s.rec.saw(smLiveLeadReads), s.rec.saw(smLiveRevReads))
			}
		})
		t.Run(stage+"/an unusable Claude source is refused, never a vendor Claude checker", func(t *testing.T) {
			s := newCPCBase(t, stage)
			_, key, _ := s.cpcSelectClaude()
			s.env.exec(`UPDATE user_secrets SET disabled_at = now() WHERE id = $1`, key)
			s.cpcLeadRow(cpcLeadModel)
			s.cpcCaps(cpcProviderCaps)
			before := s.env.countRunsForUser(t, s.userID)
			cc, err := s.cpcSubmit()
			s.cpcWantNoChild(cc, err, before)
		})
		t.Run(stage+"/a shared per_user_key definition uses the recipient's own key", func(t *testing.T) {
			s := newCPCBase(t, stage)
			shared, _ := seedSharedProvider(t, s.env, "claude", pvDefaultMap)
			other := s.env.seedUser(t)
			plainOther := "cpc-other-key-" + uuid.NewString()
			seedSealedKey(t, s.env, other, shared, plainOther)
			plainOwn := "cpc-own-key-" + uuid.NewString()
			own := seedSealedKey(t, s.env, s.userID, shared, plainOwn)
			selectClaudeSource(t, s.env, s.userID, shared)
			s.cpcLeadRow(cpcLeadModel)
			s.cpcCaps(cpcProviderCaps)
			cc, err := s.cpcSubmit()
			child := s.cpcWantChild(cc, err)
			s.cpcWantProviderBinding(child, shared, own)
			p := s.claim(t)
			s.cpcWantDelivered(p, true)
			if p.Secrets.Provider.Credential != plainOwn || strings.Contains(p.Secrets.Provider.Credential, plainOther) {
				t.Fatal("the delivered credential is not the recipient's own key")
			}
		})
		t.Run(stage+"/a shared definition is refused for a recipient with no key of their own", func(t *testing.T) {
			s := newCPCBase(t, stage)
			shared, _ := seedSharedProvider(t, s.env, "claude", pvDefaultMap)
			other := s.env.seedUser(t)
			seedSealedKey(t, s.env, other, shared, "cpc-other-key-"+uuid.NewString())
			selectClaudeSource(t, s.env, s.userID, shared)
			s.cpcLeadRow(cpcLeadModel)
			s.cpcCaps(cpcProviderCaps)
			before := s.env.countRunsForUser(t, s.userID)
			cc, err := s.cpcSubmit()
			s.cpcWantNoChild(cc, err, before)
		})
	}
}

// TestClaudeProviderCheckerRevocationLiveDB: a provider-bound Claude checker whose binding is revoked is
// never delivered and never parks. At assembly (the key disabled or rotated, or the destination off the
// allowlist before the claim) and at the finisher's final locked re-check (the key disabled or rotated
// between assembly and the finisher) the check is decided failed/checker_unavailable lead-first, the child
// fails as guardrail_blocked, and the stage lands where a Codex provider checker lands: the plan stage
// records one decision event and no synthetic verdict, the code stage decides failed/checker_unavailable
// with no plan event.
//
// Three more rows pin the generation fences between assembly and the finisher, with the key revoked in all
// three, so that the finisher decides nothing in each:
//   - a child claim generation superseded after assembly (both stages) is refused first by the
//     child-generation predicate of the finisher's lead-first lock, so the claim idles before its credential
//     re-check and the check stays pending (a layered outcome: later fences would refuse it too);
//   - a stale cross_checks.lead_claim_generation (plan stage only, the one stage whose lead_claim_generation
//     the schema lets a direct write change) is refused first by the lead-generation predicate of that same
//     lock and the check stays pending; a
//     direct DecidePlanCrossCheck call then isolates the decide statement's copy of that predicate, refused
//     at the stale value and accepted once the generation is restored;
//   - a lead generation change is settled by the production trigger, which decides the pending check
//     superseded and cancels its child before the finisher runs, so the finisher finds nothing to decide
//     and adds nothing on top of the trigger's settlement.
func TestClaudeProviderCheckerRevocationLiveDB(t *testing.T) {
	revoke := map[string]func(s *smLive, key uuid.UUID){
		"key disabled": func(s *smLive, key uuid.UUID) {
			s.env.exec(`UPDATE user_secrets SET disabled_at=now(), enablement_rev=enablement_rev+1 WHERE id=$1`, key)
		},
		"key rotated": func(s *smLive, key uuid.UUID) {
			s.env.exec(`UPDATE user_secrets SET enablement_rev=enablement_rev+1 WHERE id=$1`, key)
		},
	}
	build := func(t *testing.T, stage string) (*smLive, uuid.UUID) {
		s := newCPCBase(t, stage)
		provider, key, _ := s.cpcSelectClaude()
		s.cpcLeadRow(cpcLeadModel)
		s.cpcCaps(cpcProviderCaps)
		cc, err := s.cpcSubmit()
		s.cpcWantProviderBinding(s.cpcWantChild(cc, err), provider, key)
		s.freshRecorder()
		return s, key
	}
	wantStageSink := func(t *testing.T, s *smLive) {
		t.Helper()
		var events int
		if err := s.env.pool.QueryRow(s.env.ctx, `SELECT count(*) FROM run_messages WHERE run_id=$1 AND kind='cross_check'`, s.lead).Scan(&events); err != nil {
			t.Fatal(err)
		}
		want := 0
		if s.stage == "plan" {
			want = 1
		}
		if events != want {
			t.Fatalf("lead cross_check events = %d, want %d", events, want)
		}
		if lead := mustRun(t, s.env, s.lead); lead.Status != "running" {
			t.Fatalf("lead status = %s, want running (the decision never approves or moves the lead)", lead.Status)
		}
	}
	// armAfterAssembly installs an afterAssembly hook scoped to the checker child. It asserts assembly
	// produced a provider-only payload, then runs mutate. The returned func fails the test unless the hook ran.
	armAfterAssembly := func(t *testing.T, s *smLive, mutate func()) (wantHookRan func()) {
		t.Helper()
		ran := false
		s.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, p *ClaimPayload, err error) {
			if run.ID != s.child {
				return
			}
			if err != nil || p == nil || p.Secrets.Provider == nil || p.Secrets.Codex != nil || p.Secrets.AnthropicOAuthToken != "" {
				t.Errorf("assembly must succeed with a provider-only payload: payload=%v err=%v", p != nil, err)
			}
			ran = true
			mutate()
		}}
		t.Cleanup(func() { s.svc.claimHooks = nil })
		return func() {
			t.Helper()
			if !ran {
				t.Fatal("the afterAssembly hook never ran for the checker")
			}
		}
	}
	// wantNothingDecided asserts a refused finisher left no trace: the child is still claimed at
	// childGeneration with no fail origin and no hold, its check is still pending with no reason class and no
	// interruption, the lead recorded no cross_check event, and the lead is still running at its own generation 1.
	wantNothingDecided := func(t *testing.T, s *smLive, childGeneration int64) {
		t.Helper()
		child := mustRun(t, s.env, s.child)
		if child.Status != "claimed" || child.ClaimGeneration != childGeneration || child.FailOrigin.Valid || child.HoldReason.Valid {
			t.Fatalf("child status=%s generation=%d origin=%v hold=%v, want still claimed at generation %d with no fail origin and no hold",
				child.Status, child.ClaimGeneration, child.FailOrigin, child.HoldReason, childGeneration)
		}
		var verdict, outcome, reason *string
		var interrupted bool
		if err := s.env.pool.QueryRow(s.env.ctx, `SELECT verdict, outcome, reason_class, interrupted_at IS NOT NULL
			FROM cross_checks WHERE checker_run_id = $1`, s.child).Scan(&verdict, &outcome, &reason, &interrupted); err != nil {
			t.Fatal(err)
		}
		// A plan check is decided in verdict, a code check in outcome.
		decided := verdict
		if s.stage == "code" {
			decided = outcome
		}
		if decided == nil || *decided != "pending" || reason != nil || interrupted {
			t.Fatalf("%s check decided=%v reason=%v interrupted=%v, want still pending with no reason class and no interruption", s.stage, decided, reason, interrupted)
		}
		var events int
		if err := s.env.pool.QueryRow(s.env.ctx, `SELECT count(*) FROM run_messages WHERE run_id=$1 AND kind='cross_check'`, s.lead).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if events != 0 {
			t.Fatalf("lead cross_check events = %d, want 0 (a refusal that decides nothing records no decision)", events)
		}
		if lead := mustRun(t, s.env, s.lead); lead.Status != "running" || lead.ClaimGeneration != 1 {
			t.Fatalf("lead status=%s generation=%d, want running at its own generation 1", lead.Status, lead.ClaimGeneration)
		}
	}
	for _, stage := range []string{"plan", "code"} {
		for name, f := range revoke {
			t.Run(stage+"/assembly/"+name, func(t *testing.T) {
				s, key := build(t, stage)
				f(s, key)
				s.wantDecidedUnavailable(t, s.claim(t))
				wantStageSink(t, s)
			})
			t.Run(stage+"/final recheck/"+name, func(t *testing.T) {
				s, key := build(t, stage)
				hookRan := false
				s.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, p *ClaimPayload, err error) {
					if run.ID != s.child {
						return
					}
					if err != nil || p == nil || p.Secrets.Provider == nil || p.Secrets.Codex != nil || p.Secrets.AnthropicOAuthToken != "" {
						t.Errorf("assembly must succeed with a provider-only payload: payload=%v err=%v", p != nil, err)
					}
					hookRan = true
					f(s, key)
				}}
				t.Cleanup(func() { s.svc.claimHooks = nil })
				p := s.claim(t)
				if !hookRan {
					t.Fatal("the afterAssembly hook never ran for the checker")
				}
				s.wantDecidedUnavailable(t, p)
				wantStageSink(t, s)
			})
		}
		t.Run(stage+"/assembly/destination left the allowlist", func(t *testing.T) {
			s, _ := build(t, stage)
			s.svc.p.ProviderAllowedBaseURLs = nil
			s.wantDecidedUnavailable(t, s.claim(t))
			wantStageSink(t, s)
		})
		t.Run(stage+"/a refusal at a superseded child claim generation decides nothing", func(t *testing.T) {
			s, key := build(t, stage)
			// Between assembly and the finisher the child's claim_generation moves from 1 to 2, with the key
			// revoked. finishRunClaimTx enters lead-first for a Claude checker child, and asks
			// LockPlanCrossCheckLeadForVerdict / LockCodeCrossCheckLeadForVerdict for the lead at the claim's
			// own generation:
			//
			//	ClaimGeneration: run.ClaimGeneration
			//
			// run is ClaimRun's snapshot, still at generation 1, and both lock statements carry
			// `child.claim_generation = @claim_generation`, which the child row at generation 2 no longer
			// satisfies. The lock finds no row, so
			//
			//	if errors.Is(err, pgx.ErrNoRows) { return nil, "", nil }
			//
			// idles the claim there: before GetRunOwnedByWorkerForUpdate's `locked.ClaimGeneration !=
			// run.ClaimGeneration` test, before the credential re-check that would see the revoked key, and
			// before the decide statements' own `child.claim_generation = @claim_generation`. Those later
			// fences would refuse the same claim, so the row pins the layered outcome (nothing decided) with
			// the lock the first to refuse. A cross_check run fires neither
			// runs_settle_exited_plan_cross_check nor runs_settle_exited_code_cross_check (both return early
			// on NEW.kind = 'cross_check'), so the bump settles nothing by itself. The positive control is the
			// "final recheck/key disabled" row above: the same revoke in the same hook, without the bump,
			// decides failed/checker_unavailable.
			wantHookRan := armAfterAssembly(t, s, func() {
				revoke["key disabled"](s, key)
				s.env.exec(`UPDATE runs SET claim_generation=claim_generation+1 WHERE id=$1`, s.child)
			})
			if p := s.claim(t); p != nil {
				t.Fatalf("a checker claimed at a superseded child generation was delivered: %+v", p)
			}
			wantHookRan()
			wantNothingDecided(t, s, 2)
		})
		t.Run(stage+"/a lead generation change is settled by the trigger before the finisher runs", func(t *testing.T) {
			s, key := build(t, stage)
			// Production settles a lead's generation change in the database: the AFTER UPDATE triggers
			// runs_settle_exited_plan_cross_check and runs_settle_exited_code_cross_check fire when the
			// claim_generation of a claimed or running, unreleased lead changes. The plan trigger interrupts the
			// lead's latest-round plan check, the code trigger every code check of the lead whose interrupted_at
			// is still NULL. Each decides a pending check failed/superseded (timed_out past its deadline) and
			// cancels its child, so such a lead's generation change leaves no pending check behind. ClaimRun
			// selects the child at the lead's generation 1 and assembly succeeds; only then, inside the
			// afterAssembly hook, the key is revoked and the lead moves to generation 2, which fires the trigger.
			// By the time the finisher runs, the child is cancelled and released and the check is settled, so
			// the lead-first lock (LockPlanCrossCheckLeadForVerdict / LockCodeCrossCheckLeadForVerdict) finds
			// no row and the claim idles at finishRunClaimTx's `errors.Is(err, pgx.ErrNoRows)` return without
			// reaching the credential re-check. No single lock predicate is isolated here (the child is
			// released, the check is no longer pending and the lead generation differs). The child-generation
			// row above and the plan-only lead-generation row below each falsify one lock predicate alone in
			// their setup, and the lead-generation row also isolates DecidePlanCrossCheck's copy by a direct call. The revoke
			// stays to show that even a revoked key yields the trigger's superseded settlement, never the
			// refusal's checker_unavailable.
			hookRan := false
			s.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, p *ClaimPayload, err error) {
				if run.ID != s.child {
					return
				}
				if err != nil || p == nil || p.Secrets.Provider == nil {
					t.Errorf("assembly must succeed with a provider payload: payload=%v err=%v", p != nil, err)
				}
				hookRan = true
				revoke["key disabled"](s, key)
				s.env.exec(`UPDATE runs SET claim_generation=2 WHERE id=$1`, s.lead)
			}}
			t.Cleanup(func() { s.svc.claimHooks = nil })
			if p := s.claim(t); p != nil {
				t.Fatalf("a checker of a superseded lead generation was delivered: %+v", p)
			}
			if !hookRan {
				t.Fatal("the afterAssembly hook never ran for the checker: the stale-generation settlement was never reached")
			}
			// The check is decided by the trigger (interrupted, failed/superseded), not by the finisher's refusal,
			// which would record failed/checker_unavailable and leave interrupted_at unset.
			wantTriggerSettlement := func(when string) {
				t.Helper()
				var verdict, outcome, reason string
				var interrupted bool
				if err := s.env.pool.QueryRow(s.env.ctx, `SELECT COALESCE(verdict,''), COALESCE(outcome,''), COALESCE(reason_class,''), interrupted_at IS NOT NULL
					FROM cross_checks WHERE checker_run_id = $1`, s.child).Scan(&verdict, &outcome, &reason, &interrupted); err != nil {
					t.Fatal(err)
				}
				// A plan check is decided in verdict, a code check in outcome.
				decided := verdict
				if s.stage == "code" {
					decided = outcome
				}
				if decided != "failed" || reason != "superseded" || !interrupted {
					t.Fatalf("%s: check verdict=%q outcome=%q reason=%q interrupted=%v, want the trigger's interrupted failed/superseded settlement and never the refusal's checker_unavailable",
						when, verdict, outcome, reason, interrupted)
				}
			}
			wantTriggerSettlement("after the stale-generation claim")
			// The child is the trigger's cancelled row (claim released, no fail origin, no hold), not the
			// refusal's failed/guardrail_blocked row.
			child := mustRun(t, s.env, s.child)
			if child.Status != "cancelled" || child.FailOrigin.Valid || child.HoldReason.Valid || !child.ClaimReleasedAt.Valid || child.ClaimGeneration != 1 {
				t.Fatalf("child status=%s origin=%q hold=%v released=%v generation=%d, want the trigger's cancelled row at generation 1 (not the refusal's failed/guardrail_blocked row)",
					child.Status, child.FailOrigin.String, child.HoldReason, child.ClaimReleasedAt.Valid, child.ClaimGeneration)
			}
			if lead := mustRun(t, s.env, s.lead); lead.Status != "running" || lead.ClaimGeneration != 2 {
				t.Fatalf("lead status=%s generation=%d, want running at generation 2", lead.Status, lead.ClaimGeneration)
			}
			// The plan stage's refusal sink records one lead decision event (wantStageSink), so none here shows
			// that sink never ran; the trigger itself writes no run message. The code stage records none either way.
			var events int
			if err := s.env.pool.QueryRow(s.env.ctx, `SELECT count(*) FROM run_messages WHERE run_id=$1 AND kind='cross_check'`, s.lead).Scan(&events); err != nil {
				t.Fatal(err)
			}
			if events != 0 {
				t.Fatalf("lead cross_check events = %d, want 0 (a stale refusal records no decision)", events)
			}
			// The finisher's decide statement, called as the finisher calls it with the child's generation, matches
			// no row of the settled check, so a refusal cannot overwrite the trigger's settlement.
			worker := pgtype.UUID{Bytes: s.workerID, Valid: true}
			unavailable := pgtype.Text{String: "checker_unavailable", Valid: true}
			var decideErr error
			if s.stage == "code" {
				_, decideErr = s.env.q.DecideCodeCrossCheck(s.env.ctx, store.DecideCodeCrossCheckParams{
					ChildID: s.child, WorkerID: worker, ClaimGeneration: child.ClaimGeneration, Outcome: "failed", ReasonClass: unavailable, Findings: []byte("[]")})
			} else {
				_, decideErr = s.env.q.DecidePlanCrossCheck(s.env.ctx, store.DecidePlanCrossCheckParams{
					ChildID: s.child, WorkerID: worker, ClaimGeneration: child.ClaimGeneration, Verdict: "failed", ReasonClass: unavailable, Findings: []byte("null")})
			}
			if !errors.Is(decideErr, pgx.ErrNoRows) {
				t.Fatalf("deciding the settled check: err = %v, want pgx.ErrNoRows", decideErr)
			}
			wantTriggerSettlement("after the refused decide")
		})
	}
	t.Run("plan/a refusal for a stale lead generation decides nothing (plan)", func(t *testing.T) {
		s, key := build(t, "plan")
		// The check's own lead generation moves to 2 inside the hook while the lead stays at its generation 1
		// and the child at its own generation 1, with the key revoked. A plan row's snapshot is mutable
		// (cross_checks_round_snapshot refuses only automatic_rounds_enabled and automatic_revision_limit, and
		// no later migration redefines it), and a cross_checks write fires neither settle trigger, which sit on
		// runs. So nothing settles the check, the child stays claimed, and the one false predicate of
		// LockPlanCrossCheckLeadForVerdict is
		//
		//	AND lead.claim_generation = cc.lead_claim_generation
		//
		// (lead at 1, check at 2). The lock finds no row and finishRunClaimTx idles at
		//
		//	if errors.Is(err, pgx.ErrNoRows) { return nil, "", nil }
		//
		// before the credential re-check that would see the revoked key. DecidePlanCrossCheck carries the same
		// predicate and would refuse the claim too, so the claim pins the layered outcome (nothing decided) with
		// the lock the first to refuse; the control below calls the decide statement directly and changes that
		// one value alone.
		//
		// Production never reaches this state: a plan check's lead_claim_generation is written once, from a
		// generation checked under the lead lock of a claimed or running, unreleased lead, no query updates it,
		// and runs_settle_exited_plan_cross_check settles the latest round when the claim_generation of such a
		// lead changes or the lead leaves claimed/running or is released. The direct write isolates a
		// predicate that is defense in depth behind that trigger. The code stage has no such row:
		// enforce_code_cross_check_snapshot refuses any change to lead_claim_generation ("immutable code
		// cross-check snapshot"), and moving the lead's generation instead fires
		// runs_settle_exited_code_cross_check, so the code-stage predicate is defense in depth behind that
		// trigger, whose settlement the trigger row above pins.
		wantHookRan := armAfterAssembly(t, s, func() {
			revoke["key disabled"](s, key)
			s.env.exec(`UPDATE cross_checks SET lead_claim_generation=2 WHERE checker_run_id=$1`, s.child)
		})
		if p := s.claim(t); p != nil {
			t.Fatalf("a checker of a stale lead generation was delivered: %+v", p)
		}
		wantHookRan()
		wantNothingDecided(t, s, 1)
		// The finisher's own decide statement, with exactly the finisher's arguments (child, worker, the child's
		// claim generation 1, failed/checker_unavailable, null findings). With the stale value still in place it
		// matches no row; with the generation restored, the only change, it decides.
		decide := func() (store.CrossCheck, error) {
			return s.env.q.DecidePlanCrossCheck(s.env.ctx, store.DecidePlanCrossCheckParams{
				ChildID: s.child, WorkerID: pgtype.UUID{Bytes: s.workerID, Valid: true}, ClaimGeneration: 1,
				Verdict: "failed", ReasonClass: pgtype.Text{String: "checker_unavailable", Valid: true}, Findings: []byte("null")})
		}
		if _, err := decide(); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("deciding at the stale lead generation: err = %v, want pgx.ErrNoRows", err)
		}
		wantNothingDecided(t, s, 1)
		s.env.exec(`UPDATE cross_checks SET lead_claim_generation=1 WHERE checker_run_id=$1`, s.child)
		cc, err := decide()
		if err != nil || cc.Verdict != "failed" || cc.ReasonClass.String != "checker_unavailable" {
			t.Fatalf("deciding at the restored lead generation: verdict=%q reason=%q err=%v, want failed/checker_unavailable", cc.Verdict, cc.ReasonClass.String, err)
		}
	})
}
