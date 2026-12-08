package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4540 M2 m2, D15: the selected-source resolver's operator mode. The SQL NULLs every metadata and key
// column on a denial and sets not_granted; EvaluateProviderSource reads facts by mode.

// deniedRow is what GetUserProviderSource returns for a selected organization-funded definition the owner is
// not (or no longer) granted: the users row's own setting, not_granted, and nothing else.
func deniedRow(pid uuid.UUID) store.GetUserProviderSourceRow {
	return store.GetUserProviderSourceRow{ProviderID: pgtype.UUID{Bytes: pid, Valid: true}, NotGranted: true}
}

// operatorRow is a granted organization-funded definition with an enabled custody key.
func operatorRow(pid uuid.UUID) store.GetUserProviderSourceRow {
	r := usableRow(pid)
	r.KeySecretID, r.KeyKind, r.KeyProviderID, r.KeyEnablementRev = pgtype.UUID{}, pgtype.Text{}, pgtype.UUID{}, pgtype.Int8{}
	r.CredentialMode = pgtype.Text{String: "operator_key", Valid: true}
	r.OperatorKeyID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	r.OperatorKeyRev = pgtype.Int8{Int64: 41, Valid: true}
	return r
}

func TestEvaluateProviderSourceNotGranted(t *testing.T) {
	pid := uuid.New()
	got := EvaluateProviderSource(providers.EngineClaude, deniedRow(pid), allowOnly("https://gw.example.com/a"))
	if got.State != ProviderSourceUnusable || got.Reason != SourceUnusableNotGranted || got.ProviderID != pid {
		t.Fatalf("denied row = %+v, want unusable not_granted for %s", got, pid)
	}
	if got.Source.BaseURL != "" || got.Source.AuthStyle != "" || len(got.Source.ModelMap) != 0 || got.Source.Operator {
		t.Fatalf("a denied result carries source facts: %+v", got.Source)
	}
	if err := got.Err(); err == nil || !errors.Is(err, ErrProviderSourceUnusable) {
		t.Fatalf("Err() = %v, want a provider_source_unusable refusal", err)
	}
	var unusable *ProviderSourceUnusableError
	if !errors.As(got.Err(), &unusable) || unusable.Reason != "not_granted" {
		t.Fatalf("typed reason = %+v, want not_granted", unusable)
	}
	// The denial wins over everything: not_granted even with the allowlist off or a revoked selection that
	// is also retired on the definition side (the SQL read nothing of it).
	if got := EvaluateProviderSource(providers.EngineClaude, deniedRow(pid), nil); got.Reason != SourceUnusableNotGranted {
		t.Fatalf("denied row with no allowlist = %+v, want not_granted", got)
	}
}

func TestEvaluateProviderSourceOperatorMode(t *testing.T) {
	pid := uuid.New()
	allow := allowOnly("https://gw.example.com/a")
	cases := []struct {
		name   string
		mut    func(r *store.GetUserProviderSourceRow)
		state  ProviderSourceState
		reason string
	}{
		{"granted and usable", func(*store.GetUserProviderSourceRow) {}, ProviderSourceUsable, ""},
		{"keyless", func(r *store.GetUserProviderSourceRow) { r.OperatorKeyID = pgtype.UUID{} }, ProviderSourceUnusable, SourceUnusableKeyMissing},
		{"key revision missing", func(r *store.GetUserProviderSourceRow) { r.OperatorKeyRev = pgtype.Int8{} }, ProviderSourceUnusable, SourceUnusableKeyMissing},
		{"key disabled", func(r *store.GetUserProviderSourceRow) {
			r.OperatorKeyDisabledAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}, ProviderSourceUnusable, SourceUnusableKeyDisabled},
		{"retired", func(r *store.GetUserProviderSourceRow) {
			r.RetiredAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}, ProviderSourceUnusable, SourceUnusableRetired},
		{"a personal key never stands in for the organization key", func(r *store.GetUserProviderSourceRow) {
			r.OperatorKeyID = pgtype.UUID{}
			r.KeySecretID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
			r.KeyKind = pgtype.Text{String: store.KindAnthropicCompatibleKey, Valid: true}
			r.KeyProviderID = pgtype.UUID{Bytes: pid, Valid: true}
			r.KeyEnablementRev = pgtype.Int8{Int64: 1, Valid: true}
		}, ProviderSourceUnusable, SourceUnusableKeyMissing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			row := operatorRow(pid)
			c.mut(&row)
			got := EvaluateProviderSource(providers.EngineClaude, row, allow)
			if got.State != c.state || got.Reason != c.reason {
				t.Fatalf("state/reason = %v/%q, want %v/%q", got.State, got.Reason, c.state, c.reason)
			}
			if c.state == ProviderSourceUsable {
				src := got.Source
				if !src.Operator || src.OperatorKeyRev != 41 || src.OperatorKeyID == uuid.Nil || src.KeySecretID != uuid.Nil || src.KeyRev != 0 {
					t.Fatalf("operator source = %+v, want the custody identity and no personal key fields", src)
				}
			}
		})
	}
	// A Claude-shaped operator row evaluated for the Codex engine is the wrong engine, never usable (the
	// organization-funded mode is judged per engine, PRD #5028 M2).
	row := operatorRow(pid)
	if got := EvaluateProviderSource(providers.EngineCodex, row, allow); got.State != ProviderSourceUnusable || got.Reason != SourceUnusableInvalid {
		t.Fatalf("codex evaluation of a claude operator row = %+v, want unusable provider_invalid", got)
	}
}

// codexOperatorRow is a granted organization-funded Codex definition with an enabled custody key: the Codex
// profile (openai_responses, bearer auth, a model map that defines "default") and the custody identity, and no
// personal key.
func codexOperatorRow(pid uuid.UUID) store.GetUserProviderSourceRow {
	r := operatorRow(pid)
	r.Engine = pgtype.Text{String: providers.EngineCodex, Valid: true}
	r.Protocol = pgtype.Text{String: providers.ProtocolResponses, Valid: true}
	r.AuthStyle = pgtype.Text{String: providers.AuthBearer, Valid: true}
	r.ModelMap = []byte(`{"default":{"model":"m"}}`)
	return r
}

// PRD #5028 M2: a Codex organization-funded source is judged by the Codex profile rules and the allowlist like
// any Codex source, then by the custody checks every organization-funded source takes. The order is the Claude
// one: denied, missing, retired, engine and shape, allowlist, custody, then the profile.
func TestEvaluateProviderSourceCodexOperatorMode(t *testing.T) {
	pid := uuid.New()
	allow := allowOnly("https://gw.example.com/a")
	cases := []struct {
		name   string
		mut    func(r *store.GetUserProviderSourceRow)
		allow  ProviderAllowFunc
		state  ProviderSourceState
		reason string
	}{
		{"granted and usable", func(*store.GetUserProviderSourceRow) {}, allow, ProviderSourceUsable, ""},
		{"keyless", func(r *store.GetUserProviderSourceRow) { r.OperatorKeyID = pgtype.UUID{} }, allow, ProviderSourceUnusable, SourceUnusableKeyMissing},
		{"key revision missing", func(r *store.GetUserProviderSourceRow) { r.OperatorKeyRev = pgtype.Int8{} }, allow, ProviderSourceUnusable, SourceUnusableKeyMissing},
		{"key disabled", func(r *store.GetUserProviderSourceRow) {
			r.OperatorKeyDisabledAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}, allow, ProviderSourceUnusable, SourceUnusableKeyDisabled},
		// Retired and granted: the row is visible (a grant row exists), so it reads retired, not not_granted.
		{"retired", func(r *store.GetUserProviderSourceRow) {
			r.RetiredAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}, allow, ProviderSourceUnusable, SourceUnusableRetired},
		{"destination off the allowlist", func(*store.GetUserProviderSourceRow) {}, allowOnly("https://other.example.com/"), ProviderSourceUnusable, SourceUnusableBaseURL},
		{"no allowlist", func(*store.GetUserProviderSourceRow) {}, nil, ProviderSourceUnusable, SourceUnusableBaseURL},
		{"anthropic protocol on a codex definition", func(r *store.GetUserProviderSourceRow) {
			r.Protocol = pgtype.Text{String: providers.ProtocolAnth, Valid: true}
		}, allow, ProviderSourceUnusable, SourceUnusableInvalid},
		{"x_api_key auth on a codex definition", func(r *store.GetUserProviderSourceRow) {
			r.AuthStyle = pgtype.Text{String: providers.AuthXAPIKey, Valid: true}
		}, allow, ProviderSourceUnusable, SourceUnusableInvalid},
		{"model map without default", func(r *store.GetUserProviderSourceRow) {
			r.ModelMap = []byte(`{"gpt-6-sol":{"model":"m"}}`)
		}, allow, ProviderSourceUnusable, SourceUnusableInvalid},
		{"model map with a claude alias", func(r *store.GetUserProviderSourceRow) {
			r.ModelMap = []byte(`{"default":{"model":"m"},"haiku":{"model":"h"}}`)
		}, allow, ProviderSourceUnusable, SourceUnusableInvalid},
		{"an unreadable model map", func(r *store.GetUserProviderSourceRow) { r.ModelMap = []byte(`not json`) }, allow, ProviderSourceUnusable, SourceUnusableInvalid},
		{"the definition is a claude one", func(r *store.GetUserProviderSourceRow) {
			r.Engine = pgtype.Text{String: providers.EngineClaude, Valid: true}
		}, allow, ProviderSourceUnusable, SourceUnusableInvalid},
		{"a personal key never stands in for the organization key", func(r *store.GetUserProviderSourceRow) {
			r.OperatorKeyID = pgtype.UUID{}
			r.KeySecretID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
			r.KeyKind = pgtype.Text{String: store.KindOpenAICompatibleKey, Valid: true}
			r.KeyProviderID = pgtype.UUID{Bytes: pid, Valid: true}
			r.KeyEnablementRev = pgtype.Int8{Int64: 1, Valid: true}
		}, allow, ProviderSourceUnusable, SourceUnusableKeyMissing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			row := codexOperatorRow(pid)
			c.mut(&row)
			got := EvaluateProviderSource(providers.EngineCodex, row, c.allow)
			if got.State != c.state || got.Reason != c.reason {
				t.Fatalf("state/reason = %v/%q, want %v/%q", got.State, got.Reason, c.state, c.reason)
			}
			if c.state != ProviderSourceUsable {
				if got.Source.Operator || got.Source.OperatorKeyID != uuid.Nil || got.Source.BaseURL != "" {
					t.Fatalf("an unusable result carries source facts: %+v", got.Source)
				}
				return
			}
			src := got.Source
			if src.Engine != providers.EngineCodex || !src.Operator || src.OperatorKeyRev != 41 || src.OperatorKeyID == uuid.Nil ||
				src.KeySecretID != uuid.Nil || src.KeyRev != 0 || src.ProviderID != pid || src.Revision != 3 ||
				src.BaseURL != "https://gw.example.com/a" || src.AuthStyle != providers.AuthBearer {
				t.Fatalf("codex operator source = %+v, want the codex custody identity and no personal key fields", src)
			}
			if m, ok := src.ModelMap["default"]; !ok || m.Model != "m" {
				t.Fatalf("codex operator source model map = %+v, want the default entry", src.ModelMap)
			}
		})
	}
	// A denied Codex organization-funded selection (the SQL NULLed every column) is not_granted, whatever the
	// allowlist says, and carries no source facts.
	for _, a := range []ProviderAllowFunc{allow, nil} {
		got := EvaluateProviderSource(providers.EngineCodex, deniedRow(pid), a)
		if got.State != ProviderSourceUnusable || got.Reason != SourceUnusableNotGranted || got.ProviderID != pid {
			t.Fatalf("denied codex row = %+v, want unusable not_granted for %s", got, pid)
		}
		if got.Source.Operator || got.Source.BaseURL != "" || len(got.Source.ModelMap) != 0 {
			t.Fatalf("a denied codex result carries source facts: %+v", got.Source)
		}
	}
	// Control: the personal-key Codex form is unchanged and never carries the organization marker.
	user := usableRow(pid)
	user.Engine = pgtype.Text{String: providers.EngineCodex, Valid: true}
	user.Protocol = pgtype.Text{String: providers.ProtocolResponses, Valid: true}
	user.ModelMap = []byte(`{"default":{"model":"m"}}`)
	user.KeyKind = pgtype.Text{String: store.KindOpenAICompatibleKey, Valid: true}
	if got := EvaluateProviderSource(providers.EngineCodex, user, allow); got.State != ProviderSourceUsable || got.Source.Operator || got.Source.KeySecretID == uuid.Nil {
		t.Fatalf("codex personal-key source = %+v, want usable and not organization-funded", got)
	}
}

// TestPersonalKeyModeSourceUnchanged: a row with no credential mode (the per-user-key forms) still carries its
// personal key fields and never the operator marker.
func TestPersonalKeyModeSourceUnchanged(t *testing.T) {
	pid := uuid.New()
	got := EvaluateProviderSource(providers.EngineClaude, usableRow(pid), allowOnly("https://gw.example.com/a"))
	if got.State != ProviderSourceUsable || got.Source.Operator || got.Source.KeySecretID == uuid.Nil || got.Source.KeyRev != 9 {
		t.Fatalf("personal-key source = %+v", got)
	}
}

type deniedSourceReader struct {
	row store.GetUserProviderSourceRow
}

func (d deniedSourceReader) GetUserProviderSource(context.Context, store.GetUserProviderSourceParams) (store.GetUserProviderSourceRow, error) {
	return d.row, nil
}

// TestOverrideRefusedOnNotGranted pins credential_override.go's refuseOverrideForProviderOwner: a denied
// organization-funded selection still reads as a selected provider (the users row's own id is kept), so a
// vendor credential override is refused rather than riding a run that would otherwise be vendor-funded.
func TestOverrideRefusedOnNotGranted(t *testing.T) {
	err := refuseOverrideForProviderOwner(context.Background(), deniedSourceReader{row: deniedRow(uuid.New())}, uuid.New())
	if !errors.Is(err, ErrCredentialOverrideProviderSource) {
		t.Fatalf("override over a denied selection = %v, want ErrCredentialOverrideProviderSource", err)
	}
	// Control: a user with no source is not refused.
	if err := refuseOverrideForProviderOwner(context.Background(), deniedSourceReader{}, uuid.New()); err != nil {
		t.Fatalf("override with no source = %v, want nil", err)
	}
}
