// Issue #4967 M1 prototype (maintenance part): the benchmark driver for the history copies and the retention batches.
// Non-normative prototype tooling, not part of the api module (there is no go.mod here; README.md in prds/4967-m0 says how
// to build it in the scratch directory with a generated go.mod that requires the api module's pgx version).
//
// It runs the REAL statements: the two copy statements and the two retention delete statements are read verbatim from the
// sqlc output of the api module (-sqlsrc, -retsrc), never retyped, and are executed the way the pollers and the retention
// pass execute them: one autocommit statement per copy through a pgxpool under a 250 ms context that includes pool
// acquisition (usagepoller/history.go, codexusagepoller/history.go), and one autocommit batch delete per call on a dedicated
// connection configured like the retention session (statement_timeout 300ms, lock_timeout 200ms, read committed;
// store.OpenHistoryRetentionSession) under a 1.75 s work context (historyretention.totalBudget minus cleanupReserve).
//
//	copybench copy      -dsn D -run R -provider anthropic|codex [-mode copy|direct] [-workers 4] [-target N] [-cap 15000]
//	                    [-tmax 60m] [-rate items/s] [-out FILE] [-locks FILE] [-lockms 20]
//	                    [-retention -ret-out FILE -ret-delay 0 -ret-pause 0 -ret-batch 1000 -ret-max N -ret-cutoff now-24h|RFC3339 -ret-tables T
//	                     -ret-adaptive -ret-maxfail 50 -ret-allow-none]
//	copybench retention -dsn D -ret-out FILE [-ret-batch 1000] [-ret-max N] [-ret-cutoff now-24h|RFC3339] [-ret-tables anthropic,codex]
//	                    [-ret-adaptive] [-ret-maxfail 50] [-ret-allow-none]
//	both: [-temp-file-limit 5GB]   every session of the driver (copy pool, setup pool, plan loader, lock sampler, retention connection)
//	                               starts with this temp_file_limit (a startup parameter; the benchmark role is the superuser)
//
// Exit status: non-zero when a result file cannot be written or closed, when -target > 0 and fewer inserting copies completed
// (whatever stopped the run: plan exhausted, attempt cap, time cap), and when a retention loop never committed one batch (unless
// -ret-allow-none and every failure was 57014: the runs that DEMONSTRATE that batch 1000 cannot commit). The result files are complete either way; the caller
// (maint_run.sh) decides whether to load them.
//
// The copy items come from mb.plan (maint_fixture.sql): per item the driver first writes the gauge row to the item's values
// (untimed; the poller's own upsert), then times ONE copy. Nothing is retried: a failed or skipped copy is recorded and the
// next item is a different (identity, bucket). Results go to a TSV (one line per copy) that maint_run.sh loads into mb.res; the
// last column is the row count of the untimed gauge write (-1: none, or it failed).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const copyTimeout = 250 * time.Millisecond

// tempFileLimit is the temp_file_limit every session of the driver starts with; set from -temp-file-limit before any connection is made.
var tempFileLimit = "5GB"

var tempFileLimitRE = regexp.MustCompile(`^[0-9]+(kB|MB|GB|TB)$`)

type item struct {
	seq                 int
	kind                string
	user, ident         string
	observed            time.Time
	aRev                int64
	aSource             string
	aFive               *int16
	aFiveReset          *time.Time
	aSeven              *int16
	aSevenReset         *time.Time
	gaugeRev            int64
	cGen, cCredRev      int64
	cSig, gaugeSig      string
	cBuckets, cExpected []byte
}

type result struct {
	seq      int
	kind     string
	worker   int
	startUS  int64
	latUS    int64
	outcome  string
	rowcount int64
	sqlstate string
	// gaugeRows is the row count of the untimed gauge UPDATE (copy mode); -1 when there was none or it failed. A value other than 1
	// means the copy ran against a gauge row that was missing or matched twice (legitimate only where the owner is deleted on purpose).
	gaugeRows int64
}

// tsvFile is a line writer that remembers the first write error and reports it, with the close error, from close: a full disk or a
// failed close must fail the run instead of leaving a short result file that looks complete. A nil *tsvFile discards writes.
type tsvFile struct {
	mu  sync.Mutex
	f   *os.File
	err error
}

func newTSV(path string) (*tsvFile, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &tsvFile{f: f}, nil
}

func (t *tsvFile) printf(format string, a ...any) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		_, t.err = fmt.Fprintf(t.f, format, a...)
	}
}

func (t *tsvFile) close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cerr := t.f.Close()
	if t.err != nil {
		return fmt.Errorf("write %s: %w", t.f.Name(), t.err)
	}
	if cerr != nil {
		return fmt.Errorf("close %s: %w", t.f.Name(), cerr)
	}
	return nil
}

func must(err error, what string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "copybench: %s: %v\n", what, err)
		os.Exit(1)
	}
}

// extractConst returns the raw string of `const <name> = ` + backquote ... backquote from a sqlc output file.
func extractConst(file, name string) string {
	b, err := os.ReadFile(file)
	must(err, "read "+file)
	re := regexp.MustCompile("(?s)const " + regexp.QuoteMeta(name) + " = `(.*?)`")
	m := re.FindSubmatch(b)
	if m == nil {
		must(errors.New("constant not found"), name+" in "+file)
	}
	return string(m[1])
}

// classify names the outcome of one statement. A deadline, a cancellation and a transport error (any error that is neither a
// context error nor a *pgconn.PgError: a closed or reset connection, a lost reply) are UNKNOWN outcomes: the server may have
// committed the statement before the client lost the answer, so maint_funcs.sql (mb.v_res) settles all three by the stored payload.
// A *pgconn.PgError carries a known SQLSTATE: the server answered, the statement did not commit, and it is an "error" row.
func classify(cctx context.Context, err error) (outcome, sqlstate string) {
	if err == nil {
		return "ok", ""
	}
	var pe *pgconn.PgError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(cctx.Err(), context.DeadlineExceeded):
		return "deadline", ""
	case errors.Is(err, context.Canceled):
		return "cancel", ""
	case errors.As(err, &pe):
		return "error", pe.Code
	default:
		return "transport", "client:" + strings.ReplaceAll(fmt.Sprintf("%T", err), " ", "_")
	}
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: copybench copy|retention [flags]")
		os.Exit(2)
	}
	sub := os.Args[1]
	fs := flag.NewFlagSet(sub, flag.ExitOnError)
	dsn := fs.String("dsn", os.Getenv("PGDSN"), "connection string (default $PGDSN)")
	run := fs.String("run", "", "plan run name (mb.plan.run)")
	provider := fs.String("provider", "anthropic", "anthropic|codex")
	mode := fs.String("mode", "copy", "copy (the real statement) | direct (a plain INSERT of the same row shape)")
	workers := fs.Int("workers", 4, "concurrent workers (each runs one copy at a time)")
	target := fs.Int("target", 0, "stop dispatching once this many INSERTING copies completed (0: run the whole plan)")
	capN := fs.Int("cap", 15000, "stop dispatching after this many attempts")
	tmax := fs.Duration("tmax", 60*time.Minute, "stop dispatching after this wall time")
	rate := fs.Float64("rate", 0, "global dispatch rate in items per second (0: as fast as the workers go)")
	out := fs.String("out", "", "per-copy TSV")
	locks := fs.String("locks", "", "lock-wait sample TSV (empty: no sampler)")
	lockms := fs.Int("lockms", 20, "lock sampler period in ms")
	sqlsrc := fs.String("sqlsrc", "api/internal/store/provider_usage_history.sql.go", "sqlc output holding the copy statements")
	retsrc := fs.String("retsrc", "api/internal/store/history_retention.sql.go", "sqlc output holding the retention statements")
	retOn := fs.Bool("retention", false, "copy: run the retention loop concurrently")
	retOut := fs.String("ret-out", "", "retention batch TSV")
	retDelay := fs.Duration("ret-delay", 0, "retention loop start delay")
	retPause := fs.Duration("ret-pause", 0, "pause between retention cycles")
	retBatch := fs.Int("ret-batch", 1000, "retention batch size")
	retMax := fs.Int("ret-max", 0, "stop after this many batches (0: until a cycle deletes nothing)")
	retCut := fs.String("ret-cutoff", "now-24h", "now-24h (read from the database clock each cycle) or a fixed RFC3339 instant")
	retTables := fs.String("ret-tables", "anthropic,codex", "tables, in order")
	retAdaptive := fs.Bool("ret-adaptive", false, "retention: size each table's batch like historyretention.BatchController (start at -ret-batch, halve on 57014, grow back)")
	retMaxFail := fs.Int("ret-maxfail", 50, "retention: stop after this many failed batches")
	retAllowNone := fs.Bool("ret-allow-none", false, "retention: do not fail when no batch ever committed, provided every failure was 57014 (for the runs that show that a batch size cannot commit)")
	tfl := fs.String("temp-file-limit", tempFileLimit, "temp_file_limit of every session of the driver (e.g. 5GB)")
	must(fs.Parse(os.Args[2:]), "flags")
	if !tempFileLimitRE.MatchString(*tfl) {
		must(fmt.Errorf("%q is not a size like 5GB", *tfl), "-temp-file-limit")
	}
	tempFileLimit = *tfl
	if *dsn == "" {
		must(errors.New("no -dsn and no $PGDSN"), "dsn")
	}
	ctx := context.Background()

	switch sub {
	case "retention":
		must(retentionLoop(ctx, *dsn, *retsrc, *retOut, 0, *retPause, *retBatch, *retMax, *retCut, *retTables, *retAdaptive, *retMaxFail, *retAllowNone), "retention")
	case "copy":
		must(copyRun(ctx, copyCfg{dsn: *dsn, run: *run, provider: *provider, mode: *mode, workers: *workers, target: *target,
			capN: *capN, tmax: *tmax, rate: *rate, out: *out, locks: *locks, lockms: *lockms, sqlsrc: *sqlsrc, retsrc: *retsrc,
			retOn: *retOn, retOut: *retOut, retDelay: *retDelay, retPause: *retPause, retBatch: *retBatch, retMax: *retMax,
			retCut: *retCut, retTables: *retTables, retAdaptive: *retAdaptive, retMaxFail: *retMaxFail, retAllowNone: *retAllowNone}), "copy")
	default:
		must(fmt.Errorf("unknown subcommand %q", sub), "usage")
	}
}

type copyCfg struct {
	dsn, run, provider, mode string
	workers, target, capN    int
	tmax                     time.Duration
	rate                     float64
	out, locks               string
	lockms                   int
	sqlsrc, retsrc           string
	retOn                    bool
	retOut                   string
	retDelay, retPause       time.Duration
	retBatch, retMax         int
	retCut, retTables        string
	retAdaptive              bool
	retMaxFail               int
	retAllowNone             bool
}

func poolFor(ctx context.Context, dsn, app string, n int) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = int32(n)
	cfg.MinConns = int32(n)
	cfg.ConnConfig.RuntimeParams["application_name"] = app
	cfg.ConnConfig.RuntimeParams["temp_file_limit"] = tempFileLimit
	return pgxpool.NewWithConfig(ctx, cfg)
}

func loadPlan(ctx context.Context, dsn, run, provider string) ([]item, error) {
	cc, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cc.RuntimeParams["temp_file_limit"] = tempFileLimit
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT seq, kind, user_id::text, ident::text, observed_at, a_rev, a_source, a_five, a_five_reset, a_seven,
	  a_seven_reset, gauge_rev, c_gen, c_credrev, c_sig, gauge_sig, c_buckets, c_expected
	  FROM mb.plan WHERE run = $1 AND provider = $2 ORDER BY seq`, run, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []item
	for rows.Next() {
		var it item
		var aRev, gRev, cGen, cCred *int64
		var aSrc, cSig, gSig *string
		if err := rows.Scan(&it.seq, &it.kind, &it.user, &it.ident, &it.observed, &aRev, &aSrc, &it.aFive, &it.aFiveReset, &it.aSeven,
			&it.aSevenReset, &gRev, &cGen, &cCred, &cSig, &gSig, &it.cBuckets, &it.cExpected); err != nil {
			return nil, err
		}
		deref := func(p *int64) int64 {
			if p == nil {
				return 0
			}
			return *p
		}
		ds := func(p *string) string {
			if p == nil {
				return ""
			}
			return *p
		}
		it.aRev, it.gaugeRev, it.cGen, it.cCredRev = deref(aRev), deref(gRev), deref(cGen), deref(cCred)
		it.aSource, it.cSig, it.gaugeSig = ds(aSrc), ds(cSig), ds(gSig)
		items = append(items, it)
	}
	return items, rows.Err()
}

func copyRun(ctx context.Context, c copyCfg) error {
	if c.provider != "anthropic" && c.provider != "codex" {
		return fmt.Errorf("provider must be anthropic or codex")
	}
	items, err := loadPlan(ctx, c.dsn, c.run, c.provider)
	if err != nil {
		return fmt.Errorf("load plan: %w", err)
	}
	if len(items) == 0 {
		return fmt.Errorf("plan %q holds no %s items", c.run, c.provider)
	}
	copyPool, err := poolFor(ctx, c.dsn, "copy", c.workers)
	if err != nil {
		return err
	}
	defer copyPool.Close()
	setPool, err := poolFor(ctx, c.dsn, "setup", c.workers)
	if err != nil {
		return err
	}
	defer setPool.Close()

	var copySQL string
	if c.provider == "anthropic" {
		copySQL = extractConst(c.sqlsrc, "copyAnthropicUsageSample")
	} else {
		copySQL = extractConst(c.sqlsrc, "copyCodexUsageSample")
	}
	// The statement of the copy mode, as executed by the pool (the pollers' q.db.Exec).
	var stmt string
	switch {
	case c.mode == "copy":
		stmt = copySQL
	case c.mode == "direct" && c.provider == "anthropic":
		stmt = `INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct,
		  five_hour_resets_at, seven_day_pct, seven_day_resets_at) VALUES ($1::uuid, $2::uuid, $3::timestamptz, $4::bigint, $5::text,
		  $6::smallint, $7::timestamptz, $8::smallint, $9::timestamptz) ON CONFLICT (user_id, user_secret_id, bucket_start) DO NOTHING`
	case c.mode == "direct":
		stmt = `INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation,
		  observed_credential_revision, buckets) VALUES ($1::uuid, $2::uuid, $3::timestamptz, $4::bigint, $5::bigint, $6::jsonb)
		  ON CONFLICT (user_id, provider_account_id, bucket_start) DO NOTHING`
	default:
		return fmt.Errorf("unknown mode %q", c.mode)
	}
	args := func(it item) []any {
		switch {
		case c.mode == "copy" && c.provider == "anthropic":
			return []any{it.ident, it.user, it.aRev, it.observed, nz(it.aSource), it.aFive, it.aFiveReset, it.aSeven, it.aSevenReset}
		case c.mode == "copy":
			return []any{it.cGen, it.cCredRev, it.user, it.ident, it.cSig, it.cBuckets, it.observed}
		case c.provider == "anthropic":
			return []any{it.user, it.ident, it.observed, it.aRev, it.aSource, it.aFive, it.aFiveReset, it.aSeven, it.aSevenReset}
		default:
			return []any{it.user, it.ident, it.observed, it.cGen, it.cCredRev, it.cExpected}
		}
	}
	// Warm every connection of the copy pool: the connection is open (MinConns) and the statement is described/cached by a
	// copy for a nonexistent identity (the guard selects nothing, nothing is written). Warm-ups are not results.
	if c.mode == "copy" {
		warm := make([]*pgxpool.Conn, 0, c.workers)
		for i := 0; i < c.workers; i++ {
			pc, err := copyPool.Acquire(ctx)
			if err != nil {
				return err
			}
			warm = append(warm, pc)
		}
		z := "00000000-0000-0000-0000-000000000000"
		for _, pc := range warm {
			for r := 0; r < 3; r++ {
				var w []any
				if c.provider == "anthropic" {
					w = []any{z, z, int64(0), time.Now(), "usage_endpoint", nil, nil, nil, nil}
				} else {
					w = []any{int64(0), int64(0), z, z, "", []byte("[]"), time.Now()}
				}
				if _, err := pc.Exec(ctx, stmt, w...); err != nil {
					return fmt.Errorf("warm-up copy: %w", err)
				}
			}
		}
		for _, pc := range warm {
			pc.Release()
		}
	}

	var sampWG sync.WaitGroup
	stopSamp := make(chan struct{})
	var lockF *tsvFile
	if c.locks != "" {
		var err error
		if lockF, err = newTSV(c.locks); err != nil {
			return err
		}
		sampWG.Add(1)
		go func() {
			defer sampWG.Done()
			lockSampler(ctx, c.dsn, lockF, time.Duration(c.lockms)*time.Millisecond, stopSamp)
		}()
	}
	var retWG sync.WaitGroup
	var retErr error
	if c.retOn {
		retWG.Add(1)
		go func() {
			defer retWG.Done()
			retErr = retentionLoop(ctx, c.dsn, c.retsrc, c.retOut, c.retDelay, c.retPause, c.retBatch, c.retMax, c.retCut, c.retTables, c.retAdaptive, c.retMaxFail, c.retAllowNone)
		}()
	}

	var outF *tsvFile
	if c.out != "" {
		var err error
		if outF, err = newTSV(c.out); err != nil {
			return err
		}
	}
	var inserting, attempts, gaugeOff atomic.Int64
	ch := make(chan item)
	t0 := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < c.workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for it := range ch {
				r := doItem(ctx, c, copyPool, setPool, stmt, args(it), it, w)
				if r.outcome == "ok" && r.rowcount == 1 && r.kind != "conflict" {
					inserting.Add(1)
				}
				if c.mode == "copy" && r.outcome != "setup" && r.gaugeRows != 1 {
					gaugeOff.Add(1)
				}
				outF.printf("%s\t%d\t%s\t%s\t%d\t%d\t%d\t%s\t%d\t%s\t%d\n", c.run, r.seq, c.provider, r.kind, r.worker, r.startUS, r.latUS, r.outcome, r.rowcount, r.sqlstate, r.gaugeRows)
			}
		}(w)
	}
	var tick <-chan time.Time
	if c.rate > 0 {
		t := time.NewTicker(time.Duration(float64(time.Second) / c.rate))
		defer t.Stop()
		tick = t.C
	}
	stopReason := "plan exhausted"
dispatch:
	for _, it := range items {
		switch {
		case c.target > 0 && int(inserting.Load()) >= c.target:
			stopReason = "target reached"
			break dispatch
		case int(attempts.Load()) >= c.capN:
			stopReason = "attempt cap reached"
			break dispatch
		case time.Since(t0) >= c.tmax:
			stopReason = "time cap reached"
			break dispatch
		}
		if tick != nil {
			<-tick
		}
		attempts.Add(1)
		ch <- it
	}
	close(ch)
	wg.Wait()
	wall := time.Since(t0)
	if c.retOn {
		// the copies are done; let the retention loop run to its own end (bounded: it ends after a cycle that deletes nothing or at -ret-max)
		retWG.Wait()
	}
	close(stopSamp)
	sampWG.Wait()
	fmt.Fprintf(os.Stderr, "copybench: run %s %s %s: %d attempts, %d inserting, wall %s, stop: %s, gauge writes not matching one row: %d\n", c.run, c.provider, c.mode, attempts.Load(), inserting.Load(), wall.Round(time.Millisecond), stopReason, gaugeOff.Load())
	errs := []error{outF.close(), lockF.close(), retErr}
	if c.target > 0 && int(inserting.Load()) < c.target {
		errs = append(errs, fmt.Errorf("target of %d inserting copies not reached: %d inserting in %d attempts (stop: %s)", c.target, inserting.Load(), attempts.Load(), stopReason))
	}
	return errors.Join(errs...)
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// doItem: the untimed gauge write (the poller's own upsert), then the ONE timed copy.
func doItem(ctx context.Context, c copyCfg, copyPool, setPool *pgxpool.Pool, stmt string, a []any, it item, w int) result {
	r := result{seq: it.seq, kind: it.kind, worker: w, gaugeRows: -1}
	if c.mode == "copy" {
		sctx, scancel := context.WithTimeout(ctx, 20*time.Second)
		defer scancel()
		var err error
		var tag pgconn.CommandTag
		if c.provider == "anthropic" {
			if it.kind == "conflict" {
				_, err = setPool.Exec(sctx, `INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source,
				  five_hour_pct, seven_day_pct) VALUES ($1::uuid, $2::uuid, $3::timestamptz, 1, 'usage_endpoint', 1, 1) ON CONFLICT DO NOTHING`,
					it.user, it.ident, it.observed.Add(-time.Second))
			}
			if err == nil {
				tag, err = setPool.Exec(sctx, `UPDATE anthropic_rate_limits SET five_hour_pct = $3, five_hour_resets_at = $4, seven_day_pct = $5,
				  seven_day_resets_at = $6, source = $7, synced_at = $8, enablement_rev = $9 WHERE user_secret_id = $1::uuid AND user_id = $2::uuid`,
					it.ident, it.user, it.aFive, it.aFiveReset, it.aSeven, it.aSevenReset, it.aSource, it.observed, it.gaugeRev)
			}
		} else {
			if it.kind == "conflict" {
				_, err = setPool.Exec(sctx, `INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation,
				  observed_credential_revision, buckets) VALUES ($1::uuid, $2::uuid, $3::timestamptz, 1, 1, '[]'::jsonb) ON CONFLICT DO NOTHING`,
					it.user, it.ident, it.observed.Add(-time.Second))
			}
			if err == nil {
				tag, err = setPool.Exec(sctx, `UPDATE codex_account_rate_limits SET buckets = $3::jsonb, observed_generation = $4, observed_credential_revision = $5,
				  last_success_at = $6, last_attempt_at = $6, attempt_status = 'ok', enablement_sig = $7, updated_at = now()
				  WHERE user_id = $1::uuid AND provider_account_id = $2::uuid`,
					it.user, it.ident, it.cBuckets, it.cGen, it.cCredRev, it.observed, it.gaugeSig)
			}
		}
		if err != nil {
			// The gauge write itself failed (a statement error): the copy is NOT attempted, because the poller copies only after a
			// successful gauge write; the failure is recorded in the outcome column of a zero-latency line instead of timing a
			// copy that the real flow would not run.
			r.outcome, r.sqlstate = "setup", setupCode(err)
			r.startUS = time.Now().UnixMicro()
			return r
		}
		// A gauge UPDATE that succeeded but matched no row (the owner or the gauge row is gone, for instance deleted by the cascade
		// sub-run) is not an error: the copy runs, its guard selects nothing, and the row count is recorded so that a zero is
		// visible per copy instead of being read as a designed guard miss.
		r.gaugeRows = tag.RowsAffected()
	}
	cctx, cancel := context.WithTimeout(ctx, copyTimeout)
	defer cancel()
	start := time.Now()
	tag, err := copyPool.Exec(cctx, stmt, a...)
	r.latUS = time.Since(start).Microseconds()
	r.startUS = start.UnixMicro()
	r.outcome, r.sqlstate = classify(cctx, err)
	if err == nil {
		r.rowcount = tag.RowsAffected()
	}
	return r
}

func setupCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return "client"
}

const lockSQL = `SELECT a.pid, coalesce(a.application_name, ''), coalesce(a.wait_event, ''), coalesce(l.locktype, ''), coalesce(l.mode, ''),
  coalesce(l.classid::text, ''), coalesce(l.objid::text, ''), coalesce(l.relation::regclass::text, ''), coalesce(b.pid, 0),
  coalesce(b.application_name, ''), coalesce(b.state, ''), left(regexp_replace(coalesce(b.query, ''), '\s+', ' ', 'g'), 70),
  left(regexp_replace(a.query, '\s+', ' ', 'g'), 70), EXTRACT(epoch FROM now() - a.query_start)::float8
FROM pg_stat_activity a
LEFT JOIN pg_locks l ON l.pid = a.pid AND NOT l.granted
LEFT JOIN LATERAL unnest(pg_blocking_pids(a.pid)) bp(pid) ON true
LEFT JOIN pg_stat_activity b ON b.pid = bp.pid
WHERE a.datname = current_database() AND a.wait_event_type = 'Lock' AND a.pid <> pg_backend_pid()`

// lockSampler samples the sessions waiting on a lock every period and writes one line per (waiter, blocker): the waiter's
// application, the wanted lock (type, mode, advisory class and key or relation), the blocker's application, state and query.
func lockSampler(ctx context.Context, dsn string, f *tsvFile, period time.Duration, stop <-chan struct{}) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		f.printf("ERR\tsampler config: %v\n", err)
		return
	}
	cfg.RuntimeParams["application_name"] = "sampler"
	cfg.RuntimeParams["temp_file_limit"] = tempFileLimit
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		f.printf("ERR\tsampler connect: %v\n", err)
		return
	}
	defer conn.Close(ctx)
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		rows, err := conn.Query(ctx, lockSQL)
		if err != nil {
			f.printf("ERR\t%v\n", err)
			continue
		}
		now := time.Now().UnixMicro()
		for rows.Next() {
			var pid, bpid int32
			var app, we, lt, lm, cls, obj, rel, bapp, bst, bq, q string
			var age float64
			if err := rows.Scan(&pid, &app, &we, &lt, &lm, &cls, &obj, &rel, &bpid, &bapp, &bst, &bq, &q, &age); err != nil {
				f.printf("ERR\tsampler scan: %v\n", err)
				break
			}
			f.printf("%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%.3f\n", now, pid, app, we, lt, lm, cls, obj, rel, bpid, bapp, bst, tabs(bq), tabs(q), age)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			f.printf("ERR\tsampler rows: %v\n", err)
		}
	}
}

func tabs(s string) string { return strings.ReplaceAll(s, "\t", " ") }

// batchCtl is a port of historyretention.BatchController (maxBatch 1000, minBatch 50, holdTicks 20): a statement timeout halves the batch
// and remembers the size that timed out as a ceiling; a success grows it halfway toward the ceiling (never to it) while the ceiling
// holds, else doubles it toward maxBatch.
type batchCtl struct {
	batch, ceiling int32
	hold           int
}

func (c *batchCtl) timedOut(b int32) {
	c.ceiling, c.hold = b, 20
	c.batch = max(b/2, 50)
}

func (c *batchCtl) succeeded(b int32) {
	if c.ceiling == 0 || b >= c.ceiling {
		c.ceiling, c.hold = 0, 0
		c.batch = min(b*2, 1000)
		return
	}
	c.hold--
	c.batch = max(b, b+(c.ceiling-b)/2)
	if c.hold <= 0 {
		c.ceiling = 0
	}
}

// retentionLoop runs the real DeleteExpired* statements on a connection set up like the retention session. Each cycle reads
// one cutoff, then one batch per table (in -ret-tables order), the way one retention tick does; batches run back to back
// (-ret-pause 0) so the benchmark is the worst case a tick can create. It ends at -ret-max batches, or after a cycle in which
// every table deleted nothing (the loop is bounded by those two conditions and by -ret-maxfail failed batches). It returns an error
// when no batch ever committed (unless allowNone is set and every failure was 57014), and when the result file cannot be written or closed.
func retentionLoop(ctx context.Context, dsn, retsrc, outPath string, delay, pause time.Duration, batch, maxBatches int, cutoffSpec, tables string, adaptive bool, maxFail int, allowNone bool) (err error) {
	if delay > 0 {
		time.Sleep(delay)
	}
	sqls := map[string]string{
		"anthropic": extractConst(retsrc, "deleteExpiredAnthropicUsageSamples"),
		"codex":     extractConst(retsrc, "deleteExpiredCodexUsageSamples"),
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	cfg.RuntimeParams["application_name"] = "ret"
	cfg.RuntimeParams["temp_file_limit"] = tempFileLimit
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var set string
	if err := conn.QueryRow(ctx, `SELECT set_config('statement_timeout', $1, false) || set_config('lock_timeout', $2, false)
	  || set_config('default_transaction_isolation', 'read committed', false)`, "300", "200").Scan(&set); err != nil {
		return fmt.Errorf("session setup: %w", err)
	}
	var f *tsvFile
	if outPath != "" {
		if f, err = newTSV(outPath); err != nil {
			return err
		}
		defer func() {
			if cerr := f.close(); cerr != nil && err == nil {
				err = cerr
			}
		}()
	}
	var fixed time.Time
	if cutoffSpec != "now-24h" {
		if fixed, err = time.Parse(time.RFC3339, cutoffSpec); err != nil {
			return err
		}
	}
	n, fails, commits, other := 0, 0, 0, 0
	finish := func() error {
		if commits == 0 && !allowNone {
			return fmt.Errorf("retention: no batch committed in %d attempts", n)
		}
		// allowNone only covers the demonstration that a batch size cannot commit within the statement timeout:
		// any failure other than 57014 still fails the run.
		if commits == 0 && allowNone && other > 0 {
			return fmt.Errorf("retention: no batch committed and %d of %d failures were not 57014", other, n)
		}
		return nil
	}
	ctls := map[string]*batchCtl{}
	for _, tb := range strings.Split(tables, ",") {
		ctls[tb] = &batchCtl{batch: int32(batch)}
	}
	for {
		allCommit := true
		var cutoff time.Time
		if cutoffSpec == "now-24h" {
			var ref time.Time
			if err := conn.QueryRow(ctx, `SELECT statement_timestamp(), statement_timestamp() - interval '24 hours'`).Scan(&ref, &cutoff); err != nil {
				return err
			}
		} else {
			cutoff = fixed
		}
		total := int64(0)
		for _, tb := range strings.Split(tables, ",") {
			sql, ok := sqls[tb]
			if !ok {
				return fmt.Errorf("unknown table %q", tb)
			}
			wctx, cancel := context.WithTimeout(ctx, 1750*time.Millisecond)
			size := int32(batch)
			if adaptive {
				size = ctls[tb].batch
			}
			start := time.Now()
			tag, err := conn.Exec(wctx, sql, cutoff, size)
			dur := time.Since(start)
			outcome, code := classify(wctx, err)
			cancel()
			rows := int64(0)
			if err == nil {
				rows = tag.RowsAffected()
				outcome = "commit"
			} else if code == "57014" || code == "55P03" {
				outcome = code
			} else if outcome == "error" {
				outcome = "unknown:" + code
			}
			total += rows
			n++
			f.printf("%d\t%s\t%s\t%d\t%.3f\t%s\t%d\n", start.UnixMicro(), tb, cutoff.UTC().Format(time.RFC3339Nano), rows, float64(dur.Microseconds())/1000, outcome, size)
			if outcome == "commit" {
				commits++
			} else if outcome != "57014" {
				other++
			}
			if adaptive {
				switch outcome {
				case "commit":
					ctls[tb].succeeded(size)
				case "57014":
					ctls[tb].timedOut(size)
				}
			}
			if maxBatches > 0 && n >= maxBatches {
				return finish()
			}
			if outcome != "commit" {
				// a failed batch is recorded; the next cycle retries the same range with a fresh cutoff (bounded: 50 failures)
				allCommit = false
				fails++
				if fails >= maxFail {
					fmt.Fprintf(os.Stderr, "copybench: retention: %d failed batches; stopping\n", fails)
					return finish()
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		if total == 0 && allCommit && maxBatches == 0 {
			return finish()
		}
		if pause > 0 {
			time.Sleep(pause)
		}
	}
}
