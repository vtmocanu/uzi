package forge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestForgejoJobLogTailRedactsTokenAcrossCut: a token whose start falls before the
// tail cut must not leave its remainder in the tail.
func TestForgejoJobLogTailRedactsTokenAcrossCut(t *testing.T) {
	log, maxBytes := straddleLog()
	m := newMockForgejo(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/jobs/888/logs": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(log))
		},
	})
	d := newForgejoDriver(t, m, straddleToken)

	got, err := d.JobLogTail(context.Background(), 7, 888, maxBytes)
	if err != nil {
		t.Fatalf("JobLogTail: %v", err)
	}
	assertNoStraddleFragment(t, got, maxBytes)
}

// TestJobLogTailRedactsTokenAcrossCut: a token whose start falls before the tail cut
// must not leave its remainder in the tail.
func TestJobLogTailRedactsTokenAcrossCut(t *testing.T) {
	log, maxBytes := straddleLog()
	m := newMockGitLab(t, map[string]http.HandlerFunc{
		"/api/v4/projects/7/jobs/500/trace": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(log))
		},
	})
	d := newTestDriver(t, m, straddleToken)

	tail, err := d.JobLogTail(context.Background(), 7, 500, maxBytes)
	if err != nil {
		t.Fatalf("JobLogTail: %v", err)
	}
	assertNoStraddleFragment(t, tail, maxBytes)
}

// TestGitHubJobLogTailRedactsTokenAcrossCut: a token whose start falls before the
// tail cut must not leave its remainder in the tail.
func TestGitHubJobLogTailRedactsTokenAcrossCut(t *testing.T) {
	log, maxBytes := straddleLog()
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(log))
	}))
	t.Cleanup(blob.Close)
	m := newMockGitHub(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/actions/jobs/55/logs": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", blob.URL+"/log")
			w.WriteHeader(http.StatusFound)
		},
	})
	d := newGitHubRawDriver(t, m, straddleToken)
	d.allowInsecureLogHost = true

	tail, err := d.JobLogTail(context.Background(), 7, 55, maxBytes)
	if err != nil {
		t.Fatalf("JobLogTail: %v", err)
	}
	assertNoStraddleFragment(t, tail, maxBytes)
}
