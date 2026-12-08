// The in-browser mock implementation of the API client. Same surface, same
// response shapes, zero network: every method resolves from the in-memory store
// after a small jittered delay (so loading states render believably). Board
// moves, template CRUD, worker tokens, run inputs — all work locally.

import { patchRun } from "../store";
import { agentSourceApi } from "./agentSource";
import { agentsApi } from "./agents";
import { cliTokensApi } from "./cliTokens";
import { oauthApi } from "./oauth";
import { productTokensApi } from "./productTokens";
import { egressProfilesApi } from "./egressProfiles";
import { evalsApi } from "./evals";
import { forgeApi } from "./forge";
import { issueTrackersApi } from "./issueTrackers";
import { judgeApi } from "./judge";
import { memoryApi } from "./memory";
import { findingsApi } from "./findings";
import { runsApi } from "./runs";
import { crossChecksApi } from "./crossChecks";
import { chatApi } from "./chat";
import { secretsApi } from "./secrets";
import { providersApi } from "./providers";
import { workersApi } from "./workers";
import { workerSizesApi } from "./workerSizes";
import { settingsApi } from "./settings";
import { healthApi } from "./health";
import { maintenanceApi } from "./maintenance";
import { boardsApi } from "./boards";
import { usersApi } from "./users";
import { schedulesApi } from "./schedules";

// The mock surface is composed here from one partial object per domain module
// (`<domain>Api`), each owning its own state, helpers and methods. This file only
// spreads them into one object and re-exports the few internals importers reach for.
// Two guards keep the composition honest: `lib/api.ts`'s `api: typeof realApi`
// assignment is the COMPLETENESS guard (every realApi key must exist here), and
// `mockApi.parity.test.ts` is the DUPLICATE-KEY guard (no method contributed by two
// partials, since `{ ...a, ...b }` would let the later silently win).
export const mockApi = {
  ...usersApi,

  ...settingsApi,

  // ── Admin health (PRD #1484) ─────────────────────────────────────────────────
  ...healthApi,

  // ── Maintenance mode (PRD #3454) ─────────────────────────────────────────────
  ...maintenanceApi,

  // ── Agent source (PRD #602 M5) ───────────────────────────────────────────────
  ...agentSourceApi,

  // ── Secrets ─────────────────────────────────────────────────────────────────
  ...secretsApi,

  // ── Custom providers (PRD #4320 M3) ──────────────────────────────────────────
  ...providersApi,

  ...agentsApi,

  ...forgeApi,

  // ── Issue tracker connections (PRD #4173 M6) ────────────────────────────────
  ...issueTrackersApi,

  // ── Egress profiles / site lists (PRD #1906 M1w) ─────────────────────────────
  ...egressProfilesApi,

  ...boardsApi,

  // ── Workers ─────────────────────────────────────────────────────────────────
  ...workersApi,
  // ── Admin worker sizes (PRD #4213) ───────────────────────────────────────────
  ...workerSizesApi,

  ...runsApi,
  ...crossChecksApi,

  ...judgeApi,

  ...findingsApi,

  ...chatApi,

  ...cliTokensApi,

  ...oauthApi,

  ...productTokensApi,

  ...memoryApi,

  ...schedulesApi,

  // ── Evals (PRD #4814) ────────────────────────────────────────────────────────
  ...evalsApi,
};

// A run patch helper other mock surfaces can use (kept for symmetry/tests).
export { patchRun };
// sameContent is imported by lib/agentTemplateDriftContract.test.ts through the index.
export { sameContent } from "./agents";
// Judge-backlog internals imported by the fidelity/truncation fixtures through the index.
export {
  bucketOf,
  filterGroups,
  groupJudgeRecommendations,
  capBacklogRows,
  MOCK_BACKLOG_MAX_ROWS,
  type JudgeBacklogRow,
} from "./judge";
