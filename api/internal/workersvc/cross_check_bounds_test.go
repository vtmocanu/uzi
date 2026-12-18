package workersvc

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/runkind"
)

func boundedCheckerFixture(t *testing.T) *ClaimPayload {
	t.Helper()
	c := PlanCrossCheckCandidate{PlanMd: "plan", Milestones: json.RawMessage("[]"),
		RequiredCapabilities: []string{}, RequiredTools: []string{}, SizeClass: "s", BaseCommit: strings.Repeat("a", 40)}
	digest, err := c.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return &ClaimPayload{Kind: "cross_check", RunID: uuid.NewString(),
		CrossCheck: &ClaimPlanCrossCheck{Stage: "plan", Round: 1, LeadRunID: uuid.NewString(),
			CandidateDigest: hex.EncodeToString(digest), DeadlineAt: time.Now().Add(time.Minute),
			PlanCrossCheckCandidate: c}}
}

func TestPlanCrossCheckRoundAwareWireBounds(t *testing.T) {
	for _, round := range []int32{1, 2, 3, 4, 5} {
		p := boundedCheckerFixture(t)
		p.CrossCheck.Round = round
		if _, err := MarshalCrossCheckClaim(p); err != nil {
			t.Fatalf("bounded round %d refused on wire: %v", round, err)
		}
	}
	for _, round := range []int32{0, 6} {
		p := boundedCheckerFixture(t)
		p.CrossCheck.Round = round
		if _, err := MarshalCrossCheckClaim(p); !errors.Is(err, ErrCrossCheckRefused) {
			t.Fatalf("invalid round %d accepted: %v", round, err)
		}
	}
}

func TestCheckerContextPayloadBounds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cap   int
		title bool
	}{
		{"title", 4096, true}, {"body", 262144, false},
	} {
		for _, extra := range []int{0, 1} {
			t.Run(tc.name+strconv.Itoa(extra), func(t *testing.T) {
				p := boundedCheckerFixture(t)
				value := strings.Repeat("é", tc.cap/2) + strings.Repeat("x", extra)
				if tc.title {
					p.IssueTitle = value
				} else {
					p.IssueDescription = value
				}
				raw, err := MarshalCrossCheckClaim(p)
				if extra == 0 {
					if err != nil {
						t.Fatal(err)
					}
					var decoded ClaimPayload
					if err := json.Unmarshal(raw, &decoded); err != nil {
						t.Fatal(err)
					}
					if decoded.IssueTitle != p.IssueTitle || decoded.IssueDescription != p.IssueDescription {
						t.Fatal("context truncated")
					}
				} else if !errors.Is(err, ErrCrossCheckRefused) || raw != nil {
					t.Fatal("oversized context delivered")
				}
			})
		}
	}
}

func TestCheckerEnvelopeBoundsWithoutMarker(t *testing.T) {
	p := boundedCheckerFixture(t)
	// HTML escaping contributes six encoded bytes per '<'. Pad an ordinary
	// claim field to hit the full envelope bound without an unbounded fixture.
	p.IssueDescription = strings.Repeat("<", 262144)
	p.Branch = strPtr("")
	base, err := MarshalCrossCheckClaim(p)
	if err != nil {
		t.Fatal(err)
	}
	padding := strings.Repeat("x", 2097152-len(base))
	p.Branch = &padding
	raw, err := MarshalCrossCheckClaim(p)
	if err != nil || len(raw) != 2097152 || raw[len(raw)-1] != '\n' {
		t.Fatal("exact envelope refused or newline missing")
	}
	padding += "x"
	if raw, err := MarshalCrossCheckClaim(p); !errors.Is(err, ErrCrossCheckRefused) || raw != nil {
		t.Fatal("plus-one envelope delivered")
	}
	p.Kind = "issue"
	p.CrossCheck = nil
	p.IssueTitle = strings.Repeat("x", 4097)
	if _, err := MarshalCrossCheckClaim(p); err != nil {
		t.Fatal("ordinary claim changed")
	}
	p.Kind = "cross_check"
	if _, err := MarshalCrossCheckClaim(p); !errors.Is(err, ErrCrossCheckRefused) {
		t.Fatal("decoded checker without dedicated input accepted")
	}
	p = boundedCheckerFixture(t)
	p.CrossCheck.CandidateDigest = strings.Repeat("0", 64)
	if _, err := MarshalCrossCheckClaim(p); !errors.Is(err, ErrCrossCheckRefused) {
		t.Fatal("incoherent checker accepted")
	}
}

func TestPlanRepoInstructionsConsentFieldStageBounds(t *testing.T) {
	yes := true
	plan := boundedCheckerFixture(t)
	plan.CrossCheck.PlanRepoInstructionsEnabled = &yes
	if err := ValidateCrossCheckClaim(plan); err != nil {
		t.Fatalf("plan claim with consent field refused: %v", err)
	}
	code := guidanceWireFixture(t)
	if err := ValidateCrossCheckClaim(code); err != nil {
		t.Fatalf("baseline code claim refused: %v", err)
	}
	code.CrossCheck.PlanRepoInstructionsEnabled = &yes
	if err := ValidateCrossCheckClaim(code); !errors.Is(err, ErrCrossCheckRefused) {
		t.Fatalf("code claim carrying the plan-only field accepted: %v", err)
	}
}

// lead_kind is plan-stage only and only ever "self_improve": the claim guard refuses any other
// value on a plan claim and the field on a code claim, before the envelope is considered.
func TestPlanCrossCheckLeadKindFieldBounds(t *testing.T) {
	plan := boundedCheckerFixture(t)
	plan.CrossCheck.LeadKind = runkind.SelfImprove
	if err := ValidateCrossCheckClaim(plan); err != nil {
		t.Fatalf("plan claim with lead_kind self_improve refused: %v", err)
	}
	if _, err := MarshalCrossCheckClaim(plan); err != nil {
		t.Fatalf("plan claim with lead_kind self_improve not marshalled: %v", err)
	}
	for _, kind := range []string{runkind.Issue, runkind.Task, runkind.CrossCheck, "SELF_IMPROVE", " self_improve", "self_improve "} {
		p := boundedCheckerFixture(t)
		p.CrossCheck.LeadKind = kind
		if err := ValidateCrossCheckClaim(p); !errors.Is(err, ErrCrossCheckRefused) {
			t.Fatalf("plan claim with lead_kind %q accepted: %v", kind, err)
		}
		if raw, err := MarshalCrossCheckClaim(p); !errors.Is(err, ErrCrossCheckRefused) || raw != nil {
			t.Fatalf("plan claim with lead_kind %q marshalled: %v", kind, err)
		}
	}
	code := guidanceWireFixture(t)
	if err := ValidateCrossCheckClaim(code); err != nil {
		t.Fatalf("baseline code claim refused: %v", err)
	}
	for _, kind := range []string{runkind.SelfImprove, runkind.Issue} {
		code := guidanceWireFixture(t)
		code.CrossCheck.LeadKind = kind
		if err := ValidateCrossCheckClaim(code); !errors.Is(err, ErrCrossCheckRefused) {
			t.Fatalf("code claim carrying lead_kind %q accepted: %v", kind, err)
		}
	}
}

const leadKindWireBytes = len(`,"lead_kind":"self_improve"`)

// leadKindPlan builds a plan checker claim that encodes to exactly n bytes (no trailing newline)
// while it carries no lead_kind, comments or steering: the size the envelope admission measures.
func leadKindPlan(t *testing.T, n int) *ClaimPayload {
	t.Helper()
	p := boundedCheckerFixture(t)
	padEnvelopeTo(t, p, n)
	return p
}

// leadKindPair returns two otherwise identical claims of n raw bytes, the second tagged with
// lead_kind. The fixture's run ids and deadline are random, so the pair must share them.
func leadKindPair(t *testing.T, n int) (plain, tagged *ClaimPayload) {
	t.Helper()
	plain = leadKindPlan(t, n)
	cp, input := *plain, *plain.CrossCheck
	input.LeadKind = runkind.SelfImprove
	cp.CrossCheck = &input
	return plain, &cp
}

// issueCommentsWireBytes is how many encoded bytes the issue comments fixture adds to a claim.
func issueCommentsWireBytes(t *testing.T) int {
	t.Helper()
	p := boundedCheckerFixture(t)
	without, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	p.IssueComments = issueCommentsFixture()
	with, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return len(with) - len(without)
}

func TestMarshalCrossCheckClaimLeadKindLeavesAdmissionAndCommentsAlone(t *testing.T) {
	limit := crossCheckEnvelopeBytes
	c := issueCommentsWireBytes(t)
	for _, n := range []int{100000, limit / 2, limit - c - 30, limit - c - 28, limit - c - 27, limit - c - 1, limit - c,
		limit - c + 1, limit - 28, limit - 27, limit - 26, limit - 1, limit, limit + 1} {
		for _, comments := range []bool{false, true} {
			t.Run(fmt.Sprintf("limit%+d/comments=%v", n-limit, comments), func(t *testing.T) {
				plain, tagged := leadKindPair(t, n)
				if comments {
					plain.IssueComments, tagged.IssueComments = issueCommentsFixture(), issueCommentsFixture()
				}
				want, wantErr := MarshalCrossCheckClaim(plain)
				got, gotErr := MarshalCrossCheckClaim(tagged)
				if (wantErr == nil) != (gotErr == nil) {
					t.Fatalf("admission moved with lead_kind: without=%v with=%v", wantErr, gotErr)
				}
				if wantErr != nil {
					if !errors.Is(gotErr, ErrCrossCheckRefused) || got != nil {
						t.Fatalf("refusal leaked bytes or changed class: %v", gotErr)
					}
					return
				}
				if strings.Contains(string(got), "issue_comments") != strings.Contains(string(want), "issue_comments") {
					t.Fatal("lead_kind changed which claims keep their comments")
				}
				if len(got) > limit {
					t.Fatalf("claim of %d bytes beyond the %d byte limit", len(got), limit)
				}
				// The field is the only difference: stripping it must give back the plain bytes.
				if stripped := strings.Replace(string(got), `,"lead_kind":"self_improve"`, "", 1); stripped != string(want) {
					t.Fatal("lead_kind changed more than its own key")
				}
			})
		}
	}
}

func TestMarshalCrossCheckClaimLeadKindEnvelopeEdges(t *testing.T) {
	limit := crossCheckEnvelopeBytes
	c := issueCommentsWireBytes(t)
	if c <= leadKindWireBytes {
		t.Fatalf("comments fixture (%d bytes) must outweigh lead_kind (%d bytes) for the dropped-comments edge", c, leadKindWireBytes)
	}
	for _, tc := range []struct {
		name                         string
		n                            int
		comments                     bool
		wantKey, wantComments, exact bool
	}{
		{"fits to the last byte", limit - leadKindWireBytes - 1, false, true, false, true},
		{"one byte too large for the field", limit - leadKindWireBytes, false, false, false, false},
		{"largest admitted claim", limit - 1, false, false, false, false},
		{"comments and field both fit", limit - c - leadKindWireBytes - 1, true, true, true, true},
		{"comments fit, field does not", limit - c - leadKindWireBytes, true, false, true, false},
		{"comments dropped, field fits", limit - c, true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := leadKindPlan(t, tc.n)
			p.CrossCheck.LeadKind = runkind.SelfImprove
			if tc.comments {
				p.IssueComments = issueCommentsFixture()
			}
			raw, omitted, err := MarshalCrossCheckClaimReport(p)
			if err != nil {
				t.Fatalf("admitted claim refused: %v", err)
			}
			if omitted == tc.wantKey {
				t.Fatalf("size omission reported=%v with lead_kind delivered=%v", omitted, tc.wantKey)
			}
			if plain, err := MarshalCrossCheckClaim(p); err != nil || string(plain) != string(raw) {
				t.Fatalf("wrapper bytes differ from the reporting marshal: %v", err)
			}
			s := string(raw)
			if has := strings.Contains(s, `"lead_kind":"self_improve"`); has != tc.wantKey {
				t.Fatalf("lead_kind present=%v, want %v", has, tc.wantKey)
			}
			if !tc.wantKey && strings.Contains(s, `"lead_kind"`) {
				t.Fatal("a dropped lead_kind left its key behind")
			}
			if has := strings.Contains(s, `"issue_comments"`); has != tc.wantComments {
				t.Fatalf("issue_comments present=%v, want %v", has, tc.wantComments)
			}
			if tc.exact && len(raw) != limit {
				t.Fatalf("claim is %d bytes, want exactly the %d byte limit", len(raw), limit)
			}
			if len(raw) > limit || raw[len(raw)-1] != '\n' {
				t.Fatalf("claim of %d bytes beyond the limit or without its newline", len(raw))
			}
			if tc.wantKey {
				var decoded ClaimPayload
				if err := json.Unmarshal(raw, &decoded); err != nil || decoded.CrossCheck == nil || decoded.CrossCheck.LeadKind != runkind.SelfImprove {
					t.Fatalf("lead_kind did not survive delivery: %v", err)
				}
			}
		})
	}
}

// Steering keeps its own growth bound whether or not lead_kind rides along: a claim whose field
// no longer fits gets the steering without it, and a claim that fits carries both.
func TestMarshalCrossCheckClaimLeadKindWithOwnerSteering(t *testing.T) {
	limit := crossCheckEnvelopeBytes
	snapshot := maximalEscapeSnapshot("<")
	for _, n := range []int{limit - leadKindWireBytes, limit - 14, limit - 1} {
		t.Run(fmt.Sprintf("limit%+d", n-limit), func(t *testing.T) {
			plain, tagged := leadKindPair(t, n)
			plain.CrossCheckOwnerSteering, tagged.CrossCheckOwnerSteering = steeringFor(snapshot), steeringFor(snapshot)
			want, err := MarshalCrossCheckClaim(plain)
			if err != nil {
				t.Fatalf("steered claim without lead_kind refused: %v", err)
			}
			got, omitted, err := MarshalCrossCheckClaimReport(tagged)
			if err != nil {
				t.Fatalf("steered claim with lead_kind refused: %v", err)
			}
			if !omitted {
				t.Fatal("a size-dropped lead_kind under accepted steering was not reported")
			}
			s := string(got)
			if !strings.Contains(s, "cross_check_owner_steering") || strings.Contains(s, `"lead_kind"`) {
				t.Fatal("expected steering without lead_kind")
			}
			if string(got) != string(want) {
				t.Fatal("a dropped lead_kind changed the steered claim bytes")
			}
			if len(got) > limit+ownerSteeringWireMaxBytes {
				t.Fatalf("len %d beyond limit plus steering bound", len(got))
			}
		})
	}
	t.Run("fitting field rides with steering", func(t *testing.T) {
		n := limit - leadKindWireBytes - 1
		p := leadKindPlan(t, n)
		p.CrossCheck.LeadKind = runkind.SelfImprove
		p.CrossCheckOwnerSteering = steeringFor(snapshot)
		raw, omitted, err := MarshalCrossCheckClaimReport(p)
		if err != nil {
			t.Fatal(err)
		}
		if omitted {
			t.Fatal("an attached lead_kind was reported as omitted")
		}
		s := string(raw)
		if !strings.Contains(s, `"lead_kind":"self_improve"`) || !strings.Contains(s, "cross_check_owner_steering") {
			t.Fatal("expected both lead_kind and steering")
		}
		if len(raw) > limit+ownerSteeringWireMaxBytes {
			t.Fatalf("len %d beyond limit plus steering bound", len(raw))
		}
	})
}

func TestMarshalCrossCheckClaimLeadKindDeliversWithCommentsAndSteering(t *testing.T) {
	p := boundedCheckerFixture(t)
	p.CrossCheck.LeadKind = runkind.SelfImprove
	p.IssueComments = issueCommentsFixture()
	p.CrossCheckOwnerSteering = steeringFor("{}")
	raw, err := MarshalCrossCheckClaim(p)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ClaimPayload
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.CrossCheck == nil || decoded.CrossCheck.LeadKind != runkind.SelfImprove ||
		decoded.IssueComments == nil || decoded.CrossCheckOwnerSteering == nil {
		t.Fatalf("expected lead_kind, comments and steering together: %s", raw)
	}
	if decoded.CrossCheckOwnerSteering.Snapshot != "{}" || len(decoded.IssueComments.Comments) != 1 {
		t.Fatal("comments or steering changed on delivery")
	}
}

// The semantic envelope is far larger than 2 MiB, and lead_kind rides it like any other claim.
func TestMarshalCrossCheckClaimLeadKindSemanticOverTwoMiB(t *testing.T) {
	p := semanticEnvelopeFixture(t)
	padEnvelopeTo(t, p, 3<<20)
	p.CrossCheck.LeadKind = runkind.SelfImprove
	raw, omitted, err := MarshalCrossCheckClaimReport(p)
	if err != nil {
		t.Fatalf("semantic claim over 2 MiB refused: %v", err)
	}
	if omitted {
		t.Fatal("an attached semantic lead_kind was reported as omitted")
	}
	if !strings.Contains(string(raw), `"lead_kind":"self_improve"`) {
		t.Fatal("semantic claim lost lead_kind")
	}
	if want := 3<<20 + leadKindWireBytes + 1; len(raw) != want {
		t.Fatalf("semantic claim is %d bytes, want %d", len(raw), want)
	}
	// At the semantic limit the field is dropped for size like any other claim, and reported.
	q := semanticEnvelopeFixture(t)
	padEnvelopeTo(t, q, (64<<20)-leadKindWireBytes)
	q.CrossCheck.LeadKind = runkind.SelfImprove
	raw, omitted, err = MarshalCrossCheckClaimReport(q)
	if err != nil {
		t.Fatalf("semantic claim at the limit edge refused: %v", err)
	}
	if !omitted || strings.Contains(string(raw), `"lead_kind"`) {
		t.Fatalf("semantic size omission: reported=%v", omitted)
	}
}

// The three callers of MarshalCrossCheckClaim share one payload, so the marshal must never touch
// the caller's CrossCheck or its lead_kind, whether the field was delivered, dropped or refused.
func TestMarshalCrossCheckClaimLeadKindLeavesCallerPayloadUnchanged(t *testing.T) {
	limit := crossCheckEnvelopeBytes
	for _, tc := range []struct {
		name     string
		n        int
		leadKind string
		wantErr  bool
		wantKey  bool
		omitted  bool
	}{
		{"delivered", 100000, runkind.SelfImprove, false, true, false},
		{"dropped", limit - leadKindWireBytes, runkind.SelfImprove, false, false, true},
		{"absent", limit - leadKindWireBytes, "", false, false, false},
		{"refused over the limit", limit, runkind.SelfImprove, true, false, false},
		{"refused by the field guard", 100000, runkind.Issue, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := leadKindPlan(t, tc.n)
			p.CrossCheck.LeadKind = tc.leadKind
			input, want := p.CrossCheck, *p.CrossCheck
			raw, omitted, err := MarshalCrossCheckClaimReport(p)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tc.wantErr)
			}
			if omitted != tc.omitted {
				t.Fatalf("size omission reported=%v, want %v", omitted, tc.omitted)
			}
			if err != nil && (raw != nil || !errors.Is(err, ErrCrossCheckRefused)) {
				t.Fatalf("refusal leaked bytes or changed class: %v", err)
			}
			if err == nil && strings.Contains(string(raw), `"lead_kind"`) != tc.wantKey {
				t.Fatalf("lead_kind in output = %v, want %v", !tc.wantKey, tc.wantKey)
			}
			if p.CrossCheck != input || p.CrossCheck.LeadKind != tc.leadKind || !reflect.DeepEqual(*p.CrossCheck, want) {
				t.Fatal("marshal changed the caller's CrossCheck")
			}
		})
	}
}

// The claim is marshalled for validation (claim assembly and the cross-check claim guard) as well
// as for the response, so the marshal itself must never log, even when it drops lead_kind for
// size (#5184). Each call is captured on its own and every record, at any level, counts.
func TestMarshalCrossCheckClaimLeadKindOmissionEmitsNoDiagnostic(t *testing.T) {
	p := leadKindPlan(t, crossCheckEnvelopeBytes-leadKindWireBytes)
	p.CrossCheck.LeadKind = runkind.SelfImprove
	capture := installCapture(t)
	raw, err := MarshalCrossCheckClaim(p)
	if recs := capture.snapshot(); len(recs) != 0 {
		t.Fatalf("validation marshal logged %d record(s), first %q", len(recs), recs[0].msg)
	}
	if err != nil || strings.Contains(string(raw), `"lead_kind"`) {
		t.Fatalf("fixture must drop lead_kind for size: %v", err)
	}
	capture = installCapture(t)
	_, omitted, err := MarshalCrossCheckClaimReport(p)
	if recs := capture.snapshot(); len(recs) != 0 {
		t.Fatalf("reporting marshal logged %d record(s), first %q", len(recs), recs[0].msg)
	}
	if err != nil || !omitted {
		t.Fatalf("size omission not reported: omitted=%v err=%v", omitted, err)
	}
}
