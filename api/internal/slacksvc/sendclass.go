package slacksvc

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"strings"

	"github.com/slack-go/slack"
)

// Send classification for a scheduled post (PRD #4850 module 6): did Slack possibly accept the
// message? The scheduler retries a DEFINITE failure (a bounded number of times) and never re-sends
// an AMBIGUOUS one, because a second send could post the same summary twice.
//
// The guarantee is stated in Slack's terms: at most one message accepted for posting per claim. It
// leans on the scheduled transport (HTTP/1.1, redirects not followed, see newScheduledHTTPClient):
// net/http's own re-send rule (persistConn.shouldRetryRequest, read in the toolchain's source) retries
// only on a reused connection and only when nothing was written or the request is replayable, which a
// chat.postMessage POST is not. The tests count the request bodies a server receives for a dropped
// connection, a 307 and a 5xx; a retry on a reused idle connection that closed before the write is
// not exercised by any test. Only the failures listed in classifySend are called definite.

// SendOutcome is how a failed scheduled post is treated.
type SendOutcome int

const (
	// SendAmbiguous: Slack may have accepted the message. Never re-send. It is the zero value, so
	// an error nobody classified is ambiguous.
	SendAmbiguous SendOutcome = iota
	// SendDefinite: the message was not accepted; the send may be attempted again.
	SendDefinite
)

// SendError is the error PostScheduled returns: the underlying error plus what it means for a
// re-send. A pacer refusal is a definite failure that can also be told apart from the others with
// errors.Is(err, ErrScheduledPaceRefused): no request was made at all, so the scheduler gives the
// attempt back instead of burning it.
type SendError struct {
	Outcome SendOutcome
	Err     error
}

func (e *SendError) Error() string { return e.Err.Error() }

// Unwrap exposes the underlying error to errors.Is and errors.As (slack.RateLimitedError,
// ErrScheduledPaceRefused, net errors).
func (e *SendError) Unwrap() error { return e.Err }

// IsDefiniteSendFailure reports whether err, from PostScheduled, is a definite failure (including a
// pacer refusal). An error that is not a *SendError is ambiguous.
func IsDefiniteSendFailure(err error) bool {
	var se *SendError
	return errors.As(err, &se) && se.Outcome == SendDefinite
}

// definiteSlackErrors are the ok:false codes that mean Slack refused the call outright.
var definiteSlackErrors = map[string]struct{}{
	"rate_limited":      {},
	"invalid_auth":      {},
	"account_inactive":  {},
	"channel_not_found": {},
	"not_in_channel":    {},
	"is_archived":       {},
	"invalid_blocks":    {},
	"msg_too_long":      {},
	"no_text":           {},
	"invalid_arguments": {},
}

// classifySend decides the outcome of a failed scheduled post. wrote is whether the request-written
// hook fired on ANY call (whatever its Err) or any response byte arrived, i.e. whether request bytes
// may have left the process.
//
// DEFINITE only for: a pacer refusal; HTTP 429; an ok:false answer whose code is in
// definiteSlackErrors; and, while wrote is false, a recognised pre-write failure (isPreWriteFailure).
// Everything else is ambiguous: timeouts, resets, 5xx, 3xx, internal_error, fatal_error,
// request_timeout, service_unavailable, an unknown code, and an unrecognised error with wrote unset.
func classifySend(err error, wrote bool) SendOutcome {
	switch {
	case errors.Is(err, ErrScheduledPaceRefused):
		return SendDefinite
	case isHTTP429(err):
		return SendDefinite
	case isDefiniteSlackError(err):
		return SendDefinite
	case !wrote && isPreWriteFailure(err):
		return SendDefinite
	}
	return SendAmbiguous
}

func isHTTP429(err error) bool {
	var rl *slack.RateLimitedError
	var sc slack.StatusCodeError
	var scp *slack.StatusCodeError
	return errors.As(err, &rl) ||
		errors.As(err, &sc) && sc.Code == statusCodeTooMany ||
		errors.As(err, &scp) && scp.Code == statusCodeTooMany
}

func isDefiniteSlackError(err error) bool {
	var se slack.SlackErrorResponse
	var sep *slack.SlackErrorResponse
	switch {
	case errors.As(err, &se):
		_, ok := definiteSlackErrors[se.Err]
		return ok
	case errors.As(err, &sep):
		_, ok := definiteSlackErrors[sep.Err]
		return ok
	}
	return false
}

// proxyConnectError is what the scheduled transport's OnProxyConnectResponse hook returns for a
// proxy that answered CONNECT with anything but 200: net/http's own error for it is an untyped
// text, which could not be recognised.
type proxyConnectError struct{ status string }

func (e *proxyConnectError) Error() string { return "proxy CONNECT refused: " + e.status }

// isPreWriteFailure recognises the failures that happen before any request byte is written: a name
// that does not resolve, a dial (or a dial to the proxy) that fails, a proxy that refuses CONNECT,
// and a TLS handshake that fails. It is only consulted while the request-written hook has not
// fired. A token read error never reaches it: PostScheduled returns that as definite directly.
func isPreWriteFailure(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) {
		switch op.Op {
		case "dial", "proxyconnect", "remote error": // "remote error": a TLS alert during the handshake
			return true
		}
	}
	var (
		pc *proxyConnectError
		rh tls.RecordHeaderError
		cv *tls.CertificateVerificationError
		ua x509.UnknownAuthorityError
		he x509.HostnameError
		ci x509.CertificateInvalidError
	)
	if errors.As(err, &pc) || errors.As(err, &rh) || errors.As(err, &cv) ||
		errors.As(err, &ua) || errors.As(err, &he) || errors.As(err, &ci) {
		return true
	}
	// The remaining handshake failures are plain errors from crypto/tls and net/http (net/http
	// rewrites a handshake that met an HTTP answer into "server gave HTTP response to HTTPS
	// client"). With no request byte written they can only come from the handshake itself.
	msg := err.Error()
	return strings.Contains(msg, "tls: ") || strings.Contains(msg, "TLS handshake") ||
		strings.Contains(msg, "server gave HTTP response to HTTPS client")
}
