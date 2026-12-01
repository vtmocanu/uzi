//go:build brokermemevidence

package memevidence

import (
	"fmt"
	"net"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: host-side CGI for git http-backend on a fixed modern Go toolchain; httpoxy (CVE-2016-5386) affects Go < 1.6.3 only.
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	reMetaID   = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	reMetaFile = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// Origin is the host-side server of the fixtures. It runs on the host, outside every measurement
// container: git http-backend for the repositories (/<id>.git/...) and a read-only file server
// for the manifests and worker packs (/meta/<id>/<file>).
type Origin struct {
	root string
	srv  *http.Server
	ln   net.Listener
	cgi  http.Handler

	mu    sync.Mutex
	stats OriginStats
	bytes atomic.Int64
}

// StartOrigin serves the fixtures under root on 127.0.0.1. Port 0 picks a free port.
func StartOrigin(root string, port int) (*Origin, error) {
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		return nil, fmt.Errorf("git --exec-path: %w", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	o := &Origin{root: absRoot, ln: ln}
	o.cgi = &cgi.Handler{
		Path: backend,
		Env: []string{
			"GIT_PROJECT_ROOT=" + absRoot, "GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		},
	}
	o.srv = &http.Server{Handler: http.HandlerFunc(o.serve), ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = o.srv.Serve(ln) }()
	return o, nil
}

// URL is the base URL containers use as BME_ORIGIN.
func (o *Origin) URL() string { return "http://" + o.ln.Addr().String() }

// Close stops the server.
func (o *Origin) Close() { _ = o.srv.Close() }

// ResetStats zeroes the counters, at the start of a case.
func (o *Origin) ResetStats() {
	o.mu.Lock()
	o.stats = OriginStats{}
	o.mu.Unlock()
	o.bytes.Store(0)
}

// Stats returns the counters since the last reset.
func (o *Origin) Stats() OriginStats {
	o.mu.Lock()
	s := o.stats
	o.mu.Unlock()
	s.BytesOut = o.bytes.Load()
	return s
}

func (o *Origin) serve(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/meta/"); ok {
		id, file, ok := strings.Cut(rest, "/")
		if !ok || !reMetaID.MatchString(id) || !reMetaFile.MatchString(file) || strings.Contains(file, "..") {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(o.root, id+".meta", file))
		return
	}
	o.mu.Lock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs"):
		o.stats.AdvertGETs++
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
		o.stats.UploadPackPOSTs++
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
		o.stats.ReceivePackPOSTs++
	}
	o.mu.Unlock()
	o.cgi.ServeHTTP(&countingWriter{ResponseWriter: w, n: &o.bytes}, r)
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
