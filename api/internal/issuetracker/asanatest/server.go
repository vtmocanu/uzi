// Package asanatest is an in-process HTTPS fake of the Asana REST API, modelling only the
// routes the issuetracker Asana driver uses (PRD #4765). It honours opt_fields (a
// field the driver did not ask for is not in the answer, as on the real API), pages with
// next_page.offset cursors, answers 429 with Retry-After on demand, and models what the
// driver has to be careful about: a task in several projects and sections, two sections
// of one name, a section named Completed, a second workspace. A route it does not model
// answers 501 and fails the test at cleanup, so an unmodelled call is loud rather than
// silently green. It imports nothing from issuetracker, so that package's own tests can
// use it.
package asanatest

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Request is one request the server received.
type Request struct {
	Method string
	// Path is the escaped request path, without the query.
	Path     string
	RawQuery string
}

// Server is the fake. Build it with NewServer; the embedded httptest.Server provides URL
// and Client (which trusts the server's certificate).
type Server struct {
	*httptest.Server
	// Token is the bearer token the server accepts.
	Token string
	// UserGID is the account the token authenticates as.
	UserGID string
	// OtherUserGID is a second user of the workspace, for tests of an unmapped author.
	OtherUserGID string
	// WorkspaceGID is the workspace the token's account belongs to.
	WorkspaceGID string

	t   testing.TB
	mux *http.ServeMux
	mu  sync.Mutex // guards every field below
	m   *model
	// requests logs every request in arrival order.
	requests   []Request
	unmodelled []string
	// throttle is how many more requests are answered 429, and retryAfter the header.
	throttle   int
	retryAfter string
	// expired makes every request that carries an offset fail as Asana does for a cursor
	// it no longer honours.
	expired bool
	// overrides answers a request whose path ends with the key with the value as a 200
	// JSON body, ahead of the model: how a test serves a malformed answer.
	overrides map[string]override
}

// NewServer starts the fake over TLS and registers its cleanup. The cleanup fails the test
// when a request reached an unmodelled route.
func NewServer(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		t:     t,
		m:     newModel(),
		Token: strings.Join([]string{"2/", "101/", "fixture:", "Yk3mQ8vR2xTn5Lw7"}, ""),
	}
	s.WorkspaceGID = s.m.addWorkspace("Main workspace")
	s.UserGID = s.m.addUser("Bot User", "bot@example.com")
	s.OtherUserGID = s.m.addUser("Other User", "other@example.com")
	s.m.userWorkspaces = []string{s.WorkspaceGID}
	s.mux = s.routes()
	s.Server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() {
		s.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.unmodelled) > 0 {
			t.Errorf("asanatest: requests reached routes the fake does not model:\n  %s", strings.Join(s.unmodelled, "\n  "))
		}
	})
	return s
}

// NewOriginServer serves the documented Asana origin to production drivers in serial
// service tests. Their cloned HTTP transports dial only this loopback TLS listener,
// including when a regression sends a request to an unexpected host.
func NewOriginServer(t testing.TB) *Server {
	t.Helper()
	s := NewServer(t)
	addr := s.Listener.Addr().(*net.TCPAddr)
	tr := s.Client().Transport.(*http.Transport)
	tr.TLSClientConfig.ServerName = addr.IP.String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr.String())
	}
	saved := http.DefaultTransport
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = saved })
	s.URL = "https://app.asana.com"
	return s
}

// Requests returns a copy of the request log.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// ResetRequests empties the request log.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// Throttle answers the next n requests with 429 and the given Retry-After header (omitted
// when empty).
func (s *Server) Throttle(n int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.throttle, s.retryAfter = n, retryAfter
}

// ExpireOffsets makes every request that carries a paging offset fail with 400.
func (s *Server) ExpireOffsets() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expired = true
}

type override struct {
	status int
	body   string
}

// Override answers every request whose path ends with pathSuffix with body as a 200 JSON
// answer instead of the modelled one, until the test ends. A pathSuffix that starts with
// "offset:" matches only requests that carry a paging offset (a later page).
func (s *Server) Override(pathSuffix, body string) { s.OverrideStatus(pathSuffix, http.StatusOK, body) }

// OverrideStatus is Override with the HTTP status the raw body is sent under, how a test
// serves an error body of its own making (one that echoes the token, say).
func (s *Server) OverrideStatus(pathSuffix string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.overrides == nil {
		s.overrides = map[string]override{}
	}
	s.overrides[pathSuffix] = override{status: status, body: body}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, Request{Method: r.Method, Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery})
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		writeError(w, http.StatusUnauthorized, "Not Authorized")
		return
	}
	if s.throttle > 0 {
		s.throttle--
		if s.retryAfter != "" {
			w.Header().Set("Retry-After", s.retryAfter)
		}
		writeError(w, http.StatusTooManyRequests, "You have exceeded the rate limit")
		return
	}
	if s.expired && r.URL.Query().Get("offset") != "" {
		writeError(w, http.StatusBadRequest, "offset: Invalid offset")
		return
	}
	for suffix, o := range s.overrides {
		later := strings.HasPrefix(suffix, "offset:")
		if later && r.URL.Query().Get("offset") == "" {
			continue
		}
		if strings.HasSuffix(r.URL.Path, strings.TrimPrefix(suffix, "offset:")) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(o.status)
			_, _ = w.Write([]byte(o.body))
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) unmodelledRoute(w http.ResponseWriter, r *http.Request) {
	s.unmodelled = append(s.unmodelled, r.Method+" "+r.URL.EscapedPath())
	writeError(w, http.StatusNotImplemented, "route not modelled by asanatest")
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"errors": []map[string]string{{"message": message, "help": "For more information on API status codes and how to handle them, read the docs on errors"}}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// page writes items as one page of a list answer, cut by the request's limit and offset.
func page(w http.ResponseWriter, r *http.Request, items []map[string]any) {
	q := r.URL.Query()
	limit := 20
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeError(w, http.StatusBadRequest, "limit: must be between 1 and 100")
			return
		}
		limit = n
	}
	start := 0
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(v, "cursor"))
		if err != nil || !strings.HasPrefix(v, "cursor") || n < 0 || n > len(items) {
			writeError(w, http.StatusBadRequest, "offset: Invalid offset")
			return
		}
		start = n
	}
	end := min(start+limit, len(items))
	out := map[string]any{"data": project(items[start:end], q.Get("opt_fields"))}
	if end < len(items) {
		out["next_page"] = map[string]any{"offset": fmt.Sprintf("cursor%d", end), "path": r.URL.Path, "uri": r.URL.String()}
	} else {
		out["next_page"] = nil
	}
	writeJSON(w, http.StatusOK, out)
}

// one writes a single-object answer.
func one(w http.ResponseWriter, r *http.Request, obj map[string]any) {
	writeJSON(w, http.StatusOK, map[string]any{"data": project([]map[string]any{obj}, r.URL.Query().Get("opt_fields"))[0]})
}

// project keeps, of each object, only the fields opt_fields names (dotted for a nested
// object, applied to every element of an array) and gid, as the real API does.
func project(items []map[string]any, optFields string) []map[string]any {
	paths := map[string][]string{}
	for _, f := range strings.Split(optFields, ",") {
		if f = strings.TrimSpace(f); f != "" {
			head, rest, _ := strings.Cut(f, ".")
			paths[head] = append(paths[head], rest)
		}
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, projectOne(it, paths))
	}
	return out
}

func projectOne(it map[string]any, paths map[string][]string) map[string]any {
	res := map[string]any{}
	if g, ok := it["gid"]; ok {
		res["gid"] = g
	}
	for k, rests := range paths {
		v, ok := it[k]
		if !ok {
			continue
		}
		sub := map[string][]string{}
		for _, rest := range rests {
			if rest != "" {
				head, tail, _ := strings.Cut(rest, ".")
				sub[head] = append(sub[head], tail)
			}
		}
		if len(sub) == 0 {
			res[k] = v
			continue
		}
		switch x := v.(type) {
		case map[string]any:
			res[k] = projectOne(x, sub)
		case []map[string]any:
			arr := make([]map[string]any, 0, len(x))
			for _, e := range x {
				arr = append(arr, projectOne(e, sub))
			}
			res[k] = arr
		default:
			res[k] = v
		}
	}
	return res
}
