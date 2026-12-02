package workersvc

import (
	"encoding/base64"
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846: the value of the Slack run card's Extend button. The expected strings below are
// spelled out by hand from the contract (key order and the pipe-delimited layout of the dl field),
// not produced by the encoder under test; only the unpadded URL-safe base64 step is the standard
// library's (b64), applied at run time so no encoded literal sits in the source.

var cardValueRun = uuid.MustParse("11111111-2222-3333-4444-555555555555")

const cardValueTime = "2026-12-01T12:00:00.123456Z"

// The dl fields the cases expect: the hand-spelled layout, base64-encoded at run time.
var (
	cardDLActiveWall = b64("1|a|2026-12-01T12:00:00.123456Z|7200|30|120")
	cardDLActiveNull = b64("1|a|2026-12-01T12:00:00.123456Z|g21600000000000|0|0")
	cardDLWallPark   = b64("1|w|2026-12-01T12:00:00.123456Z")
	// 68 bytes, 91 characters encoded.
	cardDLWorstEligible = b64("1|a|2026-12-01T12:00:00.123456Z|g9223372036854775807|2147483|2147483")
	// 74 bytes, 99 characters encoded.
	cardDLOverLimit = b64("1|a|2026-12-01T12:00:00.123456Z|g9223372036854775807|2147483647|2147483647")
)

func cardValueJSON(mode string, ext int, dl string, secs int) string {
	return `{"run_id":"11111111-2222-3333-4444-555555555555","mode":"` + mode + `","ext":` + strconv.Itoa(ext) + `,"dl":"` + dl + `","secs":` + strconv.Itoa(secs) + `}`
}

// b64 is the unpadded URL-safe base64 of a token a bad-value case spells out.
func b64(token string) string { return base64.RawURLEncoding.EncodeToString([]byte(token)) }

func cardValueStart(t *testing.T) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, "2026-12-01T12:00:00.123456Z")
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func wallPtr(n int32) *int32 { return &n }

func TestCardExtendValueEncodesTheContract(t *testing.T) {
	start := cardValueStart(t)
	for _, tc := range []struct {
		name string
		snap CardExtendSnapshot
		want string
	}{
		{"active with a set wall", CardExtendSnapshot{Mode: "active", Ext: 600, StartedAt: start, WallSeconds: wallPtr(7200), PausedSeconds: 30, FinalizeSeconds: 120, Secs: 3600},
			cardValueJSON("active", 600, cardDLActiveWall, 3600)},
		{"active with a NULL wall", CardExtendSnapshot{Mode: "active", Ext: 0, StartedAt: start, RunTimeoutNanos: int64(6 * time.Hour), Secs: 1559},
			cardValueJSON("active", 0, cardDLActiveNull, 1559)},
		{"wall park", CardExtendSnapshot{Mode: "wall_park", Ext: 600, StatusSince: start, Secs: 60},
			cardValueJSON("wall_park", 600, cardDLWallPark, 60)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := EncodeCardExtendValue(cardValueRun, tc.snap)
			if !ok || got != tc.want {
				t.Fatalf("Encode = %q, %v\nwant     %q", got, ok, tc.want)
			}
			run, snap, err := DecodeCardExtendValue(got)
			if err != nil || run != cardValueRun {
				t.Fatalf("Decode = %v, %+v, %v", run, snap, err)
			}
			if snap.Mode != tc.snap.Mode || snap.Ext != tc.snap.Ext || snap.Secs != tc.snap.Secs ||
				!snap.StartedAt.Equal(tc.snap.StartedAt) || !snap.StatusSince.Equal(tc.snap.StatusSince) ||
				!reflect.DeepEqual(snap.WallSeconds, tc.snap.WallSeconds) || snap.RunTimeoutNanos != tc.snap.RunTimeoutNanos ||
				snap.PausedSeconds != tc.snap.PausedSeconds || snap.FinalizeSeconds != tc.snap.FinalizeSeconds {
				t.Fatalf("round trip = %+v, want %+v", snap, tc.snap)
			}
		})
	}
}

// Timestamps are written in UTC to the microsecond, whatever the caller's zone and precision.
func TestCardExtendValueTimestampPrecision(t *testing.T) {
	zone := time.FixedZone("UTC+3", 3*3600)
	started := time.Date(2026, 12, 1, 15, 0, 0, 123456789, zone) // 12:00:00.123456789 UTC
	got, ok := EncodeCardExtendValue(cardValueRun, CardExtendSnapshot{Mode: "active", StartedAt: started, WallSeconds: wallPtr(7200), Ext: 600, PausedSeconds: 30, FinalizeSeconds: 120, Secs: 3600})
	if !ok || got != cardValueJSON("active", 600, cardDLActiveWall, 3600) {
		t.Fatalf("Encode = %q, %v; want the UTC microsecond form", got, ok)
	}
	_, snap, err := DecodeCardExtendValue(got)
	if err != nil || snap.StartedAt.Nanosecond() != 123456000 {
		t.Fatalf("Decode = %+v, %v; want 123456000 ns", snap, err)
	}
}

// The size proof the card's value budget rests on: the largest value an eligible run produces is a
// 68-byte token, 91 characters, a 190-byte value that fits; the over-limit fixture is a 74-byte
// token, 99 characters, a 201-byte value that does not.
func TestCardExtendValueSizeProof(t *testing.T) {
	start := cardValueStart(t)

	worst := CardExtendSnapshot{Mode: "active", Ext: 2147483, StartedAt: start, RunTimeoutNanos: math.MaxInt64, PausedSeconds: 2147483, FinalizeSeconds: 2147483, Secs: 3600}
	got, ok := EncodeCardExtendValue(cardValueRun, worst)
	if !ok || len(got) != 190 {
		t.Fatalf("worst eligible value = %d bytes, ok %v; want a 190-byte value", len(got), ok)
	}
	if want := cardValueJSON("active", 2147483, cardDLWorstEligible, 3600); got != want || len(cardDLWorstEligible) != 91 {
		t.Fatalf("worst eligible value = %q\nwant %q (token %d characters)", got, want, len(cardDLWorstEligible))
	}
	if _, snap, err := DecodeCardExtendValue(got); err != nil || snap.RunTimeoutNanos != math.MaxInt64 || snap.PausedSeconds != 2147483 || snap.Ext != 2147483 {
		t.Fatalf("worst eligible value does not round trip: %+v, %v", snap, err)
	}

	over := CardExtendSnapshot{Mode: "active", Ext: math.MaxInt32, StartedAt: start, RunTimeoutNanos: math.MaxInt64, PausedSeconds: math.MaxInt32, FinalizeSeconds: math.MaxInt32, Secs: 3600}
	if v, ok := EncodeCardExtendValue(cardValueRun, over); ok || v != "" {
		t.Fatalf("over-limit fixture encoded as %q, %v; want ok=false", v, ok)
	}
	canonical := cardValueJSON("active", math.MaxInt32, cardDLOverLimit, 3600)
	if len(canonical) != 201 || len(cardDLOverLimit) != 99 {
		t.Fatalf("over-limit canonical value = %d bytes (token %d characters), want 201 (99)", len(canonical), len(cardDLOverLimit))
	}
	if _, _, err := DecodeCardExtendValue(canonical); !errors.Is(err, ErrCardValueInvalid) {
		t.Fatalf("a 201-byte value decoded: %v, want ErrCardValueInvalid", err)
	}
}

func TestCardExtendValueRefusesInvalidSnapshots(t *testing.T) {
	start := cardValueStart(t)
	good := CardExtendSnapshot{Mode: "active", Ext: 600, StartedAt: start, WallSeconds: wallPtr(7200), PausedSeconds: 30, FinalizeSeconds: 120, Secs: 3600}
	for name, mod := range map[string]func(*CardExtendSnapshot){
		"unknown mode":                    func(s *CardExtendSnapshot) { s.Mode = "paused" },
		"empty mode":                      func(s *CardExtendSnapshot) { s.Mode = "" },
		"secs below the floor":            func(s *CardExtendSnapshot) { s.Secs = 59 },
		"secs above one hour":             func(s *CardExtendSnapshot) { s.Secs = 3601 },
		"negative extension":              func(s *CardExtendSnapshot) { s.Ext = -1 },
		"negative paused":                 func(s *CardExtendSnapshot) { s.PausedSeconds = -1 },
		"negative finalize":               func(s *CardExtendSnapshot) { s.FinalizeSeconds = -1 },
		"non-positive wall":               func(s *CardExtendSnapshot) { s.WallSeconds = wallPtr(0) },
		"NULL wall without a run timeout": func(s *CardExtendSnapshot) { s.WallSeconds = nil; s.RunTimeoutNanos = 0 },
		"year beyond four digits":         func(s *CardExtendSnapshot) { s.StartedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) },
	} {
		t.Run(name, func(t *testing.T) {
			s := good
			mod(&s)
			if v, ok := EncodeCardExtendValue(cardValueRun, s); ok {
				t.Fatalf("Encode = %q, true; want ok=false", v)
			}
		})
	}
}

func TestCardExtendValueRefusesBadValues(t *testing.T) {
	activeOK := cardValueJSON("active", 600, cardDLActiveWall, 3600)
	parkOK := cardValueJSON("wall_park", 600, cardDLWallPark, 3600)
	if _, _, err := DecodeCardExtendValue(activeOK); err != nil {
		t.Fatalf("the good active value is refused: %v", err)
	}
	if _, _, err := DecodeCardExtendValue(parkOK); err != nil {
		t.Fatalf("the good wall-park value is refused: %v", err)
	}
	tok := b64
	dl := func(token string) string { return cardValueJSON("active", 600, tok(token), 3600) }
	const ts = cardValueTime
	for name, raw := range map[string]string{
		"empty":                        "",
		"not JSON":                     "not json",
		"null":                         "null",
		"an array":                     "[]",
		"an empty object":              "{}",
		"unknown field":                `{"run_id":"11111111-2222-3333-4444-555555555555","mode":"active","ext":600,"dl":"` + cardDLActiveWall + `","secs":3600,"x":1}`,
		"case-variant key":             strings.Replace(activeOK, `"run_id"`, `"RUN_ID"`, 1),
		"case-variant key, mode":       strings.Replace(activeOK, `"mode"`, `"Mode"`, 1),
		"duplicate key":                `{"run_id":"11111111-2222-3333-4444-555555555555","run_id":"11111111-2222-3333-4444-555555555555","mode":"active","ext":600,"dl":"` + cardDLActiveWall + `","secs":3600}`,
		"reordered keys":               `{"mode":"active","run_id":"11111111-2222-3333-4444-555555555555","ext":600,"dl":"` + cardDLActiveWall + `","secs":3600}`,
		"trailing data":                activeOK + "x",
		"a second object":              activeOK + activeOK,
		"trailing whitespace":          activeOK + " ",
		"leading whitespace":           " " + activeOK,
		"whitespace inside":            strings.Replace(activeOK, `"ext":600`, `"ext": 600`, 1),
		"string ext":                   strings.Replace(activeOK, `"ext":600`, `"ext":"600"`, 1),
		"fractional ext":               strings.Replace(activeOK, `"ext":600`, `"ext":600.0`, 1),
		"exponent ext":                 strings.Replace(activeOK, `"ext":600`, `"ext":6e2`, 1),
		"negative zero ext":            strings.Replace(activeOK, `"ext":600`, `"ext":-0`, 1),
		"negative ext":                 strings.Replace(activeOK, `"ext":600`, `"ext":-1`, 1),
		"ext overflowing int32":        strings.Replace(activeOK, `"ext":600`, `"ext":2147483648`, 1),
		"secs 59":                      cardValueJSON("active", 600, cardDLActiveWall, 59),
		"secs 3601":                    cardValueJSON("active", 600, cardDLActiveWall, 3601),
		"secs 0":                       cardValueJSON("active", 600, cardDLActiveWall, 0),
		"secs negative":                cardValueJSON("active", 600, cardDLActiveWall, -60),
		"bad uuid":                     strings.Replace(activeOK, "11111111-2222-3333-4444-555555555555", "not-a-uuid", 1),
		"uppercase uuid":               strings.Replace(activeOK, "11111111-2222-3333-4444-555555555555", "AAAAAAAA-2222-3333-4444-555555555555", 1),
		"uuid without hyphens":         strings.Replace(activeOK, "11111111-2222-3333-4444-555555555555", "11111111222233334444555555555555", 1),
		"uuid in braces":               strings.Replace(activeOK, "11111111-2222-3333-4444-555555555555", "{11111111-2222-3333-4444-555555555555}", 1),
		"unknown mode":                 cardValueJSON("running", 600, cardDLActiveWall, 3600),
		"empty mode":                   cardValueJSON("", 600, cardDLActiveWall, 3600),
		"active mode, wall token":      cardValueJSON("active", 600, cardDLWallPark, 3600),
		"wall_park mode, active token": cardValueJSON("wall_park", 600, cardDLActiveWall, 3600),
		"padded token":                 cardValueJSON("active", 600, cardDLActiveWall+"==", 3600),
		"non-zero trailing bits":       cardValueJSON("active", 600, cardDLActiveWall[:len(cardDLActiveWall)-1]+"x", 3600),
		"newline in the token":         cardValueJSON("active", 600, cardDLActiveWall[:10]+`\n`+cardDLActiveWall[10:], 3600),
		"token not base64":             cardValueJSON("active", 600, "!!!!", 3600),
		"empty token":                  cardValueJSON("active", 600, "", 3600),
		"version 2":                    dl("2|a|" + ts + "|7200|30|120"),
		"too few fields":               dl("1|a|" + ts + "|7200|30"),
		"too many fields":              dl("1|a|" + ts + "|7200|30|120|1"),
		"wrong tag":                    dl("1|w|" + ts + "|7200|30|120"),
		"wall park, extra field":       cardValueJSON("wall_park", 600, tok("1|w|"+ts+"|extra"), 3600),
		"leading zero wall":            dl("1|a|" + ts + "|07200|30|120"),
		"plus-signed paused":           dl("1|a|" + ts + "|7200|+30|120"),
		"negative zero finalize":       dl("1|a|" + ts + "|7200|30|-0"),
		"negative paused":              dl("1|a|" + ts + "|7200|-1|120"),
		"zero wall":                    dl("1|a|" + ts + "|0|30|120"),
		"zero run timeout":             dl("1|a|" + ts + "|g0|30|120"),
		"leading zero run timeout":     dl("1|a|" + ts + "|g09|30|120"),
		"wall overflowing int32":       dl("1|a|" + ts + "|2147483648|30|120"),
		"offset timestamp":             dl("1|a|2026-12-01T12:00:00.123456+00:00|7200|30|120"),
		"millisecond timestamp":        dl("1|a|2026-12-01T12:00:00.123Z|7200|30|120"),
		"date only":                    dl("1|a|2026-12-01|7200|30|120"),
		"empty timestamp":              dl("1|a||7200|30|120"),
	} {
		t.Run(name, func(t *testing.T) {
			if run, snap, err := DecodeCardExtendValue(raw); !errors.Is(err, ErrCardValueInvalid) {
				t.Fatalf("Decode(%q) = %v, %+v, %v; want ErrCardValueInvalid", raw, run, snap, err)
			}
		})
	}
}

// The token is unpadded URL-safe base64: the standard alphabet's '+' and '/' are refused. A valid
// token's encoding never contains '-' or '_' (its characters are digits, letters and a few
// separators), so the fixtures here are tokens whose third byte ('>' and '?') encodes to sextet 62
// and 63, which the URL-safe alphabet spells '-' and '_' and the standard one '+' and '/'. Each
// fixture's URL-safe spelling passes the base64 layer (it is refused later, for its tag), and its
// standard spelling is refused by the base64 layer itself.
func TestCardExtendValueRefusesTheStandardAlphabet(t *testing.T) {
	for name, token := range map[string]string{
		"sextet 62 (- or +)": "1|>|" + cardValueTime + "|7200|30|120",
		"sextet 63 (_ or /)": "1|?|" + cardValueTime + "|7200|30|120",
	} {
		t.Run(name, func(t *testing.T) {
			urlSafe := b64(token)
			standard := strings.NewReplacer("-", "+", "_", "/").Replace(urlSafe)
			if !strings.ContainsAny(urlSafe, "-_") || urlSafe == standard || strings.ContainsAny(standard, "-_") {
				t.Fatalf("the fixture's encodings do not differ by alphabet: %q vs %q", urlSafe, standard)
			}
			_, _, err := DecodeCardExtendValue(cardValueJSON("active", 600, urlSafe, 3600))
			if !errors.Is(err, ErrCardValueInvalid) || strings.Contains(err.Error(), "illegal base64") {
				t.Fatalf("the URL-safe spelling must pass the base64 layer and be refused for its tag, got %v", err)
			}
			_, _, err = DecodeCardExtendValue(cardValueJSON("active", 600, standard, 3600))
			if !errors.Is(err, ErrCardValueInvalid) || !strings.Contains(err.Error(), "illegal base64") {
				t.Fatalf("the standard-alphabet spelling must be refused by the base64 layer, got %v", err)
			}
		})
	}
}

func TestCardExtendSnapshotFor(t *testing.T) {
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	since := time.Date(2026, 12, 1, 11, 0, 0, 500000000, time.UTC)
	running := store.Run{
		Status: "running", StartedAt: pgconv.Time(started), BudgetExtensionSeconds: 600, BudgetPausedSeconds: 30, BudgetFinalizeSeconds: 120,
		BudgetWallSeconds: pgtype.Int4{Int32: 7200, Valid: true},
	}
	t.Run("running with a frozen wall", func(t *testing.T) {
		snap, ok := CardExtendSnapshotFor(running, 6*time.Hour, 3600)
		if !ok || snap.Mode != "active" || snap.Ext != 600 || !snap.StartedAt.Equal(started) || snap.WallSeconds == nil || *snap.WallSeconds != 7200 ||
			snap.RunTimeoutNanos != 0 || snap.PausedSeconds != 30 || snap.FinalizeSeconds != 120 || snap.Secs != 3600 {
			t.Fatalf("snapshot = %+v, %v", snap, ok)
		}
	})
	t.Run("running with a NULL wall carries the run timeout", func(t *testing.T) {
		r := running
		r.BudgetWallSeconds = pgtype.Int4{}
		snap, ok := CardExtendSnapshotFor(r, 6*time.Hour+500*time.Millisecond, 1800)
		if !ok || snap.WallSeconds != nil || snap.RunTimeoutNanos != int64(6*time.Hour+500*time.Millisecond) || snap.Secs != 1800 {
			t.Fatalf("snapshot = %+v, %v", snap, ok)
		}
	})
	t.Run("running without a start has no snapshot", func(t *testing.T) {
		r := running
		r.StartedAt = pgtype.Timestamptz{}
		if snap, ok := CardExtendSnapshotFor(r, 6*time.Hour, 3600); ok {
			t.Fatalf("snapshot = %+v, true; want none", snap)
		}
	})
	t.Run("a wall park", func(t *testing.T) {
		r := store.Run{Status: "paused", HoldReason: pgtype.Text{String: "budget_exhausted", Valid: true}, StatusSince: pgconv.Time(since), BudgetExtensionSeconds: 600}
		snap, ok := CardExtendSnapshotFor(r, 6*time.Hour, 3600)
		if !ok || snap.Mode != "wall_park" || snap.Ext != 600 || !snap.StatusSince.Equal(since) || snap.Secs != 3600 {
			t.Fatalf("snapshot = %+v, %v", snap, ok)
		}
	})
	for name, r := range map[string]store.Run{
		"another hold":    {Status: "paused", HoldReason: pgtype.Text{String: "iteration_budget_exhausted", Valid: true}, StatusSince: pgconv.Time(since)},
		"paused, no hold": {Status: "paused", StatusSince: pgconv.Time(since)},
		"queued":          {Status: "queued", StartedAt: pgconv.Time(started)},
		"awaiting input":  {Status: "awaiting_input", StartedAt: pgconv.Time(started)},
		"completed":       {Status: "completed", StartedAt: pgconv.Time(started)},
	} {
		t.Run(name, func(t *testing.T) {
			if snap, ok := CardExtendSnapshotFor(r, 6*time.Hour, 3600); ok {
				t.Fatalf("snapshot = %+v, true; want none", snap)
			}
		})
	}
}

func TestCardExtendStepSeconds(t *testing.T) {
	// room = MaxRunWallSeconds - max(wall, RUN_TIMEOUT, RUN_WALL_CEILING, 72h) - max(finalize, 1800) - extension
	const baseline = MaxRunWallSeconds - 72*3600 - 1800
	for _, tc := range []struct {
		name string
		run  store.Run
		cap  int
		want int
	}{
		{"an hour when the cap and the room allow it", store.Run{}, 57600, 3600},
		{"the cap when it is under an hour", store.Run{}, 1800, 1800},
		{"the room when it is under both", store.Run{BudgetExtensionSeconds: baseline - 1559}, 57600, 1559},
		{"the room of a frozen wall above the reserve", store.Run{BudgetWallSeconds: pgtype.Int4{Int32: MaxRunWallSeconds - 1800 - 100 - 2000, Valid: true}, BudgetExtensionSeconds: 100}, 57600, 2000},
		{"no room", store.Run{BudgetExtensionSeconds: baseline}, 57600, 0},
		{"a finalize allowance above the reserve", store.Run{BudgetFinalizeSeconds: 3600, BudgetExtensionSeconds: baseline - 1800 - 59}, 57600, 59},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CardExtendStepSeconds(tc.run, tc.cap, 2*time.Hour, 8*time.Hour); got != tc.want {
				t.Fatalf("step = %d, want %d", got, tc.want)
			}
		})
	}
}
