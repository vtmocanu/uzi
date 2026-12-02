package apiclient

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	provisionAttempt   = "11111111-2222-3333-4444-555555555555"
	provisionNamespace = "holdout-workers"
)

func TestHoldoutProvisionWireContract(t *testing.T) {
	ctx := t.Context()
	digest := "sha256:" + strings.Repeat("a", 64)
	token := "uzw_" + strings.Repeat("A", 43)
	live := `{"attempt_id":"` + provisionAttempt + `","namespace":"holdout-workers","run_id":"11111111-2222-3333-4444-555555555556","worker_id":"11111111-2222-3333-4444-555555555557","image_digest":"` + digest + `","revision":2,`
	unissued := live + `"secret_create":"unissued","pod_create":"unissued","bound":false,"stopping":false,"process_stopped":false,"stopped":false}`
	secret := live + `"secret_create":"outstanding","pod_create":"unissued","bound":false,"stopping":false,"process_stopped":false,"stopped":false,"join_token":"` + token + `"}`
	pod := live + `"secret_create":"succeeded","secret_uid":"secret-uid","pod_create":"outstanding","bound":false,"stopping":false,"process_stopped":false,"stopped":false}`
	observed := live + `"secret_create":"succeeded","secret_uid":"secret-uid","pod_create":"succeeded","pod_uid":"pod-uid","node_name":"node.example","bound":false,"stopping":false,"process_stopped":false,"stopped":false}`
	bound := strings.Replace(observed, `"bound":false`, `"bound":true`, 1)
	stoppedProcess := strings.Replace(strings.Replace(bound, `"stopping":false`, `"stopping":true`, 1), `"process_stopped":false`, `"process_stopped":true`, 1)
	cleanup := strings.Replace(stoppedProcess, `"stopped":false`, `"stopped":true`, 1)
	tombstone := `{"attempt_id":"` + provisionAttempt + `","revision":1,"secret_create":"unissued","pod_create":"unissued","bound":false,"stopping":true,"process_stopped":false,"stopped":false}`
	profile := HoldoutProfileEvidence{
		PodUID: "pod-uid", NodeName: "node.example", ObservedAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC),
		ImageDigest: digest, LocalImageID: digest, Rootless: true, Preloaded: true, OuterCgroupEnforced: true,
		CgroupControlsHidden: true, CPUMillis: 1000, MemoryBytes: 200, PIDs: 32, ScratchBytes: 400, StageBytes: 500,
	}
	for _, tc := range []struct {
		name, method, route, request, response string
		call                                   func(*Client) (HoldoutProvision, string, error)
	}{
		{"load", "GET", "/provision", "", unissued, func(c *Client) (HoldoutProvision, string, error) {
			p, err := c.LoadHoldoutProvision(ctx, provisionAttempt)
			return p, "", err
		}},
		{"reserve", "POST", "/provision", `{"namespace":"holdout-workers"}`, unissued, func(c *Client) (HoldoutProvision, string, error) {
			p, err := c.ReserveHoldoutProvision(ctx, provisionAttempt, provisionNamespace)
			return p, "", err
		}},
		{"authorize secret", "POST", "/transition", `{"action":"authorize","revision":1,"resource":"secret"}`, secret, func(c *Client) (HoldoutProvision, string, error) {
			a, err := c.AuthorizeHoldoutCreate(ctx, provisionAttempt, 1, HoldoutProvisionSecret)
			return a.HoldoutProvision, a.JoinToken, err
		}},
		{"authorize pod", "POST", "/transition", `{"action":"authorize","revision":1,"resource":"pod"}`, pod, func(c *Client) (HoldoutProvision, string, error) {
			a, err := c.AuthorizeHoldoutCreate(ctx, provisionAttempt, 1, HoldoutProvisionPod)
			return a.HoldoutProvision, a.JoinToken, err
		}},
		{"observe", "POST", "/transition", `{"action":"observe","revision":2,"observation":{"resource":"pod","outcome":"succeeded","uid":"pod-uid","node_name":"node.example"}}`, observed, func(c *Client) (HoldoutProvision, string, error) {
			p, err := c.ObserveHoldoutCreate(ctx, provisionAttempt, 2, HoldoutCreateObservation{
				Resource: HoldoutProvisionPod, Outcome: HoldoutCreateSucceeded, UID: "pod-uid", NodeName: "node.example",
			})
			return p, "", err
		}},
		{"bind", "POST", "/transition", `{"action":"bind","revision":1,"profile":{"pod_uid":"pod-uid","node_name":"node.example","observed_at":"2030-01-02T03:04:05Z","image_digest":"` + digest + `","local_image_id":"` + digest + `","rootless":true,"preloaded":true,"outer_cgroup_enforced":true,"cgroup_controls_hidden":true,"cpu_millis":1000,"memory_bytes":200,"pids":32,"scratch_bytes":400,"stage_bytes":500}}`, bound, func(c *Client) (HoldoutProvision, string, error) {
			p, err := c.BindHoldoutPod(ctx, provisionAttempt, 1, profile)
			return p, "", err
		}},
		{"stop without provision", "POST", "/transition", `{"action":"stop","revision":0}`, tombstone, func(c *Client) (HoldoutProvision, string, error) {
			p, err := c.StopHoldoutProvision(ctx, provisionAttempt, 0)
			return p, "", err
		}},
		{"process stopped", "POST", "/transition", `{"action":"process_stopped","revision":1,"pod_uid":"pod-uid","node_name":"node.example"}`, stoppedProcess, func(c *Client) (HoldoutProvision, string, error) {
			p, err := c.RecordHoldoutProcessStopped(ctx, provisionAttempt, 1, "pod-uid", "node.example")
			return p, "", err
		}},
		{"cleanup", "POST", "/transition", `{"action":"cleanup","revision":1,"cleanup":{"pod_uid":"pod-uid","node_name":"node.example","pod_terminated":true,"volumes_removed":true,"secret_uid":"secret-uid","join_removed":true}}`, cleanup, func(c *Client) (HoldoutProvision, string, error) {
			p, err := c.AcknowledgeHoldoutCleanup(ctx, provisionAttempt, 1, HoldoutCleanupEvidence{
				PodUID: "pod-uid", NodeName: "node.example", PodTerminated: true, VolumesRemoved: true,
				SecretUID: "secret-uid", JoinRemoved: true,
			})
			return p, "", err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := provisionClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.RequestURI() != "/api/controller/holdouts/"+provisionAttempt+tc.route {
					t.Error("unexpected provision method or path")
				}
				if r.Header.Get("Authorization") != "Bearer synthetic-controller" ||
					r.Header.Get("X-Uzi-Holdout-Profile") != "eval_holdout_v1" ||
					r.Header.Get("Cache-Control") != "no-store" {
					t.Error("unexpected auth, capability, or cache headers")
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.request {
					t.Error("unexpected provision request body")
				}
				if tc.request != "" && r.Header.Get("Content-Type") != "application/json" {
					t.Error("missing JSON content type")
				}
				w.Header().Set("Cache-Control", "no-store")
				_, _ = io.WriteString(w, tc.response)
			})
			got, gotToken, err := tc.call(c)
			if err != nil {
				t.Fatal(err)
			}
			var want HoldoutCreateAuthorization
			if err := json.Unmarshal([]byte(tc.response), &want); err != nil {
				t.Fatal("invalid fixture")
			}
			if got != want.HoldoutProvision || gotToken != want.JoinToken {
				t.Error("unexpected provision state or join token")
			}
		})
	}
}

func TestHoldoutProvisionStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		noStore bool
		target  error
	}{
		{"missing provision", http.StatusNotFound, true, ErrHoldoutProvisionNotFound},
		{"unavailable route", http.StatusNotFound, false, ErrHoldoutProtocolUnavailable},
		{"conflict", http.StatusConflict, true, ErrHoldoutProvisionConflict},
		{"service unavailable", http.StatusServiceUnavailable, true, nil},
		{"redirect", http.StatusTemporaryRedirect, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := provisionClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/controller/holdouts/"+provisionAttempt+"/transition" {
					t.Error("followed redirect")
				}
				if tc.noStore {
					w.Header().Set("Cache-Control", "no-store")
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, "private server error details")
			})
			a, err := c.AuthorizeHoldoutCreate(t.Context(), provisionAttempt, 1, HoldoutProvisionSecret)
			if a != (HoldoutCreateAuthorization{}) || err == nil || strings.Contains(err.Error(), "private server error details") {
				t.Fatal("expected a sanitized failure without authorization")
			}
			if tc.target != nil && !errors.Is(err, tc.target) {
				t.Errorf("got %v, want %v", err, tc.target)
			}
			if tc.code != http.StatusNotFound {
				var status *HoldoutHTTPError
				if !errors.As(err, &status) || status.StatusCode != tc.code {
					t.Errorf("got %v, want HTTP status %d", err, tc.code)
				}
			}
		})
	}
}

func TestHoldoutProvisionRejectsJoinMaterialOutsideSecretAuthorization(t *testing.T) {
	token := "uzw_" + strings.Repeat("A", 43)
	c := provisionClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, `{"attempt_id":"`+provisionAttempt+`","revision":2,"join_token":"`+token+`"}`)
	})
	p, err := c.LoadHoldoutProvision(t.Context(), provisionAttempt)
	if p != (HoldoutProvision{}) || err == nil || err.Error() != "invalid holdout controller response" {
		t.Fatal("load accepted join material")
	}
	a, err := c.AuthorizeHoldoutCreate(t.Context(), provisionAttempt, 1, HoldoutProvisionPod)
	if a != (HoldoutCreateAuthorization{}) || err == nil || err.Error() != "invalid holdout controller response" {
		t.Fatal("Pod authorization accepted join material")
	}
	p, err = c.StopHoldoutProvision(t.Context(), provisionAttempt, 1)
	if p != (HoldoutProvision{}) || err == nil || err.Error() != "invalid holdout controller response" {
		t.Fatal("stop accepted join material")
	}
}

func TestHoldoutSecretAuthorizationRejectsInvalidFraming(t *testing.T) {
	token := "uzw_" + strings.Repeat("A", 43)
	valid := `{"attempt_id":"` + provisionAttempt + `","namespace":"holdout-workers","run_id":"` + provisionAttempt + `","worker_id":"` + provisionAttempt + `","image_digest":"sha256:` + strings.Repeat("a", 64) + `","revision":2,"secret_create":"outstanding","pod_create":"unissued","bound":false,"stopping":false,"process_stopped":false,"stopped":false`
	for _, tc := range []struct {
		name, body string
		noStore    bool
	}{
		{"uncacheable required", valid + `,"join_token":"` + token + `"}`, false},
		{"missing token", valid + "}", true},
		{"trailing JSON", valid + `,"join_token":"` + token + `"}{}`, true},
		{"oversized", valid + `,"join_token":"` + token + `"}` + strings.Repeat(" ", 16<<10), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := provisionClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.noStore {
					w.Header().Set("Cache-Control", "no-store")
				}
				_, _ = io.WriteString(w, tc.body)
			})
			a, err := c.AuthorizeHoldoutCreate(t.Context(), provisionAttempt, 1, HoldoutProvisionSecret)
			if a != (HoldoutCreateAuthorization{}) || err == nil || strings.Contains(err.Error(), token) {
				t.Fatal("expected a sanitized failure without authorization")
			}
		})
	}
}

func provisionClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return New(server.URL, "synthetic-controller", time.Second, nil, nil)
}
