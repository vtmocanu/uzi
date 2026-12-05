package slacksvc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/slack-go/slack"
)

// The App Home Slack calls (PRD #4848): the installation key, views.publish and chat.getPermalink.
// Like OpenView they are methods of the production poster that stay OFF the Poster interface, so
// no other consumer or fake has to grow them; the Home publisher reaches them through homeAPI.

// Outcomes of a views.publish the Home publisher tells apart. Anything that is not one of these
// (or a nil error) is ambiguous: Slack may or may not have applied the request.
var (
	// ErrHomeNoRequestHash: a populated publish was asked for with no view hash. Nothing was sent:
	// a populated view always carries the hash of the view it replaces, so Slack's compare-and-set
	// rejects a request that raced a newer one.
	ErrHomeNoRequestHash = errors.New("slack home: populated publish needs the previous view hash")
	// ErrHomeHashConflict: Slack refused the request with hash_conflict, so it was NOT applied.
	ErrHomeHashConflict = errors.New("slack home: views.publish hash conflict")
	// ErrHomeRateLimited: Slack answered HTTP 429, so the request was NOT applied. The budget has
	// the Retry-After window (SlackBudget.Observe); the wrapped error still carries it.
	ErrHomeRateLimited = errors.New("slack home: views.publish rate limited")
)

// homeClient is one Slack Web API client for one App Home job: built once from ONE read of the
// bot token, on the poster's HTTP client and API URL, so every call of a job (and the install key
// it binds) uses the same credential even if the token is rotated mid-job.
type homeClient struct {
	api *slack.Client
}

// homeAPI is the Home surface of the production poster. *slackPoster implements it; the
// publisher takes it so tests can substitute a recording fake.
type homeAPI interface {
	InstallClient(ctx context.Context) (*homeClient, string, error)
	PublishHomeEmpty(ctx context.Context, c *homeClient, slackUserID string, blocks []slack.Block) (string, error)
	PublishHomePopulated(ctx context.Context, c *homeClient, slackUserID string, blocks []slack.Block, hash string) (string, error)
	GetPermalink(ctx context.Context, c *homeClient, channel, ts string) (string, error)
}

var _ homeAPI = (*slackPoster)(nil)

// installKeyCacheMax bounds the digest -> key cache. A token only changes on a rotation, so a
// handful of entries is plenty; past the bound the cache is dropped, which costs one re-resolve.
const installKeyCacheMax = 8

// InstallClient reads the bot token ONCE and returns a client built on it plus the installation
// key "enterprise_id|team_id|app_id" it belongs to. enterprise_id is empty off Enterprise Grid
// ("|T1|A1"). The enterprise and team come from auth.test, the app from bots.info on the bot id
// auth.test names (scope users:read, already in the manifest). An empty team, bot or app id is an
// error: the key must name one installation, never a blank.
//
// The key is cached per sha256 digest of the token, so a rotation to another token (another
// workspace or app) re-resolves it, while the same token costs no Slack call. A cache hit still
// returns a fresh client for the token just read.
//
// auth.test and bots.info are not registered with the admission budget (no registered method fits
// them): they are rare, because the answer is cached for as long as the token stays the same. Their
// 429 is held per token digest instead: a rate limit from either call records the Retry-After
// deadline, and until it passes InstallClient makes no Slack call and returns a
// *homeInstallDeferredError (the publisher waits the deadline out without counting a failure). Any
// other discovery error records no hold.
func (p *slackPoster) InstallClient(ctx context.Context) (*homeClient, string, error) {
	tok, err := p.token(ctx)
	if err != nil {
		return nil, "", err
	}
	api := p.newClient(tok)
	c := &homeClient{api: api}
	digest := sha256.Sum256([]byte(tok))

	p.installMu.Lock()
	key, ok := p.installKeys[digest]
	var held time.Time
	if !ok {
		if until, waiting := p.installWait[digest]; waiting {
			if p.clock().Before(until) {
				held = until
			} else {
				delete(p.installWait, digest)
			}
		}
	}
	p.installMu.Unlock()
	if ok {
		return c, key, nil
	}
	if !held.IsZero() {
		return nil, "", &homeInstallDeferredError{until: held, err: errors.New("slack install discovery held by an earlier rate limit")}
	}

	auth, err := api.AuthTestContext(ctx)
	if err != nil {
		return nil, "", p.discoveryFailed(digest, "slack auth.test", err)
	}
	if auth.TeamID == "" {
		return nil, "", errors.New("slack auth.test returned no team id")
	}
	if auth.BotID == "" {
		return nil, "", errors.New("slack auth.test returned no bot id")
	}
	bot, err := api.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: auth.BotID})
	if err != nil {
		return nil, "", p.discoveryFailed(digest, "slack bots.info", err)
	}
	if bot == nil || bot.AppID == "" {
		return nil, "", errors.New("slack bots.info returned no app id")
	}
	for _, part := range []string{auth.EnterpriseID, auth.TeamID, bot.AppID} {
		if strings.Contains(part, "|") {
			return nil, "", errors.New("slack install id contains the key separator")
		}
	}
	key = auth.EnterpriseID + "|" + auth.TeamID + "|" + bot.AppID

	p.installMu.Lock()
	if p.installKeys == nil || len(p.installKeys) >= installKeyCacheMax {
		p.installKeys = make(map[[sha256.Size]byte]string)
	}
	p.installKeys[digest] = key
	delete(p.installWait, digest)
	p.installMu.Unlock()
	return c, key, nil
}

// homeInstallDeferredError is an install discovery that Slack rate limited (or that is held by an
// earlier rate limit): no key was resolved, and nothing should retry before until.
type homeInstallDeferredError struct {
	until time.Time
	err   error
}

func (e *homeInstallDeferredError) Error() string {
	return fmt.Sprintf("slack install discovery deferred until %s: %v", e.until.UTC().Format(time.RFC3339), e.err)
}

func (e *homeInstallDeferredError) Unwrap() error { return e.err }

// discoveryFailed wraps a failed auth.test or bots.info call (what names it). A 429 records the
// token's hold, from a FRESH clock read taken after the response (receivedAt + Retry-After), and
// returns the deferral wrapping the Slack error; any other error records nothing and is only wrapped.
func (p *slackPoster) discoveryFailed(digest [sha256.Size]byte, what string, err error) error {
	wrapped := fmt.Errorf("%s: %w", what, err)
	wait, limited := retryAfterOf(err)
	if !limited {
		return wrapped
	}
	receivedAt := p.clock()
	until := receivedAt.Add(wait)
	p.installMu.Lock()
	defer p.installMu.Unlock()
	// Prune before insert, so the map holds only unexpired deadlines and needs no capacity bound.
	for d, t := range p.installWait {
		if !receivedAt.Before(t) {
			delete(p.installWait, d)
		}
	}
	if p.installWait == nil {
		p.installWait = make(map[[sha256.Size]byte]time.Time)
	}
	if prev, ok := p.installWait[digest]; !ok || until.After(prev) {
		p.installWait[digest] = until
	}
	return &homeInstallDeferredError{until: until, err: wrapped}
}

// PublishHomeEmpty publishes blocks as slackUserID's Home with NO hash: Slack applies it
// unconditionally. It is the clear and bootstrap view (the link prompt, the neutral blank). It
// returns the view hash Slack acknowledged with, which is "" when Slack acknowledged without one.
//
// Outcomes, as PublishHomePopulated: nil is acknowledged; ErrHomeHashConflict and
// ErrHomeRateLimited are definite non-applications; ErrSlackBudgetDenied means no call was made;
// anything else is wrapped and ambiguous.
//
// On the wire the request carries no "hash" key: PublishViewContextRequest.Hash is a *string with
// omitempty, so a nil pointer is omitted, while a pointer to "" would send "hash":"".
func (p *slackPoster) PublishHomeEmpty(ctx context.Context, c *homeClient, slackUserID string, blocks []slack.Block) (string, error) {
	return p.publishHome(ctx, c, slackUserID, blocks, nil)
}

// PublishHomePopulated publishes blocks as slackUserID's Home, conditional on hash being the
// hash of the view it replaces (Slack's compare-and-set). With hash == "" it returns
// ErrHomeNoRequestHash and makes ZERO HTTP calls (and consumes no budget): the string wrapper
// slack.Client.PublishView would drop an empty hash and send the request unconditionally, which
// is exactly what a populated view must never do, so this builds the request itself and always
// sends the hash.
//
// Outcomes: nil is acknowledged, and the returned hash is the new view's; ErrHomeHashConflict
// (Slack's hash_conflict) and ErrHomeRateLimited (HTTP 429) mean the request was NOT applied;
// ErrSlackBudgetDenied means no call was made; any other error is wrapped and ambiguous (Slack may
// have applied the request), and the caller must treat it so.
func (p *slackPoster) PublishHomePopulated(ctx context.Context, c *homeClient, slackUserID string, blocks []slack.Block, hash string) (string, error) {
	if hash == "" {
		return "", ErrHomeNoRequestHash
	}
	return p.publishHome(ctx, c, slackUserID, blocks, &hash)
}

// publishHome is the one views.publish call. Each attempt carries a fresh nonce in
// private_metadata and in the first block's block_id (see stampHomeNonce), so the stored view
// differs from every earlier request and a late application of an old one can never be mistaken
// for ours. The budget is consumed immediately before the HTTP call, and the result is fed back
// to it (a 429 closes the method's window).
func (p *slackPoster) publishHome(ctx context.Context, c *homeClient, slackUserID string, blocks []slack.Block, hash *string) (string, error) {
	if c == nil || c.api == nil {
		return "", errors.New("slack home: no client")
	}
	if slackUserID == "" {
		return "", errors.New("slack home: no user to publish for")
	}
	nonce, err := newHomeNonce()
	if err != nil {
		return "", err
	}
	stamped, err := stampHomeNonce(blocks, nonce)
	if err != nil {
		return "", err
	}
	if !p.budget.Admit(MethodViewsPublish, slackPriority(ctx)) {
		return "", ErrSlackBudgetDenied
	}
	resp, err := c.api.PublishViewContext(ctx, slack.PublishViewContextRequest{
		UserID: slackUserID,
		View: slack.HomeTabViewRequest{
			Type:            slack.VTHomeTab,
			Blocks:          slack.Blocks{BlockSet: stamped},
			PrivateMetadata: nonce,
		},
		Hash: hash,
	})
	p.budget.Observe(MethodViewsPublish, err)
	if err != nil {
		return "", classifyHomePublish(err)
	}
	if resp == nil || !resp.Ok {
		return "", errors.New("slack views.publish: response not ok")
	}
	return resp.Hash, nil
}

// classifyHomePublish maps a views.publish error onto the three outcomes the publisher branches
// on. The original error stays in the chain, so a caller can still read a Retry-After from it.
func classifyHomePublish(err error) error {
	var se slack.SlackErrorResponse
	var sep *slack.SlackErrorResponse
	var rl *slack.RateLimitedError
	var sc slack.StatusCodeError
	var scp *slack.StatusCodeError
	switch {
	case errors.As(err, &se) && se.Err == "hash_conflict",
		errors.As(err, &sep) && sep != nil && sep.Err == "hash_conflict":
		return fmt.Errorf("%w: %w", ErrHomeHashConflict, err)
	case errors.As(err, &rl),
		errors.As(err, &sc) && sc.Code == statusCodeTooMany,
		errors.As(err, &scp) && scp != nil && scp.Code == statusCodeTooMany:
		return fmt.Errorf("%w: %w", ErrHomeRateLimited, err)
	default:
		return fmt.Errorf("slack views.publish: %w", err)
	}
}

// GetPermalink resolves the permalink of the message (channel, ts) with chat.getPermalink, under
// the method's admission budget at the context's priority. A denied admission returns
// ErrSlackBudgetDenied with no call. An empty permalink is an error.
func (p *slackPoster) GetPermalink(ctx context.Context, c *homeClient, channel, ts string) (string, error) {
	if c == nil || c.api == nil {
		return "", errors.New("slack home: no client")
	}
	if channel == "" || ts == "" {
		return "", errors.New("slack chat.getPermalink: channel and ts are required")
	}
	if !p.budget.Admit(MethodChatGetPermalink, slackPriority(ctx)) {
		return "", ErrSlackBudgetDenied
	}
	link, err := c.api.GetPermalinkContext(ctx, &slack.PermalinkParameters{Channel: channel, Ts: ts})
	p.budget.Observe(MethodChatGetPermalink, err)
	if err != nil {
		return "", fmt.Errorf("slack chat.getPermalink: %w", err)
	}
	if link == "" {
		return "", errors.New("slack chat.getPermalink: empty permalink")
	}
	return link, nil
}

// newHomeNonce is a fresh random token (16 bytes of crypto/rand, hex) for one publish request.
func newHomeNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("slack home: nonce: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// stampHomeNonce returns blocks with nonce as the FIRST block's block_id, leaving the caller's
// slice and block untouched. A renderer therefore leaves the first block's id unset (whatever it
// sets is replaced), builds its fingerprint from the unstamped blocks (a fingerprint that ignores
// block ids, as the card's does, is unaffected by the stamp), and never has to know the nonce.
// The same nonce goes in the view's private_metadata. It errors on an empty list or a nil first
// block: there is nothing to carry the nonce.
func stampHomeNonce(blocks []slack.Block, nonce string) ([]slack.Block, error) {
	if len(blocks) == 0 || blocks[0] == nil {
		return nil, errors.New("slack home: a view needs at least one block")
	}
	out := make([]slack.Block, len(blocks))
	copy(out, blocks)
	out[0] = nonceBlock{Block: blocks[0], id: nonce}
	return out, nil
}

// nonceBlock wraps a block so it marshals with a different block_id. Wrapping, not copying the
// concrete type, keeps this independent of which block kinds a renderer uses and shares nothing
// mutable with the caller's block.
type nonceBlock struct {
	slack.Block
	id string
}

// ID is the stamped block id.
func (b nonceBlock) ID() string { return b.id }

// MarshalJSON is the wrapped block's JSON with block_id replaced by the nonce.
func (b nonceBlock) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(b.Block)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	id, err := json.Marshal(b.id)
	if err != nil {
		return nil, err
	}
	fields["block_id"] = id
	return json.Marshal(fields)
}
