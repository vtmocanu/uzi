package evalsvc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5142: the pure halves of the owner's extend and of the time-limit warning. No database: request
// bounds, retry classification, the used percentage and near-limit flag, and the delivery derivation. The
// database halves are TestEvalExtend*LiveDB.

func TestNormalizeExtendBounds(t *testing.T) {
	good := strings.Repeat("k", maxExtendKeyBytes)
	for _, tc := range []struct {
		name    string
		req     ExtendRequest
		seconds int32
		key     string
		bad     bool
	}{
		{name: "the floor", req: ExtendRequest{Seconds: 60, IdempotencyKey: "a"}, seconds: 60, key: "a"},
		{name: "below the floor", req: ExtendRequest{Seconds: 59, IdempotencyKey: "a"}, bad: true},
		{name: "zero", req: ExtendRequest{Seconds: 0, IdempotencyKey: "a"}, bad: true},
		{name: "negative", req: ExtendRequest{Seconds: -3600, IdempotencyKey: "a"}, bad: true},
		{name: "the integer ceiling", req: ExtendRequest{Seconds: math.MaxInt32, IdempotencyKey: "a"}, seconds: math.MaxInt32, key: "a"},
		{name: "past the integer ceiling", req: ExtendRequest{Seconds: math.MaxInt32 + 1, IdempotencyKey: "a"}, bad: true},
		{name: "a 64-bit overflow", req: ExtendRequest{Seconds: math.MaxInt64, IdempotencyKey: "a"}, bad: true},
		{name: "the longest key", req: ExtendRequest{Seconds: 3600, IdempotencyKey: good}, seconds: 3600, key: good},
		{name: "a key one byte too long", req: ExtendRequest{Seconds: 3600, IdempotencyKey: good + "k"}, bad: true},
		{name: "an empty key", req: ExtendRequest{Seconds: 3600}, bad: true},
		{name: "a key with a NUL", req: ExtendRequest{Seconds: 3600, IdempotencyKey: "a\x00b"}, bad: true},
		{name: "a key that is not UTF-8", req: ExtendRequest{Seconds: 3600, IdempotencyKey: "a\xffb"}, bad: true},
		{name: "a multi-byte key within the byte bound", req: ExtendRequest{Seconds: 3600, IdempotencyKey: strings.Repeat("é", maxExtendKeyBytes/2)},
			seconds: 3600, key: strings.Repeat("é", maxExtendKeyBytes/2)},
		{name: "a multi-byte key past the byte bound", req: ExtendRequest{Seconds: 3600, IdempotencyKey: strings.Repeat("é", maxExtendKeyBytes/2+1)}, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seconds, key, err := normalizeExtend(tc.req)
			if tc.bad {
				if !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("normalizeExtend = (%d, %q, %v), want ErrInvalidRequest", seconds, key, err)
				}
				return
			}
			if err != nil || seconds != tc.seconds || key != tc.key {
				t.Fatalf("normalizeExtend = (%d, %v), want %d and no error", seconds, err, tc.seconds)
			}
		})
	}
}

func TestRetryableExtend(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"a changed claim", errCancelClaimChanged, true},
		{"a wrapped changed claim", fmt.Errorf("lock: %w", errCancelClaimChanged), true},
		{"a deadlock", &pgconn.PgError{Code: "40P01"}, true},
		{"a serialization failure", &pgconn.PgError{Code: "40001"}, true},
		{"a lock timeout", &pgconn.PgError{Code: "55P03"}, true},
		{"a wrapped lock timeout", fmt.Errorf("lock: %w", &pgconn.PgError{Code: "55P03"}), true},
		{"a check violation", &pgconn.PgError{Code: "23514"}, false},
		{"a unique violation", &pgconn.PgError{Code: "23505"}, false},
		{"a cancelled context", context.Canceled, false},
		{"a refusal", ErrExtendDisabled, false},
		{"the contended refusal itself", ErrExtendContended, false},
		{"a conflicting key", ErrIdempotencyConflict, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryableExtend(tc.err); got != tc.want {
				t.Fatalf("retryableExtend(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestExtendRefusalMatchesByReason(t *testing.T) {
	computed := &ExtendRefusal{Reason: ReasonExtendDisabled, Message: "any wording"}
	if !errors.Is(computed, ErrExtendDisabled) || errors.Is(computed, ErrExtendContended) {
		t.Fatalf("errors.Is by reason: disabled=%t contended=%t", errors.Is(computed, ErrExtendDisabled), errors.Is(computed, ErrExtendContended))
	}
	if errors.Is(ErrExtendContended, ErrExtendDisabled) {
		t.Fatal("two sentinels with different reasons matched")
	}
	var wrapped *ExtendRefusal
	if !errors.As(fmt.Errorf("outer: %w", ErrExtendContended), &wrapped) || wrapped.Reason != ReasonExtendContended {
		t.Fatalf("errors.As through a wrapper = %+v", wrapped)
	}
	if got := ErrExtendDisabled.Error(); !strings.HasPrefix(got, ReasonExtendDisabled+": ") {
		t.Fatalf("Error() = %q, want the reason first", got)
	}
}

func TestLimitRefusalRoomNeverNegative(t *testing.T) {
	for _, tc := range []struct{ limit, used, room int64 }{
		{limit: 10000, used: 7200, room: 2800},
		{limit: 7200, used: 7200, room: 0},
		{limit: 7200, used: 9000, room: 0},
		{limit: 0, used: 0, room: 0},
	} {
		got := limitRefusal(ReasonExtendOverCeiling, "m", tc.limit, tc.used)
		if got.LimitSeconds == nil || *got.LimitSeconds != tc.limit || got.RoomSeconds == nil || *got.RoomSeconds != tc.room {
			t.Errorf("limitRefusal(limit %d, used %d): limit=%v room=%v, want limit %d room %d",
				tc.limit, tc.used, got.LimitSeconds, got.RoomSeconds, tc.limit, tc.room)
		}
	}
}

func TestNearLimitClampsTheProvider(t *testing.T) {
	provider := func(pct int, err error) func([]store.AppSetting) (int, error) {
		return func([]store.AppSetting) (int, error) { return pct, err }
	}
	svc := New(nil, nil, nil)
	if got := svc.nearLimit(nil); got != 0 {
		t.Fatalf("no provider = %d, want 0 (the warning is off)", got)
	}
	for _, tc := range []struct {
		name string
		fn   func([]store.AppSetting) (int, error)
		want int
	}{
		{"the default", provider(85, nil), 85},
		{"disabled", provider(0, nil), 0},
		{"negative", provider(-5, nil), 0},
		{"over 100", provider(250, nil), 100},
		{"the compiled-in default returned with an error", provider(85, errors.New("settings unavailable")), 85},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc.SetNearLimitPercent(tc.fn)
			if got := svc.nearLimit(nil); got != tc.want {
				t.Fatalf("nearLimit = %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("the provider is given the rows the view read", func(t *testing.T) {
		rows := []store.AppSetting{{Key: "k", Value: "v"}}
		var got []store.AppSetting
		svc.SetNearLimitPercent(func(r []store.AppSetting) (int, error) { got = r; return 70, nil })
		if pct := svc.nearLimit(rows); pct != 70 || len(got) != 1 || got[0] != rows[0] {
			t.Fatalf("nearLimit = %d with rows %+v, want 70 with the rows it was given", pct, got)
		}
	})
}

func runningWall(deadline time.Time, extension int32) trialWallState {
	return trialWallState{
		trialID: uuid.New(), trialStatus: "running", deadline: pgtype.Timestamptz{Time: deadline, Valid: true}, extensionSeconds: extension,
		runStatus: "running", generation: 1, started: true,
	}
}

func TestTrialTimeLimitUsedPercent(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const base = 7200
	// elapsed is seconds since the claim at now; the deadline is the claim plus the base and the extension.
	at := func(elapsed int64, extension int32) trialWallState {
		return runningWall(now.Add(time.Duration(int64(base)+int64(extension)-elapsed)*time.Second), extension)
	}
	for _, tc := range []struct {
		name      string
		elapsed   int64
		extension int32
		pct       int
		used      int
		near      bool
		wall      int64
	}{
		{name: "just claimed", elapsed: 0, pct: 85, used: 0, wall: base},
		{name: "one second in is still 0 whole percent", elapsed: 1, pct: 85, used: 0, wall: base},
		{name: "halfway", elapsed: 3600, pct: 85, used: 50, wall: base},
		{name: "a second short of the threshold floors below it", elapsed: 6119, pct: 85, used: 84, wall: base},
		{name: "exactly at the threshold", elapsed: 6120, pct: 85, used: 85, near: true, wall: base},
		{name: "past the threshold", elapsed: 6800, pct: 85, used: 94, near: true, wall: base},
		{name: "a second before the deadline", elapsed: 7199, pct: 85, used: 99, near: true, wall: base},
		{name: "at the deadline", elapsed: 7200, pct: 85, used: 100, near: true, wall: base},
		{name: "past the deadline clamps to 100", elapsed: 9000, pct: 85, used: 100, near: true, wall: base},
		{name: "before the claim clamps to 0", elapsed: -100, pct: 85, used: 0, wall: base},
		{name: "the warning off never flags a trial near its limit", elapsed: 7000, pct: 0, used: 97, wall: base},
		{name: "the warning off still reports 100", elapsed: 9000, pct: 0, used: 100, wall: base},
		{name: "a threshold of 100 flags only a spent limit", elapsed: 7199, pct: 100, used: 99, wall: base},
		{name: "a threshold of 100 at the deadline", elapsed: 7200, pct: 100, used: 100, near: true, wall: base},
		{name: "an extension widens the limit it is measured against", elapsed: 7200, extension: 3600, pct: 85, used: 66, wall: base + 3600},
		{name: "an extended trial crosses the threshold later", elapsed: 9180, extension: 3600, pct: 85, used: 85, near: true, wall: base + 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := at(tc.elapsed, tc.extension)
			got := trialTimeLimit(base, state, now, tc.pct)
			if got == nil {
				t.Fatal("no time limit for a running stamped trial")
			}
			if got.UsedPercent != tc.used || got.NearLimit != tc.near || got.WallSeconds != tc.wall {
				t.Fatalf("limit = used %d near %t wall %d, want used %d near %t wall %d", got.UsedPercent, got.NearLimit, got.WallSeconds, tc.used, tc.near, tc.wall)
			}
			if !got.DeadlineAt.Equal(state.deadline.Time) || !got.StartedAt.Equal(now.Add(-time.Duration(tc.elapsed)*time.Second)) {
				t.Fatalf("started %v deadline %v, want the claim %d s before now and the stamped deadline", got.StartedAt, got.DeadlineAt, tc.elapsed)
			}
		})
	}
}

func TestTrialTimeLimitAbsent(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	running := runningWall(now.Add(time.Hour), 0)
	for _, tc := range []struct {
		name  string
		state trialWallState
		base  int32
	}{
		{"a completed trial", func() trialWallState { s := running; s.trialStatus = "completed"; return s }(), 7200},
		{"a not started trial", func() trialWallState { s := running; s.trialStatus = "not_started"; return s }(), 7200},
		{"a running trial with no stamped deadline", func() trialWallState { s := running; s.deadline = pgtype.Timestamptz{}; return s }(), 7200},
		{"a zero wall", running, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := trialTimeLimit(tc.base, tc.state, now, 85); got != nil {
				t.Fatalf("time limit = %+v, want none", got)
			}
		})
	}
}

func TestExtensionDeliveryDerivation(t *testing.T) {
	ext := uuid.New()
	trialA, trialB := uuid.New(), uuid.New()
	target := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	row := func(trial uuid.UUID, generation int64, state string) deliveryRow {
		return deliveryRow{extensionID: ext, trialID: trial, generation: generation, target: target, state: state}
	}
	held := func(id uuid.UUID, generation int64) trialWallState {
		return trialWallState{trialID: id, trialStatus: "running", runStatus: "running", generation: generation, started: true}
	}
	mutate := func(s trialWallState, f func(*trialWallState)) trialWallState { f(&s); return s }
	for _, tc := range []struct {
		name    string
		rows    []deliveryRow
		trials  map[uuid.UUID]trialWallState
		stopped bool // the eval is no longer running
		want    string
	}{
		{name: "an extension that moved no trial", want: deliveryApplied},
		{name: "every row applied", rows: []deliveryRow{row(trialA, 1, deliveryApplied), row(trialB, 1, deliveryApplied)}, want: deliveryApplied},
		{name: "a failed row", rows: []deliveryRow{row(trialA, 1, deliveryFailed)}, trials: map[uuid.UUID]trialWallState{trialA: held(trialA, 1)}, want: deliveryFailed},
		{name: "applied and failed", rows: []deliveryRow{row(trialA, 1, deliveryApplied), row(trialB, 1, deliveryFailed)}, want: deliveryFailed},
		{name: "a pending row on a held claim", rows: []deliveryRow{row(trialA, 1, deliveryPending)}, trials: map[uuid.UUID]trialWallState{trialA: held(trialA, 1)}, want: deliveryPending},
		{name: "a pending row on a claim that has moved past it", rows: []deliveryRow{row(trialA, 1, deliveryPending)}, trials: map[uuid.UUID]trialWallState{trialA: held(trialA, 2)}, want: deliveryPending},
		{name: "a pending row the claim has not reached", rows: []deliveryRow{row(trialA, 2, deliveryPending)}, trials: map[uuid.UUID]trialWallState{trialA: held(trialA, 1)}, want: deliveryFailed},
		{name: "a pending row whose trial is gone from the view", rows: []deliveryRow{row(trialA, 1, deliveryPending)}, want: deliveryFailed},
		{name: "a pending row whose trial completed", rows: []deliveryRow{row(trialA, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialA: mutate(held(trialA, 1), func(s *trialWallState) { s.trialStatus = "completed" })}, want: deliveryFailed},
		{name: "a pending row whose claim was released", rows: []deliveryRow{row(trialA, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialA: mutate(held(trialA, 1), func(s *trialWallState) { s.released = true })}, want: deliveryFailed},
		{name: "a pending row whose claim was stopped", rows: []deliveryRow{row(trialA, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialA: mutate(held(trialA, 1), func(s *trialWallState) { s.stopped = true })}, want: deliveryFailed},
		{name: "a pending row on an undelivered release", rows: []deliveryRow{row(trialA, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialA: mutate(held(trialA, 1), func(s *trialWallState) { s.runStatus, s.started = "queued", false })}, want: deliveryPending},
		{name: "a pending row on an undelivered release of a stopped eval", rows: []deliveryRow{row(trialA, 1, deliveryPending)}, stopped: true,
			trials: map[uuid.UUID]trialWallState{trialA: mutate(held(trialA, 1), func(s *trialWallState) { s.runStatus, s.started = "queued", false })}, want: deliveryFailed},
		{name: "a queued run that already started is not an undelivered release", rows: []deliveryRow{row(trialA, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialA: mutate(held(trialA, 1), func(s *trialWallState) { s.runStatus = "queued" })}, want: deliveryFailed},
		{name: "one live pending row outweighs a failed one",
			rows:   []deliveryRow{row(trialA, 1, deliveryFailed), row(trialB, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialA: held(trialA, 1), trialB: held(trialB, 1)}, want: deliveryPending},
		{name: "one live pending row outweighs a dead pending one",
			rows:   []deliveryRow{row(trialA, 1, deliveryPending), row(trialB, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialB: held(trialB, 1)}, want: deliveryPending},
		{name: "applied beside a dead pending row",
			rows:   []deliveryRow{row(trialA, 1, deliveryApplied), row(trialB, 1, deliveryPending)},
			trials: map[uuid.UUID]trialWallState{trialA: held(trialA, 1)}, want: deliveryFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extensionDelivery(tc.rows, tc.trials, !tc.stopped); got != tc.want {
				t.Fatalf("extensionDelivery = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTrialDeliveryPicksTheNewestTargetAtTheCurrentClaim(t *testing.T) {
	trial := uuid.New()
	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	row := func(generation int64, after time.Duration, state string) deliveryRow {
		return deliveryRow{extensionID: uuid.New(), trialID: trial, generation: generation, target: t0.Add(after), state: state}
	}
	held := trialWallState{trialID: trial, trialStatus: "running", runStatus: "running", generation: 2, started: true}
	release := trialWallState{trialID: trial, trialStatus: "running", runStatus: "queued", generation: 2}
	completed := held
	completed.trialStatus = "completed"
	released := held
	released.released = true

	older, newer := row(2, time.Hour, deliveryApplied), row(2, 2*time.Hour, deliveryPending)
	for _, tc := range []struct {
		name    string
		rows    []deliveryRow
		state   trialWallState
		stopped bool
		want    string
	}{
		{name: "no rows", state: held, want: ""},
		{name: "the newest target wins, listed oldest first", rows: []deliveryRow{older, newer}, state: held, want: deliveryPending},
		{name: "the newest target wins, listed newest first", rows: []deliveryRow{newer, older}, state: held, want: deliveryPending},
		{name: "the newest applied outranks an older pending", rows: []deliveryRow{row(2, time.Hour, deliveryPending), row(2, 2*time.Hour, deliveryApplied)}, state: held, want: deliveryApplied},
		{name: "a failed newest row", rows: []deliveryRow{older, row(2, 3*time.Hour, deliveryFailed)}, state: held, want: deliveryFailed},
		{name: "rows of another generation do not count", rows: []deliveryRow{row(1, time.Hour, deliveryPending)}, state: held, want: ""},
		{name: "only the current generation is read", rows: []deliveryRow{row(1, 5*time.Hour, deliveryFailed), row(2, time.Hour, deliveryApplied)}, state: held, want: deliveryApplied},
		{name: "an undelivered release reads its row", rows: []deliveryRow{newer}, state: release, want: deliveryPending},
		{name: "an undelivered release of a stopped eval has none", rows: []deliveryRow{newer}, state: release, stopped: true, want: ""},
		{name: "a settled trial has none", rows: []deliveryRow{newer}, state: completed, want: ""},
		{name: "a released claim has none", rows: []deliveryRow{newer}, state: released, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := trialDelivery(tc.rows, tc.state, !tc.stopped); got != tc.want {
				t.Fatalf("trialDelivery = %q, want %q", got, tc.want)
			}
		})
	}
}
