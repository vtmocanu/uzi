package workersvc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// cross_check_same_model_claude_livedb_test.go is PRD #4322 M2b against a real Postgres: the same-model
// guard for a Codex lead (vendor or provider-bound) and a Claude checker (provider or vendor), through the
// real submit path and the real ClaimCrossCheck at both stages. Lead/checker pairs read C/X for Claude/Codex
// and V/P for vendor/provider, so XP/CP, XV/CP and XP/CV are the pairs below. The Codex provider lead's
// identity is its reported target validated against its frozen map (D24); a vendor Claude checker keeps the
// vendor credential order and is refused only after the credential was opened and recorded (D25). Skipped
// unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test
// name ends LiveDB so the store-IT sweep selects it.

const (
	// smcF1Target is a vendor-style model id that a Codex provider's non-default slot sends upstream (the
	// auditor's F1 map): the lead on gpt-6-sol reports it, while the default slot sends m-small.
	smcF1Target = "claude-opus-5-5"
	smcF1Map    = `{"default":{"model":"m-small"},"gpt-6-sol":{"model":"` + smcF1Target + `"}}`
	// smcVendorLeadMap is a Claude provider map whose opus alias sends the model id a vendor Codex lead runs.
	smcVendorLeadMap = `{"opus":{"model":"gpt-6-sol"},"sonnet":{"model":"corp-sonnet"},"haiku":{"model":"corp-haiku"}}`
	// smcGatewayCheckerMap is a Claude provider map whose opus alias reaches smLiveCodexMap's gpt-6-sol target.
	smcGatewayCheckerMap = `{"opus":{"model":"gw-gpt-6-sol"},"sonnet":{"model":"gateway"},"haiku":{"model":"corp-haiku"}}`
)

// smcOutcome is what an actual claim does with the pair.
type smcOutcome int

const (
	smcDelivered  smcOutcome = iota // the checker is delivered with its credential family
	smcSameModel                    // decided checker_unavailable, server-side detail same_model
	smcUnresolved                   // decided checker_unavailable, server-side detail model_unresolved
)

// smcSpec describes one Codex-lead check. An empty leadMap is a vendor Codex lead, an empty checkerMap a
// vendor Claude checker, an empty pin no checker model pin. The lead's reported config row is report at the
// check's generation (1) and phase unless noRow or rows says otherwise. A Codex lead always reports a
// non-empty model (run_lead_configs refuses a NULL or empty requested_model for a Codex row), so a lead
// that reported nothing is noRow, never an empty report.
type smcSpec struct {
	leadMap      string
	leadRevision int32 // the lead's frozen revision, 0 = 1
	checkerMap   string
	pin          string
	report       string
	noRow        bool
	rows         func(s *smLive) // replaces the report row
}

// cpcSelectClaudeMap seeds a personal Claude provider with a really sealed key, at pvBase with the given
// model map, and selects it as the owner's Claude source.
func (s *smLive) cpcSelectClaudeMap(modelMap string) (provider, key uuid.UUID) {
	s.t.Helper()
	p, err := s.env.q.InsertModelProvider(s.env.ctx, store.InsertModelProviderParams{OwnerUserID: s.userID, Name: "smc-claude-" + uuid.NewString()[:8], Engine: harnessClaude})
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.env.q.InsertModelProviderRevision(s.env.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(modelMap)}); err != nil {
		s.t.Fatal(err)
	}
	key = seedSealedKey(s.t, s.env, s.userID, p.ID, "smc-gw-key-"+uuid.NewString())
	s.selectClaudeSource(s.t, p.ID)
	return p.ID, key
}

// cpcPin pins the owner's Claude checker model for this fixture's stage.
func (s *smLive) cpcPin(model string) {
	s.t.Helper()
	s.env.exec(`INSERT INTO user_cross_check_pins (user_id,stage,harness,model) VALUES ($1,$2,'claude',$3)
		ON CONFLICT (user_id,stage,harness) DO UPDATE SET model=EXCLUDED.model`, s.userID, s.stage, model)
}

// newSMCCheck builds the Codex lead and its Claude checker for spec through the real submit path and
// installs a fresh recorder, so only the claim's statements are recorded.
func newSMCCheck(t *testing.T, stage string, sp smcSpec) *smLive {
	t.Helper()
	s := newCPCBase(t, stage)
	if sp.leadMap != "" {
		revision := sp.leadRevision
		if revision == 0 {
			revision = 1
		}
		s.cpcStampCodexLeadAt(sp.leadMap, revision)
	}
	var provider, key uuid.UUID
	if sp.checkerMap != "" {
		provider, key = s.cpcSelectClaudeMap(sp.checkerMap)
		s.cpcCaps(cpcProviderCaps)
	}
	if sp.pin != "" {
		s.cpcPin(sp.pin)
	}
	switch {
	case sp.rows != nil:
		sp.rows(s)
	case !sp.noRow:
		s.cpcLeadRowAt(1, s.phase(), sp.report)
	}
	cc, err := s.cpcSubmit()
	child := s.cpcWantChild(cc, err)
	if sp.checkerMap != "" {
		s.cpcWantProviderBinding(child, provider, key)
	} else {
		s.cpcWantVendorClaude(child)
	}
	s.freshRecorder()
	return s
}

// wantFailureDetail asserts the server-side detail of a refused checker child (never part of the public
// reason) and that no lead-visible message carries it.
func (s *smLive) wantFailureDetail(t *testing.T, detail string) {
	t.Helper()
	if got := mustRun(t, s.env, s.child).FailureReason.String; !strings.Contains(got, detail) {
		t.Fatalf("child failure reason = %q, want it to carry the server-side detail %q", got, detail)
	}
	var leaked bool
	if err := s.env.pool.QueryRow(s.env.ctx, `SELECT EXISTS (SELECT 1 FROM run_messages WHERE run_id = $1
		AND (payload::text LIKE '%same_model%' OR payload::text LIKE '%model_unresolved%'))`, s.lead).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked {
		t.Fatal("a lead-visible run message carries the server-side same-model detail")
	}
}

// smcWant asserts what the actual claim did: a delivered checker (with the lead's evidence read), or the
// check decided failed/checker_unavailable lead-first with the expected server-side detail.
func (s *smLive) smcWant(t *testing.T, p *ClaimPayload, want smcOutcome, provider bool) {
	t.Helper()
	switch want {
	case smcDelivered:
		s.cpcWantDelivered(p, provider)
		if !s.rec.saw(smLiveLeadReads) {
			t.Fatal("a delivered provider-involved pair did not read the lead's reported config")
		}
	case smcSameModel:
		s.wantDecidedUnavailable(t, p)
		s.wantFailureDetail(t, "same_model")
	case smcUnresolved:
		s.wantDecidedUnavailable(t, p)
		s.wantFailureDetail(t, "model_unresolved")
	}
}

// smcWantStageSink asserts where a decided-unavailable check lands: the plan stage records one lead
// decision event, the code stage none, and the lead is never approved or moved.
func (s *smLive) smcWantStageSink(t *testing.T) {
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

// A Codex provider lead (XP) against a Claude provider checker (CP): the lead's identity is the target it
// reported, accepted only when it equals an entry's target in its frozen revision (D24). The first case is
// the regression the key-or-default rule failed: map {default: m-small, gpt-6-sol: m-large}, the lead on
// gpt-6-sol reports m-large, the Claude provider checker on the same host resolves to m-large, and the pair
// used to be read as m-small against m-large and called independent.
func TestSameModelGuardCodexProviderLeadLiveDB(t *testing.T) {
	large, small, gptSol := "m-large", "m-small", "gpt-6-sol"
	for _, stage := range []string{"plan", "code"} {
		for _, tc := range []struct {
			name string
			sp   smcSpec
			want smcOutcome
		}{
			{"D24: the lead's reported non-default target equals the checker's", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", report: large}, smcSameModel},
			{"the default slot's reported target equals the checker's", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "sonnet", report: small}, smcSameModel},
			{"control: an unequal target is independent (large reported, small checker)", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "sonnet", report: large}, smcDelivered},
			{"control: an unequal target is independent (small reported, large checker)", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", report: small}, smcDelivered},
			{"slot/target collision: the report gpt-6-sol is the default slot's target", smcSpec{leadMap: smCollisionMap, checkerMap: smCollisionCheckerMap, pin: "opus", report: gptSol}, smcSameModel},
			{"slot/target collision: a checker on the other slot's target is independent", smcSpec{leadMap: smCollisionMap, checkerMap: smCollisionCheckerMap, pin: "sonnet", report: gptSol}, smcDelivered},
			{"a slot key that is not a target is unresolved", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", report: gptSol}, smcUnresolved},
			{"the default key is unresolved", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", report: "default"}, smcUnresolved},
			{"a stale value that is no target of the frozen revision is unresolved", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "sonnet", report: "m-retired"}, smcUnresolved},
			{"a whitespace report is unresolved", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", report: "   "}, smcUnresolved},
			{"a missing lead-config row is unresolved", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", noRow: true}, smcUnresolved},
			{"a row of another generation is unresolved", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", rows: func(s *smLive) {
				s.cpcLeadRowAt(2, s.phase(), large)
			}}, smcUnresolved},
			{"a row of another phase is unresolved", smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", rows: func(s *smLive) {
				other := "implement"
				if s.stage == "code" {
					other = "plan"
				}
				s.cpcLeadRowAt(1, other, large)
			}}, smcUnresolved},
			{"a missing frozen lead revision is unresolved", smcSpec{leadMap: smCodexLeadMap, leadRevision: 99, checkerMap: smClaudeCheckerMap, pin: "opus", report: large}, smcUnresolved},
		} {
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				s := newSMCCheck(t, stage, tc.sp)
				p := s.claim(t)
				s.smcWant(t, p, tc.want, true)
				if tc.want == smcDelivered {
					if p.Config.DefaultModel == nil || *p.Config.DefaultModel != tc.sp.pin {
						t.Fatalf("delivered checker model = %v, want the pinned %q", p.Config.DefaultModel, tc.sp.pin)
					}
					if !s.rec.saw(smLiveRevReads) {
						t.Fatal("a provider-bound Codex lead must be identified through its frozen revision")
					}
				}
			})
		}

		// A later actual claim re-evaluates from its own evidence: the first check (lead generation 1) is
		// refused as the same model, then the lead moves to generation 2 reporting a different model, a new
		// check is created through the real submit path, and its claim is delivered.
		t.Run(stage+"/a later actual claim at a new lead generation is evaluated on its own evidence", func(t *testing.T) {
			s := newSMCCheck(t, stage, smcSpec{leadMap: smCodexLeadMap, checkerMap: smClaudeCheckerMap, pin: "opus", report: large})
			first := s.child
			s.smcWant(t, s.claim(t), smcSameModel, true)
			s.env.exec(`DELETE FROM cross_checks WHERE lead_run_id=$1`, s.lead)
			s.env.exec(`DELETE FROM runs WHERE id=$1`, first)
			s.env.exec(`UPDATE runs SET claim_generation=2 WHERE id=$1`, s.lead)
			s.cpcLeadRowAt(2, s.phase(), small) // independent of the checker's m-large
			cc, err := s.cpcSubmitAt(2)
			s.cpcWantChild(cc, err)
			if s.child == first {
				t.Fatal("the later check reused the refused child")
			}
			s.freshRecorder()
			s.smcWant(t, s.claim(t), smcDelivered, true)
			if !s.rec.saw(smLiveRevReads) {
				t.Fatal("the later claim did not identify the lead through its frozen revision")
			}
		})
	}
}

// The Claude-checker pairs the guard serves: XP/CP (a Codex provider lead against a Claude provider
// checker), XV/CP (a vendor Codex lead against a Claude provider checker) and XP/CV (a Codex provider lead
// against a vendor Claude checker), each with a positive control, plus vendor/vendor, which is not evaluated.
func TestSameModelGuardClaudeCheckerPairsLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, tc := range []struct {
			name         string
			sp           smcSpec
			want         smcOutcome
			providerPair bool // the checker is a Claude provider checker (else a vendor Claude checker)
			readsRev     bool // the guard reads the lead's frozen revision: a provider-bound lead that reported a row
		}{
			// XP/CP on a second map, so the pair is not proven by one fixture alone.
			{"XP/CP: same host and model is refused", smcSpec{leadMap: smLiveCodexMap, checkerMap: smcGatewayCheckerMap, pin: "opus", report: "gw-gpt-6-sol"}, smcSameModel, true, true},
			{"XP/CP control: a different resolved model is delivered", smcSpec{leadMap: smLiveCodexMap, checkerMap: smcGatewayCheckerMap, pin: "sonnet", report: "gw-gpt-6-sol"}, smcDelivered, true, true},
			// XV/CP: the vendor lead's id (its reported model) against the provider checker's target.
			{"XV/CP: the vendor lead's model id equals the checker's target", smcSpec{checkerMap: smcVendorLeadMap, pin: "opus", report: "gpt-6-sol"}, smcSameModel, true, false},
			{"XV/CP control: a different target is delivered", smcSpec{checkerMap: smcVendorLeadMap, pin: "sonnet", report: "gpt-6-sol"}, smcDelivered, true, false},
			// A Codex lead cannot report a NULL model (run_lead_configs_requested_model_check), so a vendor lead
			// with no model is one that has reported nothing: no row, refused before any revision is read.
			{"XV/CP: a missing lead-config row is unresolved", smcSpec{checkerMap: smcVendorLeadMap, pin: "sonnet", noRow: true}, smcUnresolved, true, false},
			// XP/CV, the auditor F1 case: the lead on gpt-6-sol reports T while the default slot sends m-small,
			// and the vendor Claude checker is pinned to T.
			{"XP/CV F1: the vendor pin equals the lead's reported target", smcSpec{leadMap: smcF1Map, pin: smcF1Target, report: smcF1Target}, smcSameModel, false, true},
			{"XP/CV F1 control: a different pinned vendor model is delivered", smcSpec{leadMap: smcF1Map, pin: "claude-sonnet-5-5", report: smcF1Target}, smcDelivered, false, true},
			{"XP/CV F1: the default slot's target is not the lead's identity", smcSpec{leadMap: smcF1Map, pin: "m-small", report: smcF1Target}, smcDelivered, false, true},
			{"XP/CV: a report that is not a target of the frozen map is unresolved", smcSpec{leadMap: smcF1Map, pin: smcF1Target, report: "gpt-6-sol"}, smcUnresolved, false, true},
			{"XP/CV: a missing lead-config row is unresolved", smcSpec{leadMap: smcF1Map, pin: smcF1Target, noRow: true}, smcUnresolved, false, false},
		} {
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				s := newSMCCheck(t, stage, tc.sp)
				p := s.claim(t)
				s.smcWant(t, p, tc.want, tc.providerPair)
				if tc.want == smcDelivered {
					if p.Config.DefaultModel == nil || *p.Config.DefaultModel != tc.sp.pin {
						t.Fatalf("delivered checker model = %v, want the pinned %q", p.Config.DefaultModel, tc.sp.pin)
					}
				}
				// A provider-bound lead with a lead-config row is identified through its frozen revision; a vendor
				// lead has none to read, and a missing row is refused before any revision is read.
				if got := s.rec.saw(smLiveRevReads); got != tc.readsRev {
					t.Fatalf("provider revision read = %v, want %v (a vendor lead or a missing row reads no frozen revision)", got, tc.readsRev)
				}
			})
		}

		// Vendor/vendor is outside the guard: both models unset is created and delivered unchanged, and
		// the guard reads neither the lead's config nor a provider revision.
		t.Run(stage+"/vendor Codex lead and vendor Claude checker with both models unset", func(t *testing.T) {
			s := newSMCCheck(t, stage, smcSpec{noRow: true})
			s.cpcWantDelivered(s.claim(t), false)
			if s.rec.saw(smLiveLeadReads) || s.rec.saw(smLiveRevReads) {
				t.Fatalf("vendor/vendor claim read lead config=%v or provider revision=%v", s.rec.saw(smLiveLeadReads), s.rec.saw(smLiveRevReads))
			}
		})
	}
}

// D25: for a vendor Claude checker the credential ladder (claimSecretID, openWithAutoRetry,
// recordRunCredential) runs before the guard. A same-model refusal therefore follows an opened and recorded
// vendor credential, delivers no payload, starts no model and returns no error: the finisher decides the
// check unavailable lead-first. Three distinct observation points: the open hook, the afterAssembly hook
// (before settlement) and the claim's return.
func TestSameModelGuardVendorCheckerOrderLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		t.Run(stage+"/a same-model refusal follows the opened and recorded vendor credential", func(t *testing.T) {
			s := newSMCCheck(t, stage, smcSpec{leadMap: smcF1Map, pin: smcF1Target, report: smcF1Target})
			var mu sync.Mutex
			var opened []uuid.UUID
			s.svc.anthropicOpenedHook = func(_ context.Context, runID uuid.UUID) {
				mu.Lock()
				defer mu.Unlock()
				opened = append(opened, runID)
			}
			hookRan := false
			s.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, p *ClaimPayload, err error) {
				if run.ID != s.child {
					return
				}
				hookRan = true
				// Observation point 2: before settlement, the guard has refused this child's assembly, the
				// credential open hook already ran for this child, and its attribution is recorded.
				if p != nil || !errors.Is(err, errCheckerSameModel) {
					t.Errorf("assembly: payload=%v err=%v, want no payload and an error wrapping errCheckerSameModel", p != nil, err)
				}
				mu.Lock()
				openedChild := slices.Contains(opened, s.child)
				mu.Unlock()
				if !openedChild {
					t.Errorf("the guard refused before the vendor credential was opened: opened runs = %v", opened)
				}
				// Read through the pool, not the claim's transaction: the attribution is already committed.
				if got, e := s.env.q.GetRunByID(s.env.ctx, s.child); e != nil || !got.AnthropicSecretID.Valid {
					t.Errorf("the refused child has no recorded anthropic_secret_id attribution before settlement (err %v)", e)
				}
				var epochs int
				if e := s.env.pool.QueryRow(s.env.ctx, `SELECT count(*) FROM run_credential_epochs WHERE run_id=$1`, s.child).Scan(&epochs); e != nil || epochs < 1 {
					t.Errorf("credential epochs for the refused child = %d (err %v), want the epoch this claim recorded", epochs, e)
				}
			}}
			t.Cleanup(func() { s.svc.anthropicOpenedHook, s.svc.claimHooks = nil, nil })

			// Observation point 3: the claim returns no payload and NO error, and the stage settlement holds.
			p, err := s.svc.ClaimCrossCheck(s.env.ctx, wkrRow(t, s.env, s.workerID), nil)
			if err != nil || p != nil {
				t.Fatalf("ClaimCrossCheck = payload %v, err %v, want neither", p != nil, err)
			}
			if !hookRan {
				t.Fatal("the afterAssembly hook never ran for the checker")
			}
			s.smcWant(t, nil, smcSameModel, false)
			s.smcWantStageSink(t)
		})
		t.Run(stage+"/control: an independent vendor checker opens the same credential and is delivered", func(t *testing.T) {
			s := newSMCCheck(t, stage, smcSpec{leadMap: smcF1Map, pin: "claude-sonnet-5-5", report: smcF1Target})
			var mu sync.Mutex
			var opened []uuid.UUID
			s.svc.anthropicOpenedHook = func(_ context.Context, runID uuid.UUID) {
				mu.Lock()
				defer mu.Unlock()
				opened = append(opened, runID)
			}
			t.Cleanup(func() { s.svc.anthropicOpenedHook = nil })
			s.smcWant(t, s.claim(t), smcDelivered, false)
			mu.Lock()
			defer mu.Unlock()
			if !slices.Contains(opened, s.child) {
				t.Fatalf("the open hook never recorded the delivered child: opened runs = %v", opened)
			}
		})
	}
}
