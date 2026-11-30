package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	maxComparisonEvals         = 50
	comparisonDiscoveryTimeout = "2s"
)

type comparisonEval struct {
	ID          uuid.UUID
	CreatedAt   time.Time
	Issue       comparisonIssue
	Snapshot    comparisonSnapshot
	Status      string
	Fingerprint string
	Exclusion   string
	Cross       bool
	Candidates  []comparisonCandidate
	Trials      []store.ListEvalComparisonTrialsRow
}

type comparisonCandidate struct {
	ID          uuid.UUID `json:"id"`
	Label       string    `json:"label"`
	Fingerprint string    `json:"fingerprint"`
}

type comparisonIssue struct {
	Repo uuid.UUID
	IID  int64
}

type comparisonSnapshot struct {
	Digest string
	Base   string
}

// Compare accepts either 1–50 eval IDs or a SHA-256 configuration fingerprint.
// The first eligible explicit ID supplies labels. Candidate fingerprints
// establish the subtraction order independently of those labels.
func (s *Service) Compare(ctx context.Context, owner uuid.UUID, ids []uuid.UUID, fingerprint string) (apitypes.EvalComparison, error) {
	if (len(ids) == 0) == (fingerprint == "") || len(ids) > maxComparisonEvals || slices.Contains(ids, uuid.Nil) {
		return apitypes.EvalComparison{}, ErrInvalidRequest
	}
	if fingerprint != "" {
		if _, err := hex.DecodeString(fingerprint); err != nil || len(fingerprint) != sha256.Size*2 {
			return apitypes.EvalComparison{}, ErrInvalidRequest
		}
		fingerprint = strings.ToLower(fingerprint)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return apitypes.EvalComparison{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return apitypes.EvalComparison{}, err
	}
	q := s.q.WithTx(tx)
	evals, err := loadComparisonEvals(ctx, tx, q, owner, ids, fingerprint)
	if err != nil {
		return apitypes.EvalComparison{}, err
	}
	weights, weightSource, err := loadComparisonWeights(ctx, q, owner)
	if err != nil {
		return apitypes.EvalComparison{}, err
	}
	comparison := apitypes.EvalComparison{EvalIDs: []uuid.UUID{}, ExcludedEvals: []apitypes.EvalComparisonExclusion{}}
	matching := make(map[uuid.UUID]*comparisonEval, len(evals))
	selected := make([]uuid.UUID, 0, len(evals))
	for i := range evals {
		e := &evals[i]
		if e.Exclusion != "" {
			excludeComparisonEval(&comparison, e, e.Exclusion)
			continue
		}
		if comparison.Fingerprint == "" {
			comparison.Fingerprint = e.Fingerprint
			for j, candidate := range e.Candidates {
				comparison.Candidates[j] = apitypes.EvalComparisonCandidate{Label: candidate.Label, Fingerprint: candidate.Fingerprint,
					InfrastructureFailures: []uuid.UUID{}, QualityExcludedTrials: []uuid.UUID{}, StoppedTrials: []apitypes.EvalComparisonStoppedTrial{}}
			}
		}
		if e.Fingerprint != comparison.Fingerprint {
			excludeComparisonEval(&comparison, e, "fingerprint_mismatch")
			continue
		}
		matching[e.ID] = e
		selected = append(selected, e.ID)
	}
	if len(selected) == 0 {
		return compareIssues(comparison, matching, selected, weights, weightSource)
	}
	rows, err := q.ListEvalComparisonTrials(ctx, store.ListEvalComparisonTrialsParams{OwnerID: owner, Ids: selected})
	if err != nil {
		return apitypes.EvalComparison{}, err
	}
	for _, row := range rows {
		e := matching[row.EvalID]
		e.Trials = append(e.Trials, row)
	}
	if err := tx.Commit(ctx); err != nil {
		return apitypes.EvalComparison{}, err
	}
	slices.SortFunc(selected, func(a, b uuid.UUID) int { return compareEvalRecency(*matching[a], *matching[b]) })
	return compareIssues(comparison, matching, selected, weights, weightSource)
}

func excludeComparisonEval(c *apitypes.EvalComparison, e *comparisonEval, reason string) {
	c.ExcludedEvals = append(c.ExcludedEvals, apitypes.EvalComparisonExclusion{EvalID: e.ID, Reason: reason})
}

// setComparisonDiscoveryTimeout returns the previous setting so only the
// metadata search runs with the discovery-specific statement budget.
func setComparisonDiscoveryTimeout(ctx context.Context, tx pgx.Tx, timeout string) (string, error) {
	var previous string
	if err := tx.QueryRow(ctx, "SELECT current_setting('statement_timeout')").Scan(&previous); err != nil {
		return "", err
	}
	_, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", timeout)
	return previous, err
}

func loadComparisonEvals(ctx context.Context, tx pgx.Tx, q *store.Queries, owner uuid.UUID, ids []uuid.UUID, fingerprint string) ([]comparisonEval, error) {
	params := store.ListEvalComparisonMetadataParams{OwnerID: owner, Ids: ids}
	var previousTimeout string
	if fingerprint != "" {
		params.FingerprintFilter = pgtype.Text{String: fingerprint, Valid: true}
		var err error
		previousTimeout, err = setComparisonDiscoveryTimeout(ctx, tx, comparisonDiscoveryTimeout)
		if err != nil {
			return nil, err
		}
	}
	rows, err := q.ListEvalComparisonMetadata(ctx, params)
	if err != nil {
		if fingerprint != "" {
			return nil, comparisonDiscoveryError(err)
		}
		return nil, err
	}
	if fingerprint != "" {
		if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", previousTimeout); err != nil {
			return nil, err
		}
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	if len(rows) > maxComparisonEvals {
		return nil, fmt.Errorf("%w: fingerprint matches more than 50 evals, use explicit eval IDs", ErrInvalidRequest)
	}

	evals := make([]comparisonEval, 0, len(rows))
	for _, row := range rows {
		e := comparisonEval{
			ID: row.ID, CreatedAt: row.CreatedAt.Time, Issue: comparisonIssue{Repo: row.RepoID, IID: row.IssueIid},
			Snapshot: comparisonSnapshot{Digest: row.IssueDigest, Base: row.BaseSha}, Status: row.Status,
			Fingerprint: row.Fingerprint, Exclusion: row.Exclusion, Cross: row.CrossEnabled,
		}
		if err := json.Unmarshal(row.Candidates, &e.Candidates); err != nil {
			return nil, err
		}
		slices.SortFunc(e.Candidates, func(a, b comparisonCandidate) int {
			return strings.Compare(a.Fingerprint, b.Fingerprint)
		})
		evals = append(evals, e)
	}
	return orderComparisonEvals(evals, ids)
}

func comparisonDiscoveryError(err error) error {
	var pgErr *pgconn.PgError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &pgErr) && pgErr.Code == "57014" {
		return fmt.Errorf("%w: fingerprint discovery incomplete, use explicit eval IDs", ErrInvalidRequest)
	}
	return err
}

func orderComparisonEvals(evals []comparisonEval, ids []uuid.UUID) ([]comparisonEval, error) {
	if len(ids) == 0 {
		slices.SortFunc(evals, compareEvalRecency)
		return evals, nil
	}
	byID := make(map[uuid.UUID]comparisonEval, len(evals))
	for _, e := range evals {
		byID[e.ID] = e
	}
	ordered := make([]comparisonEval, 0, len(evals))
	seen := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		e, ok := byID[id]
		if !ok {
			return nil, ErrNotFound
		}
		seen[id] = true
		ordered = append(ordered, e)
	}
	return ordered, nil
}

func compareEvalRecency(a, b comparisonEval) int {
	if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
		return order
	}
	return bytes.Compare(b.ID[:], a.ID[:])
}

func comparisonSeed(ids []uuid.UUID) [32]byte {
	ordered := slices.Clone(ids)
	slices.SortFunc(ordered, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	raw := make([]byte, 0, len(ordered)*16)
	for _, id := range ordered {
		raw = append(raw, id[:]...)
	}
	return sha256.Sum256(raw)
}
