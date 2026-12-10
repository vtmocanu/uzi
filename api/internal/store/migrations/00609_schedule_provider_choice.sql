-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Constant default and nullable columns need no heap rewrite. Keep the chosen
-- UUID even if the definition is deleted, so the schedule cannot inherit by accident.
ALTER TABLE run_schedules
    ADD COLUMN provider_choice_mode text,
    ADD COLUMN provider_choice_id uuid,
    ADD COLUMN dispatch_revision bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT run_schedules_provider_choice_check CHECK ((
        (provider_choice_mode IS NULL AND provider_choice_id IS NULL)
        OR (target IN ('issue', 'sweep') AND (
            (provider_choice_mode = 'named' AND provider_choice_id IS NOT NULL)
            OR (provider_choice_mode = 'vendor_only' AND provider_choice_id IS NULL)
        ))
    ) IS TRUE) NOT VALID;

-- A config change invalidates an observed dispatch, but provider repair is not
-- a new once occurrence and does not change its ledger key. Outcome, due-slot
-- and sibling-group updates are not config changes.
-- +goose StatementBegin
CREATE FUNCTION run_schedules_bump_dispatch_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.dispatch_revision := OLD.dispatch_revision;
    IF (OLD.status IS DISTINCT FROM 'active' AND NEW.status = 'active')
        OR ROW(
        NEW.user_id, NEW.repo_id, NEW.origin, NEW.catalog_slug,
        NEW.target, NEW.issue_iid, NEW.labels, NEW.prompt,
        NEW.ci_workflows, NEW.ci_artifacts, NEW.timing, NEW.cron_expr,
        NEW.run_at, NEW.timezone, NEW.auto_approve, NEW.wait_on_limit,
        NEW.mr_rework_enabled, NEW.enabled, NEW.max_issues, NEW.guidance,
        NEW.model, NEW.output_mode, NEW.override_subagent_model, NEW.remove_label_on_dispatch,
        NEW.capacity_limit, NEW.capacity_room_needed, NEW.harness, NEW.credential_override_mode,
        NEW.credential_override_secret_id, NEW.provider_choice_mode, NEW.provider_choice_id
    ) IS DISTINCT FROM ROW(
        OLD.user_id, OLD.repo_id, OLD.origin, OLD.catalog_slug,
        OLD.target, OLD.issue_iid, OLD.labels, OLD.prompt,
        OLD.ci_workflows, OLD.ci_artifacts, OLD.timing, OLD.cron_expr,
        OLD.run_at, OLD.timezone, OLD.auto_approve, OLD.wait_on_limit,
        OLD.mr_rework_enabled, OLD.enabled, OLD.max_issues, OLD.guidance,
        OLD.model, OLD.output_mode, OLD.override_subagent_model, OLD.remove_label_on_dispatch,
        OLD.capacity_limit, OLD.capacity_room_needed, OLD.harness, OLD.credential_override_mode,
        OLD.credential_override_secret_id, OLD.provider_choice_mode, OLD.provider_choice_id
    ) THEN
        NEW.dispatch_revision := OLD.dispatch_revision + 1;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER run_schedules_dispatch_revision BEFORE UPDATE ON run_schedules
FOR EACH ROW EXECUTE FUNCTION run_schedules_bump_dispatch_revision();

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TRIGGER run_schedules_dispatch_revision ON run_schedules;
DROP FUNCTION run_schedules_bump_dispatch_revision();
ALTER TABLE run_schedules
    DROP COLUMN dispatch_revision,
    DROP COLUMN provider_choice_id,
    DROP COLUMN provider_choice_mode;
