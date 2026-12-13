package evalsvc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalsvc/evalsvctest"
	"github.com/vtmocanu/uzi/api/internal/forgecred"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/uzidocs"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// operator_provider_grade_livedb_test.go is issue #4900's organization-funded (operator_key) REVIEWER lifecycle
// against a real Postgres: the freeze at Create, the re-validation at Confirm and at grade admission, the claim,
// and the grader-input fence, through the public Service calls (Create, Confirm, Advance, ReadGradeInput,
// IngestGradeResult, Maintain) and, where a delivered key matters, the real workersvc claim path (Claim).
// The oracles are the stored pin, run and grade rows, the statement trace with its arguments, a second
// connection's view of uncommitted work, and pg_stat_activity for a call that waits on a lock. The trial
// candidates of every reviewer scenario are vendor-funded, so a change to the reviewer's definition never
// touches trial admission (the holdout test at the end uses organization-funded candidates on purpose). Run
// it via ./e2e/run-store-it.sh.

const (
	opAdmitGradeStmt  = "-- name: AdmitLeadEvalGrade"
	opSkipGradeStmt   = "-- name: RecordSkippedEvalGrade"
	opSkipPrefStmt    = "-- name: RecordSkippedEvalPreference"
	workerRowLockStmt = "-- name: GetWorkerForUpdate"
	opShareNowaitStmt = "-- name: LockOperatorBindingDefinitionForShareNowait"
	opRevisionStmt    = "-- name: GetOperatorBindingRevision"
	opPairwisePref    = `{"rubric_version":1,"preference":"X"}`
	opRefused         = "reviewer_unavailable"
)

// opGradeCaps is every capability a worker needs for the grades of these scenarios, Claude and Codex, single and
// pairwise. provider_model_effort_v1 is there because the reviewer revisions of the effort scenarios carry a
// per-model effort key (issue #5115 D5), which the claim offers only to a worker advertising it.
var opGradeCaps = []string{"eval_grade_v1", "eval_grade_provider_v1", "eval_grade_pairwise_v1",
	"claude_provider_v1", "claude_provider_judge_v1", "codex_harness_v1", "codex_runtime_v2", "codex_runtime_v3", "codex_runtime_v4",
	"codex_provider_v1", "codex_provider_checker_v1", "provider_model_effort_v1"}

// opCustodyLimit is the custody hold limit reader of the claim service.
type opCustodyLimit int32

func (l opCustodyLimit) CustodyHoldLimit(context.Context) (int32, error) { return int32(l), nil }

type opLead int

const (
	// opLeadOperator is the organization-funded Claude definition as the lead reviewer.
	opLeadOperator opLead = iota
	// opLeadPersonal is the owner's own Claude provider as the lead reviewer.
	opLeadPersonal
	// opLeadVendor has no provider: the owner's default Anthropic credential.
	opLeadVendor
)

type opGradeOpts struct {
	lead               opLead
	codexOperator      bool
	codexLeadWithCross bool
	cross              bool // a Codex lead on a personal provider, and the organization-funded Claude definition as the cross reviewer
	traced             bool // every statement of the service and of the claim path goes through opGrade.tr
}

// opGrade is one eval owner with an organization-funded reviewer: the scenario of the trial tests (owner U1, a
// second user U2 with a named grant, the definition, all-users off), a sealed custody key a real claim can open, a
// worker with the grade capabilities, and a service with grade admission on.
type opGrade struct {
	*opScenario
	t        *testing.T
	opts     opGradeOpts
	pool     *pgxpool.Pool
	tr       *opTracer
	wsvc     *workersvc.Service
	plain    string
	worker   store.Worker
	codex    uuid.UUID
	personal uuid.UUID
	view     View
}

func (e *opEnv) newGrade(t *testing.T, o opGradeOpts) *opGrade {
	t.Helper()
	engine := "claude"
	if o.codexOperator {
		engine = "codex"
	}
	s := e.newScenarioFor(t, engine, "")
	g := &opGrade{t: t, opts: o, pool: e.pool, opScenario: s}
	if o.traced {
		g.tr = &opTracer{}
		g.pool = e.newPool(t, store.WithQueryTracer(g.tr))
	}
	key := sha256.Sum256(s.owner[:])
	box, err := secretbox.New(key[:])
	if err != nil {
		t.Fatal(err)
	}
	g.plain = s.def.seal(box)
	forgeSealed, err := forgecred.Seal(box, "forge-fetch-fixture")
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE forge_connections SET token_ciphertext = $2 WHERE user_id = $1`, s.owner, forgeSealed)
	g.wsvc = workersvc.New(store.New(g.pool), box, workersvc.Params{
		CustodyHoldLimit: opCustodyLimit(8), RunMaxIterations: 10, PlanMaxRevisions: 2, SkillMaxBytes: 65536, SkillsMaxPerRun: 20,
		ProviderAllowedBaseURLs: []string{opBase},
	})
	g.wsvc.SetTxBeginner(g.pool)
	s.resolver = &evalProviderResolver{Service: g.wsvc, allowed: opBase}
	s.svc = New(g.pool, s.src, s.resolver)
	s.svc.SetGradeAdmission(true)
	if o.lead == opLeadPersonal {
		g.personal, _ = e.newPersonalProvider(t, s.owner)
	}
	if o.cross && !o.codexOperator {
		g.codex, _ = e.newPersonalCodexProvider(t, s.owner)
	}
	g.registerWorker()
	return g
}

func (g *opGrade) registerWorker() {
	g.t.Helper()
	id := uuid.New()
	g.env.exec(g.t, `INSERT INTO workers (id, user_id, name, token_hash, status) VALUES ($1, $2, 'grade worker', $3, 'online')`, id, g.owner, id[:])
	g.env.exec(g.t, `UPDATE workers SET protocol_capabilities = $2, snapshot_register_nonce = $3, last_heartbeat_at = now(), online_since = now()
		WHERE id = $1`, id, g.protocolCaps(), "grade-registration-"+id.String())
	w, err := g.env.q.GetWorkerForUpdate(g.t.Context(), id)
	if err != nil {
		g.t.Fatalf("read the worker: %v", err)
	}
	g.worker = w
}

func (g *opGrade) protocolCaps() []string {
	if g.opts.codexOperator {
		return append(append([]string{}, opGradeCaps...), "codex_provider_operator_v1", "codex_provider_operator_eval_v1", "codex_custom_model_v1")
	}
	return opGradeCaps
}

// tracedService is a second service over a traced pool of its own (with grade admission on), so a test can pause,
// cancel or count the statements of one call.
func (g *opGrade) tracedService(opts ...store.PoolOption) (*Service, *opTracer) {
	g.t.Helper()
	tr := &opTracer{}
	pool := g.env.newPool(g.t, append([]store.PoolOption{store.WithQueryTracer(tr)}, opts...)...)
	svc := g.serviceOn(pool)
	svc.SetGradeAdmission(true)
	return svc, tr
}

// request is a two-candidate eval with vendor-funded trials and the reviewer the options name.
func (g *opGrade) request(key string) CreateRequest {
	cands := []Candidate{g.vendor("a"), g.vendor("b")}
	lead := &ReviewerRequest{Harness: "claude", Model: "opus"}
	var cross *ReviewerRequest
	opID := g.def.id
	switch {
	case g.opts.codexOperator:
		codex := &ReviewerRequest{Harness: "codex", Model: "gpt-6-sol", ProviderID: &opID}
		switch {
		case g.opts.codexLeadWithCross:
			cross, lead = lead, codex
		case g.opts.cross:
			cross = codex
		default:
			lead = codex
		}
	case g.opts.cross:
		codex := g.codex
		lead = &ReviewerRequest{Harness: "codex", Model: "gpt-6-sol", Effort: "medium", ProviderID: &codex}
		cross = &ReviewerRequest{Model: "opus", ProviderID: &opID}
	case g.opts.lead == opLeadPersonal:
		personal := g.personal
		lead.ProviderID = &personal
	case g.opts.lead == opLeadOperator:
		lead.ProviderID = &opID
	}
	return CreateRequest{RepoID: g.repo, IssueIID: 9, IdempotencyKey: key, Candidates: cands, LeadReviewer: lead, CrossReviewer: cross}
}

func (g *opGrade) create() View {
	g.t.Helper()
	view, err := g.svc.Create(g.t.Context(), g.owner, g.request(uuid.NewString()))
	if err != nil {
		g.t.Fatalf("create the eval: %v", err)
	}
	g.view = view
	return view
}

func (g *opGrade) confirm(draft View) (View, error) {
	return g.svc.Confirm(g.t.Context(), g.owner, draft.ID, draft.Revision, true, g.opts.cross, true)
}

// start creates and confirms the eval: running, trial 1 admitted.
func (g *opGrade) start() {
	g.t.Helper()
	view, err := g.confirm(g.create())
	if err != nil || view.Status != "running" || len(view.Trials) == 0 || view.Trials[0].RunID == nil {
		g.t.Fatalf("confirm the eval: status=%q err=%v", view.Status, err)
	}
	g.view = view
}

// finishTrial settles trial i as a completed one with an artifact, as the worker's artifact upload and settlement
// would.
func (g *opGrade) finishTrial(i int) {
	g.t.Helper()
	id := g.view.Trials[i].ID
	patch := []byte(fmt.Sprintf("diff --git a/f%d b/f%d\n--- a/f%d\n+++ b/f%d\n@@ -1 +1 @@\n-old\n+new%d\n", i, i, i, i, i))
	g.env.exec(g.t, `UPDATE runs SET status = 'completed', finished_at = clock_timestamp()
		WHERE id = (SELECT run_id FROM eval_trials WHERE id = $1)`, id)
	g.env.exec(g.t, `UPDATE eval_trials SET status = 'completed', finished_at = clock_timestamp(), usage_finalized_at = clock_timestamp(),
		usage_snapshot = '{}', cost_status = 'unreported', artifact_receipt_id = $2, artifact_worker_id = $3, artifact_claim_generation = 1,
		artifact_digest = $4, tree_sha = $5, patch_sha256 = $6, patch = $7, patch_size = $8 WHERE id = $1`,
		id, uuid.New(), uuid.New(), strings.Repeat("b", 64), strings.Repeat("c", 40), fmt.Sprintf("%x", sha256.Sum256(patch)), patch, len(patch))
}

// settleEval moves the eval to grading once no trial is outstanding, as the trial settlement does.
func (g *opGrade) settleEval() {
	g.t.Helper()
	g.env.exec(g.t, `UPDATE evals SET status = 'grading' WHERE id = $1 AND status = 'running' AND NOT EXISTS (
		SELECT 1 FROM eval_trials WHERE eval_id = $1 AND ((status = 'running' OR (status = 'not_started' AND failure_reason IS NULL))
		OR (run_id IS NOT NULL AND usage_finalized_at IS NULL)))`, g.view.ID)
}

func (g *opGrade) advance() {
	g.t.Helper()
	if err := g.svc.Advance(g.t.Context(), g.owner, g.view.ID); err != nil {
		g.t.Fatalf("advance: %v", err)
	}
}

// admitted is a confirmed eval whose trial 1 is complete and whose first grade the next Advance has admitted (the
// same Advance admits trial 2): it returns the grade's run.
func (g *opGrade) admitted() uuid.UUID {
	g.t.Helper()
	g.start()
	g.finishTrial(0)
	g.advance()
	run := g.openGrade()
	g.wantOperatorGradeRun(run)
	return run
}

// openGrade is the one grade run still outstanding.
func (g *opGrade) openGrade() uuid.UUID {
	g.t.Helper()
	rows, err := g.env.pool.Query(g.t.Context(), `SELECT run_id FROM eval_gradings WHERE eval_id = $1 AND run_id IS NOT NULL AND finished_at IS NULL`, g.view.ID)
	if err != nil {
		g.t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(ids) != 1 {
		g.t.Fatalf("outstanding grade runs = %v, err=%v, want exactly one", ids, err)
	}
	return ids[0]
}

// claimSQL claims the admitted grade for the worker by direct writes (the closest existing helper's way,
// claimLifecycleGrade); claim is the real claim path.
func (g *opGrade) claimSQL(run uuid.UUID) {
	g.t.Helper()
	g.env.exec(g.t, `UPDATE runs SET status = 'claimed', claim_generation = 1, worker_id = $2, claimed_at = now() WHERE id = $1`, run, g.worker.ID)
	g.env.exec(g.t, `UPDATE eval_gradings SET claiming_registration_nonce = $2 WHERE run_id = $1`, run, g.worker.SnapshotRegisterNonce)
}

// claim is the worker's poll through the real workersvc claim path.
func (g *opGrade) claim() (*workersvc.ClaimPayload, error) {
	g.t.Helper()
	return g.wsvc.Claim(g.t.Context(), g.worker, nil)
}

func (g *opGrade) read(run uuid.UUID) (GradeInput, error) {
	g.t.Helper()
	return g.svc.ReadGradeInput(g.t.Context(), g.worker, run, 1)
}

func (g *opGrade) ingest(run uuid.UUID, raw []byte) {
	g.t.Helper()
	if err := g.svc.IngestGradeResult(g.t.Context(), g.worker, run, 1, raw); err != nil {
		g.t.Fatalf("ingest the grade result: %v", err)
	}
}

// settleSingle takes an admitted single grade through claim, input and a passing result.
func (g *opGrade) settleSingle(run uuid.UUID) {
	g.t.Helper()
	g.claimSQL(run)
	if _, err := g.read(run); err != nil {
		g.t.Fatalf("read the grade input: %v", err)
	}
	g.ingest(run, gradeTestResult("5"))
}

// toPairwise runs a two-candidate eval to the point where both single lead grades are settled with a pass and the
// next Advance admits the first pairwise comparison.
func (g *opGrade) toPairwise() {
	g.t.Helper()
	g.start()
	g.finishTrial(0)
	g.advance()
	g.settleSingle(g.openGrade())
	g.finishTrial(1)
	g.settleEval()
	g.advance()
	g.settleSingle(g.openGrade())
}

func (g *opGrade) gradeRuns() int {
	g.t.Helper()
	return g.env.count(g.t, `SELECT count(*) FROM runs WHERE user_id = $1 AND kind = 'eval_grade'`, g.owner)
}

// pin reads a reviewer pin's mode, custody id and key_rev out of the stored grade_config JSON.
func (g *opGrade) pin(evalID uuid.UUID, cross bool) (mode, custody *string, keyRev *int64) {
	g.t.Helper()
	from := "grade_config"
	if cross {
		from = "grade_config -> 'cross_binding'"
	}
	if err := g.env.pool.QueryRow(g.t.Context(), `SELECT `+from+` ->> 'provider_key_mode', `+from+` ->> 'provider_key_secret_id',
		(`+from+` ->> 'provider_key_rev')::bigint FROM evals WHERE id = $1`, evalID).Scan(&mode, &custody, &keyRev); err != nil {
		g.t.Fatalf("read the reviewer pin: %v", err)
	}
	return mode, custody, keyRev
}

// pinnedRevision reads the definition revision a reviewer pin froze out of the stored grade_config JSON: the lead's
// lead_provider_revision or the cross reviewer's cross_provider_revision, the references the revision prune reads.
func (g *opGrade) pinnedRevision(evalID uuid.UUID, cross bool) int32 {
	g.t.Helper()
	field := "lead_provider_revision"
	if cross {
		field = "cross_provider_revision"
	}
	var revision *int32
	if err := g.env.pool.QueryRow(g.t.Context(), `SELECT (grade_config ->> $2::text)::int FROM evals WHERE id = $1`, evalID, field).Scan(&revision); err != nil {
		g.t.Fatalf("read the pinned revision %s: %v", field, err)
	}
	if revision == nil {
		g.t.Fatalf("the stored grade_config has no %s", field)
	}
	return *revision
}

// wantPin asserts a frozen reviewer pin: every provider pin records its mode, the key id and the key_rev. An
// organization-funded one names operator_key and the custody row's identity; a per-user-key one names user_key
// and carries its key row.
func (g *opGrade) wantPin(evalID uuid.UUID, cross, operator bool) {
	g.t.Helper()
	mode, custody, keyRev := g.pin(evalID, cross)
	if custody == nil || keyRev == nil {
		g.t.Fatalf("pin (cross=%t) key id recorded %t, key_rev recorded %t, want both", cross, custody != nil, keyRev != nil)
	}
	got := "(none)"
	if mode != nil {
		got = *mode
	}
	if !operator {
		if mode == nil || got != "user_key" {
			g.t.Fatalf("pin (cross=%t) mode = %q, want a per-user-key pin that records provider_key_mode user_key", cross, got)
		}
		return
	}
	if mode == nil || got != "operator_key" || *custody != g.def.custody.String() || *keyRev != g.def.keyRev {
		g.t.Fatalf("pin (cross=%t) mode=%q custody=%s key_rev=%d, want operator_key, custody %s and key_rev %d", cross, got, *custody, *keyRev, g.def.custody, g.def.keyRev)
	}
}

// wantOperatorGradeRun asserts a grade run bound to the organization binding at revision 1 with the custody row's
// identity, and carrying no vendor, override or Codex credential.
func (g *opGrade) wantOperatorGradeRun(runID uuid.UUID) store.Run {
	g.t.Helper()
	run, err := g.env.q.GetRunByID(g.t.Context(), runID)
	if err != nil {
		g.t.Fatal(err)
	}
	engine, model := "claude", "opus"
	if g.opts.codexOperator {
		engine, model = "codex", "gpt-6-sol"
	}
	if run.Kind != "eval_grade" || run.Harness != engine || run.Model.String != model || !run.ModelProviderID.Valid ||
		uuid.UUID(run.ModelProviderID.Bytes) != g.def.id || run.ModelProviderRevision.Int32 != 1 || run.ModelProviderKeyMode.String != "operator_key" ||
		!run.ModelProviderKeySecretID.Valid || uuid.UUID(run.ModelProviderKeySecretID.Bytes) != g.def.custody || run.ModelProviderKeyRev.Int64 != g.def.keyRev {
		g.t.Fatalf("grade run %s kind=%q harness=%q model=%q provider=%v revision=%v mode=%q custody=%v key_rev=%v, want an eval_grade bound to %s revision 1 operator_key custody %s key_rev %d",
			run.ID, run.Kind, run.Harness, run.Model.String, run.ModelProviderID, run.ModelProviderRevision, run.ModelProviderKeyMode.String,
			run.ModelProviderKeySecretID, run.ModelProviderKeyRev, g.def.id, g.def.custody, g.def.keyRev)
	}
	if run.AnthropicSecretID.Valid || run.CredentialOverrideMode.Valid || run.CredentialOverrideSecretID.Valid || run.CodexSecretID.Valid || run.CodexAuthMode.Valid {
		g.t.Fatalf("grade run %s carries a vendor or override credential", run.ID)
	}
	return run
}

// wantDelivered asserts the real claim delivered the grade with the organization binding and its key, and no
// vendor credential.
func (g *opGrade) wantDelivered(payload *workersvc.ClaimPayload, err error, run uuid.UUID) {
	g.t.Helper()
	if err != nil || payload == nil {
		g.t.Fatalf("claim = (delivered=%t, %v), want the grade %s", payload != nil, err, run)
	}
	b := payload.Secrets.Provider
	if payload.RunID != run.String() || payload.Kind != "eval_grade" || payload.EvalGrade == nil || b == nil ||
		payload.Secrets.AnthropicOAuthToken != "" || payload.Secrets.Codex != nil {
		g.t.Fatalf("claim delivered run %s kind %q (grade present %t, provider binding present %t), want the grade %s with the provider binding alone",
			payload.RunID, payload.Kind, payload.EvalGrade != nil, b != nil, run)
	}
	if b.KeyMode != "operator_key" || b.CustodyID != g.def.custody || b.KeyRev != g.def.keyRev || b.ProviderID != g.def.id.String() ||
		b.Revision != 1 || b.BaseURL != opBase || b.Credential != g.plain {
		g.t.Fatalf("binding = mode %q provider %s custody %s key_rev %d revision %d base %q (key matches %t), want the organization binding of %s at %s",
			b.KeyMode, b.ProviderID, b.CustodyID, b.KeyRev, b.Revision, b.BaseURL, b.Credential == g.plain, g.def.id, opBase)
	}
}

// gradeClosure is a grade's stored lifecycle: finished, the reason in its result (empty for a graded result), the
// run's status and whether usage was snapshotted.
func (g *opGrade) gradeClosure(run uuid.UUID) (finished bool, reason, status string, usage bool) {
	g.t.Helper()
	var r *string
	if err := g.env.pool.QueryRow(g.t.Context(), `SELECT g.finished_at IS NOT NULL, g.result ->> 'reason', r.status, g.usage_snapshot IS NOT NULL
		FROM eval_gradings g JOIN runs r ON r.id = g.run_id WHERE g.run_id = $1`, run).Scan(&finished, &r, &status, &usage); err != nil {
		g.t.Fatalf("read the grade of run %s: %v", run, err)
	}
	if r != nil {
		reason = *r
	}
	return finished, reason, status, usage
}

// wantClosed asserts the grade was closed with the reason and no result: finished, its run cancelled.
func (g *opGrade) wantClosed(run uuid.UUID, reason string) {
	g.t.Helper()
	finished, got, status, _ := g.gradeClosure(run)
	if !finished || got != reason || status != "cancelled" {
		g.t.Fatalf("grade of run %s: finished=%t reason=%q run=%q, want finished with reason %q and a cancelled run", run, finished, got, status, reason)
	}
}

// wantRefusedInput asserts a refused grader input: the typed refusal, no input of any kind, the grade closed as an
// unavailable reviewer, and a later read no more than a stale claim.
func (g *opGrade) wantRefusedInput(run uuid.UUID, input GradeInput, err error) {
	g.t.Helper()
	var pgErr *pgconn.PgError
	if !errors.Is(err, ErrCredentialUnavailable) || errors.As(err, &pgErr) {
		g.t.Fatalf("read the grade input = %v, want ErrCredentialUnavailable", err)
	}
	if input.Prompt != "" || len(input.Patch) != 0 || len(input.Artifacts) != 0 || input.BaseSHA != "" || input.TreeSHA != "" || input.Mode != "" {
		g.t.Fatalf("a refused input still carried data: %+v", input)
	}
	g.wantClosed(run, opRefused)
	if _, err := g.read(run); !errors.Is(err, ErrStaleClaim) {
		g.t.Fatalf("a second read of the closed grade = %v, want ErrStaleClaim", err)
	}
}

// wantSkipped asserts the reviewer's grade of the trial was recorded as skipped with the reason, with no run.
func (g *opGrade) wantSkipped(trialID uuid.UUID, reviewer, reason string) {
	g.t.Helper()
	n := g.env.count(g.t, `SELECT count(*) FROM eval_gradings WHERE eval_id = $1 AND trial_id = $2 AND reviewer = $3 AND mode = 'single'
		AND run_id IS NULL AND finished_at IS NOT NULL AND result ->> 'reason' = $4`, g.view.ID, trialID, reviewer, reason)
	if n != 1 {
		g.t.Fatalf("skipped %s grades with reason %q = %d, want one", reviewer, reason, n)
	}
}

// wantGradeRuns asserts how many grade runs the owner has.
func (g *opGrade) wantGradeRuns(want int) {
	g.t.Helper()
	if got := g.gradeRuns(); got != want {
		g.t.Fatalf("grade runs = %d, want %d", got, want)
	}
}

func (g *opGrade) wantTrialAdmitted(i int) {
	g.t.Helper()
	if n := g.env.count(g.t, `SELECT count(*) FROM eval_trials WHERE id = $1 AND run_id IS NOT NULL`, g.view.Trials[i].ID); n != 1 {
		g.t.Fatalf("trial %d has no run, want it admitted", i+1)
	}
}

// singleIdentities counts the single-mode grade rows of the trial's reviewer: the identity (eval, trial, reviewer,
// single, 0).
func (g *opGrade) singleIdentities(trial uuid.UUID, reviewer string) int {
	g.t.Helper()
	return g.env.count(g.t, `SELECT count(*) FROM eval_gradings WHERE eval_id = $1 AND trial_id = $2 AND reviewer = $3 AND mode = 'single' AND comparison_order = 0`,
		g.view.ID, trial, reviewer)
}

// pairIdentities counts a comparison's eval_preferences row (eval, ordinal 1, reviewer, order) and its pairwise
// grade row.
func (g *opGrade) pairIdentities(reviewer string, order int) (prefs, grades int) {
	g.t.Helper()
	prefs = g.env.count(g.t, `SELECT count(*) FROM eval_preferences WHERE eval_id = $1 AND ordinal = 1 AND reviewer = $2 AND comparison_order = $3`, g.view.ID, reviewer, order)
	grades = g.env.count(g.t, `SELECT count(*) FROM eval_gradings WHERE eval_id = $1 AND mode = 'pairwise' AND reviewer = $2 AND comparison_order = $3`, g.view.ID, reviewer, order)
	return prefs, grades
}

type opGradeCounts struct{ runs, gradings, prefs int }

// seen is what a second connection (a plain pool, with a deadline) reads of the eval's grading work: grade runs of
// the owner, grade rows and comparison rows. It never blocks on uncommitted work.
func (g *opGrade) seen() opGradeCounts {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(g.t.Context(), 2*time.Second)
	defer cancel()
	var c opGradeCounts
	if err := g.env.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs WHERE user_id = $1 AND kind = 'eval_grade'),
		(SELECT count(*) FROM eval_gradings WHERE eval_id = $2), (SELECT count(*) FROM eval_preferences WHERE eval_id = $2)`,
		g.owner, g.view.ID).Scan(&c.runs, &c.gradings, &c.prefs); err != nil {
		g.t.Fatalf("the second connection could not read the grading work (it must not block on uncommitted work): %v", err)
	}
	return c
}

// opHoldDefinitionForUpdate takes the definition row FOR UPDATE in a second session and returns its release.
func (g *opGrade) holdDefinitionForUpdate() (release func()) {
	g.t.Helper()
	tx, err := g.env.pool.Begin(g.t.Context())
	if err != nil {
		g.t.Fatal(err)
	}
	if _, err := tx.Exec(g.t.Context(), `SELECT 1 FROM model_providers WHERE id = $1 FOR UPDATE`, g.def.id); err != nil {
		_ = tx.Rollback(g.t.Context())
		g.t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(context.Background()) }
	g.t.Cleanup(release)
	return release
}

func TestEvalOperatorReviewerLiveDB(t *testing.T) {
	env := newOpEnv(t)

	t.Run("granted", func(t *testing.T) {
		t.Run("lead reviewer", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			draft := g.create()
			g.wantPin(draft.ID, false, true)
			if consent := draft.AdmissionSummary.Grading; consent == nil || consent.Endpoint != opBase || consent.LeadProviderRevision == nil ||
				*consent.LeadProviderRevision != 1 || consent.LeadReviewer.ProviderID == nil || *consent.LeadReviewer.ProviderID != g.def.id {
				t.Fatalf("grading consent = %+v, want the organization definition at revision 1 and its endpoint", consent)
			}
			view, err := g.confirm(draft)
			if err != nil || view.Status != "running" || view.Trials[0].RunID == nil {
				t.Fatalf("confirm: status=%q err=%v", view.Status, err)
			}
			g.view = view
			g.finishTrial(0)
			g.advance()
			g.wantTrialAdmitted(1)
			run := g.openGrade()
			g.wantOperatorGradeRun(run)
			payload, err := g.claim()
			g.wantDelivered(payload, err, run)
			input, err := g.read(run)
			if err != nil || len(input.Patch) == 0 || input.BaseSHA == "" || !strings.Contains(input.Prompt, string(input.Patch)) {
				t.Fatalf("grade input = %+v, err=%v, want the frozen artifact", input, err)
			}
			g.ingest(run, gradeTestResult("5"))
			if finished, reason, status, usage := g.gradeClosure(run); !finished || reason != "" || status != "completed" || !usage {
				t.Fatalf("settled grade: finished=%t reason=%q run=%q usage=%t, want a graded result on a completed run with its usage snapshot", finished, reason, status, usage)
			}
		})

		t.Run("cross reviewer behind a Codex lead", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{cross: true})
			draft := g.create()
			g.wantPin(draft.ID, false, false)
			g.wantPin(draft.ID, true, true)
			consent := draft.AdmissionSummary.Grading
			if consent == nil || consent.CrossReviewer == nil || consent.CrossReviewer.Harness != "claude" || consent.CrossEndpoint != opBase ||
				consent.CrossProviderRevision == nil || *consent.CrossProviderRevision != 1 {
				t.Fatalf("grading consent = %+v, want the Claude cross reviewer at revision 1", consent)
			}
			view, err := g.confirm(draft)
			if err != nil || view.Status != "running" {
				t.Fatalf("confirm: status=%q err=%v", view.Status, err)
			}
			g.view = view
			g.finishTrial(0)
			g.advance()
			lead := g.openGrade()
			leadRun, err := g.env.q.GetRunByID(t.Context(), lead)
			if err != nil || leadRun.Harness != "codex" || leadRun.ModelProviderKeyMode.String != "user_key" {
				t.Fatalf("lead grade run: harness=%q mode=%q err=%v, want the Codex lead on its per-user key", leadRun.Harness, leadRun.ModelProviderKeyMode.String, err)
			}
			g.claimSQL(lead)
			leadInput, err := g.read(lead)
			if err != nil || len(leadInput.Patch) == 0 {
				t.Fatalf("lead input = %+v, err=%v", leadInput, err)
			}
			g.ingest(lead, gradeTestResult("5"))
			g.advance()
			cross := g.openGrade()
			g.wantOperatorGradeRun(cross)
			payload, err := g.claim()
			g.wantDelivered(payload, err, cross)
			crossInput, err := g.read(cross)
			if err != nil || !reflect.DeepEqual(leadInput, crossInput) {
				t.Fatalf("the cross reviewer received a different blind input, err=%v", err)
			}
			g.ingest(cross, gradeTestResult("5"))
		})

		// A new per-user pin records user_key (wantPin); the pin of an eval frozen before the organization mode
		// existed has no provider_key_mode at all. Strip the field from the stored pin to be that legacy shape.
		t.Run("a legacy per-user pin with no mode still grades", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{lead: opLeadPersonal})
			draft := g.create()
			g.wantPin(draft.ID, false, false)
			env.exec(t, `UPDATE evals SET grade_config = grade_config - 'provider_key_mode' WHERE id = $1`, draft.ID)
			mode, custody, keyRev := g.pin(draft.ID, false)
			if mode != nil || custody == nil || keyRev == nil {
				t.Fatalf("precondition: mode present %t, key id present %t, key_rev present %t, want the mode stripped and the key row kept", mode != nil, custody != nil, keyRev != nil)
			}
			view, err := g.confirm(draft)
			if err != nil || view.Status != "running" {
				t.Fatalf("confirm: status=%q err=%v", view.Status, err)
			}
			g.view = view
			g.finishTrial(0)
			g.advance()
			run := g.openGrade()
			r, err := g.env.q.GetRunByID(t.Context(), run)
			if err != nil || r.ModelProviderKeyMode.String != "user_key" || !r.ModelProviderID.Valid || uuid.UUID(r.ModelProviderID.Bytes) != g.personal {
				t.Fatalf("grade run mode=%q provider=%v err=%v, want the owner's own provider on user_key", r.ModelProviderKeyMode.String, r.ModelProviderID, err)
			}
			g.claimSQL(run)
			if input, err := g.read(run); err != nil || len(input.Patch) == 0 {
				t.Fatalf("legacy per-user pin with no mode: input = %+v, err=%v", input, err)
			}
			g.ingest(run, gradeTestResult("5"))
		})
	})

	// The same changes judged on the cross_binding pin of a Codex lead's eval: the lead's grade settles first, and
	// the organization-funded cross reviewer is then admitted, claimed and read.
	t.Run("cross reviewer lifecycle", func(t *testing.T) {
		toCross := func(g *opGrade) {
			g.start()
			g.finishTrial(0)
			g.advance()
			g.settleSingle(g.openGrade())
		}
		t.Run("revoked before the grader input", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{cross: true})
			toCross(g)
			g.advance()
			cross := g.openGrade()
			g.wantOperatorGradeRun(cross)
			g.claimSQL(cross)
			g.def.revoke(g.owner)
			g.def.wantGranted(g.other, true)
			input, err := g.read(cross)
			g.wantRefusedInput(cross, input, err)
		})
		t.Run("revoked before grade admission", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{cross: true})
			toCross(g)
			g.def.revoke(g.owner)
			g.advance()
			g.wantSkipped(g.view.Trials[0].ID, "cross", opRefused)
			g.wantGradeRuns(1)
			g.def.wantGranted(g.other, true)
		})
		t.Run("retired before confirm", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{cross: true})
			draft := g.create()
			g.def.retire()
			if _, err := g.confirm(draft); !errors.Is(err, ErrAdmissionChanged) {
				t.Fatalf("confirm = %v, want ErrAdmissionChanged", err)
			}
			g.wantDraftUntouched(t, draft)
		})
		t.Run("key disabled after claim delivery", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{cross: true})
			toCross(g)
			g.advance()
			cross := g.openGrade()
			payload, err := g.claim()
			g.wantDelivered(payload, err, cross)
			g.def.disableKey()
			input, err := g.read(cross)
			g.wantRefusedInput(cross, input, err)
		})
	})

	// The pin freezes a definition revision and an admin edit prunes the revisions nothing references. The trials
	// of these scenarios are vendor-funded, so no candidate and no run references the reviewer's revision: the
	// eval's own reviewer reference (grade_config's lead or cross provider revision) is the only thing that keeps
	// it alive until its grade is admitted. The second edit shows the prune is live: the intermediate revision
	// nothing references is deleted while the pinned one is not.
	t.Run("an admin edit keeps the reviewer's frozen revision", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			opts  opGradeOpts
			cross bool
		}{
			{"lead reviewer", opGradeOpts{}, false},
			{"cross reviewer behind a Codex lead", opGradeOpts{cross: true}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := env.newGrade(t, tc.opts)
				draft := g.create()
				g.wantPin(draft.ID, tc.cross, true)
				if got := g.pinnedRevision(draft.ID, tc.cross); got != 1 {
					t.Fatalf("the pin froze revision %d, want the definition's first revision", got)
				}
				if got := g.def.edit(); got != 2 {
					t.Fatalf("the first edit committed revision %d, want 2", got)
				}
				if n := g.def.prune(); n != 0 || !g.def.hasRevision(1) || !g.def.hasRevision(2) {
					t.Fatalf("prune after the first edit deleted %d revisions, revisions 1/2 present %t/%t, want none deleted: revision 1 is pinned and revision 2 is current",
						n, g.def.hasRevision(1), g.def.hasRevision(2))
				}
				if got := g.def.edit(); got != 3 {
					t.Fatalf("the second edit committed revision %d, want 3", got)
				}
				if n := g.def.prune(); n != 1 || g.def.hasRevision(2) || !g.def.hasRevision(1) || !g.def.hasRevision(3) {
					t.Fatalf("prune after the second edit deleted %d revisions, revisions 1/2/3 present %t/%t/%t, want only the unreferenced revision 2 deleted",
						n, g.def.hasRevision(1), g.def.hasRevision(2), g.def.hasRevision(3))
				}
				if got := g.pinnedRevision(draft.ID, tc.cross); got != 1 {
					t.Fatalf("after the edits the pin names revision %d, want revision 1 unchanged", got)
				}

				view, err := g.confirm(draft)
				if err != nil || view.Status != "running" {
					t.Fatalf("confirm after the edits: status=%q err=%v, want running at the frozen revision", view.Status, err)
				}
				g.view = view
				g.finishTrial(0)
				g.advance()
				if tc.cross {
					g.settleSingle(g.openGrade())
					g.advance()
				}
				run := g.openGrade()
				// The grade run is bound at the frozen revision (1), not the current one (3), with the custody
				// row's identity.
				g.wantOperatorGradeRun(run)
				payload, err := g.claim()
				g.wantDelivered(payload, err, run)
				input, err := g.read(run)
				if err != nil || len(input.Patch) == 0 {
					t.Fatalf("grader input at the frozen revision = %+v, err=%v, want the frozen artifact", input, err)
				}
			})
		}
	})

	t.Run("revoked", func(t *testing.T) {
		t.Run("before the grader input", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			run := g.admitted()
			g.claimSQL(run)
			g.def.revoke(g.owner)
			g.def.wantGranted(g.other, true)
			input, err := g.read(run)
			g.wantRefusedInput(run, input, err)
		})

		t.Run("before grade admission", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.start()
			g.finishTrial(0)
			g.def.revoke(g.owner)
			g.advance()
			g.wantSkipped(g.view.Trials[0].ID, "lead", opRefused)
			g.wantGradeRuns(0)
			g.wantTrialAdmitted(1)
			g.def.wantGranted(g.other, true)
		})

		// The revoke holds the definition row, so the reviewer's re-validation waits for it and reads the grant
		// after the wait. The trial the same Advance admitted earlier stays committed.
		t.Run("while grade admission waits for the revoke", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.start()
			g.finishTrial(0)
			finish := g.def.beginRevoke(g.owner)
			done := g.advanceAsync(t.Context(), g.svc, g.view.ID)
			env.waitLockWait(t, opDefLockStmt)
			opWantPending(t, done, "while the revoke held the definition")
			g.wantSeen(t, g.view.ID, 1, 1, "running")
			finish()
			if err := opWait(t, done); err != nil {
				t.Fatalf("advance after the revoke committed: %v, want the grade skipped without an error", err)
			}
			g.wantSkipped(g.view.Trials[0].ID, "lead", opRefused)
			g.wantGradeRuns(0)
			g.wantTrialAdmitted(1)
			g.wantSeen(t, g.view.ID, 2, 2, "running")
			g.def.wantGranted(g.other, true)
		})
	})

	t.Run("retired", func(t *testing.T) {
		t.Run("before confirm", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			draft := g.create()
			g.def.retire()
			if _, err := g.confirm(draft); !errors.Is(err, ErrAdmissionChanged) {
				t.Fatalf("confirm = %v, want ErrAdmissionChanged", err)
			}
			g.wantDraftUntouched(t, draft)
		})
		t.Run("after confirm, before grade admission", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.start()
			g.finishTrial(0)
			g.def.retire()
			g.advance()
			g.wantSkipped(g.view.Trials[0].ID, "lead", opRefused)
			g.wantGradeRuns(0)
			g.wantTrialAdmitted(1)
		})
		// The claim and the input never look at retirement: a grade admitted before the retirement finishes.
		t.Run("after grade admission", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			run := g.admitted()
			g.def.retire()
			payload, err := g.claim()
			g.wantDelivered(payload, err, run)
			if input, err := g.read(run); err != nil || len(input.Patch) == 0 {
				t.Fatalf("input after the retirement = %+v, err=%v, want the input", input, err)
			}
			g.ingest(run, gradeTestResult("5"))
		})
	})

	t.Run("changed before the grader input", func(t *testing.T) {
		cases := []struct {
			name  string
			apply func(g *opGrade)
		}{
			{"key rotated", func(g *opGrade) { g.def.rotateKey() }},
			{"destination removed", func(g *opGrade) { g.resolver.allowed = "" }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				g := env.newGrade(t, opGradeOpts{})
				run := g.admitted()
				g.claimSQL(run)
				tc.apply(g)
				input, err := g.read(run)
				g.wantRefusedInput(run, input, err)
			})
		}
	})

	t.Run("changed after claim delivery", func(t *testing.T) {
		cases := []struct {
			name  string
			apply func(g *opGrade)
		}{
			{"key disabled", func(g *opGrade) { g.def.disableKey() }},
			// The admin disable always draws a new key generation too, which the key_rev comparison already
			// refuses; this direct write disables the key in place, so only the enablement check can refuse it.
			{"key disabled without a new key generation", func(g *opGrade) {
				env.exec(g.t, `UPDATE model_provider_operator_keys SET disabled_at = now() WHERE provider_id = $1`, g.def.id)
			}},
			{"custody row deleted and set again under a new id", func(g *opGrade) {
				before := g.def.custody
				g.def.deleteKey()
				g.def.restoreKey()
				if g.def.custody == before {
					g.t.Fatal("the restored custody row kept its id")
				}
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				g := env.newGrade(t, opGradeOpts{})
				run := g.admitted()
				payload, err := g.claim()
				g.wantDelivered(payload, err, run)
				tc.apply(g)
				input, err := g.read(run)
				g.wantRefusedInput(run, input, err)
			})
		}
	})

	// A lock held past ReadGradeInput's bounded retry is an unavailable reviewer, not an error and not a wait.
	t.Run("held past the retry budget", func(t *testing.T) {
		cases := []struct {
			name string
			hold func(g *opGrade) func()
		}{
			{"definition for no key update", func(g *opGrade) func() { return g.def.holdEdit() }},
			{"definition for update", func(g *opGrade) func() { return g.holdDefinitionForUpdate() }},
			{"revision for update", func(g *opGrade) func() { return g.holdRevisionRow(g.t) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				g := env.newGrade(t, opGradeOpts{})
				run := g.admitted()
				g.claimSQL(run)
				svc, tr := g.tracedService()
				release := tc.hold(g)
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				input, err := svc.ReadGradeInput(ctx, g.worker, run, 1)
				g.wantRefusedInput(run, input, err)
				attempts := tr.named(opShareNowaitStmt)
				if len(attempts) != 3 {
					t.Fatalf("definition lock attempts = %d, want the retry budget of 3", len(attempts))
				}
				release()
			})
		}
	})

	t.Run("operational error at grade admission", func(t *testing.T) {
		g := env.newGrade(t, opGradeOpts{})
		g.start()
		g.finishTrial(0)
		svc, tr := g.tracedService(opLockTimeout("200ms"))
		release := g.holdRevisionRow(t)
		err := svc.Advance(t.Context(), g.owner, g.view.ID)
		wantLockTimeout(t, err)
		var failed bool
		for _, stmt := range tr.named(opRevisionStmt) {
			var pgErr *pgconn.PgError
			failed = failed || (errors.As(stmt.err, &pgErr) && pgErr.Code == "55P03")
		}
		if !failed {
			t.Fatal("the lock timeout did not come from the reviewer's revision read inside grade admission")
		}
		if n := g.env.count(t, `SELECT count(*) FROM eval_gradings WHERE eval_id = $1`, g.view.ID); n != 0 {
			t.Fatalf("grade rows after the failed Advance = %d, want none", n)
		}
		if n := g.env.count(t, `SELECT count(*) FROM eval_preferences WHERE eval_id = $1`, g.view.ID); n != 0 {
			t.Fatalf("preference rows after the failed Advance = %d, want none", n)
		}
		if n := len(tr.named(opSkipGradeStmt)) + len(tr.named(opSkipPrefStmt)); n != 0 {
			t.Fatalf("skip statements after the failed Advance = %d, want none: an operational error must not skip a grade", n)
		}
		if g.runCount(t) != 1 {
			t.Fatalf("runs after the failed Advance = %d, want only trial 1's: the whole Advance rolled back", g.runCount(t))
		}
		release()
		if err := svc.Advance(t.Context(), g.owner, g.view.ID); err != nil {
			t.Fatalf("advance once the row was released: %v", err)
		}
		g.wantOperatorGradeRun(g.openGrade())
		g.wantTrialAdmitted(1)
	})

	t.Run("grade replay identities", func(t *testing.T) {
		t.Run("a single grade is admitted once", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			run := g.admitted()
			trial := g.view.Trials[0].ID
			for range 3 {
				g.advance()
			}
			if n := g.singleIdentities(trial, "lead"); n != 1 || g.gradeRuns() != 1 {
				t.Fatalf("single identities = %d, grade runs = %d after repeated Advance, want one of each", n, g.gradeRuns())
			}
			g.settleSingle(run)
			g.advance()
			if n := g.singleIdentities(trial, "lead"); n != 1 {
				t.Fatalf("single identities = %d after the grade finished and Advance ran again, want 1", n)
			}
		})

		t.Run("a rolled-back single admission is admitted once by the next Advance", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.start()
			g.finishTrial(0)
			svc, tr := g.tracedService()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tr.addHook("", opAdmitGradeStmt, cancel)
			if err := svc.Advance(ctx, g.owner, g.view.ID); err == nil {
				t.Fatal("advance succeeded after its context was cancelled")
			}
			if len(tr.named(opAdmitGradeStmt)) != 1 {
				t.Fatal("the grade admission statement never ran, so the cancel proved nothing")
			}
			if c := g.seen(); c.runs != 0 || c.gradings != 0 {
				t.Fatalf("after the rollback: grade runs=%d grade rows=%d, want none", c.runs, c.gradings)
			}
			g.advance()
			g.advance()
			if n := g.singleIdentities(g.view.Trials[0].ID, "lead"); n != 1 || g.gradeRuns() != 1 {
				t.Fatalf("single identities = %d, grade runs = %d, want the identity admitted exactly once", n, g.gradeRuns())
			}
		})

		t.Run("both comparison orders are distinct identities", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.toPairwise()
			g.advance()
			first := g.openGrade()
			g.wantOperatorGradeRun(first)
			g.advance()
			g.advance()
			if p, gr := g.pairIdentities("lead", 1); p != 1 || gr != 1 {
				t.Fatalf("order 1 identities: preferences=%d grades=%d after repeated Advance, want 1 and 1", p, gr)
			}
			g.claimSQL(first)
			input, err := g.read(first)
			if err != nil || input.Mode != "pairwise" || len(input.Artifacts) != 2 {
				t.Fatalf("pairwise input mode=%q artifacts=%d err=%v, want a pairwise input of two artifacts", input.Mode, len(input.Artifacts), err)
			}
			g.ingest(first, []byte(opPairwisePref))
			g.advance()
			second := g.openGrade()
			if second == first {
				t.Fatal("the second comparison order reused the first order's run")
			}
			g.wantOperatorGradeRun(second)
			g.advance()
			p1, g1 := g.pairIdentities("lead", 1)
			p2, g2 := g.pairIdentities("lead", 2)
			if p1 != 1 || g1 != 1 || p2 != 1 || g2 != 1 {
				t.Fatalf("identities: order 1 preferences=%d grades=%d, order 2 preferences=%d grades=%d, want one each", p1, g1, p2, g2)
			}
			if n := g.env.count(t, `SELECT count(DISTINCT comparison_order) FROM eval_preferences WHERE eval_id = $1`, g.view.ID); n != 2 {
				t.Fatalf("distinct comparison orders = %d, want 2", n)
			}
			g.settlePairwise(second)
			g.advance()
			if n := g.env.count(t, `SELECT count(*) FROM eval_preferences WHERE eval_id = $1`, g.view.ID); n != 2 {
				t.Fatalf("preference rows after both orders settled and Advance ran again = %d, want 2", n)
			}
		})

		t.Run("a rolled-back pairwise admission is admitted once by the next Advance", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.toPairwise()
			svc, tr := g.tracedService()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tr.addHook("", opAdmitGradeStmt, cancel)
			if err := svc.Advance(ctx, g.owner, g.view.ID); err == nil {
				t.Fatal("advance succeeded after its context was cancelled")
			}
			if len(tr.named(opAdmitGradeStmt)) != 1 {
				t.Fatal("the grade admission statement never ran, so the cancel proved nothing")
			}
			if p, gr := g.pairIdentities("lead", 1); p != 0 || gr != 0 {
				t.Fatalf("order 1 identities after the rollback: preferences=%d grades=%d, want none", p, gr)
			}
			g.advance()
			g.advance()
			if p, gr := g.pairIdentities("lead", 1); p != 1 || gr != 1 {
				t.Fatalf("order 1 identities after the next Advance: preferences=%d grades=%d, want exactly one each", p, gr)
			}
		})
	})

	// The input recheck must be fresh after the definition lock, whatever isolation level the pool defaults to.
	t.Run("grader input is read committed", func(t *testing.T) {
		g := env.newGrade(t, opGradeOpts{})
		run := g.admitted()
		g.claimSQL(run)
		tr := &opTracer{}
		rr := env.newPool(t, store.WithQueryTracer(tr), opDefaultIsolation("repeatable read"))
		var level string
		if err := rr.QueryRow(t.Context(), `SHOW default_transaction_isolation`).Scan(&level); err != nil || level != "repeatable read" {
			t.Fatalf("the pool's default isolation = %q, %v, want repeatable read", level, err)
		}
		// Control: a transaction of this pool does hold its snapshot, so a revoke committed after its first
		// statement stays invisible to it.
		tx, err := rr.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(t.Context(), `SHOW transaction_isolation`).Scan(&level); err != nil || level != "repeatable read" {
			t.Fatalf("a transaction of the pool runs at %q, %v, want repeatable read", level, err)
		}
		// SHOW takes no snapshot: this read does, so the revoke below commits after it.
		if _, err := tx.Exec(t.Context(), `SELECT count(*) FROM model_provider_grants`); err != nil {
			t.Fatal(err)
		}
		g.def.revoke(g.owner)
		stale, err := store.New(tx).GetOperatorBindingGrant(t.Context(), store.GetOperatorBindingGrantParams{ProviderID: g.def.id, UserID: g.owner})
		_ = tx.Rollback(t.Context())
		if err != nil || !stale {
			t.Fatalf("control: a repeatable-read transaction read granted=%t (%v) after the revoke, want its stale snapshot", stale, err)
		}
		g.def.grant(g.owner)
		svc := g.serviceOn(rr)
		tr.addHook("", workerRowLockStmt, func() { g.def.revoke(g.owner) })
		input, err := svc.ReadGradeInput(t.Context(), g.worker, run, 1)
		if n := len(tr.named(workerRowLockStmt)); n == 0 {
			t.Fatal("the worker lock statement never ran, so the revoke hook proved nothing")
		}
		g.def.wantGranted(g.owner, false)
		g.wantRefusedInput(run, input, err)
	})

	t.Run("grade visibility", func(t *testing.T) {
		t.Run("single grade", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.start()
			g.finishTrial(0)
			svc, tr := g.tracedService()
			pause := tr.pauseAfter(t, "", opAdmitGradeStmt)
			done := make(chan error, 1)
			go func() { done <- svc.Advance(t.Context(), g.owner, g.view.ID) }()
			pause.waitReached(t)
			if want := (opGradeCounts{}); g.seen() != want {
				t.Fatalf("a second connection sees %+v before the commit, want nothing", g.seen())
			}
			pause.resume()
			if err := opWait(t, done); err != nil {
				t.Fatal(err)
			}
			if want := (opGradeCounts{runs: 1, gradings: 1}); g.seen() != want {
				t.Fatalf("a second connection sees %+v after the commit, want %+v", g.seen(), want)
			}
		})
		t.Run("pairwise grade", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{})
			g.toPairwise()
			before := g.seen()
			svc, tr := g.tracedService()
			pause := tr.pauseAfter(t, "", opAdmitGradeStmt)
			done := make(chan error, 1)
			go func() { done <- svc.Advance(t.Context(), g.owner, g.view.ID) }()
			pause.waitReached(t)
			if got := g.seen(); got != before {
				t.Fatalf("a second connection sees %+v before the commit, want %+v", got, before)
			}
			pause.resume()
			if err := opWait(t, done); err != nil {
				t.Fatal(err)
			}
			if want := (opGradeCounts{runs: before.runs + 1, gradings: before.gradings + 1, prefs: before.prefs + 1}); g.seen() != want {
				t.Fatalf("a second connection sees %+v after the commit, want %+v", g.seen(), want)
			}
		})
		t.Run("a cancel after admission leaves nothing visible", func(t *testing.T) {
			for _, pairwise := range []bool{false, true} {
				t.Run(map[bool]string{false: "single", true: "pairwise"}[pairwise], func(t *testing.T) {
					g := env.newGrade(t, opGradeOpts{})
					if pairwise {
						g.toPairwise()
					} else {
						g.start()
						g.finishTrial(0)
					}
					before := g.seen()
					svc, tr := g.tracedService()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					tr.addHook("", opAdmitGradeStmt, cancel)
					if err := svc.Advance(ctx, g.owner, g.view.ID); err == nil {
						t.Fatal("advance succeeded after its context was cancelled")
					}
					if len(tr.named(opAdmitGradeStmt)) != 1 {
						t.Fatal("the grade admission statement never ran, so the cancel proved nothing")
					}
					if got := g.seen(); got != before {
						t.Fatalf("after the cancel a second connection sees %+v, want %+v", got, before)
					}
				})
			}
		})
	})

	// A claim refused for a revoked grant fails the run; maintenance then closes the grade, finalizes its usage and
	// frees the slot, so the next expected grade is processed.
	t.Run("claim refusal end to end", func(t *testing.T) {
		for _, regrant := range []bool{false, true} {
			name := "the revoke persists"
			if regrant {
				name = "the grant is restored"
			}
			t.Run(name, func(t *testing.T) {
				g := env.newGrade(t, opGradeOpts{})
				run := g.admitted()
				g.finishTrial(1)
				g.def.revoke(g.owner)
				g.def.wantGranted(g.other, true)
				payload, err := g.claim()
				if err != nil || payload != nil {
					t.Fatalf("claim = (delivered=%t, %v), want no delivery and no error", payload != nil, err)
				}
				r, err := g.env.q.GetRunByID(t.Context(), run)
				if err != nil || r.Status != "failed" || r.FailureReason.String != opRefused || r.FailOrigin.String != "credential_unavailable" {
					t.Fatalf("refused run: status=%q reason=%q origin=%q err=%v, want failed, %s, credential_unavailable",
						r.Status, r.FailureReason.String, r.FailOrigin.String, err, opRefused)
				}
				if finished, _, _, _ := g.gradeClosure(run); finished {
					t.Fatal("the grade was already closed before maintenance ran")
				}
				if regrant {
					g.def.grant(g.owner)
				}
				second := g.view.Trials[1].ID
				if err := evalsvctest.MaintainUntil(t.Context(), g.svc.Maintain, func(ctx context.Context) (bool, error) {
					var done bool
					err := g.env.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM eval_gradings WHERE eval_id = $1 AND trial_id = $2)`, g.view.ID, second).Scan(&done)
					return done, err
				}); err != nil {
					t.Fatal(err)
				}
				finished, reason, status, usage := g.gradeClosure(run)
				if !finished || reason != opRefused || status != "failed" || !usage {
					t.Fatalf("closed grade: finished=%t reason=%q run=%q usage=%t, want finished as %s on the failed run with its usage snapshot", finished, reason, status, usage, opRefused)
				}
				if regrant {
					g.wantOperatorGradeRun(g.openGrade())
					return
				}
				g.wantSkipped(second, "lead", opRefused)
				g.wantGradeRuns(1)
			})
		}
	})

	t.Run("documented pre-rollback check", func(t *testing.T) {
		check := opPreRollbackSQL(t)
		lead := env.newGrade(t, opGradeOpts{})
		cross := env.newGrade(t, opGradeOpts{cross: true})
		vendor := env.newGrade(t, opGradeOpts{lead: opLeadVendor})
		personal := env.newGrade(t, opGradeOpts{lead: opLeadPersonal})
		want := map[uuid.UUID]string{lead.create().ID: "operator_reviewer_pin", cross.create().ID: "operator_reviewer_pin"}
		vendorEval, personalEval := vendor.create().ID, personal.create().ID

		// Only the evals this test created are judged: the database is shared with the other tests of the package.
		tx, err := env.pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(t.Context()) }()
		var mode string
		if err := tx.QueryRow(t.Context(), `SHOW transaction_read_only`).Scan(&mode); err != nil || mode != "on" {
			t.Fatalf("the check's transaction read_only = %q, %v, want on", mode, err)
		}
		rows, err := tx.Query(t.Context(), check)
		if err != nil {
			t.Fatalf("the documented check failed: %v", err)
		}
		got := map[uuid.UUID][]string{}
		for rows.Next() {
			var blocker string
			var owner uuid.UUID
			var eval, run pgtype.UUID
			if err := rows.Scan(&blocker, &owner, &eval, &run); err != nil {
				rows.Close()
				t.Fatalf("scan a row of the documented check (want blocker, owner_user_id, eval_id, run_id): %v", err)
			}
			if eval.Valid {
				got[uuid.UUID(eval.Bytes)] = append(got[uuid.UUID(eval.Bytes)], blocker)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for eval, blocker := range want {
			if rows := got[eval]; len(rows) != 1 || rows[0] != blocker {
				t.Fatalf("eval %s: check rows = %v, want exactly one %s", eval, rows, blocker)
			}
		}
		for _, eval := range []uuid.UUID{vendorEval, personalEval} {
			if rows := got[eval]; len(rows) != 0 {
				t.Fatalf("eval %s without an organization-funded reviewer: check rows = %v, want none", eval, rows)
			}
		}
	})

	// The custody id is never the id of a personal secret: a decoy user_secrets row under the custody id sees no
	// statement of the reviewer lifecycle, from the freeze to the settled result.
	t.Run("containment", func(t *testing.T) {
		g := env.newGrade(t, opGradeOpts{traced: true})
		g.def.plantDecoy(g.owner)
		g.start()
		g.finishTrial(0)
		g.advance()
		run := g.openGrade()
		payload, err := g.claim()
		g.wantDelivered(payload, err, run)
		if _, err := g.read(run); err != nil {
			t.Fatal(err)
		}
		g.ingest(run, gradeTestResult("5"))
		for _, name := range []string{"-- name: AdmitLeadEvalGrade", "-- name: GetOperatorProviderKeyForClaim"} {
			if !g.tr.argsMention(name, g.def.custody) {
				t.Fatalf("positive control: the argument trace never saw the custody id reach %s", name)
			}
		}
		if g.tr.argsMention("-- name: GetSecretEnablement", g.def.custody) {
			t.Fatal("GetSecretEnablement received the custody id")
		}
		if g.tr.argsMention("user_secrets", g.def.custody) {
			t.Fatal("a statement over the personal secrets received the custody id as an argument")
		}
	})

	// The grader-input fence dispatches on the pin's mode and requires it to equal the run's. A pin that lost its
	// mode (it then reads as user_key) on an organization-funded run must be refused before either arm reads
	// anything: the per-user arm would otherwise look the custody id up among the owner's personal keys.
	t.Run("a pin whose mode no longer matches the run is refused before any key read", func(t *testing.T) {
		g := env.newGrade(t, opGradeOpts{traced: true})
		g.def.plantDecoy(g.owner)
		g.start()
		g.finishTrial(0)
		g.advance()
		run := g.openGrade()
		payload, err := g.claim()
		g.wantDelivered(payload, err, run)
		env.exec(t, `UPDATE evals SET grade_config = grade_config - 'provider_key_mode' WHERE id = $1`, g.view.ID)
		if mode, _, _ := g.pin(g.view.ID, false); mode != nil {
			t.Fatalf("precondition: the lead pin still carries mode %q", *mode)
		}
		// The claim above already took the definition fence; count only what the input read adds.
		keyReads := []string{"-- name: LockProviderBindingKeyForShareNowait", "-- name: LockOperatorBindingDefinitionForShareNowait"}
		before := make(map[string]int, len(keyReads))
		for _, name := range keyReads {
			before[name] = len(g.tr.named(name))
		}
		input, err := g.read(run)
		g.wantRefusedInput(run, input, err)
		for _, name := range keyReads {
			if n := len(g.tr.named(name)) - before[name]; n != 0 {
				t.Fatalf("%s ran %d times at the input of a pin whose mode differs from the run's, want 0", name, n)
			}
		}
		if g.tr.argsMention("user_secrets", g.def.custody) {
			t.Fatal("a statement over the personal secrets received the custody id as an argument")
		}
	})

	t.Run("outputs", func(t *testing.T) {
		g := env.newGrade(t, opGradeOpts{})
		g.toPairwise()
		for range 2 {
			g.advance()
			g.settlePairwise(g.openGrade())
		}
		g.advance()
		view, err := g.svc.Get(t.Context(), g.owner, g.view.ID)
		if err != nil || view.Status != "completed" {
			t.Fatalf("view: status=%q err=%v, want a completed eval", view.Status, err)
		}
		report, err := g.svc.Report(t.Context(), g.owner, g.view.ID)
		if err != nil || len(report.Grades) != 2 || len(report.Preferences) != 1 {
			t.Fatalf("report grades = %d, preferences = %d, err=%v, want both single grades and the one comparison", len(report.Grades), len(report.Preferences), err)
		}
		comparison, err := g.svc.Compare(t.Context(), g.owner, []uuid.UUID{g.view.ID}, "")
		if err != nil {
			t.Fatalf("compare: %v", err)
		}
		for name, v := range map[string]any{"view": view, "report": report, "comparison": comparison} {
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.Contains(text, g.view.ID.String()) {
				t.Fatalf("positive control: the %s JSON does not name the eval", name)
			}
			if strings.Contains(text, g.def.custody.String()) || strings.Contains(text, g.plain) {
				t.Fatalf("the %s JSON carries the custody id or the key", name)
			}
		}
	})
}

// opPreRollbackHeading is the one heading the documented pre-rollback check sits under.
const opPreRollbackHeading = "#### Before rolling back an image (organization-funded evals)"

// opPreRollbackSQL returns the first ```sql block after the single heading in the embedded providers doc. A missing
// or duplicated heading, or no block before the next heading, fails the test.
func opPreRollbackSQL(t *testing.T) string {
	t.Helper()
	doc, ok := uzidocs.Get("providers")
	if !ok {
		t.Fatal("the providers doc is not in the embedded docs corpus")
	}
	lines := strings.Split(doc.Body, "\n")
	at := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t\r") != opPreRollbackHeading {
			continue
		}
		if at >= 0 {
			t.Fatalf("the heading %q appears more than once (lines %d and %d)", opPreRollbackHeading, at+1, i+1)
		}
		at = i
	}
	if at < 0 {
		t.Fatalf("the heading %q is missing", opPreRollbackHeading)
	}
	for i := at + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "#") {
			t.Fatalf("no sql block between the heading and the next heading %q", trimmed)
		}
		if trimmed != "```sql" {
			continue
		}
		var body []string
		for i++; i < len(lines) && strings.TrimSpace(lines[i]) != "```"; i++ {
			body = append(body, lines[i])
		}
		if i >= len(lines) {
			t.Fatal("the sql block under the heading is never closed")
		}
		sql := strings.TrimSpace(strings.Join(body, "\n"))
		if sql == "" {
			t.Fatal("the sql block under the heading is empty")
		}
		return sql
	}
	t.Fatal("no sql block follows the heading")
	return ""
}

// settlePairwise takes an admitted pairwise grade through claim, input and a result.
func (g *opGrade) settlePairwise(run uuid.UUID) {
	g.t.Helper()
	g.claimSQL(run)
	if _, err := g.read(run); err != nil {
		g.t.Fatalf("read the grade input: %v", err)
	}
	g.ingest(run, []byte(opPairwisePref))
}

// TestOperatorTrialHoldoutCarriesNoCredentialLiveDB: the holdout verification run of an organization-funded trial
// is a run of its own. It carries no provider or credential column, and the claim a holdout pod receives carries
// neither the custody id, the key nor a provider.
func TestOperatorTrialHoldoutCarriesNoCredentialLiveDB(t *testing.T) {
	env := newOpEnv(t)
	s := env.newScenario(t, "")
	ctx := t.Context()
	plain := s.def.seal(mustBox(t, s.repo))

	settingstest.Set(t, env.pool, HoldoutsEnabledKey, "true")
	image := fmt.Sprintf("sha256:%x", sha256.Sum256(s.owner[:]))
	box := mustBox(t, s.repo)
	if err := SetHoldoutImage(ctx, env.pool, s.owner, image, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		execHoldoutPlacement(t, bg, env.pool, `DELETE FROM eval_holdout_provisions WHERE attempt_id IN
			(SELECT a.id FROM eval_holdout_attempts a JOIN evals e ON e.id = a.eval_id WHERE e.owner_user_id = $1)`, s.owner)
		execHoldoutPlacement(t, bg, env.pool, `DELETE FROM eval_holdout_attempts WHERE eval_id IN (SELECT id FROM evals WHERE owner_user_id = $1)`, s.owner)
		execHoldoutPlacement(t, bg, env.pool, `DELETE FROM users WHERE id = $1`, s.owner)
		execHoldoutPlacement(t, bg, env.pool, `DELETE FROM eval_holdout_images WHERE digest = $1`, image)
		execHoldoutPlacement(t, bg, env.pool, `DELETE FROM eval_holdout_policy_generations WHERE policy_key = $1`, image)
	})

	req := s.request(s.explicit("a"), s.explicit("b"))
	req.Publish = "local"
	draft, err := s.svc.Create(ctx, s.owner, req)
	if err != nil {
		t.Fatalf("create the eval: %v", err)
	}
	s.wantFrozenOperator(t, draft.ID, 1)
	manifest := fmt.Sprintf(`{"version":1,"files":[{"path":"tests/private.txt","content":"fixture"}],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"suite.case"}`, image)
	meta, err := s.svc.PutHoldout(ctx, s.owner, draft.ID, strings.NewReader(manifest), box)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := s.svc.RequestHoldoutVerification(ctx, s.owner, draft.ID)
	if err != nil || attempt.AttemptID == nil {
		t.Fatalf("request verification: %+v, %v", attempt, err)
	}
	env.exec(t, `UPDATE eval_holdout_attempts SET state = 'finished' WHERE id = $1`, *attempt.AttemptID)
	env.exec(t, `INSERT INTO eval_holdout_results (attempt_id, verdict, elapsed_ms) VALUES ($1, 'red', 5)`, *attempt.AttemptID)
	running, err := s.svc.Confirm(ctx, s.owner, draft.ID, meta.Revision, true, false, true)
	if err != nil || running.Status != "running" || running.Trials[0].RunID == nil {
		t.Fatalf("confirm: status=%q err=%v", running.Status, err)
	}
	trialID := running.Trials[0].ID
	s.wantOperatorRun(t, trialID)

	artifact := testArtifact(t)
	_, digest, err := artifact.validate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	env.exec(t, `UPDATE runs SET status = 'completed', finished_at = clock_timestamp() WHERE id = (SELECT run_id FROM eval_trials WHERE id = $1)`, trialID)
	env.exec(t, `UPDATE eval_trials SET status = 'completed', finished_at = clock_timestamp(), usage_finalized_at = clock_timestamp(),
		usage_snapshot = '{}', cost_status = 'unreported', artifact_receipt_id = $2, artifact_worker_id = $3, artifact_claim_generation = 1,
		artifact_digest = $4, tree_sha = $5, patch_sha256 = $6, patch = $7, patch_size = $8, head_sha = $9, neutral_pack = $10 WHERE id = $1`,
		trialID, uuid.New(), uuid.New(), digest, artifact.TreeSHA, fmt.Sprintf("%x", sha256.Sum256(artifact.Patch)),
		artifact.Patch, len(artifact.Patch), artifact.HeadSHA, artifact.Pack)
	if err := s.svc.Advance(ctx, s.owner, draft.ID); err != nil {
		t.Fatal(err)
	}
	var holdoutAttempt uuid.UUID
	if err := env.pool.QueryRow(ctx, `SELECT id FROM eval_holdout_attempts WHERE eval_id = $1 AND trial_id = $2 AND state = 'pending'`,
		draft.ID, trialID).Scan(&holdoutAttempt); err != nil {
		t.Fatalf("find the pending trial attempt: %v", err)
	}
	provision, err := s.svc.ReserveHoldoutProvision(ctx, holdoutAttempt, HoldoutTrialProfile, "holdout-test")
	if err != nil || !provision.Trial || provision.RunID == nil || provision.WorkerID == nil {
		t.Fatalf("reserve the holdout provision: %+v, %v", provision, err)
	}

	// The holdout verification run: no provider, no revision, no key identity, no vendor, override or Codex
	// credential.
	holdout, err := env.q.GetRunByID(ctx, *provision.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if holdout.Kind != "eval_holdout" || holdout.ModelProviderID.Valid || holdout.ModelProviderRevision.Valid || holdout.ModelProviderKeyMode.Valid ||
		holdout.ModelProviderKeySecretID.Valid || holdout.ModelProviderKeyRev.Valid || holdout.AnthropicSecretID.Valid ||
		holdout.CredentialOverrideMode.Valid || holdout.CredentialOverrideSecretID.Valid || holdout.CodexSecretID.Valid || holdout.CodexAuthMode.Valid {
		t.Fatalf("holdout run kind=%q provider=%v revision=%v mode=%v custody=%v key_rev=%v anthropic=%v override=%v/%v codex=%v/%v, want an eval_holdout run with every provider and credential column NULL",
			holdout.Kind, holdout.ModelProviderID, holdout.ModelProviderRevision, holdout.ModelProviderKeyMode, holdout.ModelProviderKeySecretID,
			holdout.ModelProviderKeyRev, holdout.AnthropicSecretID, holdout.CredentialOverrideMode, holdout.CredentialOverrideSecretID,
			holdout.CodexSecretID, holdout.CodexAuthMode)
	}

	id := HoldoutCustodyIdentity{
		AttemptID: holdoutAttempt, RunID: *provision.RunID, WorkerID: *provision.WorkerID, PodUID: uuid.NewString(),
		JoinTokenHash: sha256.Sum256([]byte(uuid.NewString())), ImageDigest: image, Trial: true,
	}
	env.exec(t, `UPDATE eval_holdout_attempts SET pod_uid = $2, join_token_hash = $3, prepared_image_digest = $4, local_image_id = $4,
		profile_verified_at = clock_timestamp() WHERE id = $1`, holdoutAttempt, id.PodUID, id.JoinTokenHash[:], image)
	claim, err := s.svc.ClaimHoldout(ctx, id)
	if err != nil || claim.ClaimGeneration != 1 {
		t.Fatalf("claim the holdout: %+v, %v", claim, err)
	}
	raw, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, holdoutAttempt.String()) {
		t.Fatal("positive control: the holdout claim JSON does not name the attempt")
	}
	for name, leak := range map[string]string{"the custody id": s.def.custody.String(), "the definition id": s.def.id.String(),
		"the key": plain, "a provider": `"provider"`} {
		if strings.Contains(text, leak) {
			t.Fatalf("the holdout claim carries %s", name)
		}
	}
}

// mustBox is a secret box keyed by a hash of the id, so a test can seal a key a claim could open.
func mustBox(t *testing.T, id uuid.UUID) *secretbox.Box {
	t.Helper()
	key := sha256.Sum256(id[:])
	box, err := secretbox.New(key[:])
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func TestCodexOrganizationGradeReportEncodingLiveDB(t *testing.T) {
	env := newOpEnv(t)
	const syntheticKey = "u0026grade-output-" + "fixture"
	for _, tc := range []struct {
		name, expected string
		wrap           bool
		malformed      bool
	}{
		{name: "bare", expected: `\u0026safe-evidence`},
		{name: "model wrapped", expected: `\u0026safe-evidence`, wrap: true},
		{name: "malformed", expected: "malformed_result", malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			g := env.newGrade(t, opGradeOpts{codexOperator: true})
			g.plain = g.def.sealPlain(mustBox(t, g.owner), syntheticKey)
			g.start()
			g.finishTrial(0)
			g.advance()
			run := g.openGrade()
			claim, err := g.claim()
			g.wantDelivered(claim, err, run)
			if !claim.OrganizationOutputGuardRequired {
				t.Fatal("expected a marked organization-funded grade")
			}
			encodeInput := func(evidence string) []byte {
				raw := strings.Replace(string(gradeTestResult("5")), `"e"`, `"`+evidence+`"`, 1)
				if tc.wrap {
					raw = `{"resolved_model":"reviewer-fixture-model","result":` + raw + "}"
				}
				return []byte(raw)
			}
			// This body is withheld by the worker transport test. Prove the
			// projection covers a real typed-result encoding on the API side.
			withheld := encodeInput("&grade-output-fixture")
			decoded, _ := decodeGradeForMode("single", withheld)
			canonical, err := json.Marshal(decoded)
			if err != nil || strings.Contains(string(withheld), syntheticKey) || !strings.Contains(string(canonical), syntheticKey) {
				t.Fatal("expected the synthetic match to appear only after typed HTML-escaped encoding")
			}

			var withheldFromStorage bool
			if err := g.pool.QueryRow(ctx, `SELECT result IS NULL AND (SELECT count(*) FROM run_messages WHERE run_id=$1) = 0
				FROM eval_gradings WHERE run_id=$1`, run).Scan(&withheldFromStorage); err != nil || !withheldFromStorage {
				t.Fatalf("the grade already held a result or usage before accepted output: %v", err)
			}
			generation := claim.ClaimGeneration
			if err := g.wsvc.AppendMessagesForClaim(ctx, g.worker, run, []workersvc.IncomingMessage{{
				Seq: 1, Kind: "status", Agent: "eval-grader",
				Payload: []byte(`{"event":"result","modelUsage":{"gpt-6-sol":{"inputTokens":7,"outputTokens":2}}}`),
			}}, &generation); err != nil {
				t.Fatal(err)
			}
			raw := encodeInput("&safe-evidence")
			if tc.malformed {
				raw = []byte(`{"unexpected":"&grade-output-fixture"}`)
			}
			g.ingest(run, raw)
			var stored, usage []byte
			var resolved pgtype.Text
			if err := g.pool.QueryRow(ctx, `SELECT result, usage_snapshot, resolved_model FROM eval_gradings WHERE run_id=$1`,
				run).Scan(&stored, &usage, &resolved); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(stored), "grade-output-fixture") ||
				!json.Valid(stored) || !json.Valid(usage) || strings.Contains(string(usage), "grade-output-fixture") {
				t.Fatal("stored result or usage differs from the accepted safe shape")
			}
			report, err := g.svc.Report(ctx, g.owner, g.view.ID)
			if err != nil || len(report.Grades) != 1 {
				t.Fatalf("report returned %d grades: %v", len(report.Grades), err)
			}
			response := httptest.NewRecorder()
			httpx.JSON(response, http.StatusOK, report)
			body := response.Body.String()
			if response.Code != http.StatusOK || strings.Contains(body, syntheticKey) || !strings.Contains(body, tc.expected) ||
				!strings.Contains(strings.ReplaceAll(body, " ", ""), `"input_tokens":7`) {
				t.Fatal("the report encoder did not publish the expected safe result and usage")
			}
			if tc.wrap && (!resolved.Valid || resolved.String != "reviewer-fixture-model") {
				t.Fatal("the accepted wrapper lost its resolved model identity")
			}
			closed, err := g.env.q.GetRunByID(ctx, run)
			if err != nil || closed.Status != "completed" || !closed.ClaimReleasedAt.Valid {
				t.Fatalf("grade claim was not released: %v", err)
			}
		})
	}
}

func TestCodexOrganizationPairwiseGradeLiveDB(t *testing.T) {
	g := newOpEnv(t).newGrade(t, opGradeOpts{codexOperator: true})
	g.toPairwise()
	ctx := t.Context()
	setCaps := func(caps []string) {
		t.Helper()
		g.env.exec(t, "UPDATE workers SET protocol_capabilities = $2 WHERE id = $1", g.worker.ID, caps)
		worker, err := g.env.q.GetWorkerForUpdate(ctx, g.worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		g.worker = worker
	}
	allCaps := g.protocolCaps()
	var runIDs [2]uuid.UUID
	for i := range 2 {
		g.advance()
		run := g.openGrade()
		runIDs[i] = run
		g.wantOperatorGradeRun(run)
		if i == 0 {
			missingPairwise := make([]string, 0, len(allCaps))
			for _, cap := range allCaps {
				if cap != "eval_grade_pairwise_v1" {
					missingPairwise = append(missingPairwise, cap)
				}
			}
			setCaps(missingPairwise)
			claim, err := g.claim()
			queued, readErr := g.env.q.GetRunByID(ctx, run)
			if err != nil || readErr != nil || claim != nil || queued.Status != "queued" || queued.ClaimGeneration != 0 {
				t.Fatalf("worker without pairwise capability: delivered=%t status=%s error=%v read error=%v",
					claim != nil, queued.Status, err, readErr)
			}
			setCaps(allCaps)
		}
		claim, err := g.claim()
		g.wantDelivered(claim, err, run)
		if !claim.OrganizationOutputGuardRequired || claim.EvalGrade.Mode != "pairwise" {
			t.Fatal("wanted a marked Codex organization pairwise grade")
		}
		input, err := g.read(run)
		if err != nil || input.Mode != "pairwise" || len(input.Artifacts) != 2 ||
			len(input.Artifacts[0].Patch) == 0 || len(input.Artifacts[1].Patch) == 0 {
			t.Fatalf("read pairwise input: mode=%q artifact count=%d, error=%v", input.Mode, len(input.Artifacts), err)
		}
		g.ingest(run, []byte(opPairwisePref))
	}
	g.advance()
	report, err := g.svc.Report(ctx, g.owner, g.view.ID)
	if err != nil || len(report.Preferences) != 1 {
		t.Fatalf("expected one report preference after both ordered grades: count=%d error=%v", len(report.Preferences), err)
	}
	pair := report.Preferences[0]
	if pair.Outcome != "inconsistent" || len(pair.Orders) != 2 {
		t.Fatalf("report preference = %q with %d orders, want inconsistent with two", pair.Outcome, len(pair.Orders))
	}
	for i, order := range pair.Orders {
		if order.Order != int32(i+1) || order.RunID == nil || *order.RunID != runIDs[i] ||
			order.Result == nil || order.Result.Preference != "X" || order.XTrialID == nil || order.YTrialID == nil {
			t.Fatalf("report did not retain the run, trial IDs and result for order %d", i+1)
		}
	}
	first, second := pair.Orders[0], pair.Orders[1]
	if *first.XTrialID == *first.YTrialID || *first.XTrialID != *second.YTrialID || *first.YTrialID != *second.XTrialID {
		t.Fatal("the report did not preserve the swapped trial assignments")
	}
}

func TestCodexOrganizationReviewerInputLiveDB(t *testing.T) {
	env := newOpEnv(t)
	for _, tc := range []struct {
		name      string
		mixed     bool
		codexLead bool
	}{
		{"Codex lead", false, true},
		{"Codex lead and Claude cross reviewer", true, true},
		{"Claude lead and Codex cross reviewer", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{codexOperator: true, cross: tc.mixed, codexLeadWithCross: tc.mixed && tc.codexLead})
			g.start()
			g.wantPin(g.view.ID, !tc.codexLead, true)
			g.finishTrial(0)
			g.advance()
			if !tc.codexLead {
				lead := g.openGrade()
				g.claimSQL(lead)
				g.ingest(lead, gradeTestResult("5"))
				g.advance()
			}
			run := g.openGrade()
			g.wantOperatorGradeRun(run)
			claim, err := g.claim()
			g.wantDelivered(claim, err, run)
			if !claim.OrganizationOutputGuardRequired {
				t.Fatal("Codex organization grader did not receive the initial signal")
			}
			input, err := g.read(run)
			if err != nil || len(input.Patch) == 0 || !strings.Contains(input.Prompt, string(input.Patch)) {
				t.Fatalf("read input: patch available=%t, err=%v", len(input.Patch) != 0, err)
			}
			g.def.revoke(g.owner)
			input, err = g.read(run)
			g.wantRefusedInput(run, input, err)
		})
	}
}

func TestCodexOrganizationReviewerFencesLiveDB(t *testing.T) {
	env := newOpEnv(t)

	t.Run("before_grade_admission", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			apply func(*opGrade)
		}{
			{"revoked", func(g *opGrade) { g.def.revoke(g.owner) }},
			{"key_rotated", func(g *opGrade) { g.def.rotateKey() }},
			{"destination_removed", func(g *opGrade) { g.resolver.allowed = "" }},
			{"retired", func(g *opGrade) { g.def.retire() }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := env.newGrade(t, opGradeOpts{codexOperator: true})
				g.start()
				g.finishTrial(0)
				tc.apply(g)
				g.advance()
				g.wantSkipped(g.view.Trials[0].ID, "lead", opRefused)
				g.wantGradeRuns(0)
				g.wantTrialAdmitted(1)
			})
		}
		t.Run("cross_revoked", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{codexOperator: true, cross: true})
			g.start()
			g.finishTrial(0)
			g.advance()
			g.settleSingle(g.openGrade())

			g.def.revoke(g.owner)
			g.advance()
			g.wantSkipped(g.view.Trials[0].ID, "cross", opRefused)
			g.wantGradeRuns(1)
			g.wantTrialAdmitted(1)
		})
	})

	t.Run("before_grader_input", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			apply func(*opGrade)
		}{
			{"key_rotated", func(g *opGrade) { g.def.rotateKey() }},
			{"destination_removed", func(g *opGrade) { g.resolver.allowed = "" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := env.newGrade(t, opGradeOpts{codexOperator: true})
				run := g.admitted()
				payload, err := g.claim()
				g.wantDelivered(payload, err, run)
				tc.apply(g)
				input, err := g.read(run)
				g.wantRefusedInput(run, input, err)
			})
		}
		t.Run("pairwise_revoked", func(t *testing.T) {
			g := env.newGrade(t, opGradeOpts{codexOperator: true})
			g.toPairwise()
			g.advance()
			run := g.openGrade()
			payload, err := g.claim()
			g.wantDelivered(payload, err, run)
			if payload.EvalGrade.Mode != "pairwise" {
				t.Fatalf("claimed grade mode = %q, want pairwise", payload.EvalGrade.Mode)
			}
			g.def.revoke(g.owner)
			input, err := g.read(run)
			g.wantRefusedInput(run, input, err)
		})
	})

	t.Run("retired_after_admission", func(t *testing.T) {
		g := env.newGrade(t, opGradeOpts{codexOperator: true})
		run := g.admitted()
		g.def.retire()
		payload, err := g.claim()
		g.wantDelivered(payload, err, run)
		input, err := g.read(run)
		if err != nil || len(input.Patch) == 0 || !strings.Contains(input.Prompt, string(input.Patch)) {
			t.Fatalf("input after retirement: patch available=%t, err=%v, want the admitted grade's input", len(input.Patch) != 0, err)
		}
		g.ingest(run, gradeTestResult("5"))
		finished, reason, status, _ := g.gradeClosure(run)
		if !finished || reason != "" || status != "completed" {
			t.Fatalf("grade after retirement: finished=%t reason=%q status=%q, want a completed grade", finished, reason, status)
		}
	})
}
