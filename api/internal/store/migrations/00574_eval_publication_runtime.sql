-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE eval_publication_settings
    ADD COLUMN reservation_retry_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN reservation_reason text;

ALTER TABLE eval_publications
    ADD COLUMN repository_visibility text CHECK (repository_visibility IN ('public', 'private', 'internal')),
    ADD COLUMN pr_id bigint CHECK (pr_id > 0),
    ADD COLUMN pr_node_id text,
    ADD COLUMN cleanup_verified boolean NOT NULL DEFAULT false;

-- +goose StatementBegin
CREATE FUNCTION fn_revoke_disabled_repo_eval_publications() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE eval_publication_settings s SET cancelled_at = clock_timestamp()
    FROM evals e
    WHERE s.eval_id = e.id AND e.repo_id = NEW.id AND e.confirmed_at IS NOT NULL
      AND s.cancelled_at IS NULL;
    UPDATE eval_publications
    SET authority_revoked_at = clock_timestamp(), generation = generation + 1,
        next_attempt_at = clock_timestamp()
    WHERE repo_id = NEW.id AND slot IS NOT NULL AND authority_revoked_at IS NULL;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER repos_disable_eval_publications
    AFTER UPDATE OF enabled ON repos
    FOR EACH ROW WHEN (OLD.enabled AND NOT NEW.enabled)
    EXECUTE FUNCTION fn_revoke_disabled_repo_eval_publications();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION fn_revoke_deleted_eval_publications() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE eval_publications
    SET authority_revoked_at = clock_timestamp(), generation = generation + 1,
        stage = CASE WHEN stage IN ('ref_pending', 'draft_pending', 'manual_cleanup') THEN stage ELSE 'cleanup_pending' END,
        reason = CASE WHEN stage = 'reserved' THEN 'authority_revoked_before_ref' ELSE reason END,
        next_attempt_at = clock_timestamp()
    WHERE eval_id = OLD.id AND slot IS NOT NULL AND authority_revoked_at IS NULL;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

-- +goose Down
SET LOCAL lock_timeout = '5s';
LOCK TABLE eval_publications IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_publications WHERE slot IS NOT NULL) THEN
        RAISE EXCEPTION 'refusing to roll back 00574: eval publication custody remains';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP TRIGGER repos_disable_eval_publications ON repos;
DROP FUNCTION fn_revoke_disabled_repo_eval_publications();
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION fn_revoke_deleted_eval_publications() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE eval_publications
    SET authority_revoked_at = clock_timestamp(), generation = generation + 1,
        stage = CASE WHEN stage IN ('ref_pending', 'draft_pending', 'manual_cleanup') THEN stage ELSE 'cleanup_pending' END,
        next_attempt_at = clock_timestamp()
    WHERE eval_id = OLD.id AND slot IS NOT NULL AND authority_revoked_at IS NULL;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
ALTER TABLE eval_publications
    DROP COLUMN cleanup_verified, DROP COLUMN pr_node_id, DROP COLUMN pr_id, DROP COLUMN repository_visibility;
ALTER TABLE eval_publication_settings DROP COLUMN reservation_reason, DROP COLUMN reservation_retry_at;
