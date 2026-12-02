package handler

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4898: the supporting_failures selection and mapping, none of which need a database.

// The fixed selection order holds exactly the members of runkind.Supporting(), so a new
// supporting kind cannot be forgotten, and its order is pinned.
func TestSupportingReliabilityOrderCoversSupportingKinds(t *testing.T) {
	order := supportingReliabilityOrder[:]
	want := runkind.Supporting()
	if len(order) != len(want) {
		t.Fatalf("fixed order %v has %d kinds, runkind.Supporting() %v has %d", order, len(order), want, len(want))
	}
	if !slices.Equal(slices.Sorted(slices.Values(order)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("fixed order %v is not a permutation of runkind.Supporting() %v", order, want)
	}
	pinned := []string{"cross_check", "judge", "chat", "eval_trial", "eval_grade", "eval_holdout"}
	if !slices.Equal(order, pinned) {
		t.Fatalf("fixed order = %v, want %v", order, pinned)
	}
}

func TestSupportingReliabilityKindsSelection(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"default (every kind)", runkind.All(), []string{"cross_check", "judge", "chat", "eval_trial", "eval_grade", "eval_holdout"}},
		{"supporting", runkind.Supporting(), []string{"cross_check", "judge", "chat", "eval_trial", "eval_grade", "eval_holdout"}},
		{"cross_check only", []string{runkind.CrossCheck}, []string{"cross_check"}},
		{"eval_grade only", []string{runkind.EvalGrade}, []string{"eval_grade"}},
		{"eval_holdout only", []string{runkind.EvalHoldout}, []string{"eval_holdout"}},
		{"delivery", runkind.Delivery(), []string{}},
		{"mixed", []string{runkind.Issue, runkind.Chat, runkind.Job, runkind.EvalTrial}, []string{"chat", "eval_trial"}},
		{"none", nil, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := supportingReliabilityKinds(tc.in)
			if got == nil || !slices.Equal(got, tc.want) {
				t.Fatalf("supportingReliabilityKinds(%v) = %#v, want %#v (non-nil)", tc.in, got, tc.want)
			}
		})
	}
}

func TestMapAnalyticsSupportingFailures(t *testing.T) {
	sk := []string{runkind.CrossCheck, runkind.Chat}
	failedAt := time.Date(2031, 6, 14, 9, 30, 0, 0, time.FixedZone("x", 3600))
	run, user := uuid.New(), uuid.New()
	rows := []store.AnalyticsOwnerSupportingFailuresRow{
		{Kind: runkind.CrossCheck, Finished: 4, Failed: 1},
		{Kind: runkind.Chat, Finished: 2, Failed: 2, Found: true, FailedAt: pgtype.Timestamptz{Time: failedAt, Valid: true}, RunID: run, Origin: "agent_failure", FailedUserID: user},
	}
	got, err := mapAnalyticsSupportingFailures(sk, rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Kinds) != 2 || got.Kinds[0].Kind != "cross_check" || got.Kinds[0].Finished != 4 || got.Kinds[0].Failed != 1 || got.Kinds[0].Latest != nil {
		t.Fatalf("kinds[0] = %+v, want cross_check 4/1 with no latest (never a zero timestamp)", got.Kinds[0])
	}
	l := got.Kinds[1].Latest
	if got.Kinds[1].Kind != "chat" || l == nil || !l.FailedAt.Equal(failedAt) || l.FailedAt.Location() != time.UTC ||
		l.RunID != run.String() || l.Origin != "agent_failure" || l.UserID != user.String() {
		t.Fatalf("kinds[1] = %+v latest %+v", got.Kinds[1], l)
	}

	bad := map[string][]store.AnalyticsOwnerSupportingFailuresRow{
		"too few rows":   rows[:1],
		"too many rows":  append(slices.Clone(rows), store.AnalyticsOwnerSupportingFailuresRow{Kind: runkind.Judge}),
		"wrong kind":     {rows[0], {Kind: runkind.Judge}},
		"swapped order":  {rows[1], rows[0]},
		"no rows":        nil,
		"found no stamp": {rows[0], {Kind: runkind.Chat, Found: true}},
	}
	for name, in := range bad {
		if _, err := mapAnalyticsSupportingFailures(sk, in); err == nil {
			t.Errorf("%s: want an error, never a misreported panel", name)
		}
	}
}
