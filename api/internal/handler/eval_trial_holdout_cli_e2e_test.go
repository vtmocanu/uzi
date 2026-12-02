package handler

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
)

type holdoutTrialExecutables struct {
	cli, acquisition                  string
	url, caFile, ownerToken, basePack string
}

func newHoldoutTrialExecutables(t *testing.T, router http.Handler, ownerToken, basePack string) holdoutTrialExecutables {
	t.Helper()
	h := holdoutTrialExecutables{
		cli:         os.Getenv("UZI_HOLDOUT_E2E_CLI"),
		acquisition: os.Getenv("UZI_HOLDOUT_E2E_ACQUISITION"),
		ownerToken:  ownerToken, basePack: basePack,
	}
	if h.cli == "" && h.acquisition == "" {
		return h
	}
	if h.cli != "" && !filepath.IsAbs(h.cli) {
		t.Fatal("UZI_HOLDOUT_E2E_CLI must name an absolute executable path")
	}
	if h.acquisition != "" && !filepath.IsAbs(h.acquisition) {
		t.Fatal("UZI_HOLDOUT_E2E_ACQUISITION must name an absolute test executable path")
	}
	server := httptest.NewTLSServer(router)
	t.Cleanup(server.Close)
	h.url = server.URL
	h.caFile = filepath.Join(t.TempDir(), "synthetic-api-ca.pem")
	if err := os.WriteFile(h.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h holdoutTrialExecutables) runTrialWorker(t *testing.T, placed *placedHoldoutRouteFixture, expectation string) {
	t.Helper()
	agentDir, err := filepath.Abs("../../../agent")
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "synthetic-join")
	if err := os.WriteFile(tokenFile, []byte(placed.token), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--import", "tsx", "test/fixtures/holdout-trial-route-driver.ts", //nolint:gosec // Fixed fixture with synthetic placement arguments.
		placed.provision.AttemptID.String(), placed.provision.RunID.String(), placed.provision.WorkerID.String(), placed.image, evalsvc.HoldoutTrialProfile)
	cmd.Dir = agentDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + os.Getenv("TMPDIR"),
		"UZI_API_URL=" + h.url,
		"NODE_EXTRA_CA_CERTS=" + h.caFile,
		"UZI_POD_UID=" + placed.podUID,
		"UZI_WORKER_TOKEN_FILE=" + tokenFile,
		"DOCKER_HOST=unix:///run/dind/docker.sock",
		"UZI_HOLDOUT_FIXTURE_ACQUISITION_BINARY=" + h.acquisition,
		"UZI_HOLDOUT_FIXTURE_ACQUISITION_ROOT=" + holdoutTrialPrivateDir(t),
		"UZI_HOLDOUT_FIXTURE_PACK=" + h.basePack,
		"UZI_HOLDOUT_FIXTURE_STAGE=" + holdoutTrialPrivateDir(t),
		"UZI_HOLDOUT_FIXTURE_EXPECTATION=" + expectation,
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("one-shot worker failed for %s: %v", expectation, err)
	}
}

func holdoutTrialPrivateDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "private")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (h holdoutTrialExecutables) assertReports(t *testing.T, id uuid.UUID, assertReport func([]byte)) {
	t.Helper()
	if h.cli == "" {
		return
	}
	configDir := t.TempDir()
	run := func(extra ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		args := append([]string{"eval", "report", id.String()}, extra...)
		cmd := exec.CommandContext(ctx, h.cli, args...) //nolint:gosec // Explicit test-built executable and fixed report command.
		cmd.Env = []string{
			"UZI_URL=" + h.url, "UZI_TOKEN=" + h.ownerToken, "SSL_CERT_FILE=" + h.caFile,
			"XDG_CONFIG_HOME=" + configDir, "TMPDIR=" + os.Getenv("TMPDIR"),
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("compiled CLI could not fetch the report: %v", err)
		}
		return out
	}
	assertReport(run("--json"))
	rendered := string(run())
	for _, private := range []string{holdoutTrialOverlay, holdoutTrialPrivateText, "Fixture.privateCheck", "synthetic-holdout-forge"} {
		if strings.Contains(rendered, private) {
			t.Fatal("CLI report exposed private holdout or source material")
		}
	}
	header, _, found := strings.Cut(rendered, "\nAdmission summary\n")
	if !found || !strings.Contains(header, id.String()) || !strings.Contains(header, "completed") {
		t.Fatal("CLI text report did not display the completed eval")
	}
	report := evalsvc.Report{View: evalsvc.View{ID: id, Status: "completed"}}
	decodeSection := func(title string, value any) {
		t.Helper()
		_, section, found := strings.Cut(rendered, "\n"+title+"\n")
		if !found || json.NewDecoder(strings.NewReader(section)).Decode(value) != nil {
			t.Fatalf("CLI text report omitted a decodable %q section", title)
		}
	}
	decodeSection("Trials", &report.Trials)
	decodeSection("Candidate outcomes", &report.Counts)
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	assertReport(raw)
}
