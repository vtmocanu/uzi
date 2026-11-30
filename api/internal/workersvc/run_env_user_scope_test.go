package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4416 M4 unit pins: the run_env_v2 rule and the duplicate-name guard, with no database.

// keysOnlyFinish serves only the two key reads checkRunEnv recomputes.
type keysOnlyFinish struct {
	eff []store.ListRunEnvEffectiveKeysForRunRow
	red []store.ListRunEnvRedactKeysForRunRow
}

func (k keysOnlyFinish) ListRunEnvEffectiveKeysForRun(context.Context, uuid.UUID) ([]store.ListRunEnvEffectiveKeysForRunRow, error) {
	return k.eff, nil
}

func (k keysOnlyFinish) ListRunEnvRedactKeysForRun(context.Context, uuid.UUID) ([]store.ListRunEnvRedactKeysForRunRow, error) {
	return k.red, nil
}

func (keysOnlyFinish) UpsertRunEnvReceipt(context.Context, store.UpsertRunEnvReceiptParams) error {
	return nil
}

func keyRow(name string, userScope bool) store.ListRunEnvEffectiveKeysForRunRow {
	return store.ListRunEnvEffectiveKeysForRunRow{VarID: uuid.New(), Rev: 1, Name: name, Secret: true, UserScope: userScope}
}

func snapshotOf(caps runEnvCaps, rows ...store.ListRunEnvEffectiveKeysForRunRow) *runEnvSnapshot {
	snap := &runEnvSnapshot{caps: caps}
	for _, r := range rows {
		scope := "repo"
		if r.UserScope {
			scope = "user"
		}
		snap.effective = append(snap.effective, runEnvEntry{VarID: r.VarID, Rev: r.Rev, Scope: scope, Name: r.Name, Secret: r.Secret})
	}
	return snap
}

func TestCheckRunEnvUserScopeNeedsRunEnvV2(t *testing.T) {
	repoRow, userRow := keyRow("REPO_VAR", false), keyRow("USER_VAR", true)
	cases := []struct {
		name string
		caps runEnvCaps
		rows []store.ListRunEnvEffectiveKeysForRunRow
		want error
	}{
		{"v1 worker, repo variable", runEnvCaps{v1: true}, []store.ListRunEnvEffectiveKeysForRunRow{repoRow}, nil},
		{"v1 worker, user variable", runEnvCaps{v1: true}, []store.ListRunEnvEffectiveKeysForRunRow{userRow}, errRunEnvCapabilityMissing},
		{"v1 worker, both scopes", runEnvCaps{v1: true}, []store.ListRunEnvEffectiveKeysForRunRow{repoRow, userRow}, errRunEnvCapabilityMissing},
		{"v2 worker, user variable", runEnvCaps{v1: true, v2: true}, []store.ListRunEnvEffectiveKeysForRunRow{userRow}, nil},
		{"v2 worker, both scopes", runEnvCaps{v1: true, v2: true}, []store.ListRunEnvEffectiveKeysForRunRow{repoRow, userRow}, nil},
		{"no capability, repo variable", runEnvCaps{}, []store.ListRunEnvEffectiveKeysForRunRow{repoRow}, errRunEnvCapabilityMissing},
		{"no capability, nothing delivered", runEnvCaps{}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := keysOnlyFinish{eff: c.rows}
			decision, err := checkRunEnv(context.Background(), q, store.Run{ID: uuid.New()}, snapshotOf(c.caps, c.rows...), 0)
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(decision, c.want) || (c.want == nil && decision != nil) {
				t.Fatalf("decision = %v, want %v", decision, c.want)
			}
		})
	}
}

// Two effective variables with one name cannot happen under the effective-set rule; if the rows
// ever say so, nothing is delivered and the run parks for the owner (the history-unavailable
// hold), never a requeue loop on the same rows.
func TestRunEnvDuplicateNameGuard(t *testing.T) {
	t.Run("finish recompute", func(t *testing.T) {
		rows := []store.ListRunEnvEffectiveKeysForRunRow{keyRow("SAME", false), keyRow("SAME", true)}
		decision, err := checkRunEnv(context.Background(), keysOnlyFinish{eff: rows}, store.Run{ID: uuid.New()}, snapshotOf(runEnvCaps{v1: true, v2: true}, rows...), 0)
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(decision, errRunEnvDuplicateName) || !errors.Is(decision, errRunEnvHistoryUnavailable) {
			t.Fatalf("decision = %v, want errRunEnvDuplicateName wrapping errRunEnvHistoryUnavailable", decision)
		}
	})
	t.Run("assembly", func(t *testing.T) {
		owner := uuid.New()
		row := func(user bool) store.ListRunEnvEffectiveForRunRow {
			r := store.ListRunEnvEffectiveForRunRow{VarID: uuid.New(), Rev: 1, Name: "SAME", Secret: true, UserID: owner}
			if !user {
				r.RepoID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
			}
			return r
		}
		s := &Service{q: &effectiveRowsStore{rows: []store.ListRunEnvEffectiveForRunRow{row(false), row(true)}}}
		run := store.Run{ID: uuid.New(), UserID: owner, Kind: runkind.Issue}
		wkr := store.Worker{ProtocolCapabilities: []string{capability.RunEnvV1, capability.RunEnvV2}}
		var payload ClaimPayload
		err := s.attachRunEnv(context.Background(), wkr, run, &payload)
		if !errors.Is(err, errRunEnvDuplicateName) || !errors.Is(err, errRunEnvHistoryUnavailable) {
			t.Fatalf("attachRunEnv = %v, want errRunEnvDuplicateName", err)
		}
		if payload.runEnv != nil || len(payload.Secrets.RunEnv) != 0 || len(payload.Secrets.RunEnvRedact) != 0 {
			t.Fatalf("a duplicate set delivered %s", payloadShape(&payload))
		}
	})
	t.Run("assembly, v1 worker with a user row", func(t *testing.T) {
		owner := uuid.New()
		s := &Service{q: &effectiveRowsStore{rows: []store.ListRunEnvEffectiveForRunRow{{VarID: uuid.New(), Rev: 1, Name: "USER_ONLY", UserID: owner}}}}
		run := store.Run{ID: uuid.New(), UserID: owner, Kind: runkind.Issue}
		var payload ClaimPayload
		err := s.attachRunEnv(context.Background(), store.Worker{ProtocolCapabilities: []string{capability.RunEnvV1}}, run, &payload)
		if !errors.Is(err, errRunEnvCapabilityMissing) {
			t.Fatalf("attachRunEnv = %v, want errRunEnvCapabilityMissing", err)
		}
	})
}

// effectiveRowsStore serves the effective and redact reads openLeadRunEnv makes first.
type effectiveRowsStore struct {
	Store
	rows []store.ListRunEnvEffectiveForRunRow
}

func (e *effectiveRowsStore) ListRunEnvEffectiveForRun(context.Context, uuid.UUID) ([]store.ListRunEnvEffectiveForRunRow, error) {
	return e.rows, nil
}

func (e *effectiveRowsStore) ListRunEnvRedactForRun(context.Context, uuid.UUID) ([]store.ListRunEnvRedactForRunRow, error) {
	return nil, nil
}
