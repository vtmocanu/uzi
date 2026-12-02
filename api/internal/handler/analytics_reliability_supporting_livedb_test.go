package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
)

// Issue #4898: LiveDB tests of supporting_failures through the real router and a real database.
// Every test claims a calendar year of its own (see analytics_livedb_test.go) and runs with a
// fixed clock; the years 2061 and 2063 to 2072 are this file's.

// A failed chat run (repo-less) and a failed issue run for one owner: the response reports the
// chat failure in supporting_failures, and every delivery figure still counts only the issue run.
func TestAnalyticsReliabilitySupportingFailuresSmokeLiveDB(t *testing.T) {
	f := newAnFixture(t, 2061)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supsmoke")
	at := f.now.Add(-5 * time.Hour)
	f.relRun(relSeed{user: owner, repo: repo, status: "failed", origin: "agent_failure", created: at})
	chat := f.relRun(relSeed{user: owner, kind: runkind.Chat, status: "failed", origin: "agent_failure", created: at})

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	if !dto.Applicable || dto.Totals.Current.Finished != 1 || dto.Totals.Current.Outcomes.Failed != 1 {
		t.Fatalf("delivery totals = applicable %v %+v, want only the issue run counted", dto.Applicable, dto.Totals.Current)
	}
	sf := dto.SupportingFailures
	if sf == nil {
		t.Fatal("supporting_failures missing from a live response")
	}
	var kinds []string
	for _, k := range sf.Kinds {
		kinds = append(kinds, k.Kind)
	}
	if want := []string{"cross_check", "judge", "chat", "eval_trial", "eval_grade", "eval_holdout"}; !slices.Equal(kinds, want) {
		t.Fatalf("supporting kinds = %v, want %v in order", kinds, want)
	}
	for _, k := range sf.Kinds {
		if k.Kind != "chat" {
			if k.Finished != 0 || k.Failed != 0 || k.Latest != nil {
				t.Fatalf("kind %s = %+v, want zero counts and no latest", k.Kind, k)
			}
			continue
		}
		if k.Finished != 1 || k.Failed != 1 || k.Latest == nil || k.Latest.RunID != chat.String() ||
			k.Latest.Origin != "agent_failure" || k.Latest.UserID != owner.String() {
			t.Fatalf("chat = %+v latest %+v, want finished 1, failed 1 and the chat run %s", k, k.Latest, chat)
		}
	}
}

// supKinds is the documented default selection and order, a literal independent of the
// handler's own list.
var supKinds = []string{"cross_check", "judge", "chat", "eval_trial", "eval_grade", "eval_holdout"}

// supSeed is one supporting run to seed. The zero value of each field is the common case: a
// failed run on the claude harness that ended an hour after it was created.
type supSeed struct {
	id           uuid.UUID // zero: generated
	user         uuid.UUID
	repo         uuid.UUID // required for cross_check and evaluation runs; forbidden for chat and judge
	target       uuid.UUID // required for cross_check and judge: a delivery run in the "before" state
	kind         string
	status       string    // default failed
	origin       string    // fail_origin; "" is NULL
	harness      string    // default claude
	created      time.Time // required
	finished     time.Time // zero: created + 1h for a terminal status
	finishedNull bool      // finished_at stays NULL even for a terminal status
	statusSince  time.Time // zero: finished_at, else created_at
}

// supInsert inserts one supporting run that satisfies runs_kind_shape: judge
// and chat are repo-less, a judge and a cross_check name their target, a cross_check and the
// eval supporting kinds are report-only, and a cross_check carries a wall-clock budget. The eval kinds need
// no eval row: the only foreign key is from the eval tables to runs.
func supInsert(t *testing.T, pool *pgxpool.Pool, s supSeed) uuid.UUID {
	t.Helper()
	id := s.id
	if id == uuid.Nil {
		id = uuid.New()
	}
	if s.status == "" {
		s.status = "failed"
	}
	if s.harness == "" {
		s.harness = "claude"
	}
	if s.created.IsZero() || s.user == uuid.Nil {
		t.Fatalf("supSeed %+v needs a user and a created time", s)
	}
	var repo, target any
	report := false
	var budget any
	switch s.kind {
	case runkind.Chat:
		if s.repo != uuid.Nil || s.target != uuid.Nil {
			t.Fatalf("chat run takes no repo and no target: %+v", s)
		}
	case runkind.Judge:
		if s.repo != uuid.Nil || s.target == uuid.Nil {
			t.Fatalf("judge run takes a target and no repo: %+v", s)
		}
		target = s.target
	case runkind.CrossCheck:
		if s.repo == uuid.Nil || s.target == uuid.Nil {
			t.Fatalf("cross_check run takes a repo and a target: %+v", s)
		}
		repo, target, report = s.repo, s.target, true
		budget = 600
	case runkind.EvalTrial, runkind.EvalGrade, runkind.EvalHoldout:
		if s.repo == uuid.Nil || s.target != uuid.Nil {
			t.Fatalf("%s run takes a repo and no target: %+v", s.kind, s)
		}
		repo, report = s.repo, true
	default:
		t.Fatalf("supInsert seeds supporting kinds only, got %q", s.kind)
	}
	terminal := s.status == "completed" || s.status == "failed" || s.status == "cancelled"
	var finished any
	since := s.statusSince
	switch {
	case s.finishedNull:
	case !s.finished.IsZero():
		finished = s.finished
	case terminal:
		finished = s.created.Add(time.Hour)
	}
	if since.IsZero() {
		since = s.created
		if f, ok := finished.(time.Time); ok {
			since = f
		}
	}
	var origin any
	if s.origin != "" {
		origin = s.origin
	}
	cliMustExec(t, pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_title, issue_description, status, kind, created_at, status_since,
		                   finished_at, harness, fail_origin, target_run_id, report_only, budget_wall_seconds)
		 VALUES ($1, $2, $3, 't', 'd', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		id, s.user, repo, s.status, s.kind, s.created, since, finished, s.harness, origin, target, report, budget)
	return id
}

func (f *anFixture) sup(s supSeed) uuid.UUID {
	f.t.Helper()
	return supInsert(f.t, f.pool, s)
}

// supTarget seeds the delivery run that judge and cross_check runs target. A paired test seeds it
// before its "before" capture, so the delivery state is identical on both sides.
func (f *anFixture) supTarget(user, repo uuid.UUID) uuid.UUID {
	f.t.Helper()
	return f.relRun(relSeed{user: user, repo: repo, created: f.now.Add(-48 * time.Hour)})
}

// supLatest is the expected latest failure of one kind.
type supLatest struct {
	run    uuid.UUID
	origin string
	user   uuid.UUID
	at     time.Time
}

func supKind(t *testing.T, label string, dto apitypes.AnalyticsReliabilityDTO, kind string) apitypes.AnalyticsReliabilitySupportingKindDTO {
	t.Helper()
	if dto.SupportingFailures == nil {
		t.Fatalf("%s: supporting_failures missing from a live response", label)
	}
	for _, k := range dto.SupportingFailures.Kinds {
		if k.Kind == kind {
			return k
		}
	}
	t.Fatalf("%s: no %s entry in supporting_failures %+v", label, kind, dto.SupportingFailures.Kinds)
	return apitypes.AnalyticsReliabilitySupportingKindDTO{}
}

// supWant asserts one kind's finished and failed counts and its latest failure (nil: none).
func supWant(t *testing.T, label string, dto apitypes.AnalyticsReliabilityDTO, kind string, finished, failed int64, latest *supLatest) {
	t.Helper()
	k := supKind(t, label, dto, kind)
	if k.Finished != finished || k.Failed != failed {
		t.Fatalf("%s: %s finished/failed = %d/%d, want %d/%d", label, kind, k.Finished, k.Failed, finished, failed)
	}
	switch {
	case latest == nil && k.Latest != nil:
		t.Fatalf("%s: %s latest = %+v, want null", label, kind, *k.Latest)
	case latest != nil && k.Latest == nil:
		t.Fatalf("%s: %s latest = null, want run %s", label, kind, latest.run)
	case latest != nil:
		l := k.Latest
		if l.RunID != latest.run.String() || l.Origin != latest.origin || l.UserID != latest.user.String() || !l.FailedAt.Equal(latest.at) {
			t.Fatalf("%s: %s latest = %+v, want run %s origin %q user %s failed_at %s",
				label, kind, *l, latest.run, latest.origin, latest.user, latest.at.Format(time.RFC3339Nano))
		}
	}
}

// supWantKinds asserts the kinds of supporting_failures and their order.
func supWantKinds(t *testing.T, label string, dto apitypes.AnalyticsReliabilityDTO, want []string) {
	t.Helper()
	if dto.SupportingFailures == nil {
		t.Fatalf("%s: supporting_failures missing", label)
	}
	got := []string{}
	for _, k := range dto.SupportingFailures.Kinds {
		got = append(got, k.Kind)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: supporting kinds = %v, want %v", label, got, want)
	}
}

// supRawKinds is the raw "kinds" member of supporting_failures, to prove an empty selection is
// serialized as [] and not null.
func supRawKinds(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	var sf struct {
		Kinds json.RawMessage `json:"kinds"`
	}
	if err := json.Unmarshal(raw["supporting_failures"], &sf); err != nil {
		t.Fatalf("supporting_failures member %q: %v", raw["supporting_failures"], err)
	}
	return string(sf.Kinds)
}

// supMember is the raw bytes of one top-level member.
func supMember(t *testing.T, body []byte, name string) []byte {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	v, ok := raw[name]
	if !ok {
		t.Fatalf("missing top-level %q member", name)
	}
	return v
}

// Failed cross_check, judge, chat and all eval supporting kinds in scope: each kind reports its own
// finished, failed and latest (run, origin, user and failed_at = finished_at).
func TestAnalyticsReliabilitySupportingFailedKindsLiveDB(t *testing.T) {
	f := newAnFixture(t, 2063)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supkinds")
	target := f.supTarget(owner, repo)
	end := func(h int) time.Time { return f.now.Add(-time.Duration(h) * time.Hour) }

	cc := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "agent_failure", created: end(6), finished: end(5)})
	jd := f.sup(supSeed{user: owner, target: target, kind: runkind.Judge, origin: "worker_lost", created: end(8), finished: end(7)})
	ch := f.sup(supSeed{user: owner, kind: runkind.Chat, origin: "history_rewritten", created: end(10), finished: end(9)})
	et := f.sup(supSeed{user: owner, repo: repo, kind: runkind.EvalTrial, origin: "agent_failure", created: end(12), finished: end(11)})
	eg := f.sup(supSeed{user: owner, repo: repo, kind: runkind.EvalGrade, origin: "worker_lost", created: end(14), finished: end(13)})
	eh := f.sup(supSeed{user: owner, repo: repo, kind: runkind.EvalHoldout, origin: "worker_lost", created: end(16), finished: end(15)})

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	supWantKinds(t, "default", dto, supKinds)
	supWant(t, "default", dto, "cross_check", 1, 1, &supLatest{cc, "agent_failure", owner, end(5)})
	supWant(t, "default", dto, "judge", 1, 1, &supLatest{jd, "worker_lost", owner, end(7)})
	supWant(t, "default", dto, "chat", 1, 1, &supLatest{ch, "history_rewritten", owner, end(9)})
	supWant(t, "default", dto, "eval_trial", 1, 1, &supLatest{et, "agent_failure", owner, end(11)})
	supWant(t, "default", dto, "eval_grade", 1, 1, &supLatest{eg, "worker_lost", owner, end(13)})
	supWant(t, "default", dto, "eval_holdout", 1, 1, &supLatest{eh, "worker_lost", owner, end(15)})
	// The delivery population holds only the target run.
	if c := dto.Totals.Current; c.Finished != 1 || c.Outcomes.Failed != 0 || dto.LatestFailure != nil {
		t.Fatalf("delivery totals %+v latest %+v, want only the completed target and no failure", c, dto.LatestFailure)
	}
}

// finished is every terminal supporting run created in the window; non-terminal runs count in
// neither figure.
func TestAnalyticsReliabilitySupportingFinishedBreadthLiveDB(t *testing.T) {
	f := newAnFixture(t, 2064)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supbreadth")
	target := f.supTarget(owner, repo)
	at := f.now.Add(-6 * time.Hour)
	seed := func(status, origin string) uuid.UUID {
		s := supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, status: status, origin: origin, created: at}
		if status == "running" || status == "queued" {
			s.finishedNull = true
		}
		return f.sup(s)
	}
	seed("completed", "")
	seed("cancelled", "")
	failed := seed("failed", "agent_failure")
	seed("running", "")
	seed("queued", "")

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	supWant(t, "breadth", dto, "cross_check", 3, 1, &supLatest{failed, "agent_failure", owner, at.Add(time.Hour)})
	for _, k := range []string{"judge", "chat", "eval_trial", "eval_grade", "eval_holdout"} {
		supWant(t, "breadth", dto, k, 0, 0, nil)
	}
}

// latest ordering and fields: finished_at NULL falls back to status_since (for the order and for
// failed_at), a NULL fail_origin reads "unknown", and equal end times are broken by the higher id.
func TestAnalyticsReliabilitySupportingLatestRulesLiveDB(t *testing.T) {
	f := newAnFixture(t, 2065)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "suplatest")
	target := f.supTarget(owner, repo)
	end := func(h int) time.Time { return f.now.Add(-time.Duration(h) * time.Hour) }

	// cross_check: the run with finished_at NULL ended (status_since) after the one with a
	// finished_at, although it was created long before it, so only the fallback makes it latest.
	f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "agent_failure", created: end(5), finished: end(3)})
	nullEnd := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "worker_lost", created: end(20), finishedNull: true, statusSince: end(2)})
	// A second NULL-finished run whose status_since is older than the finished one: not latest.
	f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "worker_lost", created: end(1), finishedNull: true, statusSince: end(4)})

	// judge: a NULL fail_origin reads unknown.
	unk := f.sup(supSeed{user: owner, target: target, kind: runkind.Judge, created: end(7), finished: end(6)})

	// chat: equal end times, the higher id wins whichever was inserted first. The tie is seeded
	// twice, for two owners, once with the higher id inserted first and created earlier and once
	// with the lower id inserted first and created earlier, so neither the scan order nor the
	// creation order can stand in for the id tie-break.
	hi, lo := supOrderedIDs()
	f.sup(supSeed{id: hi, user: owner, kind: runkind.Chat, origin: "agent_failure", created: end(10), finished: end(8)})
	f.sup(supSeed{id: lo, user: owner, kind: runkind.Chat, origin: "agent_failure", created: end(9), finished: end(8)})
	owner2 := f.user(false)
	hi2, lo2 := supOrderedIDs()
	f.sup(supSeed{id: lo2, user: owner2, kind: runkind.Chat, origin: "agent_failure", created: end(10), finished: end(8)})
	f.sup(supSeed{id: hi2, user: owner2, kind: runkind.Chat, origin: "agent_failure", created: end(9), finished: end(8)})

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	supWant(t, "cross_check", dto, "cross_check", 3, 3, &supLatest{nullEnd, "worker_lost", owner, end(2)})
	supWant(t, "judge", dto, "judge", 1, 1, &supLatest{unk, "unknown", owner, end(6)})
	supWant(t, "chat", dto, "chat", 2, 2, &supLatest{hi, "agent_failure", owner, end(8)})
	dto2, _ := f.rel(owner2, "/api/analytics/reliability")
	supWant(t, "chat, lower id inserted first", dto2, "chat", 2, 2, &supLatest{hi2, "agent_failure", owner2, end(8)})
}

// supOrderedIDs returns two fresh random run ids, the first greater than the second in the
// byte order Postgres compares uuid values in.
func supOrderedIDs() (hi, lo uuid.UUID) {
	a, b := uuid.New(), uuid.New()
	for bytes.Equal(a[:], b[:]) {
		b = uuid.New()
	}
	if bytes.Compare(a[:], b[:]) < 0 {
		a, b = b, a
	}
	return a, b
}

// A failed delivery run beside a failed cross_check: the default selection is exactly the
// supporting kinds, no delivery kind is listed or reported as a latest failure, and kind=delivery
// selects none while the delivery figures still report the failure.
func TestAnalyticsReliabilitySupportingNeverIncludesDeliveryKindsLiveDB(t *testing.T) {
	f := newAnFixture(t, 2066)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supleak")
	target := f.supTarget(owner, repo)
	// The issue failure is newer than the cross_check failure, so any leak would also win a
	// kind-agnostic latest.
	issue := f.relRun(relSeed{user: owner, repo: repo, status: "failed", origin: "agent_failure", created: f.now.Add(-3 * time.Hour)})
	cc := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "worker_lost", created: f.now.Add(-6 * time.Hour)})

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	if dto.SupportingFailures == nil {
		t.Fatal("supporting_failures missing from the default response")
	}
	var extra, leaked []string
	for _, k := range dto.SupportingFailures.Kinds {
		if !slices.Contains(supKinds, k.Kind) {
			extra = append(extra, fmt.Sprintf("%s(finished=%d failed=%d latest=%+v)", k.Kind, k.Finished, k.Failed, k.Latest))
		}
		if k.Latest != nil && k.Latest.RunID == issue.String() {
			leaked = append(leaked, k.Kind)
		}
	}
	if len(extra) > 0 {
		t.Fatalf("supporting_failures lists delivery kinds %s, want only %v", strings.Join(extra, ", "), supKinds)
	}
	if len(leaked) > 0 {
		t.Fatalf("kinds %s report the failed issue run %s as their latest failure", strings.Join(leaked, ", "), issue)
	}
	supWantKinds(t, "default", dto, supKinds)
	supWant(t, "default", dto, "cross_check", 1, 1, &supLatest{cc, "worker_lost", owner, f.now.Add(-5 * time.Hour)})
	if c := dto.Totals.Current; c.Finished != 2 || c.Outcomes.Failed != 1 || dto.LatestFailure == nil || dto.LatestFailure.RunID != issue.String() {
		t.Fatalf("delivery totals %+v latest %+v, want the issue failure and the target", c, dto.LatestFailure)
	}

	// kind=delivery selects no supporting kind; the response is applicable and reports the issue failure.
	d, drec := f.rel(owner, "/api/analytics/reliability?kind=delivery")
	supWantKinds(t, "kind=delivery", d, []string{})
	if raw := supRawKinds(t, drec); raw != "[]" {
		t.Fatalf("kind=delivery kinds = %s, want []", raw)
	}
	if !d.Applicable || d.Totals.Current.Outcomes.Failed != 1 || d.LatestFailure == nil || d.LatestFailure.RunID != issue.String() {
		t.Fatalf("kind=delivery: applicable %v totals %+v latest %+v, want the issue failure", d.Applicable, d.Totals.Current, d.LatestFailure)
	}
	// A single delivery kind selects none either.
	if i, _ := f.rel(owner, "/api/analytics/reliability?kind=issue"); i.SupportingFailures == nil || len(i.SupportingFailures.Kinds) != 0 {
		t.Fatalf("kind=issue supporting_failures = %+v, want no kinds", i.SupportingFailures)
	}
}

// Seeding supporting failures changes supporting_failures and nothing else: with the delivery
// history fixed, every other byte of the response is identical before and after, on the owner and
// admin routes, both windows and the supporting-only filter.
func TestAnalyticsReliabilitySupportingLeavesDeliveryBytesUnchangedLiveDB(t *testing.T) {
	f := newAnFixture(t, 2067)
	admin, owner := f.user(true), f.user(false)
	repo, _ := f.repoOwnedBy(owner, "suppair")
	day := func(d int) time.Time { return f.now.Add(-time.Duration(d) * 24 * time.Hour) }
	f.relRun(relSeed{user: owner, repo: repo, created: day(2), models: []relModel{{"m-a", 100}}})
	f.relRun(relSeed{user: owner, repo: repo, status: "failed", origin: "agent_failure", created: day(5), requeue: 1, models: []relModel{{"m-b", 50}}})
	f.relRun(relSeed{user: owner, repo: repo, status: "cancelled", created: day(9), harness: "codex"})
	f.relRun(relSeed{user: owner, repo: repo, created: day(60)})
	f.relRun(relSeed{user: owner, repo: repo, status: "failed", origin: "agent_failure", created: day(100)})
	target := f.supTarget(owner, repo)

	u := owner.String()
	routes := []struct {
		name, path string
		user       uuid.UUID
	}{
		{"owner 30d", "/api/analytics/reliability?window=30d", owner},
		{"owner all", "/api/analytics/reliability?window=all", owner},
		{"admin user 30d", "/api/admin/analytics/reliability?user=" + u + "&window=30d", admin},
		{"admin user all", "/api/admin/analytics/reliability?user=" + u + "&window=all", admin},
		{"admin all users 30d", "/api/admin/analytics/reliability?window=30d", admin},
		{"owner cross_check 30d", "/api/analytics/reliability?kind=cross_check&window=30d", owner},
		{"owner cross_check all", "/api/analytics/reliability?kind=cross_check&window=all", owner},
		{"admin user cross_check 30d", "/api/admin/analytics/reliability?user=" + u + "&kind=cross_check&window=30d", admin},
		{"admin user cross_check all", "/api/admin/analytics/reliability?user=" + u + "&kind=cross_check&window=all", admin},
	}
	capture := func() map[string][]byte {
		out := map[string][]byte{}
		for _, r := range routes {
			rec := f.cookie(r.user, r.path)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d %s, want 200", r.name, rec.Code, rec.Body.String())
			}
			out[r.name] = bytes.Clone(rec.Body.Bytes())
		}
		return out
	}
	before := capture()

	for _, s := range []supSeed{
		{kind: runkind.CrossCheck, repo: repo, target: target, origin: "agent_failure", created: day(3)},
		{kind: runkind.CrossCheck, repo: repo, target: target, origin: "worker_lost", created: day(80)},
		{kind: runkind.CrossCheck, repo: repo, target: target, status: "completed", created: day(4)},
		{kind: runkind.Judge, target: target, origin: "agent_failure", created: day(2)},
		{kind: runkind.Chat, origin: "agent_failure", created: day(1)},
		{kind: runkind.EvalTrial, repo: repo, origin: "agent_failure", created: day(6)},
		{kind: runkind.EvalGrade, repo: repo, origin: "agent_failure", created: day(7)},
		{kind: runkind.Judge, target: target, origin: "plan_rejected", created: day(8)},
	} {
		s.user = owner
		f.sup(s)
	}
	after := capture()

	for _, r := range routes {
		b, a := scWithoutMembers(t, before[r.name], "supporting_failures"), scWithoutMembers(t, after[r.name], "supporting_failures")
		if !bytes.Equal(b, a) {
			n := 0
			for n < len(a) && n < len(b) && a[n] == b[n] {
				n++
			}
			t.Fatalf("%s: delivery bytes changed at byte %d after seeding supporting failures\n before: %.120s\n after:  %.120s",
				r.name, n, b[max(0, n-40):], a[max(0, n-40):])
		}
		if bytes.Equal(supMember(t, before[r.name], "supporting_failures"), supMember(t, after[r.name], "supporting_failures")) {
			t.Fatalf("%s: supporting_failures is unchanged by the seeded failures: %s", r.name, supMember(t, after[r.name], "supporting_failures"))
		}
	}
}

// Scope: another owner's runs, another repo, another harness are not counted and never the latest;
// judge and chat have no repo, so a repo filter reports them as zero with no latest.
func TestAnalyticsReliabilitySupportingScopingLiveDB(t *testing.T) {
	f := newAnFixture(t, 2068)
	admin, a, b := f.user(true), f.user(false), f.user(false)
	repoA1, _ := f.repoOwnedBy(a, "supscopea1")
	var connA uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT connection_id FROM repos WHERE id = $1`, repoA1).Scan(&connA); err != nil {
		t.Fatal(err)
	}
	repoA2, _ := f.repoOn(connA, "supscopea2") // a second repo on a's one connection
	repoB, _ := f.repoOwnedBy(b, "supscopeb")
	targetA, targetB := f.supTarget(a, repoA1), f.supTarget(b, repoB)
	end := func(h int) time.Time { return f.now.Add(-time.Duration(h) * time.Hour) }

	ccA1 := f.sup(supSeed{user: a, repo: repoA1, target: targetA, kind: runkind.CrossCheck, origin: "agent_failure", harness: "claude", created: end(10), finished: end(9)})
	ccA2 := f.sup(supSeed{user: a, repo: repoA2, target: targetA, kind: runkind.CrossCheck, origin: "worker_lost", harness: "codex", created: end(12), finished: end(11)})
	jdA := f.sup(supSeed{user: a, target: targetA, kind: runkind.Judge, origin: "agent_failure", created: end(8), finished: end(7)})
	chA := f.sup(supSeed{user: a, kind: runkind.Chat, origin: "agent_failure", created: end(6), finished: end(5)})
	// B's failures are newer than every failure of A on each kind.
	ccB := f.sup(supSeed{user: b, repo: repoB, target: targetB, kind: runkind.CrossCheck, origin: "history_rewritten", created: end(3), finished: end(2)})
	jdB := f.sup(supSeed{user: b, target: targetB, kind: runkind.Judge, origin: "history_rewritten", created: end(3), finished: end(2)})
	chB := f.sup(supSeed{user: b, kind: runkind.Chat, origin: "history_rewritten", created: end(3), finished: end(2)})

	latestA := map[string]*supLatest{
		"cross_check": {ccA1, "agent_failure", a, end(9)},
		"judge":       {jdA, "agent_failure", a, end(7)},
		"chat":        {chA, "agent_failure", a, end(5)},
	}
	dto, _ := f.rel(a, "/api/analytics/reliability")
	supWant(t, "owner a", dto, "cross_check", 2, 2, latestA["cross_check"])
	supWant(t, "owner a", dto, "judge", 1, 1, latestA["judge"])
	supWant(t, "owner a", dto, "chat", 1, 1, latestA["chat"])

	dto, _ = f.rel(b, "/api/analytics/reliability")
	supWant(t, "owner b", dto, "cross_check", 1, 1, &supLatest{ccB, "history_rewritten", b, end(2)})
	supWant(t, "owner b", dto, "judge", 1, 1, &supLatest{jdB, "history_rewritten", b, end(2)})
	supWant(t, "owner b", dto, "chat", 1, 1, &supLatest{chB, "history_rewritten", b, end(2)})

	// The admin user=<uuid> route reads the same scope as the owner route.
	dto, _ = f.rel(admin, "/api/admin/analytics/reliability?user="+a.String())
	supWant(t, "admin user=a", dto, "cross_check", 2, 2, latestA["cross_check"])
	supWant(t, "admin user=a", dto, "judge", 1, 1, latestA["judge"])

	// Repo filters: cross_check follows its repo; judge and chat have none.
	for label, c := range map[string]struct {
		repo   uuid.UUID
		finish int64
		latest *supLatest
	}{
		"repo a1": {repoA1, 1, &supLatest{ccA1, "agent_failure", a, end(9)}},
		"repo a2": {repoA2, 1, &supLatest{ccA2, "worker_lost", a, end(11)}},
	} {
		dto, _ = f.rel(a, "/api/analytics/reliability?repo="+c.repo.String())
		supWant(t, label, dto, "cross_check", c.finish, c.finish, c.latest)
		for _, k := range []string{"judge", "chat", "eval_trial", "eval_grade", "eval_holdout"} {
			supWant(t, label, dto, k, 0, 0, nil)
		}
	}

	// Harness filters.
	dto, _ = f.rel(a, "/api/analytics/reliability?harness=codex")
	supWant(t, "harness codex", dto, "cross_check", 1, 1, &supLatest{ccA2, "worker_lost", a, end(11)})
	supWant(t, "harness codex", dto, "judge", 0, 0, nil)
	supWant(t, "harness codex", dto, "chat", 0, 0, nil)
	dto, _ = f.rel(a, "/api/analytics/reliability?harness=claude")
	supWant(t, "harness claude", dto, "cross_check", 1, 1, &supLatest{ccA1, "agent_failure", a, end(9)})
	supWant(t, "harness claude", dto, "judge", 1, 1, latestA["judge"])
	supWant(t, "harness claude", dto, "chat", 1, 1, latestA["chat"])

	// The supporting-only filter keeps the repo scope too.
	dto, _ = f.rel(a, "/api/analytics/reliability?kind=supporting&repo="+repoA2.String())
	supWant(t, "supporting repo a2", dto, "cross_check", 1, 1, &supLatest{ccA2, "worker_lost", a, end(11)})
	supWant(t, "supporting repo a2", dto, "judge", 0, 0, nil)
	supWant(t, "supporting repo a2", dto, "chat", 0, 0, nil)
}

// kind selects the supporting kinds, in the fixed order; a delivery-only filter selects none.
func TestAnalyticsReliabilitySupportingSelectionLiveDB(t *testing.T) {
	f := newAnFixture(t, 2069)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supsel")
	target := f.supTarget(owner, repo)
	at := f.now.Add(-4 * time.Hour)
	cc := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "agent_failure", created: at})
	f.sup(supSeed{user: owner, kind: runkind.Chat, origin: "agent_failure", created: at})

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	supWantKinds(t, "default", dto, supKinds)
	if !dto.Applicable {
		t.Fatal("default selection must be applicable")
	}

	d, rec := f.rel(owner, "/api/analytics/reliability?kind=delivery")
	supWantKinds(t, "kind=delivery", d, []string{})
	if raw := supRawKinds(t, rec); raw != "[]" {
		t.Fatalf("kind=delivery kinds = %s, want []", raw)
	}

	d, _ = f.rel(owner, "/api/analytics/reliability?kind=cross_check")
	if d.Applicable || d.Reason == nil || *d.Reason != "supporting_kinds_only" {
		t.Fatalf("kind=cross_check applicable %v reason %v, want inapplicable supporting_kinds_only", d.Applicable, d.Reason)
	}
	supWantKinds(t, "kind=cross_check", d, []string{"cross_check"})
	supWant(t, "kind=cross_check", d, "cross_check", 1, 1, &supLatest{cc, "agent_failure", owner, at.Add(time.Hour)})

	d, _ = f.rel(owner, "/api/analytics/reliability?kind=supporting")
	if d.Applicable {
		t.Fatal("kind=supporting must be inapplicable")
	}
	supWantKinds(t, "kind=supporting", d, supKinds)

	d, _ = f.rel(owner, "/api/analytics/reliability?kind=judge")
	supWantKinds(t, "kind=judge", d, []string{"judge"})
	supWant(t, "kind=judge", d, "judge", 0, 0, nil)
}

// window=all counts supporting failures created before the delivery history start, and counts them
// in a scope with no delivery run at all.
func TestAnalyticsReliabilitySupportingWindowAllLiveDB(t *testing.T) {
	f := newAnFixture(t, 2070)
	owner, tgtOwner := f.user(false), f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supall")
	tgtRepo, _ := f.repoOwnedBy(tgtOwner, "supalltgt")

	// A delivery run at a mid-week instant; the history starts at that week's Monday 00:00 UTC.
	T := time.Date(f.now.Year(), 3, 1, 10, 0, 0, 0, time.UTC)
	for T.Weekday() != time.Wednesday {
		T = T.AddDate(0, 0, 1)
	}
	b, err := analytics.ComputeBounds(f.now, time.UTC, analytics.WindowAll, &T)
	if err != nil || b.HistoryStart == nil {
		t.Fatalf("compute bounds: %v %v", b.HistoryStart, err)
	}
	H := *b.HistoryStart
	if want := time.Date(T.Year(), T.Month(), T.Day()-2, 0, 0, 0, 0, time.UTC); !H.Equal(want) || H.Weekday() != time.Monday {
		t.Fatalf("history start = %s, want the Monday %s", H, want)
	}
	f.relRun(relSeed{user: owner, repo: repo, created: T})
	target := f.relRun(relSeed{user: tgtOwner, repo: tgtRepo, created: f.now.Add(-48 * time.Hour)})

	created := H.Add(-3 * 24 * time.Hour)
	if !created.Before(H) {
		t.Fatalf("precondition: supporting run created %s is not before the history start %s", created, H)
	}
	cc := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "agent_failure", created: created})
	ch := f.sup(supSeed{user: owner, kind: runkind.Chat, origin: "agent_failure", created: created})
	want := &supLatest{cc, "agent_failure", owner, created.Add(time.Hour)}

	dto, _ := f.rel(owner, "/api/analytics/reliability?window=all")
	if dto.HistoryStart == nil || !dto.HistoryStart.Equal(H) {
		t.Fatalf("history_start = %v, want %s (a delivery run, not the supporting run, sets it)", dto.HistoryStart, H)
	}
	supWant(t, "window=all", dto, "cross_check", 1, 1, want)
	supWant(t, "window=all", dto, "chat", 1, 1, &supLatest{ch, "agent_failure", owner, created.Add(time.Hour)})
	// The 30-day window does not count it, but the lifetime latest still names it.
	dto, _ = f.rel(owner, "/api/analytics/reliability?window=30d")
	supWant(t, "window=30d", dto, "cross_check", 0, 0, want)

	// kind=cross_check&window=all takes the inapplicable path and still counts it.
	dto, _ = f.rel(owner, "/api/analytics/reliability?kind=cross_check&window=all")
	if dto.Applicable {
		t.Fatal("kind=cross_check must be inapplicable")
	}
	supWant(t, "kind=cross_check&window=all", dto, "cross_check", 1, 1, want)

	// A scope with no delivery run: the history start is null and the supporting failures count.
	lone := f.user(false)
	loneRepo, _ := f.repoOwnedBy(lone, "supalllone")
	old := f.now.Add(-200 * 24 * time.Hour)
	loneCC := f.sup(supSeed{user: lone, repo: loneRepo, target: target, kind: runkind.CrossCheck, origin: "worker_lost", created: old})
	loneChat := f.sup(supSeed{user: lone, kind: runkind.Chat, origin: "worker_lost", created: old})
	dto, _ = f.rel(lone, "/api/analytics/reliability?window=all")
	if dto.HistoryStart != nil {
		t.Fatalf("history_start = %v, want null for a scope with no delivery run", dto.HistoryStart)
	}
	supWant(t, "lone window=all", dto, "cross_check", 1, 1, &supLatest{loneCC, "worker_lost", lone, old.Add(time.Hour)})
	supWant(t, "lone window=all", dto, "chat", 1, 1, &supLatest{loneChat, "worker_lost", lone, old.Add(time.Hour)})
	dto, _ = f.rel(lone, "/api/analytics/reliability?kind=chat&window=all")
	supWantKinds(t, "lone kind=chat&window=all", dto, []string{"chat"})
	supWant(t, "lone kind=chat&window=all", dto, "chat", 1, 1, &supLatest{loneChat, "worker_lost", lone, old.Add(time.Hour)})
}

// plan_rejected and base_diverged supporting runs are finished runs that are neither failures
// nor a latest failure.
func TestAnalyticsReliabilitySupportingExcludedOriginsLiveDB(t *testing.T) {
	f := newAnFixture(t, 2071)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supexcl")
	target := f.supTarget(owner, repo)
	end := func(h int) time.Time { return f.now.Add(-time.Duration(h) * time.Hour) }

	real := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "agent_failure", created: end(12), finished: end(11)})
	f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "plan_rejected", created: end(4), finished: end(3)})
	f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "base_diverged", created: end(2), finished: end(1)})
	// A kind whose only terminal runs are excluded origins has no latest at all.
	f.sup(supSeed{user: owner, target: target, kind: runkind.Judge, origin: "plan_rejected", created: end(5)})
	f.sup(supSeed{user: owner, kind: runkind.Chat, origin: "base_diverged", created: end(5)})

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	supWant(t, "excluded", dto, "cross_check", 3, 1, &supLatest{real, "agent_failure", owner, end(11)})
	supWant(t, "excluded", dto, "judge", 1, 0, nil)
	supWant(t, "excluded", dto, "chat", 1, 0, nil)
}

// The window bounds the counts only: a failure created before the window is the latest failure
// but is not counted, one created after now is not counted either, and a wider window counts it.
func TestAnalyticsReliabilitySupportingPreWindowFailureLiveDB(t *testing.T) {
	f := newAnFixture(t, 2072)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "suppre")
	target := f.supTarget(owner, repo)
	created := f.now.Add(-40 * 24 * time.Hour)
	ended := f.now.Add(-2 * time.Hour)
	pre := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "agent_failure", created: created, finished: ended})
	want := &supLatest{pre, "agent_failure", owner, ended}

	dto, _ := f.rel(owner, "/api/analytics/reliability?window=30d")
	supWant(t, "30d", dto, "cross_check", 0, 0, want)
	dto, _ = f.rel(owner, "/api/analytics/reliability?window=90d")
	supWant(t, "90d", dto, "cross_check", 1, 1, want)

	// A run created after the request's clock is outside every window, yet it is the newest failure.
	future := f.sup(supSeed{user: owner, repo: repo, target: target, kind: runkind.CrossCheck, origin: "worker_lost", created: f.now.Add(time.Hour), finished: f.now.Add(2 * time.Hour)})
	dto, _ = f.rel(owner, "/api/analytics/reliability?window=90d")
	supWant(t, "90d with a future run", dto, "cross_check", 1, 1, &supLatest{future, "worker_lost", owner, f.now.Add(2 * time.Hour)})
}
