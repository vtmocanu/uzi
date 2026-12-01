package pushbroker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/vtmocanu/uzi/api/internal/packbudget"
)

const maxEvalFetchBytes = 64 << 20

type evalFetchTransport struct{ base http.RoundTripper }

func (t evalFetchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil || res == nil || res.Body == nil || req.Method != http.MethodPost {
		return res, err
	}
	body, readErr := readEvalFetch(res.Body)
	if err := errors.Join(readErr, res.Body.Close()); err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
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
	sess, err := openBoundedUpload(ctx, url, auth, func(base http.RoundTripper) http.RoundTripper {
		return evalFetchTransport{base: base}
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, sess.Close()) }()
	adv, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		return nil, err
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
		return nil, err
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
