package workersvc

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_provider_freeze_livedb_test.go is PRD #4540's freeze fence: an organization-funded
// definition forced as a user's Claude source (by SQL) that the user is not granted is refused by the
// freeze as not_granted, which is the only thing that keeps a run from binding it. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

// queryRecord is one traced statement: its SQL text, the command tag it ended with, its error and the
// arguments it was sent with.
type queryRecord struct {
	sql, tag string
	err      error
	args     []any
}

// queryTrace is a pgx.QueryTracer that records every statement of the pool it is installed on.
type queryTrace struct {
	mu      sync.Mutex
	records []queryRecord
}

// queryTraceKey carries the statement's SQL as a plain string (opHookTracer reads it as one);
// queryArgsKey carries its arguments next to it.
type queryTraceKey struct{}
type queryArgsKey struct{}

func (q *queryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = context.WithValue(ctx, queryTraceKey{}, data.SQL)
	return context.WithValue(ctx, queryArgsKey{}, slices.Clone(data.Args))
}

func (q *queryTrace) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	sql, _ := ctx.Value(queryTraceKey{}).(string)
	args, _ := ctx.Value(queryArgsKey{}).([]any)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.records = append(q.records, queryRecord{sql: sql, tag: data.CommandTag.String(), err: data.Err, args: args})
}

// uuidArgBytes reads the 16 bytes of a UUID in any of the forms a statement argument takes: uuid.UUID, a
// pointer to one, a bare [16]byte or a valid pgtype.UUID. A null pgtype.UUID is not a UUID.
func uuidArgBytes(v any) ([16]byte, bool) {
	switch x := v.(type) {
	case uuid.UUID:
		return x, true
	case *uuid.UUID:
		if x != nil {
			return *x, true
		}
	case [16]byte:
		return x, true
	case pgtype.UUID:
		return x.Bytes, x.Valid
	}
	return [16]byte{}, false
}

// queryArgIs reports whether one statement argument is the UUID want: in a UUID form, as its text, as 16
// raw bytes, or as an element of a slice of any of these.
func queryArgIs(arg any, want [16]byte) bool {
	if b, ok := uuidArgBytes(arg); ok {
		return b == want
	}
	switch x := arg.(type) {
	case string:
		id, err := uuid.Parse(x)
		return err == nil && [16]byte(id) == want
	case []byte:
		return len(x) == len(want) && [16]byte(x) == want
	}
	if rv := reflect.ValueOf(arg); rv.Kind() == reflect.Slice {
		for i := 0; i < rv.Len(); i++ {
			if queryArgIs(rv.Index(i).Interface(), want) {
				return true
			}
		}
	}
	return false
}

// argsMention reports whether any traced statement whose SQL contains sqlNeedle received an argument equal
// to value. A UUID value (uuid.UUID, [16]byte or pgtype.UUID) matches an argument in any of those forms by its
// 16 bytes; any other value is compared with reflect.DeepEqual.
func (q *queryTrace) argsMention(sqlNeedle string, value any) bool {
	want, isUUID := uuidArgBytes(value)
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.records {
		if !strings.Contains(r.sql, sqlNeedle) {
			continue
		}
		for _, a := range r.args {
			if (isUUID && queryArgIs(a, want)) || (!isUUID && reflect.DeepEqual(a, value)) {
				return true
			}
		}
	}
	return false
}

// named returns the records of the statement whose SQL starts with marker (a sqlc "-- name: X :one").
func (q *queryTrace) named(marker string) []queryRecord {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []queryRecord
	for _, r := range q.records {
		if strings.HasPrefix(r.sql, marker) {
			out = append(out, r)
		}
	}
	return out
}

func (q *queryTrace) anyMentions(needle string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.records {
		if strings.Contains(r.sql, needle) {
			return true
		}
	}
	return false
}

// mentionsOutside reports whether any statement other than one starting with exceptPrefix names needle.
func (q *queryTrace) mentionsOutside(needle, exceptPrefix string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.records {
		if !strings.HasPrefix(r.sql, exceptPrefix) && strings.Contains(r.sql, needle) {
			return true
		}
	}
	return false
}

// seedOperatorDefinition creates an organization-funded Claude definition with one revision and a sealed
// key, and registers its cleanup (selections cleared first, since a selected definition cannot be deleted).
func seedOperatorDefinition(t *testing.T, env codexTestEnv) uuid.UUID {
	t.Helper()
	return seedOperatorDefinitionFor(t, env, harnessClaude)
}

// seedOperatorDefinitionFor is seedOperatorDefinition for either engine (PRD #5028 M2): a Claude definition
// carries the Claude profile (anthropic_messages, the three-alias map), a Codex one the Codex profile
// (openai_responses, the default-slot map). The cleanup clears BOTH engines' selections of the definition,
// whichever engine it is, before deleting it.
func seedOperatorDefinitionFor(t *testing.T, env codexTestEnv, engine string) uuid.UUID {
	t.Helper()
	name, protocol, modelMap := "operator-", "anthropic_messages", pvDefaultMap
	switch engine {
	case harnessClaude:
	case harnessCodex:
		name, protocol, modelMap = "codex-operator-", "openai_responses", codexOperatorModelMap
	default:
		t.Fatalf("seedOperatorDefinitionFor: unknown engine %q", engine)
	}
	p, err := env.q.InsertSharedOperatorModelProvider(env.ctx, store.InsertSharedOperatorModelProviderParams{Name: name + uuid.NewString()[:8], Engine: engine})
	if err != nil {
		t.Fatalf("insert operator definition: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := env.pool.Exec(ctx, `UPDATE users SET claude_provider_id = NULL, claude_provider_scope_id = NULL WHERE claude_provider_id = $1`, p.ID); err != nil {
			t.Errorf("clear forced Claude selections in cleanup: %v", err)
		}
		if _, err := env.pool.Exec(ctx, `UPDATE users SET codex_provider_id = NULL, codex_provider_scope_id = NULL WHERE codex_provider_id = $1`, p.ID); err != nil {
			t.Errorf("clear forced Codex selections in cleanup: %v", err)
		}
		if _, err := env.pool.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, p.ID); err != nil {
			t.Errorf("delete operator definition in cleanup: %v", err)
		}
	})
	if err := env.q.InsertModelProviderRevision(env.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: protocol, BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(modelMap),
	}); err != nil {
		t.Fatalf("insert operator revision: %v", err)
	}
	sealed, err := operatorkey.Seal(env.box, p.ID, []byte("org-gw-key-"+uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.q.InsertOperatorProviderKey(env.ctx, store.InsertOperatorProviderKeyParams{ProviderID: p.ID, Ciphertext: sealed, SetBy: uuid.New()}); err != nil {
		t.Fatalf("insert operator custody row: %v", err)
	}
	return p.ID
}

// TestOperatorSelectionFreezeFenceLiveDB: with a user's claude_provider_id and claude_provider_scope_id
// forced (in SQL) to an organization-funded definition the user is NOT granted, freezeProviderSource refuses
// it as not_granted (PRD #4540 M2; M1 read it as provider_missing). The freeze lock reads by the selection's
// identity, so it takes the row (SELECT 1) and the separate re-read, which carries the grant term, is what
// refuses. The oracle is the statement trace on a test-owned pool: the lock statement ran once and found the
// row, the source read ran twice (the pre-lock read and the in-lock re-read), and no statement other than
// the resolver names the custody table or the sealed key.
func TestOperatorSelectionFreezeFenceLiveDB(t *testing.T) {
	pf := newPCFix(t)
	op := seedOperatorDefinition(t, pf.env)
	pf.env.exec(`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = '`+sharedScopeID+`' WHERE id = $1`, pf.userID, op)

	trace := &queryTrace{}
	cfg, err := pgxpool.ParseConfig(os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(pf.env.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(pf.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(pf.env.ctx) }()

	_, err = pf.svc.freezeProviderSource(pf.env.ctx, tx, store.New(tx), pf.userID)
	var unusable *ProviderSourceUnusableError
	if !errors.As(err, &unusable) || unusable.Reason != SourceUnusableNotGranted || unusable.ProviderID != op {
		t.Fatalf("freezeProviderSource on a forced, ungranted operator selection = %v, want not_granted for %s", err, op)
	}

	lock := trace.named("-- name: LockSelectedProviderForFreeze :one")
	if len(lock) != 1 || lock[0].tag != "SELECT 1" {
		t.Fatalf("LockSelectedProviderForFreeze trace = %+v, want exactly one statement that ended SELECT 1", lock)
	}
	if trace.anyMentions("-- name: LockModelProviderForShare") {
		t.Fatal("the freeze still takes the per-user-key share lock")
	}
	if reads := trace.named("-- name: GetUserProviderSource :one"); len(reads) != 2 {
		t.Fatalf("GetUserProviderSource ran %d times, want 2 (the pre-lock read and the in-lock re-read)", len(reads))
	}
	// The selected-source resolver joins the custody row for identity and enablement (PRD #4540 R5 (c)); no
	// other freeze statement may touch the custody table, and none may name the sealed key.
	if trace.mentionsOutside("model_provider_operator_keys", "-- name: GetUserProviderSource :one") {
		t.Fatal("the freeze read the organization key custody table outside the selected-source resolver")
	}
	if trace.anyMentions("ciphertext") {
		t.Fatal("the freeze named a ciphertext column")
	}
}
