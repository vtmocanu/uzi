package weeklywarn

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// runLineFor returns the DM body line that lists the run with this id, or "" when there is none.
func runLineFor(t *testing.T, body string, id uuid.UUID) string {
	t.Helper()
	prefix := "• `" + id.String()[:8] + "`"
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	t.Fatalf("no line for run %s in:\n%s", id, body)
	return ""
}

// Every next-claim reason has its own wording on the run line, so the owner is told why this run can
// or cannot move off the credential. A real block always pairs its Reason with a closed Wait value;
// WaitUnknown is the one that states nothing, so these lines carry the reason alone.
func TestRenderReasonWordingPerNextClaimReason(t *testing.T) {
	cases := []struct{ reason, want string }{
		{workersvc.NextClaimSwitchPending, "a switch is pending"},
		{workersvc.NextClaimCanSwitch, "can switch to another token"},
		{workersvc.NextClaimSelectionSame, "auto-select keeps this token"},
		{workersvc.NextClaimHeadroomOutside, "another token has room but is not pooled"},
		{workersvc.NextClaimPoolExhausted, "every pooled token is exhausted"},
		{workersvc.NextClaimNoAlternative, "no other token to switch to"},
		{workersvc.NextClaimAccountBound, "bound to this Codex account"},
		{workersvc.NextClaimNotAuto, "not on auto-select"},
		{workersvc.NextClaimPinned, "pinned to this token"},
		// unknown has no wording of its own: it falls to the generic default.
		{workersvc.NextClaimUnknown, "can't tell whether it can switch"},
	}
	for _, c := range cases {
		t.Run(c.reason, func(t *testing.T) {
			id := uuid.New()
			r := renderSlack(dm{Pct: 91, Limit: 100, Total: 1,
				Runs: []runLine{{ID: id, Title: "t", Reason: c.reason, Wait: workersvc.WaitUnknown}}})
			want := "\n• `" + id.String()[:8] + "` t - " + c.want
			if !strings.HasSuffix(r.Body, want) {
				t.Fatalf("reason %q: body = %q, want suffix %q", c.reason, r.Body, want)
			}
		})
	}
}

// A long owner-authored title is cut at 60 runes (not bytes) with an ellipsis; one of exactly 60 runes
// is shown whole. These rows model a run with no block, so Reason and Wait are both empty by design.
// The ASCII "a" prefix puts a 60-byte cut inside a two-byte "é".
func TestRenderTitleTruncatesAtSixtyRunes(t *testing.T) {
	cases := []struct{ name, title, want string }{
		{"exact60", "a" + strings.Repeat("é", 59), "a" + strings.Repeat("é", 59)},
		{"over60", "a" + strings.Repeat("é", 60), "a" + strings.Repeat("é", 59) + "…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := uuid.New()
			r := renderSlack(dm{Pct: 91, Limit: 100, Total: 1, Runs: []runLine{{ID: id, Title: c.title}}})
			if got, want := runLineFor(t, r.Body, id), "• `"+id.String()[:8]+"` "+c.want; got != want {
				t.Fatalf("run line = %q, want %q", got, want)
			}
		})
	}
}

// The count line agrees in number with the total. These rows model runs with no block.
func TestRenderRunCountNoun(t *testing.T) {
	cases := []struct {
		name  string
		total int
		want  string
	}{
		{"one", 1, "1 run uses this credential:"},
		{"two", 2, "2 runs use this credential:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var runs []runLine
			for i := 0; i < c.total; i++ {
				runs = append(runs, runLine{ID: uuid.New(), Title: "t"})
			}
			lines := strings.Split(renderSlack(dm{Pct: 91, Limit: 100, Total: c.total, Runs: runs}).Body, "\n")
			if len(lines) < 2 || lines[1] != c.want {
				t.Fatalf("lines = %q, want line 2 = %q", lines, c.want)
			}
		})
	}
}

// A later copyable fix command beats an earlier fix that carries only the "command unavailable"
// marker: for a pinned or not_auto run whose alternative token has a command-unsafe label, the
// weekly-limit loader emits a set-token fix with no command followed by the --auto set-token command.
// A run whose only fix is the marker gets the rename hint, and a run with no fix gets no suffix.
func TestRenderFixCommandPrecedence(t *testing.T) {
	owner, secret := uuid.New(), uuid.New()
	key := "anthropic:" + secret.String()
	// Fixed ids with distinct 8-character prefixes, so runLineFor can never pick another run's line.
	// Each run is parked at the limit with no stored reset, the shape for which the loader's
	// PreviewWait answers WaitUnknown, matching the blocks' Wait below.
	pinnedRun := store.Run{ID: uuid.MustParse("11111111-0000-4000-8000-000000000001"), Status: "limit_wait", Harness: "claude", IssueTitle: "pinned run"}
	hintRun := store.Run{ID: uuid.MustParse("22222222-0000-4000-8000-000000000002"), Status: "limit_wait", Harness: "claude", IssueTitle: "hint run"}
	bareRun := store.Run{ID: uuid.MustParse("33333333-0000-4000-8000-000000000003"), Status: "limit_wait", Harness: "claude", IssueTitle: "bare run"}
	autoCmd := "uzi run set-token " + pinnedRun.ID.String() + " --auto"
	unavailable := apitypes.WeeklyLimitFixDTO{Kind: "set_token", TargetID: uuid.NewString(), TargetLabel: "a`b",
		CommandUnavailable: apitypes.WeeklyFixCommandLabel}
	blocks := fakeBlocks{
		pinnedRun.ID: {CredentialKey: key, Reason: workersvc.NextClaimPinned, Wait: workersvc.WaitUnknown,
			Fix: []apitypes.WeeklyLimitFixDTO{unavailable, {Kind: "auto_select", TargetID: pinnedRun.ID.String(), Command: autoCmd}}},
		hintRun.ID: {CredentialKey: key, Reason: workersvc.NextClaimCanSwitch, Wait: workersvc.WaitUnknown,
			Fix: []apitypes.WeeklyLimitFixDTO{unavailable}},
		bareRun.ID: {CredentialKey: key, Reason: workersvc.NextClaimCanSwitch, Wait: workersvc.WaitUnknown,
			Fix: []apitypes.WeeklyLimitFixDTO{}},
	}
	c := &credential{userID: owner, key: key, harness: "claude", label: "tok", fence: func(*notifysvc.SlackRender) {}}
	body := renderWarner([]store.Run{pinnedRun, hintRun, bareRun}, blocks, nil).
		build(context.Background(), c, nearAt(92, 100)).Slack.Body

	cases := []struct {
		name string
		id   uuid.UUID
		want string
	}{
		{"pinnedRun", pinnedRun.ID, "• `" + pinnedRun.ID.String()[:8] + "` pinned run - pinned to this token: `" + autoCmd + "`"},
		{"hintRun", hintRun.ID, "• `" + hintRun.ID.String()[:8] +
			"` hint run - can switch to another token: rename the token in Settings to get a copyable command"},
		{"bareRun", bareRun.ID, "• `" + bareRun.ID.String()[:8] + "` bare run - can switch to another token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runLineFor(t, body, tc.id); got != tc.want {
				t.Fatalf("line = %q, want %q", got, tc.want)
			}
		})
	}
}
