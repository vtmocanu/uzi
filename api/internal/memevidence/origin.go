//go:build brokermemevidence

package memevidence

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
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
//
// It listens twice, on the same fixtures: plain HTTP (URL), and HTTPS (TLSURL) with a certificate
// for 127.0.0.1 signed by a CA made for the run (CAPEM). The broker behind the production service
// is only ever pointed at an https clone URL (workersvc refuses any other), so the cases that run
// through the service reach the fixtures over HTTPS, in a container that trusts the run's CA and no
// other (SSL_CERT_FILE); the broker-level cases keep the plain listener.
type Origin struct {
	root string
	srv  *http.Server
	ln   net.Listener
	cgi  http.Handler

	tlsSrv *http.Server
	tlsLn  net.Listener
	caPEM  []byte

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
	cert, caPEM, err := newOriginCert()
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	tlsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	o.tlsLn, o.caPEM = tlsLn, caPEM
	o.cgi = &cgi.Handler{
		Path: backend,
		Env: []string{
			"GIT_PROJECT_ROOT=" + absRoot, "GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		},
	}
	o.srv = &http.Server{Handler: http.HandlerFunc(o.serve), ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = o.srv.Serve(ln) }()
	// No NextProtos: net/http offers h2 and http/1.1, as a forge does.
	o.tlsSrv = &http.Server{
		Handler: http.HandlerFunc(o.serve), ReadHeaderTimeout: 30 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	go func() { _ = o.tlsSrv.ServeTLS(tlsLn, "", "") }()
	return o, nil
}

// URL is the base URL containers use as BME_ORIGIN.
func (o *Origin) URL() string { return "http://" + o.ln.Addr().String() }

// TLSURL is the https base URL of the same fixtures (BME_ORIGIN_TLS). Its host is 127.0.0.1, which
// the certificate names, so no name resolution is involved.
func (o *Origin) TLSURL() string { return "https://" + o.tlsLn.Addr().String() }

// CAPEM is the PEM of the CA that signed the HTTPS listener's certificate: the only root a case that
// uses TLSURL trusts.
func (o *Origin) CAPEM() []byte { return o.caPEM }

// Close stops both servers.
func (o *Origin) Close() {
	_ = o.srv.Close()
	_ = o.tlsSrv.Close()
}

// newOriginCert makes a CA and a leaf certificate for 127.0.0.1 (and forge.e2e) signed by it. The
// keys live in this process only; the CA certificate is the one thing handed to a container.
func newOriginCert() (leaf tls.Certificate, caPEM []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "bme evidence origin CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "bme evidence origin"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"forge.e2e"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), nil
}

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
