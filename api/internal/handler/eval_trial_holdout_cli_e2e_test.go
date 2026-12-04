package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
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

const holdoutTrialDependency = "fixture-package-v1"

type holdoutTrialExecutables struct {
	cli, acquisition                  string
	url, caFile, ownerToken, basePack string
	offlineImages, dataDir            string
}

func newHoldoutTrialExecutables(t *testing.T, router http.Handler, ownerToken, basePack, image, missingImage string) holdoutTrialExecutables {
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
	h.offlineImages = t.TempDir()
	h.dataDir = t.TempDir()
	data, err := os.OpenRoot(h.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	if err := data.Mkdir("repos", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := data.WriteFile("repos/public-probe", []byte("public cache marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{image, missingImage} {
		if err := os.Mkdir(filepath.Join(h.offlineImages, digest), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const packageContents = "offline package v1\n"
	packagePath := filepath.Join(h.offlineImages, image, holdoutTrialDependency)
	if err := os.WriteFile(packagePath, []byte(packageContents), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The production Git cache is rooted at UZI_DATA_DIR/repos. Check
		// the fixture's normal data root and the retained offline tool seed.
		dirs := []struct{ root, path, want string }{
			{h.dataDir, ".", "repos"},
			{h.dataDir, "repos", "public-probe"},
			{h.offlineImages, image, holdoutTrialDependency},
			{h.offlineImages, missingImage, ""},
		}
		for _, dir := range dirs {
			root, err := os.OpenRoot(dir.root)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := fs.ReadDir(root.FS(), dir.path)
			_ = root.Close()
			if err != nil || dir.want == "" && len(entries) != 0 ||
				dir.want != "" && (len(entries) != 1 || entries[0].Name() != dir.want) {
				t.Fatal("holdout changed the normal data root or retained offline package seed")
			}
		}
		dependency, err := os.ReadFile(packagePath) // #nosec G304 -- fixed fixture package path inside this test's private offline image directory.
		if err != nil || string(dependency) != packageContents {
			t.Fatal("holdout changed the retained offline package seed")
		}
		probe, err := data.ReadFile("repos/public-probe")
		if err != nil || string(probe) != "public cache marker" {
			t.Fatal("holdout changed the normal Git cache marker")
		}
	})
	server := httptest.NewTLSServer(router)
	t.Cleanup(server.Close)
	h.url = server.URL
	h.caFile = filepath.Join(t.TempDir(), "synthetic-api-ca.pem")
	if err := os.WriteFile(h.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h holdoutTrialExecutables) runWorker(t *testing.T, placed *placedHoldoutRouteFixture, expectation, baseTree string) {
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
	driver := "test/fixtures/holdout-route-driver.ts"
	if baseTree == "" {
		driver = "test/fixtures/holdout-trial-route-driver.ts"
	}
	args := []string{"--import", "tsx", driver,
		placed.provision.AttemptID.String(), placed.provision.RunID.String(), placed.provision.WorkerID.String(), placed.image}
	if baseTree == "" {
		args = append(args, evalsvc.HoldoutTrialProfile)
	}
	cmd := exec.CommandContext(ctx, "node", args...) //nolint:gosec // Fixed fixture with synthetic placement arguments.
	cmd.Dir = agentDir
	acquisitionDir, stageDir := holdoutTrialPrivateDir(t), holdoutTrialPrivateDir(t)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"UZI_DATA_DIR=" + h.dataDir,
		"TMPDIR=" + os.Getenv("TMPDIR"),
		"UZI_API_URL=" + h.url,
		"NODE_EXTRA_CA_CERTS=" + h.caFile,
		"UZI_POD_UID=" + placed.podUID,
		"UZI_WORKER_TOKEN_FILE=" + tokenFile,
		"DOCKER_HOST=unix:///run/dind/docker.sock",
		"UZI_HOLDOUT_FIXTURE_ACQUISITION_BINARY=" + h.acquisition,
		"UZI_HOLDOUT_FIXTURE_ACQUISITION_ROOT=" + acquisitionDir,
		"UZI_HOLDOUT_FIXTURE_PACK=" + h.basePack,
		"UZI_HOLDOUT_FIXTURE_STAGE=" + stageDir,
		"UZI_HOLDOUT_FIXTURE_OFFLINE_IMAGES=" + h.offlineImages,
		"UZI_HOLDOUT_FIXTURE_EXPECTATION=" + expectation,
	}
	if baseTree != "" {
		cmd.Env = append(cmd.Env, "UZI_HOLDOUT_FIXTURE_BASE_TREE="+baseTree)
	}
	out, err := cmd.CombinedOutput()
	assertNoHoldoutModelInput(t, "worker logs", out)
	assertNoHoldoutSourceCredential(t, "worker logs", out)
	if err != nil {
		t.Fatalf("one-shot worker failed for %s: %v\n%s", expectation, err, out)
	}
	t.Logf("Node worker produced %s from the reconstructed fixture", expectation)
	// Simulate removal of this attempt's local volumes before the fake
	// controller acknowledges their deletion.
	for _, dir := range []string{acquisitionDir, stageDir} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt volume remains after fixture teardown: %v", err)
		}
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
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		assertNoHoldoutModelInput(t, "CLI report stderr", stderr.Bytes())
		assertNoHoldoutSourceCredential(t, "CLI report stderr", stderr.Bytes())
		if err != nil {
			t.Fatalf("compiled CLI could not fetch the report: %v", err)
		}
		return out
	}
	assertReport(run("--json"))
	rendered := string(run())
	t.Log("compiled CLI retrieved the joined report in text and JSON")
	assertNoHoldoutModelInput(t, "CLI text report", []byte(rendered))
	assertNoHoldoutSourceCredential(t, "CLI text report", []byte(rendered))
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
