package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
)

// A refused paired create must be a distinguishable 409 so clients can show the
// administrator-must-enable message rather than a generic conflict.
func TestWriteEvalErrorPairedAdmissionDisabled(t *testing.T) {
	for name, err := range map[string]error{
		"bare":    evalsvc.ErrPairedAdmissionDisabled,
		"wrapped": fmt.Errorf("create: %w", evalsvc.ErrPairedAdmissionDisabled),
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeEvalError(rec, err)
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409", rec.Code)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
			if body["reason"] != "paired_admission_disabled" {
				t.Errorf("reason = %q, want paired_admission_disabled", body["reason"])
			}
			if body["error"] != "paired admission is not enabled on this instance" {
				t.Errorf("error = %q", body["error"])
			}
		})
	}
}
