package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// RegistrationLockKey is the fixed key passed to pg_advisory_xact_lock during
// registration. It serializes concurrent registrations so the
// first-user-becomes-admin check-and-insert is race-free on Postgres (whose
// READ COMMITTED isolation would otherwise let two concurrent first
// registrations both see zero users and both become admin).
const RegistrationLockKey int64 = 0x757A69 // "uzi"

// HostedProvisionLockClass is the class half of the two-int advisory lock that
// serializes one user's hosted-worker provisions (PRD #58 M2). Taken as
// pg_advisory_xact_lock(HostedProvisionLockClass, objid), where objid is derived
// from the user's uuid — so provisions serialize PER USER rather than globally,
// which is the only difference from RegistrationLockKey above.
//
// It exists for the same reason, stated there: under READ COMMITTED two concurrent
// transactions each count against their own snapshot, neither sees the other's
// uncommitted row, and both pass a quota check that was true when each looked. The
// lock is a mutex rather than a snapshot rule, so the second transaction's count
// runs only after the first commits and therefore sees its row.
//
// Three properties worth knowing before touching this:
//   - The TWO-int lock space is disjoint from the ONE-bigint space
//     RegistrationLockKey uses, so the two can never collide despite both being
//     "uz"-ish constants.
//   - A uuid's first four bytes are random, so two users can collide on objid. That
//     serializes two unrelated provisions for a moment: a contention non-event,
//     never a correctness one.
//   - It is an XACT lock: it releases on commit or rollback. There is no unlock
//     path to forget and no way to leak it by returning early.
const HostedProvisionLockClass int32 = 0x757A6877 // "uzhw"

// WorkerSizesLockClass is the class half of the advisory lock that serializes every
// mutation of the worker_sizes table (PRD #4213): the boot reconcile today, and the
// admin add, edit, reset and delete later. Taken as
// pg_advisory_xact_lock(WorkerSizesLockClass, 0) as the first statement of the
// transaction; the table is global, so the objid is the constant 0.
//
// It exists because the 16-size maximum and name uniqueness are not schema-enforceable
// and a count taken under READ COMMITTED sees only the transaction's own snapshot: two
// concurrent adds would each count 15 and both insert. The lock is a mutex over the
// whole table, so the second transaction's count runs only after the first commits and
// sees its row, regardless of which rows exist.
//
// Depends on the pool's default READ COMMITTED isolation, like SettingsMutationLockKey:
// at REPEATABLE READ the snapshot would be fixed at the lock statement, before the winner
// commits, and the race would reopen. Disjoint from the other lock spaces (the two-int
// space differs from the one-bigint keys, and this class differs from every other
// *LockClass). XACT-scoped: released on commit or rollback, no unlock to forget.
const WorkerSizesLockClass int32 = 0x757A777A // "uzwz"

// SecretMutationLockClass is the class half of the advisory lock that serializes
// one user's anthropic-token mutations — create, set-default, delete (PRD #104 M2,
// D12). Taken as pg_advisory_xact_lock(SecretMutationLockClass, objid(user_id)) as
// the first statement of every mutating transaction.
//
// It exists because the "exactly one default while any token exists" invariant is
// not schema-enforceable and three races break it under READ COMMITTED (D12): two
// concurrent first-token creates both claiming default; a delete-default that
// passes its "no other tokens" check while a second token is being inserted
// (leaving tokens with no default); and set-default, a two-statement clear-then-set
// swap. The PRD suggests `SELECT ... FOR UPDATE`, but that is INSUFFICIENT for the
// create-vs-delete race: FOR UPDATE locks existing rows, so it cannot block a
// concurrent INSERT of a NEW row, and it locks nothing at all when the set is empty
// (the first-token case). An advisory lock is a mutex over the whole (user, kind)
// key, so it serializes create against delete against set-default regardless of
// which rows exist — the same reasoning HostedProvisionLockClass records for the
// quota count.
//
// Disjoint from the other two lock spaces: the two-int space differs from
// RegistrationLockKey's one-bigint space, and this class differs from
// HostedProvisionLockClass, so none can collide. XACT-scoped: released on commit or
// rollback, no unlock to forget.
//
// The Codex account poll writes (queries/codex_rate_limits.sql) take this same key in
// SHARED mode, with the class as the literal 1970959211 and the objid derived in SQL, so a
// change to either half here must be mirrored there;
// TestCodexFencedWriteTakesSecretMutationLockLiveDB fails when they disagree.
const SecretMutationLockClass int32 = 0x757A736B // "uzsk"

// ProductTokenMintLockClass is the class half of the two-int advisory lock that
// serializes one (user, product) pair's product-token mints, so the per-pair cap on
// active tokens (PRD #1907 D15) cannot be passed twice by two concurrent mints under
// READ COMMITTED: the same reasoning HostedProvisionLockClass records for its quota.
// The lock is taken in SQL by LockProductTokenMint (queries/product_tokens.sql), which
// carries this value as the literal 1970958452 with the objid derived there from the
// pair; TestProductTokenMintLockClassMatchesSQL fails if the two disagree. Distinct
// from every other two-int *LockClass in this package, including the ones declared
// below it (JudgeDispositionCoordLockClass, RunBranchLockClass,
// CheckpointRetentionLockClass): the same test enumerates every such constant from
// source and fails on any collision. XACT-scoped.
const ProductTokenMintLockClass int32 = 0x757A7074 // "uzpt"

// JobCreateLockClass is the class half of the two-int advisory lock that serializes one
// user's job-run creates, so the per-user cap on non-terminal job runs (PRD #1908,
// job_max_active_per_user) cannot be passed twice by two concurrent creates under READ
// COMMITTED: the same reasoning ProductTokenMintLockClass records. The lock is taken in SQL by
// LockJobCreate (queries/jobs.sql), which carries this value as the literal 1970956898 with
// the objid derived there from the user; TestJobCreateLockClassMatchesSQL fails if the two
// disagree, and lockClassesFromSource-based collision checking covers it like every other
// *LockClass. XACT-scoped.
const JobCreateLockClass int32 = 0x757A6A62 // "uzjb"

// ModelProviderOwnerLockClass is the class half of the two-int advisory lock that serializes one
// owner's model-provider creates, so the per-owner cap (PRD #4320: 20 providers, retired ones
// included) cannot be passed twice by two concurrent creates under READ COMMITTED. Taken in SQL by
// LockModelProviderOwner (queries/model_providers.sql), which carries this value as the literal
// 1970957680; TestModelProviderOwnerLockClassMatchesSQL fails if the two disagree, and the
// lockClassesFromSource collision check covers it like every other *LockClass. XACT-scoped.
const ModelProviderOwnerLockClass int32 = 0x757A6D70 // "uzmp"

// ReviewAuthorQueueLockClass is the class half of the two-int advisory lock that serializes
// every mutation (admit, requeue, prune, stale eviction) of one (repo, ref) MR review-author
// queue (issue #2347). Taken in SQL by LockReviewAuthorQueue (queries/mr_review_authors.sql),
// which carries this value as the literal 1970958961 with the objid derived there from the
// repo and ref; TestReviewAuthorQueueLockClassMatchesSQL fails if the two disagree, and
// lockClassesFromSource-based collision checking covers it like every other *LockClass. Each
// mutation runs in its own short transaction and holds only this one key, never across a forge
// call. XACT-scoped; depends on the pool's default READ COMMITTED isolation like its siblings.
const ReviewAuthorQueueLockClass int32 = 0x757A7271 // "uzrq"

// OAuthAuthorizeLockClass is the class half of the two-int advisory lock that serializes one
// product's OAuth authorize inserts, so the live-pending caps (per source, per product) cannot
// be passed twice by concurrent unauthenticated requests under READ COMMITTED. Taken in SQL by
// LockOAuthAuthorize (queries/oauth.sql), which carries this value as the literal 1970958177
// with the objid derived there from the product id; TestOAuthAuthorizeLockClassMatchesSQL fails
// if the two disagree and TestProductTokenMintLockClassMatchesSQL's source enumeration fails on
// any collision with another *LockClass. XACT-scoped.
const OAuthAuthorizeLockClass int32 = 0x757A6F61 // "uzoa"

// OAuthUserLockClass is the class half of the two-int advisory lock that serializes one user's
// OAuth grant creation against that user's Revoke all (PRD #1910 D8). A first-consent approve
// inserts a grant no other transaction can see or lock until it commits, so only an advisory
// lock keyed on the user lets Revoke all wait for it. Taken in SQL by LockOAuthUserGrants
// (queries/oauth.sql), which carries this value as the literal 1970958197 with the objid derived
// there from the user id; TestOAuthUserLockClassMatchesSQL fails if the two disagree and
// TestProductTokenMintLockClassMatchesSQL's source enumeration fails on any collision with another
// *LockClass. It is the FIRST lock of both transactions that take it, before any grant lock.
// XACT-scoped.
const OAuthUserLockClass int32 = 0x757A6F75 // "uzou"

// HibernationOwnerLockClass is the class half of the two-int advisory lock that serializes one
// owner's automatic hibernation policy decisions (issue #4395, PRD warm reserve): the pass reads
// an owner's whole pool, decides, and writes one worker, so two passes (two api replicas, or a
// pass and its retry) deciding on the same owner would each see the other's candidate as a
// ready keeper and could hibernate both members of a pool. A row lock on the candidate alone
// cannot prevent that because the two transactions lock different rows.
//
// The lock is taken from Go (workersvc.hibernationOwnerTx), as the FIRST locking statement of
// the transaction, before any worker or run row lock: no path may take it while already holding
// a worker or run row lock. It is keyed by HibernationOwnerLockObjID(owner). XACT-scoped. The
// source-enumeration collision test (TestProductTokenMintLockClassMatchesSQL) covers it like
// every other *LockClass.
const HibernationOwnerLockClass int32 = 0x757A686F // "uzho"

// HibernationOwnerLockObjID derives the objid half of the per-owner hibernation lock from the
// owner's uuid, the same derivation as the secret-mutation lock (the class half differs).
func HibernationOwnerLockObjID(ownerID uuid.UUID) int32 { return userLockObjID(ownerID) }

// SecretMutationLockObjID derives the objid half of the per-user secret mutation lock from
// a user's uuid, exactly as the hosted-provision lock does: a uuid's leading bytes are
// random, so two users can collide and serialize for a moment, a contention non-event,
// never a correctness one.
func SecretMutationLockObjID(userID uuid.UUID) int32 { return userLockObjID(userID) }

// userLockObjID is the shared per-user objid derivation: the first four uuid bytes.
func userLockObjID(userID uuid.UUID) int32 {
	return int32(binary.BigEndian.Uint32(userID[:4])) //nolint:gosec // wraparound is fine: a lock key, not a number
}

// LockSecretMutation takes the per-user secret mutation lock inside db's transaction. It is
// the one lock order every credential enablement, default, binding and reassignment writer
// shares with the credential_disabled promoter (PRD #1732 D14): after any settings
// admission lock, take this user lock, then
// any run row, then requirement-source and credential rows. Callers must never take it
// while already holding a run row lock.
func LockSecretMutation(ctx context.Context, db DBTX, userID uuid.UUID) error {
	_, err := db.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", SecretMutationLockClass, SecretMutationLockObjID(userID))
	return err
}

// LockSecretMutationShared takes the per-user secret mutation lock in SHARED mode inside db's
// transaction: any number of shared holders coexist, but they exclude (and are excluded by)
// every LockSecretMutation holder, which is every writer of a credential row or its account
// link. Run creation takes it to read the user's Codex pool and freeze a binding against a
// pool that cannot change before commit (issue #3719). Same class and objid as
// LockSecretMutation, so it takes part in the same lock order: it MUST be taken before any
// run row is held, exactly as LockSecretMutation's contract above says.
func LockSecretMutationShared(ctx context.Context, db DBTX, userID uuid.UUID) error {
	_, err := db.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1, $2)", SecretMutationLockClass, SecretMutationLockObjID(userID))
	return err
}

// SettingsMutationLockKey is the fixed key passed to pg_advisory_xact_lock as the
// first statement of every app_settings write transaction (issue #831). It
// serializes all settings PUTs globally so the cross-key label invariant
// (uzi_label != autopilot_label != finding_label, ValidateMerged) can never be
// broken by two concurrent PUTs.
//
// It exists because the transaction's own guard — ListAppSettingsForUpdate, a
// `SELECT ... FOR UPDATE` — is INSUFFICIENT here for the SAME reason spelled out on
// SecretMutationLockClass above: FOR UPDATE locks only rows that already exist, so
// when a label key has no stored row yet (its value is the compiled-in default),
// the loser of a race cannot see the winner's newly-INSERTED row under READ
// COMMITTED and both PUTs pass the check. That was the live bug: a fresh DB has no
// uzi_label row (00036 seeded the now-retired prd_label; PRD #764 renamed the key
// without reseeding), so two concurrent PUTs could commit uzi_label == SHARED and
// autopilot_label == SHARED. An advisory lock is a mutex regardless of which rows
// exist, so the second transaction runs its check only after the first commits.
//
// Single-bigint space, like RegistrationLockKey (settings are global, not
// per-user, so no objid). Its value differs from RegistrationLockKey's, and the
// one-bigint space is disjoint from the two-int space the *LockClass constants use,
// so none can collide. XACT-scoped: released on commit or rollback, no unlock to
// forget.
//
// Depends on the pool's default READ COMMITTED isolation (OpenPool sets none): the
// loser acquires the lock only after the winner commits, and its NEXT statement then
// takes a fresh snapshot that sees the winner's committed row. At REPEATABLE READ or
// SERIALIZABLE the transaction snapshot would instead be fixed at this lock statement
// — taken while the loser is still blocked, before the winner commits — so the loser
// would miss the new row and the race would reopen. The sibling locks above make the
// same assumption; do not add an isolation level to the DSN without revisiting this.
const SettingsMutationLockKey int64 = 0x757A7365 // "uzse"

// LockSettingsAdmission takes the shared counterpart of the settings writer's
// exclusive SettingsMutationLockKey in the caller's transaction. It is the lock
// prefix before LockSecretMutation and any user row locks. Under READ COMMITTED,
// call GetVaultPolicy as a SEPARATE statement after this returns, so its snapshot
// includes a settings writer that committed while admission waited. Do not use a
// cached policy for admission. Commit or rollback releases this lock.
func LockSettingsAdmission(ctx context.Context, db DBTX) error {
	_, err := db.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", SettingsMutationLockKey)
	return err
}

// JudgeDispositionCoordLockClass is the class half of the two-int advisory lock that
// serializes an admin cross-user "Mark done" write against a concurrent issue-filing on
// the SAME judge recommendation coordinate (category, target) (issue #1184 rework, MR !1258).
//
// It exists because the admin write UpsertAdminDispositionsForResolvedCoords checks
// recommendation_filed_issues (a DIFFERENT table) for a settled filing, then inserts into
// recommendation_dispositions. Its ON CONFLICT (review_id, category, target) DO NOTHING only
// re-checks the disposition table under READ COMMITTED, so it catches a concurrent human
// disposition but NOT a concurrent filing (filing writes no disposition row). Under READ
// COMMITTED the write's NOT EXISTS reads the filed table at its statement snapshot, so a filing
// committing just after that snapshot is missed and BOTH a settled filed row and an admin 'done'
// survive (BucketOf renders that as 'done', masking the filing). An advisory lock taken by BOTH
// the admin write and the filing settle serializes them on the coordinate: the loser blocks and,
// under READ COMMITTED, its next statement takes a fresh snapshot that sees the winner's
// committed row — the same mechanism SettingsMutationLockKey documents above.
//
// Two-int space, disjoint from HostedProvisionLockClass / SecretMutationLockClass, so none can
// collide. XACT-scoped: released on commit or rollback, no unlock to forget. Depends on the
// pool's default READ COMMITTED isolation (OpenPool sets none): do NOT add an isolation level to
// the DSN without revisiting this and its siblings above.
const JudgeDispositionCoordLockClass int32 = 0x757A6A64 // "uzjd"

// RunBranchLockClass is the class half of the two-int advisory lock that serializes run
// creation on one agent branch across run kinds (issue #1626): an issue run for N, an
// mr_rework and a ci_fix on agent/issue-N all take pg_advisory_xact_lock(RunBranchLockClass,
// RunBranchLockObjID(repo_id, branch)) as the first statement of their insert closure
// (LockRunBranch), then run their cross-kind "is the branch taken?" checks and insert.
//
// It exists because those checks read DIFFERENT rows per kind (an issue run is keyed by
// issue_iid, its runs.branch stays NULL until its terminal report; an mr_rework / ci_fix by
// pipeline_ref), so no partial unique index spans the pair, and under READ COMMITTED two
// concurrent creates each miss the other's uncommitted row. The lock is a mutex over the
// (repo, branch) key: the waiter acquires it only after the holder commits, and its checks
// are NEW statements whose fresh snapshot sees the holder's committed row, the mechanism
// SettingsMutationLockKey documents above.
//
// Each create transaction takes exactly one run-branch lock, before its checks, so two
// branch keys can never be acquired in opposite orders. Two-int space, disjoint from the other classes here; an objid
// collision only serializes two unrelated branches for a moment. XACT-scoped. Depends on the
// pool's default READ COMMITTED isolation (OpenPool sets none), like its siblings.
const RunBranchLockClass int32 = 0x757A7262 // "uzrb"

// TerminalConsumerGateLockClass is the class half of the per-repository two-int advisory
// "consumer gate" that serializes terminal-ref retirement against run admissions (ADR-4007,
// T3). Every admission that may consume a repository's terminal ref takes
// pg_advisory_xact_lock_shared(TerminalConsumerGateLockClass, TerminalConsumerGateObjID(repo_id))
// (LockTerminalConsumerGateShared) so admissions never block each other; retirement takes the
// same key with pg_try_advisory_xact_lock (TryLockTerminalConsumerGate), exclusive and never
// waiting, so it backs off while any admission is in flight.
//
// It must be the FIRST lock its transaction takes, so no lock-order cycle can form with the
// other classes here (the admission path takes RunBranchLockClass afterwards). XACT-scoped:
// released on commit or rollback. The shared acquire is its own statement and the next
// statement takes a fresh READ COMMITTED snapshot, the mechanism SettingsMutationLockKey
// documents above, so the lock helpers refuse any other isolation level. Two-int space,
// disjoint from the other classes here (the lockClassesFromSource collision check in
// product_token_lock_test.go covers it); an objid collision only serializes two unrelated
// repositories for a moment.
const TerminalConsumerGateLockClass int32 = 0x757A7463 // "uztc"

// CheckpointRetentionLockClass is the class half of the two-int advisory lock that serializes
// every forge write against one run's retained checkpoint ref (PRD #1810): the terminal-time
// settle delete (M1), supersession (M3) and the settlement/reconciliation sweeper (M4). Taken
// as pg_try_advisory_lock(CheckpointRetentionLockClass, CheckpointRetentionLockObjID(run_id)).
//
// Unlike every class above it is SESSION-scoped, not XACT-scoped: the lock is held across a
// forge round-trip, which must never run inside an open transaction. So it has an unlock path,
// and the holder (workersvc.withRetentionLock) pins one pool connection for the whole
// operation, re-checks it is still held (pg_locks) immediately before each forge write, and
// destroys the connection rather than return it to the pool if the unlock fails. Try-only:
// a busy key is reported to the caller, which leaves the ref in place for a later retry.
//
// Two-int space, disjoint from the other classes here. An objid collision only makes one of
// two unrelated runs' tries fail for a moment, and a failed try never deletes anything.
const CheckpointRetentionLockClass int32 = 0x757A6372 // "uzcr"

// WorkerCapacitySampleLockClass is the class half of the two-int advisory lock
// (WorkerCapacitySampleLockClass, 0) that makes the sweeper pass worker_capacity_samples
// (issue #4693) single-flight across API replicas: a replica that cannot take it skips the tick.
//
// SESSION-scoped, like CheckpointRetentionLockClass: taken with pg_try_advisory_lock on one
// hijacked pool connection (OpenWorkerCapacitySampleSession) that the pass keeps for its whole
// run, so the lock ends with that connection. Unlock is proven (pg_advisory_unlock must return
// true) only on an idle session, and the connection is closed either way, never returned to the
// pool. The objid is fixed at 0: one lock for the whole pass. Two-int space, disjoint from every
// other class here; TestProductTokenMintLockClassMatchesSQL's source enumeration covers it.
const WorkerCapacitySampleLockClass int32 = 0x757A7763 // "uzwc"

// AnalyticsPrecomputeLockClass is the class half of the two-int advisory lock
// (AnalyticsPrecomputeLockClass, 0) that makes the background build of the stored analytics
// documents (issue #4771) single-flight across API replicas: a replica that cannot take it skips
// the tick.
//
// SESSION-scoped and try-only, like WorkerCapacitySampleLockClass: taken with
// pg_try_advisory_lock on one hijacked pool connection (OpenAnalyticsPrecomputeSession) that the
// build keeps for its whole run, so the lock ends with that connection. Unlock is proven
// (pg_advisory_unlock must return true) only on an idle session, and the connection is closed
// either way, never returned to a pool. The objid is fixed at 0: one lock for the whole build.
// Two-int space, disjoint from every other class here; TestProductTokenMintLockClassMatchesSQL's
// source enumeration covers it.
const AnalyticsPrecomputeLockClass int32 = 0x757A6170 // "uzap"

// HistoryRetentionLockClass is the class half of the two-int advisory lock
// (HistoryRetentionLockClass, 0) that makes the sweeper pass history_retention (issue #4695)
// single-flight across API replicas: a replica that cannot take it skips the tick.
//
// SESSION-scoped, like WorkerCapacitySampleLockClass: taken with pg_try_advisory_lock on one
// hijacked pool connection (OpenHistoryRetentionSession) that the pass keeps for its whole run,
// so the lock ends with that connection. Unlock is proven (pg_advisory_unlock must return true)
// only on an idle session, and the connection is closed either way, never returned to the pool.
// The objid is fixed at 0: one lock for the whole pass. Two-int space, disjoint from every other
// class here; TestProductTokenMintLockClassMatchesSQL's source enumeration covers it.
const HistoryRetentionLockClass int32 = 0x757A6872 // "uzhr"

// StoredFilesLockClass is the class half of the two-int advisory lock pair that serializes
// admission to the stored-file quotas (PRD #1909 D4): job files and recovery-archive uploads both
// take it, through LockStoredFiles (storedfiles.go), before summing the retained bytes and
// reserving their own. It is taken as TWO keys in a fixed order, always: first
// (StoredFilesLockClass, objid derived from the owner), then (StoredFilesLockClass, the fixed
// shared-budget objid). Every path uses that one order, so two admissions can never deadlock, and
// the second key makes the instance and shared-budget checks exact across owners.
//
// It exists for the reason HostedProvisionLockClass records: under READ COMMITTED two concurrent
// admissions each sum against their own snapshot and both pass a check that only one fits. The
// lock is a mutex, so the second admission's sums run only after the first commits and see its
// reservation. An owner objid that collides with another owner's, or with the shared key, only
// serializes two unrelated admissions for a moment (the same transaction re-taking a key it holds
// is a no-op): a contention non-event, never a correctness one. XACT-scoped: released on commit
// or rollback. The two-int space is disjoint from RegistrationLockKey's one-bigint space, and
// TestProductTokenMintLockClassMatchesSQL enumerates this constant with every other *LockClass and
// fails on any collision.
const StoredFilesLockClass int32 = 0x757A7366 // "uzsf"

// RunUsageLockClass is the class half of the two-int advisory lock that serializes every writer
// of ONE run's estimated-usage-tail rows (issue #2014, ADR-2014 D11): the /usage route's
// transaction and the incremental fold's leg upsert. Taken in SQL by LockRunUsage
// (queries/run_usage_tail.sql), which carries this value as the literal 1970959731 with the objid
// derived there from the run id; TestRunUsageLockClassMatchesSQL fails if the two disagree and
// TestProductTokenMintLockClassMatchesSQL's source enumeration fails on any collision with another
// *LockClass. It is the FIRST statement of both transactions that take it, before any usage row
// write, and neither takes it while holding a row lock a peer could wait on in the other order, so
// the two paths cannot deadlock. The route's transaction then takes the runs row FOR SHARE (its
// fence recheck) while holding this lock; nothing holding a runs row lock takes this lock, so
// that adds no cycle. XACT-scoped. An objid collision only serializes two unrelated
// runs' usage writes for a moment.
const RunUsageLockClass int32 = 0x757A7573 // "uzus"

// CodexCatalogLockClass is the class half of the two-int advisory lock that serializes every
// writer of ONE user's codex_catalog_defaults rows (issue #3251): the report's upsert and its
// prune to at most 32 rows and 30 days run under it, so each prune sees every previously
// committed row and the bound holds under concurrent reports. Taken in SQL by
// LockCodexCatalogDefaults (queries/codex_catalog_defaults.sql), which carries this value as the
// literal 1970955108 with the objid derived there from the user id;
// TestCodexCatalogLockClassMatchesSQL fails if the two disagree and
// TestProductTokenMintLockClassMatchesSQL's source enumeration fails on any collision with another
// *LockClass. Lock order: the shared secret mutation lock first, then this lock, then the run row
// (RecordCodexCatalogDefault); nothing holding a run row lock takes it. XACT-scoped. An objid
// collision only serializes two unrelated users' reports for a moment.
const CodexCatalogLockClass int32 = 0x757A6364 // "uzcd"

// JudgeTargetLockClass is the class half of the two-int advisory lock that serializes judge
// creation against the judge-skip writer for ONE target run (issue #3257). Taken in SQL by
// LockRunForJudge (queries/judge.sql), which carries this value as the literal 1970956916 with
// the objid derived there from the target run id; TestJudgeTargetLockClassMatchesSQL fails if the
// two disagree and TestProductTokenMintLockClassMatchesSQL's source enumeration fails on any
// collision with another *LockClass. It is an advisory lock, not a row lock, precisely so it never
// conflicts with the runs_codex_secret_fk cascade a credential delete runs against the target row.
// XACT-scoped: released on commit or rollback. An objid collision only serializes two unrelated
// targets' judge creations for a moment.
const JudgeTargetLockClass int32 = 0x757A6A74 // "uzjt"

// Migrate runs all pending goose migrations against the database at dsn. It
// retries the initial connection so the API can start slightly ahead of
// Postgres becoming ready.
func Migrate(ctx context.Context, dsn string) error {
	db, err := openForMigrate(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

// MigrateTo runs the embedded goose migrations up to and including version,
// where version is the numeric migration filename prefix with leading zeros
// stripped (e.g. 00093 -> 93). Like Migrate, it retries the initial connection.
//
// It exists so a test can stand a database at a chosen version and observe what
// a data migration's one-shot backfill actually did — a blind spot every data
// migration shares (issue #187).
func MigrateTo(ctx context.Context, dsn string, version int64) error {
	db, err := openForMigrate(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if err := goose.UpToContext(ctx, db, "migrations", version); err != nil {
		return fmt.Errorf("run migrations to %d: %w", version, err)
	}
	return nil
}

// MigrateDownTo rolls the embedded goose migrations DOWN to version, the sibling of
// MigrateTo (version is the numeric filename prefix with leading zeros stripped). It
// runs each intervening migration's Down block in reverse order, stopping once the
// database is at version.
//
// It exists so a test can apply a migration's Up, then its Down, and observe what the
// Down block actually did — the rollback-projection blind spot a data migration shares
// with its backfill (issue #187, PRD #1551 M1). ONLY tests call it; production rolls
// forward via Migrate.
func MigrateDownTo(ctx context.Context, dsn string, version int64) error {
	db, err := openForMigrate(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if err := goose.DownToContext(ctx, db, "migrations", version); err != nil {
		return fmt.Errorf("run migrations down to %d: %w", version, err)
	}
	return nil
}

// migrateConnConfig parses dsn for the migration connection through parsePoolConfig, the
// parser OpenPool uses: it validates the pgxpool-only settings (pool_max_conns,
// pool_min_idle_conns etc.) and strips them, so they are never sent to Postgres as runtime
// parameters, which the server rejects.
func migrateConnConfig(dsn string) (*pgx.ConnConfig, error) {
	cfg, err := parsePoolConfig(dsn)
	if err != nil {
		return nil, err
	}
	return cfg.ConnConfig, nil
}

// RegisterMigrationDSN turns an operator connection string (DATABASE_URL) into one Migrate
// can use: it parses dsn with migrateConnConfig (rejecting an invalid pool setting, stripping
// the valid ones) and registers the result with the pgx database/sql driver. Migrate's own
// sql.Open would otherwise keep pool_max_conns and friends as runtime parameters, which
// Postgres rejects. The returned name is valid until release is called.
func RegisterMigrationDSN(dsn string) (name string, release func(), err error) {
	cc, err := migrateConnConfig(dsn)
	if err != nil {
		return "", nil, fmt.Errorf("parse database url: %w", err)
	}
	name = stdlib.RegisterConnConfig(cc)
	return name, func() { stdlib.UnregisterConnConfig(name) }, nil
}

// openForMigrate opens the sql.DB at dsn, waits for it to become reachable, and
// prepares goose (base FS + dialect). The caller owns the returned db and must
// Close it.
func openForMigrate(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sql db: %w", err)
	}

	if err := waitForDB(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	goose.SetBaseFS(migrationFS)
	if err := goose.SetDialect("postgres"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set goose dialect: %w", err)
	}
	return db, nil
}

// SchemaVersionStatus reports the applied goose migration version against the
// embedded migration head, for the admin-health `db` check (PRD #1484 M1).
//
//   - applied is max(version_id) over the rows goose marks is_applied in
//     goose_db_version. A freshly-migrated database returns the head; a database that
//     an older api migrated (so a newer binary's embedded head is ahead) returns the
//     lower number.
//   - head is the largest numeric filename prefix under the embedded migrations/ FS —
//     the version this binary WOULD migrate to. It is computed from the same embed.FS
//     goose runs, so the two can never be read from different sources.
//   - atHead is applied == head.
//
// It reads through the caller's *pgxpool.Pool rather than opening its own sql.DB, so
// the health check reuses the live pool instead of paying a connect per evaluation. A
// missing goose_db_version table (a database that has never been migrated) is a real
// error, not a silent zero: the check must not read "no migrations applied" as healthy.
func SchemaVersionStatus(ctx context.Context, pool *pgxpool.Pool) (applied int64, head int64, atHead bool, err error) {
	head, err = embeddedMigrationHead()
	if err != nil {
		return 0, 0, false, err
	}
	// max(version_id) is NULL only on an empty goose_db_version, which goose never
	// leaves (it seeds version 0); scan into a nullable to fail loud rather than panic
	// if it ever is.
	var appliedRow sql.NullInt64
	if err := pool.QueryRow(ctx,
		`SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&appliedRow); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, head, false, errors.New("goose_db_version has no applied rows")
		}
		return 0, head, false, fmt.Errorf("read applied migration version: %w", err)
	}
	if !appliedRow.Valid {
		return 0, head, false, errors.New("goose_db_version has no applied rows")
	}
	applied = appliedRow.Int64
	return applied, head, applied == head, nil
}

// embeddedMigrationHead is the largest numeric filename prefix under migrations/, e.g.
// 00192_worker_disk_pressure_streak.sql -> 192. It globs the same embed.FS goose runs
// so "the head this binary knows" is derived, never hardcoded.
func embeddedMigrationHead() (int64, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return 0, fmt.Errorf("read embedded migrations: %w", err)
	}
	var head int64
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		prefix, _, found := strings.Cut(name, "_")
		if !found {
			continue
		}
		n, perr := strconv.ParseInt(prefix, 10, 64)
		if perr != nil {
			continue
		}
		if n > head {
			head = n
		}
	}
	if head == 0 {
		return 0, errors.New("no numbered migrations embedded")
	}
	return head, nil
}

func waitForDB(ctx context.Context, db *sql.DB) error {
	const maxAttempts = 30
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		lastErr = db.PingContext(pingCtx)
		cancel()
		if lastErr == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("database not reachable after %d attempts: %w", maxAttempts, lastErr)
}
