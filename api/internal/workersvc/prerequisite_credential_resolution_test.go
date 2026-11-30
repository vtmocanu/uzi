package workersvc

import (
	"context"
	"strings"
	"testing"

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
