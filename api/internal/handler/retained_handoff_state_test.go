package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	handoffS2Body = `{"status":"running","claim_generation":4,"require_no_switch_pending":true}`
	handoffS3Body = `{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"require_claimed_source":true}`
)

func handoffStateReq(body string, caps []string) *http.Request {
	runID := uuid.New()
	req := workerReq(http.MethodPost, body, runID)
	ctx := mw.ContextWithWorker(req.Context(), store.Worker{ID: uuid.New(), UserID: uuid.New(), ProtocolCapabilities: caps})
	return req.WithContext(ctx)
}

func requireHandoffShape400(t *testing.T, name string, body string, caps []string) {
	t.Helper()
	rec := httptest.NewRecorder()
	// protocolStore is the zero fake: a request that reached the service would fail on it, so a
	// typed 400 proves the shape fence fired first.
	h := newProtocolHandler(t, &protocolStore{})
	h.WorkerRunState(rec, handoffStateReq(body, caps))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("%s: status = %d, want 400 (%s)", name, rec.Code, rec.Body.String())
	}
	var got struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Reason != "retained_handoff_shape" {
		t.Fatalf("%s: body %s, want reason retained_handoff_shape", name, rec.Body.String())
	}
}

func TestWorkerStateRetainedHandoffShape(t *testing.T) {
	capable := []string{capability.RetainedGateHandoffV1}
	for name, body := range map[string]string{
		"s2 plus registration evidence":  `{"status":"running","claim_generation":4,"require_no_switch_pending":true,"registration_evidence":{"claim_generation":4,"register_nonce":"n","registration_epoch":1}}`,
		"s2 plus checkpoint publication": `{"status":"running","claim_generation":4,"require_no_switch_pending":true,"checkpoint_publication":{}}`,
		"s2 without generation":          `{"status":"running","require_no_switch_pending":true}`,
		"s2 wrong status":                `{"status":"awaiting_approval","claim_generation":4,"require_no_switch_pending":true}`,
		"s2 false flag":                  `{"status":"running","claim_generation":4,"require_no_switch_pending":false}`,
		"s2 plus s3 flag":                `{"status":"running","claim_generation":4,"require_no_switch_pending":true,"require_claimed_source":true}`,
		"s3 plus witness":                `{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"gate_checkpoint_witness":{"source_head":"a","published_checkpoint":"b"},"require_claimed_source":true}`,
		"s3 plus adopt":                  `{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"adopt_gate_revision":1,"require_claimed_source":true}`,
		"s3 without presentation id":     `{"status":"awaiting_approval","claim_generation":4,"session_id":"s","plan_md":"p","required_capabilities":[],"required_tools":[],"require_claimed_source":true}`,
		"s3 miscased flag":               `{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"Require_Claimed_Source":true}`,
	} {
		requireHandoffShape400(t, name, body, capable)
	}
}

// TestWorkerStateRetainedHandoffSkew pins the rollout: a worker that did not negotiate
// retained_gate_handoff_v1 cannot use either flag, and an api without it would refuse the unknown
// field at its strict decoder, which is why the worker sends the flags only to a capable api.
func TestWorkerStateRetainedHandoffSkew(t *testing.T) {
	for name, body := range map[string]string{"s2": handoffS2Body, "s3": handoffS3Body} {
		requireHandoffShape400(t, name+" without the capability", body, nil)
		requireHandoffShape400(t, name+" with only gate_revision_v1", body, []string{capability.GateRevisionV1})
	}
}
