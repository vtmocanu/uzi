package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4540 M2 m4: the inherited successor of an organization-funded run whose owner no longer has the
// definition is refused 409 provider_not_granted (never a 500), through the manual MR rework route and the
// chat continuation route, against the real workersvc inherit and a real Postgres. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres.

// bindOrganization seeds an organization-funded definition, binds the runs to it as the frozen binding of a
// run that froze while granted, and returns the definition id. The owner has no grant (it was revoked).
func bindOrganization(t *testing.T, rig *reworkRig, runIDs ...uuid.UUID) uuid.UUID {
	t.Helper()
	q := store.New(rig.pool)
	op := seedOperatorDefinition(t, rig.pool, q, rig.h.box, "https://gw.example.com/anthropic")
	t.Cleanup(func() {
		if _, err := rig.pool.Exec(context.Background(), `UPDATE runs SET model_provider_id = NULL, model_provider_revision = NULL,
		    model_provider_key_mode = NULL, model_provider_key_secret_id = NULL, model_provider_key_rev = NULL WHERE model_provider_id = $1`, op); err != nil {
			t.Errorf("unbind the runs: %v", err)
		}
	})
	var custody uuid.UUID
	var keyRev int64
	if err := rig.pool.QueryRow(context.Background(), `SELECT id, key_rev FROM model_provider_operator_keys WHERE provider_id = $1`, op).Scan(&custody, &keyRev); err != nil {
		t.Fatal(err)
	}
	for _, id := range runIDs {
		if _, err := rig.pool.Exec(context.Background(), `UPDATE runs SET model_provider_id = $2, model_provider_revision = 1,
		    model_provider_key_mode = 'operator_key', model_provider_key_secret_id = $3, model_provider_key_rev = $4 WHERE id = $1`, id, op, custody, keyRev); err != nil {
			t.Fatalf("bind run %s: %v", id, err)
		}
	}
	return op
}

func TestInheritedSuccessorOfARevokedOrganizationRunIs409NotGrantedLiveDB(t *testing.T) {
	rig := newReworkRig(t, &settingsStore{}, time.Minute)
	rig.f.answers[11] = forge.AuthorEligible
	rig.f.comments = []forge.MRComment{rcomment(121, 11, "please rename the helper")}

	chat := uuid.New()
	if _, err := rig.pool.Exec(context.Background(), `INSERT INTO runs (id, user_id, kind, issue_title, issue_description, title, trigger_source, harness, status, finished_at)
	    VALUES ($1, $2, 'chat', 'hi', 'hi', 'hi', 'chat', 'claude', 'completed', now())`, chat, rig.user.ID); err != nil {
		t.Fatal(err)
	}
	op := bindOrganization(t, rig, rig.runID, chat)

	assertRefusal := func(t *testing.T, rec *httptest.ResponseRecorder, reason string) {
		t.Helper()
		if rec.Code != http.StatusConflict || providerReason(t, rec) != reason {
			t.Fatalf("status %d body %s, want 409 %s", rec.Code, rec.Body.String(), reason)
		}
	}
	continueChat := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		rig.h.ContinueChat(rec, chatReq(http.MethodPost, rig.user, chat, uuid.Nil, ""))
		return rec
	}
	runs := func() int {
		return rig.count(t, `SELECT count(*) FROM runs WHERE user_id = $1`, rig.user.ID)
	}
	before := runs()

	assertRefusal(t, rig.post(t, `{}`), "provider_not_granted")
	assertRefusal(t, continueChat(), "provider_not_granted")
	if runs() != before {
		t.Fatalf("a refused inherited successor left %d run(s)", runs()-before)
	}

	// Granting the owner again moves both routes on to the next decision (the destination allowlist, which this
	// handler has none of): the refusal above was the grant, not a blanket mapping.
	if _, err := rig.pool.Exec(context.Background(), `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, op, rig.user.ID); err != nil {
		t.Fatal(err)
	}
	assertRefusal(t, rig.post(t, `{}`), "provider_destination_not_allowed")
	assertRefusal(t, continueChat(), "provider_destination_not_allowed")
	if runs() != before {
		t.Fatalf("a refused inherited successor left %d run(s)", runs()-before)
	}
}
