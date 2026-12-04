-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Issue #4869: bind a threaded Slack reply to the question payload its card displayed. The
-- migration number is a draft: it is renumbered above the live head at landing.
--
--   slack_run_messages.question_digest
--       the payload the recorded question card (question_id / question_ts) shows. Three states:
--         hex     the runquestion.Digest of the payload the recorded card renders
--         'none'  the sentinel (runquestion.NoPayloadDigest) for a card that renders no payload, so
--                 no answer may be bound to it
--         NULL    legacy or unknown (a row written before this column existed); the notifier treats
--                 it as untrusted and re-cards the question
--
-- Rollback order. If the column survives a rollback below this release, an older API can re-render
-- a question card in place, or write a new question onto a row still marked with the old digest,
-- without touching the column. Before the newer API serves again: first stop the older API and
-- verify its pods are gone and cannot restart (ArgoCD auto-sync paused, since selfHeal would scale a
-- pinned api back up; replicas 0; no pods listed); then run
--     UPDATE slack_run_messages SET question_digest = NULL WHERE question_digest IS NOT NULL;
-- then start the newer API and re-enable auto-sync. Clearing while an older writer can still edit
-- cards leaves the race open.
ALTER TABLE slack_run_messages ADD COLUMN question_digest text;

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE slack_run_messages DROP COLUMN IF EXISTS question_digest;
