package evalsvc

import (
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/evalsvc/stats"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type comparisonSnapshotTrials struct {
	key   comparisonSnapshot
	evals []*comparisonEval
	sides [2]comparisonSide
}

type comparisonSide struct {
	count     CandidateReport
	graded    bool
	infra     []uuid.UUID
	noQuality []uuid.UUID
	stopped   []ComparisonStoppedTrial
	quality   comparisonMean
	cost      comparisonMean
	active    comparisonMean
}

type comparisonMean struct {
	sum float64
	n   int
}

func (m *comparisonMean) add(value float64) {
	m.sum += value
	m.n++
}

func compareIssues(result Comparison, evals map[uuid.UUID]*comparisonEval, ids []uuid.UUID) (Comparison, error) {
	// Preserve the query order for snapshot recency and deterministic bootstrap inputs.
	snapshotsByIssue := make(map[comparisonIssue][]*comparisonSnapshotTrials)
	var issues []comparisonIssue
	for _, id := range ids {
		e := evals[id]
		snapshots := snapshotsByIssue[e.Issue]
		if len(snapshots) == 0 {
			issues = append(issues, e.Issue)
		}
		var snapshot *comparisonSnapshotTrials
		for _, existing := range snapshots {
			if existing.key == e.Snapshot {
				snapshot = existing
				break
			}
		}
		if snapshot == nil {
			snapshot = &comparisonSnapshotTrials{key: e.Snapshot}
			snapshotsByIssue[e.Issue] = append(snapshots, snapshot)
		}
		snapshot.evals = append(snapshot.evals, e)
		if err := snapshot.add(e, result.Candidates[0].Fingerprint); err != nil {
			return Comparison{}, err
		}
	}

	slices.SortFunc(issues, func(a, b comparisonIssue) int {
		if order := slices.Compare(a.Repo[:], b.Repo[:]); order != 0 {
			return order
		}
		switch {
		case a.IID < b.IID:
			return -1
		case a.IID > b.IID:
			return 1
		default:
			return 0
		}
	})
	var quality, cost, active []float64
	for _, issue := range issues {
		snapshot := result.chooseSnapshot(snapshotsByIssue[issue])
		if snapshot == nil {
			continue
		}
		for _, e := range snapshot.evals {
			result.EvalIDs = append(result.EvalIDs, e.ID)
		}
		a, b := snapshot.sides[0], snapshot.sides[1]
		for i, side := range snapshot.sides {
			candidate := &result.Candidates[i]
			candidate.Passes += side.count.Passes
			candidate.N += side.count.Denominator
			candidate.Ungraded += side.count.Ungraded
			candidate.Pending += side.count.Pending
			candidate.InfrastructureFailures = append(candidate.InfrastructureFailures, side.infra...)
			candidate.QualityExcludedTrials = append(candidate.QualityExcludedTrials, side.noQuality...)
			candidate.StoppedTrials = append(candidate.StoppedTrials, side.stopped...)
		}
		quality = appendPairedDifference(quality, a.quality, b.quality)
		cost = appendPairedDifference(cost, a.cost, b.cost)
		active = appendPairedDifference(active, a.active, b.active)
	}

	for i := range result.Candidates {
		candidate := &result.Candidates[i]
		candidate.PassInterval = stats.Wilson(candidate.Passes, candidate.N)
		if candidate.N > 0 {
			passRate := float64(candidate.Passes) / float64(candidate.N)
			candidate.PassRate = &passRate
		}
	}
	seed := comparisonSeed(ids)
	result.Quality = result.metric(quality, seed, true)
	result.CostUSD = result.metric(cost, seed, false)
	result.ActiveMS = result.metric(active, seed, false)
	return result, nil
}

func (c *Comparison) chooseSnapshot(snapshots []*comparisonSnapshotTrials) *comparisonSnapshotTrials {
	if len(snapshots) == 1 {
		return snapshots[0]
	}
	var chosen *comparisonSnapshotTrials
	for _, snapshot := range snapshots {
		if chosen == nil && snapshot.sides[0].graded && snapshot.sides[1].graded {
			chosen = snapshot
			break
		}
	}
	for _, snapshot := range snapshots {
		if snapshot == chosen {
			continue
		}
		for _, e := range snapshot.evals {
			reason := "superseded_snapshot"
			if chosen == nil {
				reason = "no_paired_graded_snapshot"
			}
			c.exclude(e, reason)
		}
	}
	return chosen
}

func (s *comparisonSnapshotTrials) add(e *comparisonEval, firstFingerprint string) error {
	firstID := e.Candidates[0].ID
	if e.Candidates[0].Fingerprint != firstFingerprint {
		firstID = e.Candidates[1].ID
	}
	for _, trial := range e.Trials {
		side := &s.sides[1]
		if trial.CandidateID == firstID {
			side = &s.sides[0]
		}
		if err := side.addTrial(trial, e.Cross, e.Status); err != nil {
			return err
		}
	}
	return nil
}

func (s *comparisonSide) addTrial(row store.ListEvalComparisonTrialsRow, cross bool, evalStatus string) error {
	if row.Status == "infra_failure" {
		s.infra = append(s.infra, row.ID)
		return nil
	}

	pair := trialGradeResults{lead: evalgrade.Result{Verdict: row.LeadVerdict}, cross: evalgrade.Result{Verdict: row.CrossVerdict}}
	verdict := pair.verdict(cross)
	if verdict == "" && (evalStatus == "completed" || evalStatus == "cancelled" || evalStatus == "failed") {
		verdict = "unknown"
	}
	trial := TrialView{Status: row.Status}
	if row.PatchSize.Valid {
		trial.PatchSize = &row.PatchSize.Int64
	}
	if row.FailureReason.Valid {
		reason := publicTrialFailureReason(row.FailureReason.String)
		trial.FailureReason = &reason
		if trial.Status == "not_started" {
			s.stopped = append(s.stopped, ComparisonStoppedTrial{ID: row.ID, Reason: reason})
		}
	}
	countGradedTrial(&s.count, trial, verdict)

	if row.ActiveMs.Valid {
		s.active.add(float64(row.ActiveMs.Int64))
	}
	if row.CostStatus.String == "metered" && row.CostUsd.Valid {
		cost, err := row.CostUsd.Float64Value()
		if err != nil {
			return err
		}
		s.cost.add(cost.Float64)
	}
	if trial.Status != "completed" || trial.PatchSize == nil || *trial.PatchSize <= 0 {
		return nil
	}
	s.graded = s.graded || verdict == "pass" || verdict == "fail"
	if row.LeadVerdict == "" {
		return nil
	}
	quality, ok, err := comparisonQuality(row.LeadScores)
	if err != nil {
		return err
	}
	if ok && (verdict == "pass" || verdict == "fail") {
		s.quality.add(quality)
	} else if !ok {
		s.noQuality = append(s.noQuality, row.ID)
	}
	return nil
}

func comparisonQuality(raw []byte) (float64, bool, error) {
	var scores [6]*int
	if err := json.Unmarshal(raw, &scores); err != nil {
		return 0, false, err
	}
	var sum int
	for _, score := range scores {
		if score == nil || *score < 1 || *score > 5 {
			return 0, false, nil
		}
		sum += *score
	}
	return float64(sum) / float64(len(scores)), true, nil
}

func appendPairedDifference(differences []float64, a, b comparisonMean) []float64 {
	if a.n == 0 || b.n == 0 {
		return differences
	}
	return append(differences, a.sum/float64(a.n)-b.sum/float64(b.n))
}

func (c *Comparison) metric(differences []float64, seed [32]byte, higherIsBetter bool) ComparisonMetric {
	metric := ComparisonMetric{Paired: stats.Bootstrap(differences, seed), Status: "insufficient data"}
	if metric.Paired.Separated() {
		metric.Status = "separated"
		better := 1
		if (*metric.Mean > 0) == higherIsBetter {
			better = 0
		}
		metric.BetterCandidate = c.Candidates[better].Label
	}
	return metric
}
