package workersvc

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_provider_claim_helpers_livedb_test.go holds the fixtures of the PRD #4540 M2 m3b claim tests
// (operator_provider_claim_livedb_test.go): an organization-funded definition with a KNOWN sealed key,
// the admin-side writes that change it between a run's freeze and its claim, and a statement trace that
// counts the sealed-key reads. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres.

// opSinkMarker is the trace marker of the ONE sealed-key read of a claim. The read is made immediately
// before each open and nowhere else in the claim path, so its count is the number of opens attempted.
const opSinkMarker = "-- name: GetOperatorProviderKeyForClaim :one"

// opDef is an organization-funded definition for one owner: the definition (revision 1 at pvBase), its
// custody row holding a key sealed with a known plaintext, and the admin writes that change it.
type opDef struct {
	t       *testing.T
	env     codexTestEnv
	userID  uuid.UUID
	engine  string // the definition's engine: harnessClaude or harnessCodex (PRD #5028 M2)
	op      uuid.UUID
	custody uuid.UUID
	custRev int64
	plain   string
}

// newOpDef is newOpDefFor a Claude definition.
func newOpDef(t *testing.T, env codexTestEnv, userID uuid.UUID) *opDef {
	t.Helper()
	return newOpDefFor(t, env, userID, harnessClaude)
}

// newOpDefFor seeds the definition for the engine (the engine-aware seeder, which also registers its
// cleanup) and replaces its key with one whose plaintext the test knows. The owner is NOT granted and does
// not select it.
func newOpDefFor(t *testing.T, env codexTestEnv, userID uuid.UUID, engine string) *opDef {
	t.Helper()
	d := &opDef{t: t, env: env, userID: userID, engine: engine, op: seedOperatorDefinitionFor(t, env, engine)}
	d.replaceKey()
	return d
}

func (d *opDef) seal(plain string) []byte {
	d.t.Helper()
	sealed, err := operatorkey.Seal(d.env.box, d.op, []byte(plain))
	if err != nil {
		d.t.Fatal(err)
	}
	return sealed
}

// refresh re-reads the current custody identity into the fixture.
func (d *opDef) refresh() {
	d.t.Helper()
	if err := d.env.pool.QueryRow(d.env.ctx, `SELECT id, key_rev FROM model_provider_operator_keys WHERE provider_id = $1`, d.op).Scan(&d.custody, &d.custRev); err != nil {
		d.t.Fatalf("read the custody row: %v", err)
	}
}

// replaceKey is the admin key replace: a new key_rev for the same custody row.
func (d *opDef) replaceKey() {
	d.t.Helper()
	d.plain = "org-gw-key-" + uuid.NewString()
	if _, err := d.env.q.ReplaceOperatorProviderKey(d.env.ctx, store.ReplaceOperatorProviderKeyParams{ProviderID: d.op, Ciphertext: d.seal(d.plain), SetBy: uuid.New()}); err != nil {
		d.t.Fatalf("replace the organization key: %v", err)
	}
	d.refresh()
}

func (d *opDef) disableKey() {
	d.t.Helper()
	if n, err := d.env.q.DisableOperatorProviderKey(d.env.ctx, d.op); err != nil || n != 1 {
		d.t.Fatalf("disable the organization key: n=%d err=%v", n, err)
	}
	d.refresh()
}

func (d *opDef) enableKey() {
	d.t.Helper()
	if n, err := d.env.q.EnableOperatorProviderKey(d.env.ctx, d.op); err != nil || n != 1 {
		d.t.Fatalf("enable the organization key: n=%d err=%v", n, err)
	}
	d.refresh()
}

func (d *opDef) deleteKey() {
	d.t.Helper()
	if n, err := d.env.q.DeleteOperatorProviderKey(d.env.ctx, d.op); err != nil || n != 1 {
		d.t.Fatalf("delete the organization key: n=%d err=%v", n, err)
	}
}

// restoreKey is a set after a delete: a new custody row (new id) and a larger key_rev.
func (d *opDef) restoreKey() {
	d.t.Helper()
	d.plain = "org-gw-key-" + uuid.NewString()
	if _, err := d.env.q.InsertOperatorProviderKey(d.env.ctx, store.InsertOperatorProviderKeyParams{ProviderID: d.op, Ciphertext: d.seal(d.plain), SetBy: uuid.New()}); err != nil {
		d.t.Fatalf("restore the organization key: %v", err)
	}
	d.refresh()
}

func (d *opDef) grant() {
	d.t.Helper()
	d.env.exec(`INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, d.op, d.userID)
}

func (d *opDef) setAllUsers(on bool) {
	d.t.Helper()
	d.env.exec(`UPDATE model_providers SET operator_all_users = $2 WHERE id = $1`, d.op, on)
}

// revokeTx is the admin revoke's lock order: the definition row FOR NO KEY UPDATE first, then the grant
// delete. It returns once the lock is held; finish deletes the grant and commits.
func (d *opDef) revokeTx() (finish func()) {
	d.t.Helper()
	tx, err := d.env.pool.Begin(d.env.ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := store.New(tx).LockSharedModelProviderForEdit(d.env.ctx, d.op); err != nil {
		_ = tx.Rollback(d.env.ctx)
		d.t.Fatalf("lock the definition for edit: %v", err)
	}
	return func() {
		defer func() { _ = tx.Rollback(d.env.ctx) }()
		if _, err := store.New(tx).DeleteModelProviderGrant(d.env.ctx, store.DeleteModelProviderGrantParams{ProviderID: d.op, UserID: d.userID}); err != nil {
			d.t.Errorf("delete the grant: %v", err)
			return
		}
		if err := tx.Commit(d.env.ctx); err != nil {
			d.t.Errorf("commit the revoke: %v", err)
		}
	}
}

func (d *opDef) revoke() { d.t.Helper(); d.revokeTx()() }

// holdEdit takes the definition row FOR NO KEY UPDATE (an admin edit in flight) and returns its release.
func (d *opDef) holdEdit() (release func()) {
	d.t.Helper()
	tx, err := d.env.pool.Begin(d.env.ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := store.New(tx).LockSharedModelProviderForEdit(d.env.ctx, d.op); err != nil {
		_ = tx.Rollback(d.env.ctx)
		d.t.Fatalf("lock the definition for edit: %v", err)
	}
	released := false
	return func() {
		if !released {
			released = true
			_ = tx.Rollback(context.Background())
		}
	}
}

// bindRun writes the operator binding of the definition's CURRENT custody row onto an existing run (the
// rebind of a judge or job a fixture created against a personal provider).
func (d *opDef) bindRun(runID uuid.UUID) {
	d.t.Helper()
	d.env.exec(`UPDATE runs SET model_provider_id = $2, model_provider_revision = 1, model_provider_key_mode = 'operator_key',
	    model_provider_key_secret_id = $3, model_provider_key_rev = $4 WHERE id = $1`, runID, d.op, d.custody, d.custRev)
}

// wantUnchangedBinding asserts the run still carries the operator binding it was bound with.
func (d *opDef) wantBound(runID uuid.UUID, custody uuid.UUID, rev int64) {
	d.t.Helper()
	r := mustRun(d.t, d.env, runID)
	if uuid.UUID(r.ModelProviderID.Bytes) != d.op || r.ModelProviderKeyMode.String != "operator_key" ||
		uuid.UUID(r.ModelProviderKeySecretID.Bytes) != custody || r.ModelProviderKeyRev.Int64 != rev {
		d.t.Fatalf("binding = %+v, want operator_key provider %s custody %s key_rev %d", bindingOfRun(r), d.op, custody, rev)
	}
}

// opHookTracer is a statement trace that also runs fn once, right after the first statement whose SQL
// starts with prefix finishes (with that statement's error). The callback runs on the statement's own
// goroutine, so a test uses it to commit a change at an exact point of a claim's transaction. When armAfter
// is set the hook is held back until a statement whose SQL starts with armAfter has ended, and then fires on
// the next statement that starts with prefix: it picks one occurrence of a statement that a claim issues
// more than once.
type opHookTracer struct {
	*queryTrace
	prefix   string
	armAfter string
	fn       func(err error)
	fired    bool
	armed    bool
}

func (h *opHookTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	h.queryTrace.TraceQueryEnd(ctx, conn, data)
	if h.fired || h.fn == nil {
		return
	}
	sql, _ := ctx.Value(queryTraceKey{}).(string)
	if h.armAfter != "" && !h.armed {
		h.armed = strings.HasPrefix(sql, h.armAfter)
		return
	}
	if strings.HasPrefix(sql, h.prefix) {
		h.fired = true
		h.fn(data.Err)
	}
}

// traceService rebinds svc's statements and transactions to a pool that records every statement, and
// returns the trace. repeatableRead makes the pool's connections default to REPEATABLE READ. hook, when
// set, wraps the trace with a once-only callback after the statement starting with hook.prefix.
func traceService(t *testing.T, env codexTestEnv, svc *Service, repeatableRead bool, hook *opHookTracer) *queryTrace {
	t.Helper()
	trace := &queryTrace{}
	cfg, err := pgxpool.ParseConfig(os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	if hook != nil {
		hook.queryTrace = trace
		cfg.ConnConfig.Tracer = hook
	} else {
		cfg.ConnConfig.Tracer = trace
	}
	if repeatableRead {
		cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	}
	pool, err := pgxpool.NewWithConfig(env.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if repeatableRead {
		var iso string
		if err := pool.QueryRow(env.ctx, `SHOW default_transaction_isolation`).Scan(&iso); err != nil || iso != "repeatable read" {
			t.Fatalf("pool default isolation = %q (err %v), want repeatable read", iso, err)
		}
	}
	svc.q = store.New(pool)
	svc.txBeginner = pool
	return trace
}

// sinkReads is how many times a claim read the sealed organization key (each is followed by one open).
func sinkReads(trace *queryTrace) int { return len(trace.named(opSinkMarker)) }

// wantNoFallback asserts the claim never touched the per-user-key tables or the vendor resolver.
func wantNoFallback(t *testing.T, trace *queryTrace) {
	t.Helper()
	for _, name := range []string{"GetProviderBindingKeyByID", "LockProviderBindingKeyForShareNowait", "GetModelProviderRevisionForOwner", "LockProviderBindingRevisionForKeyShareNowait"} {
		if trace.anyMentions("-- name: " + name + " ") {
			t.Fatalf("an organization-funded claim ran the per-user-key statement %s", name)
		}
	}
}
