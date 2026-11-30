-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #4847 module 2: durable state for Slack modal answers and gate claims.
--
-- answer_submission_receipts: one row per (run, question) the first time an answer for
-- that question is accepted, written in the same transaction as the run_user_inputs
-- row. A Required submit that finds a receipt is refused as already submitted; a
-- RecordOnly submit (the threaded-reply path) writes the receipt but is never refused.
CREATE TABLE answer_submission_receipts (
    run_id       uuid        NOT NULL REFERENCES runs ON DELETE CASCADE,
    question_id  text        NOT NULL,
    answer_label text        NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, question_id)
);

-- Gate claim columns on the Slack anchor. A claim moves gate_state to 'submitting' and
-- records what it claimed, the state to restore, when, under which id, and the gate
-- revision the verdict was decided against. gate_claim_id correlates with
-- run_user_inputs.client_ref so a reconciler can tell whether the verdict input landed.
ALTER TABLE slack_run_messages
    ADD COLUMN gate_claim_kind         text,
    ADD COLUMN gate_claim_prior_state  text,
    ADD COLUMN gate_claimed_at         timestamptz,
    ADD COLUMN gate_claim_id           uuid,
    ADD COLUMN gate_decided_revision   bigint;

-- Every existing writer stores only open, reject_pending or revise_pending (or NULL),
-- so these validate against current rows.
ALTER TABLE slack_run_messages
    ADD CONSTRAINT slack_run_messages_gate_state_check
        CHECK (gate_state IS NULL OR gate_state IN ('open', 'reject_pending', 'revise_pending', 'submitting')),
    ADD CONSTRAINT slack_run_messages_gate_claim_kind_check
        CHECK (gate_claim_kind IS NULL OR gate_claim_kind IN ('approve', 'revise', 'reject')),
    ADD CONSTRAINT slack_run_messages_gate_claim_prior_state_check
        CHECK (gate_claim_prior_state IS NULL OR gate_claim_prior_state IN ('open', 'reject_pending', 'revise_pending')),
    ADD CONSTRAINT slack_run_messages_gate_submitting_claim_check
        CHECK (gate_state IS DISTINCT FROM 'submitting'
               OR (gate_claim_kind IS NOT NULL AND gate_claim_prior_state IS NOT NULL
                   AND gate_claimed_at IS NOT NULL AND gate_claim_id IS NOT NULL));

-- Correlation key between a claim and the verdict input it enqueued. The unique index
-- is built by the next migration, outside a transaction.
ALTER TABLE run_user_inputs ADD COLUMN client_ref uuid;

-- +goose Down
SET LOCAL lock_timeout = '5s';
LOCK TABLE slack_run_messages;

-- 'submitting' is unknown to the older code. A claim whose verdict already landed, or
-- whose gate has moved on, is cleared (the gate anchor is dropped, as after a gate
-- close). A claim that never reached the run is restored to the state it claimed from.
UPDATE slack_run_messages srm
SET gate_ts = NULL, gate_state = NULL
WHERE srm.gate_state = 'submitting'
  AND (EXISTS (SELECT 1 FROM run_user_inputs i
               WHERE i.run_id = srm.run_id AND i.client_ref = srm.gate_claim_id)
       OR NOT EXISTS (SELECT 1 FROM runs r
                      WHERE r.id = srm.run_id AND r.status = 'awaiting_approval')
       OR EXISTS (SELECT 1 FROM runs r
                  WHERE r.id = srm.run_id AND r.gate_revision <> COALESCE(srm.gate_revision, 0)));

UPDATE slack_run_messages
SET gate_state = gate_claim_prior_state
WHERE gate_state = 'submitting';

ALTER TABLE slack_run_messages
    DROP CONSTRAINT slack_run_messages_gate_submitting_claim_check,
    DROP CONSTRAINT slack_run_messages_gate_claim_prior_state_check,
    DROP CONSTRAINT slack_run_messages_gate_claim_kind_check,
    DROP CONSTRAINT slack_run_messages_gate_state_check,
    DROP COLUMN gate_decided_revision,
    DROP COLUMN gate_claim_id,
    DROP COLUMN gate_claimed_at,
    DROP COLUMN gate_claim_prior_state,
    DROP COLUMN gate_claim_kind;
ALTER TABLE run_user_inputs DROP COLUMN client_ref;
DROP TABLE answer_submission_receipts;
