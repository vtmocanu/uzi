package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// anchorDB is a store.DBTX whose only supported call is QueryRow, answering with one prepared
// slack_run_messages row (or pgx.ErrNoRows when missing). It lets the test run the captured
// Precondition against the anchor the real LockSlackRunMessageForUpdate would have scanned.
type anchorDB struct {
	t       *testing.T
	row     store.SlackRunMessage
	missing bool
}

func (d anchorDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected Exec")
}

func (d anchorDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}

func (d anchorDB) QueryRow(context.Context, string, ...interface{}) pgx.Row {
	return anchorRow(d)
}

type anchorRow struct {
	t       *testing.T
	row     store.SlackRunMessage
	missing bool
}

// Scan copies the prepared row's fields into dest in struct-field order, which is the order the
// generated query scans them in.
func (r anchorRow) Scan(dest ...any) error {
	r.t.Helper()
	if r.missing {
		return pgx.ErrNoRows
	}
	src := reflect.ValueOf(r.row)
	if len(dest) != src.NumField() {
		r.t.Fatalf("Scan got %d targets, want %d (SlackRunMessage fields)", len(dest), src.NumField())
	}
	for i := range dest {
		dv := reflect.ValueOf(dest[i])
		if dv.Kind() != reflect.Pointer || !src.Field(i).Type().AssignableTo(dv.Elem().Type()) {
			r.t.Fatalf("Scan target %d is %T, not assignable from %s", i, dest[i], src.Field(i).Type())
		}
		dv.Elem().Set(src.Field(i))
	}
	return nil
}

// The production adapter must hand the service a Precondition and the claim id as ClientRef for
// every claim kind, or a late writer would not be fenced and its input could not be reconciled.
func TestSubmitClaimedGateWiresPreconditionAndClientRef(t *testing.T) {
	for kind, wantKind := range map[string]string{
		slacksvc.GateClaimApprove: "approve_plan",
		slacksvc.GateClaimRevise:  "revise_plan",
		slacksvc.GateClaimReject:  "reject_plan",
	} {
		t.Run(kind, func(t *testing.T) {
			claimID := uuid.New()
			runID := uuid.New()
			calls := 0
			var pre func(context.Context, *store.Queries, store.Run) error
			fake := func(_ context.Context, _, _ uuid.UUID, gotKind, _ string, _ *workersvc.AgentSelection, opts workersvc.SubmitInputOptions) (workersvc.SubmitInputResult, error) {
				calls++
				if gotKind != wantKind {
					t.Errorf("kind = %q, want %q", gotKind, wantKind)
				}
				if opts.Precondition == nil {
					t.Error("Precondition is nil")
				}
				pre = opts.Precondition
				if opts.PostWrite == nil {
					t.Error("PostWrite is nil: the claimed path must record the decided revision in the verdict's own transaction")
				}
				if opts.ClientRef != claimID {
					t.Errorf("ClientRef = %v, want claim id %v", opts.ClientRef, claimID)
				}
				return workersvc.SubmitInputResult{}, nil
			}
			err := submitClaimedGate(context.Background(), slacksvc.GateSubmitRequest{
				UserID: uuid.New(), RunID: runID, Kind: kind, Source: "repo", Body: "x",
				ChannelID: "C1", RootTS: "1.1", GateTS: "2.2", GateRevision: 3, ClaimID: claimID,
			}, fake)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if calls != 1 {
				t.Fatalf("submit calls = %d, want 1", calls)
			}
			if pre == nil {
				t.Fatal("no Precondition captured")
			}

			// The anchor matching the request exactly; each case perturbs one field.
			match := func() store.SlackRunMessage {
				return store.SlackRunMessage{
					RunID: runID, ChannelID: "C1", RootTs: "1.1",
					GateTs:       pgtype.Text{String: "2.2", Valid: true},
					GateRevision: pgtype.Int8{Int64: 3, Valid: true},
					GateState:    pgtype.Text{String: "submitting", Valid: true},
					GateClaimID:  pgtype.UUID{Bytes: claimID, Valid: true},
				}
			}
			run := func() store.Run { return store.Run{ID: runID, Status: "awaiting_approval", GateRevision: 3} }
			cases := []struct {
				name   string
				run    func(*store.Run)
				anchor func(*store.SlackRunMessage)
				want   error // nil means success
				asRev  bool  // want *GateRevisionMismatchError
			}{
				{name: "all match"},
				{name: "run revision moved", run: func(r *store.Run) { r.GateRevision = 4 }, asRev: true},
				{name: "run no longer awaiting approval", run: func(r *store.Run) { r.Status = "running" }, asRev: true},
				{name: "channel differs", anchor: func(m *store.SlackRunMessage) { m.ChannelID = "C2" }, want: workersvc.ErrGateClaimLost},
				{name: "root ts differs", anchor: func(m *store.SlackRunMessage) { m.RootTs = "9.9" }, want: workersvc.ErrGateClaimLost},
				{name: "gate ts differs", anchor: func(m *store.SlackRunMessage) { m.GateTs.String = "8.8" }, want: workersvc.ErrGateClaimLost},
				// Each Valid=false case keeps the matching value, so only that column's validity clause refuses.
				{name: "gate ts null", anchor: func(m *store.SlackRunMessage) { m.GateTs.Valid = false }, want: workersvc.ErrGateClaimLost},
				{name: "gate state null", anchor: func(m *store.SlackRunMessage) { m.GateState.Valid = false }, want: workersvc.ErrGateClaimLost},
				{name: "claim id null", anchor: func(m *store.SlackRunMessage) { m.GateClaimID.Valid = false }, want: workersvc.ErrGateClaimLost},
				{name: "anchor revision null", anchor: func(m *store.SlackRunMessage) { m.GateRevision.Valid = false }, want: workersvc.ErrGateClaimLost},
				{name: "claim id differs", anchor: func(m *store.SlackRunMessage) { m.GateClaimID.Bytes = uuid.New() }, want: workersvc.ErrGateClaimLost},
				{name: "anchor revision differs", anchor: func(m *store.SlackRunMessage) { m.GateRevision.Int64 = 2 }, want: workersvc.ErrGateClaimLost},
				{name: "gate state open", anchor: func(m *store.SlackRunMessage) { m.GateState.String = "open" }, want: workersvc.ErrGateClaimLost},
				{name: "delivery invalidated", anchor: func(m *store.SlackRunMessage) { m.DeliveryInvalidatedAt = pgtype.Timestamptz{Valid: true} }, want: workersvc.ErrGateDeliveryInvalidated},
			}
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					r, m := run(), match()
					if c.run != nil {
						c.run(&r)
					}
					if c.anchor != nil {
						c.anchor(&m)
					}
					got := pre(context.Background(), store.New(anchorDB{t: t, row: m}), r)
					switch {
					case c.asRev:
						var mm *workersvc.GateRevisionMismatchError
						if !errors.As(got, &mm) {
							t.Fatalf("err = %v, want *GateRevisionMismatchError", got)
						}
					case c.want == nil:
						if got != nil {
							t.Fatalf("err = %v, want nil", got)
						}
					case !errors.Is(got, c.want):
						t.Fatalf("err = %v, want %v", got, c.want)
					}
				})
			}
			t.Run("anchor missing", func(t *testing.T) {
				got := pre(context.Background(), store.New(anchorDB{t: t, missing: true}), run())
				if !errors.Is(got, workersvc.ErrGateClaimLost) {
					t.Fatalf("err = %v, want ErrGateClaimLost", got)
				}
			})
		})
	}
}
