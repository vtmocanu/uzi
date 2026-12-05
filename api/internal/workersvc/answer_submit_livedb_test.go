package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// SubmitAnswers (PRD #4847 module 2) against a real database. Every count is read from a
// SEPARATE pool so the assertion never shares the writer's connection or transaction.

type answerFix struct {
	*gateFix
	reader *pgxpool.Pool
	run    uuid.UUID
}

func newAnswerFix(t *testing.T, question string) *answerFix {
	t.Helper()
	f := newGateFix(t, 3)
	id := f.newRun("issue")
	f.crsPark(id, 1, question)
	reader, err := store.OpenPool(f.ctx, os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("open reader pool: %v", err)
	}
	t.Cleanup(reader.Close)
	return &answerFix{gateFix: f, reader: reader, run: id}
}

// counts returns the run's answer inputs and receipts. Receipts are counted run-wide, so a stray
// receipt under any question id is caught; question is only named in the wantCounts failure message.
func (a *answerFix) counts(t *testing.T, question string) (inputs, receipts int) {
	t.Helper()
	if err := a.reader.QueryRow(a.ctx, `SELECT count(*) FROM run_user_inputs WHERE run_id = $1 AND kind = 'answer'`, a.run).Scan(&inputs); err != nil {
		t.Fatal(err)
	}
	if err := a.reader.QueryRow(a.ctx, `SELECT count(*) FROM answer_submission_receipts WHERE run_id = $1`, a.run).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	return inputs, receipts
}

func (a *answerFix) wantCounts(t *testing.T, question string, inputs, receipts int) {
	t.Helper()
	gi, gr := a.counts(t, question)
	if gi != inputs || gr != receipts {
		t.Fatalf("question %q: answer inputs=%d receipts=%d, want inputs=%d receipts=%d", question, gi, gr, inputs, receipts)
	}
}

func TestAnswerRacingRequiredSubmitsOneWinnerLiveDB(t *testing.T) {
	a := newAnswerFix(t, "q-race")
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-race", []string{"yes"}, AnswerOptions{Mode: AnswerRequired, Label: "Yes"})
		}()
	}
	close(start)
	wg.Wait()
	wins, dups := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrAnswerAlreadySubmitted):
			dups++
		default:
			t.Fatalf("unexpected error from a racing submit: %v", err)
		}
	}
	if wins != 1 || dups != n-1 {
		t.Fatalf("winners=%d duplicates=%d, want exactly 1 and %d", wins, dups, n-1)
	}
	a.wantCounts(t, "q-race", 1, 1)
	var inputQ, inputBody *string
	if err := a.reader.QueryRow(a.ctx, `SELECT question_id, body FROM run_user_inputs WHERE run_id = $1 AND kind = 'answer'`, a.run).Scan(&inputQ, &inputBody); err != nil {
		t.Fatalf("read the winning answer input: %v", err)
	}
	if inputQ == nil || *inputQ != "q-race" {
		got := "<NULL>"
		if inputQ != nil {
			got = *inputQ
		}
		t.Fatalf("input question_id column = %q, want q-race", got)
	}
	if inputBody == nil {
		t.Fatal("input body is NULL")
	}
	var body AnswerBody
	if err := json.Unmarshal([]byte(*inputBody), &body); err != nil {
		t.Fatalf("input body %q: %v", *inputBody, err)
	}
	if body.QuestionID != "q-race" || len(body.Answers) != 1 || body.Answers[0] != "yes" {
		t.Fatalf("input body = %+v, want question q-race answers [yes]", body)
	}
	// The one receipt (the run-wide count above) must belong to the submitted question.
	var receiptQ string
	var label *string
	if err := a.reader.QueryRow(a.ctx, `SELECT question_id, answer_label FROM answer_submission_receipts WHERE run_id = $1`, a.run).Scan(&receiptQ, &label); err != nil || receiptQ != "q-race" || label == nil || *label != "Yes" {
		got := "<NULL>"
		if label != nil {
			got = *label
		}
		t.Fatalf("receipt question_id = %q label = %q (err %v), want q-race / Yes", receiptQ, got, err)
	}
}

func TestAnswerOversizeLeavesNoReceiptLiveDB(t *testing.T) {
	a := newAnswerFix(t, "q-big")
	huge := strings.Repeat("x", maxAnswerTotalRunes+1)
	_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-big", []string{huge}, AnswerOptions{Mode: AnswerRequired})
	if !errors.Is(err, ErrInvalidAnswer) {
		t.Fatalf("oversize answer error = %v, want ErrInvalidAnswer", err)
	}
	var tl *AnswerTotalTooLongError
	if !errors.As(err, &tl) || tl.Total != maxAnswerTotalRunes+1 || tl.Limit != maxAnswerTotalRunes {
		t.Fatalf("oversize answer error = %#v, want *AnswerTotalTooLongError total %d limit %d", err, maxAnswerTotalRunes+1, maxAnswerTotalRunes)
	}
	if want := "invalid answer: answers total 40001 runes, over the 40000-rune limit (largest is answer 1 of 1); shorten and resend"; err.Error() != want {
		t.Fatalf("oversize answer text = %q, want %q", err.Error(), want)
	}
	a.wantCounts(t, "q-big", 0, 0)
	if _, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-big", []string{"short"}, AnswerOptions{Mode: AnswerRequired}); err != nil {
		t.Fatalf("a corrected retry must succeed: %v", err)
	}
	a.wantCounts(t, "q-big", 1, 1)
}

func TestAnswerRecordOnlyThenRequiredLiveDB(t *testing.T) {
	a := newAnswerFix(t, "q-rec")
	for i := 0; i < 2; i++ {
		if _, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-rec", []string{"reply"}, AnswerOptions{Mode: AnswerRecordOnly}); err != nil {
			t.Fatalf("record-only submit %d must be accepted: %v", i+1, err)
		}
	}
	a.wantCounts(t, "q-rec", 2, 1)
	var label *string
	if err := a.reader.QueryRow(a.ctx, `SELECT answer_label FROM answer_submission_receipts WHERE run_id = $1`, a.run).Scan(&label); err != nil || label != nil {
		t.Fatalf("an empty label must store NULL, got %v (err %v)", label, err)
	}
	_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-rec", []string{"modal"}, AnswerOptions{Mode: AnswerRequired})
	if !errors.Is(err, ErrAnswerAlreadySubmitted) {
		t.Fatalf("a Required submit after a recorded reply = %v, want ErrAnswerAlreadySubmitted", err)
	}
	a.wantCounts(t, "q-rec", 2, 1)
}

func TestAnswerPreconditionRefusalWritesNothingLiveDB(t *testing.T) {
	a := newAnswerFix(t, "q-pre")
	var sawLockedRun uuid.UUID
	opts := AnswerOptions{Mode: AnswerRequired, Precondition: func(_ context.Context, _ *store.Queries, run store.Run) error {
		sawLockedRun = run.ID
		return ErrAnswerCardReplaced // the anchor was replaced between preflight and enqueue
	}}
	_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-pre", []string{"yes"}, opts)
	if !errors.Is(err, ErrAnswerCardReplaced) {
		t.Fatalf("precondition refusal = %v, want ErrAnswerCardReplaced", err)
	}
	if sawLockedRun != a.run {
		t.Fatalf("the precondition must run against the locked run, saw %v", sawLockedRun)
	}
	a.wantCounts(t, "q-pre", 0, 0)
}

func TestAnswerReceiptPrecedesStaleChecksLiveDB(t *testing.T) {
	a := newAnswerFix(t, "q-prec")
	if _, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-prec", []string{"yes"}, AnswerOptions{Mode: AnswerRequired}); err != nil {
		t.Fatal(err)
	}
	// Control: with no receipt, a run that left awaiting_input is "not awaiting" / "stale".
	other := newAnswerFix(t, "q-ctl")
	other.exec(`UPDATE runs SET status = 'running', open_question_id = NULL WHERE id = $1`, other.run)
	if _, err := other.svc.SubmitAnswers(other.ctx, other.userID, other.run, "q-ctl", []string{"yes"}, AnswerOptions{Mode: AnswerRequired}); !errors.Is(err, ErrRunNotAwaitingInput) {
		t.Fatalf("control without a receipt = %v, want ErrRunNotAwaitingInput", err)
	}
	other.wantCounts(t, "q-ctl", 0, 0)
	// With a receipt, the same departed run answers already-submitted.
	a.exec(`UPDATE runs SET status = 'running', open_question_id = NULL WHERE id = $1`, a.run)
	if _, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-prec", []string{"again"}, AnswerOptions{Mode: AnswerRequired}); !errors.Is(err, ErrAnswerAlreadySubmitted) {
		t.Fatalf("a receipt must win over not-awaiting: %v", err)
	}
	a.wantCounts(t, "q-prec", 1, 1)
	// A stale question id on a parked run, receipt absent, stays stale.
	third := newAnswerFix(t, "q-now")
	if _, err := third.svc.SubmitAnswers(third.ctx, third.userID, third.run, "q-old", []string{"x"}, AnswerOptions{Mode: AnswerRequired}); !errors.Is(err, ErrStaleAnswer) {
		t.Fatalf("a non-open question id = %v, want ErrStaleAnswer", err)
	}
	third.wantCounts(t, "q-old", 0, 0)
}

func TestAnswerOwnerCheckLiveDB(t *testing.T) {
	a := newAnswerFix(t, "q-own")
	_, err := a.svc.SubmitAnswers(a.ctx, uuid.New(), a.run, "q-own", []string{"yes"}, AnswerOptions{Mode: AnswerRequired})
	if !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("a foreign user = %v, want ErrRunNotFound", err)
	}
	a.wantCounts(t, "q-own", 0, 0)
}

func TestAnswerSubmitInputWritesNoReceiptLiveDB(t *testing.T) {
	a := newAnswerFix(t, "q-web")
	if _, err := a.svc.SubmitInput(a.ctx, a.userID, a.run, "answer", `{"question_id":"q-web","answers":["yes"]}`, nil); err != nil {
		t.Fatal(err)
	}
	a.wantCounts(t, "q-web", 1, 0)
}

// anchor seeds the run's slack_run_messages row with the given question coordinates.
func (a *answerFix) anchor(t *testing.T, channel, root, questionTS, questionID string) {
	t.Helper()
	// InsertSlackRunAnchor is insert-only: a second call for the run (a re-card) returns no row.
	if _, err := a.q.InsertSlackRunAnchor(a.ctx, store.InsertSlackRunAnchorParams{RunID: a.run, ChannelID: channel, RootTs: root}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	a.exec(`UPDATE slack_run_messages SET question_ts = $2, question_id = $3 WHERE run_id = $1`, a.run, questionTS, questionID)
}

// anchorDigest is anchor plus the digest the recorded question card carries (a hex digest, the
// runquestion.NoPayloadDigest sentinel, or "" for a legacy NULL).
func (a *answerFix) anchorDigest(t *testing.T, channel, root, questionTS, questionID, digest string) {
	t.Helper()
	a.anchor(t, channel, root, questionTS, questionID)
	if digest == "" {
		a.exec(`UPDATE slack_run_messages SET question_digest = NULL WHERE run_id = $1`, a.run)
		return
	}
	a.exec(`UPDATE slack_run_messages SET question_digest = $2 WHERE run_id = $1`, a.run, digest)
}

// question stores a kind='question' run message at seq, as the worker's flush does.
func (a *answerFix) question(t *testing.T, seq int, p runquestion.Payload) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	a.exec(`INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, $2, 'question', $3::jsonb)`, a.run, seq, string(raw))
}

// A same-id re-park that changed the options between the handler's preflight and the answer
// transaction is refused UNDER the run lock: the digest the surface was rendered from no longer
// matches the newest stored payload (PRD #4847, CodeRabbit verify thread).
func TestSlackAnswerDigestPreconditionLiveDB(t *testing.T) {
	const ch, root, qts, qid = "D1", "100.1", "100.2", "q-digest"
	seen := runquestion.Payload{QuestionID: qid, Questions: []runquestion.Item{{
		Question: "Which store?", Options: []runquestion.Option{{Label: "redis"}, {Label: "memcached"}}}}}
	reordered := runquestion.Payload{QuestionID: qid, Questions: []runquestion.Item{{
		Question: "Which store?", Options: []runquestion.Option{{Label: "memcached"}, {Label: "redis"}}}}}
	submit := func(a *answerFix, digest string) error {
		_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, qid, []string{"redis"}, AnswerOptions{
			Mode: AnswerRequired, Precondition: SlackAnswerAnchorPrecondition(ch, root, qts, qid, digest),
		})
		return err
	}

	t.Run("a re-park with reordered options refuses the old digest", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, runquestion.Digest(seen))
		a.question(t, 1, seen)
		a.question(t, 2, reordered) // the resumed run re-parked the SAME id
		if err := submit(a, runquestion.Digest(seen)); !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("stale digest = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	t.Run("an unchanged payload accepts its digest", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, runquestion.Digest(seen))
		a.question(t, 1, seen)
		if err := submit(a, runquestion.Digest(seen)); err != nil {
			t.Fatalf("matching digest = %v, want success", err)
		}
		a.wantCounts(t, qid, 1, 1)
	})

	t.Run("no stored question refuses a digest", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, runquestion.Digest(seen))
		if err := submit(a, runquestion.Digest(seen)); !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("no question = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	// Issue #4869: the anchor's recorded digest binds the answer to the payload the card showed.
	t.Run("a recorded digest different from the passed one refuses", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, runquestion.Digest(reordered)) // the card showed another payload
		a.question(t, 1, seen)                                               // the passed digest equals the latest
		if err := submit(a, runquestion.Digest(seen)); !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("row digest != passed digest = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	t.Run("a no-payload card refuses the sentinel itself in record-only mode", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, runquestion.NoPayloadDigest)
		a.question(t, 1, seen)
		_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, qid, []string{"redis"}, AnswerOptions{
			Mode: AnswerRecordOnly, Precondition: SlackAnswerAnchorPrecondition(ch, root, qts, qid, runquestion.NoPayloadDigest),
		})
		if !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("sentinel passed against a sentinel row = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	t.Run("a no-payload card refuses a real digest in record-only mode", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, runquestion.NoPayloadDigest)
		a.question(t, 1, seen)
		_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, qid, []string{"redis"}, AnswerOptions{
			Mode: AnswerRecordOnly, Precondition: SlackAnswerAnchorPrecondition(ch, root, qts, qid, runquestion.Digest(seen)),
		})
		if !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("sentinel row = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	t.Run("a matching recorded digest still refuses when the latest payload differs", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, runquestion.Digest(seen))
		a.question(t, 1, reordered) // row == passed, but the newest stored payload is another one
		if err := submit(a, runquestion.Digest(seen)); !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("latest payload differs = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	t.Run("a legacy NULL recorded digest refuses a passed digest", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchorDigest(t, ch, root, qts, qid, "")
		a.question(t, 1, seen)
		if err := submit(a, runquestion.Digest(seen)); !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("NULL row digest = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})
}

func TestSlackAnswerAnchorPreconditionLiveDB(t *testing.T) {
	const ch, root, qts, qid = "D1", "100.1", "100.2", "q-anchor"
	submit := func(a *answerFix, c, r, ts, id string) error {
		_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, qid, []string{"yes"}, AnswerOptions{
			Mode: AnswerRequired, Precondition: SlackAnswerAnchorPrecondition(c, r, ts, id, ""),
		})
		return err
	}

	t.Run("re-carded anchor refuses the old coordinates", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchor(t, ch, root, qts, qid)
		a.anchor(t, ch, root, "100.9", "q-new") // a re-card replaced the question
		if err := submit(a, ch, root, qts, qid); !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("answer against a replaced card = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	for name, c := range map[string][4]string{
		"channel":     {"D2", root, qts, qid},
		"root_ts":     {ch, "100.0", qts, qid},
		"question_ts": {ch, root, "100.3", qid},
		"question_id": {ch, root, qts, "q-other"},
	} {
		t.Run("mismatched "+name, func(t *testing.T) {
			a := newAnswerFix(t, qid)
			a.anchor(t, ch, root, qts, qid)
			if err := submit(a, c[0], c[1], c[2], c[3]); !errors.Is(err, ErrAnswerCardReplaced) {
				t.Fatalf("mismatched %s = %v, want ErrAnswerCardReplaced", name, err)
			}
			a.wantCounts(t, qid, 0, 0)
		})
	}

	t.Run("no anchor", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		if err := submit(a, ch, root, qts, qid); !errors.Is(err, ErrAnswerCardReplaced) {
			t.Fatalf("no anchor = %v, want ErrAnswerCardReplaced", err)
		}
		a.wantCounts(t, qid, 0, 0)
	})

	t.Run("matching coordinates succeed", func(t *testing.T) {
		a := newAnswerFix(t, qid)
		a.anchor(t, ch, root, qts, qid)
		if err := submit(a, ch, root, qts, qid); err != nil {
			t.Fatalf("matching coordinates: %v", err)
		}
		a.wantCounts(t, qid, 1, 1)
	})
}

// failingCommitBeginner commits for real and then reports the given error, modelling a
// COMMIT whose outcome the caller cannot know.
type failingCommitBeginner struct {
	inner TxBeginner
	err   error
}

func (b failingCommitBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.inner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return failingCommitTx{Tx: tx, err: b.err}, nil
}

type failingCommitTx struct {
	pgx.Tx
	err error
}

func (t failingCommitTx) Commit(ctx context.Context) error {
	if err := t.Tx.Commit(ctx); err != nil {
		return err
	}
	return t.err
}

func TestAnswerEveryCommitErrorIsUncertainLiveDB(t *testing.T) {
	for name, cause := range map[string]error{
		"rollback sentinel": pgx.ErrTxCommitRollback,
		"pg error":          &pgconn.PgError{Code: "40001", Message: "serialization failure"},
		"plain error":       errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			a := newAnswerFix(t, "q-commit")
			a.svc.SetTxBeginner(failingCommitBeginner{inner: a.pool, err: cause})
			_, err := a.svc.SubmitAnswers(a.ctx, a.userID, a.run, "q-commit", []string{"yes"}, AnswerOptions{Mode: AnswerRequired})
			if !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, cause) {
				t.Fatalf("commit failure = %v, want ErrCommitUncertain wrapping %v", err, cause)
			}
			// The fake committed for real, so the data is there: uncertain is not "not recorded".
			a.wantCounts(t, "q-commit", 1, 1)
		})
	}
}
