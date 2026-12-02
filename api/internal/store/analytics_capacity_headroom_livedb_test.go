package store_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4894: LiveDB smoke tests of the recorded provider usage-limit statements
// (AnalyticsOwner/AllAnthropicHeadroom and AnalyticsOwner/AllCodexHeadroom) called directly with
// hand-built bucket arrays, in the style of the slots tests: every test runs in its own database
// cloned from the migrated template (slotsDB), and the five-minute grid is slotsGrid.

// hrCall is one invocation of either statement of a pair; Owner zero = the all-users statement.
type hrCall struct {
	Owner         uuid.UUID
	Now, From     time.Time
	Starts, Ends  []time.Time
	OutsideBefore pgtype.Timestamptz // zero value = From
}

// hrScope is the scope part every row carries.
type hrScope struct {
	History   *time.Time
	Outside   int64
	Truncated bool
}

func hrUUID(p pgtype.UUID) uuid.UUID { return uuid.UUID(p.Bytes) }

func hrTimePtr(p pgtype.Timestamptz) *time.Time {
	if !p.Valid {
		return nil
	}
	v := p.Time
	return &v
}

func hrBefore(c hrCall) pgtype.Timestamptz {
	if c.OutsideBefore.Valid {
		return c.OutsideBefore
	}
	return spendTS(c.From)
}

func hrCmpUUID(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }

func hrWantScope(t *testing.T, what string, got, want hrScope) {
	t.Helper()
	switch {
	case (got.History == nil) != (want.History == nil):
		t.Errorf("%s: history_start = %v, want %v", what, got.History, want.History)
	case got.History != nil && !got.History.Equal(*want.History):
		t.Errorf("%s: history_start = %v, want %v", what, *got.History, *want.History)
	}
	if got.Outside != want.Outside {
		t.Errorf("%s: outside_calendar_samples = %d, want %d", what, got.Outside, want.Outside)
	}
	if got.Truncated != want.Truncated {
		t.Errorf("%s: truncated = %v, want %v", what, got.Truncated, want.Truncated)
	}
}

// ---- Claude -----------------------------------------------------------------------------------

// hrClaude is one identity row of the Claude statements.
type hrClaude struct {
	User, Secret      uuid.UUID
	Label             *string
	Deleted, Disabled bool
	Email             string
	First             time.Time
	Ords              []int32
	Samples           []int64
	FiveN             []int64
	FiveMax           []int32
	SevenN            []int64
	SevenMax          []int32
}

// hrClaudeRows runs the statement of c's scope and decodes it, checking what every call must hold:
// the scope columns equal on every row, the identity order, and that a scope-only row stands alone.
func hrClaudeRows(ctx context.Context, t *testing.T, q *store.Queries, c hrCall) ([]hrClaude, hrScope) {
	t.Helper()
	var rows []store.AnalyticsOwnerAnthropicHeadroomRow
	if c.Owner != uuid.Nil {
		r, err := q.AnalyticsOwnerAnthropicHeadroom(ctx, store.AnalyticsOwnerAnthropicHeadroomParams{
			UserID: c.Owner, Now: spendTS(c.Now), From: spendTS(c.From), OutsideBefore: hrBefore(c),
			BucketStarts: spendTSs(c.Starts), BucketEnds: spendTSs(c.Ends),
		})
		if err != nil {
			t.Fatalf("AnalyticsOwnerAnthropicHeadroom: %v", err)
		}
		rows = r
	} else {
		r, err := q.AnalyticsAllAnthropicHeadroom(ctx, store.AnalyticsAllAnthropicHeadroomParams{
			Now: spendTS(c.Now), From: spendTS(c.From), OutsideBefore: hrBefore(c),
			BucketStarts: spendTSs(c.Starts), BucketEnds: spendTSs(c.Ends),
		})
		if err != nil {
			t.Fatalf("AnalyticsAllAnthropicHeadroom: %v", err)
		}
		for _, x := range r {
			rows = append(rows, store.AnalyticsOwnerAnthropicHeadroomRow(x))
		}
	}
	if len(rows) == 0 {
		t.Fatal("no rows: the scope columns must always travel on at least one row")
	}
	scope := hrScope{History: hrTimePtr(rows[0].HistoryStart), Outside: rows[0].OutsideCalendarSamples, Truncated: rows[0].Truncated}
	if !rows[0].UserID.Valid {
		if len(rows) != 1 {
			t.Fatalf("a scope-only row came with %d other rows", len(rows)-1)
		}
		return nil, scope
	}
	var out []hrClaude
	for i, r := range rows {
		hrWantScope(t, fmt.Sprintf("row %d scope", i), hrScope{History: hrTimePtr(r.HistoryStart), Outside: r.OutsideCalendarSamples, Truncated: r.Truncated}, scope)
		if !r.UserID.Valid || !r.UserSecretID.Valid {
			t.Fatalf("row %d: NULL identity beside identity rows", i)
		}
		var label *string
		if r.Label.Valid {
			label = &r.Label.String
		}
		var first time.Time
		if r.FirstSample.Valid {
			first = r.FirstSample.Time
		}
		out = append(out, hrClaude{
			User: hrUUID(r.UserID), Secret: hrUUID(r.UserSecretID), Label: label, Deleted: r.Deleted, Disabled: r.Disabled, Email: r.Email,
			First: first, Ords: r.Ords, Samples: r.Samples, FiveN: r.FiveN, FiveMax: r.FiveMax, SevenN: r.SevenN, SevenMax: r.SevenMax,
		})
		if n := len(r.Ords); len(r.Samples) != n || len(r.FiveN) != n || len(r.FiveMax) != n || len(r.SevenN) != n || len(r.SevenMax) != n {
			t.Errorf("row %d: parallel arrays of unequal length: %d %d %d %d %d %d", i, n, len(r.Samples), len(r.FiveN), len(r.FiveMax), len(r.SevenN), len(r.SevenMax))
		}
		for j := 1; j < len(r.Ords); j++ {
			if r.Ords[j] <= r.Ords[j-1] {
				t.Errorf("row %d: ords not strictly increasing: %v", i, r.Ords)
			}
		}
		if i > 0 {
			prev := out[i-1]
			if cmp := hrCmpUUID(prev.User, out[i].User); cmp > 0 || (cmp == 0 && hrCmpUUID(prev.Secret, out[i].Secret) >= 0) {
				t.Errorf("rows %d and %d are not in (user_id, identity) order", i-1, i)
			}
		}
	}
	return out, scope
}

// hrWantClaude compares a row to want field by field (empty and nil slices are equal).
func hrWantClaude(t *testing.T, what string, got, want hrClaude) {
	t.Helper()
	if (got.Label == nil) != (want.Label == nil) || (got.Label != nil && *got.Label != *want.Label) {
		t.Errorf("%s: label = %v, want %v", what, got.Label, want.Label)
	}
	if got.Deleted != want.Deleted || got.Disabled != want.Disabled {
		t.Errorf("%s: deleted/disabled = %v/%v, want %v/%v", what, got.Deleted, got.Disabled, want.Deleted, want.Disabled)
	}
	if got.Email != want.Email {
		t.Errorf("%s: email = %q, want %q", what, got.Email, want.Email)
	}
	if !got.First.Equal(want.First) {
		t.Errorf("%s: first_sample = %v, want %v", what, got.First, want.First)
	}
	if !slices.Equal(got.Ords, want.Ords) || !slices.Equal(got.Samples, want.Samples) ||
		!slices.Equal(got.FiveN, want.FiveN) || !slices.Equal(got.FiveMax, want.FiveMax) ||
		!slices.Equal(got.SevenN, want.SevenN) || !slices.Equal(got.SevenMax, want.SevenMax) {
		t.Errorf("%s: arrays\n got  ords=%v samples=%v five_n=%v five_max=%v seven_n=%v seven_max=%v\n want ords=%v samples=%v five_n=%v five_max=%v seven_n=%v seven_max=%v",
			what, got.Ords, got.Samples, got.FiveN, got.FiveMax, got.SevenN, got.SevenMax,
			want.Ords, want.Samples, want.FiveN, want.FiveMax, want.SevenN, want.SevenMax)
	}
}

// hrByKey indexes Claude rows by (user, secret).
func hrByKey(t *testing.T, rows []hrClaude) map[[2]uuid.UUID]hrClaude {
	t.Helper()
	m := map[[2]uuid.UUID]hrClaude{}
	for _, r := range rows {
		k := [2]uuid.UUID{r.User, r.Secret}
		if _, dup := m[k]; dup {
			t.Errorf("identity (%s, %s) appears on two rows", r.User, r.Secret)
		}
		m[k] = r
	}
	return m
}

func hrClaudeSample(ctx context.Context, t *testing.T, pool *pgxpool.Pool, user, secret uuid.UUID, at time.Time, five *int16, seven int16) {
	t.Helper()
	mustExec(ctx, t, pool, `INSERT INTO anthropic_usage_samples
	        (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
	    VALUES ($1, $2, $3, 0, 'usage_endpoint', $4, $5)`, user, secret, at, five, seven)
}

func hrI16(v int16) *int16 { return &v }

func hrSecret(ctx context.Context, t *testing.T, pool *pgxpool.Pool, user uuid.UUID, kind, label string, isDefault, disabled bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, disabled_at)
	    VALUES ($1, $2, $3, $4, $5, $6, 'master', CASE WHEN $7::boolean THEN now() ELSE NULL END)`,
		id, user, kind, label, isDefault, []byte{1}, disabled)
	return id
}

func hrStr(s string) *string { return &s }

// TestAnalyticsAnthropicHeadroomLiveDB: one fixture, both statements. The owner statement reads only
// its owner; the all-users statement keeps the same identity uuid under two owners apart, and lists
// every owner's. Covers a null five-hour reading (count 0), the labels of an active, a disabled and
// a hard-deleted token, the bucket ords, the samples at now (never read), and history_start and the
// outside count over every pair, including pairs that do not qualify.
func TestAnalyticsAnthropicHeadroomLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "hr-a-u@e2e")
	v := seedCapUser(ctx, t, pool, "hr-a-v@e2e")
	secA := hrSecret(ctx, t, pool, u, store.KindAnthropicToken, "main", true, false)
	secB := hrSecret(ctx, t, pool, u, store.KindAnthropicToken, "spare", false, true) // disabled, not deleted
	secC, secE, secF := uuid.New(), uuid.New(), uuid.New()                            // u's: no user_secrets row at all
	secD := hrSecret(ctx, t, pool, v, store.KindAnthropicToken, "v-main", true, false)

	now := slotsDay(3)
	// (u, A): day -1 (before the calendar), two readings on day 0, two null five-hour readings on day 1.
	hrClaudeSample(ctx, t, pool, u, secA, slotsDay(-1), hrI16(1), 1)
	hrClaudeSample(ctx, t, pool, u, secA, slotsAt(10), hrI16(40), 10)
	hrClaudeSample(ctx, t, pool, u, secA, slotsAt(11), hrI16(92), 20)
	hrClaudeSample(ctx, t, pool, u, secA, slotsAt(288), nil, 30) // exactly the start of bucket 2
	hrClaudeSample(ctx, t, pool, u, secA, slotsAt(289), nil, 35)
	hrClaudeSample(ctx, t, pool, u, secA, now, hrI16(99), 99)                    // at now: never read
	hrClaudeSample(ctx, t, pool, u, secA, now.Add(5*time.Minute), hrI16(99), 99) // after now: never read
	// (u, B): one reading in bucket 3. (u, C): one in bucket 1, the token's row is gone.
	hrClaudeSample(ctx, t, pool, u, secB, slotsAt(576), hrI16(10), 5)
	hrClaudeSample(ctx, t, pool, u, secC, slotsAt(3), hrI16(7), 7)
	// (u, E): only before the calendar, so no identity row, but its sample is the owner's history start.
	hrClaudeSample(ctx, t, pool, u, secE, slotsDay(-2), hrI16(3), 3)
	// (u, F): only at now, so it has no sample below now at all.
	hrClaudeSample(ctx, t, pool, u, secF, now, hrI16(50), 50)
	// v: the SAME identity uuid A under another owner (no user_secrets row of v's), and its own token.
	hrClaudeSample(ctx, t, pool, v, secA, slotsAt(300), hrI16(55), 44)
	hrClaudeSample(ctx, t, pool, v, secD, slotsDay(-3), hrI16(2), 2)
	hrClaudeSample(ctx, t, pool, v, secD, slotsAt(20), hrI16(1), 2)

	starts, ends := slotsCalendar(0, 1, 3)
	base := hrCall{Now: now, From: slotsDay(0), Starts: starts, Ends: ends}

	wantA := hrClaude{User: u, Secret: secA, Label: hrStr("main"), First: slotsDay(-1),
		Ords: []int32{1, 2}, Samples: []int64{2, 2}, FiveN: []int64{2, 0}, FiveMax: []int32{92, 0}, SevenN: []int64{2, 2}, SevenMax: []int32{20, 35}}
	wantB := hrClaude{User: u, Secret: secB, Label: hrStr("spare"), Disabled: true, First: slotsAt(576),
		Ords: []int32{3}, Samples: []int64{1}, FiveN: []int64{1}, FiveMax: []int32{10}, SevenN: []int64{1}, SevenMax: []int32{5}}
	wantC := hrClaude{User: u, Secret: secC, Deleted: true, First: slotsAt(3),
		Ords: []int32{1}, Samples: []int64{1}, FiveN: []int64{1}, FiveMax: []int32{7}, SevenN: []int64{1}, SevenMax: []int32{7}}

	t.Run("owner", func(t *testing.T) {
		c := base
		c.Owner = u
		rows, scope := hrClaudeRows(ctx, t, q, c)
		got := hrByKey(t, rows)
		if len(rows) != 3 {
			t.Fatalf("%d identity rows, want A, B and C only (E has no sample in the window, F only at now): %+v", len(rows), rows)
		}
		hrWantClaude(t, "A", got[[2]uuid.UUID{u, secA}], wantA)
		hrWantClaude(t, "B (disabled keeps its label)", got[[2]uuid.UUID{u, secB}], wantB)
		hrWantClaude(t, "C (deleted: no label)", got[[2]uuid.UUID{u, secC}], wantC)
		// The owner's first sample is E's, day -2; A's day -1 and E's day -2 sit before the calendar.
		hrWantScope(t, "owner scope", scope, hrScope{History: tp(slotsDay(-2)), Outside: 2})
		// A calendar for a window other than all passes outside_before = -infinity: nothing is outside.
		c.OutsideBefore = slotsNegInf
		_, scope = hrClaudeRows(ctx, t, q, c)
		hrWantScope(t, "owner -infinity scope", scope, hrScope{History: tp(slotsDay(-2))})
	})

	t.Run("all users", func(t *testing.T) {
		rows, scope := hrClaudeRows(ctx, t, q, base)
		got := hrByKey(t, rows)
		if len(rows) != 5 {
			t.Fatalf("%d identity rows, want (u,A) (u,B) (u,C) (v,A) (v,D): %+v", len(rows), rows)
		}
		withEmail := func(r hrClaude, email string) hrClaude { r.Email = email; return r }
		hrWantClaude(t, "(u,A)", got[[2]uuid.UUID{u, secA}], withEmail(wantA, "hr-a-u@e2e"))
		hrWantClaude(t, "(u,B)", got[[2]uuid.UUID{u, secB}], withEmail(wantB, "hr-a-u@e2e"))
		hrWantClaude(t, "(u,C)", got[[2]uuid.UUID{u, secC}], withEmail(wantC, "hr-a-u@e2e"))
		// The same identity uuid under v is a separate row, and v has no user_secrets row for it: deleted.
		hrWantClaude(t, "(v,A) the same uuid under another owner", got[[2]uuid.UUID{v, secA}], hrClaude{
			User: v, Secret: secA, Deleted: true, Email: "hr-a-v@e2e", First: slotsAt(300),
			Ords: []int32{2}, Samples: []int64{1}, FiveN: []int64{1}, FiveMax: []int32{55}, SevenN: []int64{1}, SevenMax: []int32{44}})
		hrWantClaude(t, "(v,D)", got[[2]uuid.UUID{v, secD}], hrClaude{
			User: v, Secret: secD, Label: hrStr("v-main"), Email: "hr-a-v@e2e", First: slotsDay(-3),
			Ords: []int32{1}, Samples: []int64{1}, FiveN: []int64{1}, FiveMax: []int32{1}, SevenN: []int64{1}, SevenMax: []int32{2}})
		// Pre-calendar samples: u's A and E, v's D; the earliest is D's, day -3.
		hrWantScope(t, "all scope", scope, hrScope{History: tp(slotsDay(-3)), Outside: 3})
	})
}

// TestAnalyticsAnthropicHeadroomOrdMappingLiveDB: a sample belongs to the bucket with
// start <= sample < min(end, now); the samples at a bucket end, at now and after now fall out; a
// sample in the window that no bucket covers keeps the identity listed with empty arrays.
func TestAnalyticsAnthropicHeadroomOrdMappingLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "hr-ord-u@e2e")
	sec := uuid.New()
	day1 := slotsDay(0).Add(23 * time.Hour) // a 23-hour first bucket, as on a spring-forward day
	now := day1.Add(24*time.Hour + 10*time.Minute)
	for i, at := range []time.Time{
		day1.Add(-5 * time.Minute), // last point of bucket 1
		day1,                       // first point of bucket 2: the end of bucket 1 is exclusive
		day1.Add(24 * time.Hour),   // first point of the partial bucket 3
		now.Add(-5 * time.Minute),  // last point before now: counted
		now,                        // at now: never read
		now.Add(5 * time.Minute),   // after now: never read
	} {
		hrClaudeSample(ctx, t, pool, u, sec, at, hrI16(int16(10+i)), int16(20+i))
	}
	starts := []time.Time{slotsDay(0), day1, day1.Add(24 * time.Hour)}
	ends := []time.Time{day1, day1.Add(24 * time.Hour), day1.Add(48 * time.Hour)}
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		rows, scope := hrClaudeRows(ctx, t, q, hrCall{Owner: owner, Now: now, From: slotsDay(0), Starts: starts, Ends: ends})
		if len(rows) != 1 {
			t.Fatalf("owner=%v: %d rows, want 1", owner != uuid.Nil, len(rows))
		}
		r := rows[0]
		if !slices.Equal(r.Ords, []int32{1, 2, 3}) || !slices.Equal(r.Samples, []int64{1, 1, 2}) {
			t.Errorf("owner=%v: ords %v samples %v, want [1 2 3] / [1 1 2]", owner != uuid.Nil, r.Ords, r.Samples)
		}
		// The partial bucket's maxima: the sample at its first point (12) and the one before now (13).
		if !slices.Equal(r.FiveMax, []int32{10, 11, 13}) || !slices.Equal(r.SevenMax, []int32{20, 21, 23}) {
			t.Errorf("owner=%v: five_max %v seven_max %v", owner != uuid.Nil, r.FiveMax, r.SevenMax)
		}
		// history_start excludes the samples at now and after: it is the first sample.
		hrWantScope(t, "scope", scope, hrScope{History: tp(day1.Add(-5 * time.Minute))})
	}

	// A calendar that ends before now does not absorb the samples at and after its end, although they
	// are before now: the identity still qualifies (a sample lies in [from, now)) with empty arrays
	// when none falls in a bucket.
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		rows, _ := hrClaudeRows(ctx, t, q, hrCall{Owner: owner, Now: now, From: slotsDay(0),
			Starts: []time.Time{slotsDay(0)}, Ends: []time.Time{day1}})
		if len(rows) != 1 || !slices.Equal(rows[0].Ords, []int32{1}) || !slices.Equal(rows[0].Samples, []int64{1}) {
			t.Errorf("owner=%v: short calendar rows %+v, want one identity with only the bucket-1 sample", owner != uuid.Nil, rows)
		}
		rows, _ = hrClaudeRows(ctx, t, q, hrCall{Owner: owner, Now: now, From: day1.Add(-time.Minute),
			Starts: []time.Time{slotsDay(0)}, Ends: []time.Time{day1.Add(-time.Hour)}})
		if len(rows) != 1 || len(rows[0].Ords) != 0 {
			t.Errorf("owner=%v: a calendar covering no sample: rows %+v, want the identity listed with empty arrays", owner != uuid.Nil, rows)
		}
	}
}

// TestAnalyticsHeadroomScopeOnlyRowLiveDB: with no qualifying identity (no sample in [from, now),
// including an empty calendar from window=all with samples and no runs) both providers return exactly
// one scope-only row carrying history_start, the outside count and truncated. Samples at now and
// after are not read; a late owner's history_start is its own, not the fleet's.
func TestAnalyticsHeadroomScopeOnlyRowLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	early := seedCapUser(ctx, t, pool, "hr-scope-early@e2e")
	late := seedCapUser(ctx, t, pool, "hr-scope-late@e2e")
	secE, secL, accE, accL := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := slotsDay(10)
	win := hrBucket("w", hrWin(hrF(1), hrI64(60), false), "null")
	// The early owner: fleet history far back. The late owner: one sample at day 5, one at now.
	for _, at := range []time.Time{slotsDay(0), slotsDay(1)} {
		hrClaudeSample(ctx, t, pool, early, secE, at, hrI16(5), 5)
		hrCodexSample(ctx, t, pool, early, accE, at, "["+win+"]")
	}
	hrClaudeSample(ctx, t, pool, late, secL, slotsDay(5), hrI16(5), 5)
	hrCodexSample(ctx, t, pool, late, accL, slotsDay(5), "["+win+"]")
	hrClaudeSample(ctx, t, pool, late, secL, now, hrI16(5), 5)
	hrCodexSample(ctx, t, pool, late, accL, now, "["+win+"]")

	// window=all of an owner with samples and no runs: from = now, no buckets, outside_before = from.
	empty := hrCall{Now: now, From: now, Starts: []time.Time{}, Ends: []time.Time{}}
	for _, c := range []struct {
		name  string
		owner uuid.UUID
		want  hrScope
	}{
		{"late owner", late, hrScope{History: tp(slotsDay(5)), Outside: 1}},
		{"early owner", early, hrScope{History: tp(slotsDay(0)), Outside: 2}},
		{"all users", uuid.Nil, hrScope{History: tp(slotsDay(0)), Outside: 3}},
	} {
		call := empty
		call.Owner = c.owner
		rows, scope := hrClaudeRows(ctx, t, q, call)
		if len(rows) != 0 {
			t.Errorf("%s claude: %d identity rows, want only the scope row", c.name, len(rows))
		}
		hrWantScope(t, c.name+" claude", scope, c.want)
		cx, scope := hrCodexRows(ctx, t, q, call)
		if len(cx) != 0 {
			t.Errorf("%s codex: %d identity rows, want only the scope row", c.name, len(cx))
		}
		hrWantScope(t, c.name+" codex", scope, c.want)
	}

	// No sample at all in the scope: history_start is NULL and nothing is outside.
	none := seedCapUser(ctx, t, pool, "hr-scope-none@e2e")
	call := empty
	call.Owner = none
	rows, scope := hrClaudeRows(ctx, t, q, call)
	if len(rows) != 0 {
		t.Errorf("an owner without samples: %d claude rows", len(rows))
	}
	hrWantScope(t, "no samples claude", scope, hrScope{})
	cx, scope := hrCodexRows(ctx, t, q, call)
	if len(cx) != 0 {
		t.Errorf("an owner without samples: %d codex rows", len(cx))
	}
	hrWantScope(t, "no samples codex", scope, hrScope{})
}

// hrManyIdentities returns n random identities sorted by uuid and writes one sample of each at day 1
// through insert; the identity with the largest uuid also gets an earlier sample at day -5.
func hrManyIdentities(n int, insert func(id uuid.UUID, at time.Time)) []uuid.UUID {
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.New()
	}
	slices.SortFunc(ids, hrCmpUUID)
	for _, id := range ids {
		insert(id, slotsDay(1))
	}
	insert(ids[n-1], slotsDay(-5))
	return ids
}

// hrPastTheCut are two fixed identities above every random one (a random uuid starts with
// ffffffff-ffff only with probability 2^-48): the 201st and the 202nd of the identity order.
var hrPastTheCut = []uuid.UUID{
	uuid.MustParse("ffffffff-ffff-4fff-bfff-fffffffffff1"),
	uuid.MustParse("ffffffff-ffff-4fff-bfff-fffffffffff2"),
}

// TestAnalyticsHeadroomIdentityCapLiveDB: 200 qualifying identities are returned whole and not
// truncated; with a 201st and a 202nd, exactly the first 200 in (user_id, identity) order come back,
// truncated is true on every row, and the identities past the cut still count toward history_start
// and the outside count. Both providers, both scopes.
func TestAnalyticsHeadroomIdentityCapLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	owner := seedCapUser(ctx, t, pool, "hr-cap-u@e2e")
	seedCapUser(ctx, t, pool, "hr-cap-v@e2e") // a second owner without samples: all-users order is user first
	now := slotsDay(3)
	starts, ends := slotsCalendar(0, 1, 3)
	win := "[" + hrBucket("w", hrWin(hrF(1), hrI64(60), false), "null") + "]"

	claudeIDs := hrManyIdentities(200, func(id uuid.UUID, at time.Time) { hrClaudeSample(ctx, t, pool, owner, id, at, hrI16(5), 5) })
	codexIDs := hrManyIdentities(200, func(id uuid.UUID, at time.Time) { hrCodexSample(ctx, t, pool, owner, id, at, win) })

	check := func(t *testing.T, label string, scopeOwner uuid.UUID, want hrScope) {
		t.Helper()
		call := hrCall{Owner: scopeOwner, Now: now, From: slotsDay(0), Starts: starts, Ends: ends}
		rows, scope := hrClaudeRows(ctx, t, q, call)
		hrWantScope(t, label+" claude", scope, want)
		var got []uuid.UUID
		for _, r := range rows {
			got = append(got, r.Secret)
		}
		if !slices.Equal(got, claudeIDs) {
			t.Errorf("%s claude: %d identities, first mismatch at %d; want the first 200 in order", label, len(got), hrFirstDiff(got, claudeIDs))
		}
		cx, scope := hrCodexRows(ctx, t, q, call)
		hrWantScope(t, label+" codex", scope, want)
		got = nil
		for _, r := range cx {
			got = append(got, r.Account)
		}
		if !slices.Equal(got, codexIDs) {
			t.Errorf("%s codex: %d rows, first mismatch at %d; want the first 200 in order", label, len(got), hrFirstDiff(got, codexIDs))
		}
	}
	// Exactly 200: all returned, no truncation; the largest uuid's day -5 sample is the history start.
	for _, o := range []uuid.UUID{owner, uuid.Nil} {
		check(t, "200 identities", o, hrScope{History: tp(slotsDay(-5)), Outside: 1})
	}

	// Two more identities past the cut, the 202nd with an earlier sample of its own.
	for _, id := range hrPastTheCut {
		hrClaudeSample(ctx, t, pool, owner, id, slotsDay(2), hrI16(5), 5)
		hrCodexSample(ctx, t, pool, owner, id, slotsDay(2), win)
	}
	hrClaudeSample(ctx, t, pool, owner, hrPastTheCut[1], slotsDay(-9), hrI16(5), 5)
	hrCodexSample(ctx, t, pool, owner, hrPastTheCut[1], slotsDay(-9), win)
	// The history start is the 202nd identity's day -9 sample and the outside count adds it to the day
	// -5 sample: the identities past the cut still count.
	for _, o := range []uuid.UUID{owner, uuid.Nil} {
		check(t, "202 identities", o, hrScope{History: tp(slotsDay(-9)), Outside: 2, Truncated: true})
	}
}

// TestAnalyticsHeadroomExactly201LiveDB: exactly 201 qualifying identities return exactly the first
// 200 in order, the 201st is absent, and truncated is true on every row; the absent identity still
// counts toward history_start and the outside count. Both providers, both scopes.
func TestAnalyticsHeadroomExactly201LiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	owner := seedCapUser(ctx, t, pool, "hr-201-u@e2e")
	now := slotsDay(3)
	starts, ends := slotsCalendar(0, 1, 3)
	win := "[" + hrBucket("w", hrWin(hrF(1), hrI64(60), false), "null") + "]"

	claudeIDs := hrManyIdentities(201, func(id uuid.UUID, at time.Time) { hrClaudeSample(ctx, t, pool, owner, id, at, hrI16(5), 5) })
	codexIDs := hrManyIdentities(201, func(id uuid.UUID, at time.Time) { hrCodexSample(ctx, t, pool, owner, id, at, win) })

	// The 201st identity (the largest uuid) owns the day -5 sample: it is the history start and the
	// only pre-calendar sample, though the identity itself is cut.
	want := hrScope{History: tp(slotsDay(-5)), Outside: 1, Truncated: true}
	for _, o := range []uuid.UUID{owner, uuid.Nil} {
		call := hrCall{Owner: o, Now: now, From: slotsDay(0), Starts: starts, Ends: ends}
		label := fmt.Sprintf("owner=%v", o != uuid.Nil)
		rows, scope := hrClaudeRows(ctx, t, q, call)
		hrWantScope(t, label+" claude", scope, want)
		var got []uuid.UUID
		for _, r := range rows {
			got = append(got, r.Secret)
		}
		if len(got) != 200 || !slices.Equal(got, claudeIDs[:200]) {
			t.Errorf("%s claude: %d identities, first mismatch at %d; want exactly the first 200", label, len(got), hrFirstDiff(got, claudeIDs[:200]))
		}
		if slices.Contains(got, claudeIDs[200]) {
			t.Errorf("%s claude: the 201st identity is present", label)
		}
		cx, scope := hrCodexRows(ctx, t, q, call)
		hrWantScope(t, label+" codex", scope, want)
		got = nil
		for _, r := range cx {
			got = append(got, r.Account)
		}
		if len(got) != 200 || !slices.Equal(got, codexIDs[:200]) {
			t.Errorf("%s codex: %d rows, first mismatch at %d; want exactly the first 200", label, len(got), hrFirstDiff(got, codexIDs[:200]))
		}
		if slices.Contains(got, codexIDs[200]) {
			t.Errorf("%s codex: the 201st identity is present", label)
		}
	}
}

// hrPrefixed returns n random identities whose first byte is prefix, sorted by uuid.
func hrPrefixed(n int, prefix byte) []uuid.UUID {
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.New()
		ids[i][0] = prefix
	}
	slices.SortFunc(ids, hrCmpUUID)
	return ids
}

// TestAnalyticsHeadroomCutOrderAcrossOwnersLiveDB: the cut is taken in (user_id, identity) order, not
// in identity order. The lower user_id owns 150 identities whose uuids all sort ABOVE the 100
// identities of the higher user_id, so the retained 200 are the lower user's 150 plus the first 50 of
// the higher user's (in identity order), while an identity-only order would keep all 100 of the higher
// user's and only the first 100 of the lower user's. Both providers, the all-users statements.
func TestAnalyticsHeadroomCutOrderAcrossOwnersLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	a, b := seedCapUser(ctx, t, pool, "hr-cut-a@e2e"), seedCapUser(ctx, t, pool, "hr-cut-b@e2e")
	lo, hi := a, b
	if hrCmpUUID(lo, hi) > 0 {
		lo, hi = hi, lo
	}
	loIDs, hiIDs := hrPrefixed(150, 0xe0), hrPrefixed(100, 0x10)
	win := "[" + hrBucket("w", hrWin(hrF(1), hrI64(60), false), "null") + "]"
	for _, id := range loIDs {
		hrClaudeSample(ctx, t, pool, lo, id, slotsDay(1), hrI16(5), 5)
		hrCodexSample(ctx, t, pool, lo, id, slotsDay(1), win)
	}
	for _, id := range hiIDs {
		hrClaudeSample(ctx, t, pool, hi, id, slotsDay(1), hrI16(5), 5)
		hrCodexSample(ctx, t, pool, hi, id, slotsDay(1), win)
	}
	var want [][2]uuid.UUID
	for _, id := range loIDs {
		want = append(want, [2]uuid.UUID{lo, id})
	}
	for _, id := range hiIDs[:50] {
		want = append(want, [2]uuid.UUID{hi, id})
	}
	starts, ends := slotsCalendar(0, 1, 3)
	call := hrCall{Now: slotsDay(3), From: slotsDay(0), Starts: starts, Ends: ends}
	wantScope := hrScope{History: tp(slotsDay(1)), Truncated: true}

	var got [][2]uuid.UUID
	rows, scope := hrClaudeRows(ctx, t, q, call)
	hrWantScope(t, "claude", scope, wantScope)
	for _, r := range rows {
		got = append(got, [2]uuid.UUID{r.User, r.Secret})
	}
	hrWantKeys(t, "claude", got, want)

	got = nil
	cx, scope := hrCodexRows(ctx, t, q, call)
	hrWantScope(t, "codex", scope, wantScope)
	for _, r := range cx {
		got = append(got, [2]uuid.UUID{r.User, r.Account})
	}
	hrWantKeys(t, "codex", got, want)
}

// hrWantKeys compares the retained (user, identity) keys in order and reports the first mismatch only.
func hrWantKeys(t *testing.T, what string, got, want [][2]uuid.UUID) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	i := 0
	for i < len(got) && i < len(want) && got[i] == want[i] {
		i++
	}
	t.Errorf("%s: %d keys, want %d; first mismatch at %d (got %v, want %v)", what, len(got), len(want), i,
		hrKeyAt(got, i), hrKeyAt(want, i))
}

func hrKeyAt(keys [][2]uuid.UUID, i int) any {
	if i < len(keys) {
		return keys[i]
	}
	return "none"
}

func hrFirstDiff(a, b []uuid.UUID) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// ---- Codex ------------------------------------------------------------------------------------

func hrF(v float64) *float64 { return &v }
func hrI64(v int64) *int64   { return &v }

// hrWin renders one stored window {"p","w","r","rd"}.
func hrWin(p *float64, w *int64, rd bool) string {
	ps, ws := "null", "null"
	if p != nil {
		ps = fmt.Sprint(*p)
	}
	if w != nil {
		ws = fmt.Sprint(*w)
	}
	return fmt.Sprintf(`{"p":%s,"w":%s,"r":null,"rd":%v}`, ps, ws, rd)
}

// hrBucket renders one stored bucket {"id","a","l","s1","s2"}; s1 and s2 are rendered windows or "null".
func hrBucket(id, s1, s2 string) string {
	return fmt.Sprintf(`{"id":%q,"a":true,"l":false,"s1":%s,"s2":%s}`, id, s1, s2)
}

func hrCodexSample(ctx context.Context, t *testing.T, pool *pgxpool.Pool, user, account uuid.UUID, at time.Time, buckets string) {
	t.Helper()
	mustExec(ctx, t, pool, `INSERT INTO codex_usage_samples
	        (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
	    VALUES ($1, $2, $3, 0, 0, $4::jsonb)`, user, account, at, buckets)
}

func hrAccount(ctx context.Context, t *testing.T, pool *pgxpool.Pool, user uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(ctx, t, pool, `INSERT INTO codex_provider_account (id, user_id, provider_user_id, workspace_account_id, sealed_login, sealed_with)
	    VALUES ($1, $2, $3, $3, $4, 'master')`, id, user, id.String(), []byte{1})
	return id
}

func hrLink(ctx context.Context, t *testing.T, pool *pgxpool.Pool, user, secret, account uuid.UUID) {
	t.Helper()
	mustExec(ctx, t, pool, `INSERT INTO codex_credential_state (user_secret_id, user_id, status, provider_account_id)
	    VALUES ($1, $2, 'linked', $3)`, secret, user, account)
}

// hrCodex is one row of the Codex statements: an identity with one window (or none).
type hrCodex struct {
	User, Account uuid.UUID
	Deleted       bool
	Aliases       []string
	AliasDisabled []bool
	Email         string
	First         time.Time
	WindowID      *string
	Slot          *string
	Seconds       *int64
	Rank, Total   *int64
	Ords          []int32
	Samples       []int64
	Reported      []int64
	MaxUsed       []float64
	Approx        []bool
}

func hrCodexRows(ctx context.Context, t *testing.T, q *store.Queries, c hrCall) ([]hrCodex, hrScope) {
	t.Helper()
	var rows []store.AnalyticsOwnerCodexHeadroomRow
	if c.Owner != uuid.Nil {
		r, err := q.AnalyticsOwnerCodexHeadroom(ctx, store.AnalyticsOwnerCodexHeadroomParams{
			UserID: c.Owner, Now: spendTS(c.Now), From: spendTS(c.From), OutsideBefore: hrBefore(c),
			BucketStarts: spendTSs(c.Starts), BucketEnds: spendTSs(c.Ends),
		})
		if err != nil {
			t.Fatalf("AnalyticsOwnerCodexHeadroom: %v", err)
		}
		rows = r
	} else {
		r, err := q.AnalyticsAllCodexHeadroom(ctx, store.AnalyticsAllCodexHeadroomParams{
			Now: spendTS(c.Now), From: spendTS(c.From), OutsideBefore: hrBefore(c),
			BucketStarts: spendTSs(c.Starts), BucketEnds: spendTSs(c.Ends),
		})
		if err != nil {
			t.Fatalf("AnalyticsAllCodexHeadroom: %v", err)
		}
		for _, x := range r {
			rows = append(rows, store.AnalyticsOwnerCodexHeadroomRow(x))
		}
	}
	if len(rows) == 0 {
		t.Fatal("no rows: the scope columns must always travel on at least one row")
	}
	scope := hrScope{History: hrTimePtr(rows[0].HistoryStart), Outside: rows[0].OutsideCalendarSamples, Truncated: rows[0].Truncated}
	if !rows[0].UserID.Valid {
		if len(rows) != 1 {
			t.Fatalf("a scope-only row came with %d other rows", len(rows)-1)
		}
		return nil, scope
	}
	var out []hrCodex
	for i, r := range rows {
		hrWantScope(t, fmt.Sprintf("row %d scope", i), hrScope{History: hrTimePtr(r.HistoryStart), Outside: r.OutsideCalendarSamples, Truncated: r.Truncated}, scope)
		if !r.UserID.Valid || !r.ProviderAccountID.Valid {
			t.Fatalf("row %d: NULL identity beside identity rows", i)
		}
		cx := hrCodex{
			User: hrUUID(r.UserID), Account: hrUUID(r.ProviderAccountID), Deleted: r.Deleted, Aliases: r.Aliases, AliasDisabled: r.AliasDisabled,
			Email: r.Email, Ords: r.Ords, Samples: r.Samples, Reported: r.Reported, MaxUsed: r.MaxUsed, Approx: r.Approx,
		}
		if r.FirstSample.Valid {
			cx.First = r.FirstSample.Time
		}
		if r.WindowID.Valid {
			cx.WindowID = &r.WindowID.String
		}
		if r.WindowSlot.Valid {
			cx.Slot = &r.WindowSlot.String
		}
		if r.WindowSeconds.Valid {
			cx.Seconds = &r.WindowSeconds.Int64
		}
		if r.WindowRank.Valid {
			cx.Rank = &r.WindowRank.Int64
		}
		if r.WindowTotal.Valid {
			cx.Total = &r.WindowTotal.Int64
		}
		if (cx.WindowID == nil) != (cx.Slot == nil) || (cx.Slot == nil) != (cx.Rank == nil) || (cx.Rank == nil) != (cx.Total == nil) {
			t.Errorf("row %d: window key columns are not all NULL or all set", i)
		}
		if cx.Rank == nil && len(r.Ords) != 0 {
			t.Errorf("row %d: a windowless row carries arrays: %v", i, r.Ords)
		}
		if n := len(r.Ords); len(r.Samples) != n || len(r.Reported) != n || len(r.MaxUsed) != n || len(r.Approx) != n {
			t.Errorf("row %d: parallel arrays of unequal length", i)
		}
		for j := 1; j < len(r.Ords); j++ {
			if r.Ords[j] <= r.Ords[j-1] {
				t.Errorf("row %d: ords not strictly increasing: %v", i, r.Ords)
			}
		}
		if len(r.Aliases) != len(r.AliasDisabled) {
			t.Errorf("row %d: aliases and alias_disabled differ in length", i)
		}
		if i > 0 {
			prev := out[i-1]
			cmp := hrCmpUUID(prev.User, cx.User)
			if cmp == 0 {
				cmp = hrCmpUUID(prev.Account, cx.Account)
			}
			switch {
			case cmp > 0:
				t.Errorf("rows %d and %d are not in (user_id, identity) order", i-1, i)
			case cmp == 0 && (prev.Rank == nil || cx.Rank == nil || *prev.Rank >= *cx.Rank):
				t.Errorf("rows %d and %d of one identity are not in window_rank order", i-1, i)
			}
		}
		out = append(out, cx)
	}
	return out, scope
}

// hrWantCodex is one expected window row (the identity columns are checked apart).
type hrWantCodex struct {
	ID       string
	Slot     string
	Seconds  *int64
	Rank     int64
	Ords     []int32
	Samples  []int64
	Reported []int64
	Max      []float64
	Approx   []bool
}

func hrWantWindow(t *testing.T, what string, got hrCodex, want hrWantCodex, total int64) {
	t.Helper()
	if got.WindowID == nil || *got.WindowID != want.ID || got.Slot == nil || *got.Slot != want.Slot {
		t.Errorf("%s: window (%v, %v), want (%q, %q)", what, got.WindowID, got.Slot, want.ID, want.Slot)
	}
	if (got.Seconds == nil) != (want.Seconds == nil) || (got.Seconds != nil && *got.Seconds != *want.Seconds) {
		t.Errorf("%s: window_seconds = %v, want %v", what, got.Seconds, want.Seconds)
	}
	if got.Rank == nil || *got.Rank != want.Rank || got.Total == nil || *got.Total != total {
		t.Errorf("%s: rank/total = %v/%v, want %d/%d", what, got.Rank, got.Total, want.Rank, total)
	}
	if !slices.Equal(got.Ords, want.Ords) || !slices.Equal(got.Samples, want.Samples) || !slices.Equal(got.Reported, want.Reported) ||
		!slices.Equal(got.MaxUsed, want.Max) || !slices.Equal(got.Approx, want.Approx) {
		t.Errorf("%s: arrays\n got  ords=%v samples=%v reported=%v max=%v approx=%v\n want ords=%v samples=%v reported=%v max=%v approx=%v",
			what, got.Ords, got.Samples, got.Reported, got.MaxUsed, got.Approx, want.Ords, want.Samples, want.Reported, want.Max, want.Approx)
	}
}

// hrCodexKeyFixture seeds the window-key fixture: owner u with account X (three linked aliases of
// which one is disabled, one default, and one unlinked secret), a windowless account Z, an account W
// without any alias, an account Y whose provider_account row is gone, and owner v holding samples
// under X's uuid too. The calendar is days 0 and 1, now is day 2.
type hrCodexKeyFixture struct {
	U, V             uuid.UUID
	X, Y, Z, W       uuid.UUID
	Now              time.Time
	Starts, Ends     []time.Time
	AliasDefaultName string
}

func hrSeedCodexKeys(ctx context.Context, t *testing.T, pool *pgxpool.Pool) hrCodexKeyFixture {
	t.Helper()
	f := hrCodexKeyFixture{
		U: seedCapUser(ctx, t, pool, "hr-cx-u@e2e"), V: seedCapUser(ctx, t, pool, "hr-cx-v@e2e"),
		Now: slotsDay(2), AliasDefaultName: "Default alias",
	}
	f.Starts, f.Ends = slotsCalendar(0, 1, 2)
	f.X, f.Z, f.W = hrAccount(ctx, t, pool, f.U), hrAccount(ctx, t, pool, f.U), hrAccount(ctx, t, pool, f.U)
	f.Y = uuid.New() // no codex_provider_account row
	l1 := hrSecret(ctx, t, pool, f.U, store.KindCodexAuth, f.AliasDefaultName, true, false)
	l2 := hrSecret(ctx, t, pool, f.U, store.KindCodexAuth, "second", false, true) // linked and disabled
	hrLink(ctx, t, pool, f.U, l1, f.X)
	hrLink(ctx, t, pool, f.U, l2, f.X)
	hrSecret(ctx, t, pool, f.U, store.KindCodexAuth, "unlinked", false, false) // no credential state row

	// X, day 0, grid points 1 and 2; day 1, grid point 1.
	hrCodexSample(ctx, t, pool, f.U, f.X, slotsAt(1), "["+
		hrBucket("same", hrWin(hrF(10), hrI64(18000), false), hrWin(hrF(20), hrI64(18000), false))+","+
		hrBucket("nw", hrWin(hrF(50), nil, false), "null")+","+
		hrBucket("np", hrWin(nil, hrI64(3600), false), "null")+"]")
	hrCodexSample(ctx, t, pool, f.U, f.X, slotsAt(2), "["+
		hrBucket("same", hrWin(hrF(15), hrI64(18000), true), hrWin(hrF(25), hrI64(18000), false))+","+
		hrBucket("nw", hrWin(hrF(60), hrI64(18000), false), "null")+","+
		hrBucket("np", hrWin(nil, hrI64(3600), false), "null")+"]")
	hrCodexSample(ctx, t, pool, f.U, f.X, slotsAt(289), "["+
		hrBucket("same", hrWin(hrF(5), hrI64(18000), false), "null")+"]")
	// Z: samples with no window at all: an empty array, and buckets whose windows are null.
	hrCodexSample(ctx, t, pool, f.U, f.Z, slotsAt(1), "[]")
	hrCodexSample(ctx, t, pool, f.U, f.Z, slotsAt(2), "["+hrBucket("x", "null", "null")+"]")
	// W: one window, no alias. Y: one window, no account row.
	hrCodexSample(ctx, t, pool, f.U, f.W, slotsAt(1), "["+hrBucket("only", hrWin(hrF(7), hrI64(60), false), "null")+"]")
	hrCodexSample(ctx, t, pool, f.U, f.Y, slotsAt(1), "["+hrBucket("only", hrWin(hrF(8), hrI64(60), false), "null")+"]")
	// Owner v: the same account uuid X under another owner (no row of v's), with its own window.
	hrCodexSample(ctx, t, pool, f.V, f.X, slotsAt(1), "["+hrBucket("other", hrWin(hrF(99), hrI64(60), false), "null")+"]")
	return f
}

// hrCodexByAccount groups rows by (user, account), in row order.
func hrCodexByAccount(rows []hrCodex) map[[2]uuid.UUID][]hrCodex {
	m := map[[2]uuid.UUID][]hrCodex{}
	for _, r := range rows {
		k := [2]uuid.UUID{r.User, r.Account}
		m[k] = append(m[k], r)
	}
	return m
}

// TestAnalyticsCodexHeadroomWindowKeysLiveDB: a window is (bucket id, slot, window seconds), with a
// NULL length a key value of its own. The same id with the same length in both slots is two windows;
// the same id and slot with a NULL length and 18000 seconds is two windows; a window whose every
// percent is null is reported with 0 reported readings; any approximate reset marks the bucket;
// windows rank by samples then id (C collation), slot and length; an identity with no window at all
// is one row with a NULL key; aliases carry their disabled flags and a deleted account is deleted.
func TestAnalyticsCodexHeadroomWindowKeysLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	f := hrSeedCodexKeys(ctx, t, pool)
	base := hrCall{Now: f.Now, From: slotsDay(0), Starts: f.Starts, Ends: f.Ends}

	check := func(t *testing.T, rows []hrCodex, withEmail bool) {
		t.Helper()
		email := func(s string) string {
			if withEmail {
				return s
			}
			return ""
		}
		g := hrCodexByAccount(rows)
		x := g[[2]uuid.UUID{f.U, f.X}]
		if len(x) != 5 {
			t.Fatalf("account X: %d window rows, want 5: %+v", len(x), x)
		}
		for i, r := range x {
			if r.Deleted || !slices.Equal(r.Aliases, []string{f.AliasDefaultName, "second"}) || !slices.Equal(r.AliasDisabled, []bool{false, true}) {
				t.Errorf("X row %d: deleted=%v aliases=%v disabled=%v, want the default alias then the disabled one (the unlinked secret is not an alias)", i, r.Deleted, r.Aliases, r.AliasDisabled)
			}
			if r.Email != email("hr-cx-u@e2e") || !r.First.Equal(slotsAt(1)) {
				t.Errorf("X row %d: email %q first_sample %v", i, r.Email, r.First)
			}
		}
		// Totals: same/primary/18000 3, np/primary/3600 2, same/secondary/18000 2, nw 1 each. Ties at 2
		// order by id: "np" < "same"; the two "nw" windows differ only in length, NULL last.
		hrWantWindow(t, "same primary", x[0], hrWantCodex{ID: "same", Slot: "primary", Seconds: hrI64(18000), Rank: 1,
			Ords: []int32{1, 2}, Samples: []int64{2, 1}, Reported: []int64{2, 1}, Max: []float64{15, 5}, Approx: []bool{true, false}}, 5)
		hrWantWindow(t, "np primary (not reported)", x[1], hrWantCodex{ID: "np", Slot: "primary", Seconds: hrI64(3600), Rank: 2,
			Ords: []int32{1}, Samples: []int64{2}, Reported: []int64{0}, Max: []float64{0}, Approx: []bool{false}}, 5)
		hrWantWindow(t, "same secondary (same id and length as the primary)", x[2], hrWantCodex{ID: "same", Slot: "secondary", Seconds: hrI64(18000), Rank: 3,
			Ords: []int32{1}, Samples: []int64{2}, Reported: []int64{2}, Max: []float64{25}, Approx: []bool{false}}, 5)
		hrWantWindow(t, "nw primary 18000", x[3], hrWantCodex{ID: "nw", Slot: "primary", Seconds: hrI64(18000), Rank: 4,
			Ords: []int32{1}, Samples: []int64{1}, Reported: []int64{1}, Max: []float64{60}, Approx: []bool{false}}, 5)
		hrWantWindow(t, "nw primary NULL length", x[4], hrWantCodex{ID: "nw", Slot: "primary", Seconds: nil, Rank: 5,
			Ords: []int32{1}, Samples: []int64{1}, Reported: []int64{1}, Max: []float64{50}, Approx: []bool{false}}, 5)

		z := g[[2]uuid.UUID{f.U, f.Z}]
		if len(z) != 1 {
			t.Fatalf("windowless account Z: %d rows, want exactly one: %+v", len(z), z)
		}
		if z[0].WindowID != nil || z[0].Rank != nil || z[0].Total != nil || len(z[0].Ords) != 0 || z[0].Deleted || !z[0].First.Equal(slotsAt(1)) {
			t.Errorf("Z: %+v, want one row with a NULL window key, empty arrays and its first sample", z[0])
		}
		w := g[[2]uuid.UUID{f.U, f.W}]
		if len(w) != 1 || w[0].Deleted || len(w[0].Aliases) != 0 || len(w[0].AliasDisabled) != 0 {
			t.Errorf("W (no alias): %+v, want one window, empty aliases, not deleted", w)
		} else {
			hrWantWindow(t, "W only", w[0], hrWantCodex{ID: "only", Slot: "primary", Seconds: hrI64(60), Rank: 1,
				Ords: []int32{1}, Samples: []int64{1}, Reported: []int64{1}, Max: []float64{7}, Approx: []bool{false}}, 1)
		}
		y := g[[2]uuid.UUID{f.U, f.Y}]
		if len(y) != 1 || !y[0].Deleted || len(y[0].Aliases) != 0 {
			t.Errorf("Y (account row gone): %+v, want deleted with no aliases", y)
		}
	}

	t.Run("owner", func(t *testing.T) {
		c := base
		c.Owner = f.U
		rows, scope := hrCodexRows(ctx, t, q, c)
		check(t, rows, false)
		if _, v := hrCodexByAccount(rows)[[2]uuid.UUID{f.V, f.X}]; v {
			t.Error("the owner statement returned another owner's samples of the same account uuid")
		}
		hrWantScope(t, "owner scope", scope, hrScope{History: tp(slotsAt(1))})
	})

	t.Run("all users", func(t *testing.T) {
		rows, scope := hrCodexRows(ctx, t, q, base)
		check(t, rows, true)
		// The same account uuid under v is its own identity: no account row of v's, so deleted, no aliases.
		vx := hrCodexByAccount(rows)[[2]uuid.UUID{f.V, f.X}]
		if len(vx) != 1 || !vx[0].Deleted || len(vx[0].Aliases) != 0 || vx[0].Email != "hr-cx-v@e2e" {
			t.Fatalf("(v, X): %+v, want one deleted row of v with no aliases", vx)
		}
		hrWantWindow(t, "(v,X) window", vx[0], hrWantCodex{ID: "other", Slot: "primary", Seconds: hrI64(60), Rank: 1,
			Ords: []int32{1}, Samples: []int64{1}, Reported: []int64{1}, Max: []float64{99}, Approx: []bool{false}}, 1)
		hrWantScope(t, "all scope", scope, hrScope{History: tp(slotsAt(1))})
	})
}

// TestAnalyticsCodexHeadroomWindowCapLiveDB: at most 8 windows per identity, ranked by the number of
// samples then bucket id in the C collation; window_total counts them all. Nine windows w1..w9
// (counts 1,1,3,4,...,9) with the two one-sample windows named "Zed" and "alpha": in the C collation
// "Zed" sorts before "alpha" (an en_US ordering would put "alpha" first), so "alpha" is the ninth.
func TestAnalyticsCodexHeadroomWindowCapLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "hr-cap9-u@e2e")
	acc := hrAccount(ctx, t, pool, u)
	counts := map[string]int{"Zed": 1, "alpha": 1, "w3": 3, "w4": 4, "w5": 5, "w6": 6, "w7": 7, "w8": 8, "w9": 9}
	for j := 1; j <= 9; j++ { // sample j carries every window whose count is at least j
		var bs []string
		for _, id := range []string{"Zed", "alpha", "w3", "w4", "w5", "w6", "w7", "w8", "w9"} {
			if counts[id] >= j {
				bs = append(bs, hrBucket(id, hrWin(hrF(float64(j)), hrI64(60), false), "null"))
			}
		}
		hrCodexSample(ctx, t, pool, u, acc, slotsAt(j), "["+strings.Join(bs, ",")+"]")
	}
	starts, ends := slotsCalendar(0, 1, 1)
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		rows, _ := hrCodexRows(ctx, t, q, hrCall{Owner: owner, Now: slotsDay(1), From: slotsDay(0), Starts: starts, Ends: ends})
		if len(rows) != 8 {
			t.Fatalf("owner=%v: %d window rows, want 8", owner != uuid.Nil, len(rows))
		}
		var ids []string
		for i, r := range rows {
			ids = append(ids, *r.WindowID)
			if *r.Rank != int64(i+1) || *r.Total != 9 {
				t.Errorf("row %d: rank/total = %d/%d, want %d/9", i, *r.Rank, *r.Total, i+1)
			}
		}
		if want := []string{"w9", "w8", "w7", "w6", "w5", "w4", "w3", "Zed"}; !slices.Equal(ids, want) {
			t.Errorf("owner=%v: kept windows %v, want %v (alpha, the 9th, is dropped)", owner != uuid.Nil, ids, want)
		}
	}
}

// TestAnalyticsCodexHeadroomSlotTieBreakLiveDB: two windows that tie on total samples and share the
// bucket id and the window length differ only by slot, and rank primary before secondary. In the
// first account the tie decides the 8th kept window: seven windows with 3..9 samples outrank the tied
// pair, so the primary is kept (rank 8), the secondary is dropped, and window_total is 9. In the
// second both are kept, primary at rank 1 and secondary at rank 2.
func TestAnalyticsCodexHeadroomSlotTieBreakLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "hr-tie-u@e2e")
	cap8, pair := hrAccount(ctx, t, pool, u), hrAccount(ctx, t, pool, u)
	both := func(p float64) string {
		return hrBucket("t", hrWin(hrF(p), hrI64(60), false), hrWin(hrF(p), hrI64(60), false))
	}
	for j := 1; j <= 9; j++ { // sample j carries w3..w9 with a count of at least j; "t" is in the first two samples only
		var bs []string
		for c := 3; c <= 9; c++ {
			if c >= j {
				bs = append(bs, hrBucket(fmt.Sprintf("w%d", c), hrWin(hrF(float64(j)), hrI64(60), false), "null"))
			}
		}
		if j <= 2 {
			bs = append(bs, both(float64(j)))
		}
		hrCodexSample(ctx, t, pool, u, cap8, slotsAt(j), "["+strings.Join(bs, ",")+"]")
	}
	hrCodexSample(ctx, t, pool, u, pair, slotsAt(1), "["+both(7)+"]")

	starts, ends := slotsCalendar(0, 1, 1)
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		label := fmt.Sprintf("owner=%v", owner != uuid.Nil)
		rows, _ := hrCodexRows(ctx, t, q, hrCall{Owner: owner, Now: slotsDay(1), From: slotsDay(0), Starts: starts, Ends: ends})
		g := hrCodexByAccount(rows)
		c8 := g[[2]uuid.UUID{u, cap8}]
		if len(c8) != 8 {
			t.Fatalf("%s: %d windows kept for the tied account, want 8", label, len(c8))
		}
		last := c8[7]
		if last.WindowID == nil || *last.WindowID != "t" || last.Slot == nil || *last.Slot != "primary" || *last.Rank != 8 || *last.Total != 9 {
			t.Errorf("%s: 8th window %+v (id %v slot %v), want t/primary rank 8 of 9", label, last, last.WindowID, last.Slot)
		}
		for _, r := range c8 {
			if *r.WindowID == "t" && *r.Slot != "primary" {
				t.Errorf("%s: the secondary slot of the tied pair was kept at rank %d", label, *r.Rank)
			}
		}
		pr := g[[2]uuid.UUID{u, pair}]
		if len(pr) != 2 {
			t.Fatalf("%s: %d windows for the pair account, want 2", label, len(pr))
		}
		for i, slot := range []string{"primary", "secondary"} {
			hrWantWindow(t, fmt.Sprintf("%s pair %s", label, slot), pr[i], hrWantCodex{ID: "t", Slot: slot, Seconds: hrI64(60), Rank: int64(i + 1),
				Ords: []int32{1}, Samples: []int64{1}, Reported: []int64{1}, Max: []float64{7}, Approx: []bool{false}}, 2)
		}
	}
}

// TestAnalyticsCodexHeadroomOrdMappingLiveDB: the bucket membership of Codex samples is the same as
// Claude's: a sample at the bucket end or at now is not in the bucket.
func TestAnalyticsCodexHeadroomOrdMappingLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	q := store.New(pool)
	u := seedCapUser(ctx, t, pool, "hr-cxord-u@e2e")
	acc := hrAccount(ctx, t, pool, u)
	now := slotsDay(2)
	win := func(p float64) string { return "[" + hrBucket("w", hrWin(hrF(p), hrI64(60), false), "null") + "]" }
	hrCodexSample(ctx, t, pool, u, acc, slotsDay(1).Add(-5*time.Minute), win(1)) // last point of bucket 1
	hrCodexSample(ctx, t, pool, u, acc, slotsDay(1), win(2))                     // first point of bucket 2
	hrCodexSample(ctx, t, pool, u, acc, now.Add(-5*time.Minute), win(3))         // bucket 2, last point before now
	hrCodexSample(ctx, t, pool, u, acc, now, win(90))                            // at now: never read
	hrCodexSample(ctx, t, pool, u, acc, now.Add(5*time.Minute), win(91))         // after now: never read
	starts, ends := slotsCalendar(0, 1, 2)
	for _, owner := range []uuid.UUID{u, uuid.Nil} {
		rows, scope := hrCodexRows(ctx, t, q, hrCall{Owner: owner, Now: now, From: slotsDay(0), Starts: starts, Ends: ends})
		if len(rows) != 1 {
			t.Fatalf("owner=%v: %d rows, want 1", owner != uuid.Nil, len(rows))
		}
		hrWantWindow(t, "window", rows[0], hrWantCodex{ID: "w", Slot: "primary", Seconds: hrI64(60), Rank: 1,
			Ords: []int32{1, 2}, Samples: []int64{1, 2}, Reported: []int64{1, 2}, Max: []float64{1, 3}, Approx: []bool{false, false}}, 1)
		hrWantScope(t, "scope", scope, hrScope{History: tp(slotsDay(1).Add(-5 * time.Minute))})
		// A calendar ending at day 1: the sample at the bucket end is outside it but the identity stays.
		rows, _ = hrCodexRows(ctx, t, q, hrCall{Owner: owner, Now: now, From: slotsDay(0), Starts: starts[:1], Ends: ends[:1]})
		if len(rows) != 1 || !slices.Equal(rows[0].Ords, []int32{1}) || !slices.Equal(rows[0].Samples, []int64{1}) {
			t.Errorf("owner=%v: short calendar rows %+v, want only the bucket-1 sample", owner != uuid.Nil, rows)
		}
	}
}

// TestAnalyticsCodexHeadroomExpansionParityLiveDB: the committed statements expand the stored
// buckets with a -> / ->> chain. A jsonb_to_recordset / jsonb_to_record expansion is kept here as the
// timing alternative; on the window-key fixture (null s1 and s2, [], a null window length, a null percent,
// an approximate reset) the two must produce the same window tuples.
func TestAnalyticsCodexHeadroomExpansionParityLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	hrSeedCodexKeys(ctx, t, pool)
	const chain = `
	SELECT t::text FROM (
	  SELECT s.user_id, s.provider_account_id, s.bucket_start, (b.v ->> 'id')::text AS wid, win.slot,
	         (win.j ->> 'w')::numeric::bigint AS w, (win.j ->> 'p')::numeric AS p,
	         COALESCE((win.j ->> 'rd')::boolean, false) AS rd
	  FROM codex_usage_samples s
	  CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
	  CROSS JOIN LATERAL (
	      SELECT 'primary'::text AS slot, b.v -> 's1' AS j
	      UNION ALL
	      SELECT 'secondary'::text AS slot, b.v -> 's2' AS j
	  ) win
	  WHERE jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
	) t ORDER BY 1`
	const recordset = `
	SELECT t::text FROM (
	  SELECT s.user_id, s.provider_account_id, s.bucket_start, b.id AS wid, win.slot,
	         r.w, r.p, COALESCE(r.rd, false) AS rd
	  FROM codex_usage_samples s
	  CROSS JOIN LATERAL jsonb_to_recordset(s.buckets) AS b(id text, s1 jsonb, s2 jsonb)
	  CROSS JOIN LATERAL (
	      SELECT 'primary'::text AS slot, b.s1 AS j WHERE jsonb_typeof(b.s1) = 'object'
	      UNION ALL
	      SELECT 'secondary'::text AS slot, b.s2 AS j WHERE jsonb_typeof(b.s2) = 'object'
	  ) win
	  CROSS JOIN LATERAL jsonb_to_record(win.j) AS r(p numeric, w bigint, rd boolean)
	  WHERE b.id IS NOT NULL
	) t ORDER BY 1`
	read := func(sql string) []string {
		rows, err := pool.Query(ctx, sql)
		if err != nil {
			t.Fatalf("expansion: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	a, b := read(chain), read(recordset)
	if len(a) == 0 {
		t.Fatal("the fixture expands to no window")
	}
	if !slices.Equal(a, b) {
		t.Errorf("the two expansions differ:\n chain     %q\n recordset %q", a, b)
	}
}
