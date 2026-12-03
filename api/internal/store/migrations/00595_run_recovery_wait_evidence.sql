-- Issue #4918: diagnostics-only evidence for an adoption-refusal park. A recovery_wait park at
-- retained_recovery_adoption_failed with recovery_wait_detail secret_remediation_active or
-- remediation_proof_unknown may carry a closed-set reason and one redacted finding record from the
-- worker. The api stores it AFTER the park acknowledgement path (a best-effort job that runs once the
-- response is written), shows it only to the run owner on the single-run read, and never reads it
-- for any decision: recovery_wait_detail stays the only value Resume and every SQL fence read.
-- No path is ever stored. The migration number is a draft: it is renumbered above the live head at
-- landing.
--
-- recovery_wait_count is the park episode (runs.recovery_wait_count after the park's +1) the row
-- describes. The writer stamps it and the reader shows the row only while it equals the run's
-- current count, so a later park never shows an older park's evidence.
--
-- Creating the foreign key briefly takes SHARE ROW EXCLUSIVE on runs; the lock_timeout below
-- fails the migration after 5s rather than queueing every runs writer behind it. ON DELETE CASCADE
-- is right here because the data is diagnostic only and nothing gates on it, unlike the ADR-1296
-- custody tables, which refuse to lose their rows with the run.
--
-- The CHECKs below are mirrored by the worker-input validator in the api (recoveryWaitEvidenceOf in
-- workersvc); a change to either side changes both.
--
-- Down is LOSSY: it drops the stored diagnostics, and nothing gates on them.

-- +goose Up
SET LOCAL lock_timeout = '5s';
CREATE TABLE run_recovery_wait_evidence (
    run_id              uuid        PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    recovery_wait_count integer     NOT NULL,
    reason              text        NOT NULL,
    finding_commit      text,
    finding_detector    text,
    finding_rule_id     text,
    finding_attribution text,
    finding_variable    text,
    finding_more        integer,
    recorded_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT rrwe_count_check CHECK (recovery_wait_count > 0),
    CONSTRAINT rrwe_reason_check CHECK (
        reason IN ('finding_on_source', 'restricted_root_reachable', 'restricted_root_on_related_tip', 'proof_unavailable')
    ),
    CONSTRAINT rrwe_commit_check CHECK (finding_commit IS NULL OR finding_commit ~ '^[0-9a-f]{12}$'),
    CONSTRAINT rrwe_detector_check CHECK (finding_detector IS NULL OR finding_detector IN ('exact_value', 'gitleaks_rule')),
    CONSTRAINT rrwe_rule_id_check CHECK (finding_rule_id IS NULL OR finding_rule_id ~ '^[A-Za-z0-9._-]{1,64}$'),
    CONSTRAINT rrwe_attribution_check CHECK (
        finding_attribution IS NULL
        OR finding_attribution IN ('commit_hit', 'object_history', 'scanned_tip', 'path_change', 'detector_commit')
    ),
    CONSTRAINT rrwe_variable_check CHECK (finding_variable IS NULL OR finding_variable ~ '^[A-Z_][A-Z0-9_]{0,127}$'),
    CONSTRAINT rrwe_more_check CHECK (finding_more IS NULL OR finding_more BETWEEN 1 AND 999),
    -- A proof_unavailable record carries no finding at all.
    CONSTRAINT rrwe_proof_no_finding_check CHECK (
        reason <> 'proof_unavailable'
        OR num_nonnulls(finding_commit, finding_detector, finding_rule_id, finding_attribution, finding_variable, finding_more) = 0
    ),
    -- Every finding member rides a commit; a commit alone is a valid finding (a restricted root).
    CONSTRAINT rrwe_commit_required_check CHECK (
        num_nonnulls(finding_detector, finding_rule_id, finding_attribution, finding_variable, finding_more) = 0
        OR finding_commit IS NOT NULL
    ),
    -- detector, rule_id and attribution are all present or all absent.
    CONSTRAINT rrwe_detector_group_check CHECK (num_nulls(finding_detector, finding_rule_id, finding_attribution) IN (0, 3)),
    CONSTRAINT rrwe_more_detector_check CHECK (finding_more IS NULL OR finding_detector IS NOT NULL),
    CONSTRAINT rrwe_variable_rule_check CHECK (finding_variable IS NULL OR finding_rule_id IS NOT DISTINCT FROM 'uzi-run-env'),
    -- exact_value is exactly the two worker-owned rule ids.
    CONSTRAINT rrwe_exact_value_rule_check CHECK (
        finding_detector IS NULL
        OR ((finding_detector = 'exact_value') = (finding_rule_id IN ('uzi-run-env', 'uzi-provider-key')))
    ),
    -- detector_commit is exactly the gitleaks_rule attribution.
    CONSTRAINT rrwe_detector_commit_check CHECK (
        finding_detector IS NULL
        OR ((finding_attribution = 'detector_commit') = (finding_detector = 'gitleaks_rule'))
    )
);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS run_recovery_wait_evidence;
