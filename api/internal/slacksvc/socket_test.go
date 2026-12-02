package slacksvc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

// The regression that shipped (specs/ai.md §167): acking hello — whose Request
// is non-nil but EnvelopeID empty — sends `{"envelope_id":""}`, after which
// Slack drops the socket ~10s later and every inbound event is lost. ackable is
// the single predicate every ack site goes through; hello-shaped envelopes must
// be false, genuine app envelopes true.
func TestAckable(t *testing.T) {
	for name, tc := range map[string]struct {
		evt  socketmode.Event
		want bool
	}{
		"hello: request without envelope id": {
			evt:  socketmode.Event{Type: socketmode.EventTypeHello, Request: &socketmode.Request{Type: "hello"}},
			want: false,
		},
		"internal event: no request at all": {
			evt:  socketmode.Event{Type: socketmode.EventTypeConnected},
			want: false,
		},
		"events_api envelope": {
			evt:  socketmode.Event{Type: socketmode.EventTypeEventsAPI, Request: &socketmode.Request{Type: "events_api", EnvelopeID: "env-1"}},
			want: true,
		},
		"interactive envelope": {
			evt:  socketmode.Event{Type: socketmode.EventTypeInteractive, Request: &socketmode.Request{Type: "interactive", EnvelopeID: "env-2"}},
			want: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ackable(tc.evt); got != tc.want {
				t.Errorf("ackable() = %v, want %v", got, tc.want)
			}
		})
	}
}

// recordingInbound captures the BlockActions routeInteractive dispatches.
type recordingInbound struct{ actions []BlockAction }

func (r *recordingInbound) HandleBlockAction(_ context.Context, a BlockAction) {
	r.actions = append(r.actions, a)
}

// recordingMessages captures the MessageReplies routeMessage dispatches.
type recordingMessages struct{ msgs []MessageReply }

func (r *recordingMessages) HandleMessage(_ context.Context, m MessageReply) {
	r.msgs = append(r.msgs, m)
}

func imEvent(ev *slackevents.MessageEvent) slackevents.EventsAPIEvent {
	return slackevents.EventsAPIEvent{
		Type:       slackevents.CallbackEvent,
		InnerEvent: slackevents.EventsAPIInnerEvent{Type: "message", Data: ev},
	}
}

// The security-load-bearing property: the actor is the Slack-authenticated
// envelope user (callback.User.ID), NEVER a value read from a payload blob. This
// test forces the two apart and asserts the authenticated id wins.
func TestRouteInteractiveUsesAuthenticatedUser(t *testing.T) {
	cb := slack.InteractionCallback{
		Type: slack.InteractionTypeBlockActions,
		User: slack.User{ID: "Uauth"},
	}
	cb.Container.ChannelID = "D1"
	cb.Container.MessageTs = "ts1"
	cb.ActionCallback.BlockActions = []*slack.BlockAction{
		{ActionID: ActionLinkConfirm, Value: "Uforged"}, // a spoofed id in the value blob
	}

	rec := &recordingInbound{}
	routeInteractive(context.Background(), rec, cb)

	if len(rec.actions) != 1 {
		t.Fatalf("want one routed action, got %d", len(rec.actions))
	}
	a := rec.actions[0]
	if a.SlackUserID != "Uauth" {
		t.Errorf("actor = %q, want the authenticated envelope id Uauth (never the value blob)", a.SlackUserID)
	}
	if a.ActionID != ActionLinkConfirm || a.ChannelID != "D1" || a.MessageTS != "ts1" {
		t.Errorf("routed action mismapped: %+v", a)
	}
}

func TestRouteInteractiveIgnoresNonBlockActions(t *testing.T) {
	cb := slack.InteractionCallback{Type: slack.InteractionTypeShortcut, User: slack.User{ID: "Uauth"}}
	rec := &recordingInbound{}
	routeInteractive(context.Background(), rec, cb)
	if len(rec.actions) != 0 {
		t.Fatalf("non-block-actions callback must not route: %+v", rec.actions)
	}
}

// A genuine user thread reply in a DM routes with the authenticated author id and
// the thread/reply timestamps the replier needs.
func TestRouteMessageRoutesUserThreadReply(t *testing.T) {
	rec := &recordingMessages{}
	routeMessage(context.Background(), rec, imEvent(&slackevents.MessageEvent{
		User: "Uauth", Text: "use pgx", ThreadTimeStamp: "root1", TimeStamp: "reply1",
		Channel: "D1", ChannelType: "im",
	}))
	if len(rec.msgs) != 1 {
		t.Fatalf("want one routed reply, got %d", len(rec.msgs))
	}
	m := rec.msgs[0]
	if m.SlackUserID != "Uauth" || m.ThreadTS != "root1" || m.MessageTS != "reply1" || m.ChannelID != "D1" || m.Text != "use pgx" {
		t.Fatalf("reply mismapped: %+v", m)
	}
}

// Everything that is not a plain user message in a DM is dropped: the bot's own
// posts, edits/deletes (subtypes), non-DM channels, empty text, empty author. A
// top-level DM (no thread_ts) is NO LONGER dropped (PRD #191 M2 — it opens a chat);
// see TestRouteMessageRoutesTopLevelDM.
func TestRouteMessageIgnoresNonReplies(t *testing.T) {
	cases := map[string]*slackevents.MessageEvent{
		"subtype edit": {User: "U", Text: "x", ChannelType: "im", ThreadTimeStamp: "r", SubType: "message_changed", TimeStamp: "t"},
		"bot message":  {BotID: "B1", Text: "x", ChannelType: "im", ThreadTimeStamp: "r", TimeStamp: "t"},
		"not a dm":     {User: "U", Text: "x", ChannelType: "channel", ThreadTimeStamp: "r", TimeStamp: "t"},
		"empty text":   {User: "U", Text: "   ", ChannelType: "im", ThreadTimeStamp: "r", TimeStamp: "t"},
		"empty author": {User: "", Text: "x", ChannelType: "im", ThreadTimeStamp: "r", TimeStamp: "t"},
	}
	for name, ev := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &recordingMessages{}
			routeMessage(context.Background(), rec, imEvent(ev))
			if len(rec.msgs) != 0 {
				t.Fatalf("%s must not route: %+v", name, rec.msgs)
			}
		})
	}
}

// A top-level DM (no thread_ts) now routes with an EMPTY ThreadTS, which HandleMessage
// reads as "open a new chat" (PRD #191 M2). MessageTS is the user's message ts — the
// ts the chat anchor stores as root_ts.
func TestRouteMessageRoutesTopLevelDM(t *testing.T) {
	rec := &recordingMessages{}
	routeMessage(context.Background(), rec, imEvent(&slackevents.MessageEvent{
		User: "Uauth", Text: "what's running?", TimeStamp: "open1",
		Channel: "D1", ChannelType: "im",
	}))
	if len(rec.msgs) != 1 {
		t.Fatalf("want one routed top-level DM, got %d", len(rec.msgs))
	}
	m := rec.msgs[0]
	if m.ThreadTS != "" || m.MessageTS != "open1" || m.SlackUserID != "Uauth" || m.Text != "what's running?" {
		t.Fatalf("top-level DM mismapped: %+v", m)
	}
}

// ---- app_home_opened routing (PRD #4848).

type homeOpen struct {
	user, hash, origin string
	at                 time.Time
}

// recordingHome captures the OpenedBy calls routeHomeOpened dispatches.
type recordingHome struct{ opens []homeOpen }

func (r *recordingHome) OpenedBy(user, hash, origin string, at time.Time) {
	r.opens = append(r.opens, homeOpen{user, hash, origin, at})
}

var grid = slack.EventAuthorization{EnterpriseID: "E1", TeamID: "T1", UserID: "UBOT", IsBot: true}

// homeEvent is an app_home_opened Events API event as slack-go's parser delivers it: the callback
// as Data, the typed inner event, one authorization unless auths says otherwise.
func homeEvent(ev *slackevents.AppHomeOpenedEvent, appID string, auths ...slack.EventAuthorization) slackevents.EventsAPIEvent {
	return slackevents.EventsAPIEvent{
		Type:       slackevents.CallbackEvent,
		Data:       &slackevents.EventsAPICallbackEvent{APIAppID: appID, Authorizations: auths},
		InnerEvent: slackevents.EventsAPIInnerEvent{Type: "app_home_opened", Data: ev},
	}
}

func openedHome(user string) *slackevents.AppHomeOpenedEvent {
	return &slackevents.AppHomeOpenedEvent{Type: "app_home_opened", User: user, Tab: "home", Channel: "D1"}
}

func TestEventHandlersImplementMessageHandlerByDelegating(t *testing.T) {
	rec := &recordingMessages{}
	var mh MessageHandler = EventHandlers{Messages: rec}
	mh.HandleMessage(context.Background(), MessageReply{Text: "hi"})
	if len(rec.msgs) != 1 || rec.msgs[0].Text != "hi" {
		t.Fatalf("not delegated: %+v", rec.msgs)
	}
	mh = EventHandlers{} // no Messages: a no-op, not a panic
	mh.HandleMessage(context.Background(), MessageReply{Text: "hi"})
}

// msgs nil with home set: the Home handler is still reached, which is the case where uzi has the
// Home surface but no message replier.
func TestRouteEventsAPIHomeOpenedWithNoMessageHandler(t *testing.T) {
	home := &recordingHome{}
	before := time.Now()
	routeEventsAPI(context.Background(), EventHandlers{Home: home}, homeEvent(openedHome("U123"), "A1", grid))
	after := time.Now()
	if len(home.opens) != 1 {
		t.Fatalf("want one OpenedBy, got %+v", home.opens)
	}
	o := home.opens[0]
	if o.user != "U123" || o.hash != "" || o.origin != "E1|T1|A1" {
		t.Fatalf("OpenedBy = %+v, want U123, no hash, origin E1|T1|A1", o)
	}
	if o.at.Before(before) || o.at.After(after) {
		t.Fatalf("arrivedAt %v is not the receive time (between %v and %v)", o.at, before, after)
	}
}

// msgs set with home nil: messages route as before, and a home event is simply not consumed.
func TestRouteEventsAPIMessagesWithNoHomeHandler(t *testing.T) {
	rec := &recordingMessages{}
	h := EventHandlers{Messages: rec}
	routeEventsAPI(context.Background(), h, imEvent(&slackevents.MessageEvent{
		User: "Uauth", Text: "hello", TimeStamp: "t1", Channel: "D1", ChannelType: "im",
	}))
	if len(rec.msgs) != 1 || rec.msgs[0].Text != "hello" {
		t.Fatalf("the message must still route: %+v", rec.msgs)
	}
	routeEventsAPI(context.Background(), h, homeEvent(openedHome("U123"), "A1", grid)) // no panic
	if len(rec.msgs) != 1 {
		t.Fatalf("a home event produced a message: %+v", rec.msgs)
	}
}

// A MessageHandler that is not an EventHandlers has no Home handler to reach: the production Replier
// passed on its own, and the existing recording fakes.
func TestRouteEventsAPIPlainMessageHandlerHasNoHomeRoute(t *testing.T) {
	rec := &recordingMessages{}
	routeEventsAPI(context.Background(), rec, homeEvent(openedHome("U123"), "A1", grid))
	routeEventsAPI(context.Background(), rec, imEvent(&slackevents.MessageEvent{
		User: "U1", Text: "x", TimeStamp: "t", Channel: "D1", ChannelType: "im",
	}))
	if len(rec.msgs) != 1 {
		t.Fatalf("want exactly the one message, got %+v", rec.msgs)
	}
	routeEventsAPI(context.Background(), nil, homeEvent(openedHome("U123"), "A1", grid)) // nil: routes nothing
}

// Each route acts on its own event type only.
func TestRouteEventsAPIEachEventReachesOnlyItsConsumer(t *testing.T) {
	rec, home := &recordingMessages{}, &recordingHome{}
	h := EventHandlers{Messages: rec, Home: home}
	routeEventsAPI(context.Background(), h, imEvent(&slackevents.MessageEvent{
		User: "U1", Text: "x", TimeStamp: "t", Channel: "D1", ChannelType: "im",
	}))
	if len(rec.msgs) != 1 || len(home.opens) != 0 {
		t.Fatalf("a message reached home: msgs=%d opens=%d", len(rec.msgs), len(home.opens))
	}
	routeEventsAPI(context.Background(), h, homeEvent(openedHome("U1"), "A1", grid))
	if len(rec.msgs) != 1 || len(home.opens) != 1 {
		t.Fatalf("a home open reached messages: msgs=%d opens=%d", len(rec.msgs), len(home.opens))
	}
}

func TestRouteHomeOpenedViewHash(t *testing.T) {
	for name, tc := range map[string]struct {
		view *slack.View
		want string
	}{
		"view omitted (nil pointer)": {nil, ""},
		"view without a hash":        {&slack.View{ID: "V1"}, ""},
		"view with a hash":           {&slack.View{ID: "V1", Hash: "123.abc"}, "123.abc"},
	} {
		t.Run(name, func(t *testing.T) {
			ev := openedHome("U1")
			ev.View = tc.view
			home := &recordingHome{}
			routeHomeOpened(home, homeEvent(ev, "A1", grid), time.Unix(5, 0))
			if len(home.opens) != 1 || home.opens[0].hash != tc.want {
				t.Fatalf("opens = %+v, want hash %q", home.opens, tc.want)
			}
			if !home.opens[0].at.Equal(time.Unix(5, 0)) {
				t.Fatalf("arrivedAt = %v, want the one passed in", home.opens[0].at)
			}
		})
	}
}

func TestRouteHomeOpenedDropsAnythingButOneAuthorizationAndTheHomeTab(t *testing.T) {
	two := []slack.EventAuthorization{grid, {EnterpriseID: "E2", TeamID: "T2"}}
	for name, e := range map[string]slackevents.EventsAPIEvent{
		"no authorization":   homeEvent(openedHome("U1"), "A1"),
		"two authorizations": homeEvent(openedHome("U1"), "A1", two...),
		"messages tab":       homeEvent(&slackevents.AppHomeOpenedEvent{User: "U1", Tab: "messages"}, "A1", grid),
		"empty tab":          homeEvent(&slackevents.AppHomeOpenedEvent{User: "U1"}, "A1", grid),
		"not a callback": {
			Type: slackevents.URLVerification, Data: &slackevents.EventsAPICallbackEvent{APIAppID: "A1", Authorizations: []slack.EventAuthorization{grid}},
			InnerEvent: slackevents.EventsAPIInnerEvent{Type: "app_home_opened", Data: openedHome("U1")},
		},
		"callback data is a value, not the parsed pointer": {
			Type: slackevents.CallbackEvent, Data: slackevents.EventsAPICallbackEvent{APIAppID: "A1", Authorizations: []slack.EventAuthorization{grid}},
			InnerEvent: slackevents.EventsAPIInnerEvent{Type: "app_home_opened", Data: openedHome("U1")},
		},
		"no callback data": {
			Type: slackevents.CallbackEvent, InnerEvent: slackevents.EventsAPIInnerEvent{Type: "app_home_opened", Data: openedHome("U1")},
		},
		"inner event is another type": {
			Type: slackevents.CallbackEvent, Data: &slackevents.EventsAPICallbackEvent{APIAppID: "A1", Authorizations: []slack.EventAuthorization{grid}},
			InnerEvent: slackevents.EventsAPIInnerEvent{Type: "message", Data: &slackevents.MessageEvent{User: "U1"}},
		},
		"inner event is a nil home event": {
			Type: slackevents.CallbackEvent, Data: &slackevents.EventsAPICallbackEvent{APIAppID: "A1", Authorizations: []slack.EventAuthorization{grid}},
			InnerEvent: slackevents.EventsAPIInnerEvent{Type: "app_home_opened", Data: (*slackevents.AppHomeOpenedEvent)(nil)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := &recordingHome{}
			routeHomeOpened(home, e, time.Now())
			if len(home.opens) != 0 {
				t.Fatalf("must drop: %+v", home.opens)
			}
		})
	}
}

func TestRouteHomeOpenedDropsABadUserShape(t *testing.T) {
	for name, user := range map[string]string{
		"empty":          "",
		"lowercase":      "u123",
		"separator":      "U1|U2",
		"space":          "U 1",
		"trailing nl":    "U1\n",
		"mention syntax": "<@U1>",
		"too long":       "U" + strings.Repeat("1", 32),
	} {
		t.Run(name, func(t *testing.T) {
			home := &recordingHome{}
			routeHomeOpened(home, homeEvent(openedHome(user), "A1", grid), time.Now())
			if len(home.opens) != 0 {
				t.Fatalf("user %q must be dropped: %+v", user, home.opens)
			}
		})
	}
	// The boundaries that must pass: one character and the maximum length, digits allowed.
	for _, user := range []string{"U", "1", "W012345678", "U" + strings.Repeat("A", 31)} {
		home := &recordingHome{}
		routeHomeOpened(home, homeEvent(openedHome(user), "A1", grid), time.Now())
		if len(home.opens) != 1 || home.opens[0].user != user {
			t.Fatalf("user %q must route: %+v", user, home.opens)
		}
	}
}

func TestRouteHomeOpenedOriginPartsAreValidated(t *testing.T) {
	long := strings.Repeat("A", 33)
	for name, tc := range map[string]struct {
		auth  slack.EventAuthorization
		appID string
	}{
		"empty team":              {slack.EventAuthorization{EnterpriseID: "E1"}, "A1"},
		"empty app":               {slack.EventAuthorization{EnterpriseID: "E1", TeamID: "T1"}, ""},
		"lowercase enterprise":    {slack.EventAuthorization{EnterpriseID: "e1", TeamID: "T1"}, "A1"},
		"lowercase team":          {slack.EventAuthorization{TeamID: "t1"}, "A1"},
		"lowercase app":           {slack.EventAuthorization{TeamID: "T1"}, "a1"},
		"separator in enterprise": {slack.EventAuthorization{EnterpriseID: "E|1", TeamID: "T1"}, "A1"},
		"separator in team":       {slack.EventAuthorization{TeamID: "T1|X"}, "A1"},
		"separator in app":        {slack.EventAuthorization{TeamID: "T1"}, "A|1"},
		"enterprise too long":     {slack.EventAuthorization{EnterpriseID: long, TeamID: "T1"}, "A1"},
		"team too long":           {slack.EventAuthorization{TeamID: long}, "A1"},
		"app too long":            {slack.EventAuthorization{TeamID: "T1"}, long},
		"whitespace":              {slack.EventAuthorization{TeamID: "T1 "}, "A1"},
	} {
		t.Run(name, func(t *testing.T) {
			home := &recordingHome{}
			routeHomeOpened(home, homeEvent(openedHome("U1"), tc.appID, tc.auth), time.Now())
			if len(home.opens) != 0 {
				t.Fatalf("must drop: %+v", home.opens)
			}
		})
	}
	// Off Enterprise Grid the enterprise id is empty, and the origin keeps the empty first part.
	home := &recordingHome{}
	routeHomeOpened(home, homeEvent(openedHome("U1"), "A1", slack.EventAuthorization{TeamID: "T1"}), time.Now())
	if len(home.opens) != 1 || home.opens[0].origin != "|T1|A1" {
		t.Fatalf("a single-workspace origin must be |T1|A1: %+v", home.opens)
	}
	// The origin comes from the authorization and the callback app id, not from the callback's own
	// team and enterprise fields.
	ev := homeEvent(openedHome("U1"), "A1", grid)
	cb := ev.Data.(*slackevents.EventsAPICallbackEvent)
	cb.TeamID, cb.EnterpriseID = "TOTHER", "EOTHER"
	home = &recordingHome{}
	routeHomeOpened(home, ev, time.Now())
	if len(home.opens) != 1 || home.opens[0].origin != "E1|T1|A1" {
		t.Fatalf("origin must come from the authorization: %+v", home.opens)
	}
}

// The real parser's output, not a hand-built struct: slack-go delivers the outer callback as
// Data, with its authorizations, and the typed inner event. A payload with no "view" key at all
// is the first-open shape.
func TestRouteHomeOpenedThroughSlackGoParser(t *testing.T) {
	payload := func(inner string, auths string) []byte {
		return []byte(`{"token":"t","team_id":"T1","api_app_id":"A1","type":"event_callback",` +
			`"event_id":"Ev1","event_time":1700000000,"authorizations":` + auths + `,"event":` + inner + `}`)
	}
	oneAuth := `[{"enterprise_id":"E1","team_id":"T1","user_id":"UBOT","is_bot":true,"is_enterprise_install":false}]`
	for name, tc := range map[string]struct {
		inner, auths string
		wantOpens    int
		wantHash     string
		wantOrigin   string
	}{
		"no view key": {
			`{"type":"app_home_opened","user":"U123","channel":"D1","tab":"home","event_ts":"1.2"}`,
			oneAuth, 1, "", "E1|T1|A1",
		},
		"view with hash": {
			`{"type":"app_home_opened","user":"U123","channel":"D1","tab":"home","event_ts":"1.2","view":{"id":"V1","type":"home","hash":"1700.deadbeef"}}`,
			oneAuth, 1, "1700.deadbeef", "E1|T1|A1",
		},
		"non-grid install": {
			`{"type":"app_home_opened","user":"U123","tab":"home"}`,
			`[{"enterprise_id":null,"team_id":"T1","is_bot":true}]`, 1, "", "|T1|A1",
		},
		"messages tab": {
			`{"type":"app_home_opened","user":"U123","tab":"messages"}`, oneAuth, 0, "", "",
		},
		"two authorizations": {
			`{"type":"app_home_opened","user":"U123","tab":"home"}`,
			`[{"team_id":"T1"},{"team_id":"T2"}]`, 0, "", "",
		},
		"no authorizations field": {
			`{"type":"app_home_opened","user":"U123","tab":"home"}`, `null`, 0, "", "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, err := slackevents.ParseEvent(json.RawMessage(payload(tc.inner, tc.auths)), slackevents.OptionNoVerifyToken())
			if err != nil {
				t.Fatalf("slack-go refused the envelope: %v", err)
			}
			if _, ok := e.Data.(*slackevents.EventsAPICallbackEvent); !ok {
				t.Fatalf("parsed Data is %T, want *EventsAPICallbackEvent", e.Data)
			}
			home := &recordingHome{}
			routeEventsAPI(context.Background(), EventHandlers{Home: home}, e)
			if len(home.opens) != tc.wantOpens {
				t.Fatalf("opens = %+v, want %d", home.opens, tc.wantOpens)
			}
			if tc.wantOpens == 1 {
				o := home.opens[0]
				if o.user != "U123" || o.hash != tc.wantHash || o.origin != tc.wantOrigin {
					t.Fatalf("OpenedBy = %+v, want U123 / %q / %q", o, tc.wantHash, tc.wantOrigin)
				}
			}
		})
	}
}
