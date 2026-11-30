package evalsvc

import (
	"encoding/json"
	"errors"
	"math/big"
	"slices"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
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
	count       CandidateReport
	graded      bool
	infra       []uuid.UUID
	noQuality   []uuid.UUID
	stopped     []apitypes.EvalComparisonStoppedTrial
	quality     comparisonMean
	cost        comparisonMean
	unknownCost bool
	active      comparisonMean
}

type comparisonMean struct {
	sum big.Rat
	n   int
}

func (m *comparisonMean) add(value *big.Rat) {
	m.sum.Add(&m.sum, value)
	m.n++
}

func compareIssues(result apitypes.EvalComparison, evals map[uuid.UUID]*comparisonEval, ids []uuid.UUID, weights stats.WeightUnits, weightSource string) (apitypes.EvalComparison, error) {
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
			return apitypes.EvalComparison{}, err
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
	var quality, cost, active []*big.Rat
	var issueValues [][2]stats.IssueValues
	passPairs := 0
	for _, issue := range issues {
		snapshot := chooseComparisonSnapshot(&result, snapshotsByIssue[issue])
		if snapshot == nil {
			continue
		}
		for _, e := range snapshot.evals {
			result.EvalIDs = append(result.EvalIDs, e.ID)
		}
		a, b := snapshot.sides[0], snapshot.sides[1]
		var values [2]stats.IssueValues
		for i, side := range snapshot.sides {
			values[i] = stats.IssueValues{Quality: side.quality.mean(), CostUSD: side.cost.mean(),
				ActiveMS: side.active.mean(), UnknownCost: side.unknownCost}
			candidate := &result.Candidates[i]
			candidate.Passes += side.count.Passes
			candidate.N += side.count.Denominator
			candidate.Ungraded += side.count.Ungraded
			candidate.Pending += side.count.Pending
			candidate.InfrastructureFailures = append(candidate.InfrastructureFailures, side.infra...)
			candidate.QualityExcludedTrials = append(candidate.QualityExcludedTrials, side.noQuality...)
			candidate.StoppedTrials = append(candidate.StoppedTrials, side.stopped...)
		}
		issueValues = append(issueValues, values)
		quality = appendPairedDifference(quality, a.quality, b.quality)
		if !a.unknownCost && !b.unknownCost {
			cost = appendPairedDifference(cost, a.cost, b.cost)
		}
		if a.count.Denominator > 0 && b.count.Denominator > 0 {
			passPairs++
		}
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
	result.PassRateDifferenceStatus = "not assessed"
	if passPairs < 3 {
		result.PassRateDifferenceStatus = "insufficient data"
	}
	seed := comparisonSeed(result.EvalIDs)
	result.Quality = comparisonMetric(&result, quality, seed, true)
	result.CostUSD = comparisonMetric(&result, cost, seed, false)
	result.ActiveMS = comparisonMetric(&result, active, seed, false)
	labels := [2]string{result.Candidates[0].Label, result.Candidates[1].Label}
	estimates, tradeOff, composite := stats.Describe(issueValues, labels, weights, weightSource)
	result.TradeOff, result.Composite = tradeOff, composite
	for i, estimate := range estimates {
		result.Candidates[i].Estimates = estimate
	}
	return result, nil
}

func chooseComparisonSnapshot(c *apitypes.EvalComparison, snapshots []*comparisonSnapshotTrials) *comparisonSnapshotTrials {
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
			excludeComparisonEval(c, e, reason)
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
			s.stopped = append(s.stopped, apitypes.EvalComparisonStoppedTrial{ID: row.ID, Reason: reason})
		}
	}
	countGradedTrial(&s.count, trial, verdict)

	if row.ActiveMs.Valid {
		s.active.add(big.NewRat(row.ActiveMs.Int64, 1))
	}
	if row.CostStatus.String == "metered" && row.CostUsd.Valid {
		raw, err := row.CostUsd.MarshalJSON()
		if err != nil {
			return err
		}
		cost, ok := new(big.Rat).SetString(string(raw))
		if !ok {
			return errors.New("invalid metered trial cost")
		}
		s.cost.add(cost)
	} else if row.CostStatus.Valid {
		// A finalized subscription or unreported trial makes the candidate's
		// descriptive cost unknown even when other trials were metered.
		s.unknownCost = true
	}
	if trial.Status != "completed" || trial.PatchSize == nil || *trial.PatchSize <= 0 {
		return nil
	}
	s.graded = s.graded || verdict == "pass" || verdict == "fail"
	if row.LeadVerdict == "" {
		return nil
	}
	quality, err := comparisonQuality(row.LeadScores)
	if err != nil {
		return err
	}
	if quality != nil && (verdict == "pass" || verdict == "fail") {
		s.quality.add(quality)
	} else if quality == nil {
		s.noQuality = append(s.noQuality, row.ID)
	}
	return nil
}

func comparisonQuality(raw []byte) (*big.Rat, error) {
	var scores [6]*int
	if err := json.Unmarshal(raw, &scores); err != nil {
		return nil, err
	}
	var sum int
	for _, score := range scores {
		if score == nil || *score < 1 || *score > 5 {
			return nil, nil
		}
		sum += *score
	}
	return big.NewRat(int64(sum), int64(len(scores))), nil
}

func (m *comparisonMean) mean() *big.Rat {
	if m.n == 0 {
		return nil
	}
	return new(big.Rat).Quo(&m.sum, big.NewRat(int64(m.n), 1))
}

func appendPairedDifference(differences []*big.Rat, a, b comparisonMean) []*big.Rat {
	if a.n == 0 || b.n == 0 {
		return differences
	}
	aMean, bMean := a.mean(), b.mean()
	return append(differences, aMean.Sub(aMean, bMean))
}

func comparisonMetric(c *apitypes.EvalComparison, differences []*big.Rat, seed [32]byte, higherIsBetter bool) apitypes.EvalComparisonMetric {
	paired := stats.Bootstrap(differences, seed)
	metric := apitypes.EvalComparisonMetric{EvalPaired: paired.EvalPaired, Status: "insufficient data"}
	if direction := paired.Direction(); direction != 0 {
		metric.Status = "separated"
		better := 1
		if (direction > 0) == higherIsBetter {
			better = 0
		}
		metric.BetterCandidate = c.Candidates[better].Label
	}
	return metric
}
