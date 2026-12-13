package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/toolprofile"
)

// ClaimJob is the job block of a claim (PRD #1908): what a job runner needs to do the work and
// nothing about a repo. type is the job type the caller asked for, title/prompt are the caller's
// own words, and inputs are the named text documents attached to the job, in ordinal order.
type ClaimJob struct {
	Type   string          `json:"type"`
	Title  string          `json:"title"`
	Prompt string          `json:"prompt"`
	Inputs []ClaimJobInput `json:"inputs"`
	// Files is the manifest of the job's attached binary/text input files (PRD #1909 D8), always
	// present ([] when none), in (created_at, id) order. The worker downloads each through
	// GET /api/worker/runs/{id}/files/{fileID} and verifies its sha256.
	Files []ClaimJobFile `json:"files"`
}

// ClaimJobFile is one attached input file of a job. Name is the storage name
// (`<sha256>.<ext>`, the on-disk name under inputs/); DisplayName is the uploader's label and is
// UNTRUSTED text.
type ClaimJobFile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
}

// ClaimJobInput is one named input document of a job.
type ClaimJobInput struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// jobCredentialErr converts an empty auto pool into a TERMINAL credential failure for a job.
// The run lane treats errAutoPoolEmpty as transient and requeues into pool_wait, but a job never
// parks (PRD #1908 D-E) and RequeueClaimAssemblyExact excludes it from pool_wait, so a requeue
// would match no row, roll the claim back and strand the run in 'claimed' for the never-started
// sweep to requeue into the same loop. The error deliberately does NOT wrap errAutoPoolEmpty:
// finishRunClaim then fails the run closed with fail_origin 'credential_unavailable'.
func jobCredentialErr(err error) error {
	if errors.Is(err, errAutoPoolEmpty) {
		return fmt.Errorf("%w: the worker's auto credential pool has no usable token, and a job does not wait for one", errCredentialUnavailable)
	}
	return err
}

// assembleJobClaim builds the claim payload for an already-claimed kind='job' run (PRD #1908).
// A job has no repo, no forge connection and no memory, and carries no skill but its product's
// approved ones (none for a uzc_ job), so it forks in assembleClaim
// BEFORE GetRunClaimContext (which INNER-JOINs repos) and before any PAT decrypt: the payload
// carries the model credential, the job block and the wall budget, and nothing else. The
// credential resolves through the SAME ladder the ordinary Claude run lane uses (a per-run
// override, else the claiming worker's binding, else the owner's default), so a job spends the
// account the worker or the request selected and not the judge's binding.
//
// The wire keeps the (empty) repo and forge_pat keys because a job rides the ordinary
// ClaimPayload; the no-PAT guarantee is that assembly never decrypts one.
//
// PRD #4322 M1b: a provider-bound Claude job claims against its FROZEN binding exactly like a
// provider judge (assembleProviderBinding): it never calls claimSecretID, openWithAutoRetry or
// recordRunCredential, so no vendor credential is opened or recorded and the claim carries only
// secrets.provider. Everything after the credential step is the vendor job's assembly, with the model
// read strictly (resolveJobModel). A provider refusal is settled terminally by finishRunClaim.
func (s *Service) assembleJobClaim(ctx context.Context, wkr store.Worker, run store.Run) (*ClaimPayload, error) {
	providerJob := providerBoundRun(run)
	if run.Harness == harnessCodex {
		// Jobs are created with an explicit Claude pin; a Codex job is a data error and must
		// fail closed rather than run without a credential.
		return nil, fmt.Errorf("%w: a job run cannot use the Codex harness", errCredentialUnavailable)
	}
	// A requeued job is claimed again (worker death, the never-started sweep). job_results is
	// keyed by run_id and never otherwise cleared, so drop an earlier flight's result and findings
	// before this flight starts: the no-result invariant must judge THIS flight. ClaimRun already
	// bumped the claim generation, so an older flight cannot write one back after this.
	if err := s.q.ClearJobResultForRun(ctx, run.ID); err != nil {
		return nil, fmt.Errorf("clear earlier job result: %w", err)
	}
	// The same for the earlier flight's OUTPUT files and refusal rows (PRD #1909 M4): they belong
	// to the flight that uploaded them, and the new flight uploads its own. The generation bump
	// fences a late upload of the old flight (StoreJobOutput re-checks it after its write).
	if s.jobFiles != nil {
		if err := s.jobFiles.ClearRunOutputs(ctx, run.ID); err != nil {
			return nil, fmt.Errorf("clear earlier job outputs: %w", err)
		}
	}
	var secrets ClaimSecrets
	if providerJob {
		binding, err := s.assembleProviderBinding(ctx, wkr, run)
		if err != nil {
			return nil, err
		}
		secrets = ClaimSecrets{Provider: binding}
	} else {
		choice, err := s.claimSecretID(ctx, wkr, run)
		if err != nil {
			return nil, jobCredentialErr(err)
		}
		cred, choice, err := s.openWithAutoRetry(ctx, run, choice)
		if err != nil {
			return nil, jobCredentialErr(err)
		}
		// emitSwitchMessage=false: a job is not credential-switchable (D-E), so it never emits a
		// 'credential_switch' message and last_seq cannot diverge from run.LastSeq.
		if _, err := s.recordRunCredential(ctx, run, cred, choice, false); err != nil {
			return nil, err
		}
		secrets = ClaimSecrets{AnthropicOAuthToken: string(cred.Token)}
	}

	inputs, err := s.q.ListJobInputsForClaim(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("list job inputs: %w", err)
	}
	job := &ClaimJob{
		Type:   run.JobType.String,
		Title:  run.IssueTitle,
		Prompt: run.IssueDescription,
		Inputs: make([]ClaimJobInput, 0, len(inputs)),
		Files:  make([]ClaimJobFile, 0),
	}
	for _, in := range inputs {
		job.Inputs = append(job.Inputs, ClaimJobInput{Name: in.Name, Content: in.ContentMd})
	}
	files, err := s.q.ListJobInputFilesForClaim(ctx, pgconv.UUID(run.ID))
	if err != nil {
		return nil, fmt.Errorf("list job input files: %w", err)
	}
	for _, f := range files {
		job.Files = append(job.Files, ClaimJobFile{
			ID:          f.ID.String(),
			Name:        f.StorageName.String,
			DisplayName: f.DisplayName,
			Size:        f.ByteSize,
			SHA256:      f.Sha256.String,
			ContentType: f.ContentType.String,
		})
	}

	// Product skills (PRD #1909 D9): a job started through a registered product gets exactly that
	// product's approved skills and no other skill; a uzc_ job has no origin product and gets none.
	// Re-read on every claim, so a reapply or a disabled product takes effect on the next claim.
	// An empty UZI_PRODUCT_SKILLS_ALLOWED_BASE_URLS turns the feature off: applied skills stay in
	// the database but none is delivered (and the read is skipped).
	var productRows []store.ListProductSkillsForRunRow
	if s.p.ProductSkillsEnabled {
		productRows, err = s.q.ListProductSkillsForRun(ctx, run.ID)
		if err != nil {
			return nil, fmt.Errorf("list product skills: %w", err)
		}
	}
	skills, skillDrops := assembleProductSkills(productRows, s.p.SkillMaxBytes, s.p.SkillsMaxPerRun)

	// The owner's Claude model lane, then a frozen per-run model when it is compatible. Best
	// effort: a lookup error logs and the runner uses its own default, it never fails the claim.
	defaultModel, merr := s.resolveJobModel(ctx, s.q, run, providerJob)
	if merr != nil {
		// Only a provider job reads strictly. A transient database error stays classifiable so
		// finishRunClaim leaves the claim for the never-started sweep; any other error settles the run
		// terminally with a FIXED reason (the raw error is logged here, never stored).
		if isTransientClaimDBError(merr) {
			return nil, fmt.Errorf("%w: job model settings: %w", errCredentialUnavailable, merr)
		}
		slog.Error("job claim: read job model settings", "run_id", run.ID.String(), "error", merr)
		return nil, fmt.Errorf("%w: the job's model settings could not be read", errCredentialUnavailable)
	}
	if providerJob && !modelMapped(secrets.Provider.ModelMap, *defaultModel) {
		return nil, &providerClaimRefusal{Reason: holdProviderModelUnmapped, Detail: "the job's model is not mapped by the provider"}
	}
	defaultEffort, eerr := s.q.GetUserDefaultEffort(ctx, run.UserID)
	if eerr != nil {
		slog.Warn("job claim: read user default effort", "user", run.UserID.String(), "error", eerr)
	}

	// Legacy NULL-wall jobs retain RUN_TIMEOUT, matching the server backstop.
	// New jobs freeze their server-computed default at create, preserving a larger base.
	wall := coalesceInt(run.BudgetWallSeconds, int(s.p.RunTimeout.Seconds()))
	wall32 := int32(wall) //nolint:gosec // G115: a clamped wall budget, bounded when persisted; legacy RUN_TIMEOUT has its existing int32 range limit
	cfg := ClaimConfig{
		RunTimeoutSeconds:      wall,
		IdleTimeoutSeconds:     int(s.p.RunIdleTimeout.Seconds()),
		IterationParkVersion:   1,
		MaxIterations:          s.p.RunMaxIterations,
		PlanMaxRevisions:       s.p.PlanMaxRevisions,
		QuestionMax:            s.p.QuestionMax,
		QuestionTimeoutSeconds: s.p.QuestionTimeoutSeconds,
		DefaultModel:           defaultModel,
		DefaultEffort:          resolveEffortPtr(defaultEffort),
		// The same resolution that produced DefaultEffort (issue #5115).
		DefaultEffortBuiltin: resolveHarnessEffortBuiltin(HarnessClaude, defaultEffort),
		ToolPackages:         []string{},
		DeniedToolPackages:   toolprofile.DenylistNames(),
		// The skill caps the worker re-enforces over the product skills this claim carries.
		SkillMaxBytes:   s.p.SkillMaxBytes,
		SkillsMaxPerRun: s.p.SkillsMaxPerRun,
	}
	if s.jobFiles != nil {
		l := s.jobFiles.Limits()
		cfg.JobInputFileMaxBytes = l.InputFileMaxBytes
		cfg.JobInputsMaxFiles = l.InputsMaxFiles
		cfg.JobInputsMaxBytes = l.InputsMaxBytes
	}
	frozenMemoryPolicy, policyErr := optionalMemoryPolicy(run.MemoryPolicy)
	if policyErr != nil {
		return nil, policyErr
	}
	if err := assertClaimSecretsExclusive(secrets); err != nil {
		return nil, fmt.Errorf("%w: %w", errCredentialUnavailable, err)
	}
	return &ClaimPayload{
		MemoryEpisode:              run.MemoryEpisode,
		MemoryInterventionCount:    run.MemoryInterventionCount,
		MemoryPolicy:               frozenMemoryPolicy,
		RunID:                      run.ID.String(),
		Kind:                       run.Kind,
		ClaimGeneration:            run.ClaimGeneration,
		WorkerRecoveryEpisode:      claimRecoveryEpisode(run),
		WorkerRecoveryOwnerEpisode: run.WorkerRecoveryEpisode,
		IssueTitle:                 run.IssueTitle,
		IssueDescription:           run.IssueDescription,
		Status:                     run.Status,
		Job:                        job,
		BudgetWallSeconds:          &wall32,
		LastSeq:                    run.LastSeq,
		IterationCount:             run.IterationCount,
		RequeueCount:               run.RequeueCount,
		Secrets:                    secrets,
		Agents:                     []ClaimAgent{},
		Skills:                     skills,
		SkillsDropped:              skillDrops,
		Config:                     cfg,
	}, nil
}

// jobModelReader is the one per-user read resolveJobModel needs.
type jobModelReader interface {
	GetUserHarnessModelDefaults(context.Context, uuid.UUID) (store.GetUserHarnessModelDefaultsRow, error)
}

// providerJobInheritModel is the literal a stored model may carry for "use the runner's default".
// It is never a model id: a provider job treats it as absent at every level, so it can neither reach
// the model map's target comparison nor the worker's SDK options.
const providerJobInheritModel = "inherit"

// resolveJobModel resolves the model a job claim carries as config.default_model.
//
// strict=false is the vendor job's best-effort posture, unchanged: the owner's Claude lane default
// (a Codex role token dropped with a warning), then a compatible frozen run model, no fallback (the
// runner uses its own default); a read error is logged and the lane treated as unset, so err is nil.
//
// strict=true is the provider job's (PRD #4322 M1b) and returns a concrete, canonical model, never nil
// and never "inherit": a compatible frozen run model, then the owner's Claude lane default minus Codex
// role models, then the "sonnet" alias the provider map must carry. Each candidate is trimmed, and an
// empty or literal "inherit" candidate counts as absent at every level and falls through. The lane
// read is made first and its error is returned, so a create validating the model rolls back and a
// claim settles rather than check a guessed model against the provider's map.
func (s *Service) resolveJobModel(ctx context.Context, q jobModelReader, run store.Run, strict bool) (*string, error) {
	lanes, lerr := q.GetUserHarnessModelDefaults(ctx, run.UserID)
	if !strict {
		var defaultModel *string
		if lerr != nil {
			slog.Warn("job claim: read user model defaults", "user", run.UserID.String(), "error", lerr)
		} else if lane := lanes.DefaultClaudeModel; lane.Valid && agenttmpl.CodexRoleModels[strings.TrimSpace(lane.String)] {
			slog.Warn("job claim: dropped Codex role model from Claude lane", "run_id", run.ID.String(), "model", strings.TrimSpace(lane.String))
		} else {
			defaultModel = textPtr(lane)
		}
		if run.Model.Valid && harnessModelCompatible(Harness(run.Harness), run.Model.String) {
			defaultModel = textPtr(run.Model)
		}
		return defaultModel, nil
	}
	if lerr != nil {
		return nil, lerr
	}
	canonical := func(v string) string {
		t := strings.TrimSpace(v)
		if t == providerJobInheritModel {
			return ""
		}
		return t
	}
	if run.Model.Valid {
		if m := canonical(run.Model.String); m != "" && harnessModelCompatible(HarnessClaude, m) {
			return &m, nil
		}
	}
	if lanes.DefaultClaudeModel.Valid {
		if m := canonical(lanes.DefaultClaudeModel.String); m != "" && !agenttmpl.CodexRoleModels[m] {
			return &m, nil
		}
	}
	m := providerDefaultModelAlias
	return &m, nil
}

// checkProviderJobModel is the job arm of verifyRunBinding: a provider-bound job runs ONE model (no
// lead, planning or template models), resolved strictly, and it must map through the frozen provider's
// model map. The same canonical model is what the claim carries as config.default_model.
func (s *Service) checkProviderJobModel(ctx context.Context, q *store.Queries, run store.Run, src providerSource) error {
	model, err := s.resolveJobModel(ctx, q, run, true)
	if err != nil {
		return fmt.Errorf("provider job model check: %w", err)
	}
	if !modelMapped(src.ModelMap, *model) {
		return &ProviderModelUnmappedError{Model: *model, Source: "job"}
	}
	return nil
}
