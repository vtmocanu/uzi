package slacksvc

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Digest-only routing at the notifier (PRD #4850 M2): one policy decides where an automation notice
// goes. Digest only sends it to route digest whatever the quiet window; a failed preferences read
// gives the defaults, which post; a deferral proven to have changed nothing posts; an unknown
// outcome holds. Quiet hours, Off and the account class keep their M1 behaviour.

// digestContext is an owner on Digest only for automation, a digest at 08:30 and, unless noQuiet,
// quiet hours 22:00-08:00 in Bucharest.
func digestContext(noQuiet bool) store.GetSlackNotifyContextRow {
	row := quietContext(false)
	row.Automation = apitypes.SlackNotifyDigestOnly
	row.DigestAt = clockTime(8, 30)
	if noQuiet {
		row.QuietStart, row.QuietEnd = pgtype.Time{}, pgtype.Time{}
	}
	return row
}

func digestEvent(durable bool) notifyEvent {
	id := uuid.New()
	e := notifyEvent{userID: parityUser, title: "Scheduled run failed", kind: "schedule_error", notificationID: id, runID: uuid.New()}
	if durable {
		e.deliveryID = id
	}
	return e
}

func TestDigestOnlyRoutesAnAutomationNoticeToTheDigestWhateverTheWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		noQuiet bool
		now     time.Time
	}{
		{"inside the quiet window", false, quietInside},
		{"outside the quiet window", false, quietMidday},
		{"no quiet hours at all", true, quietMidday},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newQuietRun(t, parityCard, digestContext(tc.noQuiet), tc.now)
			e := digestEvent(false)
			q.n.handleNotify(context.Background(), e)
			if len(q.fp.blocks) != 0 {
				t.Fatalf("a Digest only notice was posted: %d DMs", len(q.fp.blocks))
			}
			row, ok := q.fq.live[liveKey(parityUser, "notif:"+e.notificationID.String())]
			if !ok || row.Class != "automation" || row.Kind != "schedule_error" || row.Route != "digest" {
				t.Fatalf("row = %+v (%v), want automation schedule_error on route digest", row, ok)
			}
			if row.WindowEnd.Valid {
				t.Fatalf("a digest row waits for no window, window_end = %+v", row.WindowEnd)
			}
			if !row.RunID.Valid || uuid.UUID(row.RunID.Bytes) != e.runID {
				t.Fatalf("run = %+v, want the render's run", row.RunID)
			}
			if len(q.ls.marked) != 0 {
				t.Fatalf("a non-durable notification settles nothing: %v", q.ls.marked)
			}
		})
	}
}

func TestDigestOnlyDurableNoticeIsSettledPreferenceDigestByTheDeferringStatement(t *testing.T) {
	if notifysvc.SlackSuppressedReasonDigest != "preference_digest" {
		t.Fatalf("the suppressed reason of a digest deferral is %q, want preference_digest", notifysvc.SlackSuppressedReasonDigest)
	}
	// Inside and outside the window alike: the quiet window is irrelevant to Digest only.
	for _, now := range []time.Time{quietInside, quietMidday} {
		q := newQuietRun(t, parityCard, digestContext(false), now)
		e := digestEvent(true)
		q.n.handleNotify(context.Background(), e)
		if len(q.fp.blocks) != 0 || q.fq.deferCalls != 0 {
			t.Fatalf("at %v: posted %d, plain deferrals %d", now, len(q.fp.blocks), q.fq.deferCalls)
		}
		if len(q.fq.durable) != 1 {
			t.Fatalf("at %v: durable statements = %d, want 1", now, len(q.fq.durable))
		}
		d := q.fq.durable[0]
		if d.Reason != "preference_digest" || d.NotificationID != e.deliveryID || d.ItemKey != "notif:"+e.deliveryID.String() ||
			d.Class != "automation" || d.Kind != "schedule_error" || d.Route != "digest" || d.UserID != parityUser {
			t.Fatalf("durable params = %+v", d)
		}
		if d.WindowEnd.Valid {
			t.Fatalf("durable window_end = %+v, want NULL", d.WindowEnd)
		}
		if _, ok := q.fq.live[liveKey(parityUser, "notif:"+e.deliveryID.String())]; !ok {
			t.Fatal("the digest row was not written")
		}
		// The statement settled the notification itself: no second stamp, and the retention prune runs.
		if len(q.ls.marked) != 0 || len(q.ls.pruned) != 1 {
			t.Fatalf("stamps %v prunes %d, want no stamp and one prune", q.ls.marked, len(q.ls.pruned))
		}
	}
}

func TestDigestOnlyKeepsTheDurableHoldOutcomes(t *testing.T) {
	t.Run("an already-settled durable notice holds: no post, no prune", func(t *testing.T) {
		q := newQuietRun(t, parityCard, digestContext(true), quietMidday)
		e := digestEvent(true)
		q.fq.settled = map[uuid.UUID]bool{e.deliveryID: true}
		q.n.handleNotify(context.Background(), e)
		if len(q.fp.blocks) != 0 || len(q.fq.live) != 0 || len(q.ls.pruned) != 0 {
			t.Fatalf("posts %d rows %d prunes %d", len(q.fp.blocks), len(q.fq.live), len(q.ls.pruned))
		}
	})
	t.Run("a durable notice whose row is gone is deferred, not held", func(t *testing.T) {
		q := newQuietRun(t, parityCard, digestContext(true), quietMidday)
		e := digestEvent(true)
		q.fq.gone = map[uuid.UUID]bool{e.deliveryID: true}
		q.n.handleNotify(context.Background(), e)
		row, ok := q.fq.live[liveKey(parityUser, "notif:"+e.deliveryID.String())]
		if len(q.fp.blocks) != 0 || !ok || row.Route != "digest" {
			t.Fatalf("posts %d row %+v (%v), want a digest row and no DM", len(q.fp.blocks), row, ok)
		}
	})
	t.Run("a repeated notice writes one row", func(t *testing.T) {
		q := newQuietRun(t, parityCard, digestContext(true), quietMidday)
		e := digestEvent(false)
		q.n.handleNotify(context.Background(), e)
		q.n.handleNotify(context.Background(), e)
		if len(q.fq.live) != 1 || len(q.fp.blocks) != 0 {
			t.Fatalf("rows %v posts %d", liveKeys(q.fq), len(q.fp.blocks))
		}
	})
}

// Off wins: the automation choice is one value, so an owner on Off who still has a digest time gets
// the Off settlement and nothing is deferred.
func TestDigestOffWinsOverAStoredDigestTime(t *testing.T) {
	row := digestContext(false)
	row.Automation = apitypes.SlackNotifyOff
	q := newQuietRun(t, parityCard, row, quietInside)
	e := digestEvent(true)
	q.n.handleNotify(context.Background(), e)
	if len(q.fq.durable) != 0 || q.fq.deferCalls != 0 || len(q.fp.blocks) != 0 {
		t.Fatalf("Off deferred or posted: %d %d %d", len(q.fq.durable), q.fq.deferCalls, len(q.fp.blocks))
	}
	if len(q.fq.suppressed) != 1 || q.fq.suppressed[0].Reason != notifysvc.SlackSuppressedReasonPreference {
		t.Fatalf("suppressed = %+v, want the Off reason", q.fq.suppressed)
	}
}

// The account class is never routed: it reads no preferences and posts under Digest only.
func TestDigestOnlyNeverRoutesAnAccountNotice(t *testing.T) {
	q := newQuietRun(t, parityCard, digestContext(false), quietInside)
	id := uuid.New()
	q.n.handleNotify(context.Background(), notifyEvent{userID: parityUser, title: "Weekly limit", kind: "weekly_limit_warning", notificationID: id, deliveryID: id})
	if len(q.fp.blocks) != 1 {
		t.Fatalf("an account notice must post under Digest only: %d posts", len(q.fp.blocks))
	}
	if q.fq.deferCalls != 0 || len(q.fq.durable) != 0 || len(q.fq.live) != 0 || q.fq.ctxReads != 0 {
		t.Fatalf("an account notice reached the deferral: %d calls, %d durable, %d reads", q.fq.deferCalls, len(q.fq.durable), q.fq.ctxReads)
	}
	if len(q.ls.marked) != 1 {
		t.Fatalf("the durable account notice must be settled as delivered: %v", q.ls.marked)
	}
}

// A failed preferences read gives the defaults (Ping me), which never say Digest only: the notice
// posts, as M1's read failure does.
func TestDigestOnlyPreferencesReadFailureGivesTheDefaultsAndPosts(t *testing.T) {
	for name, edit := range map[string]func(*fakeQuiet){
		"a database error": func(f *fakeQuiet) { f.ctxErr = errors.New("database unavailable") },
		"no saved row":     func(f *fakeQuiet) { f.noUser = true },
	} {
		t.Run(name, func(t *testing.T) {
			q := newQuietRun(t, parityCard, digestContext(false), quietInside)
			edit(q.fq)
			e := digestEvent(true)
			q.n.handleNotify(context.Background(), e)
			if len(q.fp.blocks) != 1 || q.fq.deferCalls != 0 || len(q.fq.durable) != 0 {
				t.Fatalf("posts %d deferrals %d/%d, want the default post", len(q.fp.blocks), q.fq.deferCalls, len(q.fq.durable))
			}
			if len(q.ls.marked) != 1 {
				t.Fatalf("the posted notice must be settled as delivered: %v", q.ls.marked)
			}
		})
	}
}

// classifyDeferError's table applies to the digest route: a failure proven to have changed nothing
// posts the DM (fail loud), an unknown outcome and a repeated key hold.
func TestDigestOnlyDeferralOutcomesDecideThePost(t *testing.T) {
	for _, tc := range []struct {
		err      error
		wantPost bool
	}{
		{pgCode("23505"), true}, {pgCode("22001"), true}, {pgCode("40003"), false}, {io.ErrUnexpectedEOF, false}, {pgx.ErrNoRows, false},
	} {
		for _, durable := range []bool{false, true} {
			q := newQuietRun(t, parityCard, digestContext(false), quietMidday)
			q.fq.deferErr, q.fq.durableErr = tc.err, tc.err
			q.n.handleNotify(context.Background(), digestEvent(durable))
			want := 0
			if tc.wantPost {
				want = 1
			}
			if got := len(q.fp.blocks); got != want {
				t.Errorf("error %v durable=%v: %d DMs, want exactly %d", tc.err, durable, got, want)
			}
		}
	}
}

// The fences run before the deferral, as for quiet hours: a stale credential drops the notice and
// writes no digest row.
func TestDigestOnlyStaleCredentialFenceDropsBeforeTheDeferral(t *testing.T) {
	q := newQuietRun(t, parityCard, digestContext(false), quietMidday)
	e := digestEvent(false)
	e.credential = &notifysvc.CredentialFence{SecretID: uuid.New(), Kind: store.KindAnthropicToken, EnablementRev: 1}
	q.ls.secretErr = errors.New("database unavailable")
	q.n.handleNotify(context.Background(), e)
	if q.fq.deferCalls != 0 || len(q.fp.blocks) != 0 {
		t.Fatalf("a fenced-out notice reached the deferral: %d %d", q.fq.deferCalls, len(q.fp.blocks))
	}
}

// A notice with no id cannot be keyed, so it posts as today.
func TestDigestOnlyNoticeWithNoIDPostsAsToday(t *testing.T) {
	q := newQuietRun(t, parityCard, digestContext(false), quietMidday)
	q.n.handleNotify(context.Background(), notifyEvent{userID: parityUser, title: "t", kind: "schedule_error"})
	if len(q.fp.blocks) != 1 || q.fq.deferCalls != 0 {
		t.Fatalf("posts %d deferrals %d", len(q.fp.blocks), q.fq.deferCalls)
	}
}

// Without the deferral statements (a preferences store that is not a QuietStore) nothing can be
// written, so the notice posts as #4849 left it.
func TestDigestOnlyWithoutAQuietStorePosts(t *testing.T) {
	e := newNotifyEnv(t, prefsRow(apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyDigestOnly))
	id := uuid.New()
	e.n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "halted", kind: "ci_autofix_halted", deliveryID: id})
	if len(e.fp.blocks) != 1 || len(e.pf.suppressed) != 0 {
		t.Fatalf("posts=%d suppressed=%v, want a delivered post", len(e.fp.blocks), e.pf.suppressed)
	}
	if !slices.Equal(e.fs.marked, []uuid.UUID{id}) {
		t.Fatalf("marked = %v, want the durable notification stamped delivered once", e.fs.marked)
	}
}

// A digest time does not change anything for an owner on Ping me: quiet hours still defer to route
// quiet inside the window and post outside it.
func TestDigestTimeDoesNotRouteAPingMeOwner(t *testing.T) {
	row := digestContext(false)
	row.Automation = apitypes.SlackNotifyPing
	t.Run("inside the window the route is quiet", func(t *testing.T) {
		q := newQuietRun(t, parityCard, row, quietInside)
		e := digestEvent(false)
		q.n.handleNotify(context.Background(), e)
		got, ok := q.fq.live[liveKey(parityUser, "notif:"+e.notificationID.String())]
		if !ok || got.Route != "quiet" || !got.WindowEnd.Valid || !got.WindowEnd.Time.Equal(quietWindowEnd) {
			t.Fatalf("row = %+v (%v), want a quiet row ending at 08:00 local", got, ok)
		}
	})
	t.Run("outside it the notice posts", func(t *testing.T) {
		q := newQuietRun(t, parityCard, row, quietMidday)
		q.n.handleNotify(context.Background(), digestEvent(true))
		if len(q.fp.blocks) != 1 || len(q.fq.live) != 0 {
			t.Fatalf("posts %d rows %v", len(q.fp.blocks), liveKeys(q.fq))
		}
	})
}

func TestViewOfContextCarriesTheDigestSetting(t *testing.T) {
	t.Run("no digest time is no digest", func(t *testing.T) {
		if v := viewOfContext(quietContext(false)); v.digest.on {
			t.Fatalf("a digest was read: %+v", v.digest)
		}
	})
	t.Run("the time, the zone and when it was set", func(t *testing.T) {
		row := digestContext(true)
		row.DigestAt = clockTime(8, 45)
		row.DigestSetAt = ts(quietAfter)
		v := viewOfContext(row)
		if !v.digest.on || v.digest.atMin != 8*60+45 || v.digest.loc.String() != "Europe/Bucharest" || !v.digest.setAt.Equal(quietAfter) {
			t.Fatalf("digest = %+v", v.digest)
		}
		if v.quiet.on {
			t.Fatalf("no quiet window was configured: %+v", v.quiet)
		}
		if v.prefs.automation != apitypes.SlackNotifyDigestOnly {
			t.Fatalf("prefs = %+v, want automation digest_only", v.prefs)
		}
	})
	t.Run("an unset digest_set_at is the zero time, and the zone falls back to UTC", func(t *testing.T) {
		row := digestContext(true)
		row.FencedTz = ""
		v := viewOfContext(row)
		if !v.digest.on || !v.digest.setAt.IsZero() || v.digest.loc != time.UTC {
			t.Fatalf("digest = %+v", v.digest)
		}
	})
}
