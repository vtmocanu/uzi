import type {
  AnalyticsScopeDTO,
  AnalyticsBucketDTO,
  AnalyticsRollingDTO,
  AnalyticsEnvelopeDTO,
  AnalyticsRepoOptionDTO,
  AnalyticsRepoOptionsDTO,
  AnalyticsUserOptionDTO,
  AnalyticsUserOptionsDTO,
  AnalyticsOptionsDTO,
  AnalyticsDisclosureDTO,
  AnalyticsCoverageDTO,
  AnalyticsSpendBlockDTO,
  AnalyticsSpendCellDTO,
  AnalyticsSpendTotalsDTO,
  AnalyticsSplitGroupDTO,
  AnalyticsSplitDTO,
  AnalyticsRatioDTO,
  AnalyticsRatioCellDTO,
  AnalyticsRatioPanelDTO,
  AnalyticsCacheReadDTO,
  AnalyticsTopRunDTO,
  AnalyticsNullableNumberDTO,
  AnalyticsOutcomesDTO,
  AnalyticsBreakdownRowDTO,
  AnalyticsBreakdownDTO,
  AnalyticsSpendDTO,
  AnalyticsPROutcomesDTO,
  AnalyticsSnapshotMetaDTO,
  AnalyticsSpendSnapshotDTO,
  AnalyticsReliabilityBlockDTO,
  AnalyticsReliabilityTotalsDTO,
  AnalyticsReliabilityCellDTO,
  AnalyticsReliabilityCauseDTO,
  AnalyticsReliabilityCausesDTO,
  AnalyticsReliabilityPointDTO,
  AnalyticsReliabilityHarnessSeriesDTO,
  AnalyticsReliabilityRollingDTO,
  AnalyticsReliabilityRowDTO,
  AnalyticsReliabilityBreakdownDTO,
  AnalyticsReliabilityLatestFailureDTO,
  AnalyticsReliabilityNeedsLandingDTO,
  AnalyticsReliabilitySupportingFailuresDTO,
  AnalyticsReliabilitySupportingKindDTO,
  AnalyticsReliabilitySupportingLatestDTO,
  AnalyticsSupportingRunKind,
  AnalyticsReliabilityDTO,
  AnalyticsCapacityDTO,
  AnalyticsCapacityFiltersDTO,
  AnalyticsCapacityPopulationDTO,
  AnalyticsCapacityLimitationDTO,
  AnalyticsCapacityOccupancyCellDTO,
  AnalyticsCapacityOccupancyBucketDTO,
  AnalyticsCapacityOccupancyDTO,
  AnalyticsCapacityUsageWaitCellDTO,
  AnalyticsCapacityUsageWaitBucketDTO,
  AnalyticsCapacityUsageWaitDTO,
  AnalyticsCapacityNotTrackedDTO,
  AnalyticsCapacityEffectiveScopeDTO,
  AnalyticsCapacitySlotsDTO,
  AnalyticsCapacitySlotsBucketDTO,
  AnalyticsCapacitySlotsEffectiveScopeDTO,
  AnalyticsCapacitySlotsExcludedDTO,
  AnalyticsCapacityGaugeBaseDTO,
  AnalyticsCapacityAnthropicIdentityDTO,
  AnalyticsCapacityAnthropicGaugeDTO,
  AnalyticsCapacityCodexIdentityDTO,
  AnalyticsCapacityCodexGaugeDTO,
  AnalyticsCapacityGaugesDTO,
  AnalyticsQualityDTO,
  AnalyticsFlowFiltersDTO,
  AnalyticsFlowWaitStateDTO,
  AnalyticsFlowWaitingDTO,
  AnalyticsFlowCreatedCellDTO,
  AnalyticsFlowCreatedDTO,
  AnalyticsFlowOutcomeCountsDTO,
  AnalyticsFlowFinishedCellDTO,
  AnalyticsFlowFinishedDTO,
  AnalyticsFlowActivityDTO,
  AnalyticsFlowFirstStartDTO,
  AnalyticsFlowResponseReasonsDTO,
  AnalyticsFlowUnknownDTO,
  AnalyticsFlowPlanResponseDTO,
  AnalyticsFlowStagesDTO,
  AnalyticsFlowPlanningDTO,
  AnalyticsFlowOutcomesDTO,
  AnalyticsFlowFunnelDisclosureDTO,
  AnalyticsFlowPRUnitCellDTO,
  AnalyticsFlowPRUnitsDTO,
  AnalyticsFlowFunnelDTO,
  AnalyticsFlowApprovalReasonsDTO,
  AnalyticsFlowApprovalUnknownDTO,
  AnalyticsFlowApprovalDTO,
  AnalyticsFlowHistogramBinDTO,
  AnalyticsFlowElapsedCellDTO,
  AnalyticsFlowElapsedDTO,
  AnalyticsFlowDTO,
  AnalyticsFlowRunEndToMergeDTO,
} from "./apiTypes";
import analyticsReliabilityFull from "../../../fixtures/api-contract/analytics_reliability.full.json";
import analyticsReliabilityZero from "../../../fixtures/api-contract/analytics_reliability.zero.json";
import analyticsOptionsFull from "../../../fixtures/api-contract/analytics_options.full.json";
import analyticsOptionsZero from "../../../fixtures/api-contract/analytics_options.zero.json";
import analyticsSpendSnapshotFull from "../../../fixtures/api-contract/analytics_spend_snapshot.full.json";
import analyticsSpendSnapshotZero from "../../../fixtures/api-contract/analytics_spend_snapshot.zero.json";
import analyticsSpendFull from "../../../fixtures/api-contract/analytics_spend.full.json";
import analyticsSpendZero from "../../../fixtures/api-contract/analytics_spend.zero.json";
import analyticsCapacityFull from "../../../fixtures/api-contract/analytics_capacity.full.json";
import analyticsCapacityZero from "../../../fixtures/api-contract/analytics_capacity.zero.json";
import analyticsQualityFull from "../../../fixtures/api-contract/analytics_quality.full.json";
import analyticsQualityZero from "../../../fixtures/api-contract/analytics_quality.zero.json";
import analyticsFlowFull from "../../../fixtures/api-contract/analytics_flow.full.json";
import analyticsFlowZero from "../../../fixtures/api-contract/analytics_flow.zero.json";
import type { CrossCheckHistoryDTO, CrossCheckHistoryAvailabilityDTO, FileFindingRequest, FindingGroupFileRequest } from "./apiTypes";
import type { EvalListItem, EvalView } from "./apiTypes";
import evalListItemFull from "../../../fixtures/api-contract/eval_list_item.full.json";
import evalListItemZero from "../../../fixtures/api-contract/eval_list_item.zero.json";
import evalViewFull from "../../../fixtures/api-contract/eval_view.full.json";
import evalViewZero from "../../../fixtures/api-contract/eval_view.zero.json";
import crossHistoryFull from "../../../fixtures/api-contract/cross_check_history.full.json";
import crossHistoryZero from "../../../fixtures/api-contract/cross_check_history.zero.json";
import crossAvailabilityFull from "../../../fixtures/api-contract/cross_check_history_availability.full.json";
import crossAvailabilityZero from "../../../fixtures/api-contract/cross_check_history_availability.zero.json";

it("consumes cross-check history full and zero contracts", () => {
  const full: CrossCheckHistoryDTO = crossHistoryFull;
  const historyKeys: never = null as unknown as Exclude<keyof CrossCheckHistoryDTO, keyof typeof crossHistoryFull> | Exclude<keyof typeof crossHistoryFull, keyof CrossCheckHistoryDTO>;
  type Group = CrossCheckHistoryDTO["groups"][number];
  type RecordedGroup = typeof crossHistoryFull.groups[number];
  const groupKeys: never = null as unknown as Exclude<keyof Group, keyof RecordedGroup> | Exclude<keyof RecordedGroup, keyof Group>;
  type Attempt = Group["attempts"][number];
  type RecordedAttempt = RecordedGroup["attempts"][number];
  const attemptKeys: never = null as unknown as Exclude<keyof Attempt, keyof RecordedAttempt> | Exclude<keyof RecordedAttempt, keyof Attempt>;
  const availabilityKeys: never = null as unknown as Exclude<keyof CrossCheckHistoryAvailabilityDTO, keyof typeof crossAvailabilityFull> | Exclude<keyof typeof crossAvailabilityFull, keyof CrossCheckHistoryAvailabilityDTO>;
  void [historyKeys, groupKeys, attemptKeys, availabilityKeys];
  const zero: Omit<CrossCheckHistoryDTO, "groups"> & { groups: CrossCheckHistoryDTO["groups"] | null } = crossHistoryZero;
  const available: CrossCheckHistoryAvailabilityDTO = crossAvailabilityFull;
  const empty: CrossCheckHistoryAvailabilityDTO = crossAvailabilityZero;
  expect(full.groups[0].attempts[0].stage).toBe("x");
  expect(zero.groups).toBeNull();
  expect(available.available).toBe(true);
  expect(empty.available).toBe(false);
});
import fileFindingRequestZero from "../../../fixtures/api-contract/file_finding_request.zero.json";
import fileFindingRequestFull from "../../../fixtures/api-contract/file_finding_request.full.json";
import findingGroupFileRequestZero from "../../../fixtures/api-contract/finding_group_file_request.zero.json";
import findingGroupFileRequestFull from "../../../fixtures/api-contract/finding_group_file_request.full.json";
import { describe, expect, it } from "vitest";
import type { PlanCrossCheckSummary } from "./apiTypes";
import { readFileSync } from "node:fs";
import type {
  Run,
  RunListItem,
  RunSummaryItem,
  RunJob,
  Repo,
  RepoIssueTrackerLink,
  AdminDockerAllowlistRepo,
  AdminDockerAllowlistRepos,
  RunMessage,
  Schedule,
  CIEpisodeDTO,
  CIEpisodePage,
  ScheduleInput,
  RunNowResponse,
  LastFireStarted,
  Worker,
  AdminWorker,
  User,
  Memory,
  SecretMeta,
  RunUsage,
  RunOutcomes,
  AdminUsageUser,
  AdminUsage,
  SelfUsage,
  UserSettings,
  SlackNotifyPrefs,
  CatalogDefault,
  CrossCheckPinDTO,
  CatalogEntry,
  AdminCliToken,
  Board,
  Card,
  LatestRun,
  BoardColumn,
  Skill,
  SettingsResponse,
  SessionResponse,
  VaultStatus,
  VaultToggleResponse,
  AccountResetLink,
  ResetLinkPreview,
  ResetLinkPreviewRequest,
  ResetLinkRedeemRequest,
  AdminRateLimitUser,
  Branding,
  Chat,
  AgentTemplate,
  SchedulePauseDTO,
  IncidentalFinding,
  Pull,
  PullDetail,
  Check,
  PullReview,
  MergeState,
  CIRun,
  CIRunDetail,
  CIJob,
  CIStep,
  RecoveryArchive,
  RecoveryPrerequisiteClosure,
  RecoveryArchiveSummary,
  RecoveryCustodyHold,
  RecoveryCustodyAggregate,
  HeldPublication,
  HeldPublications,
  AdminRunsDebug,
  AdminRepoActivity,
  RunInputsEnvelope,
  RecoveryCustodyHolds,
  GuardrailOverrideRequest,
  CodexAccountRateLimit,
  CodexAdminRateLimitRow,
  EffectiveSettings,
  EffectiveModelCell,
  EffectiveEffortCell,
  Credential,
  HarnessValue,
  ScheduleAlternative,
  ScheduleSettingsPreview,
  ScheduleSettingsPreviewRequest,
  StartPreview,
  StartPreviewAlternative,
  StartPreviewRequest,
  HealthDoc,
  BuildInfo,
  ReleaseCheckStatus,
  Product,
  ProductOAuthClient,
  OAuthAuthorizeRequest,
  OAuthConnection,
  AdminOAuthConnection,
  OAuthRedirect,
  RotateProductClientSecretResponse,
  ProductToken,
  AdminProductToken,
  ProductTokenMint,
  V1Whoami,
  AdminDeleteProductResponse,
  MintableProduct,
  EgressProfile,
  AdminWorkerSizes,
  ProductSkills,
} from "./apiTypes";

import buildInfoZero from "../../../fixtures/api-contract/build_info.zero.json";
import buildInfoFull from "../../../fixtures/api-contract/build_info.full.json";
import releaseCheckStatusZero from "../../../fixtures/api-contract/release_check_status.zero.json";
import releaseCheckStatusFull from "../../../fixtures/api-contract/release_check_status.full.json";
import runZero from "../../../fixtures/api-contract/run.zero.json";
import runFull from "../../../fixtures/api-contract/run.full.json";
import runListItemZero from "../../../fixtures/api-contract/run_list_item.zero.json";
import runListItemFull from "../../../fixtures/api-contract/run_list_item.full.json";
import runSummaryItemZero from "../../../fixtures/api-contract/run_summary_item.zero.json";
import runSummaryItemFull from "../../../fixtures/api-contract/run_summary_item.full.json";
import repoZero from "../../../fixtures/api-contract/repo.zero.json";
import repoFull from "../../../fixtures/api-contract/repo.full.json";
import dockerAllowlistRepoZero from "../../../fixtures/api-contract/admin_docker_allowlist_repo.zero.json";
import dockerAllowlistRepoFull from "../../../fixtures/api-contract/admin_docker_allowlist_repo.full.json";
import dockerAllowlistReposZero from "../../../fixtures/api-contract/admin_docker_allowlist_repos.zero.json";
import dockerAllowlistReposFull from "../../../fixtures/api-contract/admin_docker_allowlist_repos.full.json";
import messageZero from "../../../fixtures/api-contract/message.zero.json";
import messageFull from "../../../fixtures/api-contract/message.full.json";
import scheduleZero from "../../../fixtures/api-contract/schedule.zero.json";
import scheduleFull from "../../../fixtures/api-contract/schedule.full.json";
import ciEpisodeZero from "../../../fixtures/api-contract/ci_episode.zero.json";
import ciEpisodeFull from "../../../fixtures/api-contract/ci_episode.full.json";
import ciEpisodePageZero from "../../../fixtures/api-contract/ci_episode_page.zero.json";
import ciEpisodePageFull from "../../../fixtures/api-contract/ci_episode_page.full.json";
import scheduleRunNowZero from "../../../fixtures/api-contract/schedule_run_now.zero.json";
import scheduleRunNowFull from "../../../fixtures/api-contract/schedule_run_now.full.json";
import scheduleInputZero from "../../../fixtures/api-contract/schedule_input.zero.json";
import scheduleInputFull from "../../../fixtures/api-contract/schedule_input.full.json";
import workerZero from "../../../fixtures/api-contract/worker.zero.json";
import workerFull from "../../../fixtures/api-contract/worker.full.json";
import adminWorkerZero from "../../../fixtures/api-contract/admin_worker.zero.json";
import adminWorkerFull from "../../../fixtures/api-contract/admin_worker.full.json";
import userZero from "../../../fixtures/api-contract/user.zero.json";
import userFull from "../../../fixtures/api-contract/user.full.json";
import agentMemoryZero from "../../../fixtures/api-contract/agent_memory.zero.json";
import agentMemoryFull from "../../../fixtures/api-contract/agent_memory.full.json";
import secretZero from "../../../fixtures/api-contract/secret.zero.json";
import secretFull from "../../../fixtures/api-contract/secret.full.json";
import adminUserUsageZero from "../../../fixtures/api-contract/admin_user_usage.zero.json";
import adminUserUsageFull from "../../../fixtures/api-contract/admin_user_usage.full.json";
import adminUsageZero from "../../../fixtures/api-contract/admin_usage.zero.json";
import adminUsageFull from "../../../fixtures/api-contract/admin_usage.full.json";
import usageZero from "../../../fixtures/api-contract/usage.zero.json";
import usageFull from "../../../fixtures/api-contract/usage.full.json";
import runOutcomesZero from "../../../fixtures/api-contract/run_outcomes.zero.json";
import runOutcomesFull from "../../../fixtures/api-contract/run_outcomes.full.json";
import slackNotifyPrefsZero from "../../../fixtures/api-contract/slack_notify_prefs.zero.json";
import slackNotifyPrefsFull from "../../../fixtures/api-contract/slack_notify_prefs.full.json";
import userSettingsZero from "../../../fixtures/api-contract/user_settings.zero.json";
import userSettingsFull from "../../../fixtures/api-contract/user_settings.full.json";
import effectiveSettingsZero from "../../../fixtures/api-contract/effective_settings.zero.json";
import effectiveSettingsFull from "../../../fixtures/api-contract/effective_settings.full.json";
import startPreviewZero from "../../../fixtures/api-contract/effective_settings_start_preview.zero.json";
import startPreviewFull from "../../../fixtures/api-contract/effective_settings_start_preview.full.json";
import schedulePreviewZero from "../../../fixtures/api-contract/effective_settings_schedule_preview.zero.json";
import schedulePreviewFull from "../../../fixtures/api-contract/effective_settings_schedule_preview.full.json";
import schedulePreviewRequestZero from "../../../fixtures/api-contract/effective_settings_schedule_preview_request.zero.json";
import schedulePreviewRequestFull from "../../../fixtures/api-contract/effective_settings_schedule_preview_request.full.json";
import startPreviewRequestZero from "../../../fixtures/api-contract/effective_settings_start_preview_request.zero.json";
import startPreviewRequestFull from "../../../fixtures/api-contract/effective_settings_start_preview_request.full.json";
import settingsUserSettingsFull from "../../../fixtures/api-contract/settings_user_settings.full.json";
import settingsUserSettingsZero from "../../../fixtures/api-contract/settings_user_settings.zero.json";
import catalogEntryZero from "../../../fixtures/api-contract/catalog_entry.zero.json";
import catalogEntryFull from "../../../fixtures/api-contract/catalog_entry.full.json";
import cliTokenZero from "../../../fixtures/api-contract/cli_token.zero.json";
import cliTokenFull from "../../../fixtures/api-contract/cli_token.full.json";
import boardZero from "../../../fixtures/api-contract/board.zero.json";
import boardFull from "../../../fixtures/api-contract/board.full.json";
import cardZero from "../../../fixtures/api-contract/card.zero.json";
import cardFull from "../../../fixtures/api-contract/card.full.json";
import columnZero from "../../../fixtures/api-contract/column.zero.json";
import columnFull from "../../../fixtures/api-contract/column.full.json";
import skillZero from "../../../fixtures/api-contract/skill.zero.json";
import skillFull from "../../../fixtures/api-contract/skill.full.json";
import settingsZero from "../../../fixtures/api-contract/settings.zero.json";
import settingsFull from "../../../fixtures/api-contract/settings.full.json";
import brandingZero from "../../../fixtures/api-contract/branding.zero.json";
import brandingFull from "../../../fixtures/api-contract/branding.full.json";
import chatZero from "../../../fixtures/api-contract/chat.zero.json";
import chatFull from "../../../fixtures/api-contract/chat.full.json";
import metadataCorpus from "../../../fixtures/api-contract/cross_check_metadata.behavior.json";
import agentTemplateZero from "../../../fixtures/api-contract/agent_template.zero.json";
import agentTemplateFull from "../../../fixtures/api-contract/agent_template.full.json";
import schedulePauseZero from "../../../fixtures/api-contract/schedule_pause.zero.json";
import schedulePauseFull from "../../../fixtures/api-contract/schedule_pause.full.json";
import findingZero from "../../../fixtures/api-contract/finding.zero.json";
import findingFull from "../../../fixtures/api-contract/finding.full.json";
import pullZero from "../../../fixtures/api-contract/pull.zero.json";
import pullFull from "../../../fixtures/api-contract/pull.full.json";
import pullDetailZero from "../../../fixtures/api-contract/pull_detail.zero.json";
import pullDetailFull from "../../../fixtures/api-contract/pull_detail.full.json";
import checkZero from "../../../fixtures/api-contract/check.zero.json";
import checkFull from "../../../fixtures/api-contract/check.full.json";
import pullReviewZero from "../../../fixtures/api-contract/pull_review.zero.json";
import pullReviewFull from "../../../fixtures/api-contract/pull_review.full.json";
import mergeStateZero from "../../../fixtures/api-contract/merge_state.zero.json";
import mergeStateFull from "../../../fixtures/api-contract/merge_state.full.json";
import ciRunZero from "../../../fixtures/api-contract/ci_run.zero.json";
import ciRunFull from "../../../fixtures/api-contract/ci_run.full.json";
import ciRunDetailZero from "../../../fixtures/api-contract/ci_run_detail.zero.json";
import ciRunDetailFull from "../../../fixtures/api-contract/ci_run_detail.full.json";
import ciJobZero from "../../../fixtures/api-contract/ci_job.zero.json";
import ciJobFull from "../../../fixtures/api-contract/ci_job.full.json";
import ciStepZero from "../../../fixtures/api-contract/ci_step.zero.json";
import ciStepFull from "../../../fixtures/api-contract/ci_step.full.json";
import recoveryPrerequisiteClosureZero from "../../../fixtures/api-contract/recovery_prerequisite_closure.zero.json";
import recoveryPrerequisiteClosureFull from "../../../fixtures/api-contract/recovery_prerequisite_closure.full.json";
import recoveryArchiveZero from "../../../fixtures/api-contract/recovery_archive.zero.json";
import recoveryArchiveFull from "../../../fixtures/api-contract/recovery_archive.full.json";
import recoveryArchiveSummaryZero from "../../../fixtures/api-contract/recovery_archive_summary.zero.json";
import recoveryArchiveSummaryFull from "../../../fixtures/api-contract/recovery_archive_summary.full.json";
import recoveryCustodyHoldZero from "../../../fixtures/api-contract/recovery_custody_hold.zero.json";
import recoveryCustodyHoldFull from "../../../fixtures/api-contract/recovery_custody_hold.full.json";
import recoveryCustodyAggregateZero from "../../../fixtures/api-contract/recovery_custody_aggregate.zero.json";
import recoveryCustodyAggregateFull from "../../../fixtures/api-contract/recovery_custody_aggregate.full.json";
import adminRunsDebugZero from "../../../fixtures/api-contract/admin_runs_debug.zero.json";
import adminRunsDebugFull from "../../../fixtures/api-contract/admin_runs_debug.full.json";
import adminRepoActivityZero from "../../../fixtures/api-contract/admin_repo_activity.zero.json";
import adminRepoActivityFull from "../../../fixtures/api-contract/admin_repo_activity.full.json";
import runInputsEnvelopeZero from "../../../fixtures/api-contract/run_inputs_envelope.zero.json";
import runInputsEnvelopeFull from "../../../fixtures/api-contract/run_inputs_envelope.full.json";
import heldPublicationsZero from "../../../fixtures/api-contract/held_publications.zero.json";
import heldPublicationsFull from "../../../fixtures/api-contract/held_publications.full.json";
import recoveryCustodyHoldsZero from "../../../fixtures/api-contract/recovery_custody_holds.zero.json";
import recoveryCustodyHoldsFull from "../../../fixtures/api-contract/recovery_custody_holds.full.json";
import guardrailOverrideRequestZero from "../../../fixtures/api-contract/guardrail_override_request.zero.json";
import guardrailOverrideRequestFull from "../../../fixtures/api-contract/guardrail_override_request.full.json";
import codexAccountRateLimitZero from "../../../fixtures/api-contract/codex_account_rate_limit.zero.json";
import codexAccountRateLimitFull from "../../../fixtures/api-contract/codex_account_rate_limit.full.json";
import authSessionZero from "../../../fixtures/api-contract/auth_session.zero.json";
import authSessionFull from "../../../fixtures/api-contract/auth_session.full.json";
import vaultStatusZero from "../../../fixtures/api-contract/vault_status.zero.json";
import vaultStatusFull from "../../../fixtures/api-contract/vault_status.full.json";
import vaultToggleZero from "../../../fixtures/api-contract/vault_toggle.zero.json";
import vaultToggleFull from "../../../fixtures/api-contract/vault_toggle.full.json";
import accountResetLinkZero from "../../../fixtures/api-contract/account_reset_link.zero.json";
import accountResetLinkFull from "../../../fixtures/api-contract/account_reset_link.full.json";
import resetLinkPreviewZero from "../../../fixtures/api-contract/reset_link_preview.zero.json";
import resetLinkPreviewFull from "../../../fixtures/api-contract/reset_link_preview.full.json";
import resetLinkPreviewRequestZero from "../../../fixtures/api-contract/reset_link_preview_request.zero.json";
import resetLinkPreviewRequestFull from "../../../fixtures/api-contract/reset_link_preview_request.full.json";
import resetLinkRedeemRequestZero from "../../../fixtures/api-contract/reset_link_redeem_request.zero.json";
import resetLinkRedeemRequestFull from "../../../fixtures/api-contract/reset_link_redeem_request.full.json";
import anthropicAdminRateLimitRowZero from "../../../fixtures/api-contract/anthropic_admin_rate_limit_row.zero.json";
import anthropicAdminRateLimitRowFull from "../../../fixtures/api-contract/anthropic_admin_rate_limit_row.full.json";
import codexAdminRateLimitRowZero from "../../../fixtures/api-contract/codex_admin_rate_limit_row.zero.json";
import codexAdminRateLimitRowFull from "../../../fixtures/api-contract/codex_admin_rate_limit_row.full.json";
import healthDocZero from "../../../fixtures/api-contract/health_doc.zero.json";
import healthDocFull from "../../../fixtures/api-contract/health_doc.full.json";
import productZero from "../../../fixtures/api-contract/product.zero.json";
import productFull from "../../../fixtures/api-contract/product.full.json";
import rotateProductClientSecretZero from "../../../fixtures/api-contract/rotate_product_client_secret.zero.json";
import rotateProductClientSecretFull from "../../../fixtures/api-contract/rotate_product_client_secret.full.json";
import oauthAuthorizeRequestZero from "../../../fixtures/api-contract/oauth_authorize_request.zero.json";
import oauthAuthorizeRequestFull from "../../../fixtures/api-contract/oauth_authorize_request.full.json";
import oauthRedirectResponseZero from "../../../fixtures/api-contract/oauth_redirect_response.zero.json";
import oauthRedirectResponseFull from "../../../fixtures/api-contract/oauth_redirect_response.full.json";
import oauthConnectionZero from "../../../fixtures/api-contract/oauth_connection.zero.json";
import oauthConnectionFull from "../../../fixtures/api-contract/oauth_connection.full.json";
import adminOauthConnectionZero from "../../../fixtures/api-contract/admin_oauth_connection.zero.json";
import adminOauthConnectionFull from "../../../fixtures/api-contract/admin_oauth_connection.full.json";
import productTokenZero from "../../../fixtures/api-contract/product_token.zero.json";
import runJobZero from "../../../fixtures/api-contract/run_job.zero.json";
import runJobFull from "../../../fixtures/api-contract/run_job.full.json";
import productTokenFull from "../../../fixtures/api-contract/product_token.full.json";
import adminProductTokenZero from "../../../fixtures/api-contract/admin_product_token.zero.json";
import adminProductTokenFull from "../../../fixtures/api-contract/admin_product_token.full.json";
import mintProductTokenZero from "../../../fixtures/api-contract/mint_product_token.zero.json";
import mintProductTokenFull from "../../../fixtures/api-contract/mint_product_token.full.json";
import adminDeleteProductZero from "../../../fixtures/api-contract/admin_delete_product.zero.json";
import adminDeleteProductFull from "../../../fixtures/api-contract/admin_delete_product.full.json";
import mintableProductZero from "../../../fixtures/api-contract/mintable_product.zero.json";
import mintableProductFull from "../../../fixtures/api-contract/mintable_product.full.json";
import v1WhoamiZero from "../../../fixtures/api-contract/v1_whoami.zero.json";
import v1WhoamiFull from "../../../fixtures/api-contract/v1_whoami.full.json";
import egressProfileZero from "../../../fixtures/api-contract/egress_profile.zero.json";
import egressProfileFull from "../../../fixtures/api-contract/egress_profile.full.json";
import adminWorkerSizesZero from "../../../fixtures/api-contract/admin_worker_sizes.zero.json";
import adminWorkerSizesFull from "../../../fixtures/api-contract/admin_worker_sizes.full.json";
import productSkillsZero from "../../../fixtures/api-contract/product_skills.zero.json";
import productSkillsFull from "../../../fixtures/api-contract/product_skills.full.json";

// The api ⇄ SPA JSON wire-contract (PRD #982). This is the VITEST HALF; the Go
// half is api/internal/apitypes/contract_test.go. Neither reads the other: each
// side checks the SAME recorded fixtures under fixtures/api-contract/ with its
// OWN production definition (the Go struct, the TS type here), so a failure names
// the side that drifted. The precedent shape is fixtures/run-usage.
//
// Per DTO two fixtures:
//   <stem>.zero.json  == json.Marshal(T{})            — every null the type emits
//   <stem>.full.json  == json.Marshal(populate(T{}))  — key set + value kinds
//
// Three compile-time assertions per DTO (a tsc error here is a red gate:web, so
// the drift is caught by the typechecker, not only by vitest):
//   1. key-set equality, both directions (each `Exclude` must be `never`)
//   2. nullability: every null the zero value emits is accepted (ZeroOf exemptions)
//   3. value kinds: the populated shape is accepted with literal unions widened
// plus a runtime self-check that the fixtures exist and that assertion 2 is not
// vacuous (its zero.json really does carry a null).
//
// 🔴 THE FIXTURES ARE RECORDED, NOT AUTHORED. There is no -update flag; the Go
// half prints the exact JSON on a mismatch so re-recording is a copy-paste. The
// Go half additionally needs `go test -count=1` because fixtures/ sits above
// api/ and does not enter that module's test cache; vitest has no such cache.

// Widen<T> maps every string-literal union member to `string` (and number/boolean
// likewise), recursing through arrays and objects, while leaving null, undefined
// and unknown untouched. A JSON import types the fixture's "queued" as `string`,
// so a raw `= runZero` would false-fail on `status: RunStatus`; Widen keeps the
// nullability and kind checks (`title: string | null` still rejects a fixture
// null in a never-null slot) while ignoring enum narrowing. What it gives up is
// stated in the README under "What this cannot catch": an enum member the server
// adds and the TS union lacks is not caught here.
type Widen<T> = T extends string
  ? string
  : T extends number
    ? number
    : T extends boolean
      ? boolean
      : T extends readonly (infer E)[]
        ? Widen<E>[]
        : T extends object
          ? { [K in keyof T]: Widen<T[K]> }
          : T;

// ProductZero is the recorded zero marshal of a Product (PRD #1910): allowed_job_types and the
// nested oauth_client's two slices are nil-slice nulls the handler normalizes to [].
type ProductZero = Omit<ZeroOf<Product, "allowed_job_types">, "oauth_client"> & {
  oauth_client: ZeroOf<ProductOAuthClient, "redirect_uris" | "scopes">;
};

// ZeroOf<T, NeverNull> is Widen<T> with the named fields additionally accepting
// null. It is the per-field, reason-carrying exemption list of Decision 7: the
// zero fixture is json.Marshal(T{}), which emits null for every nil slice, but a
// mapper normalizes some of those to [] on the real wire, so the TS type is right
// to say never-null. Naming the field as a string literal means a rename breaks
// the exemption too, and the README cites the mapper line for each.
type ZeroOf<T, NeverNull extends keyof T = never> = {
  [K in keyof T]: K extends NeverNull ? Widen<T[K]> | null : Widen<T[K]>;
};

// ── Build info: the public version response, including optional latest_rc. ──
const _buildInfoMissing: never = null as unknown as Exclude<keyof BuildInfo, keyof typeof buildInfoFull>;
const _buildInfoExtra: never = null as unknown as Exclude<keyof typeof buildInfoFull, keyof BuildInfo>;
const _buildInfoZero: ZeroOf<BuildInfo> = buildInfoZero;
const _buildInfoFull: Widen<BuildInfo> = buildInfoFull;
void _buildInfoMissing;
void _buildInfoExtra;
void _buildInfoZero;
void _buildInfoFull;

const _releaseCheckStatusMissing: never = null as unknown as Exclude<keyof ReleaseCheckStatus, keyof typeof releaseCheckStatusFull>;
const _releaseCheckStatusExtra: never = null as unknown as Exclude<keyof typeof releaseCheckStatusFull, keyof ReleaseCheckStatus>;
const _releaseCheckStatusZero: ZeroOf<ReleaseCheckStatus> = releaseCheckStatusZero;
const _releaseCheckStatusFull: Widen<ReleaseCheckStatus> = releaseCheckStatusFull;
void _releaseCheckStatusMissing;
void _releaseCheckStatusExtra;
void _releaseCheckStatusZero;
void _releaseCheckStatusFull;

// ── Run ─────────────────────────────────────────────────────────────────────
// ZeroOf exemptions for Run (all normalized to [] by a mapper in runToDTO):
// plan_changed_files (handler/workers.go:448), required_capabilities (:442),
// required_tools (:443); capsOrEmpty is handler/forge.go:148. completion_unmet (PRD
// #1226 M5, D8) is the fourth — decodeLatestUnmet (handler/runs_dto.go) always returns
// [] (never null), so the TS type is a never-null string[] and the null zero fixture is
// exempted here like the capsOrEmpty trio. completion_deferred / completion_accepted (PRD
// #1227 M1) are the fifth and sixth — workersvc.CompletionScopeView (handler/runs_dto.go)
// always returns non-nil slices, so their TS types are never-null arrays and the null zero
// fixture is exempted the same way. (completion_revision is number|null, so it needs no
// exemption.)
{
  // 1. key-set equality, both directions.
  const _runMissing: never = null as unknown as Exclude<keyof Run, keyof typeof runFull>;
  const _runExtra: never = null as unknown as Exclude<keyof typeof runFull, keyof Run>;
  // 2. nullability with the mapper-normalized exemptions applied.
  const _runZero: ZeroOf<
    Run,
    | "plan_changed_files"
    | "required_capabilities"
    | "ignored_inferred_capabilities"
    | "required_tools"
    | "completion_unmet"
    | "completion_deferred"
    | "completion_accepted"
    // PRD #1247 M1: credential_epochs is normalized to [] by runToDTO
    // (handler/runs_dto.go) but its zero fixture is a null nil-slice, so it is
    // never-null on the wire and the null zero value is exempted here.
    | "credential_epochs"
    // nonNilStrings in runs_dto.go normalizes the recorded nil slice to [].
    | "auto_approve_blocked_reasons"
  > = runZero;
  // 3. value kinds, literal unions widened.
  const _runFull: Widen<Run> = runFull;
  void _runMissing;
  void _runExtra;
  void _runZero;
  void _runFull;
}

// ── RunJob (PRD #1908 D-D) ──────────────────────────────────────────────────
// ZeroOf exemption: inputs — the mapper always emits [] for a job with no inputs, the null
// in run_job.zero.json is the nil-slice marshal. result and origin's members are typed
// `X | null`, no exemption.
{
  const _runJobMissing: never = null as unknown as Exclude<keyof RunJob, keyof typeof runJobFull>;
  const _runJobExtra: never = null as unknown as Exclude<keyof typeof runJobFull, keyof RunJob>;
  const _runJobZero: ZeroOf<RunJob, "inputs"> = runJobZero;
  const _runJobFull: Widen<RunJob> = runJobFull;
  void _runJobMissing;
  void _runJobExtra;
  void _runJobZero;
  void _runJobFull;
}

// ── RunListItem ─────────────────────────────────────────────────────────────
// RunListItem extends Run, so its extra keys inherit the same drift fields; its
// own fields (repo_path, worker_name, owner_email, judge_verdict, judge_todo_count,
// cross_check_active) match. Same six ZeroOf exemptions, inherited from Run.
{
  const _runListItemMissing: never = null as unknown as Exclude<keyof RunListItem, keyof typeof runListItemFull>;
  const _runListItemExtra: never = null as unknown as Exclude<keyof typeof runListItemFull, keyof RunListItem>;
  const _runListItemZero: ZeroOf<
    RunListItem,
    | "plan_changed_files"
    | "required_capabilities"
    | "ignored_inferred_capabilities"
    | "required_tools"
    | "completion_unmet"
    | "completion_deferred"
    | "completion_accepted"
    | "credential_epochs"
    // nonNilStrings in runs_dto.go normalizes the recorded nil slice to [].
    | "auto_approve_blocked_reasons"
  > = runListItemZero;
  const _runListItemFull: Widen<RunListItem> = runListItemFull;
  void _runListItemMissing;
  void _runListItemExtra;
  void _runListItemZero;
  void _runListItemFull;
}

// ── RunSummaryItem ──────────────────────────────────────────────────────────
// RunSummaryItem is RunListItem minus plan_md, repo_agents, issue_description and
// preserved_patch (GET /api/runs?view=summary, Go RunSummaryItemDTO). The ZeroOf
// exemptions are the same as RunListItem's.
{
  const _runSummaryItemMissing: never = null as unknown as Exclude<keyof RunSummaryItem, keyof typeof runSummaryItemFull>;
  const _runSummaryItemExtra: never = null as unknown as Exclude<keyof typeof runSummaryItemFull, keyof RunSummaryItem>;
  const _runSummaryItemZero: ZeroOf<
    RunSummaryItem,
    | "plan_changed_files"
    | "required_capabilities"
    | "ignored_inferred_capabilities"
    | "required_tools"
    | "completion_unmet"
    | "completion_deferred"
    | "completion_accepted"
    | "credential_epochs"
    // nonNilStrings in runs_dto.go normalizes the recorded nil slice to [].
    | "auto_approve_blocked_reasons"
  > = runSummaryItemZero;
  const _runSummaryItemFull: Widen<RunSummaryItem> = runSummaryItemFull;
  void _runSummaryItemMissing;
  void _runSummaryItemExtra;
  void _runSummaryItemZero;
  void _runSummaryItemFull;
}

// ── Repo (M2) ───────────────────────────────────────────────────────────────
// ZeroOf exemption: required_capabilities — normalized to [] by capsOrEmpty
// (handler/forge.go:148) inside repoToDTO (handler/forge.go:174), so the wire is
// [] though the zero marshal is null. Every other nil-slice/pointer field is typed
// nullable in TS (default_branch, pipeline, guardrail_override), so no exemption.
{
  const _repoMissing: never = null as unknown as Exclude<keyof Repo, keyof typeof repoFull>;
  const _repoExtra: never = null as unknown as Exclude<keyof typeof repoFull, keyof Repo>;
  const _repoZero: ZeroOf<Repo, "required_capabilities" | "ignored_inferred_capabilities"> = repoZero;
  const _repoFull: Widen<Repo> = repoFull;
  void _repoMissing;
  void _repoExtra;
  void _repoZero;
  void _repoFull;
  // The link block's own key set (PRD #4173 M6), read off the populated fixture.
  const _linkMissing: never = null as unknown as Exclude<keyof RepoIssueTrackerLink, keyof typeof repoFull.issue_tracker_link>;
  const _linkExtra: never = null as unknown as Exclude<keyof typeof repoFull.issue_tracker_link, keyof RepoIssueTrackerLink>;
  void _linkMissing;
  void _linkExtra;
}

// ── Personal and admin-shared provider contracts ────────────────────────────
import providerZero from "../../../fixtures/api-contract/provider.zero.json";
import providerFull from "../../../fixtures/api-contract/provider.full.json";
import sharedProviderZero from "../../../fixtures/api-contract/admin_shared_provider.zero.json";
import sharedProviderFull from "../../../fixtures/api-contract/admin_shared_provider.full.json";
import sharedProviderListZero from "../../../fixtures/api-contract/admin_shared_provider_list.zero.json";
import sharedProviderListFull from "../../../fixtures/api-contract/admin_shared_provider_list.full.json";
import providerTestResultZero from "../../../fixtures/api-contract/provider_test_result.zero.json";
import providerTestResultFull from "../../../fixtures/api-contract/provider_test_result.full.json";
import type {
  AdminSharedProvider,
  AdminSharedProviderList,
  ProviderDTO,
  LeadPhaseConfig,
  ProviderEffortCheck,
  ProviderKeyShapeWarning,
  ProviderModelEntry,
  ProviderTestResult,
} from "./apiTypes";

{
  type KeyDifference<A, B> = Exclude<keyof A, keyof B> | Exclude<keyof B, keyof A>;
  const providerKeys: never = null as unknown as KeyDifference<ProviderDTO, typeof providerFull>;
  const sharedKeys: never = null as unknown as KeyDifference<AdminSharedProvider, typeof sharedProviderFull>;
  const listKeys: never = null as unknown as KeyDifference<AdminSharedProviderList, typeof sharedProviderListFull>;
  const listRowKeys: never = null as unknown as KeyDifference<AdminSharedProvider, (typeof sharedProviderListFull.providers)[number]>;
  // The Test body (PRD #4322 D38): the populated fixture carries key_shape_warning, the zero one
  // omits it (omitempty) and records the nil probe pointer as null.
  const testResultKeys: never = null as unknown as KeyDifference<ProviderTestResult, typeof providerTestResultFull>;
  // The nested effort check (issue #5112): the populated fixture carries every member, and a key
  // either side adds or drops fails here.
  const effortCheckKeys: never = null as unknown as KeyDifference<ProviderEffortCheck, typeof providerTestResultFull.effort_check>;

  const providerEmpty: ZeroOf<ProviderDTO> = providerZero;
  const providerRecorded: Widen<ProviderDTO> = providerFull;
  const sharedEmpty: ZeroOf<AdminSharedProvider> = sharedProviderZero;
  const sharedRecorded: Widen<AdminSharedProvider> = sharedProviderFull;
  // The admin handler initializes the list, including when it has zero rows.
  const listEmpty: ZeroOf<AdminSharedProviderList, "providers"> = sharedProviderListZero;
  const listRecorded: Widen<AdminSharedProviderList> = sharedProviderListFull;
  const testResultEmpty: ZeroOf<ProviderTestResult> = providerTestResultZero;
  const testResultRecorded: Widen<ProviderTestResult> = providerTestResultFull;
  void [
    providerKeys, sharedKeys, listKeys, listRowKeys, testResultKeys, effortCheckKeys,
    providerEmpty, providerRecorded, sharedEmpty, sharedRecorded, listEmpty, listRecorded, testResultEmpty, testResultRecorded,
  ];
}

describe("provider Test result contract (PRD #4322 D38)", () => {
  // Widen erases the union, so this pins the recorded value to a member of the client's union. The
  // value is the literal the Go contract case sets, not read from the server's vocabulary, so a new
  // server value needs that literal and this union changed together; this test does not detect one.
  it("records a key_shape_warning the client's union names", () => {
    const KNOWN: Record<ProviderKeyShapeWarning, true> = { structural_character: true, number_only: true };
    expect(Object.prototype.hasOwnProperty.call(KNOWN, providerTestResultFull.key_shape_warning)).toBe(true);
  });

  // Issue #5112: the same literal-pinning for the closed vocabularies of effort_check.
  it("records an effort_check whose closed members the client's unions name", () => {
    const check: ProviderEffortCheck = providerTestResultFull.effort_check as ProviderEffortCheck;
    const OUTCOMES: Record<ProviderEffortCheck["outcome"], true> = { accepted: true, rejected: true, inconclusive: true, not_run: true };
    const LEVELS: Record<NonNullable<ProviderEffortCheck["level"]>, true> = { low: true, medium: true, high: true, xhigh: true, max: true };
    const SOURCES: Record<NonNullable<ProviderEffortCheck["source"]>, true> = { requested: true, user_default: true, provider_model: true, builtin: true };
    const REASONS: Record<NonNullable<ProviderEffortCheck["reason"]>, true> = {
      auth_not_ok: true, runtime_default: true, level_required: true, model_effort_off: true, no_wire_value: true,
    };
    expect(Object.prototype.hasOwnProperty.call(OUTCOMES, check.outcome)).toBe(true);
    expect(Object.prototype.hasOwnProperty.call(LEVELS, check.level ?? "")).toBe(true);
    expect(Object.prototype.hasOwnProperty.call(SOURCES, check.source ?? "")).toBe(true);
    expect(Object.prototype.hasOwnProperty.call(REASONS, check.reason ?? "")).toBe(true);
    expect(providerTestResultZero.effort_check).toBeNull();
  });
});

describe("provider model effort contract (issue #5115)", () => {
  it("records effort on every model-map entry the client's entry type names", () => {
    const LEVELS: Record<NonNullable<ProviderModelEntry["effort"]>, true> = { low: true, medium: true, high: true, xhigh: true, max: true, off: true };
    const entries = Object.values(providerFull.model_map) as ProviderModelEntry[];
    expect(entries.length).toBeGreaterThan(0);
    for (const e of entries) expect(Object.prototype.hasOwnProperty.call(LEVELS, e.effort ?? "")).toBe(true);
  });

  it("records provider_effort_off on a lead-config row of both run shapes", () => {
    const rows: LeadPhaseConfig[] = [
      ...(runFull.lead_config as unknown as { phases: LeadPhaseConfig[] }).phases,
      ...(runListItemFull.lead_config as unknown as { phases: LeadPhaseConfig[] }).phases,
    ];
    expect(rows.length).toBeGreaterThan(0);
    for (const r of rows) expect(r.provider_effort_off).toBe(true);
  });
});

// ── Admin Docker allowlist picker ───────────────────────────────────────────
{
  const _rowMissing: never = null as unknown as Exclude<keyof AdminDockerAllowlistRepo, keyof typeof dockerAllowlistRepoFull>;
  const _rowExtra: never = null as unknown as Exclude<keyof typeof dockerAllowlistRepoFull, keyof AdminDockerAllowlistRepo>;
  const _rowZero: ZeroOf<AdminDockerAllowlistRepo> = dockerAllowlistRepoZero;
  const _rowFull: Widen<AdminDockerAllowlistRepo> = dockerAllowlistRepoFull;
  void _rowMissing;
  void _rowExtra;
  void _rowZero;
  void _rowFull;

  const _listMissing: never = null as unknown as Exclude<keyof AdminDockerAllowlistRepos, keyof typeof dockerAllowlistReposFull>;
  const _listExtra: never = null as unknown as Exclude<keyof typeof dockerAllowlistReposFull, keyof AdminDockerAllowlistRepos>;
  // The handler initializes repos with make(...), including for an empty list.
  // Its Go zero-value fixture has a nil slice, rather than the real wire's [].
  const _listZero: ZeroOf<AdminDockerAllowlistRepos, "repos"> = dockerAllowlistReposZero;
  const _listFull: Widen<AdminDockerAllowlistRepos> = dockerAllowlistReposFull;
  void _listMissing;
  void _listExtra;
  void _listZero;
  void _listFull;
}

// ── GuardrailOverrideRequest (issue #1432) ────────────────────────────────────
// One row of the admin cross-user override-request queue. ZeroOf exemption:
// findings — the handler (guardrailOverrideRequestDTO) always emits [] (never nil),
// so the TS type is a never-null GuardrailFinding[], but the zero marshal is a null
// nil-slice. Same capsOrEmpty idiom as Repo.required_capabilities. created_at is a
// non-pointer time.Time, so its zero fixture is the "0001-01-01T…" string, not null.
{
  const _gorMissing: never = null as unknown as Exclude<
    keyof GuardrailOverrideRequest,
    keyof typeof guardrailOverrideRequestFull
  >;
  const _gorExtra: never = null as unknown as Exclude<
    keyof typeof guardrailOverrideRequestFull,
    keyof GuardrailOverrideRequest
  >;
  const _gorZero: ZeroOf<GuardrailOverrideRequest, "findings"> = guardrailOverrideRequestZero;
  const _gorFull: Widen<GuardrailOverrideRequest> = guardrailOverrideRequestFull;
  void _gorMissing;
  void _gorExtra;
  void _gorZero;
  void _gorFull;
}

// ── HealthDoc (PRD #1484 M1) ──────────────────────────────────────────────────
// The admin-health document. ZeroOf exemption: checks — the registry always emits a
// non-nil slice, but json.Marshal(HealthDocDTO{}) is a null nil-slice (same idiom as
// GuardrailOverrideRequest.findings). snoozed_until/episode_id are string|null (present
// as null on the zero value, so they need no exemption — Widen<string|null> accepts
// null). counts is a nested all-number object. The nested HealthCheck/HealthEvidence
// types ride inside checks[0] of the full fixture.
{
  const _healthDocMissing: never = null as unknown as Exclude<keyof HealthDoc, keyof typeof healthDocFull>;
  const _healthDocExtra: never = null as unknown as Exclude<keyof typeof healthDocFull, keyof HealthDoc>;
  const _healthDocZero: ZeroOf<HealthDoc, "checks"> = healthDocZero;
  const _healthDocFull: Widen<HealthDoc> = healthDocFull;
  void _healthDocMissing;
  void _healthDocExtra;
  void _healthDocZero;
  void _healthDocFull;
}

// ── EgressProfile (PRD #1906 M1w) ────────────────────────────────────────────
// The admin egress profile ("site list"). ZeroOf exemptions: hosts,
// multi_publisher_override and warnings — egressProfileToDTO sends nonNilStrings(...) and
// make([]EgressProfileWarningDTO, 0, n) (handler/egress_profiles.go), so the wire always
// carries [], though json.Marshal(EgressProfileDTO{}) is a null nil-slice. created_by /
// updated_by are string|null (present as null on the zero value, no exemption needed). The
// nested EgressProfileWarning rides inside warnings[0] of the full fixture.
{
  const _egressProfileMissing: never = null as unknown as Exclude<keyof EgressProfile, keyof typeof egressProfileFull>;
  const _egressProfileExtra: never = null as unknown as Exclude<keyof typeof egressProfileFull, keyof EgressProfile>;
  const _egressProfileZero: ZeroOf<EgressProfile, "hosts" | "multi_publisher_override" | "warnings"> = egressProfileZero;
  const _egressProfileFull: Widen<EgressProfile> = egressProfileFull;
  void _egressProfileMissing;
  void _egressProfileExtra;
  void _egressProfileZero;
  void _egressProfileFull;
}

// ── AdminWorkerSizes (issue #4518) ───────────────────────────────────────────
// GET /api/admin/worker-sizes. ZeroOf exemptions: sizes, advisories, refusals and
// refusal_totals — the handler always sends [] / {} (see the README's AdminWorkerSizes rows),
// though json.Marshal(AdminWorkerSizesDTO{}) is a null nil-slice / nil-map. ceilings' four
// entries, enabled_tiers, read_only_reason and read_only_code are genuinely null on the wire
// and typed `| null`, so they need no exemption. refusals / refusal_totals are optional in TS
// (absent from an older api) but always present in the recorded fixtures.
{
  const _sizesMissing: never = null as unknown as Exclude<keyof AdminWorkerSizes, keyof typeof adminWorkerSizesFull>;
  const _sizesExtra: never = null as unknown as Exclude<keyof typeof adminWorkerSizesFull, keyof AdminWorkerSizes>;
  type SizeRow = AdminWorkerSizes["sizes"][number];
  type RecordedSizeRow = typeof adminWorkerSizesFull.sizes[number];
  const _rowKeys: never = null as unknown as Exclude<keyof SizeRow, keyof RecordedSizeRow> | Exclude<keyof RecordedSizeRow, keyof SizeRow>;
  type RecordedCeilings = typeof adminWorkerSizesFull.ceilings;
  const _ceilingKeys: never = null as unknown as Exclude<keyof AdminWorkerSizes["ceilings"], keyof RecordedCeilings> | Exclude<keyof RecordedCeilings, keyof AdminWorkerSizes["ceilings"]>;
  type Advisory = AdminWorkerSizes["advisories"][number];
  type RecordedAdvisory = typeof adminWorkerSizesFull.advisories[number];
  const _advisoryKeys: never = null as unknown as Exclude<keyof Advisory, keyof RecordedAdvisory> | Exclude<keyof RecordedAdvisory, keyof Advisory>;
  type Refusal = NonNullable<AdminWorkerSizes["refusals"]>[number];
  type RecordedRefusal = typeof adminWorkerSizesFull.refusals[number];
  const _refusalKeys: never = null as unknown as Exclude<keyof Refusal, keyof RecordedRefusal> | Exclude<keyof RecordedRefusal, keyof Refusal>;
  const _sizesZero: ZeroOf<AdminWorkerSizes, "sizes" | "advisories" | "refusals" | "refusal_totals"> = adminWorkerSizesZero;
  const _sizesFull: Widen<AdminWorkerSizes> = adminWorkerSizesFull;
  void [_sizesMissing, _sizesExtra, _rowKeys, _ceilingKeys, _advisoryKeys, _refusalKeys, _sizesZero, _sizesFull];
}

// ── RunMessage (M2) ─────────────────────────────────────────────────────────
// No ZeroOf exemption — every nullable field (agent, agent_instance, agent_label)
// is typed string|null, and payload is `unknown` (Widen<unknown> accepts anything,
// so payload is pinned for presence only — see README "What this cannot catch").
{
  const _messageMissing: never = null as unknown as Exclude<keyof RunMessage, keyof typeof messageFull>;
  const _messageExtra: never = null as unknown as Exclude<keyof typeof messageFull, keyof RunMessage>;
  const _messageZero: ZeroOf<RunMessage> = messageZero;
  const _messageFull: Widen<RunMessage> = messageFull;
  void _messageMissing;
  void _messageExtra;
  void _messageZero;
  void _messageFull;
}

// ── Schedule (M2) ───────────────────────────────────────────────────────────
// ZeroOf exemption: override_subagent_model — a plain bool column the mapper ALWAYS
// sets (handler/schedules.go:1598-1600, "plain bool column ... so always set it"),
// so the wire is a real boolean though the *bool zero marshals null.
//
// schedule.next_fires reconciliation (issue #1003): the mapper only sets NextFires for a
// recurring schedule with a valid cron (handler/schedules_dto.go:125-126); a once (or
// invalid-cron) schedule leaves it nil, so the wire emits `null`. The type is now widened
// to `string[] | null` and the `next_fires[0]` index site (lib/scheduleList.ts
// nextFireOf) is guarded with `?.`, so `_scheduleZero` type-checks positively
// against the fixture with no directive. labels is likewise typed `string[] | null`.
{
  const _scheduleMissing: never = null as unknown as Exclude<keyof Schedule, keyof typeof scheduleFull>;
  const _scheduleExtra: never = null as unknown as Exclude<keyof typeof scheduleFull, keyof Schedule>;
  const _scheduleZero: ZeroOf<Schedule, "override_subagent_model"> = scheduleZero;
  const _scheduleFull: Widen<Schedule> = scheduleFull;
  void _scheduleMissing;
  void _scheduleExtra;
  void _scheduleZero;
  void _scheduleFull;
}

{
  const missing: never = null as unknown as Exclude<keyof CIEpisodeDTO, keyof typeof ciEpisodeFull>;
  const extra: never = null as unknown as Exclude<keyof typeof ciEpisodeFull, keyof CIEpisodeDTO>;
  const zero: ZeroOf<CIEpisodeDTO> = ciEpisodeZero;
  const full: Widen<CIEpisodeDTO> = ciEpisodeFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof CIEpisodePage, keyof typeof ciEpisodePageFull>;
  const extra: never = null as unknown as Exclude<keyof typeof ciEpisodePageFull, keyof CIEpisodePage>;
  // The page endpoint normalizes episodes to []; the Go zero fixture has a nil slice.
  const zero: ZeroOf<CIEpisodePage, "episodes"> = ciEpisodePageZero;
  const full: Widen<CIEpisodePage> = ciEpisodePageFull;
  void missing; void extra; void zero; void full;
}

// runNowResponse in api/internal/handler/schedules.go allocates run_ids, started,
// and skips with make(..., 0, n), so the wire always carries arrays. Only the
// unmapped Go zero fixture has nil slices and needs these ZeroOf exemptions.
{
  const missing: never = null as unknown as Exclude<keyof RunNowResponse, keyof typeof scheduleRunNowFull>;
  const extra: never = null as unknown as Exclude<keyof typeof scheduleRunNowFull, keyof RunNowResponse>;
  const zero: ZeroOf<RunNowResponse, "run_ids" | "started" | "skips"> = scheduleRunNowZero;
  const full: Widen<RunNowResponse> = scheduleRunNowFull;
  const startedMissing: never = null as unknown as Exclude<keyof LastFireStarted, keyof typeof scheduleRunNowFull.started[number]>;
  const startedExtra: never = null as unknown as Exclude<keyof typeof scheduleRunNowFull.started[number], keyof LastFireStarted>;
  const persistedMissing: never = null as unknown as Exclude<keyof LastFireStarted, keyof typeof scheduleFull.last_fire.started[number]>;
  const persistedExtra: never = null as unknown as Exclude<keyof typeof scheduleFull.last_fire.started[number], keyof LastFireStarted>;
  void [missing, extra, zero, full, startedMissing, startedExtra, persistedMissing, persistedExtra];
}

// ── ScheduleInput (M2, a REQUEST body) ──────────────────────────────────────
// The contract that bites here is the Go half's DisallowUnknownFields round-trip (a
// TS key the Go struct lacks is a runtime 400). For the zero-nullability check the
// direction is reversed: ScheduleRequest is CLIENT-produced, so json.Marshal of the Go
// zero value is not a real wire sample. Its tri-state *bool / non-omitempty slice fields
// marshal `null`, but the TS client omits them rather than sending null. So the
// never-null-optional fields (labels, auto_approve, wait_on_limit, enabled,
// override_subagent_model, sibling_group_id) are Omit-ted from the zero check (NOT given
// a false `| null` exemption); the genuinely `X | null` request fields stay checked.
{
  const _scheduleInputMissing: never = null as unknown as Exclude<keyof ScheduleInput, keyof typeof scheduleInputFull>;
  const _scheduleInputExtra: never = null as unknown as Exclude<keyof typeof scheduleInputFull, keyof ScheduleInput>;
  const _scheduleInputZero: ZeroOf<
    Omit<
      ScheduleInput,
      "labels" | "auto_approve" | "wait_on_limit" | "enabled" | "override_subagent_model" | "sibling_group_id" | "capacity_limit" | "capacity_room_needed" | "remove_label_on_dispatch"
    >
  > = scheduleInputZero;
  const _scheduleInputFull: Widen<ScheduleInput> = scheduleInputFull;
  void _scheduleInputMissing;
  void _scheduleInputExtra;
  void _scheduleInputZero;
  void _scheduleInputFull;
}

// ── Worker (M2) ─────────────────────────────────────────────────────────────
// ZeroOf exemption: capabilities — the text[] column yields a non-nil empty slice from
// pgx (WorkerDTO.Capabilities doc; passed through at handler/workers.go:203), so the wire
// is [] though the nil-slice zero marshals null.
//
// worker.docker: the mapper emits null for an external worker (boolPtrValue,
// handler/workers.go:201). DISCOVERED in M2 as a drift against the then-`docker?: boolean`
// TS type; RECONCILED in M4 — TS is now `docker?: boolean | null`, so the null is accepted
// and no directive or exemption is needed. Every other pointer field is typed X|null in TS.
//
// reported_runs (PRD #1390 M2c): a handler-overlaid field, so the TS type is OPTIONAL
// (WorkerReportedRun[]?, matching the outbox_* / retaining_unpublished_work overlay siblings) —
// the list/patch overlay and the DTO builders normalize the nil slice to [] on the real wire
// (handler/workers.go reportedRunsByWorker/builders), never null. The exemption is still needed:
// json.Marshal(WorkerDTO{}) emits null for the nil slice, so worker.zero.json carries an explicit
// `null`, which an optional `X[] | undefined` field rejects — the exemption tolerates it exactly
// like capabilities. run_disk (PRD #1809 M6) is the same handler-overlaid shape
// (handler/workers.go runDiskByWorker/builders) and takes the same exemption.
{
  const _workerMissing: never = null as unknown as Exclude<keyof Worker, keyof typeof workerFull>;
  const _workerExtra: never = null as unknown as Exclude<keyof typeof workerFull, keyof Worker>;
  const _workerZero: ZeroOf<Worker, "capabilities" | "reported_runs" | "run_disk"> = workerZero;
  const _workerFull: Widen<Worker> = workerFull;
  const _workerPendingZero: Pick<Worker, "pending_outcome_count" | "pending_overflow"> = {
    pending_outcome_count: 0,
    pending_overflow: false,
  };
  const _workerPendingUnavailable: Pick<Worker, "pending_outcome_count" | "pending_overflow"> = {};
  void _workerPendingZero;
  void _workerPendingUnavailable;
  void _workerMissing;
  void _workerExtra;
  void _workerZero;
  void _workerFull;
}

// ── AdminWorker (M2) ────────────────────────────────────────────────────────
// AdminWorker extends Worker with owner and disk cleanup state; WorkerDTO fields marshal inline,
// so full.json carries Worker keys, owner_email, disk_pressure_volumes and cleanup_pending.
// Pressure volumes are always an array, including zero.json: no ZeroOf exemption.
// Same capabilities exemption, the same
// reported_runs exemption (PRD #1390 M2c, inherited from Worker), and the same inherited
// worker.docker null, now reconciled in M4 (docker?: boolean | null) — no directive.
{
  const _adminWorkerMissing: never = null as unknown as Exclude<keyof AdminWorker, keyof typeof adminWorkerFull>;
  const _adminWorkerExtra: never = null as unknown as Exclude<keyof typeof adminWorkerFull, keyof AdminWorker>;
  const _adminWorkerZero: ZeroOf<AdminWorker, "capabilities" | "reported_runs" | "run_disk"> = adminWorkerZero;
  const _adminWorkerFull: Widen<AdminWorker> = adminWorkerFull;
  void _adminWorkerMissing;
  void _adminWorkerExtra;
  void _adminWorkerZero;
  void _adminWorkerFull;
}

// ── User (M2) ───────────────────────────────────────────────────────────────
// No ZeroOf exemption — every nullable field (display_name, judge_anthropic_secret_id,
// judge_anthropic_secret_label, last_login) is typed X|null in TS.
{
  const _userMissing: never = null as unknown as Exclude<keyof User, keyof typeof userFull>;
  const _userExtra: never = null as unknown as Exclude<keyof typeof userFull, keyof User>;
  const _userZero: ZeroOf<User> = userZero;
  const _userFull: Widen<User> = userFull;
  void _userMissing;
  void _userExtra;
  void _userZero;
  void _userFull;
}

// ── Memory (M2, agent memory) ───────────────────────────────────────────────
// AgentMemoryDTO has NO nullable field, so its zero.json carries no null (declared
// nullable:false below). repo_id/repo_name are `omitempty` in Go: the /me/memory mapper
// ALWAYS sets them (handler/memory.go:37) so the real wire carries them and TS is right to
// require them, but json.Marshal(AgentMemoryDTO{}) drops an empty omitempty string, so the
// zero fixture legitimately lacks them. Their presence is verified via full.json (_missing);
// Omit them from the zero check rather than assert a key the zero-marshal correctly omits.
{
  const _agentMemoryMissing: never = null as unknown as Exclude<keyof Memory, keyof typeof agentMemoryFull>;
  const _agentMemoryExtra: never = null as unknown as Exclude<keyof typeof agentMemoryFull, keyof Memory>;
  const _agentMemoryZero: ZeroOf<Omit<Memory, "repo_id" | "repo_name">> = agentMemoryZero;
  const _agentMemoryFull: Widen<Memory> = agentMemoryFull;
  void _agentMemoryMissing;
  void _agentMemoryExtra;
  void _agentMemoryZero;
  void _agentMemoryFull;
}

// ── SecretMeta (M2) ─────────────────────────────────────────────────────────
// All-scalar (declared nullable:false below): its zero.json legitimately has no null.
{
  const _secretMissing: never = null as unknown as Exclude<keyof SecretMeta, keyof typeof secretFull>;
  const _secretExtra: never = null as unknown as Exclude<keyof typeof secretFull, keyof SecretMeta>;
  const _secretZero: ZeroOf<SecretMeta> = secretZero;
  const _secretFull: Widen<SecretMeta> = secretFull;
  void _secretMissing;
  void _secretExtra;
  void _secretZero;
  void _secretFull;
}

// ── RunUsage (M2) ───────────────────────────────────────────────────────────
// All-scalar (five numbers; declared nullable:false below): its zero.json has no null
// and its nullability pin is legitimately vacuous — recorded, not a failure.
{
  const _usageMissing: never = null as unknown as Exclude<keyof RunUsage, keyof typeof usageFull>;
  const _usageExtra: never = null as unknown as Exclude<keyof typeof usageFull, keyof RunUsage>;
  const _usageZero: ZeroOf<RunUsage> = usageZero;
  const _usageFull: Widen<RunUsage> = usageFull;
  void _usageMissing;
  void _usageExtra;
  void _usageZero;
  void _usageFull;
}

// RunOutcomes (#2399). fail_origins is normalized to {} by the handler.
{
  const missing: never = null as unknown as Exclude<keyof RunOutcomes, keyof typeof runOutcomesFull>;
  const extra: never = null as unknown as Exclude<keyof typeof runOutcomesFull, keyof RunOutcomes>;
  const zero: ZeroOf<RunOutcomes, "fail_origins"> = runOutcomesZero;
  const full: Widen<RunOutcomes> = runOutcomesFull;
  void missing; void extra; void zero; void full;
}


// #2439 M1: pin both directions at every usage/outcome envelope and nested window.
{
  const value0 = adminUserUsageFull;
  const missing0: never = null as unknown as Exclude<keyof AdminUsageUser, keyof typeof value0>;
  const extra0: never = null as unknown as Exclude<keyof typeof value0, keyof AdminUsageUser>;
  const full0: Widen<AdminUsageUser> = value0;
  void missing0; void extra0; void full0;
  const value1 = adminUsageFull;
  const missing1: never = null as unknown as Exclude<keyof AdminUsage, keyof typeof value1>;
  const extra1: never = null as unknown as Exclude<keyof typeof value1, keyof AdminUsage>;
  const full1: Widen<AdminUsage> = value1;
  void missing1; void extra1; void full1;
  const value2 = adminUsageFull.factory;
  const missing2: never = null as unknown as Exclude<keyof SelfUsage, keyof typeof value2>;
  const extra2: never = null as unknown as Exclude<keyof typeof value2, keyof SelfUsage>;
  const full2: Widen<SelfUsage> = value2;
  void missing2; void extra2; void full2;
  const value3 = adminUsageFull.factory.outcomes;
  const missing3: never = null as unknown as Exclude<keyof SelfUsage["outcomes"], keyof typeof value3>;
  const extra3: never = null as unknown as Exclude<keyof typeof value3, keyof SelfUsage["outcomes"]>;
  const full3: Widen<SelfUsage["outcomes"]> = value3;
  void missing3; void extra3; void full3;
  const value4 = adminUserUsageFull.usage;
  const missing4: never = null as unknown as Exclude<keyof RunUsage, keyof typeof value4>;
  const extra4: never = null as unknown as Exclude<keyof typeof value4, keyof RunUsage>;
  const full4: Widen<RunUsage> = value4;
  void missing4; void extra4; void full4;
  const value5 = adminUserUsageFull.last_7_days;
  const missing5: never = null as unknown as Exclude<keyof RunUsage, keyof typeof value5>;
  const extra5: never = null as unknown as Exclude<keyof typeof value5, keyof RunUsage>;
  const full5: Widen<RunUsage> = value5;
  void missing5; void extra5; void full5;
  const value6 = adminUsageFull.factory.lifetime;
  const missing6: never = null as unknown as Exclude<keyof RunUsage, keyof typeof value6>;
  const extra6: never = null as unknown as Exclude<keyof typeof value6, keyof RunUsage>;
  const full6: Widen<RunUsage> = value6;
  void missing6; void extra6; void full6;
  const value7 = adminUsageFull.factory.last_7_days;
  const missing7: never = null as unknown as Exclude<keyof RunUsage, keyof typeof value7>;
  const extra7: never = null as unknown as Exclude<keyof typeof value7, keyof RunUsage>;
  const full7: Widen<RunUsage> = value7;
  void missing7; void extra7; void full7;
  const value8 = adminUserUsageFull.outcomes;
  const missing8: never = null as unknown as Exclude<keyof RunOutcomes, keyof typeof value8>;
  const extra8: never = null as unknown as Exclude<keyof typeof value8, keyof RunOutcomes>;
  const full8: Widen<RunOutcomes> = value8;
  void missing8; void extra8; void full8;
  const value9 = adminUserUsageFull.last7_outcomes;
  const missing9: never = null as unknown as Exclude<keyof RunOutcomes, keyof typeof value9>;
  const extra9: never = null as unknown as Exclude<keyof typeof value9, keyof RunOutcomes>;
  const full9: Widen<RunOutcomes> = value9;
  void missing9; void extra9; void full9;
  const value10 = adminUsageFull.factory.outcomes.lifetime;
  const missing10: never = null as unknown as Exclude<keyof RunOutcomes, keyof typeof value10>;
  const extra10: never = null as unknown as Exclude<keyof typeof value10, keyof RunOutcomes>;
  const full10: Widen<RunOutcomes> = value10;
  void missing10; void extra10; void full10;
  const value11 = adminUsageFull.factory.outcomes.last_7_days;
  const missing11: never = null as unknown as Exclude<keyof RunOutcomes, keyof typeof value11>;
  const extra11: never = null as unknown as Exclude<keyof typeof value11, keyof RunOutcomes>;
  const full11: Widen<RunOutcomes> = value11;
  void missing11; void extra11; void full11;
  const value12 = adminUsageFull.users[0];
  const missing12: never = null as unknown as Exclude<keyof AdminUsageUser, keyof typeof value12>;
  const extra12: never = null as unknown as Exclude<keyof typeof value12, keyof AdminUsageUser>;
  const full12: Widen<AdminUsageUser> = value12;
  void missing12; void extra12; void full12;
  // Issue #3876: the per-user harness split, in both windows and on the list endpoint's rows.
  type Harness = NonNullable<AdminUsageUser["harness_runs"]>;
  const value13 = adminUserUsageFull.harness_runs;
  const missing13: never = null as unknown as Exclude<keyof Harness, keyof typeof value13>;
  const extra13: never = null as unknown as Exclude<keyof typeof value13, keyof Harness>;
  const full13: Widen<Harness> = value13;
  void missing13; void extra13; void full13;
  const value14 = adminUserUsageFull.last7_harness_runs;
  const missing14: never = null as unknown as Exclude<keyof Harness, keyof typeof value14>;
  const extra14: never = null as unknown as Exclude<keyof typeof value14, keyof Harness>;
  const full14: Widen<Harness> = value14;
  void missing14; void extra14; void full14;
  const value15 = adminUsageFull.users[0].harness_runs;
  const missing15: never = null as unknown as Exclude<keyof Harness, keyof typeof value15>;
  const extra15: never = null as unknown as Exclude<keyof typeof value15, keyof Harness>;
  const full15: Widen<Harness> = value15;
  void missing15; void extra15; void full15;
  const value16 = adminUsageFull.users[0].last7_harness_runs;
  const missing16: never = null as unknown as Exclude<keyof Harness, keyof typeof value16>;
  const extra16: never = null as unknown as Exclude<keyof typeof value16, keyof Harness>;
  const full16: Widen<Harness> = value16;
  void missing16; void extra16; void full16;
  // Fixture-only nulls: AdminUsage allocates users; runOutcomes normalizes origins;
  // the new per-user handler always allocates last_7_days, even for zero usage.
  type OutcomeZero = ZeroOf<RunOutcomes, "fail_origins">;
  type WindowsZero = { lifetime: OutcomeZero; last_7_days: OutcomeZero };
  type SelfZero = Omit<ZeroOf<SelfUsage>, "outcomes"> & { outcomes: WindowsZero };
  type UserZero = Omit<ZeroOf<AdminUsageUser, "last_7_days">, "outcomes" | "last7_outcomes"> & {
    outcomes: OutcomeZero; last7_outcomes: OutcomeZero;
  };
  const userZero: UserZero = adminUserUsageZero;
  const adminZero: Omit<ZeroOf<AdminUsage, "users">, "factory"> & { factory: SelfZero } = adminUsageZero;
  void userZero; void adminZero;
}

// ── SlackNotifyPrefs (PRD #4849) ────────────────────────────────────────────
// The literal unions widen to string in the recorded fixtures, whose zero value is the empty
// string (Go's zero SlackNotifyPrefsDTO, not the API default). digest_at is the one nullable
// field (null = daily digest off), so zero.json carries a null for it.
{
  const _slackPrefsMissing: never = null as unknown as Exclude<keyof SlackNotifyPrefs, keyof typeof slackNotifyPrefsFull>;
  const _slackPrefsExtra: never = null as unknown as Exclude<keyof typeof slackNotifyPrefsFull, keyof SlackNotifyPrefs>;
  const _slackPrefsZero: ZeroOf<SlackNotifyPrefs> = slackNotifyPrefsZero;
  const _slackPrefsFull: Widen<SlackNotifyPrefs> = slackNotifyPrefsFull;
  void _slackPrefsMissing;
  void _slackPrefsExtra;
  void _slackPrefsZero;
  void _slackPrefsFull;
}

// ── UserSettings (M2) ───────────────────────────────────────────────────────
// ZeroOf exemption: sidebar_token_ids and sidebar_codex_account_ids — the handler mapper
// runs uuidStrings on both, which returns a non-nil [] (handler/user_settings.go), so the
// wire is [] though the nil-slice zero marshals null. Every other field is typed X|null in
// TS. cross_check_pins, judge_models, summary_models, effort_settings, planning_models and planning_efforts also exempt the Go nil-slice zero; GET always emits their cells.
{
  const _userSettingsMissing: never = null as unknown as Exclude<keyof UserSettings, keyof typeof userSettingsFull>;
  const _userSettingsExtra: never = null as unknown as Exclude<keyof typeof userSettingsFull, keyof UserSettings>;
  const _userSettingsZero: ZeroOf<UserSettings, "sidebar_token_ids" | "sidebar_codex_account_ids" | "cross_check_pins" | "judge_models" | "summary_models" | "effort_settings" | "planning_models" | "planning_efforts"> = userSettingsZero;
  const _userSettingsFull: Widen<UserSettings> = userSettingsFull;
  const _settingsUserFull: Widen<UserSettings> = settingsUserSettingsFull;
  const _settingsUserZero: ZeroOf<UserSettings, "sidebar_token_ids" | "sidebar_codex_account_ids" | "cross_check_pins" | "judge_models" | "summary_models" | "effort_settings" | "planning_models" | "planning_efforts"> = settingsUserSettingsZero;
  void _settingsUserFull;
  void _settingsUserZero;
  void _userSettingsMissing;
  void _userSettingsExtra;
  void _userSettingsZero;
  void _userSettingsFull;
}

// ── Effective settings (PRD #3254 M2) ───────────────────────────────────────
// ZeroOf exemptions: the four top-level slices and the two cross_check slices are Go nil-slices
// whose zero marshals null (GET always emits them). The start-preview response omits
// `alternatives` when empty (omitempty), so its zero fixture simply lacks the key.
{
  // judge_harness (PRD #3257) is a value, not a pointer: its zero marshals notes as null (a Go
  // nil slice) while every real GET builds []; the TS type is right to say never-null.
  type SettingsZero = Omit<ZeroOf<EffectiveSettings, "harnesses" | "start" | "models" | "efforts">, "cross_check" | "judge_harness"> & {
    cross_check: { models: EffectiveModelCell[] | null; efforts: EffectiveEffortCell[] | null };
    judge_harness: Omit<Widen<HarnessValue>, "notes"> & { notes: string[] | null };
  };
  const zero: SettingsZero = effectiveSettingsZero;
  const full: Widen<EffectiveSettings> = effectiveSettingsFull;
  // A mismatch in either direction makes the call's argument type `false`, which fails to compile.
  const keysOf = <A, B>(_same: [Exclude<keyof A, keyof B> | Exclude<keyof B, keyof A>] extends [never] ? true : false): true => true;
  type Fixture = typeof effectiveSettingsFull;
  const checks = [
    keysOf<EffectiveSettings, Fixture>(true),
    keysOf<EffectiveSettings["cross_check"], Fixture["cross_check"]>(true),
    keysOf<EffectiveSettings["harnesses"][number], Fixture["harnesses"][number]>(true),
    keysOf<EffectiveSettings["start"][number], Fixture["start"][number]>(true),
    keysOf<HarnessValue, Fixture["start"][number]["harness"]>(true),
    keysOf<Credential, Fixture["harnesses"][number]["credential"]>(true),
    keysOf<EffectiveModelCell, Fixture["models"][number]>(true),
    keysOf<NonNullable<EffectiveModelCell["ignored"]>, Fixture["models"][number]["ignored"]>(true),
    keysOf<EffectiveEffortCell, Fixture["efforts"][number]>(true),
    keysOf<EffectiveModelCell, Fixture["cross_check"]["models"][number]>(true),
    keysOf<EffectiveEffortCell, Fixture["cross_check"]["efforts"][number]>(true),
  ];
  type PreviewZero = ZeroOf<StartPreview>;
  const previewZero: PreviewZero = startPreviewZero;
  const previewFull: Widen<StartPreview> = startPreviewFull;
  const previewChecks = [
    keysOf<StartPreview, typeof startPreviewFull>(true),
    keysOf<StartPreviewAlternative, typeof startPreviewFull.alternatives[number]>(true),
    keysOf<StartPreviewRequest, typeof startPreviewRequestFull>(true),
    keysOf<NonNullable<StartPreviewRequest["credential_override"]>, typeof startPreviewRequestFull.credential_override>(true),
  ];
  const requestZero: ZeroOf<StartPreviewRequest> = startPreviewRequestZero;
  const requestFull: Widen<StartPreviewRequest> = startPreviewRequestFull;
  void [zero, full, checks, previewZero, previewFull, previewChecks, requestZero, requestFull];
}
// PRD #3254 M3: the schedule preview. Its zero fixture has a null `notes` (a Go nil slice that
// the handler always fills) and omits `alternatives` (omitempty). The request has no zero-null
// member: every field is omitted when unset, so its zero is `{}`. The refused-branch shape (null
// worker_model, worker_effort, credential and subagents plus a refusal) is covered by the
// `ScheduleAlternative` assignment below, since the full fixture's alternative is the valid shape.
{
  const scheduleZero: ZeroOf<ScheduleSettingsPreview, "notes"> = schedulePreviewZero;
  const scheduleFull: Widen<ScheduleSettingsPreview> = schedulePreviewFull;
  const keysOf = <A, B>(_same: [Exclude<keyof A, keyof B> | Exclude<keyof B, keyof A>] extends [never] ? true : false): true => true;
  type Full = typeof schedulePreviewFull;
  const scheduleChecks = [
    keysOf<ScheduleSettingsPreview, Full>(true),
    keysOf<ScheduleAlternative, Full["alternatives"][number]>(true),
    keysOf<NonNullable<ScheduleSettingsPreview["subagents"]>, Full["subagents"]>(true),
    keysOf<NonNullable<ScheduleSettingsPreview["subagents"]>["pinned"][number], Full["subagents"]["pinned"][number]>(true),
    keysOf<EffectiveModelCell, Full["worker_model"]>(true),
    keysOf<EffectiveEffortCell, Full["worker_effort"]>(true),
    keysOf<ScheduleSettingsPreviewRequest, typeof schedulePreviewRequestFull>(true),
    keysOf<NonNullable<ScheduleSettingsPreviewRequest["credential_override"]>, typeof schedulePreviewRequestFull.credential_override>(true),
  ];
  const scheduleRequestFull: Widen<ScheduleSettingsPreviewRequest> = schedulePreviewRequestFull;
  const scheduleRequestZero: ScheduleSettingsPreviewRequest = schedulePreviewRequestZero;
  const refusedBranch: ScheduleAlternative = {
    harness: "codex", worker_model: null, worker_effort: null, credential: null, subagents: null,
    refusal: "codex_override_conflict", refusal_detail: null,
  };
  void [scheduleZero, scheduleFull, scheduleChecks, scheduleRequestFull, scheduleRequestZero, refusedBranch];
}
it("effective-settings zero fixtures carry null slices and the alternatives omission", () => {
  expect(effectiveSettingsZero.harnesses).toBeNull();
  expect(effectiveSettingsZero.cross_check.models).toBeNull();
  expect(startPreviewZero).not.toHaveProperty("alternatives");
  expect(startPreviewFull.alternatives[0].refusal).toBe("x");
  expect(schedulePreviewZero.notes).toBeNull();
  expect(schedulePreviewZero).not.toHaveProperty("alternatives");
  expect(schedulePreviewRequestZero).toEqual({});
});

// Nested members must match the Go recorder, including required nullable metadata.
{
  type RecordedCell = typeof userSettingsFull.cross_check_pins[number];
  const missing: never = null as unknown as Exclude<keyof CrossCheckPinDTO, keyof RecordedCell>;
  const extra: never = null as unknown as Exclude<keyof RecordedCell, keyof CrossCheckPinDTO>;
  const nullable: CrossCheckPinDTO["worker_default_model"] = null;
  // @ts-expect-error metadata is required even when its value is null
  const absent: CrossCheckPinDTO = { stage: "plan", harness: "claude", model: null, effort: null, resolved_model: null, resolved_effort: "medium", model_source: "worker default", effort_source: "worker default", active: false };
  void missing; void extra; void nullable; void absent;
}
// Issue #3251: the Codex effort cell's catalog_default matches the Go recorder member for member.
{
  type RecordedCatalog = Extract<typeof userSettingsFull.effort_settings[number], { catalog_default: unknown }>["catalog_default"];
  const missing: never = null as unknown as Exclude<keyof CatalogDefault, keyof RecordedCatalog>;
  const extra: never = null as unknown as Exclude<keyof RecordedCatalog, keyof CatalogDefault>;
  void missing; void extra;
}
it("recorded full effort cell carries the catalog_default object", () => {
  for (const fixture of [userSettingsFull, settingsUserSettingsFull]) {
    expect(Object.keys(fixture.effort_settings[0].catalog_default).sort()).toEqual(
      ["effort", "model", "observed_at", "runtime_version", "state"]);
  }
});
it("recorded nested checker metadata always has the nullable member", () => {
  expect(metadataCorpus.some(c => c.get_cross_check_pins.some(p => p.worker_default_model === null))).toBe(true);
  for (const fixture of [userSettingsFull, settingsUserSettingsFull, ...metadataCorpus.map(c => ({ cross_check_pins: c.get_cross_check_pins }))]) {
    expect(fixture.cross_check_pins.length).toBeGreaterThan(0);
    for (const cell of fixture.cross_check_pins) {
      expect(Object.prototype.hasOwnProperty.call(cell, "worker_default_model")).toBe(true);
      expect(cell.worker_default_model === null || typeof cell.worker_default_model === "string").toBe(true);
    }
  }
});

// ── Codex account rate limits (PRD #1209) ───────────────────────────────────
// The per-account meter and its admin row. ZeroOf exemptions: aliases + buckets on the
// account (non-omitempty Go slices whose nil-slice zero marshals null, normalized to [] by
// the M3 mapper), and accounts on the admin row (same nil-slice shape). last_success_at /
// stale are omitempty and simply absent from the zero fixture, so they need no exemption.
// The nested window + bucket DTOs are exercised inside these two fixtures' full values.
{
  const _codexAcctMissing: never = null as unknown as Exclude<
    keyof CodexAccountRateLimit,
    keyof typeof codexAccountRateLimitFull
  >;
  const _codexAcctExtra: never = null as unknown as Exclude<
    keyof typeof codexAccountRateLimitFull,
    keyof CodexAccountRateLimit
  >;
  const _codexAcctZero: ZeroOf<CodexAccountRateLimit, "aliases" | "buckets"> = codexAccountRateLimitZero;
  const _codexAcctFull: Widen<CodexAccountRateLimit> = codexAccountRateLimitFull;
  void _codexAcctMissing;
  void _codexAcctExtra;
  void _codexAcctZero;
  void _codexAcctFull;

  const _codexAdminMissing: never = null as unknown as Exclude<
    keyof CodexAdminRateLimitRow,
    keyof typeof codexAdminRateLimitRowFull
  >;
  const _codexAdminExtra: never = null as unknown as Exclude<
    keyof typeof codexAdminRateLimitRowFull,
    keyof CodexAdminRateLimitRow
  >;
  const _codexAdminZero: ZeroOf<CodexAdminRateLimitRow, "accounts"> = codexAdminRateLimitRowZero;
  const _codexAdminFull: Widen<CodexAdminRateLimitRow> = codexAdminRateLimitRowFull;
  void _codexAdminMissing;
  void _codexAdminExtra;
  void _codexAdminZero;
  void _codexAdminFull;
}

// Vault/session lifecycle contracts: Go's generic populator widens enum values.
{
  const missing: never = null as unknown as Exclude<keyof SessionResponse, keyof typeof authSessionFull>;
  const extra: never = null as unknown as Exclude<keyof typeof authSessionFull, keyof SessionResponse>;
  const zero: ZeroOf<SessionResponse> = authSessionZero;
  const full: Widen<SessionResponse> = authSessionFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof VaultStatus, keyof typeof vaultStatusFull>;
  const extra: never = null as unknown as Exclude<keyof typeof vaultStatusFull, keyof VaultStatus>;
  const zero: ZeroOf<VaultStatus> = vaultStatusZero;
  const full: Widen<VaultStatus> = vaultStatusFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof VaultToggleResponse, keyof typeof vaultToggleFull>;
  const extra: never = null as unknown as Exclude<keyof typeof vaultToggleFull, keyof VaultToggleResponse>;
  const zero: ZeroOf<VaultToggleResponse> = vaultToggleZero;
  const full: Widen<VaultToggleResponse> = vaultToggleFull;
  void missing; void extra; void zero; void full;
}
// PRD #3989: the account reset link issue response, preview response and both request bodies.
{
  const missing: never = null as unknown as Exclude<keyof AccountResetLink, keyof typeof accountResetLinkFull>;
  const extra: never = null as unknown as Exclude<keyof typeof accountResetLinkFull, keyof AccountResetLink>;
  const zero: ZeroOf<AccountResetLink> = accountResetLinkZero;
  const full: Widen<AccountResetLink> = accountResetLinkFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof ResetLinkPreview, keyof typeof resetLinkPreviewFull>;
  const extra: never = null as unknown as Exclude<keyof typeof resetLinkPreviewFull, keyof ResetLinkPreview>;
  const zero: ZeroOf<ResetLinkPreview> = resetLinkPreviewZero;
  const full: Widen<ResetLinkPreview> = resetLinkPreviewFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof ResetLinkPreviewRequest, keyof typeof resetLinkPreviewRequestFull>;
  const extra: never = null as unknown as Exclude<keyof typeof resetLinkPreviewRequestFull, keyof ResetLinkPreviewRequest>;
  const zero: ZeroOf<ResetLinkPreviewRequest> = resetLinkPreviewRequestZero;
  const full: Widen<ResetLinkPreviewRequest> = resetLinkPreviewRequestFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof ResetLinkRedeemRequest, keyof typeof resetLinkRedeemRequestFull>;
  const extra: never = null as unknown as Exclude<keyof typeof resetLinkRedeemRequestFull, keyof ResetLinkRedeemRequest>;
  const zero: ZeroOf<ResetLinkRedeemRequest> = resetLinkRedeemRequestZero;
  const full: Widen<ResetLinkRedeemRequest> = resetLinkRedeemRequestFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof AdminRateLimitUser, keyof typeof anthropicAdminRateLimitRowFull>;
  const extra: never = null as unknown as Exclude<keyof typeof anthropicAdminRateLimitRowFull, keyof AdminRateLimitUser>;
  // ratelimits.go initializes each row's Tokens to [], unlike the nil-slice Go zero marshal.
  const zero: ZeroOf<AdminRateLimitUser, "tokens"> = anthropicAdminRateLimitRowZero;
  const full: Widen<AdminRateLimitUser> = anthropicAdminRateLimitRowFull;
  void missing; void extra; void zero; void full;
}
{
  const missing: never = null as unknown as Exclude<keyof SessionResponse["user"], keyof typeof authSessionFull.user>;
  const extra: never = null as unknown as Exclude<keyof typeof authSessionFull.user, keyof SessionResponse["user"]>;
  void missing; void extra;
}
{
  const missing: never = null as unknown as Exclude<keyof SessionResponse["appearance"], keyof typeof authSessionFull.appearance>;
  const extra: never = null as unknown as Exclude<keyof typeof authSessionFull.appearance, keyof SessionResponse["appearance"]>;
  void missing; void extra;
}
{
  const missing: never = null as unknown as Exclude<keyof SessionResponse["appearance"]["overrides"], keyof typeof authSessionFull.appearance.overrides>;
  const extra: never = null as unknown as Exclude<keyof typeof authSessionFull.appearance.overrides, keyof SessionResponse["appearance"]["overrides"]>;
  void missing; void extra;
}
{
  const missing: never = null as unknown as Exclude<keyof SessionResponse["appearance"]["defaults"], keyof typeof authSessionFull.appearance.defaults>;
  const extra: never = null as unknown as Exclude<keyof typeof authSessionFull.appearance.defaults, keyof SessionResponse["appearance"]["defaults"]>;
  void missing; void extra;
}
{
  const missing: never = null as unknown as Exclude<keyof NonNullable<SessionResponse["vault"]>, keyof typeof authSessionFull.vault>;
  const extra: never = null as unknown as Exclude<keyof typeof authSessionFull.vault, keyof NonNullable<SessionResponse["vault"]>>;
  void missing; void extra;
}
{
  const missing: never = null as unknown as Exclude<keyof AdminRateLimitUser["tokens"][number], keyof (typeof anthropicAdminRateLimitRowFull.tokens)[number]>;
  const extra: never = null as unknown as Exclude<keyof (typeof anthropicAdminRateLimitRowFull.tokens)[number], keyof AdminRateLimitUser["tokens"][number]>;
  void missing; void extra;
}

// ── CatalogEntry (M2 drift, RECONCILED M4) ──────────────────────────────────
// TS CatalogEntry lacked BOTH selector_kind (schedule.go:211) and mr_rework_enabled
// (schedule.go:221); M4 added them (optional, to avoid the scheduleCatalog mock cascade),
// so _catalogEntryExtra is now `never` and the directive is gone. labels is typed
// `string[] | null` in TS, so it needs no ZeroOf exemption.
{
  const _catalogEntryMissing: never = null as unknown as Exclude<keyof CatalogEntry, keyof typeof catalogEntryFull>;
  const _catalogEntryExtra: never = null as unknown as Exclude<keyof typeof catalogEntryFull, keyof CatalogEntry>;
  const _catalogEntryZero: ZeroOf<CatalogEntry> = catalogEntryZero;
  const _catalogEntryFull: Widen<CatalogEntry> = catalogEntryFull;
  void _catalogEntryMissing;
  void _catalogEntryExtra;
  void _catalogEntryZero;
  void _catalogEntryFull;
}

// ── CliToken / AdminCliToken (M2 drift, RECONCILED M4) ──────────────────────
// The cli_token fixture is recorded from Go's AdminCLITokenDTO, so it carries user_id and
// owner_email that the per-user CliToken type lacks. M2 checked it against CliToken and
// carried the two extra keys under a directive; M4 adds AdminCliToken (extends CliToken +
// user_id + owner_email) and checks the admin fixture against it, so _cliTokenExtra is now
// `never` and the directive is gone. (The web SPA does not fetch the admin list today — it
// is CLI-only — so AdminCliToken has no admin-page fetch to retype; it exists for this pin.)
{
  const _cliTokenMissing: never = null as unknown as Exclude<keyof AdminCliToken, keyof typeof cliTokenFull>;
  const _cliTokenExtra: never = null as unknown as Exclude<keyof typeof cliTokenFull, keyof AdminCliToken>;
  const _cliTokenZero: ZeroOf<AdminCliToken> = cliTokenZero;
  const _cliTokenFull: Widen<AdminCliToken> = cliTokenFull;
  void _cliTokenMissing;
  void _cliTokenExtra;
  void _cliTokenZero;
  void _cliTokenFull;
}

// ── Board (M3) ──────────────────────────────────────────────────────────────
// ZeroOf exemptions: columns, cards — the board mapper (buildBoard) always builds
// them with make([]columnDTO, 0, …) (handler/board.go:422) / make([]cardDTO, 0, …)
// (handler/board.go:580), so the wire is [] though boardDTO{} zero-marshals the nil
// slices to null. TS types both never-null (BoardColumn[] / Card[]). pipeline is
// typed PipelineStatus|null and bot_forge_user_id is optional-scalar, so neither
// needs an exemption. No drift: Board's key set matches boardDTO's.
{
  const _boardMissing: never = null as unknown as Exclude<keyof Board, keyof typeof boardFull>;
  const _boardExtra: never = null as unknown as Exclude<keyof typeof boardFull, keyof Board>;
  const _boardZero: ZeroOf<Board, "columns" | "cards"> = boardZero;
  // full.json exercises the nested Card shape too (the populator gives cards one element).
  const _boardFull: Widen<Board> = boardFull;
  void _boardMissing;
  void _boardExtra;
  void _boardZero;
  void _boardFull;
}

// ── Card (M3) ───────────────────────────────────────────────────────────────
// Card is the most-used type in the SPA (268 uses) and the element type of
// Board.cards; it is checked as its own pair here AND, via board.full.json, as the
// nested element above. ZeroOf exemptions: labels, assignee_ids — decodeLabels
// (handler/board.go:519) and decodeAssigneeIDs (handler/board.go:544) each return a
// non-nil [] (verified: []string{} / []int64{} on nil), so the wire is [] though
// cardDTO{} zero-marshals the nil slices to null. TS types labels as string[] and
// assignee_ids as an optional-never-null number[]. author/latest_run/pipeline are
// typed X|null in TS, so they need no exemption. No drift.
{
  const _cardMissing: never = null as unknown as Exclude<keyof Card, keyof typeof cardFull>;
  const _cardExtra: never = null as unknown as Exclude<keyof typeof cardFull, keyof Card>;
  const _cardZero: ZeroOf<Card, "labels" | "assignee_ids"> = cardZero;
  const _cardFull: Widen<Card> = cardFull;
  const _latestRunMissing: never = null as unknown as Exclude<keyof LatestRun, keyof typeof cardFull.latest_run>;
  const _latestRunExtra: never = null as unknown as Exclude<keyof typeof cardFull.latest_run, keyof LatestRun>;
  void _latestRunMissing;
  void _latestRunExtra;
  void _cardMissing;
  void _cardExtra;
  void _cardZero;
  void _cardFull;
}

// ── BoardColumn (M3, columnDTO → BoardColumn) ───────────────────────────────
// All-scalar (label_name, position; declared nullable:false below): its zero.json
// legitimately carries no null, so the null-presence guard is off and the
// nullability pin is vacuous — recorded, not a failure. There is no `Column` type;
// columnDTO maps to BoardColumn, the element type of Board.columns.
{
  const _columnMissing: never = null as unknown as Exclude<keyof BoardColumn, keyof typeof columnFull>;
  const _columnExtra: never = null as unknown as Exclude<keyof typeof columnFull, keyof BoardColumn>;
  const _columnZero: ZeroOf<BoardColumn> = columnZero;
  const _columnFull: Widen<BoardColumn> = columnFull;
  void _columnMissing;
  void _columnExtra;
  void _columnZero;
  void _columnFull;
}

// ── Skill (M3) ──────────────────────────────────────────────────────────────
// No ZeroOf exemption — every nullable field (user_id, updated_by) is typed
// string|null in TS, matching the *string fields on skillDTO. No drift.
{
  const _skillMissing: never = null as unknown as Exclude<keyof Skill, keyof typeof skillFull>;
  const _skillExtra: never = null as unknown as Exclude<keyof typeof skillFull, keyof Skill>;
  const _skillZero: ZeroOf<Skill> = skillZero;
  const _skillFull: Widen<Skill> = skillFull;
  void _skillMissing;
  void _skillExtra;
  void _skillZero;
  void _skillFull;
}

// ── SettingsResponse (M3, map-vs-struct) ────────────────────────────────────
// The ENVELOPE key set (settings, secrets, sources, slack_status, oidc_status,
// oidc_provider_name) matches between Go and TS, so _missing/_extra pin it correctly
// and stay in the full check. The VALUE-level check is where the map-vs-struct
// mismatch bites and is handled specially:
//   • settings — Go is a dynamic map[string]string; the mapper gives the fixture one
//     entry {"x":"x"}. TS settings is the CLOSED AppSettings interface (~20 fixed
//     keys), which {"x":"x"} cannot satisfy. This is inherent (a registry map, not a
//     struct), so settings is Omit-ted from the _zero/_full value assertions. The
//     ENVELOPE shape IS pinned; AppSettings' inner key contract is registry-driven and
//     out of this fixture's scope (see README "What this cannot catch").
//   • secrets, sources — Record<string,…>; Widen<Record<>> accepts {"x":…}, so they
//     stay in the value check. settingsResponse{} zero-marshals the nil maps to null,
//     but newSettingsResponse takes them from settings.AdminView, which builds all
//     three with make(...) (handler/settings.go:49 ← settings.go:1320-1322), so the
//     real wire is never null → secrets/sources get the ZeroOf NeverNull exemption.
//     defaults (PRD #3245) is likewise always built with make(...) in
//     newSettingsResponse, so it shares that exemption.
{
  const _settingsMissing: never = null as unknown as Exclude<keyof SettingsResponse, keyof typeof settingsFull>;
  const _settingsExtra: never = null as unknown as Exclude<keyof typeof settingsFull, keyof SettingsResponse>;
  const _settingsZero: ZeroOf<Omit<SettingsResponse, "settings">, "secrets" | "sources" | "defaults"> = settingsZero;
  const _settingsFull: Widen<Omit<SettingsResponse, "settings">> = settingsFull;
  void _settingsMissing;
  void _settingsExtra;
  void _settingsZero;
  void _settingsFull;
}

// ── Branding (M3) ───────────────────────────────────────────────────────────
// All-scalar (strings + bools; declared nullable:false below): brandingResponse has
// no nullable field, so its zero.json legitimately carries no null. No drift.
{
  const _brandingMissing: never = null as unknown as Exclude<keyof Branding, keyof typeof brandingFull>;
  const _brandingExtra: never = null as unknown as Exclude<keyof typeof brandingFull, keyof Branding>;
  const _brandingZero: ZeroOf<Branding> = brandingZero;
  const _brandingFull: Widen<Branding> = brandingFull;
  void _brandingMissing;
  void _brandingExtra;
  void _brandingZero;
  void _brandingFull;
}

// ── Chat (M3, chatListDTO → Chat) ───────────────────────────────────────────
// No ZeroOf exemption — every nullable field (title, last_message_at,
// resume_of_run_id) is typed X|null in TS, matching the *string / *time.Time fields
// on chatListDTO. No drift.
{
  const _chatMissing: never = null as unknown as Exclude<keyof Chat, keyof typeof chatFull>;
  const _chatExtra: never = null as unknown as Exclude<keyof typeof chatFull, keyof Chat>;
  const _chatZero: ZeroOf<Chat> = chatZero;
  const _chatFull: Widen<Chat> = chatFull;
  void _chatMissing;
  void _chatExtra;
  void _chatZero;
  void _chatFull;
}

// ── AgentTemplate (M3) ──────────────────────────────────────────────────────
// No ZeroOf exemption and — checked against the Tools WARNING — NO drift. decodeTools
// (handler/agent_templates.go:130) returns nil (→ null) for an empty tools column, so
// agentTemplateDTO.Tools CAN be null on the wire; TS ALREADY types it `tools: string[]
// | null` (apiTypes.ts:150), so the null is accepted and no exemption or directive is
// needed. model/user_id/updated_by/origin are all typed X|null in TS too.
{
  const _agentTemplateMissing: never = null as unknown as Exclude<keyof AgentTemplate, keyof typeof agentTemplateFull>;
  const _agentTemplateExtra: never = null as unknown as Exclude<keyof typeof agentTemplateFull, keyof AgentTemplate>;
  const _agentTemplateZero: ZeroOf<AgentTemplate> = agentTemplateZero;
  const _agentTemplateFull: Widen<AgentTemplate> = agentTemplateFull;
  void _agentTemplateMissing;
  void _agentTemplateExtra;
  void _agentTemplateZero;
  void _agentTemplateFull;
}

// ── SchedulePauseDTO (M2, PRD #1093) ────────────────────────────────────────
// No ZeroOf exemption — `until` is legitimately nullable (string|null, matching the
// Go *time.Time), so the zero value's until:null is accepted directly. `paused` is a
// plain bool. No drift: the key set matches SchedulePauseDTO exactly.
{
  const _schedulePauseMissing: never = null as unknown as Exclude<keyof SchedulePauseDTO, keyof typeof schedulePauseFull>;
  const _schedulePauseExtra: never = null as unknown as Exclude<keyof typeof schedulePauseFull, keyof SchedulePauseDTO>;
  const _schedulePauseZero: ZeroOf<SchedulePauseDTO> = schedulePauseZero;
  const _schedulePauseFull: Widen<SchedulePauseDTO> = schedulePauseFull;
  void _schedulePauseMissing;
  void _schedulePauseExtra;
  void _schedulePauseZero;
  void _schedulePauseFull;
}

// ── IncidentalFinding (PRD #1183 M3) ────────────────────────────────────────
// The first fixture pair for the Findings backlog row. No ZeroOf exemption: every nullable Go
// field is omitempty, so the zero value drops it rather than emitting a null (like AgentMemoryDTO,
// declared nullable:false below), and every required TS field is a non-omitempty Go field present
// in zero.json. The four M3 additions (dismiss_reason, set_via, evidence_preview, occurrences)
// plus finding_id/filed_* are optional in TS, so their absence from zero.json is accepted. No
// drift: the key set matches IncidentalFinding exactly.
{
  const _findingMissing: never = null as unknown as Exclude<keyof IncidentalFinding, keyof typeof findingFull>;
  const _findingExtra: never = null as unknown as Exclude<keyof typeof findingFull, keyof IncidentalFinding>;
  const _findingZero: ZeroOf<IncidentalFinding> = findingZero;
  const _findingFull: Widen<IncidentalFinding> = findingFull;
  void _findingMissing;
  void _findingExtra;
  void _findingZero;
  void _findingFull;
}

// ── Pull (PRD #1255 M2a) ────────────────────────────────────────────────────
// conflicts and run_id are typed `| null`, so the zero value's nulls are accepted with
// no exemption. No slice fields on the list row (checks live only on PullDetail, D4).
{
  const _pullMissing: never = null as unknown as Exclude<keyof Pull, keyof typeof pullFull>;
  const _pullExtra: never = null as unknown as Exclude<keyof typeof pullFull, keyof Pull>;
  const _pullZero: ZeroOf<Pull> = pullZero;
  const _pullFull: Widen<Pull> = pullFull;
  void _pullMissing;
  void _pullExtra;
  void _pullZero;
  void _pullFull;
}

// ── PullDetail (PRD #1255 M2a) ──────────────────────────────────────────────
// PullDetail extends Pull, so its full fixture carries the Pull scalars inline. ZeroOf
// exemptions: checks, reviews — the api always emits [] for an empty forge result, so
// the wire is never null though json.Marshal(PullDetailDTO{}) marshals the nil slices
// to null. merge is a nested object whose conflicts is natively `boolean | null`, so it
// needs no exemption (Widen keeps it nullable).
{
  const _pullDetailMissing: never = null as unknown as Exclude<keyof PullDetail, keyof typeof pullDetailFull>;
  const _pullDetailExtra: never = null as unknown as Exclude<keyof typeof pullDetailFull, keyof PullDetail>;
  const _pullDetailZero: ZeroOf<PullDetail, "checks" | "reviews"> = pullDetailZero;
  const _pullDetailFull: Widen<PullDetail> = pullDetailFull;
  void _pullDetailMissing;
  void _pullDetailExtra;
  void _pullDetailZero;
  void _pullDetailFull;
}

// ── Check (PRD #1255 M2a) ───────────────────────────────────────────────────
// All-scalar (declared nullable:false below): its zero.json legitimately carries no null.
{
  const _checkMissing: never = null as unknown as Exclude<keyof Check, keyof typeof checkFull>;
  const _checkExtra: never = null as unknown as Exclude<keyof typeof checkFull, keyof Check>;
  const _checkZero: ZeroOf<Check> = checkZero;
  const _checkFull: Widen<Check> = checkFull;
  void _checkMissing;
  void _checkExtra;
  void _checkZero;
  void _checkFull;
}

// ── PullReview (PRD #1255 M2a) ──────────────────────────────────────────────
// All-scalar (declared nullable:false below): its zero.json legitimately carries no null.
{
  const _pullReviewMissing: never = null as unknown as Exclude<keyof PullReview, keyof typeof pullReviewFull>;
  const _pullReviewExtra: never = null as unknown as Exclude<keyof typeof pullReviewFull, keyof PullReview>;
  const _pullReviewZero: ZeroOf<PullReview> = pullReviewZero;
  const _pullReviewFull: Widen<PullReview> = pullReviewFull;
  void _pullReviewMissing;
  void _pullReviewExtra;
  void _pullReviewZero;
  void _pullReviewFull;
}

// ── MergeState (PRD #1255 M2a) ──────────────────────────────────────────────
// conflicts is typed `boolean | null`, so the zero value's null is accepted with no
// exemption; the other fields are non-null scalars.
{
  const _mergeStateMissing: never = null as unknown as Exclude<keyof MergeState, keyof typeof mergeStateFull>;
  const _mergeStateExtra: never = null as unknown as Exclude<keyof typeof mergeStateFull, keyof MergeState>;
  const _mergeStateZero: ZeroOf<MergeState> = mergeStateZero;
  const _mergeStateFull: Widen<MergeState> = mergeStateFull;
  void _mergeStateMissing;
  void _mergeStateExtra;
  void _mergeStateZero;
  void _mergeStateFull;
}

// ── CIRun (PRD #1255 M2a) ───────────────────────────────────────────────────
// All-scalar (declared nullable:false below): its zero.json legitimately carries no null.
{
  const _ciRunMissing: never = null as unknown as Exclude<keyof CIRun, keyof typeof ciRunFull>;
  const _ciRunExtra: never = null as unknown as Exclude<keyof typeof ciRunFull, keyof CIRun>;
  const _ciRunZero: ZeroOf<CIRun> = ciRunZero;
  const _ciRunFull: Widen<CIRun> = ciRunFull;
  void _ciRunMissing;
  void _ciRunExtra;
  void _ciRunZero;
  void _ciRunFull;
}

// ── CIRunDetail (PRD #1255 M2a) ─────────────────────────────────────────────
// CIRunDetail extends CIRun (scalars inline in the full fixture). ZeroOf exemption:
// jobs — the api always emits [] for an empty run, so the wire is never null though
// the nil-slice zero marshals to null. unsupported is a non-null scalar.
{
  const _ciRunDetailMissing: never = null as unknown as Exclude<keyof CIRunDetail, keyof typeof ciRunDetailFull>;
  const _ciRunDetailExtra: never = null as unknown as Exclude<keyof typeof ciRunDetailFull, keyof CIRunDetail>;
  const _ciRunDetailZero: ZeroOf<CIRunDetail, "jobs"> = ciRunDetailZero;
  const _ciRunDetailFull: Widen<CIRunDetail> = ciRunDetailFull;
  void _ciRunDetailMissing;
  void _ciRunDetailExtra;
  void _ciRunDetailZero;
  void _ciRunDetailFull;
}

// ── CIJob (PRD #1255 M2a) ───────────────────────────────────────────────────
// ZeroOf exemption: steps — the api always emits [] (GitLab/Forgejo jobs have no
// steps), so the wire is never null though the nil-slice zero marshals to null. This is
// the only null in ci_job.zero.json, so ci_job is declared nullable:true below.
{
  const _ciJobMissing: never = null as unknown as Exclude<keyof CIJob, keyof typeof ciJobFull>;
  const _ciJobExtra: never = null as unknown as Exclude<keyof typeof ciJobFull, keyof CIJob>;
  const _ciJobZero: ZeroOf<CIJob, "steps"> = ciJobZero;
  const _ciJobFull: Widen<CIJob> = ciJobFull;
  void _ciJobMissing;
  void _ciJobExtra;
  void _ciJobZero;
  void _ciJobFull;
}

// ── CIStep (PRD #1255 M2a) ──────────────────────────────────────────────────
// All-scalar (declared nullable:false below): its zero.json legitimately carries no null.
{
  const _ciStepMissing: never = null as unknown as Exclude<keyof CIStep, keyof typeof ciStepFull>;
  const _ciStepExtra: never = null as unknown as Exclude<keyof typeof ciStepFull, keyof CIStep>;
  const _ciStepZero: ZeroOf<CIStep> = ciStepZero;
  const _ciStepFull: Widen<CIStep> = ciStepFull;
  void _ciStepMissing;
  void _ciStepExtra;
  void _ciStepZero;
  void _ciStepFull;
}

{
  const missing: never = null as unknown as Exclude<keyof RecoveryPrerequisiteClosure, keyof typeof recoveryPrerequisiteClosureFull>;
  const extra: never = null as unknown as Exclude<keyof typeof recoveryPrerequisiteClosureFull, keyof RecoveryPrerequisiteClosure>;
  const zero: ZeroOf<RecoveryPrerequisiteClosure> = recoveryPrerequisiteClosureZero;
  const full: Widen<RecoveryPrerequisiteClosure> = recoveryPrerequisiteClosureFull;
  void missing; void extra; void zero; void full;
}

// ── RecoveryArchive (PRD #1296 M1) ──────────────────────────────────────────
// All optional fields are omitempty, so the zero.json carries no null (declared
// nullable:false below) — the finding shape.
{
  const _recoveryArchiveMissing: never = null as unknown as Exclude<keyof RecoveryArchive, keyof typeof recoveryArchiveFull>;
  const _recoveryArchiveExtra: never = null as unknown as Exclude<keyof typeof recoveryArchiveFull, keyof RecoveryArchive>;
  const _recoveryArchiveZero: ZeroOf<RecoveryArchive> = recoveryArchiveZero;
  const _recoveryArchiveFull: Widen<RecoveryArchive> = recoveryArchiveFull;
  void _recoveryArchiveMissing;
  void _recoveryArchiveExtra;
  void _recoveryArchiveZero;
  void _recoveryArchiveFull;
}

// ── RecoveryArchiveSummary (PRD #1296 M1) ────────────────────────────────────
// ZeroOf exemption: archives — the summary endpoint (M2) returns [] for a run with no
// captures, so the TS type is a never-null array though the nil-slice zero marshal is
// null (the CIRunDetail.jobs shape). counts is a nested all-scalar object (no null).
{
  const _recoverySummaryMissing: never = null as unknown as Exclude<keyof RecoveryArchiveSummary, keyof typeof recoveryArchiveSummaryFull>;
  const _recoverySummaryExtra: never = null as unknown as Exclude<keyof typeof recoveryArchiveSummaryFull, keyof RecoveryArchiveSummary>;
  const _recoverySummaryZero: ZeroOf<RecoveryArchiveSummary, "archives"> = recoveryArchiveSummaryZero;
  const _recoverySummaryFull: Widen<RecoveryArchiveSummary> = recoveryArchiveSummaryFull;
  void _recoverySummaryMissing;
  void _recoverySummaryExtra;
  void _recoverySummaryZero;
  void _recoverySummaryFull;
}

// ── RecoveryCustodyHold (PRD #1349 M1) ───────────────────────────────────────
// Its only nullable field is released_at (omitempty, dropped on the zero value) and
// worker_name/capture_state are omitempty strings, so the zero.json carries no null
// (declared nullable:false below) — the finding shape.
{
  const _recoveryCustodyHoldMissing: never = null as unknown as Exclude<keyof RecoveryCustodyHold, keyof typeof recoveryCustodyHoldFull>;
  const _recoveryCustodyHoldExtra: never = null as unknown as Exclude<keyof typeof recoveryCustodyHoldFull, keyof RecoveryCustodyHold>;
  const _recoveryCustodyHoldZero: ZeroOf<RecoveryCustodyHold> = recoveryCustodyHoldZero;
  const _recoveryCustodyHoldFull: Widen<RecoveryCustodyHold> = recoveryCustodyHoldFull;
  void _recoveryCustodyHoldMissing;
  void _recoveryCustodyHoldExtra;
  void _recoveryCustodyHoldZero;
  void _recoveryCustodyHoldFull;
}

it("recovery publication receipt matches the Go contract and permits older servers", () => {
  const full: RecoveryCustodyHold = recoveryCustodyHoldFull;
  const older: RecoveryCustodyHold = recoveryCustodyHoldZero;
  expect(full.completed_publication_reason).toBe("x");
  expect(full.completed_publication_receipt).toEqual({
    hold_id: "x", run_id: "x", owner_id: "x", worker_id: "x", generation: 1,
    final_head: "x", repo_id: "x", connection_id: "x", project_id: 1,
    forge_type: "x", base_url: "x", branch: "x", mr_iid: 1,
    observed_branch_head: "x",
  });
  expect(older.completed_publication_receipt).toBeUndefined();
  expect(older.completed_publication_reason).toBeUndefined();
  const withoutMR: NonNullable<RecoveryCustodyHold["completed_publication_receipt"]> = {
    ...full.completed_publication_receipt!, mr_iid: null,
  };
  // This assignment checks nullable MR compatibility at compile time.
  void withoutMR;
});

it("recovery held-publication fields match the Go contract and permit older servers", () => {
  const full: RecoveryCustodyHold = recoveryCustodyHoldFull;
  const older: RecoveryCustodyHold = recoveryCustodyHoldZero;
  expect(full.final_publication_id).toBe("x");
  expect(full.held_ref).toBe("x");
  expect(full.final_receipt?.publication_id).toBe("x");
  expect(older.final_publication_id).toBeUndefined();
  expect(older.held_ref).toBeUndefined();
  expect(older.final_receipt).toBeUndefined();
});

// ── RecoveryCustodyAggregate (PRD #1349 M1) ──────────────────────────────────
// All four fields are ints, so the zero.json carries no null (declared nullable:false).
{
  const _recoveryCustodyAggregateMissing: never = null as unknown as Exclude<keyof RecoveryCustodyAggregate, keyof typeof recoveryCustodyAggregateFull>;
  const _recoveryCustodyAggregateExtra: never = null as unknown as Exclude<keyof typeof recoveryCustodyAggregateFull, keyof RecoveryCustodyAggregate>;
  const _recoveryCustodyAggregateZero: ZeroOf<RecoveryCustodyAggregate> = recoveryCustodyAggregateZero;
  const _recoveryCustodyAggregateFull: Widen<RecoveryCustodyAggregate> = recoveryCustodyAggregateFull;
  void _recoveryCustodyAggregateMissing;
  void _recoveryCustodyAggregateExtra;
  void _recoveryCustodyAggregateZero;
  void _recoveryCustodyAggregateFull;
}

// ── HeldPublications (issue #2545) ───────────────────────────────────────────
// publications is non-omitempty, so zero.json carries a null the handler normalizes to [].
{
  const _heldPublicationsMissing: never = null as unknown as Exclude<keyof HeldPublications, keyof typeof heldPublicationsFull>;
  const _heldPublicationsExtra: never = null as unknown as Exclude<keyof typeof heldPublicationsFull, keyof HeldPublications>;
  const _heldPublicationsZero: ZeroOf<HeldPublications, "publications"> = heldPublicationsZero;
  const _heldPublicationsFull: Widen<HeldPublications> = heldPublicationsFull;
  void _heldPublicationsMissing;
  void _heldPublicationsExtra;
  void _heldPublicationsZero;
  void _heldPublicationsFull;
}

// ── AdminRunsDebug (issue #4198) ─────────────────────────────────────────────
// runs is non-omitempty, so zero.json carries a null the handler normalizes to [].
{
  const _adminRunsDebugMissing: never = null as unknown as Exclude<keyof AdminRunsDebug, keyof typeof adminRunsDebugFull>;
  const _adminRunsDebugExtra: never = null as unknown as Exclude<keyof typeof adminRunsDebugFull, keyof AdminRunsDebug>;
  const _adminRunsDebugZero: ZeroOf<AdminRunsDebug, "runs"> = adminRunsDebugZero;
  const _adminRunsDebugFull: Widen<AdminRunsDebug> = adminRunsDebugFull;
  void _adminRunsDebugMissing;
  void _adminRunsDebugExtra;
  void _adminRunsDebugZero;
  void _adminRunsDebugFull;
}

// ── AdminRepoActivity (issue #4334) ──────────────────────────────────────────
// repos is non-omitempty, so zero.json carries a null the handler normalizes to [].
{
  const _adminRepoActivityMissing: never = null as unknown as Exclude<keyof AdminRepoActivity, keyof typeof adminRepoActivityFull>;
  const _adminRepoActivityExtra: never = null as unknown as Exclude<keyof typeof adminRepoActivityFull, keyof AdminRepoActivity>;
  const _adminRepoActivityZero: ZeroOf<AdminRepoActivity, "repos"> = adminRepoActivityZero;
  const _adminRepoActivityFull: Widen<AdminRepoActivity> = adminRepoActivityFull;
  void _adminRepoActivityMissing;
  void _adminRepoActivityExtra;
  void _adminRepoActivityZero;
  void _adminRepoActivityFull;
}

// ── RunInputsEnvelope (issue #4198) ──────────────────────────────────────────
// inputs is non-omitempty, so zero.json carries a null the handler normalizes to [].
{
  const _runInputsMissing: never = null as unknown as Exclude<keyof RunInputsEnvelope, keyof typeof runInputsEnvelopeFull>;
  const _runInputsExtra: never = null as unknown as Exclude<keyof typeof runInputsEnvelopeFull, keyof RunInputsEnvelope>;
  const _runInputsZero: ZeroOf<RunInputsEnvelope, "inputs"> = runInputsEnvelopeZero;
  const _runInputsFull: Widen<RunInputsEnvelope> = runInputsEnvelopeFull;
  void _runInputsMissing;
  void _runInputsExtra;
  void _runInputsZero;
  void _runInputsFull;
}

it("held publication rows carry exactly the Go key set", () => {
  const row: HeldPublication = heldPublicationsFull.publications[0]!;
  expect(Object.keys(row).sort()).toEqual(
    [
      "id", "run_id", "generation", "ref", "tip", "state", "created_at", "ref_created_at",
      "acknowledged_at", "expires_at", "owner_expired_at", "deleted_at", "last_error", "refusal_reason",
    ].sort(),
  );
});

// ── RecoveryCustodyHolds (PRD #1349 M1) ──────────────────────────────────────
// ZeroOf exemption: holds — the endpoint (M5) returns [] for an owner with no holds, so the
// TS type is a never-null array though the nil-slice zero marshal is null (the archives
// shape). aggregate is a nested all-scalar object (no null).
{
  const _recoveryCustodyHoldsMissing: never = null as unknown as Exclude<keyof RecoveryCustodyHolds, keyof typeof recoveryCustodyHoldsFull>;
  const _recoveryCustodyHoldsExtra: never = null as unknown as Exclude<keyof typeof recoveryCustodyHoldsFull, keyof RecoveryCustodyHolds>;
  const _recoveryCustodyHoldsZero: ZeroOf<RecoveryCustodyHolds, "holds"> = recoveryCustodyHoldsZero;
  const _recoveryCustodyHoldsFull: Widen<RecoveryCustodyHolds> = recoveryCustodyHoldsFull;
  void _recoveryCustodyHoldsMissing;
  void _recoveryCustodyHoldsExtra;
  void _recoveryCustodyHoldsZero;
  void _recoveryCustodyHoldsFull;
}

// ── Product tokens (PRD #1907 M1) ────────────────────────────────────────────
// ZeroOf exemption: scopes — product_tokens.scopes is NOT NULL with a non-empty CHECK
// (migration 00270), so every row the mappers build carries a non-empty array; the null
// is only the nil-slice zero marshal. The nested product_token in the mint response
// carries the same exemption, spelled as a nested ZeroOf. deleted_at, last_used_at,
// last_used_ip, expires_at and the whoami product are typed `X | null`, no exemption.
{
  const _productMissing: never = null as unknown as Exclude<keyof Product, keyof typeof productFull>;
  const _productExtra: never = null as unknown as Exclude<keyof typeof productFull, keyof Product>;
  // allowed_job_types: jobTypesOrEmpty (handler/admin_products.go) normalizes the nil-slice
  // null in product.zero.json to [], so it is never null on the wire.
  const _productZero: ProductZero = productZero;
  const _productFull: Widen<Product> = productFull;
  void _productMissing;
  void _productExtra;
  void _productZero;
  void _productFull;
}
{
  const _productTokenMissing: never = null as unknown as Exclude<keyof ProductToken, keyof typeof productTokenFull>;
  const _productTokenExtra: never = null as unknown as Exclude<keyof typeof productTokenFull, keyof ProductToken>;
  const _productTokenZero: ZeroOf<ProductToken, "scopes"> = productTokenZero;
  const _productTokenFull: Widen<ProductToken> = productTokenFull;
  void _productTokenMissing;
  void _productTokenExtra;
  void _productTokenZero;
  void _productTokenFull;
}
{
  const _adminProductTokenMissing: never = null as unknown as Exclude<keyof AdminProductToken, keyof typeof adminProductTokenFull>;
  const _adminProductTokenExtra: never = null as unknown as Exclude<keyof typeof adminProductTokenFull, keyof AdminProductToken>;
  const _adminProductTokenZero: ZeroOf<AdminProductToken, "scopes"> = adminProductTokenZero;
  const _adminProductTokenFull: Widen<AdminProductToken> = adminProductTokenFull;
  void _adminProductTokenMissing;
  void _adminProductTokenExtra;
  void _adminProductTokenZero;
  void _adminProductTokenFull;
}
{
  const _mintProductTokenMissing: never = null as unknown as Exclude<keyof ProductTokenMint, keyof typeof mintProductTokenFull>;
  const _mintProductTokenExtra: never = null as unknown as Exclude<keyof typeof mintProductTokenFull, keyof ProductTokenMint>;
  const _mintProductTokenZero: { token: string; product_token: ZeroOf<ProductToken, "scopes"> } = mintProductTokenZero;
  const _mintProductTokenFull: Widen<ProductTokenMint> = mintProductTokenFull;
  void _mintProductTokenMissing;
  void _mintProductTokenExtra;
  void _mintProductTokenZero;
  void _mintProductTokenFull;
}
{
  const _v1WhoamiMissing: never = null as unknown as Exclude<keyof V1Whoami, keyof typeof v1WhoamiFull>;
  const _v1WhoamiExtra: never = null as unknown as Exclude<keyof typeof v1WhoamiFull, keyof V1Whoami>;
  const _v1WhoamiZero: ZeroOf<V1Whoami, "scopes"> = v1WhoamiZero;
  const _v1WhoamiFull: Widen<V1Whoami> = v1WhoamiFull;
  void _v1WhoamiMissing;
  void _v1WhoamiExtra;
  void _v1WhoamiZero;
  void _v1WhoamiFull;
}
// PRD #1910 M1: the nested oauth_client and the rotate-secret response. ZeroOf is shallow, so
// the nested oauth_client block carries its own exemption: redirect_uris and scopes are the
// nil-slice nulls in product.zero.json that oauthClientDTO (handler/admin_products.go)
// normalizes to [] (jobTypesOrEmpty), so they are never null on the wire. rotated_at is
// typed `string | null`, no exemption. oauth_client is optional in Product (rollout skew),
// so the checks read it through Required.
{
  const _oauthClientMissing: never = null as unknown as Exclude<keyof ProductOAuthClient, keyof typeof productFull.oauth_client>;
  const _oauthClientExtra: never = null as unknown as Exclude<keyof typeof productFull.oauth_client, keyof ProductOAuthClient>;
  const _oauthClientFull: Widen<ProductOAuthClient> = productFull.oauth_client;
  const _rotateMissing: never = null as unknown as Exclude<keyof RotateProductClientSecretResponse, keyof typeof rotateProductClientSecretFull>;
  const _rotateExtra: never = null as unknown as Exclude<keyof typeof rotateProductClientSecretFull, keyof RotateProductClientSecretResponse>;
  const _rotateZero: { client_secret: string; product: ProductZero } = rotateProductClientSecretZero;
  const _rotateFull: Widen<RotateProductClientSecretResponse> = rotateProductClientSecretFull;
  void _oauthClientMissing;
  void _oauthClientExtra;
  void _oauthClientFull;
  void _rotateMissing;
  void _rotateExtra;
  void _rotateZero;
  void _rotateFull;
}
// PRD #1910 M2: the consent page's metadata and the approve / deny redirect. scopes is the
// nil-slice null in oauth_authorize_request.zero.json that the handler normalizes to [] (never
// null on the wire).
{
  const _oauthRequestMissing: never = null as unknown as Exclude<keyof OAuthAuthorizeRequest, keyof typeof oauthAuthorizeRequestFull>;
  const _oauthRequestExtra: never = null as unknown as Exclude<keyof typeof oauthAuthorizeRequestFull, keyof OAuthAuthorizeRequest>;
  const _oauthRequestZero: ZeroOf<OAuthAuthorizeRequest, "scopes"> = oauthAuthorizeRequestZero;
  const _oauthRequestFull: Widen<OAuthAuthorizeRequest> = oauthAuthorizeRequestFull;
  const _oauthRedirectMissing: never = null as unknown as Exclude<keyof OAuthRedirect, keyof typeof oauthRedirectResponseFull>;
  const _oauthRedirectExtra: never = null as unknown as Exclude<keyof typeof oauthRedirectResponseFull, keyof OAuthRedirect>;
  const _oauthRedirectZero: Widen<OAuthRedirect> = oauthRedirectResponseZero;
  const _oauthRedirectFull: Widen<OAuthRedirect> = oauthRedirectResponseFull;
  void _oauthRequestMissing;
  void _oauthRequestExtra;
  void _oauthRequestZero;
  void _oauthRequestFull;
  void _oauthRedirectMissing;
  void _oauthRedirectExtra;
  void _oauthRedirectZero;
  void _oauthRedirectFull;
}
// PRD #1910 M3: one live OAuth connection. last_used_at and refresh_issued_at are present-as-null
// pointers; scopes is the nil-slice null in the zero fixture that the handler normalizes to [].
{
  const _oauthConnectionMissing: never = null as unknown as Exclude<keyof OAuthConnection, keyof typeof oauthConnectionFull>;
  const _oauthConnectionExtra: never = null as unknown as Exclude<keyof typeof oauthConnectionFull, keyof OAuthConnection>;
  const _oauthConnectionZero: ZeroOf<OAuthConnection, "scopes"> = oauthConnectionZero;
  const _oauthConnectionFull: Widen<OAuthConnection> = oauthConnectionFull;
  void _oauthConnectionMissing;
  void _oauthConnectionExtra;
  void _oauthConnectionZero;
  void _oauthConnectionFull;
}
// PRD #1910 M5: one live connection in the admin product list. last_used_at is a present-as-null
// pointer; scopes is the nil-slice null in the zero fixture that the handler normalizes to [].
{
  const _adminOauthConnectionMissing: never = null as unknown as Exclude<keyof AdminOAuthConnection, keyof typeof adminOauthConnectionFull>;
  const _adminOauthConnectionExtra: never = null as unknown as Exclude<keyof typeof adminOauthConnectionFull, keyof AdminOAuthConnection>;
  const _adminOauthConnectionZero: ZeroOf<AdminOAuthConnection, "scopes"> = adminOauthConnectionZero;
  const _adminOauthConnectionFull: Widen<AdminOAuthConnection> = adminOauthConnectionFull;
  void _adminOauthConnectionMissing;
  void _adminOauthConnectionExtra;
  void _adminOauthConnectionZero;
  void _adminOauthConnectionFull;
}
// PRD #1907 M4/M5: the typed admin delete response (its nested product's deleted_at is
// `string | null`, no exemption) and the user mint-picker entry (all strings).
{
  const _adminDeleteProductMissing: never = null as unknown as Exclude<keyof AdminDeleteProductResponse, keyof typeof adminDeleteProductFull>;
  const _adminDeleteProductExtra: never = null as unknown as Exclude<keyof typeof adminDeleteProductFull, keyof AdminDeleteProductResponse>;
  const _adminDeleteProductZero: {
    product: ProductZero;
    stopped_token_count: number;
    stopped_connection_count: number;
  } = adminDeleteProductZero;
  const _adminDeleteProductFull: Widen<AdminDeleteProductResponse> = adminDeleteProductFull;
  void _adminDeleteProductMissing;
  void _adminDeleteProductExtra;
  void _adminDeleteProductZero;
  void _adminDeleteProductFull;
}
{
  const _mintableProductMissing: never = null as unknown as Exclude<keyof MintableProduct, keyof typeof mintableProductFull>;
  const _mintableProductExtra: never = null as unknown as Exclude<keyof typeof mintableProductFull, keyof MintableProduct>;
  const _mintableProductZero: ZeroOf<MintableProduct> = mintableProductZero;
  const _mintableProductFull: Widen<MintableProduct> = mintableProductFull;
  void _mintableProductMissing;
  void _mintableProductExtra;
  void _mintableProductZero;
  void _mintableProductFull;
}

// PRD #1909 M6: the admin product skill-set view (GET/sync/apply). applied_at/applied_by
// and staged are typed `X | null`, no exemption. applied.skills is the one nil-slice null in
// product_skills.zero.json: productSkillsView (handler/admin_product_skills.go) builds it with
// make(..., 0, n), so it is never null on the wire. ZeroOf is shallow, so the nested applied
// block carries that exemption itself (the admin_delete_product shape).
{
  const _productSkillsMissing: never = null as unknown as Exclude<keyof ProductSkills, keyof typeof productSkillsFull>;
  const _productSkillsExtra: never = null as unknown as Exclude<keyof typeof productSkillsFull, keyof ProductSkills>;
  type Staged = NonNullable<ProductSkills["staged"]>;
  const _productSkillsConfigMissing: never = null as unknown as Exclude<keyof ProductSkills["config"], keyof typeof productSkillsFull.config>;
  const _productSkillsConfigExtra: never = null as unknown as Exclude<keyof typeof productSkillsFull.config, keyof ProductSkills["config"]>;
  const _productSkillsAppliedMissing: never = null as unknown as Exclude<keyof ProductSkills["applied"], keyof typeof productSkillsFull.applied>;
  const _productSkillsAppliedExtra: never = null as unknown as Exclude<keyof typeof productSkillsFull.applied, keyof ProductSkills["applied"]>;
  const _productSkillsStagedMissing: never = null as unknown as Exclude<keyof Staged, keyof typeof productSkillsFull.staged>;
  const _productSkillsStagedExtra: never = null as unknown as Exclude<keyof typeof productSkillsFull.staged, keyof Staged>;
  const _productSkillsZero: {
    config: ZeroOf<ProductSkills["config"]>;
    applied: ZeroOf<ProductSkills["applied"], "skills">;
    staged: null;
  } = productSkillsZero;
  const _productSkillsFull: Widen<ProductSkills> = productSkillsFull;
  void _productSkillsMissing;
  void _productSkillsExtra;
  void _productSkillsConfigMissing;
  void _productSkillsConfigExtra;
  void _productSkillsAppliedMissing;
  void _productSkillsAppliedExtra;
  void _productSkillsStagedMissing;
  void _productSkillsStagedExtra;
  void _productSkillsZero;
  void _productSkillsFull;
}

// ── Runtime self-checks ─────────────────────────────────────────────────────
// A contract that passes on a missing fixture, or on a zero.json with no null in
// it, is the false-green shape this repo documents repeatedly. These fatal
// (never skip) so a gutted fixture reddens instead of quietly passing.

function read(name: string): string {
  const url = new URL(`../../../fixtures/api-contract/${name}`, import.meta.url);
  try {
    return readFileSync(url, "utf8");
  } catch (err) {
    throw new Error(
      `fixture unreadable: ${name}: ${String(err)} -- this contract asserts nothing ` +
        `without it, and skipping would look identical to passing`,
    );
  }
}

function hasNull(v: unknown): boolean {
  if (v === null) return true;
  if (Array.isArray(v)) return v.some(hasNull);
  if (typeof v === "object") return Object.values(v as Record<string, unknown>).some(hasNull);
  return false;
}

// Each DTO stem, and whether its Go struct has at least one nullable field (so
// its zero.json MUST carry a null — assertion 2 would be vacuous otherwise). Both
// hot M1 DTOs have nullable fields; an all-scalar DTO would be declared here with
// `nullable: false` rather than guarded, per the PRD.
const dtos: { stem: string; nullable: boolean }[] = [
  { stem: "run", nullable: true },
  { stem: "run_list_item", nullable: true },
  { stem: "run_summary_item", nullable: true },
  // PRD #1908 D-D: inputs (nil slice), origin members and result are null in zero.json.
  { stem: "run_job", nullable: true },
  { stem: "repo", nullable: true },
  { stem: "admin_docker_allowlist_repo", nullable: false },
  { stem: "admin_docker_allowlist_repos", nullable: true },
  { stem: "message", nullable: true },
  { stem: "schedule", nullable: true },
  { stem: "schedule_input", nullable: true },
  { stem: "schedule_run_now", nullable: true },
  { stem: "worker", nullable: true },
  { stem: "admin_worker", nullable: true },
  { stem: "user", nullable: true },
  // All-scalar / no nullable Go field: their zero.json legitimately carries no null,
  // so the null-presence guard is declared off (per the PRD, like RunUsage).
  { stem: "agent_memory", nullable: false },
  // PRD #1732 D10: disabled_at is a present-as-null pointer while the credential is enabled.
  { stem: "secret", nullable: true },
  { stem: "usage", nullable: false },
  { stem: "run_outcomes", nullable: true },
  { stem: "admin_user_usage", nullable: true },
  { stem: "admin_usage", nullable: true },
  { stem: "user_settings", nullable: true },
  // PRD #4850 M2: digest_at is a nullable string (null = daily digest off), so zero.json carries a null.
  { stem: "slack_notify_prefs", nullable: true },
  // PRD #3254 M2: all three carry nulls in zero.json (nil slices, nil pointers).
  { stem: "effective_settings", nullable: true },
  { stem: "effective_settings_start_preview", nullable: true },
  { stem: "effective_settings_start_preview_request", nullable: true },
  // PRD #3254 M3: the schedule preview's zero carries nulls; its request zero is `{}` (all omitempty).
  { stem: "effective_settings_schedule_preview", nullable: true },
  { stem: "effective_settings_schedule_preview_request", nullable: false },
  { stem: "catalog_entry", nullable: true },
  { stem: "cli_token", nullable: true },
  // M3 — the handler-package hot set.
  { stem: "board", nullable: true },
  { stem: "card", nullable: true },
  { stem: "skill", nullable: true },
  { stem: "settings", nullable: true },
  { stem: "chat", nullable: true },
  { stem: "agent_template", nullable: true },
  // M2 (PRD #1093): the pause-all singleton. `until` is nullable, so zero.json carries a null.
  { stem: "schedule_pause", nullable: true },
  // All-scalar / no nullable Go field: their zero.json legitimately carries no null.
  { stem: "column", nullable: false },
  { stem: "branding", nullable: false },
  // PRD #1183 M3: IncidentalFindingDTO's nullable fields (finding_id, filed_issue_iid,
  // resolved_at) are ALL omitempty, so its zero.json carries no null — the same shape as
  // AgentMemoryDTO, declared nullable:false rather than manufacturing a null by dropping an
  // existing field's omitempty (which would change the live findings wire).
  { stem: "file_finding_request", nullable: true },
  { stem: "finding_group_file_request", nullable: true },
  { stem: "finding", nullable: false },
  // PRD #1255 M2a — the forge-view read DTOs.
  // pull: conflicts + run_id are nullable, so zero.json carries a null.
  { stem: "pull", nullable: true },
  // pull_detail: conflicts/run_id/checks/reviews + merge.conflicts all null in zero.json.
  { stem: "pull_detail", nullable: true },
  // check / pull_review: all-scalar, zero.json legitimately carries no null.
  { stem: "check", nullable: false },
  { stem: "pull_review", nullable: false },
  // merge_state: conflicts is nullable, so zero.json carries a null.
  { stem: "merge_state", nullable: true },
  // ci_run: all-scalar, no null.
  { stem: "ci_run", nullable: false },
  // ci_run_detail: jobs (nil slice) is null in zero.json.
  { stem: "ci_run_detail", nullable: true },
  // ci_job: steps (nil slice) is null in zero.json.
  { stem: "ci_job", nullable: true },
  // ci_step: all-scalar, no null.
  { stem: "ci_step", nullable: false },
  // PRD #1296 M1: recovery_archive is all-omitempty optionals, so its zero.json carries no
  // null (the finding shape). recovery_archive_summary's archives slice is non-omitempty,
  // so its zero.json carries a null the M2 mapper normalizes to [].
  { stem: "recovery_prerequisite_closure", nullable: false },
  { stem: "recovery_archive", nullable: false },
  { stem: "recovery_archive_summary", nullable: true },
  // PRD #1349 M1: the owner-facing custody-hold DTOs. recovery_custody_hold's only nullable
  // field (released_at) plus worker_name/capture_state are all omitempty, so its zero.json
  // carries no null (the finding shape); recovery_custody_aggregate is all ints (no null);
  // recovery_custody_holds' holds slice is non-omitempty, so its zero.json carries a null the
  // endpoint normalizes to [].
  { stem: "recovery_custody_hold", nullable: false },
  { stem: "recovery_custody_aggregate", nullable: false },
  { stem: "recovery_custody_holds", nullable: true },
  // issue #2545: held_publications' publications slice is non-omitempty (zero.json carries a null).
  { stem: "held_publications", nullable: true },
  // issue #4334: admin_repo_activity's repos slice is non-omitempty (zero.json carries a null).
  { stem: "admin_repo_activity", nullable: true },
  // issue #1432: the admin override-request queue row. findings is a non-omitempty
  // slice the handler normalizes to [], so its zero.json carries a null (the nil-slice
  // marshal) that the "findings" ZeroOf exemption above accounts for.
  { stem: "guardrail_override_request", nullable: true },
  // PRD #1209 M1: the Codex per-account meter and its admin row. Both carry nil-slice
  // nulls in their zero.json (aliases + buckets on the account; accounts on the admin
  // row), normalized to [] by the M3 mapper — so nullable:true.
  { stem: "codex_account_rate_limit", nullable: true },
  { stem: "codex_admin_rate_limit_row", nullable: true },
  // Auth has nullable user metadata/appearance overrides; Anthropic's zero tokens is nil.
  { stem: "auth_session", nullable: true },
  { stem: "vault_status", nullable: false },
  { stem: "vault_toggle", nullable: false },
  { stem: "anthropic_admin_rate_limit_row", nullable: true },
  // PRD #1484 M1: the admin-health document. snoozed_until/episode_id are present-as-null
  // pointers and checks is a non-omitempty slice (a null nil-slice marshal the registry
  // normalizes to []), so its zero.json carries nulls.
  { stem: "health_doc", nullable: true },
  { stem: "build_info", nullable: false },
  { stem: "release_check_status", nullable: false },
  // PRD #1907 M1: every product/product-token DTO has a present-as-null pointer or a
  // nil-slice scopes in its zero.json, so all five are nullable:true.
  { stem: "product", nullable: true },
  { stem: "product_token", nullable: true },
  { stem: "admin_product_token", nullable: true },
  { stem: "mint_product_token", nullable: true },
  { stem: "v1_whoami", nullable: true },
  // PRD #1907 M4/M5: admin_delete_product nests a product whose deleted_at is null in
  // zero.json; mintable_product is all strings, so its zero.json carries no null.
  { stem: "admin_delete_product", nullable: true },
  { stem: "mintable_product", nullable: false },
  // PRD #1906 M1w: the admin egress profile. created_by/updated_by are present-as-null
  // pointers and the three slices are nil-slice nulls the handler normalizes to [].
  { stem: "egress_profile", nullable: true },
  // issue #4518: admin_worker_sizes' sizes/advisories/refusals/refusal_totals are nil-slice and
  // nil-map nulls the handler normalizes, and ceilings carries real nulls.
  { stem: "admin_worker_sizes", nullable: true },
  // PRD #1909 M6: applied_at/applied_by/staged are present-as-null and applied.skills is a
  // nil-slice null in zero.json.
  { stem: "product_skills", nullable: true },
  // PRD #3989: the reset link DTOs are all-scalar, so no zero.json carries a null.
  { stem: "account_reset_link", nullable: false },
  { stem: "reset_link_preview", nullable: false },
  { stem: "reset_link_preview_request", nullable: false },
  { stem: "reset_link_redeem_request", nullable: false },
  // PRD #4814: the eval list row is all-scalar (failure_reason is omitempty); the frozen view's
  // estimated_spend_usd is a present-as-null pointer in zero.json.
  { stem: "eval_list_item", nullable: false },
  { stem: "eval_view", nullable: true },
];

describe("account reset link contract (PRD #3989)", () => {
  it("pins the issue and preview key sets", () => {
    expect(Object.keys(accountResetLinkFull).sort()).toEqual(["expires_at", "kind", "target_is_admin", "token"]);
    expect(Object.keys(accountResetLinkZero).sort()).toEqual(Object.keys(accountResetLinkFull).sort());
    expect(Object.keys(resetLinkPreviewFull).sort()).toEqual(["expires_at", "kind"]);
    expect(Object.keys(resetLinkPreviewZero).sort()).toEqual(["expires_at", "kind"]);
  });

  it("carries the token in the request bodies and omits an unset redeem password", () => {
    expect(resetLinkPreviewRequestFull).toEqual({ token: "x" });
    expect(resetLinkRedeemRequestFull).toEqual({ token: "x", password: "x" });
    // vault_only redemption sends no password: the zero value omits the key entirely.
    expect(resetLinkRedeemRequestZero).toEqual({ token: "" });
  });
});

describe("vault lifecycle contract fixtures", () => {
  it("pins the session envelope and nested public metadata keys", () => {
    expect(Object.keys(authSessionFull).sort()).toEqual([
      "user", "autopilot_label", "uzi_label", "appearance", "theme", "theme_override",
      "default_theme", "vault", "has_password", "judge_enforced_by_admin", "effective_judge_model",
    ].sort());
    expect(Object.keys(authSessionFull.user).sort()).toEqual(Object.keys(userFull).sort());
    expect(Object.keys(authSessionFull.appearance).sort()).toEqual([
      "mode", "light_theme", "dark_theme", "typeface", "sidebar_motion", "overrides", "defaults",
    ].sort());
    for (const values of [authSessionFull.appearance.overrides, authSessionFull.appearance.defaults]) {
      expect(Object.keys(values).sort()).toEqual(
        ["mode", "light_theme", "dark_theme", "typeface", "sidebar_motion"].sort(),
      );
    }
    expect(authSessionFull.vault).toEqual(vaultStatusFull);
    expect(authSessionZero.vault).toEqual(vaultStatusZero);
  });

  it("preserves session zero booleans and nullable metadata and appearance overrides", () => {
    expect(authSessionZero.has_password).toBe(false);
    expect(authSessionZero.judge_enforced_by_admin).toBe(false);
    expect(authSessionZero.user).toEqual(userZero);
    expect(authSessionZero.theme_override).toBeNull();
    expect(authSessionZero.appearance.overrides).toEqual({
      mode: null, light_theme: null, dark_theme: null, typeface: null, sidebar_motion: null,
    });
    expect(authSessionZero.appearance.sidebar_motion).toBe(false);
    expect(authSessionZero.appearance.defaults.sidebar_motion).toBe(false);
    expect(authSessionFull.has_password).toBe(true);
    expect(authSessionFull.judge_enforced_by_admin).toBe(true);
    expect(authSessionFull.effective_judge_model).toBe("x");
  });

  it("pins status and toggle key sets without interpreting Go zero strings as modes", () => {
    expect(Object.keys(vaultStatusFull).sort()).toEqual(["mode", "policy", "unlocked", "exists"].sort());
    expect(Object.keys(vaultStatusZero).sort()).toEqual(Object.keys(vaultStatusFull).sort());
    expect(vaultStatusZero).toEqual({ mode: "", policy: "", unlocked: false, exists: false });
    expect(Object.keys(vaultToggleZero)).toEqual(["mode"]);
    expect(Object.keys(vaultToggleFull).sort()).toEqual(["mode", "rotation_advice"]);
    expect(vaultToggleFull.rotation_advice).toBe("x");
  });

  it("pins both admin meter row key sets and the GET/PUT settings count", () => {
    expect(Object.keys(anthropicAdminRateLimitRowFull).sort()).toEqual([
      "id", "email", "name", "vault_mode", "vault_locked", "tokens",
    ].sort());
    expect(Object.keys(codexAdminRateLimitRowFull).sort()).toEqual([
      "id", "email", "name", "vault_mode", "vault_locked", "accounts",
    ].sort());
    expect(anthropicAdminRateLimitRowZero.tokens).toBeNull();
    expect(codexAdminRateLimitRowZero.accounts).toBeNull();
    expect(settingsZero.unprotected_users).toBe(0);
    expect(settingsFull.unprotected_users).toBe(1);
  });
});

describe("admin worker cleanup contract", () => {
  it("keeps required cleanup state admin-only and pressure volumes non-null at zero", () => {
    expect(adminWorkerZero.disk_pressure_volumes).toEqual([]);
    expect(adminWorkerZero.cleanup_pending).toBe(false);
    expect(adminWorkerFull.disk_pressure_volumes).toEqual(["x"]);
    expect(adminWorkerFull.cleanup_pending).toBe(true);
    expect(workerFull).not.toHaveProperty("disk_pressure_volumes");
    expect(workerFull).not.toHaveProperty("cleanup_pending");
  });
});

describe("api-contract fixtures are present and discriminating", () => {
  for (const { stem, nullable } of dtos) {
    it(`${stem}: both fixtures are readable`, () => {
      expect(() => JSON.parse(read(`${stem}.zero.json`))).not.toThrow();
      expect(() => JSON.parse(read(`${stem}.full.json`))).not.toThrow();
    });

    it(`${stem}: zero.json carries a null iff the DTO has a nullable field`, () => {
      const zero = JSON.parse(read(`${stem}.zero.json`));
      if (nullable) {
        expect(hasNull(zero), `${stem}.zero.json has no null -- assertion 2 would be vacuous`).toBe(true);
      } else {
        expect(hasNull(zero), `${stem}.zero.json has a null but the DTO is declared all-scalar`).toBe(false);
      }
    });

    it(`${stem}: full.json contains no null (every field exercised)`, () => {
      const full = JSON.parse(read(`${stem}.full.json`));
      expect(hasNull(full), `${stem}.full.json has a null -- the populator left a field zero`).toBe(false);
    });
  }
});

// TestPlanCrossCheckSummaryNullableItems records this accepted server wire case.
// Explicit typing makes a narrower array-only declaration fail typecheck.
it("plan-check findings permit a null item array", () => {
  const summary: PlanCrossCheckSummary = {
    round: 1,
    verdict: "approve",
    reason_class: "approve",
    findings: { summary: "ok", items: null },
    checker_run_id: null,
    checker_model: null,
    checker_effort: null, checker_model_source: null, checker_effort_source: null,
    usage: null,
    historical: false,
  };
  expect(summary.findings?.items).toBeNull();
});


describe("worker pending outcome contract issue 2009", () => {
  it.each([
    ["owner", workerFull, workerZero],
    ["admin", adminWorkerFull, adminWorkerZero],
  ] as const)("records populated fresh evidence and legacy omissions for %s", (_scope, full, zero) => {
    expect(full).toHaveProperty("pending_outcome_count", 1);
    expect(full).toHaveProperty("pending_overflow", true);
    expect(zero).not.toHaveProperty("pending_outcome_count");
    expect(zero).not.toHaveProperty("pending_overflow");
  });
});

describe("worker custody decision contract", () => {
  it("records populated counts while zero DTOs omit the optional field", () => {
    expect(workerFull.custody_decisions_needed).toBe(1);
    expect(adminWorkerFull.custody_decisions_needed).toBe(1);
    expect(workerZero).not.toHaveProperty("custody_decisions_needed");
    expect(adminWorkerZero).not.toHaveProperty("custody_decisions_needed");
  });
});

it("records removal flags and selector snapshots in both fire responses", () => {
  expect(scheduleZero.remove_label_on_dispatch).toBe(false);
  expect(scheduleFull.remove_label_on_dispatch).toBe(true);
  expect(scheduleInputFull.remove_label_on_dispatch).toBe(true);
  expect(scheduleInputZero).not.toHaveProperty("remove_label_on_dispatch");
  for (const started of [scheduleFull.last_fire.started[0], scheduleRunNowFull.started[0]]) {
    expect(started).toMatchObject({ selector_label: "x", label_removed: true, label_remove_failed: true });
  }
});


describe("issue-input history contract", () => {
  it("records Run and list history fields without hand-authored fixtures", () => {
    for (const [zero, full] of [[runZero, runFull], [runListItemZero, runListItemFull]]) {
      expect(zero.auto_approve_blocked_reasons).toBeNull(); // nil slice before mapper normalization
      expect(zero.issue_input_reason).toBeNull();
      expect(full.auto_approve_blocked_reasons).toEqual(["x"]);
      expect(full.issue_input_reason).toBe("x");
    }
  });

  it("records blocked reasons on the card's latest run", () => {
    expect(cardFull.latest_run.auto_approve_blocked_reasons).toEqual(["x"]);
    expect(boardFull.cards[0].latest_run.auto_approve_blocked_reasons).toEqual(["x"]);
  });
});

it("release-check partial is omitted at zero and true when populated", () => {
  expect(releaseCheckStatusZero).not.toHaveProperty("partial");
  expect(releaseCheckStatusFull.partial).toBe(true);
});


{
  const missing: never = null as unknown as Exclude<keyof FileFindingRequest, keyof typeof fileFindingRequestFull>;
  const extra: never = null as unknown as Exclude<keyof typeof fileFindingRequestFull, keyof FileFindingRequest>;
  const zero: ZeroOf<FileFindingRequest> = fileFindingRequestZero;
  const full: Widen<FileFindingRequest> = fileFindingRequestFull;
  void missing; void extra; void zero; void full;
}


{
  const missing: never = null as unknown as Exclude<keyof FindingGroupFileRequest, keyof typeof findingGroupFileRequestFull>;
  const extra: never = null as unknown as Exclude<keyof typeof findingGroupFileRequestFull, keyof FindingGroupFileRequest>;
  const zero: ZeroOf<FindingGroupFileRequest> = findingGroupFileRequestZero;
  const full: Widen<FindingGroupFileRequest> = findingGroupFileRequestFull;
  void missing; void extra; void zero; void full;
}

it("finding requests record true and omit the default send_to_uzi field", () => {
  for (const [zero, full] of [
    [fileFindingRequestZero, fileFindingRequestFull],
    [findingGroupFileRequestZero, findingGroupFileRequestFull],
  ] as const) {
    expect(zero).not.toHaveProperty("send_to_uzi");
    expect(full.send_to_uzi).toBe(true);
  }
});


it("records base divergence separately and carries the nullable board origin", () => {
  expect(runOutcomesZero.base_diverged).toBe(0);
  expect(typeof runOutcomesFull.base_diverged).toBe("number");
  expect(cardZero.latest_run).toBeNull();
  expect(cardFull.latest_run).toHaveProperty("fail_origin");
  const nullableOrigin: LatestRun["fail_origin"] = null;
  expect(nullableOrigin).toBeNull();
});


describe("harness overflow shared DTO contract", () => {
  it("requires the saved boolean in both settings DTOs", () => {
    for (const settings of [userSettingsZero, settingsUserSettingsZero]) expect(settings.harness_overflow_enabled).toBe(false);
    for (const settings of [userSettingsFull, settingsUserSettingsFull]) expect(settings.harness_overflow_enabled).toBe(true);
  });
  it("preserves nullable stored decisions on detail, list and summary DTOs", () => {
    for (const run of [runZero, runListItemZero, runSummaryItemZero]) expect(run.harness_decision).toBeNull();
    for (const run of [runFull, runListItemFull, runSummaryItemFull]) {
      const decision: NonNullable<Run["harness_decision"]> = run.harness_decision;
      expect(Object.keys(decision).sort()).toEqual([
        "preferred", "chosen", "reason", "preferred_score", "other_score",
        "preferred_measured", "other_measured", "preferred_held", "other_held",
        "preferred_weekly_reset_at", "other_weekly_reset_at",
      ].sort());
      for (const key of ["preferred_weekly_reset_at", "other_weekly_reset_at"] as const) expect(typeof decision[key]).toBe("string");
      for (const key of ["preferred_score", "other_score", "preferred_measured", "other_measured"] as const) expect(typeof decision[key]).toBe("number");
      expect(typeof decision.preferred_held).toBe("boolean");
      expect(typeof decision.other_held).toBe("boolean");
    }
    const unknown: NonNullable<Run["harness_decision"]> = {
      preferred: "claude", chosen: "claude", reason: "unknown_usage",
      preferred_score: null, other_score: null, preferred_measured: null, other_measured: null,
      preferred_held: false, other_held: false,
      preferred_weekly_reset_at: null, other_weekly_reset_at: null,
    };
    expect(unknown.preferred_score).toBeNull();
  });
});


it("created issues are optional detail metadata and excluded from summaries", () => {
  expect(runZero).not.toHaveProperty("created_issues");
  expect(runListItemZero).not.toHaveProperty("created_issues");
  expect(runFull.created_issues).toEqual([{ iid: 1, issue_key: "x", title: "x", web_url: "x" }]);
  expect(runSummaryItemFull).not.toHaveProperty("created_issues");
  const coordinate: NonNullable<Run["created_issues"]>[number] = { iid: 42, title: "Created issue", web_url: "" };
  expect(coordinate.web_url).toBe("");
  const excluded: never = null as unknown as Extract<keyof RunSummaryItem, "created_issues">;
  void excluded;
});

// ── Scoped usage analytics (issue #4684) ─────────────────────────────────────

// The zero fixtures are json.Marshal of a zero DTO, so every slice is null there although the
// handler emits [] on the real wire (the TS types say never-null arrays). NullSlices lets
// every array slot accept that null; it leaves every other slot exactly as typed, so a
// scalar or pointer whose nullability drifts still fails.
type NullSlices<T> = T extends readonly (infer E)[]
  ? NullSlices<E>[] | null
  : T extends object
    ? { [K in keyof T]: NullSlices<T[K]> }
    : T;
type AnalyticsKeyDiff<A, B> = Exclude<keyof A, keyof B> | Exclude<keyof B, keyof A>;
type IsNullable<T> = null extends T ? true : false;

describe("analytics options contract (issue #4684)", () => {
  type Full = typeof analyticsOptionsFull;
  const _topKeys: never = null as unknown as AnalyticsKeyDiff<AnalyticsOptionsDTO, Full>;
  const _scopeKeys: never = null as unknown as AnalyticsKeyDiff<AnalyticsOptionsDTO["scope"], Full["scope"]>;
  const _reposKeys: never = null as unknown as AnalyticsKeyDiff<AnalyticsOptionsDTO["repos"], Full["repos"]>;
  const _repoKeys: never = null as unknown as AnalyticsKeyDiff<AnalyticsOptionsDTO["repos"]["items"][number], Full["repos"]["items"][number]>;
  type Users = NonNullable<AnalyticsOptionsDTO["users"]>;
  const _usersKeys: never = null as unknown as AnalyticsKeyDiff<Users, NonNullable<Full["users"]>>;
  const _userKeys: never = null as unknown as AnalyticsKeyDiff<Users["items"][number], NonNullable<Full["users"]>["items"][number]>;
  void [_topKeys, _scopeKeys, _reposKeys, _repoKeys, _usersKeys, _userKeys];

  // Nullability is pinned on the exported type itself, not on the fixture.
  const _usersNullable: IsNullable<AnalyticsOptionsDTO["users"]> extends true ? true : never = true;
  const _reasonNullable: IsNullable<AnalyticsOptionsDTO["users_reason"]> extends true ? true : never = true;
  const _reposNotNull: IsNullable<AnalyticsOptionsDTO["repos"]> extends false ? true : never = true;
  const _windowsNotNull: IsNullable<AnalyticsOptionsDTO["windows"]> extends false ? true : never = true;
  void [_usersNullable, _reasonNullable, _reposNotNull, _windowsNotNull];

  it("accepts the full fixture", () => {
    const full: AnalyticsOptionsDTO = analyticsOptionsFull;
    expect(full.scope).toEqual({ route: "x", user: "x" });
    expect(full.selected_user).toBe("x");
    expect(full.repos.items[0]).toEqual({ id: "x", path: "x" });
    expect(full.repos.truncated).toBe(true);
    expect(full.users?.items[0]).toEqual({ id: "x", email: "x" });
    expect(full.users_reason).toBe("x");
    expect(full.windows).toEqual(["x"]);
    expect(full.breakdowns).toEqual(["x"]);
  });

  it("accepts the zero fixture, where users and every slice are null", () => {
    const zero: NullSlices<AnalyticsOptionsDTO> = analyticsOptionsZero;
    expect(zero.users).toBeNull();
    expect(zero.users_reason).toBeNull();
    for (const k of ["windows", "kinds", "harnesses", "splits", "breakdowns"] as const) expect(zero[k]).toBeNull();
    expect(zero.repos.items).toBeNull();
    expect(zero.repos.truncated).toBe(false);
    expect(zero.selected_user).toBe("");
  });
});

describe("analytics spend contract (issue #4684)", () => {
  type Full = typeof analyticsSpendFull;
  type Block = AnalyticsSpendBlockDTO;
  type FullBlock = Full["totals"]["current"];
  type Panel = AnalyticsRatioPanelDTO;
  type FullPanel = Full["cost_per_completed_run"];
  type Group = AnalyticsSpendDTO["split"]["groups"][number];
  type FullGroup = Full["split"]["groups"][number];
  type Row = AnalyticsSpendDTO["breakdown"]["rows"][number];
  type FullRow = Full["breakdown"]["rows"][number];
  const _top: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO, Full>;
  const _scope: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["scope"], Full["scope"]>;
  const _bucket: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["buckets"][number], Full["buckets"][number]>;
  const _rolling: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["rolling"][number], Full["rolling"][number]>;
  const _totals: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["totals"], Full["totals"]>;
  const _block: never = null as unknown as AnalyticsKeyDiff<Block, FullBlock>;
  const _previous: never = null as unknown as AnalyticsKeyDiff<Block, Full["totals"]["previous"]>;
  const _disclosure: never = null as unknown as AnalyticsKeyDiff<Block["disclosure"], FullBlock["disclosure"]>;
  const _coverage: never = null as unknown as AnalyticsKeyDiff<Block["coverage"], FullBlock["coverage"]>;
  const _series: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["series"][number], Full["series"][number]>;
  const _split: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["split"], Full["split"]>;
  const _group: never = null as unknown as AnalyticsKeyDiff<Group, FullGroup>;
  const _groupTotals: never = null as unknown as AnalyticsKeyDiff<Group["totals"], FullGroup["totals"]>;
  const _groupCell: never = null as unknown as AnalyticsKeyDiff<Group["buckets"][number], FullGroup["buckets"][number]>;
  const _panel: never = null as unknown as AnalyticsKeyDiff<Panel, FullPanel>;
  const _ratio: never = null as unknown as AnalyticsKeyDiff<Panel["current"], FullPanel["current"]>;
  const _ratioPrevious: never = null as unknown as AnalyticsKeyDiff<NonNullable<Panel["previous"]>, FullPanel["current"]>;
  const _ratioBucket: never = null as unknown as AnalyticsKeyDiff<Panel["buckets"][number], FullPanel["buckets"][number]>;
  const _ratioRolling: never = null as unknown as AnalyticsKeyDiff<Panel["rolling"][number], FullPanel["rolling"][number]>;
  const _mergedPanel: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["cost_per_merged_pr"], Full["cost_per_merged_pr"]>;
  const _cache: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["cache_read"], Full["cache_read"]>;
  const _topRun: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["top_runs"][number], Full["top_runs"][number]>;
  const _breakdown: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendDTO["breakdown"], Full["breakdown"]>;
  // Issue #4892: pr_outcomes is optional on the type (absent in a stored document built before the
  // upgrade) and present in the full fixture, so the key diff runs on the unwrapped member.
  const _prOutcomes: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO, Full["pr_outcomes"]>;
  const _prBucket: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO["buckets"][number], Full["pr_outcomes"]["buckets"][number]>;
  const _prCount: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO["buckets"][number]["merged"], Full["pr_outcomes"]["buckets"][number]["merged"]>;
  const _prSources: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO["merged_time_sources"], Full["pr_outcomes"]["merged_time_sources"]>;
  const _prBootstrap: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO["bootstrap_without_time"], Full["pr_outcomes"]["bootstrap_without_time"]>;
  const _row: never = null as unknown as AnalyticsKeyDiff<Row, FullRow>;
  const _outcomes: never = null as unknown as AnalyticsKeyDiff<Row["outcomes"], FullRow["outcomes"]>;
  const _nullable: never = null as unknown as AnalyticsKeyDiff<Row["failure_rate"], FullRow["failure_rate"]>;
  void [
    _top, _scope, _bucket, _rolling, _totals, _block, _previous, _disclosure, _coverage, _series, _split, _group,
    _groupTotals, _groupCell, _panel, _ratio, _ratioPrevious, _ratioBucket, _ratioRolling, _mergedPanel, _cache,
    _topRun, _breakdown, _row, _outcomes, _nullable, _prOutcomes, _prBucket, _prCount, _prSources, _prBootstrap,
  ];

  // Nullability of the exported type itself: what the wire may carry as null...
  const _historyNullable: IsNullable<AnalyticsSpendDTO["history_start"]> extends true ? true : never = true;
  const _coverageValueNullable: IsNullable<Block["coverage"]["value"]> extends true ? true : never = true;
  const _coverageReasonNullable: IsNullable<Block["coverage"]["reason"]> extends true ? true : never = true;
  const _ratioValueNullable: IsNullable<Panel["current"]["value"]> extends true ? true : never = true;
  const _ratioReasonNullable: IsNullable<Panel["current"]["reason"]> extends true ? true : never = true;
  const _cacheValueNullable: IsNullable<AnalyticsSpendDTO["cache_read"]["value"]> extends true ? true : never = true;
  const _groupKeyNullable: IsNullable<Group["key"]> extends true ? true : never = true;
  const _groupLabelNullable: IsNullable<Group["label"]> extends true ? true : never = true;
  const _groupIdNullable: IsNullable<Group["id"]> extends true ? true : never = true;
  const _rowKeyNullable: IsNullable<Row["key"]> extends true ? true : never = true;
  const _topRepoIdNullable: IsNullable<AnalyticsSpendDTO["top_runs"][number]["repo_id"]> extends true ? true : never = true;
  const _topRepoPathNullable: IsNullable<AnalyticsSpendDTO["top_runs"][number]["repo_path"]> extends true ? true : never = true;
  const _topIssueIidNullable: IsNullable<AnalyticsSpendDTO["top_runs"][number]["issue_iid"]> extends true ? true : never = true;
  const _topIssueTitleNullable: IsNullable<AnalyticsSpendDTO["top_runs"][number]["issue_title"]> extends true ? true : never = true;
  const _topMrIidNullable: IsNullable<AnalyticsSpendDTO["top_runs"][number]["mr_iid"]> extends true ? true : never = true;
  const _nnValueNullable: IsNullable<Row["cost_share"]["value"]> extends true ? true : never = true;
  const _nnReasonNullable: IsNullable<Row["cost_share"]["reason"]> extends true ? true : never = true;
  // ...and what it never carries as null: scalars, slices and the omitempty fields (absent, not null).
  const _bucketsNotNull: IsNullable<AnalyticsSpendDTO["buckets"]> extends false ? true : never = true;
  const _seriesNotNull: IsNullable<AnalyticsSpendDTO["series"]> extends false ? true : never = true;
  const _topRunsNotNull: IsNullable<AnalyticsSpendDTO["top_runs"]> extends false ? true : never = true;
  const _widthNotNull: IsNullable<AnalyticsSpendDTO["bucket_width_days"]> extends false ? true : never = true;
  const _previousNotNull: IsNullable<AnalyticsSpendDTO["totals"]["previous"]> extends false ? true : never = true;
  const _previousOptional: Record<never, never> extends Pick<AnalyticsSpendDTO["totals"], "previous"> ? true : never = true;
  const _previousFromNotNull: IsNullable<AnalyticsSpendDTO["previous_from"]> extends false ? true : never = true;
  const _previousFromOptional: Record<never, never> extends Pick<AnalyticsSpendDTO, "previous_from"> ? true : never = true;
  const _previousToOptional: Record<never, never> extends Pick<AnalyticsSpendDTO, "previous_to"> ? true : never = true;
  const _panelPreviousOptional: Record<never, never> extends Pick<Panel, "previous"> ? true : never = true;
  const _panelPreviousNotNull: IsNullable<Panel["previous"]> extends false ? true : never = true;
  // Issue #4892: pr_outcomes is omitempty (absent, never null); inside it the history instants and a
  // series value/reason are present-as-null, every list is an array.
  const _prOutcomesOptional: Record<never, never> extends Pick<AnalyticsSpendDTO, "pr_outcomes"> ? true : never = true;
  const _prOutcomesNotNull: IsNullable<AnalyticsSpendDTO["pr_outcomes"]> extends false ? true : never = true;
  const _prHistoryNullable: IsNullable<AnalyticsPROutcomesDTO["history_start"]> extends true ? true : never = true;
  const _prClosedStartNullable: IsNullable<AnalyticsPROutcomesDTO["closed_start"]> extends true ? true : never = true;
  const _prValueNullable: IsNullable<AnalyticsPROutcomesDTO["buckets"][number]["merged"]["value"]> extends true ? true : never = true;
  const _prReasonNullable: IsNullable<AnalyticsPROutcomesDTO["buckets"][number]["closed"]["reason"]> extends true ? true : never = true;
  const _prBucketsNotNull: IsNullable<AnalyticsPROutcomesDTO["buckets"]> extends false ? true : never = true;
  const _prLimitationsNotNull: IsNullable<AnalyticsPROutcomesDTO["limitations"]> extends false ? true : never = true;
  const _prCoverageNotNull: IsNullable<AnalyticsPROutcomesDTO["buckets"][number]["merged"]["coverage"]> extends false ? true : never = true;
  void [
    _prOutcomesOptional, _prOutcomesNotNull, _prHistoryNullable, _prClosedStartNullable, _prValueNullable,
    _prReasonNullable, _prBucketsNotNull, _prLimitationsNotNull, _prCoverageNotNull,
  ];
  void [
    _historyNullable, _coverageValueNullable, _coverageReasonNullable, _ratioValueNullable, _ratioReasonNullable,
    _cacheValueNullable, _groupKeyNullable, _groupLabelNullable, _groupIdNullable, _rowKeyNullable,
    _topRepoIdNullable, _topRepoPathNullable, _topIssueIidNullable, _topIssueTitleNullable, _topMrIidNullable, _nnValueNullable, _nnReasonNullable, _bucketsNotNull, _seriesNotNull,
    _topRunsNotNull, _widthNotNull, _previousNotNull, _previousOptional, _previousFromNotNull, _previousFromOptional,
    _previousToOptional, _panelPreviousOptional, _panelPreviousNotNull,
  ];

  it("accepts the full fixture", () => {
    const full: AnalyticsSpendDTO = analyticsSpendFull;
    expect(full.scope).toEqual({ route: "x", user: "x" });
    expect(full.previous_from).toBe("2020-01-02T03:04:05Z");
    expect(full.history_start).toBe("2020-01-02T03:04:05Z");
    expect(full.bucket_width_days).toBe(1);
    expect(full.buckets[0]).toEqual({ label: "x", start: "2020-01-02T03:04:05Z", end: "2020-01-02T03:04:05Z", partial: true });
    expect(full.rolling).toHaveLength(1);
    expect(full.untracked_chat_runs).toBe(1);
    expect(full.totals.current.cost_usd).toBe(1.5);
    expect(full.totals.previous?.runs).toBe(1);
    expect(full.totals.current.disclosure.incomplete).toBe(true);
    expect(full.totals.current.coverage).toEqual({ metered: 1, applicable: 1, value: 1.5, reason: "x" });
    expect(full.series[0].index).toBe(1);
    expect(full.series[0].cost_usd).toBe(1.5);
    expect(full.split.non_additive).toBe(true);
    expect(full.split.groups[0].is_other).toBe(true);
    expect(full.split.groups[0].id).toBe("x");
    expect(full.split.groups[0].buckets[0].index).toBe(1);
    expect(full.cost_per_completed_run.current.numerator_usd).toBe(1.5);
    expect(full.cost_per_completed_run.previous?.denominator).toBe(1);
    expect(full.cost_per_completed_run.rolling[0].index).toBe(1);
    expect(full.cost_per_merged_pr.buckets).toBeDefined();
    expect(full.cache_read.value).toBe(1.5);
    expect(full.top_runs[0]).toMatchObject({ run_id: "x", repo_id: "x", repo_path: "x", issue_iid: 1, issue_title: "x", mr_iid: 1, cost_usd: 1.5 });
    expect(full.breakdown.rows[0].outcomes.plan_rejected).toBe(1);
    expect(full.breakdown.rows[0].elapsed_p90_seconds).toEqual({ value: 1.5, reason: "x" });
    expect(full.breakdown.rows[0].merged_prs).toBe(1);
    expect(full.pr_outcomes?.history_start).toBe("2020-01-02T03:04:05Z");
    expect(full.pr_outcomes?.closed_start).toBe("2020-01-02T03:04:05Z");
    expect(full.pr_outcomes?.buckets[0]).toEqual({
      index: 1,
      merged: { value: 1, reason: "x", coverage: "x" },
      closed: { value: 1, reason: "x", coverage: "x" },
    });
    expect(full.pr_outcomes?.merged_time_sources).toEqual({ provider: 1, observation_fallback: 1 });
    expect(full.pr_outcomes?.closed_time_sources).toEqual({ provider: 1, observation_fallback: 1 });
    expect(full.pr_outcomes?.bootstrap_without_time).toEqual({ merged: 1, closed: 1 });
    expect(full.pr_outcomes?.limitations).toEqual(["x"]);
  });

  it("accepts the zero fixture: omitted keys absent, nulls null", () => {
    const zero: NullSlices<AnalyticsSpendDTO> = analyticsSpendZero;
    // omitempty fields are absent, not null.
    expect("previous_from" in zero).toBe(false);
    expect("previous_to" in zero).toBe(false);
    expect("previous" in zero.totals).toBe(false);
    expect("previous" in zero.cost_per_completed_run).toBe(false);
    expect("previous" in zero.cost_per_merged_pr).toBe(false);
    // pr_outcomes is omitempty: a response without it means "not yet computed", never zero.
    expect("pr_outcomes" in zero).toBe(false);
    // pointers and slices serialize as null.
    expect(zero.history_start).toBeNull();
    for (const k of ["buckets", "rolling", "series", "top_runs"] as const) expect(zero[k]).toBeNull();
    expect(zero.split.groups).toBeNull();
    expect(zero.breakdown.rows).toBeNull();
    expect(zero.cost_per_completed_run.buckets).toBeNull();
    expect(zero.cost_per_merged_pr.rolling).toBeNull();
    expect(zero.totals.current.coverage.value).toBeNull();
    expect(zero.totals.current.coverage.reason).toBeNull();
    expect(zero.cost_per_completed_run.current.value).toBeNull();
    expect(zero.cost_per_merged_pr.current.reason).toBeNull();
    expect(zero.cache_read.value).toBeNull();
    expect(zero.cache_read.reason).toBeNull();
    // scalars are zero values, never null.
    expect(zero.bucket_width_days).toBe(0);
    expect(zero.untracked_chat_runs).toBe(0);
    expect(zero.totals.current.cost_usd).toBe(0);
    expect(zero.totals.current.disclosure.incomplete).toBe(false);
    expect(zero.window).toBe("");
  });
});

describe("analytics spend snapshot contract (issue #4771)", () => {
  type Full = typeof analyticsSpendSnapshotFull;
  const _top: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendSnapshotDTO, Full>;
  const _snapshot: never = null as unknown as AnalyticsKeyDiff<AnalyticsSpendSnapshotDTO["snapshot"], Full["snapshot"]>;
  void [_top, _snapshot];

  it("accepts the full fixture", () => {
    const full: AnalyticsSpendSnapshotDTO = analyticsSpendSnapshotFull as unknown as AnalyticsSpendSnapshotDTO;
    expect(full.snapshot.generated_at).toBe("2020-01-02T03:04:05Z");
    expect(full.snapshot.stale).toBe(true);
    // No cast: the recorded snapshot member must be assignable to the generated meta type itself.
    const snap: AnalyticsSnapshotMetaDTO = analyticsSpendSnapshotFull.snapshot;
    expect(snap.generated_at).toBe("2020-01-02T03:04:05Z");
    expect(snap.stale).toBe(true);
    // The stored document carries the same PR outcomes member as the live body (issue #4892).
    expect(full.pr_outcomes?.limitations).toEqual(["x"]);
  });

  it("carries a zero snapshot member on the zero fixture", () => {
    expect(analyticsSpendSnapshotZero.snapshot).toEqual({ generated_at: "0001-01-01T00:00:00Z", stale: false });
    expect("pr_outcomes" in analyticsSpendSnapshotZero).toBe(false);
  });
});

describe("analytics capacity contract (issue #4731)", () => {
  // Fixed-string fields are literal unions in the TS type but "x" or "" in the recorded
  // fixtures, so the fixtures are checked after Widen (strings stay strings, shape and
  // nullability stay exact). NullSlices then lets every array slot accept the zero null.
  type Full = typeof analyticsCapacityFull;
  const _top: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityDTO, Full>;
  const _filters: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityDTO["filters"], Full["filters"]>;
  const _occ: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityDTO["occupancy"], Full["occupancy"]>;
  const _pop: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityPopulationDTO, Full["occupancy"]["population"]>;
  const _lim: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityLimitationDTO, Full["occupancy"]["limitations"][number]>;
  const _occCell: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityOccupancyCellDTO, Full["occupancy"]["window"]>;
  const _occBucket: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityOccupancyBucketDTO, Full["occupancy"]["buckets"][number]>;
  const _wait: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityUsageWaitDTO, Full["usage_wait"]>;
  const _waitCell: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityUsageWaitCellDTO, Full["usage_wait"]["current"]>;
  const _waitBucket: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityUsageWaitBucketDTO, Full["usage_wait"]["buckets"][number]>;
  const _nt: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityNotTrackedDTO, Full["not_tracked"][number]>;
  const _gauges: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityGaugesDTO, Full["gauges"]>;
  const _anth: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityAnthropicGaugeDTO, Full["gauges"]["anthropic"]>;
  const _codex: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityCodexGaugeDTO, Full["gauges"]["codex"]>;
  const _scope: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityEffectiveScopeDTO, Full["gauges"]["codex"]["effective_scope"]>;
  const _anthId: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityAnthropicIdentityDTO, Full["gauges"]["anthropic"]["identities"][number]>;
  const _codexId: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacityCodexIdentityDTO, Full["gauges"]["codex"]["identities"][number]>;
  type GaugeBase = AnalyticsCapacityGaugeBaseDTO;
  const _base: never = null as unknown as Exclude<keyof GaugeBase, keyof Full["gauges"]["anthropic"]>;
  // The sampled worker slots (issue #4893): the slots member is optional on the type and present in
  // the full fixture, so its own types are compared against the fixture's member.
  type FullSlots = Full["slots"];
  const _slots: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacitySlotsDTO, FullSlots>;
  const _slotsScope: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacitySlotsEffectiveScopeDTO, FullSlots["effective_scope"]>;
  const _slotsBucket: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacitySlotsBucketDTO, FullSlots["buckets"][number]>;
  const _slotsExcluded: never = null as unknown as AnalyticsKeyDiff<AnalyticsCapacitySlotsExcludedDTO, FullSlots["buckets"][number]["excluded"]>;
  // Nullability of the exported types themselves.
  const _slotsOptional: Record<never, never> extends Pick<AnalyticsCapacityDTO, "slots"> ? true : never = true;
  const _slotsNotNull: IsNullable<AnalyticsCapacityDTO["slots"]> extends false ? true : never = true;
  type SlotsBucket = AnalyticsCapacitySlotsBucketDTO;
  const _historyNullable: IsNullable<AnalyticsCapacitySlotsDTO["history_start"]> extends true ? true : never = true;
  const _slotsBucketsNotNull: IsNullable<AnalyticsCapacitySlotsDTO["buckets"]> extends false ? true : never = true;
  const _selectorsNotNull: IsNullable<AnalyticsCapacitySlotsEffectiveScopeDTO["unattributed_selectors"]> extends false ? true : never = true;
  const _scopeReasonNullable: IsNullable<AnalyticsCapacitySlotsEffectiveScopeDTO["reason"]> extends true ? true : never = true;
  const _onlineNullable: IsNullable<SlotsBucket["online_slots"]> extends true ? true : never = true;
  const _onlineReasonNullable: IsNullable<SlotsBucket["online_slots_reason"]> extends true ? true : never = true;
  const _occupancyNullable: IsNullable<SlotsBucket["ordinary_occupancy"]> extends true ? true : never = true;
  const _crossNullable: IsNullable<SlotsBucket["cross_check_lane_active"]> extends true ? true : never = true;
  const _chatNullable: IsNullable<SlotsBucket["chat_active"]> extends true ? true : never = true;
  const _occupancyReasonNullable: IsNullable<SlotsBucket["occupancy_reason"]> extends true ? true : never = true;
  const _usePctNullable: IsNullable<SlotsBucket["slot_use_pct"]> extends true ? true : never = true;
  const _usePctReasonNullable: IsNullable<SlotsBucket["slot_use_pct_reason"]> extends true ? true : never = true;
  const _counterNotNull: IsNullable<SlotsBucket["sampled_slots"]> extends false ? true : never = true;
  void [
    _top, _filters, _occ, _pop, _lim, _occCell, _occBucket, _wait, _waitCell, _waitBucket, _nt, _gauges, _anth,
    _codex, _scope, _anthId, _codexId, _base, _slots, _slotsScope, _slotsBucket, _slotsExcluded, _slotsOptional,
    _slotsNotNull, _historyNullable, _slotsBucketsNotNull, _selectorsNotNull, _scopeReasonNullable, _onlineNullable,
    _onlineReasonNullable, _occupancyNullable, _crossNullable, _chatNullable, _occupancyReasonNullable,
    _usePctNullable, _usePctReasonNullable, _counterNotNull,
  ];

  it("accepts the full fixture", () => {
    const full: Widen<AnalyticsCapacityDTO> = analyticsCapacityFull;
    expect(full.selected_user).toBe("x");
    expect(full.filters).toEqual({ repo: "x", harness: "x", kinds: ["x"] });
    expect(full.excluded_kind_selected).toBe("x");
    expect(full.occupancy.population.cross_check_kind_included).toBe(1);
    expect(full.occupancy.limitations[0]).toEqual({ code: "x", runs: 1 });
    expect(full.occupancy.window.average_concurrent_runs).toBe(1.5);
    expect(full.occupancy.buckets[0].index).toBe(1);
    expect(full.usage_wait.current).toEqual({ count: 1, n: 1, share: 1.5, reason: "x" });
    expect(full.usage_wait.buckets[0].index).toBe(1);
    expect(full.not_tracked[0].value).toBe(1.5);
    expect(full.slots?.time_basis).toBe("x");
    expect(full.slots?.history_start).toBe("x");
    expect(full.slots?.effective_scope).toEqual({ user: "x", unattributed_selectors: ["x"], reason: "x" });
    expect(full.slots?.outside_calendar).toBe(true);
    expect(full.slots?.outside_calendar_samples).toBe(1);
    expect(full.slots?.buckets[0].index).toBe(1);
    expect(full.slots?.buckets[0].online_slots).toBe(1.5);
    expect(full.slots?.buckets[0].occupancy_reason).toBe("x");
    expect(full.slots?.buckets[0].excluded).toEqual({
      unattributed: 1,
      unknown_cap: 1,
      capacity_unknown_slots: 1,
      occupancy_unknown_slots: 1,
    });
    expect(full.gauges.anthropic.identities[0].limits.status).toBe("x");
    expect(full.gauges.anthropic.identities[0].user_id).toBe("x");
    expect(full.gauges.codex.vault_state_basis).toBe("x");
    expect(full.gauges.codex.identities[0].account_id).toBe("x");
    expect(full.gauges.codex.identities[0].email).toBe("x");
    expect(full.gauges.codex.set_state).toBe("x");
  });

  it("accepts the zero fixture: pointers and slices null, scalars zero", () => {
    const zero: NullSlices<Widen<AnalyticsCapacityDTO>> = analyticsCapacityZero;
    expect("previous_from" in zero).toBe(false);
    expect(zero.history_start).toBeNull();
    expect(zero.filters.repo).toBeNull();
    expect(zero.filters.harness).toBeNull();
    expect(zero.filters.kinds).toBeNull();
    expect(zero.excluded_kind_selected).toBeNull();
    expect(zero.occupancy.limitations).toBeNull();
    expect(zero.occupancy.buckets).toBeNull();
    expect(zero.occupancy.window.average_concurrent_runs).toBeNull();
    expect(zero.occupancy.window.reason).toBeNull();
    expect(zero.occupancy.window.run_seconds).toBe(0);
    expect(zero.usage_wait.current.share).toBeNull();
    expect(zero.usage_wait.buckets).toBeNull();
    expect(zero.not_tracked).toBeNull();
    // slots is omitted from the zero marshal (an optional pointer), never null.
    expect("slots" in zero).toBe(false);
    expect(zero.gauges.anthropic.reason).toBeNull();
    expect(zero.gauges.anthropic.set_state).toBeNull();
    expect(zero.gauges.anthropic.identities).toBeNull();
    expect(zero.gauges.anthropic.effective_scope.unattributed_selectors).toBeNull();
    expect(zero.gauges.codex.identities).toBeNull();
    expect(zero.gauges.codex.truncated).toBe(false);
    expect(zero.occupancy.time_basis).toBe("");
  });

  it("types a stored document built before the slots existed", () => {
    // A stored all-time document from before issue #4893 has no slots member and still lists
    // slot_count and utilization as not tracked. It must stay assignable to the current type.
    const current = analyticsCapacityFull as unknown as AnalyticsCapacityDTO;
    const { slots: dropped, ...withoutSlots } = current;
    void dropped;
    const legacy: AnalyticsCapacityDTO = {
      ...withoutSlots,
      not_tracked: [
        { measure: "historical_provider_headroom", value: null, reason: "not_tracked" },
        { measure: "slot_count", value: null, reason: "not_tracked" },
        { measure: "utilization", value: null, reason: "not_tracked" },
        { measure: "parked_duration", value: null, reason: "not_tracked" },
      ],
    };
    expect("slots" in legacy).toBe(false);
    expect(legacy.slots).toBeUndefined();
    expect(legacy.not_tracked.map((m) => m.measure)).toEqual([
      "historical_provider_headroom",
      "slot_count",
      "utilization",
      "parked_duration",
    ]);
  });
});

describe("analytics quality contract (issue #4730)", () => {
  type Full = typeof analyticsQualityFull;
  type Q = AnalyticsQualityDTO;
  const _top: never = null as unknown as AnalyticsKeyDiff<Q, Full>;
  const _rework: never = null as unknown as AnalyticsKeyDiff<Q["rework"], Full["rework"]>;
  const _reworkGroups: never = null as unknown as AnalyticsKeyDiff<Q["rework"]["groups"], Full["rework"]["groups"]>;
  const _reworkBucket: never = null as unknown as AnalyticsKeyDiff<Q["rework"]["buckets"][number], Full["rework"]["buckets"][number]>;
  const _ciFix: never = null as unknown as AnalyticsKeyDiff<Q["ci_fix"], Full["ci_fix"]>;
  const _ciFixBucket: never = null as unknown as AnalyticsKeyDiff<Q["ci_fix"]["buckets"][number], Full["ci_fix"]["buckets"][number]>;
  const _cross: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"], Full["cross_check"]>;
  const _plan: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["plan"], Full["cross_check"]["plan"]>;
  const _planBucket: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["plan"]["buckets"][number], Full["cross_check"]["plan"]["buckets"][number]>;
  const _planUndated: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["plan"]["undated"], Full["cross_check"]["plan"]["undated"]>;
  const _code: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["code"], Full["cross_check"]["code"]>;
  const _codeBucket: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["code"]["buckets"][number], Full["cross_check"]["code"]["buckets"][number]>;
  const _codeUndated: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["code"]["undated"], Full["cross_check"]["code"]["undated"]>;
  const _pending: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["pending"], Full["cross_check"]["pending"]>;
  const _filters: never = null as unknown as AnalyticsKeyDiff<Q["cross_check"]["pending"]["effective_filters"], Full["cross_check"]["pending"]["effective_filters"]>;
  const _judge: never = null as unknown as AnalyticsKeyDiff<Q["judge"], Full["judge"]>;
  const _judgeEligible: never = null as unknown as AnalyticsKeyDiff<Q["judge"]["eligible"], Full["judge"]["eligible"]>;
  const _judgeBucket: never = null as unknown as AnalyticsKeyDiff<Q["judge"]["buckets"][number], Full["judge"]["buckets"][number]>;
  // Issue #4892: pr_outcomes is optional on the type and present in the full fixture.
  const _prOutcomes: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO, Full["pr_outcomes"]>;
  const _prBucket: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO["buckets"][number], Full["pr_outcomes"]["buckets"][number]>;
  const _prCount: never = null as unknown as AnalyticsKeyDiff<AnalyticsPROutcomesDTO["buckets"][number]["closed"], Full["pr_outcomes"]["buckets"][number]["closed"]>;
  void [
    _prOutcomes, _prBucket, _prCount,
    _top, _rework, _reworkGroups, _reworkBucket, _ciFix, _ciFixBucket, _cross, _plan, _planBucket, _planUndated,
    _code, _codeBucket, _codeUndated, _pending, _filters, _judge, _judgeEligible, _judgeBucket,
  ];

  // Nullability of the exported type itself.
  const _historyNullable: IsNullable<Q["history_start"]> extends true ? true : never = true;
  const _reasonNullable: IsNullable<Q["rework"]["reason"]> extends true ? true : never = true;
  const _repoNullable: IsNullable<Q["cross_check"]["pending"]["effective_filters"]["repo"]> extends true ? true : never = true;
  const _harnessNullable: IsNullable<Q["cross_check"]["pending"]["effective_filters"]["harness"]> extends true ? true : never = true;
  const _coverageValueNullable: IsNullable<Q["judge"]["coverage"]["value"]> extends true ? true : never = true;
  const _notTrackedNullable: IsNullable<Q["rework"]["merge_day_activity"]["value"]> extends true ? true : never = true;
  const _bucketsNotNull: IsNullable<Q["judge"]["buckets"]> extends false ? true : never = true;
  const _limitationsNotNull: IsNullable<Q["judge"]["limitations"]> extends false ? true : never = true;
  const _kindsNotNull: IsNullable<Q["cross_check"]["pending"]["effective_filters"]["kinds"]> extends false ? true : never = true;
  const _previousFromOptional: Record<never, never> extends Pick<Q, "previous_from"> ? true : never = true;
  const _prOutcomesOptional: Record<never, never> extends Pick<Q, "pr_outcomes"> ? true : never = true;
  const _prOutcomesNotNull: IsNullable<Q["pr_outcomes"]> extends false ? true : never = true;
  void [
    _prOutcomesOptional, _prOutcomesNotNull,
    _historyNullable, _reasonNullable, _repoNullable, _harnessNullable, _coverageValueNullable, _notTrackedNullable,
    _bucketsNotNull, _limitationsNotNull, _kindsNotNull, _previousFromOptional,
  ];

  it("accepts the full fixture", () => {
    const full: AnalyticsQualityDTO = analyticsQualityFull;
    expect(full.selected_user).toBe("x");
    expect(full.rework.groups.three_plus).toBe(1);
    expect(full.rework.retention).toBe("x");
    expect(full.rework.merge_day_activity).toEqual({ value: 1.5, reason: "x" });
    expect(full.ci_fix.outcomes.plan_rejected).toBe(1);
    expect(full.cross_check.plan.stored_result.approve).toBe(1);
    expect(full.cross_check.code.stored_result.completed).toBe(1);
    expect(full.cross_check.plan.undated.window).toBe("x");
    expect(full.cross_check.pending.effective_filters.kinds).toEqual(["x"]);
    expect(full.judge.eligible.complete.ideal).toBe(1);
    expect(full.judge.buckets[0].coverage).toEqual({ value: 1.5, reason: "x" });
    expect(full.judge.limitations).toEqual(["x"]);
    expect(full.pr_outcomes?.history_start).toBe("2020-01-02T03:04:05Z");
    expect(full.pr_outcomes?.buckets[0].merged).toEqual({ value: 1, reason: "x", coverage: "x" });
    expect(full.pr_outcomes?.buckets[0].closed).toEqual({ value: 1, reason: "x", coverage: "x" });
    expect(full.pr_outcomes?.merged_time_sources.observation_fallback).toBe(1);
    expect(full.pr_outcomes?.bootstrap_without_time).toEqual({ merged: 1, closed: 1 });
    expect(full.pr_outcomes?.limitations).toEqual(["x"]);
  });

  it("accepts the zero fixture: slices null, nullable fields null", () => {
    const zero: NullSlices<AnalyticsQualityDTO> = analyticsQualityZero;
    // pr_outcomes is omitempty: absent means "not yet computed", never zero (issue #4892).
    expect("pr_outcomes" in zero).toBe(false);
    expect("previous_from" in zero).toBe(false);
    expect(zero.history_start).toBeNull();
    for (const k of ["buckets", "rolling"] as const) expect(zero[k]).toBeNull();
    expect(zero.rework.buckets).toBeNull();
    expect(zero.ci_fix.buckets).toBeNull();
    expect(zero.cross_check.plan.buckets).toBeNull();
    expect(zero.cross_check.code.buckets).toBeNull();
    expect(zero.judge.buckets).toBeNull();
    expect(zero.judge.limitations).toBeNull();
    expect(zero.cross_check.pending.effective_filters.kinds).toBeNull();
    expect(zero.cross_check.pending.effective_filters.repo).toBeNull();
    expect(zero.rework.reason).toBeNull();
    expect(zero.judge.coverage.value).toBeNull();
    expect(zero.rework.applicable).toBe(false);
    expect(zero.rework.merge_day_activity.reason).toBeNull();
  });
});

// Exact nullability of every analytics DTO: NullKeys lists the fields whose type admits null,
// and each assertion pins that to the Go side's *T fields (api/internal/apitypes/analytics.go).
// omitempty pointers (previous, previous_from, previous_to) are absent, never null, so they
// are not listed. A field gaining null or losing it leaves a non-never diff and fails typecheck.
describe("analytics DTO exact nullability (issue #4684)", () => {
  type NullKeys<T> = { [K in keyof T]-?: null extends T[K] ? K : never }[keyof T];
  type UnionDiff<A, B> = Exclude<A, B> | Exclude<B, A>;
  const _scope: never = null as unknown as UnionDiff<NullKeys<AnalyticsScopeDTO>, never>;
  const _bucket: never = null as unknown as UnionDiff<NullKeys<AnalyticsBucketDTO>, never>;
  const _rolling: never = null as unknown as UnionDiff<NullKeys<AnalyticsRollingDTO>, never>;
  const _envelope: never = null as unknown as UnionDiff<NullKeys<AnalyticsEnvelopeDTO>, "history_start">;
  const _repoOption: never = null as unknown as UnionDiff<NullKeys<AnalyticsRepoOptionDTO>, never>;
  const _repoOptions: never = null as unknown as UnionDiff<NullKeys<AnalyticsRepoOptionsDTO>, never>;
  const _userOption: never = null as unknown as UnionDiff<NullKeys<AnalyticsUserOptionDTO>, never>;
  const _userOptions: never = null as unknown as UnionDiff<NullKeys<AnalyticsUserOptionsDTO>, never>;
  const _options: never = null as unknown as UnionDiff<NullKeys<AnalyticsOptionsDTO>, "users" | "users_reason">;
  const _disclosure: never = null as unknown as UnionDiff<NullKeys<AnalyticsDisclosureDTO>, never>;
  const _coverage: never = null as unknown as UnionDiff<NullKeys<AnalyticsCoverageDTO>, "value" | "reason">;
  const _block: never = null as unknown as UnionDiff<NullKeys<AnalyticsSpendBlockDTO>, never>;
  const _cell: never = null as unknown as UnionDiff<NullKeys<AnalyticsSpendCellDTO>, never>;
  const _totals: never = null as unknown as UnionDiff<NullKeys<AnalyticsSpendTotalsDTO>, never>;
  const _group: never = null as unknown as UnionDiff<NullKeys<AnalyticsSplitGroupDTO>, "key" | "label" | "id">;
  const _split: never = null as unknown as UnionDiff<NullKeys<AnalyticsSplitDTO>, never>;
  const _ratio: never = null as unknown as UnionDiff<NullKeys<AnalyticsRatioDTO>, "value" | "reason">;
  const _ratioCell: never = null as unknown as UnionDiff<NullKeys<AnalyticsRatioCellDTO>, "value" | "reason">;
  const _panel: never = null as unknown as UnionDiff<NullKeys<AnalyticsRatioPanelDTO>, never>;
  const _cache: never = null as unknown as UnionDiff<NullKeys<AnalyticsCacheReadDTO>, "value" | "reason">;
  const _topRun: never = null as unknown as UnionDiff<NullKeys<AnalyticsTopRunDTO>, "repo_id" | "repo_path" | "issue_iid" | "issue_title" | "mr_iid">;
  const _nullableNumber: never = null as unknown as UnionDiff<NullKeys<AnalyticsNullableNumberDTO>, "value" | "reason">;
  const _outcomes: never = null as unknown as UnionDiff<NullKeys<AnalyticsOutcomesDTO>, never>;
  const _row: never = null as unknown as UnionDiff<NullKeys<AnalyticsBreakdownRowDTO>, "key" | "label" | "id">;
  const _breakdown: never = null as unknown as UnionDiff<NullKeys<AnalyticsBreakdownDTO>, never>;
  const _spend: never = null as unknown as UnionDiff<NullKeys<AnalyticsSpendDTO>, "history_start">;
  const _prOutcomesDto: never = null as unknown as UnionDiff<NullKeys<AnalyticsPROutcomesDTO>, "history_start" | "closed_start">;
  const _prBucketDto: never = null as unknown as UnionDiff<NullKeys<AnalyticsPROutcomesDTO["buckets"][number]>, never>;
  const _prCountDto: never = null as unknown as UnionDiff<NullKeys<AnalyticsPROutcomesDTO["buckets"][number]["merged"]>, "value" | "reason">;
  const _prSourcesDto: never = null as unknown as UnionDiff<NullKeys<AnalyticsPROutcomesDTO["merged_time_sources"]>, never>;
  const _prBootstrapDto: never = null as unknown as UnionDiff<NullKeys<AnalyticsPROutcomesDTO["bootstrap_without_time"]>, never>;
  const _capFilters: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityFiltersDTO>, "repo" | "harness">;
  const _capPopulation: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityPopulationDTO>, never>;
  const _capLimitation: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityLimitationDTO>, "runs">;
  const _capOccCell: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityOccupancyCellDTO>, "average_concurrent_runs" | "reason">;
  const _capOccBucket: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityOccupancyBucketDTO>, "average_concurrent_runs" | "reason">;
  const _capOccupancy: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityOccupancyDTO>, never>;
  const _capWaitCell: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityUsageWaitCellDTO>, "share" | "reason">;
  const _capWaitBucket: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityUsageWaitBucketDTO>, "share" | "reason">;
  const _capWait: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityUsageWaitDTO>, never>;
  const _capNotTracked: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityNotTrackedDTO>, "value">;
  const _capScope: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityEffectiveScopeDTO>, "reason">;
  const _capGaugeBase: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityGaugeBaseDTO>, "reason" | "set_state">;
  const _capAnthropicId: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityAnthropicIdentityDTO>, "user_id" | "email">;
  const _capAnthropicGauge: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityAnthropicGaugeDTO>, "reason" | "set_state">;
  const _capCodexId: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityCodexIdentityDTO>, "user_id" | "email">;
  const _capCodexGauge: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityCodexGaugeDTO>, "reason" | "set_state">;
  const _capGauges: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityGaugesDTO>, never>;
  const _capacity: never = null as unknown as UnionDiff<NullKeys<AnalyticsCapacityDTO>, "history_start" | "excluded_kind_selected">;
  it("pins every analytics DTO's nullable fields", () => {
    void [
      _capFilters, _capPopulation, _capLimitation, _capOccCell, _capOccBucket, _capOccupancy, _capWaitCell,
      _capWaitBucket, _capWait, _capNotTracked, _capScope, _capGaugeBase, _capAnthropicId, _capAnthropicGauge,
      _capCodexId, _capCodexGauge, _capGauges, _capacity,
      _scope, _bucket, _rolling, _envelope, _repoOption, _repoOptions, _userOption, _userOptions, _options,
      _disclosure, _coverage, _block, _cell, _totals, _group, _split, _ratio, _ratioCell, _panel, _cache,
      _topRun, _nullableNumber, _outcomes, _row, _breakdown, _spend,
      _prOutcomesDto, _prBucketDto, _prCountDto, _prSourcesDto, _prBootstrapDto,
    ];
    expect(true).toBe(true);
  });
});

describe("analytics reliability contract (issue #4685)", () => {
  type Full = typeof analyticsReliabilityFull;
  type Block = AnalyticsReliabilityBlockDTO;
  type Row = AnalyticsReliabilityRowDTO;
  type Point = AnalyticsReliabilityPointDTO;
  const _top: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityDTO, Full>;
  const _scope: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityDTO["scope"], Full["scope"]>;
  const _bucket: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityDTO["buckets"][number], Full["buckets"][number]>;
  const _rolling: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityDTO["rolling"][number], Full["rolling"][number]>;
  const _totals: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityTotalsDTO, Full["totals"]>;
  const _current: never = null as unknown as AnalyticsKeyDiff<Block, Full["totals"]["current"]>;
  const _previous: never = null as unknown as AnalyticsKeyDiff<Block, Full["totals"]["previous"]>;
  const _outcomes: never = null as unknown as AnalyticsKeyDiff<Block["outcomes"], Full["totals"]["current"]["outcomes"]>;
  const _rate: never = null as unknown as AnalyticsKeyDiff<Block["failure_rate"], Full["totals"]["current"]["failure_rate"]>;
  const _cell: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityCellDTO, Full["series"][number]>;
  const _cellOutcomes: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityCellDTO["outcomes"], Full["series"][number]["outcomes"]>;
  const _causes: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityCausesDTO, Full["causes"]>;
  const _cause: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityCauseDTO, Full["causes"]["items"][number]>;
  const _rollingRate: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityRollingDTO, Full["rolling_failure_rate"]>;
  const _harness: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityHarnessSeriesDTO, Full["rolling_failure_rate"]["harnesses"][number]>;
  const _overall: never = null as unknown as AnalyticsKeyDiff<Point, Full["rolling_failure_rate"]["overall"][number]>;
  const _harnessPoint: never = null as unknown as AnalyticsKeyDiff<Point, Full["rolling_failure_rate"]["harnesses"][number]["points"][number]>;
  const _breakdown: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityBreakdownDTO, Full["breakdown"]>;
  const _row: never = null as unknown as AnalyticsKeyDiff<Row, Full["breakdown"]["rows"][number]>;
  const _rowOutcomes: never = null as unknown as AnalyticsKeyDiff<Row["outcomes"], Full["breakdown"]["rows"][number]["outcomes"]>;
  const _rowRate: never = null as unknown as AnalyticsKeyDiff<Row["failure_rate"], Full["breakdown"]["rows"][number]["failure_rate"]>;
  const _latest: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityLatestFailureDTO, NonNullable<Full["latest_failure"]>>;
  const _landing: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilityNeedsLandingDTO, Full["needs_landing"]>;
  type SupportingFull = Full["supporting_failures"];
  const _supporting: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilitySupportingFailuresDTO, SupportingFull>;
  const _supportingKind: never = null as unknown as AnalyticsKeyDiff<AnalyticsReliabilitySupportingKindDTO, SupportingFull["kinds"][number]>;
  const _supportingLatest: never = null as unknown as AnalyticsKeyDiff<
    AnalyticsReliabilitySupportingLatestDTO,
    NonNullable<SupportingFull["kinds"][number]["latest"]>
  >;
  void [
    _top, _scope, _bucket, _rolling, _totals, _current, _previous, _outcomes, _rate, _cell, _cellOutcomes, _causes,
    _cause, _rollingRate, _harness, _overall, _harnessPoint, _breakdown, _row, _rowOutcomes, _rowRate, _latest, _landing,
    _supporting, _supportingKind, _supportingLatest,
  ];

  // The supporting kind is exactly the six run kinds the server emits.
  type SupportingKinds = "cross_check" | "judge" | "chat" | "eval_trial" | "eval_grade" | "eval_holdout";
  const _kindsCovered: [SupportingKinds] extends [AnalyticsSupportingRunKind] ? true : never = true;
  const _kindsExact: [AnalyticsSupportingRunKind] extends [SupportingKinds] ? true : never = true;
  const _kindFieldIsUnion: [AnalyticsReliabilitySupportingKindDTO["kind"]] extends [AnalyticsSupportingRunKind] ? true : never = true;
  void [_kindsCovered, _kindsExact, _kindFieldIsUnion];

  // Nullability of the exported type itself: what the wire may carry as null...
  const _reasonNullable: IsNullable<AnalyticsReliabilityDTO["reason"]> extends true ? true : never = true;
  const _latestNullable: IsNullable<AnalyticsReliabilityDTO["latest_failure"]> extends true ? true : never = true;
  const _historyNullable: IsNullable<AnalyticsReliabilityDTO["history_start"]> extends true ? true : never = true;
  const _rateValueNullable: IsNullable<Block["failure_rate"]["value"]> extends true ? true : never = true;
  const _rateReasonNullable: IsNullable<Block["failure_rate"]["reason"]> extends true ? true : never = true;
  const _causeOriginNullable: IsNullable<AnalyticsReliabilityCauseDTO["origin"]> extends true ? true : never = true;
  const _pointValueNullable: IsNullable<Point["value"]> extends true ? true : never = true;
  const _pointReasonNullable: IsNullable<Point["reason"]> extends true ? true : never = true;
  const _rowKeyNullable: IsNullable<Row["key"]> extends true ? true : never = true;
  const _rowLabelNullable: IsNullable<Row["label"]> extends true ? true : never = true;
  const _rowIdNullable: IsNullable<Row["id"]> extends true ? true : never = true;
  const _rowRateValueNullable: IsNullable<Row["failure_rate"]["value"]> extends true ? true : never = true;
  const _rowRateReasonNullable: IsNullable<Row["failure_rate"]["reason"]> extends true ? true : never = true;
  // ...and what it never carries as null: scalars, slices and the omitempty fields (absent, not null).
  const _applicableNotNull: IsNullable<AnalyticsReliabilityDTO["applicable"]> extends false ? true : never = true;
  const _seriesNotNull: IsNullable<AnalyticsReliabilityDTO["series"]> extends false ? true : never = true;
  const _itemsNotNull: IsNullable<AnalyticsReliabilityCausesDTO["items"]> extends false ? true : never = true;
  const _overallNotNull: IsNullable<AnalyticsReliabilityRollingDTO["overall"]> extends false ? true : never = true;
  const _harnessesNotNull: IsNullable<AnalyticsReliabilityRollingDTO["harnesses"]> extends false ? true : never = true;
  const _pointsNotNull: IsNullable<AnalyticsReliabilityHarnessSeriesDTO["points"]> extends false ? true : never = true;
  const _rowsNotNull: IsNullable<AnalyticsReliabilityBreakdownDTO["rows"]> extends false ? true : never = true;
  const _landingNotNull: IsNullable<AnalyticsReliabilityDTO["needs_landing"]> extends false ? true : never = true;
  const _caveatNotNull: IsNullable<AnalyticsReliabilityNeedsLandingDTO["caveat"]> extends false ? true : never = true;
  const _failedAtNotNull: IsNullable<AnalyticsReliabilityLatestFailureDTO["failed_at"]> extends false ? true : never = true;
  const _previousNotNull: IsNullable<AnalyticsReliabilityTotalsDTO["previous"]> extends false ? true : never = true;
  const _previousOptional: Record<never, never> extends Pick<AnalyticsReliabilityTotalsDTO, "previous"> ? true : never = true;
  const _previousFromOptional: Record<never, never> extends Pick<AnalyticsReliabilityDTO, "previous_from"> ? true : never = true;
  // supporting_failures: a null latest is the only nullable slot; the panel and its kinds are never
  // null, and the panel is optional (absent on a stored document built before it existed).
  const _supportingLatestNullable: IsNullable<AnalyticsReliabilitySupportingKindDTO["latest"]> extends true ? true : never = true;
  const _supportingKindsNotNull: IsNullable<AnalyticsReliabilitySupportingFailuresDTO["kinds"]> extends false ? true : never = true;
  const _supportingNotNull: IsNullable<AnalyticsReliabilityDTO["supporting_failures"]> extends false ? true : never = true;
  const _supportingOptional: Record<never, never> extends Pick<AnalyticsReliabilityDTO, "supporting_failures"> ? true : never = true;
  const _supportingFailedAtNotNull: IsNullable<AnalyticsReliabilitySupportingLatestDTO["failed_at"]> extends false ? true : never = true;
  void [
    _reasonNullable, _latestNullable, _historyNullable, _rateValueNullable, _rateReasonNullable, _causeOriginNullable,
    _pointValueNullable, _pointReasonNullable, _rowKeyNullable, _rowLabelNullable, _rowIdNullable, _rowRateValueNullable,
    _rowRateReasonNullable, _applicableNotNull, _seriesNotNull, _itemsNotNull, _overallNotNull, _harnessesNotNull,
    _pointsNotNull, _rowsNotNull, _landingNotNull, _caveatNotNull, _failedAtNotNull, _previousNotNull, _previousOptional,
    _previousFromOptional, _supportingLatestNullable, _supportingKindsNotNull, _supportingNotNull, _supportingOptional,
    _supportingFailedAtNotNull,
  ];

  it("accepts the full fixture", () => {
    // Widen: the fixture's placeholder "x" stands for the closed supporting-kind union.
    const full: Widen<AnalyticsReliabilityDTO> = analyticsReliabilityFull;
    expect(full.scope).toEqual({ route: "x", user: "x" });
    expect(full.selected_user).toBe("x");
    expect(full.applicable).toBe(true);
    expect(full.reason).toBe("x");
    expect(full.previous_from).toBe("2020-01-02T03:04:05Z");
    expect(full.totals.current.outcomes.plan_rejected).toBe(1);
    expect(full.totals.current.failure_rate).toEqual({ value: 1.5, reason: "x" });
    expect(full.totals.current.requeued_runs).toBe(1);
    expect(full.totals.previous?.finished).toBe(1);
    expect(full.series[0].index).toBe(1);
    expect(full.series[0].outcomes.failed).toBe(1);
    expect(full.causes.failed).toBe(1);
    expect(full.causes.items[0]).toEqual({ rank: 1, is_other: true, origin: "x", runs: 1, share: 1.5 });
    expect(full.rolling_failure_rate.overall[0]).toEqual({ index: 1, finished: 1, failed: 1, value: 1.5, reason: "x" });
    expect(full.rolling_failure_rate.harnesses[0].harness).toBe("x");
    expect(full.rolling_failure_rate.harnesses[0].points[0].failed).toBe(1);
    expect(full.breakdown.dimension).toBe("x");
    expect(full.breakdown.rows[0]).toMatchObject({ rank: 1, is_other: true, key: "x", label: "x", id: "x", n: 1, requeued_runs: 1 });
    expect(full.latest_failure).toEqual({
      failed_at: "2020-01-02T03:04:05Z", origin: "x", run_id: "x", user_id: "x", completed_since_last_failure: 1,
    });
    expect(full.needs_landing).toEqual({ runs: 1, caveat: "x" });
    expect(full.supporting_failures?.kinds).toEqual([
      { kind: "x", finished: 1, failed: 1, latest: { failed_at: "2020-01-02T03:04:05Z", run_id: "x", origin: "x", user_id: "x" } },
    ]);
  });

  it("accepts the zero fixture: omitted keys absent, nulls null", () => {
    const zero: NullSlices<AnalyticsReliabilityDTO> = analyticsReliabilityZero;
    // supporting_failures is omitempty: a zero DTO carries no panel.
    expect("supporting_failures" in zero).toBe(false);
    // omitempty fields are absent, not null.
    expect("previous" in zero.totals).toBe(false);
    expect("previous_from" in zero).toBe(false);
    expect("previous_to" in zero).toBe(false);
    // pointers and slices serialize as null.
    expect(zero.reason).toBeNull();
    expect(zero.latest_failure).toBeNull();
    expect(zero.history_start).toBeNull();
    for (const k of ["buckets", "rolling", "series"] as const) expect(zero[k]).toBeNull();
    expect(zero.causes.items).toBeNull();
    expect(zero.rolling_failure_rate.overall).toBeNull();
    expect(zero.rolling_failure_rate.harnesses).toBeNull();
    expect(zero.breakdown.rows).toBeNull();
    expect(zero.totals.current.failure_rate.value).toBeNull();
    expect(zero.totals.current.failure_rate.reason).toBeNull();
    // scalars are zero values, never null.
    expect(zero.applicable).toBe(false);
    expect(zero.totals.current.finished).toBe(0);
    expect(zero.needs_landing).toEqual({ runs: 0, caveat: "" });
  });
});

// Exact nullability of every Reliability DTO, in the style of the #4684 pin above: each
// assertion names the fields of one DTO whose type admits null, mirroring the Go *T fields.
describe("analytics reliability DTO exact nullability (issue #4685)", () => {
  type NullKeys<T> = { [K in keyof T]-?: null extends T[K] ? K : never }[keyof T];
  type UnionDiff<A, B> = Exclude<A, B> | Exclude<B, A>;
  const _block: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityBlockDTO>, never>;
  const _totals: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityTotalsDTO>, never>;
  const _cell: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityCellDTO>, never>;
  const _cause: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityCauseDTO>, "origin">;
  const _causes: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityCausesDTO>, never>;
  const _point: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityPointDTO>, "value" | "reason">;
  const _harness: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityHarnessSeriesDTO>, never>;
  const _rolling: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityRollingDTO>, never>;
  const _row: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityRowDTO>, "key" | "label" | "id">;
  const _breakdown: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityBreakdownDTO>, never>;
  const _latest: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityLatestFailureDTO>, never>;
  const _landing: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityNeedsLandingDTO>, never>;
  const _reliability: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilityDTO>, "history_start" | "reason" | "latest_failure">;
  const _supportingPanel: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilitySupportingFailuresDTO>, never>;
  const _supportingKind: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilitySupportingKindDTO>, "latest">;
  const _supportingLatest: never = null as unknown as UnionDiff<NullKeys<AnalyticsReliabilitySupportingLatestDTO>, never>;
  it("pins every reliability DTO's nullable fields", () => {
    void [
      _block, _totals, _cell, _cause, _causes, _point, _harness, _rolling, _row, _breakdown, _latest, _landing, _reliability,
      _supportingPanel, _supportingKind, _supportingLatest,
    ];
    expect(true).toBe(true);
  });
});

describe("analytics flow contract (issue #4729)", () => {
  type Full = typeof analyticsFlowFull;
  type FinishedFull = Full["activity"]["finished"];
  type ElapsedFull = Full["issue_elapsed"];
  type FunnelFull = Full["delivery_funnel"];

  // Every key of every Flow DTO is on the Go fixture and the reverse.
  const _top: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowDTO, Full>;
  const _filters: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowFiltersDTO, Full["filters"]>;
  const _waiting: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowWaitingDTO, Full["waiting_now"]>;
  const _waitState: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowWaitStateDTO, Full["waiting_now"]["states"][number]>;
  const _activity: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowActivityDTO, Full["activity"]>;
  const _created: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowCreatedDTO, Full["activity"]["created"]>;
  const _createdCell: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowCreatedCellDTO, Full["activity"]["created"]["buckets"][number]>;
  const _finished: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowFinishedDTO, FinishedFull>;
  const _counts: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowOutcomeCountsDTO, FinishedFull["total"]>;
  const _finishedCell: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowFinishedCellDTO, FinishedFull["buckets"][number]>;
  const _first: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowFirstStartDTO, Full["first_start_delay"]>;
  const _plan: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowPlanResponseDTO, Full["plan_response"]>;
  const _unknown: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowUnknownDTO, Full["plan_response"]["unknown"]>;
  const _responseReasons: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowResponseReasonsDTO, Full["plan_response"]["unknown"]["reasons"]>;
  const _funnel: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowFunnelDTO, FunnelFull>;
  const _stages: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowStagesDTO, FunnelFull["stages"]>;
  const _planning: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowPlanningDTO, FunnelFull["planning"]>;
  const _outcomes: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowOutcomesDTO, FunnelFull["outcomes"]>;
  const _disclosure: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowFunnelDisclosureDTO, FunnelFull["disclosure"]>;
  const _prUnits: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowPRUnitsDTO, FunnelFull["pr_units"]>;
  const _prCell: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowPRUnitCellDTO, FunnelFull["pr_units"]["buckets"][number]>;
  const _approval: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowApprovalDTO, Full["approval"]>;
  const _approvalUnknown: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowApprovalUnknownDTO, Full["approval"]["unknown"]>;
  const _approvalReasons: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowApprovalReasonsDTO, Full["approval"]["unknown"]["reasons"]>;
  const _elapsed: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowElapsedDTO, ElapsedFull>;
  const _bin: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowHistogramBinDTO, ElapsedFull["histogram"][number]>;
  const _elapsedCell: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowElapsedCellDTO, ElapsedFull["buckets"][number]>;
  // Issue #4892: run_end_to_merge is optional on the type (absent in a stored document built before
  // the upgrade) and present in the full fixture, so the key diff runs on the member itself.
  const _runEnd: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowRunEndToMergeDTO, Full["run_end_to_merge"]>;
  const _runEndSources: never = null as unknown as AnalyticsKeyDiff<AnalyticsFlowRunEndToMergeDTO["time_sources"], Full["run_end_to_merge"]["time_sources"]>;

  // Exactly which fields of each DTO admit null.
  type NullKeys<T> = { [K in keyof T]-?: null extends T[K] ? K : never }[keyof T];
  type UnionDiff<A, B> = Exclude<A, B> | Exclude<B, A>;
  const _nTop: never = null as unknown as UnionDiff<NullKeys<AnalyticsFlowDTO>, "history_start">;
  const _nFilters: never = null as unknown as UnionDiff<NullKeys<AnalyticsFlowFiltersDTO>, "repo" | "harness">;
  const _nWaitState: never = null as unknown as UnionDiff<NullKeys<AnalyticsFlowWaitStateDTO>, "oldest_status_since" | "oldest_age_seconds">;
  const _nFunnel: never = null as unknown as UnionDiff<NullKeys<AnalyticsFlowFunnelDTO>, "reason">;
  const _nApproval: never = null as unknown as UnionDiff<NullKeys<AnalyticsFlowApprovalDTO>, "reason">;
  const _nElapsed: never = null as unknown as UnionDiff<NullKeys<AnalyticsFlowElapsedDTO>, "reason">;
  const _nBin: never = null as unknown as UnionDiff<NullKeys<AnalyticsFlowHistogramBinDTO>, "upper_seconds">;
  const _nFirst: never = null as unknown as NullKeys<AnalyticsFlowFirstStartDTO>;
  const _nPlan: never = null as unknown as NullKeys<AnalyticsFlowPlanResponseDTO>;
  const _nElapsedCell: never = null as unknown as NullKeys<AnalyticsFlowElapsedCellDTO>;
  // run_end_to_merge is omitempty (absent, never null); its percentiles are nullable numbers whose
  // value and reason are present-as-null inside, and its counts never null.
  const _nRunEnd: never = null as unknown as NullKeys<AnalyticsFlowRunEndToMergeDTO>;
  const _runEndOptional: Record<never, never> extends Pick<AnalyticsFlowDTO, "run_end_to_merge"> ? true : never = true;
  const _nWaiting: never = null as unknown as NullKeys<AnalyticsFlowWaitingDTO>;
  const _nActivity: never = null as unknown as NullKeys<AnalyticsFlowActivityDTO> | NullKeys<AnalyticsFlowCreatedDTO> | NullKeys<AnalyticsFlowFinishedDTO>;
  const _nCells: never = null as unknown as
    | NullKeys<AnalyticsFlowCreatedCellDTO>
    | NullKeys<AnalyticsFlowFinishedCellDTO>
    | NullKeys<AnalyticsFlowOutcomeCountsDTO>
    | NullKeys<AnalyticsFlowPRUnitCellDTO>
    | NullKeys<AnalyticsFlowPRUnitsDTO>;
  const _nCounts: never = null as unknown as
    | NullKeys<AnalyticsFlowUnknownDTO>
    | NullKeys<AnalyticsFlowResponseReasonsDTO>
    | NullKeys<AnalyticsFlowStagesDTO>
    | NullKeys<AnalyticsFlowPlanningDTO>
    | NullKeys<AnalyticsFlowOutcomesDTO>
    | NullKeys<AnalyticsFlowFunnelDisclosureDTO>
    | NullKeys<AnalyticsFlowApprovalUnknownDTO>
    | NullKeys<AnalyticsFlowApprovalReasonsDTO>;
  void [
    _top, _filters, _waiting, _waitState, _activity, _created, _createdCell, _finished, _counts, _finishedCell, _first,
    _plan, _unknown, _responseReasons, _funnel, _stages, _planning, _outcomes, _disclosure, _prUnits, _prCell, _approval,
    _approvalUnknown, _approvalReasons, _elapsed, _bin, _elapsedCell, _runEnd, _runEndSources,
    _nTop, _nFilters, _nWaitState, _nFunnel, _nApproval, _nElapsed, _nBin, _nFirst, _nPlan, _nElapsedCell, _nWaiting,
    _nActivity, _nCells, _nCounts, _nRunEnd, _runEndOptional,
  ];

  it("accepts the full fixture", () => {
    const full: AnalyticsFlowDTO = analyticsFlowFull;
    expect(full.selected_user).toBe("x");
    expect(full.filters).toEqual({ repo: "x", harness: "x", kinds: ["x"] });
    expect(full.waiting_now.states[0].oldest_status_since).toBe("2020-01-02T03:04:05Z");
    expect(full.waiting_now.states[0].oldest_age_seconds).toBe(1.5);
    expect(full.activity.created.buckets[0]).toEqual({ index: 1, count: 1 });
    expect(full.activity.finished.excluded_kinds).toEqual(["x"]);
    expect(full.activity.finished.buckets[0].plan_rejected).toBe(1);
    expect(full.first_start_delay.limitations).toEqual(["x"]);
    expect(full.first_start_delay.p50_seconds).toEqual({ value: 1.5, reason: "x" });
    expect(full.plan_response.unknown.reasons.legacy_unbound).toBe(1);
    expect(full.delivery_funnel.pr_units.buckets[0]).toEqual({ index: 1, present: 1, merged: 1 });
    expect(full.approval.unknown.reasons.no_evidence).toBe(1);
    expect(full.issue_elapsed.histogram[0].upper_seconds).toBe(1.5);
    expect(full.issue_elapsed.buckets[0].partial).toBe(true);
    expect(full.run_end_to_merge).toEqual({
      p50_seconds: { value: 1.5, reason: "x" },
      p90_seconds: { value: 1.5, reason: "x" },
      measured: 1,
      no_run_end: 1,
      time_sources: { provider: 1, observation_fallback: 1 },
    });
  });

  it("accepts the zero fixture: lists null, nullable scalars null", () => {
    const zero: NullSlices<AnalyticsFlowDTO> = analyticsFlowZero;
    expect(zero.filters.repo).toBeNull();
    expect(zero.filters.harness).toBeNull();
    for (const k of ["buckets", "rolling"] as const) expect(zero[k]).toBeNull();
    expect(zero.filters.kinds).toBeNull();
    expect(zero.waiting_now.states).toBeNull();
    expect(zero.activity.created.buckets).toBeNull();
    expect(zero.activity.finished.excluded_kinds).toBeNull();
    expect(zero.first_start_delay.limitations).toBeNull();
    expect(zero.first_start_delay.p50_seconds).toEqual({ value: null, reason: null });
    expect(zero.delivery_funnel.reason).toBeNull();
    expect(zero.delivery_funnel.pr_units.buckets).toBeNull();
    expect(zero.issue_elapsed.histogram).toBeNull();
    expect(zero.issue_elapsed.buckets).toBeNull();
    expect(zero.history_start).toBeNull();
    expect(zero.waiting_now.total).toBe(0);
    expect("run_end_to_merge" in zero).toBe(false);
  });
});

it("issue keys are optional on every payload that names an issue and ride the run summary", () => {
  // PRD #4173 M6: omitted on an unlinked repo (the zero fixtures), present on a linked one.
  for (const zero of [runZero, runListItemZero, runSummaryItemZero, scheduleZero, findingZero]) {
    expect(zero).not.toHaveProperty("issue_key");
    expect(zero).not.toHaveProperty("filed_issue_key");
  }
  expect(runFull.issue_key).toBe("x");
  expect(runListItemFull.issue_key).toBe("x");
  expect(runSummaryItemFull.issue_key).toBe("x");
  expect(scheduleFull.issue_key).toBe("x");
  expect(findingFull.filed_issue_key).toBe("x");
});

// ── Evals (PRD #4814): the owner list row and the frozen view ──
// `Widen` ignores enum narrowing (status is a union in TS and a bare string on the wire) and keeps
// nullability, optionality and kind. The two key-set checks fail on a field the TS type lacks or
// invents; the zero/full assignments fail on a nullability or kind mismatch.
describe("eval contract (PRD #4814)", () => {
  const _listMissing: never = null as unknown as Exclude<keyof EvalListItem, keyof typeof evalListItemFull>;
  const _listExtra: never = null as unknown as Exclude<keyof typeof evalListItemFull, keyof EvalListItem>;
  const _listZero: ZeroOf<EvalListItem> = evalListItemZero;
  const _listFull: Widen<EvalListItem> = evalListItemFull;
  const _viewMissing: never = null as unknown as Exclude<keyof EvalView, keyof typeof evalViewFull>;
  const _viewExtra: never = null as unknown as Exclude<keyof typeof evalViewFull, keyof EvalView>;
  const _viewZero: ZeroOf<EvalView> = evalViewZero;
  const _viewFull: Widen<EvalView> = evalViewFull;
  void [_listMissing, _listExtra, _listZero, _listFull, _viewMissing, _viewExtra, _viewZero, _viewFull];

  it("carries the frozen repo_id and issue_iid on both shapes", () => {
    for (const fixture of [evalListItemFull, evalListItemZero, evalViewFull, evalViewZero]) {
      expect(fixture).toHaveProperty("repo_id");
      expect(fixture).toHaveProperty("issue_iid");
    }
  });

  it("pins the nested key sets the pages read", () => {
    expect(Object.keys(evalViewFull.trials[0]).sort()).toEqual(
      [
        "holdout", "model_verdict", "joined_verdict", "disagree", "id", "candidate", "ordinal", "run_id", "status",
        "failure_reason", "queue_ms", "active_ms", "elapsed_ms", "limit_wait_count", "cost_status", "cost_usd",
        "patch_size", "time_limit",
      ].sort(),
    );
    // Issue #5142: a running trial's time limit, and the owner's extension ledger beside the frozen limit.
    expect(Object.keys(evalViewFull.trials[0].time_limit).sort()).toEqual(
      ["started_at", "deadline_at", "wall_seconds", "used_percent", "near_limit", "extension_delivery"].sort(),
    );
    expect(Object.keys(evalViewFull.wall_extensions[0]).sort()).toEqual(
      ["id", "seconds", "created_at", "wall_seconds_after", "delivery"].sort(),
    );
    // None of the three is omitempty: a Go-zero view still carries them, with a null ledger where a served view has [].
    for (const field of ["wall_extensions", "effective_trial_wall_seconds", "near_limit_percent"]) {
      expect(evalViewZero).toHaveProperty(field);
    }
    expect(evalViewZero.wall_extensions).toBeNull();
    // The expected checks of a disclosure ride expected_check_pairs, not expected_checks.
    expect(evalViewFull.admission_summary.publication.expected_check_pairs).toEqual([{ app_id: 1, name: "x" }]);
    expect(evalViewFull.admission_summary.publication).not.toHaveProperty("expected_checks");
    // A reviewer names its provider `provider`; a candidate names it `provider_id`.
    expect(evalViewFull.admission_summary.grading.lead_reviewer).toHaveProperty("provider");
    expect(evalViewFull.admission_summary.candidates[0]).toHaveProperty("provider_id");
    // An unknown estimate is a present null, and an omitted failure_reason stays absent.
    expect(evalViewZero.admission_summary.estimated_spend_usd).toBeNull();
    expect(evalViewZero).not.toHaveProperty("trials");
    expect(evalListItemZero).not.toHaveProperty("failure_reason");
  });
});
