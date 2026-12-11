package uzicli

import (
	"context"
	"io"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// FakeClient is an in-memory Client for command tests. It makes no network
// calls: set the canned fields, or set Err to have every method fail with it.
// GetRun returns an ExitNotFound error when the id is absent.
//
// RunReview mirrors the live client's tri-state (Reviews is keyed by run id):
//   - key present, non-nil value → the judged review
//   - key present, nil value     → a visible-but-unjudged run: (nil, nil), exit 0
//   - key absent                 → a real 404: ExitNotFound, exit 4
//
// so a test can exercise the "not judged" (nil) path WITHOUT reusing the 404
// path — the two are deliberately distinct (PRD #64 M7).
//
// PendingJudges (PRD #119) is a SEPARATE map on the same run ids, and it does not
// participate in that tri-state: only Reviews decides 404-vs-found, exactly as
// before, because the server answers both keys off one visibility gate. Its own
// two cases are:
//   - key present, non-nil value → an active judge for that run ("scheduled"/"running")
//   - key present-nil or absent  → no judge in flight
//
// Both spellings of "no pending judge" are the same reply, deliberately: the server
// sends `"pending_judge": null` and a pre-#119 one omits the key, and the CLI must
// render those identically. A test that wants a pending judge over a run with NO
// review still needs the nil Reviews entry — otherwise it is asking about a 404.
type FakeClient struct {
	User apitypes.UserDTO
	// VaultLocked drives WhoamiVault and VaultStatus, so fixtures share one vault state.
	// Whoami ignores it (it stays {user}-only).
	VaultLocked bool
	VaultMode   string

	VaultStatusErr       error
	VaultUnlockErr       error
	VaultStatusCalls     int
	VaultUnlockCalls     int
	VaultUnlockPasswords []string

	CrossCheckHistoryResult  apitypes.CrossCheckHistoryDTO
	CrossCheckHistoryErr     error
	CrossCheckHistoryCalls   []CrossCheckHistoryOptions
	LastCrossCheckHistoryCtx context.Context

	Runs       []apitypes.RunListItemDTO
	RunByID    map[string]apitypes.RunDTO
	LogsByID   map[string][]apitypes.MessageDTO
	InputsByID map[string][]apitypes.SteerInputDTO
	// LeadConfigHistoryByID is RunLeadConfigHistory's canned reply per run id (PRD #3244 M3); an
	// absent id models a non-owner / unknown run (404).
	LeadConfigHistoryByID map[string]apitypes.LeadConfigHistoryDTO
	Reviews               map[string]*apitypes.ReviewDTO
	PendingJudges         map[string]*apitypes.PendingJudgeDTO
	JudgeSkips            map[string]*apitypes.JudgeSkipDTO
	Workers               []apitypes.WorkerDTO
	CordonWorkerResult    apitypes.WorkerDTO
	UncordonWorkerResult  apitypes.WorkerDTO
	CordonWorkerCalls     int
	UncordonWorkerCalls   int
	LastCordonWorkerID    string
	LastCordonReason      string
	LastUncordonWorkerID  string
	Repos                 []apitypes.RepoDTO
	AdminUsers            []apitypes.UserDTO
	AdminRuns             []apitypes.RunListItemDTO
	AdminWorkers          []apitypes.AdminWorkerDTO
	AdminHealthDoc        apitypes.HealthDocDTO
	AdminCLITokens        []apitypes.AdminCLITokenDTO
	AdminProducts         []apitypes.ProductDTO

	// Repo-less jobs (uzi job, PRD #1908 M7).
	JobCreated    apitypes.V1JobDTO
	JobByID       map[string]apitypes.V1JobDTO
	JobResultByID map[string]apitypes.V1JobResultDTO
	JobListPage   apitypes.V1JobListDTO
	JobCreateReqs []apitypes.V1JobCreateRequest
	JobCancelIDs  []string
	JobListCalls  []JobListCall

	// Job files and product skills (PRD #1909 M7). FilesByJob drives JobFiles; UploadedFile is
	// returned by UploadFile (its ID is suffixed with the call number when UploadedIDs is unset)
	// and every upload is recorded in Uploads; DownloadBody/DownloadName drive DownloadFile;
	// ProductSkills drives AdminProductSkills.
	FilesByJob    map[string]apitypes.V1JobFilesDTO
	Uploads       []FakeUpload
	UploadedIDs   []string
	DownloadBody  string
	DownloadName  string
	DownloadIDs   []string
	ProductSkills map[string]apitypes.ProductSkillsDTO
	// ProductEgress drives AdminProductEgressProfiles (PRD #1976), keyed by product id.
	ProductEgress map[string][]ProductEgressProfile
	// ProductConns drives AdminProductConnections (PRD #1910 M5), keyed by product id.
	ProductConns map[string]ProductConnections
	AdminUsageV  apitypes.AdminUsageDTO
	RateLimits   []apitypes.AdminRateLimitRowDTO
	// CodexRateLimits drives AdminCodexRateLimits (PRD #1209 M3): the factory-wide
	// per-user Codex rows.
	CodexRateLimits []apitypes.CodexAdminRateLimitRowDTO
	GuardrailV      apitypes.GuardrailImpactDTO
	BlockedReposV   apitypes.AdminBlockedReposDTO
	MaintenanceV    apitypes.MaintenanceAdminDTO
	AdminSettingsV  AdminSettingsView
	AgentSourceV    apitypes.AgentSourceDTO
	// EgressProfiles drives AdminListEgressProfiles and AdminGetEgressProfile (PRD #1906
	// M1); a name not in the list is an ExitNotFound error, like the server's 404.
	// LastEgressProfileName records the name AdminGetEgressProfile was asked for.
	EgressProfiles        []apitypes.EgressProfileDTO
	LastEgressProfileName string

	// ListRunsCalls / AdminListRunsCalls count the legacy full-list calls (uzi run
	// list, uzi admin runs); the TUI board polls the compact summary view and is
	// counted by ListRunSummariesCalls below (PRD #1130 M1). Purely additive, no
	// mutex like the rest of this fake: every consumer is a single-goroutine command
	// test, so a poll in-flight guard can be asserted with a positive count.
	ListRunsCalls      int
	AdminListRunsCalls int

	// ListRunSummariesCalls / AdminListRunSummariesCalls count the compact-view calls
	// the TUI board polls (issue #2661); LastListRunSummariesCtx is the ctx of the
	// most recent ListRunSummaries call (the per-poll deadline assertion).
	ListRunSummariesCalls      int
	AdminListRunSummariesCalls int
	LastListRunSummariesCtx    context.Context

	// LastListRunsCtx / LastGetRunCtx capture the context.Context the most recent
	// ListRuns / GetRun call was handed (PRD #1130 M2). Purely additive — they let a
	// test assert the per-poll deadline the board / detail-meta closures derive
	// (context.WithTimeout(m.ctx, boardPollTimeout)) on CONTENT, without any blocking
	// fake or timing, which on unfixed code (no deadline) fails deterministically with
	// no goroutine hang.
	LastListRunsCtx context.Context
	LastGetRunCtx   context.Context

	// Build is the canned GET /api/version reply; BuildErr fails that one call
	// without failing the rest (see BuildInfo). BuildInfoCalls counts the calls —
	// no mutex, like the rest of this fake, because every consumer is a
	// single-goroutine command test.
	Build          apitypes.BuildInfoDTO
	BuildErr       error
	BuildInfoCalls int

	// Auth-flow canned replies (uzi login). StartCLIAuth returns AuthStart;
	// PollCLIAuth pops the front of AuthPolls each call (and repeats the last entry
	// once drained), so a test can script start → pending → authorized.
	AuthStart CLIAuthStartResult
	AuthPolls []CLIAuthPollResult

	// Write-verb capture + canned replies. CreateRun returns CreatedRun and records
	// its args; SubmitRunInput returns InputResp and records kind/body/selection, so
	// a test can assert the exact wire mapping of each write verb.
	CreatedRun apitypes.RunDTO
	// CreatedNotice is the canned maintenance notice (PRD #3454) CreateRun and CreateTaskRun
	// return beside the run; empty = maintenance off.
	CreatedNotice      string
	LastCreateRepoID   string
	LastCreateIssueIID int64
	// LastCreateWaitOnLimit keeps the POINTER rather than a bool, so a test can tell
	// the three cases apart: nil (the flag was not passed — inherit the user's
	// default), &false and &true. A bool field here would silently collapse "not
	// passed" into "passed false", which is the exact distinction the flag exists to
	// carry, and no test could then catch its loss.
	LastCreateWaitOnLimit *bool
	// LastCreateMrRework keeps the POINTER, for the SAME reason as LastCreateWaitOnLimit
	// (PRD #841 M3): a test must tell nil (flag absent → inherit the account default) from
	// &false and &true, which is exactly the tri-state `--mr-rework` carries.
	LastCreateMrRework *bool
	// LastCreateForce captures the --force flag (issue #856): a plain bool, since force
	// is not tri-state — false means "respect the open-MR guard" (the default), true means
	// "bypass ONLY that guard". A test asserts the CLI forwarded true iff --force was passed.
	LastCreateForce bool
	// LastCreateSeed captures PRD #209's optional seeded plan (nil when the run was
	// created without --plan-file), so a test can assert the plan body and the roster
	// the CLI forwarded — the assertion M3's flag parsing is proven against.
	LastCreateSeed        *CreateRunSeed
	LastCreateAgentSource string
	// LastCreateCredOverride captures PRD #1247 M2's create-time credential choice (nil when
	// --token was omitted), so a test can assert the CLI resolved a label to {pinned,
	// secret_id} client-side and sent auto/default/inherit as a bare mode.
	LastCreateCredOverride *CreateRunCredentialOverride
	LastCreateProvider     *string
	// LastCreateHarness captures PRD #1429 M5's create-time explicit harness selection (""
	// when --harness was omitted), so a test can assert the CLI forwarded the validated
	// claude|codex value (or sent none at all).
	LastCreateHarness string
	// LastCreateModel and LastCreateEffort capture PRD #3250's start-time model and effort
	// ("" when --model / --effort was omitted).
	LastCreateModel    string
	LastCreateEffort   string
	InputResp          apitypes.RunInputResponse
	LastInputRunID     string
	LastInputKind      string
	LastInputBody      string
	LastInputSelection *apitypes.AgentSelection
	// LastInputDiscardPendingOutcome records the discard_pending_outcome bit the last
	// SubmitRunInput carried (PRD #1391 Run B M3d), so a test can assert `uzi run cancel
	// --discard-pending-outcome` threaded it onto the request.
	LastInputDiscardPendingOutcome bool
	// LastInputExpectedGateRevision records the expected_gate_revision the last
	// SubmitRunInput carried (PRD #1795 D5), nil when none was sent.
	LastInputExpectedGateRevision *int64
	// SubmitRunInputErr fails SubmitRunInput alone (winning over Err), so a test can have the
	// invocation-time GetRun succeed while only the write is refused (a PRD #1795 409).
	SubmitRunInputErr  error
	LastInputOptions   RunInputOptions
	LastRunReadOptions RunReadOptions
	// RunVerbCalls records the ORDERED sequence of GetRun / SetRunCredential /
	// SubmitRunInput calls ("get_run", "set_run_credential", "submit_run_input"), so a
	// test can pin the order a composed command (`uzi run approve --token`) issues them in,
	// which the per-verb Last* captures cannot show.
	RunVerbCalls []string

	// CreateTaskRun / DispatchTaskRun capture (PRD #400 M3). CreatedTaskRun is the
	// canned create reply (its Branch is what the handoff command pushes to);
	// DispatchedRun is the canned dispatch reply. The Last* fields record the exact
	// wire args so a test can assert repo/context/base/mr and the dispatched run id.
	// TaskCalls records the ORDERED sequence of these two verbs (and can be shared
	// with the fake Git recorder) so a test can prove create → push → dispatch
	// ordering, which a per-verb capture alone cannot show. CreateTaskRunErr /
	// DispatchTaskRunErr win over the blanket Err so a test can model a create 422 or
	// a dispatch 404 on the specific verb while the capture still proves it was
	// reached.
	CreatedTaskRun                  apitypes.RunDTO
	LastCreateTaskContinuedIssueIID *int64
	LastCreateTaskRepoID            string
	LastCreateTaskContext           string
	LastCreateTaskBaseBranch        string
	LastCreateTaskOpenMr            bool
	LastCreateTaskInteractive       bool
	LastCreateTaskReview            bool
	LastCreateTaskThenFix           bool
	CreateTaskRunErr                error
	DispatchedRun                   apitypes.RunDTO
	LastDispatchRunID               string
	DispatchTaskRunErr              error
	TaskCalls                       []string

	// GetTaskReview capture (PRD #400 M4a). TaskReview is the canned reply (nil ⇒ the
	// task has no review yet); GetTaskReviewErr wins over Err so a 404 can be modelled on
	// this verb; LastTaskReviewID records the requested target run id.
	TaskReview       *apitypes.TaskReviewDTO
	GetTaskReviewErr error
	LastTaskReviewID string

	// DeleteWorker capture: records the id it was asked to delete and how many times
	// it was called. DeleteWorkerCalls proves `uzi worker rm` attempted the delete
	// exactly once on a custody refusal — never silently swallowed it (PRD #1296 M4b).
	LastDeletedWorkerID string
	DeleteWorkerCalls   int

	// DeleteRepo capture (PRD #357 M3): records the id `uzi repo remove` asked to
	// delete. It stays empty when the confirm gate declines, which is what proves
	// the gate blocked the call.
	LastDeletedRepoID string

	// SetTokenAutoEligible capture (PRD #111 M2): the secret id the command
	// RESOLVED the label to, and the boolean it sent. The id is what proves the
	// label→id resolution happened client-side against the caller's own list rather
	// than the label being posted to the server.
	LastPoolSecretID string
	LastPoolValue    bool
	PoolSecret       apitypes.SecretDTO

	// SetCodexAutoEligible and SetCodexAccountMode captures (issue #3719): the resolved
	// codex_auth alias id and boolean sent, the call counts (zero proves the command
	// refused before any write), and the mode sent.
	LastCodexPoolSecretID string
	LastCodexPoolValue    bool
	CodexPoolCalls        int
	CodexPoolSecret       apitypes.SecretDTO
	LastCodexMode         string
	CodexModeCalls        int

	// SetHarnessOverflowEnabled captures the write even when Err refuses it.
	LastHarnessOverflowEnabled bool
	HarnessOverflowCalls       int

	// SetRunPriority capture (PRD #320 M5): the run id the command targeted and the
	// expedite bool it sent (true = `uzi run expedite`, false = `--clear`). PriorityRun
	// is the canned success reply. SetRunPriorityErr wins over the blanket Err so a test
	// can model the non-queued 409 (ExitConflict) precisely while the capture still proves
	// the write was reached.
	LastPriorityRunID    string
	LastPriorityExpedite bool
	PriorityRun          apitypes.RunDTO
	SetRunPriorityErr    error

	// ResumeRunNow capture (PRD #754 M5): the run id `uzi run resume-now` targeted.
	// ResumedRun is the canned success reply; ResumeRunNowErr wins over the blanket Err so
	// a test can model the non-held 409 (ExitConflict) precisely while the capture still
	// proves the write was reached.
	LastResumeRunID string
	ResumedRun      apitypes.RunDTO
	ResumeRunNowErr error

	// ResumePolicyHold capture (issue #3607): the arguments of the last call, the canned replay
	// flag and the reply (ResumedRun, ResumeRunNowErr / Err as for ResumeRunNow).
	LastPolicyResume   PolicyResumeCall
	PolicyResumeReplay bool

	// SetRunCredential capture (PRD #1247 M4). LastSetTokenRunID is the run id `uzi run
	// set-token` targeted; LastSetTokenOverride is the resolved override it sent (a label
	// resolved CLIENT-SIDE to {pinned, secret_id}; auto/default/inherit as a bare mode), so
	// a test can assert the exact wire mapping. SetTokenRun / SetTokenWarning are the canned
	// success reply and its D6 warning; SetRunCredentialErr wins over the blanket Err so a
	// test can model a 409/404/422 on the write while the capture still proves it was reached.
	LastSetTokenRunID    string
	LastSetTokenOverride *SetRunCredentialOverride
	SetTokenRun          apitypes.RunDTO
	SetTokenWarning      string
	SetRunCredentialErr  error

	// SetRunMrRework capture (PRD #841 M3). LastMrReworkRunID is the run id `uzi run
	// mr-rework` targeted; LastMrReworkEnabled keeps the POINTER so a test can tell the
	// three wire states apart — &true, &false, and nil (--clear → clear to inherit).
	// MrReworkRun is the canned success reply; SetRunMrReworkErr wins over the blanket Err
	// so a test can model a 404 on the write while the capture still proves it was reached.
	LastMrReworkRunID   string
	LastMrReworkEnabled *bool
	MrReworkRun         apitypes.RunDTO
	SetRunMrReworkErr   error

	// SetRunCIAutofix capture, mirroring the MR-rework fields above: the run id, the
	// tri-state pointer, the canned result, and a write-specific error.
	LastCIAutofixRunID   string
	LastCIAutofixEnabled *bool
	CIAutofixResult      SetRunCIAutofixResult
	SetRunCIAutofixErr   error

	// RunRework capture (PRD #1202 M1): LastReworkRunID is the run id `uzi run rework`
	// targeted; LastReworkGuidance is the guidance it sent (from -m or stdin, "" when
	// none). ReworkRun is the canned success reply; RunReworkErr wins over the blanket Err
	// so a test can model the 409/404/400 on the write while the capture still proves it
	// was reached with the right args.
	LastReworkRunID    string
	LastReworkGuidance string
	ReworkRun          apitypes.RunDTO
	RunReworkErr       error

	// ContinueCompletionDecision capture (PRD #1226 M5, D7): LastDecideRunID is the run id
	// `uzi run decide --continue` targeted; LastDecideGuidance is the guidance it sent (from
	// --guidance, "" when none). DecideRun is the canned success reply; ContinueCompletionDecisionErr
	// wins over the blanket Err so a test can model the 409/404/400 on the write while the
	// capture still proves it was reached with the right args.
	LastDecideRunID               string
	LastDecideGuidance            string
	DecideRun                     apitypes.RunDTO
	ContinueCompletionDecisionErr error

	// Partial/AcceptCompletionDecision capture (PRD #1227 M5): the keep/criteria id lists, the
	// trimmed reason and the fenced contract_revision the decision sent, alongside the shared
	// LastDecideRunID above (set by all three decisions so a test can assert the write was
	// REACHED). DecideRun is reused as the canned success reply.
	// PartialCompletionDecisionErr / AcceptCompletionDecisionErr win over the blanket Err so a
	// test can model a 409/404/400 on the write while the capture still proves it was reached with
	// the right args.
	LastDecideKeep               []string
	LastDecideCriteria           []string
	LastDecideReason             string
	LastDecideRevision           int
	PartialCompletionDecisionErr error
	AcceptCompletionDecisionErr  error

	// SelfUsageV is the canned GET /api/usage reply.
	SelfUsageV apitypes.SelfUsageDTO

	// SelfMeters drives SelfRateLimits (PRD #111 D23): the caller's own per-token
	// meters, each carrying the server-computed auto-selection status.
	SelfMeters []apitypes.TokenRateLimitDTO

	// SelfCodexMeters drives SelfCodexRateLimits (PRD #1209 M3): the caller's own
	// per-account Codex meters, each carrying the derived status + nested buckets.
	SelfCodexMeters []apitypes.CodexAccountRateLimitDTO

	// Settings drives GetMySettings: the caller's own non-secret settings.
	Settings apitypes.UserSettingsDTO

	// Effective and EffectiveErr drive GetEffectiveSettings (PRD #3254); with both unset the fake
	// behaves like a server that predates the route (404).
	Effective    *apitypes.EffectiveSettingsDTO
	EffectiveErr error

	// PutModelSettings capture (PRD #3264): ModelSettingsCalls counts the writes (zero proves a
	// command refused before any request), LastModelSettingsPatch is a copy of the last patch
	// (a nil value is a clear). ModelSettingsResult, when set, is the canned reply; otherwise the
	// patch is applied to Settings and that is returned. PutModelSettingsErr wins over the blanket
	// Err while the capture still proves the write was reached.
	ModelSettingsCalls     int
	LastModelSettingsPatch map[string]*string
	ModelSettingsResult    *ModelSettingsResult
	PutModelSettingsErr    error
	// PutCrossCheckPins capture: the same counters and canned reply as above, shared with
	// ModelSettingsCalls/ModelSettingsResult/PutModelSettingsErr; LastCrossCheckPins is a copy of
	// the last cells sent. Without a canned reply the cells are applied to Settings.CrossCheckPins.
	LastCrossCheckPins []CrossCheckPinWire

	// Agent-template pin capture (PRD #3264 M3). AgentTemplates is what the list answers (also
	// updated by a write); AgentTemplateListErr fails the list; AgentTemplateListCalls and
	// AgentTemplatePutCalls count requests (zero proves a refusal before any request);
	// LastAgentTemplateID and LastAgentTemplatePatch record the last write (a nil value is a
	// clear); AgentTemplatePutResult is a canned reply and AgentTemplatePutErr fails the write
	// (it wins over the blanket Err while the capture still proves the write was reached).
	AgentTemplates          []AgentTemplatePins
	AgentTemplateListErr    error
	AgentTemplateListCalls  int
	AgentTemplatePutCalls   int
	LastAgentTemplateID     string
	LastAgentTemplatePatch  map[string]*string
	AgentTemplatePutResult  *AgentTemplatePinsResult
	AgentTemplatePutErr     error
	AgentTemplateListResult *AgentTemplateListResult

	// SchedulePreview and SchedulePreviewErr drive PreviewScheduleSettings; with both unset the
	// fake answers 404 like a foreign schedule. SchedulePreviewIDs records the ids asked for.
	SchedulePreview    *apitypes.ScheduleSettingsPreviewDTO
	SchedulePreviewErr error
	SchedulePreviewIDs []string

	// SetUsageReserve capture (PRD #3522): how many times it was called and the threshold
	// (nil = off) and pause flag the command sent.
	ReserveCalls     int
	LastReservePct   *int
	LastReservePause bool

	// SetWeeklyWarningMargin capture (PRD #4123): call count and the margin the command sent.
	MarginCalls   int
	LastMarginPts int

	// Slack notification preferences (PRD #4849). SlackPrefs is what GetMySlackPrefs answers and
	// what SetMySlackPrefs updates; unset, a get answers 404 like a server that predates the route,
	// and a set starts from the defaults. SlackPrefsErr fails both calls (it wins over the blanket
	// Err). SlackPrefsGets and SlackPrefsSets count calls (zero proves a refusal before any request)
	// and LastSlackPrefsUpdate is a copy of the last update sent. SlackPrefsOmitDigest models a
	// server that predates the daily digest: replies leave digest_at out (DigestReported false), an
	// update carrying digest_at fails with the 400 "invalid request body" the strict decode gives,
	// and one setting automation digest_only fails with "automation must be one of: ping, off".
	SlackPrefs           *apitypes.SlackNotifyPrefsDTO
	SlackPrefsOmitDigest bool
	SlackPrefsErr        error
	SlackPrefsGets       int
	SlackPrefsSets       int
	LastSlackPrefsUpdate SlackPrefsUpdate

	// SharedProviders drives AdminListSharedProviders and AdminGetSharedProvider (PRD #4324); an id
	// not in the list is an ExitNotFound error, like the server's 404. SharedProviderGets counts gets.
	SharedProviders    []apitypes.AdminSharedProviderDTO
	SharedProviderGets int

	// Model providers (PRD #4320): ProviderList drives ListProviders; ProviderResult and
	// ProviderProbe and ProviderKeyShapeWarning are the canned replies of the writes and the test
	// (the warning is the server's raw key_shape_warning, any string); the Last* fields record
	// what the command sent.
	ProviderList            apitypes.ProviderListDTO
	ProviderResult          apitypes.ProviderDTO
	ProviderProbe           *apitypes.ProviderProbeDTO
	ProviderKeyShapeWarning string
	// ProviderEffortCheck is the canned effort_check of the test (nil = a server that predates it);
	// LastProviderTestEffort is the effort level the last test call was given ("" = none).
	ProviderEffortCheck    *apitypes.ProviderEffortCheckDTO
	LastProviderTestEffort string
	LastProviderCreate     *apitypes.ProviderCreateRequest
	LastProviderPatch      *apitypes.ProviderPatchRequest
	LastProviderID         string
	ProviderRetireCalls    int
	ProviderTestCalls      int
	// ProviderSourceCalls counts provider source writes; LastProviderSource is the id it was last
	// asked to select (nil = clear) and ProviderSourceSet says it was called at all.
	LastProviderSourceEngine string
	ProviderSourceCalls      int
	ProviderSourceSet        bool
	LastProviderSource       *string

	// Secrets drives ListSecrets (PRD #104 M2).
	Secrets                  []apitypes.SecretDTO
	SecretTestResult         apitypes.SecretTestResult
	LastTestKind, LastTestID string

	// SetWorkerToken capture (PRD #104 M3): the worker id and the label it was asked
	// to bind. LastSetTokenLabel is "" for the clear-the-binding form, which is the
	// same value the command passes for --default, so the tests assert on both.
	LastSetTokenWorkerID string
	LastSetTokenLabel    string
	// LastSetTokenMode is the PRD #111 M3 bind mode the command sent. Recorded
	// separately from the label because the two are what a caller can get WRONG
	// together — "auto" with a leftover label is the realistic half-updated client.
	LastSetTokenMode string
	SetTokenWorker   apitypes.WorkerDTO

	// Agent memory (PRD #90): ListMemory returns Memories; DeleteMemory records the
	// id it was asked to purge.
	Memories            []apitypes.AgentMemoryDTO
	LastDeletedMemoryID string

	// Disposition triage (PRD #94): SetDisposition/DeleteDisposition record the
	// (run, rec) they were called with and the wire status/reason, so a test can
	// assert the exact mapping. JudgeStatsResult is the canned `stats` reply.
	// SetDispositionErr / DeleteDispositionErr, when set, are returned by the
	// matching write in preference to Err, so a test can model the OWNER-ONLY
	// refusal precisely — a uza_ token READS the review fine (RunReview succeeds)
	// and is refused only on the WRITE (404) — which a global Err cannot express
	// (it would fail the resolve read first). The (run, rec) capture still records,
	// so a test can assert the write was actually REACHED before being refused.
	LastDispositionRunID  string
	LastDispositionRecID  string
	LastDispositionStatus string
	LastDispositionReason string
	JudgeStatsResult      apitypes.TriageDTO
	SetDispositionErr     error
	DeleteDispositionErr  error

	// Judge backlog + bulk group disposition (PRD #98 M7). JudgeBacklogResult is the
	// canned `review backlog` reply and LastBacklogBucket records the bucket the command
	// forwarded (empty = the flag was unset and the parameter omitted, so the SERVER's
	// default applies — the fake must not substitute one, or a test could not tell the
	// two apart).
	//
	// BulkDispositionResult / LastBulk* capture the fan-out. BulkDispositionErr, like
	// SetDispositionErr above, is returned by the WRITE in preference to Err, so a test
	// can model a read-succeeds/write-fails sequence precisely; a global Err would fail
	// whichever call came first and prove nothing about the write.
	JudgeBacklogResult    apitypes.JudgeBacklogDTO
	LastBacklogBucket     string
	LastBacklogRun        string
	LastBacklogCategory   string
	BulkDispositionResult apitypes.JudgeDispositionResultDTO

	// Admin "All users" judge reads (PRD #1184 M5). AdminJudgeBacklogResult /
	// AdminJudgeStatsResult are the canned `uzi admin review backlog` / `stats` replies;
	// LastAdminBacklogBucket / LastAdminBacklogCategory record the params the command
	// forwarded, empty meaning the flag was unset and the parameter omitted (server
	// default), so the fake must NOT substitute one — mirroring LastBacklogBucket. There is
	// deliberately no LastAdminBacklogRun: the admin backlog has no --run flag.
	AdminJudgeBacklogResult  apitypes.JudgeAdminBacklogDTO
	AdminJudgeStatsResult    apitypes.TriageDTO
	LastAdminBacklogBucket   string
	LastAdminBacklogCategory string
	LastBulkItems            []apitypes.JudgeDispositionCoordDTO
	LastBulkStatus           string
	LastBulkReason           string
	BulkDispositionErr       error

	// Live stream (PRD #112 M2). StreamEvents is replayed to the subscriber in
	// order; StreamErr models a socket that cannot be opened at all.
	StreamEvents    []apitypes.RunEventDTO
	StreamErr       error
	LastStreamRunID string

	// Run schedules (PRD #241 M6). Schedules drives ListSchedules; ScheduleByID backs
	// GetSchedule (a key absent → ExitNotFound, mirroring the server's owner-scoped
	// 404). The write verbs capture their args so a test can assert the exact wire
	// mapping the command assembled: CreateSchedule records the repo id and the whole
	// ScheduleRequest, SetScheduleEnabled the id + bool (pause vs resume), and the
	// delete/run-now verbs their id.
	Schedules           []apitypes.ScheduleDTO
	ScheduleByID        map[string]apitypes.ScheduleDTO
	CreatedSchedule     apitypes.ScheduleDTO
	LastCreateSchedRepo string
	LastCreateSchedReq  apitypes.ScheduleRequest
	// AllCreateSchedReqs / AllCreateSchedRepos accumulate EVERY CreateSchedule call in order
	// (the Last* fields keep only the most recent). A multi-repo `schedule create` fan-out
	// stamps one shared sibling_group_id across its N create bodies (PRD #636 M4, Decision 4),
	// which is unassertable against a single-value recorder — so a test reads these slices to
	// prove all N reqs carry the same non-nil group id and a single-repo create carries none.
	AllCreateSchedReqs  []apitypes.ScheduleRequest
	AllCreateSchedRepos []string
	EnabledSchedule     apitypes.ScheduleDTO
	LastSchedEnabledID  string
	LastSchedEnabledVal bool
	// PatchSchedule capture (PRD #302): the id and the whole ScheduleRequest the edit
	// verb assembled, so a test can assert the exact wire mapping — including that
	// re-sent fields (max_issues/guidance) survive an unrelated edit and that Enabled
	// is left nil so the pause flag is untouched.
	PatchedSchedule    apitypes.ScheduleDTO
	LastPatchSchedID   string
	LastPatchSchedReq  apitypes.ScheduleRequest
	LastDeletedSchedID string
	RunNowResult       apitypes.RunNowResponse
	LastRunNowSchedID  string

	// Default-schedule catalog + clone (PRD #589 M3). CatalogResult backs
	// ListScheduleCatalog. EnableCatalogSchedule records EACH (repo, slug) it is called
	// with — EnabledCatalogCalls is the ORDERED sequence, so a test can prove the CLI's
	// client-side multi-repo fan-out issued one enable per --repo. Enable/Reset/Clone*
	// return their canned DTO; the Last* captures record the exact wire args (Clone records
	// the id AND the target repo id, empty = clone into the source repo).
	CatalogResult         apitypes.ScheduleCatalogResponse
	EnabledCatalogCalls   []EnableCatalogCall
	EnabledCatalogDTO     apitypes.ScheduleDTO
	EnabledCatalogCreated bool
	ResetScheduleDTO      apitypes.ScheduleDTO
	LastResetSchedID      string
	ClonedSchedule        apitypes.ScheduleDTO
	LastCloneSchedID      string
	LastCloneRepoID       string
	// AddScheduleRepo capture (PRD #636 M4): the source id and target repo id the add-repo
	// verb sent. AddRepoSchedule is the canned sibling DTO returned; AddRepoErr models the
	// 409-duplicate (or any) failure precisely — it wins over the blanket Err so a test can
	// prove the 409-path no-op while the call capture still shows the call was reached.
	AddRepoSchedule    apitypes.ScheduleDTO
	LastAddRepoSchedID string
	LastAddRepoRepoID  string
	AddRepoErr         error

	// User-level pause-all (PRD #1093 M3). PauseState is the canned SchedulePauseDTO the
	// getters (GetSchedulePause) and the writers (SetSchedulePause/ClearSchedulePause)
	// return, mirroring the server-normalized state. The captures record what each write
	// sent: LastPauseUntil keeps the POINTER SetSchedulePause forwarded so a test can tell
	// nil (indefinite "until I resume") from a non-nil absolute instant — the exact
	// distinction `pause-all --until never` vs `--until 24h` carries; LastPauseSet records
	// that a pause write happened at all (so a nil LastPauseUntil is unambiguous), and
	// PauseCleared records that resume-all reached ClearSchedulePause.
	PauseState apitypes.SchedulePauseDTO
	// PauseErr fails ONLY GetSchedulePause (the other verbs keep working), so a test can
	// prove `schedule list` degrades to the ordinary NEXT cell instead of failing outright.
	PauseErr       error
	LastPauseUntil *time.Time
	LastPauseSet   bool
	PauseCleared   bool

	// Sweep-label guardrail (PRD #589 M4). MissingLabels is the canned CheckRepoLabels
	// reply (the labels reported absent). CheckLabelsCalls / EnsureLabelsCalls record EACH
	// (repo, labels) call in ORDER, so a test can prove `catalog enable` checked every
	// target repo's selector and, with --create-missing-labels, ensured the missing ones
	// BEFORE enabling. CheckLabelsErr / EnsureLabelsErr model a forge failure precisely
	// (they win over the blanket Err) while the call capture still proves the call was made.
	MissingLabels     []string
	CheckLabelsCalls  []LabelCall
	EnsureLabelsCalls []LabelCall
	CheckLabelsErr    error
	EnsureLabelsErr   error

	// Incidental findings (PRD #333 M6). FindingsResult is the canned `findings list` reply,
	// and LastFindings{Bucket,Repo,Run} record the forwarded filters (empty = the flag was
	// unset and the parameter omitted, so the SERVER's default applies — the fake must not
	// substitute one, or a test could not tell the two apart, mirroring LastBacklogBucket).
	//
	// FileFindingResult / LastFileFindingID capture the file write; DismissFinding records its
	// id + reason. FileFindingErr / DismissFindingErr, like SetDispositionErr, are returned by
	// the WRITE in preference to Err so a test can model a 404/409 precisely while the capture
	// still proves the write was REACHED with the right id.
	FindingsResult     apitypes.IncidentalFindingBacklogDTO
	LastFindingsBucket string
	LastFindingsRepo   string
	LastFindingsRun    string

	FileFindingResult        apitypes.IncidentalFindingFileResultDTO
	LastFileFindingID        string
	LastFileFindingSendToUzi bool
	FileFindingErr           error

	// Grouped filing (issue #1724). FindingDrafts maps an evidence id to its canned issue draft
	// (an id with no entry is a 404); FileFindingGroup captures the disposition ids and returns
	// FileFindingGroupResult with FileFindingGroupAccepted as the 201/202 flag;
	// ReleaseFindingGroup captures the operation id. *Err fields win over Err.
	FindingDrafts                 map[string]apitypes.IncidentalFindingIssueDraftDTO
	LastFindingDraftIDs           []string
	FindingIssueDraftErr          error
	FindingGroupDraftResult       apitypes.FindingGroupDraftDTO
	LastFindingGroupDraftIDs      []string
	FindingGroupDraftErr          error
	FileFindingGroupResult        apitypes.FindingGroupFileResultDTO
	FileFindingGroupAccepted      bool
	LastFileFindingGroupIDs       []string
	LastFileFindingGroupSendToUzi bool
	FileFindingGroupErr           error
	ReleaseFindingGroupResult     apitypes.FindingGroupReleaseResultDTO
	LastReleaseFindingGroupOp     string
	ReleaseFindingGroupErr        error

	LastDismissFindingID     string
	LastDismissFindingReason string
	DismissFindingErr        error

	// GetFindingsStats / UndoFinding capture (PRD #1183 M5, issue #1723). FindingsStatsResult is
	// the canned `findings stats` reply and LastFindingsStatsRepo records the repo filter forwarded
	// (empty = the flag was unset and the parameter omitted, so the SERVER's "all repos" default
	// applies — the fake must not substitute one, mirroring LastFindingsBucket). LastUndoFindingID
	// records the id `findings undo` targeted and UndoFindingResult is the canned undone row;
	// UndoFindingErr, like DismissFindingErr, is returned by the WRITE in preference to Err so a
	// test can model the nothing-to-undo sentinel (ErrFindingNothingToUndo) or a hard failure
	// while the capture still proves the call was reached.
	FindingsStatsResult   apitypes.TriageDTO
	LastFindingsStatsRepo string
	LastUndoFindingID     string
	UndoFindingResult     apitypes.IncidentalFindingDTO
	UndoFindingErr        error

	// MarkFindingDone capture (issue #1723). LastMarkDoneFindingID records the evidence id
	// `findings resolve` targeted; MarkFindingDoneResult is the canned reply; MarkFindingDoneErr
	// wins over Err so a test can model a 404/409 while the capture proves the write was reached.
	LastMarkDoneFindingID string
	MarkFindingDoneResult apitypes.MarkFindingDoneResultDTO
	MarkFindingDoneErr    error

	// Review issue filing (PRD #365 M2). ReviewIssueDraft is the canned issue-draft reply;
	// ReviewFileResult / Last... capture the file write. *Err fields win over Err so a test can
	// model a 404/409 on the write while the capture still proves it was reached.
	ReviewIssueDraft       apitypes.IssueDraftDTO
	GetReviewIssueDraftErr error
	LastReviewDraftRunID   string
	LastReviewDraftRecID   string

	ReviewFileResult     ReviewIssueFileResult
	FileReviewIssueErr   error
	LastFileReviewRunID  string
	LastFileReviewRecID  string
	LastFileReviewRepoID string
	LastFileReviewTitle  string
	LastFileReviewDesc   string

	// GitHub project sync CLI reads (PRD #576 M7). ProjectSyncStatusResult is the
	// canned `project-sync status` reply and LastProjectSyncStatusRepoID records the
	// repo id it was asked about. GetProjectSyncStatusErr wins over the blanket Err so
	// a test can model the not-linked 404 (ExitNotFound) precisely while the capture
	// still proves the read was reached. ResyncProjectSync records its repo id;
	// ResyncProjectSyncErr wins over Err the same way for the resync 404.
	ProjectSyncStatusResult     ProjectSyncStatus
	LastProjectSyncStatusRepoID string
	GetProjectSyncStatusErr     error
	LastResyncProjectSyncRepoID string
	ResyncProjectSyncErr        error

	// Repo run variables (PRD #4416): ListRepoEnv returns RepoEnvResult (or Err) and
	// records the repo id it was asked about.
	RepoEnvResult         apitypes.RunEnvListDTO
	LastListRepoEnvRepoID string
	// User-level run variables (PRD #4416 M4): ListMyEnv returns MyEnvResult (or Err) and
	// counts its calls.
	MyEnvResult    apitypes.RunEnvListDTO
	ListMyEnvCalls int
	// Issue tracker CLI reads (PRD #4173 M6): the canned connections and states replies;
	// LastIssueTrackerStatesRepoID records the repo id the states read was asked about.
	IssueTrackerConnections      []IssueTrackerConnection
	IssueTrackerStatesResult     IssueTrackerStates
	LastIssueTrackerStatesRepoID string

	// GetRunHook, when non-nil, drives GetRun instead of the static RunByID map. It
	// is the sequencing seam `uzi run wait`'s tests need: a poll loop calls GetRun
	// repeatedly, so a test scripts a per-call STATUS SEQUENCE (and injects a
	// transient ExitUnreachable that later recovers) by popping a queue from this
	// hook. A nil hook keeps the static lookup, so every existing GetRun test is
	// unaffected.
	GetRunHook func(id string) (apitypes.RunDTO, error)

	// RunLogsHook, when non-nil, drives RunLogs instead of the static LogsByID map,
	// mirroring GetRunHook. It is the sequencing seam `uzi run wait --min-plan-seq`'s
	// tests need: the poll loop reads the logs each cycle, so a test scripts a
	// per-call MESSAGE SEQUENCE (e.g. a stale plan seq first, then a fresh one) by
	// returning different slices across calls. A nil hook keeps the static filter.
	RunLogsHook func(id string, after int32) ([]apitypes.MessageDTO, error)

	// RunLogsPageCalls records every RunLogsPage query in order, so a test asserts
	// POSITIVE counts and EXACT queries (the #1130 ListRunsCalls style), never a
	// vacuous "not called".
	RunLogsPageCalls []LogsPageQuery

	// Forge-view reads (PRD #1255 M3). PullsResult / CIRunsResult / CIRunDetailResult
	// are the canned list/detail replies; the Last* fields capture the exact wire args
	// so a test can assert the repo id / iid / run id / limit the command forwarded.
	// The *Err fields win over the blanket Err so a test can model a per-verb 404/429
	// while the call capture still proves the read was reached. The *Calls counters
	// mirror ListRunsCalls (no mutex — every consumer is a single-goroutine command
	// test): the --watch termination test asserts GetPull was called ≥2× before it
	// exited 0 on a settled poll.
	PullsResult         []apitypes.PullDTO
	ListPullsCalls      int
	LastListPullsRepoID string
	ListPullsErr        error

	// PullDetailResult is the static GetPull reply; GetPullHook, when non-nil, drives
	// GetPull instead (mirroring GetRunHook), which is the sequencing seam the --watch
	// tests need: the poll loop calls GetPull repeatedly, so a test scripts a per-call
	// SEQUENCE (a pending check first, all-settled next; a transient 429 mid-stream)
	// by returning different values across calls. A nil hook keeps the static reply.
	PullDetailResult  apitypes.PullDetailDTO
	GetPullHook       func(repoID string, iid int64) (apitypes.PullDetailDTO, error)
	GetPullCalls      int
	LastGetPullRepoID string
	LastGetPullIID    int64
	GetPullErr        error

	CIRunsResult      []apitypes.CIRunDTO
	CIRunsUnsupported string
	ListCIRunsCalls   int
	LastCIRunsRepoID  string
	LastCIRunsLimit   int
	ListCIRunsErr     error

	CIRunDetailResult  apitypes.CIRunDetailDTO
	GetCIRunCalls      int
	LastGetCIRunRepoID string
	LastGetCIRunID     int64
	GetCIRunErr        error

	// CreateCIFixRun capture (PRD #1255 M3/D12): CIFixRunResult is the canned created
	// run; the Last* fields record the repo id and ref the command POSTed.
	// CreateCIFixRunErr wins over Err so a test can model the 409 "not failed" precisely
	// while the capture still proves the write was reached.
	CIFixRunResult    apitypes.RunDTO
	LastCIFixRepoID   string
	LastCIFixRef      string
	CreateCIFixRunErr error

	// Durable-recovery archive reads (PRD #1296 M5). RecoverySummaries backs
	// RecoveryArchives, keyed by run id — an absent key yields the zero-value summary,
	// mirroring the server's empty Archives=[] for a run with no captures, so a run-detail
	// summary test can exercise the honest "none" path without a special flag.
	// RecoveryBytes maps a capture id to the exact bundle bytes DownloadRecoveryArchive
	// streams; RecoveryDownloadHook, when non-nil, drives the download instead — the seam a
	// truncated/interrupted/corrupt-stream test needs (write some bytes, then return an
	// error, or write the WRONG bytes). RecoveryDownloadCalls records EACH downloaded
	// capture id IN ORDER, so a test proves NO download was attempted when selection should
	// have failed first (the >1-available-without-selection case). The *Err fields win over
	// the blanket Err so a test can model a summary that reads fine and a download that fails.
	// RunFetchesResult backs RunFetches, keyed by run id for the first page and by
	// "<run id>?after=<cursor>" for a later one (an absent key is an empty page);
	// RunFetchesCalls records each requested key in order. RunFetchesErr wins over the
	// blanket Err.
	RunFetchesResult map[string]apitypes.RunFetchesDTO
	RunFetchesCalls  []string
	RunFetchesErr    error

	RecoverySummaries     map[string]apitypes.RecoveryArchiveSummaryDTO
	RecoveryArchivesErr   error
	RecoveryBytes         map[string][]byte
	RecoveryDownloadHook  func(runID, captureID string, w io.Writer) (int64, error)
	RecoveryDownloadCalls []string
	RecoveryDownloadErr   error

	// Owner custody-hold list + discard (PRD #1349 M5). RecoveryHoldsResult backs
	// RecoveryHolds; RecoveryHoldsErr wins over the blanket Err. DiscardHoldCalls records EACH
	// (run, hold) discard IN ORDER, so a CLI test proves NO mutation was attempted on a
	// cancelled/declined prompt or a non-TTY refusal (the list stays empty); DiscardHoldErr,
	// when set, is returned by DiscardRecoveryHold (e.g. a 404 for a foreign/absent hold).
	RecoveryHoldsResult apitypes.RecoveryCustodyHoldsDTO
	RecoveryHoldsErr    error
	DiscardHoldCalls    []DiscardHoldCall
	DiscardHoldErr      error

	// Fresh resume (issue #4628). FreshResumePreviewResult/Err back FreshResumePreview;
	// FreshResumeStartResult/Err back StartFreshResume and FreshResumeStartCalls records each
	// request in order so a test can assert the request_id reuse rule and that a declined
	// confirm sent nothing.
	FreshResumePreviewResult apitypes.FreshResumePreviewDTO
	FreshResumePreviewErr    error
	FreshResumeStartResult   apitypes.FreshResumeStartDTO
	FreshResumeStartErr      error
	FreshResumeStartCalls    []FreshResumeStartCall

	// Admin run debug (issue #4198). RecoveryHoldsScopedResult/Err back RecoveryHoldsScoped and
	// RecoveryHoldsScopedCalls records each selector; AdminRunsDebugResult/Err back
	// AdminListRunsDebug and AdminListRunsDebugCalls records each filter pair;
	// RunInputsAdminDebug[id]=true makes RunInputsMeta report the admin_debug_read marker and
	// RunInputsMetaCalls counts calls.
	RecoveryHoldsScopedResult apitypes.RecoveryCustodyHoldsDTO
	RecoveryHoldsScopedErr    error
	RecoveryHoldsScopedCalls  []RecoveryHoldsScopedCall
	AdminRunsDebugResult      apitypes.AdminRunsDebugDTO
	AdminRunsDebugErr         error
	AdminListRunsDebugCalls   []AdminListRunsDebugCall
	RunInputsAdminDebug       map[string]bool
	// AdminRunWritersOut/Err back AdminRunWriters (issue #4618); the Err wins over the blanket Err.
	AdminRunWritersOut   apitypes.RunWritersDTO
	AdminRunWritersErr   error
	AdminRunWritersCalls []AdminRunWritersCall
	RunInputsMetaCalls   int

	// Owner held-publication list + early expiry (issue #2545). HeldPublicationsResult backs
	// HeldPublications and HeldExpireResult backs ExpireHeldPublications; HeldErr wins over the
	// blanket Err. HeldExpireCalls records each run id expired IN ORDER, so a CLI test proves NO
	// expiry was attempted on a declined prompt or a non-TTY refusal (the list stays empty).
	HeldPublicationsResult apitypes.HeldPublicationsDTO
	HeldExpireResult       apitypes.HeldPublicationsExpireDTO
	HeldErr                error
	HeldExpireCalls        []string

	// Err, when non-nil, is returned by every method (before any lookup).
	Err error
}

// EnableCatalogCall records one per-repo catalog enable the multi-repo fan-out issued
// (PRD #589 M3), so a CLI test can assert the exact (repo, slug) sequence.
type EnableCatalogCall struct {
	RepoID string
	Slug   string
}

// LabelCall records one CheckRepoLabels / EnsureRepoLabels call (PRD #589 M4): the repo it
// targeted and the labels it was asked about, so a CLI test can assert the guardrail
// checked (and, on confirm, ensured) the right selector on the right repo.
type LabelCall struct {
	RepoID string
	Labels []string
}

var _ Client = (*FakeClient)(nil)

// RecoveryHoldsScopedCall is one RecoveryHoldsScoped selector.
type RecoveryHoldsScopedCall struct {
	UserID string
	RunID  string
}

// AdminRunWritersCall is one AdminRunWriters argument set.
type AdminRunWritersCall struct {
	RepoID string
	Branch string
	MRIID  int64
}

// AdminListRunsDebugCall is one AdminListRunsDebug filter set.
type AdminListRunsDebugCall struct {
	UserID   string
	Since    string
	Statuses []string
}

// FindingIssueDraft records the evidence id and returns its canned draft, or a not-found exit
// when FindingDrafts has no entry for it.
func (f *FakeClient) FindingIssueDraft(_ context.Context, evidenceID string) (apitypes.IncidentalFindingIssueDraftDTO, error) {
	f.LastFindingDraftIDs = append(f.LastFindingDraftIDs, evidenceID)
	if f.FindingIssueDraftErr != nil {
		return apitypes.IncidentalFindingIssueDraftDTO{}, f.FindingIssueDraftErr
	}
	if f.Err != nil {
		return apitypes.IncidentalFindingIssueDraftDTO{}, f.Err
	}
	d, ok := f.FindingDrafts[evidenceID]
	if !ok {
		return apitypes.IncidentalFindingIssueDraftDTO{}, Exitf(ExitNotFound, "finding not found")
	}
	return d, nil
}

// FileFindingGroup records the disposition ids and returns the canned result and accepted flag.
func (f *FakeClient) FileFindingGroup(_ context.Context, dispositionIDs []string, sendToUzi bool) (apitypes.FindingGroupFileResultDTO, bool, error) {
	f.LastFileFindingGroupIDs = append([]string(nil), dispositionIDs...)
	f.LastFileFindingGroupSendToUzi = sendToUzi
	if f.FileFindingGroupErr != nil {
		return apitypes.FindingGroupFileResultDTO{}, false, f.FileFindingGroupErr
	}
	if f.Err != nil {
		return apitypes.FindingGroupFileResultDTO{}, false, f.Err
	}
	return f.FileFindingGroupResult, f.FileFindingGroupAccepted, nil
}

// ReleaseFindingGroup records the operation id and returns the canned result.
func (f *FakeClient) ReleaseFindingGroup(_ context.Context, operationID string) (apitypes.FindingGroupReleaseResultDTO, error) {
	f.LastReleaseFindingGroupOp = operationID
	if f.ReleaseFindingGroupErr != nil {
		return apitypes.FindingGroupReleaseResultDTO{}, f.ReleaseFindingGroupErr
	}
	if f.Err != nil {
		return apitypes.FindingGroupReleaseResultDTO{}, f.Err
	}
	return f.ReleaseFindingGroupResult, nil
}
