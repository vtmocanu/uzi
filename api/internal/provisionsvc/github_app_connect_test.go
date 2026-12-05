package provisionsvc

import (
	"bytes"
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgecred"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
)

// This is an opaque canary, not a usable App key. Driver verification is injected so the test
// reaches only the connect path's storage and guard behavior.
const connectAppDocument = `{"auth_type":"github_app","app_id":"42","installation_id":73,"private_key":"opaque-connect-canary","repositories":["widgets"]}`

func appConnectService(t *testing.T, st *fakeStore, g *fakeGuard) (*Service, *secretbox.Box) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeForge{identity: forge.BotIdentity{Username: "uzi-app[bot]", ForgeUserID: 9}}
	forges := forgesvc.NewWithForgeBuilder(nil, box, time.Second, nil, func(forge.Type, string, string, time.Duration) (forge.Forge, error) { return f, nil })
	return New(st, forges, g, allowAll), box
}

// A connected App must be stored in its own sealed form: readable only through forgecred, never
// through the legacy PAT box, and never as plaintext key material.
func TestConnectForgeStoresAppCredentialInItsOwnEnvelope(t *testing.T) {
	for name, connect := range map[string]func(*Service, *fakeStore) error{
		"upsert": func(s *Service, _ *fakeStore) error {
			_, err := s.ConnectForge(context.Background(), uuid.New(), "github", "https://github.com", connectAppDocument)
			return err
		},
		"create_only": func(s *Service, _ *fakeStore) error {
			_, created, err := s.ConnectForgeCreateOnly(context.Background(), uuid.New(), "github", "https://github.com", connectAppDocument)
			if err == nil && !created {
				t.Fatal("a fresh App connection was not created")
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			st := &fakeStore{}
			svc, box := appConnectService(t, st, &fakeGuard{})
			if err := connect(svc, st); err != nil {
				t.Fatalf("connect: %v", err)
			}
			var sealed []byte
			var username string
			if st.conn != nil {
				sealed, username = st.conn.TokenCiphertext, st.conn.BotUsername
			} else if st.created != nil {
				sealed, username = st.created.TokenCiphertext, st.created.BotUsername
			}
			if len(sealed) == 0 || username != "uzi-app[bot]" {
				t.Fatalf("connection not stored with the verified bot identity (user %q)", username)
			}
			if bytes.Contains(sealed, []byte("opaque-connect-canary")) {
				t.Fatal("App key was stored without encryption")
			}
			plain, err := forgecred.Open(box, sealed)
			if err != nil || string(plain) != connectAppDocument {
				t.Fatalf("stored App envelope does not open through forgecred: %v", err)
			}
		})
	}
}

// An over-privileged App token blocks the save exactly like an over-privileged PAT.
func TestConnectForgeRefusesOverPrivilegedAppToken(t *testing.T) {
	st := &fakeStore{}
	svc, _ := appConnectService(t, st, &fakeGuard{violations: []string{"token can administer the repository"}})
	_, err := svc.ConnectForge(context.Background(), uuid.New(), "github", "https://github.com", connectAppDocument)
	if pe := asProvisionError(t, err); pe.Kind != KindOverPrivileged {
		t.Fatalf("kind = %v, want KindOverPrivileged", pe.Kind)
	}
	if st.conn != nil {
		t.Fatal("an over-privileged App token was stored")
	}
}
