package slacksvc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

// Sentinel errors the receive loop returns when the link ends for a reason other
// than our own context cancellation, so the Manager backs off and reconnects.
// None carry a Slack auth marker, so classifyState treats them as connection-class
// failures (the auth path returns errSocketInvalidAuth instead).
var (
	// errSocketRunEnded means slack-go's RunContext returned cleanly while our
	// context was still live — the managed connection stopped without being asked to.
	errSocketRunEnded = errors.New("slacksvc: socket mode run loop ended before shutdown")
	// errSocketEventsClosed means the Events channel was closed under us, so no
	// further envelopes can arrive on this connection.
	errSocketEventsClosed = errors.New("slacksvc: socket mode event stream closed unexpectedly")
	// errSocketInvalidAuth means Slack reported the app-level token as invalid. Its
	// text carries the invalid_auth marker so classifyState maps it to the auth state.
	errSocketInvalidAuth = errors.New("slacksvc: socket mode rejected the app token (invalid_auth)")
)

// actionIDs extracts the pressed buttons' action ids for the receipt log —
// ids only, never button values (a value may carry payload data).
func actionIDs(cb slack.InteractionCallback) []string {
	ids := make([]string, 0, len(cb.ActionCallback.BlockActions))
	for _, ba := range cb.ActionCallback.BlockActions {
		if ba != nil {
			ids = append(ids, ba.ActionID)
		}
	}
	return ids
}

// ackable reports whether evt carries an envelope Slack expects an ack for: a
// non-nil Request with a non-empty EnvelopeID. Hello (and slack-go's internal
// events) carry an empty id, and acking one sends `{"envelope_id":""}` —
// protocol garbage after which Slack drops the socket ~10s later (found live
// 2026-07-10: the connection flapped on a 10s cycle and every inbound click/DM
// was lost). Every ack in the receive loop goes through this single predicate
// so the invariant is structural, not a per-branch spelling.
func ackable(evt socketmode.Event) bool {
	return evt.Request != nil && evt.Request.EnvelopeID != ""
}

// newSocketDialer returns the production DialFunc bound to a client whose Timeout
// caps the Socket Mode HTTP handshake (apps.connections.open). The websocket
// itself is not bounded by the client timeout — its liveness is the deadman
// ping — so a healthy long-lived connection is unaffected. inbound (may be nil)
// is captured once here, NOT per connection: it is static, so a hot token restart
// re-dials with the same handler.
func newSocketDialer(timeout time.Duration, inbound InboundHandler, messages MessageHandler) DialFunc {
	client := &http.Client{Timeout: timeout}
	return func(ctx context.Context, botToken, appToken string, onConnecting, onConnected func()) error {
		return dialSocketMode(ctx, client, botToken, appToken, inbound, messages, onConnecting, onConnected)
	}
}

// dialSocketMode opens ONE Socket Mode connection authenticated with the
// app-level token and runs its receive loop until ctx is cancelled or the link
// fails/drops, scoped to uzi's single app.
//
// TODO(cleanroom): implement from the behavioral spec. The connection-supervision
// scaffold (running slack-go's RunContext under a cancellable child context and
// waiting for it on every exit path) and the two connection/stream-closed error
// strings must be written INDEPENDENTLY — do NOT restore the previous expression.
// The event-routing behavior (ack-first ordering, the ackable predicate, and the
// per-event-type handling) is uzi's own; reproduce it from the spec. Keep this
// signature and the helper functions (ackable, actionIDs, routeInteractive,
// routeMessage, newSocketDialer) unchanged.
func dialSocketMode(ctx context.Context, client *http.Client, botToken, appToken string, inbound InboundHandler, messages MessageHandler, onConnecting, onConnected func()) error {
	_ = botToken // Socket Mode authenticates with the app-level token; the bot token is used elsewhere.

	// Debug is opt-in only: slack-go's debug logs include the wss handshake URL,
	// whose ?ticket= query is a live credential our Redact pass does not strip.
	debug := os.Getenv("SLACK_SOCKET_DEBUG") == "1"
	api := slack.New("",
		slack.OptionAppLevelToken(appToken),
		slack.OptionHTTPClient(client),
		slack.OptionDebug(debug),
	)
	sm := socketmode.New(api, socketmode.OptionDebug(debug))

	// Interactive envelopes go through handleInteractive: block actions are ACKed and
	// laned or run inline, view_submissions are admitted to a per-user lane. On exit
	// the lanes are stopped (queued items dropped; running handlers finish).
	interactive, stopInteractive := newInteractiveDeps(ctx, inbound)
	defer stopInteractive()
	sockAck := socketAcker{sm: sm, ctx: ctx}

	// slack-go's managed connection runs under a child context we own. On every
	// exit path we cancel it and wait for the goroutine to drain, so this call
	// never leaves a RunContext goroutine behind.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- sm.RunContext(runCtx) }()

	// shutdown cancels the run goroutine, waits for it, and returns the error to
	// report to the supervisor.
	shutdown := func(report error) error {
		cancelRun()
		if err := <-runDone; err != nil {
			slog.Debug("slacksvc: socket mode run ended", "error", Redact(err.Error()))
		}
		return report
	}

	for {
		select {
		case <-ctx.Done():
			// The supervisor asked us to stop: a clean shutdown, not a failure.
			return shutdown(nil)

		case err := <-runDone:
			// RunContext returned on its own. If our context is already cancelled the
			// stop was expected (clean); otherwise the link failed or ended early.
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return err
			}
			return errSocketRunEnded

		case evt, ok := <-sm.Events:
			if !ok {
				return shutdown(errSocketEventsClosed)
			}

			switch evt.Type {
			case socketmode.EventTypeConnecting:
				onConnecting()

			case socketmode.EventTypeConnected, socketmode.EventTypeHello:
				onConnected()

			case socketmode.EventTypeErrorBadMessage:
				if bad, ok := evt.Data.(*socketmode.ErrorBadMessage); ok && bad.Cause != nil {
					slog.Warn("slacksvc: socket mode bad message", "cause", Redact(bad.Cause.Error()))
				} else {
					slog.Warn("slacksvc: socket mode bad message")
				}
				continue

			case socketmode.EventTypeInvalidAuth:
				return shutdown(errSocketInvalidAuth)

			case socketmode.EventTypeInteractive:
				req := socketmode.Request{}
				if ackable(evt) {
					req = *evt.Request
				}
				cb, ok := evt.Data.(slack.InteractionCallback)
				if !ok {
					ackReq(sockAck, req)
					continue
				}
				slog.Info("slacksvc: interactive received",
					"callback_type", string(cb.Type),
					"action_ids", actionIDs(cb)) // ids only, never values
				handleInteractive(ctx, sockAck, interactive, req, cb)
				continue

			case socketmode.EventTypeEventsAPI:
				if ackable(evt) {
					_ = sm.Ack(*evt.Request)
				}
				if messages != nil {
					if e, ok := evt.Data.(slackevents.EventsAPIEvent); ok {
						slog.Info("slacksvc: events_api received",
							"inner_event_type", e.InnerEvent.Type)
						routeEventsAPI(ctx, messages, e)
					}
				}
				continue

			case socketmode.EventTypeConnectionError, socketmode.EventTypeIncomingError, socketmode.EventTypeErrorWriteFailed:
				slog.Warn("slacksvc: socket mode transport event", "type", string(evt.Type))

			default:
				slog.Info("slacksvc: socket mode event", "type", string(evt.Type))
			}

			// Envelopes that fell through the switch (not the continue paths above)
			// still get acked if Slack expects one for them.
			if ackable(evt) {
				_ = sm.Ack(*evt.Request)
			}
		}
	}
}

// routeInteractive turns a block_actions callback into one BlockAction per pressed
// button and hands each to the inbound handler. The actor is ALWAYS the
// Slack-authenticated envelope user (callback.User.ID) — never a value read from a
// payload blob — which is what makes the downstream authz join trustworthy. It is
// the small, pure seam the dial loop delegates to so it stays unit-testable while
// dialSocketMode itself does not (it needs a live socket).
func routeInteractive(ctx context.Context, inbound InboundHandler, cb slack.InteractionCallback) {
	if cb.Type != slack.InteractionTypeBlockActions {
		return
	}
	for _, ba := range cb.ActionCallback.BlockActions {
		if ba == nil {
			continue
		}
		inbound.HandleBlockAction(ctx, blockActionFrom(cb, ba))
	}
}

// HomeOpenedHandler is told when a user opens their App Home tab (the app_home_opened event). It
// runs on the receive loop's goroutine, after the envelope was acked, so an implementation only
// records the open and returns. The App Home publisher is the production implementation.
//
//   - slackUserID is the Slack user who opened the Home: the authenticated event user.
//   - viewHash is the hash of the view Slack currently shows that user, or "" when the event
//     carried none (Slack omits the view for a first open).
//   - origin is the installation the event was delivered for, "enterprise_id|team_id|app_id",
//     taken from the event's own authorization. A handler compares it with the installation it
//     publishes under: an open for another installation, and the view hash it carries, are not
//     about the view this installation put on that user's Home.
//   - arrivedAt is when the receive loop got the event.
type HomeOpenedHandler interface {
	OpenedBy(slackUserID, viewHash, origin string, arrivedAt time.Time)
}

// EventHandlers is the Events API handler the Manager is given: it bundles the message handler and
// the Home handler behind the one MessageHandler argument of newSocketDialer, so the dial
// signature, which is deliberately kept stable, does not change. Either field may be nil.
//
// It implements MessageHandler by delegating to Messages (a no-op when nil), and exposes Home to
// routeEventsAPI through homeOpenedSource, the way *Interactive is reached through
// interactiveSource.
type EventHandlers struct {
	Messages MessageHandler
	Home     HomeOpenedHandler
}

// HandleMessage delegates to Messages, doing nothing when there is none.
func (h EventHandlers) HandleMessage(ctx context.Context, m MessageReply) {
	if h.Messages != nil {
		h.Messages.HandleMessage(ctx, m)
	}
}

// homeOpenedSource is what routeEventsAPI asserts a MessageHandler to, to reach the Home handler.
type homeOpenedSource interface {
	MessageHandler
	homeOpened() HomeOpenedHandler
}

func (h EventHandlers) homeOpened() HomeOpenedHandler { return h.Home }

var (
	_ MessageHandler   = EventHandlers{}
	_ homeOpenedSource = EventHandlers{}
)

// routeEventsAPI hands one Events API event to every consumer: the message handler first (a DM or
// thread reply), then, when messages is an EventHandlers with a Home handler, the app_home_opened
// route. Each route looks only at its own event type, so at most one of them acts. It is the pure
// seam the dial loop delegates to; a nil messages routes nothing.
func routeEventsAPI(ctx context.Context, messages MessageHandler, e slackevents.EventsAPIEvent) {
	if messages == nil {
		return
	}
	routeMessage(ctx, messages, e)
	if src, ok := messages.(homeOpenedSource); ok {
		if home := src.homeOpened(); home != nil {
			routeHomeOpened(home, e, time.Now())
		}
	}
}

// homeUserRE is the shape of a Slack user id the Home accepts; homeOriginPartRE the shape of each
// part of the installation origin (enterprise id may be empty off Enterprise Grid).
var (
	homeUserRE       = regexp.MustCompile(`^[A-Z0-9]{1,32}$`)
	homeOriginPartRE = regexp.MustCompile(`^[A-Z0-9]{0,32}$`)
)

// routeHomeOpened turns an app_home_opened event into an OpenedBy call. It accepts only:
//   - an event_callback whose inner event is an AppHomeOpenedEvent on the "home" tab (the
//     "messages" tab opens are not Home opens);
//   - a user id of the expected shape (the authenticated event user, never a payload value);
//   - a callback with EXACTLY ONE authorization: the installation the event was delivered for. Zero
//     or several cannot name one origin, so the event is dropped rather than guessed at.
//
// origin is that authorization's enterprise and team plus the callback's app id. Any part of the
// wrong shape, or an empty team or app, drops the event. The view hash is passed on only when the
// event carried a view with a hash (the view is a nil pointer when Slack omits it).
//
// Slack user ids are never logged; a drop logs its reason at Debug, nothing else.
func routeHomeOpened(home HomeOpenedHandler, e slackevents.EventsAPIEvent, arrivedAt time.Time) {
	if e.Type != slackevents.CallbackEvent {
		return
	}
	ev, ok := e.InnerEvent.Data.(*slackevents.AppHomeOpenedEvent)
	if !ok || ev == nil || ev.Tab != "home" {
		return
	}
	if !homeUserRE.MatchString(ev.User) {
		slog.Debug("slacksvc: app_home_opened dropped", "reason", "user id shape")
		return
	}
	cb, ok := e.Data.(*slackevents.EventsAPICallbackEvent)
	if !ok || cb == nil || len(cb.Authorizations) != 1 {
		slog.Debug("slacksvc: app_home_opened dropped", "reason", "not exactly one authorization")
		return
	}
	auth := cb.Authorizations[0]
	if auth.TeamID == "" || cb.APIAppID == "" ||
		!homeOriginPartRE.MatchString(auth.EnterpriseID) ||
		!homeOriginPartRE.MatchString(auth.TeamID) ||
		!homeOriginPartRE.MatchString(cb.APIAppID) {
		slog.Debug("slacksvc: app_home_opened dropped", "reason", "installation shape")
		return
	}
	viewHash := ""
	if ev.View != nil {
		viewHash = ev.View.Hash
	}
	home.OpenedBy(ev.User, viewHash, auth.EnterpriseID+"|"+auth.TeamID+"|"+cb.APIAppID, arrivedAt)
}

// routeMessage turns a message.im event into a MessageReply for the handler. Two
// shapes route (PRD #191 M2): a THREAD REPLY (thread_ts set → a reply on an existing
// run/chat, resolved by the anchor) and a TOP-LEVEL DM (thread_ts empty → opens a new
// chat). Dropped either way: the bot's own posts (BotID set), non-message subtypes
// (edits/deletes/joins carry one), non-DM channel types, an empty author, and empty
// text. The actor is the authenticated envelope user (ev.User) — never a
// client-controlled value — which is what makes the downstream confirmed-user /
// ownership join trustworthy. It is the small pure seam the dial loop delegates to so
// it stays unit-testable.
func routeMessage(ctx context.Context, messages MessageHandler, e slackevents.EventsAPIEvent) {
	if e.Type != slackevents.CallbackEvent {
		return
	}
	ev, ok := e.InnerEvent.Data.(*slackevents.MessageEvent)
	if !ok {
		return
	}
	// Plain user message in a DM only: no subtype (edits/deletes/joins carry one), not
	// a bot post, a real author. A top-level DM (empty thread_ts) is kept — HandleMessage
	// routes it to the chat opener; only empty text is dropped.
	if ev.ChannelType != "im" || ev.SubType != "" || ev.BotID != "" || ev.User == "" {
		return
	}
	if strings.TrimSpace(ev.Text) == "" {
		return
	}
	messages.HandleMessage(ctx, MessageReply{
		SlackUserID: ev.User,
		ChannelID:   ev.Channel,
		ThreadTS:    ev.ThreadTimeStamp, // "" for a top-level DM → opens a chat
		MessageTS:   ev.TimeStamp,
		Text:        ev.Text,
	})
}
