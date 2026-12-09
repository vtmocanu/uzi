package workersvc

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/runkind"
)

func issueCommentsFixture() *IssueCommentsSnapshot {
	return &IssueCommentsSnapshot{Version: issueinput.SnapshotVersion, Comments: []IssueCommentSnapshot{
		{AuthorUsername: "alice", CreatedAt: time.Unix(1, 0).UTC(), Body: strings.Repeat("c", 400)}}}
}

func TestMarshalCrossCheckClaimIssueComments(t *testing.T) {
	t.Run("fitting comments are included", func(t *testing.T) {
		p := boundedCheckerFixture(t)
		p.IssueComments = issueCommentsFixture()
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil || !strings.Contains(string(raw), `"issue_comments"`) {
			t.Fatalf("comments missing: %v", err)
		}
	})

	t.Run("ordinary claim keeps its comments", func(t *testing.T) {
		p := &ClaimPayload{Kind: runkind.Issue, IssueComments: issueCommentsFixture()}
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil || !strings.Contains(string(raw), `"issue_comments"`) {
			t.Fatalf("ordinary claim lost its comments: %v", err)
		}
	})

	t.Run("fitting comments ride with owner steering", func(t *testing.T) {
		p := boundedCheckerFixture(t)
		p.IssueComments = issueCommentsFixture()
		p.CrossCheckOwnerSteering = steeringFor("{}")
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		if !strings.Contains(s, `"issue_comments"`) || !strings.Contains(s, "cross_check_owner_steering") {
			t.Fatal("steered claim must carry both fitting comments and steering")
		}
	})

	t.Run("near-limit candidate drops comments without refusing", func(t *testing.T) {
		p := boundedCheckerFixture(t)
		p.Branch = strPtr("")
		base, err := MarshalCrossCheckClaim(p)
		if err != nil {
			t.Fatal(err)
		}
		pad := strings.Repeat("x", crossCheckEnvelopeBytes-len(base)-10)
		p.Branch = &pad
		p.IssueComments = issueCommentsFixture()
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil {
			t.Fatalf("refused: %v", err)
		}
		if strings.Contains(string(raw), "issue_comments") || len(raw) >= crossCheckEnvelopeBytes {
			t.Fatalf("comments kept or over limit (%d)", len(raw))
		}
	})

	t.Run("omitted comments keep steering within growth bound", func(t *testing.T) {
		p := boundedCheckerFixture(t)
		p.Branch = strPtr("")
		base, _ := MarshalCrossCheckClaim(p)
		pad := strings.Repeat("x", crossCheckEnvelopeBytes-len(base)-10)
		p.Branch = &pad
		p.IssueComments = issueCommentsFixture()
		p.CrossCheckOwnerSteering = steeringFor(maximalEscapeSnapshot("<"))
		raw, err := MarshalCrossCheckClaim(p)
		if err != nil {
			t.Fatalf("refused: %v", err)
		}
		s := string(raw)
		if !strings.Contains(s, "cross_check_owner_steering") || strings.Contains(s, "issue_comments") {
			t.Fatal("expected steering without comments")
		}
		if len(raw) > crossCheckEnvelopeBytes+ownerSteeringWireMaxBytes {
			t.Fatalf("len %d beyond bound", len(raw))
		}
	})

	t.Run("payload is unchanged", func(t *testing.T) {
		p := boundedCheckerFixture(t)
		p.IssueComments = issueCommentsFixture()
		p.CrossCheckOwnerSteering = steeringFor("{}")
		wantC, wantS := *p.IssueComments, *p.CrossCheckOwnerSteering
		pc, ps := p.IssueComments, p.CrossCheckOwnerSteering
		if _, err := MarshalCrossCheckClaim(p); err != nil {
			t.Fatal(err)
		}
		if p.IssueComments != pc || p.CrossCheckOwnerSteering != ps ||
			!reflect.DeepEqual(*p.IssueComments, wantC) || !reflect.DeepEqual(*p.CrossCheckOwnerSteering, wantS) {
			t.Fatal("payload mutated on success")
		}
		p.CrossCheck.Round = 0
		if _, err := MarshalCrossCheckClaim(p); !errors.Is(err, ErrCrossCheckRefused) {
			t.Fatalf("want refusal, got %v", err)
		}
		if p.IssueComments != pc || p.CrossCheckOwnerSteering != ps {
			t.Fatal("payload mutated on error")
		}
	})
}

func TestValidateCrossCheckClaimIssueCommentsStage(t *testing.T) {
	p := boundedCheckerFixture(t)
	if err := ValidateCrossCheckClaim(p); err != nil {
		t.Fatal(err)
	}
	p.IssueComments = issueCommentsFixture()
	if err := ValidateCrossCheckClaim(p); err != nil {
		t.Fatalf("plan stage refused comments: %v", err)
	}
	code := guidanceWireFixture(t)
	if err := ValidateCrossCheckClaim(code); err != nil {
		t.Fatalf("code stage control refused without comments: %v", err)
	}
	code.IssueComments = issueCommentsFixture()
	if err := ValidateCrossCheckClaim(code); !errors.Is(err, ErrCrossCheckRefused) {
		t.Fatalf("code stage admitted comments: %v", err)
	}
}
