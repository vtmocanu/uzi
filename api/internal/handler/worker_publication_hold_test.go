package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4838: with no transaction beginner wired, a publication_forge_auth_rejected report is
// refused 503 and nothing is written. protocolStore embeds the Store interface, so any write
// (SetRunFailed, a park) would panic instead of returning.
func TestWorkerRunStateAuthHoldWithoutTxBeginnerIs503(t *testing.T) {
	runID := uuid.New()
	h := newProtocolHandler(t, &protocolStore{ownedRun: store.Run{ID: runID, Status: "running", ClaimGeneration: 1, Kind: "issue"}})
	body := `{"status":"recovery_wait","recovery_cause":"forge_unreachable","recovery_phase":"publication","publication_hold_reason":"publication_forge_auth_rejected","claim_generation":1}`
	rec := httptest.NewRecorder()
	h.WorkerRunState(rec, workerReq(http.MethodPost, body, runID))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body %q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "publication_hold_unavailable") {
		t.Fatalf("body %q lacks the publication_hold_unavailable reason", rec.Body.String())
	}
}
