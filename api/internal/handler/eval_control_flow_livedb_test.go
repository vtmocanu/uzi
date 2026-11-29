package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func TestEvalCLIControlLiveDB(t *testing.T) {
	binary := os.Getenv("UZI_EVAL_TEST_CLI")
	if binary == "" {
		t.Skip("set UZI_EVAL_TEST_CLI to the path of a prebuilt uzi CLI from this checkout")
	}
	testEvalWorkerFlow(t, "cli_control", "cancelled", "")
}

func proveEvalCLIControl(t *testing.T, router http.Handler, ownerToken string, evalID uuid.UUID) {
	t.Helper()
	binary, err := filepath.Abs(os.Getenv("UZI_EVAL_TEST_CLI"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("../../../.uzi/scratch", 0o700); err != nil {
		t.Fatal(err)
	}
	configDir, err := os.MkdirTemp("../../../.uzi/scratch", "eval-cli.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(configDir) })
	absoluteConfigDir, err := filepath.Abs(configDir)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	cli := func(action string, wantExit int, jsonOutput bool) string {
		t.Helper()
		args := []string{"eval", action, evalID.String()}
		if jsonOutput {
			args = append([]string{"--json"}, args...)
		}
		cmd := exec.CommandContext(ctx, binary, args...) //nolint:gosec // Explicit test CLI, fixed commands, fixture ID, no shell.
		cmd.Env = []string{"UZI_URL=" + server.URL, "UZI_TOKEN=" + ownerToken, "XDG_CONFIG_HOME=" + absoluteConfigDir}
		output, err := cmd.CombinedOutput()
		rendered := strings.ReplaceAll(string(output), ownerToken, "[redacted]")
		code := 0
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("eval %s could not run: %v", action, err)
			}
			code = exit.ExitCode()
		}
		if code != wantExit {
			t.Fatalf("eval %s exit = %d, want %d: %s", action, code, wantExit, rendered)
		}
		return rendered
	}

	if out := cli("delete", uzicli.ExitConflict, true); !strings.Contains(out, "eval_state_conflict") {
		t.Fatalf("CLI active delete omitted conflict reason: %s", out)
	}
	var cancelled evalsvc.View
	out := cli("cancel", 0, true)
	if err := json.Unmarshal([]byte(out), &cancelled); err != nil || cancelled.ID != evalID ||
		cancelled.Status != "cancelled" || len(cancelled.Trials) != 3 || cancelled.Trials[0].Status != "cancelled" {
		t.Fatalf("CLI cancel = %s, err=%v", out, err)
	}
	var report evalsvc.Report
	out = cli("report", 0, true)
	if err := json.Unmarshal([]byte(out), &report); err != nil || report.ID != evalID || report.Status != "cancelled" ||
		len(report.Counts) != 2 || report.CostNotice != evalsvc.CostNotice {
		t.Fatalf("CLI JSON report = %s, err=%v", out, err)
	}
	out = cli("report", 0, false)
	if !strings.Contains(out, evalID.String()) || !strings.Contains(out, "cancelled") ||
		!strings.Contains(out, evalsvc.CostNotice) {
		t.Fatalf("CLI human report = %s", out)
	}
	cli("delete", 0, true)
	cli("get", uzicli.ExitNotFound, true)
}

func revokeEvalFlowPackage(t *testing.T, pool *pgxpool.Pool, owner, repo, evalID uuid.UUID) {
	t.Helper()
	var frozen bool
	if err := pool.QueryRow(t.Context(), `SELECT trial_settings->'tool_packages' = '["jq"]'::jsonb
		FROM evals WHERE id=$1`, evalID).Scan(&frozen); err != nil || !frozen {
		t.Fatalf("jq was not frozen into the eval: frozen=%t err=%v", frozen, err)
	}

	// Remove the current profile so only the frozen list carries jq. Pinning
	// the allowlist entry to a version revokes the unversioned package.
	cliMustExec(t, pool, "DELETE FROM repo_tool_profiles WHERE user_id=$1 AND repo_id=$2", owner, repo)
	var originalPin *string
	if err := pool.QueryRow(t.Context(), "SELECT pinned_version FROM tool_allowlist WHERE name='jq'").Scan(&originalPin); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cliMustExec(t, pool, "UPDATE tool_allowlist SET pinned_version=$1 WHERE name='jq'", originalPin)
	})
	cliMustExec(t, pool, "UPDATE tool_allowlist SET pinned_version='1.7' WHERE name='jq'")
}

func proveEvalCancelDelete(t *testing.T, pool *pgxpool.Pool, router http.Handler, owner uuid.UUID,
	token, path string, runID, workerID uuid.UUID, deleteFirst bool,
) {
	t.Helper()
	requireActiveEvalDeleteRefusal(t, bearerReq(router, http.MethodDelete, path, token))
	before := bearerReq(router, http.MethodGet, path, token)
	var active evalsvc.View
	if err := json.Unmarshal(before.Body.Bytes(), &active); before.Code != http.StatusOK || err != nil ||
		active.ID == uuid.Nil || active.Status != "running" || len(active.Trials) != 3 || active.Trials[0].Status != "running" ||
		active.Trials[0].RunID == nil || *active.Trials[0].RunID != runID {
		t.Fatalf("delete refusal changed the active eval: %d %s (err=%v)", before.Code, before.Body.String(), err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var requests sync.WaitGroup
	defer func() {
		cancel()
		_ = locker.Rollback(t.Context())
		requests.Wait()
	}()
	if err := store.New(locker).LockEvalOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	waitForRequests := func(want int) {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var count int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
				WHERE locktype='advisory' AND classid=1970955638 AND objsubid=2 AND NOT granted
				AND objid::bigint=(hashtext($1::uuid::text)::bigint & 4294967295)`, owner).Scan(&count)
			if err != nil {
				t.Fatalf("read waiters for %d requests: %v", want, err)
			}
			if count == want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("owner lock waiters = %d, want %d: %v", count, want, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	start := func(method, path string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		req := httptest.NewRequestWithContext(ctx, method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		requests.Go(func() {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			done <- rec
		})
		return done
	}
	var cancelled, deleted <-chan *httptest.ResponseRecorder
	if deleteFirst {
		deleted = start(http.MethodDelete, path)
		waitForRequests(1)
		cancelled = start(http.MethodPost, path+"/cancel")
	} else {
		cancelled = start(http.MethodPost, path+"/cancel")
		waitForRequests(1)
		deleted = start(http.MethodDelete, path)
	}
	waitForRequests(2)
	if err := locker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	await := func(result <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case rec := <-result:
			return rec
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	cancelResult, deleteResult := await(cancelled), await(deleted)
	if cancelResult.Code == http.StatusOK {
		var view evalsvc.View
		if err := json.Unmarshal(cancelResult.Body.Bytes(), &view); err != nil || view.Status != "cancelled" ||
			len(view.Trials) != 3 || view.Trials[0].Status != "cancelled" ||
			view.Trials[1].RunID != nil || view.Trials[2].RunID != nil {
			t.Fatalf("cancel response = %s, err=%v", cancelResult.Body.String(), err)
		}
	} else if deleteFirst || cancelResult.Code != http.StatusNotFound {
		// Cancel reads its response after commit. A following delete can win
		// that read, while the cancelled run still records the settlement.
		t.Fatalf("cancel = %d %s", cancelResult.Code, cancelResult.Body.String())
	}

	var settled bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(status='cancelled' AND finished_at IS NOT NULL
		AND claim_released_at IS NOT NULL AND released_worker_id=$2, false)
		FROM runs WHERE id=$1`, runID, workerID).Scan(&settled); err != nil || !settled {
		t.Fatalf("racing requests did not settle and release the trial: settled=%t err=%v", settled, err)
	}
	if deleteFirst {
		requireActiveEvalDeleteRefusal(t, deleteResult)
		deleteResult = bearerReq(router, http.MethodDelete, path, token)
	}
	if deleteResult.Code != http.StatusNoContent {
		t.Fatalf("terminal delete = %d %s", deleteResult.Code, deleteResult.Body.String())
	}
	if after := bearerReq(router, http.MethodGet, path, token); after.Code != http.StatusNotFound {
		t.Fatalf("deleted eval still visible: %d %s", after.Code, after.Body.String())
	}
	var trials int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM eval_trials WHERE eval_id=$1", active.ID).Scan(&trials); err != nil || trials != 0 {
		t.Fatalf("delete left %d trials: %v", trials, err)
	}
}

func requireActiveEvalDeleteRefusal(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var response struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); rec.Code != http.StatusConflict ||
		err != nil || response.Reason != "eval_state_conflict" {
		t.Fatalf("active delete = %d %s (err=%v)", rec.Code, rec.Body.String(), err)
	}
}

func proveEvalMaintenancePastLockedOwner(t *testing.T, svc *evalsvc.Service, pool *pgxpool.Pool, evalID uuid.UUID) {
	t.Helper()
	otherOwner := cliSeedUser(t, pool, false)
	otherRepo := cliSeedOwnedRepo(t, pool, otherOwner)
	blockedEval := uuid.New()
	// Put both fixtures at the front of the progress page, with the locked owner first.
	cliMustExec(t, pool, `INSERT INTO evals(id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,
		issue_body,issue_digest,base_sha,max_trials,admission_summary,status,created_at,confirmed_at)
		VALUES($1,$2,$3,'locked-progress',42,'issue','',repeat('a',64),repeat('b',40),1,'{}','running','2000-01-01',now())`,
		blockedEval, otherOwner, otherRepo)
	t.Cleanup(func() { cliMustExec(t, pool, "DELETE FROM evals WHERE id=$1", blockedEval) })
	cliMustExec(t, pool, "UPDATE evals SET created_at='2000-01-02' WHERE id=$1", evalID)

	ctx := t.Context()
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Rollback(ctx) }()
	if err := store.New(locker).LockEvalOwner(ctx, otherOwner); err != nil {
		t.Fatal(err)
	}
	if err := svc.Maintain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("maintenance did not report the blocked owner attempt: %v", err)
	}
	var status string
	if err := pool.QueryRow(ctx, "SELECT status FROM evals WHERE id=$1", evalID).Scan(&status); err != nil || status != "completed" {
		t.Fatalf("unrelated eval failed to progress with the other owner locked: status=%q err=%v", status, err)
	}
}
