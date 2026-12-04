-- +goose Up

-- Asana as an issue tracker kind (PRD #4765 A1, A4). Three additive changes.

-- 1. The kind CHECK admits 'asana' (it was created inline in 00424, so it carries the
-- default constraint name).
ALTER TABLE issue_tracker_connections DROP CONSTRAINT issue_tracker_connections_kind_check;
ALTER TABLE issue_tracker_connections
    ADD CONSTRAINT issue_tracker_connections_kind_check CHECK (kind IN ('youtrack', 'asana'));

-- 2. The workspace a connection is bound to (PRD #4765 SA2, A4): the Asana workspace gid,
-- NULL for a kind that has none. An Asana row must carry one.
ALTER TABLE issue_tracker_connections
    ADD COLUMN workspace_id text
        CONSTRAINT issue_tracker_connections_workspace_id_len CHECK (char_length(workspace_id) BETWEEN 1 AND 128);
ALTER TABLE issue_tracker_connections
    ADD CONSTRAINT issue_tracker_connections_asana_workspace CHECK (kind <> 'asana' OR workspace_id IS NOT NULL);

-- 3. Asana's missing per-project task number (PRD #4765 A1): uzi allocates iid, 1, 2, 3 ...
-- per (connection, Asana project), once per task gid. Keyed by the tracker, not by a repo, so
-- two repos linked to one project agree on a task's number and a repo that is removed and
-- listed again keeps its numbers. A number is never reused or released.
CREATE TABLE issue_tracker_task_refs (
    connection_id uuid NOT NULL REFERENCES issue_tracker_connections ON DELETE CASCADE,
    project_id    text NOT NULL CHECK (char_length(project_id) BETWEEN 1 AND 128),
    iid           bigint NOT NULL CHECK (iid >= 1),
    external_id   text NOT NULL CHECK (char_length(external_id) BETWEEN 1 AND 128),
    created_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (connection_id, project_id, iid),
    UNIQUE (connection_id, project_id, external_id)
);

-- +goose Down
DROP TABLE issue_tracker_task_refs;
-- A repo linked to an Asana connection names it through repos.issue_tracker_connection_id
-- (NO ACTION), and a link cannot be removed through the product, so the rollback unlinks
-- those repos itself: all six link columns together, as repos_issue_tracker_link_shape
-- requires. Their cached Asana issues stay, with their keys, as plain rows.
UPDATE repos
SET issue_tracker_connection_id = NULL,
    issue_tracker_project_id    = NULL,
    issue_tracker_project_short = NULL,
    eligibility_tag_id          = NULL,
    eligibility_tag_name        = NULL,
    issue_tracker_linked_at     = NULL
WHERE issue_tracker_connection_id IN (SELECT id FROM issue_tracker_connections WHERE kind = 'asana');
DELETE FROM issue_tracker_connections WHERE kind = 'asana';
ALTER TABLE issue_tracker_connections DROP CONSTRAINT issue_tracker_connections_asana_workspace;
ALTER TABLE issue_tracker_connections DROP COLUMN workspace_id;
ALTER TABLE issue_tracker_connections DROP CONSTRAINT issue_tracker_connections_kind_check;
ALTER TABLE issue_tracker_connections
    ADD CONSTRAINT issue_tracker_connections_kind_check CHECK (kind IN ('youtrack'));
