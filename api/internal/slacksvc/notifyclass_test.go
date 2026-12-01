package slacksvc

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The per-producer guard of the event classes (PRD #4849, "Event classes" audit table). One row
// per producer and decision, each asserting the class of the post that producer makes today. A
// producer that changes class must change its row here and the PRD table together.

func classRC(mut func(*store.GetSlackRunContextRow)) store.GetSlackRunContextRow {
	rc := store.GetSlackRunContextRow{
		ID: uuid.MustParse("00000000-0000-4000-8000-000000000042"), Status: "running", Kind: "issue",
		PathWithNamespace: "acme/api", IssueIid: text8(42),
	}
	if mut != nil {
		mut(&rc)
	}
	return rc
}

func nt(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func TestNotifyClassTerminalReplies(t *testing.T) {
	adv := "Code cross-check incomplete: model error."
	cases := []struct {
		name        string
		rc          store.GetSlackRunContextRow
		advisory    string
		advisoryErr bool
		want        notifyClass
	}{
		{"completed", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "completed" }), "", false, classOutcome},
		{"completed with a non-completing stop kind", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "completed"; r.StopKind = nt("done") }), "", false, classOutcome},
		{"scope-capped completion (D-l)", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "completed"; r.StopKind = nt("scope_capped") }), "", false, classAttention},
		{"completed with advisory (D-g, #3813)", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "completed" }), adv, false, classAttention},
		{"completed, advisory read failed (D-g)", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "completed" }), "", true, classAttention},
		{"failed", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "failed" }), "", false, classOutcome},
		{"failed needs landing", classRC(func(r *store.GetSlackRunContextRow) {
			r.Status = "failed"
			r.FailOrigin = nt("push_rejected")
			r.HasPreservedPatch = true
		}), "", false, classOutcome},
		{"cancelled", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "cancelled" }), "", false, classOutcome},
		{"failed stamped cancelled", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "failed"; r.StopKind = nt("cancelled") }), "", false, classOutcome},
		{"plan rejected", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "failed"; r.StopKind = nt("plan_rejected") }), "", false, classOutcome},
		// The advisory is attached to a completed reply only; it never turns a failure into attention.
		{"failed ignores an advisory", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "failed" }), adv, true, classOutcome},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classOfTerminal(c.rc, c.advisory, c.advisoryErr); got != c.want {
				t.Errorf("classOfTerminal = %v, want %v", got, c.want)
			}
			if _, _, ok := renderThreadBlocks(c.rc, "", nil); !ok {
				t.Errorf("renderThreadBlocks posts no reply for this row, so the case is not a producer")
			}
		})
	}
}

func TestNotifyClassParkReplies(t *testing.T) {
	retry := pgtype.Timestamptz{Time: time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC), Valid: true}
	weekly := &apitypes.WeeklyLimitDTO{Reason: "weekly_limit_reached", Wait: "waits"}
	cases := []struct {
		name string
		rc   store.GetSlackRunContextRow
		pp   *publicationPark
		wl   *apitypes.WeeklyLimitDTO
		want notifyClass
	}{
		{"timed usage-limit pause (self-resuming)", classRC(func(r *store.GetSlackRunContextRow) {
			r.Status = "limit_wait"
			r.RateLimitType = nt("five_hour")
			r.RetryNotBefore = retry
		}), nil, nil, classProgress},
		{"usage-limit pause without detail", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "limit_wait" }), nil, nil, classProgress},
		{"timed provider gateway park", classRC(func(r *store.GetSlackRunContextRow) {
			r.Status = "limit_wait"
			r.RateLimitType = nt(workersvc.RateLimitTypeProviderGatewayLimit)
			r.RetryNotBefore = retry
		}), nil, nil, classProgress},
		{"untimed provider gateway park (D-f)", classRC(func(r *store.GetSlackRunContextRow) {
			r.Status = "limit_wait"
			r.RateLimitType = nt(workersvc.RateLimitTypeProviderGatewayLimit)
		}), nil, nil, classAttention},
		{"weekly-limit block park (D-h)", classRC(func(r *store.GetSlackRunContextRow) {
			r.Status = "limit_wait"
			r.RateLimitType = nt("seven_day")
			r.RetryNotBefore = retry
		}), nil, weekly, classAttention},
		{"iteration-budget hold", classRC(func(r *store.GetSlackRunContextRow) {
			r.Status = "paused"
			r.HoldReason = nt("iteration_budget_exhausted")
		}), nil, nil, classAttention},
		{"provider hold", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "paused"; r.HoldReason = nt("provider_unavailable") }), nil, nil, classAttention},
		{"weekly reserve pause", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "paused"; r.HoldReason = nt("weekly_reserve") }), nil, weekly, classAttention},
		{"generic pause (D-a)", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "paused" }), nil, nil, classAttention},
		{"pause with an unrecognised hold reason", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "paused"; r.HoldReason = nt("something_new") }), nil, nil, classAttention},
		{"publication hold needing Resume", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "recovery_wait" }), &publicationPark{hold: true, reason: "forge_denied"}, nil, classAttention},
		{"timed publication wait (forge unreachable)", classRC(func(r *store.GetSlackRunContextRow) { r.Status = "recovery_wait" }), &publicationPark{}, nil, classProgress},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classOfParkReply(c.rc, c.pp, c.wl); got != c.want {
				t.Errorf("classOfParkReply = %v, want %v", got, c.want)
			}
			// Every row is a post the notifier really makes: the matching renderer returns one.
			ok := false
			if c.pp != nil {
				_, _, ok = publicationThreadBlocks(c.rc, *c.pp, "")
			} else {
				_, _, ok = renderThreadBlocks(c.rc, "", c.wl)
			}
			if !ok {
				t.Errorf("the renderer posts nothing for this row, so the case is not a producer")
			}
		})
	}
}

func TestNotifyClassResumeLines(t *testing.T) {
	if got := classOfResume(""); got != classProgress {
		t.Errorf("a resume without a credential switch = %v, want progress (D-b)", got)
	}
	if got := classOfResume("work-token"); got != classAttention {
		t.Errorf("a resume that switched credential = %v, want attention (D-n)", got)
	}
}

func TestNotifyClassFixedProducers(t *testing.T) {
	for name, c := range map[string]struct{ got, want notifyClass }{
		"milestone line":          {classOfMilestone, classProgress},
		"health nudge":            {classOfHealthNudge, classHealth},
		"plan body and gate card": {classOfGate, classDecision},
		"question card":           {classOfQuestion, classDecision},
	} {
		if c.got != c.want {
			t.Errorf("%s class = %v, want %v", name, c.got, c.want)
		}
	}
}

// TestNotifyClassOfKindAudit is the table of notifications.kind producers from the PRD audit.
func TestNotifyClassOfKindAudit(t *testing.T) {
	automation := []string{"schedule_error", "selfimprove_skipped", "ci_autofix_halted", "mr_rework_halted", "judge_review"}
	account := []string{
		"vault_locked", notifysvc.KindEarlyLimitReset, notifysvc.KindWeeklyLimitWarning,
		"guardrail_override_decided", "guard_role_excluded", KindCustodyEpisode, "health_episode",
		"", "unknown_kind_xyz",
	}
	for _, k := range automation {
		if got := classOfKind(k); got != classAutomation {
			t.Errorf("classOfKind(%q) = %v, want automation", k, got)
		}
	}
	for _, k := range account {
		if got := classOfKind(k); got != classAccount {
			t.Errorf("classOfKind(%q) = %v, want account", k, got)
		}
	}
	if len(automationKinds) != len(automation) {
		t.Errorf("automationKinds holds %d kinds, the audit lists %d", len(automationKinds), len(automation))
	}
}

func TestDefaultNotifyPrefsMatchTheWireDefaults(t *testing.T) {
	d := apitypes.DefaultSlackNotifyPrefs()
	got := defaultNotifyPrefs()
	want := notifyPrefs{outcome: d.Outcome, progress: d.Progress, health: d.Health, automation: d.Automation}
	if got != want {
		t.Errorf("defaultNotifyPrefs = %+v, want %+v", got, want)
	}
	for name, v := range map[string]string{"outcome": got.outcome, "progress": got.progress, "health": got.health, "automation": got.automation} {
		if v != apitypes.SlackNotifyPing {
			t.Errorf("default %s = %q, want ping (nothing saved posts everything)", name, v)
		}
	}
}

func TestSuppressedReasonPreferenceValue(t *testing.T) {
	if notifysvc.SlackSuppressedReasonPreference != "preference" {
		t.Errorf("SlackSuppressedReasonPreference = %q, want the stored value preference", notifysvc.SlackSuppressedReasonPreference)
	}
}

// TestPublishNotificationCarriesKind: the kind on the render reaches the drain event, so the
// notifier can classify a notification at drain time (PRD #4849).
func TestPublishNotificationCarriesKind(t *testing.T) {
	n := NewNotifier(&fakeNotifStore{}, &fakePoster{}, fixedBase, nil)
	n.PublishNotification(uuid.New(), notifysvc.SlackRender{Title: "t", Kind: "judge_review"})
	select {
	case ev := <-n.notifyCh:
		if ev.kind != "judge_review" {
			t.Errorf("notifyEvent.kind = %q, want judge_review", ev.kind)
		}
	default:
		t.Fatal("PublishNotification enqueued nothing")
	}
}
