package evalsvc

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	reservationPendingKey  = `"publication_reservation_pending":true`
	awaitingObservationKey = `"awaiting_observation":true`
)

// reportWire returns the JSON the report endpoint would serve, so assertions
// are on the wire shape rather than on Go field names.
func reportWire(t *testing.T, svc *Service, owner, id uuid.UUID) (Report, string) {
	t.Helper()
	report, err := svc.Report(t.Context(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return report, string(raw)
}

func wantKey(t *testing.T, label, raw, key string, want bool) {
	t.Helper()
	if got := strings.Contains(raw, key); got != want {
		t.Fatalf("%s: %s present = %v, want %v in %s", label, key, got, want, raw)
	}
}

// newReservationReportFixture builds a confirmed, completed eval with one
// settled and scanned trial, a draft-PR settings row and no publications.
func newReservationReportFixture(t *testing.T) artifactFixture {
	t.Helper()
	artifact := testArtifact(t)
	f := newArtifactFixture(t, artifact.BaseSHA, 0)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE forge_connections SET forge_type='github', base_url='https://api.github.com',
		last_verified_at=now() WHERE user_id=$1`, f.worker.UserID)
	exec(`UPDATE repos SET web_url='https://github.com/example/eval', forge_project_id=481100000043
		WHERE id=(SELECT repo_id FROM evals WHERE id=$1)`, f.evalID)
	exec(`INSERT INTO eval_publication_settings (eval_id, eval_revision, policy_revision, connection_id,
		forge_origin, forge_project_id, target_ref)
		SELECT e.id, e.revision, 0, r.connection_id, 'https://api.github.com', r.forge_project_id, 'refs/heads/main'
		FROM evals e JOIN repos r ON r.id=e.repo_id WHERE e.id=$1`, f.evalID)
	_, digest, err := artifact.validate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	artifact.PublicationScanProof = fmt.Sprintf("v1:%s:%d:%s", f.runID, artifact.ClaimGeneration, digest)
	if receipt, err := f.svc.IngestArtifact(ctx, f.worker, f.runID, artifact); err != nil || receipt.ID == uuid.Nil {
		t.Fatalf("ingest artifact = %+v, %v", receipt, err)
	}
	exec(`UPDATE evals SET status='completed' WHERE id=$1`, f.evalID)
	return f
}

func reservationDue(t *testing.T, f artifactFixture) bool {
	t.Helper()
	rows, err := f.q.ListDueEvalPublicationBatches(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == f.evalID && row.OwnerUserID == f.worker.UserID {
			return true
		}
	}
	return false
}

func TestPublicationReportReservationPendingLiveDB(t *testing.T) {
	f := newReservationReportFixture(t)
	ctx := t.Context()
	owner := f.worker.UserID
	runtime := publicationRuntime{Service: f.svc}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	_, raw := reportWire(t, f.svc, owner, f.evalID)
	wantKey(t, "settled trials, no rows", raw, reservationPendingKey, true)

	// An unsettled sibling trial keeps the batch pending, as the scheduler retries it.
	exec(`UPDATE evals SET max_trials=5, trial_settings='{"version":1}' WHERE id=$1`, f.evalID)
	var candidateID uuid.UUID
	if err := f.pool.QueryRow(ctx, `UPDATE eval_candidates SET trials=2 WHERE eval_id=$1 RETURNING id`,
		f.evalID).Scan(&candidateID); err != nil {
		t.Fatal(err)
	}
	sibling, err := f.q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidateID, Ordinal: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, raw = reportWire(t, f.svc, owner, f.evalID)
	wantKey(t, "unsettled trial", raw, reservationPendingKey, true)
	if reservationDue(t, f) {
		t.Fatal("unsettled trial entered the due queue")
	}
	exec(`DELETE FROM eval_trials WHERE id=$1`, sibling.ID)
	exec(`UPDATE eval_candidates SET trials=1 WHERE id=$1`, candidateID)

	if !reservationDue(t, f) {
		t.Fatal("pending report is not backed by a due batch")
	}
	if err := runtime.reserve(ctx, owner, f.evalID); err != nil {
		t.Fatal(err)
	}
	report, raw := reportWire(t, f.svc, owner, f.evalID)
	if len(report.Publications) != 1 {
		t.Fatalf("reserve wrote %d publications", len(report.Publications))
	}
	wantKey(t, "after reservation", raw, reservationPendingKey, false)

	// Rows exist, so a due retry timestamp no longer means reservation is pending.
	exec(`UPDATE eval_publication_settings SET reservation_retry_at=now() WHERE eval_id=$1`, f.evalID)
	_, raw = reportWire(t, f.svc, owner, f.evalID)
	wantKey(t, "rows and due retry", raw, reservationPendingKey, false)
}

func TestPublicationReportReservationSettledLiveDB(t *testing.T) {
	t.Run("scheduler marks the batch ineligible", func(t *testing.T) {
		f := newReservationReportFixture(t)
		ctx := t.Context()
		owner := f.worker.UserID
		if _, err := f.pool.Exec(ctx, `UPDATE eval_trials SET publication_scanned_at=NULL, publication_scan_digest=NULL WHERE id=$1`, f.trialID); err != nil {
			t.Fatal(err)
		}
		_, raw := reportWire(t, f.svc, owner, f.evalID)
		wantKey(t, "before the scheduler runs", raw, reservationPendingKey, true)
		if err := (publicationRuntime{Service: f.svc}).reserve(ctx, owner, f.evalID); err != nil {
			t.Fatal(err)
		}
		report, raw := reportWire(t, f.svc, owner, f.evalID)
		if report.PublicationReason != "publication_scan_unverified" || len(report.Publications) != 0 {
			t.Fatalf("scheduler outcome reason=%q publications=%d", report.PublicationReason, len(report.Publications))
		}
		wantKey(t, "terminal reason with the sentinel", raw, reservationPendingKey, false)
	})
	t.Run("settings cancelled", func(t *testing.T) {
		f := newReservationReportFixture(t)
		if _, err := f.pool.Exec(t.Context(), `UPDATE eval_publication_settings SET cancelled_at=now() WHERE eval_id=$1`, f.evalID); err != nil {
			t.Fatal(err)
		}
		_, raw := reportWire(t, f.svc, f.worker.UserID, f.evalID)
		wantKey(t, "cancelled settings", raw, reservationPendingKey, false)
	})
	t.Run("local only eval has no settings", func(t *testing.T) {
		f := newReservationReportFixture(t)
		if _, err := f.pool.Exec(t.Context(), `DELETE FROM eval_publication_settings WHERE eval_id=$1`, f.evalID); err != nil {
			t.Fatal(err)
		}
		_, raw := reportWire(t, f.svc, f.worker.UserID, f.evalID)
		wantKey(t, "no settings row", raw, reservationPendingKey, false)
	})
	t.Run("draft and cancelled evals", func(t *testing.T) {
		for status, update := range map[string]string{
			"draft":     `UPDATE evals SET status='draft', finished_at=NULL WHERE id=$1`,
			"cancelled": `UPDATE evals SET status='cancelled' WHERE id=$1`,
		} {
			f := newReservationReportFixture(t)
			if _, err := f.pool.Exec(t.Context(), update, f.evalID); err != nil {
				t.Fatal(err)
			}
			_, raw := reportWire(t, f.svc, f.worker.UserID, f.evalID)
			wantKey(t, status+" eval", raw, reservationPendingKey, false)
		}
	})
}
