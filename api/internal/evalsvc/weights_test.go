package evalsvc

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestWeightRequestRejectsInvalidValues(t *testing.T) {
	svc := New(nil, nil, nil)
	for _, req := range []apitypes.EvalWeightRequest{
		{Cost: "1", ActiveTime: "1"},
		{Quality: "1", ActiveTime: "1"},
		{Quality: "1", Cost: "1"},
		{Quality: "0", Cost: "0.0", ActiveTime: "0e10000000000000000000000000000"},
		{Quality: "100.01", Cost: "1", ActiveTime: "1"},
		{Quality: "1", Cost: "-0.01", ActiveTime: "1"},
		{Quality: "1", Cost: "1", ActiveTime: "1.001"},
		{Quality: "1e-99999999", Cost: "1", ActiveTime: "1"},
		{Quality: "1", Cost: "1/2", ActiveTime: "1"},
	} {
		if err := svc.SetWeights(t.Context(), uuid.New(), req); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("SetWeights(%+v) = %v", req, err)
		}
	}
}

func TestEvalWeightsSnapshotLiveDB(t *testing.T) {
	f := newArtifactFixture(t, strings.Repeat("b", 40), 0)
	ctx, owner := t.Context(), f.worker.UserID
	other := uuid.New()
	gradeLifecycleExec(t, f, "INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')", other, other.String()+"@eval.test")
	if err := f.svc.SetWeights(ctx, other, apitypes.EvalWeightRequest{Quality: "0", Cost: "0", ActiveTime: "1"}); err != nil {
		t.Fatal(err)
	}
	check := func(source string, weights apitypes.EvalWeights) {
		t.Helper()
		comparison, err := f.svc.Compare(ctx, owner, []uuid.UUID{f.evalID}, "")
		if err != nil {
			t.Fatal(err)
		}
		if comparison.Composite.WeightSource != source || comparison.Composite.Weights != weights {
			t.Fatalf("comparison weights: %+v, want %s %+v", comparison.Composite, source, weights)
		}
	}
	check("default", apitypes.EvalWeights{Quality: 100, Cost: 100, ActiveTime: 100})
	var request apitypes.EvalWeightRequest
	if err := json.Unmarshal([]byte(`{"quality":1e-2,"cost":100.000,"active_time":15.05}`), &request); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetWeights(ctx, owner, request); err != nil {
		t.Fatal(err)
	}

	// An open write transaction pins one connection. Compare must use another.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := f.q.WithTx(tx).UpsertEvalWeights(ctx, store.UpsertEvalWeightsParams{
		OwnerUserID: owner, Quality: 500, Cost: 1010, ActiveTime: 801,
	}); err != nil {
		t.Fatal(err)
	}
	check("saved", apitypes.EvalWeights{Quality: 0.01, Cost: 100, ActiveTime: 15.05})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	check("saved", apitypes.EvalWeights{Quality: 5, Cost: 10.10, ActiveTime: 8.01})
	row, err := f.q.GetEvalWeights(ctx, other)
	if err != nil || row.ActiveTime != 100 || row.Quality != 0 || row.Cost != 0 {
		t.Fatalf("other owner's weights: %+v, %v", row, err)
	}
	gradeLifecycleExec(t, f, "DELETE FROM users WHERE id=$1", other)
	if _, err := f.q.GetEvalWeights(ctx, other); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("weights after owner deletion: %v", err)
	}
}

func TestEvalWeightConstraintsLiveDB(t *testing.T) {
	f := newArtifactFixture(t, strings.Repeat("b", 40), 0)
	owner := f.worker.UserID
	for _, test := range []struct {
		name, code string
		owner      uuid.UUID
		values     [3]any
	}{
		{"all zero", "23514", owner, [3]any{0, 0, 0}},
		{"quality high", "23514", owner, [3]any{10001, 1, 1}},
		{"cost high", "23514", owner, [3]any{1, 10001, 1}},
		{"active time high", "23514", owner, [3]any{1, 1, 10001}},
		{"quality negative", "23514", owner, [3]any{-1, 2, 2}},
		{"cost negative", "23514", owner, [3]any{2, -1, 2}},
		{"active time negative", "23514", owner, [3]any{2, 2, -1}},
		{"quality null", "23502", owner, [3]any{nil, 1, 1}},
		{"cost null", "23502", owner, [3]any{1, nil, 1}},
		{"active time null", "23502", owner, [3]any{1, 1, nil}},
		{"missing owner", "23503", uuid.New(), [3]any{1, 1, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := f.pool.Exec(t.Context(),
				"INSERT INTO eval_weights (owner_user_id,quality,cost,active_time) VALUES ($1,$2,$3,$4)",
				test.owner, test.values[0], test.values[1], test.values[2])
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != test.code {
				t.Fatalf("want SQLSTATE %s, got %v", test.code, err)
			}
		})
	}
}
