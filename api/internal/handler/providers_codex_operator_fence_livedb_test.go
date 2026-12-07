package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const codexOperatorGrantRefusal = "codex_operator_grants_unavailable"

// Seed each grant form directly so the visibility tests exercise a real grant
// even while the two admin grant writers are blocked.
func withSeededCodexOperator(t *testing.T, run func(*testing.T, *sharedFx, uuid.UUID)) {
	t.Helper()
	for _, mode := range []string{"namedGrant", "allUsers"} {
		t.Run(mode, func(t *testing.T) {
			s := newSharedFx(t, false)
			id := seedCodexOperator(t, s, s.base)
			s.mustPutOrgKey(t, id.String(), orgKeyFixture())
			if mode == "namedGrant" {
				cliMustExec(t, s.f.pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, id, s.b.user)
			} else {
				cliMustExec(t, s.f.pool, `UPDATE model_providers SET operator_all_users = true WHERE id = $1`, id)
			}
			run(t, s, id)
		})
	}
}

func seedCodexOperator(t *testing.T, s *sharedFx, base string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	s.cleanupShared(t, id.String())
	cliMustExec(t, s.f.pool, `INSERT INTO model_providers
		(id, name, engine, current_revision, credential_mode, scope_owner_id)
		VALUES ($1, $2, 'codex', 1, 'operator_key', $3)`, id, "codex-org-"+id.String()[:8], uuid.Nil)
	cliMustExec(t, s.f.pool, `INSERT INTO model_provider_revisions
		(provider_id, revision, engine, protocol, base_url, auth_style, model_map)
		VALUES ($1, 1, 'codex', 'openai_responses', $2, 'bearer', $3)`, id, base, codexDefaultMap)
	return id
}

// Use raw SQL outside the handler transaction. xmin also detects an
// all-users write to a row that was already enabled.
func codexOperatorRecipientState(t *testing.T, s *sharedFx, id uuid.UUID) string {
	t.Helper()
	var snapshot string
	err := s.f.pool.QueryRow(context.Background(), `
		SELECT jsonb_build_array(
		    p.xmin::text, p.operator_all_users,
		    ARRAY(SELECT ARRAY[g.user_id::text, g.xmin::text] FROM model_provider_grants g
		        WHERE g.provider_id = p.id ORDER BY g.user_id),
		    u.claude_provider_id, u.claude_provider_scope_id, u.codex_provider_id, u.codex_provider_scope_id,
		    (SELECT count(*) FROM user_secrets WHERE provider_id = p.id)
		)::text
		FROM model_providers p CROSS JOIN users u WHERE p.id = $1 AND u.id = $2`, id, s.b.user).Scan(&snapshot)
	if err != nil {
		t.Fatalf("read recipient state: %v", err)
	}
	return snapshot
}

func assertCodexOperatorNoWrite(t *testing.T, s *sharedFx, id uuid.UUID, before string) {
	t.Helper()
	if got := codexOperatorRecipientState(t, s, id); got != before {
		t.Errorf("recipient state changed: before %s, after %s", before, got)
	}
}

func assertCodexOperatorOpaque404(t *testing.T, rec, unknown *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusNotFound || unknown.Code != http.StatusNotFound ||
		rec.Body.String() != unknown.Body.String() || providerReason(t, rec) != "" {
		t.Errorf("response = %d %s, want opaque 404 matching unknown response %d %s",
			rec.Code, rec.Body.String(), unknown.Code, unknown.Body.String())
	}
}

func TestCodexOperatorListVisibleProvidersFenceLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID) {
		control := s.createSharedCodex(t, "control-"+uuid.NewString()[:8])
		before := codexOperatorRecipientState(t, s, id)
		rec := cookieReq(t, s.b.router, http.MethodGet, "/api/me/providers", s.b.jwt, "")
		var out apitypes.ProviderListDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil || !out.Enabled {
			t.Errorf("provider list = %d %s, want enabled list", rec.Code, rec.Body.String())
		}
		if slices.ContainsFunc(out.Providers, func(p apitypes.ProviderDTO) bool { return p.ID == id.String() }) {
			t.Error("provider list exposed the staged definition")
		}
		if !slices.ContainsFunc(out.Providers, func(p apitypes.ProviderDTO) bool { return p.ID == control.ID }) {
			t.Error("provider list omitted the per-user-key control")
		}
		assertCodexOperatorNoWrite(t, s, id, before)
	})
}

func TestCodexOperatorGetVisibleProviderForUseFenceLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID) {
		before := codexOperatorRecipientState(t, s, id)
		get := func(id uuid.UUID) *httptest.ResponseRecorder {
			return cookieReq(t, s.b.router, http.MethodGet, "/api/me/providers/"+id.String(), s.b.jwt, "")
		}
		assertCodexOperatorOpaque404(t, get(id), get(uuid.New()))
		assertCodexOperatorNoWrite(t, s, id, before)
	})
}

func TestCodexOperatorLockProviderForSelectFenceLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID) {
		before := codexOperatorRecipientState(t, s, id)
		// The API's separate visibility recheck also refuses this provider.
		// Call the lock query directly to prove it refuses independently.
		_, err := s.f.h.q.LockProviderForSelect(context.Background(), store.LockProviderForSelectParams{ID: id, UserID: s.b.user})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("LockProviderForSelect = %v, want no row", err)
		}
		selectSource := func(id uuid.UUID) *httptest.ResponseRecorder {
			return cookieReq(t, s.b.router, http.MethodPut, "/api/me/providers/codex-source", s.b.jwt, `{"provider_id":"`+id.String()+`"}`)
		}
		assertCodexOperatorOpaque404(t, selectSource(id), selectSource(uuid.New()))
		assertCodexOperatorNoWrite(t, s, id, before)
	})
}

func TestCodexOperatorListRunProviderNamesFenceLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID) {
		control := s.createSharedCodex(t, "control-"+uuid.NewString()[:8])
		repo := cliSeedOwnedRepo(t, s.f.pool, s.b.user)
		run, controlRun := uuid.New(), uuid.New()
		cliMustExec(t, s.f.pool, `INSERT INTO runs
			(id, user_id, repo_id, kind, branch, issue_title, issue_description, harness,
			 model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
			VALUES ($1, $3, $4, 'task', 'staged', 'test', '', 'codex', $5, 1, 'operator_key', $7, 1),
			       ($2, $3, $4, 'task', 'control', 'test', '', 'codex', $6, 1, 'user_key', $8, 1)`,
			run, controlRun, s.b.user, repo, id, control.ID, uuid.New(), uuid.New())
		before := codexOperatorRecipientState(t, s, id)
		rows, err := s.f.h.q.ListRunProviderNames(context.Background(), []uuid.UUID{run, controlRun})
		if err != nil || len(rows) != 1 || rows[0].RunID != controlRun || rows[0].Name != control.Name {
			t.Errorf("ListRunProviderNames = %v, %v, want only the per-user-key control", rows, err)
		}
		assertCodexOperatorNoWrite(t, s, id, before)
		if n := countRows(t, s, `SELECT count(*) FROM runs WHERE id = $1 AND model_provider_id = $2 AND model_provider_key_mode = 'operator_key'`, run, id); n != 1 {
			t.Errorf("run binding changed: found %d seeded bindings", n)
		}
	})
}

func TestCodexOperatorNamedGrantFenceLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	id := seedCodexOperator(t, s, s.base)
	before := codexOperatorRecipientState(t, s, id)
	rec := s.adminDo(t, http.MethodPut, grantsPath(id.String(), s.c.user.String()), "")
	if rec.Code != http.StatusConflict || providerReason(t, rec) != codexOperatorGrantRefusal {
		t.Errorf("grant = %d %s, want 409 %s", rec.Code, rec.Body.String(), codexOperatorGrantRefusal)
	}
	assertCodexOperatorNoWrite(t, s, id, before)
}

func TestCodexOperatorAllUsersFenceLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	id := seedCodexOperator(t, s, s.base)
	before := codexOperatorRecipientState(t, s, id)
	rec := s.adminDo(t, http.MethodPut, opPath(id.String(), "all-users"), `{"enabled":true}`)
	if rec.Code != http.StatusConflict || providerReason(t, rec) != codexOperatorGrantRefusal {
		t.Errorf("enable all-users = %d %s, want 409 %s", rec.Code, rec.Body.String(), codexOperatorGrantRefusal)
	}
	assertCodexOperatorNoWrite(t, s, id, before)
}
