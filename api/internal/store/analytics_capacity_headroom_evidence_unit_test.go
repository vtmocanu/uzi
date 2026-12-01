//go:build analyticsevidence

package store_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4894 (m1): the DB-free half of the provider headroom measurement harness
// (analytics_capacity_headroom_evidence_livedb_test.go). Compiled only with -tags
// analyticsevidence, like the harness. This file holds
//
//   - the seed model: the integer formulas of every seeded value, the identity plan, and the SQL
//     fragments that insert them (kept next to the Go replica of each formula, so a change to one
//     is a change to the other; the harness's shape preflight compares the stored table with the
//     Go figures and fails on any drift);
//   - the expectation model: the figures the two headroom statements must return for a calendar,
//     computed in Go from the formulas (never from the database);
//   - the workload check, a pure function that compares decoded statement rows with those
//     figures and fails on "samples counted but aggregation skipped" results;
//   - the encoded-size prototype (planned DTO shape, 1 MiB cap, eviction from the end), the EXPLAIN
//     summary, the nearest-rank statistics and the verdict rules;
//
// and the tests of those pure parts. Names start with hev ("headroom evidence").

const (
	hevPrefix = "HEADROOM-EVIDENCE "

	hevStep       = 5 * time.Minute // the sampler's grid
	hevGridPerDay = 288

	hevFleetUsers   = 50 // evid-0002@e2e .. evid-0051@e2e
	hevPerUser      = 4  // identities of each provider per fleet user
	hevFleetDays    = 90
	hevTopDays      = 365
	hevTopEmail     = "evid-0001@e2e"
	hevOwnerEmail   = "evid-0002@e2e" // the owner of the 7d/30d/90d owner cases
	hevP8Email      = "evid-0052@e2e"
	hevTopIdents    = 2 // Claude and Codex identities of the top owner (P4)
	hevIdentityCap  = 200
	hevWindowCap    = 8
	hevCapBytes     = 1 << 20
	hevP95Limit     = 4 * time.Second
	hevMinRuns      = 20
	hevSeedMinRuns  = 100000
	hevFeatureID    = "codex_bengalfox" // the second Codex bucket id of every sample
	hevSpecialCodex = 1                 // the one Codex identity whose s2 of the second bucket has a null w
	hevSpecialEvery = 50                // ... on every 50th grid point
	hevRefClaude    = 218.0             // docs/provider-usage-history.md "Growth": bytes per row
	hevRefCodex     = 666.0
	hevBandTol      = 0.15
	// hevFullRowsPerProvider is the row count of the full seed of one table: 200 fleet identities x 90
	// days plus 2 P4 identities x 365 days, 288 grid points a day.
	hevFullRowsPerProvider = (200*hevFleetDays + 2*hevTopDays) * hevGridPerDay
	// hevSlotSeedRows is the row count of the full #4893 worker slot seed (worker_capacity_samples). It
	// duplicates slotsEvFullRows in api/internal/handler/analytics_capacity_slots_evidence_livedb_test.go
	// because the two test packages differ; the combined estimate only means something on exactly the
	// full slot seed, so a partial seed must not qualify a full run.
	hevSlotSeedRows = 14_011_200
)

// hevSeedStrict reports whether the seeds are the full ones: at least hevSeedMinRuns store-seed runs and
// exactly hevSlotSeedRows worker_capacity_samples rows. Anything else can only be a SMOKE run.
func hevSeedStrict(seedRuns, slotSamples int64) bool {
	return seedRuns >= hevSeedMinRuns && slotSamples == hevSlotSeedRows
}

// ---- seed model ---------------------------------------------------------------------------------

// Claude sample k (k grid points before the pinned clock, k >= 1) of identity n.

func hevClaudeFive(n, k int) (int, bool) {
	if (n+k*3)%20 == 0 {
		return 0, false
	}
	return (n*11 + k/6 + k%7) % 101, true
}

func hevClaudeSeven(n, k int) int { return (n*7 + k/12 + k%5) % 101 }

func hevClaudeHeaderProbe(n, k int) bool { return (n+k)%10 == 0 }

// Codex sample k of identity n, window wi: 0 = bucket "codex" s1, 1 = "codex" s2, 2 = feature s1,
// 3 = feature s2.

func hevCodexP(n, k, wi int) (int, bool) {
	if (n*3+k*7+wi*11)%20 == 0 {
		return 0, false
	}
	return (n*5 + k/6 + wi*17 + k%7) % 101, true
}

func hevCodexRD(n, k, wi int) bool { return (n+k*3+wi)%10 == 0 }

// hevCodexKeyOf is the window key (index into hevCodexKeys) sample k of identity n carries for window wi.
func hevCodexKeyOf(n, k, wi int) int {
	if wi == 3 && n == hevSpecialCodex && k%hevSpecialEvery == 0 {
		return 4 // the null-length key
	}
	return wi
}

var hevCodexKeys = [5]struct {
	WID, Slot string
	W         *int64
}{
	{"codex", "primary", hevI64(18000)},
	{"codex", "secondary", hevI64(604800)},
	{hevFeatureID, "primary", hevI64(18000)},
	{hevFeatureID, "secondary", hevI64(604800)},
	{hevFeatureID, "secondary", nil},
}

func hevI64(v int64) *int64 { return &v }

// hevClaudeGenSQL selects the Claude rows of the grid points $6 .. LEAST($7, pts) of the identities
// passed as arrays ($1 ids, $2 owners, $3 index n, $4 points), at the clock $5. Columns:
// user_id, ident, observed_at, rev, source, five, five_reset, seven, seven_reset, bs. The Go
// replicas are hevClaudeFive, hevClaudeSeven and hevClaudeHeaderProbe; the reset and observed_at offsets
// are not read back.
const hevClaudeGenSQL = `
SELECT w.uid AS user_id, w.id AS ident,
       p.bs + ((w.n * 7 + p.k * 13) % 300) * interval '1 second' AS observed_at,
       1 + w.n % 3 AS rev,
       CASE WHEN (w.n + p.k) % 10 = 0 THEN 'header_probe' ELSE 'usage_endpoint' END AS source,
       CASE WHEN (w.n + p.k * 3) % 20 = 0 THEN NULL ELSE ((w.n * 11 + p.k / 6 + p.k % 7) % 101)::smallint END AS five,
       CASE WHEN (w.n + p.k * 3) % 20 = 0 THEN NULL
            ELSE p.bs + (3600 + (p.k * 37 + w.n * 101) % 14400) * interval '1 second' END AS five_reset,
       ((w.n * 7 + p.k / 12 + p.k % 5) % 101)::smallint AS seven,
       p.bs + (86400 + (p.k * 91 + w.n * 13) % 500000) * interval '1 second' AS seven_reset,
       p.bs AS bs
FROM unnest($1::uuid[], $2::uuid[], $3::int[], $4::int[]) AS w(id, uid, n, pts)
CROSS JOIN LATERAL (
    SELECT g.k, $5::timestamptz - g.k * interval '5 minutes' AS bs
    FROM generate_series($6::int, LEAST($7::int, w.pts)) AS g(k)
) p`

const hevClaudeInsertSQL = `
INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source,
    five_hour_pct, five_hour_resets_at, seven_day_pct, seven_day_resets_at)
SELECT q.user_id, q.ident, q.observed_at, q.rev, q.source, q.five, q.five_reset, q.seven, q.seven_reset
FROM (` + hevClaudeGenSQL + `) q
ORDER BY q.bs, q.user_id, q.ident`

// hevCodexWindowSQL is the stored-projection window object {p, w, r, rd} of window wi (the same
// shape as queries/provider_usage_history.sql builds): w is a number, null only for the one
// special identity on every hevSpecialEvery-th grid point of window 3; r is an epoch-seconds number.
func hevCodexWindowSQL(wi int) string {
	w := "18000"
	r := fmt.Sprintf("3600 + (p.k * 37 + w.n * 101 + %d) %% 14400", wi*7)
	if wi%2 == 1 {
		w = "604800"
		r = fmt.Sprintf("86400 + (p.k * 91 + w.n * 13 + %d) %% 500000", wi*5)
	}
	if wi == 3 {
		w = fmt.Sprintf("CASE WHEN w.n = %d AND p.k %% %d = 0 THEN NULL ELSE 604800 END", hevSpecialCodex, hevSpecialEvery)
	}
	return fmt.Sprintf(`jsonb_build_object('p', CASE WHEN (w.n * 3 + p.k * 7 + %d) %% 20 = 0 THEN NULL
                                              ELSE (w.n * 5 + p.k / 6 + %d + p.k %% 7) %% 101 END,
                         'w', %s,
                         'r', p.ep + %s,
                         'rd', (w.n + p.k * 3 + %d) %% 10 = 0)`, wi*11, wi*17, w, r, wi)
}

// hevCodexGenSQL is hevClaudeGenSQL for Codex: columns user_id, ident, observed_at, gen, rev,
// buckets, bs. buckets is a two-element array, bucket "codex" and bucket hevFeatureID, each with
// s1 and s2.
func hevCodexGenSQL() string {
	return fmt.Sprintf(`
SELECT w.uid AS user_id, w.id AS ident,
       p.bs + ((w.n * 11 + p.k * 17) %% 300) * interval '1 second' AS observed_at,
       1 AS gen, 1 AS rev,
       jsonb_build_array(
           jsonb_build_object('id', 'codex', 'a', true, 'l', false, 's1', %s, 's2', %s),
           jsonb_build_object('id', '%s', 'a', true, 'l', false, 's1', %s, 's2', %s)) AS buckets,
       p.bs AS bs
FROM unnest($1::uuid[], $2::uuid[], $3::int[], $4::int[]) AS w(id, uid, n, pts)
CROSS JOIN LATERAL (
    SELECT g.k, $5::timestamptz - g.k * interval '5 minutes' AS bs,
           extract(epoch FROM $5::timestamptz - g.k * interval '5 minutes')::bigint AS ep
    FROM generate_series($6::int, LEAST($7::int, w.pts)) AS g(k)
) p`, hevCodexWindowSQL(0), hevCodexWindowSQL(1), hevFeatureID, hevCodexWindowSQL(2), hevCodexWindowSQL(3))
}

func hevCodexInsertSQL() string {
	return `
INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation,
    observed_credential_revision, buckets)
SELECT q.user_id, q.ident, q.observed_at, q.gen, q.rev, q.buckets
FROM (` + hevCodexGenSQL() + `) q
ORDER BY q.bs, q.user_id, q.ident`
}

// hevIdent is one seeded identity of one provider.
type hevIdent struct {
	Provider string // "claude" or "codex"
	N        int    // index within the provider's plan (the n of the formulas)
	ID       uuid.UUID
	User     uuid.UUID
	Email    string
	Points   int // grid points back from the clock, one sample each
	// Metadata the harness creates (none of it enters a sample):
	IsDefault     bool
	Label         *string // Claude: nil = no user_secrets row (deleted)
	Deleted       bool    // Claude: no user_secrets row; Codex: no codex_provider_account row
	Disabled      bool    // Claude: disabled token; Codex: the alias is disabled
	Aliases       []string
	AliasDisabled []bool
	SecretID      uuid.UUID // Codex alias secret (zero when the account has no alias)
}

var hevNS = uuid.MustParse("5b0c6a54-2d6e-4b1e-9a43-489400000001")

// hevMeta derives the metadata of identity n of provider.
func hevMeta(provider string, n int) (id hevIdent) {
	id = hevIdent{Provider: provider, N: n} // never a default: the store seed owns the default secrets
	switch provider {
	case "claude":
		id.ID = uuid.NewSHA1(hevNS, []byte(fmt.Sprintf("claude:%d", n)))
		id.Deleted = n%10 == 9
		id.Disabled = n%10 == 5
		if !id.Deleted {
			l := fmt.Sprintf("hev-claude-%03d", n)
			id.Label = &l
		}
	default:
		id.ID = uuid.NewSHA1(hevNS, []byte(fmt.Sprintf("codex:%d", n)))
		id.Deleted = n%10 == 9
		if !id.Deleted && n%13 != 4 { // n%13 == 4: an account with no linked alias
			id.SecretID = uuid.NewSHA1(hevNS, []byte(fmt.Sprintf("codex-secret:%d", n)))
			l := fmt.Sprintf("hev-codex-%03d", n)
			id.Disabled = n%10 == 5
			id.Aliases = []string{l}
			id.AliasDisabled = []bool{id.Disabled}
			id.Label = &l
		}
	}
	return id
}

func hevEmailOfFleet(i int) string { return fmt.Sprintf("evid-%04d@e2e", 2+i) }

// hevPlanIdents lists the identities of one provider: n = 0..199 spread four to a fleet user
// (evid-0002@e2e .. evid-0051@e2e) for fleetDays, then n = 200 and 201 on the top owner (P4) for
// topDays. users maps an email to the owner's id.
func hevPlanIdents(provider string, users map[string]uuid.UUID, fleetDays, topDays int) ([]hevIdent, error) {
	var out []hevIdent
	for n := 0; n < hevFleetUsers*hevPerUser; n++ {
		email := hevEmailOfFleet(n / hevPerUser)
		id, ok := users[email]
		if !ok {
			return nil, fmt.Errorf("fleet owner %s is absent", email)
		}
		m := hevMeta(provider, n)
		m.User, m.Email, m.Points = id, email, fleetDays*hevGridPerDay
		out = append(out, m)
	}
	top, ok := users[hevTopEmail]
	if !ok {
		return nil, fmt.Errorf("top owner %s is absent", hevTopEmail)
	}
	for j := range 2 {
		m := hevMeta(provider, hevFleetUsers*hevPerUser+j)
		m.User, m.Email, m.Points = top, hevTopEmail, topDays*hevGridPerDay
		out = append(out, m)
	}
	return out, nil
}

// hevExtraIdents lists count identities (n = first ...) of provider on one owner, days each (P8).
func hevExtraIdents(provider string, user uuid.UUID, email string, first, count, days int) []hevIdent {
	var out []hevIdent
	for j := range count {
		m := hevMeta(provider, first+j)
		m.User, m.Email, m.Points = user, email, days*hevGridPerDay
		out = append(out, m)
	}
	return out
}

func hevPlanRows(ids []hevIdent) int64 {
	var n int64
	for _, i := range ids {
		n += int64(i.Points)
	}
	return n
}

func hevCmpIdent(a, b hevIdent) int {
	if c := bytes.Compare(a.User[:], b.User[:]); c != 0 {
		return c
	}
	return bytes.Compare(a.ID[:], b.ID[:])
}

func hevSorted(ids []hevIdent) []hevIdent {
	out := slices.Clone(ids)
	slices.SortFunc(out, hevCmpIdent)
	return out
}

func hevByOwner(ids []hevIdent, owner uuid.UUID) []hevIdent {
	var out []hevIdent
	for _, i := range ids {
		if i.User == owner {
			out = append(out, i)
		}
	}
	return out
}

// ---- seed shape (whole-table figures the preflight compares) --------------------------------------

type hevClaudeShape struct {
	Rows, FiveNull, FiveSum, SevenSum, HeaderProbe, Idents int64
}

type hevCodexShape struct {
	Rows, Windows, PNull, WNull, RDTrue, PSum, Idents int64
}

func hevPlanClaudeShape(ids []hevIdent) hevClaudeShape {
	var s hevClaudeShape
	for _, id := range ids {
		s.Idents++
		for k := 1; k <= id.Points; k++ {
			s.Rows++
			if v, ok := hevClaudeFive(id.N, k); ok {
				s.FiveSum += int64(v)
			} else {
				s.FiveNull++
			}
			s.SevenSum += int64(hevClaudeSeven(id.N, k))
			if hevClaudeHeaderProbe(id.N, k) {
				s.HeaderProbe++
			}
		}
	}
	return s
}

func hevPlanCodexShape(ids []hevIdent) hevCodexShape {
	var s hevCodexShape
	for _, id := range ids {
		s.Idents++
		for k := 1; k <= id.Points; k++ {
			s.Rows++
			for wi := range 4 {
				s.Windows++
				if v, ok := hevCodexP(id.N, k, wi); ok {
					s.PSum += int64(v)
				} else {
					s.PNull++
				}
				if hevCodexKeyOf(id.N, k, wi) == 4 {
					s.WNull++
				}
				if hevCodexRD(id.N, k, wi) {
					s.RDTrue++
				}
			}
		}
	}
	return s
}

// hevBand is the representativeness tolerance around a reference bytes-per-row figure.
type hevBand struct{ Ref, Lo, Hi float64 }

func hevBandFor(ref float64) hevBand {
	return hevBand{Ref: ref, Lo: ref * (1 - hevBandTol), Hi: ref * (1 + hevBandTol)}
}

func (b hevBand) Within(x float64) bool { return x >= b.Lo && x <= b.Hi }

func (b hevBand) String() string { return fmt.Sprintf("%.0f B (%.1f-%.1f)", b.Ref, b.Lo, b.Hi) }

// ---- calendar and expectation -------------------------------------------------------------------

// hevCal is the calendar of one case: the route bounds and the outside-before instant of the slots
// convention (nil = no outside count, a day window; From for window=all).
type hevCal struct {
	B              analytics.Bounds
	OutsideBefore  *time.Time
	startsN, endsN []int64
}

func newHevCal(b analytics.Bounds, window analytics.Window) hevCal {
	c := hevCal{B: b}
	if window == analytics.WindowAll {
		f := b.From
		c.OutsideBefore = &f
	}
	for i := range b.BucketStarts {
		c.startsN = append(c.startsN, b.BucketStarts[i].UnixNano())
		c.endsN = append(c.endsN, b.BucketEnds[i].UnixNano())
	}
	return c
}

// hevKMax is the number of an identity's grid points inside [from, now): k with k*step <= now-from.
func hevKMax(now, from time.Time, points int) int {
	d := now.Sub(from)
	if d < 0 {
		return 0
	}
	return min(points, int(d/hevStep))
}

// hevOutsideCount is the number of samples with bucket_start < LEAST(outside_before, now).
func hevOutsideCount(now time.Time, before *time.Time, points int) int64 {
	if before == nil {
		return 0
	}
	d := max(now.Sub(*before), 0)
	return int64(max(0, points-int(d/hevStep)))
}

// hevEachSample calls fn(k, ord) for every sample of an identity inside the calendar, oldest first:
// ord is the 1-based route bucket (width_bucket over the starts, kept only below the bucket's end).
func hevEachSample(c hevCal, points int, fn func(k, ord int)) {
	kmax := hevKMax(c.B.Now, c.B.From, points)
	if kmax < 1 || len(c.startsN) == 0 {
		return
	}
	nowN, step := c.B.Now.UnixNano(), int64(hevStep)
	o := 0
	for k := kmax; k >= 1; k-- {
		t := nowN - int64(k)*step
		for o+1 < len(c.startsN) && c.startsN[o+1] <= t {
			o++
		}
		if t < c.endsN[o] {
			fn(k, o+1)
		}
	}
}

type hevScope struct {
	History   *time.Time
	Outside   int64
	Truncated bool
}

type hevClaudeWant struct {
	User, ID          uuid.UUID
	Email             string
	Label             *string
	Deleted, Disabled bool
	First             time.Time
	Ords              []int32
	Samples, FiveN    []int64
	FiveMax           []int32
	SevenN            []int64
	SevenMax          []int32
}

type hevClaudeExpect struct {
	Scope    hevScope
	Idents   []hevClaudeWant // the kept identities (at most 200), in (user_id, identity) order
	InWindow int             // identities with a sample in [from, now)
}

func hevScopeOf(ids []hevIdent, c hevCal) (sc hevScope, inWindow []hevIdent) {
	for _, id := range hevSorted(ids) {
		first := c.B.Now.Add(-time.Duration(id.Points) * hevStep)
		if sc.History == nil || first.Before(*sc.History) {
			f := first
			sc.History = &f
		}
		sc.Outside += hevOutsideCount(c.B.Now, c.OutsideBefore, id.Points)
		if hevKMax(c.B.Now, c.B.From, id.Points) >= 1 {
			inWindow = append(inWindow, id)
		}
	}
	sc.Truncated = len(inWindow) > hevIdentityCap
	return sc, inWindow
}

// hevExpectClaude computes what the Claude statement must return for the identities of its scope.
func hevExpectClaude(ids []hevIdent, c hevCal) hevClaudeExpect {
	sc, inWin := hevScopeOf(ids, c)
	exp := hevClaudeExpect{Scope: sc, InWindow: len(inWin)}
	nb := len(c.startsN)
	for _, id := range inWin[:min(len(inWin), hevIdentityCap)] {
		cnt, fiveN, sevenN := make([]int64, nb), make([]int64, nb), make([]int64, nb)
		fiveMax, sevenMax := make([]int32, nb), make([]int32, nb)
		hevEachSample(c, id.Points, func(k, ord int) {
			i := ord - 1
			cnt[i]++
			if v, ok := hevClaudeFive(id.N, k); ok {
				fiveN[i]++
				fiveMax[i] = max(fiveMax[i], int32(v)) //nolint:gosec // G115: 0..100
			}
			sevenN[i]++
			sevenMax[i] = max(sevenMax[i], int32(hevClaudeSeven(id.N, k))) //nolint:gosec // G115: 0..100
		})
		w := hevClaudeWant{User: id.User, ID: id.ID, Email: id.Email, Label: id.Label, Deleted: id.Deleted && id.Label == nil,
			Disabled: id.Disabled && id.Label != nil, First: c.B.Now.Add(-time.Duration(id.Points) * hevStep)}
		for i := range nb {
			if cnt[i] == 0 {
				continue
			}
			w.Ords = append(w.Ords, int32(i+1))
			w.Samples = append(w.Samples, cnt[i])
			w.FiveN = append(w.FiveN, fiveN[i])
			w.FiveMax = append(w.FiveMax, fiveMax[i])
			w.SevenN = append(w.SevenN, sevenN[i])
			w.SevenMax = append(w.SevenMax, sevenMax[i])
		}
		exp.Idents = append(exp.Idents, w)
	}
	return exp
}

type hevCodexWinWant struct {
	WID, Slot       string
	W               *int64
	Rank, Total     int64
	Ords            []int32
	Samples         []int64
	Reported        []int64
	MaxUsed         []float64
	Approx          []bool
	SamplesInWindow int64
}

type hevCodexWant struct {
	User, ID      uuid.UUID
	Email         string
	Deleted       bool
	Aliases       []string
	AliasDisabled []bool
	First         time.Time
	Windows       []hevCodexWinWant // the kept windows in rank order (at most 8)
	WindowTotal   int64             // distinct windows of the identity
}

type hevCodexExpect struct {
	Scope    hevScope
	Idents   []hevCodexWant
	InWindow int
}

// hevExpectCodex computes what the Codex statement must return: per identity the windows keyed by
// (bucket id, slot, length) ranked by total samples descending, then id, slot, length (null last),
// the first eight kept.
func hevExpectCodex(ids []hevIdent, c hevCal) hevCodexExpect {
	sc, inWin := hevScopeOf(ids, c)
	exp := hevCodexExpect{Scope: sc, InWindow: len(inWin)}
	nb := len(c.startsN)
	for _, id := range inWin[:min(len(inWin), hevIdentityCap)] {
		var cnt, rep [5][]int64
		var mx [5][]int32
		var rd [5][]bool
		for j := range 5 {
			cnt[j], rep[j], mx[j], rd[j] = make([]int64, nb), make([]int64, nb), make([]int32, nb), make([]bool, nb)
		}
		hevEachSample(c, id.Points, func(k, ord int) {
			i := ord - 1
			for wi := range 4 {
				j := hevCodexKeyOf(id.N, k, wi)
				cnt[j][i]++
				if v, ok := hevCodexP(id.N, k, wi); ok {
					rep[j][i]++
					mx[j][i] = max(mx[j][i], int32(v)) //nolint:gosec // G115: 0..100
				}
				if hevCodexRD(id.N, k, wi) {
					rd[j][i] = true
				}
			}
		})
		type keyed struct {
			j     int
			total int64
		}
		var present []keyed
		for j := range 5 {
			var total int64
			for _, v := range cnt[j] {
				total += v
			}
			if total > 0 {
				present = append(present, keyed{j, total})
			}
		}
		sort.SliceStable(present, func(a, b int) bool {
			x, y := present[a], present[b]
			if x.total != y.total {
				return x.total > y.total
			}
			kx, ky := hevCodexKeys[x.j], hevCodexKeys[y.j]
			if kx.WID != ky.WID {
				return kx.WID < ky.WID
			}
			if kx.Slot != ky.Slot {
				return kx.Slot < ky.Slot
			}
			switch {
			case kx.W == nil && ky.W == nil:
				return false
			case kx.W == nil:
				return false // null last
			case ky.W == nil:
				return true
			}
			return *kx.W < *ky.W
		})
		w := hevCodexWant{User: id.User, ID: id.ID, Email: id.Email, Deleted: id.Deleted,
			Aliases: id.Aliases, AliasDisabled: id.AliasDisabled,
			First: c.B.Now.Add(-time.Duration(id.Points) * hevStep), WindowTotal: int64(len(present))}
		for r, p := range present {
			if r >= hevWindowCap {
				break
			}
			ww := hevCodexWinWant{WID: hevCodexKeys[p.j].WID, Slot: hevCodexKeys[p.j].Slot, W: hevCodexKeys[p.j].W,
				Rank: int64(r + 1), Total: p.total}
			for i := range nb {
				if cnt[p.j][i] == 0 {
					continue
				}
				ww.Ords = append(ww.Ords, int32(i+1))
				ww.Samples = append(ww.Samples, cnt[p.j][i])
				ww.Reported = append(ww.Reported, rep[p.j][i])
				ww.MaxUsed = append(ww.MaxUsed, float64(mx[p.j][i]))
				ww.Approx = append(ww.Approx, rd[p.j][i])
			}
			w.Windows = append(w.Windows, ww)
		}
		exp.Idents = append(exp.Idents, w)
	}
	return exp
}

// ---- workload check -------------------------------------------------------------------------------

func hevTextPtr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return &t.String
}

func hevEqPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func hevTSPtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func hevTimePtrEq(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// hevSliceDiff names the first difference between two slices, or "" when equal. It never prints more
// than one element of each.
func hevSliceDiff[T comparable](what string, got, want []T) string {
	if len(got) != len(want) {
		return fmt.Sprintf("%s has %d elements, want %d", what, len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			return fmt.Sprintf("%s[%d] = %v, want %v", what, i, got[i], want[i])
		}
	}
	return ""
}

func hevScopeDiff(sc hevScope, hist pgtype.Timestamptz, outside int64, truncated bool) string {
	switch {
	case !hevTimePtrEq(hevTSPtr(hist), sc.History):
		return fmt.Sprintf("history_start = %v, want %v", hevTSPtr(hist), sc.History)
	case outside != sc.Outside:
		return fmt.Sprintf("outside_calendar_samples = %d, want %d", outside, sc.Outside)
	case truncated != sc.Truncated:
		return fmt.Sprintf("truncated = %v, want %v", truncated, sc.Truncated)
	}
	return ""
}

// hevCheckClaude compares the rows of the Claude statement (owner or all-users, both decode to the
// owner row type) with the expectation: identity set and order, labels, flags, e-mail (owner reads
// give the empty string), first sample, the per-bucket arrays (ords, samples, non-null counts,
// maxima) and the scope columns on every row. It returns the first difference, or nil.
func hevCheckClaude(want hevClaudeExpect, got []store.AnalyticsOwnerAnthropicHeadroomRow, owner bool) error {
	if len(want.Idents) == 0 {
		if len(got) != 1 || got[0].UserID.Valid || got[0].UserSecretID.Valid {
			return fmt.Errorf("claude: want one scope-only row, got %d rows", len(got))
		}
		if d := hevScopeDiff(want.Scope, got[0].HistoryStart, got[0].OutsideCalendarSamples, got[0].Truncated); d != "" {
			return fmt.Errorf("claude scope row: %s", d)
		}
		return nil
	}
	if len(got) != len(want.Idents) {
		return fmt.Errorf("claude: %d rows, want %d identities", len(got), len(want.Idents))
	}
	for i, w := range want.Idents {
		g := got[i]
		tag := fmt.Sprintf("claude row %d (user %s identity %s)", i, w.User, w.ID)
		if !g.UserID.Valid || uuid.UUID(g.UserID.Bytes) != w.User || !g.UserSecretID.Valid || uuid.UUID(g.UserSecretID.Bytes) != w.ID {
			return fmt.Errorf("%s: row has user %v identity %v (identity set or order differs)", tag, g.UserID, g.UserSecretID)
		}
		email := w.Email
		if owner {
			email = ""
		}
		switch {
		case !hevEqPtr(hevTextPtr(g.Label), w.Label):
			return fmt.Errorf("%s: label %v, want %v", tag, hevTextPtr(g.Label), w.Label)
		case g.Deleted != w.Deleted || g.Disabled != w.Disabled:
			return fmt.Errorf("%s: deleted=%v disabled=%v, want deleted=%v disabled=%v", tag, g.Deleted, g.Disabled, w.Deleted, w.Disabled)
		case g.Email != email:
			return fmt.Errorf("%s: email %q, want %q", tag, g.Email, email)
		case !g.FirstSample.Valid || !g.FirstSample.Time.Equal(w.First):
			return fmt.Errorf("%s: first_sample %v, want %v", tag, g.FirstSample, w.First)
		}
		for _, d := range []string{
			hevSliceDiff("ords", g.Ords, w.Ords), hevSliceDiff("samples", g.Samples, w.Samples),
			hevSliceDiff("five_n", g.FiveN, w.FiveN), hevSliceDiff("five_max", g.FiveMax, w.FiveMax),
			hevSliceDiff("seven_n", g.SevenN, w.SevenN), hevSliceDiff("seven_max", g.SevenMax, w.SevenMax),
			hevScopeDiff(want.Scope, g.HistoryStart, g.OutsideCalendarSamples, g.Truncated),
		} {
			if d != "" {
				return fmt.Errorf("%s: %s", tag, d)
			}
		}
	}
	return nil
}

// hevCheckCodex is hevCheckClaude for the Codex statement: one row per (identity, kept window), a
// windowless identity as one row with a null window key. It also checks the window key, rank and
// window_total of every row.
func hevCheckCodex(want hevCodexExpect, got []store.AnalyticsOwnerCodexHeadroomRow, owner bool) error {
	if len(want.Idents) == 0 {
		if len(got) != 1 || got[0].UserID.Valid || got[0].ProviderAccountID.Valid {
			return fmt.Errorf("codex: want one scope-only row, got %d rows", len(got))
		}
		if d := hevScopeDiff(want.Scope, got[0].HistoryStart, got[0].OutsideCalendarSamples, got[0].Truncated); d != "" {
			return fmt.Errorf("codex scope row: %s", d)
		}
		return nil
	}
	r := 0
	for _, w := range want.Idents {
		nrows := max(1, len(w.Windows))
		if r+nrows > len(got) {
			return fmt.Errorf("codex: %d rows, identity %s needs rows %d..%d (missing windows or identities)", len(got), w.ID, r, r+nrows-1)
		}
		for j := range nrows {
			g := got[r+j]
			tag := fmt.Sprintf("codex row %d (user %s identity %s window %d)", r+j, w.User, w.ID, j)
			if !g.UserID.Valid || uuid.UUID(g.UserID.Bytes) != w.User || !g.ProviderAccountID.Valid || uuid.UUID(g.ProviderAccountID.Bytes) != w.ID {
				return fmt.Errorf("%s: row has user %v account %v (identity set, window count or order differs)", tag, g.UserID, g.ProviderAccountID)
			}
			email := w.Email
			if owner {
				email = ""
			}
			switch {
			case g.Deleted != w.Deleted:
				return fmt.Errorf("%s: deleted=%v, want %v", tag, g.Deleted, w.Deleted)
			case g.Email != email:
				return fmt.Errorf("%s: email %q, want %q", tag, g.Email, email)
			case !g.FirstSample.Valid || !g.FirstSample.Time.Equal(w.First):
				return fmt.Errorf("%s: first_sample %v, want %v", tag, g.FirstSample, w.First)
			}
			if d := hevSliceDiff("aliases", g.Aliases, w.Aliases); d != "" {
				return fmt.Errorf("%s: %s", tag, d)
			}
			if d := hevSliceDiff("alias_disabled", g.AliasDisabled, w.AliasDisabled); d != "" {
				return fmt.Errorf("%s: %s", tag, d)
			}
			if d := hevScopeDiff(want.Scope, g.HistoryStart, g.OutsideCalendarSamples, g.Truncated); d != "" {
				return fmt.Errorf("%s: %s", tag, d)
			}
			if len(w.Windows) == 0 {
				if g.WindowID.Valid || g.WindowSlot.Valid || g.WindowSeconds.Valid || g.WindowRank.Valid || len(g.Ords) != 0 {
					return fmt.Errorf("%s: a windowless identity must give one null-window row with empty arrays", tag)
				}
				continue
			}
			ww := w.Windows[j]
			var gw *int64
			if g.WindowSeconds.Valid {
				gw = &g.WindowSeconds.Int64
			}
			switch {
			case !g.WindowID.Valid || g.WindowID.String != ww.WID || !g.WindowSlot.Valid || g.WindowSlot.String != ww.Slot || !hevEqPtr(gw, ww.W):
				return fmt.Errorf("%s: window key (%v, %v, %v), want (%s, %s, %v)", tag, g.WindowID, g.WindowSlot, g.WindowSeconds, ww.WID, ww.Slot, ww.W)
			case !g.WindowRank.Valid || g.WindowRank.Int64 != ww.Rank:
				return fmt.Errorf("%s: window_rank %v, want %d", tag, g.WindowRank, ww.Rank)
			case !g.WindowTotal.Valid || g.WindowTotal.Int64 != w.WindowTotal:
				return fmt.Errorf("%s: window_total %v, want %d", tag, g.WindowTotal, w.WindowTotal)
			}
			for _, d := range []string{
				hevSliceDiff("ords", g.Ords, ww.Ords), hevSliceDiff("samples", g.Samples, ww.Samples),
				hevSliceDiff("reported", g.Reported, ww.Reported), hevSliceDiff("max_used", g.MaxUsed, ww.MaxUsed),
				hevSliceDiff("approx", g.Approx, ww.Approx),
			} {
				if d != "" {
					return fmt.Errorf("%s: %s", tag, d)
				}
			}
		}
		r += nrows
	}
	if r != len(got) {
		return fmt.Errorf("codex: %d rows, want %d (extra identity or window rows)", len(got), r)
	}
	return nil
}

// ---- encoded size prototype -----------------------------------------------------------------------

// The test-local prototype of the planned DTO (plan "DTO" section): an estimate of the response
// size, built from the expected values, not the production mapper.

type hevProtoValue struct {
	MinHeadroomPct float64 `json:"min_headroom_pct"`
	MaxUsedPct     float64 `json:"max_used_pct"`
	Samples        int64   `json:"samples"`
}

type hevProtoClaudeBucket struct {
	Index          int            `json:"index"`
	Samples        int64          `json:"samples"`
	Reason         *string        `json:"reason"`
	FiveHour       *hevProtoValue `json:"five_hour"`
	FiveHourReason *string        `json:"five_hour_reason"`
	SevenDay       *hevProtoValue `json:"seven_day"`
	SevenDayReason *string        `json:"seven_day_reason"`
}

type hevProtoClaude struct {
	UserSecretID string                 `json:"user_secret_id"`
	Label        *string                `json:"label"`
	Deleted      bool                   `json:"deleted"`
	Disabled     bool                   `json:"disabled"`
	UserID       *string                `json:"user_id"`
	Email        *string                `json:"email"`
	FirstSample  string                 `json:"first_sample"`
	Buckets      []hevProtoClaudeBucket `json:"buckets"`
}

type hevProtoCodexBucket struct {
	Index            int            `json:"index"`
	Samples          int64          `json:"samples"`
	Reason           *string        `json:"reason"`
	Usage            *hevProtoValue `json:"usage"`
	ApproximateReset bool           `json:"approximate_reset"`
}

type hevProtoWindow struct {
	BucketID      string                `json:"bucket_id"`
	Slot          string                `json:"slot"`
	WindowSeconds *int64                `json:"window_seconds"`
	Buckets       []hevProtoCodexBucket `json:"buckets"`
}

type hevProtoAlias struct {
	Label    string `json:"label"`
	Disabled bool   `json:"disabled"`
}

type hevProtoCodex struct {
	ProviderAccountID string           `json:"provider_account_id"`
	Aliases           []hevProtoAlias  `json:"aliases"`
	Deleted           bool             `json:"deleted"`
	UserID            *string          `json:"user_id"`
	Email             *string          `json:"email"`
	FirstSample       string           `json:"first_sample"`
	WindowsTruncated  bool             `json:"windows_truncated"`
	Windows           []hevProtoWindow `json:"windows"`
}

type hevProtoScope struct {
	User                  string   `json:"user"`
	UnattributedSelectors []string `json:"unattributed_selectors"`
	Reason                *string  `json:"reason"`
}

type hevProtoClaudeBlock struct {
	Status                 string           `json:"status"`
	Reason                 *string          `json:"reason"`
	HistoryStart           *string          `json:"history_start"`
	OutsideCalendar        bool             `json:"outside_calendar"`
	OutsideCalendarSamples int64            `json:"outside_calendar_samples"`
	Truncated              bool             `json:"truncated"`
	Identities             []hevProtoClaude `json:"identities"`
}

type hevProtoCodexBlock struct {
	Status                 string          `json:"status"`
	Reason                 *string         `json:"reason"`
	HistoryStart           *string         `json:"history_start"`
	OutsideCalendar        bool            `json:"outside_calendar"`
	OutsideCalendarSamples int64           `json:"outside_calendar_samples"`
	Truncated              bool            `json:"truncated"`
	Identities             []hevProtoCodex `json:"identities"`
}

type hevProtoHeadroom struct {
	TimeBasis      string              `json:"time_basis"`
	SizeTruncated  bool                `json:"size_truncated"`
	EffectiveScope hevProtoScope       `json:"effective_scope"`
	Anthropic      hevProtoClaudeBlock `json:"anthropic"`
	Codex          hevProtoCodexBlock  `json:"codex"`
}

func hevStrPtr(s string) *string { return &s }

func hevRound6(x float64) float64 { return math.Round(x*1e6) / 1e6 }

func hevProtoVal(n int64, maxUsed float64) *hevProtoValue {
	return &hevProtoValue{MinHeadroomPct: hevRound6(100 - maxUsed), MaxUsedPct: hevRound6(maxUsed), Samples: n}
}

// hevProtoBucketReason is the bucket-level reason of a bucket with no sample: before the identity's
// first sample, else no samples.
func hevProtoBucketReason(c hevCal, i int, first time.Time) *string {
	if !c.B.BucketEnds[i].After(first) {
		return hevStrPtr("before_first_sample")
	}
	return hevStrPtr("no_samples")
}

// hevBuildProto turns the expectations into the planned DTO shape: one bucket per route bucket for
// every identity. admin adds user_id and email.
func hevBuildProto(cl hevClaudeExpect, cx hevCodexExpect, c hevCal, admin bool, user string) hevProtoHeadroom {
	nb := len(c.startsN)
	hist := func(sc hevScope) *string {
		if sc.History == nil {
			return nil
		}
		return hevStrPtr(sc.History.UTC().Format(time.RFC3339Nano))
	}
	out := hevProtoHeadroom{
		TimeBasis:      "sampled_5m",
		EffectiveScope: hevProtoScope{User: user, UnattributedSelectors: []string{}},
		Anthropic: hevProtoClaudeBlock{Status: "available", HistoryStart: hist(cl.Scope), OutsideCalendar: cl.Scope.Outside > 0,
			OutsideCalendarSamples: cl.Scope.Outside, Truncated: cl.Scope.Truncated, Identities: []hevProtoClaude{}},
		Codex: hevProtoCodexBlock{Status: "available", HistoryStart: hist(cx.Scope), OutsideCalendar: cx.Scope.Outside > 0,
			OutsideCalendarSamples: cx.Scope.Outside, Truncated: cx.Scope.Truncated, Identities: []hevProtoCodex{}},
	}
	for _, w := range cl.Idents {
		id := hevProtoClaude{UserSecretID: w.ID.String(), Label: w.Label, Deleted: w.Deleted, Disabled: w.Disabled,
			FirstSample: w.First.UTC().Format(time.RFC3339Nano), Buckets: make([]hevProtoClaudeBucket, nb)}
		if admin {
			id.UserID, id.Email = hevStrPtr(w.User.String()), hevStrPtr(w.Email)
		}
		at := map[int]int{}
		for j, o := range w.Ords {
			at[int(o)-1] = j
		}
		for i := range nb {
			b := hevProtoClaudeBucket{Index: i}
			j, ok := at[i]
			if !ok {
				r := hevProtoBucketReason(c, i, w.First)
				b.Reason, b.FiveHourReason, b.SevenDayReason = r, r, r
				id.Buckets[i] = b
				continue
			}
			b.Samples = w.Samples[j]
			if w.FiveN[j] > 0 {
				b.FiveHour = hevProtoVal(w.FiveN[j], float64(w.FiveMax[j]))
			} else {
				b.FiveHourReason = hevStrPtr("not_reported")
			}
			b.SevenDay = hevProtoVal(w.SevenN[j], float64(w.SevenMax[j]))
			id.Buckets[i] = b
		}
		out.Anthropic.Identities = append(out.Anthropic.Identities, id)
	}
	for _, w := range cx.Idents {
		id := hevProtoCodex{ProviderAccountID: w.ID.String(), Aliases: []hevProtoAlias{}, Deleted: w.Deleted,
			FirstSample: w.First.UTC().Format(time.RFC3339Nano), WindowsTruncated: w.WindowTotal > hevWindowCap}
		for k, a := range w.Aliases {
			id.Aliases = append(id.Aliases, hevProtoAlias{Label: a, Disabled: w.AliasDisabled[k]})
		}
		if admin {
			id.UserID, id.Email = hevStrPtr(w.User.String()), hevStrPtr(w.Email)
		}
		for _, ww := range w.Windows {
			win := hevProtoWindow{BucketID: ww.WID, Slot: ww.Slot, WindowSeconds: ww.W, Buckets: make([]hevProtoCodexBucket, nb)}
			at := map[int]int{}
			for j, o := range ww.Ords {
				at[int(o)-1] = j
			}
			for i := range nb {
				b := hevProtoCodexBucket{Index: i}
				j, ok := at[i]
				switch {
				case !ok:
					b.Reason = hevProtoBucketReason(c, i, w.First)
				case ww.Reported[j] == 0:
					b.Samples, b.Reason, b.ApproximateReset = ww.Samples[j], hevStrPtr("not_reported"), ww.Approx[j]
				default:
					b.Samples, b.ApproximateReset = ww.Samples[j], ww.Approx[j]
					b.Usage = hevProtoVal(ww.Reported[j], ww.MaxUsed[j])
				}
				win.Buckets[i] = b
			}
			id.Windows = append(id.Windows, win)
		}
		out.Codex.Identities = append(out.Codex.Identities, id)
	}
	return out
}

// hevProtoPrefix returns h keeping the first l identities of the combined order (every Claude
// identity, then every Codex identity); sizeTruncated is set by the caller.
func hevProtoPrefix(h hevProtoHeadroom, l int, sizeTruncated bool) hevProtoHeadroom {
	out := h
	out.SizeTruncated = sizeTruncated
	nc := len(h.Anthropic.Identities)
	out.Anthropic.Identities = h.Anthropic.Identities[:min(l, nc)]
	out.Codex.Identities = h.Codex.Identities[:max(0, min(l-nc, len(h.Codex.Identities)))]
	return out
}

func hevEncLen(h hevProtoHeadroom) (int, error) {
	b, err := json.Marshal(h)
	return len(b), err
}

// hevCapResult is the outcome of the prototype of the 1 MiB cap.
type hevCapResult struct {
	Total         int // identities before eviction
	FullBytes     int // encoded size before eviction
	Kept          int // identities after eviction (a prefix of the combined order)
	KeptClaude    int
	KeptCodex     int
	KeptBytes     int
	NextBytes     int // encoded size of the prefix one identity longer (0 when nothing was dropped)
	SizeTruncated bool
	Encodes       int
}

// hevCapProto mirrors the planned capHeadroomBytes: encode the whole member; when it is over the cap,
// start from the longest prefix whose identity lengths fit, then re-encode and evict the last
// identity of the combined order (Claude identities, then Codex) until the member fits. It errors
// unless the result is the longest prefix that fits (the prefix one longer encodes over the cap), where
// a prefix of every identity is never a candidate once the whole member was over the cap.
func hevCapProto(h hevProtoHeadroom, capBytes int) (hevCapResult, error) {
	res := hevCapResult{Total: len(h.Anthropic.Identities) + len(h.Codex.Identities)}
	enc := func(l int, trunc bool) (int, error) {
		res.Encodes++
		return hevEncLen(hevProtoPrefix(h, l, trunc))
	}
	var err error
	if res.FullBytes, err = enc(res.Total, false); err != nil {
		return res, err
	}
	if res.FullBytes <= capBytes {
		res.Kept, res.KeptBytes = res.Total, res.FullBytes
		res.KeptClaude, res.KeptCodex = len(h.Anthropic.Identities), len(h.Codex.Identities)
		return res, nil
	}
	res.SizeTruncated = true
	// Starting point: summed per-identity encoded lengths (an upper bound, never trusted as proof).
	l, sum := 0, 0
	lens := make([]int, 0, res.Total)
	for _, id := range h.Anthropic.Identities {
		b, merr := json.Marshal(id)
		if merr != nil {
			return res, merr
		}
		lens = append(lens, len(b)+1)
	}
	for _, id := range h.Codex.Identities {
		b, merr := json.Marshal(id)
		if merr != nil {
			return res, merr
		}
		lens = append(lens, len(b)+1)
	}
	for _, n := range lens {
		if sum+n > capBytes {
			break
		}
		sum += n
		l++
	}
	// The whole member is over the cap, so at least the last identity goes: size_truncated may be
	// true only when someone was dropped (the length sum alone can reach every identity).
	l = max(0, min(l, res.Total-1))
	var size int
	for {
		if size, err = enc(l, true); err != nil {
			return res, err
		}
		if size <= capBytes || l == 0 {
			break
		}
		l--
	}
	if size > capBytes {
		return res, fmt.Errorf("the envelope alone encodes to %d bytes, over the cap %d", size, capBytes)
	}
	res.Kept, res.KeptBytes = l, size
	res.KeptClaude = min(l, len(h.Anthropic.Identities))
	res.KeptCodex = l - res.KeptClaude
	if l < res.Total {
		if res.NextBytes, err = enc(l+1, true); err != nil {
			return res, err
		}
		// The prefix that keeps every identity (l+1 == Total) is not a candidate: size_truncated is true
		// only when someone was dropped. The flag encodes one byte shorter than its absence ("true" against
		// "false"), so at the boundary, an untruncated encoding exactly one byte over the cap, the whole
		// member with the flag would fit, which is the outcome this rule excludes.
		if l+1 < res.Total && res.NextBytes <= capBytes {
			return res, fmt.Errorf("the prefix of %d identities encodes to %d bytes, still under the cap %d: %d is not the longest prefix", l+1, res.NextBytes, capBytes, l)
		}
	}
	return res, nil
}

// ---- EXPLAIN summary ------------------------------------------------------------------------------

type hevPlanInfo struct {
	PlanningMS, ExecMS              float64
	SharedHit, SharedRead           int64
	TempRead, TempWritten           int64
	WorkersPlanned, WorkersLaunched int
	SortMethods                     []string
	ExternalSort                    bool
	Nodes                           map[string]int
	Indexes, SeqScans               []string
	RootRows                        float64
}

func hevJNum(n map[string]any, k string) float64 { v, _ := n[k].(float64); return v }

func hevJStr(n map[string]any, k string) string { v, _ := n[k].(string); return v }

// hevParsePlan summarises an EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) document: times, the root's
// cumulative buffer counters, Gather workers, sort methods (an "external" method flags a disk sort),
// node type counts and the indexes and relations scanned.
func hevParsePlan(raw string) (hevPlanInfo, error) {
	info := hevPlanInfo{Nodes: map[string]int{}}
	var docs []map[string]any
	if err := json.Unmarshal([]byte(raw), &docs); err != nil || len(docs) == 0 {
		return info, fmt.Errorf("explain output is not a non-empty json array: %v", err)
	}
	root, ok := docs[0]["Plan"].(map[string]any)
	if !ok {
		return info, errors.New("explain output has no Plan object")
	}
	info.PlanningMS, info.ExecMS = hevJNum(docs[0], "Planning Time"), hevJNum(docs[0], "Execution Time")
	info.SharedHit, info.SharedRead = int64(hevJNum(root, "Shared Hit Blocks")), int64(hevJNum(root, "Shared Read Blocks"))
	info.TempRead, info.TempWritten = int64(hevJNum(root, "Temp Read Blocks")), int64(hevJNum(root, "Temp Written Blocks"))
	info.RootRows = hevJNum(root, "Actual Rows")
	seenIdx, seenRel := map[string]bool{}, map[string]bool{}
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		info.Nodes[hevJStr(n, "Node Type")]++
		info.WorkersPlanned += int(hevJNum(n, "Workers Planned"))
		info.WorkersLaunched += int(hevJNum(n, "Workers Launched"))
		if m := hevJStr(n, "Sort Method"); m != "" {
			info.SortMethods = append(info.SortMethods, m)
			if strings.Contains(strings.ToLower(m), "external") {
				info.ExternalSort = true
			}
		}
		if name := hevJStr(n, "Index Name"); name != "" && !seenIdx[name] {
			seenIdx[name] = true
			info.Indexes = append(info.Indexes, name)
		}
		if hevJStr(n, "Node Type") == "Seq Scan" || strings.HasSuffix(hevJStr(n, "Node Type"), "Seq Scan") {
			if rel := hevJStr(n, "Relation Name"); rel != "" && !seenRel[rel] {
				seenRel[rel] = true
				info.SeqScans = append(info.SeqScans, rel)
			}
		}
		kids, _ := n["Plans"].([]any)
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				walk(m)
			}
		}
	}
	walk(root)
	return info, nil
}

func (p hevPlanInfo) String() string {
	var nodes []string
	for k, v := range p.Nodes {
		nodes = append(nodes, fmt.Sprintf("%s:%d", k, v))
	}
	sort.Strings(nodes)
	return fmt.Sprintf("planning_ms=%.1f exec_ms=%.1f root_rows=%.0f shared_hit=%d shared_read=%d temp_read=%d temp_written=%d workers=%d/%d sorts=[%s] external_sort=%v nodes=[%s] indexes=[%s] seq_scans=[%s]",
		p.PlanningMS, p.ExecMS, p.RootRows, p.SharedHit, p.SharedRead, p.TempRead, p.TempWritten, p.WorkersLaunched, p.WorkersPlanned,
		strings.Join(p.SortMethods, ","), p.ExternalSort, strings.Join(nodes, " "), strings.Join(p.Indexes, ","), strings.Join(p.SeqScans, ","))
}

// ---- statistics and verdicts ------------------------------------------------------------------------

// hevRank is the nearest-rank percentile (q in (0,1]) of an ascending slice.
func hevRank(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[max(int(math.Ceil(q*float64(len(sorted))))-1, 0)]
}

type hevStats struct {
	N                int
	Median, P95, Max time.Duration
}

// hevStatsOf reports n, the nearest-rank median (the lower middle for an even n), the nearest-rank
// 95th percentile and the maximum.
func hevStatsOf(d []time.Duration) hevStats {
	s := slices.Clone(d)
	slices.Sort(s)
	if len(s) == 0 {
		return hevStats{}
	}
	return hevStats{N: len(s), Median: hevRank(s, 0.5), P95: hevRank(s, 0.95), Max: s[len(s)-1]}
}

func hevMs(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// hevSmokeReasons lists why a run cannot be a PRD pass (empty = a full run).
func hevSmokeReasons(scale float64, runs int, claudeRows, codexRows int64, strictSeed bool) []string {
	var why []string
	if scale != 1 {
		why = append(why, fmt.Sprintf("UZI_HEADROOM_EVIDENCE_SCALE=%g, not 1", scale))
	}
	if runs < hevMinRuns {
		why = append(why, fmt.Sprintf("UZI_EVIDENCE_RUNS=%d, fewer than %d", runs, hevMinRuns))
	}
	if claudeRows != hevFullRowsPerProvider || codexRows != hevFullRowsPerProvider {
		why = append(why, fmt.Sprintf("the tables hold %d Claude and %d Codex rows, not the planned %d each", claudeRows, codexRows, hevFullRowsPerProvider))
	}
	if !strictSeed {
		why = append(why, "the store evidence seed or the #4893 worker slot seed is smaller than the full seed")
	}
	return why
}

// hevVerdict is the verdict of one case: FAIL when its workload check failed, TIMEOUT (a smoke run)
// or MISS (a full run) when a run hit the snapshot deadline, SMOKE for a run that is not a full one,
// MISS over the p95 bound, else PASS. A timed-out case never reads PASS or SMOKE.
func hevVerdict(p95 time.Duration, smoke, workloadOK, timedOut bool) string {
	switch {
	case !workloadOK:
		return "FAIL"
	case timedOut && smoke:
		return "TIMEOUT"
	case timedOut:
		return "MISS"
	case smoke:
		return "SMOKE"
	case p95 > hevP95Limit:
		return "MISS"
	}
	return "PASS"
}

// The workload states of a case. A case that hit the deadline completed no full workload check, so it
// is hevWorkloadNotChecked, never hevWorkloadOK.
const (
	hevWorkloadOK         = "OK"
	hevWorkloadFail       = "FAIL"
	hevWorkloadNotChecked = "not_checked"
)

// hevCaseResult is the outcome of one measured case.
type hevCaseResult struct {
	Name     string
	Verdict  string
	P95      time.Duration
	Workload string // hevWorkloadOK, hevWorkloadFail or hevWorkloadNotChecked
	Timeouts int
	Stats    hevStats
}

// hevCaseOutcome classifies one case from its completed timed totals, whether a workload check failed
// and whether a run (warm-up included) hit the snapshot deadline.
func hevCaseOutcome(name string, totals []time.Duration, smoke, workloadFailed, timedOut bool) hevCaseResult {
	res := hevCaseResult{Name: name, Workload: hevWorkloadOK, Stats: hevStatsOf(totals)}
	res.P95 = res.Stats.P95
	switch {
	case workloadFailed:
		res.Workload = hevWorkloadFail
	case timedOut:
		res.Workload = hevWorkloadNotChecked
	}
	if timedOut {
		res.Timeouts = 1
	}
	res.Verdict = hevVerdict(res.P95, smoke, !workloadFailed, timedOut)
	return res
}

// hevStatMs renders one statistic in ms, or n/a when no timed run completed, never a misleading 0.
func hevStatMs(n int, d time.Duration) string {
	if n == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f", hevMs(d))
}

// hevCaseLine is the CASE log line of one measured case.
func hevCaseLine(res hevCaseResult, gated bool) string {
	st := res.Stats
	return fmt.Sprintf("CASE %s %s n=%d median_ms=%s p95_ms=%s max_ms=%s (combined estimate: one snapshot of the route's database statements, rows scanned, mapping/encoding/HTTP excluded) limit_p95_ms=%.0f gated=%v timeouts=%d workload=%s",
		res.Verdict, res.Name, st.N, hevStatMs(st.N, st.Median), hevStatMs(st.N, st.P95), hevStatMs(st.N, st.Max), hevMs(hevP95Limit), gated, res.Timeouts, res.Workload)
}

// hevTally is everything the final VERDICT line depends on.
type hevTally struct {
	Cases        int
	Missed       int // gated cases over the bound, or timed out on a full run
	Failed       int // cases whose workload check failed
	Timeouts     int
	NotChecked   int // cases whose workload was not checked (they timed out)
	StoredFailed int // the stored-estimate step errored or failed its workload check
	InfoErrors   int // EXPLAIN and Phase B problems: reported, never gating
	TestFailed   bool
	SmokeWhy     []string // non-empty: not a full run
}

func (r *hevTally) add(res hevCaseResult) {
	r.Cases++
	switch res.Verdict {
	case "MISS":
		r.Missed++
	case "FAIL":
		r.Failed++
	}
	r.Timeouts += res.Timeouts
	if res.Workload == hevWorkloadNotChecked {
		r.NotChecked++
	}
}

// hevFinalVerdict renders the closing VERDICT line. PASS-LIVE (live gates only; stored gate pending) only when the run is a full one and no gated
// step failed, timed out or went unchecked and the test itself has not failed; a SMOKE line never
// claims a pass, and a timeout or an unchecked workload never reads as a pass on either kind of run.
// EXPLAIN and Phase B problems (InfoErrors) are printed but do not change the verdict.
func hevFinalVerdict(r hevTally) string {
	failed := r.Failed + r.StoredFailed
	counts := fmt.Sprintf("cases=%d missed=%d workload_failed=%d timeouts=%d workload_not_checked=%d stored_estimate_failed=%d info_errors=%d test_failed=%v",
		r.Cases, r.Missed, r.Failed, r.Timeouts, r.NotChecked, r.StoredFailed, r.InfoErrors, r.TestFailed)
	smoke := strings.Join(r.SmokeWhy, "; ")
	switch {
	case len(r.SmokeWhy) > 0 && (failed > 0 || r.TestFailed):
		return fmt.Sprintf("VERDICT FAIL %s (a gated check failed on a SMOKE run; no PRD pass claimed: %s)", counts, smoke)
	case len(r.SmokeWhy) > 0:
		return fmt.Sprintf("VERDICT SMOKE %s (no PRD pass claimed: %s)", counts, smoke)
	case r.Missed > 0 || failed > 0 || r.Timeouts > 0 || r.NotChecked > 0 || r.TestFailed:
		return fmt.Sprintf("VERDICT MISS %s (PASS is a full run with every gated combined p95 at most %s, every workload check completed and passed, no timeout and no failed step; the 5 minute stored gate is computed by the lead from the STORED-ESTIMATE lines)", counts, hevP95Limit)
	}
	return fmt.Sprintf("VERDICT PASS-LIVE %s representativeness=PASS calendar=PASS stored_gate=pending (every gated combined p95 at most %s; this is not a full go/no-go pass: the 5 minute stored gate is not evaluated here and is computed by the lead from the STORED-ESTIMATE lines)", counts, hevP95Limit)
}

// ---- tests ---------------------------------------------------------------------------------------

// hevTestCal is a calendar of two buckets, [now-60m, now-30m) and [now-30m, now), with now on the grid.
func hevTestCal(t *testing.T) hevCal {
	t.Helper()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	b := analytics.Bounds{
		Now: now, From: now.Add(-60 * time.Minute),
		BucketStarts: []time.Time{now.Add(-60 * time.Minute), now.Add(-30 * time.Minute)},
		BucketEnds:   []time.Time{now.Add(-30 * time.Minute), now},
	}
	return newHevCal(b, analytics.Window7d)
}

func hevTestIdent(provider string, n, points int) hevIdent {
	m := hevMeta(provider, n)
	m.User = uuid.NewSHA1(hevNS, []byte(fmt.Sprintf("test-user:%d", n)))
	m.Email = fmt.Sprintf("hev-test-%d@e2e", n)
	m.Points = points
	return m
}

// TestHevClaudeExpectationHandComputed checks the expectation model against figures worked out by
// hand from the formulas for identity n=0, twelve samples k=1..12 (five-minute steps back from the
// clock): the six oldest (k=7..12) fall in the first bucket, the six newest in the second.
//
//	five  = (k/6 + k%7) % 101, never null here: k=1..12 -> 1 2 3 4 5 7 1 2 3 4 5 7
//	seven = (k/12 + k%5) % 101:                k=1..12 -> 1 2 3 4 0 1 2 3 4 0 1 3
func TestHevClaudeExpectationHandComputed(t *testing.T) {
	cal := hevTestCal(t)
	id := hevTestIdent("claude", 0, 12)
	exp := hevExpectClaude([]hevIdent{id}, cal)
	if len(exp.Idents) != 1 || exp.InWindow != 1 {
		t.Fatalf("identities = %d in window %d, want 1", len(exp.Idents), exp.InWindow)
	}
	w := exp.Idents[0]
	// bucket 1 = k 7..12: five 1 2 3 4 5 7 (max 7, 6 non-null); seven 2 3 4 0 1 3 (max 4)
	// bucket 2 = k 1..6:  five 1 2 3 4 5 7 (max 7, 6 non-null); seven 1 2 3 4 0 1 (max 4)
	for _, d := range []string{
		hevSliceDiff("ords", w.Ords, []int32{1, 2}), hevSliceDiff("samples", w.Samples, []int64{6, 6}),
		hevSliceDiff("five_n", w.FiveN, []int64{6, 6}), hevSliceDiff("five_max", w.FiveMax, []int32{7, 7}),
		hevSliceDiff("seven_n", w.SevenN, []int64{6, 6}), hevSliceDiff("seven_max", w.SevenMax, []int32{4, 4}),
	} {
		if d != "" {
			t.Error(d)
		}
	}
	wantFirst := cal.B.Now.Add(-60 * time.Minute)
	if !w.First.Equal(wantFirst) || exp.Scope.History == nil || !exp.Scope.History.Equal(wantFirst) {
		t.Errorf("first sample %v history %v, want %v", w.First, exp.Scope.History, wantFirst)
	}
	if exp.Scope.Outside != 0 || exp.Scope.Truncated {
		t.Errorf("scope %+v, want outside 0 and not truncated", exp.Scope)
	}
}

// TestHevClaudeNullFiveHourHandComputed: identity n=2 has five_hour null where (2+3k)%20 == 0, that is
// k=6, so the newest bucket (k=1..6) reports five readings, 23..27 (max 27); the oldest (k=7..12) has all
// six, 23 24 25 26 27 29 (max 29). seven = (14 + k/12 + k%5) % 101 gives 18 as the maximum of both.
// The identity has 14 samples: k=13 and 14 lie before From and are not read, but the first sample is k=14.
func TestHevClaudeNullFiveHourHandComputed(t *testing.T) {
	cal := hevTestCal(t)
	exp := hevExpectClaude([]hevIdent{hevTestIdent("claude", 2, 14)}, cal)
	w := exp.Idents[0]
	for _, d := range []string{
		hevSliceDiff("samples", w.Samples, []int64{6, 6}),
		hevSliceDiff("five_n", w.FiveN, []int64{6, 5}), hevSliceDiff("five_max", w.FiveMax, []int32{29, 27}),
		hevSliceDiff("seven_n", w.SevenN, []int64{6, 6}), hevSliceDiff("seven_max", w.SevenMax, []int32{18, 18}),
	} {
		if d != "" {
			t.Error(d)
		}
	}
	// History start is the identity's oldest sample, before the calendar; no outside count for a day window.
	if want := cal.B.Now.Add(-14 * hevStep); exp.Scope.History == nil || !exp.Scope.History.Equal(want) || exp.Scope.Outside != 0 {
		t.Errorf("scope %+v, want history %v outside 0", exp.Scope, want)
	}
}

// TestHevOutsideCalendarWindowAll: with an all-window calendar the samples before From are counted as
// outside the calendar; a day window counts none.
func TestHevOutsideCalendarWindowAll(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	from := now.Add(-30 * time.Minute) // k=1..6 are inside
	b := analytics.Bounds{Now: now, From: from, BucketStarts: []time.Time{from}, BucketEnds: []time.Time{now}}
	id := hevTestIdent("claude", 0, 10)
	if exp := hevExpectClaude([]hevIdent{id}, newHevCal(b, analytics.WindowAll)); exp.Scope.Outside != 4 || len(exp.Idents) != 1 || exp.Idents[0].Samples[0] != 6 {
		t.Errorf("window=all: outside %d samples %v, want 4 outside and 6 read", exp.Scope.Outside, exp.Idents[0].Samples)
	}
	if exp := hevExpectClaude([]hevIdent{id}, newHevCal(b, analytics.Window7d)); exp.Scope.Outside != 0 {
		t.Errorf("a day window counts %d outside samples, want 0", exp.Scope.Outside)
	}
}

// TestHevCodexExpectationHandComputed checks the Codex model against hand figures for identity n=0,
// twelve samples. Window wi value p = (k/6 + wi*17 + k%7) % 101, null where (7k + 11*wi) % 20 == 0:
// wi=1 at k=7, wi=3 at k=1. rd where (3k + wi) % 10 == 0: wi=0 k=10, wi=1 k=3, wi=2 k=6, wi=3 k=9.
// Bucket 1 holds k=7..12, bucket 2 holds k=1..6; all four windows have 12 samples, so the rank is
// the key order codex/primary, codex/secondary, feature/primary, feature/secondary.
func TestHevCodexExpectationHandComputed(t *testing.T) {
	cal := hevTestCal(t)
	exp := hevExpectCodex([]hevIdent{hevTestIdent("codex", 0, 12)}, cal)
	if len(exp.Idents) != 1 {
		t.Fatalf("identities = %d, want 1", len(exp.Idents))
	}
	w := exp.Idents[0]
	if w.WindowTotal != 4 || len(w.Windows) != 4 {
		t.Fatalf("windows = %d total %d, want 4", len(w.Windows), w.WindowTotal)
	}
	type want struct {
		wid, slot string
		wsec      int64
		reported  []int64
		maxUsed   []float64
		approx    []bool
	}
	wants := []want{
		{"codex", "primary", 18000, []int64{6, 6}, []float64{7, 7}, []bool{true, false}},
		{"codex", "secondary", 604800, []int64{5, 6}, []float64{24, 24}, []bool{false, true}}, // k=7 null in bucket 1
		{hevFeatureID, "primary", 18000, []int64{6, 6}, []float64{41, 41}, []bool{false, true}},
		{hevFeatureID, "secondary", 604800, []int64{6, 5}, []float64{58, 58}, []bool{true, false}}, // k=1 null in bucket 2
	}
	for i, wnt := range wants {
		g := w.Windows[i]
		if g.WID != wnt.wid || g.Slot != wnt.slot || g.W == nil || *g.W != wnt.wsec || g.Rank != int64(i+1) || g.Total != 12 {
			t.Errorf("window %d = %+v, want %s/%s/%d rank %d total 12", i, g, wnt.wid, wnt.slot, wnt.wsec, i+1)
		}
		for _, d := range []string{
			hevSliceDiff("ords", g.Ords, []int32{1, 2}), hevSliceDiff("samples", g.Samples, []int64{6, 6}),
			hevSliceDiff("reported", g.Reported, wnt.reported), hevSliceDiff("max_used", g.MaxUsed, wnt.maxUsed),
			hevSliceDiff("approx", g.Approx, wnt.approx),
		} {
			if d != "" {
				t.Errorf("window %d: %s", i, d)
			}
		}
	}
}

// TestHevCodexNullLengthKey: identity n=1 (the special one) carries a null window length on window 3 at
// k = 50, 100, ...; with 120 samples that is two samples, giving a fifth key that ranks last.
func TestHevCodexNullLengthKey(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	b := analytics.Bounds{Now: now, From: now.Add(-10 * time.Hour), BucketStarts: []time.Time{now.Add(-10 * time.Hour)}, BucketEnds: []time.Time{now}}
	cal := newHevCal(b, analytics.Window7d)
	exp := hevExpectCodex([]hevIdent{hevTestIdent("codex", hevSpecialCodex, 120)}, cal)
	w := exp.Idents[0]
	if w.WindowTotal != 5 || len(w.Windows) != 5 {
		t.Fatalf("windows = %d total %d, want 5", len(w.Windows), w.WindowTotal)
	}
	last := w.Windows[4]
	if last.WID != hevFeatureID || last.Slot != "secondary" || last.W != nil || last.Total != 2 || last.Rank != 5 {
		t.Errorf("last window = %+v, want the feature/secondary/null-length key with total 2 and rank 5", last)
	}
	if got := w.Windows[3]; got.W == nil || *got.W != 604800 || got.Total != 118 {
		t.Errorf("fourth window = %+v, want the 604800 s key with 118 samples", got)
	}
}

func TestHevIdentityCapAndOrder(t *testing.T) {
	cal := hevTestCal(t)
	var ids []hevIdent
	for n := range 203 {
		ids = append(ids, hevTestIdent("claude", n, 12))
	}
	exp := hevExpectClaude(ids, cal)
	if len(exp.Idents) != hevIdentityCap || exp.InWindow != 203 || !exp.Scope.Truncated {
		t.Fatalf("kept %d of %d truncated=%v, want 200 of 203 truncated", len(exp.Idents), exp.InWindow, exp.Scope.Truncated)
	}
	for i := 1; i < len(exp.Idents); i++ {
		a, b := exp.Idents[i-1], exp.Idents[i]
		if c := bytes.Compare(a.User[:], b.User[:]); c > 0 || (c == 0 && bytes.Compare(a.ID[:], b.ID[:]) >= 0) {
			t.Fatalf("identities %d and %d are out of (user_id, identity) order", i-1, i)
		}
	}
	// An identity with no sample in [from, now) is not listed, but still sets history_start.
	narrow := hevTestCal(t)
	narrow.B.From = narrow.B.Now.Add(-4 * time.Minute) // the newest sample, k=1, is 5 minutes back
	e := hevExpectClaude([]hevIdent{hevTestIdent("claude", 300, 12)}, newHevCal(narrow.B, analytics.Window7d))
	if e.InWindow != 0 || len(e.Idents) != 0 || e.Scope.Truncated || e.Scope.History == nil {
		t.Errorf("an identity with no sample in the window: %+v", e)
	}
}

func hevClaudeRows(exp hevClaudeExpect, owner bool) []store.AnalyticsOwnerAnthropicHeadroomRow {
	ts := func(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }
	var hist pgtype.Timestamptz
	if exp.Scope.History != nil {
		hist = ts(*exp.Scope.History)
	}
	if len(exp.Idents) == 0 {
		return []store.AnalyticsOwnerAnthropicHeadroomRow{{HistoryStart: hist, OutsideCalendarSamples: exp.Scope.Outside, Truncated: exp.Scope.Truncated}}
	}
	var rows []store.AnalyticsOwnerAnthropicHeadroomRow
	for _, w := range exp.Idents {
		r := store.AnalyticsOwnerAnthropicHeadroomRow{
			UserID: pgtype.UUID{Bytes: w.User, Valid: true}, UserSecretID: pgtype.UUID{Bytes: w.ID, Valid: true},
			Deleted: w.Deleted, Disabled: w.Disabled, FirstSample: ts(w.First),
			Ords: slices.Clone(w.Ords), Samples: slices.Clone(w.Samples), FiveN: slices.Clone(w.FiveN),
			FiveMax: slices.Clone(w.FiveMax), SevenN: slices.Clone(w.SevenN), SevenMax: slices.Clone(w.SevenMax),
			HistoryStart: hist, OutsideCalendarSamples: exp.Scope.Outside, Truncated: exp.Scope.Truncated,
		}
		if w.Label != nil {
			r.Label = pgtype.Text{String: *w.Label, Valid: true}
		}
		if !owner {
			r.Email = w.Email
		}
		rows = append(rows, r)
	}
	return rows
}

func hevCodexRows(exp hevCodexExpect, owner bool) []store.AnalyticsOwnerCodexHeadroomRow {
	ts := func(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }
	var hist pgtype.Timestamptz
	if exp.Scope.History != nil {
		hist = ts(*exp.Scope.History)
	}
	if len(exp.Idents) == 0 {
		return []store.AnalyticsOwnerCodexHeadroomRow{{HistoryStart: hist, OutsideCalendarSamples: exp.Scope.Outside, Truncated: exp.Scope.Truncated}}
	}
	var rows []store.AnalyticsOwnerCodexHeadroomRow
	for _, w := range exp.Idents {
		base := store.AnalyticsOwnerCodexHeadroomRow{
			UserID: pgtype.UUID{Bytes: w.User, Valid: true}, ProviderAccountID: pgtype.UUID{Bytes: w.ID, Valid: true},
			Deleted: w.Deleted, Aliases: slices.Clone(w.Aliases), AliasDisabled: slices.Clone(w.AliasDisabled), FirstSample: ts(w.First),
			HistoryStart: hist, OutsideCalendarSamples: exp.Scope.Outside, Truncated: exp.Scope.Truncated,
		}
		if base.Aliases == nil {
			base.Aliases = []string{}
		}
		if !owner {
			base.Email = w.Email
		}
		if len(w.Windows) == 0 {
			rows = append(rows, base)
			continue
		}
		for _, ww := range w.Windows {
			r := base
			r.WindowID = pgtype.Text{String: ww.WID, Valid: true}
			r.WindowSlot = pgtype.Text{String: ww.Slot, Valid: true}
			if ww.W != nil {
				r.WindowSeconds = pgtype.Int8{Int64: *ww.W, Valid: true}
			}
			r.WindowRank = pgtype.Int8{Int64: ww.Rank, Valid: true}
			r.WindowTotal = pgtype.Int8{Int64: w.WindowTotal, Valid: true}
			r.Ords, r.Samples, r.Reported = slices.Clone(ww.Ords), slices.Clone(ww.Samples), slices.Clone(ww.Reported)
			r.MaxUsed, r.Approx = slices.Clone(ww.MaxUsed), slices.Clone(ww.Approx)
			rows = append(rows, r)
		}
	}
	return rows
}

// TestHevWorkloadCheckClaude: a matching row set passes; each fabricated "the samples were counted but the
// aggregation was skipped" shape, and each other drift, fails.
func TestHevWorkloadCheckClaude(t *testing.T) {
	cal := hevTestCal(t)
	var ids []hevIdent
	for n := range 3 {
		ids = append(ids, hevTestIdent("claude", n, 12))
	}
	exp := hevExpectClaude(ids, cal)
	good := hevClaudeRows(exp, false)
	if err := hevCheckClaude(exp, good, false); err != nil {
		t.Fatalf("matching rows rejected: %v", err)
	}
	if err := hevCheckClaude(exp, hevClaudeRows(exp, true)[:0], true); err == nil {
		t.Error("no rows accepted for three identities")
	}
	ownerRows := hevClaudeRows(exp, true)
	if err := hevCheckClaude(exp, ownerRows, true); err != nil {
		t.Fatalf("matching owner rows rejected: %v", err)
	}
	mut := func(name string, f func(rows []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow) {
		t.Helper()
		rows := f(hevClaudeRows(exp, false))
		if err := hevCheckClaude(exp, rows, false); err == nil {
			t.Errorf("%s: a mismatching row set passed the workload check", name)
		} else {
			t.Logf("%s: rejected: %v", name, err)
		}
	}
	mut("aggregation skipped: samples counted, every other array empty", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		for i := range r {
			r[i].FiveN, r[i].FiveMax, r[i].SevenN, r[i].SevenMax = []int64{}, []int32{}, []int64{}, []int32{}
		}
		return r
	})
	mut("aggregation skipped: zero maxima and counts", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		for i := range r {
			r[i].FiveN, r[i].FiveMax = []int64{0, 0}, []int32{0, 0}
			r[i].SevenN, r[i].SevenMax = []int64{0, 0}, []int32{0, 0}
		}
		return r
	})
	mut("empty arrays on every row", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		for i := range r {
			r[i].Ords, r[i].Samples, r[i].FiveN, r[i].FiveMax, r[i].SevenN, r[i].SevenMax = []int32{}, []int64{}, []int64{}, []int32{}, []int64{}, []int32{}
		}
		return r
	})
	mut("a bucket's sample count off by one", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		r[1].Samples[0]++
		return r
	})
	mut("an identity missing", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		return r[:2]
	})
	mut("identity order swapped", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		r[0], r[1] = r[1], r[0]
		return r
	})
	mut("history_start wrong", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		r[2].HistoryStart = pgtype.Timestamptz{}
		return r
	})
	mut("outside_calendar_samples wrong", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		r[0].OutsideCalendarSamples = 5
		return r
	})
	mut("truncated flag wrong", func(r []store.AnalyticsOwnerAnthropicHeadroomRow) []store.AnalyticsOwnerAnthropicHeadroomRow {
		r[0].Truncated = true
		return r
	})
	// No identity at all: one scope-only row.
	empty := hevExpectClaude(nil, cal)
	if err := hevCheckClaude(empty, hevClaudeRows(empty, false), false); err != nil {
		t.Errorf("scope-only row rejected: %v", err)
	}
	if err := hevCheckClaude(empty, nil, false); err == nil {
		t.Error("no rows accepted for an empty scope")
	}
}

func TestHevWorkloadCheckCodex(t *testing.T) {
	// One 10-hour bucket (120 samples) so the special identity carries its null-length key.
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	cal := newHevCal(analytics.Bounds{Now: now, From: now.Add(-10 * time.Hour),
		BucketStarts: []time.Time{now.Add(-10 * time.Hour)}, BucketEnds: []time.Time{now}}, analytics.Window7d)
	ids := []hevIdent{hevTestIdent("codex", 0, 120), hevTestIdent("codex", hevSpecialCodex, 120), hevTestIdent("codex", 2, 120)}
	exp := hevExpectCodex(ids, cal)
	if err := hevCheckCodex(exp, hevCodexRows(exp, false), false); err != nil {
		t.Fatalf("matching rows rejected: %v", err)
	}
	if err := hevCheckCodex(exp, hevCodexRows(exp, true), true); err != nil {
		t.Fatalf("matching owner rows rejected: %v", err)
	}
	mut := func(name string, f func(rows []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow) {
		t.Helper()
		rows := f(hevCodexRows(exp, false))
		if err := hevCheckCodex(exp, rows, false); err == nil {
			t.Errorf("%s: a mismatching row set passed the workload check", name)
		} else {
			t.Logf("%s: rejected: %v", name, err)
		}
	}
	mut("window expansion skipped: every identity is one windowless row", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		var out []store.AnalyticsOwnerCodexHeadroomRow
		seen := map[pgtype.UUID]bool{}
		for _, x := range r {
			if seen[x.ProviderAccountID] {
				continue
			}
			seen[x.ProviderAccountID] = true
			x.WindowID, x.WindowSlot, x.WindowSeconds, x.WindowRank, x.WindowTotal = pgtype.Text{}, pgtype.Text{}, pgtype.Int8{}, pgtype.Int8{}, pgtype.Int8{}
			x.Ords, x.Samples, x.Reported, x.MaxUsed, x.Approx = []int32{}, []int64{}, []int64{}, []float64{}, []bool{}
			out = append(out, x)
		}
		return out
	})
	mut("aggregation skipped: windows present, arrays empty", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		for i := range r {
			r[i].Ords, r[i].Samples, r[i].Reported, r[i].MaxUsed, r[i].Approx = []int32{}, []int64{}, []int64{}, []float64{}, []bool{}
		}
		return r
	})
	mut("aggregation skipped: samples counted, reported and max zero", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		for i := range r {
			r[i].Reported = make([]int64, len(r[i].Samples))
			r[i].MaxUsed = make([]float64, len(r[i].Samples))
			r[i].Approx = make([]bool, len(r[i].Samples))
		}
		return r
	})
	mut("a window missing", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow { return r[1:] })
	mut("window_total wrong", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		r[0].WindowTotal = pgtype.Int8{Int64: 9, Valid: true}
		return r
	})
	mut("window rank wrong", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		r[1].WindowRank = pgtype.Int8{Int64: 7, Valid: true}
		return r
	})
	mut("the null-length key reported as 604800", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		for i := range r {
			if r[i].WindowSeconds.Valid {
				continue
			}
			r[i].WindowSeconds = pgtype.Int8{Int64: 604800, Valid: true}
		}
		return r
	})
	mut("approximate reset flag lost", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		for i := range r {
			r[i].Approx = make([]bool, len(r[i].Approx))
		}
		return r
	})
	mut("alias lost", func(r []store.AnalyticsOwnerCodexHeadroomRow) []store.AnalyticsOwnerCodexHeadroomRow {
		r[0].Aliases = []string{}
		return r
	})
}

func hevTestProto(t *testing.T, nClaude, nCodex int) (hevProtoHeadroom, hevCal) {
	t.Helper()
	cal := hevTestCal(t)
	var cl, cx []hevIdent
	for n := range nClaude {
		cl = append(cl, hevTestIdent("claude", n, 12))
	}
	for n := range nCodex {
		cx = append(cx, hevTestIdent("codex", n, 12))
	}
	return hevBuildProto(hevExpectClaude(cl, cal), hevExpectCodex(cx, cal), cal, true, "all"), cal
}

// TestHevSeedStrict: only the full store seed with exactly the full #4893 slot seed is strict; an empty
// or a partial slot seed (or too few runs) is not, so a scale-1 run on it fails preflight.
func TestHevSeedStrict(t *testing.T) {
	for _, c := range []struct {
		name        string
		runs, slots int64
		want        bool
	}{
		{"full", hevSeedMinRuns, hevSlotSeedRows, true},
		{"more runs", hevSeedMinRuns + 1, hevSlotSeedRows, true},
		{"no slots", hevSeedMinRuns, 0, false},
		{"one slot row", hevSeedMinRuns, 1, false},
		{"partial slots", hevSeedMinRuns, hevSlotSeedRows - 1, false},
		{"extra slots", hevSeedMinRuns, hevSlotSeedRows + 1, false},
		{"few runs", hevSeedMinRuns - 1, hevSlotSeedRows, false},
	} {
		if got := hevSeedStrict(c.runs, c.slots); got != c.want {
			t.Errorf("%s: hevSeedStrict(%d, %d) = %v, want %v", c.name, c.runs, c.slots, got, c.want)
		}
	}
}

func TestHevCapProtoFitsWhole(t *testing.T) {
	h, _ := hevTestProto(t, 2, 2)
	res, err := hevCapProto(h, hevCapBytes)
	if err != nil {
		t.Fatal(err)
	}
	if res.SizeTruncated || res.Kept != 4 || res.KeptBytes != res.FullBytes || res.NextBytes != 0 {
		t.Errorf("result %+v, want everything kept untruncated", res)
	}
}

func TestHevCapProtoEvictsCodexFirstThenClaude(t *testing.T) {
	h, _ := hevTestProto(t, 6, 6)
	full, err := hevEncLen(hevProtoPrefix(h, 12, false))
	if err != nil {
		t.Fatal(err)
	}
	// A cap that holds all the Claude identities and a little of Codex: Codex goes first.
	claudeOnly, _ := hevEncLen(hevProtoPrefix(h, 6, true))
	res, err := hevCapProto(h, claudeOnly+1)
	if err != nil {
		t.Fatal(err)
	}
	if !res.SizeTruncated || res.KeptClaude != 6 || res.KeptCodex != 0 || res.FullBytes != full {
		t.Errorf("result %+v, want 6 Claude and no Codex retained", res)
	}
	// A cap below the Claude block: Claude identities are evicted from the end, the longest fitting prefix stays.
	four, _ := hevEncLen(hevProtoPrefix(h, 4, true))
	five, _ := hevEncLen(hevProtoPrefix(h, 5, true))
	res, err = hevCapProto(h, five-1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kept != 4 || res.KeptBytes != four || res.KeptCodex != 0 || res.NextBytes != five || res.KeptBytes > five-1 {
		t.Errorf("result %+v, want 4 Claude identities at %d bytes and the next prefix at %d", res, four, five)
	}
}

// TestHevCapProtoOneByteOver: the untruncated encoding is exactly one byte over the cap; the member is
// truncated, so at least one identity must have been dropped (never size_truncated with all kept).
func TestHevCapProtoOneByteOver(t *testing.T) {
	h, _ := hevTestProto(t, 2, 2)
	full, err := hevEncLen(hevProtoPrefix(h, 4, false))
	if err != nil {
		t.Fatal(err)
	}
	res, err := hevCapProto(h, full-1)
	if err != nil {
		t.Fatal(err)
	}
	if res.FullBytes != full || !res.SizeTruncated {
		t.Fatalf("result %+v, want the full encoding %d bytes and size_truncated", res, full)
	}
	if res.Kept >= res.Total {
		t.Errorf("kept %d of %d identities, want at least one dropped", res.Kept, res.Total)
	}
	if res.KeptBytes > full-1 {
		t.Errorf("kept encoding %d bytes, over the cap %d", res.KeptBytes, full-1)
	}
}

// TestHevCapProtoEnvelopeBeyondEstimate: the summed identity lengths are only an upper bound; with
// the envelope the prefix must be shorter, and the loop must find that.
func TestHevCapProtoEnvelopeBeyondEstimate(t *testing.T) {
	h, _ := hevTestProto(t, 5, 0)
	// Sum of identity lengths + separators for four identities fits capBytes exactly; the envelope does not.
	var sum int
	for _, id := range h.Anthropic.Identities[:4] {
		b, err := json.Marshal(id)
		if err != nil {
			t.Fatal(err)
		}
		sum += len(b) + 1
	}
	res, err := hevCapProto(h, sum)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kept != 3 || res.KeptBytes > sum {
		t.Errorf("kept %d identities at %d bytes under a cap of %d, want 3 (the estimate says 4 but the envelope pushes it over)", res.Kept, res.KeptBytes, sum)
	}
}

func TestHevPlanParse(t *testing.T) {
	raw := `[{"Plan": {"Node Type": "Sort", "Actual Rows": 12, "Shared Hit Blocks": 100, "Shared Read Blocks": 7,
	  "Temp Read Blocks": 20, "Temp Written Blocks": 30, "Sort Method": "external merge",
	  "Plans": [{"Node Type": "Gather", "Workers Planned": 2, "Workers Launched": 1,
	    "Plans": [{"Node Type": "Index Only Scan", "Index Name": "codex_usage_samples_pkey", "Relation Name": "codex_usage_samples"},
	              {"Node Type": "Parallel Seq Scan", "Relation Name": "users"}]}]},
	  "Planning Time": 1.5, "Execution Time": 321.25}]`
	p, err := hevParsePlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !p.ExternalSort || p.TempRead != 20 || p.TempWritten != 30 || p.SharedHit != 100 || p.SharedRead != 7 || p.ExecMS != 321.25 ||
		p.WorkersLaunched != 1 || p.WorkersPlanned != 2 || p.RootRows != 12 {
		t.Errorf("plan = %+v", p)
	}
	if !slices.Equal(p.Indexes, []string{"codex_usage_samples_pkey"}) || !slices.Equal(p.SeqScans, []string{"users"}) || p.Nodes["Gather"] != 1 {
		t.Errorf("indexes %v seq scans %v nodes %v", p.Indexes, p.SeqScans, p.Nodes)
	}
	if s := p.String(); !strings.Contains(s, "external_sort=true") || !strings.Contains(s, "temp_written=30") {
		t.Errorf("summary %q lacks the external sort or the temp counters", s)
	}
	if _, err := hevParsePlan(`[]`); err == nil {
		t.Error("an empty explain document parsed")
	}
}

func TestHevStatsAndVerdict(t *testing.T) {
	var d []time.Duration
	for i := 1; i <= 20; i++ {
		d = append(d, time.Duration(i)*time.Second)
	}
	s := hevStatsOf(d)
	if s.N != 20 || s.Median != 10*time.Second || s.P95 != 19*time.Second || s.Max != 20*time.Second {
		t.Errorf("stats %+v, want n=20 median 10s (lower middle) p95 19s (nearest rank) max 20s", s)
	}
	if got := hevStatsOf([]time.Duration{3 * time.Second}); got.P95 != 3*time.Second || got.Median != 3*time.Second {
		t.Errorf("one sample: %+v", got)
	}
	for _, c := range []struct {
		p95    time.Duration
		smoke  bool
		wl     bool
		expect string
	}{
		{3 * time.Second, false, true, "PASS"}, {4 * time.Second, false, true, "PASS"}, {4*time.Second + 1, false, true, "MISS"},
		{time.Second, true, true, "SMOKE"}, {9 * time.Second, true, true, "SMOKE"}, {time.Second, false, false, "FAIL"}, {time.Second, true, false, "FAIL"},
	} {
		if got := hevVerdict(c.p95, c.smoke, c.wl, false); got != c.expect {
			t.Errorf("verdict(%v, smoke=%v, workload=%v) = %s, want %s", c.p95, c.smoke, c.wl, got, c.expect)
		}
	}
	if got := hevVerdict(time.Second, false, true, true); got != "MISS" {
		t.Errorf("a timed-out full case = %s, want MISS", got)
	}
	if got := hevVerdict(0, true, true, true); got != "TIMEOUT" {
		t.Errorf("a timed-out smoke case = %s, want TIMEOUT", got)
	}
	if why := hevSmokeReasons(1, 20, hevFullRowsPerProvider, hevFullRowsPerProvider, true); len(why) != 0 {
		t.Errorf("a full run has smoke reasons %v", why)
	}
	for name, why := range map[string][]string{
		"scale":  hevSmokeReasons(0.1, 20, hevFullRowsPerProvider, hevFullRowsPerProvider, true),
		"runs":   hevSmokeReasons(1, 19, hevFullRowsPerProvider, hevFullRowsPerProvider, true),
		"rows":   hevSmokeReasons(1, 20, hevFullRowsPerProvider-1, hevFullRowsPerProvider, true),
		"strict": hevSmokeReasons(1, 20, hevFullRowsPerProvider, hevFullRowsPerProvider, false),
	} {
		if len(why) != 1 {
			t.Errorf("%s: smoke reasons %v, want exactly one", name, why)
		}
	}
}

func TestHevTimedOutCaseRendersNotChecked(t *testing.T) {
	for _, smoke := range []bool{false, true} {
		res := hevCaseOutcome("owner-7d", nil, smoke, false, true) // the warm-up timed out: no run completed
		line := hevCaseLine(res, true)
		for _, want := range []string{"n=0 ", "median_ms=n/a", "p95_ms=n/a", "max_ms=n/a", "timeouts=1", "workload=not_checked"} {
			if !strings.Contains(line, want) {
				t.Errorf("smoke=%v: CASE line lacks %q: %s", smoke, want, line)
			}
		}
		if strings.Contains(line, "_ms=0.0") || strings.Contains(line, "workload=OK") {
			t.Errorf("smoke=%v: CASE line reports a zero statistic or an OK workload: %s", smoke, line)
		}
		if res.Verdict == "PASS" || res.Verdict == "SMOKE" {
			t.Errorf("smoke=%v: a timed-out case has verdict %s", smoke, res.Verdict)
		}
		tally := hevTally{}
		tally.add(res)
		if smoke {
			tally.SmokeWhy = []string{"scale"}
		}
		v := hevFinalVerdict(tally)
		for _, want := range []string{"timeouts=1", "workload_not_checked=1"} {
			if !strings.Contains(v, want) {
				t.Errorf("smoke=%v: VERDICT lacks %q: %s", smoke, want, v)
			}
		}
		if strings.HasPrefix(v, "VERDICT PASS") {
			t.Errorf("smoke=%v: a timed-out case reads as a pass: %s", smoke, v)
		}
		if !smoke && !strings.HasPrefix(v, "VERDICT MISS") {
			t.Errorf("a full run with a timeout must be MISS: %s", v)
		}
	}
	// Completed runs before the deadline keep their numbers; the timeout still withholds the workload check.
	res := hevCaseOutcome("owner-7d", []time.Duration{time.Second, 2 * time.Second}, false, false, true)
	if line := hevCaseLine(res, true); !strings.Contains(line, "n=2 ") || !strings.Contains(line, "median_ms=1000.0") || !strings.Contains(line, "workload=not_checked") {
		t.Errorf("partial timed-out case: %s", line)
	}
}

func TestHevFinalVerdictFullRunFailures(t *testing.T) {
	ok := hevCaseOutcome("owner-7d", []time.Duration{time.Second}, false, false, false)
	clean := hevTally{}
	clean.add(ok)
	if v := hevFinalVerdict(clean); !strings.HasPrefix(v, "VERDICT PASS-LIVE ") {
		t.Fatalf("a clean full run is not PASS-LIVE: %s", v)
	}
	// The harness never evaluates the 5 minute stored gate, so even a clean run must not claim a
	// full go/no-go pass: it reads PASS-LIVE with the stored gate explicitly pending.
	if v := hevFinalVerdict(clean); strings.HasPrefix(v, "VERDICT PASS ") || !strings.Contains(v, " stored_gate=pending ") {
		t.Errorf("a clean run claims a full pass or hides the pending stored gate: %s", v)
	}
	// Every gated failure outside the per-case MISS and FAIL count must stop the PASS.
	for name, mutate := range map[string]func(r *hevTally){
		"stored-estimate workload failed": func(r *hevTally) { r.StoredFailed = 1 },
		"test failed elsewhere":           func(r *hevTally) { r.TestFailed = true },
		"workload not checked":            func(r *hevTally) { r.NotChecked = 1 },
	} {
		r := clean
		mutate(&r)
		v := hevFinalVerdict(r)
		if strings.HasPrefix(v, "VERDICT PASS") {
			t.Errorf("%s: the verdict is PASS: %s", name, v)
		}
	}
	r := clean
	r.StoredFailed = 1
	if v := hevFinalVerdict(r); !strings.Contains(v, "workload_failed=0") || !strings.Contains(v, "stored_estimate_failed=1") || !strings.HasPrefix(v, "VERDICT MISS") {
		t.Errorf("the stored-estimate failure is not counted: %s", v)
	}
	// EXPLAIN and Phase B problems are reported but informational.
	r = clean
	r.InfoErrors = 2
	if v := hevFinalVerdict(r); !strings.HasPrefix(v, "VERDICT PASS-LIVE ") || !strings.Contains(v, "info_errors=2") {
		t.Errorf("informational errors must be printed and not gate: %s", v)
	}
	// A smoke run never claims a pass, and a failure on it reads FAIL.
	r = clean
	r.SmokeWhy = []string{"scale"}
	if v := hevFinalVerdict(r); !strings.HasPrefix(v, "VERDICT SMOKE ") {
		t.Errorf("smoke run: %s", v)
	}
	r.StoredFailed = 1
	if v := hevFinalVerdict(r); !strings.HasPrefix(v, "VERDICT FAIL ") {
		t.Errorf("smoke run with a stored-estimate failure: %s", v)
	}
}

func TestHevBand(t *testing.T) {
	c, x := hevBandFor(hevRefClaude), hevBandFor(hevRefCodex)
	if !c.Within(185.5) || !c.Within(250.5) || c.Within(185) || c.Within(251) {
		t.Errorf("Claude band %v does not match 185.3-250.7", c)
	}
	if !x.Within(566.2) || !x.Within(765.8) || x.Within(566) || x.Within(766) {
		t.Errorf("Codex band %v does not match 566.1-765.9", x)
	}
	// One Codex bucket instead of two would be about 40% smaller and must be rejected.
	if x.Within(hevRefCodex * 0.6) {
		t.Error("a payload 40% too small passed the band")
	}
}

// TestHevPlanSizes pins the seed plan's row counts with the real fleet shape.
func TestHevPlanSizes(t *testing.T) {
	users := map[string]uuid.UUID{hevTopEmail: uuid.New()}
	for i := range hevFleetUsers {
		users[hevEmailOfFleet(i)] = uuid.New()
	}
	for _, p := range []string{"claude", "codex"} {
		ids, err := hevPlanIdents(p, users, hevFleetDays, hevTopDays)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 202 {
			t.Errorf("%s: %d identities, want 202 (the 200 cap binds)", p, len(ids))
		}
		full := int64(hevFullRowsPerProvider)
		if got := hevPlanRows(ids); got != 5_394_240 || got != full {
			t.Errorf("%s: %d rows, want 5394240 (the constant says %d)", p, got, full)
		}
		if len(hevByOwner(ids, users[hevTopEmail])) != 2 || len(hevByOwner(ids, users[hevOwnerEmail])) != 4 {
			t.Errorf("%s: P4 should have 2 identities and the owner case user 4", p)
		}
		seen := map[uuid.UUID]bool{}
		for _, id := range ids {
			if seen[id.ID] {
				t.Fatalf("%s: duplicate identity id", p)
			}
			seen[id.ID] = true
		}
	}
	delete(users, hevOwnerEmail)
	if _, err := hevPlanIdents("claude", users, 1, 1); err == nil {
		t.Error("a missing fleet owner was accepted")
	}
}

// TestHevMetaCoverage: most identities carry labels or aliases, a documented subset is deleted.
func TestHevMetaCoverage(t *testing.T) {
	var claudeDeleted, claudeDisabled, codexDeleted, codexNoAlias, codexDisabled int
	for n := range 202 {
		c, x := hevMeta("claude", n), hevMeta("codex", n)
		if c.Deleted {
			claudeDeleted++
		}
		if c.Disabled {
			claudeDisabled++
		}
		switch {
		case x.Deleted:
			codexDeleted++
		case len(x.Aliases) == 0:
			codexNoAlias++
		case x.Disabled:
			codexDisabled++
		}
	}
	if claudeDeleted == 0 || claudeDeleted > 25 || claudeDisabled == 0 || codexDeleted == 0 || codexNoAlias == 0 || codexDisabled == 0 {
		t.Errorf("claude deleted %d disabled %d; codex deleted %d no alias %d disabled %d", claudeDeleted, claudeDisabled, codexDeleted, codexNoAlias, codexDisabled)
	}
	if m := hevMeta("codex", hevSpecialCodex); m.Deleted || len(m.Aliases) != 1 {
		t.Errorf("the special Codex identity must be a normal linked account: %+v", m)
	}
}

func TestHevSeedSQLShape(t *testing.T) {
	sql := hevCodexInsertSQL()
	for _, want := range []string{"'" + hevFeatureID + "'", "ORDER BY q.bs, q.user_id, q.ident", "jsonb_build_array", "'s1'", "'s2'", "604800", "18000"} {
		if !strings.Contains(sql, want) {
			t.Errorf("Codex seed SQL lacks %q", want)
		}
	}
	if !strings.Contains(hevClaudeInsertSQL, "ORDER BY q.bs, q.user_id, q.ident") {
		t.Error("Claude seed SQL is not time-major")
	}
	for _, banned := range []string{"hashtext", "md5(", "random()"} {
		if strings.Contains(sql, banned) || strings.Contains(hevClaudeInsertSQL, banned) {
			t.Errorf("seed SQL uses %s; values must be integer arithmetic Go replicates", banned)
		}
	}
}

func TestHevShapePlanFigures(t *testing.T) {
	ids := []hevIdent{hevTestIdent("claude", 1, 40)}
	s := hevPlanClaudeShape(ids)
	// n=1: five null where (1+3k)%20==0, k=13 and k=33 within 1..40.
	if s.Rows != 40 || s.FiveNull != 2 || s.Idents != 1 {
		t.Errorf("claude shape %+v, want 40 rows, 2 null five-hour readings", s)
	}
	cx := hevPlanCodexShape([]hevIdent{hevTestIdent("codex", hevSpecialCodex, 100)})
	if cx.Rows != 100 || cx.Windows != 400 || cx.WNull != 2 {
		t.Errorf("codex shape %+v, want 100 rows, 400 windows and 2 null lengths (k=50, 100)", cx)
	}
}
