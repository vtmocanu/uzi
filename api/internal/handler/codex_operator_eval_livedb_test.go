package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forge/forgetest"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #5028 M2 leaves eval creation closed for an organization-funded Codex definition: the readers a granted
// recipient uses (GetVisibleProviderForUse, ListVisibleProviders) no longer carry a Claude-only engine term, but
// Codex evals are a later milestone. These tests drive the real POST /api/evals through the real router and pin
// the two seams M2 opened in evalsvc.freezeCandidate:
//
//   - a Codex candidate (explicit provider id, or the owner's selected Codex source) never reaches the
//     organization arms, so a granted Codex organization definition answers the same opaque 404 as an unknown id
//     and nothing is frozen;
//   - a Claude candidate that names a granted Codex organization definition now reaches the organization arm
//     (the base readers answered 404 there) and is refused 400 "provider and candidate harness differ" before
//     anything is written.

// codexEvalEndpoint is the one gateway destination the fixture's provider allowlist admits.
const codexEvalEndpoint = "https://reviewer.example.test"

// evalStmtTrace is a pgx.QueryTracer that records the SQL text of every statement of the pool it is installed
// on, in order, so a test can prove which statements a request did and did not issue.
type evalStmtTrace struct {
	mu    sync.Mutex
	stmts []string
}

func (tr *evalStmtTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.stmts = append(tr.stmts, data.SQL)
	return ctx
}

func (*evalStmtTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// mark returns the position a later since call counts from.
func (tr *evalStmtTrace) mark() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return len(tr.stmts)
}

// named counts the statements after mark whose sqlc name is exactly name ("-- name: CreateEval :one" is named
// CreateEval, and is not CreateEvalCandidate).
func (tr *evalStmtTrace) named(mark int, name string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	n := 0
	for _, sql := range tr.stmts[mark:] {
		if rest, ok := strings.CutPrefix(sql, "-- name: "); ok {
			if fields := strings.Fields(rest); len(fields) > 0 && fields[0] == name {
				n++
			}
		}
	}
	return n
}

// evalInserts counts the statements after mark that insert into any eval table, named or raw.
func (tr *evalStmtTrace) evalInserts(mark int) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	n := 0
	for _, sql := range tr.stmts[mark:] {
		if strings.Contains(strings.ToLower(sql), "insert into eval") {
			n++
		}
	}
	return n
}

// codexEvalFx is a traced eval API for one fresh owner: the real Handler built by New on a pool whose every
// statement lands in trace, an owned repo, a forge token and an Anthropic credential (so a vendor-credential
// Claude candidate is admissible), and no provider selected on either lane.
type codexEvalFx struct {
	t          *testing.T
	pool       *pgxpool.Pool
	q          *store.Queries
	box        *secretbox.Box
	router     http.Handler
	trace      *evalStmtTrace
	owner      uuid.UUID
	ownerToken string
	repo       uuid.UUID
}

func newCodexEvalFx(t *testing.T) *codexEvalFx {
	t.Helper()
	base, _, plain := cliLiveDB(t) // migrates, and skips without a database
	trace := &evalStmtTrace{}
	cfg := plain.Config()
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	q := store.New(pool)
	forges := forgesvc.NewWithForgeBuilder(q, base.box, time.Second, nil,
		func(forge.Type, string, string, time.Duration) (forge.Forge, error) {
			return forgetest.NewRecorder(&evalFlowForge{}), nil
		})
	wsvc := workersvc.New(q, base.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), ProviderAllowedBaseURLs: []string{codexEvalEndpoint},
	})
	wsvc.SetVault(base.vault)
	wsvc.SetTxBeginner(pool)
	h := New(pool, q, base.cfg, base.box, forges, wsvc, nil, base.hub, base.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)

	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	cliMustExec(t, pool, "UPDATE users SET default_claude_model='sonnet' WHERE id=$1", owner)
	pat, err := forges.EncryptToken("eval-forge-fixture")
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, "UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1", owner, pat)
	credential, err := base.box.Seal([]byte("eval-model-fixture"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, `INSERT INTO user_secrets (user_id, kind, label, ciphertext, sealed_with, is_default)
		VALUES ($1,'anthropic_token','eval credential',$2,'master',true)`, owner, credential)
	return &codexEvalFx{t: t, pool: pool, q: q, box: base.box, router: router, trace: trace,
		owner: owner, ownerToken: cliMintToken(t, pool, owner, "user"), repo: repo}
}

// seedOrgDefinition inserts an organization-funded definition of engine with revision 1 at the fixture's
// destination and an enabled sealed custody key, straight through SQL and the store, so no admin writer is under
// test. It is removed with the test (selections first: a selected definition cannot be deleted).
func (fx *codexEvalFx) seedOrgDefinition(engine string) uuid.UUID {
	t := fx.t
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	cliMustExec(t, fx.pool, `INSERT INTO model_providers (id, name, engine, current_revision, credential_mode, scope_owner_id)
		VALUES ($1, $2, $3, 1, 'operator_key', $4)`, id, "eval-"+engine+"-org-"+id.String()[:8], engine, uuid.Nil)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = fx.pool.Exec(bg, `UPDATE users SET claude_provider_id=NULL, claude_provider_scope_id=NULL WHERE claude_provider_id=$1`, id)
		_, _ = fx.pool.Exec(bg, `UPDATE users SET codex_provider_id=NULL, codex_provider_scope_id=NULL WHERE codex_provider_id=$1`, id)
		if _, err := fx.pool.Exec(bg, `DELETE FROM model_providers WHERE id=$1`, id); err != nil {
			t.Errorf("delete the %s organization definition: %v", engine, err)
		}
	})
	protocol, models := "anthropic_messages", `{"sonnet":{"model":"gateway-sonnet"},"haiku":{"model":"gateway-haiku"},"opus":{"model":"gateway-opus"}}`
	if engine == "codex" {
		protocol, models = "openai_responses", `{"default":{"model":"gateway-default"}}`
	}
	if err := fx.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: id, Revision: 1, Protocol: protocol, BaseUrl: codexEvalEndpoint, AuthStyle: "bearer", ModelMap: []byte(models),
	}); err != nil {
		t.Fatal(err)
	}
	sealed, err := operatorkey.Seal(fx.box, id, []byte("org-gw-key-"+uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.q.InsertOperatorProviderKey(ctx, store.InsertOperatorProviderKeyParams{
		ProviderID: id, Ciphertext: sealed, SetBy: uuid.New(),
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// grant makes the fixture's owner a recipient of the definition: a named grant row, or, for allUsers, the
// definition's all-users switch (and no row naming the owner).
func (fx *codexEvalFx) grant(id uuid.UUID, mode string) {
	fx.t.Helper()
	if mode == "allUsers" {
		cliMustExec(fx.t, fx.pool, `UPDATE model_providers SET operator_all_users=true WHERE id=$1`, id)
		return
	}
	cliMustExec(fx.t, fx.pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, id, fx.owner)
}

// selectCodexSource sets the owner's selected Codex source to the shared-scope definition, the row the Codex
// source route writes.
func (fx *codexEvalFx) selectCodexSource(id uuid.UUID) {
	fx.t.Helper()
	cliMustExec(fx.t, fx.pool, "UPDATE users SET codex_provider_id=$2, codex_provider_scope_id=$3 WHERE id=$1", fx.owner, id, uuid.Nil)
}

func (fx *codexEvalFx) clearCodexSource() {
	fx.t.Helper()
	cliMustExec(fx.t, fx.pool, "UPDATE users SET codex_provider_id=NULL, codex_provider_scope_id=NULL WHERE id=$1", fx.owner)
}

// seedCodexVendorFallback gives the owner a usable default Codex credential of their own (an API key with its
// static state row), so a Codex candidate that names no provider and has no selected source would be admitted on
// it. A request refused with this credential in place was not refused for lack of one.
func (fx *codexEvalFx) seedCodexVendorFallback() uuid.UUID {
	fx.t.Helper()
	sealed, err := fx.box.Seal([]byte("eval-codex-fixture"))
	if err != nil {
		fx.t.Fatal(err)
	}
	secret := uuid.New()
	cliMustExec(fx.t, fx.pool, `INSERT INTO user_secrets (id, user_id, kind, label, ciphertext, sealed_with, is_default)
		VALUES ($1,$2,'openai_api_key','eval codex key',$3,'master',true)`, secret, fx.owner, sealed)
	cliMustExec(fx.t, fx.pool, `INSERT INTO codex_credential_state (user_secret_id, user_id, status) VALUES ($1,$2,'static')`, secret, fx.owner)
	return secret
}

// The candidate and reviewer bodies. claudeCand names no provider: with no Claude source selected it takes the
// owner's Anthropic credential.
func claudeCand(label string) string {
	return fmt.Sprintf(`{"label":%q,"harness":"claude","model":"inherit","trials":1}`, label)
}

func claudeProviderCand(label string, provider uuid.UUID) string {
	return fmt.Sprintf(`{"label":%q,"harness":"claude","model":"sonnet","provider_id":%q,"trials":1}`, label, provider)
}

func codexCand(label, provider string) string {
	if provider == "" {
		return fmt.Sprintf(`{"label":%q,"harness":"codex","model":"gpt-5.3-codex","trials":1}`, label)
	}
	return fmt.Sprintf(`{"label":%q,"harness":"codex","model":"gpt-5.3-codex","trials":1,"provider_id":%q}`, label, provider)
}

const claudeEvalLead = `{"harness":"claude","model":"opus"}`

func (fx *codexEvalFx) post(a, b string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"repo_id":%q,"issue_iid":42,"base_sha":%q,"idempotency_key":%q,"candidates":[%s,%s],"lead_reviewer":%s}`,
		fx.repo, evalFlowBase, uuid.NewString(), a, b, claudeEvalLead)
	return bearerReqBody(fx.router, http.MethodPost, "/api/evals", fx.ownerToken, body)
}

// expectEvalNotFound fails unless rec is a 404 and returns its body.
func expectEvalNotFound(t *testing.T, name string, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("%s = %d, body = %s, want 404", name, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// admitted fails unless rec created a draft and returns the draft's id. The caller deletes the draft with
// deleteDraft: an owner holds two non-terminal evals at most.
func (fx *codexEvalFx) admitted(name string, rec *httptest.ResponseRecorder) uuid.UUID {
	t := fx.t
	t.Helper()
	var view evalsvc.View
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &view) != nil || view.ID == uuid.Nil {
		t.Fatalf("%s = %d, body = %s, want 201", name, rec.Code, rec.Body.String())
	}
	return view.ID
}

func (fx *codexEvalFx) deleteDraft(name string, id uuid.UUID) {
	fx.t.Helper()
	if del := bearerReq(fx.router, http.MethodDelete, "/api/evals/"+id.String(), fx.ownerToken); del.Code != http.StatusNoContent {
		fx.t.Fatalf("delete the %s draft = %d, body = %s", name, del.Code, del.Body.String())
	}
}

// assertNothingFrozen proves that nothing was written for the owner: no eval row, no candidate row (so no
// frozen provider binding and no frozen vendor credential), and no insert into an eval table after mark.
func (fx *codexEvalFx) assertNothingFrozen(name string, mark int) {
	t := fx.t
	t.Helper()
	if n := countRowsPool(t, fx.pool, `SELECT count(*) FROM evals WHERE owner_user_id=$1`, fx.owner); n != 0 {
		t.Errorf("%s: the owner has %d evals row(s), want none", name, n)
	}
	if n := countRowsPool(t, fx.pool, `SELECT count(*) FROM eval_candidates c JOIN evals e ON e.id=c.eval_id WHERE e.owner_user_id=$1`, fx.owner); n != 0 {
		t.Errorf("%s: the owner has %d eval_candidates row(s), want none", name, n)
	}
	for _, stmt := range []string{"CreateEval", "CreateEvalCandidate"} {
		if n := fx.trace.named(mark, stmt); n != 0 {
			t.Errorf("%s: the request issued %d %s statement(s), want none", name, n, stmt)
		}
	}
	if n := fx.trace.evalInserts(mark); n != 0 {
		t.Errorf("%s: the request inserted into an eval table %d time(s), want never", name, n)
	}
}

// TestCodexOperatorEvalCandidateStaysClosedLiveDB: a Codex eval candidate that is, or resolves to, a granted
// Codex organization definition is refused with the 404 of an unknown id, byte for byte, whether it names the
// definition or takes the owner's selected Codex source, for a named grant and for all-users. Nothing is frozen:
// no eval and no candidate row, no insert statement, and no vendor credential taken instead, although the owner
// has a usable Codex API key of their own. Two controls make the refusal mean something: the Claude lane is
// admitted while the Codex selection names the definition, and the very same Codex candidate is admitted on the
// owner's own key once the selection is cleared.
func TestCodexOperatorEvalCandidateStaysClosedLiveDB(t *testing.T) {
	for _, mode := range []string{"namedGrant", "allUsers"} {
		t.Run(mode, func(t *testing.T) {
			fx := newCodexEvalFx(t)
			definition := fx.seedOrgDefinition("codex")
			fx.grant(definition, mode)
			fallback := fx.seedCodexVendorFallback()
			mark := fx.trace.mark()

			unknown := expectEvalNotFound(t, "a random Codex provider id", fx.post(codexCand("a", uuid.NewString()), claudeCand("b")))
			if got := expectEvalNotFound(t, "the granted Codex definition named explicitly", fx.post(codexCand("a", definition.String()), claudeCand("b"))); got != unknown {
				t.Errorf("the explicit granted Codex definition answered %q, want the body of an unknown id %q", got, unknown)
			}

			fx.selectCodexSource(definition)
			if got := expectEvalNotFound(t, "the selected granted Codex definition", fx.post(codexCand("a", ""), claudeCand("b"))); got != unknown {
				t.Errorf("the selected granted Codex definition answered %q, want the body of an unknown id %q", got, unknown)
			}
			// The same candidate in the second slot: the first (Claude) candidate is frozen, then the Codex one is refused,
			// and the whole request is rolled back with it.
			if got := expectEvalNotFound(t, "the selected granted Codex definition in slot b", fx.post(claudeCand("a"), codexCand("b", ""))); got != unknown {
				t.Errorf("the selected granted Codex definition in slot b answered %q, want the body of an unknown id %q", got, unknown)
			}
			fx.assertNothingFrozen("after the refused Codex requests", mark)

			// Control 1: the Codex selection does not touch the Claude lane.
			claudeMark := fx.trace.mark()
			claudeOnly := fx.admitted("two Claude candidates beside a Codex selection", fx.post(claudeCand("a"), claudeCand("b")))
			if fx.trace.named(claudeMark, "CreateEval") != 1 {
				t.Errorf("the admitted Claude request did not issue CreateEval once: the trace cannot see an eval insert")
			}
			fx.deleteDraft("Claude", claudeOnly)

			// Control 2: with the selection cleared the same Codex candidate takes the owner's own key, so the 404 above
			// was the organization definition's, not a missing credential.
			fx.clearCodexSource()
			codexDraft := fx.admitted("the Codex candidate on the owner's own key", fx.post(codexCand("a", ""), claudeCand("b")))
			if n := countRowsPool(t, fx.pool, `SELECT count(*) FROM eval_candidates
				WHERE eval_id=$1 AND label='a' AND harness='codex' AND provider_id IS NULL AND vendor_secret_id=$2`, codexDraft, fallback); n != 1 {
				t.Errorf("the Codex candidate row is not frozen on the owner's own key: %d matching row(s)", n)
			}
			fx.deleteDraft("Codex", codexDraft)
		})
	}
}

// TestCodexOperatorEvalClaudeCandidateHarnessMismatchLiveDB: a Claude eval candidate that names a granted,
// non-retired Codex organization definition with an enabled custody key is refused 400 "provider and candidate
// harness differ", for a named grant and for all-users, and nothing is frozen: no eval and no candidate row, and
// no CreateEval or CreateEvalCandidate statement. Before the grant the same request is the 404 of an unknown id,
// so the engine is not told to a caller who may not see the definition. A granted Claude organization definition
// is admitted by the same request shape, and the trace sees its inserts.
func TestCodexOperatorEvalClaudeCandidateHarnessMismatchLiveDB(t *testing.T) {
	for _, mode := range []string{"namedGrant", "allUsers"} {
		t.Run(mode, func(t *testing.T) {
			fx := newCodexEvalFx(t)
			definition := fx.seedOrgDefinition("codex")

			unknown := expectEvalNotFound(t, "a random provider id", fx.post(claudeProviderCand("a", uuid.New()), claudeCand("b")))
			if got := expectEvalNotFound(t, "the ungranted Codex definition", fx.post(claudeProviderCand("a", definition), claudeCand("b"))); got != unknown {
				t.Errorf("the ungranted Codex definition answered %q, want the body of an unknown id %q", got, unknown)
			}

			fx.grant(definition, mode)
			mark := fx.trace.mark()
			rec := fx.post(claudeProviderCand("a", definition), claudeCand("b"))
			// Both facts are asserted before either stops the test: a different refusal that is still a 400 fails the
			// message, and a different status fails the first.
			refused := true
			if rec.Code != http.StatusBadRequest {
				t.Errorf("a Claude candidate naming the granted Codex definition = %d, body = %s, want 400", rec.Code, rec.Body.String())
				refused = false
			}
			if !strings.Contains(rec.Body.String(), "provider and candidate harness differ") {
				t.Errorf("a Claude candidate naming the granted Codex definition: body = %s, want the message %q", rec.Body.String(), "provider and candidate harness differ")
				refused = false
			}
			if !refused {
				t.FailNow()
			}
			var body struct{ Error, Reason string }
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Reason != evalsvc.ErrInvalidRequest.Error() {
				t.Errorf("the refusal reason = %q (%v), want %q", body.Reason, err, evalsvc.ErrInvalidRequest.Error())
			}
			fx.assertNothingFrozen("after the harness mismatch", mark)

			// Control: the same request shape on a granted Claude organization definition is admitted, and the trace
			// shows the inserts the refused request did not make.
			claudeDefinition := fx.seedOrgDefinition("claude")
			fx.grant(claudeDefinition, mode)
			controlMark := fx.trace.mark()
			draft := fx.admitted("a Claude candidate naming a granted Claude definition", fx.post(claudeProviderCand("a", claudeDefinition), claudeCand("b")))
			if eval, cands := fx.trace.named(controlMark, "CreateEval"), fx.trace.named(controlMark, "CreateEvalCandidate"); eval != 1 || cands != 2 {
				t.Errorf("the admitted request issued CreateEval %d and CreateEvalCandidate %d time(s), want 1 and 2: the trace cannot see the inserts", eval, cands)
			}
			fx.deleteDraft("Claude definition", draft)
		})
	}
}
