package uzicli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

func TestHTTPClientGetMySlackPrefs(t *testing.T) {
	const common = `"outcome":"ping","progress":"card_only","health":"card_only","automation":"off",` +
		`"quiet_start":"22:00","quiet_end":"08:00","decisions_respect_quiet":true,"tz":"Europe/Bucharest","tz_source":"slack"`
	at := "08:30"
	for _, tc := range []struct {
		name         string
		body         string
		wantDigest   *string
		wantReported bool
	}{
		{"digest time", `{` + common + `,"digest_at":"08:30"}`, &at, true},
		// null is the server saying the digest is off: reported, with no time.
		{"digest off (null)", `{` + common + `,"digest_at":null}`, nil, true},
		// An older server sends no digest_at key at all: not reported, so the CLI must not say "off".
		{"older server omits the key", `{` + common + `}`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodGet || r.URL.Path != "/api/me/slack/prefs" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			got, err := newTestClient(srv).GetMySlackPrefs(context.Background())
			if err != nil || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			want := SlackPrefsReply{
				SlackNotifyPrefsDTO: apitypes.SlackNotifyPrefsDTO{Outcome: "ping", Progress: "card_only", Health: "card_only", Automation: "off",
					QuietStart: "22:00", QuietEnd: "08:00", DecisionsRespectQuiet: true, DigestAt: tc.wantDigest,
					TZ: "Europe/Bucharest", TZSource: apitypes.SlackTZSourceSlack},
				DigestReported: tc.wantReported,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestHTTPClientSetMySlackPrefsSendsOnlySetFields(t *testing.T) {
	cardOnly, off := apitypes.SlackNotifyCardOnly, apitypes.SlackNotifyOff
	start, end, none, yes, no := "22:00", "08:00", "", true, false
	digestTime, digestOnly := "08:30", apitypes.SlackNotifyDigestOnly
	for _, tc := range []struct {
		name string
		req  SlackPrefsUpdate
		body string
	}{
		{"one field", SlackPrefsUpdate{Progress: &cardOnly}, `{"progress":"card_only"}`},
		{"two fields", SlackPrefsUpdate{Outcome: &cardOnly, Automation: &off}, `{"outcome":"card_only","automation":"off"}`},
		{"all fields", SlackPrefsUpdate{Outcome: &cardOnly, Progress: &cardOnly, Health: &cardOnly, Automation: &off},
			`{"outcome":"card_only","progress":"card_only","health":"card_only","automation":"off"}`},
		// Quiet hours: a window sends both times; off sends both as "" (a pointer to "" is not dropped).
		{"quiet window", SlackPrefsUpdate{QuietStart: &start, QuietEnd: &end}, `{"quiet_start":"22:00","quiet_end":"08:00"}`},
		{"quiet off", SlackPrefsUpdate{QuietStart: &none, QuietEnd: &none}, `{"quiet_start":"","quiet_end":""}`},
		{"decisions opt-in on", SlackPrefsUpdate{DecisionsRespectQuiet: &yes}, `{"decisions_respect_quiet":true}`},
		{"decisions opt-in off", SlackPrefsUpdate{DecisionsRespectQuiet: &no}, `{"decisions_respect_quiet":false}`},
		{"run details on", SlackPrefsUpdate{ShowRunDetails: &yes}, `{"show_run_details":true}`},
		{"run details off", SlackPrefsUpdate{ShowRunDetails: &no}, `{"show_run_details":false}`},
		{"class with quiet hours and opt-in", SlackPrefsUpdate{Outcome: &cardOnly, QuietStart: &start, QuietEnd: &end, DecisionsRespectQuiet: &yes},
			`{"outcome":"card_only","quiet_start":"22:00","quiet_end":"08:00","decisions_respect_quiet":true}`},
		// The daily digest: a time sets it; a pointer to "" is sent (not dropped) and turns it off.
		{"digest time", SlackPrefsUpdate{DigestAt: &digestTime}, `{"digest_at":"08:30"}`},
		{"digest off", SlackPrefsUpdate{DigestAt: &none}, `{"digest_at":""}`},
		{"digest only with its time", SlackPrefsUpdate{Automation: &digestOnly, DigestAt: &digestTime}, `{"automation":"digest_only","digest_at":"08:30"}`},
		{"no digest key when unset", SlackPrefsUpdate{Automation: &off}, `{"automation":"off"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody string
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				if r.Method != http.MethodPut || r.URL.Path != "/api/me/slack/prefs" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				// A different stored value proves the client decodes the reply instead of echoing.
				_, _ = w.Write([]byte(`{"outcome":"card_only","progress":"ping","health":"ping","automation":"off"}`))
			}))
			defer srv.Close()
			got, err := newTestClient(srv).SetMySlackPrefs(context.Background(), tc.req)
			if err != nil || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if gotBody != tc.body {
				t.Fatalf("body = %s, want %s", gotBody, tc.body)
			}
			want := SlackPrefsReply{SlackNotifyPrefsDTO: apitypes.SlackNotifyPrefsDTO{Outcome: "card_only", Progress: "ping", Health: "ping", Automation: "off"}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestHTTPClientSlackPrefsErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		code       int
	}{
		{"older server 404", `{"error":"not found"}`, http.StatusNotFound, ExitNotFound},
		{"read-only token 403", `{"error":"read-only token cannot change Slack notification preferences"}`, http.StatusForbidden, ExitAuth},
		{"invalid value 400", `{"error":"outcome must be one of: ping, card_only"}`, http.StatusBadRequest, 0},
		{"malformed 200", `{"outcome":`, http.StatusOK, 0},
		{"digest-only without a digest time 400", `{"error":"Set a daily digest time before choosing Digest only for automation"}`, http.StatusBadRequest, ExitUsage},
		{"clearing the digest under digest-only 400", `{"error":"Choose Ping me or Off for automation first"}`, http.StatusBadRequest, ExitUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := newTestClient(srv)
			v := apitypes.SlackNotifyPing
			_, getErr := c.GetMySlackPrefs(context.Background())
			_, setErr := c.SetMySlackPrefs(context.Background(), SlackPrefsUpdate{Outcome: &v})
			for op, err := range map[string]error{"get": getErr, "set": setErr} {
				if err == nil {
					t.Errorf("%s: expected an error", op)
					continue
				}
				var ee *ExitError
				if tc.code != 0 && (!errors.As(err, &ee) || ee.Code != tc.code) {
					t.Errorf("%s: error %v, want exit code %d", op, err, tc.code)
				}
			}
		})
	}
}

// The server's refusal text reaches the caller verbatim, so the CLI shows what to do next.
func TestHTTPClientSetMySlackPrefsSurfacesDigestRefusals(t *testing.T) {
	digestOnly, none := apitypes.SlackNotifyDigestOnly, ""
	for _, tc := range []struct {
		name string
		req  SlackPrefsUpdate
		msg  string
	}{
		{"digest-only with no time", SlackPrefsUpdate{Automation: &digestOnly}, "Set a daily digest time before choosing Digest only for automation"},
		{"turning the digest off under digest-only", SlackPrefsUpdate{DigestAt: &none}, "Choose Ping me or Off for automation first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"` + tc.msg + `"}`))
			}))
			defer srv.Close()
			_, err := newTestClient(srv).SetMySlackPrefs(context.Background(), tc.req)
			var ee *ExitError
			if !errors.As(err, &ee) || ee.Code != ExitUsage || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, want exit %d containing %q", err, ExitUsage, tc.msg)
			}
		})
	}
}
