package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #4918: the diagnostics-only evidence of an adoption-refusal park, end to end through the real
// worker state route, the after-response job, and the owner's single-run read. The park, its ACK,
// Resume and every SQL fence stay as they were: recovery_wait_detail is the only value they read.
// Skipped unless UZI_TEST_DATABASE_URL is set (./e2e/run-store-it.sh).

const (
	rweCommit  = "0123456789ab"
	rweActive  = "secret_remediation_active"
	rweUnknown = "remediation_proof_unknown"
)

// rweJobs is the Service background seam of these tests: it only queues, so a test decides when the
// after-response jobs run, and it records how much of the response had been written when each job was
// handed over.
type rweJobs struct {
	mu         sync.Mutex
	fns        []func()
	observe    func() int
	atDispatch []int
}

func (j *rweJobs) dispatch(fn func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.observe != nil {
		j.atDispatch = append(j.atDispatch, j.observe())
	}
	j.fns = append(j.fns, fn)
}

func (j *rweJobs) queued() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.fns)
}

func (j *rweJobs) runAll() {
	j.mu.Lock()
	fns := j.fns
	j.fns = nil
	j.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

type rweEnv struct {
	t      *testing.T
	h      *Handler
	router http.Handler
	pool   *pgxpool.Pool
	q      *store.Queries
	jobs   *rweJobs
	owner  uuid.UUID
	admin  uuid.UUID
	repo   uuid.UUID
	worker uuid.UUID
	iid    int64
}

func newRweEnv(t *testing.T) *rweEnv {
	t.Helper()
	h, router, pool := cliLiveDB(t)
	jobs := &rweJobs{}
	h.wsvc.SetTxBeginner(pool)
	h.wsvc.SetBackground(jobs.dispatch)
	e := &rweEnv{t: t, h: h, router: router, pool: pool, q: store.New(pool), jobs: jobs, owner: cliSeedUser(t, pool, false), admin: cliSeedUser(t, pool, true), worker: uuid.New(), iid: 4918000}
	t.Cleanup(func() {
		// Cascades the runs and their evidence rows.
		_, _ = pool.Exec(context.Background(), `DELETE FROM runs WHERE user_id = $1`, e.owner)
		_, _ = pool.Exec(context.Background(), `DELETE FROM workers WHERE user_id = $1`, e.owner)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{e.owner, e.admin})
	})
	e.repo = rmSeedRepo(t, pool, rmSeedConn(t, pool, e.owner), time.Now().UnixNano()&0x3fffffff, true)
	cliMustExec(t, pool, `INSERT INTO workers (id, user_id, name, token_hash, status, last_heartbeat_at) VALUES ($1, $2, $3, $4, 'online', now())`,
		e.worker, e.owner, "rwe-"+e.worker.String(), e.worker[:])
	return e
}

// runningRun seeds a running run claimed by the env worker at generation 3, with the given
// recovery_wait_count already behind it.
func (e *rweEnv) runningRun(count int32) uuid.UUID {
	e.t.Helper()
	e.iid++
	id := uuid.New()
	cliMustExec(e.t, e.pool, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, worker_id, claim_generation, retained_park_count, recovery_wait_count, started_at, status_since)
		VALUES ($1, $2, $3, $4, 't', 'd', 'running', $5, 3, 0, $6, now() - interval '10 minutes', now())`, id, e.owner, e.repo, e.iid, e.worker, count)
	return id
}

// rweBody is a worker park report. detail is a bare value; reason and finding are raw JSON.
func rweBody(detail, reason, finding string) string {
	b := `{"status":"recovery_wait","recovery_cause":"retained_recovery_adoption_failed","claim_generation":3`
	if detail != "" {
		b += `,"recovery_detail":"` + detail + `"`
	}
	if reason != "" {
		b += `,"recovery_detail_reason":` + reason
	}
	if finding != "" {
		b += `,"recovery_detail_finding":` + finding
	}
	return b + `}`
}

func rweFinding(members ...string) string {
	return `{"commit":"` + rweCommit + `"` + strings.Join(append([]string{""}, members...), ",") + `}`
}

func (e *rweEnv) post(runID uuid.UUID, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/worker/runs/x/state", bytes.NewReader([]byte(body)))
	route := chi.NewRouteContext()
	route.URLParams.Add("id", runID.String())
	ctx := context.WithValue(mw.ContextWithWorker(req.Context(), store.Worker{ID: e.worker, UserID: e.owner}), chi.RouteCtxKey, route)
	rec := httptest.NewRecorder()
	e.jobs.mu.Lock()
	e.jobs.observe = func() int { return rec.Body.Len() }
	e.jobs.mu.Unlock()
	e.h.WorkerRunState(rec, req.WithContext(ctx))
	return rec
}

func (e *rweEnv) get(viewer store.User, path string, id uuid.UUID) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	route := chi.NewRouteContext()
	if id != uuid.Nil {
		route.URLParams.Add("id", id.String())
	}
	ctx := context.WithValue(mw.ContextWithUser(req.Context(), viewer), chi.RouteCtxKey, route)
	rec := httptest.NewRecorder()
	switch {
	case id != uuid.Nil:
		e.h.GetRun(rec, req.WithContext(ctx))
	default:
		e.h.ListRuns(rec, req.WithContext(ctx))
	}
	return rec
}

func (e *rweEnv) detail(viewer store.User, id uuid.UUID, opt RunDetailOptions) apitypes.RunDTO {
	e.t.Helper()
	dto, _, err := e.h.RunDetail(context.Background(), viewer, id, opt)
	if err != nil {
		e.t.Fatalf("RunDetail: %v", err)
	}
	return dto
}

func (e *rweEnv) evidence(runID uuid.UUID) (store.RunRecoveryWaitEvidence, bool) {
	e.t.Helper()
	row, err := e.q.GetRunRecoveryWaitEvidence(context.Background(), store.GetRunRecoveryWaitEvidenceParams{RunID: runID, ViewerID: e.owner})
	if errors.Is(err, pgx.ErrNoRows) {
		return store.RunRecoveryWaitEvidence{}, false
	}
	if err != nil {
		e.t.Fatalf("read evidence: %v", err)
	}
	return row, true
}

func (e *rweEnv) run(id uuid.UUID) store.Run {
	e.t.Helper()
	r, err := e.q.GetRunByID(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *rweEnv) owned() store.User { return store.User{ID: e.owner} }

// A token-shaped string assembled at runtime so no token-shaped literal sits in source.
func rweTokenShaped() string { return "glpat" + "-" + "abcdefghij" + "klmnopqrst" }

func TestRecoveryWaitEvidencePathLiveDB(t *testing.T) {
	e := newRweEnv(t)
	// Two earlier parks behind the run: the stamp must be the park's own count AFTER its +1 (3), which
	// a stamp read before the update (2) would miss.
	run := e.runningRun(2)
	finding := rweFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`, `"more":3`)

	rec := e.post(run, rweBody(rweActive, `"finding_on_source"`, finding))
	if rec.Code != http.StatusOK {
		t.Fatalf("park = %d; body=%s", rec.Code, rec.Body.String())
	}
	if r := e.run(run); r.Status != "recovery_wait" || r.RecoveryWaitDetail.String != rweActive || r.RecoveryWaitCount != 3 || !r.ClaimReleasedAt.Valid {
		t.Fatalf("the park did not commit as before: status=%s detail=%+v count=%d released=%v", r.Status, r.RecoveryWaitDetail, r.RecoveryWaitCount, r.ClaimReleasedAt.Valid)
	}

	// The ACK carries what it always carried and nothing of the evidence.
	var ack map[string]map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
		t.Fatalf("ACK is not JSON: %v", err)
	}
	if string(ack["run"]["status"]) != `"recovery_wait"` || string(ack["run"]["recovery_wait_detail"]) != `"`+rweActive+`"` {
		t.Fatalf("ACK run = %s", rec.Body.String())
	}
	for _, key := range []string{"recovery_wait_reason", "recovery_wait_finding"} {
		if _, ok := ack["run"][key]; ok {
			t.Errorf("the worker ACK carries %s", key)
		}
	}
	if strings.Contains(rec.Body.String(), rweCommit) {
		t.Errorf("the worker ACK carries the finding commit: %s", rec.Body.String())
	}

	// The job was handed over only after the response was written, and has not run.
	e.jobs.mu.Lock()
	atDispatch := append([]int(nil), e.jobs.atDispatch...)
	e.jobs.mu.Unlock()
	if e.jobs.queued() != 1 || len(atDispatch) != 1 || atDispatch[0] == 0 {
		t.Fatalf("queued=%d, response bytes written when dispatched=%v; want one job dispatched after the response", e.jobs.queued(), atDispatch)
	}
	if _, ok := e.evidence(run); ok {
		t.Fatal("the evidence row exists before the after-response job ran")
	}

	e.jobs.runAll()
	row, ok := e.evidence(run)
	if !ok || row.RecoveryWaitCount != 3 || row.Reason != "finding_on_source" || row.FindingCommit.String != rweCommit ||
		row.FindingDetector.String != "gitleaks_rule" || row.FindingRuleID.String != "generic-api-key" ||
		row.FindingAttribution.String != "detector_commit" || row.FindingMore.Int32 != 3 || row.FindingVariable.Valid {
		t.Fatalf("stored evidence = (%+v, %t), want stamp 3 and the reported finding", row, ok)
	}

	// The owner's single-run read shows it.
	dto := e.detail(e.owned(), run, RunDetailOptions{})
	if dto.RecoveryWaitReason == nil || *dto.RecoveryWaitReason != "finding_on_source" || dto.RecoveryWaitFinding == nil {
		t.Fatalf("owner detail reason=%v finding=%+v", dto.RecoveryWaitReason, dto.RecoveryWaitFinding)
	}
	f := dto.RecoveryWaitFinding
	if f.Commit != rweCommit || f.Detector == nil || *f.Detector != "gitleaks_rule" || f.RuleID == nil || *f.RuleID != "generic-api-key" ||
		f.Attribution == nil || *f.Attribution != "detector_commit" || f.More == nil || *f.More != 3 || f.Variable != nil {
		t.Fatalf("owner detail finding = %+v", f)
	}
	raw := e.get(e.owned(), "/api/runs/"+run.String(), run)
	if raw.Code != http.StatusOK || !strings.Contains(raw.Body.String(), `"recovery_wait_finding"`) || !strings.Contains(raw.Body.String(), `"recovery_wait_reason":"finding_on_source"`) {
		t.Fatalf("owner GET = %d %s", raw.Code, raw.Body.String())
	}
	if strings.Contains(raw.Body.String(), `"path"`) {
		t.Errorf("the owner GET carries a path key: %s", raw.Body.String())
	}

	// An admin who is not the owner sees the run and neither field; neither does the Slack card read.
	adminDTO := e.detail(store.User{ID: e.admin, IsAdmin: true}, run, RunDetailOptions{})
	if adminDTO.ID != run.String() || adminDTO.RecoveryWaitDetail == nil {
		t.Fatalf("the admin read is not the run: %+v", adminDTO.ID)
	}
	if adminDTO.RecoveryWaitReason != nil || adminDTO.RecoveryWaitFinding != nil {
		t.Fatalf("an admin who is not the owner sees the evidence: %v %+v", adminDTO.RecoveryWaitReason, adminDTO.RecoveryWaitFinding)
	}
	adminRaw := e.get(store.User{ID: e.admin, IsAdmin: true}, "/api/runs/"+run.String(), run)
	if adminRaw.Code != http.StatusOK || strings.Contains(adminRaw.Body.String(), "recovery_wait_reason") || strings.Contains(adminRaw.Body.String(), "recovery_wait_finding") {
		t.Fatalf("admin GET = %d, evidence keys present: %s", adminRaw.Code, adminRaw.Body.String())
	}
	cardDTO := e.detail(e.owned(), run, RunDetailOptions{OwnerOnly: true, ForCard: true})
	if cardDTO.RecoveryWaitReason != nil || cardDTO.RecoveryWaitFinding != nil {
		t.Fatalf("the Slack card read shows the evidence: %v %+v", cardDTO.RecoveryWaitReason, cardDTO.RecoveryWaitFinding)
	}

	// A list and a summary never carry either field.
	for _, path := range []string{"/api/runs", "/api/runs?view=summary"} {
		rec := e.get(e.owned(), path, uuid.Nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		var list struct {
			Runs []map[string]json.RawMessage `json:"runs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		seen := false
		for _, item := range list.Runs {
			if string(item["id"]) == `"`+run.String()+`"` {
				seen = true
				if string(item["recovery_wait_detail"]) != `"`+rweActive+`"` {
					t.Errorf("GET %s: the run row lost its detail: %s", path, item["recovery_wait_detail"])
				}
			}
		}
		if !seen {
			t.Fatalf("GET %s: the parked run is not listed", path)
		}
		if strings.Contains(rec.Body.String(), "recovery_wait_reason") || strings.Contains(rec.Body.String(), "recovery_wait_finding") || strings.Contains(rec.Body.String(), rweCommit) {
			t.Errorf("GET %s carries the evidence", path)
		}
	}
}

// A park with evidence changes nothing the park wrote and nothing it answered, compared with the same
// park without evidence.
func TestRecoveryWaitEvidenceLeavesThePlainParkUnchangedLiveDB(t *testing.T) {
	e := newRweEnv(t)
	with, without := e.runningRun(1), e.runningRun(1)
	recWith := e.post(with, rweBody(rweActive, `"restricted_root_reachable"`, rweFinding()))
	recWithout := e.post(without, rweBody(rweActive, "", ""))
	if recWith.Code != http.StatusOK || recWithout.Code != http.StatusOK {
		t.Fatalf("park with evidence = %d, without = %d", recWith.Code, recWithout.Code)
	}
	keys := func(rec *httptest.ResponseRecorder) string {
		var ack map[string]map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
			t.Fatal(err)
		}
		var out []string
		for k := range ack["run"] {
			out = append(out, k)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	if a, b := keys(recWith), keys(recWithout); a != b {
		t.Fatalf("the ACK key set differs:\n with evidence: %s\n without:       %s", a, b)
	}
	const cols = `status, recovery_wait_cause, recovery_wait_detail, recovery_wait_count, retained_park_count, claim_generation,
		(claim_released_at IS NOT NULL), health, recovery_retry_not_before IS NULL, checkpoint_contains_latest IS NULL, worker_id`
	snap := func(id uuid.UUID) string {
		t.Helper()
		var status, cause, detail, health string
		var count, parks int32
		var gen int64
		var released, retryNull, checkpointNull bool
		var worker uuid.UUID
		if err := e.pool.QueryRow(context.Background(), `SELECT `+cols+` FROM runs WHERE id=$1`, id).Scan(&status, &cause, &detail, &count, &parks, &gen, &released, &health, &retryNull, &checkpointNull, &worker); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(status, cause, detail, count, parks, gen, released, health, retryNull, checkpointNull, worker)
	}
	if a, b := snap(with), snap(without); a != b {
		t.Fatalf("the committed park differs:\n with evidence: %s\n without:       %s", a, b)
	}
	if e.jobs.queued() != 1 {
		t.Fatalf("%d job(s) queued, want exactly the evidence park's one", e.jobs.queued())
	}
}

func TestRecoveryWaitEvidenceStoresEveryValidRecordLiveDB(t *testing.T) {
	e := newRweEnv(t)
	secretName := "RWE_" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "_"))[:16]
	plainName := "PLAIN_" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "_"))[:16]
	cases := []struct {
		name                    string
		detail, reason, finding string
		want                    string // reason|commit|detector|rule|attribution|variable|more, "-" for NULL
		receipts                map[string]bool
	}{
		{"reason only, active", rweActive, `"finding_on_source"`, "", "finding_on_source|-|-|-|-|-|-", nil},
		{"reason only, proof unavailable", rweUnknown, `"proof_unavailable"`, "", "proof_unavailable|-|-|-|-|-|-", nil},
		{"gitleaks rule", rweActive, `"finding_on_source"`,
			rweFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`, `"more":3`),
			"finding_on_source|" + rweCommit + "|gitleaks_rule|generic-api-key|detector_commit|-|3", nil},
		{"run env with a secret receipt keeps the variable", rweActive, `"finding_on_source"`,
			rweFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"object_history"`, `"variable":"`+secretName+`"`, `"more":999`),
			"finding_on_source|" + rweCommit + "|exact_value|uzi-run-env|object_history|" + secretName + "|999", map[string]bool{secretName: true}},
		{"run env with only a plain receipt drops the variable", rweActive, `"finding_on_source"`,
			rweFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"scanned_tip"`, `"variable":"`+plainName+`"`),
			"finding_on_source|" + rweCommit + "|exact_value|uzi-run-env|scanned_tip|-|-", map[string]bool{plainName: false}},
		{"run env with no receipt drops the variable", rweActive, `"finding_on_source"`,
			rweFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"commit_hit"`, `"variable":"NO_RECEIPT_AT_ALL"`),
			"finding_on_source|" + rweCommit + "|exact_value|uzi-run-env|commit_hit|-|-", nil},
		{"provider key", rweActive, `"finding_on_source"`,
			rweFinding(`"detector":"exact_value"`, `"rule_id":"uzi-provider-key"`, `"attribution":"path_change"`, `"more":1`),
			"finding_on_source|" + rweCommit + "|exact_value|uzi-provider-key|path_change|-|1", nil},
		{"restricted root, reachable", rweActive, `"restricted_root_reachable"`, rweFinding(),
			"restricted_root_reachable|" + rweCommit + "|-|-|-|-|-", nil},
		{"restricted root, related tip", rweActive, `"restricted_root_on_related_tip"`, rweFinding(),
			"restricted_root_on_related_tip|" + rweCommit + "|-|-|-|-|-", nil},
		{"a token-shaped rule id drops the finding and keeps the reason", rweActive, `"finding_on_source"`,
			rweFinding(`"detector":"gitleaks_rule"`, `"rule_id":"`+rweTokenShaped()+`"`, `"attribution":"detector_commit"`),
			"finding_on_source|-|-|-|-|-|-", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := e.runningRun(0)
			for name, secret := range c.receipts {
				cliMustExec(t, e.pool, `INSERT INTO run_env_receipts (run_id,user_id,var_id,rev,scope,name,secret,first_claim_generation,last_claim_generation)
					VALUES ($1,$2,$3,1,'repo',$4,$5,1,3)`, run, e.owner, uuid.New(), name, secret)
			}
			rec := e.post(run, rweBody(c.detail, c.reason, c.finding))
			if rec.Code != http.StatusOK {
				t.Fatalf("park = %d %s", rec.Code, rec.Body.String())
			}
			e.jobs.runAll()
			row, ok := e.evidence(run)
			if !ok {
				t.Fatal("no evidence row")
			}
			text := func(v pgtype.Text) string {
				if !v.Valid {
					return "-"
				}
				return v.String
			}
			more := "-"
			if row.FindingMore.Valid {
				more = fmt.Sprint(row.FindingMore.Int32)
			}
			got := strings.Join([]string{row.Reason, text(row.FindingCommit), text(row.FindingDetector), text(row.FindingRuleID), text(row.FindingAttribution), text(row.FindingVariable), more}, "|")
			if got != c.want || row.RecoveryWaitCount != 1 {
				t.Fatalf("stored = %s (stamp %d), want %s (stamp 1)", got, row.RecoveryWaitCount, c.want)
			}
			if strings.Contains(fmt.Sprint(row), rweTokenShaped()) {
				t.Fatalf("a token-shaped rule id reached the table")
			}
		})
	}
}

func TestRecoveryWaitEvidenceNeverRefusesAParkLiveDB(t *testing.T) {
	e := newRweEnv(t)
	token := rweTokenShaped()
	long := strings.Repeat("a", 5000)
	cases := []struct {
		name                    string
		detail, reason, finding string
		stored                  bool // the reason alone is still written
	}{
		{"an unknown reason", rweActive, `"other"`, "", false},
		{"a null reason", rweActive, `null`, "", false},
		{"a numeric reason", rweActive, `7`, "", false},
		{"an object reason", rweActive, `{"reason":"finding_on_source"}`, "", false},
		{"an oversize reason", rweActive, `"` + long + `"`, "", false},
		{"a reason that does not pair with the detail", rweUnknown, `"finding_on_source"`, "", false},
		{"a null finding", rweActive, `"finding_on_source"`, `null`, false},
		{"an array finding", rweActive, `"finding_on_source"`, `[]`, false},
		{"an out-of-range more", rweActive, `"finding_on_source"`, rweFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`, `"more":1000`), false},
		{"a finding with proof_unavailable", rweUnknown, `"proof_unavailable"`, rweFinding(), false},
		{"a path key carrying a token-shaped value", rweActive, `"finding_on_source"`, rweFinding(`"path":"` + token + `"`), false},
		{"an unknown key", rweActive, `"finding_on_source"`, rweFinding(`"extra":1`), false},
		{"a malformed commit", rweActive, `"finding_on_source"`, `{"commit":"nothex"}`, false},
		{"an oversize finding", rweActive, `"finding_on_source"`, rweFinding(`"variable":"` + long + `"`), false},
		{"a finding with no reason", rweActive, ``, rweFinding(), false},
		{"a token-shaped rule id keeps only the reason", rweActive, `"finding_on_source"`,
			rweFinding(`"detector":"gitleaks_rule"`, `"rule_id":"`+token+`"`, `"attribution":"detector_commit"`), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := e.runningRun(0)
			rec := e.post(run, rweBody(c.detail, c.reason, c.finding))
			if rec.Code != http.StatusOK {
				t.Fatalf("park = %d %s", rec.Code, rec.Body.String())
			}
			if r := e.run(run); r.Status != "recovery_wait" || r.RecoveryWaitDetail.String != c.detail || r.RecoveryWaitCount != 1 {
				t.Fatalf("the park did not commit with its detail: status=%s detail=%+v count=%d", r.Status, r.RecoveryWaitDetail, r.RecoveryWaitCount)
			}
			if strings.Contains(rec.Body.String(), token) {
				t.Fatalf("the ACK echoes a token-shaped value: %s", rec.Body.String())
			}
			e.jobs.runAll()
			row, ok := e.evidence(run)
			if ok != c.stored {
				t.Fatalf("evidence row present = %t, want %t", ok, c.stored)
			}
			if ok && (row.FindingCommit.Valid || row.FindingRuleID.Valid || row.Reason != "finding_on_source") {
				t.Fatalf("row = %+v, want the reason alone", row)
			}
			owner := e.get(e.owned(), "/api/runs/"+run.String(), run)
			if owner.Code != http.StatusOK || strings.Contains(owner.Body.String(), token) {
				t.Fatalf("owner GET = %d; a token-shaped value reached the response", owner.Code)
			}
			dto := e.detail(e.owned(), run, RunDetailOptions{})
			if dto.RecoveryWaitDetail == nil || *dto.RecoveryWaitDetail != c.detail || dto.RecoveryWaitFinding != nil {
				t.Fatalf("owner detail detail=%v finding=%+v", dto.RecoveryWaitDetail, dto.RecoveryWaitFinding)
			}
			if c.stored != (dto.RecoveryWaitReason != nil) {
				t.Fatalf("owner detail reason=%v, stored=%t", dto.RecoveryWaitReason, c.stored)
			}
		})
	}
}

func TestRecoveryWaitEvidenceJobFailuresNeverRefuseAParkLiveDB(t *testing.T) {
	good := rweBody(rweActive, `"restricted_root_reachable"`, rweFinding())

	t.Run("a table another connection holds exclusively", func(t *testing.T) {
		e := newRweEnv(t)
		run := e.runningRun(0)
		holder, err := e.pool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback(context.Background()) }()
		if _, err := holder.Exec(context.Background(), "LOCK TABLE run_recovery_wait_evidence IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatal(err)
		}
		if rec := e.post(run, good); rec.Code != http.StatusOK {
			t.Fatalf("park under a locked evidence table = %d %s", rec.Code, rec.Body.String())
		}
		// The run committed: visible from a third connection that never touched the locked table.
		third, err := pgx.Connect(context.Background(), os.Getenv("UZI_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = third.Close(context.Background()) }()
		var status, detail string
		if err := third.QueryRow(context.Background(), `SELECT status, recovery_wait_detail FROM runs WHERE id=$1`, run).Scan(&status, &detail); err != nil || status != "recovery_wait" || detail != rweActive {
			t.Fatalf("committed run from a third connection = (%q, %q, %v)", status, detail, err)
		}
		// The job waits on the table lock and gives up under its own timeout.
		start := time.Now()
		e.jobs.runAll()
		if d := time.Since(start); d < 1500*time.Millisecond || d > 15*time.Second {
			t.Fatalf("the job ran for %v, want about its 2s timeout", d)
		}
		var rows int
		if err := holder.QueryRow(context.Background(), `SELECT count(*) FROM run_recovery_wait_evidence WHERE run_id=$1`, run).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("evidence rows while the table was locked = %d (%v), want 0", rows, err)
		}
		_ = holder.Rollback(context.Background())
		if _, ok := e.evidence(run); ok {
			t.Fatal("an evidence row appeared after the job gave up")
		}
	})

	t.Run("a write that raises", func(t *testing.T) {
		e := newRweEnv(t)
		run := e.runningRun(0)
		name := "rwe_fail_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		cliMustExec(t, e.pool, fmt.Sprintf(`CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.run_id = '%[2]s' THEN RAISE EXCEPTION 'test-only evidence write failure'; END IF;
    RETURN NEW;
END
$$`, name, run))
		cliMustExec(t, e.pool, fmt.Sprintf(`CREATE TRIGGER %[1]s BEFORE INSERT ON run_recovery_wait_evidence FOR EACH ROW EXECUTE FUNCTION %[1]s()`, name))
		t.Cleanup(func() {
			_, _ = e.pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+name+" ON run_recovery_wait_evidence")
			_, _ = e.pool.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+name+"()")
		})
		if rec := e.post(run, good); rec.Code != http.StatusOK {
			t.Fatalf("park = %d %s", rec.Code, rec.Body.String())
		}
		e.jobs.runAll()
		if _, ok := e.evidence(run); ok {
			t.Fatal("a row was written despite the failing trigger")
		}
		if r := e.run(run); r.Status != "recovery_wait" || r.RecoveryWaitDetail.String != rweActive {
			t.Fatalf("run = %s %+v", r.Status, r.RecoveryWaitDetail)
		}
	})

	t.Run("a service with no background dispatcher", func(t *testing.T) {
		e := newRweEnv(t)
		e.h.wsvc.SetBackground(nil)
		run := e.runningRun(0)
		if rec := e.post(run, good); rec.Code != http.StatusOK {
			t.Fatalf("park = %d %s", rec.Code, rec.Body.String())
		}
		if _, ok := e.evidence(run); ok {
			t.Fatal("evidence appeared with nothing to run the job")
		}
		if r := e.run(run); r.Status != "recovery_wait" {
			t.Fatalf("status = %s", r.Status)
		}
	})
}

// A lost-ACK replay of the park that carries the same detail and reason but ANOTHER finding is refused
// as a stale claim (409, disposition stale_claim) and rewrites nothing: not the park, not the stored
// row, not what the owner is shown, and it queues no job.
func TestRecoveryWaitEvidenceReplayKeepsTheFirstParkLiveDB(t *testing.T) {
	e := newRweEnv(t)
	run := e.runningRun(0)
	first := rweFinding(`"detector":"exact_value"`, `"rule_id":"uzi-provider-key"`, `"attribution":"scanned_tip"`)
	other := rweFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`, `"more":4`)
	if rec := e.post(run, rweBody(rweActive, `"finding_on_source"`, first)); rec.Code != http.StatusOK {
		t.Fatalf("park = %d %s", rec.Code, rec.Body.String())
	}
	e.jobs.runAll()
	before, ok := e.evidence(run)
	if !ok {
		t.Fatal("no evidence row after the first park")
	}
	shown := func() string {
		t.Helper()
		dto := e.detail(e.owned(), run, RunDetailOptions{})
		b, err := json.Marshal(struct {
			Reason  *string
			Finding *apitypes.RecoveryWaitFindingDTO
		}{dto.RecoveryWaitReason, dto.RecoveryWaitFinding})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	shownBefore := shown()
	if !strings.Contains(shownBefore, `"uzi-provider-key"`) || !strings.Contains(shownBefore, `"scanned_tip"`) {
		t.Fatalf("the owner does not see the first finding: %s", shownBefore)
	}

	replay := e.post(run, rweBody(rweActive, `"finding_on_source"`, other))
	if replay.Code != http.StatusConflict {
		t.Fatalf("replayed park = %d, want 409; body=%.200s", replay.Code, replay.Body.String())
	}
	var refusal struct {
		Disposition string `json:"disposition"`
	}
	if err := json.Unmarshal(replay.Body.Bytes(), &refusal); err != nil || refusal.Disposition != "stale_claim" {
		t.Fatalf("replayed park disposition = %q (%v), want stale_claim; body=%.200s", refusal.Disposition, err, replay.Body.String())
	}
	if e.jobs.queued() != 0 {
		t.Fatalf("a refused replay queued %d job(s)", e.jobs.queued())
	}
	e.jobs.runAll()
	after, ok := e.evidence(run)
	if !ok || !reflect.DeepEqual(after, before) {
		t.Fatalf("the replay changed the stored evidence: %+v -> %+v", before, after)
	}
	if got := shown(); got != shownBefore {
		t.Fatalf("the replay changed what the owner is shown:\n before %s\n after  %s", shownBefore, got)
	}
	if r := e.run(run); r.RecoveryWaitDetail.String != rweActive || r.RecoveryWaitCount != 1 {
		t.Fatalf("the replay changed the park: detail=%+v count=%d", r.RecoveryWaitDetail, r.RecoveryWaitCount)
	}
}

// What the owner is shown follows the run's current park: an older record, a row of an earlier
// episode and a row that does not pair with the detail show nothing.
func TestRecoveryWaitEvidenceShowsOnlyTheCurrentPairedParkLiveDB(t *testing.T) {
	e := newRweEnv(t)
	shows := func(run uuid.UUID) bool {
		t.Helper()
		dto := e.detail(e.owned(), run, RunDetailOptions{})
		return dto.RecoveryWaitReason != nil || dto.RecoveryWaitFinding != nil
	}

	// An older record: the detail is set and no evidence row exists.
	plain := e.runningRun(0)
	if rec := e.post(plain, rweBody(rweActive, "", "")); rec.Code != http.StatusOK {
		t.Fatalf("park = %d", rec.Code)
	}
	if dto := e.detail(e.owned(), plain, RunDetailOptions{}); dto.RecoveryWaitDetail == nil || shows(plain) {
		t.Fatalf("an older record shows evidence or lost its detail: %+v", dto.RecoveryWaitReason)
	}

	insert := func(run uuid.UUID, count int, reason string) {
		t.Helper()
		cliMustExec(t, e.pool, `INSERT INTO run_recovery_wait_evidence (run_id, recovery_wait_count, reason) VALUES ($1, $2, $3)`, run, count, reason)
	}
	// A row of an earlier park episode.
	stale := e.runningRun(1)
	if rec := e.post(stale, rweBody(rweActive, "", "")); rec.Code != http.StatusOK {
		t.Fatalf("park = %d, want 200", rec.Code)
	}
	var stamp int32
	if err := e.pool.QueryRow(t.Context(), `SELECT recovery_wait_count FROM runs WHERE id = $1 AND status = 'recovery_wait'`, stale).Scan(&stamp); err != nil || stamp != 2 {
		t.Fatalf("park stamp = %d, err = %v, want 2", stamp, err)
	}
	insert(stale, 1, "finding_on_source")
	if shows(stale) {
		t.Fatal("a row of another park episode is shown")
	}
	// A row that does not pair with the run's detail.
	unpaired := e.runningRun(0)
	e.post(unpaired, rweBody(rweActive, "", ""))
	insert(unpaired, 1, "proof_unavailable")
	if shows(unpaired) {
		t.Fatal("a proof_unavailable row is shown under the active-remediation detail")
	}
	// The matching row is shown (the control for the three refusals above).
	paired := e.runningRun(0)
	e.post(paired, rweBody(rweActive, "", ""))
	insert(paired, 1, "restricted_root_on_related_tip")
	if !shows(paired) {
		t.Fatal("a current, paired row is not shown")
	}
	// A run that is no longer parked shows nothing, whatever its row says.
	cliMustExec(t, e.pool, `UPDATE runs SET status='queued', recovery_wait_cause=NULL, recovery_wait_detail=NULL WHERE id=$1`, paired)
	if shows(paired) {
		t.Fatal("a run that is no longer parked shows its old evidence")
	}
	// A non-owner admin reading a current paired row sees nothing.
	cliMustExec(t, e.pool, `UPDATE runs SET status='recovery_wait', recovery_wait_cause='retained_recovery_adoption_failed', recovery_wait_detail=$2 WHERE id=$1`, paired, rweActive)
	if dto := e.detail(store.User{ID: e.admin, IsAdmin: true}, paired, RunDetailOptions{}); dto.RecoveryWaitReason != nil || dto.RecoveryWaitFinding != nil {
		t.Fatal("an admin who is not the owner sees the evidence")
	}
	if !shows(paired) {
		t.Fatal("the owner no longer sees the row once the park is restored")
	}
}

// Resume reads recovery_wait_detail alone, so a present evidence row changes neither refusal nor
// success: an active remediation is still refused with nothing written, and a proof-unknown park
// resumes as before, after which the evidence is no longer shown.
func TestRecoveryWaitEvidenceDoesNotChangeResumeLiveDB(t *testing.T) {
	e := newRecoveryEnv(t)
	h := e.handler()
	h.cfg.RunTimeout = time.Hour
	reader, _, _ := cliLiveDB(t)
	owner := store.User{ID: e.user}
	shown := func() bool {
		t.Helper()
		dto, _, err := reader.RunDetail(context.Background(), owner, e.run, RunDetailOptions{})
		if err != nil {
			t.Fatalf("RunDetail: %v", err)
		}
		return dto.RecoveryWaitReason != nil
	}
	active, unknown := rweActive, rweUnknown
	evidence := func(reason string) {
		t.Helper()
		e.mustExec(`UPDATE runs SET recovery_wait_count=1 WHERE id=$1`, e.run)
		e.mustExec(`DELETE FROM run_recovery_wait_evidence WHERE run_id=$1`, e.run)
		var commit *string
		if reason != "proof_unavailable" {
			c := rweCommit
			commit = &c
		}
		e.mustExec(`INSERT INTO run_recovery_wait_evidence (run_id, recovery_wait_count, reason, finding_commit) VALUES ($1, 1, $2, $3)`, e.run, reason, commit)
	}

	e.parkAdoptionFailed(&active)
	evidence("finding_on_source")
	if !shown() {
		t.Fatal("the control evidence is not shown for the parked run")
	}
	before := e.resumeSnapshot()
	rec := recoveryResumeRequest(h, e.run, e.user)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "active secret-scan remediation") {
		t.Fatalf("Resume of an active remediation with evidence = %d %s, want the 409", rec.Code, rec.Body.String())
	}
	if got := e.resumeSnapshot(); got != before {
		t.Fatalf("the refused Resume changed state: %+v -> %+v", before, got)
	}
	if !shown() {
		t.Fatal("a refused Resume hid the evidence")
	}

	e.parkAdoptionFailed(&unknown)
	evidence("proof_unavailable")
	if !shown() {
		t.Fatal("the proof-unknown evidence is not shown for the parked run")
	}
	rec = recoveryResumeRequest(h, e.run, e.user)
	if rec.Code != http.StatusOK {
		t.Fatalf("Resume of a proof-unknown park with evidence = %d %s, want 200", rec.Code, rec.Body.String())
	}
	after := e.resumeSnapshot()
	if after.Status != "queued" || after.Episode != 1 || after.Detail != "" || after.Cause != "" {
		t.Fatalf("Resume did not requeue and clear the park: %+v", after)
	}
	if shown() {
		t.Fatal("the evidence is still shown after Resume cleared the park")
	}
}

// A fresh-resume claim takes the run out of recovery_wait and a refusal of that claim puts the held park
// back. The claim clears recovery_wait_cause and recovery_wait_detail and the restore sets them again,
// neither touching recovery_wait_count, so the stored evidence (stamped with that count) is hidden while
// the destination holds the run and shown again after the restore. Every step is the real path: the
// worker park, the after-response job, the owner's fresh-resume start route, the destination's claim
// route and its abandon route. Only a remediation_proof_unknown park is eligible for a fresh resume.
func TestRecoveryWaitEvidenceReturnsAfterAFreshResumeRestoreLiveDB(t *testing.T) {
	e := newRweEnv(t)
	svc := workersvc.New(e.h.q, e.h.box, workersvc.Params{
		CustodyHoldLimit: defaultCustodyLimit(), FreshResume: true, WorkerHeartbeatStale: 45 * time.Second, RunTimeout: 2 * time.Hour,
	})
	svc.SetVault(e.h.vault)
	svc.SetTxBeginner(e.pool)
	svc.SetBackground(e.jobs.dispatch)
	e.h.wsvc = svc

	// The destination claim opens the owner's bot token and a default Anthropic token.
	sealedPAT, err := e.h.box.Seal([]byte("rwe-bot-credential-fixture"))
	if err != nil {
		t.Fatal(err)
	}
	sealedToken, err := e.h.box.Seal([]byte("rwe-anthropic-credential-fixture"))
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, e.pool, `UPDATE forge_connections SET token_ciphertext=$2 WHERE user_id=$1`, e.owner, sealedPAT)
	cliMustExec(t, e.pool, `INSERT INTO user_secrets (user_id, kind, label, is_default, ciphertext, sealed_with) VALUES ($1, 'anthropic_token', 'rwe-default', true, $2, 'master')`, e.owner, sealedToken)

	// The park, written the real way, and its evidence row.
	run := e.runningRun(0)
	if rec := e.post(run, rweBody(rweUnknown, `"proof_unavailable"`, "")); rec.Code != http.StatusOK {
		t.Fatalf("park = %d %s", rec.Code, rec.Body.String())
	}
	e.jobs.runAll()
	stored, ok := e.evidence(run)
	if !ok || stored.RecoveryWaitCount != 1 || stored.Reason != "proof_unavailable" {
		t.Fatalf("stored evidence = (%+v, %t), want stamp 1 and proof_unavailable", stored, ok)
	}
	reason := func() string {
		t.Helper()
		dto := e.detail(e.owned(), run, RunDetailOptions{})
		if dto.RecoveryWaitReason == nil {
			return ""
		}
		return *dto.RecoveryWaitReason
	}
	if got := reason(); got != "proof_unavailable" {
		t.Fatalf("the owner sees reason %q before the fresh resume, want proof_unavailable", got)
	}
	// The park's tuple, which the claim clears and the restore must put back unchanged.
	type held struct {
		Status, Cause, Detail string
		Count                 int32
	}
	heldOf := func() held {
		t.Helper()
		r := e.run(run)
		return held{r.Status, r.RecoveryWaitCause.String, r.RecoveryWaitDetail.String, r.RecoveryWaitCount}
	}
	parked := held{"recovery_wait", "retained_recovery_adoption_failed", rweUnknown, 1}
	if got := heldOf(); got != parked {
		t.Fatalf("park = %+v, want %+v", got, parked)
	}

	// Custody evidence for the owner's fresh-resume start: a hold at the run's claim generation and one
	// available capture under it, and an online hosted destination that is not the run's worker.
	hold := custodySeedHoldOnRun(t, e.pool, e.owner, run, e.worker, 3)
	capID := uuid.New()
	cliMustExec(t, e.pool, `INSERT INTO recovery_captures
	    (id, hold_id, run_id, user_id, original_worker_id, original_worker_identity, source_sha, idempotency_key, state, manifest_bound, byte_size, checksum, prerequisite_shas, expires_at)
	    VALUES ($1,$2,$3,$4,$5,'cw-ident',$6,$7,'available',true,3,'deadbeef','{}',now()+interval '2 hours')`,
		capID, hold, run, e.owner, e.worker, freshHandlerSha, "rwe-"+capID.String())
	cliMustExec(t, e.pool, `INSERT INTO recovery_capture_chunks (capture_id, chunk_index, length, sealed) VALUES ($1, 0, 3, $2)`, capID, []byte("abc"))
	dest := uuid.New()
	destToken, destHash, err := jointoken.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, e.pool, `INSERT INTO workers (id, user_id, name, token_hash, status) VALUES ($1, $2, $3, $4, 'online')`, dest, e.owner, "rwe-dest-"+dest.String(), destHash)
	cliMustExec(t, e.pool, `UPDATE workers SET kind='hosted', hosted_size='m', template_declared='base', protocol_capabilities=$2, last_heartbeat_at=now() WHERE id=$1`,
		dest, []string{capability.FreshResumeV1, capability.RecoveryInventoryV1})
	// run_fresh_resumes.capture_id is ON DELETE RESTRICT: the transfer goes before the capture does. This
	// cleanup runs before the env's, which deletes the run.
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM run_fresh_resumes WHERE run_id=$1`, run)
	})

	// The owner starts the transfer.
	ownerToken := cliMintToken(t, e.pool, e.owner, clitoken.ScopeUser)
	path := "/api/runs/" + run.String() + "/fresh-resume"
	var preview apitypes.FreshResumePreviewDTO
	if rec := bearerReq(e.router, http.MethodGet, path, ownerToken); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &preview) != nil ||
		preview.Status != apitypes.FreshResumeStatusAvailable {
		t.Fatalf("fresh-resume preview = %d %s", rec.Code, rec.Body.String())
	}
	var started apitypes.FreshResumeStartDTO
	if rec := bearerReqBody(e.router, http.MethodPost, path, ownerToken, freshStartBody(preview.SelectionToken, uuid.New())); rec.Code != http.StatusCreated ||
		json.Unmarshal(rec.Body.Bytes(), &started) != nil || started.State != "pending" {
		t.Fatalf("fresh-resume start = %d %s", rec.Code, rec.Body.String())
	}

	// The destination's claim takes the run: the park is cleared, the count is not, and the evidence the
	// park left behind is not shown for a run that is no longer parked.
	claim := bearerReqBody(e.router, http.MethodPost, "/api/worker/runs/claim", destToken, "")
	var payload struct {
		RunID       string `json:"run_id"`
		FreshResume *struct {
			ID string `json:"id"`
		} `json:"fresh_resume"`
	}
	if claim.Code != http.StatusOK || json.Unmarshal(claim.Body.Bytes(), &payload) != nil || payload.RunID != run.String() ||
		payload.FreshResume == nil || payload.FreshResume.ID != started.ID {
		t.Fatalf("destination claim = %d %.300s, want the fresh-resume transfer %s", claim.Code, claim.Body.String(), started.ID)
	}
	if got, want := heldOf(), (held{"claimed", "", "", 1}); got != want {
		t.Fatalf("run after the claim = %+v, want %+v", got, want)
	}
	if got := reason(); got != "" {
		t.Fatalf("the owner sees reason %q while the destination holds the run", got)
	}
	if during, ok := e.evidence(run); !ok || !reflect.DeepEqual(during, stored) {
		t.Fatalf("the claim changed the stored evidence: %+v -> %+v (%t)", stored, during, ok)
	}

	// The destination abandons: the restore puts the park back.
	var claimGeneration int64
	if err := e.pool.QueryRow(context.Background(), `SELECT claim_generation FROM runs WHERE id=$1`, run).Scan(&claimGeneration); err != nil {
		t.Fatal(err)
	}
	abandon := bearerReqBody(e.router, http.MethodPost, fmt.Sprintf("/api/worker/runs/%s/fresh-resume/%s/abandon", run, started.ID), destToken, freshGenBody(claimGeneration))
	var closed apitypes.FreshResumeAbandonDTO
	if abandon.Code != http.StatusOK || json.Unmarshal(abandon.Body.Bytes(), &closed) != nil || closed.State != "refused" {
		t.Fatalf("abandon = %d %s", abandon.Code, abandon.Body.String())
	}
	if got := heldOf(); got != parked {
		t.Fatalf("run after the restore = %+v, want the park back: %+v", got, parked)
	}

	// The evidence is shown again, and it is the row the park's job wrote.
	if got := reason(); got != "proof_unavailable" {
		t.Fatalf("the owner sees reason %q after the restore, want proof_unavailable", got)
	}
	raw := e.get(e.owned(), "/api/runs/"+run.String(), run)
	if raw.Code != http.StatusOK || !strings.Contains(raw.Body.String(), `"recovery_wait_reason":"proof_unavailable"`) {
		t.Fatalf("owner GET after the restore = %d %s", raw.Code, raw.Body.String())
	}
	if after, ok := e.evidence(run); !ok || !reflect.DeepEqual(after, stored) {
		t.Fatalf("the restore changed the stored evidence: %+v -> %+v (%t)", stored, after, ok)
	}
	// A non-owner admin still sees none of it.
	if dto := e.detail(store.User{ID: e.admin, IsAdmin: true}, run, RunDetailOptions{}); dto.RecoveryWaitReason != nil || dto.RecoveryWaitFinding != nil {
		t.Fatal("an admin who is not the owner sees the evidence after the restore")
	}
}
