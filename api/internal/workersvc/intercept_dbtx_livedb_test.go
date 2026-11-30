package workersvc

import (
	"context"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// interceptDBTX injects faults at the DB-handle level, keyed on the sqlc "-- name:" text of the
// statement. The service keeps a real *store.Queries over it (and, through interceptBeginner, over
// its transactions), so the judge create path keeps its production transaction, consumer gate and
// lock. A wrapper that embeds Store would divert createRunResolved to the non-transaction path.
//
// A fault runs before the statement (a non-nil error is returned and the statement is not sent) and,
// for Exec only, after it (a non-nil error replaces the result of a statement that really ran, which
// models a lost reply). Both receive the statement's arguments.
type interceptFault struct {
	name   string
	before func(ctx context.Context, args []any) error
	after  func(ctx context.Context, args []any) error
}

type interceptDBTX struct {
	store.DBTX
	mu     sync.Mutex
	faults []*interceptFault
}

// add registers a fault and returns the function that removes it.
func (d *interceptDBTX) add(f *interceptFault) func() {
	d.mu.Lock()
	d.faults = append(d.faults, f)
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for i, g := range d.faults {
			if g == f {
				d.faults = append(d.faults[:i], d.faults[i+1:]...)
				return
			}
		}
	}
}

func (d *interceptDBTX) match(sql string) []*interceptFault {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*interceptFault
	for _, f := range d.faults {
		if strings.Contains(sql, "-- name: "+f.name+" ") {
			out = append(out, f)
		}
	}
	return out
}

func (d *interceptDBTX) runBefore(ctx context.Context, sql string, args []any) error {
	for _, f := range d.match(sql) {
		if f.before != nil {
			if err := f.before(ctx, args); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *interceptDBTX) runAfter(ctx context.Context, sql string, args []any) error {
	for _, f := range d.match(sql) {
		if f.after != nil {
			if err := f.after(ctx, args); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *interceptDBTX) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return interceptExec(ctx, d, d.DBTX, sql, args)
}

func (d *interceptDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return interceptQuery(ctx, d, d.DBTX, sql, args)
}

func (d *interceptDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return interceptQueryRow(ctx, d, d.DBTX, sql, args)
}

// Begin makes the handle a store.TxBeginner (the sweep's worker-lost writers need one): the
// transaction's statements run through the same faults.
func (d *interceptDBTX) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.DBTX.(interface {
		Begin(context.Context) (pgx.Tx, error)
	}).Begin(ctx)
	if err != nil {
		return nil, err
	}
	return interceptTx{Tx: tx, d: d}, nil
}

func interceptExec(ctx context.Context, d *interceptDBTX, inner store.DBTX, sql string, args []any) (pgconn.CommandTag, error) {
	if err := d.runBefore(ctx, sql, args); err != nil {
		return pgconn.CommandTag{}, err
	}
	tag, err := inner.Exec(ctx, sql, args...)
	if err != nil {
		return tag, err
	}
	if aerr := d.runAfter(ctx, sql, args); aerr != nil {
		return tag, aerr
	}
	return tag, nil
}

func interceptQuery(ctx context.Context, d *interceptDBTX, inner store.DBTX, sql string, args []any) (pgx.Rows, error) {
	if err := d.runBefore(ctx, sql, args); err != nil {
		return nil, err
	}
	return inner.Query(ctx, sql, args...)
}

type interceptErrRow struct{ err error }

func (r interceptErrRow) Scan(...any) error { return r.err }

func interceptQueryRow(ctx context.Context, d *interceptDBTX, inner store.DBTX, sql string, args []any) pgx.Row {
	if err := d.runBefore(ctx, sql, args); err != nil {
		return interceptErrRow{err}
	}
	return inner.QueryRow(ctx, sql, args...)
}

// interceptTx routes a transaction's statements through the same faults.
type interceptTx struct {
	pgx.Tx
	d *interceptDBTX
}

func (t interceptTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return interceptExec(ctx, t.d, t.Tx, sql, args)
}

func (t interceptTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return interceptQuery(ctx, t.d, t.Tx, sql, args)
}

func (t interceptTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return interceptQueryRow(ctx, t.d, t.Tx, sql, args)
}

// interceptBeginner begins real transactions whose statements run through the faults.
type interceptBeginner struct {
	pool *pgxpool.Pool
	d    *interceptDBTX
}

func (b interceptBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return interceptTx{Tx: tx, d: b.d}, nil
}
