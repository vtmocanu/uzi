package slacksvc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
)

// ErrSlackNotSent marks a Poster failure raised before any request reached Slack, so the call
// provably changed nothing there. Only the card writer's edit path relies on it (see
// classifyCardEdit); the other Poster calls return their errors unwrapped.
var ErrSlackNotSent = errors.New("slack: request not sent")

// ErrSlackBotTokenNotConfigured is what a production poster call that needs the bot token returns
// when none is set (the default state of a fresh install). It is not a fault: the App Home publisher
// tells it apart (errors.Is) from a failing Slack or settings read, so an install with no token
// stays quiet.
var ErrSlackBotTokenNotConfigured = errors.New("slack: bot token not configured")

// slackPoster is the production Poster: it builds a bot-token Web API client per
// call from the CURRENT token (settings.SlackBotToken) so a hot token rotation is
// picked up mid-run, bounded by the shared Slack HTTP client.
type slackPoster struct {
	botToken func(context.Context) (string, error)
	client   *http.Client
	apiURL   string       // "" = real Slack (set by tests)
	budget   *SlackBudget // chat.update, views.publish and chat.getPermalink admission; nil = unlimited

	// installKeys caches the resolved installation key per bot-token digest (InstallClient in
	// home_poster.go). Guarded by installMu.
	installMu   sync.Mutex
	installKeys map[[sha256.Size]byte]string
}

// NewPoster builds the production Poster. botToken reads the current bot token;
// client bounds the outbound calls (SlackHTTPTimeout). budget gates chat.update (Update and
// UpdateBlocks), views.publish and chat.getPermalink (the App Home calls, kept off the Poster
// interface: see home_poster.go) at the priority carried by WithSlackPriority; nil means unlimited.
func NewPoster(botToken func(context.Context) (string, error), client *http.Client, budget *SlackBudget) Poster {
	return &slackPoster{botToken: botToken, client: client, budget: budget}
}

func (p *slackPoster) api(ctx context.Context) (*slack.Client, error) {
	tok, err := p.token(ctx)
	if err != nil {
		return nil, err
	}
	return p.newClient(tok), nil
}

// token reads the CURRENT bot token (one read per call), refusing an unset one.
func (p *slackPoster) token(ctx context.Context) (string, error) {
	tok, err := p.botToken(ctx)
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", ErrSlackBotTokenNotConfigured
	}
	return tok, nil
}

// newClient builds a Web API client for tok on the poster's HTTP client and API URL.
func (p *slackPoster) newClient(tok string) *slack.Client {
	opts := []slack.Option{}
	if p.client != nil {
		opts = append(opts, slack.OptionHTTPClient(p.client))
	}
	if p.apiURL != "" {
		base := p.apiURL
		if !strings.HasSuffix(base, "/") {
			base += "/"
		}
		opts = append(opts, slack.OptionAPIURL(base))
	}
	return slack.New(tok, opts...)
}

// NextAdmission is when the chat.update budget next admits a write at prio (zero: unlimited).
func (p *slackPoster) NextAdmission(method string, prio Priority) time.Time {
	return p.budget.NextAdmit(method, prio)
}

func (p *slackPoster) OpenDM(ctx context.Context, slackUserID string) (string, error) {
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	ch, _, _, err := c.OpenConversationContext(ctx, &slack.OpenConversationParameters{Users: []string{slackUserID}})
	if err != nil {
		return "", err
	}
	return ch.ID, nil
}

func (p *slackPoster) Post(ctx context.Context, channelID, threadTS, text string) (string, error) {
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	opts := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	_, ts, err := c.PostMessageContext(ctx, channelID, opts...)
	return ts, err
}

func (p *slackPoster) Update(ctx context.Context, channelID, ts, text string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	if !p.budget.Admit(MethodChatUpdate, slackPriority(ctx)) {
		return ErrSlackBudgetDenied
	}
	_, _, _, err = c.UpdateMessageContext(ctx, channelID, ts, slack.MsgOptionText(text, false))
	p.budget.Observe(MethodChatUpdate, err)
	return err
}

func (p *slackPoster) PostBlocks(ctx context.Context, channelID, threadTS, fallbackText string, blocks []slack.Block) (string, error) {
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	// fallbackText is the plain-text fallback (notifications, no-blocks clients);
	// the blocks carry the actual buttons.
	opts := []slack.MsgOption{slack.MsgOptionText(fallbackText, false), slack.MsgOptionBlocks(blocks...)}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	_, ts, err := c.PostMessageContext(ctx, channelID, opts...)
	return ts, err
}

// UpdateBlocks edits a message in place. A failure to get the bot client (the bot token cannot be
// read or is unset) wraps ErrSlackNotSent with its cause kept, and the admission budget's refusal
// is ErrSlackBudgetDenied, so a caller can tell those edits Slack never saw from one whose outcome
// is unknown (a timeout, a 5xx, a dropped connection). A failure slack-go raises while building
// its request is returned as it is, not wrapped: classifyCardEdit reads it as unknown, the safe
// side (the root is tainted and a later forced redraw edits it again).
func (p *slackPoster) UpdateBlocks(ctx context.Context, channelID, ts, fallbackText string, blocks []slack.Block) error {
	c, err := p.api(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSlackNotSent, err)
	}
	if !p.budget.Admit(MethodChatUpdate, slackPriority(ctx)) {
		return ErrSlackBudgetDenied
	}
	_, _, _, err = c.UpdateMessageContext(ctx, channelID, ts,
		slack.MsgOptionText(fallbackText, false), slack.MsgOptionBlocks(blocks...))
	p.budget.Observe(MethodChatUpdate, err)
	return err
}

func (p *slackPoster) PostEphemeral(ctx context.Context, channelID, userID, text string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	_, err = c.PostEphemeralContext(ctx, channelID, userID, slack.MsgOptionText(text, false))
	return err
}

// OpenView opens a modal against a trigger_id (views.open). It is deliberately not
// part of the Poster interface; the interactive path reaches it through ViewOpener.
func (p *slackPoster) OpenView(ctx context.Context, triggerID string, view slack.ModalViewRequest) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	_, err = c.OpenViewContext(ctx, triggerID, view)
	return err
}

func (p *slackPoster) AddReaction(ctx context.Context, channelID, ts, emoji string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	return c.AddReactionContext(ctx, emoji, slack.NewRefToMessage(channelID, ts))
}

func (p *slackPoster) DeleteMessage(ctx context.Context, channelID, ts string) error {
	c, err := p.api(ctx)
	if err != nil {
		return err
	}
	_, _, err = c.DeleteMessageContext(ctx, channelID, ts)
	return err
}

func (p *slackPoster) LookupUserByEmail(ctx context.Context, email string) (string, error) {
	c, err := p.api(ctx)
	if err != nil {
		return "", err
	}
	u, err := c.GetUserByEmailContext(ctx, email)
	if err != nil {
		return "", err
	}
	return u.ID, nil
}
