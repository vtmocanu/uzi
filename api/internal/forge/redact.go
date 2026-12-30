package forge

import (
	"errors"
	"slices"
	"strings"
)

// redactPlaceholder replaces any occurrence of a secret in a string.
const redactPlaceholder = "[REDACTED]"

// redactor scrubs known secret values (the PAT, and by extension the
// Authorization/PRIVATE-TOKEN header content) out of any string before it can
// reach a log line or a returned error. A driver wraps every error it surfaces
// through redact, so even if the underlying client ever embedded the token in a
// message, it would not escape the package.
type redactor struct {
	secrets        []string
	dynamicSecrets func() []string
}

// newRedactor builds a redactor for the given secrets. Empty and very short
// secrets are ignored: redacting a 1-2 char string would mangle unrelated
// output, and a real PAT is always long.
func newRedactor(secrets ...string) redactor {
	var kept []string
	for _, s := range secrets {
		if len(s) >= 8 {
			kept = append(kept, s)
		}
	}
	return redactor{secrets: kept}
}

// string returns s with every known secret replaced by the placeholder.
func (r redactor) string(s string) string {
	secrets := r.secrets
	if r.dynamicSecrets != nil {
		secrets = append(slices.Clone(secrets), r.dynamicSecrets()...)
	}
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, redactPlaceholder)
	}
	return s
}

// error classifies err before scrubbing its message and severing its chain.
// Returns nil for a nil error. The wrapped error deliberately does NOT
// implement Unwrap: the whole point is to sever access to the original message,
// which might contain the token; callers get a clean string and the redacted
// text is authoritative.
func (r redactor) error(err error) error {
	return r.errorStatus(err, 0)
}

func (r redactor) errorStatus(err error, status int) error {
	if err == nil {
		return nil
	}
	var budget *CIReadBudgetError
	if errors.As(err, &budget) {
		return &CIReadBudgetError{reason: budget.reason}
	}
	var tooLarge *ResponseTooLargeError
	if errors.As(err, &tooLarge) {
		return tooLarge.safeCopy()
	}
	if errors.Is(err, ErrResponseTooLarge) {
		return &ResponseTooLargeError{}
	}
	class := classifyError(err, status)
	return &classifiedError{message: r.string(err.Error()), class: class}
}

// logTail returns the last maxBytes of a job log with every known secret replaced.
// It redacts the whole body before cutting: the redactor matches whole secrets, so
// cutting first could split a secret and return its remainder unscrubbed. maxBytes
// <= 0 returns the whole redacted log. The cut may land mid-rune; leading UTF-8
// continuation bytes are dropped so the tail stays valid UTF-8 ("at most maxBytes"
// tolerates dropping a few).
func (r redactor) logTail(data []byte, maxBytes int) string {
	s := r.string(string(data))
	if maxBytes > 0 && len(s) > maxBytes {
		s = s[len(s)-maxBytes:]
		for len(s) > 0 && s[0]&0xC0 == 0x80 {
			s = s[1:]
		}
	}
	return s
}
