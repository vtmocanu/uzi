//go:build brokermemevidence

package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/memevidence"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Broker memory evidence, handler level (issue #4910, D5). The broker-level series is
// api/internal/pushbroker/memory_evidence_test.go; this file measures the same broker behind the
// real worker routes, and runs through scripts/broker-mem-evidence.sh like it: built only with the
// brokermemevidence tag, a no-op unless UZI_BROKER_MEM_EVIDENCE=1, and one memory-limited container
// per case with the harness's observer as PID 1 and the case as its child.
//
// Cases (ids are stable; the driver selects them by regular expression):
//
//	hmix-live4-<fixture>   four live uploads at once through WorkerRunPublish: one is admitted and
//	                       published, three are answered busy (candidate); all four publish (base,
//	                       which has no live upload slot).
//	hmix-full-<fixture>    the full path: one live publish of a terminal-status run with a settling
//	                       retention record (so the detached settle runs), two held publications and
//	                       two terminal preservations, all at once, through the real router, the real
//	                       handlers, a production-wired workersvc, the real broker and Postgres.
//	hterm-esc-<fixture>    one terminal-preservation body of the largest valid size whose pack string
//	                       carries JSON escapes, so the decoder takes its unquote path, through the
//	                       real route into the real broker.
//	hterm-plain-<fixture>  the same route and pack with a plain (unescaped) body: the control.
//
// What is real and what is not. The router, the middleware chain, the handlers, workersvc (built the
// way cmd/server builds it: workersvc.New, the transaction beginner, the retention lock pool, its
// default broker seams), the store and the broker all are. Postgres runs in its own container
// outside the measured cgroup. The forge's own API (issue and merge request state, read by the
// terminal lifetime classification) is a fake, the SSRF allowlist admits any host (the fixture
// origin is 127.0.0.1), and the git transport goes to the host's http-backend fixture origin over
// TLS: the service refuses a clone URL that is not https, so the container trusts the run's CA and
// the repository's web_url is the origin's https listener. The worker is not in the cgroup either: each request streams its pack from the origin
// straight into the request body (Env.PackStream), so the process holds none of the client's copy.
//
// The file names nothing the base tree (6e8d7ab5d) lacks: the candidate-only live upload slot is
// reached by reflection, and which tree it is running on decides what the live-only case expects.

func TestBrokerMemEvidence(t *testing.T) {
	memevidence.HarnessWith(t, bmevCases(t), memevidence.Hooks{Migrate: store.Migrate})
}

const (
	bmevLive = "live"
	bmevHeld = "held"
	bmevTerm = "terminal"

	// bmevTarget is the size of the escaped terminal body, short of terminalMaxBodyBytes by this much
	// so the body is valid whatever the framing adds.
	bmevTargetMargin = 4096
)

func bmevCases(t *testing.T) []memevidence.Case {
	var cs []memevidence.Case
	pack := memevidence.PackNearCap
	for _, f := range []struct {
		fixture string
		smoke   bool
	}{{"O64", true}, {"D50x32", false}} {
		b := &bmevCase{t: t, fixture: f.fixture}
		spec := memevidence.CaseSpec{
			ID: "hmix-live4-" + f.fixture, Group: "hmix", Path: "mix", Requests: 4, RequireAllActive: true, Postgres: true, TLSOrigin: true, Smoke: f.smoke,
			Fixtures: []memevidence.FixtureUse{{Fixture: f.fixture, Pack: pack}},
			Note:     "four live uploads of a near-cap pack through WorkerRunPublish; candidate expects 1 published + 3 busy, base 4 published",
		}
		cs = append(cs, memevidence.Case{Spec: spec, Setup: b.setupLive4, Run: b.runLive4, Teardown: b.teardown})

		b = &bmevCase{t: t, fixture: f.fixture}
		spec = memevidence.CaseSpec{
			ID: "hmix-full-" + f.fixture, Group: "hmix", Path: "mix", Requests: 5, RequireAllActive: true, Postgres: true, TLSOrigin: true, Smoke: f.smoke,
			Fixtures: []memevidence.FixtureUse{{Fixture: f.fixture, Pack: pack}},
			Note:     "1 live (terminal-status run, settling retention record) + 2 held + 2 terminal, real router, handlers, workersvc, broker, Postgres",
		}
		cs = append(cs, memevidence.Case{Spec: spec, Setup: b.setupFull, Run: b.runFull, Teardown: b.teardown})
	}
	// The terminal body at its largest valid size, escaped and plain, on the small fixture and on the
	// worst broker fixture (a delta chain of depth 50 at 32 MiB), where the broker's own transient is
	// the largest.
	for _, fixture := range []string{"O64", "D50x32"} {
		for _, escapes := range []bool{true, false} {
			b := &bmevCase{t: t, fixture: fixture, escapes: escapes}
			id, note := "hterm-plain-"+fixture, "a plain terminal body of the same pack and route: the control for the escaped body"
			if escapes {
				id, note = "hterm-esc-"+fixture, "a terminal body of the largest valid size whose pack string is JSON-escaped (\\u00XX), into the real broker"
			}
			cs = append(cs, memevidence.Case{
				Spec: memevidence.CaseSpec{
					ID: id, Group: "hterm", Path: bmevTerm, Requests: 1, RequireAllActive: true, Smoke: fixture == "O64" && escapes,
					Fixtures: []memevidence.FixtureUse{{Fixture: fixture, Pack: pack}}, Note: note,
				},
				Setup: b.setupTermBody, Run: b.runTermBody, Teardown: b.teardown,
			})
		}
	}
	return cs
}

// ---------------------------------------------------------------------------------------------
// The environment

// bmevCase is one case's state: what Setup builds before the idle baseline and Run uses.
type bmevCase struct {
	t       *testing.T
	fixture string
	escapes bool

	ctx      context.Context
	pool     *pgxpool.Pool
	box      *secretbox.Box
	svc      *workersvc.Service
	srv      *httptest.Server
	client   *http.Client
	user     uuid.UUID
	repo     uuid.UUID
	nextIID  int64
	slotted  bool // the tree has the live upload slot (the candidate)
	manifest *memevidence.Manifest

	// The terminal-body cases.
	dbl      *bmevTerminalDouble
	wantSHA  string
	wantSize int64
}

// bmevForges is the forge seam of the service, faked where the service talks to a forge API other
// than git: the issue and merge request reads of the terminal lifetime classification
// (workersvc.TerminalLifetimeForges). Every issue and merge request is open, so nothing is proven
// closed and the work is preserved.
type bmevForges struct{}

func (bmevForges) ForgeForConnection(string, string, []byte) (forge.Forge, error) {
	return nil, errors.New("the evidence forge fake serves the lifetime reads only")
}

func (bmevForges) IssueTrackerForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.IssueTracker, error) {
	return bmevIssueTracker{}, nil
}

func (bmevForges) CodeHostForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.CodeHost, error) {
	return bmevCodeHost{}, nil
}

type bmevIssueTracker struct{ forge.IssueTracker }

func (bmevIssueTracker) GetIssue(context.Context, int64, int64) (forge.Issue, error) {
	return forge.Issue{State: "opened"}, nil
}

type bmevCodeHost struct{ forge.CodeHost }

func (bmevCodeHost) GetMergeRequestSummary(context.Context, int64, int64) (forge.MergeRequestSummary, error) {
	return forge.MergeRequestSummary{State: forge.MRStateOpened}, nil
}

func (b *bmevCase) exec(sql string, args ...any) error {
	if _, err := b.pool.Exec(b.ctx, sql, args...); err != nil {
		return fmt.Errorf("exec %q: %w", sql, err)
	}
	return nil
}

// open connects to the case's database (already migrated: the driver copied a migrated template),
// builds the service the way cmd/server does, mounts the real router on a real listener, and seeds
// the owner, the forge connection (pointing at the host origin) and the repository.
func (b *bmevCase) open(env *memevidence.Env) error {
	b.ctx = context.Background()
	dsn := env.DatabaseURL()
	if dsn == "" {
		return errors.New("no database URL: the case needs CaseSpec.Postgres")
	}
	var err error
	if b.manifest, err = env.Manifest(b.fixture); err != nil {
		return err
	}
	if b.pool, err = store.OpenPool(b.ctx, dsn); err != nil {
		return fmt.Errorf("open pool: %w", err)
	}
	b.box = newHandlerTestBox(b.t)
	q := store.New(b.pool)
	b.svc = workersvc.New(q, b.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), WorkerHeartbeatStale: time.Minute, WorkerHeartbeatInterval: 10 * time.Second,
		WorkerAffinityCeiling: 2 * time.Hour, RunTimeout: time.Hour, HeldPublication: true,
	})
	b.svc.SetTxBeginner(b.pool)
	b.svc.SetRetentionLockPool(b.pool)
	b.svc.SetForges(bmevForges{})
	b.svc.SetForgeBaseURLAllowed(func(string) bool { return true })
	b.slotted = bmevHasLiveSlot(b.svc)
	if b.slotted {
		// A request that finds the slot taken is answered busy at once, whatever the admitted publish
		// takes: with the production wait (3 s) a request that arrived while a quick publish was
		// finishing would be admitted behind it, and "one admitted, three busy" would depend on timing.
		bmevSetLiveSlotWait(b.svc, 0)
	}
	h := &Handler{pool: b.pool, q: q, box: b.box, wsvc: b.svc, settings: settings.New(q, time.Minute),
		cfg: config.Config{JWTSecret: cliTestSecret, AuthTokenTTL: time.Hour, RunTimeout: time.Hour, WorkerHeartbeatStale: time.Minute}}
	lim := mw.NewLimiter(100000, time.Minute, nil)
	b.srv = httptest.NewServer(h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim))
	b.client = &http.Client{Timeout: 10 * time.Minute, Transport: &http.Transport{DisableKeepAlives: true}}

	// The production service derives an https clone URL (web_url + ".git") and refuses any other, so
	// the repository is on the origin's https listener, whose certificate the container trusts
	// through the run's CA (CaseSpec.TLSOrigin).
	tlsOrigin := env.TLSOrigin()
	if tlsOrigin == "" {
		return errors.New("no https origin: the case needs CaseSpec.TLSOrigin")
	}
	b.user, b.repo, b.nextIID = uuid.New(), uuid.New(), 100
	conn := uuid.New()
	sealed, err := b.box.Seal([]byte("bme-bot-fixture"))
	if err != nil {
		return err
	}
	if err := b.exec(`INSERT INTO users (id,email,password_hash,vault_mode) VALUES ($1,$2,'x','unprotected')`,
		b.user, fmt.Sprintf("bme-%s@e2e", b.user)); err != nil {
		return err
	}
	if err := b.exec(`INSERT INTO forge_connections (id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
 VALUES ($1,$2,'github',$3,'bot',1,$4)`, conn, b.user, tlsOrigin, sealed); err != nil {
		return err
	}
	// The clone URL the service derives is web_url + ".git": the fixture repository on the origin.
	return b.exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
 VALUES ($1,$2,7,$3,$4,$5,true)`, b.repo, conn, "g/"+b.fixture, tlsOrigin+"/"+strings.TrimSuffix(b.manifest.Repo, ".git"), b.manifest.DefaultBranch)
}

// bmevActor is one seeded worker with the run it acts on.
type bmevActor struct {
	kind   string
	worker uuid.UUID
	token  string
	run    uuid.UUID
	iid    int64
}

func (b *bmevCase) seedWorker(caps []string) (uuid.UUID, string, error) {
	id := uuid.New()
	tok, hash, err := jointoken.Generate()
	if err != nil {
		return uuid.Nil, "", err
	}
	if caps == nil {
		caps = []string{}
	}
	err = b.exec(`INSERT INTO workers (id,user_id,name,token_hash,status,last_heartbeat_at,protocol_capabilities)
 VALUES ($1,$2,$3,$4,'online',now(),$5)`, id, b.user, "bme-"+id.String(), hash, caps)
	return id, tok, err
}

func (b *bmevCase) seedRun(status string, worker uuid.UUID) (uuid.UUID, int64, error) {
	id := uuid.New()
	b.nextIID++
	iid := b.nextIID
	return id, iid, b.exec(`INSERT INTO runs (id,user_id,repo_id,issue_iid,issue_title,issue_description,kind,status,worker_id,claim_generation)
 VALUES ($1,$2,$3,$4,'t','d','issue',$5,$6,1)`, id, b.user, b.repo, iid, status, worker)
}

// seedLive seeds a worker with a running run (a live checkpoint publish of an ordinary run).
func (b *bmevCase) seedLive() (bmevActor, error) {
	w, tok, err := b.seedWorker(nil)
	if err != nil {
		return bmevActor{}, err
	}
	run, iid, err := b.seedRun("running", w)
	return bmevActor{kind: bmevLive, worker: w, token: tok, run: run, iid: iid}, err
}

// seedLiveTerminal seeds a COMPLETED run that still names its worker, with a persisted checkpoint tip
// and a settling retention record at that tip and no open custody hold: the shape whose late live
// publish moves the record's tip and owes the detached settle (checkpoint_retention.go,
// trackPublishedCheckpoint and dispatchSettle).
func (b *bmevCase) seedLiveTerminal() (bmevActor, error) {
	w, tok, err := b.seedWorker(nil)
	if err != nil {
		return bmevActor{}, err
	}
	const oldTip = "1111111111111111111111111111111111111111"
	run, iid, err := b.seedRun("running", w)
	if err != nil {
		return bmevActor{}, err
	}
	branch := fmt.Sprintf("agent/issue-%d", iid)
	if err := b.exec(`UPDATE runs SET status='completed', checkpoint_tip=$2, checkpoint_tip_at=now() WHERE id=$1`, run, oldTip); err != nil {
		return bmevActor{}, err
	}
	// The terminal transition's own trigger records the run (settling, as no hold is open); insert
	// the record only when it did not, and require the settling record at the old tip either way.
	if err := b.exec(`INSERT INTO checkpoint_retentions (run_id,user_id,repo_id,branch,ref,tip,state)
 VALUES ($1,$2,$3,$4,$5,$6,'settling') ON CONFLICT (run_id) DO NOTHING`, run, b.user, b.repo, branch, "refs/uzi-checkpoints/"+branch, oldTip); err != nil {
		return bmevActor{}, err
	}
	var state, tip string
	if err := b.pool.QueryRow(b.ctx, `SELECT state, tip FROM checkpoint_retentions WHERE run_id=$1`, run).Scan(&state, &tip); err != nil {
		return bmevActor{}, fmt.Errorf("read the seeded retention record: %w", err)
	}
	if state != "settling" || tip != oldTip {
		return bmevActor{}, fmt.Errorf("the seeded retention record is %s at %s, want settling at %s", state, tip, oldTip)
	}
	return bmevActor{kind: bmevLive, worker: w, token: tok, run: run, iid: iid}, nil
}

// seedHeld seeds a FAILED run with an open inventory-guarded custody hold at generation 1 and its
// worker, which reports the held-publication capability.
func (b *bmevCase) seedHeld() (bmevActor, error) {
	w, tok, err := b.seedWorker([]string{capability.RecoveryHeldPublicationV1})
	if err != nil {
		return bmevActor{}, err
	}
	run, iid, err := b.seedRun("running", w)
	if err != nil {
		return bmevActor{}, err
	}
	if err := b.exec(`INSERT INTO recovery_custody_holds
		(id,user_id,repo_id,run_id,generation,state,original_worker_id,original_worker_identity,live_worker_id,live_run_id,inventory_guarded)
		VALUES ($1,$2,$3,$4,1,'open',$5,'bme-held-ident',$5,$4,true)`, uuid.New(), b.user, b.repo, run, w); err != nil {
		return bmevActor{}, err
	}
	err = b.exec(`UPDATE runs SET status='failed', fail_origin='agent_failure', claim_generation=1 WHERE id=$1`, run)
	return bmevActor{kind: bmevHeld, worker: w, token: tok, run: run, iid: iid}, err
}

// seedTerminal seeds the worker's own RUNNING run at claim generation 1 (the current-flight
// authority of terminal preservation) and its worker, which reports the terminal capability.
func (b *bmevCase) seedTerminal() (bmevActor, error) {
	w, tok, err := b.seedWorker([]string{capability.RecoveryTerminalPreservationV1})
	if err != nil {
		return bmevActor{}, err
	}
	run, iid, err := b.seedRun("running", w)
	return bmevActor{kind: bmevTerm, worker: w, token: tok, run: run, iid: iid}, err
}

func (b *bmevCase) teardown(*memevidence.Env) error {
	if b.srv != nil {
		b.srv.Close()
	}
	if b.client != nil {
		b.client.CloseIdleConnections()
	}
	if b.pool != nil {
		b.pool.Close()
	}
	return nil
}

// bmevHasLiveSlot reports whether the service has the live upload slot, which the base lacks.
func bmevHasLiveSlot(svc *workersvc.Service) bool {
	return reflect.ValueOf(svc).MethodByName("AcquireLivePublishSlot").IsValid()
}

func bmevSetLiveSlotWait(svc *workersvc.Service, d time.Duration) {
	if m := reflect.ValueOf(svc).MethodByName("SetLivePublishSlotWait"); m.IsValid() {
		m.Call([]reflect.Value{reflect.ValueOf(d)})
	}
}

// ---------------------------------------------------------------------------------------------
// Requests

// bmevOutcome is what one request got back.
type bmevOutcome struct {
	status int
	body   map[string]any
	raw    string
}

func (o bmevOutcome) str(k string) string { s, _ := o.body[k].(string); return s }

// bmevGate stalls a request body once it has sent after bytes, until the channel is closed (or the
// stall times out): a worker on a slow uplink whose upload is still in flight when the admitted
// request's publish runs.
type bmevGate struct {
	io.ReadCloser
	after int64
	read  int64
	gate  <-chan struct{}
	done  bool
}

func (g *bmevGate) Read(p []byte) (int, error) {
	if !g.done && g.read >= g.after {
		select {
		case <-g.gate:
			g.done = true
		case <-time.After(2 * time.Minute):
			return 0, errors.New("the stalled upload was never released")
		}
	}
	if !g.done && int64(len(p)) > g.after-g.read {
		p = p[:g.after-g.read]
	}
	n, err := g.ReadCloser.Read(p)
	g.read += int64(n)
	return n, err
}

// post sends one worker request and reads the (small) answer.
func (b *bmevCase) post(path, token string, header map[string]string, body io.Reader, length int64) (int, []byte, error) {
	req, err := http.NewRequestWithContext(b.ctx, http.MethodPost, b.srv.URL+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.ContentLength = length
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// send runs one actor's request with the near-cap worker pack streamed from the origin. stall, when
// set, stalls the body after stallAfter bytes until it is closed.
func (b *bmevCase) send(env *memevidence.Env, a bmevActor, stall <-chan struct{}) (bmevOutcome, error) {
	var out bmevOutcome
	var (
		path   string
		header = map[string]string{}
		body   io.ReadCloser
		length int64
		err    error
	)
	switch a.kind {
	case bmevLive, bmevHeld:
		var info memevidence.PackInfo
		body, info, err = env.PackStream(b.fixture, memevidence.PackNearCap)
		if err != nil {
			return out, err
		}
		length = info.Bytes
		header["Content-Type"] = "application/octet-stream"
		if a.kind == bmevLive {
			path = fmt.Sprintf("/api/worker/runs/%s/publish?claim_generation=1", a.run)
			header["X-Uzi-Checkpoint-Tip"] = info.Tip
		} else {
			path = fmt.Sprintf("/api/worker/runs/%s/held-publication", a.run)
			header["X-Uzi-Held-Tip"], header["X-Uzi-Held-Generation"] = info.Tip, "1"
			header["X-Uzi-Held-Coverage"] = strings.Repeat("a", 64)
		}
	case bmevTerm:
		var tb *bmevTermBody
		if tb, _, err = bmevNewTermBody(env, b.fixture, a.run, a.worker, 0); err != nil {
			return out, err
		}
		body, length = tb, tb.length
		path = fmt.Sprintf("/api/worker/runs/%s/terminal-preservation", a.run)
		header["Content-Type"] = "application/json"
	default:
		return out, fmt.Errorf("unknown request kind %q", a.kind)
	}
	if stall != nil {
		body = &bmevGate{ReadCloser: body, after: 1 << 20, gate: stall}
	}
	status, raw, err := b.post(path, a.token, header, body, length)
	out.status, out.raw = status, strings.TrimSpace(string(raw))
	_ = json.Unmarshal(raw, &out.body)
	return out, err
}

// ---------------------------------------------------------------------------------------------
// Live-only overlap

func (b *bmevCase) setupLive4(env *memevidence.Env) error { return b.open(env) }

// runLive4 sends four live publishes at once, each from its own worker for its own run, so any of
// them can be the admitted one. On the candidate the first is sent a moment ahead and the other
// three are slow uploaders (stalled after their first MiB until the first has been answered), so
// they are still in flight while the admitted publish runs: the busy answers are then drains of
// uploads that are still arriving. On the base, which has no slot, the four go at once at full
// speed.
func (b *bmevCase) runLive4(env *memevidence.Env) error {
	actors := make([]bmevActor, 4)
	for i := range actors {
		a, err := b.seedLive()
		if err != nil {
			return err
		}
		actors[i] = a
	}
	outs := make([]bmevOutcome, len(actors))
	errs := make([]error, len(actors))
	leaderDone := make(chan struct{})
	var wg sync.WaitGroup
	start := func(i int, stall <-chan struct{}) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = env.Request(fmt.Sprintf("req/live-%d", i), func() error {
				var err error
				outs[i], err = b.send(env, actors[i], stall)
				if i == 0 {
					close(leaderDone)
				}
				return err
			})
		}()
	}
	if b.slotted {
		start(0, nil)
		time.Sleep(400 * time.Millisecond)
		for i := 1; i < len(actors); i++ {
			start(i, leaderDone)
		}
	} else {
		for i := range actors {
			start(i, nil)
		}
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	admitted, busy := 0, 0
	for i, o := range outs {
		switch {
		case o.status == http.StatusOK && o.body["published"] == true:
			admitted++
		case o.status == http.StatusOK && o.body["published"] == false && o.str("skipped") == "busy":
			busy++
		default:
			return fmt.Errorf("live request %d: HTTP %d %s", i, o.status, o.raw)
		}
	}
	wantAdmitted, wantBusy := 1, 3
	if !b.slotted {
		wantAdmitted, wantBusy = 4, 0
	}
	env.Note("live_slot_in_tree", b.slotted)
	env.Note("live_admitted", admitted)
	env.Note("live_busy", busy)
	if admitted != wantAdmitted || busy != wantBusy {
		return fmt.Errorf("live requests: %d admitted and %d busy, want %d and %d", admitted, busy, wantAdmitted, wantBusy)
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// The full path

func (b *bmevCase) setupFull(env *memevidence.Env) error { return b.open(env) }

// runFull fires one live publish (of a terminal-status run with a settling record), two held
// publications and two terminal preservations at once and checks that each one succeeded, then waits
// for the detached settle the live publish owes.
func (b *bmevCase) runFull(env *memevidence.Env) error {
	var actors []bmevActor
	live, err := b.seedLiveTerminal()
	if err != nil {
		return err
	}
	actors = append(actors, live)
	for _, seed := range []func() (bmevActor, error){b.seedHeld, b.seedHeld, b.seedTerminal, b.seedTerminal} {
		a, err := seed()
		if err != nil {
			return err
		}
		actors = append(actors, a)
	}
	outs := make([]bmevOutcome, len(actors))
	errs := make([]error, len(actors))
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i, a := range actors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			errs[i] = env.Request(fmt.Sprintf("req/%s-%d", a.kind, i), func() error {
				var err error
				outs[i], err = b.send(env, a, nil)
				return err
			})
		}()
	}
	close(gate)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for i, o := range outs {
		ok := o.status == http.StatusOK
		switch actors[i].kind {
		case bmevLive:
			ok = ok && o.body["published"] == true
		case bmevHeld:
			ok = ok && o.str("state") == "created"
		case bmevTerm:
			ok = ok && o.str("state") == "published"
		}
		if !ok {
			return fmt.Errorf("%s request %d (run %s): HTTP %d %s", actors[i].kind, i, actors[i].run, o.status, o.raw)
		}
		env.Note(fmt.Sprintf("outcome_%d_%s", i, actors[i].kind), fmt.Sprintf("HTTP %d %s", o.status, o.raw))
	}
	return b.waitSettled(env, live)
}

// waitSettled waits for the detached settle of the live run's retention record: the record goes
// from settling to deleted once the settle has deleted the checkpoint ref on the origin.
func (b *bmevCase) waitSettled(env *memevidence.Env, live bmevActor) error {
	start := time.Now()
	return env.Call("settle.wait", func() error {
		var state string
		for time.Since(start) < 90*time.Second {
			if err := b.pool.QueryRow(b.ctx, `SELECT state FROM checkpoint_retentions WHERE run_id=$1`, live.run).Scan(&state); err != nil {
				return fmt.Errorf("read the retention record: %w", err)
			}
			if state == "deleted" {
				env.Note("settle_state", state)
				env.Note("settle_observed_after_ms", float64(time.Since(start))/1e6)
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		return fmt.Errorf("the detached settle did not run: the retention record is still %q after 90 s", state)
	})
}

// ---------------------------------------------------------------------------------------------
// The terminal body at the largest valid size

// bmevTermBody is a terminal-preservation request body streamed from the origin: the JSON envelope,
// then the pack as base64 text whose first escaped characters are written as \u00XX escapes, sized
// to the largest valid body. It holds none of the pack: the pack is read from the origin as the
// request body is read.
type bmevTermBody struct {
	io.Reader
	closer  io.Closer
	length  int64
	escaped int64        // characters of the pack text written as \u00XX
	sent    atomic.Int64 // bytes the transport has read from the body
}

func (t *bmevTermBody) Read(p []byte) (int, error) {
	n, err := t.Reader.Read(p)
	t.sent.Add(int64(n))
	return n, err
}

func (t *bmevTermBody) Close() error { return t.closer.Close() }

// bmevNewTermBody builds the body for run and worker. escapeChars > 0 escapes exactly that many
// leading characters of the pack's base64 text; -1 escapes as many as fit under the body cap
// (terminalMaxBodyBytes less a margin), which is the largest valid body; 0 writes a plain body.
func bmevNewTermBody(env *memevidence.Env, fixture string, run, worker uuid.UUID, escapeChars int64) (*bmevTermBody, memevidence.PackInfo, error) {
	rc, info, err := env.PackStream(fixture, memevidence.PackNearCap)
	if err != nil {
		return nil, info, err
	}
	manifest, err := json.Marshal(apitypes.TerminalManifest{
		RunID: run.String(), Generation: 1, WorkerID: worker.String(),
		Roots: []apitypes.TerminalManifestRoot{}, Abandoned: []apitypes.TerminalManifestAbandoned{},
	})
	if err != nil {
		_ = rc.Close()
		return nil, info, err
	}
	prefix := fmt.Sprintf(`{"generation":1,"tip":%q,"disposition":"preserve","manifest":%s,"pack":"`, info.Tip, manifest)
	const suffix = `"}`
	b64 := int64(base64.StdEncoding.EncodedLen(int(info.Bytes)))
	n := escapeChars
	if n < 0 {
		n = (terminalMaxBodyBytes - bmevTargetMargin - int64(len(prefix)) - int64(len(suffix)) - b64) / 5
	}
	n = max(0, min(n, b64))
	pr, pw := io.Pipe()
	body := &bmevTermBody{
		Reader: pr, length: int64(len(prefix)) + int64(len(suffix)) + b64 + 5*n, escaped: n,
		closer: closerFunc(func() error { _ = pr.Close(); return rc.Close() }),
	}
	go func() {
		w := &bmevEscaper{w: pw, escape: n}
		_, err := io.WriteString(pw, prefix)
		if err == nil {
			enc := base64.NewEncoder(base64.StdEncoding, w)
			if _, err = io.Copy(enc, rc); err == nil {
				err = enc.Close()
			}
		}
		if err == nil {
			_, err = io.WriteString(pw, suffix)
		}
		_ = pw.CloseWithError(err)
	}()
	return body, info, nil
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// bmevEscaper writes the base64 text through, writing its first escape characters as \u00XX.
type bmevEscaper struct {
	w      io.Writer
	escape int64
	seen   int64
	buf    []byte
}

func (e *bmevEscaper) Write(p []byte) (int, error) {
	e.buf = e.buf[:0]
	const hexdigits = "0123456789abcdef"
	for _, c := range p {
		if e.seen < e.escape {
			e.buf = append(e.buf, '\\', 'u', '0', '0', hexdigits[c>>4], hexdigits[c&15])
		} else {
			e.buf = append(e.buf, c)
		}
		e.seen++
	}
	if _, err := e.w.Write(e.buf); err != nil {
		return 0, err
	}
	return len(p), nil
}

// bmevTerminalDouble stands in for the service of the terminal route in the body cases: it hands
// out the real upload slots (a real *workersvc.Service's pool, which is the route's own), checks the
// decoded request against what the worker sent, and passes the decoded pack to the real broker,
// which is what the real service does after its database work.
type bmevTerminalDouble struct {
	slots *workersvc.Service
	env   *memevidence.Env
	m     *memevidence.Manifest

	wantSHA string
	wantLen int64

	mu      sync.Mutex
	reached bool // the request reached the broker
	packOK  bool // the decoded pack is byte-identical to the one the worker sent
	applied bool // the broker applied the create
	got     int
}

func (d *bmevTerminalDouble) AcquireHeldPublishSlot(w uuid.UUID) (func(), bool) {
	return d.slots.AcquireHeldPublishSlot(w)
}

func (d *bmevTerminalDouble) TerminalPreservationGate(context.Context, store.Worker, uuid.UUID) error {
	return nil
}

func (d *bmevTerminalDouble) PublishTerminal(ctx context.Context, _ store.Worker, runID uuid.UUID, req workersvc.TerminalPublishRequest) (workersvc.TerminalPublishResult, error) {
	sum := sha256.Sum256(req.Pack)
	d.mu.Lock()
	d.got = len(req.Pack)
	d.packOK = int64(len(req.Pack)) == d.wantLen && hex.EncodeToString(sum[:]) == d.wantSHA
	ok := d.packOK
	d.mu.Unlock()
	if !ok {
		return workersvc.TerminalPublishResult{}, fmt.Errorf("the decoded pack (%d bytes) is not the pack the worker sent (%d bytes)", len(req.Pack), d.wantLen)
	}
	u := d.env.Unique()
	opts := pushbroker.TerminalPackOptions{
		CloneURL: d.env.CloneURL(d.m), RunID: runID,
		WorkBranch: "agent/" + u, CheckpointKey: u, DefaultBranch: d.m.DefaultBranch, Tip: req.Tip, Pack: req.Pack,
	}
	var out pushbroker.TerminalOutcome
	err := d.env.Call("terminal.broker", func() error {
		p, err := pushbroker.PrepareTerminalPack(ctx, opts)
		if err != nil {
			return fmt.Errorf("prepare terminal: %w", err)
		}
		defer bmevClosePrepared(p)
		d.mu.Lock()
		d.reached = true
		d.mu.Unlock()
		if out, err = pushbroker.SendTerminalCreate(ctx, p); err != nil {
			return fmt.Errorf("send terminal create: %w", err)
		}
		return nil
	})
	if err != nil {
		return workersvc.TerminalPublishResult{}, err
	}
	d.mu.Lock()
	d.applied = out == pushbroker.TerminalApplied
	d.mu.Unlock()
	return workersvc.TerminalPublishResult{
		PreservationID: uuid.New(), ContributionID: uuid.New(), Ref: pushbroker.TerminalRef(runID), Tip: req.Tip,
		State: "published", PreservationState: "live", Disposition: "preserved",
	}, nil
}

// bmevClosePrepared releases the scratch request a prepared pack owns, when its type has a Close
// (the disk-scratch candidate). The in-memory base has none, and this is then a no-op.
func bmevClosePrepared(p any) {
	if c, ok := p.(interface{ Close() }); ok {
		c.Close()
	}
}

// setupTermBody builds the route with the double behind it and hashes the pack the worker will send.
func (b *bmevCase) setupTermBody(env *memevidence.Env) error {
	b.ctx = context.Background()
	var err error
	if b.manifest, err = env.Manifest(b.fixture); err != nil {
		return err
	}
	b.client = &http.Client{Timeout: 10 * time.Minute, Transport: &http.Transport{DisableKeepAlives: true}}
	rc, info, err := env.PackStream(b.fixture, memevidence.PackNearCap)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(h, rc)
	_ = rc.Close()
	if err != nil {
		return err
	}
	b.wantSHA, b.wantSize = hex.EncodeToString(h.Sum(nil)), info.Bytes
	b.dbl = &bmevTerminalDouble{slots: workersvc.New(nil, nil, workersvc.Params{}), env: env, m: b.manifest, wantSHA: b.wantSHA, wantLen: b.wantSize}
	hnd := &Handler{terminalSvc: b.dbl}
	wkr := store.Worker{ID: uuid.New(), UserID: uuid.New()}
	r := chi.NewRouter()
	r.With(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(mw.ContextWithWorker(req.Context(), wkr)))
		})
	}).Post("/api/worker/runs/{id}/terminal-preservation", hnd.WorkerRunTerminalPreservation)
	b.srv = httptest.NewServer(r)
	return nil
}

// runTermBody sends the body and checks the escape path was taken (the body carries the escapes, and
// the decoder returned the original pack byte for byte) and that the request reached the broker.
func (b *bmevCase) runTermBody(env *memevidence.Env) error {
	run, worker := uuid.New(), uuid.New()
	escapeChars := int64(0)
	if b.escapes {
		escapeChars = -1
	}
	var out bmevOutcome
	var sent, plainBytes int64
	err := env.Request("req/terminal-body", func() error {
		tb, info, err := bmevNewTermBody(env, b.fixture, run, worker, escapeChars)
		if err != nil {
			return err
		}
		defer func() { sent = tb.sent.Load() }()
		if b.escapes && tb.escaped == 0 {
			return errors.New("the body carries no escapes")
		}
		if tb.length > terminalMaxBodyBytes {
			return fmt.Errorf("the body (%d bytes) is over terminalMaxBodyBytes (%d)", tb.length, terminalMaxBodyBytes)
		}
		plainBytes = tb.length - 5*tb.escaped
		env.Note("body_bytes", tb.length)
		env.Note("body_cap_bytes", terminalMaxBodyBytes)
		env.Note("body_escaped_chars", tb.escaped)
		env.Note("body_escape_form", `\u00XX`)
		env.Note("pack_bytes", info.Bytes)
		status, raw, err := b.post(fmt.Sprintf("/api/worker/runs/%s/terminal-preservation", run), "unused", map[string]string{"Content-Type": "application/json"}, tb, tb.length)
		out.status, out.raw = status, strings.TrimSpace(string(raw))
		_ = json.Unmarshal(raw, &out.body)
		return err
	})
	if err != nil {
		return err
	}
	b.dbl.mu.Lock()
	reached, packOK, applied, got := b.dbl.reached, b.dbl.packOK, b.dbl.applied, b.dbl.got
	b.dbl.mu.Unlock()
	env.Note("body_bytes_sent", sent)
	env.Note("body_bytes_without_escapes", plainBytes)
	env.Note("decoded_pack_identical", packOK)
	env.Note("reached_broker", reached)
	env.Note("broker_applied", applied)
	switch {
	case out.status != http.StatusOK || out.str("state") != "published":
		return fmt.Errorf("terminal route answered HTTP %d %s", out.status, out.raw)
	case b.escapes && sent <= plainBytes:
		// The body on the wire is longer than the plain base64 form by exactly the escapes: if it is
		// not, the decoder was never handed an escape.
		return fmt.Errorf("the transport read %d body bytes, which is not more than the %d of the unescaped form", sent, plainBytes)
	case !packOK || int64(got) != b.wantSize:
		return fmt.Errorf("the decoded pack (%d bytes) is not the original (%d bytes)", got, b.wantSize)
	case !reached || !applied:
		return fmt.Errorf("the request did not complete at the broker: reached=%v applied=%v", reached, applied)
	}
	return nil
}

// Compile-time check that the double is what the route wants.
var _ terminalPublisher = (*bmevTerminalDouble)(nil)
