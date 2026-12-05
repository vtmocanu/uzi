package handler

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #4869: a Slack thread reply to a clarification question is bound to the payload the card
// displayed. These tests drive the real slacksvc.Replier over the real workersvc.SubmitAnswers
// transaction and a real database, through an adapter that mirrors the production
// gateSubmitter.SubmitAnswers in cmd/server. Every count is read from the run's own rows.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.

// replyDigestSubmitter is the slacksvc submitter the Replier needs, backed by workersvc. Only
// GetRun and SubmitAnswers are used on the answer path; the embedded interface is nil for the rest.
type replyDigestSubmitter struct {
	slacksvc.PlanGateSubmitter
	svc *workersvc.Service
}

func (s replyDigestSubmitter) GetRun(ctx context.Context, userID, runID uuid.UUID) (store.Run, error) {
	return s.svc.GetRun(ctx, userID, runID)
}

func (s replyDigestSubmitter) SubmitAnswers(ctx context.Context, userID, runID uuid.UUID, questionID string, answers []string, opts slacksvc.AnswerOptions) error {
	mode := workersvc.AnswerRequired
	if opts.Mode == slacksvc.AnswerRecordOnly {
		mode = workersvc.AnswerRecordOnly
	}
	_, err := s.svc.SubmitAnswers(ctx, userID, runID, questionID, answers, workersvc.AnswerOptions{
		Precondition: workersvc.SlackAnswerAnchorPrecondition(opts.ChannelID, opts.RootTS, opts.QuestionTS, opts.QuestionID, opts.QuestionDigest),
		Mode:         mode,
		Label:        opts.Label,
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workersvc.ErrCommitUncertain):
		return slacksvc.ErrAnswerUncertain
	case errors.Is(err, workersvc.ErrAnswerAlreadySubmitted):
		return slacksvc.ErrAnswerAlreadySubmitted
	case errors.Is(err, workersvc.ErrAnswerCardReplaced):
		return slacksvc.ErrAnswerCardReplaced
	case errors.Is(err, workersvc.ErrStaleAnswer):
		return slacksvc.ErrAnswerStale
	case errors.Is(err, workersvc.ErrRunNotAwaitingInput):
		return slacksvc.ErrNotAwaitingInput
	case errors.Is(err, workersvc.ErrInvalidAnswer):
		return slacksvc.ErrAnswerInvalid
	}
	return err
}

// replyDigestPoster records ephemerals and reactions; every other Poster method would panic on the
// nil embedded interface, so a stray Slack call fails loudly.
type replyDigestPoster struct {
	slacksvc.Poster
	mu         sync.Mutex
	ephemerals []string
	reactions  int
}

func (p *replyDigestPoster) PostEphemeral(_ context.Context, _, _, text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ephemerals = append(p.ephemerals, text)
	return nil
}

func (p *replyDigestPoster) AddReaction(context.Context, string, string, string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reactions++
	return nil
}

func (p *replyDigestPoster) lastEphemeral() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ephemerals) == 0 {
		return ""
	}
	return p.ephemerals[len(p.ephemerals)-1]
}

type replyDigestFix struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	q        *store.Queries
	svc      *workersvc.Service
	userID   uuid.UUID
	slackID  string
	run      uuid.UUID
	channel  string
	root     string
	poster   *replyDigestPoster
	replier  *slacksvc.Replier
	submitte replyDigestSubmitter
}

const (
	rdQID     = "q-4869"
	rdRootTS  = "100.000100"
	rdCardTS  = "100.000200"
	rdReCard  = "100.000400"
	rdAfter1  = "100.000300"
	rdAfter2  = "100.000500"
	rdBefore2 = "100.000350"
)

func rdPayload(options ...string) runquestion.Payload {
	opts := make([]runquestion.Option, 0, len(options))
	for _, o := range options {
		opts = append(opts, runquestion.Option{Label: o})
	}
	return runquestion.Payload{QuestionID: rdQID, Questions: []runquestion.Item{{Question: "Which store?", Options: opts}}}
}

func newReplyDigestFix(t *testing.T, pool *pgxpool.Pool, svc *workersvc.Service) *replyDigestFix {
	t.Helper()
	ctx := context.Background()
	f := &replyDigestFix{
		t: t, ctx: ctx, pool: pool, q: store.New(pool), svc: svc,
		userID: uuid.New(), run: uuid.New(), poster: &replyDigestPoster{},
	}
	f.slackID = "U" + strings.ToUpper(strings.ReplaceAll(f.userID.String(), "-", ""))[:10]
	f.channel = "D" + strings.ToUpper(strings.ReplaceAll(f.run.String(), "-", ""))[:10]
	f.root = rdRootTS

	uniq := func(id uuid.UUID) int64 { return int64(binary.BigEndian.Uint64(id[:8]) >> 1) }
	connID, repoID := uuid.New(), uuid.New()
	f.exec(`INSERT INTO users (id, email, password_hash, slack_resolved_id, slack_link_confirmed_at)
	      VALUES ($1, $2, 'x', $3, now())`, f.userID, fmt.Sprintf("replydigest-%s@e2e", f.userID), f.slackID)
	f.exec(`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
	      VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, f.userID, []byte{0x1})
	f.exec(`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
	      VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', 'main', true)`, repoID, connID, uniq(repoID), fmt.Sprintf("g/replydigest-%s", repoID))
	f.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status,
	        claim_generation, auto_approve, plan_source, open_question_id)
	      VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'awaiting_input', 1, false, 'agent', $5)`,
		f.run, f.userID, repoID, uniq(f.run), rdQID)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
	})

	f.submitte = replyDigestSubmitter{svc: svc}
	f.replier = slacksvc.NewReplier(f.q, f.submitte, f.poster, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return f
}

func (f *replyDigestFix) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

// question stores a kind='question' run message at seq, as the worker's flush does.
func (f *replyDigestFix) question(seq int, p runquestion.Payload) {
	f.t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, $2, 'question', $3::jsonb)`, f.run, seq, string(raw))
}

// anchor records the run's DM anchor with its question card coordinates. digest "" stores NULL (a
// legacy row); runquestion.NoPayloadDigest stores the sentinel.
func (f *replyDigestFix) anchor(questionTS, digest string) {
	f.t.Helper()
	if _, err := f.q.InsertSlackRunAnchor(f.ctx, store.InsertSlackRunAnchorParams{RunID: f.run, ChannelID: f.channel, RootTs: f.root}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE slack_run_messages SET question_ts = $2, question_id = $3 WHERE run_id = $1`, f.run, questionTS, rdQID)
	if digest == "" {
		f.exec(`UPDATE slack_run_messages SET question_digest = NULL WHERE run_id = $1`, f.run)
		return
	}
	f.exec(`UPDATE slack_run_messages SET question_digest = $2 WHERE run_id = $1`, f.run, digest)
}

func (f *replyDigestFix) reply(ts, text string) {
	f.t.Helper()
	f.replier.HandleMessage(f.ctx, slacksvc.MessageReply{
		SlackUserID: f.slackID, ChannelID: f.channel, ThreadTS: f.root, MessageTS: ts, Text: text,
	})
}

func (f *replyDigestFix) counts() (inputs, receipts int) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM run_user_inputs WHERE run_id = $1 AND kind = 'answer'`, f.run).Scan(&inputs); err != nil {
		f.t.Fatal(err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM answer_submission_receipts WHERE run_id = $1`, f.run).Scan(&receipts); err != nil {
		f.t.Fatal(err)
	}
	return inputs, receipts
}

func (f *replyDigestFix) wantCounts(inputs, receipts int) {
	f.t.Helper()
	gi, gr := f.counts()
	if gi != inputs || gr != receipts {
		f.t.Fatalf("answer inputs=%d receipts=%d, want inputs=%d receipts=%d", gi, gr, inputs, receipts)
	}
}

func (f *replyDigestFix) wantEphemeral(substr string) {
	f.t.Helper()
	if got := f.poster.lastEphemeral(); !strings.Contains(got, substr) {
		f.t.Fatalf("ephemeral = %q, want it to contain %q", got, substr)
	}
}

func TestSlackReplyBoundToDisplayedPayloadLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	svc := workersvc.New(store.New(pool), newHandlerTestBox(t), workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), WorkerHeartbeatStale: time.Minute,
	})
	svc.SetTxBeginner(pool)

	p1 := rdPayload("redis", "memcached")
	p2 := rdPayload("memcached", "valkey")
	d1, d2 := runquestion.Digest(p1), runquestion.Digest(p2)
	if d1 == d2 {
		t.Fatal("fixture payloads must have different digests")
	}
	const replaced = "changed or its card was replaced"

	t.Run("a reply after a same-id re-park with a changed payload is refused", func(t *testing.T) {
		f := newReplyDigestFix(t, pool, svc)
		f.question(1, p1)
		f.anchor(rdCardTS, d1)
		f.question(2, p2) // the resumed run re-parked the SAME id with different options
		f.reply(rdAfter1, "redis")
		f.wantCounts(0, 0)
		f.wantEphemeral(replaced)
	})

	t.Run("the re-carded payload is then accepted", func(t *testing.T) {
		f := newReplyDigestFix(t, pool, svc)
		f.question(1, p1)
		f.anchor(rdCardTS, d1)
		f.question(2, p2)
		f.reply(rdAfter1, "redis")
		f.wantCounts(0, 0)
		f.anchor(rdReCard, d2) // the notifier's re-card
		f.reply(rdAfter2, "valkey")
		f.wantCounts(1, 1)
	})

	t.Run("an identical re-park is accepted", func(t *testing.T) {
		f := newReplyDigestFix(t, pool, svc)
		f.question(1, p1)
		f.anchor(rdCardTS, d1)
		f.question(2, p1)
		f.reply(rdAfter1, "redis")
		f.wantCounts(1, 1)
	})

	t.Run("a reply before the replacement card is refused", func(t *testing.T) {
		f := newReplyDigestFix(t, pool, svc)
		f.question(1, p1)
		f.question(2, p2)
		f.anchor(rdReCard, d2)
		f.reply(rdBefore2, "redis")
		f.wantCounts(0, 0)
	})

	t.Run("a payload-less card with an earlier receipt is refused before submit", func(t *testing.T) {
		f := newReplyDigestFix(t, pool, svc)
		f.question(1, p1)
		f.anchor(rdCardTS, d1)
		f.reply(rdAfter1, "redis")
		f.wantCounts(1, 1)
		f.anchor(rdReCard, runquestion.NoPayloadDigest)
		f.reply(rdAfter2, "again")
		f.wantCounts(1, 1)
		f.wantEphemeral("already answered")
	})

	t.Run("a legacy card with no recorded digest is refused", func(t *testing.T) {
		f := newReplyDigestFix(t, pool, svc)
		f.question(1, p1)
		f.anchor(rdCardTS, "")
		f.reply(rdAfter1, "redis")
		f.wantCounts(0, 0)
		f.wantEphemeral(replaced)
	})

	t.Run("a legacy button press fails closed until the anchor records a digest", func(t *testing.T) {
		f := newReplyDigestFix(t, pool, svc)
		f.question(1, p1)
		f.anchor(rdCardTS, "")
		press := func(questionTS string) error {
			return f.submitte.SubmitAnswers(f.ctx, f.userID, f.run, rdQID, []string{"redis"}, slacksvc.AnswerOptions{
				ChannelID: f.channel, RootTS: f.root, QuestionTS: questionTS, QuestionID: rdQID,
				QuestionDigest: d1, Mode: slacksvc.AnswerRequired,
			})
		}
		if err := press(rdCardTS); !errors.Is(err, slacksvc.ErrAnswerCardReplaced) {
			t.Fatalf("press on a NULL-digest row = %v, want ErrAnswerCardReplaced", err)
		}
		f.wantCounts(0, 0)
		f.anchor(rdReCard, d1)
		if err := press(rdReCard); err != nil {
			t.Fatalf("press after the anchor records the digest = %v, want success", err)
		}
		f.wantCounts(1, 1)
	})
}
