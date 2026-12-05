package pushbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/vtmocanu/uzi/api/internal/packbudget"
)

const maxEvalFetchBytes = 64 << 20

// EvalUploadUnavailableError reports a 502, 503 or 504 from an upload-pack
// exchange during PrepareEvalCreate. RetryAfter records header presence.
type EvalUploadUnavailableError struct {
	StatusCode int
	RetryAfter bool
	cause      error
}

func (*EvalUploadUnavailableError) Error() string   { return "pushbroker: eval upload unavailable" }
func (e *EvalUploadUnavailableError) Unwrap() error { return e.cause }
func (e *EvalUploadUnavailableError) Format(s fmt.State, _ rune) {
	_, _ = io.WriteString(s, e.Error())
}

// Each preparation discovery or snapshot session owns its evidence. Requests
// on that session are synchronous, and each exchange replaces the last one.
type evalUploadTransport struct {
	base       http.RoundTripper
	statusCode int
	retryAfter bool
}

func (t *evalUploadTransport) wrap(base http.RoundTripper) http.RoundTripper {
	if t == nil {
		return base
	}
	t.base = base
	return t
}

func (t *evalUploadTransport) failure(err error) error {
	if t == nil || t.statusCode == 0 || err == nil {
		return err
	}
	return &EvalUploadUnavailableError{
		StatusCode: t.statusCode, RetryAfter: t.retryAfter,
		cause: &safeReportError{text: "pushbroker: eval upload request failed", cause: err},
	}
}

func (t *evalUploadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.statusCode, t.retryAfter = 0, false
	req = req.Clone(req.Context())
	req.Header.Set("Accept-Encoding", "identity")
	res, err := t.base.RoundTrip(req)
	if err != nil || res == nil {
		return res, err
	}
	switch res.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		t.statusCode = res.StatusCode
		for name := range res.Header {
			if strings.EqualFold(name, "Retry-After") {
				t.retryAfter = true
				break
			}
		}
	}
	if !evalIdentityResponse(res) {
		err := errors.New("pushbroker: unsupported eval upload content encoding")
		if res.Body != nil {
			err = errors.Join(err, res.Body.Close())
		}
		return nil, err
	}
	if res.Body == nil || req.Method != http.MethodPost {
		return res, nil
	}
	body, readErr := readEvalFetch(res.Body)
	if err := errors.Join(readErr, res.Body.Close()); err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

func evalIdentityResponse(res *http.Response) bool {
	if res.Uncompressed {
		return false
	}
	for name, values := range res.Header {
		if !strings.EqualFold(name, "Content-Encoding") {
			continue
		}
		for _, value := range values {
			for encoding := range strings.SplitSeq(value, ",") {
				if !strings.EqualFold(strings.TrimSpace(encoding), "identity") {
					return false
				}
			}
		}
	}
	return true
}

func readEvalFetch(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxEvalFetchBytes+1))
	if len(body) > maxEvalFetchBytes {
		return nil, ErrPackTooLarge
	}
	return body, err
}

// fetchEvalSnapshot asks for a single commit at depth one, with no haves, thin
// pack or sideband. The actual advertisement and response are bounded before
// parsing. A server that refuses the pinned want is a preparation failure.
func fetchEvalSnapshot(ctx context.Context, url string, auth transport.AuthMethod, id plumbing.Hash) (_ *memory.Storage, err error) {
	var upload evalUploadTransport
	sess, err := openBoundedUpload(ctx, url, auth, upload.wrap)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, sess.Close()) }()
	adv, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		return nil, upload.failure(err)
	}
	if !adv.Capabilities.Supports(capability.Shallow) {
		return nil, ErrSourceMissing
	}
	req := packp.NewUploadPackRequest()
	if err := req.Capabilities.Set(capability.Shallow); err != nil {
		return nil, err
	}
	// Real Git requires a no-progress capability when offered to keep the
	// response free of progress output. No sideband is negotiated.
	for _, cap := range []capability.Capability{capability.NoProgress, capability.OFSDelta} {
		if adv.Capabilities.Supports(cap) {
			if err := req.Capabilities.Set(cap); err != nil {
				return nil, err
			}
		}
	}
	req.Depth = packp.DepthCommits(1)
	req.Wants = []plumbing.Hash{id}
	res, err := sess.UploadPack(ctx, req)
	if err != nil {
		// go-git wraps HTTP POST failures in an error without Unwrap.
		// Recover the cause so callers can still match the response size cap.
		var wrapped *plumbing.UnexpectedError
		if errors.As(err, &wrapped) && wrapped.Err != nil {
			err = wrapped.Err
		}
		return nil, upload.failure(err)
	}
	pack, err := readEvalFetch(res)
	if err = errors.Join(err, res.Close()); err != nil {
		return nil, err
	}
	limits := packbudget.Limits{ObjectBytes: 32 << 20, TotalBytes: 128 << 20, InflationWorkBytes: 128 << 20, Objects: 50_000}
	if err := packbudget.Scan(ctx, pack, limits); err != nil {
		return nil, err
	}
	objects := memory.NewStorage()
	if err := packfile.UpdateObjectStorage(objects, &evalPackReader{ctx: ctx, Reader: bytes.NewReader(pack)}); err != nil {
		return nil, errors.Join(ErrPackInvalid, err)
	}
	return objects, ctx.Err()
}

// The scanner can seek for delta resolution. Poll the same deadline during
// actual pack decoding in addition to the bounded preliminary inflation walk.
type evalPackReader struct {
	ctx context.Context
	*bytes.Reader
}

func (r *evalPackReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
