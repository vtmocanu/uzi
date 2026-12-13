package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// PRD #4324: a shared definition has a NULL owner, so "who may see this provider row" is a SQL
// predicate each query carries, and a query that kept only the owner arm silently hides shared
// definitions from recipients (or, the other way round, a shared-admin query that lost its scope
// would touch personal rows). This is a non-DB pin over queries/model_providers.sql: every named
// query is classified into exactly one class, and each class has a text rule it must satisfy. A new
// or renamed query that is not in the table fails, so adding a query forces a visibility decision.

type visClass int

const (
	classOwner    visClass = iota // owner-only: the predicate stays the owner arm, never widened
	classVIS                      // recipient read: own definition OR shared per-user-key definition
	classShared                   // shared-admin: scoped to NULL owner and either credential mode
	classIdentity                 // keyed by identity (row ids, key ids), no ownership predicate of its own
	// classOperatorCustody is an organization key's custody or Test evidence statement (PRD #4540): it
	// names model_provider_operator_keys or its evidence table, or reads an organization-funded
	// definition. It has its own text rules, and only the three statements flagged ciphertext may name
	// the sealed key. A statement that names a custody table in any other class is refused (see
	// custodyTableMarker), except the two admin reads in adminCustodyJoinReaders.
	classOperatorCustody
	// classOperatorGrant is a recipient-grant statement (PRD #4540 M2): it names model_provider_grants,
	// is scoped by the definition id its handler has already locked, and is pinned to the admin grant
	// handler. Only these statements (and the count subquery of the admin list and get) may name the
	// grants table (grantsTableMarker, rule (e) of R5).
	classOperatorGrant
)

type visEntry struct {
	class visClass
	// must replaces the class's default text rule when the statement is not a plain WHERE (an INSERT
	// or an advisory lock): every substring must appear in the normalized, comment-free statement.
	must []string
	// mustNot lists substrings that may not appear in the normalized, comment-free statement: it pins an
	// identity-only lock to NO ownership, mode or grant term (LockSelectedProviderForFreeze, PRD #5028 M2).
	mustNot []string
	// caller records the authorized caller of a shared-admin query: reviewed here. The files that
	// actually call it are computed and pinned by callers (TestIdentityQueryCallersArePinned).
	caller string
	// exact is the statement's full normalized, comment-free text (statementsOf). Every classVIS,
	// classShared and classOperatorCustody entry carries it (exactSQL): a fragment rule cannot see a
	// widening that keeps the fragment, so any edit to the statement must be an edit here too.
	exact string
	// ciphertext marks the only statements that may name the sealed organization key: its insert, its
	// replace and the Test sink.
	ciphertext bool
	// id is the one caller-id expression a recipient-read (classVIS) query may compare the owner
	// column to; any other expression (a self-comparison included) is a violation.
	id string
	// codexFrom, when set, marks where the statement's Codex part begins. Each engine part (before and
	// from the marker) is checked separately: it must carry the exact owner-or-shared predicate with
	// the caller's id (the grant-aware one when grantAware is set), every claudeMust / codexMust
	// substring (its engine guard), and no OR attached to the owner arm beyond that predicate.
	codexFrom  string
	claudeMust []string
	codexMust  []string
	// callers pins, for an identity-only, shared-admin or organization-key custody query, the exact set
	// of production files (relative to api/internal) that call it; an empty set means no production
	// caller. An identity query has no ownership predicate of its own, so its authority is the caller's
	// prior visibility check; a shared-admin or custody statement's authority is the admin route. Either
	// way a new caller must be reviewed here.
	callers []string
	// grantAware marks a recipient statement that carries the R5 (a) grant-aware predicate
	// (grantAwarePredicate with its id): the whole statement for a plain entry, and each engine part (Claude
	// and Codex alike, PRD #5028 M2) when codexFrom is set. Its callers are pinned (callers) and it may name
	// the grants table only through that predicate.
	grantAware bool
	// operatorCustodyReader marks the selected-source resolver, the one recipient statement that joins the
	// custody row for its identity, revision and enablement (R5 (c)); it may never name the ciphertext, the
	// setter or the Test evidence.
	operatorCustodyReader bool
}

const (
	nilScopeSQL = `'00000000-0000-0000-0000-000000000000'::uuid`
	adminCreate = "admin create (cookie + CSRF)"
	adminEdit   = "admin edit (cookie + CSRF)"
	adminDelete = "admin delete (cookie + CSRF)"
	adminRead   = "admin list/get (cookie, or the admin-read token)"
	adminKey    = "admin key write or Test (cookie + CSRF)"
	adminGrant  = "admin grant write or read (cookie + CSRF; the read is admin-read)"
	// claimDecision is the authority of the claim statements of an organization-funded binding: the run's
	// own frozen binding, judged by the claim's preliminary decision (no lock) and the finisher's final
	// decision (under the exact-claim run lock and the definition-row fence), and by the promoter's operator
	// arm for a destination hold (identity, grant, destination; never the sealed key).
	claimDecision = "claim and promoter decisions (the run's frozen binding; the final decision under the run lock and the definition fence)"

	// The production files that may call a shared-admin or custody statement (PRD #4540 M2): the admin
	// definition routes, the organization key routes and the admin Test.
	handlerAdmin = "handler/providers_admin.go"
	handlerKey   = "handler/providers_admin_key.go"
	handlerProbe = "handler/providers_admin_probe.go"
	// handlerGrants is the admin grant writers and the paged grant reader (PRD #4540 M2).
	handlerGrants = "handler/providers_admin_grants.go"
	// claimFile is the one production file of the claim decisions (PRD #4540 M2 R5 (c), (d), (e)): the
	// operator identity twins, the definition lock, the custody reads, the sealed-key sink and the grant check.
	claimFile = "workersvc/provider_claim.go"
	// inheritFile is the inherited creation's operator arm (PRD #4540 M2 R6, D19): the definition-row FOR SHARE
	// twin, then the same identity, custody and grant statements the claim reads, in one creation transaction.
	inheritFile = "workersvc/provider_source.go"
	// evalTrialClaimFile is the eval trial claim's definition check (issue #4900): under the finisher's run lock
	// checkEvalProviderClaim takes the organization-funded definition FOR SHARE NOWAIT and then reads the
	// owner's grant; that check reads no key material. evalOperatorReaderCallOrderPins pins the order.
	evalTrialClaimFile = "workersvc/eval_trial_claim.go"
	// evalFreezeFile is the eval candidate freeze and trial admission re-check (issue #4900): the explicit-id
	// freeze (freezeOperatorCandidate) and the admission check (validateFrozenOperatorCredential) take the
	// organization-funded definition FOR SHARE and then read grant, custody identity and revision; the selected-source
	// freeze takes LockSelectedProviderForFreeze and re-reads the source. evalOperatorReaderCallOrderPins pins all
	// three orders.
	evalFreezeFile = "evalsvc/credential.go"
	// evalGradeFreezeFile is the grade reviewer freeze (issue #4900): once the candidate freeze has taken the
	// organization-funded definition FOR SHARE (held to commit), freezeReviewer reads the frozen revision for the
	// destination it pins.
	evalGradeFreezeFile = "evalsvc/grading.go"
	// evalGradeInputFile is the grade input read's provider recheck (issue #4900): under the exact grade claim,
	// recheckOperatorGradeProviderInput takes the organization-funded definition FOR SHARE NOWAIT and the frozen
	// revision FOR KEY SHARE NOWAIT, and only then reads the custody identity and the owner's grant.
	// evalOperatorReaderCallOrderPins pins the order.
	evalGradeInputFile = "evalsvc/grade_result.go"

	// sharedBothModes is the credential-mode predicate of every admin statement: a shared definition is
	// per-user-key or organization-funded, and the admin catalogue, cap and edits cover both.
	sharedBothModes = "credential_mode IN ('per_user_key', 'operator_key')"
	// custodyKeyRevNextval is the only value a custody row's key_rev is ever assigned.
	custodyKeyRevNextval = "key_rev = nextval('model_provider_operator_key_rev_seq')"
	// operatorScopeSQL is the scope of every statement that reads an organization-funded definition.
	operatorScopeSQL = "p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'"
	// grantsTableMarker is the grants table's name: only classOperatorGrant statements and the count
	// subquery of the admin list and get may name it.
	grantsTableMarker = "model_provider_grants"
	// grantCountSubquery is the one place the admin list and get name the grants table: a count, never a
	// user id.
	grantCountSubquery = "(SELECT count(*) FROM model_provider_grants g WHERE g.provider_id = p.id)::bigint AS named_grant_count"
)

// operatorRevisionTwinRead is the common text of the two operator revision twins up to their lock clause: the
// frozen revision by identity, scoped to an organization-funded definition, with no grant term.
const operatorRevisionTwinRead = "SELECT r.provider_id, r.revision, r.protocol, r.base_url, r.auth_style, r.model_map, p.engine FROM model_provider_revisions r " +
	"JOIN model_providers p ON p.id = r.provider_id WHERE r.provider_id = @provider_id AND r.revision = @revision " +
	"AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'"

// operatorClaimGrantRead is the claim's one-statement grant check (R5 (e), R9): all-users OR a named grant for
// the run's owner, evaluated together so no split read can pair a stale flag with a fresh list.
const operatorClaimGrantRead = "(p.operator_all_users OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid))::boolean AS granted " +
	"FROM model_providers p WHERE p.id = @provider_id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key';"

// grantAwarePredicate is the exact R5 (a) visibility predicate of a grant-aware recipient statement, with
// id the one caller-id expression of that statement: the per-user-key predicate, OR an organization-funded
// definition the caller is granted (all-users, or an exact named grant for that same id). It carries no
// engine term (PRD #5028 M2 lifted the Claude-only one): the statement's own engine guard decides the
// engine. It is a literal so a widening, a dropped grant term or a grant compared to another id cannot pass.
func grantAwarePredicate(e visEntry) string {
	id := e.id
	return "(p.owner_user_id = " + id + " OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key') OR " +
		"(p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users OR " +
		"EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = " + id + "))))"
}

// recipientCustodyJoinReaders are the two recipient readers that join the custody row for its STATUS only
// (R5 (b)); adminProjectionLeaks pins their projection.
var recipientCustodyJoinReaders = []string{"ListVisibleProviders", "GetVisibleProviderForUse"}

// bothSelectionArms pins that a shared definition's selection count covers both engines' nil-scope
// selections; dropping either arm would let a delete pass over a selected definition's users.
var bothSelectionArms = []string{
	"claude_provider_scope_id = " + nilScopeSQL,
	"codex_provider_scope_id = " + nilScopeSQL,
}

// adminCountMust is bothSelectionArms plus the shared scope the admin reads select on, in both modes.
var adminCountMust = append([]string{"p.owner_user_id IS NULL AND p." + sharedBothModes}, bothSelectionArms...)

// adminCustodyJoinReaders are the only statements outside classOperatorCustody that may name a custody
// table: the admin list and get join the key and its evidence for their projection, which
// adminProjectionLeaks pins and the classShared rule keeps free of ciphertext.
var adminCustodyJoinReaders = []string{"ListSharedModelProvidersAdmin", "GetSharedModelProviderAdmin"}

// grantsCountReaders are the only statements outside classOperatorGrant that may name the grants table,
// and only through grantCountSubquery. They are the same two admin reads.
var grantsCountReaders = adminCustodyJoinReaders

// visibilityTable is the classification. Keep it sorted by class, then name.
var visibilityTable = map[string]visEntry{
	// owner-only
	"CountModelProvidersForOwner":    {class: classOwner},
	"BumpModelProviderRevision":      {class: classOwner},
	"PruneModelProviderRevisions":    {class: classOwner},
	"RenameModelProvider":            {class: classOwner},
	"RetireModelProvider":            {class: classOwner},
	"DeleteModelProvider":            {class: classOwner},
	"ListModelProvidersForOwner":     {class: classOwner},
	"GetModelProviderForOwner":       {class: classOwner},
	"UpsertModelProviderProbeResult": {class: classOwner},
	"InsertModelProvider": {class: classOwner, must: []string{
		"VALUES (@owner_user_id::uuid, @name, @engine, 1, @owner_user_id::uuid)"}},
	"LockModelProviderOwner": {class: classOwner, must: []string{"hashtext(sqlc.arg(owner_user_id)::uuid::text)"}},

	// recipient reads and the recipient write path: the exact visibility predicate. Their text is the
	// text at the base of PRD #4540 M1 (exactSQL): an organization-funded definition is invisible here.
	"GetProviderKeyForUpdate": {class: classVIS, id: "k.user_id", exact: exactSQL["GetProviderKeyForUpdate"]},
	"InsertProviderKeySecret": {class: classVIS, id: "@user_id::uuid", exact: exactSQL["InsertProviderKeySecret"]},
	// The selected-source resolver (R5 (c), D15): each engine part carries the grant-aware predicate and joins
	// the custody row for identity and enablement; a denied operator selection NULLs every column through the
	// join (not_granted). The Codex part joined the organization-funded term in PRD #5028 M2.
	"GetUserProviderSource": {class: classVIS, id: "u.id", codexFrom: " UNION ALL ", exact: exactSQL["GetUserProviderSource"],
		claudeMust: []string{"p.engine = @engine", "@engine::text = 'claude'", "p.scope_owner_id = u.claude_provider_scope_id", "d.scope_owner_id = u.claude_provider_scope_id", "d.engine = @engine"},
		codexMust:  []string{"p.engine = @engine", "@engine::text = 'codex'", "p.scope_owner_id = u.codex_provider_scope_id", "d.scope_owner_id = u.codex_provider_scope_id", "d.engine = @engine"},
		grantAware: true, operatorCustodyReader: true,
		callers: []string{evalFreezeFile, "workersvc/credential_override.go", "workersvc/provider_source.go"}},
	"SetUserProviderSource": {class: classVIS, id: "u.id", codexFrom: "(@engine::text = 'codex' AND EXISTS", exact: exactSQL["SetUserProviderSource"],
		claudeMust: []string{"p.engine = 'claude'"},
		codexMust:  []string{"p.engine = 'codex'"},
		grantAware: true, callers: []string{"handler/providers_source.go"}},
	"LockModelProviderForShare":                    {class: classVIS, id: "@owner_user_id::uuid", exact: exactSQL["LockModelProviderForShare"], callers: []string{evalFreezeFile, "handler/providers.go", "workersvc/issue_provider.go"}},
	"GetModelProviderRevisionForOwner":             {class: classVIS, id: "@owner_user_id::uuid", exact: exactSQL["GetModelProviderRevisionForOwner"]},
	"LockProviderBindingRevisionForKeyShareNowait": {class: classVIS, id: "@owner_user_id::uuid", exact: exactSQL["LockProviderBindingRevisionForKeyShareNowait"]},
	"ListRunProviderNames": {class: classVIS, id: "r.user_id", exact: exactSQL["ListRunProviderNames"],
		grantAware: true, callers: []string{"workersvc/run_provider_names.go"}},
	"ListScheduleProviderNames": {class: classVIS, id: "@user_id::uuid", exact: exactSQL["ListScheduleProviderNames"],
		callers: []string{"handler/schedules_dto.go"}},
	"ListVisibleProviders": {class: classVIS, id: "@user_id::uuid", exact: exactSQL["ListVisibleProviders"],
		grantAware: true, callers: []string{"handler/providers.go", "workersvc/issue_provider.go", "workersvc/issue_provider_preview.go"}},
	// evalsvc/credential.go (eval candidate freeze) reads a per-user-key or owned definition through this
	// grant-aware read after LockModelProviderForShare, which admits no operator_key definition. For an explicit
	// organization-funded id (freezeOperatorCandidate) it is the gate that runs BEFORE the definition lock: a caller who is not
	// granted (or no longer) gets no row and is refused as an unknown definition without waiting behind an
	// administrator's in-flight edit. The freeze takes nothing else from that row; every fact it keeps is read
	// after the definition lock.
	"GetVisibleProviderForUse": {class: classVIS, id: "@user_id::uuid", exact: exactSQL["GetVisibleProviderForUse"],
		grantAware: true, callers: []string{evalFreezeFile, "handler/providers.go", "handler/providers_probe.go", "handler/providers_source.go", "workersvc/issue_provider.go"}},
	// The select lock (R6): FOR SHARE, the same predicate; the grant and usability are re-read by a separate
	// statement after it (a locking statement's own predicate sees its pre-wait snapshot).
	"LockProviderForSelect": {class: classVIS, id: "@user_id::uuid", exact: exactSQL["LockProviderForSelect"],
		must: []string{"FOR SHARE OF p"}, grantAware: true, callers: []string{"handler/providers_source.go"}},
	"LockVisibleProviderForKeyMutation": {class: classVIS, id: "@user_id::uuid", exact: exactSQL["LockVisibleProviderForKeyMutation"]},
	"LockVisibleProviderForEvidence":    {class: classVIS, id: "@user_id::uuid", exact: exactSQL["LockVisibleProviderForEvidence"]},

	// shared-admin: NULL owner and either credential mode, with the authorized caller and the exact set
	// of production files that call it (all in the admin handler, which is where the route's cookie +
	// CSRF check lives; PRD #4540 M2 adds the key and Test files).
	"LockSharedModelProviderCatalogue": {class: classShared, caller: adminCreate, exact: exactSQL["LockSharedModelProviderCatalogue"],
		must: []string{"hashtext('00000000-0000-0000-0000-000000000000')"}, callers: []string{"handler/providers_admin.go"}},
	"CountSharedModelProviders": {class: classShared, caller: adminCreate, exact: exactSQL["CountSharedModelProviders"],
		callers: []string{"handler/providers_admin.go"}},
	"InsertSharedModelProvider": {class: classShared, caller: adminCreate, exact: exactSQL["InsertSharedModelProvider"], must: []string{
		"VALUES (NULL, @name, @engine, 1, 'per_user_key', " + nilScopeSQL + ")"}, callers: []string{"handler/providers_admin.go"}},
	"InsertSharedOperatorModelProvider": {class: classShared, caller: adminCreate, exact: exactSQL["InsertSharedOperatorModelProvider"], must: []string{
		"VALUES (NULL, @name, @engine, 1, 'operator_key', " + nilScopeSQL + ")"}, callers: []string{handlerAdmin}},
	// The edit lock is the first statement of every definition write: the edit, retire and key routes.
	"LockSharedModelProviderForEdit":    {class: classShared, caller: adminEdit, exact: exactSQL["LockSharedModelProviderForEdit"], callers: []string{handlerAdmin, handlerKey, handlerGrants}},
	"BumpSharedModelProviderRevision":   {class: classShared, caller: adminEdit, exact: exactSQL["BumpSharedModelProviderRevision"], callers: []string{"handler/providers_admin.go"}},
	"RenameSharedModelProvider":         {class: classShared, caller: adminEdit, exact: exactSQL["RenameSharedModelProvider"], callers: []string{"handler/providers_admin.go"}},
	"RetireSharedModelProvider":         {class: classShared, caller: adminEdit, exact: exactSQL["RetireSharedModelProvider"], callers: []string{"handler/providers_admin.go"}},
	"PruneSharedModelProviderRevisions": {class: classShared, caller: adminEdit, exact: exactSQL["PruneSharedModelProviderRevisions"], callers: []string{"handler/providers_admin.go"}},
	"LockSharedModelProviderForDelete":  {class: classShared, caller: adminDelete, exact: exactSQL["LockSharedModelProviderForDelete"], callers: []string{"handler/providers_admin.go"}},
	"DeleteSharedModelProvider":         {class: classShared, caller: adminDelete, exact: exactSQL["DeleteSharedModelProvider"], callers: []string{"handler/providers_admin.go"}},
	"DeleteSharedProviderKeys": {class: classShared, caller: adminDelete, exact: exactSQL["DeleteSharedProviderKeys"],
		must: []string{"provider_scope_id = " + nilScopeSQL}, callers: []string{"handler/providers_admin.go"}},
	"CountSharedProviderSelections": {class: classShared, caller: adminDelete, exact: exactSQL["CountSharedProviderSelections"],
		must: bothSelectionArms, callers: []string{"handler/providers_admin.go"}},
	"ListSharedModelProvidersAdmin": {class: classShared, caller: adminRead, exact: exactSQL["ListSharedModelProvidersAdmin"],
		must: adminCountMust, callers: []string{"handler/providers_admin.go"}},
	// The read-back of every definition write: the admin routes and the key routes return the admin view.
	// The admin Test answers from its own probe result and does not read it back.
	"GetSharedModelProviderAdmin": {class: classShared, caller: adminRead, exact: exactSQL["GetSharedModelProviderAdmin"],
		must: adminCountMust, callers: []string{handlerAdmin, handlerKey, handlerGrants}},
	// The all-users switch: an organization-funded shared definition only (the CHECK is the backstop).
	"SetOperatorAllUsers": {class: classShared, caller: adminGrant, exact: exactSQL["SetOperatorAllUsers"],
		must: []string{"owner_user_id IS NULL AND credential_mode = 'operator_key'"}, callers: []string{handlerGrants}},

	// recipient grants (PRD #4540 M2). Each is scoped by the definition id the handler locked first
	// (LockSharedModelProviderForEdit, pinned by grantCallOrderPins), and only these statements and the
	// admin list/get count subquery name the grants table.
	"CountModelProviderGrants": {class: classOperatorGrant, caller: adminGrant, exact: exactSQL["CountModelProviderGrants"],
		must: []string{"WHERE provider_id = @provider_id"}, callers: []string{handlerGrants}},
	"HasModelProviderGrant": {class: classOperatorGrant, caller: adminGrant, exact: exactSQL["HasModelProviderGrant"],
		must: []string{"WHERE provider_id = @provider_id AND user_id = @user_id"}, callers: []string{handlerGrants}},
	"InsertModelProviderGrant": {class: classOperatorGrant, caller: adminGrant, exact: exactSQL["InsertModelProviderGrant"],
		must: []string{"VALUES (@provider_id, @user_id) ON CONFLICT DO NOTHING"}, callers: []string{handlerGrants}},
	"DeleteModelProviderGrant": {class: classOperatorGrant, caller: adminGrant, exact: exactSQL["DeleteModelProviderGrant"],
		must: []string{"WHERE provider_id = @provider_id AND user_id = @user_id"}, callers: []string{handlerGrants}},
	"DeleteAllModelProviderGrants": {class: classOperatorGrant, caller: adminGrant, exact: exactSQL["DeleteAllModelProviderGrants"],
		must: []string{"WHERE provider_id = @provider_id"}, callers: []string{handlerGrants}},
	"ListModelProviderGrantsPage": {class: classOperatorGrant, caller: adminGrant, exact: exactSQL["ListModelProviderGrantsPage"],
		must: []string{"WHERE provider_id = @provider_id AND user_id > @after_user_id::uuid ORDER BY user_id"}, callers: []string{handlerGrants}},

	// organization key custody and the admin Test evidence (PRD #4540). The key routes (handlerKey) write
	// custody, the admin Test (handlerProbe) reads the sink and records evidence, and the admin delete
	// (handlerAdmin) takes the ciphertext-free custody lock. Each must name the operator scope or its own
	// key identity.
	"LockOperatorProviderKeyForWrite": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["LockOperatorProviderKeyForWrite"],
		must: []string{"WHERE provider_id = @provider_id FOR UPDATE"}, callers: []string{handlerKey, handlerAdmin}},
	"InsertOperatorProviderKey": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["InsertOperatorProviderKey"], ciphertext: true,
		must: []string{"INSERT INTO model_provider_operator_keys (provider_id, ciphertext, set_by)"}, callers: []string{handlerKey}},
	"ReplaceOperatorProviderKey": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["ReplaceOperatorProviderKey"], ciphertext: true,
		must: []string{"WHERE provider_id = @provider_id"}, callers: []string{handlerKey}},
	"DisableOperatorProviderKey": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["DisableOperatorProviderKey"],
		must: []string{"WHERE provider_id = @provider_id AND disabled_at IS NULL"}, callers: []string{handlerKey}},
	"EnableOperatorProviderKey": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["EnableOperatorProviderKey"],
		must: []string{"WHERE provider_id = @provider_id AND disabled_at IS NOT NULL"}, callers: []string{handlerKey}},
	"DeleteOperatorProviderKey": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["DeleteOperatorProviderKey"],
		must: []string{"WHERE provider_id = @provider_id"}, callers: []string{handlerKey}},
	"GetOperatorProviderKeyForTest": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["GetOperatorProviderKeyForTest"], ciphertext: true,
		must: []string{"WHERE id = @id AND provider_id = @provider_id AND key_rev = @key_rev AND disabled_at IS NULL"}, callers: []string{handlerProbe}},
	"GetOperatorProviderForTest": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["GetOperatorProviderForTest"],
		must: []string{operatorScopeSQL}, callers: []string{handlerProbe}},
	"LockOperatorProviderForEvidence": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["LockOperatorProviderForEvidence"],
		must: []string{operatorScopeSQL, "p.retired_at IS NULL", "FOR SHARE OF p"}, callers: []string{handlerProbe}},
	"LockOperatorProviderKeyForEvidence": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["LockOperatorProviderKeyForEvidence"],
		must: []string{"k.id = @key_id", "k.provider_id = @provider_id", "k.key_rev = @key_rev", "k.disabled_at IS NULL", "FOR SHARE"}, callers: []string{handlerProbe}},
	"UpsertOperatorProviderKeyTestResult": {class: classOperatorCustody, caller: adminKey, exact: exactSQL["UpsertOperatorProviderKeyTestResult"],
		must: []string{"ON CONFLICT (provider_id)"}, callers: []string{handlerProbe}},

	// the claim decisions of an organization-funded binding (PRD #4540 M2 R8, R9). The ciphertext-free custody
	// identity read serves the preliminary and the final decision; the sink is the ONE read of the sealed key
	// at claim, pinned to the exact frozen id, provider and key_rev while enabled (rule (d)); the grant check
	// is ONE statement, never two reads (rule (e)).
	"GetOperatorProviderKeyIdentity": {class: classOperatorCustody, caller: claimDecision, exact: exactSQL["GetOperatorProviderKeyIdentity"],
		must: []string{"WHERE provider_id = @provider_id;"}, callers: []string{evalFreezeFile, evalGradeInputFile, claimFile, inheritFile}},
	"GetOperatorProviderKeyForClaim": {class: classOperatorCustody, caller: claimDecision, exact: exactSQL["GetOperatorProviderKeyForClaim"], ciphertext: true,
		must: []string{"WHERE id = @id AND provider_id = @provider_id AND key_rev = @key_rev AND disabled_at IS NULL"}, callers: []string{claimFile}},
	"GetOperatorBindingGrant": {class: classOperatorGrant, caller: claimDecision, exact: exactSQL["GetOperatorBindingGrant"],
		must: []string{operatorClaimGrantRead}, callers: []string{evalFreezeFile, evalGradeInputFile, evalTrialClaimFile, claimFile, inheritFile}},

	// identity-only: keyed by an id the caller already holds under a prior visibility check
	"InsertModelProviderRevision": {class: classIdentity, must: []string{"WHERE p.id = @provider_id"},
		callers: []string{"handler/providers.go", "handler/providers_admin.go"}},
	// workersvc/cross_check_same_model.go (PRD #4574 M2 same-model guard) reads the LEAD run's
	// frozen (model_provider_id, model_provider_revision) stamp, which the server wrote when it froze
	// the lead's binding under the owner-visibility check; the row feeds only the identity comparison.
	// workersvc/eval_settings.go (#5115): FreezeEvalTrialSettings reads only the model_map of the
	// candidate's own server-frozen provider revision, in the transaction that admitted that candidate,
	// to decide whether its built-in effort may be replaced; it returns no secret and no other row.
	// handler/run_lead_config.go (#5115): after GetRun / GetRunForViewer authorized the run (owner or
	// admin), it reads the model_map of that run's own server-frozen revision only to set the boolean
	// provider_effort_off marker per lead phase; no model name, key or other row reaches the response.
	"GetModelProviderRevision": {class: classIdentity, must: []string{"WHERE provider_id = $1 AND revision = $2"},
		callers: []string{"handler/providers.go", "handler/providers_admin.go", "handler/run_lead_config.go", "workersvc/cross_check_same_model.go", "workersvc/eval_settings.go"}},
	"GetProviderBindingKeyByID": {class: classIdentity, must: []string{"WHERE id = $1 AND user_id = $2"},
		callers: []string{"workersvc/provider_claim.go", "workersvc/provider_source.go"}},
	// The grading input reader checks the owner, exact claim and frozen key
	// before locking that same owner-scoped credential.
	"LockProviderBindingKeyForShareNowait": {class: classIdentity, must: []string{"WHERE id = $1 AND user_id = $2"},
		callers: []string{"evalsvc/grade_result.go", "workersvc/provider_claim.go"}},
	// The evidence key lock runs only after LockVisibleProviderForEvidence in the same transaction
	// (TestIdentityQueryCallersArePinned checks that order in the caller).
	"LockProviderKeyForEvidence": {class: classIdentity, must: []string{"k.id = @key_id", "k.provider_id =", "k.user_id =", "k.enablement_rev =", "k.disabled_at IS NULL"},
		callers: []string{"handler/providers_probe.go"}},
	"UpsertProviderKeyTestResult": {class: classIdentity, must: []string{"ON CONFLICT (provider_id, user_id)"},
		callers: []string{"handler/providers_probe.go"}},
	"DeleteProviderKeySecret": {class: classIdentity, must: []string{"WHERE user_id = $1 AND provider_id = $2"},
		callers: []string{"handler/providers.go"}},
	// workersvc/cross_check_gate_reason.go (PRD #4574 M2 attestation) passes lead.UserID, the lead
	// run's own owner, to re-derive the checker lane decision; it reads only the owner's selections.
	// evalsvc/credential.go (#4809) passes the authenticated eval owner to learn which provider that owner has
	// selected for a candidate (and, at admission, that no provider is selected). That id is only a pointer, read
	// with no lock: a per-user-key or owned definition is then locked and read through the visibility-checked
	// GetVisibleProviderForUse, and an organization-funded one is locked by LockSelectedProviderForFreeze and
	// re-read by GetUserProviderSource (freezeSelectedOperatorCandidate), so no fact the freeze keeps comes from
	// this read.
	"GetUserProviderLaneSources": {class: classIdentity, must: []string{"WHERE id = $1"},
		callers: []string{evalFreezeFile, "workersvc/cross_check_gate_reason.go", "workersvc/harness_resolver.go"}},
	"GetUserJudgeLanePolicy": {class: classIdentity, must: []string{"WHERE id = $1"},
		callers: []string{"workersvc/harness_resolver.go"}},
	// The freeze lock (PRD #4540 R6): FOR SHARE on the definition the caller has SELECTED for the frozen engine,
	// by identity (id and scope pair from the users row) with no grant term. It is identity-only for BOTH engines
	// (PRD #5028 M2): no ownership or mode conjunct, because the selection's scope pair already bounds the row
	// (mustNot pins that, and exactSQL pins the whole text). The grant and key facts are re-read
	// by GetUserProviderSource in a separate statement once the lock is held (a locking statement's own
	// predicate sees its pre-wait snapshot); the callers are the run freeze and the eval candidate's
	// selected-source freeze (freezeSelectedOperatorCandidate), each after the per-user secret lock.
	"LockSelectedProviderForFreeze": {class: classIdentity, exact: exactSQL["LockSelectedProviderForFreeze"], must: []string{
		"FOR SHARE OF p", "p.id = CASE @engine::text WHEN 'claude' THEN u.claude_provider_id WHEN 'codex' THEN u.codex_provider_id END",
		"p.scope_owner_id = CASE @engine::text WHEN 'claude' THEN u.claude_provider_scope_id WHEN 'codex' THEN u.codex_provider_scope_id END",
		"WHERE u.id = @user_id::uuid", "JOIN model_providers p ON p.engine = @engine"},
		mustNot: []string{"owner_user_id", "credential_mode", "operator_all_users", "model_provider_grants"},
		callers: []string{evalFreezeFile, "workersvc/provider_source.go"}},
	// The operator-mode identity twins of the two per-user-key revision reads and the final decision's definition
	// fence (PRD #4540 R8, R9): by identity (a NULL owner, the operator mode), no grant term, and the lock
	// strength of the original (FOR KEY SHARE OF r, and NOWAIT for the finisher). The originals keep their own
	// predicate and miss an operator revision.
	"GetOperatorBindingRevision": {class: classIdentity, must: []string{operatorRevisionTwinRead + " FOR KEY SHARE OF r;"},
		callers: []string{evalFreezeFile, evalGradeFreezeFile, claimFile, inheritFile}},
	"LockOperatorBindingRevisionForKeyShareNowait": {class: classIdentity, must: []string{operatorRevisionTwinRead + " FOR KEY SHARE OF r NOWAIT;"},
		callers: []string{evalGradeInputFile, claimFile}},
	"LockOperatorBindingDefinitionForShareNowait": {class: classIdentity, must: []string{
		"SELECT p.id, p.current_revision, p.retired_at FROM model_providers p WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' FOR SHARE OF p NOWAIT;"},
		callers: []string{evalGradeInputFile, evalTrialClaimFile, claimFile}},
	// The inherited creation's definition fence (PRD #4540 R6, D19): the same statement as the finisher's, FOR
	// SHARE and scoped to the operator mode, but WITHOUT NOWAIT (creation holds no run lock, so it waits for an
	// in-flight revoke) and with no grant term.
	"LockOperatorBindingDefinitionForInherit": {class: classIdentity, must: []string{
		"SELECT p.id, p.current_revision, p.retired_at FROM model_providers p WHERE p.id = @id AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' FOR SHARE OF p;"},
		callers: []string{evalFreezeFile, inheritFile}},
	// The grantee's user row, locked after the definition (grantCallOrderPins): no row is 404 user_not_found.
	"LockUserForGrant": {class: classIdentity, must: []string{"FROM users WHERE id = @user_id FOR KEY SHARE"},
		callers: []string{handlerGrants}},
}

var (
	queryNameRE = regexp.MustCompile(`(?m)^-- name: (\w+) :\w+`)
	// The exact visibility predicate with the caller's id expression as the one free part.
	visRE = regexp.MustCompile(`\(p\.owner_user_id = ([^\s()]+) OR \(p\.owner_user_id IS NULL AND p\.credential_mode = 'per_user_key'\)\)`)
	// A predicate on the credential mode (a RETURNING column list is not one).
	// An OR attached to the owner column, either side.
	ownerOrRE            = regexp.MustCompile(`owner_user_id\s*=\s*\S+\s+OR\b|\bOR\s+(?:\w+\.)?owner_user_id\b`)
	credentialModeTestRE = regexp.MustCompile(`credential_mode\s*(?:=|<>|IN\b|IS\b)`)
	// A shared-admin scope: NULL owner and either the per-user-key mode alone (the creates of that mode)
	// or both modes (every admin statement), with or without the alias. The statements without an alias
	// (the count, bump, rename, retire and delete) pin their own predicate by exact text.
	sharedScopeRE = regexp.MustCompile(`owner_user_id IS NULL AND (?:p\.)?credential_mode (?:= 'per_user_key'|IN \('per_user_key', 'operator_key'\))`)
)

// statementsOf splits a query file into name -> normalized, comment-free statement text.
func statementsOf(sqlText string) map[string]string {
	out := map[string]string{}
	locs := queryNameRE.FindAllStringSubmatchIndex(sqlText, -1)
	for i, loc := range locs {
		end := len(sqlText)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		body := sqlText[loc[1]:end]
		body = sqlLineComment.ReplaceAllString(body, "")
		out[sqlText[loc[2]:loc[3]]] = strings.Join(strings.Fields(body), " ")
	}
	return out
}

// visibilityViolations classifies every statement of sqlText against table and returns one
// description per violation, sorted.
func visibilityViolations(sqlText string, table map[string]visEntry) []string {
	var out []string
	stmts := statementsOf(sqlText)
	for name, stmt := range stmts {
		e, ok := table[name]
		if !ok {
			out = append(out, name+": unclassified; add it to visibilityTable with a visibility decision")
			continue
		}
		for _, m := range e.must {
			if !strings.Contains(stmt, m) {
				out = append(out, name+": lacks required text "+m)
			}
		}
		for _, m := range e.mustNot {
			if strings.Contains(stmt, m) {
				out = append(out, name+": contains forbidden text "+m)
			}
		}
		if e.exact != "" && stmt != e.exact {
			out = append(out, name+": statement text differs from its pinned exact text (a visibility, scope or custody edit must be reviewed in exactSQL)")
		}
		switch e.class {
		case classOwner:
			if strings.Contains(stmt, "owner_user_id IS NULL") {
				out = append(out, name+": owner-only query matches owner_user_id IS NULL (it must not see shared rows)")
			}
			if ownerOrRE.MatchString(stmt) {
				out = append(out, name+": owner-only query attaches an OR to the owner arm")
			}
			if len(e.must) == 0 && !strings.Contains(stmt, "owner_user_id = ") {
				out = append(out, name+": owner-only query lacks the owner arm `owner_user_id = `")
			}
			if credentialModeTestRE.MatchString(stmt) {
				out = append(out, name+": owner-only query tests credential_mode (it must not see shared rows)")
			}
		case classVIS:
			pred := grantAwarePredicate(e)
			if e.grantAware && e.codexFrom == "" {
				// A whole-statement grant-aware reader or lock: the exact R5 (a) predicate, once, with no OR
				// attached to the owner arm beyond it.
				if strings.Count(stmt, pred) != 1 {
					out = append(out, name+": grant-aware recipient query lacks the exact R5 (a) predicate for "+e.id)
				}
				if ownerOrRE.MatchString(strings.Replace(stmt, pred, "", 1)) {
					out = append(out, name+": grant-aware recipient query attaches an OR to the owner arm")
				}
				break
			}
			ms := visRE.FindAllStringSubmatch(stmt, -1)
			if e.grantAware {
				ms = nil // a two-part statement: each part is checked below
			} else if len(ms) == 0 {
				out = append(out, name+": recipient query lacks the exact visibility predicate (own OR shared per-user-key)")
			}
			for _, m := range ms {
				if m[1] != e.id {
					out = append(out, name+": recipient predicate compares the owner to "+m[1]+", want "+e.id)
				}
			}
			if e.codexFrom != "" {
				i := strings.Index(stmt, e.codexFrom)
				if i < 0 {
					out = append(out, name+": engine part marker "+e.codexFrom+" not found")
					break
				}
				for _, arm := range []struct {
					label, part string
					must        []string
				}{{"claude", stmt[:i], e.claudeMust}, {"codex", stmt[i:], e.codexMust}} {
					if e.grantAware {
						// Each engine part carries the grant-aware predicate (PRD #5028 M2 widened the Codex
						// part to the same R5 (a) term as the Claude part).
						if strings.Count(arm.part, pred) != 1 {
							out = append(out, name+": "+arm.label+" part lacks the exact R5 (a) predicate for "+e.id)
						}
						for _, m := range arm.must {
							if !strings.Contains(arm.part, m) {
								out = append(out, name+": "+arm.label+" part lacks "+m)
							}
						}
						if ownerOrRE.MatchString(strings.Replace(arm.part, pred, "", 1)) {
							out = append(out, name+": "+arm.label+" part attaches an OR to the owner arm")
						}
						continue
					}
					ams := visRE.FindAllStringSubmatch(arm.part, -1)
					if len(ams) == 0 {
						out = append(out, name+": "+arm.label+" part lacks the exact owner-or-shared predicate")
					}
					for _, m := range ams {
						if m[1] != e.id {
							out = append(out, name+": "+arm.label+" part compares the owner to "+m[1]+", want "+e.id)
						}
					}
					for _, m := range arm.must {
						if !strings.Contains(arm.part, m) {
							out = append(out, name+": "+arm.label+" part lacks "+m)
						}
					}
					if ownerOrRE.MatchString(visRE.ReplaceAllString(arm.part, "")) {
						out = append(out, name+": "+arm.label+" part attaches an OR to the owner arm")
					}
				}
			}
		case classShared:
			if e.caller == "" {
				out = append(out, name+": shared-admin query has no authorized caller recorded")
			}
			if len(e.must) == 0 && !sharedScopeRE.MatchString(stmt) {
				out = append(out, name+": shared-admin query lacks `owner_user_id IS NULL AND credential_mode IN ('per_user_key', 'operator_key')` (or the per-user-key literal)")
			}
			if strings.Contains(stmt, "owner_user_id = ") {
				out = append(out, name+": shared-admin query has an owner arm")
			}
			if strings.Contains(stmt, "ciphertext") || strings.Contains(stmt, "sealed_with") {
				out = append(out, name+": shared-admin query touches sealed key material")
			}
		case classOperatorCustody:
			out = append(out, custodyViolations(name, stmt, e)...)
		case classOperatorGrant:
			out = append(out, grantViolations(name, stmt, e)...)
		case classIdentity:
			if len(e.must) == 0 {
				out = append(out, name+": identity-only query has no pinned key predicate")
			}
			if len(e.callers) == 0 {
				out = append(out, name+": identity-only query has no authorized caller recorded")
			}
		}
		// Whatever its class, a statement naming a custody table is a custody statement.
		if e.class != classOperatorCustody && !slices.Contains(adminCustodyJoinReaders, name) &&
			!slices.Contains(recipientCustodyJoinReaders, name) && !e.operatorCustodyReader &&
			strings.Contains(strings.ToLower(stmt), custodyTableMarker) {
			out = append(out, name+": names an organization key table outside classOperatorCustody")
		}
		// R5 (b): the two recipient readers join custody for status only; the resolver for identity,
		// revision and enablement. Neither may reach the sealed key, its setter or the Test evidence.
		if slices.Contains(recipientCustodyJoinReaders, name) || e.operatorCustodyReader {
			if strings.Contains(stmt, "ciphertext") || strings.Contains(stmt, "set_by") || strings.Contains(strings.ToLower(stmt), "model_provider_operator_key_test_results") {
				out = append(out, name+": the recipient read reaches the sealed key, its setter or the Test evidence")
			}
		}
		if slices.Contains(recipientCustodyJoinReaders, name) {
			if bad := adminProjectionLeaks(stmt); len(bad) != 0 {
				out = append(out, name+": the recipient read projects custody internals: "+strings.Join(bad, ", "))
			}
		}
		// R5 (e): the grants table is named only by classOperatorGrant statements and, through its one
		// count subquery, the admin list and get.
		if e.class != classOperatorGrant && strings.Contains(strings.ToLower(stmt), grantsTableMarker) {
			rest := strings.ReplaceAll(stmt, grantCountSubquery, "")
			if e.grantAware {
				// (a): only through the exact predicate, never a projected or compared user id of another shape.
				rest = strings.ReplaceAll(rest, grantAwarePredicate(e), "")
			}
			switch {
			case e.grantAware:
				if strings.Contains(strings.ToLower(rest), grantsTableMarker) || strings.Contains(rest, "g.user_id") {
					out = append(out, name+": names the grants table beyond the exact R5 (a) predicate")
				}
			case !slices.Contains(grantsCountReaders, name):
				out = append(out, name+": names the grants table outside classOperatorGrant")
			case strings.Contains(strings.ToLower(rest), grantsTableMarker) || strings.Contains(rest, "g.user_id"):
				out = append(out, name+": names the grants table beyond the named_grant_count subquery (no user ids)")
			}
		}
	}
	for name := range table {
		if _, ok := stmts[name]; !ok {
			out = append(out, name+": in visibilityTable but not in the query file (stale entry)")
		}
	}
	// The admin list and get never join per-user keys or evidence, and project no custody internals.
	for _, name := range adminCustodyJoinReaders {
		s, ok := stmts[name]
		if !ok {
			continue
		}
		if strings.Contains(s, "model_provider_key_test_results") || strings.Contains(s, "k.id") || strings.Contains(s, "key_secret_id") {
			out = append(out, name+": the admin read must not expose keys or evidence")
		}
		if bad := adminProjectionLeaks(s); len(bad) != 0 {
			out = append(out, name+": the admin read projects custody internals: "+strings.Join(bad, ", "))
		}
	}
	sort.Strings(out)
	return out
}

// custodyViolations are the text rules of an organization-key custody or evidence statement.
func custodyViolations(name, stmt string, e visEntry) []string {
	var out []string
	if e.caller == "" {
		out = append(out, name+": custody statement has no authorized caller recorded")
	}
	if len(e.must) == 0 {
		out = append(out, name+": custody statement has no pinned predicate")
	}
	if !e.ciphertext && (strings.Contains(stmt, "ciphertext") || strings.Contains(stmt, "sealed_with")) {
		out = append(out, name+": custody statement names the sealed key (only the insert, the replace and the Test sink may)")
	}
	if strings.Contains(stmt, "model_providers ") && !strings.Contains(stmt, operatorScopeSQL) {
		out = append(out, name+": custody statement reads a definition without the operator scope `"+operatorScopeSQL+"`")
	}
	if strings.HasPrefix(stmt, "UPDATE ") && !strings.Contains(stmt, custodyKeyRevNextval) {
		out = append(out, name+": custody UPDATE does not assign `"+custodyKeyRevNextval+"`")
	}
	return out
}

// grantViolations are the text rules of a recipient-grant statement: a caller, a pinned predicate, no
// sealed key material and no custody table.
func grantViolations(name, stmt string, e visEntry) []string {
	var out []string
	if e.caller == "" {
		out = append(out, name+": grant statement has no authorized caller recorded")
	}
	if len(e.must) == 0 {
		out = append(out, name+": grant statement has no pinned predicate")
	}
	if strings.Contains(stmt, "ciphertext") || strings.Contains(strings.ToLower(stmt), custodyTableMarker) {
		out = append(out, name+": grant statement names sealed key material or a custody table")
	}
	return out
}

// adminProjectionLeaks returns the custody internals an admin read's SELECT list projects: the key
// revision, the key's row id, the setter, any ciphertext, or a whole-row expansion. The joins may name
// them (the evidence join compares key id and revision); the projection may not.
func adminProjectionLeaks(stmt string) []string {
	// The one count subquery has a FROM of its own; it is checked by the grants marker rule, so the
	// projection is read with it removed.
	proj := strings.ReplaceAll(stmt, grantCountSubquery, "")
	if i := strings.Index(proj, " FROM "); i >= 0 {
		proj = proj[:i]
	}
	var out []string
	for _, bad := range []string{"cust.key_rev", "cust.id", "cust.set_by", "cust.ciphertext", "cev.key_id", "cev.key_rev", "cev.probed_by", "ciphertext", "to_jsonb(", "row_to_json(", "json_build_object("} {
		if strings.Contains(proj, bad) {
			out = append(out, bad)
		}
	}
	if strings.Contains(proj, ".*") {
		out = append(out, ".*")
	}
	return out
}

func TestModelProviderQueriesAreVisibilityClassified(t *testing.T) {
	raw, err := os.ReadFile("queries/model_providers.sql")
	if err != nil {
		t.Fatal(err)
	}
	if got := visibilityViolations(string(raw), visibilityTable); len(got) != 0 {
		t.Fatalf("visibility classification violations:\n  %s", strings.Join(got, "\n  "))
	}
}

// adminCountCodexArmMissingSQL is an admin count in the two-mode form with the Claude selection arm
// only: it must raise exactly the missing Codex arm and nothing else, so the canary keeps isolating the
// arm after the single-mode literal was replaced (TestAdminCountMissingArmRaisesOnlyThatArm).
const adminCountCodexArmMissingSQL = "-- name: C :one\nSELECT 1 FROM model_providers p WHERE p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key') AND claude_provider_scope_id = " + nilScopeSQL + ";"

func TestAdminCountMissingArmRaisesOnlyThatArm(t *testing.T) {
	table := map[string]visEntry{"C": {class: classShared, caller: "x", must: adminCountMust}}
	got := visibilityViolations(adminCountCodexArmMissingSQL, table)
	if len(got) != 1 || !strings.Contains(got[0], "C: lacks required text codex_provider_scope_id") {
		t.Fatalf("violations = %q, want exactly the missing codex arm", got)
	}
	// The control with both arms is clean.
	both := "-- name: C :one\nSELECT 1 FROM model_providers p WHERE p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key') AND claude_provider_scope_id = " + nilScopeSQL + " AND codex_provider_scope_id = " + nilScopeSQL + ";"
	if got := visibilityViolations(both, table); len(got) != 0 {
		t.Fatalf("both arms: %q, want none", got)
	}
}

// TestModelProviderVisibilityPinFiresOnItsCanaries proves the scanner is not vacuous: an
// unclassified query, a recipient query that kept only the owner arm, an owner-only query that was
// widened, a shared-admin query that lost its scope, a custody table named outside its class and a
// stale table entry each fail.
func TestModelProviderVisibilityPinFiresOnItsCanaries(t *testing.T) {
	vis := "(p.owner_user_id = @u::uuid OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))"
	vis2 := "(p.owner_user_id = u.id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))"
	getEntry := map[string]visEntry{"G": {class: classVIS, id: "u.id", codexFrom: " UNION ALL ",
		claudeMust: []string{"p.engine = @engine", "@engine::text = 'claude'"}, codexMust: []string{"p.engine = @engine", "@engine::text = 'codex'"}}}
	setEntry := map[string]visEntry{"S": {class: classVIS, id: "u.id", codexFrom: "(@engine::text = 'codex' AND EXISTS",
		claudeMust: []string{"p.engine = 'claude'"}, codexMust: []string{"p.engine = 'codex'"}}}
	// The grant-aware forms (PRD #5028 M2): the same two-part statements with grantAware set, whose engine parts
	// must each carry the exact R5 (a) predicate for u.id.
	grantGetEntry := map[string]visEntry{"G": {class: classVIS, id: "u.id", codexFrom: " UNION ALL ", grantAware: true,
		claudeMust: []string{"p.engine = @engine", "@engine::text = 'claude'"}, codexMust: []string{"p.engine = @engine", "@engine::text = 'codex'"}}}
	grantSetEntry := map[string]visEntry{"S": {class: classVIS, id: "u.id", codexFrom: "(@engine::text = 'codex' AND EXISTS", grantAware: true,
		claudeMust: []string{"p.engine = 'claude'"}, codexMust: []string{"p.engine = 'codex'"}}}
	grant2 := grantAwarePredicate(visEntry{id: "u.id"})
	cases := []struct {
		name  string
		sql   string
		table map[string]visEntry
		want  string
	}{
		{"unclassified", "-- name: Brand :one\nSELECT 1;", map[string]visEntry{}, "Brand: unclassified"},
		{"recipient owner arm only", "-- name: R :one\nSELECT 1 FROM model_providers p WHERE p.owner_user_id = @u;",
			map[string]visEntry{"R": {class: classVIS, id: "@u::uuid"}}, "R: recipient query lacks the exact visibility predicate"},
		{"recipient with the predicate passes", "-- name: R :one\nSELECT 1 FROM model_providers p WHERE " + vis + ";",
			map[string]visEntry{"R": {class: classVIS, id: "@u::uuid"}}, ""},
		{"owner-only widened", "-- name: O :one\nSELECT 1 FROM model_providers p WHERE p.owner_user_id = @u OR p.credential_mode = 'per_user_key';",
			map[string]visEntry{"O": {class: classOwner}}, "O: owner-only query tests credential_mode"},
		{"owner-only widened with IS NULL", "-- name: O :one\nUPDATE model_providers SET name = @n WHERE id = @id AND (owner_user_id = @owner_user_id::uuid OR owner_user_id IS NULL);",
			map[string]visEntry{"O": {class: classOwner}}, "O: owner-only query matches owner_user_id IS NULL"},
		{"RenameModelProvider widened with OR IS NULL", "-- name: RenameModelProvider :one\nUPDATE model_providers SET name = @name WHERE id = @id AND owner_user_id = @owner_user_id::uuid OR owner_user_id IS NULL;",
			map[string]visEntry{"RenameModelProvider": {class: classOwner}}, "RenameModelProvider: owner-only query attaches an OR to the owner arm"},
		{"recipient self-comparison", "-- name: R :one\nSELECT 1 FROM model_providers p WHERE (p.owner_user_id = p.owner_user_id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'));",
			map[string]visEntry{"R": {class: classVIS, id: "@u::uuid"}}, "R: recipient predicate compares the owner to p.owner_user_id"},
		{"GetUserProviderSource codex arm missing the shared arm",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON p.owner_user_id = u.id AND p.engine = @engine WHERE @engine::text = 'codex';",
			getEntry, "G: codex part lacks the exact owner-or-shared predicate"},
		{"GetUserProviderSource codex arm missing the engine guard",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " WHERE @engine::text = 'codex';",
			getEntry, "G: codex part lacks p.engine = @engine"},
		{"GetUserProviderSource codex arm with an OR attached to the owner arm",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON (p.owner_user_id = u.id OR TRUE) AND p.engine = @engine WHERE @engine::text = 'codex';",
			getEntry, "G: codex part attaches an OR to the owner arm"},
		{"GetUserProviderSource passes with both arms and guards",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " AND p.engine = @engine WHERE @engine::text = 'codex';",
			getEntry, ""},
		{"SetUserProviderSource codex arm missing the shared arm",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + " AND p.engine = 'claude')) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE p.owner_user_id = u.id AND p.engine = 'codex'));",
			setEntry, "S: codex part lacks the exact owner-or-shared predicate"},
		{"SetUserProviderSource codex arm missing the engine guard",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + " AND p.engine = 'claude')) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + "));",
			setEntry, "S: codex part lacks p.engine = 'codex'"},
		{"SetUserProviderSource codex arm ORs TRUE",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + " AND p.engine = 'claude')) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE (p.owner_user_id = u.id OR TRUE) AND p.engine = 'codex'));",
			setEntry, "S: codex part attaches an OR to the owner arm"},
		{"SetUserProviderSource claude arm missing the engine guard",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + ")) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + " AND p.engine = 'codex'));",
			setEntry, "S: claude part lacks p.engine = 'claude'"},
		{"SetUserProviderSource passes with both arms and guards",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + " AND p.engine = 'claude')) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + " AND p.engine = 'codex'));",
			setEntry, ""},
		// A grant-aware two-part statement (PRD #5028 M2): BOTH engine parts carry the R5 (a) predicate.
		{"grant-aware resolver passes with the predicate in both arms",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + grant2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON " + grant2 + " AND p.engine = @engine WHERE @engine::text = 'codex';",
			grantGetEntry, ""},
		{"grant-aware resolver Codex arm keeps only the per-user-key rule",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + grant2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " AND p.engine = @engine WHERE @engine::text = 'codex';",
			grantGetEntry, "G: codex part lacks the exact R5 (a) predicate"},
		{"grant-aware resolver Claude arm keeps only the per-user-key rule",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + vis2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON " + grant2 + " AND p.engine = @engine WHERE @engine::text = 'codex';",
			grantGetEntry, "G: claude part lacks the exact R5 (a) predicate"},
		{"grant-aware resolver Codex arm with the grant compared to another id",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + grant2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON " + strings.Replace(grant2, "g.user_id = u.id", "g.user_id = p.owner_user_id", 1) + " AND p.engine = @engine WHERE @engine::text = 'codex';",
			grantGetEntry, "G: codex part lacks the exact R5 (a) predicate"},
		{"grant-aware resolver Codex arm with an OR attached to the owner arm",
			"-- name: G :one\nSELECT 1 FROM users u LEFT JOIN model_providers p ON " + grant2 + " AND p.engine = @engine WHERE @engine::text = 'claude' UNION ALL SELECT 1 FROM users u LEFT JOIN model_providers p ON " + grant2 + " OR p.owner_user_id = u.id AND p.engine = @engine WHERE @engine::text = 'codex';",
			grantGetEntry, "G: codex part attaches an OR to the owner arm"},
		{"grant-aware setter passes with the predicate in both arms",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + grant2 + " AND p.engine = 'claude')) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + grant2 + " AND p.engine = 'codex'));",
			grantSetEntry, ""},
		{"grant-aware setter Codex arm keeps only the per-user-key rule",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + grant2 + " AND p.engine = 'claude')) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + vis2 + " AND p.engine = 'codex'));",
			grantSetEntry, "S: codex part lacks the exact R5 (a) predicate"},
		{"grant-aware setter Codex arm re-adds a Claude-only engine term",
			"-- name: S :one\nUPDATE users u SET x = 1 WHERE (@engine::text = 'claude' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + grant2 + " AND p.engine = 'claude')) OR (@engine::text = 'codex' AND EXISTS (SELECT 1 FROM model_providers p WHERE " + strings.Replace(grant2, "p.credential_mode = 'operator_key' AND (", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (", 1) + " AND p.engine = 'codex'));",
			grantSetEntry, "S: codex part lacks the exact R5 (a) predicate"},
		{"selection count missing the codex arm",
			"-- name: C :one\nSELECT count(*) FROM users WHERE claude_provider_id = @id AND claude_provider_scope_id = " + nilScopeSQL + ";",
			map[string]visEntry{"C": {class: classShared, caller: "x", must: bothSelectionArms}}, "C: lacks required text codex_provider_scope_id"},
		{"selection count missing the claude arm",
			"-- name: C :one\nSELECT count(*) FROM users WHERE codex_provider_id = @id AND codex_provider_scope_id = " + nilScopeSQL + ";",
			map[string]visEntry{"C": {class: classShared, caller: "x", must: bothSelectionArms}}, "C: lacks required text claude_provider_scope_id"},
		{"admin count missing the codex arm",
			adminCountCodexArmMissingSQL,
			map[string]visEntry{"C": {class: classShared, caller: "x", must: adminCountMust}}, "C: lacks required text codex_provider_scope_id"},
		{"InsertSharedOperatorModelProvider hardcoding the engine",
			"-- name: I :one\nINSERT INTO model_providers VALUES (NULL, @name, 'codex', 1, 'operator_key', " + nilScopeSQL + ");",
			map[string]visEntry{"I": {class: classShared, caller: "x", must: []string{"VALUES (NULL, @name, @engine, 1, 'operator_key', " + nilScopeSQL + ")"}}}, "I: lacks required text VALUES (NULL, @name, @engine"},
		{"InsertSharedModelProvider hardcoding the engine",
			"-- name: I :one\nINSERT INTO model_providers VALUES (NULL, @name, 'claude', 1, 'per_user_key', " + nilScopeSQL + ");",
			map[string]visEntry{"I": {class: classShared, caller: "x", must: []string{"VALUES (NULL, @name, @engine, 1, 'per_user_key', " + nilScopeSQL + ")"}}}, "I: lacks required text VALUES (NULL, @name, @engine"},
		{"shared-admin lost scope", "-- name: S :one\nSELECT 1 FROM model_providers p WHERE p.id = @id;",
			map[string]visEntry{"S": {class: classShared, caller: "x"}}, "S: shared-admin query lacks"},
		{"shared-admin without caller", "-- name: S :one\nSELECT 1 FROM model_providers p WHERE p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key';",
			map[string]visEntry{"S": {class: classShared}}, "S: shared-admin query has no authorized caller"},
		{"identity-only without caller", "-- name: I :one\nSELECT 1 FROM user_secrets WHERE id = $1;",
			map[string]visEntry{"I": {class: classIdentity, must: []string{"WHERE id = $1"}}}, "I: identity-only query has no authorized caller recorded"},
		{"custody read classified owner-only", "-- name: O :one\nSELECT ciphertext, key_rev FROM model_provider_operator_keys WHERE provider_id = $1;",
			map[string]visEntry{"O": {class: classOwner, must: []string{"provider_id"}}}, "O: names an organization key table outside classOperatorCustody"},
		{"custody read classified identity-only", "-- name: I :one\nSELECT ciphertext, key_rev FROM model_provider_operator_keys WHERE provider_id = $1;",
			map[string]visEntry{"I": {class: classIdentity, must: []string{"provider_id"}, callers: []string{"x.go"}}}, "I: names an organization key table outside classOperatorCustody"},
		{"custody read in upper case classified identity-only", "-- name: I :one\nSELECT CIPHERTEXT FROM MODEL_PROVIDER_OPERATOR_KEYS WHERE provider_id = $1;",
			map[string]visEntry{"I": {class: classIdentity, must: []string{"provider_id"}, callers: []string{"x.go"}}}, "I: names an organization key table outside classOperatorCustody"},
		{"grants table named by an unlisted identity statement", "-- name: I :one\nSELECT user_id FROM model_provider_grants WHERE provider_id = $1;",
			map[string]visEntry{"I": {class: classIdentity, must: []string{"provider_id"}, callers: []string{"x.go"}}}, "I: names the grants table outside classOperatorGrant"},
		{"grants table named in upper case by an unlisted shared-admin statement", "-- name: S :one\nSELECT 1 FROM model_providers p WHERE p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key') AND EXISTS (SELECT 1 FROM MODEL_PROVIDER_GRANTS g WHERE g.provider_id = p.id);",
			map[string]visEntry{"S": {class: classShared, caller: "x"}}, "S: names the grants table outside classOperatorGrant"},
		{"grant statement without a caller", "-- name: G :one\nDELETE FROM model_provider_grants WHERE provider_id = $1;",
			map[string]visEntry{"G": {class: classOperatorGrant, must: []string{"provider_id"}}}, "G: grant statement has no authorized caller recorded"},
		{"grant statement without a pinned predicate", "-- name: G :one\nDELETE FROM model_provider_grants WHERE provider_id = $1;",
			map[string]visEntry{"G": {class: classOperatorGrant, caller: "x"}}, "G: grant statement has no pinned predicate"},
		{"stale entry", "-- name: A :one\nSELECT 1;", map[string]visEntry{"A": {class: classIdentity, must: []string{"1"}, callers: []string{"x.go"}}, "Gone": {class: classOwner}}, "Gone: in visibilityTable but not in the query file"},
	}
	for _, c := range cases {
		got := strings.Join(visibilityViolations(c.sql, c.table), "\n")
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: unexpected violations: %s", c.name, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: violations %q do not contain %q", c.name, got, c.want)
		}
	}
}

// TestIdentityQueryCallersArePinned: every identity-only, shared-admin and organization-key custody
// query is called from exactly the production files its entry records (computed, not reviewed by eye),
// operatorkey.Seal and Open from exactly their recorded files, and the evidence key lock is preceded by
// the provider evidence fence and followed by the upsert in its one caller.
func TestIdentityQueryCallersArePinned(t *testing.T) {
	files := productionGoFiles(t)
	for name, e := range visibilityTable {
		// Identity-only, shared-admin and custody statements carry no ownership predicate of the
		// caller's own (or, for the shared and custody ones, one only the admin route makes safe), so
		// the exact set of production files that call each is pinned; an empty set means no caller.
		if e.class != classIdentity && e.class != classShared && e.class != classOperatorCustody && e.class != classOperatorGrant && !e.grantAware {
			continue
		}
		got := methodRefsOf(files, name)
		want := append([]string(nil), e.callers...)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: callers = %v, recorded %v (review the new caller's authorization, then record it)", name, got, want)
		}
	}
	// operatorkey.Seal and Open are the only way the sealed organization key is made or read: the key
	// routes seal it, the admin Test opens it.
	for fn, want := range operatorKeySealOpenCallers {
		if got := operatorkeyRefsOf(files, fn); !slices.Equal(got, want) {
			t.Errorf("operatorkey.%s callers = %v, recorded %v", fn, got, want)
		}
	}
	checkProviderEvidenceCalls(t, files["handler/providers_probe.go"], true)
	for _, pin := range custodyCallOrderPins {
		checkCallOrder(t, files[pin.file], pin, true)
	}
	for _, pin := range grantCallOrderPins {
		checkCallOrder(t, files[pin.file], pin, true)
	}
	for _, pin := range definitionCallOrderPins {
		checkCallOrder(t, files[pin.file], pin, true)
	}
	for _, pin := range evalOperatorReaderCallOrderPins {
		checkCallOrder(t, files[pin.file], pin, true)
	}
	if got := operatorKeyAliasViolations(files); len(got) != 0 {
		t.Errorf("production files import operatorkey under a non-default name (the Seal/Open caller pin cannot see them):\n  %s", strings.Join(got, "\n  "))
	}
}

// operatorKeyAliasViolations returns the production files that import the operatorkey package under a
// non-default name (an alias, `_` or `.`), which the AST scan operatorkeyRefsOf resolves only for a default or aliased name and is kept strict here. It reads the
// import specs with go/parser, so the spelling of the declaration (a single-line import, a block, a
// comment between the name and the path) does not matter. A file that does not parse is reported too:
// the scan must not go blind on it.
func operatorKeyAliasViolations(files map[string]string) []string {
	var out []string
	for path, src := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
		if err != nil {
			out = append(out, path+" (does not parse)")
			continue
		}
		for _, imp := range f.Imports {
			if strings.HasSuffix(strings.Trim(imp.Path.Value, "\"`"), "/internal/operatorkey") && imp.Name != nil {
				out = append(out, path)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestOperatorKeyAliasScanFiresOnAliasedImports(t *testing.T) {
	const pkg = "github.com/vtmocanu/uzi/api/internal/operatorkey"
	files := map[string]string{
		"handler/aliased.go":      "package handler\n\nimport (\n\tok \"" + pkg + "\"\n)\n",
		"handler/dot.go":          "package handler\n\nimport . \"" + pkg + "\"\n",
		"handler/blank.go":        "package handler\n\nimport (\n\t_ \"" + pkg + "\"\n)\n",
		"handler/commented.go":    "package handler\n\nimport ok /* x */ \"" + pkg + "\"\n",
		"handler/commented_in.go": "package handler\n\nimport (\n\tok /* x */ \"" + pkg + "\"\n)\n",
		"handler/plain.go":        "package handler\n\nimport (\n\t\"" + pkg + "\"\n)\n",
		"handler/plain_single.go": "package handler\n\nimport \"" + pkg + "\"\n",
		"handler/none.go":         "package handler\n",
		"handler/broken.go":       "package handler\n\nimport (\n",
	}
	got := operatorKeyAliasViolations(files)
	want := []string{"handler/aliased.go", "handler/blank.go", "handler/broken.go (does not parse)", "handler/commented.go", "handler/commented_in.go", "handler/dot.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("alias violations = %v, want %v", got, want)
	}
}

// operatorKeySealOpenCallers is, per function, the exact set of production files that call
// operatorkey.Seal or Open.
var operatorKeySealOpenCallers = map[string][]string{
	"Seal": {handlerKey},
	"Open": {handlerProbe, claimFile},
}

// referencesOf returns, sorted, the files holding a selector expression that match want, resolved on
// the go/parser AST: a reference counts whether it is called or merely taken (`f := q.Name; f(ctx)`),
// and comments and string literals never count. match receives each selector and the file's local
// names for the operatorkey import. A file that does not parse is listed with a marker so the pin
// fails rather than going blind on it.
func referencesOf(files map[string]string, match func(sel *ast.SelectorExpr, pkgNames map[string]bool) bool) []string {
	var got []string
	for path, src := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			got = append(got, path+" (does not parse)")
			continue
		}
		pkgNames := map[string]bool{}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, "\"`")
			if !strings.HasSuffix(p, "/internal/operatorkey") {
				continue
			}
			switch {
			case imp.Name == nil:
				pkgNames["operatorkey"] = true
			case imp.Name.Name != "_" && imp.Name.Name != ".":
				pkgNames[imp.Name.Name] = true
			}
		}
		found := false
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && match(sel, pkgNames) {
				found = true
			}
			return !found
		})
		if found {
			got = append(got, path)
		}
	}
	sort.Strings(got)
	return got
}

// methodRefsOf returns the production files that reference a method or field named name on any value.
func methodRefsOf(files map[string]string, name string) []string {
	return referencesOf(files, func(sel *ast.SelectorExpr, _ map[string]bool) bool {
		return sel.Sel.Name == name
	})
}

// operatorkeyRefsOf returns the production files that reference operatorkey.<fn> through the package
// identifier the file imports it under.
func operatorkeyRefsOf(files map[string]string, fn string) []string {
	return referencesOf(files, func(sel *ast.SelectorExpr, pkgNames map[string]bool) bool {
		id, ok := sel.X.(*ast.Ident)
		return ok && pkgNames[id.Name] && sel.Sel.Name == fn
	})
}

func TestCallerScanResolvesReferencesOnTheAST(t *testing.T) {
	const pkg = "github.com/vtmocanu/uzi/api/internal/operatorkey"
	files := map[string]string{
		// (a) a method value stored and called later is a reference.
		"handler/value.go": "package handler\nfunc f(q *Q) {\n\tg := q.GetOperatorProviderKeyForTest\n\tg(nil, 1)\n}\n",
		// (b) a comment-only mention (and a string) is not.
		"handler/comment.go": "package handler\n// q.GetOperatorProviderKeyForTest(ctx) is documented here\nfunc f() { _ = \"q.GetOperatorProviderKeyForTest(\" }\n",
		// (c) a stored package function is a reference.
		"handler/pkgvalue.go": "package handler\nimport \"" + pkg + "\"\nfunc f() { op := operatorkey.Open; _ = op }\n",
		// a different identifier named like the package is not the import.
		"handler/shadow.go":   "package handler\nfunc f(operatorkey T) { _ = operatorkey.Open }\n",
		"handler/comment2.go": "package handler\nimport \"" + pkg + "\"\n// operatorkey.Open(x)\nfunc f() { _ = operatorkey.Seal }\n",
		"handler/broken.go":   "package handler\nfunc (",
	}
	if got, want := methodRefsOf(files, "GetOperatorProviderKeyForTest"), []string{"handler/broken.go (does not parse)", "handler/value.go"}; !slices.Equal(got, want) {
		t.Errorf("method refs = %v, want %v", got, want)
	}
	if got, want := operatorkeyRefsOf(files, "Open"), []string{"handler/broken.go (does not parse)", "handler/pkgvalue.go"}; !slices.Equal(got, want) {
		t.Errorf("operatorkey.Open refs = %v, want %v", got, want)
	}
	if got, want := operatorkeyRefsOf(files, "Seal"), []string{"handler/broken.go (does not parse)", "handler/comment2.go"}; !slices.Equal(got, want) {
		t.Errorf("operatorkey.Seal refs = %v, want %v", got, want)
	}
}

// isProductionGoFile reports whether a Go file name is a production source: not a test, and not a
// sqlc-generated query file (whose text embeds every statement).
func isProductionGoFile(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && !strings.HasSuffix(name, ".sql.go")
}

// productionGoFiles reads every production .go file under api/internal and api/cmd (test files,
// testdata and the generated store files excluded), keyed by its path relative to api/internal.
func productionGoFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range []string{"..", filepath.Join("..", "..", "cmd")} {
		err := filepath.WalkDir(root, func(path string, de os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if de.IsDir() {
				if de.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !isProductionGoFile(de.Name()) {
				return nil
			}
			b, err := os.ReadFile(path) //nolint:gosec // G304: a path WalkDir found under this module's own source tree, read-only.
			if err != nil {
				return err
			}
			rel, err := filepath.Rel("..", path)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(rel)] = string(b)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// Read executable selectors in recordProviderProbeResult. Comments and calls
// outside this function cannot satisfy the order check.
func checkProviderEvidenceCalls(t *testing.T, source string, wantOrdered bool) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "providers_probe.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"LockVisibleProviderForEvidence", "LockProviderKeyForEvidence", "UpsertProviderKeyTestResult"}
	var calls []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "recordProviderProbeResult" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if ok && slices.Contains(want, method.Sel.Name) {
				if id, ok := method.X.(*ast.Ident); !ok || id.Name != "q" {
					t.Errorf("evidence call %s must use the transaction queries q", method.Sel.Name)
				}
				calls = append(calls, method.Sel.Name)
			}
			return true
		})
	}
	if ordered := slices.Equal(calls, want); ordered != wantOrdered {
		t.Fatalf("evidence calls = %v; want ordered=%v for %v", calls, wantOrdered, want)
	}
}

func TestProviderEvidenceLockOrderIgnoresComments(t *testing.T) {
	checkProviderEvidenceCalls(t, `package handler
func recordProviderProbeResult() {
	// q.LockVisibleProviderForEvidence()
	q.LockProviderKeyForEvidence()
	q.UpsertProviderKeyTestResult()
	q.LockVisibleProviderForEvidence()
}`, false)
}

// callOrderPin pins, for one function of a production file, the order of its store calls: the locks are
// each called exactly once, in this order, on the transaction queries q, and every write is called only
// after the last lock (and at least one is called).
type callOrderPin struct {
	file   string
	fn     string
	locks  []string
	writes []string
}

// custodyCallOrderPins are the organization key's lock orders (PRD #4540): a key write locks the
// definition (edit) and then the key's custody row before it writes; the admin delete locks the
// definition (delete) before the custody row; the Test evidence fence locks the definition, then the
// key, before its upsert. The definition is always first, so no two of them can deadlock.
var custodyCallOrderPins = []callOrderPin{
	{handlerKey, "AdminPutOperatorKey", []string{"LockSharedModelProviderForEdit", "LockOperatorProviderKeyForWrite"},
		[]string{"InsertOperatorProviderKey", "ReplaceOperatorProviderKey"}},
	{handlerKey, "AdminPatchOperatorKeyEnabled", []string{"LockSharedModelProviderForEdit", "LockOperatorProviderKeyForWrite"},
		[]string{"EnableOperatorProviderKey", "DisableOperatorProviderKey"}},
	{handlerKey, "AdminDeleteOperatorKey", []string{"LockSharedModelProviderForEdit", "LockOperatorProviderKeyForWrite"},
		[]string{"DeleteOperatorProviderKey"}},
	{handlerAdmin, "AdminDeleteSharedProvider", []string{"LockSharedModelProviderForDelete", "LockOperatorProviderKeyForWrite"},
		[]string{"DeleteSharedProviderKeys", "DeleteSharedModelProvider"}},
	{handlerProbe, "recordOperatorProbeEvidence", []string{"LockOperatorProviderForEvidence", "LockOperatorProviderKeyForEvidence"},
		[]string{"UpsertOperatorProviderKeyTestResult"}},
}

// grantCallOrderPins are the grant writers' lock orders (PRD #4540 M2, R6 writer invariant): every
// grant, all-users and revoke write takes the definition row (LockSharedModelProviderForEdit) first, and
// the grant add then locks the grantee's user row, before any grant statement writes. The grant reader is
// a read-only transaction and takes no lock.
//
// Three writers of the grants table are exempt, named here so a reviewer sees them: the user-delete
// cascade (the users foreign key's ON DELETE CASCADE, which also cascades that user's runs), the
// provider-delete cascade (the model_providers foreign key's ON DELETE CASCADE, taken under the delete
// route's own definition lock), and PruneSharedModelProviderRevisions (a revision prune after the edit
// commit, which never touches the grants table and takes no definition lock). The two cascades are
// foreign-key actions with no statement to scan; the prune is the one statement exemption, checked by name.
// TestGrantWritersAreOrderPinnedOrExempt enforces that no other statement writes the grants table.
var grantCallOrderPins = []callOrderPin{
	{handlerGrants, "AdminPutProviderGrant", []string{"LockSharedModelProviderForEdit", "LockUserForGrant"},
		[]string{"InsertModelProviderGrant"}},
	{handlerGrants, "AdminDeleteProviderGrant", []string{"LockSharedModelProviderForEdit"},
		[]string{"DeleteModelProviderGrant"}},
	{handlerGrants, "AdminPutProviderAllUsers", []string{"LockSharedModelProviderForEdit"},
		[]string{"SetOperatorAllUsers"}},
	{handlerGrants, "AdminRevokeProviderRecipients", []string{"LockSharedModelProviderForEdit"},
		[]string{"SetOperatorAllUsers", "DeleteAllModelProviderGrants"}},
}

// definitionCallOrderPins are the shared definition edit and retire handlers (PRD #4540 M2, R6): they take
// the definition row (LockSharedModelProviderForEdit) first, the same first lock every grant and key writer
// takes, so an edit or a retire serializes with a grant, all-users or key write on one definition and the
// claim finisher's definition-row fence never sees a half-applied definition.
var definitionCallOrderPins = []callOrderPin{
	{handlerAdmin, "AdminPatchSharedProvider", []string{"LockSharedModelProviderForEdit"},
		[]string{"RenameSharedModelProvider", "BumpSharedModelProviderRevision", "InsertModelProviderRevision"}},
	{handlerAdmin, "AdminRetireSharedProvider", []string{"LockSharedModelProviderForEdit"},
		[]string{"RetireSharedModelProvider"}},
}

// evalOperatorReaderCallOrderPins are the eval paths that READ an organization-funded definition (issue
// #4900), not writers: each takes the definition row first (FOR SHARE, so an admin revoke, edit or key write
// waits for the decision or has committed before it) and only then reads the recipient's grant. The
// callOrderPin's second slot therefore holds reads here, not writes: a grant read made before the fence can
// be stale by the time the fence is held. The eval trial claim check pairs the fence with the owner's grant
// read; the candidate freeze and the trial admission re-check pair the waiting form of the fence with the
// grant, custody identity and revision reads.
var evalOperatorReaderCallOrderPins = []callOrderPin{
	{evalTrialClaimFile, "checkEvalProviderClaim", []string{"LockOperatorBindingDefinitionForShareNowait"},
		[]string{"GetOperatorBindingGrant"}},
	// The eval candidate's explicit-id freeze and the trial admission re-check take the definition FOR SHARE
	// (without NOWAIT: neither holds a run lock) and then read the grant, the custody identity and the frozen or
	// current revision. The explicit-id freeze's grant-aware pre-read (GetVisibleProviderForUse) is a gate and is
	// deliberately outside these lists, so it may precede the lock.
	{evalFreezeFile, "freezeOperatorCandidate", []string{"LockOperatorBindingDefinitionForInherit"},
		[]string{"GetOperatorBindingGrant", "GetOperatorProviderKeyIdentity", "GetOperatorBindingRevision"}},
	{evalFreezeFile, "validateFrozenOperatorCredential", []string{"LockOperatorBindingDefinitionForInherit"},
		[]string{"GetOperatorBindingGrant", "GetOperatorProviderKeyIdentity", "GetOperatorBindingRevision"}},
	// The eval candidate's selected-source freeze locks the selection by identity (no grant term) and only then
	// re-reads the source, whose grant, key and destination facts are the ones it freezes.
	{evalFreezeFile, "freezeSelectedOperatorCandidate", []string{"LockSelectedProviderForFreeze"},
		[]string{"GetUserProviderSource"}},
	// The grade input read's organization-funded arm takes the definition FOR SHARE NOWAIT and the frozen
	// revision FOR KEY SHARE NOWAIT (the revision is read through its lock, so it is not in the read list), and
	// only then reads the custody identity and the owner's grant: a read made before the fences can be stale by
	// the time they are held.
	{evalGradeInputFile, "recheckOperatorGradeProviderInput",
		[]string{"LockOperatorBindingDefinitionForShareNowait", "LockOperatorBindingRevisionForKeyShareNowait"},
		[]string{"GetOperatorProviderKeyIdentity", "GetOperatorBindingGrant"}},
}

// TestEvalOperatorReaderCallOrderPinFiresOnProductionReorder runs every evalOperatorReaderCallOrderPins entry
// over the REAL production source of its function with the fence mutated: the unmutated source is clean, the
// first fence call replaced by a non-lock selector names a violation, and the first read copied in as its own
// statement ahead of the fence's statement (the fence's own call kept) names one too.
func TestEvalOperatorReaderCallOrderPinFiresOnProductionReorder(t *testing.T) {
	if len(evalOperatorReaderCallOrderPins) == 0 {
		t.Fatal("no eval operator reader pins to mutate")
	}
	files := productionGoFiles(t)
	for _, pin := range evalOperatorReaderCallOrderPins {
		t.Run(pin.file+" "+pin.fn, func(t *testing.T) {
			src, ok := files[pin.file]
			if !ok {
				t.Fatalf("no production source %s", pin.file)
			}
			body := functionSource(t, src, pin.fn)
			lock, read := "q."+pin.locks[0]+"(", "q."+pin.writes[0]+"("
			if strings.Count(body, lock) != 1 || strings.Count(body, read) != 1 {
				t.Fatalf("%s: want exactly one %s and one %s in the production source", pin.fn, lock, read)
			}
			checkCallOrder(t, src, pin, true)
			noLock := strings.Replace(body, lock, "q.GetEvalCandidateByRunForOwner(", 1)
			checkCallOrder(t, strings.Replace(src, body, noLock, 1), pin, false)
			// The read is inserted as its own statement on the line before the fence's statement, so the
			// mutant parses whether the fence is an assignment or sits in an if header.
			at := strings.LastIndex(body[:strings.Index(body, lock)], "\n") + 1
			moved := body[:at] + "_, _ = " + read + "ctx, nil)\n" + body[at:]
			checkCallOrder(t, strings.Replace(src, body, moved, 1), pin, false)
		})
	}
}

// TestDefinitionCallOrderPinFiresOnProductionReorder runs the pin over the REAL production source of the
// two definition writers with their lock mutated: a lock call replaced by a read-only one (no lock), and a
// lock moved to after the first write each name a violation, while the unmutated source is clean.
func TestDefinitionCallOrderPinFiresOnProductionReorder(t *testing.T) {
	src := productionGoFiles(t)[handlerAdmin]
	const lock = "q.LockSharedModelProviderForEdit("
	for _, pin := range definitionCallOrderPins {
		body := functionSource(t, src, pin.fn)
		if strings.Count(body, lock) != 1 {
			t.Fatalf("%s: want exactly one %s in the production source", pin.fn, lock)
		}
		checkCallOrder(t, src, pin, true)
		noLock := strings.Replace(src, body, strings.Replace(body, lock, "q.GetSharedModelProviderAdmin(", 1), 1)
		checkCallOrder(t, noLock, pin, false)
		// The lock moved after the first write: the write call is renamed-in-place ahead of it.
		write := "q." + pin.writes[0] + "("
		if strings.Count(body, write) != 1 {
			t.Fatalf("%s: want exactly one %s in the production source", pin.fn, write)
		}
		// The write is inserted as its own statement on the line before the lock's statement, so the
		// mutant parses whether the lock is an assignment or sits in an if header.
		moved := strings.Replace(body, write, "q.GetSharedModelProviderAdmin(", 1)
		at := strings.LastIndex(moved[:strings.Index(moved, lock)], "\n") + 1
		moved = moved[:at] + "_, _ = " + write + "r.Context(), id)\n" + moved[at:]
		checkCallOrder(t, strings.Replace(src, body, moved, 1), pin, false)
	}
}

// functionSource returns the text of one top-level function or method of src, from its func keyword to the
// next top-level function (or the end of the file). A method is found by its receiver's closing parenthesis,
// a plain function by its own declaration line.
func functionSource(t *testing.T, src, name string) string {
	t.Helper()
	var i int
	if m := strings.Index(src, ") "+name+"("); m >= 0 {
		i = strings.LastIndex(src[:m], "\nfunc ") + 1
	} else if p := strings.Index(src, "\nfunc "+name+"("); p >= 0 {
		i = p + 1
	} else {
		t.Fatalf("no function or method %s in the source", name)
	}
	end := strings.Index(src[i+1:], "\nfunc ")
	if end < 0 {
		return src[i:]
	}
	return src[i : i+1+end]
}

// grantWriterExemptions are the exempt writers that are query statements (the FK cascades have none).
var grantWriterExemptions = []string{"PruneSharedModelProviderRevisions"}

var grantWriteRE = regexp.MustCompile(`(?i)\b(?:INSERT\s+INTO|DELETE\s+FROM|UPDATE(?:\s+ONLY)?)\s+model_provider_grants\b`)

// TestGrantWritersAreOrderPinnedOrExempt: every statement that writes the grants table is the write of
// a grantCallOrderPins entry, and neither exempt writer names the grants table in SQL.
func TestGrantWritersAreOrderPinnedOrExempt(t *testing.T) {
	pinned := map[string]bool{}
	for _, pin := range grantCallOrderPins {
		for _, w := range pin.writes {
			pinned[w] = true
		}
	}
	stmts := statementsOfFile(t)
	for name, stmt := range stmts {
		if grantWriteRE.MatchString(stmt) && !pinned[name] {
			t.Errorf("%s writes the grants table but is not the write of a grantCallOrderPins entry", name)
		}
	}
	for name := range pinned {
		if name == "SetOperatorAllUsers" {
			continue
		}
		if !grantWriteRE.MatchString(stmts[name]) {
			t.Errorf("%s is pinned as a grant writer but does not write the grants table", name)
		}
	}
	for _, name := range grantWriterExemptions {
		stmt, ok := stmts[name]
		if !ok {
			t.Errorf("exempt grant writer %s is not a statement in the queries file", name)
		}
		if strings.Contains(strings.ToLower(stmt), grantsTableMarker) {
			t.Errorf("%s must stay an exempt writer that never names the grants table", name)
		}
	}
	if !grantWriteRE.MatchString("DELETE FROM model_provider_grants WHERE true") || grantWriteRE.MatchString("SELECT 1 FROM model_provider_grants") {
		t.Error("grantWriteRE is not the writer detector it claims to be")
	}
}

// callOrderViolations reads the executable selector calls of pin.fn (comments cannot satisfy it).
func callOrderViolations(source string, pin callOrderPin) []string {
	file, err := parser.ParseFile(token.NewFileSet(), pin.file, source, 0)
	if err != nil {
		return []string{pin.file + ": does not parse: " + err.Error()}
	}
	var out []string
	var calls []string
	found := false
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != pin.fn {
			continue
		}
		found = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if ok && (slices.Contains(pin.locks, method.Sel.Name) || slices.Contains(pin.writes, method.Sel.Name)) {
				if id, ok := method.X.(*ast.Ident); !ok || id.Name != "q" {
					out = append(out, pin.fn+": "+method.Sel.Name+" must use the transaction queries q")
				}
				calls = append(calls, method.Sel.Name)
			}
			return true
		})
	}
	if !found {
		return []string{pin.file + ": no function " + pin.fn}
	}
	var gotLocks []string
	lastLock, firstWrite, writes := -1, len(calls), 0
	for i, c := range calls {
		if slices.Contains(pin.locks, c) {
			gotLocks = append(gotLocks, c)
			lastLock = i
		} else {
			writes++
			firstWrite = min(firstWrite, i)
		}
	}
	if !slices.Equal(gotLocks, pin.locks) {
		out = append(out, pin.fn+": locks called "+strings.Join(gotLocks, ", ")+"; want exactly, in order: "+strings.Join(pin.locks, ", "))
	}
	if writes == 0 {
		out = append(out, pin.fn+": calls none of "+strings.Join(pin.writes, ", "))
	}
	if writes > 0 && firstWrite < lastLock {
		out = append(out, pin.fn+": a write is called before the last lock")
	}
	return out
}

func checkCallOrder(t *testing.T, source string, pin callOrderPin, wantOK bool) {
	t.Helper()
	got := callOrderViolations(source, pin)
	for _, v := range got {
		if strings.Contains(v, "does not parse") {
			t.Fatalf("%s %s: the mutant does not parse, so it proves nothing: %s", pin.file, pin.fn, v)
		}
	}
	if (len(got) == 0) != wantOK {
		t.Fatalf("%s %s: violations = %v, want ok=%v", pin.file, pin.fn, got, wantOK)
	}
}

func TestCustodyCallOrderPinFiresOnItsCanaries(t *testing.T) {
	pin := callOrderPin{handlerKey, "put", []string{"LockEdit", "LockKey"}, []string{"Insert", "Replace"}}
	wrap := func(body string) string { return "package handler\nfunc put() {\n" + body + "\n}\n" }
	for _, c := range []struct {
		name, body string
		ok         bool
	}{
		{"in order", "q.LockEdit()\nq.LockKey()\nq.Insert()", true},
		{"either write", "q.LockEdit()\nq.LockKey()\nif x {\nq.Replace()\n} else {\nq.Insert()\n}", true},
		{"a read between the locks", "q.LockEdit()\nq.Get()\nq.LockKey()\nq.Insert()", true},
		{"inside a closure", "run(func() {\nq.LockEdit()\nq.LockKey()\nq.Insert()\n})", true},
		{"key before the definition", "q.LockKey()\nq.LockEdit()\nq.Insert()", false},
		{"write before the key lock", "q.LockEdit()\nq.Insert()\nq.LockKey()", false},
		{"no key lock", "q.LockEdit()\nq.Insert()", false},
		{"no definition lock", "q.LockKey()\nq.Insert()", false},
		{"no write", "q.LockEdit()\nq.LockKey()", false},
		{"a lock twice", "q.LockEdit()\nq.LockKey()\nq.LockKey()\nq.Insert()", false},
		{"a comment is not a call", "q.LockEdit()\n// q.LockKey()\nq.Insert()", false},
		{"not the transaction queries", "q.LockEdit()\nh.q.LockKey()\nq.Insert()", false},
	} {
		t.Run(c.name, func(t *testing.T) { checkCallOrder(t, wrap(c.body), pin, c.ok) })
	}
	checkCallOrder(t, "package handler\nfunc other() {}\n", pin, false)
}

// TestPinnedClassesCarryExactText: a recipient, shared-admin or custody entry without its exact text
// would only be held to the fragment rules, which a widening that keeps the fragment passes.
func TestPinnedClassesCarryExactText(t *testing.T) {
	stmts := statementsOfFile(t)
	for name, e := range visibilityTable {
		switch e.class {
		case classVIS, classShared, classOperatorCustody, classOperatorGrant:
			if e.exact == "" {
				t.Errorf("%s: no exact text pinned", name)
			} else if e.exact != stmts[name] {
				t.Errorf("%s: pinned exact text differs from queries/model_providers.sql", name)
			}
		}
	}
	for name := range exactSQL {
		if _, ok := visibilityTable[name]; !ok {
			t.Errorf("exactSQL[%s] has no visibilityTable entry", name)
		}
	}
	// The identity-only freeze lock is pinned exactly too (PRD #5028 M2): it is not a recipient class, but a
	// re-added ownership or mode conjunct would silently turn the Codex organization-funded freeze back into a
	// missing-definition refusal.
	if lock := visibilityTable["LockSelectedProviderForFreeze"]; lock.exact == "" || lock.exact != stmts["LockSelectedProviderForFreeze"] {
		t.Error("LockSelectedProviderForFreeze: no exact text pinned, or it differs from queries/model_providers.sql")
	}
}

func statementsOfFile(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("queries/model_providers.sql")
	if err != nil {
		t.Fatal(err)
	}
	return statementsOf(string(raw))
}

// fileWith rebuilds the query file from its normalized statements with one statement edited, so a
// canary mutates the real text. The edit must change the statement.
func fileWith(t *testing.T, name string, edit func(string) string) string {
	t.Helper()
	stmts := statementsOfFile(t)
	names := make([]string, 0, len(stmts))
	for n := range stmts {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		text := stmts[n]
		if n == name {
			mutated := edit(text)
			if mutated == text {
				t.Fatalf("canary edit left %s unchanged", name)
			}
			text = mutated
		}
		b.WriteString("-- name: " + n + " :one\n" + text + "\n\n")
	}
	if _, ok := stmts[name]; !ok {
		t.Fatalf("canary names unknown statement %s", name)
	}
	return b.String()
}

// TestOperatorCustodyPinFiresOnItsCanaries mutates the REAL statements, one defect each, and requires
// the classifier to name it. The control (the unmutated file) is clean in
// TestModelProviderQueriesAreVisibilityClassified, so a pass here cannot mean the scan matched nothing.
func TestOperatorCustodyPinFiresOnItsCanaries(t *testing.T) {
	const exact = "statement text differs from its pinned exact text"
	repl := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	// replLast edits the LAST occurrence: the Codex part of an engine-split statement follows its Claude part.
	replLast := func(old, new string) func(string) string {
		return func(s string) string {
			i := strings.LastIndex(s, old)
			if i < 0 {
				return s
			}
			return s[:i] + new + s[i+len(old):]
		}
	}
	cases := []struct {
		name, stmt string
		edit       func(string) string
		want       string
	}{
		{"LockModelProviderForShare ORs true", "LockModelProviderForShare", repl(" FOR SHARE OF p", " OR true FOR SHARE OF p"), exact},
		{"ListVisibleProviders predicate made optional", "ListVisibleProviders", repl("WHERE (p.owner_user_id", "WHERE @everyone::bool OR (p.owner_user_id"), exact},
		{"GetVisibleProviderForUse widened to operator mode", "GetVisibleProviderForUse", repl("p.credential_mode = 'per_user_key'", "p.credential_mode IN ('per_user_key', 'operator_key')"), exact},
		{"LockSharedModelProviderForEdit ORs true", "LockSharedModelProviderForEdit", repl(" FOR NO KEY UPDATE", " OR true FOR NO KEY UPDATE"), exact},
		{"CountSharedModelProviders ORs true", "CountSharedModelProviders", repl("'operator_key')", "'operator_key') OR true"), exact},
		{"the sink admits a disabled key", "GetOperatorProviderKeyForTest", repl("AND disabled_at IS NULL", "AND disabled_at IS NULL OR disabled_at IS NOT NULL"), exact},
		{"the sink drops the provider_id bind", "GetOperatorProviderKeyForTest", repl(" AND provider_id = @provider_id", ""), "lacks required text"},
		{"the write lock projects ciphertext", "LockOperatorProviderKeyForWrite", repl("SELECT id, key_rev", "SELECT id, ciphertext, key_rev"), "names the sealed key"},
		{"the probe snapshot lookup names the sealed key", "GetOperatorProviderForTest", repl("cust.id AS key_id", "cust.ciphertext AS key_id"), "names the sealed key"},
		{"admin get projects to_jsonb(cust)", "GetSharedModelProviderAdmin", repl("cust.set_at AS operator_key_set_at", "to_jsonb(cust) AS operator_key_set_at"), "projects custody internals"},
		{"admin get projects cust.*", "GetSharedModelProviderAdmin", repl("cust.set_at AS operator_key_set_at", "cust.*"), "projects custody internals"},
		{"admin list projects cust.key_rev", "ListSharedModelProvidersAdmin", repl("cust.set_at AS operator_key_set_at", "cust.key_rev AS operator_key_set_at"), "projects custody internals"},
		{"admin get drops the evidence retirement predicate", "GetSharedModelProviderAdmin", repl(" AND p.retired_at IS NULL LEFT JOIN", " LEFT JOIN"), exact},
		{"admin list drops the evidence retirement predicate", "ListSharedModelProvidersAdmin", repl(" AND p.retired_at IS NULL LEFT JOIN", " LEFT JOIN"), exact},
		{"Enable without nextval", "EnableOperatorProviderKey", repl("SET disabled_at = NULL, key_rev = nextval('model_provider_operator_key_rev_seq')", "SET disabled_at = NULL"), "custody UPDATE does not assign"},
		{"Disable without nextval", "DisableOperatorProviderKey", repl(", key_rev = nextval('model_provider_operator_key_rev_seq')", ""), "custody UPDATE does not assign"},
		{"the Test lookup loses the operator scope", "GetOperatorProviderForTest", repl("p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'", "p.id IS NOT NULL"), "lacks required text"},
		{"admin get narrowed to the single-mode scope", "GetSharedModelProviderAdmin", func(s string) string {
			return strings.ReplaceAll(s, "p.credential_mode IN ('per_user_key', 'operator_key')", "p.credential_mode = 'per_user_key'")
		}, "lacks required text p.owner_user_id IS NULL AND p.credential_mode IN ('per_user_key', 'operator_key')"},
		{"admin get projects the grantees", "GetSharedModelProviderAdmin", repl(grantCountSubquery, grantCountSubquery+", (SELECT array_agg(g.user_id) FROM model_provider_grants g WHERE g.provider_id = p.id) AS grantees"), "names the grants table beyond the named_grant_count subquery"},
		{"admin list counts grants without the provider bind", "ListSharedModelProvidersAdmin", repl("g.provider_id = p.id)::bigint AS named_grant_count", "g.user_id IS NOT NULL)::bigint AS named_grant_count"), "names the grants table beyond the named_grant_count subquery"},
		{"the user lock peeks at grants", "LockUserForGrant", repl("FOR KEY SHARE", "AND EXISTS (SELECT 1 FROM model_provider_grants) FOR KEY SHARE"), "names the grants table outside classOperatorGrant"},
		{"a recipient reader peeks at grants", "LockVisibleProviderForEvidence", repl("FOR SHARE OF p", "AND EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id) FOR SHARE OF p"), "names the grants table outside classOperatorGrant"},
		{"the revision prune writes grants", "PruneSharedModelProviderRevisions", repl("AND NOT EXISTS (", "AND NOT EXISTS (SELECT 1 FROM model_provider_grants WHERE provider_id = rev.provider_id) AND NOT EXISTS ("), "names the grants table outside classOperatorGrant"},
		{"grant delete loses its provider bind", "DeleteModelProviderGrant", repl("provider_id = @provider_id AND ", ""), "lacks required text"},
		{"grant insert upserts instead of doing nothing", "InsertModelProviderGrant", repl("ON CONFLICT DO NOTHING", "ON CONFLICT (provider_id, user_id) DO UPDATE SET user_id = EXCLUDED.user_id"), "lacks required text"},
		{"all-users switch widened to a personal definition", "SetOperatorAllUsers", repl("credential_mode = 'operator_key'", "credential_mode IN ('per_user_key', 'operator_key')"), exact},
		{"a recipient reader widened to both modes", "LockVisibleProviderForEvidence", repl("p.credential_mode = 'per_user_key'", "p.credential_mode IN ('per_user_key', 'operator_key')"), exact},
		// PRD #4540 M2 R5 (a)-(b): the grant-aware recipient class, its select lock and the custody status join.
		{"GetVisibleProviderForUse drops the grant term", "GetVisibleProviderForUse", repl(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid)", ""), "lacks the exact R5 (a) predicate"},
		{"ListVisibleProviders drops the grant term", "ListVisibleProviders", repl(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid)", ""), "lacks the exact R5 (a) predicate"},
		{"the select lock drops the grant term", "LockProviderForSelect", repl(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid)", ""), "lacks the exact R5 (a) predicate"},
		{"the freeze lock weakens to FOR KEY SHARE", "LockSelectedProviderForFreeze", repl("FOR SHARE OF p", "FOR KEY SHARE OF p"), "lacks required text FOR SHARE OF p"},
		{"the freeze lock drops the engine check", "LockSelectedProviderForFreeze", repl("JOIN model_providers p ON p.engine = @engine AND", "JOIN model_providers p ON"), "lacks required text JOIN model_providers p ON p.engine = @engine"},
		// PRD #5028 M2: the freeze lock is identity-only for both engines. Re-adding the M1 Codex fence (an owner or
		// mode conjunct) is refused, by the forbidden-text rule and by the exact pin.
		{"the freeze lock re-adds the M1 Codex owner conjunct", "LockSelectedProviderForFreeze", repl(" WHERE u.id = @user_id::uuid", " AND (@engine::text = 'claude' OR p.owner_user_id = u.id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key')) WHERE u.id = @user_id::uuid"), "contains forbidden text owner_user_id"},
		{"the freeze lock re-adds a mode-only term", "LockSelectedProviderForFreeze", repl(" WHERE u.id = @user_id::uuid", " AND p.credential_mode = 'operator_key' WHERE u.id = @user_id::uuid"), "contains forbidden text credential_mode"},
		{"the freeze lock gains a grant term", "LockSelectedProviderForFreeze", repl(" WHERE u.id = @user_id::uuid", " AND (p.operator_all_users OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)) WHERE u.id = @user_id::uuid"), "contains forbidden text model_provider_grants"},
		{"the freeze lock drops the scope pair", "LockSelectedProviderForFreeze", repl(" AND p.scope_owner_id = CASE @engine::text WHEN 'claude' THEN u.claude_provider_scope_id WHEN 'codex' THEN u.codex_provider_scope_id END", ""), "lacks required text p.scope_owner_id = CASE"},
		{"the select lock weakens to FOR KEY SHARE", "LockProviderForSelect", repl("FOR SHARE OF p", "FOR KEY SHARE OF p"), "lacks required text FOR SHARE OF p"},
		{"run names compare the grant to the provider owner", "ListRunProviderNames", repl("g.user_id = r.user_id", "g.user_id = p.owner_user_id"), "lacks the exact R5 (a) predicate"},
		{"SetUserProviderSource Claude part drops the grant term", "SetUserProviderSource", repl(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)", ""), "claude part lacks the exact R5 (a) predicate"},
		// PRD #5028 M2: the Codex part of the two engine-split statements takes the same R5 (a) predicate as the
		// Claude part, and the four readers carry no engine term in it.
		{"SetUserProviderSource Codex part drops the grant term", "SetUserProviderSource", replLast(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)", ""), "codex part lacks the exact R5 (a) predicate"},
		{"SetUserProviderSource Codex part keeps only the per-user-key rule", "SetUserProviderSource", replLast(" OR (p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND (p.operator_all_users OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)))", ""), "codex part lacks the exact R5 (a) predicate"},
		{"SetUserProviderSource Codex part re-adds a Claude-only engine term", "SetUserProviderSource", replLast("p.credential_mode = 'operator_key' AND (p.operator_all_users", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (p.operator_all_users"), "codex part lacks the exact R5 (a) predicate"},
		{"SetUserProviderSource Claude part re-adds a Claude-only engine term", "SetUserProviderSource", repl("p.credential_mode = 'operator_key' AND (p.operator_all_users", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (p.operator_all_users"), "claude part lacks the exact R5 (a) predicate"},
		{"GetVisibleProviderForUse re-adds a Claude-only engine term", "GetVisibleProviderForUse", repl("p.credential_mode = 'operator_key' AND (p.operator_all_users", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (p.operator_all_users"), "lacks the exact R5 (a) predicate"},
		{"ListVisibleProviders re-adds a Claude-only engine term", "ListVisibleProviders", repl("p.credential_mode = 'operator_key' AND (p.operator_all_users", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (p.operator_all_users"), "lacks the exact R5 (a) predicate"},
		{"the select lock re-adds a Claude-only engine term", "LockProviderForSelect", repl("p.credential_mode = 'operator_key' AND (p.operator_all_users", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (p.operator_all_users"), "lacks the exact R5 (a) predicate"},
		{"ListRunProviderNames re-adds a Claude-only engine term", "ListRunProviderNames", repl("p.credential_mode = 'operator_key' AND (p.operator_all_users", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (p.operator_all_users"), "lacks the exact R5 (a) predicate"},
		{"the resolver Claude part drops the grant term", "GetUserProviderSource", repl(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)", ""), "claude part lacks the exact R5 (a) predicate"},
		{"the resolver Codex part drops the grant term", "GetUserProviderSource", replLast(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = u.id)", ""), "codex part lacks the exact R5 (a) predicate"},
		{"the resolver Codex part re-adds a Claude-only engine term", "GetUserProviderSource", replLast("p.credential_mode = 'operator_key' AND (p.operator_all_users", "p.credential_mode = 'operator_key' AND p.engine = 'claude' AND (p.operator_all_users"), "codex part lacks the exact R5 (a) predicate"},
		{"the resolver Codex denial join drops the scope pair", "GetUserProviderSource", repl(" AND d.scope_owner_id = u.codex_provider_scope_id", ""), "codex part lacks d.scope_owner_id = u.codex_provider_scope_id"},
		{"the resolver Codex part reads the sealed key", "GetUserProviderSource", replLast("cust.disabled_at AS operator_key_disabled_at", "cust.ciphertext AS operator_key_disabled_at"), "the recipient read reaches the sealed key, its setter or the Test evidence"},
		{"the resolver Codex part resolves a personal key for an organization definition", "GetUserProviderSource", replLast(" AND p.credential_mode IS DISTINCT FROM 'operator_key'", ""), exact},
		{"the resolver Codex part projects no custody status", "GetUserProviderSource", replLast("p.credential_mode AS credential_mode", "NULL::text AS credential_mode"), exact},
		{"a recipient list projects the custody key revision", "ListVisibleProviders", repl("cust.disabled_at AS operator_key_disabled_at", "cust.key_rev AS operator_key_disabled_at"), "the recipient read projects custody internals"},
		{"a recipient get projects the custody id", "GetVisibleProviderForUse", repl("cust.disabled_at AS operator_key_disabled_at", "cust.id AS operator_key_disabled_at"), "the recipient read projects custody internals"},
		{"a recipient get projects the sealed key", "GetVisibleProviderForUse", repl("cust.disabled_at AS operator_key_disabled_at", "cust.ciphertext AS operator_key_disabled_at"), "the recipient read reaches the sealed key, its setter or the Test evidence"},
		{"a recipient get projects the setter", "GetVisibleProviderForUse", repl("cust.disabled_at AS operator_key_disabled_at", "cust.set_by AS operator_key_disabled_at"), "the recipient read reaches the sealed key, its setter or the Test evidence"},
		{"a recipient list joins the operator Test evidence", "ListVisibleProviders", repl("LEFT JOIN model_provider_key_test_results t", "LEFT JOIN model_provider_operator_key_test_results t"), "the recipient read reaches the sealed key, its setter or the Test evidence"},
		{"a recipient list projects a grantee", "ListVisibleProviders", repl("cust.disabled_at AS operator_key_disabled_at", "(SELECT g.user_id FROM model_provider_grants g LIMIT 1) AS operator_key_disabled_at"), "names the grants table beyond the exact R5 (a) predicate"},
		{"the resolver Claude join drops the scope pair", "GetUserProviderSource", repl(" AND p.scope_owner_id = u.claude_provider_scope_id", ""), "claude part lacks p.scope_owner_id = u.claude_provider_scope_id"},
		{"the resolver denial join drops the scope pair", "GetUserProviderSource", repl(" AND d.scope_owner_id = u.claude_provider_scope_id", ""), "claude part lacks d.scope_owner_id = u.claude_provider_scope_id"},
		{"the resolver Codex join drops the scope pair", "GetUserProviderSource", repl(" AND p.scope_owner_id = u.codex_provider_scope_id", ""), "codex part lacks p.scope_owner_id = u.codex_provider_scope_id"},
		{"the resolver reads the sealed key", "GetUserProviderSource", repl("cust.disabled_at AS operator_key_disabled_at", "cust.ciphertext AS operator_key_disabled_at"), "the recipient read reaches the sealed key, its setter or the Test evidence"},
		// PRD #4540 M2 R5 (c)-(e), R8, R9: the claim decisions of an organization-funded binding.
		{"the claim sink admits a disabled key", "GetOperatorProviderKeyForClaim", repl("AND disabled_at IS NULL", "AND disabled_at IS NULL OR disabled_at IS NOT NULL"), exact},
		{"the claim sink drops the provider_id bind", "GetOperatorProviderKeyForClaim", repl(" AND provider_id = @provider_id", ""), "lacks required text"},
		{"the claim sink drops the row id bind", "GetOperatorProviderKeyForClaim", repl("WHERE id = @id AND ", "WHERE "), "lacks required text"},
		{"the claim sink drops the key_rev bind", "GetOperatorProviderKeyForClaim", repl(" AND key_rev = @key_rev", ""), "lacks required text"},
		{"the custody identity read projects the sealed key", "GetOperatorProviderKeyIdentity", repl("SELECT id, key_rev", "SELECT id, ciphertext, key_rev"), "names the sealed key"},
		{"the custody identity read drops the provider bind", "GetOperatorProviderKeyIdentity", repl("WHERE provider_id = @provider_id", "WHERE true"), "lacks required text"},
		{"the claim grant read drops the all-users half", "GetOperatorBindingGrant", repl("p.operator_all_users OR ", ""), "lacks required text"},
		{"the claim grant read drops the named-grant half", "GetOperatorBindingGrant", repl(" OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid)", ""), "lacks required text"},
		{"the claim grant read is split into two projected facts", "GetOperatorBindingGrant", repl("(p.operator_all_users OR EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid))::boolean AS granted", "p.operator_all_users AS granted, EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id AND g.user_id = @user_id::uuid) AS named"), "lacks required text"},
		{"the claim grant read compares the grant to another user", "GetOperatorBindingGrant", repl("g.user_id = @user_id::uuid", "g.user_id = p.owner_user_id"), "lacks required text"},
		{"the claim grant read loses the operator scope", "GetOperatorBindingGrant", repl(" AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'", ""), "lacks required text"},
		{"the revision twin gains a grant term", "GetOperatorBindingRevision", repl("AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'", "AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key' AND EXISTS (SELECT 1 FROM model_provider_grants g WHERE g.provider_id = p.id)"), "names the grants table outside classOperatorGrant"},
		{"the revision twin widens to the per-user-key mode", "GetOperatorBindingRevision", repl("p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'", "p.credential_mode IN ('per_user_key', 'operator_key')"), "lacks required text"},
		{"the NOWAIT revision twin loses NOWAIT", "LockOperatorBindingRevisionForKeyShareNowait", repl(" NOWAIT", ""), "lacks required text"},
		{"the NOWAIT revision twin weakens its lock", "LockOperatorBindingRevisionForKeyShareNowait", repl("FOR KEY SHARE OF r NOWAIT", "FOR SHARE OF r NOWAIT"), "lacks required text"},
		{"the plain revision twin gains NOWAIT", "GetOperatorBindingRevision", repl("FOR KEY SHARE OF r;", "FOR KEY SHARE OF r NOWAIT;"), "lacks required text"},
		{"the definition fence weakens to FOR KEY SHARE", "LockOperatorBindingDefinitionForShareNowait", repl("FOR SHARE OF p NOWAIT", "FOR KEY SHARE OF p NOWAIT"), "lacks required text"},
		{"the inherit fence weakens to FOR KEY SHARE", "LockOperatorBindingDefinitionForInherit", repl("FOR SHARE OF p", "FOR KEY SHARE OF p"), "lacks required text"},
		{"the inherit fence gains NOWAIT", "LockOperatorBindingDefinitionForInherit", repl("FOR SHARE OF p;", "FOR SHARE OF p NOWAIT;"), "lacks required text"},
		{"the inherit fence loses the operator scope", "LockOperatorBindingDefinitionForInherit", repl("AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'", ""), "lacks required text"},
		{"the definition fence loses NOWAIT", "LockOperatorBindingDefinitionForShareNowait", repl(" NOWAIT", ""), "lacks required text"},
		{"the definition fence loses the operator scope", "LockOperatorBindingDefinitionForShareNowait", repl("AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'", ""), "lacks required text"},
		{"the per-user-key revision read widens to the operator mode", "GetModelProviderRevisionForOwner", repl("p.credential_mode = 'per_user_key'", "p.credential_mode IN ('per_user_key', 'operator_key')"), exact},
		{"the per-user-key NOWAIT revision read widens to the operator mode", "LockProviderBindingRevisionForKeyShareNowait", repl("p.credential_mode = 'per_user_key'", "p.credential_mode IN ('per_user_key', 'operator_key')"), exact},
	}
	for _, c := range cases {
		got := strings.Join(visibilityViolations(fileWith(t, c.stmt, c.edit), visibilityTable), "\n")
		if !strings.Contains(got, c.stmt+": ") || !strings.Contains(got, c.want) {
			t.Errorf("%s: violations %q do not name %s with %q", c.name, got, c.stmt, c.want)
		}
	}
	for _, m := range adminCountMust {
		if strings.Contains(m, "credential_mode = 'per_user_key'") {
			t.Errorf("adminCountMust keeps the single-mode literal: %q", m)
		}
	}
}

// custodyTableMarker is the stem of both organization-key tables and their sequence. Only the reviewed
// custody statements in queries/model_providers.sql (and the migrations) may name it.
const custodyTableMarker = "model_provider_operator_key"

// custodyOutOfFileViolations returns each file that names the custody tables: the production Go files
// and every other queries/*.sql. It is a pure function over already-filtered inputs so its negative
// test can feed it a synthetic offender; the production walk is TestOperatorCustodyIsNamedOnlyInItsQueryFile.
func custodyOutOfFileViolations(goFiles, otherQueries map[string]string) []string {
	var out []string
	for path, src := range goFiles {
		if strings.Contains(strings.ToLower(src), custodyTableMarker) {
			out = append(out, path+": production Go names an organization key table")
		}
	}
	for path, src := range otherQueries {
		if strings.Contains(strings.ToLower(src), custodyTableMarker) {
			out = append(out, path+": a query file other than model_providers.sql names an organization key table")
		}
	}
	sort.Strings(out)
	return out
}

func TestOperatorCustodyIsNamedOnlyInItsQueryFile(t *testing.T) {
	other := map[string]string{}
	paths, err := filepath.Glob("queries/*.sql")
	if err != nil || len(paths) == 0 {
		t.Fatalf("glob queries: %v (%d files)", err, len(paths))
	}
	for _, f := range paths {
		if filepath.Base(f) == "model_providers.sql" {
			continue
		}
		raw, err := os.ReadFile(f) //nolint:gosec // G304: f comes from a Glob over this package's own queries dir, not from input.
		if err != nil {
			t.Fatal(err)
		}
		other[f] = string(raw)
	}
	if got := custodyOutOfFileViolations(productionGoFiles(t), other); len(got) != 0 {
		t.Fatalf("organization key tables named outside queries/model_providers.sql:\n  %s", strings.Join(got, "\n  "))
	}
}

// TestCustodyOutOfFileScanFiresAndIgnoresTestsAndGeneratedFiles: a synthetic production file and a
// synthetic other query file each fail, and the production filter drops tests and generated files, so
// a green walk cannot mean it saw nothing.
func TestCustodyOutOfFileScanFiresAndIgnoresTestsAndGeneratedFiles(t *testing.T) {
	got := custodyOutOfFileViolations(
		map[string]string{"handler/leak.go": `q := "SELECT ciphertext FROM model_provider_operator_keys"`, "handler/ok.go": "package handler"},
		map[string]string{"queries/other.sql": "SELECT 1 FROM model_provider_operator_key_test_results;", "queries/fine.sql": "SELECT 1;"})
	if len(got) != 2 || !strings.HasPrefix(got[0], "handler/leak.go: ") || !strings.HasPrefix(got[1], "queries/other.sql: ") {
		t.Fatalf("violations = %q, want the two synthetic offenders only", got)
	}
	got = custodyOutOfFileViolations(
		map[string]string{"handler/upper.go": `q := "SELECT 1 FROM MODEL_PROVIDER_OPERATOR_KEYS"`},
		map[string]string{"queries/mixed.sql": "SELECT 1 FROM Model_Provider_Operator_Key_Test_Results;"})
	if len(got) != 2 || !strings.HasPrefix(got[0], "handler/upper.go: ") || !strings.HasPrefix(got[1], "queries/mixed.sql: ") {
		t.Fatalf("upper and mixed case violations = %q, want both offenders", got)
	}
	for name, want := range map[string]bool{
		"providers_admin.go":      true,
		"providers_admin_test.go": false,
		"model_providers.sql.go":  false,
		"notes.txt":               false,
	} {
		if isProductionGoFile(name) != want {
			t.Errorf("isProductionGoFile(%q) = %t, want %t", name, !want, want)
		}
	}
}

// grantsOutOfFileViolations returns each file that names the grants table: the production Go files
// (except the grant handler, see below) and every query file other than model_providers.sql. Its test
// feeds it a synthetic offender.
func grantsOutOfFileViolations(goFiles, otherQueries map[string]string) []string {
	var out []string
	for path, src := range goFiles {
		// The grant handler's one exemption is the quoted foreign-key constraint literal it maps to
		// user_not_found; any other mention of the table there (raw SQL, say) is still flagged.
		if path == handlerGrants {
			src = strings.ReplaceAll(src, `"`+grantsUserFKConstraintLiteral+`"`, "")
		}
		if strings.Contains(strings.ToLower(src), grantsTableMarker) {
			out = append(out, path+": production Go names the grants table")
		}
	}
	for path, src := range otherQueries {
		if strings.Contains(strings.ToLower(src), grantsTableMarker) {
			out = append(out, path+": a query file other than model_providers.sql names the grants table")
		}
	}
	sort.Strings(out)
	return out
}

// grantsUserFKConstraintLiteral is the one string naming the grants table that the grant handler may carry.
const grantsUserFKConstraintLiteral = "model_provider_grants_user_id_fkey"

func TestGrantsTableIsNamedOnlyInItsQueryFile(t *testing.T) {
	other := map[string]string{}
	paths, err := filepath.Glob("queries/*.sql")
	if err != nil || len(paths) == 0 {
		t.Fatalf("glob queries: %v (%d files)", err, len(paths))
	}
	for _, f := range paths {
		if filepath.Base(f) == "model_providers.sql" {
			continue
		}
		raw, err := os.ReadFile(f) //nolint:gosec // G304: f comes from a Glob over this package's own queries dir, not from input.
		if err != nil {
			t.Fatal(err)
		}
		other[f] = string(raw)
	}
	if got := grantsOutOfFileViolations(productionGoFiles(t), other); len(got) != 0 {
		t.Fatalf("the grants table is named outside queries/model_providers.sql:\n  %s", strings.Join(got, "\n  "))
	}
	got := grantsOutOfFileViolations(
		map[string]string{"handler/leak.go": `q := "SELECT user_id FROM Model_Provider_Grants"`, "handler/ok.go": "package handler"},
		map[string]string{"queries/other.sql": "SELECT 1 FROM model_provider_grants;", "queries/fine.sql": "SELECT 1;"})
	if len(got) != 2 || !strings.HasPrefix(got[0], "handler/leak.go: ") || !strings.HasPrefix(got[1], "queries/other.sql: ") {
		t.Fatalf("synthetic offenders: violations = %q, want the two offenders only", got)
	}
	// The grant handler may carry the constraint literal and nothing else naming the table.
	if got := grantsOutOfFileViolations(map[string]string{handlerGrants: `const c = "` + grantsUserFKConstraintLiteral + `"`}, nil); len(got) != 0 {
		t.Errorf("the constraint literal alone was flagged: %q", got)
	}
	if got := grantsOutOfFileViolations(map[string]string{handlerGrants: `const c = "` + grantsUserFKConstraintLiteral + `"; q := "SELECT 1 FROM model_provider_grants"`}, nil); len(got) != 1 {
		t.Errorf("raw SQL naming the grants table in the grant handler = %q, want one violation", got)
	}
}
