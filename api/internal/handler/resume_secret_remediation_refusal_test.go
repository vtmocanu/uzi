package handler

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestSecretRemediationResumeRefusalCopy(t *testing.T) {
	const (
		s1 = "Before Cancel, check that the exported archive or the operator recovery contains the work you need."
		s2 = "After Cancel, remove every flagged value from the recovered work locally, including from every unpublished commit that would be pushed (not just the working tree), and verify the resulting history no longer contains any of them before publishing. Then continue from the clean result: push the cleaned branch, or start a new run. A new run for the same issue is refused while the held run is open."
	)
	id := uuid.MustParse("0b9f6c2e-3d4a-4f6b-9c1d-2e3f4a5b6c7d")
	msg := strings.Join(strings.Fields(secretRemediationResumeRefusal(id)), " ")
	if !strings.Contains(msg, "uzi run export "+id.String()) {
		t.Errorf("refusal lacks the export command: %s", msg)
	}
	i1 := strings.Index(msg, s1)
	if i1 < 0 {
		t.Fatalf("refusal lacks S1: %s", msg)
	}
	ic := strings.Index(msg[i1+len(s1):], "Cancel ends the run.")
	if ic < 0 {
		t.Fatalf("no Cancel ends the run. after S1: %s", msg)
	}
	if i2 := strings.Index(msg, s2); i2 <= i1+len(s1)+ic {
		t.Errorf("S2 missing or out of order: %s", msg)
	}
}
