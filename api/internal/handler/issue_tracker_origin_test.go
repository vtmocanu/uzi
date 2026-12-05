package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
	"github.com/vtmocanu/uzi/api/internal/issuetrackersvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestIssueTrackerConnectRefusesWrongOrigin(t *testing.T) {
	srv := asanatest.NewOriginServer(t)
	for _, tc := range []struct{ kind, base string }{
		{"asana", "https://tracker.example.test"},
		{"youtrack", srv.URL},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			cfg := config.Config{IssueTrackerAllowedBaseURLs: []string{tc.base}}
			h := &Handler{cfg: cfg, issueTrackers: issuetrackersvc.New(nil, nil, cfg.IssueTrackerBaseURLAllowed, nil)}
			body := fmt.Sprintf(`{"kind":%q,"base_url":%q,"token":%q}`, tc.kind, tc.base, strings.Repeat("x", 20))
			req := httptest.NewRequest(http.MethodPost, "/api/issue-trackers/connections", strings.NewReader(body))
			req = req.WithContext(mw.ContextWithUser(req.Context(), store.User{}))
			rec := httptest.NewRecorder()
			srv.ResetRequests()
			h.CreateIssueTrackerConnection(rec, req)
			if got := srv.Requests(); len(got) != 0 {
				t.Errorf("unexpected outbound requests: %v", got)
			}
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "base URL is not valid for this issue tracker kind") {
				t.Errorf("got %d %s, want a 400 explaining the kind/base URL mismatch", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestIssueTrackerConfigURLsByKind(t *testing.T) {
	const asana = "https://app.asana.com"
	const first = "https://first.example.test"
	const second = "https://second.example.test"
	for _, tc := range []struct {
		name    string
		allowed []string
		want    map[string][]string
	}{
		{"empty", nil, map[string][]string{}},
		{"YouTrack only", []string{first}, map[string][]string{"youtrack": {first}}},
		{"Asana only", []string{asana}, map[string][]string{"asana": {asana}}},
		{"Asana host with port or final dot", []string{asana + ":443", asana + "."}, map[string][]string{}},
		{"both", []string{first, asana, second}, map[string][]string{"youtrack": {first, second}, "asana": {asana}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{cfg: config.Config{IssueTrackerAllowedBaseURLs: tc.allowed}}
			rec := httptest.NewRecorder()
			h.IssueTrackerConfig(rec, httptest.NewRequest(http.MethodGet, "/api/issue-trackers/config", nil))
			var cfg struct {
				URLsByKind map[string][]string `json:"base_urls_by_kind"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || !reflect.DeepEqual(cfg.URLsByKind, tc.want) {
				t.Errorf("got %d %s, want URLs by kind %v", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}
