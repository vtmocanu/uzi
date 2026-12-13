package handler

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// provider_effort_off on the lead-config rows (issue #5115) against Postgres: the marker records
// configuration read from the run's FROZEN provider revision, matched by observed gateway model, then
// requested gateway model, then requested alias (all case-insensitive). Skipped unless
// UZI_TEST_DATABASE_URL is set (./e2e/run-store-it.sh).

const providerOffMap = `{"opus":{"model":"Corp-Opus-1","effort":"off"},"sonnet":{"model":"corp-sonnet-1","effort":"high"},"haiku":{"model":"corp-haiku-1"}}`

// bindProvider inserts a personal provider of the env owner with one revision holding mapJSON and
// binds the run to it, as a claimed provider-bound run is.
func (e *leadOverlayEnv) bindProvider(t *testing.T, run uuid.UUID, mapJSON string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	p, err := e.h.q.InsertModelProvider(ctx, store.InsertModelProviderParams{OwnerUserID: e.owner, Name: "off-" + uuid.NewString()[:8], Engine: "claude"})
	if err != nil {
		t.Fatalf("insert provider: %v", err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `UPDATE runs SET model_provider_id = NULL, model_provider_revision = NULL,
		    model_provider_key_mode = NULL, model_provider_key_secret_id = NULL, model_provider_key_rev = NULL WHERE model_provider_id = $1`, p.ID)
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM model_providers WHERE id = $1`, p.ID)
	})
	if err := e.h.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", BaseUrl: "https://gw.example.test/anthropic", AuthStyle: "bearer", ModelMap: []byte(mapJSON),
	}); err != nil {
		t.Fatalf("insert revision: %v", err)
	}
	cliMustExec(t, e.pool, `UPDATE runs SET model_provider_id = $2, model_provider_revision = 1, model_provider_key_mode = 'user_key',
	    model_provider_key_secret_id = $3, model_provider_key_rev = 1 WHERE id = $1`, run, p.ID, uuid.New())
	return p.ID
}

func TestRunLeadConfigProviderEffortOffLiveDB(t *testing.T) {
	e := newLeadOverlayEnv(t)
	post := func(run uuid.UUID, requested, observed any) {
		e.mustPost(t, run, map[string]any{
			"requested_model": requested, "requested_model_source": "user_default",
			"observed_model": observed, "observed_model_evidence": map[bool]any{true: "claude_init", false: nil}[observed != nil],
		})
	}
	cases := []struct {
		name      string
		requested any
		observed  any
		want      bool
	}{
		{"observed gateway name, case-insensitive", "sonnet", "CORP-opus-1", true},
		{"observed gateway name of a level entry wins over a requested off alias", "opus", "corp-sonnet-1", false},
		{"observed gateway name of an effort-less entry", "opus", "corp-haiku-1", false},
		{"requested gateway name when nothing is observed", "CORP-OPUS-1", nil, true},
		{"requested gateway name when the observed one is unmapped", "corp-opus-1", "unmapped", true},
		{"requested alias", "opus", nil, true},
		{"requested alias, case-insensitive", "OPUS", nil, true},
		{"requested alias of a level entry", "sonnet", nil, false},
		{"requested alias of an effort-less entry", "haiku", nil, false},
		{"nothing matches", "other", "unmapped", false},
	}
	for _, c := range cases {
		run := e.seed(t, overlayRun{})
		e.bindProvider(t, run, providerOffMap)
		post(run, c.requested, c.observed)
		lc := e.dto(t, run).LeadConfig
		if lc == nil || len(lc.Phases) != 1 {
			t.Fatalf("%s: lead_config = %+v", c.name, lc)
		}
		if got := lc.Phases[0].ProviderEffortOff; got != c.want {
			t.Errorf("%s: GetRun provider_effort_off = %v, want %v", c.name, got, c.want)
		}
		h := e.mustHistory(t, run)
		if len(h.Entries) != 1 || h.Entries[0].ProviderEffortOff != c.want {
			t.Errorf("%s: history entries = %+v, want provider_effort_off %v", c.name, h.Entries, c.want)
		}
	}

	// A run with no provider binding never sets it, whatever its model names.
	unbound := e.seed(t, overlayRun{})
	post(unbound, "opus", "Corp-Opus-1")
	if lc := e.dto(t, unbound).LeadConfig; lc == nil || len(lc.Phases) != 1 || lc.Phases[0].ProviderEffortOff {
		t.Errorf("unbound run: lead_config = %+v, want provider_effort_off unset", lc)
	}

	// The marker is read from the run's frozen revision, not the provider's current one: a later revision
	// that drops off does not unset it.
	frozen := e.seed(t, overlayRun{})
	pid := e.bindProvider(t, frozen, providerOffMap)
	if err := e.h.q.InsertModelProviderRevision(context.Background(), store.InsertModelProviderRevisionParams{
		ProviderID: pid, Revision: 2, Protocol: "anthropic_messages", BaseUrl: "https://gw.example.test/anthropic", AuthStyle: "bearer",
		ModelMap: []byte(`{"opus":{"model":"Corp-Opus-1"},"haiku":{"model":"corp-haiku-1"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, e.pool, `UPDATE model_providers SET current_revision = 2 WHERE id = $1`, pid)
	post(frozen, "opus", nil)
	if lc := e.dto(t, frozen).LeadConfig; lc == nil || len(lc.Phases) != 1 || !lc.Phases[0].ProviderEffortOff {
		t.Errorf("frozen revision: lead_config = %+v, want provider_effort_off from revision 1", lc)
	}
}
