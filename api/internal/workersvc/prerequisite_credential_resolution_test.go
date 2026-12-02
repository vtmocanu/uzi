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
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgecred"
)

// A prerequisite closure decrypts the stored connection and hands the result to
// the push broker as a PAT for HTTP Basic auth. For an App connection the stored
// value is the JSON envelope holding the App PRIVATE KEY, so passing the decrypted
// document straight through sends a PEM to the git transport. The binding must
// resolve that envelope into an installation token first.
//
// The test fails if the binding returns PEM or envelope material as the PAT, and
// it fails if the code reaches the broker without attempting a resolution at all.
func TestPrerequisiteBindingNeverHandsAKeyToTheBroker(t *testing.T) {
	s, m, _, _ := newPrerequisiteMemory(t, 1)

	// Built from parts so no PEM header literal lands in the repository; the
	// scanner treats a bare BEGIN/END pair as key material.
	begin := "-" + "----BEGIN " + "PRIVATE KEY" + "-" + "----"
	end := "-" + "----END " + "PRIVATE KEY" + "-" + "----"
	envelope := `{"auth_type":"github_app","app_id":"123456","installation_id":789,` +
		`"private_key":"` + begin + `\nMIIEvQIBADANBg\n` + end + `",` +
		`"repositories":["widgets"]}`

	// Seal through the real write path: an App envelope must be domain-separated,
	// and forgecred.Open rejects a legacy-sealed one.
	sealed, err := forgecred.Seal(s.box, envelope)
	if err != nil {
		t.Fatal(err)
	}
	m.conn.TokenCiphertext = sealed
	m.conn.ForgeType = "github"
	m.conn.BaseUrl = "https://github.com"

	b, err := s.prerequisiteBinding(context.Background(), m, m.row, true)
	if err != nil {
		// Refusing is a correct outcome when the App cannot be resolved offline, but
		// it must be a refusal AFTER decryption, not an inability to decrypt. A
		// blanket error would mask a broken test, so pin the specific one.
		if strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Fatalf("error text carried the private key: %v", err)
		}
		if !strings.Contains(err.Error(), "could not be resolved") {
			t.Fatalf("binding failed before reaching the resolver (%v); the envelope must decrypt first", err)
		}
		// The key was decrypted and deliberately not passed on. That is the property
		// under test: the old code would have returned the envelope as the PAT.
		if b.pat != "" {
			t.Fatalf("binding errored but still populated the PAT: %q", b.pat)
		}
		return
	}

	// Reaching here means a PAT was produced. It must be a token, never the
	// decrypted envelope.
	for _, forbidden := range []string{"PRIVATE KEY", "BEGIN", `"auth_type"`, `"private_key"`} {
		if strings.Contains(b.pat, forbidden) {
			t.Fatalf("binding handed %q to the broker (pat=%q)", forbidden, b.pat)
		}
	}
	if b.pat == envelope {
		t.Fatalf("binding handed the raw App envelope to the broker")
	}
}

// The PAT path must be untouched by the resolver: a plain token short-circuits to
// itself, so an ordinary connection still puts exactly what was stored on the wire.
func TestPrerequisiteBindingPassesAPATThroughUnchanged(t *testing.T) {
	s, m, _, _ := newPrerequisiteMemory(t, 1)

	// Assembled so the classic-token prefix is not a literal in the tree.
	const pat = "ghp" + "_thisIsAFixtureTokenNotReal0000000000"
	sealed, err := forgecred.Seal(s.box, pat)
	if err != nil {
		t.Fatal(err)
	}
	m.conn.TokenCiphertext = sealed
	m.conn.ForgeType = "github"
	m.conn.BaseUrl = "https://github.com"

	b, err := s.prerequisiteBinding(context.Background(), m, m.row, true)
	if err != nil {
		t.Fatalf("a stored PAT should bind without a resolver call: %v", err)
	}
	if b.pat != pat {
		t.Fatalf("binding = %q, want the stored PAT unchanged", b.pat)
	}
}

// A successful App exchange is the only way an App connection reaches the push broker, so the
// binding must hand over the minted installation token and nothing from the stored envelope.
func TestPrerequisiteBindingHandsTheBrokerAMintedInstallationToken(t *testing.T) {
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

	const minted = "ghs_" + "prerequisite-broker-fixture"
	permissions := map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read", "actions": "read", "checks": "read", "statuses": "read", "administration": "read"}
	var mints int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch r.URL.Path {
		case "/app":
			out = map[string]any{"id": 42, "slug": "fixture-app"}
		case "/app/installations/73":
			out = map[string]any{"app_id": 42, "id": 73}
		case "/app/installations/73/access_tokens":
			mints++
			var body struct {
				RepositoryIDs []int64 `json:"repository_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.RepositoryIDs) != 1 || body.RepositoryIDs[0] != 1 {
				t.Errorf("the broker token must be minted for the run's repository ID, got %v (%v)", body.RepositoryIDs, err)
			}
			out = map[string]any{"token": minted, "expires_at": time.Now().Add(time.Hour), "permissions": permissions,
				"repositories": []map[string]any{{"name": "widgets", "full_name": "acme/widgets", "id": 1}}}
		default:
			t.Errorf("unexpected App endpoint %s", r.URL.Path)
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

	b, err := s.prerequisiteBinding(context.Background(), m, m.row, true)
	if err != nil {
		t.Fatalf("a valid App connection did not bind: %v", err)
	}
	if mints != 1 || b.pat != minted {
		t.Fatalf("binding pat = %q after %d mints, want the minted installation token", b.pat, mints)
	}
	for _, forbidden := range []string{"PRIVATE KEY", `"private_key"`, `"auth_type"`} {
		if strings.Contains(b.pat, forbidden) {
			t.Fatalf("binding handed %q to the broker", forbidden)
		}
	}
}
