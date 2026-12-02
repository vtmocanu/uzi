package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
)

type holdoutCLIRouteHarness struct {
	url    string
	caFile string
	queued <-chan *httptest.ResponseRecorder
	done   <-chan holdoutCLIOutput
}

type holdoutCLIOutput struct {
	stdout []byte
	err    error
}

// The default LiveDB fixture exercises all routes in process. The opt-in
// executable proof drives the same mounted routes with the compiled CLI and
// the real one-shot worker using fake acquisition, staging and Docker.
func startHoldoutCLIRouteHarness(t *testing.T, router http.Handler, ownerPath, token string, evalID uuid.UUID) *holdoutCLIRouteHarness {
	t.Helper()
	binary := os.Getenv("UZI_HOLDOUT_E2E_CLI")
	if binary == "" {
		return nil
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("UZI_HOLDOUT_E2E_CLI must name an absolute executable path")
	}
	queued := make(chan *httptest.ResponseRecorder, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != ownerPath+"/verify" {
			router.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		for header, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(header, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		select {
		case queued <- rec:
		default:
		}
	}))
	t.Cleanup(server.Close)
	caFile := filepath.Join(t.TempDir(), "synthetic-api-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	t.Cleanup(cancel)
	done := make(chan holdoutCLIOutput, 1)
	cmd := exec.CommandContext(ctx, binary, "eval", "holdout", "verify", evalID.String(), "--json") //nolint:gosec // Explicit test-built executable and fixed synthetic command.
	cmd.Env = []string{"UZI_URL=" + server.URL, "UZI_TOKEN=" + token, "SSL_CERT_FILE=" + caFile, "XDG_CONFIG_HOME=" + t.TempDir(), "TMPDIR=" + os.Getenv("TMPDIR")}
	go func() {
		out, err := cmd.Output()
		done <- holdoutCLIOutput{stdout: out, err: err}
	}()
	return &holdoutCLIRouteHarness{url: server.URL, caFile: caFile, queued: queued, done: done}
}

func (h *holdoutCLIRouteHarness) obtainQueue(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-h.queued:
		return rec
	case <-h.done:
		t.Fatal("compiled CLI exited before queuing verification")
	case <-time.After(20 * time.Second):
		t.Fatal("compiled CLI did not queue verification in time")
	}
	return nil
}

type baseHoldoutDriverInput struct {
	sha               string
	missingDependency bool
}

func (h *holdoutCLIRouteHarness) runWorker(t *testing.T, attempt, run, worker uuid.UUID, image, token, podUID string, inputs ...baseHoldoutDriverInput) {
	t.Helper()
	agentDir, err := filepath.Abs("../../../agent")
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "synthetic-join")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--import", "tsx", "test/fixtures/holdout-route-driver.ts", //nolint:gosec // Fixed fixture and server-generated synthetic coordinates.
		attempt.String(), run.String(), worker.String(), image)
	cmd.Dir = agentDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + os.Getenv("TMPDIR"),
		"UZI_API_URL=" + h.url,
		"NODE_EXTRA_CA_CERTS=" + h.caFile,
		"UZI_POD_UID=" + podUID,
		"UZI_WORKER_TOKEN_FILE=" + tokenFile,
		"DOCKER_HOST=unix:///run/dind/docker.sock",
	}
	if len(inputs) == 1 {
		cmd.Env = append(cmd.Env, "UZI_HOLDOUT_FIXTURE_BASE_SHA="+inputs[0].sha)
		if inputs[0].missingDependency {
			cmd.Env = append(cmd.Env, "UZI_HOLDOUT_FIXTURE_MISSING_DEPENDENCY=1")
		}
	}
	if err := cmd.Run(); err != nil {
		t.Fatal("fake-backed one-shot worker did not report success")
	}
}

func (h *holdoutCLIRouteHarness) wantMissingDependency(t *testing.T) {
	t.Helper()
	select {
	case done := <-h.done:
		var exit *exec.ExitError
		if !errors.As(done.err, &exit) || !bytes.Contains(exit.Stderr, []byte("base_setup_failed: choose an approved image with the base's offline prerequisites")) {
			t.Fatal("compiled CLI did not explain how to choose offline base prerequisites")
		}
		t.Log("compiled CLI returned the approved-image guidance for the real worker's base setup refusal")
	case <-time.After(20 * time.Second):
		t.Fatal("compiled CLI did not receive the terminal base setup result")
	}
}

func (h *holdoutCLIRouteHarness) wantReceipt(t *testing.T, expected evalsvc.HoldoutMetadata) {
	t.Helper()
	select {
	case done := <-h.done:
		var got evalsvc.HoldoutMetadata
		if done.err != nil || json.Unmarshal(done.stdout, &got) != nil || got.AttemptID == nil ||
			expected.AttemptID == nil || *got.AttemptID != *expected.AttemptID || got.Version != expected.Version ||
			got.Revision != expected.Revision || got.BaseSHA != expected.BaseSHA ||
			got.BundleDigest != expected.BundleDigest || got.ImageDigest != expected.ImageDigest ||
			got.Verification != "red" || got.ElapsedMS == nil || expected.ElapsedMS == nil || *got.ElapsedMS != *expected.ElapsedMS ||
			bytes.Contains(done.stdout, []byte("private <fixture>")) || bytes.Contains(done.stdout, []byte("Fixture.Red")) ||
			bytes.Contains(done.stdout, []byte("holdout_test.go")) {
			t.Fatal("compiled CLI did not return the pinned, sanitized red receipt")
		}
		t.Log("compiled CLI queued verification and returned the exact sanitized red receipt through the TLS route and fake-backed worker")
	case <-time.After(20 * time.Second):
		t.Fatal("compiled CLI did not receive the terminal holdout receipt")
	}
}
