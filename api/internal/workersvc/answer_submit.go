package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var (
	// ErrAnswerAlreadySubmitted refuses a Required-mode answer for a (run, question) that
	// already has a receipt (PRD #4847 module 2) -> 409.
	ErrAnswerAlreadySubmitted = errors.New("an answer for this question was already submitted")
	// ErrCommitUncertain wraps EVERY error COMMIT returned for SubmitAnswers and for the Slack
	// plan-gate claim path (SubmitInputOptions.Precondition/ClientRef, ReconcileSlackGateClaim): the server may
	// or may not have applied the transaction, so the caller must not retry blindly or claim
	// the answer was not recorded. Errors raised before COMMIT are returned unwrapped and
	// the transaction rolled back.
	ErrCommitUncertain = errors.New("answer commit outcome is uncertain")
	// ErrAnswerCardReplaced is what an AnswerOptions.Precondition returns when the surface's
	// anchor no longer names the question the answer was written against.
	ErrAnswerCardReplaced = errors.New("the card this answer was written against was replaced")
)

// AnswerMode selects how SubmitAnswers treats an existing receipt.
type AnswerMode int

const (
	// AnswerRequired accepts only the first answer for a question; a later one is
	// ErrAnswerAlreadySubmitted.
	AnswerRequired AnswerMode = iota
	// AnswerRecordOnly records the receipt but never refuses on one, so a threaded reply
	// stays acceptable after a modal answer (and twice).
	AnswerRecordOnly
)

// AnswerOptions parameterises SubmitAnswers.
type AnswerOptions struct {
	// Precondition runs inside the transaction, after the run row is locked and the owner
	// checked, with the tx-bound queries. A non-nil error aborts and rolls back.
	Precondition func(ctx context.Context, q *store.Queries, run store.Run) error
	Mode         AnswerMode
	// Label is the receipt's answer_label; empty stores NULL.
	Label string
}

// SlackAnswerAnchorPrecondition builds the AnswerOptions.Precondition for a Slack answer. It
// locks the run's slack_run_messages row and refuses with ErrAnswerCardReplaced unless
// channel, root ts, question ts and question id all still match the coordinates the answer
// was written against (a missing anchor, a re-card or an invalidated delivery counts as replaced). A
// non-empty questionDigest must also (issue #4869) equal the digest the anchor recorded for the card
// (a NULL legacy digest and the runquestion.NoPayloadDigest sentinel never match, so an answer is
// never bound to a card that showed no payload), and equal runquestion.Digest of the newest stored question payload: the
// run row is already locked and the worker's message append takes the same lock, so this closes
// the window between the handler's preflight and the enqueue for a same-id re-park whose
// questions or options changed (an option index would otherwise name a different option).
func SlackAnswerAnchorPrecondition(channelID, rootTS, questionTS, questionID, questionDigest string) func(context.Context, *store.Queries, store.Run) error {
	return func(ctx context.Context, q *store.Queries, run store.Run) error {
		m, err := q.LockSlackRunMessageForUpdate(ctx, run.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAnswerCardReplaced
		}
		if err != nil {
			return err
		}
		// An invalidated delivery (PRD #4845) is a replaced card: no input, no receipt.
		if m.DeliveryInvalidatedAt.Valid || m.ChannelID != channelID || m.RootTs != rootTS ||
			!m.QuestionTs.Valid || m.QuestionTs.String != questionTS ||
			!m.QuestionID.Valid || m.QuestionID.String != questionID {
			return ErrAnswerCardReplaced
		}
		if questionDigest == "" {
			return nil
		}
		// The recorded card must itself show a payload (not the NoPayloadDigest sentinel, not NULL for
		// a legacy row) and exactly the one the caller was rendered from.
		if !m.QuestionDigest.Valid || m.QuestionDigest.String == runquestion.NoPayloadDigest ||
			m.QuestionDigest.String != questionDigest {
			return ErrAnswerCardReplaced
		}
		raw, err := q.GetLatestRunQuestion(ctx, run.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAnswerCardReplaced
		}
		if err != nil {
			return err
		}
		p, ok := runquestion.Parse(raw)
		if !ok || p.QuestionID != questionID || runquestion.Digest(p) != questionDigest {
			return ErrAnswerCardReplaced
		}
		return nil
	}
}

// SubmitAnswers records an answer to the run's open clarification question together with
// its receipt in ONE read-committed transaction (PRD #4847 module 2):
//
//	lock the run row; owner check; refuse cross_check; Precondition; receipt precedence
//	(Required only); awaiting_input + open-question identity; receipt insert; the same
//	scrub/size/validate and CreateRunAnswerInput as SubmitInput(kind=answer); COMMIT.
//
// The receipt check precedes the stale and not-awaiting checks so a duplicate submit that
// raced the worker consuming the first answer is still reported as already submitted. No
// pool query runs inside the transaction. SubmitInput(kind=answer) is untouched: it writes
// no receipt and needs no transaction.
func (s *Service) SubmitAnswers(ctx context.Context, userID, runID uuid.UUID, questionID string, answers []string, opts AnswerOptions) (SubmitInputResult, error) {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return SubmitInputResult{}, errors.New("answer submission requires transaction support")
	}
	opener := &Service{txBeginner: beginner}
	tx, err := opener.beginReadCommitted(ctx)
	if err != nil {
		return SubmitInputResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Bound the waits before taking any lock; SET LOCAL ends with the transaction.
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return SubmitInputResult{}, err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5s'"); err != nil {
		return SubmitInputResult{}, err
	}
	q := store.New(tx)
	run, err := q.GetRunByIDForUpdate(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SubmitInputResult{}, ErrRunNotFound
	}
	if err != nil {
		return SubmitInputResult{}, err
	}
	if run.UserID != userID {
		return SubmitInputResult{}, ErrRunNotFound
	}
	// A cross-check child never asks the owner anything.
	if run.Kind == runkind.CrossCheck {
		return SubmitInputResult{}, ErrRunNotAwaitingInput
	}
	if opts.Precondition != nil {
		if err := opts.Precondition(ctx, q, run); err != nil {
			return SubmitInputResult{}, err
		}
	}
	if opts.Mode == AnswerRequired {
		_, err := q.GetAnswerSubmissionReceipt(ctx, store.GetAnswerSubmissionReceiptParams{RunID: runID, QuestionID: questionID})
		switch {
		case err == nil:
			return SubmitInputResult{}, ErrAnswerAlreadySubmitted
		case !errors.Is(err, pgx.ErrNoRows):
			return SubmitInputResult{}, err
		}
	}
	if run.Status != "awaiting_input" {
		return SubmitInputResult{}, ErrRunNotAwaitingInput
	}
	if !run.OpenQuestionID.Valid || run.OpenQuestionID.String == "" || questionID != run.OpenQuestionID.String {
		return SubmitInputResult{}, ErrStaleAnswer
	}
	_, err = q.InsertAnswerSubmissionReceipt(ctx, store.InsertAnswerSubmissionReceiptParams{
		RunID: runID, QuestionID: questionID,
		AnswerLabel: pgtype.Text{String: opts.Label, Valid: opts.Label != ""},
	})
	switch {
	case err == nil:
	case errors.Is(err, pgx.ErrNoRows):
		// ON CONFLICT DO NOTHING returned no row: a receipt already exists.
		if opts.Mode == AnswerRequired {
			return SubmitInputResult{}, ErrAnswerAlreadySubmitted
		}
	default:
		return SubmitInputResult{}, err
	}
	body, err := json.Marshal(AnswerBody{QuestionID: questionID, Answers: orEmpty(answers)})
	if err != nil {
		return SubmitInputResult{}, fmt.Errorf("encode answer: %w", err)
	}
	res, err := submitAnswerOn(ctx, q, run, string(body))
	if err != nil {
		return SubmitInputResult{}, err
	}
	// EVERY COMMIT error is uncertain, pgx.ErrTxCommitRollback and *pgconn.PgError included:
	// the caller reconciles rather than assuming the answer was not recorded.
	if err := tx.Commit(ctx); err != nil {
		return SubmitInputResult{}, fmt.Errorf("%w: %w", ErrCommitUncertain, err)
	}
	return res, nil
}
