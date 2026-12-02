package evalsvc

import (
	"context"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

type TrialHoldoutReport struct {
	Verdict        string  `json:"verdict"`
	Reason         *string `json:"reason,omitempty"`
	ElapsedMS      *int32  `json:"elapsed_ms,omitempty"`
	ArtifactDigest *string `json:"artifact_digest,omitempty"`
	TreeSHA        *string `json:"tree_sha,omitempty"`
}

func attachTrialHoldoutReport(ctx context.Context, db store.DBTX, owner, evalID uuid.UUID, cross, modelPending bool, models map[uuid.UUID]trialGradeResults, trials []TrialView) error {
	rows, err := db.Query(ctx, `SELECT o.trial_id,o.verdict,o.reason,o.elapsed_ms,a.artifact_digest,a.tree_sha
		FROM eval_trial_holdout_outcomes o JOIN evals e ON e.id=o.eval_id
		LEFT JOIN eval_holdout_attempts a ON a.id=o.attempt_id AND a.eval_id=o.eval_id AND a.trial_id=o.trial_id
		WHERE e.id=$1 AND e.owner_user_id=$2`, evalID, owner)
	if err != nil {
		return err
	}
	defer rows.Close()
	outcomes := make(map[uuid.UUID]*TrialHoldoutReport)
	for rows.Next() {
		var trialID uuid.UUID
		outcome := new(TrialHoldoutReport)
		if err := rows.Scan(&trialID, &outcome.Verdict, &outcome.Reason, &outcome.ElapsedMS,
			&outcome.ArtifactDigest, &outcome.TreeSHA); err != nil {
			return err
		}
		outcomes[trialID] = outcome
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range trials {
		t := &trials[i]
		model := models[t.ID].verdict(cross)
		if model != "" {
			t.ModelVerdict = &model
		}
		if t.Status != "completed" {
			continue
		}
		if model == "" {
			model = "unknown"
			if modelPending && t.PatchSize != nil && *t.PatchSize > 0 {
				model = "pending"
			}
			t.ModelVerdict = &model
		}
		t.Holdout = outcomes[t.ID]
		if t.Holdout == nil {
			t.Holdout = &TrialHoldoutReport{Verdict: "pending"}
		}
		verdict := joinedHoldoutVerdict(*t, model)
		t.JoinedVerdict = &verdict
	}
	return nil
}

func joinedHoldoutVerdict(t TrialView, model string) string {
	switch {
	case t.Holdout.Verdict != "pass" && t.Holdout.Verdict != "fail":
		return "ungraded"
	case t.PatchSize == nil || *t.PatchSize == 0:
		return "fail"
	case model != "pass" && model != "fail":
		return "ungraded"
	case model == "pass" && t.Holdout.Verdict == "pass":
		return "pass"
	default:
		return "fail"
	}
}

func countJoinedHoldoutTrial(count *CandidateReport, trial TrialView) {
	if trial.JoinedVerdict == nil {
		countGradedTrial(count, trial, "")
		return
	}
	switch *trial.JoinedVerdict {
	case "pass":
		count.Passes++
		count.Denominator++
	case "fail":
		count.Denominator++
	case "ungraded":
		count.Ungraded++
	}
}
