package holdoutpack

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/vtmocanu/uzi/api/internal/gitpack"
)

const (
	holdoutUploadPack    = "git-upload-pack"
	holdoutFallbackDepth = 32
	maxHoldoutRefs       = 20_000
	maxHoldoutShallow    = 1024
)

var (
	errHoldoutFetchProtocol = gitpack.Invalid("smart HTTPS upload-pack protocol")
	errHoldoutWantRefused   = gitpack.Invalid("smart HTTPS upload-pack refused exact want")
	errHoldoutFetchHTTP     = gitpack.Invalid("smart HTTPS upload-pack response")
	errHoldoutFetchBytes    = fmt.Errorf("%w: smart HTTPS response body bytes", gitpack.ErrTooLarge)
)

// Pack carries preflighted pack bytes and the server-declared shallow
// commit IDs needed by strict unpacking in a fresh local repository.
type Pack struct {
	Pack    []byte
	Shallow []string
}

// Fetch uses Git smart HTTPS v0 with side-band-64k. It requests the
// pin directly when permitted, or a shallow window from advertised HEAD.
// repoURL and authorization (the full Authorization value,
// optionally empty) must come from a trusted caller. roots is nil for system
// trust or a caller-supplied TLS root pool. The client uses no proxy or redirects.
//
// responseBytes is a shared limit on all HTTP response bodies, including
// ref advertisements, progress and all Git packet framing. HTTP headers have
// a separate limit. Pack and inflated limits apply independently in preflight.
// The returned bytes still require bounded ingestion and pin verification:
// preflight checks framing and sizes without reconstructing object identities.
func Fetch(ctx context.Context, repoURL, authorization, pin string, roots *x509.CertPool, responseBytes int64, limits Limits) (*Pack, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repo, err := url.Parse(repoURL)
	if err != nil || repo.Scheme != "https" || repo.Hostname() == "" || repo.Opaque != "" ||
		repo.User != nil || repo.ForceQuery || repo.RawQuery != "" || repo.Fragment != "" {
		return nil, gitpack.Invalid("holdout repository URL")
	}
	if !validHoldoutID(pin) || responseBytes <= 0 {
		return nil, gitpack.Invalid("holdout fetch pin or response limit")
	}

	transport := &http.Transport{
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	discovery := repo.JoinPath("info/refs")
	discovery.RawQuery = "service=" + holdoutUploadPack
	advertisement, err := holdoutUploadRequest(ctx, client, http.MethodGet, discovery, authorization, "", "advertisement", &responseBytes)
	if err != nil {
		return nil, err
	}
	want, fallbackHEAD, err := readHoldoutAdvertisement(advertisement, pin)
	_ = advertisement.Close()
	if err != nil {
		return nil, err
	}

	endpoint := repo.JoinPath(holdoutUploadPack)
	pack, err := fetchHoldoutWant(ctx, client, endpoint, authorization, want, &responseBytes, limits)
	if err == errHoldoutWantRefused && fallbackHEAD != "" {
		// Retry at most once, using the same deadline and remaining bytes.
		return fetchHoldoutWant(ctx, client, endpoint, authorization, holdoutWant{fallbackHEAD, holdoutFallbackDepth}, &responseBytes, limits)
	}
	return pack, err
}

type holdoutWant struct {
	id    string
	depth int
}

func fetchHoldoutWant(ctx context.Context, client *http.Client, endpoint *url.URL, authorization string, target holdoutWant, remaining *int64, limits Limits) (*Pack, error) {
	want := "want " + target.id + " side-band-64k"
	var deepen string
	if target.depth > 0 {
		want += " shallow"
		deepen = holdoutPktLine(fmt.Sprintf("deepen %d\n", target.depth))
	}
	request := holdoutPktLine(want+"\n") + deepen + "00000009done\n"
	body, err := holdoutUploadRequest(ctx, client, http.MethodPost, endpoint, authorization, request, "result", remaining)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	reader := &holdoutPackets{src: body}
	var shallow []string
	if target.depth > 0 {
		shallow, err = readHoldoutShallow(reader, target)
		if err != nil {
			return nil, err
		}
	}
	nak, flush, err := reader.next()
	if err != nil {
		return nil, err
	}
	if flush || string(nak) != "NAK\n" {
		return nil, errHoldoutFetchProtocol
	}
	pack, err := Preflight(ctx, &holdoutSideband{packets: reader}, limits)
	if err != nil {
		return nil, err
	}
	return &Pack{Pack: pack, Shallow: shallow}, nil
}

func holdoutPktLine(payload string) string {
	return fmt.Sprintf("%04x%s", len(payload)+4, payload)
}

func readHoldoutShallow(packets *holdoutPackets, target holdoutWant) ([]string, error) {
	var ids []string
	seen := make(map[string]bool)
	for {
		data, flush, err := packets.next()
		if err != nil {
			return nil, err
		}
		if flush {
			return ids, nil
		}
		line := strings.TrimSuffix(string(data), "\n")
		if len(ids) == 0 && line == "ERR upload-pack: not our ref "+target.id {
			if err := packets.end(); err != nil {
				return nil, err
			}
			return nil, errHoldoutWantRefused
		}
		// A cold client supplied no shallow IDs, so unshallow is invalid.
		id, ok := strings.CutPrefix(line, "shallow ")
		if !ok || !validHoldoutID(id) || seen[id] || len(ids) == maxHoldoutShallow || (target.depth == 1 && id != target.id) {
			return nil, errHoldoutFetchProtocol
		}
		seen[id] = true
		ids = append(ids, id)
	}
}

func validHoldoutID(id string) bool {
	return holdoutSHA1(id) && id != "0000000000000000000000000000000000000000"
}

func holdoutSHA1(id string) bool {
	var raw [20]byte
	if len(id) != hex.EncodedLen(len(raw)) || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.Decode(raw[:], []byte(id))
	return err == nil
}

func holdoutUploadRequest(ctx context.Context, client *http.Client, method string, endpoint *url.URL, auth, payload, kind string, remaining *int64) (*holdoutHTTPBody, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), strings.NewReader(payload))
	if err != nil {
		return nil, errHoldoutFetchHTTP
	}
	req.Header.Set("Git-Protocol", "version=0")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Accept", "application/x-"+holdoutUploadPack+"-"+kind)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-"+holdoutUploadPack+"-request")
	}
	resp, err := client.Do(req)
	if ctxErr := ctx.Err(); ctxErr != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, ctxErr
	}
	if err != nil {
		return nil, errHoldoutFetchHTTP
	}
	if resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Content-Type") != req.Header.Get("Accept") ||
		resp.Header.Get("Content-Encoding") != "" {
		_ = resp.Body.Close()
		return nil, errHoldoutFetchHTTP
	}
	if resp.ContentLength > *remaining {
		_ = resp.Body.Close()
		return nil, errHoldoutFetchBytes
	}
	return &holdoutHTTPBody{ReadCloser: resp.Body, ctx: ctx, remaining: remaining}, nil
}

// Read applies the shared cap before the packet parser sees any bytes. At the
// cap, one probe byte distinguishes EOF from overflow and never reaches it.
type holdoutHTTPBody struct {
	io.ReadCloser
	ctx       context.Context
	remaining *int64
}

func (b *holdoutHTTPBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if *b.remaining == 0 {
		var probe [1]byte
		n, err := b.read(probe[:])
		if n != 0 {
			return 0, errHoldoutFetchBytes
		}
		return 0, err
	}
	n, err := b.read(p[:min(int64(len(p)), *b.remaining)])
	*b.remaining -= int64(n)
	return n, err
}

func (b *holdoutHTTPBody) read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if ctxErr := b.ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	if err != nil && err != io.EOF || n == 0 && err == nil {
		return 0, errHoldoutFetchHTTP
	}
	return n, err
}

type holdoutPackets struct {
	src io.Reader
	buf [65520 - 4]byte // Maximum pkt-line payload for side-band-64k.
}

func (p *holdoutPackets) next() (payload []byte, flush bool, err error) {
	var prefix [4]byte
	if err := readHoldoutPacketBytes(p.src, prefix[:]); err != nil {
		return nil, false, err
	}
	var length [2]byte
	if _, err := hex.Decode(length[:], prefix[:]); err != nil {
		return nil, false, errHoldoutFetchProtocol
	}
	size := int(length[0])*256 + int(length[1])
	if size == 0 {
		return nil, true, nil
	}
	if size < 4 || size-4 > len(p.buf) {
		return nil, false, errHoldoutFetchProtocol
	}
	data := p.buf[:size-4]
	if err := readHoldoutPacketBytes(p.src, data); err != nil {
		return nil, false, err
	}
	return data, false, nil
}

func readHoldoutPacketBytes(src io.Reader, buf []byte) error {
	_, err := io.ReadFull(src, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return errHoldoutFetchProtocol
	}
	return err
}

func (p *holdoutPackets) end() error {
	var extra [1]byte
	n, err := p.src.Read(extra[:])
	switch {
	case err == io.EOF && n == 0:
		return nil
	case err != nil && err != io.EOF:
		return err
	default:
		return errHoldoutFetchProtocol
	}
}

func readHoldoutAdvertisement(src io.Reader, pin string) (want holdoutWant, fallbackHEAD string, err error) {
	packets := &holdoutPackets{src: src}
	service, flush, err := packets.next()
	if err != nil {
		return holdoutWant{}, "", err
	}
	if flush || string(service) != "# service=git-upload-pack\n" {
		return holdoutWant{}, "", errHoldoutFetchProtocol
	}
	if _, flush, err := packets.next(); err != nil || !flush {
		if err != nil {
			return holdoutWant{}, "", err
		}
		return holdoutWant{}, "", errHoldoutFetchProtocol
	}

	var advertised, allowTip, allowReachable, sideband, shallow bool
	var head string
	for i := 0; ; i++ {
		data, flush, err := packets.next()
		if err != nil {
			return holdoutWant{}, "", err
		}
		if flush {
			break
		}
		line := strings.TrimSuffix(string(data), "\n")
		ref, capabilities, hasCapabilities := strings.Cut(line, "\x00")
		if i == maxHoldoutRefs || hasCapabilities != (i == 0) {
			return holdoutWant{}, "", errHoldoutFetchProtocol
		}
		id, name, ok := strings.Cut(ref, " ")
		if !ok || !holdoutSHA1(id) || name == "" || strings.ContainsAny(name, " \t\r\n\x00") {
			return holdoutWant{}, "", errHoldoutFetchProtocol
		}
		if name == "HEAD" {
			if head != "" || !validHoldoutID(id) {
				return holdoutWant{}, "", errHoldoutFetchProtocol
			}
			head = id
		}
		advertised = advertised || id == pin
		for _, capability := range strings.Fields(capabilities) {
			switch capability {
			case "side-band-64k":
				sideband = true
			case "allow-tip-sha1-in-want":
				allowTip = true
			case "allow-reachable-sha1-in-want":
				allowReachable = true
			case "shallow":
				shallow = true
			default:
				if strings.HasPrefix(capability, "object-format=") && capability != "object-format=sha1" {
					return holdoutWant{}, "", errHoldoutFetchProtocol
				}
			}
		}
	}
	if err := packets.end(); err != nil {
		return holdoutWant{}, "", err
	}
	if !sideband {
		return holdoutWant{}, "", errHoldoutFetchProtocol
	}
	if advertised || allowReachable || allowTip {
		if shallow {
			// Tip-only servers may refuse an ancestor of an advertised ref.
			if !advertised && !allowReachable {
				fallbackHEAD = head
			}
			return holdoutWant{pin, 1}, fallbackHEAD, nil
		}
		return holdoutWant{id: pin}, "", nil
	}
	if shallow && head != "" {
		return holdoutWant{head, holdoutFallbackDepth}, "", nil
	}
	return holdoutWant{}, "", errHoldoutFetchProtocol
}

type holdoutSideband struct {
	packets *holdoutPackets
	pending []byte
	done    bool
}

func (r *holdoutSideband) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if r.done {
		return 0, io.EOF
	}
	for len(r.pending) == 0 {
		data, flush, err := r.packets.next()
		if err != nil {
			return 0, err
		}
		if flush {
			if err := r.packets.end(); err != nil {
				return 0, err
			}
			r.done = true
			return 0, io.EOF
		}
		if len(data) == 0 {
			return 0, errHoldoutFetchProtocol
		}
		switch data[0] {
		case 1:
			r.pending = data[1:]
		case 2:
			// Progress consumes response budget and carries no pack bytes.
		default:
			return 0, errHoldoutFetchProtocol
		}
	}
	n := copy(dst, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
