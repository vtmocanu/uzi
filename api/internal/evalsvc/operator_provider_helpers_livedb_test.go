package evalsvc

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// operator_provider_helpers_livedb_test.go holds the fixtures of issue #4900's organization-funded eval trial
// tests (operator_provider_trial_livedb_test.go): an organization-funded definition with its custody row and the
// administrator-side writes that change it (grant, revoke, rotate, disable, retire, edit, prune), an eval owner
// with a second user holding a named grant, a statement tracer that records SQL and arguments and can pause or
// cancel a call at an exact statement, and a pg_stat_activity wait detector. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

const (
	// opBase is the one destination the test resolver allows.
	opBase = "https://gw.example.com/anthropic"
	// opModelMap maps every Claude alias a candidate may name.
	opModelMap = `{"opus":{"model":"corp-opus"},"sonnet":{"model":"corp-sonnet"},"haiku":{"model":"corp-haiku"}}`
	// opHaikuOnlyMap maps only the required alias, so a candidate that names sonnet names an unmapped model.
	opHaikuOnlyMap = `{"haiku":{"model":"corp-haiku"}}`
	opCodexModel   = "gpt-6-sol"

	opAdmitStmt        = "-- name: AdmitEvalTrial"
	opDefLockStmt      = "-- name: LockOperatorBindingDefinitionForInherit"
	opSelectedLockStmt = "-- name: LockSelectedProviderForFreeze"
	opStopStmt         = "-- name: StopEvalAdmission"
)

type opEnv struct {
	dsn  string
	pool *pgxpool.Pool
	q    *store.Queries
}

func newOpEnv(t *testing.T) *opEnv {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL is unset")
	}
	ctx := t.Context()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &opEnv{dsn: dsn, pool: pool, q: store.New(pool)}
}

func (e *opEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (e *opEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// newPool opens a second pool on the same database, closed with the test.
func (e *opEnv) newPool(t *testing.T, opts ...store.PoolOption) *pgxpool.Pool {
	t.Helper()
	pool, err := store.OpenPool(t.Context(), e.dsn, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// opLockTimeout makes every connection of a pool fail a lock wait after d, as the server's lock_timeout.
func opLockTimeout(d string) store.PoolOption {
	return func(cfg *pgxpool.Config) {
		if cfg.ConnConfig.RuntimeParams == nil {
			cfg.ConnConfig.RuntimeParams = map[string]string{}
		}
		cfg.ConnConfig.RuntimeParams["lock_timeout"] = d
	}
}

// opDefaultIsolation makes every transaction of a pool begin at the given isolation level unless it sets its own,
// as the server's default_transaction_isolation does.
func opDefaultIsolation(level string) store.PoolOption {
	return func(cfg *pgxpool.Config) {
		if cfg.ConnConfig.RuntimeParams == nil {
			cfg.ConnConfig.RuntimeParams = map[string]string{}
		}
		cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = level
	}
}

func (e *opEnv) newUser(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	e.exec(t, `INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, id, id.String()+"@operator-eval.test")
	return id
}

// newOwner is an eval owner: a user with a forge connection, an enabled repo and the default Anthropic alias the
// lead reviewer resolves.
func (e *opEnv) newOwner(t *testing.T) (owner, repo uuid.UUID) {
	t.Helper()
	owner = e.newUser(t)
	conn := uuid.New()
	repo = uuid.New()
	e.exec(t, `INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
	e.exec(t, `INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/eval','https://forge.test/g/eval','main',true)`, repo, conn)
	e.exec(t, `INSERT INTO user_secrets (user_id,kind,label,ciphertext,sealed_with,is_default)
		VALUES ($1,'anthropic_token','reviewer',$2,'master',true)`, owner, []byte{1})
	return owner, repo
}

// newPersonalProvider is the owner's own Claude definition at opBase with revision 1 and the owner's key for
// it: the per-user-key arm the organization-funded one sits beside. It returns the definition and the key row.
func (e *opEnv) newPersonalProvider(t *testing.T, owner uuid.UUID) (provider, key uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	p, err := e.q.InsertModelProvider(ctx, store.InsertModelProviderParams{OwnerUserID: owner, Name: "personal-" + uuid.NewString()[:8], Engine: "claude"})
	if err != nil {
		t.Fatalf("insert the personal definition: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = e.pool.Exec(bg, `DELETE FROM user_secrets WHERE provider_id = $1`, p.ID)
		_, _ = e.pool.Exec(bg, `DELETE FROM model_providers WHERE id = $1`, p.ID)
	})
	if err := e.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "anthropic_messages", BaseUrl: opBase, AuthStyle: "bearer", ModelMap: []byte(opModelMap),
	}); err != nil {
		t.Fatalf("insert the personal revision: %v", err)
	}
	secret, err := e.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
		UserID: owner, Label: p.ID.String(), Ciphertext: []byte{1}, SealedWith: "master", ProviderID: pgtype.UUID{Bytes: p.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("insert the personal key: %v", err)
	}
	return p.ID, secret.ID
}

// opCodexMap maps the Codex reviewer model a cross-reviewer scenario names.
const opCodexMap = `{"default":{"model":"codex-default"},"gpt-6-sol":{"model":"codex-review"}}`

// newPersonalCodexProvider is the owner's own Codex definition at opBase with revision 1 and the owner's key for
// it: a per-user-key reviewer beside an organization-funded Claude one. It returns the definition and the key row.
func (e *opEnv) newPersonalCodexProvider(t *testing.T, owner uuid.UUID) (provider, key uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	p, err := e.q.InsertModelProvider(ctx, store.InsertModelProviderParams{OwnerUserID: owner, Name: "codex-" + uuid.NewString()[:8], Engine: "codex"})
	if err != nil {
		t.Fatalf("insert the personal Codex definition: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = e.pool.Exec(bg, `DELETE FROM user_secrets WHERE provider_id = $1`, p.ID)
		_, _ = e.pool.Exec(bg, `DELETE FROM model_providers WHERE id = $1`, p.ID)
	})
	if err := e.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "openai_responses", BaseUrl: opBase, AuthStyle: "bearer", ModelMap: []byte(opCodexMap),
	}); err != nil {
		t.Fatalf("insert the personal Codex revision: %v", err)
	}
	secret, err := e.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
		UserID: owner, Label: p.ID.String(), Ciphertext: []byte{1}, SealedWith: "master", ProviderID: pgtype.UUID{Bytes: p.ID, Valid: true},
	})
	if err != nil {
		t.Fatalf("insert the personal Codex key: %v", err)
	}
	return p.ID, secret.ID
}

// waitLockWait blocks until a backend is waiting on a heavyweight lock inside a statement whose text starts with
// prefix (pg_stat_activity), so a test knows a call reached the lock it is about to be held behind.
func (e *opEnv) waitLockWait(t *testing.T, prefix string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND query LIKE $1 AND wait_event_type = 'Lock'`, prefix+"%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no backend waited on a lock inside a statement starting %q", prefix)
}

// operatorDef is an organization-funded definition with revision 1 at opBase, a custody row holding an opaque
// key, and the administrator writes that change it.
type operatorDef struct {
	t       *testing.T
	env     *opEnv
	engine  string
	id      uuid.UUID
	custody uuid.UUID
	keyRev  int64
}

func (e *opEnv) newOperatorDefFor(t *testing.T, engine, modelMap string) *operatorDef {
	t.Helper()
	protocol := "anthropic_messages"
	if modelMap == "" {
		modelMap = opModelMap
	}
	if engine == "codex" {
		protocol = "openai_responses"
		modelMap = `{"default":{"model":"gateway-default"},"` + opCodexModel + `":{"model":"gateway-codex"}}`
	}
	ctx := t.Context()
	p, err := e.q.InsertSharedOperatorModelProvider(ctx, store.InsertSharedOperatorModelProviderParams{Name: "operator-" + uuid.NewString()[:8], Engine: engine})
	if err != nil {
		t.Fatalf("insert the operator definition: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		clearSelection := `UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE claude_provider_id = $1`
		if engine == "codex" {
			clearSelection = `UPDATE users SET codex_provider_id = NULL, codex_provider_scope_id = NULL WHERE codex_provider_id = $1`
		}
		if _, err := e.pool.Exec(bg, clearSelection, p.ID); err != nil {
			t.Errorf("clear the selections of the definition: %v", err)
		}
		if _, err := e.pool.Exec(bg, `DELETE FROM model_providers WHERE id = $1`, p.ID); err != nil {
			t.Errorf("delete the operator definition: %v", err)
		}
	})
	if err := e.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: protocol, BaseUrl: opBase, AuthStyle: "bearer", ModelMap: []byte(modelMap),
	}); err != nil {
		t.Fatalf("insert revision 1: %v", err)
	}
	if _, err := e.q.InsertOperatorProviderKey(ctx, store.InsertOperatorProviderKeyParams{
		ProviderID: p.ID, Ciphertext: []byte("org-gw-key-" + uuid.NewString()), SetBy: uuid.New(),
	}); err != nil {
		t.Fatalf("insert the custody row: %v", err)
	}
	d := &operatorDef{t: t, env: e, engine: engine, id: p.ID}
	d.refresh()
	return d
}

// refresh re-reads the current custody identity into the fixture.
func (d *operatorDef) refresh() {
	d.t.Helper()
	if err := d.env.pool.QueryRow(d.t.Context(), `SELECT id, key_rev FROM model_provider_operator_keys WHERE provider_id = $1`, d.id).
		Scan(&d.custody, &d.keyRev); err != nil {
		d.t.Fatalf("read the custody row: %v", err)
	}
}

func (d *operatorDef) sealedKey() []byte { return []byte("org-gw-key-" + uuid.NewString()) }

// seal replaces the custody key with one sealed under box for this definition, as the administrator's key write
// does (the same custody row at its next key_rev), and returns the plaintext a real claim delivers. The other key
// writes of this fixture store an opaque value no claim could open.
func (d *operatorDef) seal(box *secretbox.Box) string {
	d.t.Helper()
	return d.sealPlain(box, "org-gw-key-"+uuid.NewString())
}

func (d *operatorDef) sealPlain(box *secretbox.Box, plain string) string {
	d.t.Helper()
	sealed, err := operatorkey.Seal(box, d.id, []byte(plain))
	if err != nil {
		d.t.Fatalf("seal the key: %v", err)
	}
	if _, err := d.env.q.ReplaceOperatorProviderKey(d.t.Context(), store.ReplaceOperatorProviderKeyParams{
		ProviderID: d.id, Ciphertext: sealed, SetBy: uuid.New(),
	}); err != nil {
		d.t.Fatalf("replace the key with a sealed one: %v", err)
	}
	d.refresh()
	return plain
}

// rotateKey is the administrator's key replace: the same custody row at a new key_rev.
func (d *operatorDef) rotateKey() {
	d.t.Helper()
	if _, err := d.env.q.ReplaceOperatorProviderKey(d.t.Context(), store.ReplaceOperatorProviderKeyParams{
		ProviderID: d.id, Ciphertext: d.sealedKey(), SetBy: uuid.New(),
	}); err != nil {
		d.t.Fatalf("replace the key: %v", err)
	}
	d.refresh()
}

func (d *operatorDef) disableKey() {
	d.t.Helper()
	if n, err := d.env.q.DisableOperatorProviderKey(d.t.Context(), d.id); err != nil || n != 1 {
		d.t.Fatalf("disable the key: n=%d err=%v", n, err)
	}
	d.refresh()
}

func (d *operatorDef) deleteKey() {
	d.t.Helper()
	if n, err := d.env.q.DeleteOperatorProviderKey(d.t.Context(), d.id); err != nil || n != 1 {
		d.t.Fatalf("delete the key: n=%d err=%v", n, err)
	}
}

// restoreKey is a set after a delete: a new custody row (a new id) at a larger key_rev.
func (d *operatorDef) restoreKey() {
	d.t.Helper()
	if _, err := d.env.q.InsertOperatorProviderKey(d.t.Context(), store.InsertOperatorProviderKeyParams{
		ProviderID: d.id, Ciphertext: d.sealedKey(), SetBy: uuid.New(),
	}); err != nil {
		d.t.Fatalf("restore the key: %v", err)
	}
	d.refresh()
}

func (d *operatorDef) retire() {
	d.t.Helper()
	if n, err := d.env.q.RetireSharedModelProvider(d.t.Context(), d.id); err != nil || n != 1 {
		d.t.Fatalf("retire the definition: n=%d err=%v", n, err)
	}
}

func (d *operatorDef) grant(user uuid.UUID) {
	d.t.Helper()
	d.env.exec(d.t, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, d.id, user)
}

func (d *operatorDef) revoke(user uuid.UUID) {
	d.t.Helper()
	if _, err := d.env.q.DeleteModelProviderGrant(d.t.Context(), store.DeleteModelProviderGrantParams{ProviderID: d.id, UserID: user}); err != nil {
		d.t.Fatalf("revoke the grant: %v", err)
	}
}

// allowAllUsers turns the all-users switch on: every user may use the definition without a named grant.
func (d *operatorDef) allowAllUsers() {
	d.t.Helper()
	d.env.exec(d.t, `UPDATE model_providers SET operator_all_users = true WHERE id = $1`, d.id)
}

// wantGranted asserts whether the user may use the definition, through the grant read the service itself uses.
func (d *operatorDef) wantGranted(user uuid.UUID, want bool) {
	d.t.Helper()
	got, err := d.env.q.GetOperatorBindingGrant(d.t.Context(), store.GetOperatorBindingGrantParams{ProviderID: d.id, UserID: user})
	if err != nil || got != want {
		d.t.Fatalf("user %s granted = %t (%v), want %t", user, got, err, want)
	}
}

// holdEdit takes the definition row FOR NO KEY UPDATE, as an administrator's edit in flight does, and returns
// its release (a rollback). It is released by the test cleanup too.
func (d *operatorDef) holdEdit() (release func()) {
	d.t.Helper()
	tx, err := d.env.pool.Begin(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := store.New(tx).LockSharedModelProviderForEdit(d.t.Context(), d.id); err != nil {
		_ = tx.Rollback(d.t.Context())
		d.t.Fatalf("lock the definition for edit: %v", err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	d.t.Cleanup(release)
	return release
}

// beginRevoke is the administrator's revoke in flight: the definition locked for edit first, the grant deleted
// when finish runs, then committed. Until finish returns, the revoke is uncommitted.
func (d *operatorDef) beginRevoke(user uuid.UUID) (finish func()) {
	d.t.Helper()
	tx, err := d.env.pool.Begin(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := store.New(tx).LockSharedModelProviderForEdit(d.t.Context(), d.id); err != nil {
		_ = tx.Rollback(d.t.Context())
		d.t.Fatalf("lock the definition for edit: %v", err)
	}
	var once sync.Once
	d.t.Cleanup(func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) })
	return func() {
		once.Do(func() {
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := store.New(tx).DeleteModelProviderGrant(context.Background(), store.DeleteModelProviderGrantParams{ProviderID: d.id, UserID: user}); err != nil {
				d.t.Errorf("delete the grant: %v", err)
				return
			}
			if err := tx.Commit(context.Background()); err != nil {
				d.t.Errorf("commit the revoke: %v", err)
			}
		})
	}
}

// edit is the administrator's edit committed at once: the next revision at opBase with opModelMap.
func (d *operatorDef) edit() int32 {
	d.t.Helper()
	return d.beginEdit().commit()
}

// opEdit is an edit in flight: the definition row held FOR NO KEY UPDATE until commit.
type opEdit struct {
	d    *operatorDef
	tx   pgx.Tx
	once sync.Once
}

func (d *operatorDef) beginEdit() *opEdit {
	d.t.Helper()
	tx, err := d.env.pool.Begin(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := store.New(tx).LockSharedModelProviderForEdit(d.t.Context(), d.id); err != nil {
		_ = tx.Rollback(d.t.Context())
		d.t.Fatalf("lock the definition for edit: %v", err)
	}
	e := &opEdit{d: d, tx: tx}
	d.t.Cleanup(func() { e.once.Do(func() { _ = tx.Rollback(context.Background()) }) })
	return e
}

// commit advances current_revision, inserts that revision (at opBase with opModelMap) and commits, releasing the
// definition row.
func (e *opEdit) commit() int32 {
	e.d.t.Helper()
	var revision int32
	e.once.Do(func() {
		ctx := context.Background()
		defer func() { _ = e.tx.Rollback(ctx) }()
		q := store.New(e.tx)
		var err error
		if revision, err = q.BumpSharedModelProviderRevision(ctx, e.d.id); err != nil {
			e.d.t.Errorf("bump the revision: %v", err)
			return
		}
		if err := q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
			ProviderID: e.d.id, Revision: revision, Protocol: "anthropic_messages", BaseUrl: opBase, AuthStyle: "bearer", ModelMap: []byte(opModelMap),
		}); err != nil {
			e.d.t.Errorf("insert revision %d: %v", revision, err)
			return
		}
		if err := e.tx.Commit(ctx); err != nil {
			e.d.t.Errorf("commit the edit: %v", err)
		}
	})
	if revision == 0 {
		e.d.t.FailNow()
	}
	return revision
}

// prune is the administrator's revision prune after an edit commits.
func (d *operatorDef) prune() int64 {
	d.t.Helper()
	n, err := d.env.q.PruneSharedModelProviderRevisions(d.t.Context(), d.id)
	if err != nil {
		d.t.Fatalf("prune the revisions: %v", err)
	}
	return n
}

func (d *operatorDef) hasRevision(revision int32) bool {
	d.t.Helper()
	return d.env.count(d.t, `SELECT count(*) FROM model_provider_revisions WHERE provider_id = $1 AND revision = $2`, d.id, revision) == 1
}

// selectFor makes the definition the user's selected Claude source. A shared definition's scope is the nil UUID.
func (d *operatorDef) selectFor(user uuid.UUID) {
	d.t.Helper()
	if d.engine == "codex" {
		d.env.exec(d.t, `UPDATE users SET codex_provider_id = $2, codex_provider_scope_id = $3 WHERE id = $1`, user, d.id, uuid.Nil)
		return
	}
	d.env.exec(d.t, `UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = $3 WHERE id = $1`, user, d.id, uuid.Nil)
}

// plantDecoy files the user's own Claude provider key under the SAME id as the custody row and for the same
// definition: the fallback a code path that mixed the two key stores up would find.
func (d *operatorDef) plantDecoy(user uuid.UUID) {
	d.t.Helper()
	d.env.exec(d.t, `INSERT INTO user_secrets (id, user_id, kind, label, is_default, auto_eligible, ciphertext, sealed_with, provider_id, provider_scope_id)
		VALUES ($1, $2, 'anthropic_compatible_key', $3, false, false, decode('01','hex'), 'master', $4, $5)`,
		d.custody, user, "decoy-"+uuid.NewString(), d.id, uuid.Nil)
}

// opScenario is one eval owner and a second user (U2) with a named grant on one definition, all-users off, and a
// service whose resolver allows opBase.
type opScenario struct {
	env      *opEnv
	owner    uuid.UUID
	other    uuid.UUID
	repo     uuid.UUID
	def      *operatorDef
	src      *sourceFixture
	resolver *evalProviderResolver
	svc      *Service
}

func (e *opEnv) newScenario(t *testing.T, modelMap string) *opScenario {
	t.Helper()
	return e.newScenarioFor(t, "claude", modelMap)
}

func (e *opEnv) newScenarioFor(t *testing.T, engine, modelMap string) *opScenario {
	t.Helper()
	owner, repo := e.newOwner(t)
	other := e.newUser(t)
	def := e.newOperatorDefFor(t, engine, modelMap)
	def.grant(owner)
	def.grant(other)
	src := &sourceFixture{base: strings.Repeat("a", 40), issue: forge.Issue{IID: 9, State: "opened"}}
	resolver := &evalProviderResolver{Service: workersvc.New(e.q, nil, workersvc.Params{}), allowed: opBase}
	return &opScenario{env: e, owner: owner, other: other, repo: repo, def: def, src: src, resolver: resolver, svc: New(e.pool, src, resolver)}
}

// serviceOn is the scenario's service over another pool (a traced or lock-limited one).
func (s *opScenario) serviceOn(pool *pgxpool.Pool) *Service { return New(pool, s.src, s.resolver) }

func (s *opScenario) operatorModel() string {
	if s.def.engine == "codex" {
		return opCodexModel
	}
	return "sonnet"
}

// explicit names the organization-funded definition by id.
func (s *opScenario) explicit(label string) Candidate {
	id := s.def.id
	return Candidate{Label: label, Harness: s.def.engine, Model: s.operatorModel(), ProviderID: &id, Trials: 1}
}

// selected names no provider so the owner's selected source for this harness applies.
func (s *opScenario) selected(label string) Candidate {
	c := s.explicit(label)
	c.ProviderID = nil
	if c.Harness == "claude" {
		c.Model = "inherit"
	}
	return c
}

// vendor names no provider and has no selection: the owner's default Anthropic alias applies.
func (s *opScenario) vendor(label string) Candidate {
	return Candidate{Label: label, Harness: "claude", Model: "sonnet", Trials: 1}
}

func (s *opScenario) request(a, b Candidate) CreateRequest {
	return CreateRequest{RepoID: s.repo, IssueIID: 9, IdempotencyKey: uuid.NewString(), Candidates: []Candidate{a, b},
		LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "opus"}}
}

func (s *opScenario) create(ctx context.Context, a, b Candidate) (View, error) {
	return s.svc.Create(ctx, s.owner, s.request(a, b))
}

// draft is a draft of two explicit organization-funded candidates, one trial each.
func (s *opScenario) draft(t *testing.T) View {
	t.Helper()
	view, err := s.create(t.Context(), s.explicit("a"), s.explicit("b"))
	if err != nil {
		t.Fatalf("create the draft: %v", err)
	}
	return view
}

func (s *opScenario) confirm(ctx context.Context, svc *Service, view View) (View, error) {
	return svc.Confirm(ctx, s.owner, view.ID, view.Revision, true, false, true)
}

// running is a confirmed eval: trial 1 admitted, trial 2 still not started.
func (s *opScenario) running(t *testing.T) View {
	t.Helper()
	draft := s.draft(t)
	view, err := s.confirm(t.Context(), s.svc, draft)
	if err != nil || view.Status != "running" || len(view.Trials) != 2 || view.Trials[0].RunID == nil || view.Trials[1].RunID != nil {
		t.Fatalf("confirm the draft: status=%q trials=%d err=%v", view.Status, len(view.Trials), err)
	}
	return view
}

func (s *opScenario) selectOperator() { s.def.selectFor(s.owner) }

func (s *opScenario) candidates(t *testing.T, evalID uuid.UUID) []store.EvalCandidate {
	t.Helper()
	rows, err := s.env.q.ListEvalCandidates(t.Context(), evalID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("candidates = %d, err=%v", len(rows), err)
	}
	return rows
}

func (s *opScenario) runCount(t *testing.T) int {
	t.Helper()
	return s.env.count(t, `SELECT count(*) FROM runs WHERE user_id = $1`, s.owner)
}

func (s *opScenario) evalCount(t *testing.T) int {
	t.Helper()
	return s.env.count(t, `SELECT count(*) FROM evals WHERE owner_user_id = $1`, s.owner)
}

func (s *opScenario) trialLinks(t *testing.T, evalID uuid.UUID) int {
	t.Helper()
	return s.env.count(t, `SELECT count(*) FROM eval_trials WHERE eval_id = $1 AND run_id IS NOT NULL`, evalID)
}

// evalState is the eval's status and failure reason as stored.
func (s *opScenario) evalState(t *testing.T, evalID uuid.UUID) (status, reason string) {
	t.Helper()
	var r *string
	if err := s.env.pool.QueryRow(t.Context(), `SELECT status, failure_reason FROM evals WHERE id = $1`, evalID).Scan(&status, &r); err != nil {
		t.Fatal(err)
	}
	if r != nil {
		reason = *r
	}
	return status, reason
}

// trialState is a trial's status and failure reason as stored (nil: no reason).
func (s *opScenario) trialState(t *testing.T, trialID uuid.UUID) (status string, reason *string) {
	t.Helper()
	if err := s.env.pool.QueryRow(t.Context(), `SELECT status, failure_reason FROM eval_trials WHERE id = $1`, trialID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	return status, reason
}

func (s *opScenario) run(t *testing.T, trialID uuid.UUID) store.Run {
	t.Helper()
	var id uuid.UUID
	if err := s.env.pool.QueryRow(t.Context(), `SELECT run_id FROM eval_trials WHERE id = $1`, trialID).Scan(&id); err != nil {
		t.Fatalf("trial %s has no run: %v", trialID, err)
	}
	run, err := s.env.q.GetRunByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// completeTrial settles an admitted trial and its run as completed, as the worker's settlement would, so the
// eval may admit the next trial.
func (s *opScenario) completeTrial(t *testing.T, trialID uuid.UUID) {
	t.Helper()
	s.env.exec(t, `UPDATE runs SET status = 'completed', finished_at = clock_timestamp()
		WHERE id = (SELECT run_id FROM eval_trials WHERE id = $1)`, trialID)
	s.env.exec(t, `UPDATE eval_trials SET status = 'completed', finished_at = clock_timestamp(),
		usage_finalized_at = clock_timestamp(), usage_snapshot = '{}', cost_status = 'unreported' WHERE id = $1`, trialID)
}

// wantFrozenOperator asserts both candidates froze the organization-funded binding at revision, with the custody
// row's identity and key_rev, and no vendor alias.
func (s *opScenario) wantFrozenOperator(t *testing.T, evalID uuid.UUID, revision int32) {
	t.Helper()
	for _, c := range s.candidates(t, evalID) {
		if !c.ProviderID.Valid || uuid.UUID(c.ProviderID.Bytes) != s.def.id || !c.ProviderRevision.Valid || c.ProviderRevision.Int32 != revision ||
			c.ProviderKeyMode.String != "operator_key" || !c.ProviderKeySecretID.Valid || uuid.UUID(c.ProviderKeySecretID.Bytes) != s.def.custody ||
			!c.ProviderKeyRev.Valid || c.ProviderKeyRev.Int64 != s.def.keyRev {
			t.Fatalf("candidate %s froze provider=%v revision=%v mode=%q custody=%v key_rev=%v, want %s revision %d operator_key custody %s key_rev %d",
				c.Label, c.ProviderID, c.ProviderRevision, c.ProviderKeyMode.String, c.ProviderKeySecretID, c.ProviderKeyRev,
				s.def.id, revision, s.def.custody, s.def.keyRev)
		}
		if c.VendorSecretID.Valid || c.VendorAuthMode.Valid || c.VendorEnablementRev.Valid || c.Harness != s.def.engine || c.Model != s.operatorModel() {
			t.Fatalf("candidate %s froze vendor columns %v/%v/%v and harness/model %s/%s, want no vendor binding and %s/%s",
				c.Label, c.VendorSecretID, c.VendorAuthMode, c.VendorEnablementRev, c.Harness, c.Model, s.def.engine, s.operatorModel())
		}
	}
}

// wantOperatorRun asserts an admitted trial run is bound to the organization binding at revision 1, the revision
// every scenario freezes, and carries no vendor, override or Codex credential.
func (s *opScenario) wantOperatorRun(t *testing.T, trialID uuid.UUID) store.Run {
	t.Helper()
	run := s.run(t, trialID)
	if run.Harness != s.def.engine || run.Model.String != s.operatorModel() {
		t.Fatalf("trial run harness/model = %s/%s, want %s/%s", run.Harness, run.Model.String, s.def.engine, s.operatorModel())
	}
	if run.Kind != "eval_trial" || !run.ModelProviderID.Valid || uuid.UUID(run.ModelProviderID.Bytes) != s.def.id ||
		run.ModelProviderRevision.Int32 != 1 || run.ModelProviderKeyMode.String != "operator_key" ||
		!run.ModelProviderKeySecretID.Valid || uuid.UUID(run.ModelProviderKeySecretID.Bytes) != s.def.custody ||
		run.ModelProviderKeyRev.Int64 != s.def.keyRev {
		t.Fatalf("run %s kind=%q provider=%v revision=%v mode=%q custody=%v key_rev=%v, want an eval_trial bound to %s revision 1 operator_key custody %s key_rev %d",
			run.ID, run.Kind, run.ModelProviderID, run.ModelProviderRevision, run.ModelProviderKeyMode.String, run.ModelProviderKeySecretID,
			run.ModelProviderKeyRev, s.def.id, s.def.custody, s.def.keyRev)
	}
	if run.AnthropicSecretID.Valid || run.CredentialOverrideMode.Valid || run.CredentialOverrideSecretID.Valid ||
		run.CodexSecretID.Valid || run.CodexAuthMode.Valid {
		t.Fatalf("run %s carries a vendor or override credential: anthropic=%v override=%v/%v codex=%v/%v",
			run.ID, run.AnthropicSecretID, run.CredentialOverrideMode, run.CredentialOverrideSecretID, run.CodexSecretID, run.CodexAuthMode)
	}
	return run
}

// wantDraftUntouched asserts a refused confirm left the draft as it was: still a draft at its revision, no trial
// linked to a run, no run for the owner.
func (s *opScenario) wantDraftUntouched(t *testing.T, draft View) {
	t.Helper()
	view, err := s.svc.Get(t.Context(), s.owner, draft.ID)
	if err != nil || view.Status != "draft" || view.Revision != draft.Revision || s.trialLinks(t, draft.ID) != 0 || s.runCount(t) != 0 {
		t.Fatalf("draft after the refusal: status=%q revision=%d (was %d) links=%d runs=%d err=%v, want an untouched draft",
			view.Status, view.Revision, draft.Revision, s.trialLinks(t, draft.ID), s.runCount(t), err)
	}
}

// opStmt is one traced statement: its SQL, its error and the arguments it was sent with.
type opStmt struct {
	sql  string
	err  error
	args []any
}

type (
	opSQLKey  struct{}
	opArgsKey struct{}
)

// opHook runs fn once, on the goroutine of the statement that ends it: the first statement ending with sql
// starting with prefix, once a statement starting with since (if any) has ended.
type opHook struct {
	since, prefix string
	fn            func()
	armed, fired  bool
}

// opTracer is a pgx.QueryTracer that records every statement of the pool it is installed on, with its
// arguments, and runs hooks at exact statements.
type opTracer struct {
	mu    sync.Mutex
	stmts []opStmt
	hooks []*opHook
}

func (tr *opTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = context.WithValue(ctx, opSQLKey{}, data.SQL)
	return context.WithValue(ctx, opArgsKey{}, slices.Clone(data.Args))
}

func (tr *opTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	sql, _ := ctx.Value(opSQLKey{}).(string)
	args, _ := ctx.Value(opArgsKey{}).([]any)
	var fire []func()
	tr.mu.Lock()
	tr.stmts = append(tr.stmts, opStmt{sql: sql, err: data.Err, args: args})
	for _, h := range tr.hooks {
		switch {
		case h.fired:
		case !h.armed:
			h.armed = hasPrefixFold(sql, h.since)
		case hasPrefixFold(sql, h.prefix):
			h.fired = true
			fire = append(fire, h.fn)
		}
	}
	tr.mu.Unlock()
	for _, fn := range fire {
		fn()
	}
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func (tr *opTracer) addHook(since, prefix string, fn func()) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.hooks = append(tr.hooks, &opHook{since: since, prefix: prefix, fn: fn, armed: since == ""})
}

// named returns the statements whose SQL starts with prefix.
func (tr *opTracer) named(prefix string) []opStmt {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []opStmt
	for _, s := range tr.stmts {
		if strings.HasPrefix(s.sql, prefix) {
			out = append(out, s)
		}
	}
	return out
}

// argsMention reports whether a statement whose SQL contains sqlPart received id as one of its arguments.
func (tr *opTracer) argsMention(sqlPart string, id uuid.UUID) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for _, s := range tr.stmts {
		if !strings.Contains(s.sql, sqlPart) {
			continue
		}
		for _, a := range s.args {
			if opArgIs(a, id) {
				return true
			}
		}
	}
	return false
}

// opArgIs reports whether one statement argument is the UUID want, in any of the forms an argument takes.
func opArgIs(arg any, want uuid.UUID) bool {
	switch x := arg.(type) {
	case uuid.UUID:
		return x == want
	case *uuid.UUID:
		return x != nil && *x == want
	case pgtype.UUID:
		return x.Valid && uuid.UUID(x.Bytes) == want
	case [16]byte:
		return uuid.UUID(x) == want
	case string:
		id, err := uuid.Parse(x)
		return err == nil && id == want
	}
	return false
}

// opPause blocks the goroutine of a traced statement until resumed.
type opPause struct {
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

// pauseAfter pauses the call at the end of the first statement starting with prefix (after one starting with
// since has ended, if since is set). The pause is resumed by the test cleanup at the latest and gives up after
// a minute, so a failing test never leaves the call blocked.
func (tr *opTracer) pauseAfter(t *testing.T, since, prefix string) *opPause {
	t.Helper()
	p := &opPause{reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(p.resume)
	tr.addHook(since, prefix, func() {
		close(p.reached)
		select {
		case <-p.release:
		case <-time.After(time.Minute):
		}
	})
	return p
}

func (p *opPause) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-p.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the call never reached the statement the pause waits for")
	}
}

func (p *opPause) resume() { p.once.Do(func() { close(p.release) }) }

// cancelAfterAdmission cancels the call's context at the end of the trial admission statement.
func (tr *opTracer) cancelAfterAdmission(cancel context.CancelFunc) {
	tr.addHook("", opAdmitStmt, cancel)
}
