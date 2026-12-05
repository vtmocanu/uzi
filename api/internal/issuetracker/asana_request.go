package issuetracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

const (
	// asanaRetryCap is the longest Retry-After the driver waits out. The driver runs inside
	// handler requests such as a board drag, so past the cap a call fails as rate-limited
	// instead of holding the request (PRD #4765 A8).
	asanaRetryCap = 10 * time.Second
	// asanaMaxRetries bounds how many times one request is repeated after a 429.
	asanaMaxRetries = 2
	// maxAsanaOffset bounds a paging cursor taken from a response.
	maxAsanaOffset = 1024
)

// asCall describes one request. path holds unescaped segments below the API prefix; each is
// escaped when the URL is built. An empty method is GET.
type asCall struct {
	method string
	data   any // write payload inside Asana's data envelope
	path   []string
	query  url.Values
	limit  int64
	prov   forge.ResponseProvenance
	// beforeSend rechecks the task on each write attempt, including after Retry-After.
	beforeSend func() error
	// decode, when set, replaces json.Unmarshal into out.
	decode func([]byte) error
}

// do sends one request and decodes a successful JSON answer into out (nil to discard). It
// returns the HTTP status and the number of body bytes read. Every error is already
// redacted; a redirect is refused before any body is read; the response is read through a
// cap. A 429 that carries a Retry-After within asanaRetryCap, and that the ctx can wait
// out, is retried at most asanaMaxRetries times (PRD #4765 A8); anything else is returned.
func (a *asana) do(ctx context.Context, c asCall, out any) (status, n int, err error) {
	path := asanaAPIPath + escapedPath(c.path)
	target := a.baseURL + path
	if len(c.query) > 0 {
		target += "?" + c.query.Encode()
	}
	if c.method == "" {
		c.method = http.MethodGet
	}
	var body []byte
	if c.data != nil {
		body, err = json.Marshal(asData[any]{Data: c.data})
		if err != nil {
			return 0, 0, a.red.error(err)
		}
	}
	for attempt := 0; ; attempt++ {
		if c.beforeSend != nil {
			if err := c.beforeSend(); err != nil {
				return 0, 0, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, c.method, target, bytes.NewReader(body))
		if err != nil {
			return 0, 0, a.red.error(err)
		}
		req.Header.Set("Authorization", "Bearer "+a.token)
		req.Header.Set("Accept", "application/json")
		if c.data != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := a.client.Do(req)
		if err != nil {
			return 0, 0, a.red.error(err)
		}
		status = resp.StatusCode
		if status == http.StatusTooManyRequests && attempt < asanaMaxRetries {
			wait, ok := retryAfter(resp.Header.Get("Retry-After"))
			_ = resp.Body.Close()
			if ok && wait <= asanaRetryCap && waitFits(ctx, wait) {
				if err := a.sleep(ctx, wait); err != nil {
					return status, 0, a.red.error(err)
				}
				continue
			}
			// Past the cap, or no time left: the 429 is the answer, classed rate-limited.
			return status, 0, a.red.sentinel(errRateLimited, status, fmt.Sprintf("%s %s answered HTTP 429", c.method, path))
		}
		return a.finish(resp, c, path, out)
	}
}

// errRateLimited marks a 429 the driver did not wait out. It is not a package sentinel,
// so redactor.sentinel keeps only its text; the error's class is what callers read.
var errRateLimited = errors.New("asana: rate limited")

// finish reads and decodes one response and closes its body.
func (a *asana) finish(resp *http.Response, c asCall, path string, out any) (status, n int, err error) {
	defer func() { _ = resp.Body.Close() }()
	status = resp.StatusCode
	if isRedirect(resp) {
		return status, 0, a.red.sentinel(ErrRedirectRefused, status, fmt.Sprintf("%s %s answered HTTP %d", c.method, path, status))
	}
	if status < 200 || status > 299 {
		body, err := readBounded(resp.Body, errorBodyBytes, forge.ResponseError, status)
		if err != nil {
			return status, 0, a.red.errorStatus(err, status)
		}
		return status, len(body), a.red.errorStatus(fmt.Errorf("asana: %s %s: HTTP %d: %s", c.method, path, status, a.errorText(body)), status)
	}
	body, err := readBounded(resp.Body, c.limit, c.prov, status)
	if err != nil {
		return status, 0, a.red.errorStatus(err, status)
	}
	var decodeErr error
	switch {
	case c.decode != nil:
		decodeErr = c.decode(body)
	case out != nil:
		if valueCount(body) > objectValueBudget {
			decodeErr = errValueCeiling
		} else {
			decodeErr = json.Unmarshal(body, out)
		}
	}
	if decodeErr != nil {
		if isPackageSentinel(decodeErr) {
			return status, len(body), a.red.sentinel(decodeErr, status, fmt.Sprintf("%s %s: decode response", c.method, path))
		}
		return status, len(body), a.red.errorStatus(fmt.Errorf("asana: %s %s: decode response: %w", c.method, path, decodeErr), status)
	}
	return status, len(body), nil
}

// retryAfter parses a Retry-After header: whole seconds or an HTTP date. A missing or
// unreadable value reports false.
func retryAfter(h string) (time.Duration, bool) {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(h, 10, 64); err == nil {
		if secs < 0 || secs > int64(asanaRetryCap/time.Second)*10 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(h); err == nil {
		d := time.Until(t)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// waitFits reports whether ctx still has d to spare, so a wait that would outlive the
// request is never started.
func waitFits(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	dl, ok := ctx.Deadline()
	return !ok || time.Until(dl) > d
}

// errorText renders an Asana error body: the messages of its errors array joined by "; ",
// or the raw text. The text is scrubbed whole before it is cut, so a token that straddles
// the cut cannot leave a prefix behind.
func (a *asana) errorText(body []byte) string {
	var e struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &e) == nil && len(e.Errors) > 0 {
		var parts []string
		for i, x := range e.Errors {
			if i == 3 {
				break
			}
			if x.Message != "" {
				parts = append(parts, x.Message)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "; ")
		}
	}
	const rawLimit = 200
	return truncate(a.red.scrub(string(body)), rawLimit)
}

// asPage is one page of a list endpoint: its items and the cursor of the next page.
type asPage[T any] struct {
	Data     []T `json:"data"`
	NextPage *struct {
		Offset string `json:"offset"`
	} `json:"next_page"`
}

// asanaPageTotals counts all pages in a listing, which may span several tags.
type asanaPageTotals struct {
	pages, items, bytes int
}

// asanaPages walks every page of a list endpoint by following next_page.offset, under the
// same item, page and byte ceilings as paginate (PRD #4765 A8), and calls visit with each
// page; visit returns true to stop early. The ceilings count every item the endpoint
// returns, before any filter the caller applies. An offset the server stops honouring
// fails the walk; the next pass lists again. Errors come back redacted.
func asanaPages[T any](ctx context.Context, a *asana, totals *asanaPageTotals, path []string, query url.Values, visit func([]T) bool) error {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("limit", strconv.Itoa(pageSize))
	prev := ""
	for {
		if totals.pages >= maxPages {
			return a.red.sentinel(errPageCeiling, 0, "")
		}
		totals.pages++
		var p asPage[T]
		_, n, err := a.do(ctx, asCall{
			path: path, query: q, limit: listPageBytes, prov: forge.ResponseSuccess,
			decode: func(b []byte) error {
				if valueCount(b) > pageValueBudget {
					return errValueCeiling
				}
				if err := json.Unmarshal(b, &p); err != nil {
					return err
				}
				// A 200 without a data array is not an empty listing: the caller would
				// read it as "nothing here" and could evict what it holds. Only an
				// explicit [] is empty.
				if p.Data == nil {
					return errors.New("the response has no data array")
				}
				if len(p.Data) > pageSize {
					return errItemCeiling
				}
				return nil
			},
		}, nil)
		if err != nil {
			return err
		}
		totals.bytes += n
		if totals.bytes > maxTotalBytes {
			return a.red.sentinel(errByteCeiling, 0, "")
		}
		totals.items += len(p.Data)
		if totals.items > maxItems {
			return a.red.sentinel(errItemCeiling, 0, "")
		}
		if visit(p.Data) || p.NextPage == nil {
			return nil
		}
		// next_page null ends the listing; a next_page without an offset is an unusable
		// cursor, not the end, so the pass fails instead of passing off a partial listing.
		if p.NextPage.Offset == "" {
			return a.fail("asana: unusable paging offset in the response")
		}
		off := p.NextPage.Offset
		if len(off) > maxAsanaOffset || !utf8.ValidString(off) || off == prev || strings.ContainsFunc(off, InvisibleRune) {
			return a.fail("asana: unusable paging offset in the response")
		}
		prev = off
		q.Set("offset", off)
	}
}

// asanaList collects every item of a list endpoint.
func asanaList[T any](ctx context.Context, a *asana, path []string, query url.Values) ([]T, error) {
	var all []T
	err := asanaPages(ctx, a, &asanaPageTotals{}, path, query, func(page []T) bool {
		all = append(all, page...)
		return false
	})
	return all, err
}
