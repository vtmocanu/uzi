package evalsvc

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #5115 (R2): the grade config freezes, PER REVIEWER, whether that reviewer's effort is uzi's built-in
// grading default AND the reviewer's OWN frozen provider revision maps a level. The grade claim ships the flag of
// the grade's reviewer as default_effort_builtin; the lead pin sits at the top level of grade_config and the cross
// pin inside cross_binding (the shape GetClaimedEvalGrade projects per reviewer). The candidate's map plays no part.
// Run it via ./e2e/run-store-it.sh.

const (
	// A Claude reviewer map with a level on the reviewer model (opus); opModelMap is the same map without one.
	gradeClaudeMapLevel = `{"opus":{"model":"corp-opus","effort":"low"},"sonnet":{"model":"corp-sonnet"},"haiku":{"model":"corp-haiku"}}`
	// The organization-funded Codex definition's map with a level on the reviewer model; without one it is the
	// fixture default, which maps the same names.
	gradeCodexMapLevel = `{"default":{"model":"gateway-default"},"gpt-6-sol":{"model":"gateway-codex","effort":"low"}}`
)

type gradeEffortCase struct {
	name string
	// leadEffort and crossEffort are the reviewers' requested efforts; "" is defaulted to uzi's grading default.
	leadEffort, crossEffort string
	// leadMapped and crossMapped give the reviewer's own provider revision a level entry.
	leadMapped, crossMapped bool
	// candidateMapped gives the trial candidates a mapped provider (a level) of their own.
	candidateMapped bool
	// wantLead and wantCross are the frozen flags AND the shipped default_effort_builtin of the two grade claims.
	wantLead, wantCross bool
	wantLeadEffort      string
	wantCrossEffort     string
}

func (e *opEnv) setRevisionMap(t *testing.T, provider uuid.UUID, modelMap string) {
	t.Helper()
	e.exec(t, `UPDATE model_provider_revisions SET model_map = $2::jsonb WHERE provider_id = $1 AND revision = 1`, provider, modelMap)
}

// newEffortGrade is a cross-reviewer eval scenario with two organization-funded definitions: the lead reviewer on a
// Claude definition of its own and the cross reviewer on the scenario's Codex definition (g.def), each with its own
// revision, so the two reviewer maps are set independently. Both keys are sealed so the real claim can open them.
func (e *opEnv) newEffortGrade(t *testing.T) (g *opGrade, lead *operatorDef) {
	t.Helper()
	g = e.newGrade(t, opGradeOpts{codexOperator: true, cross: true})
	lead = e.newOperatorDefFor(t, "claude", "")
	lead.grant(g.owner)
	lead.seal(mustBox(t, g.owner))
	return g, lead
}

// effortRequest is a cross-reviewer eval with the case's efforts: the lead reviewer on the Claude definition `lead`
// and the cross reviewer on the organization-funded Codex definition, each with its own revision;
// the trials are vendor-funded unless the case maps the candidates through a third provider of its own.
func (g *opGrade) effortRequest(c gradeEffortCase, lead *operatorDef) CreateRequest {
	leadID, opID := lead.id, g.def.id
	cands := []Candidate{g.vendor("a"), g.vendor("b")}
	if c.candidateMapped {
		mapped, _ := g.env.newPersonalProvider(g.t, g.owner)
		g.env.setRevisionMap(g.t, mapped, `{"opus":{"model":"corp-opus"},"sonnet":{"model":"corp-sonnet","effort":"high"},"haiku":{"model":"corp-haiku"}}`)
		cands = []Candidate{
			{Label: "a", Harness: "claude", Model: "sonnet", ProviderID: &mapped, Trials: 1},
			{Label: "b", Harness: "claude", Model: "sonnet", ProviderID: &mapped, Trials: 1},
		}
	}
	return CreateRequest{
		RepoID: g.repo, IssueIID: 9, IdempotencyKey: uuid.NewString(), Candidates: cands,
		LeadReviewer:  &ReviewerRequest{Harness: "claude", Model: "opus", Effort: c.leadEffort, ProviderID: &leadID},
		CrossReviewer: &ReviewerRequest{Harness: "codex", Model: "gpt-6-sol", Effort: c.crossEffort, ProviderID: &opID},
	}
}

// storedPins reads the lead pin (top level) and the cross pin (cross_binding) of the stored grade_config.
func (g *opGrade) storedPins(evalID uuid.UUID) (lead, cross map[string]any) {
	g.t.Helper()
	var raw []byte
	if err := g.env.pool.QueryRow(g.t.Context(), `SELECT grade_config FROM evals WHERE id = $1`, evalID).Scan(&raw); err != nil {
		g.t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &lead); err != nil {
		g.t.Fatal(err)
	}
	cross, _ = lead["cross_binding"].(map[string]any)
	if cross == nil {
		g.t.Fatalf("grade_config has no cross_binding: %s", raw)
	}
	return lead, cross
}

func (g *opGrade) wantPinFlag(pin map[string]any, role string, want bool) {
	g.t.Helper()
	v, present := pin["effort_builtin"]
	if present != want || (present && v != true) {
		g.t.Errorf("%s pin effort_builtin = %v (present %v), want present=%v", role, v, present, want)
	}
}

func (g *opGrade) claimedGrade(run uuid.UUID, role string) *workersvc.ClaimPayload {
	g.t.Helper()
	payload, err := g.claim()
	if err != nil || payload == nil || payload.RunID != run.String() || payload.Kind != "eval_grade" {
		var status, reason, origin, harness, mode string
		_ = g.env.pool.QueryRow(g.t.Context(), `SELECT status, COALESCE(failure_reason,''), COALESCE(fail_origin,''), harness, COALESCE(model_provider_key_mode,'')
			FROM runs WHERE id = $1`, run).Scan(&status, &reason, &origin, &harness, &mode)
		g.t.Fatalf("claim the %s grade %s = (%+v, %v); run status=%q reason=%q origin=%q harness=%q mode=%q", role, run, payload, err, status, reason, origin, harness, mode)
	}
	return payload
}

func TestGradeEffortBuiltinPerReviewerLiveDB(t *testing.T) {
	env := newOpEnv(t)
	cases := []gradeEffortCase{
		{
			name:       "R2.1 a mapped cross revision with an effort-less candidate and a defaulted effort is built-in; the unmapped lead is not",
			leadEffort: "medium", crossMapped: true,
			wantLead: false, wantCross: true, wantLeadEffort: "medium", wantCrossEffort: "high",
		},
		{
			name:        "R2.1 a mapped lead revision with a defaulted effort is built-in; the explicit cross effort is not",
			crossEffort: "max", leadMapped: true,
			wantLead: true, wantCross: false, wantLeadEffort: "high", wantCrossEffort: "max",
		},
		{
			name:       "R2.1 both reviewers defaulted and mapped are each built-in",
			leadMapped: true, crossMapped: true,
			wantLead: true, wantCross: true, wantLeadEffort: "high", wantCrossEffort: "high",
		},
		{
			name:            "R2.2 effort-less reviewer revisions are not built-in even with a mapped candidate",
			candidateMapped: true,
			wantLead:        false, wantCross: false, wantLeadEffort: "high", wantCrossEffort: "high",
		},
		{
			name:       "R2.2 a mapped lead beside an effort-less cross revision: the cross is not built-in",
			leadMapped: true, candidateMapped: true,
			wantLead: true, wantCross: false, wantLeadEffort: "high", wantCrossEffort: "high",
		},
		{
			name:       "R2.3 an explicit reviewer effort wins over the reviewer's mapped level",
			leadEffort: "low", crossEffort: "max", leadMapped: true, crossMapped: true,
			wantLead: false, wantCross: false, wantLeadEffort: "low", wantCrossEffort: "max",
		},
		{
			name:       "R2.3 an explicit effort equal to the grading default is still explicit",
			leadEffort: "high", crossEffort: "high", leadMapped: true, crossMapped: true,
			wantLead: false, wantCross: false, wantLeadEffort: "high", wantCrossEffort: "high",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, leadDef := env.newEffortGrade(t)
			if c.leadMapped {
				env.setRevisionMap(t, leadDef.id, gradeClaudeMapLevel)
			}
			if c.crossMapped {
				env.setRevisionMap(t, g.def.id, gradeCodexMapLevel)
			}
			draft, err := g.svc.Create(t.Context(), g.owner, g.effortRequest(c, leadDef))
			if err != nil {
				t.Fatalf("create the eval: %v", err)
			}
			g.view = draft
			leadPin, crossPin := g.storedPins(draft.ID)
			g.wantPinFlag(leadPin, "lead", c.wantLead)
			g.wantPinFlag(crossPin, "cross", c.wantCross)
			// Prove the mapped-candidate case is not vacuous: the trial snapshot froze its own flag for the candidates,
			// while the reviewer pins above stayed independent of it.
			var candidateFlags int
			if err := g.env.pool.QueryRow(t.Context(), `SELECT count(*) FROM evals e, jsonb_each(e.trial_settings -> 'candidates') c
				WHERE e.id = $1 AND c.value -> 'effort_builtin' = 'true'::jsonb`, draft.ID).Scan(&candidateFlags); err != nil {
				t.Fatal(err)
			}
			if wantFlags := map[bool]int{true: 2, false: 0}[c.candidateMapped]; candidateFlags != wantFlags {
				t.Fatalf("candidates with a frozen effort_builtin = %d, want %d", candidateFlags, wantFlags)
			}
			// The reviewer requests are inputs: neither carries a flag the client could set.
			for _, key := range []string{"lead_reviewer", "cross_reviewer"} {
				if req, _ := leadPin[key].(map[string]any); req == nil {
					t.Fatalf("%s missing from the grade config", key)
				} else if _, present := req["effort_builtin"]; present {
					t.Errorf("%s carries effort_builtin; only the pins do", key)
				}
			}

			view, err := g.confirm(draft)
			if err != nil || view.Status != "running" {
				t.Fatalf("confirm: status=%q err=%v", view.Status, err)
			}
			g.view = view
			g.finishTrial(0)
			g.advance()
			lead := g.openGrade()
			leadPayload := g.claimedGrade(lead, "lead")
			if got := derefString(leadPayload.Config.DefaultEffort); got != c.wantLeadEffort {
				t.Errorf("lead default_effort = %q, want %q", got, c.wantLeadEffort)
			}
			if leadPayload.Config.DefaultEffortBuiltin != c.wantLead {
				t.Errorf("lead default_effort_builtin = %v, want %v", leadPayload.Config.DefaultEffortBuiltin, c.wantLead)
			}
			if _, err := g.read(lead); err != nil {
				t.Fatalf("read the lead grade input: %v", err)
			}
			g.ingest(lead, gradeTestResult("5"))
			g.advance()
			cross := g.openGrade()
			crossPayload := g.claimedGrade(cross, "cross")
			if got := derefString(crossPayload.Config.DefaultEffort); got != c.wantCrossEffort {
				t.Errorf("cross default_effort = %q, want %q", got, c.wantCrossEffort)
			}
			if crossPayload.Config.DefaultEffortBuiltin != c.wantCross {
				t.Errorf("cross default_effort_builtin = %v, want %v", crossPayload.Config.DefaultEffortBuiltin, c.wantCross)
			}
		})
	}

	// R2.4: a grade config frozen before the flag existed has neither key and still decodes and claims.
	t.Run("R2.4 an old-shape grade config with no effort_builtin key decodes and ships false", func(t *testing.T) {
		g, leadDef := env.newEffortGrade(t)
		env.setRevisionMap(t, leadDef.id, gradeClaudeMapLevel)
		env.setRevisionMap(t, g.def.id, gradeCodexMapLevel)
		draft, err := g.svc.Create(t.Context(), g.owner, g.effortRequest(gradeEffortCase{}, leadDef))
		if err != nil {
			t.Fatalf("create the eval: %v", err)
		}
		g.view = draft
		leadPin, crossPin := g.storedPins(draft.ID)
		g.wantPinFlag(leadPin, "lead", true)
		g.wantPinFlag(crossPin, "cross", true)
		env.exec(t, `UPDATE evals SET grade_config = (grade_config - 'effort_builtin') #- '{cross_binding,effort_builtin}' WHERE id = $1`, draft.ID)
		leadPin, crossPin = g.storedPins(draft.ID)
		g.wantPinFlag(leadPin, "lead", false)
		g.wantPinFlag(crossPin, "cross", false)

		view, err := g.confirm(draft)
		if err != nil || view.Status != "running" {
			t.Fatalf("confirm the old-shape eval: status=%q err=%v", view.Status, err)
		}
		g.view = view
		g.finishTrial(0)
		g.advance()
		lead := g.openGrade()
		if p := g.claimedGrade(lead, "lead"); p.Config.DefaultEffortBuiltin {
			t.Error("an old-shape lead pin shipped default_effort_builtin")
		}
		if _, err := g.read(lead); err != nil {
			t.Fatalf("read the lead grade input: %v", err)
		}
		g.ingest(lead, gradeTestResult("5"))
		g.advance()
		cross := g.openGrade()
		if p := g.claimedGrade(cross, "cross"); p.Config.DefaultEffortBuiltin {
			t.Error("an old-shape cross pin shipped default_effort_builtin")
		}
	})
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
