package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ErrPromptSummaryNotAppended reports that the failed arm could not append the run summary
// of a prompt_publication_unverified failure (#5157): no free seq, or the insert or the
// last_seq advance did not land at the live claim. SetState returns it (wrapped) before the
// fence transaction commits, so the failed transition rolls back and the worker's report is
// retried; the handler maps an unrecognized error to a 500 (retryable), never a 4xx.
var ErrPromptSummaryNotAppended = errors.New("prompt run summary not appended")

// promptSummaryAgent is the transcript agent attributed to the server-authored summary.
const promptSummaryAgent = "worker"

// promptSummaryLeadIn precedes the scrubbed summary text in the appended message.
const promptSummaryLeadIn = "Run summary (proposal not filed):\n\n"

// appendedPromptSummary is what a caller needs to broadcast the appended message after commit.
type appendedPromptSummary struct {
	seq     int32
	payload []byte
}

// appendPromptUnverifiedSummary appends the scrubbed, bounded run summary as one `text`
// message at the live claim generation, inside the caller's transaction (q is tx-bound).
// through is the worker's closed message frontier. There is no retry loop: any failure,
// including a seq collision, returns ErrPromptSummaryNotAppended (wrapped) or the database
// error, and the caller rolls the transaction back.
func appendPromptUnverifiedSummary(ctx context.Context, q Store, runID uuid.UUID, generation, through int64, text string) (appendedPromptSummary, error) {
	next, err := q.NextRunMessageSeqForGeneration(ctx, store.NextRunMessageSeqForGenerationParams{
		RunID: runID, ClaimGeneration: generation, Through: through,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return appendedPromptSummary{}, fmt.Errorf("%w: no live claim at generation %d", ErrPromptSummaryNotAppended, generation)
	}
	if err != nil {
		return appendedPromptSummary{}, err
	}
	if next > math.MaxInt32 {
		return appendedPromptSummary{}, fmt.Errorf("%w: seq %d exceeds the message seq range", ErrPromptSummaryNotAppended, next)
	}
	seq := int32(next) // #nosec G115 -- bounded by the MaxInt32 check above
	payload, err := json.Marshal(map[string]string{"text": promptSummaryLeadIn + text})
	if err != nil {
		return appendedPromptSummary{}, err
	}
	gen := pgtype.Int8{Int64: generation, Valid: true}
	ins, err := q.InsertRunMessage(ctx, store.InsertRunMessageParams{
		RunID: runID, Seq: seq, Kind: "text", Payload: payload, ClaimGeneration: gen,
		Agent: pgtype.Text{String: promptSummaryAgent, Valid: true},
	})
	if err != nil {
		return appendedPromptSummary{}, err
	}
	if !ins.GenerationLive || !ins.Inserted {
		return appendedPromptSummary{}, fmt.Errorf("%w: insert at seq %d (live=%t inserted=%t)", ErrPromptSummaryNotAppended, seq, ins.GenerationLive, ins.Inserted)
	}
	n, err := q.UpdateRunLastSeq(ctx, store.UpdateRunLastSeqParams{ID: runID, Seq: seq, QuietActivity: true, ClaimGeneration: gen})
	if err != nil {
		return appendedPromptSummary{}, err
	}
	if n != 1 {
		return appendedPromptSummary{}, fmt.Errorf("%w: last_seq advance matched %d rows", ErrPromptSummaryNotAppended, n)
	}
	return appendedPromptSummary{seq: seq, payload: payload}, nil
}
