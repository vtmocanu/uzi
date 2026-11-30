-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

-- An older confirm query never stamps this acknowledgement. Legacy configs
-- carry no pairwise maximum and are unaffected.
LOCK TABLE runs IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE evals ADD CONSTRAINT eval_pairwise_confirmed_check CHECK (
    confirmed_at IS NULL OR NOT (grade_config ? 'max_pairwise_runs')
    OR grade_config @> '{"pairwise_confirmed":true}'::jsonb
);

ALTER TABLE eval_gradings
    ADD COLUMN mode text NOT NULL DEFAULT 'single',
    ADD COLUMN comparison_order integer NOT NULL DEFAULT 0,
    ADD CONSTRAINT eval_gradings_mode_order CHECK (
        (mode = 'single' AND comparison_order = 0) OR
        (mode = 'pairwise' AND comparison_order IN (1, 2) AND run_id IS NOT NULL)
    ),
    DROP CONSTRAINT eval_gradings_pkey,
    ADD PRIMARY KEY (eval_id, trial_id, reviewer, mode, comparison_order);

CREATE TABLE eval_preferences (
    eval_id uuid NOT NULL REFERENCES evals(id) ON DELETE CASCADE,
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 1 AND 3),
    reviewer text NOT NULL CHECK (reviewer IN ('lead', 'cross')),
    comparison_order integer NOT NULL CHECK (comparison_order IN (1, 2)),
    x_trial_id uuid REFERENCES eval_trials(id) ON DELETE CASCADE,
    y_trial_id uuid REFERENCES eval_trials(id) ON DELETE CASCADE,
    run_id uuid UNIQUE REFERENCES eval_gradings(run_id) ON DELETE CASCADE,
    skip_reason text CHECK (skip_reason IN (
        'missing_trial', 'trial_failed', 'trial_ungraded', 'artifact_mismatch',
        'diff_exceeds_budget', 'reviewer_unavailable', 'spend_threshold', 'cancelled'
    )),
    PRIMARY KEY (eval_id, ordinal, reviewer, comparison_order),
    CHECK ((run_id IS NULL) <> (skip_reason IS NULL)),
    CHECK (run_id IS NULL OR (x_trial_id IS NOT NULL AND y_trial_id IS NOT NULL)),
    CHECK (x_trial_id <> y_trial_id)
);

-- Every requested ordinal has two keys per configured reviewer, including
-- ordinals requested by only one candidate.
CREATE VIEW eval_expected_preferences AS
SELECT e.id AS eval_id, ord.ordinal, roles.reviewer, orders.comparison_order,
       CASE orders.comparison_order WHEN 1 THEN ta.id ELSE tb.id END AS x_trial_id,
       CASE orders.comparison_order WHEN 1 THEN tb.id ELSE ta.id END AS y_trial_id
FROM evals e
JOIN eval_candidates a ON a.eval_id = e.id AND a.label = 'a'
JOIN eval_candidates b ON b.eval_id = e.id AND b.label = 'b'
CROSS JOIN LATERAL generate_series(1, greatest(a.trials, b.trials)) AS ord(ordinal)
CROSS JOIN (SELECT 'lead'::text AS reviewer UNION ALL SELECT 'cross'::text) AS roles
CROSS JOIN (SELECT 1::integer AS comparison_order UNION ALL SELECT 2::integer) AS orders
LEFT JOIN eval_trials ta ON ta.candidate_id = a.id AND ta.ordinal = ord.ordinal
LEFT JOIN eval_trials tb ON tb.candidate_id = b.id AND tb.ordinal = ord.ordinal
WHERE (e.grade_config ->> 'max_pairwise_runs')::integer > 0
  AND (roles.reviewer = 'lead' OR e.grade_config ? 'cross_reviewer');

-- +goose StatementBegin
CREATE FUNCTION fn_eval_grade_run_protocol_admits(caps text[], engine text, provider_bound boolean, grade_run_id uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT fn_eval_grade_protocol_admits(caps, engine, provider_bound) AND (
        COALESCE('eval_grade_pairwise_v1' = ANY(caps), false) OR NOT EXISTS (
            SELECT 1 FROM eval_gradings WHERE run_id = grade_run_id AND mode = 'pairwise'
        )
    );
$$;
-- +goose StatementEnd

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';
LOCK TABLE runs, evals, eval_gradings, eval_preferences IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runs WHERE kind = 'eval_grade')
       OR EXISTS (SELECT 1 FROM evals WHERE grade_config IS NOT NULL)
       OR EXISTS (SELECT 1 FROM eval_gradings WHERE mode = 'pairwise')
       OR EXISTS (SELECT 1 FROM eval_preferences) THEN
        RAISE EXCEPTION 'refusing grading rollback: grading configuration or run history remains';
    END IF;
END;
$$;
-- +goose StatementEnd

ALTER TABLE evals DROP CONSTRAINT eval_pairwise_confirmed_check;
DROP FUNCTION fn_eval_grade_run_protocol_admits(text[], text, boolean, uuid);
DROP VIEW eval_expected_preferences;
DROP TABLE eval_preferences;
ALTER TABLE eval_gradings
    DROP CONSTRAINT eval_gradings_pkey,
    DROP CONSTRAINT eval_gradings_mode_order,
    DROP COLUMN comparison_order,
    DROP COLUMN mode,
    ADD PRIMARY KEY (eval_id, trial_id, reviewer);
