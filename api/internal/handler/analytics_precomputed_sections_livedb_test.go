package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/analyticsprecompute"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// Issue #4837: the stored all-time Reliability, Capacity, Quality and Flow documents against a
// real database, beside the Spend ones of analytics_precomputed_livedb_test.go. Calendar year 2062
// is this file's own.

const scYear = 2062

// scSeed seeds data every section has something to say about: runs with usage, retained intervals
// and a limit wait, a decided plan check, and waiting and finished runs.
func scSeed(f *anFixture) {
	f.t.Helper()
	u1, u2 := f.user(false), f.user(false)
	r1, _ := f.repoOwnedBy(u1, "scone")
	r2, _ := f.repoOwnedBy(u2, "sctwo")
	run := f.run(u1, r1, f.now.AddDate(0, 0, -40), "1.25")
	f.run(u1, r1, f.now.AddDate(0, 0, -20), "2.50")
	f.run(u2, r2, f.now.AddDate(0, 0, -10), "4.00")
	f.capRun(u1, r1, "issue", "claude", f.now.Add(-5*time.Hour), f.now.Add(-3*time.Hour), 2)
	f.capRun(u2, r2, "issue", "codex", f.now.Add(-26*time.Hour), f.now.Add(-24*time.Hour), 0)
	anSeedPlanCheck(f.t, f, run, 1, "approve", f.now.Add(-2*time.Hour))
	f.relRun(relSeed{user: u1, repo: r1, created: f.now.Add(-30 * time.Hour), models: []relModel{{"claude-sonnet", 100}}})
	f.relRun(relSeed{user: u2, repo: r2, status: "failed", origin: "plan_rejected", created: f.now.Add(-20 * time.Hour)})
	anSeedFlowRun(f.t, f.pool, anFlowRun{user: u1, repo: r1, status: "queued", at: f.now.Add(-3 * time.Hour), statusAt: f.now.Add(-2 * time.Hour)})
	anSeedFlowRun(f.t, f.pool, anFlowRun{user: u2, repo: r2, status: "awaiting_approval", at: f.now.Add(-5 * time.Hour)})
	anSeedFlowRun(f.t, f.pool, anFlowRun{user: u1, repo: r1, status: "completed", at: f.now.Add(-30 * time.Hour), finished: f.now.Add(-29 * time.Hour)})
}

// scReset wraps the pieces a scenario needs.
func scReset(t *testing.T, f *anFixture) {
	t.Helper()
	apSchedResetState(t, f.pool)
	t.Cleanup(func() { apSchedResetState(t, f.pool) })
}

// scPublish builds one section's generation in one RunBuild and publishes it at f.now.
func scPublish(t *testing.T, f *anFixture, section string) {
	t.Helper()
	sess := apOpenSession(t, f)
	var docs []store.AnalyticsPrecomputedDoc
	var counter int64
	err := sess.RunBuild(context.Background(), func(ctx context.Context, s *store.AnalyticsSnapshot, c int64) error {
		counter = c
		var berr error
		docs, berr = buildAllTimeDocs(ctx, s, f.now, section, 0)
		return berr
	})
	if err != nil {
		t.Fatalf("build %s: %v", section, err)
	}
	if err := sess.Publish(context.Background(), section, counter, f.now, docs); err != nil {
		t.Fatalf("publish %s: %v", section, err)
	}
	apCloseOK(t, sess)
}

func scDocCount(t *testing.T, f *anFixture, section string) int {
	t.Helper()
	rows, err := store.New(f.pool).ListAnalyticsPrecomputedDocs(context.Background(), section)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

func scCounter(t *testing.T, f *anFixture) int64 {
	t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(), `SELECT invalidation FROM analytics_precomputed_state WHERE id`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// scLive is the body the live route writes for one variant's parsed request, computed on snapshot s
// at now: httpx.JSON's encoding of the live DTO, for Capacity the full result with its gauges.
func scLive(t *testing.T, f *anFixture, ctx context.Context, s *store.AnalyticsSnapshot, req analyticsRequest, now time.Time) []byte {
	t.Helper()
	d := f.h.analyticsDeps
	var dto any
	var err error
	switch req.section {
	case analytics.SectionSpend:
		dto, err = d.spend(ctx, s, req, now)
	case analytics.SectionReliability:
		dto, err = d.reliability(ctx, s, req, now)
	case analytics.SectionQuality:
		dto, err = d.quality(ctx, s, req, now)
	case analytics.SectionFlow:
		dto, err = d.flow(ctx, s, req, now)
	case analytics.SectionCapacity:
		var res *capacityResult
		if res, err = f.h.capacity(ctx, d, s, req, now); err != nil {
			t.Fatalf("live capacity: %v", err)
		}
		rec := httptest.NewRecorder()
		f.h.finishCapacity(rec, httptest.NewRequest(http.MethodGet, "/", nil), d, req, res, now)
		if rec.Code != http.StatusOK {
			t.Fatalf("live capacity finish: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	if err != nil {
		t.Fatalf("live %s: %v", req.section, err)
	}
	rec := httptest.NewRecorder()
	httpx.JSON(rec, http.StatusOK, dto)
	return rec.Body.Bytes()
}

func scVariantPath(section string, v allTimeVariant) string {
	return "/api/admin/analytics/" + section + "?" + v.query.Encode()
}

// Every one of the 33 stored variants, served through the real route, equals the live route's
// encoding of the same request computed in the same snapshot at the same instant, apart from the
// appended snapshot member and, for Capacity, the live gauges member.
// Mutation caught: any builder that stores a different document than the live one writes (a
// reordered or dropped member, a key that reads the wrong variant), a serving splice that alters
// bytes, or a Capacity document that keeps its stored gauges.
func TestAllTimeStoredBytesMatchLiveRouteLiveDB(t *testing.T) {
	f := newAnFixture(t, scYear)
	scSeed(f)
	// Issue #4898: supporting failures of two kinds, so the stored Reliability documents carry
	// non-zero supporting counts. They are seeded here, not in scSeed, which other tests share.
	supUser := f.user(false)
	supRepo, _ := f.repoOwnedBy(supUser, "scsup")
	supTarget := f.supTarget(supUser, supRepo)
	f.sup(supSeed{user: supUser, repo: supRepo, target: supTarget, kind: runkind.CrossCheck, origin: "agent_failure", created: f.now.Add(-3 * 24 * time.Hour)})
	f.sup(supSeed{user: supUser, target: supTarget, kind: runkind.Judge, origin: "worker_lost", created: f.now.Add(-40 * 24 * time.Hour)})
	scReset(t, f)
	f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	admin := f.user(true)
	ctx := context.Background()
	T := f.now

	type variant struct {
		section string
		v       allTimeVariant
		live    []byte
	}
	var all []variant
	docs := map[string][]store.AnalyticsPrecomputedDoc{}
	var counter int64
	sess := apOpenSession(t, f)
	err := sess.RunBuild(ctx, func(ctx context.Context, s *store.AnalyticsSnapshot, c int64) error {
		counter = c
		for _, section := range allTimeSections {
			for _, v := range allTimeVariants(section) {
				req, msg := parseAnalyticsRequest(v.query, true, section, uuid.Nil, true)
				if msg != "" || !req.precomputed {
					t.Errorf("%s %s: parse %q precomputed=%v", section, v.key, msg, req.precomputed)
					continue
				}
				all = append(all, variant{section, v, scLive(t, f, ctx, s, req, T)})
			}
			d, err := buildAllTimeDocs(ctx, s, T, section, 0)
			if err != nil {
				return err
			}
			docs[section] = d
		}
		return nil
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for _, section := range allTimeSections {
		if err := sess.Publish(ctx, section, counter, T, docs[section]); err != nil {
			t.Fatalf("publish %s: %v", section, err)
		}
	}
	apCloseOK(t, sess)
	if len(all) != 33 {
		t.Fatalf("%d variants, want 33", len(all))
	}

	for _, a := range all {
		rec := f.cookie(admin, scVariantPath(a.section, a.v))
		if rec.Code != http.StatusOK || rec.Result().Header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s %s: %d %v %.300s", a.section, a.v.key, rec.Code, rec.Result().Header, rec.Body.String())
		}
		got := rec.Body.Bytes()
		var meta struct {
			Snapshot apitypes.AnalyticsSnapshotMetaDTO `json:"snapshot"`
		}
		if err := json.Unmarshal(got, &meta); err != nil || !meta.Snapshot.GeneratedAt.Equal(T) || meta.Snapshot.Stale {
			t.Fatalf("%s %s: snapshot %+v (%v), want generated_at %v and not stale", a.section, a.v.key, meta.Snapshot, err, T)
		}
		if a.section == analytics.SectionReliability {
			// The stored document carries the supporting panel, with the seeded failures counted.
			var doc apitypes.AnalyticsReliabilityDTO
			if err := json.Unmarshal(got, &doc); err != nil {
				t.Fatalf("%s %s: decode stored document: %v", a.section, a.v.key, err)
			}
			supWantKinds(t, "stored "+a.v.key, doc, supFiveKinds)
			for _, kind := range []string{"cross_check", "judge"} {
				if k := supKind(t, "stored "+a.v.key, doc, kind); k.Failed < 1 || k.Latest == nil {
					t.Fatalf("stored %s: %s = %+v, want a non-zero failed count and a latest failure", a.v.key, kind, k)
				}
			}
		}
		var served, live []byte
		if a.section == analytics.SectionCapacity {
			served = scWithoutMembers(t, got, "gauges", "snapshot")
			live = scWithoutMembers(t, a.live, "gauges")
		} else {
			served, live = scWithoutMembers(t, got, "snapshot"), a.live
		}
		if !bytes.Equal(served, live) {
			n := 0
			for n < len(served) && n < len(live) && served[n] == live[n] {
				n++
			}
			t.Fatalf("%s %s: served differs from live at byte %d (served %d bytes, live %d)\n served: %.120s\n live:   %.120s",
				a.section, a.v.key, n, len(served), len(live), served[max(0, n-40):], live[max(0, n-40):])
		}
	}
}

// scWithoutMembers removes exactly one top-level member per name without re-encoding the
// retained bytes. The decoder finds value boundaries even inside nested objects and strings.
func scWithoutMembers(t *testing.T, body []byte, names ...string) []byte {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("expected a JSON object: token %v, error %v", tok, err)
	}
	offset := int(dec.InputOffset())
	kept := append([]byte(nil), body[:offset]...)
	seen := make(map[string]bool, len(names))
	first, firstKept := true, true
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			t.Fatalf("read object member: %v", err)
		}
		name, ok := key.(string)
		if !ok {
			t.Fatalf("object member name = %v, want a string", key)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			t.Fatalf("read %q member: %v", name, err)
		}
		end := int(dec.InputOffset())
		span := body[offset:end]
		offset = end
		if slices.Contains(names, name) {
			if seen[name] {
				t.Fatalf("duplicate top-level %q member", name)
			}
			seen[name] = true
		} else {
			if firstKept && !first {
				comma := bytes.IndexByte(span, ',')
				kept = append(kept, span[:comma]...)
				span = span[comma+1:]
			}
			kept = append(kept, span...)
			firstKept = false
		}
		first = false
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		t.Fatalf("expected end of JSON object: token %v, error %v", tok, err)
	}
	for _, name := range names {
		if !seen[name] {
			t.Fatalf("missing top-level %q member", name)
		}
	}
	return append(kept, body[offset:]...)
}

func scDecodeCapacity(t *testing.T, rec *httptest.ResponseRecorder) (apitypes.AnalyticsCapacityDTO, apitypes.AnalyticsSnapshotMetaDTO) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var out struct {
		apitypes.AnalyticsCapacityDTO
		Snapshot apitypes.AnalyticsSnapshotMetaDTO `json:"snapshot"`
	}
	dec := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode capacity: %v: %s", err, rec.Body.String())
	}
	return out.AnalyticsCapacityDTO, out.Snapshot
}

func scPrefix(t *testing.T, rec *httptest.ResponseRecorder) []byte {
	t.Helper()
	b := rec.Body.Bytes()
	i := bytes.LastIndex(b, []byte(`,"gauges":`))
	if i < 0 {
		t.Fatalf("no gauges member in %.200s", b)
	}
	return b[:i]
}

// The stored Capacity document's gauges are read live on every request: a changed Anthropic reading
// and a changed Codex vault state show at once with the stored part untouched, and every gauge
// failure maps as on the live route.
func TestAllTimeCapacityLiveGaugesLiveDB(t *testing.T) {
	f := newCapFixture(t, scYear, true)
	f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	admin, u := f.user(true), f.user(false)
	repo, _ := f.repoOwnedBy(u, "scgauge")
	f.capRun(u, repo, "issue", "claude", f.now.Add(-5*time.Hour), f.now.Add(-3*time.Hour), 1)
	tok := f.anthropicToken(u, "tok", true, 10, f.now.Add(-time.Minute))
	acct := f.codexAccount(u, "sub", true, f.now.Add(-time.Minute))
	scPublish(t, f, analytics.SectionCapacity)
	const path = "/api/admin/analytics/capacity?window=all"
	deps := f.h.analyticsDeps

	first := f.cookie(admin, path)
	dto, meta := scDecodeCapacity(t, first)
	prefix := scPrefix(t, first)
	if !meta.GeneratedAt.Equal(f.now) || meta.Stale {
		t.Fatalf("snapshot meta %+v", meta)
	}
	if a, ok := capAnthropicBySecret(dto.Gauges.Anthropic, tok); !ok || a.Limits.FiveHour == nil || a.Limits.FiveHour.Pct != 10 {
		t.Fatalf("anthropic identity %+v (found %v), want 10%%", a, ok)
	}
	if c, ok := capCodexByAccount(dto.Gauges.Codex, acct); !ok || c.Status != "fresh" || dto.Gauges.Codex.Status != "available" {
		t.Fatalf("codex identity %+v (found %v)", c, ok)
	}

	t.Run("anthropic reading change shows", func(t *testing.T) {
		cliMustExec(t, f.pool, `UPDATE anthropic_rate_limits SET five_hour_pct = 77, seven_day_pct = 77 WHERE user_secret_id = $1`, tok)
		rec := f.cookie(admin, path)
		got, _ := scDecodeCapacity(t, rec)
		if a, ok := capAnthropicBySecret(got.Gauges.Anthropic, tok); !ok || a.Limits.FiveHour == nil || a.Limits.FiveHour.Pct != 77 {
			t.Fatalf("anthropic identity %+v (found %v), want the new 77%%", a, ok)
		}
		if !bytes.Equal(scPrefix(t, rec), prefix) {
			t.Fatal("the stored part of the document changed with a gauge")
		}
	})

	t.Run("codex vault state change shows", func(t *testing.T) {
		cliMustExec(t, f.pool, `UPDATE users SET vault_mode = 'protected' WHERE id = $1`, u)
		defer cliMustExec(t, f.pool, `UPDATE users SET vault_mode = 'unprotected' WHERE id = $1`, u)
		rec := f.cookie(admin, path)
		got, _ := scDecodeCapacity(t, rec)
		c, ok := capCodexByAccount(got.Gauges.Codex, acct)
		if !ok || c.Status != "vault_locked" {
			t.Fatalf("codex identity %+v (found %v), want vault_locked", c, ok)
		}
		if !bytes.Equal(scPrefix(t, rec), prefix) {
			t.Fatal("the stored part of the document changed with the vault state")
		}
	})

	t.Run("every stored response uses the request-start clock", func(t *testing.T) {
		origNow := f.h.now
		defer func() { f.h.now = origNow }()
		// Each clock read is 10h after the previous one, so a read after the first is past three
		// Anthropic poll intervals and past twice the 4h snapshot interval.
		const step = 10 * time.Hour
		var reads int
		f.h.now = func() time.Time {
			at := f.now.Add(time.Duration(reads) * step)
			reads++
			return at
		}
		rec := f.cookie(admin, path)
		// The stale and freshness checks below prove the response used the first read (f.now).
		if reads == 0 {
			t.Fatal("the handler clock was never read")
		}
		got, snap := scDecodeCapacity(t, rec)
		if snap.Stale {
			t.Fatal("snapshot.stale is true: staleness used a later clock read than the request start")
		}
		a, ok := capAnthropicBySecret(got.Gauges.Anthropic, tok)
		if !ok || a.Limits.Stale == nil || *a.Limits.Stale {
			t.Fatalf("anthropic identity %+v (found %v): stale must be judged at the request start", a, ok)
		}
		if c, ok := capCodexByAccount(got.Gauges.Codex, acct); !ok || c.Status != "fresh" {
			t.Fatalf("codex identity %+v (found %v): freshness must be judged at the request start", c, ok)
		}
	})

	t.Run("vault budget exhausted is vault_status_unavailable", func(t *testing.T) {
		deps.vaultBudget = time.Nanosecond
		defer func() { deps.vaultBudget = 0 }()
		got, _ := scDecodeCapacity(t, f.cookie(admin, path))
		cg := got.Gauges.Codex
		if cg.Status != "unavailable" || cg.Reason == nil || *cg.Reason != "vault_status_unavailable" || len(cg.Identities) != 0 {
			t.Fatalf("codex gauge %+v, want unavailable/vault_status_unavailable", cg)
		}
		if got.Gauges.Anthropic.Status != "available" {
			t.Fatalf("anthropic gauge %+v", got.Gauges.Anthropic.AnalyticsCapacityGaugeBaseDTO)
		}
	})

	t.Run("vault boundary held by another operation is vault_status_unavailable without waiting", func(t *testing.T) {
		origVault := f.h.vault
		var waits atomic.Int32
		var armed atomic.Bool
		var calls atomic.Int32
		barrier := &vaultPolicyBarrier{Queries: f.h.q, armed: &armed, calls: &calls, entered: make(chan struct{}), release: make(chan struct{})}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(barrier.release) }) }
		f.h.vault = newWrappedPostgresVault(f.h.box, f.pool, barrier, func(q *store.Queries) vault.Store { return q },
			vault.WithLifecycleWaitObserverForTest(func(uuid.UUID) { waits.Add(1) }))

		armed.Store(true)
		sctx, cancelStatus := context.WithTimeout(context.Background(), 30*time.Second)
		rctx, cancelRequest := context.WithCancel(context.Background())
		var workers sync.WaitGroup
		defer func() {
			cancelRequest()
			cancelStatus()
			release()
			workers.Wait()
			f.h.vault = origVault
		}()
		statusDone := make(chan error, 1)
		workers.Go(func() {
			_, err := f.h.vault.Status(sctx, u)
			statusDone <- err
		})
		select {
		case <-barrier.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent Status never reached GetVaultPolicy")
		}

		adminJWT := cliMintJWT(t, f.pool, admin)
		router := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.router.ServeHTTP(w, r.WithContext(rctx))
		})
		serve := cookieReqPrepared(t, router, http.MethodGet, path, adminJWT, "")
		done := make(chan *httptest.ResponseRecorder, 1)
		workers.Go(func() { done <- serve() })
		var rec *httptest.ResponseRecorder
		select {
		case rec = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("the stored Capacity request did not return within 2s while the vault boundary was held")
		}
		got, _ := scDecodeCapacity(t, rec)
		cg := got.Gauges.Codex
		if cg.Status != "unavailable" || cg.Reason == nil || *cg.Reason != "vault_status_unavailable" || len(cg.Identities) != 0 || cg.SetState != nil {
			t.Fatalf("codex gauge = %+v, want unavailable/vault_status_unavailable", cg)
		}
		if got.Gauges.Anthropic.Status != "available" {
			t.Fatalf("anthropic gauge %+v", got.Gauges.Anthropic.AnalyticsCapacityGaugeBaseDTO)
		}
		if !bytes.Equal(scPrefix(t, rec), prefix) {
			t.Fatal("the stored part of the document changed with the held boundary")
		}
		if n := waits.Load(); n != 0 {
			t.Fatalf("lifecycle wait observer fired %d times: the stored request waited on the held boundary", n)
		}
		release()
		select {
		case err := <-statusDone:
			if err != nil {
				t.Fatalf("concurrent Status: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent Status did not finish after release")
		}
	})

	t.Run("ordinary gauge errors are unavailable", func(t *testing.T) {
		for _, provider := range []string{"anthropic", "codex"} {
			deps.beforeGauge = func(ctx context.Context, db store.DBTX, p string) error {
				if p != provider {
					return nil
				}
				_, err := db.Exec(ctx, "SELECT 1/0")
				return err
			}
			rec := f.cookie(admin, path)
			deps.beforeGauge = nil
			got, _ := scDecodeCapacity(t, rec)
			failed, other := got.Gauges.Anthropic.AnalyticsCapacityGaugeBaseDTO, got.Gauges.Codex.AnalyticsCapacityGaugeBaseDTO
			if provider == "codex" {
				failed, other = other, failed
			}
			if failed.Status != "unavailable" || failed.Reason == nil || *failed.Reason != "gauge_unavailable" || other.Status != "available" {
				t.Fatalf("%s failing: failed gauge %+v, other %+v", provider, failed, other)
			}
			if !bytes.Equal(scPrefix(t, rec), prefix) || strings.Contains(rec.Body.String(), "division") {
				t.Fatalf("%s failing: stored part changed or an error leaked: %.300s", provider, rec.Body.String())
			}
		}
	})

	t.Run("gauge timeout is 503", func(t *testing.T) {
		deps.beforeGauge = func(ctx context.Context, db store.DBTX, p string) error {
			if p != "anthropic" {
				return nil
			}
			if _, err := db.Exec(ctx, "SET LOCAL statement_timeout = '50ms'"); err != nil {
				return err
			}
			_, err := db.Exec(ctx, "SELECT pg_sleep(1)")
			return err
		}
		rec := f.cookie(admin, path)
		deps.beforeGauge = nil
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || strings.Contains(rec.Body.String(), "gauge_unavailable") {
			t.Fatalf("timeout: %d Retry-After %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
	})

	t.Run("non-timeout fatal gauge error is 500", func(t *testing.T) {
		// Ending the transaction under the savepoint makes the savepoint's own rollback fail, which is
		// not an ordinary gauge error.
		deps.beforeGauge = func(ctx context.Context, db store.DBTX, p string) error {
			if p != "anthropic" {
				return nil
			}
			if _, err := db.Exec(ctx, "ROLLBACK"); err != nil {
				return err
			}
			return errors.New("injected gauge failure")
		}
		rec := f.cookie(admin, path)
		deps.beforeGauge = nil
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "injected") || strings.Contains(rec.Body.String(), "gauge_unavailable") {
			t.Fatalf("fatal: %d %s, want the sanitized 500", rec.Code, rec.Body.String())
		}
	})

	t.Run("admission saturated is 503 and pending never takes a slot", func(t *testing.T) {
		release, err := deps.admission.Acquire(admin.String(), analytics.SectionCapacity)
		if err != nil {
			t.Fatal(err)
		}
		busy := f.cookie(admin, path)
		if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") != "1" || !strings.Contains(busy.Body.String(), "analytics busy, retry shortly") {
			t.Fatalf("busy: %d Retry-After %q %s", busy.Code, busy.Header().Get("Retry-After"), busy.Body.String())
		}
		cliMustExec(t, f.pool, `DELETE FROM analytics_precomputed_docs WHERE section = 'capacity'`)
		pending := f.cookie(admin, path)
		if pending.Code != http.StatusServiceUnavailable || pending.Header().Get("Retry-After") != "60" {
			t.Fatalf("pending while the slot is held: %d Retry-After %q %s", pending.Code, pending.Header().Get("Retry-After"), pending.Body.String())
		}
		release()
		scPublish(t, f, analytics.SectionCapacity)
		scDecodeCapacity(t, f.cookie(admin, path))
	})

	t.Run("cancelled request writes nothing and frees its slot", func(t *testing.T) {
		rctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		deps.beforeGauge = func(context.Context, store.DBTX, string) error {
			cancel()
			return nil
		}
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(mw.ContextWithUser(rctx, store.User{ID: admin, IsAdmin: true}))
		rec := httptest.NewRecorder()
		f.h.AdminAnalyticsCapacity(rec, req)
		deps.beforeGauge = nil
		if rec.Body.Len() != 0 {
			t.Fatalf("cancelled request wrote %d %q", rec.Code, rec.Body.String())
		}
		if n := f.pool.Stat().AcquiredConns(); n != 0 {
			t.Fatalf("%d connections still acquired", n)
		}
		scDecodeCapacity(t, f.cookie(admin, path))
	})
}

// Flow's waiting_now is part of the stored document: the count and the oldest age are the values
// at generated_at, whatever the runs and the clock do afterwards.
// Mutation caught: a serving path that recomputes waiting_now live.
func TestAllTimeFlowWaitingNowIsFrozenLiveDB(t *testing.T) {
	f := newCapFixture(t, scYear, true)
	f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	admin, u := f.user(true), f.user(false)
	repo, _ := f.repoOwnedBy(u, "scflow")
	T := f.now
	anSeedFlowRun(t, f.pool, anFlowRun{user: u, repo: repo, status: "queued", at: T.Add(-3 * time.Hour), statusAt: T.Add(-90 * time.Minute)})
	anSeedFlowRun(t, f.pool, anFlowRun{user: u, repo: repo, status: "completed", at: T.Add(-5 * time.Hour), finished: T.Add(-4 * time.Hour)})

	// liveFlow is the live waiting_now block at now, JSON encoded, so the whole block (every state's
	// count and oldest age) is compared.
	liveFlow := func(now time.Time) []byte {
		t.Helper()
		req, msg := parseAnalyticsRequest(map[string][]string{"window": {"all"}}, true, analytics.SectionFlow, uuid.Nil, true)
		if msg != "" {
			t.Fatal(msg)
		}
		var enc []byte
		err := store.RunAnalyticsSnapshot(context.Background(), f.pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			dto, err := f.h.analyticsDeps.flow(ctx, s, req, now)
			if err == nil {
				enc, err = json.Marshal(dto.WaitingNow)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return enc
	}
	atBuild := liveFlow(T)
	var buildWaiting apitypes.AnalyticsFlowWaitingDTO
	if err := json.Unmarshal(atBuild, &buildWaiting); err != nil {
		t.Fatal(err)
	}
	if st := buildWaiting.States[0]; st.State != "queued" || st.Count != 1 || st.OldestAgeSeconds == nil || *st.OldestAgeSeconds != 5400 {
		t.Fatalf("live at T: %+v, want one queued run aged 5400s", st)
	}
	scPublish(t, f, analytics.SectionFlow)

	// Another run starts waiting beside the first (a different count and a younger run), and time
	// moves on.
	anSeedFlowRun(t, f.pool, anFlowRun{user: u, repo: repo, status: "queued", at: T.Add(-time.Hour), statusAt: T.Add(-10 * time.Minute)})
	f.now = T.Add(30 * time.Minute)

	rec := f.cookie(admin, "/api/admin/analytics/flow?window=all")
	var served struct {
		apitypes.AnalyticsFlowDTO
		Snapshot apitypes.AnalyticsSnapshotMetaDTO `json:"snapshot"`
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("served: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &served); err != nil {
		t.Fatal(err)
	}
	servedEnc, err := json.Marshal(served.WaitingNow)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(servedEnc, atBuild) || !served.Snapshot.GeneratedAt.Equal(T) {
		t.Fatalf("served waiting_now %s snapshot %+v, want the build-time block %s generated at %v", servedEnc, served.Snapshot, atBuild, T)
	}
	if lv := liveFlow(f.now); bytes.Equal(lv, atBuild) {
		t.Fatalf("live at the new clock %s still equals the published value; the test does not distinguish frozen from live", lv)
	}
}

// scBuildAll runs one scheduler pass that publishes every section.
func scBuildAll(t *testing.T, f *anFixture) {
	t.Helper()
	sched := analyticsprecompute.NewWithClock(f.pool, 4*time.Hour, AllTimeSections(0), func() time.Time { return f.now })
	before := sched.Checks()
	if n, err := sched.Pass(context.Background()); err != nil || n != 0 {
		t.Fatalf("Pass = (%d, %v), want (0, nil)", n, err)
	}
	sched.Wait()
	if got := sched.Checks(); got != before+1 {
		t.Fatalf("Pass started %d checks, want 1", got-before)
	}
}

// One scheduler run, with the real registry, publishes all 33 documents and every route serves.
func TestAllTimeSchedulerPublishesEverySectionLiveDB(t *testing.T) {
	f := newAnFixture(t, scYear)
	scSeed(f)
	scReset(t, f)
	f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	admin := f.user(true)

	scBuildAll(t, f)
	total := 0
	for _, sec := range AllTimeSections(0) {
		st, err := store.ReadAnalyticsPrecomputeStatus(context.Background(), f.pool, sec.Name, sec.Keys)
		if err != nil || st.Present != int64(len(sec.Keys)) || !st.OldestGeneratedAt.Equal(f.now) || st.FailureCount != 0 {
			t.Fatalf("%s: status %+v (%v), want %d keys generated at %v", sec.Name, st, err, len(sec.Keys), f.now)
		}
		total += int(st.Present)
	}
	if total != 33 {
		t.Fatalf("%d documents published, want 33", total)
	}
	for _, section := range allTimeSections {
		if rec := f.cookie(admin, "/api/admin/analytics/"+section+"?window=all"); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %.200s", section, rec.Code, rec.Body.String())
		}
	}
}

// A committed user delete, and separately a repo delete, clears all five sections.
func TestAllTimeDeleteClearsEverySectionLiveDB(t *testing.T) {
	for _, kind := range []string{"user", "repo"} {
		t.Run(kind, func(t *testing.T) {
			f := newAnFixture(t, scYear)
			scSeed(f)
			scReset(t, f)
			f.h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
			admin := f.user(true)
			scBuildAll(t, f)
			for _, section := range allTimeSections {
				if scDocCount(t, f, section) == 0 {
					t.Fatalf("%s: nothing published before the delete", section)
				}
			}
			scDelete(t, f, kind)
			for _, section := range allTimeSections {
				if n := scDocCount(t, f, section); n != 0 {
					t.Fatalf("%s: %d documents after a %s delete, want 0", section, n, kind)
				}
				if rec := f.cookie(admin, "/api/admin/analytics/"+section+"?window=all"); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "60" {
					t.Fatalf("%s: %d %s after a %s delete, want the pending 503", section, rec.Code, rec.Body.String(), kind)
				}
			}
		})
	}
}

// scVictim seeds a user (kind "user") or a repo of its own (kind "repo") with no dependents and
// returns the DELETE that removes it.
func scVictim(t *testing.T, f *anFixture, kind string) (stmt string, id uuid.UUID) {
	t.Helper()
	u := f.user(false)
	if kind == "user" {
		return `DELETE FROM users WHERE id = $1`, u
	}
	repo, _ := f.repoOwnedBy(u, "scvictim")
	return `DELETE FROM repos WHERE id = $1`, repo
}

func scDelete(t *testing.T, f *anFixture, kind string) {
	t.Helper()
	stmt, id := scVictim(t, f, kind)
	cliMustExec(t, f.pool, stmt, id)
}

func scBuild(t *testing.T, sess *store.AnalyticsPrecomputeSession, f *anFixture, section string) ([]store.AnalyticsPrecomputedDoc, int64) {
	t.Helper()
	var docs []store.AnalyticsPrecomputedDoc
	var counter int64
	err := sess.RunBuild(context.Background(), func(ctx context.Context, s *store.AnalyticsSnapshot, c int64) error {
		counter = c
		var berr error
		docs, berr = buildAllTimeDocs(ctx, s, f.now, section, 0)
		return berr
	})
	if err != nil {
		t.Fatalf("build %s: %v", section, err)
	}
	return docs, counter
}

// Deletion guarantee for the four new sections with their real builders. Order A: a delete commits
// between the build and the publish, so the publish is refused and nothing is stored. Order B: the
// delete statement runs before the publish and the delete commits after it (no hook and no lock
// wait here; the lock-wait ordering is covered in the store tests), and its deferred trigger fires
// at that COMMIT, after the publish committed; a READ COMMITTED deleter then removes what was published, and a
// REPEATABLE READ one fails with 40001 (the published set stays) and clears it on retry.
func TestAllTimeDeletionOrdersPerSectionLiveDB(t *testing.T) {
	f := newAnFixture(t, scYear)
	scSeed(f)
	scReset(t, f)
	ctx := context.Background()
	for _, section := range []string{analytics.SectionReliability, analytics.SectionCapacity, analytics.SectionQuality, analytics.SectionFlow} {
		keys := allTimeKeys(section)
		for _, kind := range []string{"user", "repo"} {
			t.Run(section+"/"+kind+"/order A", func(t *testing.T) {
				apSchedResetState(t, f.pool)
				sess := apOpenSession(t, f)
				docs, counter := scBuild(t, sess, f, section)
				scDelete(t, f, kind)
				if err := sess.Publish(ctx, section, counter, f.now, docs); !errors.Is(err, store.ErrAnalyticsPrecomputedInvalidated) {
					t.Fatalf("publish after a committed %s delete = %v, want ErrAnalyticsPrecomputedInvalidated", kind, err)
				}
				if n := scDocCount(t, f, section); n != 0 {
					t.Fatalf("%d documents stored after a refused publish", n)
				}
				apCloseOK(t, sess)
			})
			t.Run(section+"/"+kind+"/order B read committed", func(t *testing.T) {
				apSchedResetState(t, f.pool)
				stmt, id := scVictim(t, f, kind)
				tx, err := f.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, stmt, id); err != nil {
					t.Fatal(err)
				}
				sess := apOpenSession(t, f)
				docs, counter := scBuild(t, sess, f, section)
				if err := sess.Publish(ctx, section, counter, f.now, docs); err != nil {
					t.Fatalf("publish before the delete committed: %v", err)
				}
				apCloseOK(t, sess)
				if n := scDocCount(t, f, section); n != len(keys) {
					t.Fatalf("%d documents published, want %d", n, len(keys))
				}
				before := scCounter(t, f)
				if err := tx.Commit(ctx); err != nil {
					t.Fatalf("read committed delete commit: %v", err)
				}
				if n := scDocCount(t, f, section); n != 0 {
					t.Fatalf("%d documents after the delete committed, want 0", n)
				}
				if after := scCounter(t, f); after <= before {
					t.Fatalf("invalidation counter %d -> %d, want it advanced", before, after)
				}
			})
			t.Run(section+"/"+kind+"/order B repeatable read", func(t *testing.T) {
				apSchedResetState(t, f.pool)
				stmt, id := scVictim(t, f, kind)
				rrTx := func() pgx.Tx {
					tx, err := f.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
					if err != nil {
						t.Fatal(err)
					}
					var n int
					if err := tx.QueryRow(ctx, `SELECT count(*) FROM analytics_precomputed_state`).Scan(&n); err != nil { // takes the snapshot
						_ = tx.Rollback(ctx)
						t.Fatal(err)
					}
					return tx
				}
				tx := rrTx()
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, stmt, id); err != nil {
					t.Fatal(err)
				}
				sess := apOpenSession(t, f)
				docs, counter := scBuild(t, sess, f, section)
				if err := sess.Publish(ctx, section, counter, f.now, docs); err != nil {
					t.Fatalf("publish before the delete committed: %v", err)
				}
				apCloseOK(t, sess)
				err := tx.Commit(ctx)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
					t.Fatalf("repeatable read delete commit = %v, want SQLSTATE 40001", err)
				}
				if n := scDocCount(t, f, section); n != len(keys) {
					t.Fatalf("%d documents after the failed delete, want the published %d", n, len(keys))
				}
				retry := rrTx()
				defer func() { _ = retry.Rollback(ctx) }()
				if _, err := retry.Exec(ctx, stmt, id); err != nil {
					t.Fatal(err)
				}
				if err := retry.Commit(ctx); err != nil {
					t.Fatalf("retried delete commit: %v", err)
				}
				if n := scDocCount(t, f, section); n != 0 {
					t.Fatalf("%d documents after the retried delete, want 0", n)
				}
			})
		}
	}
}
