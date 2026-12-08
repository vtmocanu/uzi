package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Notification preferences at the notifier (PRD #4849): what Card only and Off hold back, what they
// never hold back, and the markers a held-back post leaves.

// --- fakes

// fakePrefs is a NotifyPrefsStore over a liveStore's anchor (when live is set). Reads are recorded
// by owner id (see wantReads); a read can fail; the park stamp can fail before it commits or after
// (a lost acknowledgement).
type fakePrefs struct {
	live *liveStore

	// row is every owner's saved row; nil models "nothing saved" (pgx.ErrNoRows).
	row    *store.SlackNotifyPref
	getErr error
	reads  []uuid.UUID
	// onRead, when set, runs inside every GetSlackNotifyPrefs call right after the read is recorded:
	// the hook for changing the world while a preference read is in flight.
	onRead func()

	suppressed     []store.MarkNotificationSlackSuppressedParams
	suppressedCtxs []context.Context // the ctx of every MarkNotificationSlackSuppressed call, in order
	markErr        error

	parkSet []store.SetSlackRunLimitPauseSuppressedParams
	// parkErr fails the park stamp. With parkApplied it is a lost acknowledgement: the stamp
	// commits, then the call reports the error. Without it nothing was applied.
	parkErr     error
	parkApplied bool
}

func prefsRow(outcome, progress, health, automation string) *store.SlackNotifyPref {
	return &store.SlackNotifyPref{Outcome: outcome, Progress: progress, Health: health, Automation: automation}
}

func quietPrefsRow() *store.SlackNotifyPref {
	return prefsRow(apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyOff)
}

func pingPrefsRow() *store.SlackNotifyPref {
	return prefsRow(apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing)
}

func (f *fakePrefs) GetSlackNotifyPrefs(_ context.Context, id uuid.UUID) (store.SlackNotifyPref, error) {
	f.reads = append(f.reads, id)
	if f.onRead != nil {
		f.onRead()
	}
	if f.getErr != nil {
		return store.SlackNotifyPref{}, f.getErr
	}
	if f.row == nil {
		return store.SlackNotifyPref{}, pgx.ErrNoRows
	}
	r := *f.row
	r.UserID = id
	return r, nil
}

func (f *fakePrefs) MarkNotificationSlackSuppressed(ctx context.Context, a store.MarkNotificationSlackSuppressedParams) error {
	f.suppressed = append(f.suppressed, a)
	f.suppressedCtxs = append(f.suppressedCtxs, ctx)
	return f.markErr
}

func (f *fakePrefs) SetSlackRunLimitPauseSuppressed(_ context.Context, a store.SetSlackRunLimitPauseSuppressedParams) (store.SlackRunMessage, error) {
	f.parkSet = append(f.parkSet, a)
	if f.parkErr != nil && !f.parkApplied {
		return store.SlackRunMessage{}, f.parkErr
	}
	if f.live == nil || !f.live.fenced("SetSlackRunLimitPauseSuppressed", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := f.live.row
	r.LimitPausedAt, r.ParkKind, r.ParkSuppressedAt = a.At, a.ParkKind, a.At
	if f.parkErr != nil {
		return store.SlackRunMessage{}, f.parkErr
	}
	return *r, nil
}

// wantReads fails unless pf was read for exactly want's owners, in order. A want holding uuid.Nil
// fails first: a fixture whose owner is unset would otherwise let a read keyed on uuid.Nil pass.
func wantReads(t *testing.T, pf *fakePrefs, what string, want ...uuid.UUID) {
	t.Helper()
	if slices.Contains(want, uuid.Nil) {
		t.Fatalf("%s: want %v holds uuid.Nil, so the fixture's owner is unset", what, want)
	}
	if !slices.Equal(pf.reads, want) {
		t.Fatalf("%s: preferences read for owners %v, want %v", what, pf.reads, want)
	}
}

// liveOf is the liveStore under a parity notifier's store.
func liveOf(t *testing.T, st NotifierStore) *liveStore {
	t.Helper()
	switch s := st.(type) {
	case *liveStore:
		return s
	case *cardLive:
		return s.liveStore
	}
	t.Fatalf("unexpected store %T", st)
	return nil
}

// prefsConfigure wires a fresh fakePrefs holding row into each notifier it configures and hands it
// to onNew (nil = ignore).
func prefsConfigure(t *testing.T, row *store.SlackNotifyPref, onNew func(*fakePrefs)) func(*Notifier) {
	return func(n *Notifier) {
		pf := &fakePrefs{live: liveOf(t, n.store), row: row}
		WithNotifyPrefs(pf)(n)
		if onNew != nil {
			onNew(pf)
		}
	}
}

// --- default parity

func loadParityGolden(t *testing.T) parityGolden {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", parityGoldenFile))
	if err != nil {
		t.Fatal(err)
	}
	var g parityGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func goldenFor(g parityGolden, mode parityMode) []postRecord {
	if mode == parityLegacy {
		return g.Legacy
	}
	return g.Card
}

// An owner with no saved preferences, an explicit all-defaults row, no store at all, and a store
// whose read fails post exactly what the notifier posted before preferences existed.
func TestNotifierPrefsDefaultsPostExactlyTheGolden(t *testing.T) {
	golden := loadParityGolden(t)
	cases := []struct {
		name      string
		configure func(*Notifier)
	}{
		{"no store", func(n *Notifier) { WithNotifyPrefs(nil)(n) }},
		{"no saved row", prefsConfigure(t, nil, nil)},
		{"explicit defaults", prefsConfigure(t, pingPrefsRow(), nil)},
		{"read fails", func(n *Notifier) {
			WithNotifyPrefs(&fakePrefs{live: liveOf(t, n.store), getErr: errors.New("database unavailable")})(n)
		}},
	}
	for _, c := range cases {
		for _, mode := range parityModes {
			t.Run(c.name+"/"+string(mode), func(t *testing.T) {
				got := runParityScript(t, mode, c.configure)
				if msg := firstParityMismatch(got, goldenFor(golden, mode)); msg != "" {
					t.Fatalf("differs from the golden: %s", msg)
				}
			})
		}
	}
}

// removedSteps lists the golden steps one class holds back, per mode. Every other post of the
// script stays exactly as the golden has it.
var (
	outcomeSteps = []string{
		"completed/done", "failed/failed", "failed-needs-landing/failed", "cancelled/cancelled", "plan-rejected/rejected",
	}
	progressSteps = []string{
		"milestones/1-of-3", "milestones/2-of-3", "milestones/3-of-3",
		"usage-limit/park", "usage-limit/park-redelivered", "usage-limit/resume",
		"credential-switch/park",
		"weekly-limit-no-block/park",
		"gateway-timed/park", "gateway-timed/resume",
		"gateway-untimed/resume",
		"publication-timed/park",
		"publication-hold/resume",
		"iteration-hold/resume",
		"provider-hold/resume",
		"weekly-reserve-hold/resume",
		"owner-pause/resume",
	}
	healthSteps = []string{
		"gate/approval-idle-nudge",
		"health-nudges/stalled", "health-nudges/looping-repeating", "health-nudges/looping-not-saving", "health-nudges/publication-withheld",
		"health-slow/near-timeout-with-extend", "health-slow-no-extend/near-timeout-extension-off",
		"health-waiting/waiting-worker", "health-waiting/waiting-verdict-undelivered", "health-waiting/waiting-custody-bound",
	}
	automationSteps = []string{
		"notify/schedule_error", "notify/selfimprove_skipped", "notify/ci_autofix_halted", "notify/mr_rework_halted", "notify/judge_review",
	}
)

// threadTSRE matches the fake poster's generated message timestamps. Removing a post renumbers the
// timestamps of every later message, so the flip comparisons below cannot compare a generated
// thread by its number. They compare it by its creator instead: the post that made the thread, named
// by its step and by which post of that step it is (see normaliseThreads).
var threadTSRE = regexp.MustCompile(`^ts\d+$`)

// normaliseThreads returns a copy of recs in which every generated thread "tsN" is replaced by the
// identity of the post that created it, "<step>#<occurrence>": the creator's step and its 1-based
// position among the posts of that step in recs. A thread that is not a generated timestamp (a root's
// own name, or "") is left alone. An identity contains "#", so it never matches threadTSRE and
// normalising an already normalised list changes nothing.
//
// The numbering rule is that post i (0-based) of a list produced by one runParityScript call is the
// post that created thread "ts<i+1>": its parityPoster records every post that advances the fake
// poster's counter, in order, and uses one fresh poster per script. So a thread must be spelled
// exactly "ts<N>" and name a post before the one that threads under it; anything else is an error
// that names the post. The rule holds only for such a list, or for one that without produced from
// it. A list filtered any other way would map "tsN" to the wrong creator.
func normaliseThreads(recs []postRecord) ([]postRecord, error) {
	// occurrence[i] is how many posts of recs[i]'s step come at or before post i.
	occurrence := make([]int, len(recs))
	perStep := make(map[string]int)
	for i, r := range recs {
		perStep[r.Step]++
		occurrence[i] = perStep[r.Step]
	}
	out := make([]postRecord, len(recs))
	for i, r := range recs {
		if threadTSRE.MatchString(r.ThreadTS) {
			n, err := strconv.Atoi(strings.TrimPrefix(r.ThreadTS, "ts"))
			if err != nil || r.ThreadTS != fmt.Sprintf("ts%d", n) || n < 1 || n-1 >= i {
				return nil, fmt.Errorf("post %d (%s) threads under %s, which no earlier post created", i, r.Step, r.ThreadTS)
			}
			r.ThreadTS = fmt.Sprintf("%s#%d", recs[n-1].Step, occurrence[n-1])
		}
		out[i] = r
	}
	return out, nil
}

// sameRecords is firstParityMismatch over records whose generated threads are named by their
// creator. A list whose threads cannot be resolved is a mismatch, reported with the list's side.
func sameRecords(got, want []postRecord) string {
	g, err := normaliseThreads(got)
	if err != nil {
		return "got: " + err.Error()
	}
	w, err := normaliseThreads(want)
	if err != nil {
		return "want: " + err.Error()
	}
	return firstParityMismatch(g, w)
}

// without is the golden minus every post recorded under one of steps; each step must exist in the
// golden, so a stale list cannot pass for a removal that never happened. The golden's threads are
// resolved to their creators before anything is dropped, because dropping a post renumbers the
// timestamps after it. Every filtered list handed to sameRecords must come from here: a list
// filtered any other way would map "tsN" to the wrong creator.
func without(t *testing.T, golden []postRecord, steps ...string) []postRecord {
	t.Helper()
	resolved, err := normaliseThreads(golden)
	if err != nil {
		t.Fatalf("the golden's threads do not resolve: %v", err)
	}
	drop := make(map[string]bool, len(steps))
	for _, s := range steps {
		drop[s] = true
	}
	seen := make(map[string]bool)
	var out []postRecord
	for _, r := range resolved {
		if drop[r.Step] {
			seen[r.Step] = true
			continue
		}
		out = append(out, r)
	}
	for _, s := range steps {
		if !seen[s] {
			t.Errorf("step %s has no post in the golden", s)
		}
	}
	return out
}

// sameRecords has to tell two generated threads apart: a reply moved to another generated thread, or
// under a thread no earlier post created, is a difference, and only renumbering after a removal is not.
func TestSameRecordsTellsGeneratedThreadsApart(t *testing.T) {
	// rec is a post of the given step under thread ("" = a root post).
	rec := func(step, thread string) postRecord {
		return postRecord{Step: step, Channel: "C1", ThreadTS: thread, Fallback: step, Blocks: json.RawMessage("null")}
	}

	t.Run("a reply moved to another step's generated thread", func(t *testing.T) {
		list := func(replyThread string) []postRecord {
			return []postRecord{rec("a/start", ""), rec("b/start", ""), rec("a/reply", replyThread)}
		}
		if msg := sameRecords(list("ts1"), list("ts1")); msg != "" {
			t.Fatalf("the same list compared unequal: %s", msg)
		}
		if msg := sameRecords(list("ts2"), list("ts1")); msg == "" {
			t.Fatal("a reply under b/start's thread compared equal to a reply under a/start's")
		}
	})

	t.Run("a reply moved between two posts of the same step", func(t *testing.T) {
		list := func(replyThread string) []postRecord {
			return []postRecord{rec("g/plan-and-gate", ""), rec("g/plan-and-gate", ""), rec("g/nudge", replyThread)}
		}
		if msg := sameRecords(list("ts2"), list("ts2")); msg != "" {
			t.Fatalf("the same list compared unequal: %s", msg)
		}
		if msg := sameRecords(list("ts1"), list("ts2")); msg == "" {
			t.Fatal("a reply under the first g/plan-and-gate compared equal to one under the second")
		}
	})

	t.Run("a reply under a thread no earlier post created", func(t *testing.T) {
		list := func(replyThread string) []postRecord {
			return []postRecord{rec("a/start", ""), rec("a/reply", replyThread), rec("b/start", "")}
		}
		valid := list("ts1")
		for _, token := range []string{"ts9", "ts3", "ts2", "ts0"} {
			bad := list(token)
			for name, msg := range map[string]string{
				"got bad":      sameRecords(bad, valid),
				"want bad":     sameRecords(valid, bad),
				"both the bad": sameRecords(bad, list(token)),
			} {
				if msg == "" {
					t.Errorf("%s: a reply at post 1 under %s compared equal", name, token)
				} else if !strings.Contains(msg, "a/reply") || !strings.Contains(msg, token) {
					t.Errorf("%s: the mismatch for %s does not name the step and the token: %s", name, token, msg)
				}
			}
		}
	})

	t.Run("renumbering after an earlier post is removed is not a difference", func(t *testing.T) {
		golden := []postRecord{rec("x/removed", ""), rec("a/start", ""), rec("a/reply", "ts2")}
		got := []postRecord{rec("a/start", ""), rec("a/reply", "ts1")}
		if msg := sameRecords(got, without(t, golden, "x/removed")); msg != "" {
			t.Fatalf("renumbered thread compared unequal: %s", msg)
		}
	})

	t.Run("distinct fixed thread names", func(t *testing.T) {
		list := func(replyThread string) []postRecord {
			return []postRecord{rec("a/reply", replyThread)}
		}
		if msg := sameRecords(list("root-a"), list("root-a")); msg != "" {
			t.Fatalf("the same list compared unequal: %s", msg)
		}
		if msg := sameRecords(list("root-a"), list("root-b")); msg == "" {
			t.Fatal("replies under root-a and root-b compared equal")
		}
	})

	t.Run("a non-canonical generated timestamp", func(t *testing.T) {
		list := func(replyThread string) []postRecord {
			return []postRecord{rec("a/start", ""), rec("a/reply", replyThread)}
		}
		if msg := sameRecords(list("ts1"), list("ts1")); msg != "" {
			t.Fatalf("the same list compared unequal: %s", msg)
		}
		if msg := sameRecords(list("ts01"), list("ts1")); msg == "" {
			t.Fatal("a reply under ts01 compared equal to a reply under ts1")
		}
	})
}

// Flipping one class away from Ping me, in card mode, changes the result and removes exactly the
// posts of that class (by step label); everything else is byte-identical to the golden.
func TestNotifierPrefsFlippingOneClassHoldsBackOnlyThatClass(t *testing.T) {
	golden := loadParityGolden(t)
	card, legacy := golden.Card, golden.Legacy
	ping, cardOnly, off := apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyOff
	cases := []struct {
		name   string
		row    *store.SlackNotifyPref
		steps  []string
		legacy bool // the flip also applies in legacy mode (it does not depend on the card)
	}{
		{"outcome", prefsRow(cardOnly, ping, ping, ping), outcomeSteps, false},
		{"progress", prefsRow(ping, cardOnly, ping, ping), progressSteps, false},
		{"health", prefsRow(ping, ping, cardOnly, ping), healthSteps, false},
		{"automation", prefsRow(ping, ping, ping, off), automationSteps, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := runParityScript(t, parityCard, prefsConfigure(t, c.row, nil))
			if sameRecords(got, card) == "" {
				t.Fatalf("flipping %s changed nothing", c.name)
			}
			if msg := sameRecords(got, without(t, card, c.steps...)); msg != "" {
				t.Fatalf("card mode is not the golden minus %s: %s", c.name, msg)
			}
			// Legacy mode has no card to carry the held-back state, so Card only changes nothing
			// there (PRD D-m); Off for automation does not involve the card.
			gotLegacy := runParityScript(t, parityLegacy, prefsConfigure(t, c.row, nil))
			want := legacy
			if c.legacy {
				want = without(t, legacy, c.steps...)
			}
			if msg := sameRecords(gotLegacy, want); msg != "" {
				t.Fatalf("legacy mode: %s", msg)
			}
		})
	}
}

// Every class quiet at once holds back the union and nothing else: holds, scope-capped and
// advisory completions, the weekly-block and untimed-gateway parks, a resume that names a
// credential switch, a generic pause, gates, questions, account kinds and an unknown kind all post.
func TestNotifierPrefsEveryClassQuietStillPostsWhatNeedsTheOwner(t *testing.T) {
	golden := loadParityGolden(t)
	var union []string
	for _, s := range [][]string{outcomeSteps, progressSteps, healthSteps, automationSteps} {
		union = append(union, s...)
	}
	got := runParityScript(t, parityCard, prefsConfigure(t, quietPrefsRow(), nil))
	if msg := sameRecords(got, without(t, golden.Card, union...)); msg != "" {
		t.Fatal(msg)
	}
	posted := parityCounts(got)
	for _, step := range []string{
		"publication-hold/hold", "completed-scope-capped/done", "completed-advisory/done", "completed-advisory-read-error/done",
		"weekly-limit/park", "gateway-untimed/park", "credential-switch/resume-on-new-token", "owner-pause/pause",
		"iteration-hold/hold", "provider-hold/hold", "weekly-reserve-hold/hold",
		"gate/plan-and-gate", "gate/revised-plan-and-gate", "question/first-question", "question/second-question",
		"notify/vault_locked", "notify/early_limit_reset", "notify/weekly_limit_warning", "notify/guardrail_override_decided",
		"notify/guard_role_excluded", "notify/custody_episode", "notify/health_episode", "notify/unknown_kind",
	} {
		if posted[step] == 0 {
			t.Errorf("step %s posted nothing with every class quiet", step)
		}
	}

	// Legacy mode: no card, so only Off for automation applies.
	gotLegacy := runParityScript(t, parityLegacy, prefsConfigure(t, quietPrefsRow(), nil))
	if msg := sameRecords(gotLegacy, without(t, golden.Legacy, automationSteps...)); msg != "" {
		t.Fatalf("legacy mode: %s", msg)
	}
}

// --- scenarios over one run

// prefsRun is a parity run (its own store, notifier and poster) with a fakePrefs.
type prefsRun struct {
	*parityRun
	pf *fakePrefs
}

// newPrefsRun builds a run whose anchor exists already (D1, root "root"), in the given mode.
func newPrefsRun(t *testing.T, mode parityMode, row *store.SlackNotifyPref, spec parityRunSpec) *prefsRun {
	t.Helper()
	spec.noStart = true
	if spec.label == "" {
		spec.label = "prefs"
	}
	fp := &parityPoster{fakePoster: &fakePoster{dmFor: map[string]string{"U1": "D1"}}}
	var pf *fakePrefs
	r := newParityRun(t, mode, 0, spec, fp, prefsConfigure(t, row, func(p *fakePrefs) { pf = p }))
	r.ls.row = &store.SlackRunMessage{RunID: r.id, ChannelID: "D1", RootTs: "root"}
	return &prefsRun{parityRun: r, pf: pf}
}

// fire delivers a state event for status against the run context as the test left it.
func (r *prefsRun) fire(status string) {
	r.t.Helper()
	r.rc.Status = status
	r.n.handle(context.Background(), stateEvent{runID: r.id, status: status})
}

// posts is the number of Slack posts made so far.
func (r *prefsRun) posts() int { return len(r.fp.posts) }

func (r *prefsRun) wantPosts(want int, what string) {
	r.t.Helper()
	if got := r.posts(); got != want {
		r.t.Fatalf("%s: %d posts, want %d: %v", what, got, want, postSteps(r.fp.posts))
	}
}

func postSteps(recs []postRecord) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Step+" "+r.Fallback)
	}
	return out
}

func (r *prefsRun) row() *store.SlackRunMessage { return r.ls.row }

func sameInstant(a pgtype.Timestamptz, want time.Time) bool {
	return a.Valid && a.Time.Equal(want)
}

// milestoneEdit stages one completed milestone of three.
func milestoneEdit(r *prefsRun) {
	r.rc.MilestonesFrozen = parityMilestones(3)
	r.rc.MilestonesCompleted = parityIDs("M1")
	r.rc.MilestonesInProgress = parityIDs("M2")
}

// PRD example 2: Progress is Card only, Outcome stays Ping me. The milestone line, the timed park
// line and the plain resume line are not posted; the markers still advance; the publication hold,
// the completion and a resume after a credential switch still post.
func TestPrefsExampleTwoCardOnlyProgressPingOutcome(t *testing.T) {
	row := prefsRow(apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing)

	t.Run("milestone, timed park and resume are held back and their markers advance", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, row, parityRunSpec{})
		milestoneEdit(r)
		r.fire("running")
		r.wantPosts(0, "milestone line")
		if got := r.row().MilestonesNotifiedCompleted; !got.Valid || got.Int32 != 1 {
			t.Fatalf("the milestone count must still advance: %+v", got)
		}
		r.fire("running")
		r.wantPosts(0, "redelivered milestone report")

		parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
		r.fire("limit_wait")
		r.wantPosts(0, "timed park")
		if !sameInstant(r.row().LimitPausedAt, r.rc.StatusSince.Time) || r.row().ParkKind.String != "limit_wait" {
			t.Fatalf("the park marker must still be recorded: %+v", r.row())
		}
		if !sameInstant(r.row().ParkSuppressedAt, r.rc.StatusSince.Time) {
			t.Fatalf("the park must be marked as held back for this episode: %+v", r.row().ParkSuppressedAt)
		}
		if len(r.pf.parkSet) != 1 || len(r.ls.limitPauseSet) != 0 {
			t.Fatalf("the held-back park is stamped by its own statement: suppressed=%d plain=%d", len(r.pf.parkSet), len(r.ls.limitPauseSet))
		}

		resumeEdit(r.parityRun)
		r.fire("running")
		r.wantPosts(0, "plain resume")
		if r.row().LimitPausedAt.Valid || len(r.ls.limitPauseClr) != 1 {
			t.Fatalf("the park marker must be consumed: %+v clears=%d", r.row().LimitPausedAt, len(r.ls.limitPauseClr))
		}
	})

	t.Run("a publication hold still posts", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, row, parityRunSpec{})
		parityMR(r.parityRun)
		pubParkEdit(0, "publication_retry_exhausted")(r.parityRun)
		r.fire("recovery_wait")
		r.wantPosts(1, "publication hold")
	})

	t.Run("an ordinary completion still posts", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, row, parityRunSpec{})
		parityMR(r.parityRun)
		r.fire("completed")
		r.wantPosts(1, "completion")
	})

	t.Run("a resume that names a credential switch still posts", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, row, parityRunSpec{})
		parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
		r.fire("limit_wait")
		r.wantPosts(0, "timed park")
		resumeEdit(r.parityRun)
		r.ls.credSwitch = []byte(`{"label":"spare-token"}`)
		r.fire("running")
		r.wantPosts(1, "resume after a credential switch")
		if r.row().LimitPausedAt.Valid {
			t.Fatalf("the park marker must be consumed: %+v", r.row().LimitPausedAt)
		}
	})

	t.Run("a timed publication park is held back and still stamps its marker", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, row, parityRunSpec{})
		pubParkEdit(2*time.Hour, "")(r.parityRun)
		r.fire("recovery_wait")
		r.wantPosts(0, "timed publication park")
		if r.row().ParkKind.String != parkKindForgePublication || !r.row().LimitPausedAt.Valid {
			t.Fatalf("the publication marker must be stamped: %+v", r.row())
		}
		if r.row().ParkSuppressedAt.Valid || len(r.pf.parkSet) != 0 {
			t.Fatalf("only a limit_wait park carries the held-back marker: %+v", r.row().ParkSuppressedAt)
		}
		r.fire("recovery_wait")
		r.wantPosts(0, "redelivered publication park")
	})
}

// The first publication line, posted into a fresh root, is posted by a run without a card source,
// and a run without a card never holds a line back: it posts for every preference.
func TestPrefsFirstRootPublicationLineIsNeverHeldBackWithoutACard(t *testing.T) {
	for _, hold := range []bool{false, true} {
		name := "timed"
		if hold {
			name = "hold"
		}
		t.Run(name, func(t *testing.T) {
			fp := &parityPoster{fakePoster: &fakePoster{dmFor: map[string]string{"U1": "D1"}}}
			r := newParityRun(t, parityLegacy, 0, parityRunSpec{label: "first", noStart: true}, fp, prefsConfigure(t, quietPrefsRow(), nil))
			if hold {
				pubParkEdit(0, "publication_forge_auth_rejected")(r)
			} else {
				pubParkEdit(2*time.Hour, "")(r)
			}
			r.rc.Status = "recovery_wait"
			r.n.handle(context.Background(), stateEvent{runID: r.id, status: "recovery_wait"})
			threadPosts := 0
			for _, p := range fp.posts {
				if p.ThreadTS != "" {
					threadPosts++
				}
			}
			if threadPosts != 1 {
				t.Fatalf("thread posts = %d, want the publication line: %v", threadPosts, postSteps(fp.posts))
			}
			if !r.ls.row.LimitPausedAt.Valid {
				t.Fatalf("the park marker must be stamped: %+v", r.ls.row)
			}
		})
	}
}

// A run kind the card never covers, and a legacy run with no card source, behave as Ping me for
// every run class (PRD D-m); the Off choice for automation still applies to DMs.
func TestPrefsCardOnlyNeedsACardAndACardKind(t *testing.T) {
	scenario := func(r *prefsRun) {
		milestoneEdit(r)
		r.fire("running")
		parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
		r.fire("limit_wait")
		resumeEdit(r.parityRun)
		r.fire("running")
		parityMR(r.parityRun)
		r.fire("completed")
	}
	run := func(t *testing.T, mode parityMode, kind string, row *store.SlackNotifyPref) []postRecord {
		r := newPrefsRun(t, mode, row, parityRunSpec{})
		if kind != "" {
			r.rc.Kind = kind
		}
		scenario(r)
		return r.fp.posts
	}
	quiet, ping := quietPrefsRow(), pingPrefsRow()

	t.Run("legacy mode posts every thread line", func(t *testing.T) {
		got, want := run(t, parityLegacy, "", quiet), run(t, parityLegacy, "", ping)
		if len(want) == 0 {
			t.Fatal("the scenario posted nothing")
		}
		if msg := firstParityMismatch(got, want); msg != "" {
			t.Fatal(msg)
		}
	})
	// A cross_check child, a judge run and a self_improve run never reach the thread path at all.
	t.Run("a card-excluded run kind behaves as Ping me", func(t *testing.T) {
		got, want := run(t, parityCard, runkind.Chat, quiet), run(t, parityCard, runkind.Chat, ping)
		if len(want) == 0 {
			t.Fatal("the scenario posted nothing")
		}
		if msg := firstParityMismatch(got, want); msg != "" {
			t.Fatal(msg)
		}
	})
	t.Run("a card kind with a card holds every line of the scenario back", func(t *testing.T) {
		got, want := run(t, parityCard, "issue", quiet), run(t, parityCard, "issue", ping)
		if len(want) == 0 || len(got) != 0 {
			t.Fatalf("Ping me posts %d, every class quiet posts %d: %v", len(want), len(got), postSteps(got))
		}
	})
}

// A health nudge is held back by Card only, and then is not kept for a relink either.
func TestPrefsHeldHealthNudgeIsNotKeptForARelink(t *testing.T) {
	for _, tc := range []struct {
		name     string
		row      *store.SlackNotifyPref
		wantKept bool
	}{
		{"ping keeps the nudge", pingPrefsRow(), true},
		{"card only drops it", quietPrefsRow(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.steady("running")
			pf := &fakePrefs{live: e.cl.liveStore, row: tc.row}
			WithNotifyPrefs(pf)(e.n)
			e.rc().Health = "stalled"
			e.cl.slackID = "U2" // relinked: the verified DM is no longer the anchor's
			e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
			if got := e.n.holdsNudge(e.id); got != tc.wantKept {
				t.Fatalf("nudge kept for a relink = %v, want %v", got, tc.wantKept)
			}
			e.settle()
			wantPosts := 0
			if tc.wantKept {
				wantPosts = 1
			}
			if got := e.threadPostsUnder(e.row().RootTs); got != wantPosts {
				t.Fatalf("thread posts under the replacement root = %d, want %d", got, wantPosts)
			}
		})
	}
}

// --- the timed-park replay guard (PRD D-i)

type parkEnv struct {
	*prefsRun
	showBlock bool
}

func newParkEnv(t *testing.T, row *store.SlackNotifyPref) *parkEnv {
	t.Helper()
	e := &parkEnv{}
	e.prefsRun = newPrefsRun(t, parityCard, row, parityRunSpec{weekly: func(id uuid.UUID) *apitypes.WeeklyLimitDTO {
		if !e.showBlock {
			return nil
		}
		return parityWeeklyBlock(apitypes.WeeklyLimitFixDTO{Kind: "set_token", TargetID: "spare", Command: "uzi run set-token " + id.String() + " -- spare"})
	}})
	return e
}

func (e *parkEnv) park(startedAfter time.Duration) time.Time {
	parkEdit("five_hour", 3*time.Hour, 1)(e.parityRun)
	e.rc.StatusSince = ts(parityT0.Add(startedAfter))
	e.rc.RateLimitType = txt("five_hour")
	return e.rc.StatusSince.Time
}

func TestPrefsReplayGuardAfterASwitchToPing(t *testing.T) {
	t.Run("the same episode, redelivered under Ping me, is not announced late", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		t1 := e.park(time.Hour)
		e.fire("limit_wait")
		e.wantPosts(0, "suppressed park")
		e.pf.row = pingPrefsRow()
		e.fire("limit_wait")
		e.fire("limit_wait")
		e.wantPosts(0, "same episode under Ping me")
		if !sameInstant(e.row().ParkSuppressedAt, t1) {
			t.Fatalf("the held-back marker must be kept: %+v", e.row().ParkSuppressedAt)
		}
	})

	t.Run("the same episode carrying a weekly-limit block posts", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		e.park(time.Hour)
		e.fire("limit_wait")
		e.wantPosts(0, "suppressed park")
		e.pf.row = pingPrefsRow()
		e.showBlock = true
		e.rc.RateLimitType = txt("seven_day")
		e.fire("limit_wait")
		e.wantPosts(1, "the same episode with a weekly-limit block")
	})

	t.Run("a new episode posts", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		e.park(time.Hour)
		e.fire("limit_wait")
		e.pf.row = pingPrefsRow()
		e.park(5 * time.Hour)
		e.fire("limit_wait")
		e.wantPosts(1, "a new episode")
	})

	t.Run("an episode held back under Card only stays quiet while Card only holds", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		e.park(time.Hour)
		e.fire("limit_wait")
		e.fire("limit_wait")
		e.wantPosts(0, "redelivered under Card only")
		if len(e.pf.parkSet) != 2 {
			t.Fatalf("each delivery re-stamps through the suppressed statement: %d", len(e.pf.parkSet))
		}
	})

	t.Run("the guard applies to Ping me whatever the preference was", func(t *testing.T) {
		// Same episode, Card only -> Ping me -> Card only -> Ping me.
		e := newParkEnv(t, quietPrefsRow())
		e.park(time.Hour)
		e.fire("limit_wait")
		for _, row := range []*store.SlackNotifyPref{pingPrefsRow(), quietPrefsRow(), pingPrefsRow()} {
			e.pf.row = row
			e.fire("limit_wait")
		}
		e.wantPosts(0, "flapping preference")
	})
}

// A marker left by an earlier episode never suppresses a later one: suppressed T1, resumed, then a
// Ping me episode T2 posts both its pause and its resume.
func TestPrefsStaleParkMarkerSuppressesNothing(t *testing.T) {
	e := newParkEnv(t, quietPrefsRow())
	t1 := e.park(time.Hour)
	e.fire("limit_wait")
	resumeEdit(e.parityRun)
	e.fire("running")
	e.wantPosts(0, "the held-back episode and its resume")
	if e.row().LimitPausedAt.Valid || !sameInstant(e.row().ParkSuppressedAt, t1) {
		t.Fatalf("after the resume the pause is consumed and the held-back marker is left behind: %+v", e.row())
	}

	e.pf.row = pingPrefsRow()
	t2 := e.park(5 * time.Hour)
	e.fire("limit_wait")
	e.wantPosts(1, "the pause of a Ping me episode")
	if len(e.ls.limitPauseSet) != 1 || !sameInstant(e.ls.limitPauseSet[0].At, t2) {
		t.Fatalf("a delivered park is stamped by the plain statement: %+v", e.ls.limitPauseSet)
	}
	if !sameInstant(e.row().ParkSuppressedAt, t1) {
		t.Fatalf("the plain statement leaves the old marker alone: %+v", e.row().ParkSuppressedAt)
	}
	resumeEdit(e.parityRun)
	e.fire("running")
	e.wantPosts(2, "the resume of a Ping me episode")
}

// A held-back park stamp that fails before it commits leaves nothing behind, and one whose
// acknowledgement is lost leaves the marker.
func TestPrefsParkStampFailures(t *testing.T) {
	t.Run("a failure before the commit leaves no marker and loses nothing", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		e.pf.parkErr = errors.New("connection reset before commit")
		e.park(time.Hour)
		e.fire("limit_wait")
		e.wantPosts(0, "held back")
		if e.row().LimitPausedAt.Valid || e.row().ParkSuppressedAt.Valid {
			t.Fatalf("nothing was applied: %+v", e.row())
		}
		// The owner switches to Ping me before the next event: the pause is announced.
		e.pf.row = pingPrefsRow()
		e.fire("limit_wait")
		e.wantPosts(1, "the redelivered pause under Ping me")
	})

	t.Run("a failure before the commit is retried under Card only", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		e.pf.parkErr = errors.New("connection reset before commit")
		t1 := e.park(time.Hour)
		e.fire("limit_wait")
		e.pf.parkErr = nil
		e.fire("limit_wait")
		e.wantPosts(0, "held back twice")
		if !sameInstant(e.row().ParkSuppressedAt, t1) {
			t.Fatalf("the retry must record the marker: %+v", e.row().ParkSuppressedAt)
		}
	})

	t.Run("a lost acknowledgement keeps the marker, so Ping me does not announce it late", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		e.pf.parkErr, e.pf.parkApplied = errors.New("connection reset after commit"), true
		t1 := e.park(time.Hour)
		e.fire("limit_wait")
		e.wantPosts(0, "held back")
		if !sameInstant(e.row().ParkSuppressedAt, t1) {
			t.Fatalf("the stamp committed: %+v", e.row().ParkSuppressedAt)
		}
		e.pf.row = pingPrefsRow()
		e.fire("limit_wait")
		e.wantPosts(0, "the redelivered pause under Ping me")
	})

	t.Run("a stamp that matches no row stops the event", func(t *testing.T) {
		e := newParkEnv(t, quietPrefsRow())
		e.pf.parkErr = pgx.ErrNoRows
		e.park(time.Hour)
		e.fire("limit_wait")
		e.wantPosts(0, "held back")
	})
}

// --- classes that always post, with every class quiet

func TestPrefsQuietClassesStillPostWhatNeedsTheOwner(t *testing.T) {
	type tc struct {
		name  string
		mode  parityMode
		spec  parityRunSpec
		stage func(r *prefsRun)
	}
	completedWith := func(edit func(r *prefsRun)) func(r *prefsRun) {
		return func(r *prefsRun) {
			parityMR(r.parityRun)
			edit(r)
			r.fire("completed")
		}
	}
	weekly := func(id uuid.UUID) *apitypes.WeeklyLimitDTO {
		return parityWeeklyBlock(apitypes.WeeklyLimitFixDTO{Kind: "set_token", TargetID: "spare", Command: "uzi run set-token " + id.String() + " -- spare"})
	}
	cases := []tc{
		{"publication hold", parityCard, parityRunSpec{}, func(r *prefsRun) {
			pubParkEdit(0, "publication_retry_exhausted")(r.parityRun)
			r.fire("recovery_wait")
		}},
		{"scope-capped completion", parityCard, parityRunSpec{}, completedWith(func(r *prefsRun) { r.rc.StopKind = txt("scope_capped") })},
		{"completion with an advisory", parityCard, parityRunSpec{}, completedWith(func(r *prefsRun) {
			r.ls.codeCC = &store.CrossCheck{Outcome: txt("failed"), ReasonClass: txt("model_timeout")}
		})},
		{"completion whose advisory cannot be read", parityCard, parityRunSpec{}, completedWith(func(r *prefsRun) {
			r.ls.codeCCErr = errors.New("database unavailable")
		})},
		{"weekly-limit park", parityCard, parityRunSpec{weekly: weekly}, func(r *prefsRun) {
			parkEdit("seven_day", 5*time.Hour, 1)(r.parityRun)
			r.fire("limit_wait")
		}},
		{"untimed gateway park", parityCard, parityRunSpec{}, func(r *prefsRun) {
			parkEdit(workersvc.RateLimitTypeProviderGatewayLimit, 0, 4)(r.parityRun)
			r.fire("limit_wait")
		}},
		{"resume after a credential switch", parityCard, parityRunSpec{}, func(r *prefsRun) {
			r.row().LimitPausedAt, r.row().ParkKind = ts(time.Now().Add(-time.Hour)), txt("limit_wait")
			resumeEdit(r.parityRun)
			r.ls.credSwitch = []byte(`{"label":"spare-token"}`)
			r.fire("running")
		}},
		{"generic pause", parityCard, parityRunSpec{}, func(r *prefsRun) { r.fire("paused") }},
		{"iteration hold", parityCard, parityRunSpec{}, func(r *prefsRun) {
			holdEdit("iteration_budget_exhausted", func(r *parityRun) {
				r.rc.BudgetWallSeconds = pgtype.Int4{Int32: 7200, Valid: true}
			})(r.parityRun)
			r.fire("paused")
		}},
		{"provider hold", parityCard, parityRunSpec{}, func(r *prefsRun) {
			holdEdit("provider_unavailable", nil)(r.parityRun)
			r.fire("paused")
		}},
		{"weekly reserve hold", parityCard, parityRunSpec{weekly: weekly}, func(r *prefsRun) {
			holdEdit("weekly_reserve", nil)(r.parityRun)
			r.fire("paused")
		}},
		{"plan gate", parityCard, parityRunSpec{}, func(r *prefsRun) {
			r.rc.PlanMd = txt(parityPlanV1)
			r.rc.GateRevision = 3
			r.fire("awaiting_approval")
		}},
		{"question", parityCard, parityRunSpec{}, func(r *prefsRun) {
			r.ls.question = questionJSON(r.t, "q-1", runquestion.Item{Header: "Storage backend", Question: "Which store should the cache use?"})
			r.fire("awaiting_input")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			quiet := newPrefsRun(t, c.mode, quietPrefsRow(), c.spec)
			c.stage(quiet)
			ping := newPrefsRun(t, c.mode, pingPrefsRow(), c.spec)
			c.stage(ping)
			if ping.posts() == 0 {
				t.Fatal("the scenario posts nothing under Ping me")
			}
			if msg := firstParityMismatch(quiet.fp.posts, ping.fp.posts); msg != "" {
				t.Fatalf("every class quiet must post what Ping me posts: %s", msg)
			}
		})
	}
}

// --- automation notifications

type notifyEnv struct {
	fs *fakeNotifStore
	fp *fakePoster
	pf *fakePrefs
	n  *Notifier
}

func newNotifyEnv(t *testing.T, row *store.SlackNotifyPref) *notifyEnv {
	t.Helper()
	fs := &fakeNotifStore{delivery: linked("U1")}
	fp := &fakePoster{}
	pf := &fakePrefs{row: row}
	return &notifyEnv{fs: fs, fp: fp, pf: pf, n: NewNotifier(fs, fp, fixedBase, nil, WithNotifyPrefs(pf))}
}

func offAutomationRow() *store.SlackNotifyPref {
	return prefsRow(apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyOff)
}

func TestPrefsAutomationOffSettlesADurableNotification(t *testing.T) {
	e := newNotifyEnv(t, offAutomationRow())
	id, user := uuid.New(), uuid.New()
	e.n.handleNotify(context.Background(), notifyEvent{userID: user, title: "CI auto-fix stopped", kind: "ci_autofix_halted", deliveryID: id})
	if len(e.fp.blocks) != 0 {
		t.Fatalf("an automation notification the owner turned off must not post: %+v", e.fp.blocks)
	}
	want := []store.MarkNotificationSlackSuppressedParams{{ID: id, Reason: notifysvc.SlackSuppressedReasonPreference}}
	if !slices.Equal(e.pf.suppressed, want) || e.pf.suppressed[0].Reason != "preference" {
		t.Fatalf("suppressed = %+v, want %+v", e.pf.suppressed, want)
	}
	if len(e.fs.marked) != 0 {
		t.Fatalf("a suppressed row is not stamped delivered by the post path: %v", e.fs.marked)
	}
	wantPrune := store.PruneNotificationsForUserParams{UserID: user, Keep: notifysvc.DefaultUserCap, MaxAttempts: notifysvc.MaxSlackAttempts}
	if len(e.fs.pruned) != 1 || e.fs.pruned[0] != wantPrune {
		t.Fatalf("pruned = %+v, want %+v", e.fs.pruned, wantPrune)
	}
}

func TestPrefsAutomationOffDropsANonDurableNotification(t *testing.T) {
	e := newNotifyEnv(t, offAutomationRow())
	e.n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "Scheduled run paused", kind: "schedule_error"})
	if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 0 || len(e.fs.pruned) != 0 || len(e.fs.marked) != 0 {
		t.Fatalf("posts=%d suppressed=%v pruned=%v marked=%v, want nothing", len(e.fp.blocks), e.pf.suppressed, e.fs.pruned, e.fs.marked)
	}
}

func TestPrefsAutomationOffNeverHoldsBackOtherKinds(t *testing.T) {
	for _, kind := range []string{"vault_locked", "early_limit_reset", "weekly_limit_warning", "custody_episode", "health_episode", "some_future_kind", ""} {
		t.Run("kind "+kind, func(t *testing.T) {
			e := newNotifyEnv(t, offAutomationRow())
			id := uuid.New()
			e.n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "Heads up", kind: kind, deliveryID: id})
			if len(e.fp.blocks) != 1 {
				t.Fatalf("posts = %d, want 1", len(e.fp.blocks))
			}
			if len(e.pf.suppressed) != 0 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) {
				t.Fatalf("suppressed=%v marked=%v, want the ordinary delivery stamp", e.pf.suppressed, e.fs.marked)
			}
			if len(e.pf.reads) != 0 {
				t.Fatalf("a kind that always posts has no use for the preferences: %d reads", len(e.pf.reads))
			}
		})
	}
}

// The existing settlement precedence is unchanged: no Slack link settles a durable notification as
// delivered even when the owner turned its class off, and slack_notify off posts nothing and stamps
// nothing as suppressed.
func TestPrefsAutomationOffKeepsTodaysSettlementPrecedence(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name       string
		fs         *fakeNotifStore
		wantMarked bool
	}{
		{"no link", &fakeNotifStore{deliveryErr: pgx.ErrNoRows}, true},
		{"empty link", &fakeNotifStore{delivery: linked("")}, true},
		{"resolve error", &fakeNotifStore{deliveryErr: errors.New("db down")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf := &fakePrefs{row: offAutomationRow()}
			fp := &fakePoster{}
			n := NewNotifier(tc.fs, fp, fixedBase, nil, WithNotifyPrefs(pf))
			n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "halted", kind: "ci_autofix_halted", deliveryID: id})
			if len(fp.blocks) != 0 || len(pf.suppressed) != 0 {
				t.Fatalf("posts=%d suppressed=%v, want none", len(fp.blocks), pf.suppressed)
			}
			if got := len(tc.fs.marked) == 1; got != tc.wantMarked {
				t.Fatalf("marked = %v, want marked=%v", tc.fs.marked, tc.wantMarked)
			}
			if len(pf.reads) != 0 {
				t.Fatalf("preferences are read only after the owner is known deliverable: %d reads", len(pf.reads))
			}
		})
	}
}

// The owner's destination changes while the preference read runs: unlinking, a failing delivery read
// and relinking to another Slack account. The destination is resolved again after that read, so the
// change decides the outcome: an owner with no link settles a durable notification as delivered
// (before Off is consulted), a failed read leaves it pending, and a relinked owner is posted to the
// new DM.
func TestPrefsAutomationDestinationChangedDuringThePreferenceRead(t *testing.T) {
	// handleNotify runs one automation notification for a fresh owner; change fires inside the one
	// preference read.
	run := func(t *testing.T, row *store.SlackNotifyPref, durable bool, change func(*notifyEnv)) (*notifyEnv, uuid.UUID) {
		t.Helper()
		e := newNotifyEnv(t, row)
		e.fp.dmFor = map[string]string{"U1": "D1", "U2": "D2"}
		e.pf.onRead = func() { change(e) }
		user, id := uuid.New(), uuid.New()
		ev := notifyEvent{userID: user, title: "CI auto-fix stopped", kind: "ci_autofix_halted"}
		if durable {
			ev.deliveryID = id
		}
		e.n.handleNotify(context.Background(), ev)
		wantReads(t, e.pf, "one preference read", user)
		return e, id
	}
	unlink := func(e *notifyEnv) { e.fs.delivery = pgtype.Text{} }

	t.Run("unlinked, Ping me, durable: settled as delivered, nothing posts", func(t *testing.T) {
		e, id := run(t, pingPrefsRow(), true, unlink)
		if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 0 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) || len(e.fs.pruned) != 1 {
			t.Fatalf("posts=%d suppressed=%v marked=%v pruned=%d, want no post, nothing suppressed, one settle and one prune", len(e.fp.blocks), e.pf.suppressed, e.fs.marked, len(e.fs.pruned))
		}
	})
	t.Run("unlinked, Off, durable: settled as delivered, not suppressed", func(t *testing.T) {
		e, id := run(t, offAutomationRow(), true, unlink)
		if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 0 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) || len(e.fs.pruned) != 1 {
			t.Fatalf("posts=%d suppressed=%v marked=%v pruned=%d, want no post, nothing suppressed, one settle and one prune", len(e.fp.blocks), e.pf.suppressed, e.fs.marked, len(e.fs.pruned))
		}
	})
	t.Run("unlinked, Ping me, non-durable: nothing posts and nothing is written", func(t *testing.T) {
		e, _ := run(t, pingPrefsRow(), false, unlink)
		if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 0 || len(e.fs.marked) != 0 || len(e.fs.pruned) != 0 {
			t.Fatalf("posts=%d suppressed=%v marked=%v pruned=%d, want nothing", len(e.fp.blocks), e.pf.suppressed, e.fs.marked, len(e.fs.pruned))
		}
	})
	t.Run("a failing delivery read, durable: nothing posts and the row stays pending", func(t *testing.T) {
		e, _ := run(t, pingPrefsRow(), true, func(e *notifyEnv) { e.fs.deliveryErr = errors.New("database unavailable") })
		if len(e.fp.blocks) != 0 || len(e.pf.suppressed) != 0 || len(e.fs.marked) != 0 || len(e.fs.pruned) != 0 {
			t.Fatalf("posts=%d suppressed=%v marked=%v pruned=%d, want a pending row and nothing else", len(e.fp.blocks), e.pf.suppressed, e.fs.marked, len(e.fs.pruned))
		}
	})
	t.Run("relinked to another Slack user, durable: the post goes to the new DM", func(t *testing.T) {
		e, id := run(t, pingPrefsRow(), true, func(e *notifyEnv) { e.fs.delivery = linked("U2") })
		if len(e.fp.blocks) != 1 || e.fp.blocks[0].channel != "D2" || len(e.pf.suppressed) != 0 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) {
			t.Fatalf("posts=%+v suppressed=%v marked=%v, want one post to D2 and one delivered stamp", e.fp.blocks, e.pf.suppressed, e.fs.marked)
		}
	})
}

func TestPrefsAutomationReadErrorPosts(t *testing.T) {
	e := newNotifyEnv(t, offAutomationRow())
	e.pf.getErr = errors.New("database unavailable")
	id := uuid.New()
	e.n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "halted", kind: "ci_autofix_halted", deliveryID: id})
	if len(e.fp.blocks) != 1 || len(e.pf.suppressed) != 0 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) {
		t.Fatalf("posts=%d suppressed=%v marked=%v, want a delivered post", len(e.fp.blocks), e.pf.suppressed, e.fs.marked)
	}
}

func TestPrefsSuppressionStampFailureLeavesTheRowPending(t *testing.T) {
	e := newNotifyEnv(t, offAutomationRow())
	e.pf.markErr = errors.New("database unavailable")
	e.n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "halted", kind: "mr_rework_halted", deliveryID: uuid.New()})
	if len(e.fp.blocks) != 0 || len(e.fs.pruned) != 0 || len(e.fs.marked) != 0 || len(e.pf.suppressed) != 1 {
		t.Fatalf("posts=%d pruned=%v marked=%v suppressed=%v: a failed stamp posts and prunes nothing", len(e.fp.blocks), e.fs.pruned, e.fs.marked, e.pf.suppressed)
	}
}

// A stored automation value this version does not know posts like Ping me, and must never quiet
// anything: only an explicit "off" holds an automation notice back, and only "digest_only" routes it
// into the digest (digest_routing_test.go).
func TestPrefsAutomationUnknownValuePostsLikePing(t *testing.T) {
	e := newNotifyEnv(t, prefsRow(apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, apitypes.SlackNotifyPing, "some_future_value"))
	id := uuid.New()
	e.n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "halted", kind: "ci_autofix_halted", deliveryID: id})
	if len(e.fp.blocks) != 1 || len(e.pf.suppressed) != 0 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) {
		t.Fatalf("posts=%d suppressed=%v marked=%v, want a delivered post", len(e.fp.blocks), e.pf.suppressed, e.fs.marked)
	}
}

func TestPrefsAutomationPingPostsEveryAutomationKind(t *testing.T) {
	for kind := range automationKinds {
		t.Run(kind, func(t *testing.T) {
			e := newNotifyEnv(t, pingPrefsRow())
			id := uuid.New()
			e.n.handleNotify(context.Background(), notifyEvent{userID: uuid.New(), title: "t", kind: kind, deliveryID: id})
			if len(e.fp.blocks) != 1 || len(e.pf.suppressed) != 0 || !slices.Equal(e.fs.marked, []uuid.UUID{id}) {
				t.Fatalf("posts=%d suppressed=%v marked=%v", len(e.fp.blocks), e.pf.suppressed, e.fs.marked)
			}
		})
	}
}

// --- one preferences read per event

// Each read is asserted by the owner it was made for, not just counted: a read keyed on another
// owner's id (or on the zero id) must fail.
func TestPrefsOneReadPerDrainedEvent(t *testing.T) {
	t.Run("a state event", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, quietPrefsRow(), parityRunSpec{})
		milestoneEdit(r)
		r.fire("running")
		wantReads(t, r.pf, "after the first event", r.rc.UserID)
		parkEdit("five_hour", 3*time.Hour, 1)(r.parityRun)
		r.fire("limit_wait")
		wantReads(t, r.pf, "after the second event", r.rc.UserID, r.rc.UserID)
	})

	t.Run("a state event re-driven after an anchor swap", func(t *testing.T) {
		e := newLiveEnv(t, "running")
		pf := &fakePrefs{live: e.ls, row: quietPrefsRow()}
		WithNotifyPrefs(pf)(e.n)
		e.state("running") // creates the root
		e.relink("U2")     // the verified DM is no longer the anchor's
		e.state("running")
		if len(e.moved) != 1 {
			t.Fatalf("the anchor must have been replaced (the event was re-driven): %d swaps", len(e.moved))
		}
		wantReads(t, pf, "1 per event, re-driven pass included", e.rc.UserID, e.rc.UserID)
	})

	t.Run("a health nudge, and its replay after a relink", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		pf := &fakePrefs{live: e.cl.liveStore, row: pingPrefsRow()}
		WithNotifyPrefs(pf)(e.n)
		e.rc().Health = "stalled"
		e.cl.slackID = "U2"
		owner := e.rc().UserID
		e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: true})
		wantReads(t, pf, "after the held nudge", owner)
		e.settle() // the replacement root's reconcile re-drives the held nudge
		if got := e.threadPostsUnder(e.row().RootTs); got != 1 {
			t.Fatalf("the replayed nudge must post once, got %d", got)
		}
		wantReads(t, pf, "after the replay, one per handleHealth", owner, owner)
	})

	t.Run("a health event that is not a nudge reads nothing", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		pf := &fakePrefs{live: e.cl.liveStore, row: pingPrefsRow()}
		WithNotifyPrefs(pf)(e.n)
		e.rc().Health = "stalled"
		e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet"})
		if len(pf.reads) != 0 {
			t.Fatalf("reads = %d, want 0", len(pf.reads))
		}
	})

	t.Run("a notification", func(t *testing.T) {
		e := newNotifyEnv(t, pingPrefsRow())
		user := uuid.New()
		e.n.handleNotify(context.Background(), notifyEvent{userID: user, title: "t", kind: "judge_review"})
		wantReads(t, e.pf, "after the notification", user)
	})

	t.Run("an undeliverable owner reads nothing", func(t *testing.T) {
		r := newPrefsRun(t, parityCard, quietPrefsRow(), parityRunSpec{})
		r.ls.slackID = ""
		r.fire("running")
		if len(r.pf.reads) != 0 {
			t.Fatalf("reads = %d, want 0", len(r.pf.reads))
		}
	})
}
