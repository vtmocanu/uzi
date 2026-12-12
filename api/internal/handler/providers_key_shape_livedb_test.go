package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Router-level coverage for the key-shape advisory (issue #4948, PRD #4322 D38): the four 200
// responses that may carry key_shape_warning (user and admin key PUT, user and admin Test), driven
// through the REAL h.Routes() router against the loopback fake gateway. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).
//
// The acceptance this file pins: the advisory exposes only the fixed reason category. Every route is
// run with five keys (two structural, two number-only, one plain), each on its own freshly created
// definition; the responses are checked against expectations built from the test's own inputs, and
// the response headers, the log records and every searched output are shown to be independent of the
// key: the headers and the records of all five requests are identical once their known-volatile
// fields are pinned, and no needle derived from the key appears anywhere.
//
// None of these tests may run in parallel: they swap the process-wide slog default. All keys are
// built at run time from crypto/rand nonces, so nothing token-shaped is in source and a prefix or a
// suffix needle cannot match by chance.

const (
	ksStructural = "structural_character"
	ksNumberOnly = "number_only"
	ksWarnMember = "key_shape_warning"
	// ksPlainIdx is the plain key's index in ksKeys: the reference for the parity checks.
	ksPlainIdx = 4
)

// ksRoute is one of the four routes whose 200 may carry the advisory.
type ksRoute int

const (
	ksUserPut ksRoute = iota
	ksUserTest
	ksAdminPut
	ksAdminTest
)

func (r ksRoute) String() string {
	return [...]string{"user PUT key", "user Test", "admin PUT key", "admin Test"}[r]
}

func (r ksRoute) admin() bool  { return r == ksAdminPut || r == ksAdminTest }
func (r ksRoute) isTest() bool { return r == ksUserTest || r == ksAdminTest }

// ksLogWant is one provider_audit record a route writes: its action and its attribute names in order.
type ksLogWant struct {
	action string
	attrs  []string
}

// wantLogs is what a request on the route logs: the two user routes log nothing; the admin routes
// write one provider_audit record (auditProvider in providers.go).
func (r ksRoute) wantLogs() []ksLogWant {
	switch r {
	case ksAdminPut:
		return []ksLogWant{{"admin_key_set", []string{"action", "actor_id", "provider_id", "key_id", "key_rev"}}}
	case ksAdminTest:
		return []ksLogWant{{"admin_test", []string{
			"action", "actor_id", "provider_id", "outcome", "key_id", "key_rev", "revision", "auth_result", "tool_result"}}}
	}
	return nil
}

// ksKey is one key of the matrix with the category its 200 must carry ("" for the plain key).
type ksKey struct {
	label string
	key   string
	want  string
}

func ksHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("setup: crypto/rand: %v", err)
	}
	return hex.EncodeToString(b)
}

func ksDigits(t testing.TB, n int) string {
	t.Helper()
	var sb strings.Builder
	for range n {
		d, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			t.Fatalf("setup: crypto/rand: %v", err)
		}
		sb.WriteString(d.String())
	}
	return sb.String()
}

// ksKeys builds the five keys of one matrix run. The two structural keys and the two number-only
// keys differ in length, prefix and suffix; the structural ones also in their structural characters.
// The 6-character prefix and suffix fragments the needle backstop searches for are built to be
// disjoint from hex, uuid and timestamp output. Every prefix and suffix fragment of a structural or
// plain key holds a letter that is no hex digit (the random hex tails end in two such letters), and
// the number-only keys open and close with a sign or an exponent marker ("+", "E", "e+") that hex and a
// uuid never hold and that a timestamp never places beside five digits (a "+hh:mm" offset has a colon
// after two). The plain key's letters are no number character,
// so it is never number-only whatever its random tail is.
func ksKeys(t testing.TB) []ksKey {
	t.Helper()
	return []ksKey{
		{"structural colon", "gw" + ksHex(t, 12) + ":" + ksHex(t, 9) + "zq", ksStructural},
		{"structural brace quote backslash", "k" + ksHex(t, 5) + "{" + ksHex(t, 11) + `"` + ksHex(t, 3) + `\` + ksHex(t, 6) + "qz", ksStructural},
		{"number-only digits", "+" + ksDigits(t, 18) + "E", ksNumberOnly},
		{"number-only exponent", "1.5e+" + ksDigits(t, 29) + "e+1", ksNumberOnly},
		{"plain", "pk" + ksHex(t, 17) + "zv", ""},
	}
}

func ksPutBody(t testing.TB, key string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"key": key})
	if err != nil {
		t.Fatalf("setup: marshal key body: %v", err)
	}
	return string(b)
}

// ksNeedle is one derived form of a key that must appear in no output.
type ksNeedle struct{ kind, value string }

func ksNeedles(t testing.TB, key string) []ksNeedle {
	t.Helper()
	jsonForm, err := json.Marshal(key)
	if err != nil {
		t.Fatalf("setup: marshal needle: %v", err)
	}
	goForm := strconv.Quote(key)
	raw := []byte(key)
	sum := sha256.Sum256(raw)
	return []ksNeedle{
		{"the key", key},
		{"JSON-escaped key", string(jsonForm[1 : len(jsonForm)-1])},
		{"Go-quoted key", goForm[1 : len(goForm)-1]},
		{"6-char key prefix", key[:6]},
		{"6-char key suffix", key[len(key)-6:]},
		{"hex key", hex.EncodeToString(raw)},
		{"base64 std key", base64.StdEncoding.EncodeToString(raw)},
		{"base64 raw-std key", base64.RawStdEncoding.EncodeToString(raw)},
		{"base64 url key", base64.URLEncoding.EncodeToString(raw)},
		{"base64 raw-url key", base64.RawURLEncoding.EncodeToString(raw)},
		{"query-escaped key", url.QueryEscape(key)},
		{"path-escaped key", url.PathEscape(key)},
		{"sha256 hex of the key", hex.EncodeToString(sum[:])},
		{"sha256 base64 of the key", base64.StdEncoding.EncodeToString(sum[:])},
	}
}

// ksChecker reports failures of one request. Its messages name the check that failed and are
// redacted: any needle that would end up in a message is replaced by its kind, so a leak never
// prints the key.
type ksChecker struct {
	t       *testing.T
	where   string
	needles []ksNeedle
	redact  *strings.Replacer
}

func newKsChecker(t *testing.T, where, key string) ksChecker {
	t.Helper()
	needles := ksNeedles(t, key)
	longestFirst := slices.Clone(needles)
	slices.SortStableFunc(longestFirst, func(a, b ksNeedle) int { return len(b.value) - len(a.value) })
	var pairs []string
	for _, n := range longestFirst {
		pairs = append(pairs, n.value, "<"+n.kind+">")
	}
	return ksChecker{t: t, where: where, needles: needles, redact: strings.NewReplacer(pairs...)}
}

func (c ksChecker) errorf(format string, args ...any) {
	c.t.Helper()
	c.t.Errorf("%s: %s", c.where, c.redact.Replace(fmt.Sprintf(format, args...)))
}

func (c ksChecker) fatalf(format string, args ...any) {
	c.t.Helper()
	c.t.Fatalf("%s: %s", c.where, c.redact.Replace(fmt.Sprintf(format, args...)))
}

// scan fails once per needle found in hay; where names the output scanned.
func (c ksChecker) scan(where, hay string) {
	c.t.Helper()
	for _, n := range c.needles {
		if strings.Contains(hay, n.value) {
			c.errorf("needle: %s found in %s", n.kind, where)
		}
	}
}

func ksShow(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// eq compares a decoded leaf with the value the test built from its own inputs.
func (c ksChecker) eq(field string, got, want any) {
	c.t.Helper()
	if !reflect.DeepEqual(got, want) {
		c.errorf("value: %s = %s, want %s", field, ksShow(got), ksShow(want))
	}
}

// The stored timestamps have PostgreSQL's microsecond resolution, so the window opens at start
// truncated to a microsecond.
func (c ksChecker) inWindow(field string, at, start, end time.Time) {
	c.t.Helper()
	if at.Before(start.Truncate(time.Microsecond)) || at.After(end) {
		c.errorf("value: %s is outside the request window", field)
	}
}

// ksIsNull reports whether raw is the JSON literal null.
func ksIsNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// ksObject decodes raw as an object and checks its member set: every required member present, no
// member outside required and optional, and no present member null unless it is listed in nullable
// (a null decodes to the zero value, so the value checks alone would let it through).
func ksObject(c ksChecker, where string, raw json.RawMessage, required, optional []string, nullable ...string) map[string]json.RawMessage {
	c.t.Helper()
	if raw == nil {
		c.errorf("presence: %s missing", where)
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		c.errorf("presence: %s is not a JSON object", where)
		return nil
	}
	for _, name := range required {
		if _, ok := m[name]; !ok {
			c.errorf("presence: %s.%s missing", where, name)
		}
	}
	for name, val := range m {
		switch {
		case !slices.Contains(required, name) && !slices.Contains(optional, name):
			c.errorf("presence: %s.%s is not a member of the DTO", where, name)
		case ksIsNull(val) && !slices.Contains(nullable, name):
			c.errorf("presence: %s.%s is null", where, name)
		}
	}
	return m
}

func ksRequireNull(c ksChecker, where string, raw json.RawMessage) {
	c.t.Helper()
	if !ksIsNull(raw) {
		c.errorf("presence: %s is missing or not null", where)
	}
}

var (
	// The members ProviderDTO and AdminSharedProviderDTO always emit (api/internal/apitypes/providers.go).
	ksProviderMembers = []string{"id", "name", "engine", "retired", "current_revision", "protocol", "base_url",
		"auth_style", "model_map", "credential_mode", "has_key", "key_enabled", "probe"}
	ksAdminMembers = []string{"id", "name", "engine", "retired", "current_revision", "protocol", "base_url",
		"auth_style", "model_map", "credential_mode", "selected_user_count", "attached_key_count",
		"operator_all_users", "named_grant_count", "operator_key"}
	// The optional model slots (ModelMapDTO); haiku is required for Claude.
	ksOptionalSlots = []string{"default", "gpt-6-astra", "gpt-5.6-sol", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.2-sol",
		"gpt-6.2-astra", "gpt-6.3-astra", "gpt-6-luna", "opus", "sonnet", "fable"}
)

func ksCheckModelMap(c ksChecker, where string, raw json.RawMessage) {
	c.t.Helper()
	slots := ksObject(c, where, raw, []string{"haiku"}, ksOptionalSlots)
	for slot, entry := range slots {
		ksObject(c, where+"."+slot, entry, []string{"model"}, []string{"context_window"})
	}
}

// ksCheckBody checks one 200 body: the member sets (presence first), then every leaf against the
// values the test built from its own inputs, then the category member. wantWarn is "" for the plain
// key.
func ksCheckBody(c ksChecker, route ksRoute, d ksDef, rec *httptest.ResponseRecorder, start, end time.Time, wantWarn string) {
	c.t.Helper()
	raw := rec.Body.Bytes()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		c.errorf("presence: the 200 body is not a JSON object")
		return
	}
	mainKey := "provider"
	if route.isTest() {
		mainKey = "probe"
	}
	for name, val := range top {
		switch name {
		case mainKey:
		case ksWarnMember:
			var got string
			if json.Unmarshal(val, &got) != nil || (got != ksStructural && got != ksNumberOnly) {
				c.errorf("category: %s is not one of the two fixed categories", ksWarnMember)
			}
		case "effort_check":
			// Issue #5112: every Test answer carries the effort check, and only a Test answer does.
			if !route.isTest() {
				c.errorf("presence: top-level member %q is not expected", name)
				break
			}
			ksObject(c, "effort_check", val, []string{"outcome"}, []string{"level", "model", "source", "reason"})
		default:
			c.errorf("presence: top-level member %q is not expected", name)
		}
	}
	mainRaw, ok := top[mainKey]
	if !ok {
		c.errorf("presence: top-level %s missing", mainKey)
		return
	}
	warnRaw, hasWarn := top[ksWarnMember]
	var gotWarn string
	if hasWarn {
		_ = json.Unmarshal(warnRaw, &gotWarn)
	}
	switch {
	case wantWarn == "" && hasWarn:
		c.errorf("category: the plain key's 200 carries a %s member; it must be absent", ksWarnMember)
	case wantWarn != "" && (!hasWarn || gotWarn != wantWarn):
		c.errorf("category: %s is missing or is not %q", ksWarnMember, wantWarn)
	}

	// Presence: every nested object, member by member, before any struct decode.
	switch route {
	case ksUserPut:
		// credential_mode and probe are the only members of ProviderDTO that may be null.
		m := ksObject(c, "provider", mainRaw, ksProviderMembers, nil, "credential_mode", "probe")
		ksCheckModelMap(c, "provider.model_map", m["model_map"])
		ksRequireNull(c, "provider.credential_mode", m["credential_mode"])
		ksRequireNull(c, "provider.probe", m["probe"])
	case ksAdminPut:
		m := ksObject(c, "provider", mainRaw, ksAdminMembers, nil)
		ksCheckModelMap(c, "provider.model_map", m["model_map"])
		ksObject(c, "provider.operator_key", m["operator_key"], []string{"present", "enabled"}, []string{"set_at", "probe"})
	default:
		// A 200 Test carries a stored probe result, never null: a null probe is not a JSON object.
		ksObject(c, "probe", mainRaw, []string{"auth_result", "probed_at"}, []string{"tool_result"})
	}

	// Values: strict decode, then every leaf against the test's own inputs.
	req := d.req
	switch route {
	case ksUserPut:
		var env struct {
			Provider apitypes.ProviderDTO `json:"provider"`
			Warning  string               `json:"key_shape_warning"`
		}
		if err := strictUnmarshal(raw, &env); err != nil {
			c.errorf("value: strict decode of the 200 body failed: %v", err)
			return
		}
		p := env.Provider
		c.eq("provider.id", p.ID, d.id)
		c.eq("provider.name", p.Name, req.Name)
		c.eq("provider.engine", p.Engine, req.Engine)
		c.eq("provider.retired", p.Retired, false)
		c.eq("provider.current_revision", p.CurrentRevision, 1)
		c.eq("provider.protocol", p.Protocol, req.Protocol)
		c.eq("provider.base_url", p.BaseURL, req.BaseURL)
		c.eq("provider.auth_style", p.AuthStyle, req.AuthStyle)
		c.eq("provider.model_map", p.ModelMap, req.ModelMap)
		c.eq("provider.credential_mode", p.CredentialMode, (*string)(nil))
		c.eq("provider.has_key", p.HasKey, true)
		c.eq("provider.key_enabled", p.KeyEnabled, true)
		c.eq("provider.probe", p.Probe, (*apitypes.ProviderProbeDTO)(nil))
		c.eq("key_shape_warning", env.Warning, wantWarn)
	case ksAdminPut:
		var env struct {
			Provider apitypes.AdminSharedProviderDTO `json:"provider"`
			Warning  string                          `json:"key_shape_warning"`
		}
		if err := strictUnmarshal(raw, &env); err != nil {
			c.errorf("value: strict decode of the 200 body failed: %v", err)
			return
		}
		p := env.Provider
		c.eq("provider.id", p.ID, d.id)
		c.eq("provider.name", p.Name, req.Name)
		c.eq("provider.engine", p.Engine, req.Engine)
		c.eq("provider.retired", p.Retired, false)
		c.eq("provider.current_revision", p.CurrentRevision, 1)
		c.eq("provider.protocol", p.Protocol, req.Protocol)
		c.eq("provider.base_url", p.BaseURL, req.BaseURL)
		c.eq("provider.auth_style", p.AuthStyle, req.AuthStyle)
		c.eq("provider.model_map", p.ModelMap, req.ModelMap)
		c.eq("provider.credential_mode", p.CredentialMode, "operator_key")
		// A freshly created organization-funded definition: nobody selected it, no personal key is
		// attached to it (the organization key is custody, not an attached key), no recipient is named
		// and the all-users switch is off.
		c.eq("provider.selected_user_count", p.SelectedUserCount, int64(0))
		c.eq("provider.attached_key_count", p.AttachedKeyCount, int64(0))
		c.eq("provider.operator_all_users", p.OperatorAllUsers, false)
		c.eq("provider.named_grant_count", p.NamedGrantCount, int64(0))
		opKey := p.OperatorKey
		if opKey == nil {
			c.errorf("value: provider.operator_key is null")
			break
		}
		c.eq("provider.operator_key.present", opKey.Present, true)
		c.eq("provider.operator_key.enabled", opKey.Enabled, true)
		if opKey.SetAt == nil {
			c.errorf("value: provider.operator_key.set_at is absent after a key was set")
		} else {
			c.inWindow("provider.operator_key.set_at", *opKey.SetAt, start, end)
		}
		c.eq("provider.operator_key.probe", opKey.Probe, (*apitypes.ProviderProbeDTO)(nil))
		c.eq("key_shape_warning", env.Warning, wantWarn)
	default:
		var out apitypes.ProviderTestResultDTO
		if err := strictUnmarshal(raw, &out); err != nil {
			c.errorf("value: strict decode of the 200 body failed: %v", err)
			return
		}
		if out.Probe == nil {
			c.errorf("value: probe is null")
			break
		}
		// The fake gateway's scripted outcome: it answers 200 to both probe steps.
		c.eq("probe.auth_result", out.Probe.AuthResult, "ok")
		c.eq("probe.tool_result", out.Probe.ToolResult, "passed")
		c.inWindow("probe.probed_at", out.Probe.ProbedAt, start, end)
		c.eq("key_shape_warning", out.KeyShapeWarning, wantWarn)
		// Issue #5112: the user route (no body, no saved preference) checks the built-in level, the
		// admin route (no body) runs no effort request. The fake's plain reply is not a full envelope,
		// so the user route's outcome is not pinned here (the effort tests own outcomes).
		if out.EffortCheck == nil {
			c.errorf("value: effort_check is null")
			break
		}
		if route == ksAdminTest {
			c.eq("effort_check", *out.EffortCheck, apitypes.ProviderEffortCheckDTO{Outcome: "not_run", Model: d.req.ModelMap.Haiku.Model, Reason: "level_required"})
		} else {
			c.eq("effort_check.level", out.EffortCheck.Level, "medium")
			c.eq("effort_check.source", out.EffortCheck.Source, "builtin")
		}
	}
}

// ksHeaders is the header set the router answered with.
func ksHeaders(rec *httptest.ResponseRecorder) http.Header {
	res := rec.Result()
	_ = res.Body.Close()
	return res.Header.Clone()
}

// ksCheckHeaders pins got to the plain-key request's headers on the same route, except Date (it must
// parse and fall in the request window, with the one-second resolution HTTP dates have) and
// Content-Length (it must equal the body length).
func ksCheckHeaders(c ksChecker, got, ref http.Header, bodyLen int, start, end time.Time) {
	c.t.Helper()
	for name, vals := range got {
		switch name {
		case "Date":
			if len(vals) != 1 {
				c.errorf("headers: Date is not a single value")
				continue
			}
			at, err := http.ParseTime(vals[0])
			if err != nil {
				c.errorf("headers: Date does not parse")
			} else if at.Before(start.Truncate(time.Second)) || at.After(end) {
				c.errorf("headers: Date is outside the request window")
			}
		case "Content-Length":
			if len(vals) != 1 || vals[0] != strconv.Itoa(bodyLen) {
				c.errorf("headers: Content-Length is not the body length")
			}
		default:
			want, ok := ref[name]
			switch {
			case !ok:
				c.errorf("headers: %s is not on the plain-key response", name)
			case !slices.Equal(vals, want):
				c.errorf("headers: the value of %s differs from the plain-key response", name)
			}
		}
	}
	for name := range ref {
		if _, ok := got[name]; !ok && name != "Date" && name != "Content-Length" {
			c.errorf("headers: %s is on the plain-key response and missing here", name)
		}
	}
}

// ksRecord is one captured log record, attributes flattened with their group prefixes.
type ksRecord struct {
	Time  time.Time
	Level slog.Level
	Msg   string
	Attrs []ksAttr
}

// ksGroupSep joins the group names and the attribute key of a flattened name. A dot would make the
// attribute "a.b" and the attribute "b" inside the group "a" the same name.
const ksGroupSep = "\x1f"

// ksAttr is one flattened attribute: its name, the kind it was logged with (slog stores every integer
// width as KindInt64) and its text. It stays comparable, so slices.Equal applies.
type ksAttr struct {
	Name, Value string
	Kind        slog.Kind
}

// ksShowName renders a flattened name for a message: the group separator as "/".
func ksShowName(name string) string { return strings.ReplaceAll(name, ksGroupSep, "/") }

// String renders the attribute for a message.
func (a ksAttr) String() string {
	return fmt.Sprintf("%s(%s)=%q", ksShowName(a.Name), a.Kind, a.Value)
}

// ksLogSink collects the records of a ksLogHandler and its WithAttrs/WithGroup children.
type ksLogSink struct {
	mu   sync.Mutex
	recs []ksRecord
}

func (s *ksLogSink) add(r ksRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, r)
}

// reset drops what was captured so far: called right before the request under test.
func (s *ksLogSink) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = nil
}

// take returns what was captured since the last reset and clears it.
func (s *ksLogSink) take() []ksRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.recs
	s.recs = nil
	return out
}

// ksLogHandler is a slog.Handler enabled at Debug that records level, message, time and the full
// attribute list. Groups are flattened to "group<ksGroupSep>name" and WithAttrs attributes are
// qualified by the groups open when they were added, as a real handler does.
type ksLogHandler struct {
	sink   *ksLogSink
	groups []string
	attrs  []ksAttr
}

func (h *ksLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelDebug
}

func ksFlatten(out []ksAttr, prefix string, a slog.Attr) []ksAttr {
	a.Value = a.Value.Resolve()
	if a.Value.Kind() == slog.KindGroup {
		group := a.Value.Group()
		if len(group) == 0 {
			return out
		}
		inner := prefix
		if a.Key != "" {
			inner = prefix + a.Key + ksGroupSep
		}
		for _, ga := range group {
			out = ksFlatten(out, inner, ga)
		}
		return out
	}
	if a.Equal(slog.Attr{}) {
		return out
	}
	return append(out, ksAttr{Name: prefix + a.Key, Value: a.Value.String(), Kind: a.Value.Kind()})
}

func ksGroupPrefix(groups []string) string {
	if len(groups) == 0 {
		return ""
	}
	return strings.Join(groups, ksGroupSep) + ksGroupSep
}

func (h *ksLogHandler) Handle(_ context.Context, r slog.Record) error {
	rec := ksRecord{Time: r.Time, Level: r.Level, Msg: r.Message, Attrs: slices.Clone(h.attrs)}
	prefix := ksGroupPrefix(h.groups)
	r.Attrs(func(a slog.Attr) bool {
		rec.Attrs = ksFlatten(rec.Attrs, prefix, a)
		return true
	})
	h.sink.add(rec)
	return nil
}

func (h *ksLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	child := &ksLogHandler{sink: h.sink, groups: h.groups, attrs: slices.Clone(h.attrs)}
	prefix := ksGroupPrefix(h.groups)
	for _, a := range attrs {
		child.attrs = ksFlatten(child.attrs, prefix, a)
	}
	return child
}

func (h *ksLogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &ksLogHandler{sink: h.sink, groups: append(slices.Clone(h.groups), name), attrs: h.attrs}
}

// ksInstallLogs makes a recording handler the process default for the test and restores the default
// logger, and the standard library logger slog.SetDefault redirects, when the test ends.
func ksInstallLogs(t *testing.T) *ksLogSink {
	t.Helper()
	sink := &ksLogSink{}
	prev, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(&ksLogHandler{sink: sink}))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return sink
}

// ksNormRecord is a record after its volatile attributes were pinned and replaced by placeholders.
type ksNormRecord struct {
	Level slog.Level
	Msg   string
	Attrs []ksAttr
}

// ksWantKinds is the kind each known attribute of the provider audit records is logged with: the
// ids, the action and the result words as strings, the two counters as int64 (auditProvider callers
// pass key_rev as an int64 and revision as an int32, which slog stores as KindInt64).
var ksWantKinds = map[string]slog.Kind{
	"action": slog.KindString, "provider_id": slog.KindString, "actor_id": slog.KindString,
	"key_id": slog.KindString, "outcome": slog.KindString, "auth_result": slog.KindString,
	"tool_result": slog.KindString, "key_rev": slog.KindInt64, "revision": slog.KindInt64,
}

// ksNormalizeLogs checks the records one request wrote against the route's expectation, then
// replaces the volatile attributes by placeholders (keeping their kind) so the records of different
// keys can be compared. Order of the checks per record: level, message, time (inside the request
// window, then dropped), every attribute name (an unexpected name fails; so does a different order),
// then per attribute its kind, the action, and every volatile value against its known value. It
// reports false when the record set was not as expected.
func ksNormalizeLogs(c ksChecker, recs []ksRecord, want []ksLogWant, known map[string]string, start, end time.Time) ([]ksNormRecord, bool) {
	c.t.Helper()
	if len(recs) != len(want) {
		c.errorf("log parity: %d record(s) captured, want %d", len(recs), len(want))
		for _, r := range recs {
			c.errorf("log parity: unexpected record %q at level %s", r.Msg, r.Level)
		}
		return nil, false
	}
	ok := true
	out := make([]ksNormRecord, 0, len(recs))
	for i, r := range recs {
		w := want[i]
		if r.Level != slog.LevelInfo || r.Msg != "provider_audit" {
			c.errorf("log parity: record %d is %q at level %s, want provider_audit at INFO", i, r.Msg, r.Level)
			ok = false
		}
		if r.Time.IsZero() || r.Time.Before(start) || r.Time.After(end) {
			c.errorf("log parity: record %d time is outside the request window", i)
			ok = false
		}
		names, shown := make([]string, len(r.Attrs)), make([]string, len(r.Attrs))
		for j, a := range r.Attrs {
			names[j], shown[j] = a.Name, ksShowName(a.Name)
			if !slices.Contains(w.attrs, a.Name) {
				c.errorf("log parity: record %d has the unexpected attribute name %q", i, shown[j])
				ok = false
			}
		}
		if !slices.Equal(names, w.attrs) {
			c.errorf("log parity: record %d attribute names are %v, want %v", i, shown, w.attrs)
			ok = false
		}
		norm := ksNormRecord{Level: r.Level, Msg: r.Msg}
		for _, a := range r.Attrs {
			if wantKind, isKnown := ksWantKinds[a.Name]; isKnown && a.Kind != wantKind {
				c.errorf("log parity: record %d %s is logged as kind %s, want %s", i, ksShowName(a.Name), a.Kind, wantKind)
				ok = false
			}
			switch {
			case a.Name == "action":
				if a.Value != w.action {
					c.errorf("log parity: record %d action is %q, want %q", i, a.Value, w.action)
					ok = false
				}
			case known[a.Name] != "":
				if a.Value != known[a.Name] {
					c.errorf("log parity: record %d %s is %q, want %q", i, ksShowName(a.Name), a.Value, known[a.Name])
					ok = false
				}
				a.Value = "<" + a.Name + ">" // the kind stays: the parity compare checks it too
			}
			norm.Attrs = append(norm.Attrs, a)
		}
		out = append(out, norm)
	}
	return out, ok
}

// ksCompareLogs requires the records of one request to equal the plain-key request's records in
// count, level, message, attribute names, kinds and values.
func ksCompareLogs(c ksChecker, got, ref []ksNormRecord) {
	c.t.Helper()
	if len(got) != len(ref) {
		c.errorf("log parity: %d record(s), the plain key's request wrote %d", len(got), len(ref))
		return
	}
	for i := range got {
		g, r := got[i], ref[i]
		switch {
		case g.Level != r.Level:
			c.errorf("log parity: record %d level %s differs from the plain key's %s", i, g.Level, r.Level)
		case g.Msg != r.Msg:
			c.errorf("log parity: record %d message differs from the plain key's", i)
		case !slices.Equal(g.Attrs, r.Attrs):
			c.errorf("log parity: record %d attributes differ from the plain key's: %v vs %v", i, g.Attrs, r.Attrs)
		}
	}
}

// ksStrings collects every string and every object key of a decoded JSON value.
func ksStrings(v any, out []string) []string {
	switch x := v.(type) {
	case string:
		return append(out, x)
	case map[string]any:
		for k, e := range x {
			out = ksStrings(e, append(out, k))
		}
	case []any:
		for _, e := range x {
			out = ksStrings(e, out)
		}
	}
	return out
}

// ksScanResponse is the needle backstop over one response: its raw and decoded body and its
// headers.
func ksScanResponse(c ksChecker, rec *httptest.ResponseRecorder, header http.Header) {
	c.t.Helper()
	c.scan("the raw response body", rec.Body.String())
	var decoded any
	if json.Unmarshal(rec.Body.Bytes(), &decoded) == nil {
		for _, s := range ksStrings(decoded, nil) {
			c.scan("the decoded response body", s)
		}
	}
	for name, vals := range header {
		c.scan("a response header name", name)
		for _, v := range vals {
			c.scan("a response header value", v)
		}
	}
}

// ksScanLogs is the needle backstop over every captured log value.
func ksScanLogs(c ksChecker, recs []ksRecord) {
	c.t.Helper()
	for _, r := range recs {
		c.scan("a log message", r.Msg)
		c.scan("a log level", r.Level.String())
		for _, a := range r.Attrs {
			c.scan("a log attribute name", a.Name)
			c.scan("a log attribute value", a.Value)
		}
	}
}

// ksDef is one definition created for a case, with the create request its answers are checked against.
type ksDef struct {
	id  string
	req apitypes.ProviderCreateRequest
}

// ksCreateRequest is the create request of every definition: engine and protocol are spelled out so
// the expected values are the request's own.
func ksCreateRequest(name, base string) apitypes.ProviderCreateRequest {
	window := 200000
	return apitypes.ProviderCreateRequest{
		Name: name, Engine: "claude", Protocol: "anthropic_messages", BaseURL: base, AuthStyle: "bearer",
		ModelMap: apitypes.ModelMapDTO{
			Opus:   &apitypes.ModelEntryDTO{Model: "ks-opus"},
			Sonnet: &apitypes.ModelEntryDTO{Model: "ks-sonnet"},
			Haiku:  apitypes.ModelEntryDTO{Model: "ks-haiku", ContextWindow: &window},
		},
	}
}

// ksSide is the user side or the admin side of the API, over one fixture and its fake gateway.
type ksSide struct {
	admin bool
	f     providerFixture
	s     *sharedFx // admin side only
	gw    *fakeProviderGateway
	base  string
	actor uuid.UUID
}

func ksNewSide(t *testing.T, admin bool) *ksSide {
	t.Helper()
	if admin {
		s := newSharedFx(t, false)
		return &ksSide{admin: true, f: s.f, s: s, gw: s.gw, base: s.base, actor: s.admin.user}
	}
	f, gw, _ := probeFixture(t)
	return &ksSide{f: f, gw: gw, base: gw.srv.URL + "/anthropic", actor: f.user}
}

// create makes a keyless definition whose name comes from a fixed template of equal length (tag is
// one random value per run, idx a single digit), never from a key.
func (s *ksSide) create(t *testing.T, tag string, idx int) ksDef {
	t.Helper()
	req := ksCreateRequest(fmt.Sprintf("ks-%s-%d", tag, idx), s.base)
	if s.admin {
		body, err := json.Marshal(struct {
			apitypes.ProviderCreateRequest
			CredentialMode            string `json:"credential_mode"`
			AcknowledgeRecipientTrust bool   `json:"acknowledge_recipient_trust"`
		}{req, "operator_key", true})
		if err != nil {
			t.Fatalf("setup: marshal the create request: %v", err)
		}
		rec := s.s.adminDo(t, http.MethodPost, adminProvidersPath, string(body))
		if rec.Code != http.StatusCreated {
			t.Fatalf("setup: admin create = %d %s", rec.Code, rec.Body.String())
		}
		return ksDef{id: s.s.adoptOperator(t, rec).ID, req: req}
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("setup: marshal the create request: %v", err)
	}
	return ksDef{id: s.f.create(t, string(body)).ID, req: req}
}

// put sets the key: cookie-authenticated on both sides (the user key route and every admin write
// are cookie-only).
func (s *ksSide) put(t *testing.T, d ksDef, body string) *httptest.ResponseRecorder {
	t.Helper()
	if s.admin {
		return s.s.adminDo(t, http.MethodPut, opPath(d.id, "key"), body)
	}
	return cookieReq(t, s.f.router, http.MethodPut, "/api/me/providers/"+d.id+"/key", s.f.jwt, body)
}

// test runs the Test: Bearer on the user side, cookie on the admin side (cookie-only).
func (s *ksSide) test(t *testing.T, d ksDef) *httptest.ResponseRecorder {
	t.Helper()
	if s.admin {
		return s.s.adminDo(t, http.MethodPost, testRoute(d.id), "")
	}
	return bearerReqBody(s.f.router, http.MethodPost, "/api/me/providers/"+d.id+"/test", s.f.uzc, "")
}

// get and list are Bearer reads on both sides (a user token, an admin-read token).
func (s *ksSide) get(d ksDef) *httptest.ResponseRecorder {
	if s.admin {
		return bearerReqBody(s.f.router, http.MethodGet, opPath(d.id), s.s.uza, "")
	}
	return bearerReqBody(s.f.router, http.MethodGet, "/api/me/providers/"+d.id, s.f.uzc, "")
}

func (s *ksSide) list() *httptest.ResponseRecorder {
	if s.admin {
		return bearerReqBody(s.f.router, http.MethodGet, adminProvidersPath, s.s.uza, "")
	}
	return bearerReqBody(s.f.router, http.MethodGet, "/api/me/providers", s.f.uzc, "")
}

// knownLogValues is the volatile attributes' known values for a definition: the acting user, the
// created id, the custody row (the oracle for key_id and key_rev), revision 1 and the scripted
// probe outcome.
func (s *ksSide) knownLogValues(t *testing.T, d ksDef) map[string]string {
	t.Helper()
	known := map[string]string{
		"provider_id": d.id, "actor_id": s.actor.String(), "revision": "1",
		"auth_result": "ok", "tool_result": "passed", "outcome": "probed_recorded",
	}
	if s.admin {
		keyID, keyRev, _, ok := s.s.custody(t, d.id)
		if !ok {
			t.Fatalf("setup: no custody row for %s after a key was set", d.id)
		}
		known["key_id"], known["key_rev"] = keyID.String(), strconv.FormatInt(keyRev, 10)
	}
	return known
}

// ksTestRequests is how many gateway requests one body-less Test sends: the user route also checks
// the caller's resolved effort (issue #5112), the admin route needs an explicit level and sends none.
func ksTestRequests(route ksRoute) int {
	if route.admin() {
		return 2
	}
	return 3
}

// checkGateway pins what reached the fake gateway since before: nothing for a PUT, and for a Test
// exactly its probe requests (ksTestRequests), all carrying the stored key.
func (s *ksSide) checkGateway(c ksChecker, route ksRoute, key string, before int) {
	c.t.Helper()
	seen := s.gw.seenAuth()[before:]
	want := 0
	if route.isTest() {
		want = ksTestRequests(route)
	}
	if len(seen) != want {
		c.errorf("gateway: %d request(s) reached the gateway, want %d", len(seen), want)
		return
	}
	for _, a := range seen {
		if a != "Bearer "+key {
			c.errorf("gateway: a request carried an Authorization other than the stored key")
		}
	}
}

// ksResult is one request of the matrix, kept for the cross-key checks.
type ksResult struct {
	c          ksChecker
	rec        *httptest.ResponseRecorder
	header     http.Header
	start, end time.Time
	norm       []ksNormRecord
	normOK     bool
}

// runCase runs one key of the matrix on its own fresh definition and checks everything that does
// not need the other keys. A Test targets a definition keyed by exactly that one PUT.
func (s *ksSide) runCase(t *testing.T, sink *ksLogSink, route ksRoute, tag string, idx int, k ksKey) ksResult {
	t.Helper()
	c := newKsChecker(t, route.String()+"/"+k.label, k.key)
	d := s.create(t, tag, idx)
	if route.isTest() {
		if rec := s.put(t, d, ksPutBody(t, k.key)); rec.Code != http.StatusOK {
			c.fatalf("setup: the key PUT answered %d", rec.Code)
		}
	}
	before := len(s.gw.seenAuth())
	sink.reset()
	start := time.Now()
	var rec *httptest.ResponseRecorder
	if route.isTest() {
		rec = s.test(t, d)
	} else {
		rec = s.put(t, d, ksPutBody(t, k.key))
	}
	end := time.Now()
	logs := sink.take()
	if rec.Code != http.StatusOK {
		c.fatalf("status: answered %d: %s", rec.Code, rec.Body.String())
	}
	res := ksResult{c: c, rec: rec, header: ksHeaders(rec), start: start, end: end}
	ksCheckBody(c, route, d, rec, start, end, k.want)
	s.checkGateway(c, route, k.key, before)
	res.norm, res.normOK = ksNormalizeLogs(c, logs, route.wantLogs(), s.knownLogValues(t, d), start, end)
	ksScanResponse(c, rec, res.header)
	ksScanLogs(c, logs)
	return res
}

// ksRunMatrix is the five-key matrix of one route.
func ksRunMatrix(t *testing.T, route ksRoute) {
	t.Helper()
	side := ksNewSide(t, route.admin())
	sink := ksInstallLogs(t)
	tag := ksHex(t, 4)
	keys := ksKeys(t)
	results := make([]ksResult, len(keys))
	for i, k := range keys {
		results[i] = side.runCase(t, sink, route, tag, i, k)
	}
	ref := results[ksPlainIdx]
	for _, res := range results {
		ksCheckHeaders(res.c, res.header, ref.header, res.rec.Body.Len(), res.start, res.end)
		if res.normOK && ref.normOK {
			ksCompareLogs(res.c, res.norm, ref.norm)
		}
	}
}

func TestProviderKeyShapeWarningUserPutLiveDB(t *testing.T)   { ksRunMatrix(t, ksUserPut) }
func TestProviderKeyShapeWarningUserTestLiveDB(t *testing.T)  { ksRunMatrix(t, ksUserTest) }
func TestProviderKeyShapeWarningAdminPutLiveDB(t *testing.T)  { ksRunMatrix(t, ksAdminPut) }
func TestProviderKeyShapeWarningAdminTestLiveDB(t *testing.T) { ksRunMatrix(t, ksAdminTest) }

// TestProviderKeyShapeWarningPaddedPutLiveDB: a key pasted with surrounding spaces is advised on and
// stored trimmed, on both PUT routes: the advisory is computed from the trimmed key, and the stored
// key is the one a following Test sends to the gateway.
func TestProviderKeyShapeWarningPaddedPutLiveDB(t *testing.T) {
	for _, route := range []ksRoute{ksUserPut, ksAdminPut} {
		t.Run(route.String(), func(t *testing.T) {
			side := ksNewSide(t, route.admin())
			sink := ksInstallLogs(t)
			key := ksKeys(t)[0].key
			c := newKsChecker(t, route.String()+"/padded structural colon", key)
			d := side.create(t, ksHex(t, 4), 0)
			padded, err := json.Marshal(map[string]string{"key": "  " + key + "  "})
			if err != nil {
				t.Fatalf("setup: marshal the padded body: %v", err)
			}

			before := len(side.gw.seenAuth())
			sink.reset()
			start := time.Now()
			rec := side.put(t, d, string(padded))
			end := time.Now()
			logs := sink.take()
			if rec.Code != http.StatusOK {
				c.fatalf("status: the padded PUT answered %d: %s", rec.Code, rec.Body.String())
			}
			header := ksHeaders(rec)
			ksCheckBody(c, route, d, rec, start, end, ksStructural)
			side.checkGateway(c, route, key, before)
			ksNormalizeLogs(c, logs, route.wantLogs(), side.knownLogValues(t, d), start, end)
			ksScanResponse(c, rec, header)
			ksScanLogs(c, logs)

			// The stored key is the trimmed one: every probe request of a Test carries exactly it.
			before = len(side.gw.seenAuth())
			if tr := side.test(t, d); tr.Code != http.StatusOK {
				c.fatalf("setup: the follow-up Test answered %d: %s", tr.Code, tr.Body.String())
			}
			seen := side.gw.seenAuth()[before:]
			testRoute := ksUserTest
			if route.admin() {
				testRoute = ksAdminTest
			}
			if want := ksTestRequests(testRoute); len(seen) != want {
				c.fatalf("stored key: the follow-up Test sent %d gateway request(s), want %d", len(seen), want)
			}
			for _, a := range seen {
				if a != "Bearer "+key {
					c.errorf("stored key: a gateway request did not carry exactly the trimmed key")
				}
			}
		})
	}
}

// ksCheckNoWarning requires a read response to be a 200 that never mentions the advisory, anywhere,
// and leaks no needle.
func ksCheckNoWarning(c ksChecker, where string, rec *httptest.ResponseRecorder) {
	c.t.Helper()
	if rec.Code != http.StatusOK {
		c.errorf("status: %s answered %d", where, rec.Code)
		return
	}
	body := rec.Body.String()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		c.errorf("presence: %s is not a JSON object", where)
	}
	if _, ok := top[ksWarnMember]; ok || strings.Contains(body, ksWarnMember) {
		c.errorf("category: %s carries %s", where, ksWarnMember)
	}
	ksScanResponse(c, rec, ksHeaders(rec))
}

// ksWarningOf is the top-level key_shape_warning of a 200 body ("" when absent).
func ksWarningOf(rec *httptest.ResponseRecorder) string {
	var top struct {
		Warning string `json:"key_shape_warning"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &top)
	return top.Warning
}

// TestProviderKeyShapeWarningReadRoutesLiveDB: the advisory is a property of the save and the Test
// only. Once a structural key and a number-only key are saved and tested, the single reads and the
// lists of both sides never carry it.
func TestProviderKeyShapeWarningReadRoutesLiveDB(t *testing.T) {
	for _, admin := range []bool{false, true} {
		name := "user"
		if admin {
			name = "admin"
		}
		t.Run(name, func(t *testing.T) {
			side := ksNewSide(t, admin)
			tag := ksHex(t, 4)
			keys := ksKeys(t)
			for i, k := range []ksKey{keys[0], keys[2]} {
				c := newKsChecker(t, name+" reads/"+k.label, k.key)
				d := side.create(t, tag, i)
				// The same key is advised on at its save and its Test, so a read that stays silent is
				// silent about a key the API did advise on.
				if rec := side.put(t, d, ksPutBody(t, k.key)); rec.Code != http.StatusOK || ksWarningOf(rec) != k.want {
					c.fatalf("setup: the save answered %d without the %s category", rec.Code, k.want)
				}
				if rec := side.test(t, d); rec.Code != http.StatusOK || ksWarningOf(rec) != k.want {
					c.fatalf("setup: the Test answered %d without the %s category", rec.Code, k.want)
				}
				ksCheckNoWarning(c, "the single read", side.get(d))
				ksCheckNoWarning(c, "the list", side.list())
			}
		})
	}
}

// ksCheckRefusal requires a non-200 answer whose body is an error object: no probe, no provider and
// no advisory member, and no needle. want is the exact status, or 0 for any 4xx.
func ksCheckRefusal(c ksChecker, rec *httptest.ResponseRecorder, want int) {
	c.t.Helper()
	if (want != 0 && rec.Code != want) || (want == 0 && (rec.Code < 400 || rec.Code >= 500)) {
		c.errorf("status: the refusal answered %d (want %d, 0 meaning any 4xx)", rec.Code, want)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		c.errorf("presence: the refusal body is not a JSON object")
	}
	for name := range top {
		if name != "error" && name != "reason" {
			c.errorf("category: the refusal carries the unexpected member %q (no %s, probe or provider is allowed)", name, ksWarnMember)
		}
	}
	ksScanResponse(c, rec, ksHeaders(rec))
}

// TestProviderKeyShapeWarningNon200LiveDB: a key the API would advise on gets no advisory on a
// refusal. Deterministic triggers: the Test admission limiter (429, a slot occupied before the
// request, then freed to show the same key is advised on once admitted), a PUT onto a retired
// definition (a 4xx after the advisory was computed) and an admin PUT onto a per-user-key definition
// (409).
func TestProviderKeyShapeWarningNon200LiveDB(t *testing.T) {
	structural := ksKeys(t)[0]

	t.Run("user", func(t *testing.T) {
		side := ksNewSide(t, false)
		limiter := providers.NewProbeLimiter()
		side.f.h.providerProbeLimiter = limiter
		tag := ksHex(t, 4)
		c := newKsChecker(t, "user/"+structural.label, structural.key)

		d := side.create(t, tag, 0)
		if rec := side.put(t, d, ksPutBody(t, structural.key)); rec.Code != http.StatusOK {
			c.fatalf("setup: the key PUT answered %d", rec.Code)
		}
		release, _, _, ok := limiter.Acquire(side.f.user.String())
		if !ok {
			c.fatalf("setup: could not occupy the owner's probe slot")
		}
		rec := side.test(t, d)
		ksCheckRefusal(c, rec, http.StatusTooManyRequests)
		if got := providerReason(t, rec); got != "provider_probe_rate_limited" {
			c.errorf("status: the 429 reason is %q, want provider_probe_rate_limited", got)
		}
		release()
		if rec := side.test(t, d); rec.Code != http.StatusOK || ksWarningOf(rec) != ksStructural {
			c.errorf("category: the same key, once admitted, answered %d without %s", rec.Code, ksStructural)
		}

		retired := side.create(t, tag, 1)
		if rec := bearerReqBody(side.f.router, http.MethodPost, "/api/me/providers/"+retired.id+"/retire", side.f.uzc, ""); rec.Code != http.StatusOK {
			c.fatalf("setup: retire answered %d", rec.Code)
		}
		ksCheckRefusal(c, side.put(t, retired, ksPutBody(t, structural.key)), 0)
	})

	t.Run("admin", func(t *testing.T) {
		side := ksNewSide(t, true)
		limiter := providers.NewProbeLimiter()
		side.f.h.providerProbeLimiter = limiter
		tag := ksHex(t, 4)
		c := newKsChecker(t, "admin/"+structural.label, structural.key)

		d := side.create(t, tag, 0)
		if rec := side.put(t, d, ksPutBody(t, structural.key)); rec.Code != http.StatusOK {
			c.fatalf("setup: the key PUT answered %d", rec.Code)
		}
		release, _, _, ok := limiter.Acquire("admin-test:" + d.id)
		if !ok {
			c.fatalf("setup: could not occupy the definition's probe slot")
		}
		ksCheckRefusal(c, side.test(t, d), http.StatusTooManyRequests)
		release()
		if rec := side.test(t, d); rec.Code != http.StatusOK || ksWarningOf(rec) != ksStructural {
			c.errorf("category: the same key, once admitted, answered %d without %s", rec.Code, ksStructural)
		}

		perUser := side.s.createShared(t, "ks-"+tag+"-u", "bearer")
		ksCheckRefusal(c, side.put(t, ksDef{id: perUser.ID}, ksPutBody(t, structural.key)), http.StatusConflict)
	})
}

// ksThirdReadHook fires once, just before the third GetVisibleProviderForUse read on the handler's
// querier. In TestMyProvider those reads are the capture, the re-read before the dial and the reread
// after the evidence commit, so the hook runs between the evidence write and the response.
type ksThirdReadHook struct {
	store.DBTX
	mu     sync.Mutex
	reads  int
	fired  bool
	before func()
}

func (db *ksThirdReadHook) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "-- name: GetVisibleProviderForUse ") {
		db.mu.Lock()
		db.reads++
		fire := db.reads == 3 && !db.fired
		if fire {
			db.fired = true
		}
		db.mu.Unlock()
		if fire {
			db.before()
		}
	}
	return db.DBTX.QueryRow(ctx, sql, args...)
}

// ksTuple is the part of a provider row the Test's post-commit reread compares: the revision, the
// stored row and its enablement revision.
type ksTuple struct {
	revision int32
	row      pgtype.UUID
	enab     pgtype.Int8
}

func ksTupleOf(r providerRow) ksTuple {
	return ksTuple{revision: r.CurrentRevision, row: r.KeySecretID, enab: r.KeyEnablementRev}
}

// TestProviderTestBindsWarningToProbedTupleLiveDB: the Test's advisory describes the key that was
// probed. Between the evidence write and the reread the provider moves to a different tuple (the
// revision, the key row and the key enablement revision it was probed under) and Test evidence for the
// new tuple is written, so the reread shows current evidence for the wrong tuple. Three interleavings,
// each moving exactly one member of the tuple so that dropping any one comparison from the handler's
// gate is left standing by the other two cases: "rotation" replaces the key through the same key row
// (a higher enablement revision), "revision" edits the model map (a new revision, the same key row and
// enablement revision) and "key row" deletes the key and saves a plain one (a new key row, the same
// revision and, for a fresh row, the same enablement revision). Each answers the stale 409 with
// neither the advisory nor a probe, rather than the probed key's advisory next to another tuple's
// result.
func TestProviderTestBindsWarningToProbedTupleLiveDB(t *testing.T) {
	const editModelMap = `{"model_map":{"haiku":{"model":"h2"}}}`
	moves := []struct {
		name string
		// apply makes the interleaved change through the API; a non-empty result names the request that failed.
		apply func(t *testing.T, side *ksSide, d ksDef, plain string) string
		// onlyThis reports whether now differs from was in just the member this case moves.
		onlyThis func(was, now providerRow) bool
	}{
		{
			name: "rotation",
			apply: func(t *testing.T, side *ksSide, d ksDef, plain string) string {
				if rec := side.put(t, d, ksPutBody(t, plain)); rec.Code != http.StatusOK {
					return fmt.Sprintf("the rotation PUT answered %d", rec.Code)
				}
				return ""
			},
			onlyThis: func(was, now providerRow) bool {
				a, b := ksTupleOf(was), ksTupleOf(now)
				return b.revision == a.revision && b.row == a.row && a.enab.Valid && b.enab.Valid && b.enab.Int64 > a.enab.Int64
			},
		},
		{
			name: "revision",
			apply: func(t *testing.T, side *ksSide, d ksDef, _ string) string {
				if rec := bearerReqBody(side.f.router, http.MethodPatch, "/api/me/providers/"+d.id, side.f.uzc, editModelMap); rec.Code != http.StatusOK {
					return fmt.Sprintf("the model map edit answered %d: %s", rec.Code, rec.Body.String())
				}
				return ""
			},
			onlyThis: func(was, now providerRow) bool {
				a, b := ksTupleOf(was), ksTupleOf(now)
				return b.revision > a.revision && b.row == a.row && b.enab == a.enab
			},
		},
		{
			name: "key row",
			apply: func(t *testing.T, side *ksSide, d ksDef, plain string) string {
				if rec := cookieReq(t, side.f.router, http.MethodDelete, "/api/me/providers/"+d.id+"/key", side.f.jwt, ""); rec.Code != http.StatusNoContent {
					return fmt.Sprintf("the key delete answered %d: %s", rec.Code, rec.Body.String())
				}
				if rec := side.put(t, d, ksPutBody(t, plain)); rec.Code != http.StatusOK {
					return fmt.Sprintf("the replacement key PUT answered %d", rec.Code)
				}
				return ""
			},
			onlyThis: func(was, now providerRow) bool {
				a, b := ksTupleOf(was), ksTupleOf(now)
				return b.revision == a.revision && b.row != a.row && b.enab == a.enab
			},
		},
	}

	for _, m := range moves {
		t.Run(m.name, func(t *testing.T) {
			side := ksNewSide(t, false)
			f := side.f
			keys := ksKeys(t)
			probed, plain := keys[0].key, keys[ksPlainIdx].key
			c := newKsChecker(t, "user Test/"+m.name+" between the evidence write and the reread", probed)
			d := side.create(t, ksHex(t, 4), 0)
			if rec := side.put(t, d, ksPutBody(t, probed)); rec.Code != http.StatusOK {
				c.fatalf("setup: the key PUT answered %d", rec.Code)
			}

			fired := false
			hook := &ksThirdReadHook{DBTX: f.pool}
			hook.before = func() {
				fired = true
				ctx := context.Background()
				q := store.New(f.pool)
				params := store.GetVisibleProviderForUseParams{ID: uuid.MustParse(d.id), UserID: f.user}
				was, err := q.GetVisibleProviderForUse(ctx, params)
				if err != nil {
					c.errorf("setup: reading the probed tuple failed: %v", err)
					return
				}
				if msg := m.apply(t, side, d, plain); msg != "" {
					c.errorf("setup: %s", msg)
					return
				}
				now, err := q.GetVisibleProviderForUse(ctx, params)
				if err != nil || !now.KeySecretID.Valid || !now.KeyEnablementRev.Valid {
					c.errorf("setup: reading the new tuple failed: %v", err)
					return
				}
				if !m.onlyThis(was, now) {
					c.errorf("setup: the %s did not move exactly its own member of the tuple", m.name)
				}
				if err := q.UpsertProviderKeyTestResult(ctx, store.UpsertProviderKeyTestResultParams{
					ProviderID: now.ID, UserID: f.user, Revision: now.CurrentRevision,
					KeySecretID: uuid.UUID(now.KeySecretID.Bytes), KeyEnablementRev: now.KeyEnablementRev.Int64,
					AuthResult: "ok", ToolResult: pgtype.Text{String: "passed", Valid: true},
				}); err != nil {
					c.errorf("setup: writing evidence for the new tuple failed: %v", err)
					return
				}
				// Without the tuple gate the reread would be accepted: current evidence is visible.
				if again, err := q.GetVisibleProviderForUse(ctx, params); err != nil || !again.ProbeAuthResult.Valid {
					c.errorf("setup: the evidence written for the new tuple is not visible to the reread: %v", err)
				}
			}
			f.h.q = store.New(hook)

			before := len(side.gw.seenAuth())
			rec := side.test(t, d)
			if !fired {
				c.fatalf("setup: the Test never reached its third GetVisibleProviderForUse read")
			}
			seen := side.gw.seenAuth()[before:]
			if want := ksTestRequests(ksUserTest); len(seen) != want {
				c.errorf("gateway: the probed Test sent %d gateway request(s), want %d", len(seen), want)
			}
			for _, a := range seen {
				if a != "Bearer "+probed {
					c.errorf("gateway: a probe request did not carry the probed key")
				}
			}
			ksCheckRefusal(c, rec, http.StatusConflict)
		})
	}
}
