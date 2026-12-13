package workersvc

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115: the eval trial settings snapshot freezes whether a candidate's effort is uzi's built-in
// default, ONLY when the candidate's frozen provider revision maps a level, and the claim ships it as
// default_effort_builtin. Run via ./e2e/run-store-it.sh.

const (
	evalMapUnpinned  = pvDefaultMap
	evalMapPinnedLow = `{"opus":{"model":"corp-opus"},"sonnet":{"model":"corp-sonnet"},"haiku":{"model":"corp-haiku","effort":"low"}}`
	evalMapOffOnly   = `{"opus":{"model":"corp-opus","effort":"off"},"sonnet":{"model":"corp-sonnet"},"haiku":{"model":"corp-haiku"}}`
)

// legacyEvalCandidateSettings is the V1 candidate shape every replica before the built-in flag decodes
// with: no effort_builtin member.
type legacyEvalCandidateSettings struct {
	Harness      string       `json:"harness"`
	PinnedModel  string       `json:"pinned_model"`
	PinnedEffort string       `json:"pinned_effort"`
	Model        *string      `json:"model"`
	Effort       *string      `json:"effort"`
	Agents       []ClaimAgent `json:"agents"`
}

// legacyExactDecode is the older replica's exact-V1 check (DecodeEvalTrialSettings before the flag): decode
// into the old candidate shape, re-encode, and require the stored object to equal the re-encoding.
func legacyExactDecode(t *testing.T, raw []byte) bool {
	t.Helper()
	var shape struct {
		Candidates map[string]legacyEvalCandidateSettings `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Candidates map[string]any `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(shape)
	if err != nil {
		t.Fatal(err)
	}
	var canonical struct {
		Candidates map[string]any `json:"candidates"`
	}
	if err := json.Unmarshal(encoded, &canonical); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(stored.Candidates, canonical.Candidates)
}

type frozenEvalTrial struct {
	run      uuid.UUID
	settings []byte
}

// admitFrozenEvalTrial freezes the trial settings through the production FreezeEvalTrialSettings for one
// provider-bound candidate and admits its trial, so the claim reads the stored snapshot.
func admitFrozenEvalTrial(t *testing.T, pf *pcFix, pinnedEffort, modelMap, ownerEffort string) frozenEvalTrial {
	t.Helper()
	ctx := pf.env.ctx
	pf.rotate()
	pf.env.exec(`UPDATE model_provider_revisions SET model_map = $2::jsonb WHERE provider_id = $1 AND revision = 1`, pf.provider, modelMap)
	pf.env.exec(`UPDATE users SET default_effort = $2 WHERE id = $1`, pf.userID, pgconv.TextOrNull(ownerEffort))
	params := store.CreateEvalCandidateParams{
		Label: "a", Harness: "claude", Model: "haiku", Effort: pinnedEffort, Trials: 1,
		ProviderID: pgconv.UUID(pf.provider), ProviderRevision: pgtype.Int4{Int32: 1, Valid: true},
		ProviderKeyMode: pgconv.TextOrNull("user_key"), ProviderKeySecretID: pgconv.UUID(pf.key),
		ProviderKeyRev: pgtype.Int8{Int64: pf.keyRev(t), Valid: true},
	}
	settings, err := pf.svc.FreezeEvalTrialSettings(ctx, pf.env.q, pf.userID, pf.repoID, 7200, []store.CreateEvalCandidateParams{params})
	if err != nil {
		t.Fatalf("freeze the trial settings: %v", err)
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pf.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockSecretMutationShared(ctx, tx, pf.userID); err != nil {
		t.Fatal(err)
	}
	q := pf.env.q.WithTx(tx)
	eval, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: pf.userID, RepoID: pf.repoID, IdempotencyKey: "trial-" + uuid.NewString(),
		IssueIid: 42, IssueTitle: "frozen title", IssueBody: "frozen body",
		IssueDigest: strings.Repeat("b", 64), BaseSha: strings.Repeat("a", 40),
		MaxTrials: 1, TrialWallSeconds: 7200, AdmissionSummary: []byte("{}"), TrialSettings: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	params.EvalID = eval.ID
	candidate, err := q.CreateEvalCandidate(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: eval.ID, OwnerUserID: pf.userID, Revision: eval.Revision}); err != nil {
		t.Fatal(err)
	}
	trial, err = q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{
		TrialID: trial.ID, OwnerUserID: pf.userID,
		BudgetMaxIterations: pgtype.Int4{Int32: settings.MaxIterations, Valid: settings.MaxIterations > 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return frozenEvalTrial{run: uuid.UUID(trial.RunID.Bytes), settings: raw}
}

func TestEvalTrialEffortBuiltinSnapshotAndClaimLiveDB(t *testing.T) {
	cases := []struct {
		name        string
		pinned      string
		modelMap    string
		ownerEffort string
		wantWritten bool // effort_builtin present in the snapshot, and shipped as default_effort_builtin
		wantEffort  string
	}{
		{name: "unpinned, built-in, a mapped level: written and shipped", modelMap: evalMapPinnedLow, wantWritten: true, wantEffort: "medium"},
		{name: "a pinned candidate effort is explicit even with a mapped level", pinned: "high", modelMap: evalMapPinnedLow, wantEffort: "high"},
		{name: "an explicit owner level is explicit even with a mapped level", modelMap: evalMapPinnedLow, ownerEffort: "low", wantEffort: "low"},
		{name: "a map with no level keeps the snapshot byte-identical", modelMap: evalMapUnpinned, wantEffort: "medium"},
		{name: "an off entry is not a level", modelMap: evalMapOffOnly, wantEffort: "medium"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pf := newPCFix(t)
			frozen := admitFrozenEvalTrial(t, pf, tc.pinned, tc.modelMap, tc.ownerEffort)

			var snap struct {
				Candidates map[string]map[string]any `json:"candidates"`
			}
			if err := json.Unmarshal(frozen.settings, &snap); err != nil {
				t.Fatal(err)
			}
			cand := snap.Candidates["a"]
			if _, present := cand["effort_builtin"]; present != tc.wantWritten {
				t.Fatalf("snapshot effort_builtin present = %v, want %v: %s", present, tc.wantWritten, frozen.settings)
			}
			if !tc.wantWritten {
				// Unflagged snapshots keep the exact legacy member set, so an older replica's exact-shape decode accepts them.
				if !legacyExactDecode(t, frozen.settings) {
					t.Fatalf("the snapshot does not decode on the legacy canonical shape: %s", frozen.settings)
				}
			}

			// The stored row decodes through the production exact-V1 decode, and the flag round-trips.
			settings, err := DecodeEvalTrialSettings(frozen.settings, 1, 7200)
			if err != nil || settings == nil {
				t.Fatalf("DecodeEvalTrialSettings: %v", err)
			}
			if got := settings.Candidates["a"]; got.EffortBuiltin != tc.wantWritten {
				t.Fatalf("decoded EffortBuiltin = %v, want %v", got.EffortBuiltin, tc.wantWritten)
			}
			reencoded, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			var before, after any
			_ = json.Unmarshal(frozen.settings, &before)
			_ = json.Unmarshal(reencoded, &after)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("the snapshot does not round-trip:\n%s\n%s", frozen.settings, reencoded)
			}

			// The claim ships the frozen flag as default_effort_builtin.
			enableEvalClaim(pf)
			// The mapped revision carries an effort key (an off entry included), which the claim offers only to a
			// worker advertising provider_model_effort_v1 (issue #5115 D5).
			pf.env.exec(`UPDATE workers SET protocol_capabilities = array_append(protocol_capabilities, 'provider_model_effort_v1') WHERE id = $1`, pf.workerID)
			pf.svc.SetEvalTrialSettler(func(_ context.Context, _ pgx.Tx, _ store.Worker, _ store.Eval, _ store.EvalTrial, _ store.Run, status, reason string) error {
				t.Errorf("the trial claim was refused and settled %s: %s", status, reason)
				return nil
			})
			payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
			if err != nil || payload == nil {
				t.Fatalf("claim: payload=%t err=%v", payload != nil, err)
			}
			if payload.RunID != frozen.run.String() || payload.Kind != "eval_trial" {
				t.Fatalf("claimed %s kind %q, want the admitted eval trial %s", payload.RunID, payload.Kind, frozen.run)
			}
			if got := derefOr(payload.Config.DefaultEffort, ""); got != tc.wantEffort {
				t.Fatalf("default_effort = %q, want %q", got, tc.wantEffort)
			}
			if payload.Config.DefaultEffortBuiltin != tc.wantWritten {
				t.Errorf("DefaultEffortBuiltin = %v, want %v", payload.Config.DefaultEffortBuiltin, tc.wantWritten)
			}
			if got := derefOr(payload.Config.DefaultEffortSource, ""); got != "run_override" {
				t.Errorf("default_effort_source = %q, want run_override (unchanged for eval trials)", got)
			}
			requireBuiltinKey(t, tc.name, effortWireObject(t, payload.Config), "default_effort_builtin", tc.wantWritten)
		})
	}
}
