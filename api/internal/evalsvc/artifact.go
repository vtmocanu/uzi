package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const ArtifactDiffTooLarge = "diff_too_large"

var (
	ErrStaleClaim       = errors.New("eval_stale_claim")
	ErrArtifactConflict = errors.New("eval_artifact_conflict")
	ErrTrialDeadline    = errors.New("eval_trial_deadline")
)

// ArtifactUpload carries either the patch and pack or a size-only outcome.
// For a payload, the transport checks framing and the service derives the sizes.
type ArtifactUpload struct {
	ClaimGeneration                       int64
	BaseSHA, HeadSHA, TreeSHA, NeutralSHA string
	Patch, Pack                           []byte
	Outcome                               string
	PatchSize, PackSize                   int64
	PublicationScanProof                  string
}

type ArtifactReceipt struct {
	ID uuid.UUID `json:"receipt_id"`
}

func (a ArtifactUpload) validate(ctx context.Context) (ArtifactUpload, string, error) {
	switch a.Outcome {
	case "":
		if !fullSHA.MatchString(a.HeadSHA) || a.HeadSHA == "0000000000000000000000000000000000000000" {
			return a, "", ErrInvalidRequest
		}
		if err := evalartifact.Validate(ctx, a.Patch, a.Pack, a.BaseSHA, a.TreeSHA, a.NeutralSHA); err != nil {
			return a, "", err
		}
		a.PatchSize, a.PackSize = int64(len(a.Patch)), int64(len(a.Pack))
		// An empty patch is a valid frozen artifact and must survive a Patch read.
		if a.Patch == nil {
			a.Patch = []byte{}
		}
	case ArtifactDiffTooLarge:
		if len(a.Patch) != 0 || len(a.Pack) != 0 || a.BaseSHA != "" || a.HeadSHA != "" ||
			a.TreeSHA != "" || a.NeutralSHA != "" || a.PatchSize < 0 || a.PackSize < 0 ||
			(a.PatchSize <= evalartifact.MaxPatchBytes && a.PackSize <= evalartifact.MaxPackBytes) {
			return a, "", ErrInvalidRequest
		}
		a.Patch, a.Pack = nil, nil
	default:
		return a, "", ErrInvalidRequest
	}
	// Hash each byte stream separately to bind its boundary without copying it.
	digest, err := digestJSON(struct {
		SHAs     [4]string
		Outcome  string
		Sizes    [2]int64
		Contents [2][sha256.Size]byte
	}{
		SHAs:     [4]string{a.BaseSHA, a.HeadSHA, a.TreeSHA, a.NeutralSHA},
		Outcome:  a.Outcome,
		Sizes:    [2]int64{a.PatchSize, a.PackSize},
		Contents: [2][sha256.Size]byte{sha256.Sum256(a.Patch), sha256.Sum256(a.Pack)},
	})
	return a, digest, err
}

func verifyFrozenEvalArtifact(ctx context.Context, trial store.EvalTrial) (digest, neutral string, err error) {
	identity := evalartifact.NeutralName + " <" + evalartifact.NeutralEmail + "> " + evalartifact.NeutralDate + "\n"
	commit := "tree " + trial.TreeSha.String + "\nparent " + trial.BaseSha +
		"\nauthor " + identity + "committer " + identity + "\n" + evalartifact.NeutralMessage
	neutral = plumbing.ComputeHash(plumbing.CommitObject, []byte(commit)).String()
	upload := ArtifactUpload{
		BaseSHA: trial.BaseSha, HeadSHA: trial.HeadSha.String, TreeSHA: trial.TreeSha.String,
		NeutralSHA: neutral, Patch: trial.Patch, Pack: trial.NeutralPack,
	}
	_, digest, err = upload.validate(ctx)
	if err != nil {
		return "", "", err
	}
	if !trial.ArtifactDigest.Valid || digest != trial.ArtifactDigest.String {
		return "", "", ErrArtifactConflict
	}
	return digest, neutral, nil
}

func (a ArtifactUpload) publicationScanDigest(runID uuid.UUID, digest string) string {
	if a.Outcome == "" && a.PublicationScanProof == fmt.Sprintf("v1:%s:%d:%s", runID, a.ClaimGeneration, digest) {
		return digest
	}
	return ""
}

// IngestArtifact freezes an eval trial's first accepted artifact or returns its
// receipt after an exact retry. The worker must flush its result messages first.
func (s *Service) IngestArtifact(ctx context.Context, worker store.Worker, runID uuid.UUID, req ArtifactUpload) (ArtifactReceipt, error) {
	if worker.ID == uuid.Nil || runID == uuid.Nil || req.ClaimGeneration <= 0 {
		return ArtifactReceipt{}, ErrInvalidRequest
	}
	req, digest, err := req.validate(ctx)
	if err != nil {
		return ArtifactReceipt{}, err
	}
	status, reason := "completed", ""
	var patchSHA string
	if req.Outcome == ArtifactDiffTooLarge {
		status, reason = "failed", ArtifactDiffTooLarge
	} else {
		patchSHA = fmt.Sprintf("%x", sha256.Sum256(req.Patch))
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return ArtifactReceipt{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return ArtifactReceipt{}, err
	}
	q := s.q.WithTx(tx)
	current, err := q.GetWorkerForUpdate(ctx, worker.ID)
	if err != nil {
		return ArtifactReceipt{}, mapNotFound(err)
	}
	if current.UserID != worker.UserID || current.SnapshotRegisterNonce != worker.SnapshotRegisterNonce ||
		!bytes.Equal(current.TokenHash, worker.TokenHash) {
		return ArtifactReceipt{}, ErrStaleClaim
	}

	locked, err := lockTrialSettlement(ctx, q, current.UserID, runID)
	if err != nil {
		return ArtifactReceipt{}, err
	}
	run, trial := locked.run, locked.trial
	if run.WorkerID != pgconv.UUID(current.ID) || run.EgressProfileID.Valid != current.IsolatedLane ||
		(current.Ephemeral && current.EphemeralRunID != pgconv.UUID(runID)) {
		return ArtifactReceipt{}, ErrNotFound
	}
	if run.ClaimGeneration != req.ClaimGeneration || run.ClaimGeneration != 1 {
		return ArtifactReceipt{}, ErrStaleClaim
	}
	if trial.ArtifactReceiptID.Valid {
		if trial.ArtifactWorkerID != pgconv.UUID(current.ID) || trial.ArtifactClaimGeneration.Int64 != req.ClaimGeneration {
			return ArtifactReceipt{}, ErrStaleClaim
		}
		if trial.ArtifactDigest.String != digest {
			return ArtifactReceipt{}, ErrArtifactConflict
		}
		return ArtifactReceipt{ID: uuid.UUID(trial.ArtifactReceiptID.Bytes)}, nil
	}
	if locked.eval.Status != "running" || trial.Status != "running" || run.Status != "running" ||
		run.ClaimReleasedAt.Valid || run.StopKind.Valid || run.PauseRequestedAt.Valid ||
		run.CredentialSwitchRequestedAt.Valid {
		return ArtifactReceipt{}, ErrStaleClaim
	}
	if req.Outcome == "" && req.BaseSHA != trial.BaseSha {
		return ArtifactReceipt{}, ErrArtifactConflict
	}
	var expired bool
	if err := tx.QueryRow(ctx, "SELECT $1::timestamptz IS NULL OR clock_timestamp() >= $1", trial.WallDeadlineAt).Scan(&expired); err != nil {
		return ArtifactReceipt{}, err
	}
	if expired {
		return ArtifactReceipt{}, ErrTrialDeadline
	}

	if err := locked.settle(ctx, tx, q, current, status, reason, req.HeadSHA); err != nil {
		return ArtifactReceipt{}, err
	}
	receipt := ArtifactReceipt{ID: uuid.New()}
	const freeze = `UPDATE eval_trials SET artifact_receipt_id=$2, artifact_worker_id=$3,
		artifact_claim_generation=$4, artifact_digest=$5, head_sha=NULLIF($6,''), tree_sha=NULLIF($7,''),
		patch=$8, patch_sha256=NULLIF($9,''), patch_size=$10, neutral_pack=$11,
		publication_scan_digest=NULLIF($12,''), publication_scanned_at=CASE WHEN $12 <> '' THEN clock_timestamp() END
		WHERE id=$1 AND artifact_receipt_id IS NULL AND usage_finalized_at IS NOT NULL`
	tag, err := tx.Exec(ctx, freeze, trial.ID, receipt.ID, worker.ID, req.ClaimGeneration,
		digest, req.HeadSHA, req.TreeSHA, req.Patch, patchSHA, req.PatchSize, req.Pack, req.publicationScanDigest(runID, digest))
	if err != nil {
		return ArtifactReceipt{}, err
	}
	if tag.RowsAffected() != 1 {
		return ArtifactReceipt{}, ErrArtifactConflict
	}
	if err := trimIfEvalTerminal(ctx, tx, locked.eval.ID, locked.eval.OwnerUserID); err != nil {
		return ArtifactReceipt{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ArtifactReceipt{}, err
	}
	return receipt, nil
}
