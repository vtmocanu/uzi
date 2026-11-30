package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestWriteGrantErrorMapsOnlyTheGrantsUserForeignKey: a foreign-key violation on the grants table's users
// constraint (a user deleted between the user lock and the insert) is a 404 user_not_found, also when
// wrapped; a violation of any other constraint, or another SQLSTATE on that one, is left to the caller's
// 500 and writes nothing.
func TestWriteGrantErrorMapsOnlyTheGrantsUserForeignKey(t *testing.T) {
	const grantsUserFK = "model_provider_grants_user_id_fkey"
	for _, c := range []struct {
		name    string
		err     error
		handled bool
	}{
		{"the grants user foreign key", &pgconn.PgError{Code: "23503", ConstraintName: grantsUserFK}, true},
		{"the grants user foreign key, wrapped", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23503", ConstraintName: grantsUserFK}), true},
		{"another foreign key", &pgconn.PgError{Code: "23503", ConstraintName: "model_provider_grants_provider_id_fkey"}, false},
		{"another SQLSTATE on the same constraint", &pgconn.PgError{Code: "23505", ConstraintName: grantsUserFK}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if got := writeGrantError(rec, c.err); got != c.handled {
				t.Fatalf("writeGrantError handled = %v, want %v", got, c.handled)
			}
			if !c.handled {
				if rec.Body.Len() != 0 || rec.Code != http.StatusOK {
					t.Errorf("an unmapped error wrote %d %q, want nothing (the caller answers 500)", rec.Code, rec.Body.String())
				}
				return
			}
			var body struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusNotFound || body.Reason != "user_not_found" {
				t.Errorf("mapped = %d %s, want 404 user_not_found", rec.Code, strings.TrimSpace(rec.Body.String()))
			}
		})
	}
}
