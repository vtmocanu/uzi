package workersvc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgecred"
)

// budgetAppFixture binds a fresh App connection (its own key, so no cached provider) to a fake
// GitHub App API that answers each request after delay, and returns the mint counter.
func budgetAppFixture(t *testing.T, delay time.Duration) (*Service, *prerequisiteMemory, *atomic.Int32) {
	t.Helper()
	s, m, _, _ := newPrerequisiteMemory(t, 1)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	envelope, err := json.Marshal(map[string]any{
		"auth_type": "github_app", "app_id": "42", "installation_id": 73,
		"private_key": privateKey, "repositories": []string{"widgets"},
	})
	if err != nil {
		t.Fatal(err)
	}
	permissions := map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read", "actions": "read", "checks": "read", "statuses": "read"}
	var mints atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		var out any
		switch r.URL.Path {
		case "/app":
			out = map[string]any{"id": 42, "slug": "fixture-app"}
		case "/app/installations/73":
			out = map[string]any{"app_id": 42, "id": 73}
		case "/app/installations/73/access_tokens":
			mints.Add(1)
			out = map[string]any{"token": "ghs_" + "budget-fixture", "expires_at": time.Now().Add(time.Hour), "permissions": permissions,
				"repositories": []map[string]any{{"name": "widgets", "full_name": "acme/widgets", "id": 1}}}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	forge.SetGitHubAppAPIForTesting(t, srv.URL)
	sealed, err := forgecred.Seal(s.box, string(envelope))
	if err != nil {
		t.Fatal(err)
	}
	m.conn.TokenCiphertext = sealed
	m.conn.ForgeType = "github"
	m.conn.BaseUrl = "https://github.com"
	m.repo.PathWithNamespace = "acme/widgets"
	m.repo.ForgeProjectID = 1
	m.repo.WebUrl = "https://github.com/acme/widgets"
	return s, m, &mints
}

// A cold App mint is several sequential GitHub requests. It must get the item budget less the
// marker reserve, not the 500 ms database timeout, or every cold attempt retries until the
// attempts run out.
func TestPrerequisiteBindingGivesAColdMintTheItemBudget(t *testing.T) {
	s, m, mints := budgetAppFixture(t, 300*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), prerequisiteItemBudget)
	defer cancel()
	b, err := s.prerequisiteBinding(ctx, m, m.row, true)
	if err != nil {
		t.Fatalf("a cold mint slower than the DB timeout but inside the item budget failed: %v", err)
	}
	if b.pat == "" || mints.Load() != 1 {
		t.Fatalf("binding pat = %q after %d mints, want one minted token", b.pat, mints.Load())
	}
}

// The resolution must stop early enough to leave the marker reserve: with less item budget
// than that reserve, nothing is minted and the binding fails, so no ref is prepared.
func TestPrerequisiteBindingKeepsTheMarkerReserve(t *testing.T) {
	s, m, mints := budgetAppFixture(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), prerequisiteMarkerReserve-100*time.Millisecond)
	defer cancel()
	b, err := s.prerequisiteBinding(ctx, m, m.row, true)
	if err == nil || b.pat != "" {
		t.Fatalf("binding resolved inside the marker reserve: pat=%q err=%v", b.pat, err)
	}
	if mints.Load() != 0 {
		t.Fatalf("a token was minted with no budget left outside the marker reserve (%d mints)", mints.Load())
	}
}

// A cancelled item context ends the resolution with no token.
func TestPrerequisiteBindingStopsOnCancellation(t *testing.T) {
	s, m, mints := budgetAppFixture(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b, err := s.prerequisiteBinding(ctx, m, m.row, true)
	if err == nil || b.pat != "" || mints.Load() != 0 {
		t.Fatalf("cancelled binding: pat=%q err=%v mints=%d, want an error and no mint", b.pat, err, mints.Load())
	}
}
