package slacksvc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// linkChange is one LinkChangedFunc call.
type linkChange struct {
	ids   []string
	owner uuid.UUID
}

// changeRecorder collects the hook's calls. The linker runs the hook on its own goroutine, so a
// test waits on the channel.
type changeRecorder struct{ ch chan linkChange }

func newChangeRecorder() *changeRecorder { return &changeRecorder{ch: make(chan linkChange, 16)} }

func (r *changeRecorder) fn(ids []string, owner uuid.UUID) {
	r.ch <- linkChange{ids: append([]string(nil), ids...), owner: owner}
}

func (r *changeRecorder) next(t *testing.T) linkChange {
	t.Helper()
	select {
	case c := <-r.ch:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("the link-changed hook was not called")
		return linkChange{}
	}
}

// none asserts the hook is not called (after a grace period for its goroutine).
func (r *changeRecorder) none(t *testing.T) {
	t.Helper()
	select {
	case c := <-r.ch:
		t.Fatalf("the link-changed hook must not be called, got %+v", c)
	case <-time.After(100 * time.Millisecond):
	}
}

func (c linkChange) is(t *testing.T, owner uuid.UUID, ids ...string) {
	t.Helper()
	if c.owner != owner || strings.Join(c.ids, ",") != strings.Join(ids, ",") {
		t.Fatalf("hook = ids %v owner %v, want ids %v owner %v", c.ids, c.owner, ids, owner)
	}
}

func pgError(code string) error { return &pgconn.PgError{Code: code, Message: "stub"} }

// hookedLinker is a Linker over fs with a recorder on SetOnLinkChanged.
func hookedLinker(fs *fakeLinkerStore, fp *fakePoster) (*Linker, *changeRecorder) {
	l := NewLinker(fs, fp, nil)
	rec := newChangeRecorder()
	l.SetOnLinkChanged(rec.fn)
	return l, rec
}

func press(l *Linker, action, slackID string) {
	l.HandleBlockAction(context.Background(), BlockAction{SlackUserID: slackID, ActionID: action, ChannelID: "D1", MessageTS: "ts1"})
}

// ---- Confirm.

func TestLinkerConfirmCallsLinkChangedWithTheOwner(t *testing.T) {
	owner := uuid.New()
	fs := &fakeLinkerStore{confirmRows: 1, pending: map[string]uuid.UUID{"U1": owner}}
	l, rec := hookedLinker(fs, &fakePoster{})
	confirmed := make(chan string, 1)
	l.SetOnLinkConfirmed(func(id string) { confirmed <- id })

	press(l, ActionLinkConfirm, "U1")

	rec.next(t).is(t, owner, "U1")
	select {
	case id := <-confirmed:
		if id != "U1" {
			t.Fatalf("SetOnLinkConfirmed told %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SetOnLinkConfirmed must keep firing: it is a separate single listener")
	}
}

func TestLinkerConfirmWithNoRowsDoesNotCallLinkChanged(t *testing.T) {
	fs := &fakeLinkerStore{confirmRows: 0, pending: map[string]uuid.UUID{"U1": uuid.New()}}
	l, rec := hookedLinker(fs, &fakePoster{})
	press(l, ActionLinkConfirm, "U1")
	rec.none(t)
}

// A confirm that failed without proof that nothing was written may have committed: the hook
// fires with the id (the owner is whatever the store resolves now). A database-reported error
// proves the write did not happen.
func TestLinkerConfirmErrorCallsLinkChangedUnlessItProvesNothingWasWritten(t *testing.T) {
	owner := uuid.New()
	for _, tc := range []struct {
		name string
		err  error
		hook bool
	}{
		{"lost connection", errors.New("conn reset"), true},
		{"cancelled", context.Canceled, true},
		{"database error", pgError("40001"), false},
		{"no rows", pgx.ErrNoRows, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeLinkerStore{confirmRows: 1, confirmErr: tc.err, pending: map[string]uuid.UUID{"U1": owner}}
			l, rec := hookedLinker(fs, &fakePoster{})
			press(l, ActionLinkConfirm, "U1")
			if !tc.hook {
				rec.none(t)
				return
			}
			rec.next(t).is(t, uuid.Nil, "U1") // the fake's write did not commit, so no owner resolves
		})
	}
}

// ---- Not me.

func TestLinkerRejectCallsLinkChangedWithTheOwnerReadBeforeTheClear(t *testing.T) {
	owner := uuid.New()
	fs := &fakeLinkerStore{clearRows: 1, confirmed: map[string]uuid.UUID{"U1": owner}}
	l, rec := hookedLinker(fs, &fakePoster{})
	press(l, ActionLinkReject, "U1")
	// The fake drops the link on clear, as the table does: an owner read after it would be Nil.
	rec.next(t).is(t, owner, "U1")
	if _, err := fs.GetConfirmedUserBySlackID(context.Background(), pgtype.Text{String: "U1", Valid: true}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("control: the clear must have removed the link, got %v", err)
	}
}

// A link that was never confirmed has no owner a Home row could be keyed to; the id still goes out.
func TestLinkerRejectOfAnUnconfirmedLinkCarriesNoOwner(t *testing.T) {
	fs := &fakeLinkerStore{clearRows: 1, pending: map[string]uuid.UUID{"U1": uuid.New()}}
	l, rec := hookedLinker(fs, &fakePoster{})
	press(l, ActionLinkReject, "U1")
	rec.next(t).is(t, uuid.Nil, "U1")
}

func TestLinkerRejectWithNoRowsDoesNotCallLinkChanged(t *testing.T) {
	fs := &fakeLinkerStore{clearRows: 0, confirmed: map[string]uuid.UUID{"U1": uuid.New()}}
	l, rec := hookedLinker(fs, &fakePoster{})
	press(l, ActionLinkReject, "U1")
	rec.none(t)
}

func TestLinkerRejectErrorCallsLinkChangedUnlessItProvesNothingWasWritten(t *testing.T) {
	owner := uuid.New()
	for _, tc := range []struct {
		name string
		err  error
		hook bool
	}{
		{"lost connection", errors.New("conn reset"), true},
		{"deadline", context.DeadlineExceeded, true},
		{"database error", pgError("57014"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeLinkerStore{clearRows: 1, clearErr: tc.err, confirmed: map[string]uuid.UUID{"U1": owner}}
			l, rec := hookedLinker(fs, &fakePoster{})
			press(l, ActionLinkReject, "U1")
			if !tc.hook {
				rec.none(t)
				return
			}
			rec.next(t).is(t, owner, "U1")
		})
	}
}

// ---- Auto-match.

func autoMatchLinker(users []store.ListUsersForSlackLinkRow, found map[string]string, fs *fakeLinkerStore) (*Linker, *changeRecorder) {
	fs.users = users
	return hookedLinker(fs, &fakePoster{emailToID: found})
}

func TestLinkerAutoMatchCallsLinkChangedWithOldAndNewIDAndTheOwner(t *testing.T) {
	row := linkRow("dev@example.com", "Uold")
	l, rec := autoMatchLinker([]store.ListUsersForSlackLinkRow{row}, map[string]string{"dev@example.com": "Unew"}, &fakeLinkerStore{})
	l.AutoMatch(context.Background())
	rec.next(t).is(t, row.ID, "Uold", "Unew")
}

func TestLinkerAutoMatchFirstLinkCarriesOnlyTheNewID(t *testing.T) {
	row := linkRow("dev@example.com", "") // no previous id
	l, rec := autoMatchLinker([]store.ListUsersForSlackLinkRow{row}, map[string]string{"dev@example.com": "Unew"}, &fakeLinkerStore{})
	l.AutoMatch(context.Background())
	rec.next(t).is(t, row.ID, "Unew")
}

func TestLinkerAutoMatchUnchangedMatchDoesNotCallLinkChanged(t *testing.T) {
	row := linkRow("dev@example.com", "U1")
	l, rec := autoMatchLinker([]store.ListUsersForSlackLinkRow{row}, map[string]string{"dev@example.com": "U1"}, &fakeLinkerStore{})
	l.AutoMatch(context.Background())
	rec.none(t)
}

// blockingPoster holds PostBlocks (the confirmation DM) until gate is closed.
type blockingPoster struct {
	*fakePoster
	entered chan struct{}
	gate    chan struct{}
}

func (p *blockingPoster) PostBlocks(ctx context.Context, ch, ts, fb string, b []slack.Block) (string, error) {
	close(p.entered)
	<-p.gate
	return p.fakePoster.PostBlocks(ctx, ch, ts, fb, b)
}

func (p *blockingPoster) PostThreadBroadcast(ctx context.Context, ch, ts, fb string, b []slack.Block) (string, error) {
	close(p.entered)
	<-p.gate
	return p.fakePoster.PostThreadBroadcast(ctx, ch, ts, fb, b)
}

// The hook fires right after the commit, before the confirmation DM: a slow Slack call never
// delays the Home re-check.
func TestLinkerAutoMatchCallsLinkChangedBeforeTheConfirmationDM(t *testing.T) {
	row := linkRow("dev@example.com", "Uold")
	fs := &fakeLinkerStore{users: []store.ListUsersForSlackLinkRow{row}}
	bp := &blockingPoster{
		fakePoster: &fakePoster{emailToID: map[string]string{"dev@example.com": "Unew"}},
		entered:    make(chan struct{}), gate: make(chan struct{}),
	}
	l := NewLinker(fs, bp, nil)
	rec := newChangeRecorder()
	l.SetOnLinkChanged(rec.fn)
	done := make(chan struct{})
	go func() {
		l.AutoMatch(context.Background())
		close(done)
	}()
	<-bp.entered // AutoMatch is now stuck inside the DM
	rec.next(t).is(t, row.ID, "Uold", "Unew")
	close(bp.gate)
	<-done
}

func TestLinkerAutoMatchWriteErrorCallsLinkChangedUnlessItProvesNothingWasWritten(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		hook bool
	}{
		{"lost connection", errors.New("conn reset"), true},
		{"unique collision with another user", pgError("23505"), false},
		{"override set meanwhile (no row)", pgx.ErrNoRows, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := linkRow("dev@example.com", "Uold")
			fs := &fakeLinkerStore{resolveErr: tc.err}
			l, rec := autoMatchLinker([]store.ListUsersForSlackLinkRow{row}, map[string]string{"dev@example.com": "Unew"}, fs)
			l.AutoMatch(context.Background())
			if !tc.hook {
				rec.none(t)
				return
			}
			rec.next(t).is(t, row.ID, "Uold", "Unew")
		})
	}
}

// ---- The hook's contract.

// With no listener set nothing changes, and no owner read is made for it.
func TestLinkerWithoutAListenerMakesNoOwnerReads(t *testing.T) {
	fs := &fakeLinkerStore{clearRows: 1, confirmRows: 1, confirmed: map[string]uuid.UUID{"U1": uuid.New()}}
	l := NewLinker(fs, &fakePoster{}, nil)
	press(l, ActionLinkReject, "U1")
	press(l, ActionLinkConfirm, "U1")
	if fs.ownerReads != 0 {
		t.Fatalf("%d owner reads with no listener to tell", fs.ownerReads)
	}
}

// A store without the owner read (every fake that predates the hook) still fires the hook, with no
// owner.
func TestLinkerHookFiresWithNoOwnerWhenTheStoreCannotNameOne(t *testing.T) {
	l := NewLinker(storeWithoutOwnerRead{&fakeLinkerStore{clearRows: 1}}, &fakePoster{}, nil)
	rec := newChangeRecorder()
	l.SetOnLinkChanged(rec.fn)
	press(l, ActionLinkReject, "U1")
	rec.next(t).is(t, uuid.Nil, "U1")
}

// storeWithoutOwnerRead hides fakeLinkerStore's GetConfirmedUserBySlackID.
type storeWithoutOwnerRead struct{ f *fakeLinkerStore }

func (s storeWithoutOwnerRead) ListUsersForSlackLink(ctx context.Context) ([]store.ListUsersForSlackLinkRow, error) {
	return s.f.ListUsersForSlackLink(ctx)
}
func (s storeWithoutOwnerRead) SetUserSlackResolvedID(ctx context.Context, a store.SetUserSlackResolvedIDParams) (store.SetUserSlackResolvedIDRow, error) {
	return s.f.SetUserSlackResolvedID(ctx, a)
}
func (s storeWithoutOwnerRead) ConfirmUserSlackLink(ctx context.Context, id pgtype.Text) (int64, error) {
	return s.f.ConfirmUserSlackLink(ctx, id)
}
func (s storeWithoutOwnerRead) ClearUserSlackLink(ctx context.Context, id pgtype.Text) (int64, error) {
	return s.f.ClearUserSlackLink(ctx, id)
}

// An owner read that fails does not stop the hook: the ids alone still say what to re-check.
func TestLinkerHookFiresWithNoOwnerWhenTheOwnerReadFails(t *testing.T) {
	fs := &fakeLinkerStore{clearRows: 1, ownerErr: errors.New("db down"), confirmed: map[string]uuid.UUID{"U1": uuid.New()}}
	l, rec := hookedLinker(fs, &fakePoster{})
	press(l, ActionLinkReject, "U1")
	rec.next(t).is(t, uuid.Nil, "U1")
	if len(fs.clearedIDs) != 1 {
		t.Fatalf("the clear must still happen: %v", fs.clearedIDs)
	}
}

// The listener runs off the write's goroutine: one that blocks does not hold up the link write or
// the DM edit, and one that panics does not take the process down.
func TestLinkerHookIsNonBlocking(t *testing.T) {
	fs := &fakeLinkerStore{clearRows: 1, confirmed: map[string]uuid.UUID{"U1": uuid.New()}}
	fp := &fakePoster{}
	l := NewLinker(fs, fp, nil)
	release := make(chan struct{})
	l.SetOnLinkChanged(func([]string, uuid.UUID) { <-release })
	done := make(chan struct{})
	go func() {
		press(l, ActionLinkReject, "U1")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a blocked listener held up the link write")
	}
	close(release)
	if len(fp.updates) != 1 {
		t.Fatalf("the DM edit after the hook must still happen: %+v", fp.updates)
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestLinkerHookPanicIsContainedAndLogged(t *testing.T) {
	logs := &syncBuffer{}
	fs := &fakeLinkerStore{clearRows: 1}
	l := NewLinker(fs, &fakePoster{}, slog.New(slog.NewTextHandler(logs, nil)))
	l.SetOnLinkChanged(func([]string, uuid.UUID) { panic("listener bug") })
	press(l, ActionLinkReject, "U1")
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "panicked") {
		if time.Now().After(deadline) {
			t.Fatalf("the listener panic was not contained and logged: %q", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
