-- Answer submission receipts and the Slack anchor lock (PRD #4847 module 2).

-- name: InsertAnswerSubmissionReceipt :one
-- Records that an answer for (run, question) was accepted. The primary key makes the
-- insert the arbiter between racing submits: exactly one inserts and gets the row back,
-- the loser gets no row (pgx.ErrNoRows) and treats that as already submitted.
INSERT INTO answer_submission_receipts (run_id, question_id, answer_label)
VALUES (@run_id, @question_id, sqlc.narg(answer_label)::text)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetAnswerSubmissionReceipt :one
SELECT * FROM answer_submission_receipts WHERE run_id = @run_id AND question_id = @question_id;

-- name: LockSlackRunMessageForUpdate :one
-- Row-locks the run's Slack anchor for the rest of the caller's transaction, so a
-- precondition read of the anchor coordinates cannot race a re-card that replaces them.
SELECT * FROM slack_run_messages WHERE run_id = @run_id FOR UPDATE;
