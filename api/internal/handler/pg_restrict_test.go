package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestParentRestrictSQLStates(t *testing.T) {
	for _, tc := range []struct {
		constraint string
		classify   func(error) bool
	}{
		{prerequisiteRestrictConstraint, isPrerequisiteRestrict},
		{salvageRestrictConstraint, isSalvageRestrict},
		{heldRestrictConstraint, isHeldRestrict},
		{terminalRestrictConstraint, isTerminalRestrict},
		{egressProfileRunsFK, isEgressProfileRestrict},
		{"users_claude_provider_fkey", isProviderSourceRestrict},
		{"users_codex_provider_fkey", isProviderSourceRestrict},
	} {
		t.Run(tc.constraint, func(t *testing.T) {
			for _, code := range []string{"23503", "23001"} {
				err := fmt.Errorf("delete: %w", &pgconn.PgError{Code: code, ConstraintName: tc.constraint})
				if !tc.classify(err) {
					t.Errorf("SQLSTATE %s on %s did not match", code, tc.constraint)
				}
				if tc.classify(&pgconn.PgError{Code: code, ConstraintName: "unrelated_fkey"}) {
					t.Errorf("SQLSTATE %s on an unrelated constraint matched", code)
				}
			}
			if tc.classify(&pgconn.PgError{Code: "23505", ConstraintName: tc.constraint}) {
				t.Error("unique violation matched")
			}
		})
	}
}

func TestSharedProviderRestrictResponse(t *testing.T) {
	for _, constraint := range []string{"users_claude_provider_fkey", "users_codex_provider_fkey"} {
		t.Run(constraint, func(t *testing.T) {
			for _, code := range []string{"23503", "23001"} {
				err := &pgconn.PgError{Code: code, ConstraintName: constraint}
				rec := httptest.NewRecorder()
				if !writeSharedProviderError(rec, err) || rec.Code != http.StatusConflict ||
					!strings.Contains(rec.Body.String(), reasonProviderInUseAsSource) {
					t.Errorf("SQLSTATE %s mapped to %d %s, want provider-in-use conflict", code, rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func TestProviderSourceWriteKeepsForeignKeySQLState(t *testing.T) {
	const constraint = "users_claude_provider_fkey"
	err := &pgconn.PgError{Code: "23001", ConstraintName: constraint}
	if isPGForeignKeyViolation(err, constraint) {
		t.Fatal("parent-side RESTRICT violation matched the source-write classifier")
	}
}
