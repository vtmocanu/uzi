package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4771: the stored all-time Spend request shape and serving path, with no database.

func parseAllTime(query string, admin bool, section string, on bool) (analyticsRequest, string) {
	q, err := url.ParseQuery(query)
	if err != nil {
		panic(err)
	}
	return parseAnalyticsRequest(q, admin, section, uuid.New(), on)
}

func TestAnalyticsAllTimePrecedence(t *testing.T) {
	repo := uuid.New().String()
	const unfiltered = "window=all"
	cases := []struct {
		name  string
		query string
		on    string // message with the setting on
		off   string // message with the setting off
	}{
		{"unfiltered", unfiltered, "", msgAnalyticsWindowAllAllUsers},
		{"user=all", unfiltered + "&user=all", "", msgAnalyticsWindowAllAllUsers},
		{"tz=UTC explicit", unfiltered + "&tz=UTC", "", msgAnalyticsWindowAllAllUsers},
		{"valid split and breakdown", unfiltered + "&split=user&breakdown=user", "", msgAnalyticsWindowAllAllUsers},
		{"repo", unfiltered + "&repo=" + repo, msgAnalyticsAllTimeUnfilteredUTC, msgAnalyticsWindowAllAllUsers},
		{"harness", unfiltered + "&harness=claude", msgAnalyticsAllTimeUnfilteredUTC, msgAnalyticsWindowAllAllUsers},
		{"kind delivery", unfiltered + "&kind=delivery", msgAnalyticsAllTimeUnfilteredUTC, msgAnalyticsWindowAllAllUsers},
		{"kind supporting", unfiltered + "&kind=supporting", msgAnalyticsAllTimeUnfilteredUTC, msgAnalyticsWindowAllAllUsers},
		{"kind single", unfiltered + "&kind=issue", msgAnalyticsAllTimeUnfilteredUTC, msgAnalyticsWindowAllAllUsers},
		{"tz Paris", unfiltered + "&tz=Europe/Paris", msgAnalyticsAllTimeUnfilteredUTC, msgAnalyticsWindowAllAllUsers},
		{"filtered, bad split", unfiltered + "&harness=claude&split=nope", msgAnalyticsAllTimeUnfilteredUTC, msgAnalyticsWindowAllAllUsers},
		{"unfiltered, bad split", unfiltered + "&split=nope", "invalid split", msgAnalyticsWindowAllAllUsers},
		{"tz Local", unfiltered + "&tz=Local", "invalid tz", "invalid tz"},
		{"malformed repo", unfiltered + "&repo=nope", "invalid repo", "invalid repo"},
		{"bad harness", unfiltered + "&harness=nope", "invalid harness", "invalid harness"},
		{"bad kind", unfiltered + "&kind=nope", "invalid kind", "invalid kind"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, on := range []bool{true, false} {
				want := c.off
				if on {
					want = c.on
				}
				req, msg := parseAllTime(c.query, true, analytics.SectionSpend, on)
				if msg != want {
					t.Fatalf("setting on=%v: message %q, want %q", on, msg, want)
				}
				if wantPre := on && c.on == ""; msg == "" && req.precomputed != wantPre {
					t.Fatalf("setting on=%v: precomputed = %v, want %v", on, req.precomputed, wantPre)
				}
			}
		})
	}
}

// allTimeSections are the five sections an admin all-users window=all request is served for.
var allTimeSections = []string{analytics.SectionSpend, analytics.SectionReliability, analytics.SectionCapacity, analytics.SectionQuality, analytics.SectionFlow}

func TestAnalyticsAllTimeAdminAllUsersAllFiveSections(t *testing.T) {
	repo := uuid.New().String()
	for _, section := range allTimeSections {
		for _, q := range []string{"window=all", "window=all&user=all", "window=all&tz=UTC"} {
			req, msg := parseAllTime(q, true, section, true)
			if msg != "" || !req.precomputed {
				t.Fatalf("%s %q with the setting on: msg=%q precomputed=%v, want precomputed", section, q, msg, req.precomputed)
			}
			// Setting off: the old refusal.
			if _, msg := parseAllTime(q, true, section, false); msg != msgAnalyticsWindowAllAllUsers {
				t.Fatalf("%s %q with the setting off: %q, want %q", section, q, msg, msgAnalyticsWindowAllAllUsers)
			}
		}
		for _, q := range []string{"window=all&repo=" + repo, "window=all&harness=codex", "window=all&kind=delivery", "window=all&kind=chat", "window=all&tz=Europe/Paris"} {
			if _, msg := parseAllTime(q, true, section, true); msg != msgAnalyticsAllTimeUnfilteredUTC {
				t.Fatalf("%s %q with the setting on: %q, want %q", section, q, msg, msgAnalyticsAllTimeUnfilteredUTC)
			}
			if _, msg := parseAllTime(q, true, section, false); msg != msgAnalyticsWindowAllAllUsers {
				t.Fatalf("%s %q with the setting off: %q, want %q", section, q, msg, msgAnalyticsWindowAllAllUsers)
			}
		}
		// A single user's all-time view and the owner route stay live, on or off.
		for _, tc := range []struct {
			query string
			admin bool
		}{{"window=all&user=" + uuid.New().String(), true}, {"window=all", false}, {"window=all&harness=claude", false}} {
			for _, on := range []bool{true, false} {
				req, msg := parseAllTime(tc.query, tc.admin, section, on)
				if msg != "" || req.precomputed {
					t.Fatalf("%s %q admin=%v on=%v: msg=%q precomputed=%v, want live", section, tc.query, tc.admin, on, msg, req.precomputed)
				}
			}
		}
		// Other windows never use the stored path.
		if req, msg := parseAllTime("window=30d", true, section, true); msg != "" || req.precomputed {
			t.Fatalf("%s window=30d: msg=%q precomputed=%v", section, msg, req.precomputed)
		}
	}
}

func TestAnalyticsOptionWindowsFollowSetting(t *testing.T) {
	uid := uuid.New().String()
	cases := []struct {
		name  string
		query string
		admin bool
		on    bool
		want  []string
	}{
		{"admin all-users on", "", true, true, []string{"7d", "30d", "90d", "all"}},
		{"admin user=all on", "user=all", true, true, []string{"7d", "30d", "90d", "all"}},
		{"admin all-users off", "", true, false, []string{"7d", "30d", "90d"}},
		{"admin user=uuid on", "user=" + uid, true, true, []string{"7d", "30d", "90d", "all"}},
		{"admin user=uuid off", "user=" + uid, true, false, []string{"7d", "30d", "90d", "all"}},
		{"owner on", "", false, true, []string{"7d", "30d", "90d", "all"}},
		{"owner off", "", false, false, []string{"7d", "30d", "90d", "all"}},
	}
	for _, c := range cases {
		req, msg := parseAllTime(c.query, c.admin, analytics.SectionOptions, c.on)
		if msg != "" {
			t.Fatalf("%s: %s", c.name, msg)
		}
		if got := req.optionWindows(); !slices.Equal(got, c.want) {
			t.Fatalf("%s: windows %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAllTimeSpendKeys(t *testing.T) {
	keys := AllTimeSpendKeys()
	if len(keys) != 25 {
		t.Fatalf("%d keys, want 25", len(keys))
	}
	if keys[0] != "split=usage_model&breakdown=primary_model" || keys[1] != "split=usage_model&breakdown=harness" ||
		keys[5] != "split=harness&breakdown=primary_model" || keys[24] != "split=user&breakdown=user" {
		t.Fatalf("unexpected order: first %q, [1] %q, [5] %q, last %q", keys[0], keys[1], keys[5], keys[24])
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			t.Fatalf("duplicate key %q", k)
		}
		seen[k] = true
	}
}

func TestAnalyticsSnapshotStale(t *testing.T) {
	gen := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		interval time.Duration
		elapsed  time.Duration
		want     bool
	}{
		{"fresh", 4 * time.Hour, time.Hour, false},
		{"exactly twice", 4 * time.Hour, 8 * time.Hour, false},
		{"twice plus one microsecond", 4 * time.Hour, 8*time.Hour + time.Microsecond, true},
		{"near-max interval not stale", 2562047 * time.Hour, 24 * time.Hour, false},
	} {
		if got := analyticsSnapshotStale(gen.Add(tc.elapsed), gen, tc.interval); got != tc.want {
			t.Fatalf("%s: stale = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Exactly twice a near-max interval (beyond what one Duration holds) is not stale; a microsecond
	// later is.
	big := 2562047 * time.Hour
	boundary := gen.Add(big).Add(big)
	if analyticsSnapshotStale(boundary, gen, big) || !analyticsSnapshotStale(boundary.Add(time.Microsecond), gen, big) {
		t.Fatal("near-max interval boundary is wrong")
	}
	// A near-max interval pushes the deadline far out: the computation must neither wrap nor panic.
	if analyticsSnapshotStale(gen.AddDate(500, 0, 0), gen, 2562047*time.Hour) {
		t.Fatal("500 years after generation with a near-max interval reported stale")
	}
}

// fakeDocs is a counting stand-in for the stored-document read.
type fakeDocs struct {
	reads int
	doc   []byte
	at    time.Time
	err   error
	keys  []string
}

func (f *fakeDocs) read(_ context.Context, section, key string) ([]byte, time.Time, error) {
	f.reads++
	f.keys = append(f.keys, section+"|"+key)
	return f.doc, f.at, f.err
}

func newPrecomputedHandler(t *testing.T, docs *fakeDocs, now time.Time) (*Handler, *countingBeginner) {
	t.Helper()
	begin := &countingBeginner{}
	h := newAnalyticsUnitHandler(t, begin)
	h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	h.now = func() time.Time { return now }
	h.analyticsPrecomputedDoc = docs.read
	return h, begin
}

func serveAdminSpend(h *Handler, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.AdminAnalyticsSpend(rec, analyticsGet(store.User{ID: uuid.New(), IsAdmin: true}, "/api/admin/analytics/spend?"+query))
	return rec
}

func TestAnalyticsAllTimeServePending(t *testing.T) {
	docs := &fakeDocs{err: pgx.ErrNoRows}
	h, begin := newPrecomputedHandler(t, docs, time.Now())
	rec := serveAdminSpend(h, "window=all")
	if rec.Code != http.StatusServiceUnavailable || rec.Result().Header.Get("Retry-After") != "60" || rec.Result().Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("status %d Retry-After %q Cache-Control %q", rec.Code, rec.Result().Header.Get("Retry-After"), rec.Result().Header.Get("Cache-Control"))
	}
	if !strings.Contains(rec.Body.String(), "analytics snapshot pending, retry later") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if begin.calls.Load() != 0 {
		t.Fatal("a stored read began a snapshot transaction")
	}
}

func TestAnalyticsAllTimeServeReadErrors(t *testing.T) {
	h, _ := newPrecomputedHandler(t, &fakeDocs{err: context.DeadlineExceeded}, time.Now())
	rec := serveAdminSpend(h, "window=all")
	if rec.Code != http.StatusServiceUnavailable || rec.Result().Header.Get("Retry-After") != "1" || rec.Result().Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("timeout: status %d Retry-After %q", rec.Code, rec.Result().Header.Get("Retry-After"))
	}
	h, _ = newPrecomputedHandler(t, &fakeDocs{err: errors.New("boom secret detail")}, time.Now())
	rec = serveAdminSpend(h, "window=all")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("other error: status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestAnalyticsAllTimeServeRejectsNonObjectDoc(t *testing.T) {
	for _, doc := range []string{"", "{}", " { } ", "[1]", "null", `"x"`, `{"a":1`, "{x}", `{"a":1,}`} {
		h, _ := newPrecomputedHandler(t, &fakeDocs{doc: []byte(doc), at: time.Now()}, time.Now())
		rec := serveAdminSpend(h, "window=all")
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "snapshot") {
			t.Fatalf("doc %q: status %d body %s", doc, rec.Code, rec.Body.String())
		}
	}
}

// The spliced bytes equal what httpx.JSON writes for the corresponding wrapper DTO, and the
// snapshot member reflects the interval at the handler's clock.
func TestAnalyticsAllTimeServeSplicedBytesEqualEncoder(t *testing.T) {
	gen := time.Date(2031, 3, 4, 5, 6, 7, 123456000, time.UTC)
	var spend apitypes.AnalyticsSpendDTO
	spend.SelectedUser = "all"
	spend.Scope = apitypes.AnalyticsScopeDTO{Route: "admin", User: "all"}
	spend.Split.Dimension = "repo<&>"
	stored, err := json.Marshal(spend)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		now   time.Time
		stale bool
	}{
		{"fresh", gen.Add(time.Hour), false},
		{"exactly twice", gen.Add(8 * time.Hour), false},
		{"past twice", gen.Add(8*time.Hour + time.Microsecond), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := &fakeDocs{doc: stored, at: gen}
			h, begin := newPrecomputedHandler(t, docs, tc.now)
			rec := serveAdminSpend(h, "window=all&split=repo&breakdown=kind")
			if rec.Code != http.StatusOK || rec.Result().Header.Get("Cache-Control") != "private, no-store" || rec.Result().Header.Get("Content-Type") != "application/json" {
				t.Fatalf("status %d headers %v", rec.Code, rec.Result().Header)
			}
			var decoded apitypes.AnalyticsSpendDTO
			if err := json.Unmarshal(stored, &decoded); err != nil {
				t.Fatal(err)
			}
			want := httptest.NewRecorder()
			httpx.JSON(want, http.StatusOK, apitypes.AnalyticsSpendSnapshotDTO{
				AnalyticsSpendDTO: decoded,
				Snapshot:          apitypes.AnalyticsSnapshotMetaDTO{GeneratedAt: gen, Stale: tc.stale},
			})
			if !bytes.Equal(rec.Body.Bytes(), want.Body.Bytes()) {
				t.Fatalf("spliced body differs from the encoder's\n got: %.300s\nwant: %.300s", rec.Body.String(), want.Body.String())
			}
			if !slices.Equal(docs.keys, []string{"spend|split=repo&breakdown=kind"}) {
				t.Fatalf("read keys %v", docs.keys)
			}
			if begin.calls.Load() != 0 {
				t.Fatal("a stored read began a snapshot transaction")
			}
		})
	}
}

func TestAnalyticsAllTimeServeUserOmittedAndAllReadTheSameKey(t *testing.T) {
	stored := []byte(`{"selected_user":"all"}`)
	docs := &fakeDocs{doc: stored, at: time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)}
	h, _ := newPrecomputedHandler(t, docs, docs.at.Add(time.Hour))
	a := serveAdminSpend(h, "window=all")
	b := serveAdminSpend(h, "window=all&user=all")
	if a.Code != http.StatusOK || a.Body.String() != b.Body.String() {
		t.Fatalf("omitted %d %q vs user=all %d %q", a.Code, a.Body.String(), b.Code, b.Body.String())
	}
	if !slices.Equal(docs.keys, []string{"spend|split=usage_model&breakdown=repo", "spend|split=usage_model&breakdown=repo"}) {
		t.Fatalf("keys %v", docs.keys)
	}
}

func TestAnalyticsAllTimeFilteredNeverReadsStored(t *testing.T) {
	docs := &fakeDocs{doc: []byte(`{"a":1}`), at: time.Now()}
	h, _ := newPrecomputedHandler(t, docs, time.Now())
	rec := serveAdminSpend(h, "window=all&harness=claude")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), msgAnalyticsAllTimeUnfilteredUTC) || docs.reads != 0 {
		t.Fatalf("status %d body %s reads %d", rec.Code, rec.Body.String(), docs.reads)
	}
}

func TestAllTimeSectionsRegistry(t *testing.T) {
	secs := AllTimeSections(0)
	wantNames := []string{"spend", "reliability", "capacity", "quality", "flow"}
	wantCounts := []int{25, 5, 1, 1, 1}
	if len(secs) != len(wantNames) {
		t.Fatalf("%d sections, want %d", len(secs), len(wantNames))
	}
	total := 0
	for i, sec := range secs {
		if sec.Name != wantNames[i] || len(sec.Keys) != wantCounts[i] || sec.Build == nil {
			t.Fatalf("section %d = %q with %d keys (build nil: %v), want %q with %d", i, sec.Name, len(sec.Keys), sec.Build == nil, wantNames[i], wantCounts[i])
		}
		total += len(sec.Keys)
	}
	if total != 33 {
		t.Fatalf("%d keys in all, want 33", total)
	}
	if secs[0].Name != AllTimeSpendSection || !slices.Equal(secs[0].Keys, AllTimeSpendKeys()) {
		t.Fatal("the spend section does not carry AllTimeSpendKeys")
	}
	want := []string{"breakdown=primary_model", "breakdown=harness", "breakdown=repo", "breakdown=kind", "breakdown=user"}
	if !slices.Equal(secs[1].Keys, want) {
		t.Fatalf("reliability keys %v, want %v", secs[1].Keys, want)
	}
	for _, i := range []int{2, 3, 4} {
		if !slices.Equal(secs[i].Keys, []string{"default"}) {
			t.Fatalf("%s keys %v, want [default]", secs[i].Name, secs[i].Keys)
		}
	}
}

// Every stored variant key is the key the request of that variant reads, and the keys are distinct.
func TestAllTimeVariantKeysMatchRequestKeys(t *testing.T) {
	for _, section := range allTimeSections {
		seen := map[string]bool{}
		for _, v := range allTimeVariants(section) {
			req, msg := parseAnalyticsRequest(v.query, true, section, uuid.Nil, true)
			if msg != "" || !req.precomputed || storedKey(req) != v.key || seen[v.key] {
				t.Fatalf("%s %q: msg=%q precomputed=%v read key %q (duplicate %v)", section, v.key, msg, req.precomputed, storedKey(req), seen[v.key])
			}
			seen[v.key] = true
		}
	}
}

// The stored Capacity document drops only the final gauges member: gauges is the last member of the
// marshalled DTO, and the bytes before it are kept exactly.
func TestCapacityGaugesIsTheLastMember(t *testing.T) {
	typ := reflect.TypeOf(apitypes.AnalyticsCapacityDTO{})
	last := typ.Field(typ.NumField() - 1)
	if tag := last.Tag.Get("json"); tag != "gauges" {
		t.Fatalf("last field of AnalyticsCapacityDTO is %s with json tag %q, want gauges", last.Name, tag)
	}
	var dto apitypes.AnalyticsCapacityDTO
	dto.SelectedUser = "all"
	dto.Filters.Kinds = []string{"issue"}
	dto.Gauges.Anthropic.Identities = []apitypes.AnalyticsCapacityAnthropicIdentityDTO{{Label: "x<y"}}
	full, err := json.Marshal(dto)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndex(full, []byte(`,"gauges":`))
	if i < 0 {
		t.Fatalf("no gauges member in %.200s", full)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(full, &members); err != nil || members["gauges"] == nil {
		t.Fatalf("decode: %v", err)
	}
	got, err := encodeCapacityWithoutGauges(dto)
	if err != nil {
		t.Fatal(err)
	}
	if want := append(append([]byte{}, full[:i]...), '}'); !bytes.Equal(got, want) {
		t.Fatalf("document = %.300s\nwant     %.300s", got, want)
	}
	var kept map[string]json.RawMessage
	if err := json.Unmarshal(got, &kept); err != nil || len(kept) != len(members)-1 || kept["gauges"] != nil {
		t.Fatalf("kept members %d (%v), want %d without gauges", len(kept), err, len(members)-1)
	}
}

func serveAdminSection(h *Handler, user store.User, section, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.serveAnalytics(rec, analyticsGet(user, "/api/admin/analytics/"+section+"?"+query), true, section)
	return rec
}

const pcGenLiteral = "2031-03-04T05:06:07.123456Z"

func pcGen() time.Time { return time.Date(2031, 3, 4, 5, 6, 7, 123456000, time.UTC) }

// The stored-serving table over the four sections that take no live read: the stored bytes plus the
// snapshot member, the headers, the pending 503, the refusal with the setting off or a filter, and
// no snapshot transaction or admission slot.
func TestAnalyticsAllTimeServeTable(t *testing.T) {
	admin := store.User{ID: uuid.New(), IsAdmin: true}
	cases := []struct {
		section string
		query   string
		key     string
	}{
		{analytics.SectionSpend, "window=all&split=repo&breakdown=kind", "spend|split=repo&breakdown=kind"},
		{analytics.SectionReliability, "window=all&breakdown=harness", "reliability|breakdown=harness"},
		{analytics.SectionReliability, "window=all", "reliability|breakdown=primary_model"},
		{analytics.SectionQuality, "window=all", "quality|default"},
		{analytics.SectionFlow, "window=all", "flow|default"},
	}
	stored := []byte(`{"selected_user":"all"}`)
	for _, tc := range cases {
		t.Run(tc.section+"/"+tc.query, func(t *testing.T) {
			for _, tt := range []struct {
				name  string
				now   time.Time
				stale string
			}{{"fresh", pcGen().Add(time.Hour), "false"}, {"exactly twice", pcGen().Add(8 * time.Hour), "false"}, {"past twice", pcGen().Add(8*time.Hour + time.Microsecond), "true"}} {
				docs := &fakeDocs{doc: stored, at: pcGen()}
				h, begin := newPrecomputedHandler(t, docs, tt.now)
				rec := serveAdminSection(h, admin, tc.section, tc.query)
				want := `{"selected_user":"all","snapshot":{"generated_at":"` + pcGenLiteral + `","stale":` + tt.stale + `}}` + "\n"
				if rec.Code != http.StatusOK || rec.Body.String() != want {
					t.Fatalf("%s: status %d body %q, want %q", tt.name, rec.Code, rec.Body.String(), want)
				}
				if rec.Result().Header.Get("Cache-Control") != "private, no-store" || rec.Result().Header.Get("Content-Type") != "application/json" {
					t.Fatalf("%s: headers %v", tt.name, rec.Result().Header)
				}
				if !slices.Equal(docs.keys, []string{tc.key}) || begin.calls.Load() != 0 {
					t.Fatalf("%s: read keys %v, begins %d", tt.name, docs.keys, begin.calls.Load())
				}
			}
			// Pending.
			h, begin := newPrecomputedHandler(t, &fakeDocs{err: pgx.ErrNoRows}, time.Now())
			rec := serveAdminSection(h, admin, tc.section, tc.query)
			if rec.Code != http.StatusServiceUnavailable || rec.Result().Header.Get("Retry-After") != "60" ||
				rec.Result().Header.Get("Cache-Control") != "private, no-store" || !strings.Contains(rec.Body.String(), "analytics snapshot pending, retry later") || begin.calls.Load() != 0 {
				t.Fatalf("pending: status %d headers %v body %s begins %d", rec.Code, rec.Result().Header, rec.Body.String(), begin.calls.Load())
			}
			// Non-object document.
			h, _ = newPrecomputedHandler(t, &fakeDocs{doc: []byte("{}"), at: pcGen()}, time.Now())
			if rec := serveAdminSection(h, admin, tc.section, tc.query); rec.Code != http.StatusInternalServerError {
				t.Fatalf("empty object: status %d", rec.Code)
			}
		})
	}
}

// Reliability selects its stored document by breakdown, and an omitted user reads what user=all reads.
func TestAnalyticsAllTimeServeReliabilityKeyAndUserAll(t *testing.T) {
	admin := store.User{ID: uuid.New(), IsAdmin: true}
	for _, section := range []string{analytics.SectionReliability, analytics.SectionQuality, analytics.SectionFlow, analytics.SectionSpend} {
		docs := &fakeDocs{doc: []byte(`{"selected_user":"all"}`), at: pcGen()}
		h, _ := newPrecomputedHandler(t, docs, pcGen().Add(time.Hour))
		a := serveAdminSection(h, admin, section, "window=all")
		b := serveAdminSection(h, admin, section, "window=all&user=all")
		if a.Code != http.StatusOK || a.Body.String() != b.Body.String() || len(docs.keys) != 2 || docs.keys[0] != docs.keys[1] {
			t.Fatalf("%s: omitted %d vs user=all %d, keys %v", section, a.Code, b.Code, docs.keys)
		}
	}
	docs := &fakeDocs{doc: []byte(`{"a":1}`), at: pcGen()}
	h, _ := newPrecomputedHandler(t, docs, pcGen())
	for _, b := range []string{"primary_model", "harness", "repo", "kind", "user"} {
		serveAdminSection(h, admin, analytics.SectionReliability, "window=all&breakdown="+b)
	}
	want := []string{"reliability|breakdown=primary_model", "reliability|breakdown=harness", "reliability|breakdown=repo", "reliability|breakdown=kind", "reliability|breakdown=user"}
	if !slices.Equal(docs.keys, want) {
		t.Fatalf("keys %v, want %v", docs.keys, want)
	}
}

// With the setting off, or a filter or a non-UTC zone, none of the five sections reads a stored
// document or begins a transaction.
func TestAnalyticsAllTimeRefusalsNeverReadStored(t *testing.T) {
	admin := store.User{ID: uuid.New(), IsAdmin: true}
	for _, section := range allTimeSections {
		docs := &fakeDocs{doc: []byte(`{"a":1}`), at: time.Now()}
		h, begin := newPrecomputedHandler(t, docs, time.Now())
		rec := serveAdminSection(h, admin, section, "window=all&tz=Europe/Paris")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "all-time view across all users is only available unfiltered in UTC") {
			t.Fatalf("%s filtered: %d %s", section, rec.Code, rec.Body.String())
		}
		h.cfg.AnalyticsSnapshotInterval = 0
		rec = serveAdminSection(h, admin, section, "window=all")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "window all not available for all users") {
			t.Fatalf("%s off: %d %s", section, rec.Code, rec.Body.String())
		}
		if docs.reads != 0 || begin.calls.Load() != 0 {
			t.Fatalf("%s: reads %d begins %d, want none", section, docs.reads, begin.calls.Load())
		}
	}
}

// Capacity reads the stored document before admission: a pending snapshot is 503 with Retry-After 60
// even while the caller's capacity slot is taken, and a present one then meets the busy 503.
func TestAnalyticsAllTimeCapacityPendingBeforeAdmission(t *testing.T) {
	admin := store.User{ID: uuid.New(), IsAdmin: true}
	docs := &fakeDocs{err: pgx.ErrNoRows}
	h, begin := newPrecomputedHandler(t, docs, time.Now())
	release, err := h.analyticsDeps.admission.Acquire(admin.ID.String(), analytics.SectionCapacity)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rec := serveAdminSection(h, admin, analytics.SectionCapacity, "window=all")
	if rec.Code != http.StatusServiceUnavailable || rec.Result().Header.Get("Retry-After") != "60" || begin.calls.Load() != 0 {
		t.Fatalf("pending: %d Retry-After %q begins %d", rec.Code, rec.Result().Header.Get("Retry-After"), begin.calls.Load())
	}
	docs.err, docs.doc, docs.at = nil, []byte(`{"selected_user":"all"}`), pcGen()
	rec = serveAdminSection(h, admin, analytics.SectionCapacity, "window=all")
	if rec.Code != http.StatusServiceUnavailable || rec.Result().Header.Get("Retry-After") != "1" ||
		!strings.Contains(rec.Body.String(), "analytics busy, retry shortly") || begin.calls.Load() != 0 {
		t.Fatalf("busy: %d Retry-After %q %s begins %d", rec.Code, rec.Result().Header.Get("Retry-After"), rec.Body.String(), begin.calls.Load())
	}
	if !slices.Equal(docs.keys, []string{"capacity|default", "capacity|default"}) {
		t.Fatalf("keys %v", docs.keys)
	}
}
