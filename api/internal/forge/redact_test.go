package forge

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

const fakePAT = "glpat-AbCdEf0123456789xyz"

func TestRedactorScrubsSecretFromString(t *testing.T) {
	r := newRedactor(fakePAT)
	in := "GET https://gitlab.example.com/api/v4/user with PRIVATE-TOKEN: " + fakePAT + " failed"
	got := r.string(in)
	if strings.Contains(got, fakePAT) {
		t.Fatalf("redacted string still contains the PAT: %q", got)
	}
	if !strings.Contains(got, redactPlaceholder) {
		t.Fatalf("expected placeholder in %q", got)
	}
}

func TestRedactorScrubsSecretFromError(t *testing.T) {
	r := newRedactor(fakePAT)
	// Simulate an error whose message embeds the token (worst case).
	orig := fmt.Errorf("request failed: token=%s", fakePAT)
	red := r.error(orig)
	if strings.Contains(red.Error(), fakePAT) {
		t.Fatalf("redacted error still leaks the PAT: %q", red.Error())
	}
	if !strings.Contains(red.Error(), redactPlaceholder) {
		t.Fatalf("expected placeholder in %q", red.Error())
	}
}

func TestRedactorErrorNilPassthrough(t *testing.T) {
	if err := newRedactor(fakePAT).error(nil); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

func TestRedactorIgnoresShortSecrets(t *testing.T) {
	// A 3-char "secret" must not be redacted, or it would mangle ordinary text.
	r := newRedactor("abc")
	const s = "the abc quick brown fox"
	if got := r.string(s); got != s {
		t.Fatalf("short secret should be ignored, got %q", got)
	}
}

func TestRedactorDoesNotExposeOriginalViaUnwrap(t *testing.T) {
	r := newRedactor(fakePAT)
	orig := fmt.Errorf("leak %s", fakePAT)
	red := r.error(orig)
	// Unwrapping must not reach the original (which still holds the token).
	if unwrapped := errors.Unwrap(red); unwrapped != nil && strings.Contains(unwrapped.Error(), fakePAT) {
		t.Fatal("Unwrap exposed the original error carrying the PAT")
	}
}

// straddleToken is a synthetic, token-shaped fixture with no provider prefix; it has
// never been a credential.
const straddleToken = "straddle-secret-0123456789abcdef" //gitleaks:allow synthetic fixture for the redact-before-cut regression, never a real credential

// straddleLog returns a job log that prints straddleToken and a maxBytes whose cut,
// applied to the raw log, would land three bytes into the token.
func straddleLog() (log string, maxBytes int) {
	const suffix = " <- printed by a hostile step\nFATAL: done\n"
	log = strings.Repeat("noise\n", 50) + "TOKEN=" + straddleToken + suffix
	return log, len(straddleToken) - 3 + len(suffix)
}

// assertNoStraddleFragment fails when any part of straddleToken longer than its
// cut-away head survives in a log tail.
func assertNoStraddleFragment(t *testing.T, tail string, maxBytes int) {
	t.Helper()
	if len(tail) > maxBytes {
		t.Fatalf("log tail is %d bytes, over maxBytes %d", len(tail), maxBytes)
	}
	if strings.Contains(tail, straddleToken[3:]) || strings.Contains(tail, straddleToken[len(straddleToken)-12:]) {
		t.Fatalf("log tail kept part of the token across the cut: %q", tail)
	}
	if !strings.HasSuffix(tail, "FATAL: done\n") {
		t.Fatalf("log tail lost the end of the log: %q", tail)
	}
}

func TestRedactorLogTailRedactsBeforeCutting(t *testing.T) {
	log, maxBytes := straddleLog()
	got := newRedactor(straddleToken).logTail([]byte(log), maxBytes)
	assertNoStraddleFragment(t, got, maxBytes)
	if whole := newRedactor(straddleToken).logTail([]byte(log), 0); strings.Contains(whole, straddleToken) || !strings.HasPrefix(whole, "noise\n") {
		t.Fatalf("maxBytes <= 0 must return the whole log, redacted: %q", whole)
	}
}
