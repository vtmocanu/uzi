package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Compile-time checks that the types main.go passes at each Slack App Home seam still fit: a
// *Replier and a *HomePublisher go into EventHandlers, the publisher's LinkChanged method value is
// the callback both link-change registrations take, and the settings accessor and the delivery
// verifier's Reset match the publisher's config. They check types only: nothing here reads or runs
// main.go. That main.go makes those calls, with those values and in that order, is pinned from its
// source in slack_home_main_wiring_test.go.
var (
	_ slacksvc.MessageHandler    = slacksvc.EventHandlers{Messages: (*slacksvc.Replier)(nil), Home: (*slacksvc.HomePublisher)(nil)}
	_ slacksvc.HomeOpenedHandler = (*slacksvc.HomePublisher)(nil)
	// Both link-change registrations take the publisher's LinkChanged method value as is: the
	// linker's SetOnLinkChanged and the handler's SetSlackLinkChangedHook.
	_ slacksvc.LinkChangedFunc  = (*slacksvc.HomePublisher)(nil).LinkChanged
	_ func([]string, uuid.UUID) = (*slacksvc.HomePublisher)(nil).LinkChanged
	_ func()                    = (*slacksvc.DeliveryVerifier)(nil).Reset
	// HomePublisherConfig.BaseURL takes settingsCache.PublicBaseURL unchanged.
	_ func(context.Context) (string, error) = (*settings.Cache)(nil).PublicBaseURL
)

// homeCalls is the shared record of what a Home read did and in what order.
type homeCalls struct {
	order   []string
	viewers []store.User
}

type fakeHomeUsers struct {
	calls *homeCalls
	user  store.User
	err   error
}

func (f fakeHomeUsers) GetUserByID(_ context.Context, id uuid.UUID) (store.User, error) {
	f.calls.order = append(f.calls.order, "user")
	if f.err != nil {
		return store.User{}, f.err
	}
	u := f.user
	u.ID = id
	return u, nil
}

type fakeHomeReader struct {
	calls     *homeCalls
	decisions []apitypes.RunListItemDTO
	more      bool
	runs      []apitypes.RunListItemDTO
	usage     apitypes.SelfUsageDTO
	// failAt names the read that fails: "decisions", "runs" or "usage".
	failAt string
	err    error
}

func (f fakeHomeReader) read(name string, viewer store.User) error {
	f.calls.order = append(f.calls.order, name)
	f.calls.viewers = append(f.calls.viewers, viewer)
	if f.failAt == name {
		return f.err
	}
	return nil
}

func (f fakeHomeReader) OpenDecisionsForViewer(_ context.Context, v store.User) ([]apitypes.RunListItemDTO, bool, error) {
	if err := f.read("decisions", v); err != nil {
		return nil, false, err
	}
	return f.decisions, f.more, nil
}

func (f fakeHomeReader) RunListForViewer(_ context.Context, v store.User) ([]apitypes.RunListItemDTO, error) {
	if err := f.read("runs", v); err != nil {
		return nil, err
	}
	return f.runs, nil
}

func (f fakeHomeReader) SelfUsageForViewer(_ context.Context, v store.User) (apitypes.SelfUsageDTO, error) {
	if err := f.read("usage", v); err != nil {
		return apitypes.SelfUsageDTO{}, err
	}
	return f.usage, nil
}

// newTestHomeSource is a source over a fake user store and clock. The clock logs its reading into
// the same record as the reads, so a test can see when ReadAt was taken.
func newTestHomeSource(calls *homeCalls, user store.User, at time.Time) (*slackHomeSource, fakeHomeUsers) {
	users := fakeHomeUsers{calls: calls, user: user}
	src := newSlackHomeSource(users)
	src.now = func() time.Time {
		calls.order = append(calls.order, "clock")
		return at
	}
	return src, users
}

func activeUser(admin bool) store.User {
	return store.User{Email: "owner@example.com", IsActive: true, IsAdmin: admin}
}

func runItem(id, status string) apitypes.RunListItemDTO {
	return apitypes.RunListItemDTO{RunDTO: apitypes.RunDTO{ID: id, Status: status}}
}

// A Home read before the handler is bound is an error, and reads nothing: never an empty Home.
func TestSlackHomeSourceBeforeHandlerErrors(t *testing.T) {
	calls := &homeCalls{}
	src, _ := newTestHomeSource(calls, activeUser(false), time.Now())

	data, err := src.Home(context.Background(), uuid.New())
	if !errors.Is(err, errSlackHomeNoHandler) {
		t.Fatalf("Home before SetHandler err = %v, want errSlackHomeNoHandler", err)
	}
	if len(data.Runs) != 0 || len(data.Decisions) != 0 || !data.ReadAt.IsZero() {
		t.Errorf("an unwired source returned data: %+v", data)
	}
	if len(calls.order) != 0 {
		t.Errorf("an unwired source touched the store or a reader: %v", calls.order)
	}
}

// An inactive owner fails closed: an error, no data, and no run read made for that account.
func TestSlackHomeSourceInactiveOwnerFailsClosed(t *testing.T) {
	calls := &homeCalls{}
	owner := activeUser(false)
	owner.IsActive = false
	src, _ := newTestHomeSource(calls, owner, time.Now())
	src.SetHandler(fakeHomeReader{calls: calls, runs: []apitypes.RunListItemDTO{runItem("r1", "running")}})

	data, err := src.Home(context.Background(), uuid.New())
	if !errors.Is(err, errSlackHomeOwnerInactive) {
		t.Fatalf("Home for an inactive owner err = %v, want errSlackHomeOwnerInactive", err)
	}
	if len(data.Runs) != 0 || len(data.Decisions) != 0 {
		t.Errorf("an inactive owner's Home carried data: %+v", data)
	}
	if len(calls.viewers) != 0 {
		t.Errorf("run data was read for an inactive owner: %v", calls.order)
	}
}

// A user that cannot be loaded (deleted, store down) is an error carrying the cause.
func TestSlackHomeSourceOwnerLoadErrorIsReturned(t *testing.T) {
	calls := &homeCalls{}
	src, users := newTestHomeSource(calls, activeUser(false), time.Now())
	boom := errors.New("no such user")
	users.err = boom
	src.users = users
	src.SetHandler(fakeHomeReader{calls: calls})

	if _, err := src.Home(context.Background(), uuid.New()); !errors.Is(err, boom) {
		t.Fatalf("Home err = %v, want the load error wrapped", err)
	}
	if len(calls.viewers) != 0 {
		t.Errorf("run data was read for an owner that did not load: %v", calls.order)
	}
}

// The viewer every read gets is the owner, never widened: an admin owner is read as a non-admin,
// on all three reads, and keeps the owner's id.
func TestSlackHomeSourceReadsAsNonAdminOwner(t *testing.T) {
	calls := &homeCalls{}
	src, _ := newTestHomeSource(calls, activeUser(true), time.Now())
	src.SetHandler(fakeHomeReader{calls: calls})
	owner := uuid.New()

	if _, err := src.Home(context.Background(), owner); err != nil {
		t.Fatalf("Home err = %v", err)
	}
	if len(calls.viewers) != 3 {
		t.Fatalf("reads = %v, want the decisions, runs and usage reads", calls.order)
	}
	for i, v := range calls.viewers {
		if v.IsAdmin {
			t.Errorf("read %d (%s) ran with an admin viewer", i, calls.order[i+2])
		}
		if v.ID != owner {
			t.Errorf("read %d (%s) viewer id = %v, want the owner %v", i, calls.order[i+2], v.ID, owner)
		}
	}
}

// A good read fills every field of HomeData from its own read, and ReadAt is taken before any of
// the three reads.
func TestSlackHomeSourceFillsHomeData(t *testing.T) {
	calls := &homeCalls{}
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	src, _ := newTestHomeSource(calls, activeUser(false), at)
	reader := fakeHomeReader{
		calls:     calls,
		decisions: []apitypes.RunListItemDTO{runItem("d1", "awaiting_approval")},
		more:      true,
		runs:      []apitypes.RunListItemDTO{runItem("r1", "running"), runItem("r2", "completed")},
		usage:     apitypes.SelfUsageDTO{Last7Days: apitypes.UsageDTO{InputTokens: 4242}},
	}
	src.SetHandler(reader)

	data, err := src.Home(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("Home err = %v", err)
	}
	if len(data.Decisions) != 1 || data.Decisions[0].ID != "d1" || !data.MoreDecisions {
		t.Errorf("decisions = %+v more=%v, want [d1] and more", data.Decisions, data.MoreDecisions)
	}
	if len(data.Runs) != 2 || data.Runs[0].ID != "r1" || data.Runs[1].ID != "r2" {
		t.Errorf("runs = %+v, want [r1 r2] in the list's order", data.Runs)
	}
	if data.Usage.Last7Days.InputTokens != 4242 {
		t.Errorf("usage = %+v, want the self usage read", data.Usage)
	}
	if !data.ReadAt.Equal(at) {
		t.Errorf("ReadAt = %v, want the clock reading %v", data.ReadAt, at)
	}
	// The clock is read after the owner loads and before the first of the three reads.
	if len(calls.order) < 3 || calls.order[0] != "user" || calls.order[1] != "clock" {
		t.Errorf("order = %v, want the owner load, then the clock, then the reads", calls.order)
	}
}

// Any one failing read fails the whole Home: no partial data, and the cause is kept. A partial
// Home would show a section as empty that is really unread.
func TestSlackHomeSourceReadFailureReturnsNoData(t *testing.T) {
	for _, failAt := range []string{"decisions", "runs", "usage"} {
		t.Run(failAt, func(t *testing.T) {
			calls := &homeCalls{}
			src, _ := newTestHomeSource(calls, activeUser(false), time.Now())
			boom := errors.New("read failed: " + failAt)
			src.SetHandler(fakeHomeReader{
				calls:     calls,
				decisions: []apitypes.RunListItemDTO{runItem("d1", "awaiting_input")},
				runs:      []apitypes.RunListItemDTO{runItem("r1", "running")},
				failAt:    failAt,
				err:       boom,
			})

			data, err := src.Home(context.Background(), uuid.New())
			if !errors.Is(err, boom) {
				t.Fatalf("Home err = %v, want the %s read's error wrapped", err, failAt)
			}
			if len(data.Decisions) != 0 || len(data.Runs) != 0 || !data.ReadAt.IsZero() {
				t.Errorf("a failed %s read still returned data: %+v", failAt, data)
			}
		})
	}
}

// The publisher builds from the values main.go builds it from: the production poster and the one
// budget it draws on, the Home source, the settings base-URL accessor and the delivery verifier (its
// Reset, and itself as the thread links' verifier). NewHomePublisher refuses a poster that lacks the Home calls, so a construction that
// returned an error here is the boot failure main.go turns into a returned error.
func TestSlackHomePublisherBuildsFromProductionWiring(t *testing.T) {
	budget := slacksvc.NewSlackBudget()
	token := func(context.Context) (string, error) { return "xoxb-test", nil }
	poster := slacksvc.NewPoster(token, &http.Client{Timeout: time.Second}, budget)
	// store.New(nil) is enough: construction reads nothing from the store.
	q := store.New(nil)
	delivery := slacksvc.NewDeliveryVerifier(q, poster, slog.Default())
	src := newSlackHomeSource(q)

	pub, err := slacksvc.NewHomePublisher(slacksvc.HomePublisherConfig{
		Store:         q,
		Source:        src,
		Poster:        poster,
		Budget:        budget,
		BaseURL:       func(context.Context) (string, error) { return "https://uzi.example", nil },
		HTTPTimeout:   time.Second,
		ResetDelivery: delivery.Reset,
		Verifier:      delivery,
		Logger:        slog.Default(),
	})
	if err != nil {
		t.Fatalf("NewHomePublisher over the production poster: %v", err)
	}
	if pub == nil {
		t.Fatal("NewHomePublisher returned a nil publisher")
	}
}

// Wrapping the replier in EventHandlers must not change what a thread reply does: the message
// reaches the Messages handler, and a nil Home leaves the message path intact too. The publisher
// here gets the one budget its poster draws on, which is what NewHomePublisher's contract asks for;
// that main.go does the same is pinned in slack_home_main_wiring_test.go.
func TestSlackEventHandlersKeepMessagesWired(t *testing.T) {
	var got []slacksvc.MessageReply
	rec := recordingMessages{got: &got}
	budget := slacksvc.NewSlackBudget()
	pub, err := slacksvc.NewHomePublisher(slacksvc.HomePublisherConfig{
		Store:  store.New(nil),
		Source: newSlackHomeSource(store.New(nil)),
		Poster: slacksvc.NewPoster(func(context.Context) (string, error) { return "xoxb-test", nil }, &http.Client{}, budget),
		Budget: budget,
	})
	if err != nil {
		t.Fatalf("NewHomePublisher: %v", err)
	}

	for name, h := range map[string]slacksvc.MessageHandler{
		"with Home":    slacksvc.EventHandlers{Messages: rec, Home: pub},
		"without Home": slacksvc.EventHandlers{Messages: rec},
	} {
		got = nil
		h.HandleMessage(context.Background(), slacksvc.MessageReply{SlackUserID: "U1", Text: name})
		if len(got) != 1 || got[0].Text != name {
			t.Errorf("%s: messages reaching the replier = %+v, want exactly the one sent", name, got)
		}
	}
}

type recordingMessages struct{ got *[]slacksvc.MessageReply }

func (r recordingMessages) HandleMessage(_ context.Context, m slacksvc.MessageReply) {
	*r.got = append(*r.got, m)
}
