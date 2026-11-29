//go:build rollbackevidence

package workersvc

// rollback_evidence_livedb_test.go is the OLD-IMAGE half of the PRD #4540 M2 R14 image-only rollback
// evidence. It is copied into an export of an OLDER commit's workersvc package and run there against a
// database the CANDIDATE has migrated to M2 and populated with real operator_key-bound runs, so it proves
// what the older image's own claim code does with an organization-funded binding it cannot open: it
// refuses the run as stale, delivers nothing, and leaves the binding columns as they were.
//
// It is written ONLY against symbols present at all three commits it runs at: the candidate, the M1 image
// (aaaa7123c) and the pre-M1 image (e15825139, the first parent of the M1 squash merge fc9553a85, which
// added migrations 00551..00553): store.New, Queries.GetRunByID and GetWorkerByID, New, Params,
// SetTxBeginner, SetVault, secretbox.New, vault.NewPostgres, CustodyHoldLimitReader, capability.RecoveryArchiveV1, Service.finishRunClaim, claimRecoveryIdentity.workerID, Service.finishChatClaim,
// Service.Claim, Service.ClaimChat, ClaimPayload, ClaimSecrets.Provider, ChatClaimPayload,
// ChatClaimSecrets.Provider and ClaimProviderBinding's wire fields. It uses no other test file's helper.
//
// Exact command sequence (from the repository root of the candidate checkout; every Go command with
// GOMAXPROCS=1 GOMEMLIMIT=3GiB and -p 1; ONE Go process at a time):
//
//	export UZI_TEST_DATABASE_URL=<dsn of a throwaway postgres:17>      # e.g. the cdr-4540-pg container
//	export UZI_ROLLBACK_EVIDENCE_IDS=$PWD/.uzi/scratch/rollback-evidence/ids.json
//
//	# 1. candidate: seed real operator_key-bound runs (claimed issue, task, chat, judge and job; queued
//	#    issue and chat), write their ids. The seeder ends the process with syscall.Exit(0) so the fixtures'
//	#    cleanups do not delete the rows the old image needs.
//	(cd api && UZI_ROLLBACK_EVIDENCE_SEED=1 go test -p 1 -count=1 -tags rollbackevidence -run TestRollbackEvidenceSeedLiveDB ./internal/workersvc/)
//
//	# 2. OLD image, once per image, from a fresh export of that commit (never run git inside the export):
//	#    git archive <sha> | tar -x -C <snap>; copy THIS file into <snap>/api/internal/workersvc/; delete the
//	#    other *_test.go files there (the harness needs none of them, and they would only add compile
//	#    time); then
//	(cd <snap>/api && UZI_ROLLBACK_EVIDENCE_IMAGE=<label> \
//	    UZI_ROLLBACK_EVIDENCE_OUT=$PWD/../../.uzi/scratch/rollback-evidence/<label>.json \
//	    go test -p 1 -count=1 -v -tags rollbackevidence -run TestRollbackEvidenceOldImageLiveDB ./internal/workersvc/)
//
//	# 3. candidate: assert the recorded outcomes against the database and that the current code handles the
//	#    rows an old image left (re-upgrade survival), once per image result file.
//	(cd api && UZI_ROLLBACK_EVIDENCE_OUT=<the result file> \
//	    go test -p 1 -count=1 -tags rollbackevidence -run TestRollbackEvidenceVerifyLiveDB ./internal/workersvc/)
//
// Steps 2 and 3 are one pass per image. An old image settles the rows it is given, so run step 1 again
// (on a fresh database or alongside the earlier rows) before each image's step 2.

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// rollbackEvidenceIDs is the seed file the candidate writes and the old image reads.
type rollbackEvidenceIDs struct {
	Runs []rollbackEvidenceRun `json:"runs"`
}

type rollbackEvidenceRun struct {
	// Lane is "finish" (a run the candidate already claimed: the older image's finisher is called with
	// exact-claim arguments) or "claim" (a queued run: the older image's public claim path).
	Lane     string `json:"lane"`
	Kind     string `json:"kind"`
	RunID    string `json:"run_id"`
	WorkerID string `json:"worker_id"`
	UserID   string `json:"user_id"`
}

// evidenceCustodyLimit is the custody admission limit the older image's claim path reads (a claim refuses
// without a reader); the value is the settings default's order of magnitude and never reached here.
type evidenceCustodyLimit struct{}

func (evidenceCustodyLimit) CustodyHoldLimit(context.Context) (int32, error) { return 20, nil }

// rollbackEvidenceRow is what the older image did to one run.
type rollbackEvidenceRow struct {
	rollbackEvidenceRun
	Branch           string `json:"branch"`
	Delivered        bool   `json:"delivered"`
	CallError        string `json:"call_error,omitempty"`
	StatusBefore     string `json:"status_before"`
	StatusAfter      string `json:"status_after"`
	HoldReason       string `json:"hold_reason"`
	FailOrigin       string `json:"fail_origin"`
	FailureReason    string `json:"failure_reason"`
	BindingBefore    string `json:"binding_before"`
	BindingAfter     string `json:"binding_after"`
	BindingPreserved bool   `json:"binding_preserved"`
	VendorWritten    bool   `json:"vendor_credential_written"`
}

type rollbackEvidenceResult struct {
	Image string                `json:"image"`
	Rows  []rollbackEvidenceRow `json:"rows"`
}

// rollbackEvidenceRead returns the run's settled state: status, hold, failure origin and reason, the five
// binding columns joined into one comparable string, and whether a vendor credential was recorded.
func rollbackEvidenceRead(ctx context.Context, pool *pgxpool.Pool, id string) (status, hold, origin, reason, binding string, vendor bool, err error) {
	err = pool.QueryRow(ctx, `SELECT status, COALESCE(hold_reason, ''), COALESCE(fail_origin, ''), COALESCE(failure_reason, ''),
	       concat_ws('|', COALESCE(model_provider_id::text, '-'), COALESCE(model_provider_revision::text, '-'),
	                 COALESCE(model_provider_key_mode, '-'), COALESCE(model_provider_key_secret_id::text, '-'),
	                 COALESCE(model_provider_key_rev::text, '-')),
	       anthropic_secret_id IS NOT NULL
	FROM runs WHERE id = $1`, id).Scan(&status, &hold, &origin, &reason, &binding, &vendor)
	return
}

// TestRollbackEvidenceOldImageLiveDB runs in the OLD export. It never builds a credential: the canary a
// payload carries is a plain string, and "delivered" is true only when the older image's finisher or claim
// path hands a non-nil payload back.
func TestRollbackEvidenceOldImageLiveDB(t *testing.T) {
	dsn, idsPath, outPath := os.Getenv("UZI_TEST_DATABASE_URL"), os.Getenv("UZI_ROLLBACK_EVIDENCE_IDS"), os.Getenv("UZI_ROLLBACK_EVIDENCE_OUT")
	if dsn == "" || idsPath == "" || outPath == "" {
		t.Skip("UZI_TEST_DATABASE_URL, UZI_ROLLBACK_EVIDENCE_IDS and UZI_ROLLBACK_EVIDENCE_OUT must be set (see the command sequence at the top of this file)")
	}
	ctx := context.Background()
	raw, err := os.ReadFile(idsPath)
	if err != nil {
		t.Fatal(err)
	}
	var ids rollbackEvidenceIDs
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	if len(ids.Runs) == 0 {
		t.Fatal("the seed file names no runs")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	q := store.New(pool)
	// The fixtures' master key opens the forge PAT every older-image claim opens before it reaches the
	// provider binding it then refuses; it is a test key, never a credential.
	box, err := secretbox.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(q, box, Params{CustodyHoldLimit: evidenceCustodyLimit{}})
	svc.SetVault(vault.NewPostgres(box, pool))
	svc.SetTxBeginner(pool)
	// The canary is spelled out of fragments so no scanner sees one literal; it is never a real credential.
	canary := strings.Join([]string{"rollback", "evidence", "canary", uuid.NewString()}, "-")

	res := rollbackEvidenceResult{Image: os.Getenv("UZI_ROLLBACK_EVIDENCE_IMAGE")}
	for _, r := range ids.Runs {
		row := rollbackEvidenceRow{rollbackEvidenceRun: r}
		runID, err := uuid.Parse(r.RunID)
		if err != nil {
			t.Fatal(err)
		}
		workerID, err := uuid.Parse(r.WorkerID)
		if err != nil {
			t.Fatal(err)
		}
		before, _, _, _, bindBefore, _, err := rollbackEvidenceRead(ctx, pool, r.RunID)
		if err != nil {
			t.Fatalf("read %s run %s: %v", r.Kind, r.RunID, err)
		}
		row.StatusBefore, row.BindingBefore = before, bindBefore
		if !strings.Contains(bindBefore, "operator_key") {
			t.Fatalf("%s run %s is not operator-bound before the old image runs: %s", r.Kind, r.RunID, bindBefore)
		}
		run, err := q.GetRunByID(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		wkr, err := q.GetWorkerByID(ctx, workerID)
		if err != nil {
			t.Fatal(err)
		}
		provider := &ClaimProviderBinding{ProviderID: uuid.NewString(), Revision: 1, Engine: "claude", Credential: canary}
		switch {
		case r.Lane == "finish" && r.Kind == "chat":
			got, ferr := svc.finishChatClaim(ctx, wkr, run, &ChatClaimPayload{RunID: r.RunID, Secrets: ChatClaimSecrets{Provider: provider}})
			row.Delivered = got != nil
			if ferr != nil {
				row.CallError = ferr.Error()
			}
		case r.Lane == "finish":
			got, ferr := svc.finishRunClaim(ctx, run, &ClaimPayload{RunID: r.RunID, Secrets: ClaimSecrets{Provider: provider}}, nil,
				claimRecoveryIdentity{workerID: workerID, recoveryCapable: slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryArchiveV1)})
			row.Delivered = got != nil
			if ferr != nil {
				row.CallError = ferr.Error()
			}
		case r.Lane == "claim" && r.Kind == "chat":
			got, cerr := svc.ClaimChat(ctx, wkr)
			row.Delivered = got != nil
			if cerr != nil {
				row.CallError = cerr.Error()
			}
		case r.Lane == "claim":
			got, cerr := svc.Claim(ctx, wkr, nil)
			row.Delivered = got != nil
			if cerr != nil {
				row.CallError = cerr.Error()
			}
		default:
			t.Fatalf("unknown lane %q", r.Lane)
		}
		var vendor bool
		row.StatusAfter, row.HoldReason, row.FailOrigin, row.FailureReason, row.BindingAfter, vendor, err = rollbackEvidenceRead(ctx, pool, r.RunID)
		if err != nil {
			t.Fatal(err)
		}
		row.VendorWritten = vendor
		row.BindingPreserved = row.BindingAfter == row.BindingBefore
		switch {
		case row.StatusAfter == "paused" && row.HoldReason == "provider_binding_stale":
			row.Branch = "parked:provider_binding_stale"
		case row.StatusAfter == "failed" && row.FailOrigin == "credential_unavailable" && strings.Contains(row.FailureReason, "provider_binding_stale"):
			row.Branch = "failed:credential_unavailable/provider_binding_stale"
		default:
			row.Branch = "other:" + row.StatusAfter + "/" + row.HoldReason + "/" + row.FailOrigin
		}
		res.Rows = append(res.Rows, row)
		t.Logf("EVIDENCE image=%s lane=%s kind=%s run=%s branch=%s delivered=%t binding_preserved=%t vendor_written=%t call_error=%q",
			res.Image, r.Lane, r.Kind, r.RunID, row.Branch, row.Delivered, row.BindingPreserved, row.VendorWritten, row.CallError)

		wantBranch := "parked:provider_binding_stale"
		if r.Kind == "judge" || r.Kind == "job" {
			wantBranch = "failed:credential_unavailable/provider_binding_stale"
		}
		if row.Branch != wantBranch || row.Delivered || row.CallError != "" || !row.BindingPreserved || row.VendorWritten {
			t.Errorf("%s run %s (%s lane): branch=%s delivered=%t error=%q binding preserved=%t vendor credential written=%t; want %s, no delivery, no error, binding preserved, no vendor credential",
				r.Kind, r.RunID, r.Lane, row.Branch, row.Delivered, row.CallError, row.BindingPreserved, row.VendorWritten, wantBranch)
		}
	}
	out, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, out, 0o600); err != nil {
		t.Fatal(err)
	}
}
