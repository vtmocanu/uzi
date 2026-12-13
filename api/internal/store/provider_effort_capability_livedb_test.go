package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115 D5: a provider-bound run whose pinned model_provider_revisions row carries any per-model
// `effort` key in its model_map needs a worker advertising provider_model_effort_v1. These tests seed the
// stored document directly (raw JSONB, bypassing the write-path validation) so a malformed value is exercised
// the way a stored legacy or hand-edited document would reach the claim path. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (e2e/run-store-it.sh).

const providerModelEffortCap = "provider_model_effort_v1"

// effortAgreementCases are stored model_map documents with the owner's rule written out per case: whether the
// worker capability is required (an effort key is PRESENT on any entry, whatever its value).
var effortAgreementCases = []struct {
	name, raw string
	required  bool
}{
	{"effort absent", `{"haiku":{"model":"m"}}`, false},
	{"a valid level", `{"haiku":{"model":"m","effort":"high"}}`, true},
	{"off", `{"haiku":{"model":"m","effort":"off"}}`, true},
	{"an empty string", `{"haiku":{"model":"m","effort":""}}`, true},
	{"a null", `{"haiku":{"model":"m","effort":null}}`, true},
	{"a wrong type (number)", `{"haiku":{"model":"m","effort":3}}`, true},
	{"the key on only the second entry", `{"haiku":{"model":"m"},"opus":{"model":"o","effort":"low"}}`, true},
}

// insertRawRevision stores a model_map document verbatim as a new revision of the provider.
func insertRawRevision(fx *fleetFixture, provider uuid.UUID, revision int32, rawMap string) {
	fx.t.Helper()
	if err := fx.q.InsertModelProviderRevision(fx.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: provider, Revision: revision, Protocol: "anthropic_messages", BaseUrl: "https://gw.example.com/anthropic",
		AuthStyle: "bearer", ModelMap: []byte(rawMap),
	}); err != nil {
		fx.t.Fatalf("insert revision %d: %v", revision, err)
	}
}

// pinEffortRevision re-pins a bound run to a new revision of its provider carrying rawMap.
func pinEffortRevision(fx *fleetFixture, run uuid.UUID, rawMap string) {
	fx.t.Helper()
	var provider uuid.UUID
	if err := fx.pool.QueryRow(fx.ctx, `SELECT model_provider_id FROM runs WHERE id = $1`, run).Scan(&provider); err != nil {
		fx.t.Fatal(err)
	}
	insertRawRevision(fx, provider, 2, rawMap)
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET model_provider_revision = 2 WHERE id = $1`, run)
}

// helperAdmits calls fn_provider_effort_protocol_admits directly.
func helperAdmits(fx *fleetFixture, caps []string, provider pgtype.UUID, revision pgtype.Int4) bool {
	fx.t.Helper()
	if caps == nil {
		caps = []string{}
	}
	var admits bool
	if err := fx.pool.QueryRow(fx.ctx, `SELECT fn_provider_effort_protocol_admits($1::text[], $2::uuid, $3::int)`, caps, provider, revision).Scan(&admits); err != nil {
		fx.t.Fatalf("fn_provider_effort_protocol_admits: %v", err)
	}
	return admits
}

// The SQL helper and the Go presence check agree on every stored shape: the capability is required exactly when
// the key is present, and a worker advertising it is admitted on every shape. The unbound run and the missing
// revision both admit.
func TestProviderEffortHelperAgreesWithGoLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	p := newProvider(fx.ctx, t, fx.q, fx.userID, "effort-agreement-"+uuid.NewString())
	provider := pgtype.UUID{Bytes: p.ID, Valid: true}
	withCap := []string{providerModelEffortCap}
	unrelated := []string{claudeProviderCap, "codex_provider_operator_v1"}
	for i, tc := range effortAgreementCases {
		revision := int32(i + 2)
		insertRawRevision(fx, p.ID, revision, tc.raw)
		rev := pgtype.Int4{Int32: revision, Valid: true}
		if got := providers.ModelMapJSONHasEffort([]byte(tc.raw)); got != tc.required {
			t.Errorf("%s: providers.ModelMapJSONHasEffort = %v, want %v", tc.name, got, tc.required)
		}
		// The production gate: the claim path decodes the stored map into providers.ModelMap and asks HasEffortKey.
		var decoded providers.ModelMap
		if err := json.Unmarshal([]byte(tc.raw), &decoded); err != nil {
			t.Fatalf("%s: decode the stored map as the claim path does: %v", tc.name, err)
		}
		if got := decoded.HasEffortKey(); got != tc.required {
			t.Errorf("%s: providers.ModelMap.HasEffortKey = %v, want %v", tc.name, got, tc.required)
		}
		if got := helperAdmits(fx, nil, provider, rev); got != !tc.required {
			t.Errorf("%s: a worker with no capabilities is admitted = %v, want %v", tc.name, got, !tc.required)
		}
		if got := helperAdmits(fx, unrelated, provider, rev); got != !tc.required {
			t.Errorf("%s: a worker with other provider capabilities is admitted = %v, want %v", tc.name, got, !tc.required)
		}
		if !helperAdmits(fx, withCap, provider, rev) {
			t.Errorf("%s: a worker advertising %s is refused", tc.name, providerModelEffortCap)
		}
	}
	// A key spelled differently from "effort" is invisible to the case-sensitive SQL presence test, so SQL admits an
	// incapable worker; the production decode counts it as an INVALID effort, which the claim path's validation
	// refuses for every worker (TestMisspelledEffortKeyIsRefused), so the two never disagree into a requeue loop.
	misspelled := `{"haiku":{"model":"m","Effort":"high"}}`
	insertRawRevision(fx, p.ID, 100, misspelled)
	if !helperAdmits(fx, nil, provider, pgtype.Int4{Int32: 100, Valid: true}) {
		t.Error("misspelled key: the SQL helper requires the capability, want it admitted (case-sensitive presence)")
	}
	var misdecoded providers.ModelMap
	if err := json.Unmarshal([]byte(misspelled), &misdecoded); err != nil {
		t.Fatal(err)
	}
	if providers.ValidateModelMapForEngine("claude", misdecoded) == nil {
		t.Error("misspelled key: the claim path's validation accepts the stored map, want it refused for every worker")
	}
	if !helperAdmits(fx, nil, pgtype.UUID{}, pgtype.Int4{}) {
		t.Error("an unbound run (NULL provider) is refused")
	}
	if !helperAdmits(fx, nil, provider, pgtype.Int4{Int32: 999, Valid: true}) {
		t.Error("a missing revision is refused (documented: it admits, the claim path refuses an unresolvable binding by its own checks)")
	}
}

// ClaimRun, the provider-bound health count and the ephemeral-demand trigger apply the term: an effort-bearing
// provider run is not offered to a worker without the capability and is to one advertising it; an effort-less
// provider run is offered to both.
func TestProviderEffortCapabilityLiveDB(t *testing.T) {
	oldCaps := []string{claudeProviderCap}
	newCaps := []string{claudeProviderCap, providerModelEffortCap}
	const effortMap = `{"haiku":{"model":"corp-haiku","effort":"high"}}`

	t.Run("ClaimRun: an effort-bearing provider run needs the capability", func(t *testing.T) {
		fx := newFleetFixture(t)
		run := boundIssue(fx)
		pinEffortRevision(fx, run, effortMap)
		old := fx.jobWorker("old", capOf(4), false, oldCaps...)
		got, err := providerJudgeClaim(fx, old, oldCaps)
		wantNoClaim(t, got, err, "worker without "+providerModelEffortCap+", effort-bearing provider run")
		wantQueuedUntouched(fx, run, "after the refused claim")
		upgraded := fx.jobWorker("upgraded", capOf(4), false, newCaps...)
		got, err = providerJudgeClaim(fx, upgraded, newCaps)
		wantClaim(t, got, err, run, "worker advertising "+providerModelEffortCap+", effort-bearing provider run")
	})

	t.Run("ClaimRun: an effort-less provider run is claimable by both", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			caps []string
		}{{"without the capability", oldCaps}, {"with the capability", newCaps}} {
			fx := newFleetFixture(t)
			run := boundIssue(fx)
			pinEffortRevision(fx, run, `{"haiku":{"model":"corp-haiku"}}`)
			w := fx.jobWorker("w", capOf(4), false, tc.caps...)
			got, err := providerJudgeClaim(fx, w, tc.caps)
			wantClaim(t, got, err, run, "effort-less provider run, worker "+tc.name)
		}
	})

	t.Run("ClaimRun: a malformed effort value still needs the capability (fail closed)", func(t *testing.T) {
		fx := newFleetFixture(t)
		run := boundIssue(fx)
		pinEffortRevision(fx, run, `{"haiku":{"model":"corp-haiku","effort":null}}`)
		old := fx.jobWorker("old", capOf(4), false, oldCaps...)
		got, err := providerJudgeClaim(fx, old, oldCaps)
		wantNoClaim(t, got, err, "worker without the capability, effort null")
	})

	t.Run("CountOnlineWorkersSatisfyingProvider: the revision's effort keys narrow the count", func(t *testing.T) {
		fx := newFleetFixture(t)
		run := boundIssue(fx)
		pinEffortRevision(fx, run, effortMap)
		var provider pgtype.UUID
		var revision pgtype.Int4
		if err := fx.pool.QueryRow(fx.ctx, `SELECT model_provider_id, model_provider_revision FROM runs WHERE id = $1`, run).Scan(&provider, &revision); err != nil {
			t.Fatal(err)
		}
		count := func(withRevision bool) int64 {
			p := store.CountOnlineWorkersSatisfyingProviderParams{UserID: fx.userID, Engine: "claude", Kind: "issue"}
			if withRevision {
				p.ModelProviderID, p.ModelProviderRevision = provider, revision
			}
			n, err := fx.q.CountOnlineWorkersSatisfyingProvider(fx.ctx, p)
			if err != nil {
				t.Fatalf("CountOnlineWorkersSatisfyingProvider: %v", err)
			}
			return n
		}
		fx.jobWorker("old", capOf(4), false, oldCaps...)
		if got := count(true); got != 0 {
			t.Errorf("with the revision and only a worker without the capability: count = %d, want 0", got)
		}
		if got := count(false); got != 1 {
			t.Errorf("without the revision (the ordinary provider question): count = %d, want 1", got)
		}
		fx.jobWorker("upgraded", capOf(4), false, newCaps...)
		if got := count(true); got != 1 {
			t.Errorf("with the revision and one worker advertising the capability: count = %d, want 1", got)
		}
	})

	t.Run("ListUnplaceableQueuedRunsForEphemeral: the placement function applies the term", func(t *testing.T) {
		fx := newFleetFixture(t)
		optInEphemeral(fx)
		old := fx.jobWorker("old", capOf(1), false, oldCaps...)
		effort := queuedRunWithCaps(fx, []string{})
		bindRunToProvider(fx, effort, "effort-"+uuid.NewString())
		pinEffortRevision(fx, effort, effortMap)
		plain := queuedRunWithCaps(fx, []string{})
		bindRunToProvider(fx, plain, "plain-"+uuid.NewString())
		got := unplaceableRunIDs(fx)
		if !got[effort] {
			t.Errorf("effort-bearing provider run %s not listed although the only worker lacks %s", effort, providerModelEffortCap)
		}
		if got[plain] {
			t.Errorf("effort-less provider run %s listed although the worker can claim it", plain)
		}
		mustExec(fx.ctx, fx.t, fx.pool, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, old, newCaps)
		if got := unplaceableRunIDs(fx); got[effort] || got[plain] {
			t.Errorf("after the worker advertises %s: effort run listed=%t, plain run listed=%t, want false, false", providerModelEffortCap, got[effort], got[plain])
		}
	})
}

// ClaimRun applies the effort term to every run kind and claim shape that reaches a provider-bound claim, not
// only a fresh issue run: an inherited mr_rework (a provider binding frozen from its target), a resumed run (a
// queued run that already ran once), and a judge. Each is withheld from a worker without the capability, left
// queued and untouched, and handed to one advertising it. The issue run is the control the rest of this file
// already covers.
func TestProviderEffortCapabilityRunKindsLiveDB(t *testing.T) {
	const effortMap = `{"haiku":{"model":"corp-haiku","effort":"high"}}`
	oldCaps := []string{claudeProviderCap, claudeProviderJudgeCap}
	newCaps := append(append([]string(nil), oldCaps...), providerModelEffortCap)

	for _, tc := range []struct {
		name string
		seed func(fx *fleetFixture) uuid.UUID
	}{
		{"inherited mr_rework", func(fx *fleetFixture) uuid.UUID {
			target := fx.queuedRun()
			mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET status = 'cancelled' WHERE id = $1`, target)
			id := uuid.New()
			mustExec(fx.ctx, fx.t, fx.pool,
				`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind, harness, pipeline_ref, mr_iid, target_run_id)
				 VALUES ($1, $2, $3, NULL, 't', 'd', 'queued', 'mr_rework', 'claude', 'refs/heads/agent/issue-1', 7, $4)`,
				id, fx.userID, fx.repoID, target)
			bindRunToProvider(fx, id, "rw-"+uuid.NewString())
			mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET status_since = now() - interval '1 hour' WHERE id = $1`, id)
			return id
		}},
		{"resumed run", func(fx *fleetFixture) uuid.UUID {
			id := boundIssue(fx)
			// A run that ran once and went back to queued: a session, a start and a spent generation. The
			// claim generation stays 0 so wantQueuedUntouched keeps its meaning.
			mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET session_id = 'sess-resumed', started_at = now() - interval '2 hours', first_started_at = now() - interval '2 hours' WHERE id = $1`, id)
			return id
		}},
		{"judge", func(fx *fleetFixture) uuid.UUID { return boundJudge(fx, time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFleetFixture(t)
			run := tc.seed(fx)
			pinEffortRevision(fx, run, effortMap)
			old := fx.jobWorker("old", capOf(4), false, oldCaps...)
			got, err := providerJudgeClaim(fx, old, oldCaps)
			wantNoClaim(t, got, err, "worker without "+providerModelEffortCap+", effort-bearing "+tc.name)
			wantQueuedUntouched(fx, run, "after the refused claim")
			upgraded := fx.jobWorker("upgraded", capOf(4), false, newCaps...)
			got, err = providerJudgeClaim(fx, upgraded, newCaps)
			wantClaim(t, got, err, run, "worker advertising "+providerModelEffortCap+", effort-bearing "+tc.name)
		})
	}
}
