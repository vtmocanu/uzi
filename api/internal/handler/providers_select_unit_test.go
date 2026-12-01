package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4540 M2 R6: the select route's mappings that no database test can reach on demand. A statement-level
// fake answers by sqlc statement name, so each case pins one branch of setMyProviderSource: an empty
// post-lock re-read, and a zero-row SetUserProviderSource after a pre-read that passed.

type selectFakeDB struct {
	mu    sync.Mutex
	names []string
	// lock, read and update decide each statement: nil error and a row for a hit, pgx.ErrNoRows for a miss.
	lockHit, readHit, updateHit bool
}

type fakeRow struct {
	err  error
	vals []any
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, d := range dest {
		if i >= len(r.vals) || r.vals[i] == nil {
			continue
		}
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(r.vals[i]))
	}
	return nil
}

// structRow scans the fields of a sqlc row struct in declaration order.
func structRow(v any) fakeRow {
	rv := reflect.ValueOf(v)
	vals := make([]any, rv.NumField())
	for i := range vals {
		vals[i] = rv.Field(i).Interface()
	}
	return fakeRow{vals: vals}
}

func (d *selectFakeDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (d *selectFakeDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}

func (d *selectFakeDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	name := strings.TrimPrefix(strings.SplitN(sql, " :", 2)[0], "-- name: ")
	d.mu.Lock()
	d.names = append(d.names, name)
	d.mu.Unlock()
	miss := fakeRow{err: pgx.ErrNoRows}
	switch name {
	case "LockProviderForSelect":
		if !d.lockHit {
			return miss
		}
		return structRow(store.LockProviderForSelectRow{ID: uuid.New(), CurrentRevision: 1})
	case "GetVisibleProviderForUse":
		if !d.readHit {
			return miss
		}
		return structRow(store.GetVisibleProviderForUseRow{
			ID: uuid.New(), Name: "n", Engine: "claude", CurrentRevision: 1,
			CredentialMode: pgtype.Text{String: "operator_key", Valid: true},
			Protocol:       "anthropic_messages", BaseUrl: "https://gw.example.com", AuthStyle: "bearer", ModelMap: []byte(`{}`),
		})
	case "SetUserProviderSource":
		if !d.updateHit {
			return miss
		}
		return fakeRow{vals: []any{pgtype.UUID{}, pgtype.UUID{}}}
	}
	return fakeRow{err: errors.New("unexpected statement " + name)}
}

func (d *selectFakeDB) statements() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.names...)
}

// selectViaFake runs the real PUT handler body against the fake and returns the response, the statements it
// issued and whether the transaction committed.
func selectViaFake(t *testing.T, db *selectFakeDB, providerID string) (*httptest.ResponseRecorder, []string, bool) {
	t.Helper()
	tx := &handlerSecretTx{db: db}
	h := &Handler{q: store.New(db), secretBeginTx: func(context.Context) (pgx.Tx, error) { return tx, nil }}
	rec := httptest.NewRecorder()
	h.SetMyClaudeProviderSource(rec, userReq(http.MethodPut, claudeSourcePath, `{"provider_id":"`+providerID+`"}`, uuid.New(), nil))
	return rec, db.statements(), tx.committed
}

func TestSelectLockMissIsTheOpaque404(t *testing.T) {
	rec, stmts, committed := selectViaFake(t, &selectFakeDB{}, uuid.NewString())
	if rec.Code != http.StatusNotFound || committed {
		t.Fatalf("select with no lock row = %d %s (committed %v), want 404 and a rolled-back transaction", rec.Code, rec.Body.String(), committed)
	}
	if got := strings.Join(stmts, ","); got != "LockProviderForSelect" {
		t.Fatalf("statements = %s, want only the select lock", got)
	}
}

// An empty post-lock re-read is the same 404; the selection is never written.
func TestSelectEmptyPostLockReadIs404(t *testing.T) {
	rec, stmts, committed := selectViaFake(t, &selectFakeDB{lockHit: true}, uuid.NewString())
	if rec.Code != http.StatusNotFound || committed {
		t.Fatalf("select with an empty pre-read = %d %s (committed %v), want 404 and a rolled-back transaction", rec.Code, rec.Body.String(), committed)
	}
	if got := strings.Join(stmts, ","); got != "LockProviderForSelect,GetVisibleProviderForUse" {
		t.Fatalf("statements = %s, want the select lock then the separate re-read, and no write", got)
	}
}

// A pre-read that passed followed by a zero-row UPDATE is the same opaque 404, not a 500.
func TestSelectZeroRowUpdateAfterPassingPreReadIs404(t *testing.T) {
	rec, stmts, committed := selectViaFake(t, &selectFakeDB{lockHit: true, readHit: true}, uuid.NewString())
	if rec.Code != http.StatusNotFound || committed {
		t.Fatalf("select with a zero-row update = %d %s (committed %v), want 404 and a rolled-back transaction", rec.Code, rec.Body.String(), committed)
	}
	if got := strings.Join(stmts, ","); got != "LockProviderForSelect,GetVisibleProviderForUse,SetUserProviderSource" {
		t.Fatalf("statements = %s, want lock, re-read, update", got)
	}
	unknown, _, _ := selectViaFake(t, &selectFakeDB{}, uuid.NewString())
	if rec.Body.String() != unknown.Body.String() {
		t.Fatalf("zero-row body %q differs from the unknown-id body %q", rec.Body.String(), unknown.Body.String())
	}
}
