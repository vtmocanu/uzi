package workersvc

import (
	"errors"
	"testing"
)

// The HTTP 400 carries Error(), so its text is pinned to the pre-typed wording.
func TestAnswerTotalTooLongErrorKeepsLegacyText(t *testing.T) {
	err := error(&AnswerTotalTooLongError{Total: 40250, Limit: 40000, Largest: 2, Count: 3})
	want := "invalid answer: answers total 40250 runes, over the 40000-rune limit (largest is answer 2 of 3); shorten and resend"
	if err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, ErrInvalidAnswer) {
		t.Fatal("must satisfy errors.Is(ErrInvalidAnswer)")
	}
}
