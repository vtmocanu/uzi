-- +goose NO TRANSACTION
-- +goose Up

-- PRD #4847: a Slack gate claim correlates with the verdict input it enqueued through
-- run_user_inputs.client_ref. Unique where set, so one claim id can never enqueue two
-- inputs. The build scans run_user_inputs, so it runs outside the column-add
-- transaction and concurrently. Drop our owned index first: retrying an interrupted
-- concurrent build must replace an invalid index rather than silently keeping it.
DROP INDEX CONCURRENTLY IF EXISTS run_user_inputs_client_ref_key;
CREATE UNIQUE INDEX CONCURRENTLY run_user_inputs_client_ref_key
    ON run_user_inputs (client_ref)
    WHERE client_ref IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS run_user_inputs_client_ref_key;
