package notifysvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakeStore records the calls Notify makes so the persist-first ordering, the
// prune cap, and the payload marshaling are all observable without a database.
type fakeStore struct {
	codexCurrent bool
	codexErr     error
	codexAsked   []store.IsCodexEarlyResetCurrentParams
	order        []string
	inserted     store.InsertNotificationParams
	pruned       store.PruneNotificationsForUserParams
	insertErr    error
	pruneErr     error
	returnedID   uuid.UUID
	insertCalled bool
	pruneCalled  bool

	// The credential re-check (PRD #1732 D13). secret overrides the row the lookup
	// returns (nil: the asked-for id, an enabled anthropic_token at revision 0);
	// secretErr fails the lookup. secretAsked records the scoped lookup.
	secret      *store.GetSecretEnablementRow
	secretErr   error
	secretAsked store.GetSecretEnablementParams
}

func (f *fakeStore) GetSecretEnablement(_ context.Context, arg store.GetSecretEnablementParams) (store.GetSecretEnablementRow, error) {
	f.order = append(f.order, "recheck")
	f.secretAsked = arg
	if f.secretErr != nil {
		return store.GetSecretEnablementRow{}, f.secretErr
	}
	if f.secret != nil {
		return *f.secret, nil
	}
	return store.GetSecretEnablementRow{ID: arg.ID, Kind: store.KindAnthropicToken}, nil
}

func (f *fakeStore) InsertNotification(_ context.Context, arg store.InsertNotificationParams) (store.Notification, error) {
	f.order = append(f.order, "insert")
	f.insertCalled = true
	f.inserted = arg
	if f.insertErr != nil {
		return store.Notification{}, f.insertErr
	}
	f.returnedID = uuid.New()
	return store.Notification{ID: f.returnedID, UserID: arg.UserID, Kind: arg.Kind, Payload: arg.Payload, RunID: arg.RunID}, nil
}

func (f *fakeStore) PruneNotificationsForUser(_ context.Context, arg store.PruneNotificationsForUserParams) (int64, error) {
	f.order = append(f.order, "prune")
	f.pruneCalled = true
	f.pruned = arg
	return 0, f.pruneErr
}

// fakeSlacker records PublishNotification calls, sharing the store's order slice
// so the insert→prune→slack sequence is asserted end to end.
type fakeSlacker struct {
	order      *[]string
	calls      int
	lastUserID uuid.UUID
	lastRender SlackRender
}

func (f *fakeSlacker) PublishNotification(userID uuid.UUID, r SlackRender) {
	if f.order != nil {
		*f.order = append(*f.order, "slack")
	}
	f.calls++
	f.lastUserID = userID
	f.lastRender = r
}

func TestNotifyPersistsThenPrunesThenSlack(t *testing.T) {
	fs := &fakeStore{}
	slk := &fakeSlacker{order: &fs.order}
	svc := New(fs, slk, 0, nil)

	user := uuid.New()
	run := uuid.New()
	if _, err := svc.Notify(context.Background(), Notification{
		UserID:  user,
		Kind:    "judge_review",
		Payload: map[string]any{"verdict": "ok"},
		RunID:   &run,
		Slack:   &SlackRender{Title: "judge review ready", Body: "verdict: ok", Link: "https://uzi.example/runs/1", Emoji: "🔎", Facts: []string{"Verdict ✅ *ok*", "1 recommendation"}},
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}

	// The load-bearing invariant: the durable row is written before Slack is ever
	// attempted, and the prune rides after the persist too.
	got := fs.order
	if len(got) != 3 || got[0] != "insert" || got[1] != "prune" || got[2] != "slack" {
		t.Fatalf("call order = %v, want [insert prune slack]", got)
	}
	if fs.inserted.UserID != user || fs.inserted.Kind != "judge_review" {
		t.Fatalf("inserted = %+v, want user/kind to match", fs.inserted)
	}
	if !fs.inserted.RunID.Valid || uuid.UUID(fs.inserted.RunID.Bytes) != run {
		t.Fatalf("inserted run anchor = %+v, want %s", fs.inserted.RunID, run)
	}
	if fs.inserted.ReviewID.Valid {
		t.Fatalf("review anchor should be NULL when unset, got %+v", fs.inserted.ReviewID)
	}
	var payload map[string]any
	if err := json.Unmarshal(fs.inserted.Payload, &payload); err != nil {
		t.Fatalf("payload not valid json: %v (%s)", err, fs.inserted.Payload)
	}
	if payload["verdict"] != "ok" {
		t.Fatalf("payload = %v, want verdict=ok", payload)
	}
	if slk.calls != 1 || slk.lastUserID != user || slk.lastRender.Body != "verdict: ok" {
		t.Fatalf("slack call = %d user=%s body=%q, want one call to the owner", slk.calls, slk.lastUserID, slk.lastRender.Body)
	}
	if slk.lastRender.Emoji != "🔎" || len(slk.lastRender.Facts) != 2 || slk.lastRender.Facts[0] != "Verdict ✅ *ok*" {
		t.Fatalf("slack render = %+v, want the emoji + facts passed through as the struct", slk.lastRender)
	}
}

// The render handed to the Slacker names the notifications row and its run (PRD #4850): the
// quiet-hours deferral writes its row from them, so it never needs the notifications row to still
// exist when the summary is drained (publish prunes before the drain). A notification with no run
// publishes a Nil run, and the stored render JSON carries neither field.
func TestNotifyPublishesTheRowAndRunOnTheRender(t *testing.T) {
	run := uuid.New()
	for _, tc := range []struct {
		name    string
		n       Notification
		wantRun uuid.UUID
	}{
		{"non-durable with a run", Notification{Kind: "schedule_error", RunID: &run, Slack: &SlackRender{Title: "t"}}, run},
		{"non-durable without a run", Notification{Kind: "schedule_error", Slack: &SlackRender{Title: "t"}}, uuid.Nil},
		{"durable with a run", Notification{Kind: "ci_autofix_halted", RunID: &run, DurableSlack: true, Slack: &SlackRender{Title: "t"}}, run},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStore{}
			slk := &fakeSlacker{order: &fs.order}
			tc.n.UserID = uuid.New()
			tc.n.Slack.NotificationID, tc.n.Slack.RunID = uuid.New(), uuid.New() // a caller cannot set them
			if _, err := New(fs, slk, 0, nil).Notify(context.Background(), tc.n); err != nil {
				t.Fatalf("Notify: %v", err)
			}
			if got := slk.lastRender.NotificationID; got != fs.returnedID || got == uuid.Nil {
				t.Errorf("NotificationID = %s, want the row's id %s", got, fs.returnedID)
			}
			if got := slk.lastRender.RunID; got != tc.wantRun {
				t.Errorf("RunID = %s, want %s", got, tc.wantRun)
			}
			if tc.n.DurableSlack {
				for _, key := range []string{"notification_id", "run_id"} {
					if strings.Contains(string(fs.inserted.SlackRender), key) {
						t.Errorf("stored render carries %s: %s", key, fs.inserted.SlackRender)
					}
				}
			}
		})
	}
}

func TestNotifyNilPayloadMarshalsEmptyObject(t *testing.T) {
	fs := &fakeStore{}
	svc := New(fs, nil, 0, nil)
	if _, err := svc.Notify(context.Background(), Notification{UserID: uuid.New(), Kind: "x"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if string(fs.inserted.Payload) != "{}" {
		t.Fatalf("nil payload persisted as %q, want {}", fs.inserted.Payload)
	}
}

func TestNotifyWithoutSlackRenderSkipsDelivery(t *testing.T) {
	fs := &fakeStore{}
	slk := &fakeSlacker{}
	svc := New(fs, slk, 0, nil)
	// Slacker is wired, but no SlackRender ⇒ row only, no DM.
	if _, err := svc.Notify(context.Background(), Notification{UserID: uuid.New(), Kind: "x"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if slk.calls != 0 {
		t.Fatalf("slack called %d times, want 0 when no SlackRender", slk.calls)
	}
	if !fs.insertCalled || !fs.pruneCalled {
		t.Fatalf("persist+prune must still run: insert=%v prune=%v", fs.insertCalled, fs.pruneCalled)
	}
}

func TestNotifyNilSlackerIsRowOnly(t *testing.T) {
	fs := &fakeStore{}
	svc := New(fs, nil, 0, nil)
	if _, err := svc.Notify(context.Background(), Notification{
		UserID: uuid.New(), Kind: "x", Slack: &SlackRender{Title: "t", Body: "b"},
	}); err != nil {
		t.Fatalf("Notify with nil slacker: %v", err)
	}
	if !fs.insertCalled {
		t.Fatalf("row must still persist with no Slacker wired")
	}
}

func TestNotifyInsertErrorSkipsPruneAndSlack(t *testing.T) {
	fs := &fakeStore{insertErr: errors.New("boom")}
	slk := &fakeSlacker{}
	svc := New(fs, slk, 0, nil)
	_, err := svc.Notify(context.Background(), Notification{
		UserID: uuid.New(), Kind: "x", Slack: &SlackRender{Body: "b"},
	})
	if err == nil {
		t.Fatalf("Notify should surface the persist error")
	}
	// Persist-first: nothing runs after a failed durable write.
	if fs.pruneCalled {
		t.Fatalf("prune must not run when persist fails")
	}
	if slk.calls != 0 {
		t.Fatalf("slack must not fire when persist fails")
	}
}

func TestNotifyPruneFailureIsNonFatal(t *testing.T) {
	fs := &fakeStore{pruneErr: errors.New("prune boom")}
	slk := &fakeSlacker{}
	svc := New(fs, slk, 0, nil)
	row, err := svc.Notify(context.Background(), Notification{
		UserID: uuid.New(), Kind: "x", Slack: &SlackRender{Body: "b"},
	})
	if err != nil {
		t.Fatalf("a prune failure must not fail Notify: %v", err)
	}
	if row.ID == (uuid.UUID{}) {
		t.Fatalf("the persisted row should still be returned")
	}
	if slk.calls != 1 {
		t.Fatalf("Slack should still fire after a best-effort prune failure, calls=%d", slk.calls)
	}
}

func TestNotifyPruneUsesConfiguredCap(t *testing.T) {
	fs := &fakeStore{}
	svc := New(fs, nil, 5, nil)
	if _, err := svc.Notify(context.Background(), Notification{UserID: uuid.New(), Kind: "x"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if fs.pruned.Keep != 5 {
		t.Fatalf("prune keep = %d, want the configured cap 5", fs.pruned.Keep)
	}

	fs2 := &fakeStore{}
	def := New(fs2, nil, 0, nil) // non-positive ⇒ DefaultUserCap
	if _, err := def.Notify(context.Background(), Notification{UserID: uuid.New(), Kind: "x"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if fs2.pruned.Keep != DefaultUserCap {
		t.Fatalf("prune keep = %d, want DefaultUserCap %d", fs2.pruned.Keep, DefaultUserCap)
	}
}

func TestNotifyEarlyResetBuildsLoudSlackDM(t *testing.T) {
	fs := &fakeStore{}
	slk := &fakeSlacker{order: &fs.order}
	svc := New(fs, slk, 0, nil)

	user := uuid.New()
	// expected 5h after observed ⇒ a 5-hour-early reset.
	observed := time.Date(2026, 9, 2, 8, 0, 0, 0, time.UTC)
	expected := observed.Add(5 * time.Hour)

	secret := uuid.New()
	if _, err := svc.NotifyEarlyReset(context.Background(), user, secret, 0, expected, observed); err != nil {
		t.Fatalf("NotifyEarlyReset: %v", err)
	}

	// The credential is re-checked first, scoped to the owner (PRD #1732 D13).
	if fs.secretAsked != (store.GetSecretEnablementParams{ID: secret, UserID: user}) || fs.order[0] != "recheck" {
		t.Fatalf("re-check = %+v order=%v, want (secret %s, user %s) before the insert", fs.secretAsked, fs.order, secret, user)
	}
	// The row is written (persist-first) with the new kind.
	if !fs.insertCalled {
		t.Fatalf("early-reset notification must persist its row")
	}
	if fs.inserted.UserID != user || fs.inserted.Kind != KindEarlyLimitReset {
		t.Fatalf("inserted = user=%s kind=%q, want user=%s kind=%s", fs.inserted.UserID, fs.inserted.Kind, user, KindEarlyLimitReset)
	}
	var payload EarlyResetPayload
	if err := json.Unmarshal(fs.inserted.Payload, &payload); err != nil {
		t.Fatalf("payload not valid EarlyResetPayload json: %v (%s)", err, fs.inserted.Payload)
	}
	if payload.Title == "" {
		t.Fatalf("payload title must be set for the M5 web renderer, got %+v", payload)
	}
	if payload.HoursEarly != 5 {
		t.Fatalf("payload hours_early = %d, want 5", payload.HoursEarly)
	}
	if payload.Expected != expected.Format(time.RFC3339) || payload.Observed != observed.Format(time.RFC3339) {
		t.Fatalf("payload timestamps = %+v, want RFC3339 expected/observed", payload)
	}

	// The LOUD Slack render is captured.
	if slk.calls != 1 {
		t.Fatalf("slack call = %d, want exactly one loud DM", slk.calls)
	}
	r := slk.lastRender
	if r.Emoji != "🚨" {
		t.Fatalf("slack emoji = %q, want the 🚨 alarm glyph", r.Emoji)
	}
	if r.Body != "Anthropic reopened your weekly window ahead of schedule." {
		t.Fatalf("slack body = %q, want the neutral early-reopen body", r.Body)
	}
	if len(r.Facts) != 3 {
		t.Fatalf("slack facts = %v, want three (hours-early, observed, expected)", r.Facts)
	}
	// The hours-early figure rides the first fact.
	if r.Facts[0] != "reset ~5h early" {
		t.Fatalf("facts[0] = %q, want the 5h-early figure", r.Facts[0])
	}
	// Both timestamps carry the reader-timezone <!date^unix^{time}|utc-fallback> markup.
	wantObserved := fmt.Sprintf("<!date^%d^{time}|%s>", observed.Unix(), observed.UTC().Format("15:04 MST"))
	wantExpected := fmt.Sprintf("<!date^%d^{time}|%s>", expected.Unix(), expected.UTC().Format("15:04 MST"))
	if !strings.Contains(r.Facts[1], wantObserved) {
		t.Fatalf("facts[1] = %q, want observed date markup %q", r.Facts[1], wantObserved)
	}
	if !strings.Contains(r.Facts[2], wantExpected) {
		t.Fatalf("facts[2] = %q, want expected date markup %q", r.Facts[2], wantExpected)
	}

	// The D13 fence rides the queued DM so the notifier can re-check it at dispatch.
	if r.Credential == nil || *r.Credential != (CredentialFence{SecretID: secret, Kind: store.KindAnthropicToken, EnablementRev: 0}) {
		t.Fatalf("slack render credential fence = %+v, want secret %s anthropic_token rev 0", r.Credential, secret)
	}

	// Defensive mention-inertness: no field of the built render carries a raw <@ mention
	// sequence. The safety is not runtime escaping (notificationBlocks does NOT escape
	// Facts) — it is that every fact is built from trusted numeric time.Time unix stamps
	// and formatted times, which cannot contain <@…>.
	for _, field := range append([]string{r.Title, r.Body, r.Link, r.Emoji}, r.Facts...) {
		if strings.Contains(field, "<@") {
			t.Fatalf("render field %q contains a raw <@ mention sequence", field)
		}
	}
}

func TestNotifyEarlyResetRoundsHoursEarly(t *testing.T) {
	fs := &fakeStore{}
	slk := &fakeSlacker{order: &fs.order}
	svc := New(fs, slk, 0, nil)

	// 2h50m early rounds to a whole 3h for display.
	observed := time.Date(2026, 9, 2, 8, 0, 0, 0, time.UTC)
	expected := observed.Add(2*time.Hour + 50*time.Minute)

	if _, err := svc.NotifyEarlyReset(context.Background(), uuid.New(), uuid.New(), 0, expected, observed); err != nil {
		t.Fatalf("NotifyEarlyReset: %v", err)
	}
	var payload EarlyResetPayload
	if err := json.Unmarshal(fs.inserted.Payload, &payload); err != nil {
		t.Fatalf("payload not valid json: %v", err)
	}
	if payload.HoursEarly != 3 {
		t.Fatalf("hours_early = %d, want 3 (2h50m rounded to whole hours)", payload.HoursEarly)
	}
	if slk.lastRender.Facts[0] != "reset ~3h early" {
		t.Fatalf("facts[0] = %q, want the rounded 3h figure", slk.lastRender.Facts[0])
	}
}

// TestNotifyEarlyResetRechecksCredential: the alert is delivered only while the
// credential is still the owner's enabled Anthropic token at the revision the
// poller's fenced write landed at (PRD #1732 D13). Any other state records no row,
// sends no DM, and returns ErrCredentialNotCurrent; a lookup failure is an error.
func TestNotifyEarlyResetRechecksCredential(t *testing.T) {
	observed := time.Date(2026, 9, 2, 8, 0, 0, 0, time.UTC)
	expected := observed.Add(10 * time.Hour)
	disabledAt := pgtype.Timestamptz{Time: observed, Valid: true}
	boom := errors.New("db down")
	cases := []struct {
		name    string
		row     *store.GetSecretEnablementRow
		err     error
		wantErr error
	}{
		{name: "gone or another owner's", err: pgx.ErrNoRows, wantErr: ErrCredentialNotCurrent},
		{name: "disabled", row: &store.GetSecretEnablementRow{Kind: store.KindAnthropicToken, DisabledAt: disabledAt, EnablementRev: 3}, wantErr: ErrCredentialNotCurrent},
		{name: "re-enabled since the write", row: &store.GetSecretEnablementRow{Kind: store.KindAnthropicToken, EnablementRev: 5}, wantErr: ErrCredentialNotCurrent},
		{name: "not an anthropic token", row: &store.GetSecretEnablementRow{Kind: "codex_auth", EnablementRev: 3}, wantErr: ErrCredentialNotCurrent},
		{name: "lookup fails", err: boom, wantErr: boom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStore{secret: tc.row, secretErr: tc.err}
			slk := &fakeSlacker{order: &fs.order}
			svc := New(fs, slk, 0, nil)
			_, err := svc.NotifyEarlyReset(context.Background(), uuid.New(), uuid.New(), 3, expected, observed)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if fs.insertCalled || slk.calls != 0 {
				t.Fatalf("a stale credential delivered: insert=%v slack=%d", fs.insertCalled, slk.calls)
			}
		})
	}
	// The same revision, still enabled, delivers.
	fs := &fakeStore{secret: &store.GetSecretEnablementRow{Kind: store.KindAnthropicToken, EnablementRev: 3}}
	slk := &fakeSlacker{order: &fs.order}
	if _, err := New(fs, slk, 0, nil).NotifyEarlyReset(context.Background(), uuid.New(), uuid.New(), 3, expected, observed); err != nil {
		t.Fatalf("current credential: %v", err)
	}
	if !fs.insertCalled || slk.calls != 1 {
		t.Fatalf("current credential not delivered: insert=%v slack=%d", fs.insertCalled, slk.calls)
	}
}

// TestPersistTxThenPublishPersisted: the split halves of Notify. PersistTx only inserts (no
// prune, no Slack), so a caller's transaction can roll back with nothing emitted; the post-
// commit PublishPersisted then prunes and enqueues the DM.
func TestPersistTxThenPublishPersisted(t *testing.T) {
	fs := &fakeStore{}
	slk := &fakeSlacker{order: &fs.order}
	svc := New(fs, slk, 0, nil)
	user := uuid.New()
	n := Notification{
		UserID: user, Kind: KindWeeklyLimitWarning, Payload: map[string]any{"pct": 91},
		Slack: &SlackRender{Title: "Weekly limit", Emoji: "⚠️"},
	}

	row, err := PersistTx(context.Background(), fs, n)
	if err != nil {
		t.Fatalf("PersistTx: %v", err)
	}
	if got := fs.order; len(got) != 1 || got[0] != "insert" || slk.calls != 0 || fs.pruneCalled {
		t.Fatalf("after PersistTx order=%v slack=%d pruned=%v, want only [insert]", got, slk.calls, fs.pruneCalled)
	}
	if row.ID != fs.returnedID || fs.inserted.Kind != KindWeeklyLimitWarning || string(fs.inserted.Payload) != `{"pct":91}` {
		t.Fatalf("row=%+v inserted=%+v", row, fs.inserted)
	}

	svc.PublishPersisted(context.Background(), row, n)
	if got := fs.order; len(got) != 3 || got[1] != "prune" || got[2] != "slack" {
		t.Fatalf("order = %v, want [insert prune slack]", got)
	}
	if slk.lastUserID != user || slk.lastRender.Title != "Weekly limit" || slk.lastRender.DeliveryID != uuid.Nil {
		t.Fatalf("published %v %+v", slk.lastUserID, slk.lastRender)
	}
}

// TestNotifyPublishesKindFromRow: Notify hands the Slacker the notifications.kind of the row it
// persisted (PRD #4849), whether or not the caller set one on the render.
func TestNotifyPublishesKindFromRow(t *testing.T) {
	fs := &fakeStore{}
	slk := &fakeSlacker{order: &fs.order}
	if _, err := New(fs, slk, 0, nil).Notify(context.Background(), Notification{
		UserID: uuid.New(), Kind: "judge_review", Slack: &SlackRender{Title: "t"},
	}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if slk.lastRender.Kind != "judge_review" {
		t.Errorf("published Kind = %q, want judge_review", slk.lastRender.Kind)
	}
}

// TestPublishPersistedPublishesKind: a caller that persists in its own transaction classifies
// exactly like Notify. The row's kind wins; an empty row kind falls back to the notification's.
func TestPublishPersistedPublishesKind(t *testing.T) {
	cases := map[string]struct {
		rowKind, nKind, want string
	}{
		"row kind":       {rowKind: "weekly_limit_warning", nKind: "weekly_limit_warning", want: "weekly_limit_warning"},
		"row wins":       {rowKind: "from_row", nKind: "from_notification", want: "from_row"},
		"empty row kind": {rowKind: "", nKind: "from_notification", want: "from_notification"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fs := &fakeStore{}
			slk := &fakeSlacker{order: &fs.order}
			user := uuid.New()
			row := store.Notification{ID: uuid.New(), UserID: user, Kind: tc.rowKind}
			New(fs, slk, 0, nil).PublishPersisted(context.Background(), row, Notification{
				UserID: user, Kind: tc.nKind, Slack: &SlackRender{Title: "t"},
			})
			if slk.calls != 1 {
				t.Fatalf("Slacker calls = %d, want 1", slk.calls)
			}
			if slk.lastRender.Kind != tc.want {
				t.Errorf("published Kind = %q, want %q", slk.lastRender.Kind, tc.want)
			}
		})
	}
}

// TestPersistTxFailureEmitsNothing: an insert failure is returned and nothing else runs.
func TestPersistTxFailureEmitsNothing(t *testing.T) {
	fs := &fakeStore{insertErr: errors.New("insert failed")}
	if _, err := PersistTx(context.Background(), fs, Notification{UserID: uuid.New(), Kind: KindWeeklyLimitWarning}); err == nil {
		t.Fatal("want the insert error")
	}
	if fs.pruneCalled {
		t.Fatal("persist failure must not prune")
	}
}

// TestWeeklyWarningCodexRenderNotDurable: a Codex weekly warning carries the account fence
// and its delivery tag, so Notify never stores its render for redelivery even when asked.
func TestWeeklyWarningCodexRenderNotDurable(t *testing.T) {
	fs := &fakeStore{}
	svc := New(fs, &fakeSlacker{order: &fs.order}, 0, nil)
	fence := codexFence()
	if _, err := svc.Notify(context.Background(), Notification{
		UserID: fence.OwnerID, Kind: KindWeeklyLimitWarning, DurableSlack: true,
		Slack: &SlackRender{Title: "Weekly limit", DeliveryTag: DeliveryTagCodexWeeklyWarning, CodexAccount: &fence},
	}); err != nil {
		t.Fatal(err)
	}
	if len(fs.inserted.SlackRender) != 0 {
		t.Fatalf("fenced render stored durably: %s", fs.inserted.SlackRender)
	}
}
