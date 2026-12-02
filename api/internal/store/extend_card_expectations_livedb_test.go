package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 store seam of the Slack card's Extend, against a REAL Postgres (skipped unless
// UZI_TEST_DATABASE_URL is set; ./e2e/run-store-it.sh provides one): CreateExtendInput and
// ExtendAndResumeWallPark take optional expectations of the state the card was drawn against and
// write nothing when the row has moved; NULL expectations are the web and CLI shape and constrain
// nothing.

func i4(n int32) pgtype.Int4 { return pgtype.Int4{Int32: n, Valid: true} }

// cardExtendFields is the state of an extend-eligible run a card press is drawn against.
type cardExtendFields struct {
	id      uuid.UUID
	started pgtype.Timestamptz
	ext     int32
}

// cardRunning seeds a running issue run: wall (nil = NULL), extension 600, paused 30, finalize 120,
// started two hours ago. It returns the started_at exactly as stored.
func (fx *wpFixture) cardRunning(wall *int32) cardExtendFields {
	fx.t.Helper()
	id := fx.run(wpRun{status: "running", budgetWall: wall, budgetExtension: 600, budgetPaused: 30, budgetFinalize: 120, startedAgo: 2 * time.Hour})
	return cardExtendFields{id: id, started: fx.mustRun(id).StartedAt, ext: 600}
}

// cardExpect is the expectation set that matches cardRunning(wall) exactly.
func cardExpect(f cardExtendFields, wall int32) func(*store.CreateExtendInputParams) {
	return func(p *store.CreateExtendInputParams) {
		p.ExpectedExtensionSeconds = i4(f.ext)
		p.RequireRunning = pgtype.Bool{Bool: true, Valid: true}
		p.ExpectedStartedAt = f.started
		p.ExpectedWallSeconds = i4(wall)
		p.ExpectedPausedSeconds = i4(30)
		p.ExpectedFinalizeSeconds = i4(120)
	}
}

func (fx *wpFixture) extendInput(id uuid.UUID, mod ...func(*store.CreateExtendInputParams)) (int32, error) {
	fx.t.Helper()
	p := extendParams(id, 3600, 57600, "card extend")
	for _, m := range mod {
		m(&p)
	}
	return fx.q.CreateExtendInput(fx.ctx, p)
}

// requireNoExtendWrite fails unless the run still has extension want and no extend audit row.
func (fx *wpFixture) requireNoExtendWrite(label string, id uuid.UUID, want int32) {
	fx.t.Helper()
	if got := extendColumn(fx.ctx, fx.t, fx.pool, id); got != want {
		fx.t.Fatalf("%s: budget_extension_seconds = %d, want it untouched at %d", label, got, want)
	}
	if n := len(extendAuditRows(fx.ctx, fx.t, fx.pool, id)); n != 0 {
		fx.t.Fatalf("%s: %d extend audit rows, want none", label, n)
	}
}

func TestCreateExtendInputExpectationsLiveDB(t *testing.T) {
	fx := newWPFixture(t)

	t.Run("matching expectations apply", func(t *testing.T) {
		for name, wall := range map[string]*int32{"a set wall": p32(7200), "a NULL wall": nil} {
			t.Run(name, func(t *testing.T) {
				f := fx.cardRunning(wall)
				want := int32(-1)
				if wall != nil {
					want = *wall
				}
				total, err := fx.extendInput(f.id, cardExpect(f, want))
				if err != nil || total != 4200 {
					t.Fatalf("CreateExtendInput = %d, %v; want 4200, nil", total, err)
				}
				if got := extendColumn(fx.ctx, t, fx.pool, f.id); got != 4200 {
					t.Fatalf("budget_extension_seconds = %d, want 4200", got)
				}
				if n := len(extendAuditRows(fx.ctx, t, fx.pool, f.id)); n != 1 {
					t.Fatalf("extend audit rows = %d, want 1", n)
				}
			})
		}
	})

	t.Run("the same expected extension applies once", func(t *testing.T) {
		f := fx.cardRunning(p32(7200))
		only := func(p *store.CreateExtendInputParams) { p.ExpectedExtensionSeconds = i4(f.ext) }
		if _, err := fx.extendInput(f.id, only); err != nil {
			t.Fatalf("first press = %v", err)
		}
		if _, err := fx.extendInput(f.id, only); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("second press with the same expected extension = %v, want pgx.ErrNoRows", err)
		}
		if got := extendColumn(fx.ctx, t, fx.pool, f.id); got != 4200 {
			t.Fatalf("budget_extension_seconds = %d, want 4200 (applied once)", got)
		}
		if n := len(extendAuditRows(fx.ctx, t, fx.pool, f.id)); n != 1 {
			t.Fatalf("extend audit rows = %d, want 1", n)
		}
	})

	t.Run("require_running", func(t *testing.T) {
		parked := func() uuid.UUID {
			return fx.run(wpRun{status: "paused", holdReason: "budget_exhausted", budgetWall: p32(7200), budgetExtension: 600})
		}
		require := func(b bool) func(*store.CreateExtendInputParams) {
			return func(p *store.CreateExtendInputParams) { p.RequireRunning = pgtype.Bool{Bool: b, Valid: true} }
		}
		id := parked()
		if _, err := fx.extendInput(id, require(true)); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("require_running against a wall park = %v, want pgx.ErrNoRows", err)
		}
		fx.requireNoExtendWrite("require_running against a wall park", id, 600)
		if st := fx.status(id); st != "paused" {
			t.Fatalf("status = %q, want paused", st)
		}
		for name, mod := range map[string]func(*store.CreateExtendInputParams){
			"false": require(false),
			"NULL":  func(*store.CreateExtendInputParams) {},
		} {
			id := parked()
			if _, err := fx.extendInput(id, mod); err != nil {
				t.Fatalf("require_running %s against a wall park = %v, want no constraint", name, err)
			}
			if got := extendColumn(fx.ctx, t, fx.pool, id); got != 4200 {
				t.Fatalf("require_running %s: budget_extension_seconds = %d, want 4200", name, got)
			}
		}
		running := fx.cardRunning(p32(7200))
		if _, err := fx.extendInput(running.id, require(true)); err != nil {
			t.Fatalf("require_running against a running run = %v, want it applied", err)
		}
	})

	t.Run("each mismatch writes nothing", func(t *testing.T) {
		for name, tc := range map[string]struct {
			wall *int32
			mod  func(f cardExtendFields, p *store.CreateExtendInputParams)
		}{
			"extension": {p32(7200), func(_ cardExtendFields, p *store.CreateExtendInputParams) { p.ExpectedExtensionSeconds = i4(599) }},
			"started_at, one second": {p32(7200), func(f cardExtendFields, p *store.CreateExtendInputParams) {
				p.ExpectedStartedAt = shifted(f.started, time.Second)
			}},
			"started_at, one microsecond": {p32(7200), func(f cardExtendFields, p *store.CreateExtendInputParams) {
				p.ExpectedStartedAt = shifted(f.started, time.Microsecond)
			}},
			"wall":                              {p32(7200), func(_ cardExtendFields, p *store.CreateExtendInputParams) { p.ExpectedWallSeconds = i4(7201) }},
			"wall, NULL expected on a set wall": {p32(7200), func(_ cardExtendFields, p *store.CreateExtendInputParams) { p.ExpectedWallSeconds = i4(-1) }},
			"wall, a set wall expected on a NULL wall": {nil, func(_ cardExtendFields, p *store.CreateExtendInputParams) { p.ExpectedWallSeconds = i4(7200) }},
			"paused":   {p32(7200), func(_ cardExtendFields, p *store.CreateExtendInputParams) { p.ExpectedPausedSeconds = i4(31) }},
			"finalize": {p32(7200), func(_ cardExtendFields, p *store.CreateExtendInputParams) { p.ExpectedFinalizeSeconds = i4(0) }},
		} {
			t.Run(name, func(t *testing.T) {
				f := fx.cardRunning(tc.wall)
				if _, err := fx.extendInput(f.id, func(p *store.CreateExtendInputParams) { tc.mod(f, p) }); !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("CreateExtendInput = %v, want pgx.ErrNoRows", err)
				}
				fx.requireNoExtendWrite(name, f.id, f.ext)
			})
		}
	})

	t.Run("NULL expectations add twice", func(t *testing.T) {
		f := fx.cardRunning(p32(7200))
		for i := range 2 {
			if _, err := fx.extendInput(f.id); err != nil {
				t.Fatalf("press %d with no expectations = %v", i+1, err)
			}
		}
		if got := extendColumn(fx.ctx, t, fx.pool, f.id); got != 7800 {
			t.Fatalf("budget_extension_seconds = %d, want 7800 (applied twice)", got)
		}
		if n := len(extendAuditRows(fx.ctx, t, fx.pool, f.id)); n != 2 {
			t.Fatalf("extend audit rows = %d, want 2", n)
		}
	})
}

func shifted(ts pgtype.Timestamptz, d time.Duration) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: ts.Time.Add(d), Valid: true}
}

func TestExtendAndResumeWallParkExpectationsLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	wkr := fx.worker("w-card-park", wpWorker{})
	park := func() (uuid.UUID, store.Run) {
		id := fx.run(wpRun{worker: &wkr, status: "paused", holdReason: "budget_exhausted", budgetWall: p32(3600),
			budgetExtension: 600, startedAgo: 5 * time.Hour, sinceAgo: 90 * time.Second})
		return id, fx.mustRun(id)
	}
	extend := func(id uuid.UUID, mod func(*store.ExtendAndResumeWallParkParams)) (store.ExtendAndResumeWallParkRow, error) {
		p := store.ExtendAndResumeWallParkParams{
			ID: id, UserID: fx.userID, Secs: 3600, Cap: 57600, BaseWallUpperSeconds: extendTestBaseWallUpper,
			FinalizeAllowanceSeconds: extendTestFinalizeAllowance, MaxWallSeconds: extendTestMaxWall, GlobalTimeoutSeconds: 7200,
			Body: extendBody("card extend and resume"),
		}
		if mod != nil {
			mod(&p)
		}
		return fx.q.ExtendAndResumeWallPark(fx.ctx, p)
	}
	stillParked := func(t *testing.T, id uuid.UUID, ext int32) {
		t.Helper()
		r := fx.mustRun(id)
		if r.Status != "paused" || r.HoldReason.String != "budget_exhausted" || r.BudgetExtensionSeconds != ext {
			t.Fatalf("run = status %q hold %q extension %d, want it still parked at its budget with extension %d",
				r.Status, r.HoldReason.String, r.BudgetExtensionSeconds, ext)
		}
		var audits int
		if err := fx.pool.QueryRow(fx.ctx, `SELECT count(*) FROM run_user_inputs WHERE run_id = $1 AND kind IN ('extend', 'resume')`, id).Scan(&audits); err != nil || audits != 0 {
			t.Fatalf("extend and resume audit rows = %d (%v), want none", audits, err)
		}
	}

	t.Run("matching expectations apply", func(t *testing.T) {
		id, r := park()
		row, err := extend(id, func(p *store.ExtendAndResumeWallParkParams) {
			p.ExpectedExtensionSeconds = i4(r.BudgetExtensionSeconds)
			p.ExpectedStatusSince = r.StatusSince
		})
		if err != nil || row.BudgetExtensionSeconds != 4200 {
			t.Fatalf("extend = %+v, %v; want extension 4200", row, err)
		}
		if st := fx.status(id); st != "queued" {
			t.Fatalf("status = %q, want queued", st)
		}
	})

	t.Run("NULL expectations are no constraint", func(t *testing.T) {
		id, _ := park()
		if _, err := extend(id, nil); err != nil {
			t.Fatalf("extend with no expectations = %v", err)
		}
		if st := fx.status(id); st != "queued" {
			t.Fatalf("status = %q, want queued", st)
		}
	})

	// A run that was resumed and parked again carries a later status_since: a press drawn against the
	// earlier park matches every other predicate (the extension total and the hold are the same) and
	// must still write nothing.
	t.Run("later_park", func(t *testing.T) {
		id, r := park()
		mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET status_since = status_since + interval '1 minute' WHERE id = $1`, id)
		if _, err := extend(id, func(p *store.ExtendAndResumeWallParkParams) {
			p.ExpectedExtensionSeconds = i4(r.BudgetExtensionSeconds)
			p.ExpectedStatusSince = r.StatusSince
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("extend against an earlier park = %v, want pgx.ErrNoRows", err)
		}
		stillParked(t, id, r.BudgetExtensionSeconds)
	})

	t.Run("ext_moved", func(t *testing.T) {
		id, r := park()
		if _, err := extend(id, func(p *store.ExtendAndResumeWallParkParams) {
			p.ExpectedExtensionSeconds = i4(r.BudgetExtensionSeconds - 1)
			p.ExpectedStatusSince = r.StatusSince
		}); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("extend against another extension total = %v, want pgx.ErrNoRows", err)
		}
		stillParked(t, id, r.BudgetExtensionSeconds)
	})
}
