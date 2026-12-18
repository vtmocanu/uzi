package evalsvc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5142: the owner's Extend and the time-limit view, against a real database. Real time on the database
// clock: a trial's age is the seconds since its claim, so its deadline is the claim plus the eval's wall. Run
// via ./e2e/run-store-it.sh with UZI_STORE_IT_PKG=evalsvc UZI_STORE_IT_RUN='^TestEvalExtend.*LiveDB$'.

// capSettings is the per-request extension cap as the settings cache would resolve it from the rows.
type capSettings int

func (c capSettings) RunExtensionCapSecondsFromRows([]store.AppSetting) (int, error) {
	return int(c), nil
}

// extendOpts shapes an eval: paired runs the two candidates' trials of one ordinal together, rounds is the trials
// per candidate, base is evals.trial_wall_seconds and maxConns bounds the pool (0 keeps the default).
type extendOpts struct {
	paired   bool
	rounds   int32
	base     int32
	maxConns int32
}

type extendFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	q      *store.Queries
	svc    *Service
	cfg    WallExtensionConfig
	owner  uuid.UUID
	evalID uuid.UUID
	base   int32
	// trials are the eval's trials by ordinal, then candidate: a paired eval's two trials of round 1 come first.
	trials []uuid.UUID
}

var (
	extendCapable = []string{capability.EvalTrialV1, capability.EvalWallExtendV1}
	extendLegacy  = []string{capability.EvalTrialV1}
)

func newExtendFixture(t *testing.T, opts extendOpts) *extendFixture {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL is unset")
	}
	ctx := t.Context()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn, store.WithMaxConns(opts.maxConns))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if opts.rounds == 0 {
		opts.rounds = 1
	}
	if opts.base == 0 {
		opts.base = trialWallSeconds
	}
	labels, maxTrials := []string{"a"}, opts.rounds
	if opts.paired {
		labels, maxTrials = []string{"a", "b"}, 2*opts.rounds
	}
	f := &extendFixture{t: t, pool: pool, q: store.New(pool), owner: uuid.New(), base: opts.base}
	conn, repo := uuid.New(), uuid.New()
	f.exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, f.owner, f.owner.String()+"@extend.test")
	f.exec(`INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, f.owner, []byte{1})
	f.exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/eval','https://forge.test/g/eval','main',true)`, repo, conn)
	eval, err := f.q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: f.owner, RepoID: repo, IdempotencyKey: "extend", IssueIid: 9, IssueDigest: fixedIssueDigest,
		BaseSha: strings.Repeat("a", 40), MaxTrials: maxTrials, TrialWallSeconds: opts.base,
		TrialSettings: []byte(`{"version":1}`), AdmissionSummary: []byte("{}"), Paired: opts.paired,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.evalID = eval.ID
	if _, err := f.q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: eval.ID, OwnerUserID: f.owner, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	candidates := make([]uuid.UUID, 0, len(labels))
	for _, label := range labels {
		candidate, err := f.q.CreateEvalCandidate(ctx, store.CreateEvalCandidateParams{
			EvalID: eval.ID, Label: label, Harness: "claude", Model: "sonnet", Effort: "medium", Trials: opts.rounds,
		})
		if err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, candidate.ID)
	}
	for ordinal := int32(1); ordinal <= opts.rounds; ordinal++ {
		for _, candidate := range candidates {
			trial, err := f.q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate, Ordinal: ordinal})
			if err != nil {
				t.Fatal(err)
			}
			f.trials = append(f.trials, trial.ID)
		}
	}
	f.cfg = WallExtensionConfig{Enabled: true, WallCeiling: 72 * time.Hour, Settings: capSettings(57600)}
	f.svc = New(pool, nil, nil)
	f.svc.SetWallExtension(f.cfg)
	f.svc.SetNearLimitPercent(func([]store.AppSetting) (int, error) { return 85, nil })
	return f
}

func (f *extendFixture) configure(edit func(*WallExtensionConfig)) {
	edit(&f.cfg)
	f.svc.SetWallExtension(f.cfg)
}

func (f *extendFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *extendFixture) one(dest any, sql string, args ...any) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.t.Context(), sql, args...).Scan(dest); err != nil {
		f.t.Fatal(err)
	}
}

// worker is an online worker of the owner advertising caps.
func (f *extendFixture) worker(caps []string) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO workers (id,user_id,name,token_hash,status,protocol_capabilities)
		VALUES ($1,$2,$3,$4,'online',$5)`, id, f.owner, "extend worker "+id.String(), id[:], append([]string{}, caps...))
	return id
}

// claim admits trials[i] and gives its run to worker as a running claim at generation 1 made age seconds ago,
// then stamps the trial's wall as the worker's claim finish does. It returns the run.
func (f *extendFixture) claim(i int, worker uuid.UUID, age int32) uuid.UUID {
	f.t.Helper()
	trial, err := f.q.AdmitEvalTrial(f.t.Context(), store.AdmitEvalTrialParams{TrialID: f.trials[i], OwnerUserID: f.owner})
	if err != nil || !trial.RunID.Valid {
		f.t.Fatalf("admit trial %d: %+v, %v", i, trial, err)
	}
	run := uuid.UUID(trial.RunID.Bytes)
	f.exec(`UPDATE runs SET status='running', worker_id=$2, claim_generation=1,
		claimed_at=clock_timestamp()-make_interval(secs=>$3::int), started_at=clock_timestamp(), first_started_at=clock_timestamp()
		WHERE id=$1`, run, worker, age)
	if stamped, err := f.q.StampEvalTrialDeadline(f.t.Context(), trial.RunID); err != nil || !stamped.Valid {
		f.t.Fatalf("stamp trial %d: %v, %v", i, stamped, err)
	}
	return run
}

// release turns the trial's held claim into an undelivered release: queued at its claimed generation with the
// worker kept, never started, waiting for the reclaim.
func (f *extendFixture) release(run uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE runs SET status='queued', status_since=now(), started_at=NULL, first_started_at=NULL WHERE id=$1`, run)
}

// settle ends an admitted trial and its run, as a worker's settlement would, so the eval may admit the next.
func (f *extendFixture) settle(trial uuid.UUID, status, reason string) {
	f.t.Helper()
	f.exec(`UPDATE runs SET status=$2, failure_reason=NULLIF($3,''), finished_at=clock_timestamp()
		WHERE id=(SELECT run_id FROM eval_trials WHERE id=$1)`, trial, status, reason)
	f.exec(`UPDATE eval_trials SET status=$2, failure_reason=NULLIF($3,''), finished_at=clock_timestamp(),
		usage_finalized_at=clock_timestamp(), usage_snapshot='{}', cost_status='unreported' WHERE id=$1`, trial, status, reason)
}

func (f *extendFixture) clock() time.Time {
	f.t.Helper()
	var now time.Time
	f.one(&now, `SELECT clock_timestamp()`)
	return now
}

func (f *extendFixture) deadline(trial uuid.UUID) time.Time {
	f.t.Helper()
	var at pgtype.Timestamptz
	f.one(&at, `SELECT wall_deadline_at FROM eval_trials WHERE id=$1`, trial)
	if !at.Valid {
		f.t.Fatalf("trial %s has no stamped deadline", trial)
	}
	return at.Time
}

func (f *extendFixture) extensionSeconds(trial uuid.UUID) int32 {
	f.t.Helper()
	var seconds int32
	f.one(&seconds, `SELECT wall_extension_seconds FROM eval_trials WHERE id=$1`, trial)
	return seconds
}

func (f *extendFixture) claimedAt(trial uuid.UUID) time.Time {
	f.t.Helper()
	var at time.Time
	f.one(&at, `SELECT r.claimed_at FROM runs r JOIN eval_trials t ON t.run_id=r.id WHERE t.id=$1`, trial)
	return at
}

type ledgerRow struct {
	ID      uuid.UUID
	Key     string
	Seconds int32
	After   int32
	By      uuid.UUID
	At      time.Time
}

func (f *extendFixture) ledger() []ledgerRow {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(), `SELECT id,idempotency_key,seconds,wall_seconds_after,created_by,created_at
		FROM eval_wall_extensions WHERE eval_id=$1 ORDER BY created_at,id`, f.evalID)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ledgerRow, error) {
		var row ledgerRow
		err := r.Scan(&row.ID, &row.Key, &row.Seconds, &row.After, &row.By, &row.At)
		return row, err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

type deliveryRec struct {
	Extension, Trial uuid.UUID
	Generation       int64
	Target           time.Time
	State            string
}

func (f *extendFixture) deliveries() []deliveryRec {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(), `SELECT extension_id,trial_id,claim_generation,target_deadline_at,state
		FROM eval_wall_extension_deliveries WHERE eval_id=$1 ORDER BY target_deadline_at,trial_id`, f.evalID)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (deliveryRec, error) {
		var rec deliveryRec
		err := r.Scan(&rec.Extension, &rec.Trial, &rec.Generation, &rec.Target, &rec.State)
		return rec, err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// state is the extension ledger, the deliveries and every trial's deadline and counter as one comparable string:
// two equal states mean an operation wrote nothing.
func (f *extendFixture) state() string {
	f.t.Helper()
	var out string
	f.one(&out, `SELECT
		(SELECT count(*) FROM eval_wall_extensions WHERE eval_id=$1)::text || ' ledger rows, ' ||
		(SELECT count(*) FROM eval_wall_extension_deliveries WHERE eval_id=$1)::text || ' deliveries, ' ||
		COALESCE((SELECT string_agg(t.id::text || '@' || COALESCE(t.wall_deadline_at::text,'-') || '+' || t.wall_extension_seconds::text,
			', ' ORDER BY t.id) FROM eval_trials t WHERE t.eval_id=$1), '')`, f.evalID)
	return out
}

// frozen is what an extension must never write: the eval's base wall and settings, and every budget column of
// the owner's runs.
func (f *extendFixture) frozen() string {
	f.t.Helper()
	var eval, budgets string
	f.one(&eval, `SELECT trial_wall_seconds::text || '|' || COALESCE(trial_settings::text,'null') FROM evals WHERE id=$1`, f.evalID)
	f.one(&budgets, `SELECT COALESCE(string_agg(r.id::text || '.' || kv.key || '=' || kv.value::text, ',' ORDER BY r.id, kv.key), '')
		FROM runs r CROSS JOIN LATERAL jsonb_each(to_jsonb(r)) AS kv WHERE r.user_id=$1 AND kv.key LIKE 'budget\_%'`, f.owner)
	if budgets == "" {
		f.t.Fatal("the owner's runs expose no budget_ column, so the frozen check would pass vacuously")
	}
	return eval + "|" + budgets
}

func (f *extendFixture) extend(seconds int64, key string) (View, error) {
	return f.svc.Extend(f.t.Context(), f.owner, f.evalID, ExtendRequest{Seconds: seconds, IdempotencyKey: key})
}

func (f *extendFixture) mustExtend(seconds int64, key string) View {
	f.t.Helper()
	view, err := f.extend(seconds, key)
	if err != nil {
		f.t.Fatalf("extend %d s under %q: %v", seconds, key, err)
	}
	return view
}

func (f *extendFixture) get() View {
	f.t.Helper()
	view, err := f.svc.Get(f.t.Context(), f.owner, f.evalID)
	if err != nil {
		f.t.Fatal(err)
	}
	return view
}

// ack is the worker's acknowledgement of the trial's claim-generation-1 deliveries, as the store applies it:
// a delivery whose target is at most armed is applied, and one past armed up to refused is failed. A zero
// refused is no refusal.
func (f *extendFixture) ack(trial uuid.UUID, armed, refused time.Time) int64 {
	f.t.Helper()
	n, err := f.q.ResolveEvalWallDeliveries(f.t.Context(), store.ResolveEvalWallDeliveriesParams{
		Armed: pgtype.Timestamptz{Time: armed, Valid: true}, TrialID: trial, ClaimGeneration: 1,
		Refused: pgtype.Timestamptz{Time: refused, Valid: !refused.IsZero()},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func trialView(t *testing.T, view View, trial uuid.UUID) TrialView {
	t.Helper()
	for _, tv := range view.Trials {
		if tv.ID == trial {
			return tv
		}
	}
	t.Fatalf("trial %s is not in the view", trial)
	return TrialView{}
}

func wantRefusal(t *testing.T, err error, reason string) *ExtendRefusal {
	t.Helper()
	var refusal *ExtendRefusal
	if !errors.As(err, &refusal) || refusal.Reason != reason {
		t.Fatalf("Extend error = %v, want the %s refusal", err, reason)
	}
	return refusal
}

func showSeconds(p *int64) string {
	if p == nil {
		return "none"
	}
	return fmt.Sprint(*p)
}

func wantLimit(t *testing.T, refusal *ExtendRefusal, limit, room int64) {
	t.Helper()
	if refusal.LimitSeconds == nil || refusal.RoomSeconds == nil || *refusal.LimitSeconds != limit || *refusal.RoomSeconds != room {
		t.Fatalf("%s: limit %s room %s, want limit %d room %d", refusal.Reason, showSeconds(refusal.LimitSeconds), showSeconds(refusal.RoomSeconds), limit, room)
	}
}

// A trial that finished under the old wall is untouched, the running one moves exactly, and the next trial's
// stamp includes the extension. Ledger fields and the frozen columns are checked on the way.
func TestEvalExtendAcceptedLiveDB(t *testing.T) {
	f := newExtendFixture(t, extendOpts{rounds: 3})
	worker := f.worker(extendCapable)
	f.claim(0, worker, 0)
	f.settle(f.trials[0], "completed", "")
	f.claim(1, worker, 100)
	finished, running := f.deadline(f.trials[0]), f.deadline(f.trials[1])
	frozen := f.frozen()

	const seconds = 3600
	before := f.clock()
	view := f.mustExtend(seconds, "ext-1")
	after := f.clock()

	ledger := f.ledger()
	if len(ledger) != 1 || ledger[0].Key != "ext-1" || ledger[0].Seconds != seconds || ledger[0].After != f.base+seconds ||
		ledger[0].By != f.owner || ledger[0].At.Before(before) || ledger[0].At.After(after) {
		t.Fatalf("ledger = %+v, want one row ext-1 of %d s to %d s by the owner between %v and %v", ledger, seconds, f.base+seconds, before, after)
	}
	if got := f.deadline(f.trials[1]); !got.Equal(running.Add(seconds * time.Second)) {
		t.Fatalf("running trial deadline = %v, want %v plus %d s", got, running, seconds)
	}
	if got := f.extensionSeconds(f.trials[1]); got != seconds {
		t.Fatalf("running trial counter = %d, want %d", got, seconds)
	}
	if got := f.deadline(f.trials[0]); !got.Equal(finished) || f.extensionSeconds(f.trials[0]) != 0 {
		t.Fatalf("the trial that finished under the old wall moved: deadline %v (was %v)", got, finished)
	}
	if got := f.frozen(); got != frozen {
		t.Fatalf("an extension wrote a frozen column:\n got %s\nwant %s", got, frozen)
	}
	deliveries := f.deliveries()
	if len(deliveries) != 1 || deliveries[0].Extension != ledger[0].ID || deliveries[0].Trial != f.trials[1] || deliveries[0].Generation != 1 ||
		deliveries[0].State != deliveryPending || !deliveries[0].Target.Equal(running.Add(seconds*time.Second)) {
		t.Fatalf("deliveries = %+v, want one pending row for the running trial at generation 1 targeting its new deadline", deliveries)
	}

	if len(view.WallExtensions) != 1 || view.WallExtensions[0].ID != ledger[0].ID || view.WallExtensions[0].Seconds != seconds ||
		view.WallExtensions[0].WallSecondsAfter != f.base+seconds || view.WallExtensions[0].Delivery != deliveryPending {
		t.Fatalf("view.wall_extensions = %+v", view.WallExtensions)
	}
	if view.EffectiveTrialWallSeconds != int64(f.base)+seconds || view.NearLimitPercent != 85 {
		t.Fatalf("view effective wall %d near %d, want %d and 85", view.EffectiveTrialWallSeconds, view.NearLimitPercent, int64(f.base)+seconds)
	}
	limit := trialView(t, view, f.trials[1]).TimeLimit
	if limit == nil || limit.WallSeconds != int64(f.base)+seconds || !limit.DeadlineAt.Equal(running.Add(seconds*time.Second)) || limit.ExtensionDelivery != deliveryPending {
		t.Fatalf("running trial time_limit = %+v", limit)
	}
	for _, i := range []int{0, 2} {
		if got := trialView(t, view, f.trials[i]).TimeLimit; got != nil {
			t.Errorf("trial %d (finished or not started) has a time_limit %+v", i, got)
		}
	}

	// The next trial is stamped with the extension already in its wall.
	f.settle(f.trials[1], "completed", "")
	f.claim(2, worker, 50)
	if got, want := f.deadline(f.trials[2]), f.claimedAt(f.trials[2]).Add(time.Duration(f.base+seconds)*time.Second); !got.Equal(want) {
		t.Fatalf("next trial deadline = %v, want its claim plus the base wall and the extension = %v", got, want)
	}
	if got := f.extensionSeconds(f.trials[2]); got != seconds {
		t.Fatalf("next trial counter = %d, want %d", got, seconds)
	}
	var evalWall int32
	f.one(&evalWall, `SELECT trial_wall_seconds FROM evals WHERE id=$1`, f.evalID)
	if evalWall != f.base {
		t.Fatalf("evals.trial_wall_seconds = %d, want the base %d", evalWall, f.base)
	}
}

// Every live stamped deadline moves by exactly the seconds, an undelivered release included, and a worker
// without the capability that holds nothing does not refuse the extension.
func TestEvalExtendMovesEveryStampedDeadlineLiveDB(t *testing.T) {
	f := newExtendFixture(t, extendOpts{paired: true})
	f.claim(0, f.worker(extendCapable), 120)
	f.release(f.claim(1, f.worker(extendLegacy), 30))
	a0, b0 := f.deadline(f.trials[0]), f.deadline(f.trials[1])

	view := f.mustExtend(1800, "first")
	a1, b1 := f.deadline(f.trials[0]), f.deadline(f.trials[1])
	if !a1.Equal(a0.Add(1800*time.Second)) || !b1.Equal(b0.Add(1800*time.Second)) {
		t.Fatalf("deadlines moved to %v and %v, want exactly 1800 s past %v and %v", a1, b1, a0, b0)
	}
	if f.extensionSeconds(f.trials[0]) != 1800 || f.extensionSeconds(f.trials[1]) != 1800 {
		t.Fatalf("counters = %d and %d, want 1800 each", f.extensionSeconds(f.trials[0]), f.extensionSeconds(f.trials[1]))
	}
	deliveries := f.deliveries()
	if len(deliveries) != 2 {
		t.Fatalf("deliveries = %+v, want one per moved trial", deliveries)
	}
	for _, d := range deliveries {
		if d.Generation != 1 || d.State != deliveryPending {
			t.Errorf("delivery %+v, want pending at generation 1", d)
		}
	}
	for i, want := range []time.Time{a1, b1} {
		limit := trialView(t, view, f.trials[i]).TimeLimit
		if limit == nil || !limit.DeadlineAt.Equal(want) || limit.ExtensionDelivery != deliveryPending {
			t.Errorf("trial %d time_limit = %+v, want the moved deadline %v and a pending delivery", i, limit, want)
		}
	}

	// A second extension moves the already moved deadlines again by exactly its own seconds.
	f.mustExtend(900, "second")
	if got := f.deadline(f.trials[0]); !got.Equal(a0.Add(2700 * time.Second)) {
		t.Fatalf("held trial deadline after two extensions = %v, want %v", got, a0.Add(2700*time.Second))
	}
	if got := f.deadline(f.trials[1]); !got.Equal(b0.Add(2700 * time.Second)) {
		t.Fatalf("released trial deadline after two extensions = %v, want %v", got, b0.Add(2700*time.Second))
	}
	if f.extensionSeconds(f.trials[0]) != 2700 || len(f.deliveries()) != 4 {
		t.Fatalf("after two extensions: counter %d, %d deliveries, want 2700 and 4", f.extensionSeconds(f.trials[0]), len(f.deliveries()))
	}
}

// Both workers of a paired eval are checked: the extension is refused while either holds a trial without the
// capability, and accepted when both advertise it. An accepted extension moves both running trials by the same
// seconds: each deadline and each counter by exactly the request, and each delivery targets its trial's new deadline.
func TestEvalExtendPairedCapabilityLiveDB(t *testing.T) {
	const seconds = 3600
	for _, tc := range []struct {
		name   string
		legacy [2]bool
		ok     bool
	}{
		{name: "both advertise the capability", ok: true},
		{name: "the first worker lacks it", legacy: [2]bool{true, false}},
		{name: "the second worker lacks it", legacy: [2]bool{false, true}},
		{name: "neither advertises it", legacy: [2]bool{true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExtendFixture(t, extendOpts{paired: true})
			for i, legacy := range tc.legacy {
				caps := extendCapable
				if legacy {
					caps = extendLegacy
				}
				f.claim(i, f.worker(caps), 60)
			}
			before := f.state()
			pair := f.trials[:2]
			var deadlines [2]time.Time
			var counters [2]int32
			for i, trial := range pair {
				deadlines[i], counters[i] = f.deadline(trial), f.extensionSeconds(trial)
			}
			_, err := f.extend(seconds, "paired")
			if tc.ok {
				if err != nil {
					t.Fatalf("extend: %v", err)
				}
				deliveries := f.deliveries()
				if len(deliveries) != 2 {
					t.Fatalf("deliveries = %+v, want one per running trial", deliveries)
				}
				targets := map[uuid.UUID]time.Time{}
				for _, d := range deliveries {
					targets[d.Trial] = d.Target
				}
				for i, trial := range pair {
					after := f.deadline(trial)
					if want := deadlines[i].Add(seconds * time.Second); !after.Equal(want) {
						t.Errorf("trial %d deadline = %v, want exactly %d s past %v = %v", i, after, seconds, deadlines[i], want)
					}
					if got, want := f.extensionSeconds(trial), counters[i]+seconds; got != want {
						t.Errorf("trial %d counter = %d, want %d (was %d)", i, got, want, counters[i])
					}
					if target, found := targets[trial]; !found || !target.Equal(after) {
						t.Errorf("trial %d delivery target = %v (found %v), want its new deadline %v", i, target, found, after)
					}
				}
				return
			}
			if refusal := wantRefusal(t, err, ReasonExtendWorkerUnsupported); refusal.LimitSeconds != nil || refusal.RoomSeconds != nil {
				t.Fatalf("a worker refusal names no limit: %+v", refusal)
			}
			if got := f.state(); got != before {
				t.Fatalf("a refused extension wrote:\n got %s\nwant %s", got, before)
			}
		})
	}
}

// The refusals, in the order they are decided. A refusal writes nothing: the ledger, the deliveries and every
// deadline are as they were.
func TestEvalExtendRefusalsLiveDB(t *testing.T) {
	over := func(c *WallExtensionConfig, ceiling time.Duration, perRequest int) {
		c.WallCeiling, c.Settings = ceiling, capSettings(perRequest)
	}
	const timerLimit = workerTimerMaxWallSeconds
	for _, tc := range []struct {
		name    string
		rounds  int32
		arrange func(f *extendFixture)
		seconds int64
		// plain is a refusal that is a plain error, not an ExtendRefusal.
		plain error
		// reason, limit and room: limit -1 is a refusal that names no limit.
		reason      string
		limit, room int64
	}{
		{
			name: "the rollout flag is off", reason: ReasonExtendDisabled, limit: -1,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.configure(func(c *WallExtensionConfig) { c.Enabled = false })
			},
		},
		{
			name: "the eval is no longer running", plain: ErrStateConflict,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.exec(`UPDATE evals SET status='grading' WHERE id=$1`, f.evalID)
			},
		},
		{
			name: "a trial already failed at its wall", rounds: 2, reason: ReasonExtendWallExceeded, limit: trialWallSeconds, room: 0,
			arrange: func(f *extendFixture) {
				worker := f.worker(extendCapable)
				f.claim(0, worker, 0)
				f.settle(f.trials[0], "failed", "wall_exceeded")
				f.claim(1, worker, 0)
			},
		},
		{
			name: "a running trial is already past its limit", reason: ReasonExtendDeadlinePassed, limit: trialWallSeconds, room: 0,
			arrange: func(f *extendFixture) { f.claim(0, f.worker(extendCapable), trialWallSeconds+10) },
		},
		{
			name: "a passed deadline is refused before the worker", reason: ReasonExtendDeadlinePassed, limit: trialWallSeconds, room: 0,
			arrange: func(f *extendFixture) { f.claim(0, f.worker(extendLegacy), trialWallSeconds+10) },
		},
		{
			name: "a worker without the capability", reason: ReasonExtendWorkerUnsupported, limit: -1,
			arrange: func(f *extendFixture) { f.claim(0, f.worker(extendLegacy), 0) },
		},
		{
			name: "the worker is refused before the cap", reason: ReasonExtendWorkerUnsupported, limit: -1,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendLegacy), 0)
				f.configure(func(c *WallExtensionConfig) { over(c, 72*time.Hour, 0) })
			},
		},
		{
			name: "the cap is 0", reason: ReasonExtendCapDisabled, limit: 0, room: 0,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.configure(func(c *WallExtensionConfig) { over(c, 72*time.Hour, 0) })
			},
		},
		{
			name: "a cap of 0 is refused before any limit", seconds: math.MaxInt32, reason: ReasonExtendCapDisabled, limit: 0, room: 0,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.configure(func(c *WallExtensionConfig) { over(c, time.Hour, 0) })
			},
		},
		{
			name: "one second over the cap", seconds: 3601, reason: ReasonExtendOverCap, limit: 3600, room: 3600,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.configure(func(c *WallExtensionConfig) { over(c, 72*time.Hour, 3600) })
			},
		},
		{
			name: "within the cap and the timer limit but over the instance ceiling", seconds: 3000, reason: ReasonExtendOverCeiling, limit: 10000, room: 2800,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.configure(func(c *WallExtensionConfig) { over(c, 10000*time.Second, 57600) })
			},
		},
		{
			name: "over the timer limit under a ceiling above 24 days", seconds: 2_100_000, reason: ReasonExtendOverTimerLimit, limit: timerLimit, room: timerLimit - trialWallSeconds,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.configure(func(c *WallExtensionConfig) { over(c, 30*24*time.Hour, math.MaxInt32) })
			},
		},
		{
			name: "the ceiling is refused before the timer limit", seconds: 2_100_000, reason: ReasonExtendOverCeiling, limit: 10000, room: 2800,
			arrange: func(f *extendFixture) {
				f.claim(0, f.worker(extendCapable), 0)
				f.configure(func(c *WallExtensionConfig) { over(c, 10000*time.Second, math.MaxInt32) })
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExtendFixture(t, extendOpts{rounds: tc.rounds})
			tc.arrange(f)
			before, frozen := f.state(), f.frozen()
			seconds := tc.seconds
			if seconds == 0 {
				seconds = 3600
			}
			_, err := f.extend(seconds, "refused")
			switch {
			case tc.plain != nil:
				if !errors.Is(err, tc.plain) {
					t.Fatalf("Extend error = %v, want %v", err, tc.plain)
				}
			default:
				refusal := wantRefusal(t, err, tc.reason)
				if tc.limit < 0 {
					if refusal.LimitSeconds != nil || refusal.RoomSeconds != nil {
						t.Fatalf("%s names a limit: %+v", tc.reason, refusal)
					}
				} else {
					wantLimit(t, refusal, tc.limit, tc.room)
				}
			}
			if got := f.state(); got != before {
				t.Fatalf("a refused extension wrote:\n got %s\nwant %s", got, before)
			}
			if got := f.frozen(); got != frozen {
				t.Fatalf("a refused extension wrote a frozen column")
			}
		})
	}
}

// The limits are inclusive at their edge and cumulative over the ledger.
func TestEvalExtendBoundsLiveDB(t *testing.T) {
	t.Run("exactly the instance ceiling is accepted and leaves no room", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{})
		f.claim(0, f.worker(extendCapable), 0)
		ceiling := int64(f.base) + 3600
		f.configure(func(c *WallExtensionConfig) { c.WallCeiling = time.Duration(ceiling) * time.Second })
		view := f.mustExtend(3600, "to-ceiling")
		if view.EffectiveTrialWallSeconds != ceiling {
			t.Fatalf("effective wall = %d, want the ceiling %d", view.EffectiveTrialWallSeconds, ceiling)
		}
		_, err := f.extend(60, "past-ceiling")
		wantLimit(t, wantRefusal(t, err, ReasonExtendOverCeiling), ceiling, 0)
	})
	t.Run("exactly the cap is accepted", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{})
		f.claim(0, f.worker(extendCapable), 0)
		f.configure(func(c *WallExtensionConfig) { c.Settings = capSettings(3600) })
		f.mustExtend(3600, "the-cap")
	})
	t.Run("exactly the timer limit is accepted and leaves no room", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{})
		f.claim(0, f.worker(extendCapable), 0)
		f.configure(func(c *WallExtensionConfig) { c.WallCeiling, c.Settings = 30*24*time.Hour, capSettings(math.MaxInt32) })
		view := f.mustExtend(workerTimerMaxWallSeconds-int64(f.base), "to-timer-limit")
		if view.EffectiveTrialWallSeconds != workerTimerMaxWallSeconds {
			t.Fatalf("effective wall = %d, want the timer limit %d", view.EffectiveTrialWallSeconds, workerTimerMaxWallSeconds)
		}
		_, err := f.extend(60, "past-timer-limit")
		wantLimit(t, wantRefusal(t, err, ReasonExtendOverTimerLimit), workerTimerMaxWallSeconds, 0)
	})
	t.Run("the ceiling counts every earlier extension", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{})
		f.claim(0, f.worker(extendCapable), 0)
		f.configure(func(c *WallExtensionConfig) { c.WallCeiling = time.Duration(f.base+5400) * time.Second })
		f.mustExtend(3600, "one")
		_, err := f.extend(3600, "two")
		wantLimit(t, wantRefusal(t, err, ReasonExtendOverCeiling), int64(f.base)+5400, 1800)
		f.mustExtend(1800, "three")
	})
}

// The idempotency key makes a retry safe, and the extension is all-or-nothing.
func TestEvalExtendIdempotencyLiveDB(t *testing.T) {
	armed := func(t *testing.T) *extendFixture {
		t.Helper()
		f := newExtendFixture(t, extendOpts{})
		f.claim(0, f.worker(extendCapable), 60)
		return f
	}
	t.Run("a replay after the commit writes nothing", func(t *testing.T) {
		f := armed(t)
		first := f.mustExtend(3600, "key")
		after := f.state()
		replay := f.mustExtend(3600, "key")
		if got := f.state(); got != after {
			t.Fatalf("the replay wrote:\n got %s\nwant %s", got, after)
		}
		if len(replay.WallExtensions) != 1 || replay.WallExtensions[0].ID != first.WallExtensions[0].ID || replay.EffectiveTrialWallSeconds != first.EffectiveTrialWallSeconds {
			t.Fatalf("replay view = %+v, want the first request's", replay.WallExtensions)
		}
		if len(f.ledger()) != 1 || len(f.deliveries()) != 1 {
			t.Fatalf("ledger %d, deliveries %d, want one each", len(f.ledger()), len(f.deliveries()))
		}
	})
	t.Run("a different amount under the key conflicts", func(t *testing.T) {
		f := armed(t)
		f.mustExtend(3600, "key")
		after := f.state()
		if _, err := f.extend(3660, "key"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("different seconds under the same key: %v, want ErrIdempotencyConflict", err)
		}
		if got := f.state(); got != after {
			t.Fatalf("the conflict wrote:\n got %s\nwant %s", got, after)
		}
	})
	t.Run("a replay wins while the flag is off or the cap is 0, a new key does not", func(t *testing.T) {
		f := armed(t)
		first := f.mustExtend(3600, "key")
		f.configure(func(c *WallExtensionConfig) { c.Enabled, c.Settings = false, capSettings(0) })
		replay, err := f.extend(3600, "key")
		if err != nil || len(replay.WallExtensions) != 1 || replay.WallExtensions[0].ID != first.WallExtensions[0].ID {
			t.Fatalf("replay with the flag off = %+v, %v, want the first request's view", replay.WallExtensions, err)
		}
		if _, err := f.extend(3601, "key"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("a different amount with the flag off: %v, want ErrIdempotencyConflict", err)
		}
		if _, err := f.extend(3600, "other"); !errors.Is(err, ErrExtendDisabled) {
			t.Fatalf("a new key with the flag off: %v, want eval_extend_disabled", err)
		}
		f.configure(func(c *WallExtensionConfig) { c.Enabled = true })
		_, err = f.extend(3600, "other")
		_ = wantRefusal(t, err, ReasonExtendCapDisabled)
		if got := len(f.ledger()); got != 1 {
			t.Fatalf("ledger rows = %d, want the one accepted request", got)
		}
	})
	// Plan D5 step 4: the locked replay wins over every refusal below it, the eval's state and the trials' states
	// included. A client retrying an accepted key after a lost response must get the view whatever became of the eval.
	t.Run("a replay wins once the eval left running, a new key does not", func(t *testing.T) {
		f := armed(t)
		first := f.mustExtend(3600, "key")
		f.exec(`UPDATE evals SET status='grading' WHERE id=$1`, f.evalID)
		after := f.state()
		replay, err := f.extend(3600, "key")
		if err != nil || replay.Status != "grading" || len(replay.WallExtensions) != 1 || replay.WallExtensions[0].ID != first.WallExtensions[0].ID {
			t.Fatalf("replay on a grading eval = status %q, %+v, %v, want the first request's view", replay.Status, replay.WallExtensions, err)
		}
		if _, err := f.extend(3660, "key"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("a different amount on a grading eval: %v, want ErrIdempotencyConflict", err)
		}
		if _, err := f.extend(3600, "other"); !errors.Is(err, ErrStateConflict) {
			t.Fatalf("a new key on a grading eval: %v, want ErrStateConflict", err)
		}
		if got := f.state(); got != after {
			t.Fatalf("a replay or a refusal wrote:\n got %s\nwant %s", got, after)
		}
	})
	t.Run("a replay wins once a running trial is past its limit, a new key does not", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{rounds: 2})
		worker := f.worker(extendCapable)
		f.claim(0, worker, 60)
		first := f.mustExtend(3600, "key")
		f.settle(f.trials[0], "completed", "")
		// The second trial is stamped with the extension and claimed so long ago that its limit has passed.
		f.claim(1, worker, f.base+3600+10)
		after := f.state()
		replay, err := f.extend(3600, "key")
		if err != nil || len(replay.WallExtensions) != 1 || replay.WallExtensions[0].ID != first.WallExtensions[0].ID {
			t.Fatalf("replay past a trial's limit = %+v, %v, want the first request's view", replay.WallExtensions, err)
		}
		_, err = f.extend(3600, "other")
		wantLimit(t, wantRefusal(t, err, ReasonExtendDeadlinePassed), int64(f.base)+3600, 0)
		if got := f.state(); got != after {
			t.Fatalf("a replay or a refusal wrote:\n got %s\nwant %s", got, after)
		}
	})
	t.Run("a failure before the commit persists nothing", func(t *testing.T) {
		f := armed(t)
		before := f.state()
		injected := errors.New("injected failure before the commit")
		attempts := 0
		ctx := withExtendHooks(t.Context(), &extendHooks{
			begin: func(context.Context, int) error { attempts++; return nil },
			beforeCommit: func(ctx context.Context, tx pgx.Tx) error {
				// Every write is in the transaction by now: prove it, then fail.
				var rows int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM eval_wall_extensions WHERE eval_id=$1`, f.evalID).Scan(&rows); err != nil || rows != 1 {
					return fmt.Errorf("the transaction holds %d ledger rows (%v), want 1", rows, err)
				}
				return injected
			},
		})
		_, err := f.svc.Extend(ctx, f.owner, f.evalID, ExtendRequest{Seconds: 3600, IdempotencyKey: "key"})
		if !errors.Is(err, injected) || attempts != 1 {
			t.Fatalf("Extend = %v after %d attempts, want the injected failure once", err, attempts)
		}
		if got := f.state(); got != before {
			t.Fatalf("a failed extension persisted:\n got %s\nwant %s", got, before)
		}
		f.mustExtend(3600, "key")
		if len(f.ledger()) != 1 {
			t.Fatalf("the retry under the same key left %d ledger rows, want 1", len(f.ledger()))
		}
	})
	t.Run("three lock timeouts answer contended and persist nothing", func(t *testing.T) {
		f := armed(t)
		before := f.state()
		var attempts []int
		ctx := withExtendHooks(t.Context(), &extendHooks{begin: func(_ context.Context, attempt int) error {
			attempts = append(attempts, attempt)
			return &pgconn.PgError{Code: "55P03"}
		}})
		_, err := f.svc.Extend(ctx, f.owner, f.evalID, ExtendRequest{Seconds: 3600, IdempotencyKey: "key"})
		if refusal := wantRefusal(t, err, ReasonExtendContended); refusal.LimitSeconds != nil {
			t.Fatalf("contended names a limit: %+v", refusal)
		}
		if fmt.Sprint(attempts) != "[1 2 3]" {
			t.Fatalf("attempts = %v, want 1 2 3", attempts)
		}
		if got := f.state(); got != before {
			t.Fatalf("a contended extension wrote:\n got %s\nwant %s", got, before)
		}
		f.mustExtend(3600, "key")
	})
	t.Run("a lock timeout that clears is retried", func(t *testing.T) {
		f := armed(t)
		ctx := withExtendHooks(t.Context(), &extendHooks{begin: func(_ context.Context, attempt int) error {
			if attempt < 3 {
				return &pgconn.PgError{Code: "55P03"}
			}
			return nil
		}})
		if _, err := f.svc.Extend(ctx, f.owner, f.evalID, ExtendRequest{Seconds: 3600, IdempotencyKey: "key"}); err != nil {
			t.Fatalf("Extend after two lock timeouts: %v", err)
		}
		if len(f.ledger()) != 1 {
			t.Fatalf("ledger rows = %d, want 1", len(f.ledger()))
		}
	})
	t.Run("identical concurrent requests extend once", func(t *testing.T) {
		f := armed(t)
		before := f.deadline(f.trials[0])
		ctx := t.Context()
		errs := make([]error, 4)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.svc.Extend(ctx, f.owner, f.evalID, ExtendRequest{Seconds: 3600, IdempotencyKey: "key"})
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("request %d: %v", i, err)
			}
		}
		if got := f.deadline(f.trials[0]); !got.Equal(before.Add(3600*time.Second)) || len(f.ledger()) != 1 || len(f.deliveries()) != 1 {
			t.Fatalf("deadline %v ledger %d deliveries %d, want one move of 3600 s past %v", got, len(f.ledger()), len(f.deliveries()), before)
		}
	})
	t.Run("a stranger and an unknown eval find nothing", func(t *testing.T) {
		f := armed(t)
		before := f.state()
		req := ExtendRequest{Seconds: 3600, IdempotencyKey: "key"}
		if _, err := f.svc.Extend(t.Context(), uuid.New(), f.evalID, req); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a stranger's extend: %v, want ErrNotFound", err)
		}
		if _, err := f.svc.Extend(t.Context(), f.owner, uuid.New(), req); !errors.Is(err, ErrNotFound) {
			t.Fatalf("an unknown eval: %v, want ErrNotFound", err)
		}
		if got := f.state(); got != before {
			t.Fatalf("a refused extend wrote:\n got %s\nwant %s", got, before)
		}
	})
}

// A deadline that passes between the refusals and the writes is refused whole: the move finds the trial expired,
// the transaction rolls back, and no ledger row, move or delivery persists.
func TestEvalExtendDeadlinePassedBeforeTheWritesLiveDB(t *testing.T) {
	f := newExtendFixture(t, extendOpts{})
	f.claim(0, f.worker(extendCapable), f.base-4)
	deadline := f.deadline(f.trials[0])
	before := f.state()
	reached := false
	ctx := withExtendHooks(t.Context(), &extendHooks{afterRefusals: func(ctx context.Context, tx pgx.Tx) error {
		reached = true
		// Wait out the deadline on the database clock, as a slow request would.
		_, err := tx.Exec(ctx, `SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM ($1::timestamptz - clock_timestamp())), 0)::float8 + 0.1)`, deadline)
		return err
	}})
	_, err := f.svc.Extend(ctx, f.owner, f.evalID, ExtendRequest{Seconds: 3600, IdempotencyKey: "late"})
	if !reached {
		t.Fatal("the request was refused before its writes (the claim was over four seconds old by the time it ran), so the case is void")
	}
	wantLimit(t, wantRefusal(t, err, ReasonExtendDeadlinePassed), int64(f.base), 0)
	if got := f.state(); got != before {
		t.Fatalf("a request that lost the race persisted:\n got %s\nwant %s", got, before)
	}
}

// A Get paused after it read the trial rows still returns one coherent snapshot while an extension commits: the old
// deadlines, no extension and the base wall. A fresh Get shows the new state.
func TestEvalExtendGetSnapshotIsCoherentLiveDB(t *testing.T) {
	f := newExtendFixture(t, extendOpts{})
	f.claim(0, f.worker(extendCapable), 100)
	old := f.deadline(f.trials[0])
	committed := false
	ctx := withExtendHooks(t.Context(), &extendHooks{afterTrialViews: func(context.Context) {
		if committed {
			return
		}
		committed = true
		if _, err := f.extend(3600, "during-get"); err != nil {
			t.Errorf("extension during the paused Get: %v", err)
		}
	}})
	view, err := f.svc.Get(ctx, f.owner, f.evalID)
	if err != nil || !committed {
		t.Fatalf("paused Get = %v (hook ran: %t)", err, committed)
	}
	limit := trialView(t, view, f.trials[0]).TimeLimit
	if len(view.WallExtensions) != 0 || view.EffectiveTrialWallSeconds != int64(f.base) ||
		limit == nil || !limit.DeadlineAt.Equal(old) || limit.WallSeconds != int64(f.base) || limit.ExtensionDelivery != "" {
		t.Fatalf("paused Get is not the old snapshot: extensions %d, effective %d, time_limit %+v", len(view.WallExtensions), view.EffectiveTrialWallSeconds, limit)
	}
	fresh := f.get()
	limit = trialView(t, fresh, f.trials[0]).TimeLimit
	if len(fresh.WallExtensions) != 1 || fresh.EffectiveTrialWallSeconds != int64(f.base)+3600 ||
		limit == nil || !limit.DeadlineAt.Equal(old.Add(3600*time.Second)) || limit.WallSeconds != int64(f.base)+3600 {
		t.Fatalf("fresh Get is not the new state: extensions %d, effective %d, time_limit %+v", len(fresh.WallExtensions), fresh.EffectiveTrialWallSeconds, limit)
	}
}

// A Create replayed by its idempotency key builds the same view as Get, so a replay paused after it read the
// trial rows also returns one coherent snapshot while an extension commits (Qodo on #5164).
func TestEvalExtendCreateReplaySnapshotIsCoherentLiveDB(t *testing.T) {
	f := newExtendFixture(t, extendOpts{})
	f.claim(0, f.worker(extendCapable), 100)
	old := f.deadline(f.trials[0])
	var repo uuid.UUID
	if err := f.pool.QueryRow(t.Context(), `SELECT repo_id FROM evals WHERE id=$1`, f.evalID).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	req, err := normalize(CreateRequest{RepoID: repo, IssueIID: 9, IdempotencyKey: "extend",
		Candidates: []Candidate{{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := digestJSON(req)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE evals SET admission_summary=jsonb_build_object('request_digest',$2::text) WHERE id=$1`, f.evalID, digest)
	committed := false
	ctx := withExtendHooks(t.Context(), &extendHooks{afterTrialViews: func(context.Context) {
		if committed {
			return
		}
		committed = true
		if _, err := f.extend(3600, "during-replay"); err != nil {
			t.Errorf("extension during the paused replay: %v", err)
		}
	}})
	view, err := f.svc.Create(ctx, f.owner, req)
	if err != nil || !committed || view.ID != f.evalID {
		t.Fatalf("paused replay = %v (hook ran: %t, id %s want %s)", err, committed, view.ID, f.evalID)
	}
	limit := trialView(t, view, f.trials[0]).TimeLimit
	if len(view.WallExtensions) != 0 || view.EffectiveTrialWallSeconds != int64(f.base) ||
		limit == nil || !limit.DeadlineAt.Equal(old) || limit.WallSeconds != int64(f.base) || limit.ExtensionDelivery != "" {
		t.Fatalf("paused replay is not the old snapshot: extensions %d, effective %d, time_limit %+v", len(view.WallExtensions), view.EffectiveTrialWallSeconds, limit)
	}
}

// The delivery of an extension is derived at read time from its rows and the trials' live claims.
func TestEvalExtendDeliveryViewLiveDB(t *testing.T) {
	deliveryOf := func(t *testing.T, view View, trial uuid.UUID) string {
		t.Helper()
		limit := trialView(t, view, trial).TimeLimit
		if limit == nil {
			t.Fatalf("trial %s has no time_limit", trial)
		}
		return limit.ExtensionDelivery
	}
	wantDeliveries := func(t *testing.T, view View, want ...string) {
		t.Helper()
		got := make([]string, len(view.WallExtensions))
		for i, ext := range view.WallExtensions {
			got[i] = ext.Delivery
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("extension deliveries = %v, want %v", got, want)
		}
	}
	t.Run("pending until an acknowledgement, applied after", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{})
		f.claim(0, f.worker(extendCapable), 60)
		old := f.deadline(f.trials[0])
		view := f.mustExtend(3600, "e1")
		moved := f.deadline(f.trials[0])
		wantDeliveries(t, view, deliveryPending)
		if got := deliveryOf(t, view, f.trials[0]); got != deliveryPending {
			t.Fatalf("trial delivery = %q, want pending", got)
		}
		if n := f.ack(f.trials[0], moved, time.Time{}); n != 1 {
			t.Fatalf("ack resolved %d rows, want 1", n)
		}
		view = f.get()
		wantDeliveries(t, view, deliveryApplied)
		if got := deliveryOf(t, view, f.trials[0]); got != deliveryApplied {
			t.Fatalf("trial delivery = %q, want applied", got)
		}
		if !moved.Equal(old.Add(3600 * time.Second)) {
			t.Fatalf("deadline = %v, want %v", moved, old.Add(3600*time.Second))
		}
	})
	t.Run("a live pending row and a failed one read pending, then failed once nothing is pending", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{paired: true})
		f.claim(0, f.worker(extendCapable), 60)
		f.claim(1, f.worker(extendCapable), 60)
		oldB := f.deadline(f.trials[1])
		view := f.mustExtend(3600, "e1")
		newA, newB := f.deadline(f.trials[0]), f.deadline(f.trials[1])
		wantDeliveries(t, view, deliveryPending)

		// B refuses the extension: its delivery fails while A's is still pending.
		if n := f.ack(f.trials[1], oldB, newB); n != 1 {
			t.Fatalf("refusal resolved %d rows, want 1", n)
		}
		view = f.get()
		wantDeliveries(t, view, deliveryPending)
		if a, b := deliveryOf(t, view, f.trials[0]), deliveryOf(t, view, f.trials[1]); a != deliveryPending || b != deliveryFailed {
			t.Fatalf("trial deliveries = %q and %q, want pending and failed", a, b)
		}

		// A applies it: nothing is pending, and one delivery failed.
		if n := f.ack(f.trials[0], newA, time.Time{}); n != 1 {
			t.Fatalf("ack resolved %d rows, want 1", n)
		}
		view = f.get()
		wantDeliveries(t, view, deliveryFailed)
		if a, b := deliveryOf(t, view, f.trials[0]), deliveryOf(t, view, f.trials[1]); a != deliveryApplied || b != deliveryFailed {
			t.Fatalf("trial deliveries = %q and %q, want applied and failed", a, b)
		}
	})
	t.Run("the newest extension decides a trial and each extension keeps its own state", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{})
		f.claim(0, f.worker(extendCapable), 60)
		f.mustExtend(3600, "e1")
		d1 := f.deadline(f.trials[0])
		view := f.mustExtend(1800, "e2")
		d2 := f.deadline(f.trials[0])
		wantDeliveries(t, view, deliveryPending, deliveryPending)
		// The worker arms only the first extension's deadline.
		if n := f.ack(f.trials[0], d1, time.Time{}); n != 1 {
			t.Fatalf("ack of the first deadline resolved %d rows, want 1", n)
		}
		view = f.get()
		wantDeliveries(t, view, deliveryApplied, deliveryPending)
		if got := deliveryOf(t, view, f.trials[0]); got != deliveryPending {
			t.Fatalf("trial delivery = %q, want the newest extension's pending", got)
		}
		if n := f.ack(f.trials[0], d2, time.Time{}); n != 1 {
			t.Fatalf("ack of the second deadline resolved %d rows, want 1", n)
		}
		view = f.get()
		wantDeliveries(t, view, deliveryApplied, deliveryApplied)
		if got := deliveryOf(t, view, f.trials[0]); got != deliveryApplied {
			t.Fatalf("trial delivery = %q, want applied", got)
		}
	})
	t.Run("an extension that moved no trial is applied and the next stamp carries it", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{rounds: 2})
		view := f.mustExtend(3600, "idle")
		if len(f.deliveries()) != 0 {
			t.Fatalf("deliveries = %+v, want none", f.deliveries())
		}
		wantDeliveries(t, view, deliveryApplied)
		if view.EffectiveTrialWallSeconds != int64(f.base)+3600 {
			t.Fatalf("effective wall = %d, want %d", view.EffectiveTrialWallSeconds, int64(f.base)+3600)
		}
		f.claim(0, f.worker(extendLegacy), 10)
		if got, want := f.deadline(f.trials[0]), f.claimedAt(f.trials[0]).Add(time.Duration(f.base+3600)*time.Second); !got.Equal(want) {
			t.Fatalf("stamped deadline = %v, want %v", got, want)
		}
		view = f.get()
		limit := trialView(t, view, f.trials[0]).TimeLimit
		if limit == nil || limit.WallSeconds != int64(f.base)+3600 || limit.ExtensionDelivery != "" {
			t.Fatalf("time_limit = %+v, want the extended wall and no delivery", limit)
		}
		wantDeliveries(t, view, deliveryApplied)
	})
	t.Run("a pending delivery whose claim is no longer live is failed", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{rounds: 2})
		f.claim(0, f.worker(extendCapable), 60)
		wantDeliveries(t, f.mustExtend(3600, "e1"), deliveryPending)
		f.settle(f.trials[0], "completed", "")
		view := f.get()
		wantDeliveries(t, view, deliveryFailed)
		if got := trialView(t, view, f.trials[0]).TimeLimit; got != nil {
			t.Fatalf("a settled trial has a time_limit %+v", got)
		}
	})
	t.Run("an undelivered release is still live", func(t *testing.T) {
		f := newExtendFixture(t, extendOpts{paired: true})
		f.claim(0, f.worker(extendCapable), 60)
		released := f.claim(1, f.worker(extendLegacy), 60)
		f.release(released)
		view := f.mustExtend(3600, "e1")
		wantDeliveries(t, view, deliveryPending)
		if got := deliveryOf(t, view, f.trials[1]); got != deliveryPending {
			t.Fatalf("the released trial's delivery = %q, want pending", got)
		}
		// The reclaim never comes: the sweep fails the released trial, and nothing can acknowledge its delivery.
		f.settle(f.trials[1], "failed", "wall_exceeded")
		f.ack(f.trials[0], f.deadline(f.trials[0]), time.Time{})
		wantDeliveries(t, f.get(), deliveryFailed)
	})
}

// The time-limit warning: whole percent used, the near-limit flag at the configured threshold, and 0 turns it off.
func TestEvalExtendTimeLimitWarningLiveDB(t *testing.T) {
	f := newExtendFixture(t, extendOpts{paired: true})
	f.claim(0, f.worker(extendCapable), 3600)
	f.claim(1, f.worker(extendCapable), 6700)
	startA, startB := f.claimedAt(f.trials[0]), f.claimedAt(f.trials[1])
	limits := func(t *testing.T, view View) (a, b *TrialTimeLimit) {
		t.Helper()
		a, b = trialView(t, view, f.trials[0]).TimeLimit, trialView(t, view, f.trials[1]).TimeLimit
		if a == nil || b == nil {
			t.Fatalf("time limits = %+v and %+v, want both", a, b)
		}
		return a, b
	}

	view := f.get()
	a, b := limits(t, view)
	if !a.StartedAt.Equal(startA) || !a.DeadlineAt.Equal(startA.Add(time.Duration(f.base)*time.Second)) || a.WallSeconds != int64(f.base) ||
		a.UsedPercent != 50 || a.NearLimit {
		t.Fatalf("half-used trial limit = %+v", a)
	}
	if !b.StartedAt.Equal(startB) || b.UsedPercent != 93 || !b.NearLimit {
		t.Fatalf("93%%-used trial limit = %+v, want used 93 and near", b)
	}
	if view.NearLimitPercent != 85 {
		t.Fatalf("near_limit_percent = %d, want 85", view.NearLimitPercent)
	}

	f.svc.SetNearLimitPercent(func([]store.AppSetting) (int, error) { return 0, nil })
	view = f.get()
	if _, b = limits(t, view); b.NearLimit || b.UsedPercent != 93 || view.NearLimitPercent != 0 {
		t.Fatalf("with the warning off: trial %+v near_limit_percent %d, want used 93 and not near", b, view.NearLimitPercent)
	}
	f.svc.SetNearLimitPercent(func([]store.AppSetting) (int, error) { return 97, nil })
	if _, b = limits(t, f.get()); b.NearLimit {
		t.Fatalf("93%% used at a threshold of 97 is near: %+v", b)
	}
	f.svc.SetNearLimitPercent(func([]store.AppSetting) (int, error) { return 85, nil })

	// An extension widens the limit the used percentage is measured against.
	view = f.mustExtend(3600, "more")
	a, b = limits(t, view)
	if a.UsedPercent != 33 || b.UsedPercent != 62 || a.NearLimit || b.NearLimit || b.WallSeconds != int64(f.base)+3600 {
		t.Fatalf("after the extension: %+v and %+v, want used 33 and 62, neither near", a, b)
	}
}

// The eval view reads the near-limit percentage from its own transaction's settings rows. A view already holds a
// pooled connection, and the settings cache reloads on the pool at expiry, so a view that went through the cache
// would wait for a second connection while holding the first: with every connection held that way the whole pool
// stalls (#1626). A pool of one connection and a cache with nothing loaded make that wait certain, so each read
// below returns the view inside its deadline only if it takes no second connection.
func TestEvalExtendViewTakesNoSecondPoolConnectionLiveDB(t *testing.T) {
	f := newExtendFixture(t, extendOpts{maxConns: 1})
	f.claim(0, f.worker(extendCapable), 60)
	// The production wiring (handler.New): the settings cache over the pool, its resolver over rows. A zero TTL
	// leaves the cache with nothing fresh, so any cached read has to reload.
	cache := settings.New(store.New(f.pool), 0)
	f.svc.SetNearLimitPercent(cache.HealthNearTimeoutPctFromRows)

	var prior pgtype.Text
	if err := f.pool.QueryRow(t.Context(), `SELECT value FROM app_settings WHERE key=$1`, settings.KeyHealthNearTimeoutPct).Scan(&prior); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if prior.Valid {
			_, _ = f.pool.Exec(ctx, `UPDATE app_settings SET value=$2 WHERE key=$1`, settings.KeyHealthNearTimeoutPct, prior.String)
			return
		}
		_, _ = f.pool.Exec(ctx, `DELETE FROM app_settings WHERE key=$1`, settings.KeyHealthNearTimeoutPct)
	})
	setPct := func(pct string) {
		f.exec(`INSERT INTO app_settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
			settings.KeyHealthNearTimeoutPct, pct)
	}
	within := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		return ctx
	}

	t.Run("Get", func(t *testing.T) {
		for _, tc := range []struct {
			stored string
			want   int
		}{{"70", 70}, {"0", 0}, {"90", 90}} {
			setPct(tc.stored)
			view, err := f.svc.Get(within(t), f.owner, f.evalID)
			if err != nil || view.NearLimitPercent != tc.want {
				t.Fatalf("Get with %q stored = near_limit_percent %d, %v; want %d (the live setting, read on the view's own connection)", tc.stored, view.NearLimitPercent, err, tc.want)
			}
		}
	})
	t.Run("Report", func(t *testing.T) {
		setPct("70")
		report, err := f.svc.Report(within(t), f.owner, f.evalID)
		if err != nil || report.NearLimitPercent != 70 {
			t.Fatalf("Report = near_limit_percent %d, %v; want 70", report.NearLimitPercent, err)
		}
	})
	t.Run("Extend and the view it returns", func(t *testing.T) {
		setPct("70")
		view, err := f.svc.Extend(within(t), f.owner, f.evalID, ExtendRequest{Seconds: 3600, IdempotencyKey: "pool"})
		if err != nil || view.NearLimitPercent != 70 || len(view.WallExtensions) != 1 {
			t.Fatalf("Extend = near_limit_percent %d, %d extensions, %v; want 70 and one", view.NearLimitPercent, len(view.WallExtensions), err)
		}
	})
}
