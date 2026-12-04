package store_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4921 (M1): the pure half of the evidence harness's planner-statistics proof. Everything
// here is a function of text (a statement, an ANALYZE VERBOSE notice, a STATS-RECORD line, a
// whole evidence log), so it compiles and runs in the untagged build, where its unit tests are
// the only callers the `unused` lint needs. The tagged harness (analytics_evidence_livedb_test.go
// and analytics_evidence_statscheck_livedb_test.go) is the only other caller; it adds the
// database reads.
//
// The mechanism, the limits and the recipe are documented in the header of
// analytics_evidence_livedb_test.go.

// evCoveredTables are the tables every pin analyzes and every phase records: the eight tables the
// input fingerprints cover (evFingerprintTables) plus forge_connections (the owner-accessible
// repo read) and run_usage (the fold behind run_usage_model_totals).
var evCoveredTables = []string{"runs", "users", "repos", "cross_checks", "run_reviews", "judge_skips",
	"recovery_custody_holds", "recovery_captures", "forge_connections", "run_usage"}

// evDesignatedColumn is, per large covered table, the ONE column whose statistics target is raised
// to buy a full-sample ANALYZE. No measured statement reads these columns, so the raised target
// changes no plan input beyond the sample size.
var evDesignatedColumn = map[string]string{
	"runs":         "issue_description",
	"run_usage":    "credential_epoch_ordinal",
	"cross_checks": "plan_md",
	"run_reviews":  "summary_md",
}

// evKnownViews are the two views the Reliability statements read. The text parser cannot expand a
// view, so the unit tests allow these names beside the covered tables; the harness expands them
// from the catalog (pg_depend and pg_rewrite) and holds the base tables they reach to the covered
// list.
var evKnownViews = []string{"run_outcome_classes", "run_usage_model_totals"}

// evCatalogRelations are the relations a measured statement may read without a record.
var evCatalogRelations = []string{"pg_catalog.pg_timezone_names", "pg_timezone_names"}

const (
	evStatsDefaultTarget = 100
	evStatsRowsPerTarget = 300
	evStatsMaxTarget     = 10000
)

// evNeededTarget returns the per-column statistics target a table of n rows (or blocks, whichever
// is larger) needs for ANALYZE to read every block and keep every live row: ANALYZE samples
// 300 * target rows. raise is false when the default target already covers n.
func evNeededTarget(n int64) (target int, raise bool, err error) {
	if n <= evStatsRowsPerTarget*evStatsDefaultTarget {
		return evStatsDefaultTarget, false, nil
	}
	t := (n + evStatsRowsPerTarget - 1) / evStatsRowsPerTarget
	if t > evStatsMaxTarget {
		return 0, true, fmt.Errorf("full-sample ANALYZE of %d rows or blocks needs statistics target %d, above the maximum %d", n, t, evStatsMaxTarget)
	}
	return int(t), true, nil
}

// evEffectiveTarget is the sampling target a designated column contributes: its own attstattarget
// when set, never below the default (default_statistics_target is asserted to be 100).
func evEffectiveTarget(designated int, set bool) int {
	if !set || designated < evStatsDefaultTarget {
		return evStatsDefaultTarget
	}
	return designated
}

// ---- ANALYZE VERBOSE ----

type evAnalyzeInfo struct {
	rel                                       string
	scanned, pages, live, dead, sample, total int64
}

var evAnalyzeRE = regexp.MustCompile(`^(?:INFO:\s+)?(?:"([^"]+)"|(\S+)): scanned (\d+) of (\d+) pages, containing (\d+) live rows and (\d+) dead rows; (\d+) rows in sample, (\d+) estimated total rows\s*$`)

// evParseAnalyzeNotice finds the one INFO line ANALYZE VERBOSE printed for table among the notices
// the pinning connection captured. The relation may be printed bare or schema-qualified. It fails
// closed: no line, more than one line, or a line that names scanned pages but does not parse is an
// error.
func evParseAnalyzeNotice(table string, notices []string) (evAnalyzeInfo, error) {
	var found []evAnalyzeInfo
	for _, n := range notices {
		for _, line := range strings.Split(n, "\n") {
			line = strings.TrimSpace(line)
			if !strings.Contains(line, "scanned") || !strings.Contains(line, "pages") {
				continue
			}
			m := evAnalyzeRE.FindStringSubmatch(line)
			if m == nil {
				return evAnalyzeInfo{}, fmt.Errorf("ANALYZE VERBOSE line for %s does not parse: %.200q", table, line)
			}
			rel := m[1]
			if rel == "" {
				rel = m[2]
			}
			base := rel[strings.LastIndex(rel, ".")+1:]
			if base != table {
				continue
			}
			info := evAnalyzeInfo{rel: rel}
			for i, dst := range []*int64{&info.scanned, &info.pages, &info.live, &info.dead, &info.sample, &info.total} {
				v, err := strconv.ParseInt(m[3+i], 10, 64)
				if err != nil {
					return evAnalyzeInfo{}, fmt.Errorf("ANALYZE VERBOSE line for %s: %w", table, err)
				}
				*dst = v
			}
			found = append(found, info)
		}
	}
	switch len(found) {
	case 0:
		return evAnalyzeInfo{}, fmt.Errorf("ANALYZE VERBOSE printed no scanned-pages line for %s (%d notices captured)", table, len(notices))
	case 1:
		return found[0], nil
	}
	return evAnalyzeInfo{}, fmt.Errorf("ANALYZE VERBOSE printed %d scanned-pages lines for %s", len(found), table)
}

// evVerifyAnalyze proves the ANALYZE read every block and kept every live row: scanned == pages ==
// the current block count, sample == live == the exact row count, and the estimate == the row count.
func evVerifyAnalyze(info evAnalyzeInfo, blocks, rows int64) error {
	var bad []string
	if info.scanned != info.pages || info.pages != blocks {
		bad = append(bad, fmt.Sprintf("pages scanned %d of %d, current blocks %d", info.scanned, info.pages, blocks))
	}
	if info.sample != info.live || info.live != rows {
		bad = append(bad, fmt.Sprintf("rows in sample %d, live rows %d, count(*) %d", info.sample, info.live, rows))
	}
	if info.total != rows {
		bad = append(bad, fmt.Sprintf("estimated total rows %d, count(*) %d", info.total, rows))
	}
	if len(bad) > 0 {
		return fmt.Errorf("%s: ANALYZE was not a full sample: %s", info.rel, strings.Join(bad, "; "))
	}
	return nil
}

// ---- SQL dependencies ----

type evSQLTok struct {
	kind byte // 'i' unquoted identifier or keyword (lower-cased), 'q' quoted identifier, 's' string, 'n' parameter or number, 'o' punctuation
	text string
}

func evIsIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func evIsDigit(c byte) bool { return c >= '0' && c <= '9' }

// evTokenizeSQL splits a statement into tokens, dropping comments and reducing string literals
// (single-quoted and dollar-quoted) to one opaque token, so a FROM inside a literal or a comment
// is never read as a relation.
func evTokenizeSQL(sql string) []evSQLTok {
	var out []evSQLTok
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			j := strings.Index(sql[i+2:], "*/")
			if j < 0 {
				i = n
			} else {
				i += j + 4
			}
		case c == '\'':
			i++
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out = append(out, evSQLTok{'s', ""})
		case c == '"':
			i++
			var b strings.Builder
			for i < n {
				if sql[i] == '"' {
					if i+1 < n && sql[i+1] == '"' {
						b.WriteByte('"')
						i += 2
						continue
					}
					i++
					break
				}
				b.WriteByte(sql[i])
				i++
			}
			out = append(out, evSQLTok{'q', b.String()})
		case c == '$' && i+1 < n && evIsDigit(sql[i+1]):
			j := i + 1
			for j < n && evIsDigit(sql[j]) {
				j++
			}
			out = append(out, evSQLTok{'n', sql[i:j]})
			i = j
		case c == '$':
			j := i + 1
			for j < n && (evIsIdentStart(sql[j]) || evIsDigit(sql[j])) {
				j++
			}
			if j < n && sql[j] == '$' {
				tag := sql[i : j+1]
				end := strings.Index(sql[j+1:], tag)
				if end < 0 {
					i = n
				} else {
					i = j + 1 + end + len(tag)
				}
				out = append(out, evSQLTok{'s', ""})
			} else {
				out = append(out, evSQLTok{'o', "$"})
				i++
			}
		case evIsIdentStart(c):
			j := i + 1
			for j < n && (evIsIdentStart(sql[j]) || evIsDigit(sql[j]) || sql[j] == '$') {
				j++
			}
			out = append(out, evSQLTok{'i', strings.ToLower(sql[i:j])})
			i = j
		case evIsDigit(c):
			j := i + 1
			for j < n && (evIsDigit(sql[j]) || sql[j] == '.') {
				j++
			}
			out = append(out, evSQLTok{'n', sql[i:j]})
			i = j
		case c == ':' && i+1 < n && sql[i+1] == ':':
			out = append(out, evSQLTok{'o', "::"})
			i += 2
		default:
			out = append(out, evSQLTok{'o', string(c)})
			i++
		}
	}
	return out
}

// evFromFuncs are the functions whose argument list uses the FROM keyword without naming a relation.
var evFromFuncs = map[string]bool{"extract": true, "substring": true, "trim": true, "overlay": true, "position": true}

// evNotFunc lists the keywords that can sit before a parenthesis without being a function call.
var evNotFunc = map[string]bool{"in": true, "exists": true, "any": true, "all": true, "some": true, "values": true, "as": true,
	"on": true, "and": true, "or": true, "not": true, "select": true, "from": true, "where": true, "over": true, "filter": true,
	"using": true, "between": true, "case": true, "when": true, "then": true, "else": true, "end": true, "cast": true, "array": true,
	"row": true, "join": true, "union": true, "with": true, "within": true, "group": true, "order": true, "by": true, "limit": true,
	"offset": true, "distinct": true, "like": true, "ilike": true, "is": true, "null": true, "similar": true, "at": true,
	"materialized": true, "lateral": true, "only": true, "intersect": true, "except": true, "having": true, "window": true,
	"returning": true, "rows": true, "ordinality": true, "partition": true, "recursive": true, "set": true, "into": true, "update": true}

// evReadName reads ident(.ident)* from toks[i:] and returns the parts joined by "." and the index
// after the name; ok is false when toks[i] is not an identifier.
func evReadName(toks []evSQLTok, i int) (name string, next int, ok bool) {
	if i >= len(toks) || (toks[i].kind != 'i' && toks[i].kind != 'q') {
		return "", i, false
	}
	parts := []string{toks[i].text}
	j := i + 1
	for j+1 < len(toks) && toks[j].kind == 'o' && toks[j].text == "." && (toks[j+1].kind == 'i' || toks[j+1].kind == 'q') {
		parts = append(parts, toks[j+1].text)
		j += 2
	}
	return strings.Join(parts, "."), j, true
}

// evCTENames collects the statement's own CTE names: an identifier introduced by WITH, RECURSIVE or
// a comma and followed by an optional column list, AS, an optional [NOT] MATERIALIZED and "(".
func evCTENames(toks []evSQLTok) map[string]bool {
	out := map[string]bool{}
	for i, t := range toks {
		if (t.kind != 'i' && t.kind != 'q') || i == 0 {
			continue
		}
		prev := toks[i-1]
		if (prev.kind != 'i' || (prev.text != "with" && prev.text != "recursive")) && (prev.kind != 'o' || prev.text != ",") {
			continue
		}
		j := i + 1
		if j < len(toks) && toks[j].kind == 'o' && toks[j].text == "(" {
			depth := 0
			for ; j < len(toks); j++ {
				if toks[j].kind == 'o' && toks[j].text == "(" {
					depth++
				} else if toks[j].kind == 'o' && toks[j].text == ")" {
					depth--
					if depth == 0 {
						j++
						break
					}
				}
			}
		}
		if j >= len(toks) || toks[j].kind != 'i' || toks[j].text != "as" {
			continue
		}
		j++
		if j < len(toks) && toks[j].kind == 'i' && toks[j].text == "not" {
			j++
		}
		if j < len(toks) && toks[j].kind == 'i' && toks[j].text == "materialized" {
			j++
		}
		if j < len(toks) && toks[j].kind == 'o' && toks[j].text == "(" {
			out[t.text] = true
		}
	}
	return out
}

// evScanSQL returns the relation identifiers a statement reads from FROM and JOIN items (minus its
// own CTE names, function calls and the FROM of IS DISTINCT FROM, EXTRACT and SUBSTRING) and the
// names it calls as functions. Both are sorted and unique. Schema-qualified names are kept
// qualified except for the public schema.
func evScanSQL(sql string) (rels, calls []string) {
	toks := evTokenizeSQL(sql)
	cte := evCTENames(toks)
	type frame struct{ inFrom, expect, funcFrom bool }
	stack := []frame{{}}
	relSet, callSet := map[string]bool{}, map[string]bool{}
	isKw := func(i int, kw string) bool {
		return i >= 0 && i < len(toks) && toks[i].kind == 'i' && toks[i].text == kw
	}
	isPunct := func(i int, p string) bool { return i >= 0 && i < len(toks) && toks[i].kind == 'o' && toks[i].text == p }
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		top := &stack[len(stack)-1]
		switch {
		case isPunct(i, "("):
			next := frame{}
			switch {
			case i > 0 && toks[i-1].kind == 'i' && evFromFuncs[toks[i-1].text]:
				next.funcFrom = true
			case top.expect:
				top.expect = false
				if !isKw(i+1, "select") && !isKw(i+1, "with") && !isKw(i+1, "values") && !isKw(i+1, "table") {
					next = frame{inFrom: true, expect: true}
				}
			}
			stack = append(stack, next)
		case isPunct(i, ")"):
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case isPunct(i, ","):
			if top.inFrom {
				top.expect = true
			}
		case isPunct(i, ";"):
			*top = frame{}
		case t.kind == 'i' || t.kind == 'q':
			if t.kind == 'i' {
				switch t.text {
				case "from":
					if isKw(i-1, "distinct") || top.funcFrom {
						continue
					}
					top.inFrom, top.expect = true, true
					continue
				case "join":
					top.inFrom, top.expect = true, true
					continue
				case "select", "where", "group", "order", "having", "limit", "offset", "union", "intersect", "except", "window", "fetch", "for", "returning":
					top.inFrom, top.expect = false, false
					continue
				case "on", "using":
					top.expect = false
					continue
				case "lateral", "only":
					continue
				case "table":
					// TABLE is reserved, so an unquoted "table" is the keyword, except as an alias
					// ("AS table"): the TABLE [ONLY] name command reads the named relation
					// (SELECT * FROM (TABLE runs) q, UNION TABLE x).
					if isKw(i-1, "as") {
						continue
					}
					k := i + 1
					if isKw(k, "only") {
						k++
					}
					if name, j, ok := evReadName(toks, k); ok && !isPunct(j, "(") {
						if !cte[name] {
							relSet[evNormalizeRel(name)] = true
						}
						top.expect = false
						i = j - 1
					}
					continue
				case "rows":
					if isKw(i+1, "from") {
						continue
					}
				}
			}
			name, j, _ := evReadName(toks, i)
			if i > 0 && isPunct(i-1, ".") {
				continue
			}
			isCall := isPunct(j, "(")
			// An alias or CTE name followed by a column list ("AS t(a, b)", "unnest(x) t(a)",
			// "WITH b(x) AS") is not a call.
			isAlias := isCall && (cte[name] || (i > 0 && (isKw(i-1, "as") || isPunct(i-1, ")"))))
			if top.expect {
				top.expect = false
				switch {
				case isCall:
					callSet[evNormalizeRel(name)] = true
				case !cte[name]:
					relSet[evNormalizeRel(name)] = true
				}
			} else if isCall && !isAlias && (t.kind != 'i' || !evNotFunc[t.text]) {
				callSet[evNormalizeRel(name)] = true
			}
			i = j - 1
		}
	}
	return evSortedKeys(relSet), evSortedKeys(callSet)
}

func evSortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// evNormalizeRel drops the public schema qualifier of a relation or function name, so
// "public.fn_outcome_kind" and "fn_outcome_kind" are one name before any catalog lookup.
func evNormalizeRel(name string) string { return strings.TrimPrefix(name, "public.") }

// evSplitCall splits a normalised call name into its schema qualifier ("" when unqualified) and the
// function name.
func evSplitCall(name string) (schema, ident string) {
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return "", name
	}
	return name[:i], name[i+1:]
}

// evSyntaxCalls are the SQL forms that read like a function call but have no pg_proc entry, so a
// call of one of these names is not an unresolved application function.
var evSyntaxCalls = map[string]bool{"coalesce": true, "greatest": true, "least": true, "nullif": true, "trim": true,
	"row": true, "rollup": true, "cube": true, "grouping": true, "sets": true, "system": true, "bernoulli": true,
	"xmlelement": true, "xmlforest": true, "xmlconcat": true, "xmlparse": true, "xmlpi": true, "xmlroot": true,
	"xmlserialize": true, "xmlexists": true, "xmltable": true, "json_array": true, "json_scalar": true, "json_serialize": true,
	"json_exists": true, "json_query": true, "json_value": true, "json_table": true, "json_objectagg": true,
	"json_arrayagg": true, "merge_action": true, "collation": true, "treat": true}

// evIsSyntaxCall reports whether name is one of evSyntaxCalls.
func evIsSyntaxCall(name string) bool { return evSyntaxCalls[name] }

// evOIDArray renders oids as a SQL oid[] expression (sorted, unique), the empty array included.
func evOIDArray(oids []int64) string {
	parts := make([]string, 0, len(oids))
	for _, o := range slices.Compact(slices.Sorted(slices.Values(oids))) {
		parts = append(parts, strconv.FormatInt(o, 10))
	}
	return "ARRAY[" + strings.Join(parts, ",") + "]::oid[]"
}

// evUnionSQLs is the statement set the schema record's closure is computed from: every statement of
// every phase (perPhase, visited in phase-name order) followed by the extra statements, each text
// once. The order is deterministic, so two sides that run the same statements digest the same set.
func evUnionSQLs(perPhase map[string][]string, extra []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(sqls []string) {
		for _, s := range sqls {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	for _, p := range slices.Sorted(maps.Keys(perPhase)) {
		add(perPhase[p])
	}
	add(extra)
	return out
}

// evOIDsWithin reports whether every oid of sub is in super.
func evOIDsWithin(sub, super []int64) bool {
	for _, o := range sub {
		if !slices.Contains(super, o) {
			return false
		}
	}
	return true
}

// evCheckStatsRows holds a pinned table's pg_stats rows to its analyzable columns, so a row hidden
// by privileges or row security cannot compare "none" with "none": an analyzed table with rows has
// one pg_stats column entry per non-dropped column. An empty table has none, or the full set an
// earlier ANALYZE left behind: ANALYZE of a table with no rows does not delete the old pg_statistic
// rows, so either is a visible state, and the pg_stats digests compare whichever it is.
func evCheckStatsRows(table string, statsColumns, columns, rows int64) error {
	ok := statsColumns == columns
	if rows == 0 {
		ok = ok || statsColumns == 0
	}
	if !ok {
		want := fmt.Sprintf("%d", columns)
		if rows == 0 {
			want = fmt.Sprintf("0 or %d", columns)
		}
		return fmt.Errorf("%s: pg_stats lists %d columns after the pin, the table has %d analyzable columns and %d rows (expected %s): a hidden or missing statistics row", table, statsColumns, columns, rows, want)
	}
	return nil
}

// evGate is the gate state of the Reliability phases: begin announces a phase before its body runs,
// pass records that its statistics check passed, and attempt counts one EXPLAIN, timing run,
// request or probe. An attempt made while an announced phase has not passed its gate is a violation,
// which makes a body that runs before its check (the check moved after the body) fail the run
// instead of passing on attempt counts alone. No announced phase (the Spend phases) is not gated.
type evGate struct {
	phase      string
	passed     bool
	attempts   map[string]int
	violations []string
}

func (g *evGate) begin(phase string) { g.phase, g.passed = phase, false }

// announced fails when phase is not the announced one: the call site did not announce the phase
// before its body.
func (g *evGate) announced(phase string) error {
	if g.phase != phase {
		return fmt.Errorf("phase %q entered while %q is announced: the phase was not announced before its body", phase, g.phase)
	}
	return nil
}

// pass marks the gate of phase passed; it fails when phase is not the announced one.
func (g *evGate) pass(phase string) error {
	if err := g.announced(phase); err != nil {
		return err
	}
	g.passed = true
	return nil
}

func (g *evGate) attempt() {
	if g.attempts == nil {
		g.attempts = map[string]int{}
	}
	g.attempts[g.phase]++
	if g.phase != "" && !g.passed {
		g.violations = append(g.violations, g.phase)
	}
}

func (g *evGate) end() { g.phase, g.passed = "", false }

// err reports the attempts made before their phase's gate passed.
func (g *evGate) err() error {
	if len(g.violations) == 0 {
		return nil
	}
	return fmt.Errorf("STATS-CHECK GATE: %d EXPLAINs, timings or requests started before the statistics gate of phase %s passed", len(g.violations), g.violations[0])
}

// evSQLDeps returns the relations a statement reads, sorted and unique: the FROM and JOIN
// identifiers minus the statement's own CTE names and function calls.
func evSQLDeps(sql string) []string {
	rels, _ := evScanSQL(sql)
	return rels
}

// evSQLCalls returns the names the statement calls as functions (candidates only: the harness
// keeps those that resolve to application functions in the catalog).
func evSQLCalls(sql string) []string {
	_, calls := evScanSQL(sql)
	return calls
}

// evUncoveredDeps returns the dependencies that are neither a covered table, a known view nor an
// allowed catalog relation.
func evUncoveredDeps(deps []string) []string {
	var out []string
	for _, d := range deps {
		if slices.Contains(evCoveredTables, d) || slices.Contains(evKnownViews, d) || slices.Contains(evCatalogRelations, d) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// ---- EXPLAIN (FORMAT JSON) documents ----

// evPlanNodes decodes an EXPLAIN (FORMAT JSON) document and returns every plan node, pre-order.
func evPlanNodes(raw []byte) ([]map[string]any, error) {
	var doc []map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		return nil, fmt.Errorf("decode EXPLAIN JSON: %v (%d documents)", err, len(doc))
	}
	root, _ := doc[0]["Plan"].(map[string]any)
	if root == nil {
		return nil, errors.New("EXPLAIN JSON has no Plan")
	}
	var out []map[string]any
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		out = append(out, n)
		kids, _ := n["Plans"].([]any)
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				walk(m)
			}
		}
	}
	walk(root)
	return out, nil
}

func evNodeStr(n map[string]any, k string) string { s, _ := n[k].(string); return s }

// evPlanRelations returns the relations and indexes a plan names, sorted and unique, leaving out
// the allowed catalog relations (evCatalogRelations: the timezone names the request path reads).
func evPlanRelations(raw []byte) (rels, indexes []string, err error) {
	nodes, err := evPlanNodes(raw)
	if err != nil {
		return nil, nil, err
	}
	relSet, idxSet := map[string]bool{}, map[string]bool{}
	for _, n := range nodes {
		if rel := evNodeStr(n, "Relation Name"); rel != "" && !slices.Contains(evCatalogRelations, rel) {
			relSet[rel] = true
		}
		if ix := evNodeStr(n, "Index Name"); ix != "" {
			idxSet[ix] = true
		}
	}
	return evSortedKeys(relSet), evSortedKeys(idxSet), nil
}

// evOnlySeqScanOn checks the plan of a write statement: below the ModifyTable node, exactly one
// scan of a relation exists and it is a plain Seq Scan of rel (no index, bitmap or index-only scan,
// no second scan of the table).
func evOnlySeqScanOn(raw []byte, rel string) error {
	nodes, err := evPlanNodes(raw)
	if err != nil {
		return err
	}
	var scans []string
	for _, n := range nodes {
		if evNodeStr(n, "Node Type") == "ModifyTable" {
			continue
		}
		if evNodeStr(n, "Relation Name") != "" || evNodeStr(n, "Index Name") != "" {
			scans = append(scans, evNodeStr(n, "Node Type")+" on "+evNodeStr(n, "Relation Name")+" "+evNodeStr(n, "Index Name"))
		}
	}
	if len(scans) != 1 || scans[0] != "Seq Scan on "+rel+" " {
		return fmt.Errorf("want exactly one Seq Scan on %s, the plan scans %q", rel, scans)
	}
	return nil
}

// ---- STATS-RECORD, STATS-COMPLETE, STATS-CHECK ----

// evStatsRecord is one compared planner-input record: a covered table, one of its indexes, the
// schema digest, the database collation or one planner-settings read.
type evStatsRecord struct {
	Phase  string            `json:"phase"`
	Kind   string            `json:"kind"`
	Name   string            `json:"name"`
	Err    string            `json:"err,omitempty"`
	Fields map[string]string `json:"fields,omitempty"`
}

const (
	evKindTable    = "table"
	evKindIndex    = "index"
	evKindSchema   = "schema"
	evKindDatabase = "database"
	evKindSetConn  = "settings-conn"
	evKindSetSnap  = "settings-snapshot"
)

// evSingletonKinds are the record kinds every phase carries exactly once (named by their kind).
var evSingletonKinds = []string{evKindSchema, evKindDatabase, evKindSetConn, evKindSetSnap}

func (r evStatsRecord) key() string { return r.Kind + "/" + r.Name }

func evRecordLine(r evStatsRecord) string {
	b, err := json.Marshal(r)
	if err != nil {
		// A map of strings cannot fail to marshal; keep the line parseable as an errored record.
		r = evStatsRecord{Phase: r.Phase, Kind: r.Kind, Name: r.Name, Err: "marshal: " + err.Error()}
		b, _ = json.Marshal(r)
	}
	return "STATS-RECORD " + string(b)
}

func evParseRecordLine(line string) (evStatsRecord, error) {
	var r evStatsRecord
	body, ok := strings.CutPrefix(strings.TrimSpace(line), "STATS-RECORD ")
	if !ok {
		return r, errors.New("not a STATS-RECORD line")
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return evStatsRecord{}, fmt.Errorf("STATS-RECORD json: %w", err)
	}
	if r.Phase == "" || r.Kind == "" {
		return evStatsRecord{}, errors.New("STATS-RECORD without phase or kind")
	}
	return r, nil
}

// evStatsComplete is the STATS-COMPLETE line: the covered tables and the indexes of those tables a
// phase's records must account for.
type evStatsComplete struct {
	Phase           string
	Tables, Indexes []string
}

var evCompleteRE = regexp.MustCompile(`^STATS-COMPLETE phase=(\S+) tables=\[([^\]]*)\] indexes=\[([^\]]*)\]\s*$`)

func evCompleteLine(c evStatsComplete) string {
	return fmt.Sprintf("STATS-COMPLETE phase=%s tables=[%s] indexes=[%s]", c.Phase, strings.Join(c.Tables, ","), strings.Join(c.Indexes, ","))
}

func evParseCompleteLine(line string) (evStatsComplete, error) {
	m := evCompleteRE.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return evStatsComplete{}, fmt.Errorf("unparseable STATS-COMPLETE line %.200q", line)
	}
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(s, ",")
	}
	return evStatsComplete{Phase: m[1], Tables: split(m[2]), Indexes: split(m[3])}, nil
}

// evRequiredFields are, per record kind, the compared planner inputs every non-errored record must
// carry. Equality only compares the fields present on either side, so a record that lost one of
// these on both sides (a renamed column in the record SQL, an edited log) would otherwise compare
// equal on less evidence than the proof claims.
var evRequiredFields = map[string][]string{
	evKindTable: {"reltuples", "relpages", "relallvisible", "reloptions", "blocks", "rows", "target_overrides", "pg_stats_rows",
		"pg_stats_legacy_md5", "pg_stats_full_md5", "pg_stats_ext_rows", "pg_stats_ext_md5", "pg_stats_ext_exprs_rows",
		"pg_stats_ext_exprs_md5", "layout_md5", "constraints_md5"},
	evKindIndex:    {"reltuples", "relpages", "reloptions", "target_overrides", "blocks", "size_bytes", "oid_rank", "expr_stats_md5", "def_md5"},
	evKindSchema:   {"views_rows", "views_md5", "functions_rows", "functions_md5"},
	evKindDatabase: {"datcollate", "datctype", "datlocprovider", "datlocale", "datcollversion", "encoding"},
	evKindSetConn:  evPlannerSettingFields,
	evKindSetSnap:  evPlannerSettingFields,
}

// evPlannerSettingFields are the planner inputs a settings record must carry (PostgreSQL 18 names).
var evPlannerSettingFields = []string{"block_size", "constraint_exclusion", "cpu_index_tuple_cost", "cpu_operator_cost",
	"cpu_tuple_cost", "cursor_tuple_fraction", "default_statistics_target", "effective_cache_size", "from_collapse_limit",
	"geqo", "geqo_threshold", "hash_mem_multiplier", "jit", "join_collapse_limit", "max_parallel_workers",
	"max_parallel_workers_per_gather", "max_worker_processes", "min_parallel_index_scan_size", "min_parallel_table_scan_size",
	"parallel_leader_participation", "parallel_setup_cost", "parallel_tuple_cost", "plan_cache_mode", "random_page_cost",
	"recursive_worktable_factor", "seq_page_cost", "server_version_num", "work_mem",
	"enable_async_append", "enable_bitmapscan", "enable_distinct_reordering", "enable_gathermerge",
	"enable_group_by_reordering", "enable_hashagg", "enable_hashjoin", "enable_incremental_sort", "enable_indexonlyscan",
	"enable_indexscan", "enable_material", "enable_memoize", "enable_mergejoin", "enable_nestloop", "enable_parallel_append",
	"enable_parallel_hash", "enable_partition_pruning", "enable_partitionwise_aggregate", "enable_partitionwise_join",
	"enable_presorted_aggregate", "enable_self_join_elimination", "enable_seqscan", "enable_sort", "enable_tidscan"}

// evCheckPin decides whether the statistics pin's connection may write: the throwaway marker must be
// proven on it (exactly one marker row, read without error) and its database identity
// (evDatabaseIdentitySQL) must equal the harness connection's.
func evCheckPin(marker int64, markerErr error, pinID string, pinErr error, harnessID string, harnessErr error) error {
	switch {
	case markerErr != nil:
		return fmt.Errorf("pin connection: the throwaway database marker is not proven: %w", markerErr)
	case marker != 1:
		return fmt.Errorf("pin connection: the throwaway database marker is not proven (%d marker rows, want 1)", marker)
	case pinErr != nil:
		return fmt.Errorf("pin connection identity: %w", pinErr)
	case harnessErr != nil:
		return fmt.Errorf("harness connection identity: %w", harnessErr)
	case pinID == "" || pinID != harnessID:
		return fmt.Errorf("the pin connection reached a different database (%q) than the harness connection (%q)", pinID, harnessID)
	}
	return nil
}

// evStaticCompleteness checks a phase's records against its STATS-COMPLETE line and the compiled-in
// covered list: the tables are exactly the covered list, every covered table and every listed
// index has exactly one record, every singleton kind appears once, no record is errored or
// outside the list, and every record carries its kind's required fields (evRequiredFields).
func evStaticCompleteness(recs []evStatsRecord, c evStatsComplete) []string {
	var fails []string
	if !slices.Equal(slices.Sorted(slices.Values(c.Tables)), slices.Sorted(slices.Values(evCoveredTables))) {
		fails = append(fails, fmt.Sprintf("STATS-COMPLETE tables %v differ from the covered list %v", c.Tables, evCoveredTables))
	}
	seen := map[string]int{}
	for _, r := range recs {
		seen[r.key()]++
		if r.Err != "" {
			fails = append(fails, fmt.Sprintf("record %s errored: %.160s", r.key(), r.Err))
			continue
		}
		for _, f := range evRequiredFields[r.Kind] {
			if _, ok := r.Fields[f]; !ok {
				fails = append(fails, fmt.Sprintf("record %s lacks required field %s", r.key(), f))
			}
		}
	}
	want := map[string]bool{}
	for _, t := range evCoveredTables {
		want[evKindTable+"/"+t] = true
	}
	for _, ix := range c.Indexes {
		want[evKindIndex+"/"+ix] = true
	}
	for _, k := range evSingletonKinds {
		want[k+"/"+k] = true
	}
	for _, k := range evSortedKeys(want) {
		switch seen[k] {
		case 1:
		case 0:
			fails = append(fails, "missing record "+k)
		default:
			fails = append(fails, fmt.Sprintf("duplicate record %s (%d)", k, seen[k]))
		}
	}
	for _, k := range evSortedKeys(seen) {
		if !want[k] {
			fails = append(fails, "record outside the covered list "+k)
		}
	}
	return fails
}

func evClip(s string) string {
	if len(s) > 72 {
		return s[:72] + "..."
	}
	return s
}

// evMaxStatsFailures bounds how many individual failures one comparison lists.
const evMaxStatsFailures = 20

// evCompareStatsRecords compares a reference record set with a local one: duplicate keys on either
// side, a record missing or extra, an errored record on either side and any compared-field
// difference. The phase label of a record is not compared.
func evCompareStatsRecords(ref, local []evStatsRecord) []string {
	var fails []string
	index := func(side string, recs []evStatsRecord) map[string]evStatsRecord {
		m := map[string]evStatsRecord{}
		for _, r := range recs {
			if _, dup := m[r.key()]; dup {
				fails = append(fails, fmt.Sprintf("%s side has a duplicate record %s", side, r.key()))
			}
			m[r.key()] = r
			if r.Err != "" {
				fails = append(fails, fmt.Sprintf("%s record %s errored: %.160s", side, r.key(), r.Err))
			}
		}
		return m
	}
	rm, lm := index("reference", ref), index("local", local)
	for _, k := range evSortedKeys(rm) {
		l, ok := lm[k]
		if !ok {
			fails = append(fails, "record missing locally: "+k)
			continue
		}
		r := rm[k]
		names := map[string]bool{}
		for f := range r.Fields {
			names[f] = true
		}
		for f := range l.Fields {
			names[f] = true
		}
		for _, f := range evSortedKeys(names) {
			rv, rok := r.Fields[f]
			lv, lok := l.Fields[f]
			if rok != lok || rv != lv {
				fails = append(fails, fmt.Sprintf("%s field %s differs: reference=%s local=%s", k, f, evClip(rv), evClip(lv)))
			}
		}
	}
	for _, k := range evSortedKeys(lm) {
		if _, ok := rm[k]; !ok {
			fails = append(fails, "record extra locally: "+k)
		}
	}
	if len(fails) > evMaxStatsFailures {
		more := len(fails) - evMaxStatsFailures
		fails = append(fails[:evMaxStatsFailures], fmt.Sprintf("... and %d more", more))
	}
	return fails
}

// evStatsCheckLine renders the STATS-CHECK line for a phase: PASS, FAIL (with the failures) or
// UNPAIRED (no reference was given).
func evStatsCheckLine(phase string, records int, fails []string, paired bool) string {
	switch {
	case len(fails) > 0:
		return fmt.Sprintf("STATS-CHECK FAIL phase=%s reasons=%s", phase, strings.Join(fails, " | "))
	case !paired:
		return fmt.Sprintf("STATS-CHECK UNPAIRED phase=%s records=%d", phase, records)
	}
	return fmt.Sprintf("STATS-CHECK PASS phase=%s records=%d", phase, records)
}

// ---- environment and tree identity ----

// evStatsEnvGuard refuses a statistics-reference knob unless the run is the Reliability phase on a
// retained seed: STATS_REF and STATS_ONLY need UZI_EVIDENCE_SPEND=0 and UZI_EVIDENCE_RESEED=0 (the
// Spend phase and a reseed both change planner inputs) and cannot be combined with
// UZI_EVIDENCE_RELIABILITY=0 (no phase would run, so no reference would be written or checked).
func evStatsEnvGuard(get func(string) string) error {
	if get("UZI_EVIDENCE_STATS_REF") == "" && get("UZI_EVIDENCE_STATS_ONLY") != "1" {
		return nil
	}
	if get("UZI_EVIDENCE_RELIABILITY") == "0" {
		return errors.New("UZI_EVIDENCE_STATS_REF and UZI_EVIDENCE_STATS_ONLY need the Reliability phase: UZI_EVIDENCE_RELIABILITY=0 skips it")
	}
	var bad []string
	if get("UZI_EVIDENCE_SPEND") != "0" {
		bad = append(bad, "UZI_EVIDENCE_SPEND=0")
	}
	if get("UZI_EVIDENCE_RESEED") != "0" {
		bad = append(bad, "UZI_EVIDENCE_RESEED=0")
	}
	if len(bad) > 0 {
		return fmt.Errorf("UZI_EVIDENCE_STATS_REF and UZI_EVIDENCE_STATS_ONLY need %s", strings.Join(bad, " and "))
	}
	return nil
}

// evSelfTestEnvGuard refuses to run the phase-gate self-test (TestAnalyticsEvidenceStatsCheckLiveDB)
// with a knob of a real evidence run set: a reference or measured run (UZI_EVIDENCE_STATS_REF,
// UZI_EVIDENCE_STATS_ONLY) or a retained seed (UZI_EVIDENCE_KEEP=1). The self-test reseeds, which
// truncates the retained seed, and changes the index set of the database it runs on.
func evSelfTestEnvGuard(get func(string) string) error {
	var set []string
	for _, k := range []string{"UZI_EVIDENCE_STATS_REF", "UZI_EVIDENCE_STATS_ONLY"} {
		if get(k) != "" {
			set = append(set, k)
		}
	}
	if get("UZI_EVIDENCE_KEEP") == "1" {
		set = append(set, "UZI_EVIDENCE_KEEP=1")
	}
	if len(set) > 0 {
		return fmt.Errorf("the phase-gate self-test reseeds and would damage a real evidence run or retained seed; unset %s and run it on a throwaway database of its own", strings.Join(set, ", "))
	}
	return nil
}

// evParseTree parses the export root's .evidence-tree file: key=value lines naming the commit the
// export was made from (git get-tar-commit-id), the overlay's sha256 and the database image digest.
func evParseTree(content string) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("unparseable .evidence-tree line %.100q", line)
		}
		out[k] = v
	}
	for _, k := range []string{"commit", "overlay_sha256", "image_digest"} {
		if out[k] == "" {
			return nil, fmt.Errorf(".evidence-tree lacks %s", k)
		}
	}
	return out, nil
}

// evFindTree reads the .evidence-tree file of the export root and parses it. The export root is the
// parent of the api module directory, the first directory at or above dir that holds a go.mod; no
// other directory is searched, so a stale file in some further ancestor is never adopted.
func evFindTree(dir string) (map[string]string, error) {
	d := dir
	for {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			p := filepath.Join(filepath.Dir(d), ".evidence-tree")
			b, rerr := os.ReadFile(p) //nolint:gosec // G304: reads the fixed .evidence-tree file name beside the module directory the test binary runs from.
			if rerr != nil {
				return nil, fmt.Errorf("read %s (the parent of the module directory %s): %w", p, d, rerr)
			}
			return evParseTree(string(b))
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, fmt.Errorf("no go.mod at or above %s, so no export root to read .evidence-tree from", dir)
		}
		d = parent
	}
}

func evTreeLine(tree map[string]string) string {
	return fmt.Sprintf("EVIDENCE-TREE commit=%s overlay_sha256=%s image_digest=%s", tree["commit"], tree["overlay_sha256"], tree["image_digest"])
}

// ---- evidence log parsing ----

// evStatsCheck is one STATS-CHECK line; records is its records= count, -1 when the line has none.
type evStatsCheck struct {
	verdict, phase string
	records        int
}

type evShapeLine struct{ key, sql, args, tree string }

// evLogRun is what the comparator and the reference check read from one evidence log.
type evLogRun struct {
	envLines, treeLines, markers int
	env, tree                    map[string]string
	records                      map[string][]evStatsRecord
	unparsedRecords              []string
	complete                     map[string][]evStatsComplete
	checks                       []evStatsCheck
	inventory                    map[string][]string
	shapes                       map[string][]evShapeLine
	timings, requests            []string
}

var (
	evEnvKVRE     = regexp.MustCompile(`(\w+)=(\S*)`)
	evTreeKVRE    = regexp.MustCompile(`(\w+)=(\S*)`)
	evCheckRE     = regexp.MustCompile(`^STATS-CHECK (PASS|FAIL|UNPAIRED) phase=(\S+)(?: records=(\d+))?(?:\s|$)`)
	evInventoryRE = regexp.MustCompile(`^PLAN-SHAPE-INVENTORY group=(\S+) key=(\S+)\s*$`)
	evShapeRE     = regexp.MustCompile(`^PLAN-SHAPE group=(\S+) key=(\S+) workload=\S+ stmt=\S+ mode=\S+ sql=(\S+) args=(\S*) tree=(.*)$`)
)

// evParseEvidenceLog reads the lines the harness writes to UZI_EVIDENCE_LOG. Lines are matched at
// their start; anything else (t.Log prefixes, progress text) is ignored.
func evParseEvidenceLog(text string) *evLogRun {
	run := &evLogRun{records: map[string][]evStatsRecord{}, complete: map[string][]evStatsComplete{},
		inventory: map[string][]string{}, shapes: map[string][]evShapeLine{}}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "EVIDENCE-ENV "):
			run.envLines++
			run.env = map[string]string{}
			for _, m := range evEnvKVRE.FindAllStringSubmatch(strings.TrimPrefix(line, "EVIDENCE-ENV "), -1) {
				run.env[m[1]] = m[2]
			}
		case strings.HasPrefix(line, "EVIDENCE-TREE "):
			run.treeLines++
			run.tree = map[string]string{}
			for _, m := range evTreeKVRE.FindAllStringSubmatch(strings.TrimPrefix(line, "EVIDENCE-TREE "), -1) {
				run.tree[m[1]] = m[2]
			}
		case line == "EVIDENCE-RUN COMPLETE":
			run.markers++
		case strings.HasPrefix(line, "STATS-RECORD "):
			r, err := evParseRecordLine(line)
			if err != nil {
				run.unparsedRecords = append(run.unparsedRecords, err.Error())
				continue
			}
			run.records[r.Phase] = append(run.records[r.Phase], r)
		case strings.HasPrefix(line, "STATS-COMPLETE "):
			c, err := evParseCompleteLine(line)
			if err != nil {
				run.unparsedRecords = append(run.unparsedRecords, err.Error())
				continue
			}
			run.complete[c.Phase] = append(run.complete[c.Phase], c)
		case strings.HasPrefix(line, "STATS-CHECK "):
			if m := evCheckRE.FindStringSubmatch(line); m != nil {
				n := -1
				if m[3] != "" {
					if v, err := strconv.Atoi(m[3]); err == nil {
						n = v
					}
				}
				run.checks = append(run.checks, evStatsCheck{verdict: m[1], phase: m[2], records: n})
			} else {
				run.unparsedRecords = append(run.unparsedRecords, fmt.Sprintf("unparseable STATS-CHECK line %.100q", line))
			}
		case strings.HasPrefix(line, "PLAN-SHAPE-INVENTORY "):
			if m := evInventoryRE.FindStringSubmatch(line); m != nil {
				run.inventory[m[1]] = append(run.inventory[m[1]], m[2])
			}
		case strings.HasPrefix(line, "PLAN-SHAPE "):
			if m := evShapeRE.FindStringSubmatch(line); m != nil {
				run.shapes[m[1]] = append(run.shapes[m[1]], evShapeLine{key: m[2], sql: m[3], args: m[4], tree: m[5]})
			}
		case strings.HasPrefix(line, "TIMING "):
			run.timings = append(run.timings, line)
		case strings.HasPrefix(line, "REQUEST "):
			run.requests = append(run.requests, line)
		}
	}
	return run
}

// evValidateReference checks a reference log before a paired run uses it: exactly one run (one
// EVIDENCE-ENV, one tree line, one complete marker) with SPEND=0 and RESEED=0, and the same ONLY,
// REL_INDEX, overlay hash and image digest as this run.
func evValidateReference(ref *evLogRun, local, localTree map[string]string) []string {
	var fails []string
	if ref.envLines != 1 || ref.markers != 1 || ref.treeLines != 1 {
		fails = append(fails, fmt.Sprintf("the reference must hold exactly one run (EVIDENCE-ENV %d, EVIDENCE-TREE %d, EVIDENCE-RUN COMPLETE %d)", ref.envLines, ref.treeLines, ref.markers))
		return fails
	}
	if len(ref.unparsedRecords) > 0 {
		fails = append(fails, "reference has unparseable lines: "+ref.unparsedRecords[0])
	}
	for _, k := range []string{"SPEND", "RESEED"} {
		if ref.env[k] != "0" {
			fails = append(fails, fmt.Sprintf("reference %s=%q, want the literal 0", k, ref.env[k]))
		}
	}
	for _, k := range []string{"ONLY", "REL_INDEX"} {
		if ref.env[k] != local[k] {
			fails = append(fails, fmt.Sprintf("reference %s=%q, this run %q", k, ref.env[k], local[k]))
		}
	}
	for _, k := range []string{"overlay_sha256", "image_digest"} {
		if ref.tree[k] != localTree[k] {
			fails = append(fails, fmt.Sprintf("reference %s=%q, this run %q", k, ref.tree[k], localTree[k]))
		}
	}
	return fails
}

// ---- cross-side comparator ----

const (
	evCompareRepeat     = "repeat"
	evCompareHistorical = "historical"
)

// evPhases are the phases a measured run enters, in order.
var evPhases = []string{"rel-base", "sup-base", "rel-idx", "rel-final"}

// evCompareResult carries the verdict: Failures empty means the two logs are comparable, and then
// Side holds the side-by-side TIMING and REQUEST lines.
type evCompareResult struct {
	Failures []string
	Side     []string
}

func (r *evCompareResult) fail(format string, a ...any) {
	r.Failures = append(r.Failures, fmt.Sprintf(format, a...))
}

// evCompareEvidence decides whether two measured evidence logs are a valid pair. mode repeat takes
// two runs of one tree (expect: one commit); historical takes a candidate (a) and a base (b) tree
// (expect: candidate commit, base commit). The statistics proof is checked first and is fatal: no
// timing line is reported unless the whole comparison is clean.
func evCompareEvidence(textA, textB, mode string, expect []string) evCompareResult {
	var res evCompareResult
	if mode != evCompareRepeat && mode != evCompareHistorical {
		res.fail("UZI_EVIDENCE_COMPARE_MODE=%q, want repeat or historical", mode)
		return res
	}
	want := 1
	if mode == evCompareHistorical {
		want = 2
	}
	if len(expect) != want {
		res.fail("UZI_EVIDENCE_COMPARE_EXPECT has %d commits, mode %s needs %d", len(expect), mode, want)
		return res
	}
	a, b := evParseEvidenceLog(textA), evParseEvidenceLog(textB)
	expA, expB := expect[0], expect[len(expect)-1]
	sides := []struct {
		name string
		run  *evLogRun
		exp  string
	}{{"a", a, expA}, {"b", b, expB}}
	for _, s := range sides {
		evCheckSidePrereqs(&res, s.name, s.run, s.exp)
	}
	if len(res.Failures) > 0 {
		return res
	}
	evCheckSidesEqual(&res, a, b, mode, expect)
	if len(res.Failures) > 0 {
		return res
	}
	phases := []string{"rel-base", "rel-idx", "rel-final"}
	supSides := map[string]bool{"a": true, "b": mode == evCompareRepeat}
	for _, s := range sides {
		ph := slices.Clone(phases)
		if supSides[s.name] {
			ph = append(ph, "sup-base")
		}
		evCheckSideStats(&res, s.name, s.run, ph, !supSides[s.name])
	}
	if len(res.Failures) > 0 {
		return res
	}
	for _, p := range evPhases {
		if p == "sup-base" && mode == evCompareHistorical {
			continue
		}
		if f := evCompareStatsRecords(a.records[p], b.records[p]); len(f) > 0 {
			res.fail("phase %s: the two sides' records differ: %s", p, strings.Join(f, "; "))
		}
	}
	if len(res.Failures) > 0 {
		return res
	}
	evCheckShapes(&res, a, b, mode)
	if len(res.Failures) > 0 {
		return res
	}
	evCheckObservations(&res, a, b, mode)
	if len(res.Failures) > 0 {
		return res
	}
	// Two separate runs never record identical timings, so identical TIMING and REQUEST lines are
	// one run given twice (the same path, a copy, or a copy with an edit elsewhere) and prove no
	// repeatability. The label is compared stripped (evObsNorm) and the lines sorted (evObsNormAll), so a
	// relabelled or reordered copy is still one run.
	if slices.Equal(evObsNormAll(a.timings), evObsNormAll(b.timings)) && slices.Equal(evObsNormAll(a.requests), evObsNormAll(b.requests)) {
		res.fail("the two logs carry identical TIMING and REQUEST lines: a %s comparison needs two separate runs, not one run given twice", mode)
		return res
	}
	res.Side = evSideBySide(a, b)
	return res
}

func evCheckSidePrereqs(res *evCompareResult, name string, run *evLogRun, expectCommit string) {
	if run.envLines != 1 || run.markers != 1 || run.treeLines != 1 {
		res.fail("side %s must be exactly one run: EVIDENCE-ENV %d, EVIDENCE-TREE %d, EVIDENCE-RUN COMPLETE %d", name, run.envLines, run.treeLines, run.markers)
		return
	}
	if len(run.unparsedRecords) > 0 {
		res.fail("side %s has an unparseable statistics line: %s", name, run.unparsedRecords[0])
	}
	for k, want := range map[string]string{"SPEND": "0", "RESEED": "0", "ONLY": ""} {
		if run.env[k] != want {
			res.fail("side %s: %s=%q, want %q", name, k, run.env[k], want)
		}
	}
	if run.env["REL_INDEX"] == "0" {
		res.fail("side %s: REL_INDEX=0 skips the candidate-index phases", name)
	}
	if run.env["STATS_ONLY"] == "1" {
		res.fail("side %s is a stats-only run, not a measured run", name)
	}
	if h := run.env["STATS_REF_SHA256"]; h == "" || h == "none" {
		res.fail("side %s ran without a statistics reference (STATS_REF_SHA256=%q)", name, h)
	}
	if got := run.tree["commit"]; got != expectCommit {
		res.fail("side %s ran commit %q, expected %q", name, got, expectCommit)
	}
}

func evCheckSidesEqual(res *evCompareResult, a, b *evLogRun, mode string, expect []string) {
	for _, k := range []string{"REL_INDEX", "RUNS", "MODES", "KEEP", "STATS_REF_SHA256"} {
		if a.env[k] != b.env[k] {
			res.fail("%s differs between the sides: a=%q b=%q", k, a.env[k], b.env[k])
		}
	}
	for _, k := range []string{"overlay_sha256", "image_digest"} {
		if a.tree[k] != b.tree[k] {
			res.fail("%s differs between the sides: a=%q b=%q", k, a.tree[k], b.tree[k])
		}
	}
	if mode == evCompareHistorical && expect[0] == expect[1] {
		res.fail("historical comparison needs two different commits, both are %q", expect[0])
	}
}

// evCheckSideStats checks one side's statistics proof for the required phases: exactly one PASS
// check, one STATS-COMPLETE and a statically complete record set; and no FAIL or UNPAIRED check at
// all. noSup asserts the side carries nothing of the sup-base phase.
func evCheckSideStats(res *evCompareResult, name string, run *evLogRun, phases []string, noSup bool) {
	pass := map[string]int{}
	passRecords := map[string]int{}
	for _, c := range run.checks {
		if c.verdict == "PASS" {
			pass[c.phase]++
			passRecords[c.phase] = c.records
			continue
		}
		res.fail("side %s: STATS-CHECK %s phase=%s", name, c.verdict, c.phase)
	}
	for _, p := range phases {
		if pass[p] != 1 {
			res.fail("side %s: %d STATS-CHECK PASS lines for phase %s, want 1", name, pass[p], p)
		} else if passRecords[p] < 0 {
			res.fail("side %s: STATS-CHECK PASS phase=%s carries no whole records= count", name, p)
		} else if got := len(run.records[p]); passRecords[p] != got {
			// The PASS line counts the records the phase logged; a shorter record list is not the
			// set that passed.
			res.fail("side %s: STATS-CHECK PASS phase=%s reports records=%d, the log carries %d", name, p, passRecords[p], got)
		}
		comp := run.complete[p]
		if len(comp) != 1 {
			res.fail("side %s: %d STATS-COMPLETE lines for phase %s, want 1", name, len(comp), p)
			continue
		}
		for _, f := range evStaticCompleteness(run.records[p], comp[0]) {
			res.fail("side %s phase %s: %s", name, p, f)
		}
	}
	for p := range pass {
		if !slices.Contains(phases, p) {
			res.fail("side %s: unexpected STATS-CHECK PASS for phase %s", name, p)
		}
	}
	if noSup && (len(run.records["sup-base"]) > 0 || len(run.complete["sup-base"]) > 0 || len(run.inventory["sup-base"]) > 0 || len(run.shapes["sup-base"]) > 0) {
		res.fail("side %s carries sup-base evidence but the mode expects none", name)
	}
}

// evCheckShapes validates the inventories and the PLAN-SHAPE lines of both sides and compares the
// shared keys.
func evCheckShapes(res *evCompareResult, a, b *evLogRun, mode string) {
	groups := []string{"rel-base", "rel-idx"}
	if mode == evCompareRepeat {
		groups = append(groups, "sup-base")
	}
	check := func(name string, run *evLogRun, group string) map[string]evShapeLine {
		inv := run.inventory[group]
		if len(inv) == 0 {
			res.fail("side %s: the %s workload group is empty", name, group)
			return nil
		}
		invSet := map[string]bool{}
		for _, k := range inv {
			if invSet[k] {
				res.fail("side %s group %s: duplicate inventory key %s", name, group, k)
			}
			invSet[k] = true
		}
		got := map[string]evShapeLine{}
		counts := map[string]int{}
		for _, s := range run.shapes[group] {
			counts[s.key]++
			got[s.key] = s
		}
		for _, k := range evSortedKeys(invSet) {
			if counts[k] != 1 {
				res.fail("side %s group %s: %d PLAN-SHAPE lines for inventory key %s, want 1", name, group, counts[k], k)
			}
		}
		for _, k := range evSortedKeys(counts) {
			if !invSet[k] {
				res.fail("side %s group %s: PLAN-SHAPE key %s is not in the inventory", name, group, k)
			}
		}
		return got
	}
	for _, g := range groups {
		sa, sb := check("a", a, g), check("b", b, g)
		if !slices.Equal(slices.Sorted(slices.Values(a.inventory[g])), slices.Sorted(slices.Values(b.inventory[g]))) {
			res.fail("group %s: the two sides' inventories differ", g)
			continue
		}
		for _, k := range evSortedKeys(sa) {
			x, y := sa[k], sb[k]
			switch {
			case x.sql != y.sql || x.args != y.args:
				res.fail("group %s key %s: statement text or arguments differ (sql %s/%s args %s/%s)", g, k, x.sql, y.sql, x.args, y.args)
			case x.tree != y.tree:
				res.fail("group %s key %s: plan trees differ: a=%s b=%s", g, k, x.tree, y.tree)
			}
		}
	}
	if mode == evCompareHistorical {
		// The candidate's supporting evidence is checked on its own: the base tree carries none.
		check("a", a, "sup-base")
	}
}

// evCheckObservations refuses a side whose TIMING or REQUEST lines are incomplete, so a log that
// lost its measurements never yields a clean comparison. Every line must carry the measurement
// fields its writer emits, and MODES must not repeat a mode. TIMING: measure logs one line per
// workload and timing mode (EVIDENCE-ENV MODES) under its phase, and the supporting workloads
// (inventory group sup-base) are timed under phase rel-base; the expected lines follow from the
// side's own inventory, so both sides omitting the same line still fails. REQUEST: the request
// specs are not in the log, so each side needs at least one reliability request at rel-base and,
// where the side carries supporting evidence, at least one supporting-only request (workload
// rel-<spec>-only); the reliability request sets must match across sides, and in repeat mode the
// supporting ones too. In historical mode the base side carries no supporting evidence, so no
// supporting-only request either (the same exception evCheckShapes makes).
func evCheckObservations(res *evCompareResult, a, b *evLogRun, mode string) {
	type reqSets struct{ rel, sup map[string]bool }
	check := func(name string, run *evLogRun, sup bool) reqSets {
		modes := strings.Split(run.env["MODES"], ",")
		if slices.Contains(modes, "") {
			res.fail("side %s: EVIDENCE-ENV MODES=%q names no timing mode", name, run.env["MODES"])
		}
		// A repeated mode would raise every expected count, so duplicated TIMING lines would match.
		seenMode := map[string]bool{}
		for _, m := range modes {
			if seenMode[m] {
				res.fail("side %s: EVIDENCE-ENV MODES=%q repeats timing mode %q", name, run.env["MODES"], m)
			}
			seenMode[m] = true
		}
		groups := map[string]string{"rel-base": "rel-base", "rel-idx": "rel-idx"}
		if sup {
			groups["sup-base"] = "rel-base"
		}
		want := map[string]int{}
		for _, g := range evSortedKeys(groups) {
			seen := map[string]bool{}
			for _, k := range run.inventory[g] {
				w, _, _ := strings.Cut(k, "/")
				if seen[w] {
					continue
				}
				seen[w] = true
				for _, m := range modes {
					want["TIMING "+groups[g]+" "+w+" mode="+m]++
				}
			}
		}
		got := map[string]int{}
		for _, l := range run.timings {
			k, ok := evObsKey(l)
			if !ok {
				res.fail("side %s: unparseable TIMING line %.100q", name, l)
				continue
			}
			if !evTimingMeasureRE.MatchString(l) {
				res.fail("side %s: TIMING line without its measurements: %.100q", name, l)
			}
			got[k]++
		}
		for _, k := range evSortedKeys(want) {
			if got[k] != want[k] {
				res.fail("side %s: %d lines %q, want %d", name, got[k], k, want[k])
			}
		}
		for _, k := range evSortedKeys(got) {
			if want[k] == 0 {
				res.fail("side %s: unexpected timing line %q (no such workload in the inventory)", name, k)
			}
		}
		rs := reqSets{rel: map[string]bool{}, sup: map[string]bool{}}
		for _, l := range run.requests {
			k, ok := evObsKey(l)
			if !ok {
				res.fail("side %s: unparseable REQUEST line %.100q", name, l)
				continue
			}
			if !evRequestMeasureRE.MatchString(l) {
				res.fail("side %s: REQUEST line without its measurements: %.100q", name, l)
			}
			k = strings.TrimPrefix(k, "REQUEST ")
			set := rs.rel
			if strings.HasSuffix(k, "-only") {
				set = rs.sup
			}
			if set[k] {
				res.fail("side %s: duplicate REQUEST line for %s", name, k)
			}
			set[k] = true
		}
		hasBase := false
		for k := range rs.rel {
			hasBase = hasBase || strings.HasPrefix(k, "rel-base ")
		}
		if !hasBase {
			res.fail("side %s: no reliability REQUEST line at rel-base", name)
		}
		if sup && len(rs.sup) == 0 {
			res.fail("side %s: no supporting-only REQUEST line", name)
		}
		if !sup && len(rs.sup) > 0 {
			res.fail("side %s: unexpected supporting-only REQUEST line (the mode expects no supporting evidence on this side)", name)
		}
		return rs
	}
	ra := check("a", a, true)
	rb := check("b", b, mode == evCompareRepeat)
	if !maps.Equal(ra.rel, rb.rel) {
		res.fail("the two sides' reliability REQUEST lines differ: a=%v b=%v", evSortedKeys(ra.rel), evSortedKeys(rb.rel))
	}
	if mode == evCompareRepeat && !maps.Equal(ra.sup, rb.sup) {
		res.fail("the two sides' supporting-only REQUEST lines differ: a=%v b=%v", evSortedKeys(ra.sup), evSortedKeys(rb.sup))
	}
}

// evObsKey is the identity of a TIMING or REQUEST line with the optional UZI_EVIDENCE_LABEL
// prefix removed from its phase field (measure and timeRequests both prepend it):
// "TIMING <phase> <workload> mode=<mode>" or "REQUEST <phase> <workload>". ok is false for a line
// of another shape or phase.
func evObsKey(line string) (string, bool) {
	f := strings.Fields(line)
	if len(f) < 3 || (f[0] != "TIMING" && f[0] != "REQUEST") {
		return "", false
	}
	phase := ""
	for _, p := range []string{"rel-base", "rel-idx"} {
		if strings.HasSuffix(f[1], p) {
			phase = p
		}
	}
	if phase == "" {
		return "", false
	}
	k := f[0] + " " + phase + " " + f[2]
	if f[0] == "TIMING" {
		if len(f) < 4 || !strings.HasPrefix(f[3], "mode=") {
			return "", false
		}
		k += " " + f[3]
	}
	return k, true
}

// The measurement fields each TIMING line (measure) and REQUEST line (timeRequests) is written
// with. Zero values, zero-ms durations and non-zero timeout counts all match.
var (
	evTimingMeasureRE  = regexp.MustCompile(` mode=\S+ n=\d+ reduced=(true|false) median=\d+(\.\d+)?ms p95=\d+(\.\d+)?ms max=\d+(\.\d+)?ms jit=\S+ pid=\d+$`)
	evRequestMeasureRE = regexp.MustCompile(` n=\d+ timeouts=\d+ warm_timeouts=\d+ total median=\d+(\.\d+)?ms p95=\d+(\.\d+)?ms max=\d+(\.\d+)?ms \| step medians: auth=\d+(\.\d+)?ms history=\d+(\.\d+)?ms cohort\+decode=\d+(\.\d+)?ms latest=\d+(\.\d+)?ms supporting=\d+(\.\d+)?ms$`)
)

// evObsNorm is a TIMING or REQUEST line with the UZI_EVIDENCE_LABEL prefix removed from its
// phase field and every measurement kept; a line evObsKey cannot parse is returned unchanged.
func evObsNorm(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 {
		return line
	}
	for _, p := range []string{"rel-base", "rel-idx"} {
		if strings.HasSuffix(f[1], p) {
			f[1] = p
			return strings.Join(f, " ")
		}
	}
	return line
}

// evObsNormAll returns the normalized lines sorted, keeping duplicates, so the comparison ignores line order.
func evObsNormAll(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = evObsNorm(l)
	}
	slices.Sort(out)
	return out
}

// evSideBySide pairs the two sides' TIMING and REQUEST lines by evObsKey, so two differently
// labelled logs still pair. It runs only after evCheckObservations passed, so every key parses.
func evSideBySide(a, b *evLogRun) []string {
	var out []string
	pair := func(la, lb []string) {
		idx := map[string]string{}
		for _, l := range lb {
			k, _ := evObsKey(l)
			idx[k] = l
		}
		for _, l := range la {
			out = append(out, "A "+l)
			k, _ := evObsKey(l)
			if m, ok := idx[k]; ok {
				out = append(out, "B "+m)
			} else {
				out = append(out, "B (no matching line)")
			}
		}
	}
	pair(a.timings, b.timings)
	pair(a.requests, b.requests)
	return out
}

// ---- unit tests ----

func TestEvSQLDepsSynthetic(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, sql string
		deps      []string
		calls     []string
	}{
		{"plain join", `SELECT 1 FROM runs r JOIN users u ON u.id = r.user_id LEFT JOIN repos rp ON rp.id = r.repo_id`,
			[]string{"repos", "runs", "users"}, nil},
		{"cte names excluded", `WITH a AS (SELECT 1 FROM runs), b(x) AS MATERIALIZED (SELECT x FROM a), c AS NOT MATERIALIZED (SELECT 1 FROM b) SELECT * FROM c JOIN b ON true`,
			[]string{"runs"}, nil},
		{"function calls excluded", `SELECT * FROM unnest($1::text[]) WITH ORDINALITY AS t(k, o), generate_series(1, 3) g, ROWS FROM (unnest($2::int[]), unnest($3::int[])) AS z(p, q) JOIN repos ON true`,
			[]string{"repos"}, []string{"generate_series", "unnest"}},
		{"schema qualified", `SELECT 1 FROM public.runs a, "public"."users" b, pg_catalog.pg_timezone_names c, other.thing d`,
			[]string{"other.thing", "pg_catalog.pg_timezone_names", "runs", "users"}, nil},
		{"distinct from and extract are not relations", `SELECT EXTRACT(epoch FROM r.created_at), substring(r.kind FROM 2), r.a IS NOT DISTINCT FROM r.b, trim(BOTH 'x' FROM r.c) FROM runs r`,
			[]string{"runs"}, []string{"substring", "trim"}},
		{"literals and comments ignored", "SELECT 'FROM secret', $$ FROM other $$ AS d -- FROM nope\n FROM runs /* JOIN hidden */ WHERE x = 'a''b FROM c'",
			[]string{"runs"}, nil},
		{"subqueries and union", `SELECT 1 FROM (SELECT 1 FROM runs UNION ALL SELECT 1 FROM users) s WHERE EXISTS (SELECT 1 FROM repos WHERE id = $1::uuid)`,
			[]string{"repos", "runs", "users"}, nil},
		{"TABLE command reads its relation", `SELECT * FROM (TABLE recovery_custody_holds) q UNION ALL TABLE public.users; WITH c AS (TABLE runs) TABLE c`,
			[]string{"recovery_custody_holds", "runs", "users"}, nil},
		{"TABLE ONLY and a column aliased table", `SELECT r.id AS table FROM runs r UNION ALL TABLE ONLY repos`,
			[]string{"repos", "runs"}, nil},
		{"lateral and parenthesised join", `SELECT 1 FROM runs r LEFT JOIN LATERAL (SELECT 1 FROM run_usage_model_totals mf WHERE mf.run_id = r.id OFFSET 0) pm ON true, (users u JOIN repos p ON p.id = u.id)`,
			[]string{"repos", "run_usage_model_totals", "runs", "users"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			deps, calls := evScanSQL(c.sql)
			if !slices.Equal(deps, c.deps) {
				t.Errorf("deps = %v, want %v", deps, c.deps)
			}
			for _, want := range c.calls {
				if !slices.Contains(calls, want) {
					t.Errorf("calls = %v, missing %s", calls, want)
				}
			}
			if got := evSQLDeps(c.sql); !slices.Equal(got, c.deps) {
				t.Errorf("evSQLDeps = %v, want %v", got, c.deps)
			}
			if got := evSQLCalls(c.sql); !slices.Equal(got, calls) {
				t.Errorf("evSQLCalls = %v, want %v", got, calls)
			}
		})
	}
}

func TestEvSQLDepsUncoveredTableFails(t *testing.T) {
	t.Parallel()
	deps := evSQLDeps(`SELECT 1 FROM runs r JOIN secret_audit s ON s.run_id = r.id LEFT JOIN run_outcome_classes o ON o.run_id = r.id`)
	if got := evUncoveredDeps(deps); !slices.Equal(got, []string{"secret_audit"}) {
		t.Errorf("uncovered = %v, want [secret_audit]", got)
	}
	if got := evUncoveredDeps(evSQLDeps(`SELECT name FROM pg_catalog.pg_timezone_names JOIN users ON true`)); len(got) != 0 {
		t.Errorf("pg_timezone_names and covered tables must be allowed, got %v", got)
	}
}

func TestEvSQLDepsExportedStatements(t *testing.T) {
	t.Parallel()
	stmts := map[string]string{
		"AnalyticsOwnerReliability":        store.AnalyticsOwnerReliabilitySQL,
		"AnalyticsAllReliability":          store.AnalyticsAllReliabilitySQL,
		"AnalyticsOwnerLatestFailure":      store.AnalyticsOwnerLatestFailureSQL,
		"AnalyticsAllLatestFailure":        store.AnalyticsAllLatestFailureSQL,
		"AnalyticsOwnerSupportingFailures": store.AnalyticsOwnerSupportingFailuresSQL,
		"AnalyticsAllSupportingFailures":   store.AnalyticsAllSupportingFailuresSQL,
	}
	wantDeps := map[string][]string{
		"AnalyticsOwnerReliability":        {"forge_connections", "recovery_captures", "repos", "run_outcome_classes", "run_usage_model_totals", "runs", "users"},
		"AnalyticsAllReliability":          {"recovery_captures", "repos", "run_outcome_classes", "run_usage_model_totals", "runs", "users"},
		"AnalyticsOwnerLatestFailure":      {"runs"},
		"AnalyticsAllLatestFailure":        {"runs"},
		"AnalyticsOwnerSupportingFailures": {"runs"},
		"AnalyticsAllSupportingFailures":   {"runs"},
	}
	for name, sql := range stmts {
		deps := evSQLDeps(sql)
		if !slices.Equal(deps, wantDeps[name]) {
			t.Errorf("%s deps = %v, want %v", name, deps, wantDeps[name])
		}
		if un := evUncoveredDeps(deps); len(un) != 0 {
			t.Errorf("%s reads relations outside the covered list and the known views: %v", name, un)
		}
		// No measured statement may read a designated column: its raised statistics target must
		// change nothing but the sample size.
		for table, col := range evDesignatedColumn {
			if strings.Contains(sql, col) {
				t.Errorf("%s reads %s.%s, a designated statistics column", name, table, col)
			}
		}
	}
	if !slices.Contains(evSQLCalls(store.AnalyticsAllLatestFailureSQL), "fn_outcome_kind") {
		t.Errorf("the latest-failure statement calls fn_outcome_kind; evSQLCalls = %v", evSQLCalls(store.AnalyticsAllLatestFailureSQL))
	}
	// The expansion fails closed on a call it cannot resolve to an application function or a
	// built-in, so the calls of the real statements are pinned here: a new call must be classified.
	builtins := []string{"array_agg", "count", "dense_rank", "jsonb_agg", "jsonb_build_object", "min", "round", "row_number", "sum", "to_char", "unnest", "width_bucket"}
	for name, sql := range stmts {
		for _, call := range evSQLCalls(sql) {
			if call != "fn_outcome_kind" && !evIsSyntaxCall(call) && !slices.Contains(builtins, call) {
				t.Errorf("%s calls %s, which is neither an application function, SQL syntax nor a classified built-in", name, call)
			}
		}
	}
}

func TestEvSQLDepsCallsAliasesAndQualifiedNames(t *testing.T) {
	t.Parallel()
	sql := `WITH b(x) AS (SELECT 1) SELECT public.fn_outcome_kind(r.kind), pg_catalog.count(*) FROM runs r, unnest($1::text[]) AS t(k), generate_series(1, 2) g(n), (SELECT 1) s(x), b JOIN public.users u ON true`
	want := []string{"fn_outcome_kind", "generate_series", "pg_catalog.count", "unnest"}
	if got := evSQLCalls(sql); !slices.Equal(got, want) {
		t.Errorf("calls = %v, want %v (column-list aliases and CTE names are not calls; public. is dropped)", got, want)
	}
	if got := evSQLDeps(sql); !slices.Equal(got, []string{"runs", "users"}) {
		t.Errorf("deps = %v, want [runs users]", got)
	}
	for _, c := range []struct{ name, schema, ident string }{
		{"fn", "", "fn"}, {"other.fn", "other", "fn"}, {"pg_catalog.count", "pg_catalog", "count"},
	} {
		if s, i := evSplitCall(c.name); s != c.schema || i != c.ident {
			t.Errorf("evSplitCall(%q) = %q, %q; want %q, %q", c.name, s, i, c.schema, c.ident)
		}
	}
	if !evIsSyntaxCall("coalesce") || !evIsSyntaxCall("greatest") || evIsSyntaxCall("fn_outcome_kind") {
		t.Error("coalesce and greatest are SQL syntax, fn_outcome_kind is an application function")
	}
}

func TestEvidenceStatsCheckOIDArray(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   []int64
		want string
	}{
		{nil, "ARRAY[]::oid[]"},
		{[]int64{30, 10, 30, 20}, "ARRAY[10,20,30]::oid[]"},
		{[]int64{4000000000}, "ARRAY[4000000000]::oid[]"},
	} {
		if got := evOIDArray(c.in); got != c.want {
			t.Errorf("evOIDArray(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestEvidenceStatsCheckUnionSQLs(t *testing.T) {
	t.Parallel()
	perPhase := map[string][]string{
		"rel-idx":  {"b", "c"},
		"rel-base": {"a", "b"},
		"sup-base": nil,
	}
	got := evUnionSQLs(perPhase, []string{"d", "a"})
	if want := []string{"a", "b", "c", "d"}; !slices.Equal(got, want) {
		t.Errorf("evUnionSQLs = %v, want %v (phase-name order, each text once, extras last)", got, want)
	}
	if got := evUnionSQLs(nil, nil); len(got) != 0 {
		t.Errorf("evUnionSQLs of nothing = %v, want none", got)
	}
	for _, c := range []struct {
		name       string
		sub, super []int64
		want       bool
	}{
		{"empty within anything", nil, []int64{1}, true},
		{"subset", []int64{2}, []int64{1, 2, 3}, true},
		{"equal", []int64{1, 2}, []int64{2, 1}, true},
		{"an oid outside", []int64{2, 9}, []int64{1, 2, 3}, false},
		{"anything within empty", []int64{1}, nil, false},
	} {
		if got := evOIDsWithin(c.sub, c.super); got != c.want {
			t.Errorf("%s: evOIDsWithin(%v, %v) = %v, want %v", c.name, c.sub, c.super, got, c.want)
		}
	}
}

func TestEvidenceStatsCheckStatsRows(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                     string
		statsColumns, cols, rows int64
		wantErr                  bool
	}{
		{"every column has a row", 12, 12, 500, false},
		{"all rows hidden", 0, 12, 500, true},
		{"one column missing", 11, 12, 500, true},
		{"empty table has none", 0, 12, 0, false},
		{"empty table keeps the old full set", 12, 12, 0, false},
		{"empty table with a partial old set", 3, 12, 0, true},
		{"table with rows and no statistics", 0, 12, 1, true},
	} {
		if err := evCheckStatsRows("runs", c.statsColumns, c.cols, c.rows); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, want error %v", c.name, err, c.wantErr)
		}
	}
}

// TestEvidenceStatsCheckGate is the unit proof of the attempt accounting: an EXPLAIN, timing or
// request started while the announced phase's gate has not passed is a violation, so a phase check
// moved after its body is caught even though the body's attempts are counted under the right
// phase.
func TestEvidenceStatsCheckGate(t *testing.T) {
	t.Parallel()
	t.Run("clean order", func(t *testing.T) {
		t.Parallel()
		var g evGate
		g.attempt() // before any phase: the Spend phases are not gated
		for _, p := range []string{"rel-base", "sup-base", "rel-idx"} {
			g.begin(p)
			if err := g.pass(p); err != nil {
				t.Fatal(err)
			}
			g.attempt()
			g.attempt()
		}
		g.begin("rel-final")
		if err := g.pass("rel-final"); err != nil {
			t.Fatal(err)
		}
		if err := g.err(); err != nil {
			t.Errorf("clean order reported %v", err)
		}
		if g.attempts["rel-base"] != 2 || g.attempts["rel-idx"] != 2 || g.attempts["rel-final"] != 0 {
			t.Errorf("attempts = %v", g.attempts)
		}
	})
	t.Run("check moved after the body", func(t *testing.T) {
		t.Parallel()
		var g evGate
		g.begin("rel-base")
		_ = g.pass("rel-base")
		g.attempt()
		g.begin("rel-idx") // announced before its body, as the call site does
		g.attempt()        // the body runs first ...
		_ = g.pass("rel-idx")
		err := g.err()
		if err == nil || !strings.Contains(err.Error(), "rel-idx") {
			t.Fatalf("a body before its gate must fail naming rel-idx, got %v", err)
		}
	})
	t.Run("attempt between begin and pass", func(t *testing.T) {
		t.Parallel()
		var g evGate
		g.begin("rel-base")
		_ = g.pass("rel-base")
		g.begin("sup-base")
		g.attempt()
		if g.err() == nil {
			t.Error("an attempt after begin and before pass must be a violation")
		}
		if g.attempts["sup-base"] != 1 {
			t.Errorf("the attempt must still be counted under sup-base, got %v", g.attempts)
		}
	})
	t.Run("unannounced phase", func(t *testing.T) {
		t.Parallel()
		var g evGate
		g.begin("rel-base")
		if err := g.pass("rel-idx"); err == nil {
			t.Error("passing a phase that was not announced must fail")
		}
	})
	t.Run("end clears the gate", func(t *testing.T) {
		t.Parallel()
		var g evGate
		g.begin("rel-final")
		g.end()
		g.attempt()
		if err := g.err(); err != nil {
			t.Errorf("an attempt after end is outside any phase, got %v", err)
		}
	})
}

func TestEvidenceStatsCheckNeededTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		n      int64
		target int
		raise  bool
		fail   bool
	}{
		{0, 100, false, false},
		{30000, 100, false, false},
		{30001, 101, true, false},
		{120000, 400, true, false},
		{120001, 401, true, false},
		{3000000, 10000, true, false},
		{3000001, 0, true, true},
	}
	for _, c := range cases {
		target, raise, err := evNeededTarget(c.n)
		if (err != nil) != c.fail || (!c.fail && (target != c.target || raise != c.raise)) {
			t.Errorf("evNeededTarget(%d) = %d, %v, %v; want %d, %v, fail=%v", c.n, target, raise, err, c.target, c.raise, c.fail)
		}
	}
	if got := evEffectiveTarget(400, true); got != 400 {
		t.Errorf("effective(400) = %d", got)
	}
	if got := evEffectiveTarget(0, false); got != 100 {
		t.Errorf("effective(unset) = %d", got)
	}
	if got := evEffectiveTarget(50, true); got != 100 {
		t.Errorf("effective(50) = %d, want the default floor", got)
	}
}

func TestEvidenceStatsCheckAnalyzeNotice(t *testing.T) {
	t.Parallel()
	line := func(rel string, scanned, pages, live, sample, total int) string {
		return fmt.Sprintf(`%s: scanned %d of %d pages, containing %d live rows and 5 dead rows; %d rows in sample, %d estimated total rows`, rel, scanned, pages, live, sample, total)
	}
	noise := []string{`analyzing "public.runs"`, "finished analyzing table \"db.public.runs\"\navg read rate: 1 MB/s"}
	for _, rel := range []string{`"runs"`, `"public.runs"`, `public.runs`} {
		info, err := evParseAnalyzeNotice("runs", append(slices.Clone(noise), "INFO:  "+line(rel, 10, 10, 1000, 1000, 1000)))
		if err != nil || info.pages != 10 || info.live != 1000 || info.dead != 5 {
			t.Errorf("rel %s: info=%+v err=%v", rel, info, err)
		}
		if err := evVerifyAnalyze(info, 10, 1000); err != nil {
			t.Errorf("rel %s: verify: %v", rel, err)
		}
	}
	good := []string{line(`"runs"`, 10, 10, 1000, 1000, 1000)}
	if _, err := evParseAnalyzeNotice("users", good); err == nil || !strings.Contains(err.Error(), "no scanned-pages line") {
		t.Errorf("an absent line must fail closed, got %v", err)
	}
	if _, err := evParseAnalyzeNotice("runs", []string{`"runs": scanned 10 of 10 pages, containing many live rows`}); err == nil || !strings.Contains(err.Error(), "does not parse") {
		t.Errorf("an unparseable line must fail closed, got %v", err)
	}
	if _, err := evParseAnalyzeNotice("runs", append(slices.Clone(good), good...)); err == nil {
		t.Error("two lines for one table must fail")
	}
	info, err := evParseAnalyzeNotice("runs", good)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ blocks, rows int64 }{
		"blocks grew": {11, 1000}, "rows differ": {10, 999},
	} {
		if err := evVerifyAnalyze(info, c.blocks, c.rows); err == nil {
			t.Errorf("%s: want a verification failure", name)
		}
	}
	for name, bad := range map[string]evAnalyzeInfo{
		"partial pages": {rel: "runs", scanned: 9, pages: 10, live: 1000, sample: 1000, total: 1000},
		"sampled rows":  {rel: "runs", scanned: 10, pages: 10, live: 1000, sample: 900, total: 1000},
		"estimate":      {rel: "runs", scanned: 10, pages: 10, live: 1000, sample: 1000, total: 1100},
	} {
		if err := evVerifyAnalyze(bad, 10, 1000); err == nil {
			t.Errorf("%s: want a verification failure", name)
		}
	}
}

// evTestRecords builds a complete, valid record set for a phase.
func evTestRecords(phase string, indexes []string) []evStatsRecord {
	var recs []evStatsRecord
	defer func() {
		// Every record carries its kind's required fields, as a real collection does.
		for i := range recs {
			for _, f := range evRequiredFields[recs[i].Kind] {
				if _, ok := recs[i].Fields[f]; !ok {
					recs[i].Fields[f] = "v-" + f
				}
			}
		}
	}()
	for _, tb := range evCoveredTables {
		recs = append(recs, evStatsRecord{Phase: phase, Kind: evKindTable, Name: tb, Fields: map[string]string{"reltuples": "1000", "relpages": "10", "reloptions": "none", "pg_stats_md5": "aa-" + tb}})
	}
	for _, ix := range indexes {
		recs = append(recs, evStatsRecord{Phase: phase, Kind: evKindIndex, Name: ix, Fields: map[string]string{"relpages": "3", "reloptions": "none", "oid_rank": "1"}})
	}
	for _, k := range evSingletonKinds {
		recs = append(recs, evStatsRecord{Phase: phase, Kind: k, Name: k, Fields: map[string]string{"digest": "d-" + k}})
	}
	return recs
}

func TestEvidenceStatsCheckRecordRoundTrip(t *testing.T) {
	t.Parallel()
	in := evStatsRecord{Phase: "rel-base", Kind: evKindTable, Name: "runs", Fields: map[string]string{"b": "2", "a": "1"}}
	line := evRecordLine(in)
	if !strings.HasPrefix(line, "STATS-RECORD {") {
		t.Fatalf("line = %q", line)
	}
	out, err := evParseRecordLine(line)
	if err != nil || out.Name != "runs" || out.Fields["a"] != "1" {
		t.Errorf("round trip: %+v %v", out, err)
	}
	if _, err := evParseRecordLine("STATS-RECORD {not json"); err == nil {
		t.Error("garbage json must fail")
	}
	if _, err := evParseRecordLine(`STATS-RECORD {"kind":"table"}`); err == nil {
		t.Error("a record without a phase must fail")
	}
	c := evStatsComplete{Phase: "rel-idx", Tables: evCoveredTables, Indexes: []string{"a_idx", "b_idx"}}
	back, err := evParseCompleteLine(evCompleteLine(c))
	if err != nil || back.Phase != "rel-idx" || !slices.Equal(back.Indexes, c.Indexes) || !slices.Equal(back.Tables, c.Tables) {
		t.Errorf("complete round trip: %+v %v", back, err)
	}
	empty, err := evParseCompleteLine("STATS-COMPLETE phase=rel-final tables=[runs] indexes=[]")
	if err != nil || len(empty.Indexes) != 0 {
		t.Errorf("empty index list: %+v %v", empty, err)
	}
}

func TestEvidenceStatsCheckStaticCompleteness(t *testing.T) {
	t.Parallel()
	idx := []string{"runs_pkey", "idx_runs_a"}
	c := evStatsComplete{Phase: "rel-base", Tables: evCoveredTables, Indexes: idx}
	if f := evStaticCompleteness(evTestRecords("rel-base", idx), c); len(f) != 0 {
		t.Fatalf("a complete set must pass, got %v", f)
	}
	mutate := map[string]func() ([]evStatsRecord, evStatsComplete){
		"missing table record": func() ([]evStatsRecord, evStatsComplete) {
			r := evTestRecords("rel-base", idx)
			return slices.DeleteFunc(r, func(x evStatsRecord) bool { return x.Name == "run_usage" }), c
		},
		"missing index record": func() ([]evStatsRecord, evStatsComplete) {
			r := evTestRecords("rel-base", idx)
			return slices.DeleteFunc(r, func(x evStatsRecord) bool { return x.Name == "idx_runs_a" }), c
		},
		"extra index record": func() ([]evStatsRecord, evStatsComplete) {
			return evTestRecords("rel-base", append(slices.Clone(idx), "surprise_idx")), c
		},
		"errored record": func() ([]evStatsRecord, evStatsComplete) {
			r := evTestRecords("rel-base", idx)
			r[0].Err = "query failed"
			return r, c
		},
		"duplicate record": func() ([]evStatsRecord, evStatsComplete) {
			r := evTestRecords("rel-base", idx)
			return append(r, r[1]), c
		},
		"covered list shortened": func() ([]evStatsRecord, evStatsComplete) {
			cc := c
			cc.Tables = slices.DeleteFunc(slices.Clone(evCoveredTables), func(s string) bool { return s == "run_usage" })
			return evTestRecords("rel-base", idx), cc
		},
		"missing singleton": func() ([]evStatsRecord, evStatsComplete) {
			r := evTestRecords("rel-base", idx)
			return slices.DeleteFunc(r, func(x evStatsRecord) bool { return x.Kind == evKindSetSnap }), c
		},
	}
	// Each kind's required fields: a record missing one fails, naming it.
	for kind, fields := range evRequiredFields {
		for _, f := range fields {
			r := evTestRecords("rel-base", idx)
			i := slices.IndexFunc(r, func(x evStatsRecord) bool { return x.Kind == kind })
			delete(r[i].Fields, f)
			if got := strings.Join(evStaticCompleteness(r, c), " "); !strings.Contains(got, "lacks required field "+f) {
				t.Errorf("%s record without %s: want a required-field failure, got %q", kind, f, got)
			}
		}
	}
	for name, f := range mutate {
		recs, comp := f()
		if got := evStaticCompleteness(recs, comp); len(got) == 0 {
			t.Errorf("%s: want a completeness failure", name)
		}
	}
}

func TestEvidenceStatsCheckCompareRecords(t *testing.T) {
	t.Parallel()
	idx := []string{"runs_pkey"}
	ref := evTestRecords("rel-base", idx)
	if f := evCompareStatsRecords(ref, evTestRecords("sup-base", idx)); len(f) != 0 {
		t.Fatalf("identical records (phase label aside) must pass: %v", f)
	}
	clone := func() []evStatsRecord {
		out := evTestRecords("rel-base", idx)
		for i := range out {
			out[i].Fields = maps.Clone(out[i].Fields)
		}
		return out
	}
	// Every compared field differing on its own must fail.
	for i, base := range ref {
		for f := range base.Fields {
			local := clone()
			local[i].Fields[f] += "x"
			got := evCompareStatsRecords(ref, local)
			if len(got) == 0 || !strings.Contains(strings.Join(got, " "), f) {
				t.Errorf("record %s field %s: difference not reported (%v)", base.key(), f, got)
			}
		}
	}
	// A storage parameter (fillfactor and the like) changes the page layout the sizes and the cost
	// estimates come from: a reloptions difference of a table or an index record fails.
	withReloptions := map[string]int{}
	for i, base := range ref {
		if _, ok := base.Fields["reloptions"]; !ok {
			continue
		}
		withReloptions[base.Kind]++
		local := clone()
		local[i].Fields["reloptions"] = "{fillfactor=70}"
		if got := evCompareStatsRecords(ref, local); len(got) == 0 || !strings.Contains(strings.Join(got, " "), "field reloptions differs") {
			t.Errorf("record %s: a reloptions difference not reported (%v)", base.key(), got)
		}
	}
	if withReloptions[evKindTable] == 0 || withReloptions[evKindIndex] == 0 {
		t.Errorf("table and index records must both carry reloptions, got %v", withReloptions)
	}
	local := clone()
	local[0].Fields["added"] = "1"
	if len(evCompareStatsRecords(ref, local)) == 0 {
		t.Error("a field present on one side only must fail")
	}
	cases := map[string]func() (r, l []evStatsRecord){
		"missing locally": func() ([]evStatsRecord, []evStatsRecord) { return ref, clone()[1:] },
		"extra locally":   func() ([]evStatsRecord, []evStatsRecord) { return ref[1:], clone() },
		"errored local": func() ([]evStatsRecord, []evStatsRecord) {
			l := clone()
			l[2].Err = "boom"
			return ref, l
		},
		"errored reference": func() ([]evStatsRecord, []evStatsRecord) {
			r := clone()
			r[2].Err = "boom"
			return r, clone()
		},
		"duplicate local": func() ([]evStatsRecord, []evStatsRecord) { l := clone(); return ref, append(l, l[3]) },
		"duplicate reference": func() ([]evStatsRecord, []evStatsRecord) {
			r := clone()
			return append(r, r[3]), clone()
		},
		"matching omission fails": func() ([]evStatsRecord, []evStatsRecord) {
			// Both sides lack run_usage: the comparison alone passes, the static check must not.
			drop := func(in []evStatsRecord) []evStatsRecord {
				return slices.DeleteFunc(in, func(x evStatsRecord) bool { return x.Name == "run_usage" })
			}
			return drop(clone()), drop(clone())
		},
	}
	for name, mk := range cases {
		r, l := mk()
		got := evCompareStatsRecords(r, l)
		if name == "matching omission fails" {
			if len(got) != 0 {
				t.Errorf("a matching omission is invisible to the comparison (%v); evStaticCompleteness owns it", got)
			}
			if len(evStaticCompleteness(r, evStatsComplete{Phase: "rel-base", Tables: evCoveredTables, Indexes: idx})) == 0 {
				t.Error("a matching omission must fail the static completeness check")
			}
			continue
		}
		if len(got) == 0 {
			t.Errorf("%s: want a failure", name)
		}
	}
	// The failure list is bounded.
	big, bigLocal := evTestRecords("rel-base", nil), evTestRecords("rel-base", nil)
	for i := range bigLocal {
		bigLocal[i].Fields = map[string]string{"changed": "yes"}
	}
	if got := evCompareStatsRecords(big, bigLocal); len(got) > evMaxStatsFailures+1 {
		t.Errorf("failure list not bounded: %d entries", len(got))
	}
	if l := evStatsCheckLine("rel-base", 5, nil, true); l != "STATS-CHECK PASS phase=rel-base records=5" {
		t.Errorf("pass line = %q", l)
	}
	if l := evStatsCheckLine("rel-base", 5, nil, false); !strings.HasPrefix(l, "STATS-CHECK UNPAIRED phase=rel-base") {
		t.Errorf("unpaired line = %q", l)
	}
	if l := evStatsCheckLine("rel-base", 5, []string{"x"}, true); !strings.HasPrefix(l, "STATS-CHECK FAIL phase=rel-base") {
		t.Errorf("fail line = %q", l)
	}
}

func TestEvidenceStatsCheckEnvGuardAndTree(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if err := evStatsEnvGuard(env(map[string]string{})); err != nil {
		t.Errorf("no knob, no guard: %v", err)
	}
	for name, m := range map[string]map[string]string{
		"ref without spend 0":   {"UZI_EVIDENCE_STATS_REF": "/x", "UZI_EVIDENCE_RESEED": "0"},
		"ref without reseed 0":  {"UZI_EVIDENCE_STATS_REF": "/x", "UZI_EVIDENCE_SPEND": "0"},
		"only without spend 0":  {"UZI_EVIDENCE_STATS_ONLY": "1", "UZI_EVIDENCE_RESEED": "0"},
		"only without reseed 0": {"UZI_EVIDENCE_STATS_ONLY": "1", "UZI_EVIDENCE_SPEND": "0"},
		// Otherwise complete environments with the Reliability phase skipped: no phase would run.
		"ref with reliability 0":  {"UZI_EVIDENCE_STATS_REF": "/x", "UZI_EVIDENCE_SPEND": "0", "UZI_EVIDENCE_RESEED": "0", "UZI_EVIDENCE_RELIABILITY": "0"},
		"only with reliability 0": {"UZI_EVIDENCE_STATS_ONLY": "1", "UZI_EVIDENCE_SPEND": "0", "UZI_EVIDENCE_RESEED": "0", "UZI_EVIDENCE_RELIABILITY": "0"},
	} {
		if err := evStatsEnvGuard(env(m)); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
	if err := evStatsEnvGuard(env(map[string]string{"UZI_EVIDENCE_STATS_ONLY": "1", "UZI_EVIDENCE_SPEND": "0", "UZI_EVIDENCE_RESEED": "0"})); err != nil {
		t.Errorf("a complete stats-only environment must pass: %v", err)
	}
	if err := evStatsEnvGuard(env(map[string]string{"UZI_EVIDENCE_RELIABILITY": "0"})); err != nil {
		t.Errorf("RELIABILITY=0 without a statistics-reference knob must pass: %v", err)
	}

	// The self-test guard refuses a reference or measured run's knobs and a retained seed.
	if err := evSelfTestEnvGuard(env(map[string]string{"UZI_EVIDENCE_SPEND": "0", "UZI_EVIDENCE_KEEP": "0"})); err != nil {
		t.Errorf("an environment without a real run's knobs must pass: %v", err)
	}
	for name, m := range map[string]map[string]string{
		"stats ref":  {"UZI_EVIDENCE_STATS_REF": "/x"},
		"stats only": {"UZI_EVIDENCE_STATS_ONLY": "1"},
		"keep":       {"UZI_EVIDENCE_KEEP": "1"},
	} {
		if err := evSelfTestEnvGuard(env(m)); err == nil {
			t.Errorf("self-test with %s: want a refusal", name)
		}
	}

	tree := "commit=" + strings.Repeat("a", 40) + "\noverlay_sha256=" + strings.Repeat("b", 64) + "\nimage_digest=sha256:" + strings.Repeat("c", 64) + "\n"
	got, err := evParseTree(tree)
	if err != nil || got["commit"] != strings.Repeat("a", 40) {
		t.Fatalf("parse: %v %v", got, err)
	}
	if !strings.HasPrefix(evTreeLine(got), "EVIDENCE-TREE commit="+strings.Repeat("a", 40)) {
		t.Errorf("tree line = %q", evTreeLine(got))
	}
	for name, bad := range map[string]string{"missing commit": "overlay_sha256=x\nimage_digest=y\n", "garbage": "nonsense\n"} {
		if _, err := evParseTree(bad); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	// The tree file is read at the export root only: the parent of the module directory (the one
	// holding go.mod). The layout is built inside the temp dir and the lookup stops at its go.mod,
	// so the result does not depend on what the host has above it.
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// nested is an export whose own root has no tree file, below a directory that has a stale one.
	outer := t.TempDir()
	nested := filepath.Join(outer, "export")
	nestedDeep := filepath.Join(nested, "api", "internal", "store")
	if err := os.MkdirAll(nestedDeep, 0o750); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(nested, "api", "go.mod"), "module example.invalid/api\n")
	write(filepath.Join(outer, ".evidence-tree"), tree)
	if _, err := evFindTree(nestedDeep); err == nil {
		t.Error("a tree file in an ancestor above the export root must not be adopted")
	}
	write(filepath.Join(nested, "api", ".evidence-tree"), tree)
	if _, err := evFindTree(nestedDeep); err == nil {
		t.Error("a tree file inside the module directory is not the export root's and must not be adopted")
	}
	write(filepath.Join(nested, ".evidence-tree"), tree)
	found, err := evFindTree(nestedDeep)
	if err != nil || found["image_digest"] == "" {
		t.Errorf("export root find: %v %v", found, err)
	}
}

// ---- synthetic evidence logs for the comparator tests ----

type evSynthOpts struct {
	commit  string
	sup     bool
	env     map[string]string
	overlay string
	image   string
}

const evSynthSHA = "1111111111111111111111111111111111111111"

func evSynthIndexes(phase string) []string {
	ix := []string{"runs_pkey", "idx_runs_status"}
	if phase == "rel-idx" {
		ix = append(ix, "runs_terminal_end_idx")
	}
	return ix
}

func evSynthInventory(group string) []string {
	switch group {
	case "rel-idx":
		return []string{"rel-admin-all-30d-harness/AnalyticsAllReliability/custom", "rel-admin-all-30d-harness/AnalyticsAllReliability/generic"}
	case "sup-base":
		return []string{"sup-owner-30d/AnalyticsOwnerSupportingFailures/custom", "sup-owner-30d/AnalyticsOwnerSupportingFailures/generic"}
	}
	return []string{"rel-owner-30d-harness/AnalyticsOwnerReliability/custom", "rel-owner-30d-harness/AnalyticsOwnerReliability/generic",
		"rel-admin-all-30d-harness/AnalyticsAllReliability/custom", "rel-admin-all-30d-harness/AnalyticsAllReliability/generic"}
}

// evSynthLog renders a complete valid measured log.
func evSynthLog(o evSynthOpts) string {
	if o.commit == "" {
		o.commit = evSynthSHA
	}
	if o.overlay == "" {
		o.overlay = strings.Repeat("b", 64)
	}
	if o.image == "" {
		o.image = "sha256:" + strings.Repeat("c", 64)
	}
	env := map[string]string{"ONLY": "", "REL_INDEX": "", "RUNS": "20", "RESEED": "0", "KEEP": "1", "SPEND": "0", "SUPPORTING": "",
		"MODES": "custom,generic", "STATS_REF": "/ref/log", "STATS_REF_SHA256": strings.Repeat("d", 64), "STATS_ONLY": "", "server_version": "18.1"}
	for k, v := range o.env {
		env[k] = v
	}
	var b strings.Builder
	b.WriteString("EVIDENCE-ENV")
	for _, k := range []string{"ONLY", "REL_INDEX", "RUNS", "RESEED", "KEEP", "SPEND", "SUPPORTING", "MODES", "STATS_REF", "STATS_REF_SHA256", "STATS_ONLY", "server_version"} {
		fmt.Fprintf(&b, " %s=%s", k, env[k])
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "EVIDENCE-TREE commit=%s overlay_sha256=%s image_digest=%s\n", o.commit, o.overlay, o.image)
	phases := []string{"rel-base"}
	if o.sup {
		phases = append(phases, "sup-base")
	}
	phases = append(phases, "rel-idx", "rel-final")
	for _, p := range phases {
		idx := evSynthIndexes(p)
		b.WriteString(evCompleteLine(evStatsComplete{Phase: p, Tables: evCoveredTables, Indexes: idx}) + "\n")
		recs := evTestRecords(p, idx)
		for _, r := range recs {
			b.WriteString(evRecordLine(r) + "\n")
		}
		fmt.Fprintf(&b, "BTREE-DIAG phase=%s index=runs_pkey level=1 fastlevel=1\n", p)
		fmt.Fprintf(&b, "STATS-CHECK PASS phase=%s records=%d\n", p, len(recs))
	}
	groups := []string{"rel-base", "rel-idx"}
	if o.sup {
		groups = append(groups, "sup-base")
	}
	for _, g := range groups {
		for _, k := range evSynthInventory(g) {
			fmt.Fprintf(&b, "PLAN-SHAPE-INVENTORY group=%s key=%s\n", g, k)
		}
	}
	for _, g := range groups {
		timed := map[string]bool{}
		for _, k := range evSynthInventory(g) {
			parts := strings.Split(k, "/")
			fmt.Fprintf(&b, "PLAN-SHAPE group=%s key=%s workload=%s stmt=%s mode=%s sql=%s args=%s tree=0:Aggregate;1:Seq Scan,rel=runs\n", g, k, parts[0], parts[1], parts[2], "sqlmd5", "argsmd5")
			if timed[parts[0]] {
				continue
			}
			timed[parts[0]] = true
			// The harness's format: one line per workload and timing mode; the supporting
			// workloads are timed under phase rel-base.
			phase := g
			if g == "sup-base" {
				phase = "rel-base"
			}
			for _, m := range strings.Split(env["MODES"], ",") {
				fmt.Fprintf(&b, "TIMING %s %s mode=%s n=20 reduced=false median=1.0ms p95=2.0ms max=3.0ms jit=off pid=1\n", phase, parts[0], m)
			}
		}
	}
	b.WriteString("REQUEST rel-base rel-owner-30d-harness n=20 timeouts=0 warm_timeouts=0 total median=1.0ms p95=2.0ms max=3.0ms | step medians: auth=0.1ms history=0.2ms cohort+decode=0.3ms latest=0.4ms supporting=0.5ms\n")
	b.WriteString("REQUEST rel-idx rel-admin-all-30d-harness n=20 timeouts=0 warm_timeouts=0 total median=1.0ms p95=2.0ms max=3.0ms | step medians: auth=0.1ms history=0.2ms cohort+decode=0.3ms latest=0.4ms supporting=0.5ms\n")
	if o.sup {
		b.WriteString("REQUEST rel-base rel-owner-30d-only n=20 timeouts=0 warm_timeouts=0 total median=1.0ms p95=2.0ms max=3.0ms | step medians: auth=0.1ms history=0.2ms cohort+decode=0.3ms latest=0.4ms supporting=0.5ms\n")
	}
	b.WriteString("EVIDENCE-RUN COMPLETE\n")
	return b.String()
}

// evReplaceInLine replaces old with repl in the first line of text that starts with prefix.
func evReplaceInLine(text, prefix, old, repl string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, prefix) {
			lines[i] = strings.Replace(l, old, repl, 1)
			break
		}
	}
	return strings.Join(lines, "\n")
}

// evSecondRun is a second measurement of the same configuration: identical statistics and plans,
// different timings (every TIMING median moves from 1.0ms to 1.1ms).
func evSecondRun(text string) string {
	return strings.ReplaceAll(text, " mode=custom n=20 reduced=false median=1.0ms", " mode=custom n=20 reduced=false median=1.1ms")
}

func evDropLines(text, prefix string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if !strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func evDropFirstLine(text, prefix string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, prefix) {
			return strings.Join(append(lines[:i:i], lines[i+1:]...), "\n")
		}
	}
	return text
}

func evExpectFailure(t *testing.T, name string, res evCompareResult, contains string) {
	t.Helper()
	if len(res.Failures) == 0 {
		t.Errorf("%s: want a failure containing %q, got a clean comparison", name, contains)
		return
	}
	if !strings.Contains(strings.Join(res.Failures, "\n"), contains) {
		t.Errorf("%s: failures %v do not contain %q", name, res.Failures, contains)
	}
	if len(res.Side) != 0 {
		t.Errorf("%s: side-by-side lines must only appear on a clean comparison", name)
	}
}

func TestEvidenceStatsCheckCompareClean(t *testing.T) {
	t.Parallel()
	a := evSynthLog(evSynthOpts{sup: true})
	// One log named twice is not a repeat: it is refused, with no side-by-side lines.
	evExpectFailure(t, "one log given twice", evCompareEvidence(a, a, evCompareRepeat, []string{evSynthSHA}), "identical TIMING and REQUEST lines")
	evExpectFailure(t, "one log given twice, one copy edited outside its timings", evCompareEvidence(a, a+"\n", evCompareRepeat, []string{evSynthSHA}), "identical TIMING and REQUEST lines")
	// A second run differs in its timings only.
	a2 := evSecondRun(a)
	res := evCompareEvidence(a, a2, evCompareRepeat, []string{evSynthSHA})
	if len(res.Failures) != 0 || len(res.Side) == 0 {
		t.Fatalf("repeat of equal logs: failures=%v side=%d", res.Failures, len(res.Side))
	}
	// Diagnostics never gate: differing BTREE-DIAG lines pass.
	b := strings.ReplaceAll(a2, "level=1 fastlevel=1", "level=2 fastlevel=2")
	if res := evCompareEvidence(a, b, evCompareRepeat, []string{evSynthSHA}); len(res.Failures) != 0 {
		t.Errorf("a diagnostics-only difference must pass: %v", res.Failures)
	}
	// Historical: the candidate carries sup-base, the base none, and the commits differ.
	const baseSHA = "2222222222222222222222222222222222222222"
	cand := evSynthLog(evSynthOpts{sup: true})
	base := evSynthLog(evSynthOpts{commit: baseSHA})
	if res := evCompareEvidence(cand, base, evCompareHistorical, []string{evSynthSHA, baseSHA}); len(res.Failures) != 0 {
		t.Errorf("historical clean comparison: %v", res.Failures)
	}
}

func TestEvidenceStatsCheckCompareLogShape(t *testing.T) {
	t.Parallel()
	a := evSynthLog(evSynthOpts{sup: true})
	expect := []string{evSynthSHA}
	evExpectFailure(t, "multi-run log", evCompareEvidence(a+a, a, evCompareRepeat, expect), "exactly one run")
	evExpectFailure(t, "missing marker", evCompareEvidence(evDropLines(a, "EVIDENCE-RUN COMPLETE"), a, evCompareRepeat, expect), "exactly one run")
	evExpectFailure(t, "missing tree", evCompareEvidence(evDropLines(a, "EVIDENCE-TREE"), a, evCompareRepeat, expect), "exactly one run")
	unpaired := strings.ReplaceAll(a, "STATS-CHECK PASS", "STATS-CHECK UNPAIRED")
	evExpectFailure(t, "unpaired log", evCompareEvidence(unpaired, a, evCompareRepeat, expect), "UNPAIRED")
	evExpectFailure(t, "unreferenced log", evCompareEvidence(evSynthLog(evSynthOpts{sup: true, env: map[string]string{"STATS_REF_SHA256": "none"}}), a, evCompareRepeat, expect), "without a statistics reference")
	evExpectFailure(t, "failed check", evCompareEvidence(strings.Replace(a, "STATS-CHECK PASS phase=rel-idx", "STATS-CHECK FAIL phase=rel-idx", 1), a, evCompareRepeat, expect), "FAIL")
	evExpectFailure(t, "stats-only side", evCompareEvidence(evSynthLog(evSynthOpts{sup: true, env: map[string]string{"STATS_ONLY": "1"}}), a, evCompareRepeat, expect), "stats-only")
	evExpectFailure(t, "bad mode", evCompareEvidence(a, a, "weekly", expect), "UZI_EVIDENCE_COMPARE_MODE")
	evExpectFailure(t, "expect count", evCompareEvidence(a, a, evCompareHistorical, expect), "UZI_EVIDENCE_COMPARE_EXPECT")
	evExpectFailure(t, "unparseable record", evCompareEvidence(a+"STATS-RECORD {broken\n", a, evCompareRepeat, expect), "unparseable")
}

func TestEvidenceStatsCheckCompareEnvMismatch(t *testing.T) {
	t.Parallel()
	a := evSynthLog(evSynthOpts{sup: true})
	expect := []string{evSynthSHA}
	for _, c := range []struct {
		name string
		o    evSynthOpts
		want string
	}{
		{"SPEND", evSynthOpts{sup: true, env: map[string]string{"SPEND": "1"}}, "SPEND"},
		{"RESEED", evSynthOpts{sup: true, env: map[string]string{"RESEED": ""}}, "RESEED"},
		{"ONLY", evSynthOpts{sup: true, env: map[string]string{"ONLY": "rel-"}}, "ONLY"},
		{"REL_INDEX zero", evSynthOpts{sup: true, env: map[string]string{"REL_INDEX": "0"}}, "REL_INDEX"},
		{"REL_INDEX differs", evSynthOpts{sup: true, env: map[string]string{"REL_INDEX": "1"}}, "REL_INDEX"},
		{"RUNS", evSynthOpts{sup: true, env: map[string]string{"RUNS": "5"}}, "RUNS"},
		{"MODES", evSynthOpts{sup: true, env: map[string]string{"MODES": "custom"}}, "MODES"},
		{"KEEP", evSynthOpts{sup: true, env: map[string]string{"KEEP": ""}}, "KEEP"},
		{"STATS_REF", evSynthOpts{sup: true, env: map[string]string{"STATS_REF_SHA256": strings.Repeat("e", 64)}}, "STATS_REF_SHA256"},
		{"overlay", evSynthOpts{sup: true, overlay: strings.Repeat("f", 64)}, "overlay_sha256"},
		{"image digest", evSynthOpts{sup: true, image: "sha256:" + strings.Repeat("9", 64)}, "image_digest"},
	} {
		evExpectFailure(t, c.name, evCompareEvidence(a, evSynthLog(c.o), evCompareRepeat, expect), c.want)
	}
	// A wrong commit: repeat expects one sha, historical expects candidate then base.
	evExpectFailure(t, "wrong repeat commit", evCompareEvidence(a, a, evCompareRepeat, []string{strings.Repeat("3", 40)}), "expected")
	const baseSHA = "2222222222222222222222222222222222222222"
	cand, base := evSynthLog(evSynthOpts{sup: true}), evSynthLog(evSynthOpts{commit: baseSHA})
	evExpectFailure(t, "wrong historical commit", evCompareEvidence(cand, base, evCompareHistorical, []string{evSynthSHA, strings.Repeat("3", 40)}), "expected")
	evExpectFailure(t, "swapped historical commits", evCompareEvidence(cand, base, evCompareHistorical, []string{baseSHA, evSynthSHA}), "expected")
}

func TestEvidenceStatsCheckCompareRecordsAcrossSides(t *testing.T) {
	t.Parallel()
	a := evSynthLog(evSynthOpts{sup: true})
	expect := []string{evSynthSHA}
	// Each phase's records must match across the sides.
	for _, ph := range []string{"rel-base", "sup-base", "rel-idx", "rel-final"} {
		b := evReplaceInLine(a, `STATS-RECORD {"phase":"`+ph+`","kind":"table","name":"runs",`, `"pg_stats_md5":"aa-runs"`, `"pg_stats_md5":"aa-runs-CHANGED"`)
		if b == a {
			t.Fatalf("phase %s: the mutation did not apply", ph)
		}
		evExpectFailure(t, "records differ in "+ph, evCompareEvidence(a, b, evCompareRepeat, expect), "pg_stats_md5")
	}
	// A missing STATS-CHECK PASS for each required phase fails.
	for _, ph := range []string{"rel-base", "sup-base", "rel-idx", "rel-final"} {
		evExpectFailure(t, "missing PASS "+ph, evCompareEvidence(evDropFirstLine(a, "STATS-CHECK PASS phase="+ph), a, evCompareRepeat, expect), "STATS-CHECK PASS lines for phase "+ph)
		// One record gone with PASS, STATS-COMPLETE and a records= count that agrees with the
		// shorter list: only the static completeness check can catch it.
		n := len(evParseEvidenceLog(a).records[ph])
		short := evDropLines(a, `STATS-RECORD {"phase":"`+ph+`","kind":"table","name":"runs",`)
		short = strings.Replace(short, fmt.Sprintf("STATS-CHECK PASS phase=%s records=%d", ph, n), fmt.Sprintf("STATS-CHECK PASS phase=%s records=%d", ph, n-1), 1)
		if strings.Count(short, "\n") != strings.Count(a, "\n")-1 || !strings.Contains(short, fmt.Sprintf("phase=%s records=%d\n", ph, n-1)) {
			t.Fatalf("phase %s: the missing-record mutation did not apply", ph)
		}
		evExpectFailure(t, "missing phase record "+ph, evCompareEvidence(short, a, evCompareRepeat, expect), "side a phase "+ph+": missing record table/runs")
		// The same record gone with the PASS count left as written: the count check catches it.
		evExpectFailure(t, "PASS count above the records "+ph, evCompareEvidence(evDropLines(a, `STATS-RECORD {"phase":"`+ph+`","kind":"table","name":"runs",`), a, evCompareRepeat, expect),
			fmt.Sprintf("side a: STATS-CHECK PASS phase=%s reports records=%d, the log carries %d", ph, n, n-1))
	}
	// Both logs omit the same index record and its STATS-COMPLETE entry and keep their PASS
	// lines: the records= count no longer agrees with the records.
	dropIdx := func(text string) string {
		text = evDropLines(text, `STATS-RECORD {"phase":"rel-idx","kind":"index","name":"runs_terminal_end_idx"`)
		return strings.Replace(text, "indexes=[runs_pkey,idx_runs_status,runs_terminal_end_idx]", "indexes=[runs_pkey,idx_runs_status]", 1)
	}
	if da := dropIdx(a); da == a || strings.Contains(da, "runs_terminal_end_idx") {
		t.Fatal("the index-omission mutation did not apply")
	} else {
		evExpectFailure(t, "matching index omission", evCompareEvidence(da, dropIdx(evSecondRun(a)), evCompareRepeat, expect), "STATS-CHECK PASS phase=rel-idx reports records=")
	}
	// A count token with trailing text is no count: the PASS line's count is refused.
	nBase := len(evParseEvidenceLog(a).records["rel-base"])
	bad := strings.Replace(a, fmt.Sprintf("STATS-CHECK PASS phase=rel-base records=%d\n", nBase), fmt.Sprintf("STATS-CHECK PASS phase=rel-base records=%dgarbage\n", nBase), 1)
	if bad == a {
		t.Fatal("the malformed-count mutation did not apply")
	}
	evExpectFailure(t, "malformed records count", evCompareEvidence(bad, a, evCompareRepeat, expect), "side a: STATS-CHECK PASS phase=rel-base carries no whole records= count")
	// STATS-COMPLETE index list that does not match the index records.
	b := strings.Replace(a, "STATS-COMPLETE phase=rel-idx tables=["+strings.Join(evCoveredTables, ",")+"] indexes=[runs_pkey,idx_runs_status,runs_terminal_end_idx]",
		"STATS-COMPLETE phase=rel-idx tables=["+strings.Join(evCoveredTables, ",")+"] indexes=[runs_pkey,idx_runs_status]", 1)
	if b == a {
		t.Fatal("the STATS-COMPLETE mutation did not apply")
	}
	evExpectFailure(t, "STATS-COMPLETE mismatch", evCompareEvidence(b, a, evCompareRepeat, expect), "outside the covered list")
	// A matching omission: the covered table is gone from both sides' records, the PASS markers stay.
	gone := evDropLines(a, `STATS-RECORD {"phase":"rel-base","kind":"table","name":"run_usage"`)
	evExpectFailure(t, "matching omission", evCompareEvidence(gone, gone, evCompareRepeat, expect), "missing record table/run_usage")
	// A required field dropped from every table record on both sides: the records still compare
	// equal field by field, so only the required-field check refuses them.
	thin := strings.ReplaceAll(a, `"pg_stats_full_md5":"v-pg_stats_full_md5",`, "")
	if thin == a {
		t.Fatal("the required-field mutation did not apply")
	}
	evExpectFailure(t, "required field omitted on both sides", evCompareEvidence(thin, evSecondRun(thin), evCompareRepeat, expect), "lacks required field pg_stats_full_md5")
}

func TestEvidenceStatsCheckCompareShapesAndGroups(t *testing.T) {
	t.Parallel()
	a := evSynthLog(evSynthOpts{sup: true})
	expect := []string{evSynthSHA}
	shape := "PLAN-SHAPE group=rel-base key=rel-owner-30d-harness/AnalyticsOwnerReliability/custom "
	evExpectFailure(t, "missing shape", evCompareEvidence(evDropFirstLine(a, shape), a, evCompareRepeat, expect), "0 PLAN-SHAPE lines")
	evExpectFailure(t, "duplicate shape", evCompareEvidence(a+evLineStartingWith(a, shape)+"\n", a, evCompareRepeat, expect), "2 PLAN-SHAPE lines")
	evExpectFailure(t, "unexpected shape", evCompareEvidence(a+strings.Replace(evLineStartingWith(a, shape), "key=rel-owner-30d-harness/AnalyticsOwnerReliability/custom", "key=rel-extra/Stmt/custom", 1)+"\n", a, evCompareRepeat, expect), "not in the inventory")
	evExpectFailure(t, "shared-key sql difference", evCompareEvidence(a, strings.Replace(a, "sql=sqlmd5", "sql=other", 1), evCompareRepeat, expect), "statement text or arguments differ")
	evExpectFailure(t, "shared-key args difference", evCompareEvidence(a, strings.Replace(a, "args=argsmd5", "args=other", 1), evCompareRepeat, expect), "statement text or arguments differ")
	evExpectFailure(t, "tree difference", evCompareEvidence(a, strings.Replace(a, "1:Seq Scan,rel=runs", "1:Index Scan,rel=runs", 1), evCompareRepeat, expect), "plan trees differ")
	evExpectFailure(t, "inventory difference", evCompareEvidence(a, evDropFirstLine(evDropFirstLine(a, "PLAN-SHAPE-INVENTORY group=rel-idx key=rel-admin-all-30d-harness/AnalyticsAllReliability/generic"), "PLAN-SHAPE group=rel-idx key=rel-admin-all-30d-harness/AnalyticsAllReliability/generic"), evCompareRepeat, expect), "inventor")
	for _, g := range []string{"rel-base", "rel-idx", "sup-base"} {
		evExpectFailure(t, "empty group "+g, evCompareEvidence(evDropLines(evDropLines(a, "PLAN-SHAPE-INVENTORY group="+g+" "), "PLAN-SHAPE group="+g+" "), a, evCompareRepeat, expect), "workload group is empty")
	}
	// Mode checks on the supporting group.
	noSup := evSynthLog(evSynthOpts{})
	evExpectFailure(t, "repeat with one side missing sup-base", evCompareEvidence(a, noSup, evCompareRepeat, expect), "sup-base")
	const baseSHA = "2222222222222222222222222222222222222222"
	baseWithSup := evSynthLog(evSynthOpts{sup: true, commit: baseSHA})
	evExpectFailure(t, "historical base carrying sup-base", evCompareEvidence(a, baseWithSup, evCompareHistorical, []string{evSynthSHA, baseSHA}), "sup-base")
	candNoSup := evSynthLog(evSynthOpts{})
	baseNoSup := evSynthLog(evSynthOpts{commit: baseSHA})
	evExpectFailure(t, "historical candidate missing sup-base", evCompareEvidence(candNoSup, baseNoSup, evCompareHistorical, []string{evSynthSHA, baseSHA}), "sup-base")
	// The removed sup-base checkpoint with shapes and the marker kept: the log is internally
	// complete otherwise, but the proof for the phase is gone.
	removed := evDropLines(evDropLines(evDropLines(a, "STATS-CHECK PASS phase=sup-base"), "STATS-COMPLETE phase=sup-base"), `STATS-RECORD {"phase":"sup-base"`)
	evExpectFailure(t, "removed sup-base checkpoint", evCompareEvidence(removed, a, evCompareRepeat, expect), "sup-base")
	// Stats failures are reported before (and instead of) shape failures.
	both := evDropFirstLine(strings.Replace(a, "sql=sqlmd5", "sql=other", 1), "STATS-CHECK PASS phase=rel-idx")
	res := evCompareEvidence(both, a, evCompareRepeat, expect)
	if joined := strings.Join(res.Failures, "\n"); !strings.Contains(joined, "STATS-CHECK PASS") || strings.Contains(joined, "PLAN-SHAPE") || strings.Contains(joined, "statement text") {
		t.Errorf("the statistics proof must be checked first and be fatal: %v", res.Failures)
	}
}

func evLineStartingWith(text, prefix string) string {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func TestEvidenceStatsCheckValidateReference(t *testing.T) {
	t.Parallel()
	ref := evParseEvidenceLog(evSynthLog(evSynthOpts{sup: true}))
	local := map[string]string{"ONLY": "", "REL_INDEX": ""}
	tree := map[string]string{"overlay_sha256": strings.Repeat("b", 64), "image_digest": "sha256:" + strings.Repeat("c", 64)}
	if f := evValidateReference(ref, local, tree); len(f) != 0 {
		t.Fatalf("a matching reference must pass: %v", f)
	}
	for name, c := range map[string]struct {
		text  string
		local map[string]string
		tree  map[string]string
		want  string
	}{
		"two runs":  {evSynthLog(evSynthOpts{}) + evSynthLog(evSynthOpts{}), local, tree, "exactly one run"},
		"no marker": {evDropLines(evSynthLog(evSynthOpts{}), "EVIDENCE-RUN COMPLETE"), local, tree, "exactly one run"},
		"spend":     {evSynthLog(evSynthOpts{env: map[string]string{"SPEND": ""}}), local, tree, "SPEND"},
		"reseed":    {evSynthLog(evSynthOpts{env: map[string]string{"RESEED": "1"}}), local, tree, "RESEED"},
		"only":      {evSynthLog(evSynthOpts{}), map[string]string{"ONLY": "rel-", "REL_INDEX": ""}, tree, "ONLY"},
		"rel index": {evSynthLog(evSynthOpts{}), map[string]string{"ONLY": "", "REL_INDEX": "1"}, tree, "REL_INDEX"},
		"overlay":   {evSynthLog(evSynthOpts{}), local, map[string]string{"overlay_sha256": "x", "image_digest": tree["image_digest"]}, "overlay_sha256"},
		"image":     {evSynthLog(evSynthOpts{}), local, map[string]string{"overlay_sha256": tree["overlay_sha256"], "image_digest": "y"}, "image_digest"},
	} {
		f := evValidateReference(evParseEvidenceLog(c.text), c.local, c.tree)
		if len(f) == 0 || !strings.Contains(strings.Join(f, " "), c.want) {
			t.Errorf("%s: failures %v do not contain %q", name, f, c.want)
		}
	}
}

func TestEvidenceStatsCheckPlanDocuments(t *testing.T) {
	t.Parallel()
	doc := func(plan string) []byte { return []byte(`[{"Plan": ` + plan + `}]`) }
	scan := func(nodeType, rel, idx string) string {
		s := `{"Node Type": "` + nodeType + `", "Relation Name": "` + rel + `"`
		if idx != "" {
			s += `, "Index Name": "` + idx + `"`
		}
		return s + `}`
	}
	join := `{"Node Type": "Nested Loop", "Plans": [` + scan("Index Scan", "runs", "runs_pkey") + `, ` + scan("Seq Scan", "users", "") + `,
	  {"Node Type": "Function Scan", "Relation Name": "pg_timezone_names"}, {"Node Type": "CTE Scan", "CTE Name": "cohort"}]}`
	rels, idx, err := evPlanRelations(doc(join))
	if err != nil || !slices.Equal(rels, []string{"runs", "users"}) || !slices.Equal(idx, []string{"runs_pkey"}) {
		t.Errorf("relations = %v, indexes = %v, err = %v", rels, idx, err)
	}
	if _, _, err := evPlanRelations([]byte(`not json`)); err == nil {
		t.Error("a malformed document must fail")
	}
	if _, _, err := evPlanRelations([]byte(`[{"NoPlan": 1}]`)); err == nil {
		t.Error("a document without a Plan must fail")
	}
	update := func(child string) []byte {
		return doc(`{"Node Type": "ModifyTable", "Relation Name": "runs", "Plans": [` + child + `]}`)
	}
	if err := evOnlySeqScanOn(update(scan("Seq Scan", "runs", "")), "runs"); err != nil {
		t.Errorf("a single Seq Scan on runs must pass: %v", err)
	}
	// A plain EXPLAIN of the landable UPDATE: the Seq Scan of runs carries subplans that aggregate a
	// sorted generate_series Function Scan. That node has a "Function Name" and no "Relation Name",
	// so it is not a scan of a relation and the plan still holds exactly one Seq Scan on runs.
	genSeries := `{"Node Type": "Aggregate", "Parent Relationship": "SubPlan", "Subplan Name": "SubPlan 1", "Plans": [
	  {"Node Type": "Sort", "Parent Relationship": "Outer", "Plans": [
	    {"Node Type": "Function Scan", "Parent Relationship": "Outer", "Function Name": "generate_series", "Alias": "g"}]}]}`
	withSubplans := func(sub string) []byte {
		return update(`{"Node Type": "Seq Scan", "Parent Relationship": "Outer", "Relation Name": "runs", "Alias": "runs", "Plans": [` + sub + `]}`)
	}
	if err := evOnlySeqScanOn(withSubplans(genSeries), "runs"); err != nil {
		t.Errorf("a Seq Scan on runs with generate_series subplans must pass: %v", err)
	}
	otherScan := `{"Node Type": "Aggregate", "Parent Relationship": "SubPlan", "Subplan Name": "SubPlan 1", "Plans": [
	  {"Node Type": "Seq Scan", "Parent Relationship": "Outer", "Relation Name": "users", "Alias": "users"}]}`
	if err := evOnlySeqScanOn(withSubplans(otherScan), "runs"); err == nil {
		t.Error("a subplan that scans another relation must fail")
	}
	for name, child := range map[string]string{
		"index scan":   scan("Index Scan", "runs", "runs_pkey"),
		"bitmap scan":  scan("Bitmap Heap Scan", "runs", ""),
		"other table":  scan("Seq Scan", "users", ""),
		"two scans":    `{"Node Type": "Nested Loop", "Plans": [` + scan("Seq Scan", "runs", "") + `, ` + scan("Seq Scan", "runs", "") + `]}`,
		"index in seq": scan("Seq Scan", "runs", "runs_pkey"),
	} {
		if err := evOnlySeqScanOn(update(child), "runs"); err == nil {
			t.Errorf("%s: want a failure", name)
		}
	}
}

func TestEvidenceStatsCheckPin(t *testing.T) {
	t.Parallel()
	const id = "7400000000000000001/1733200000.123456/16384/uzi"
	if err := evCheckPin(1, nil, id, nil, id, nil); err != nil {
		t.Fatalf("the proven, same database must pass: %v", err)
	}
	cases := map[string]struct {
		err  error
		want string
	}{
		"no marker":               {evCheckPin(0, nil, id, nil, id, nil), "0 marker rows"},
		"two markers":             {evCheckPin(2, nil, id, nil, id, nil), "2 marker rows"},
		"marker unreadable":       {evCheckPin(0, errors.New("relation does not exist"), id, nil, id, nil), "marker is not proven: relation does not exist"},
		"pin identity unreadable": {evCheckPin(1, nil, "", errors.New("boom"), id, nil), "pin connection identity: boom"},
		"harness identity error":  {evCheckPin(1, nil, id, nil, "", errors.New("boom")), "harness connection identity: boom"},
		"another server":          {evCheckPin(1, nil, "7400000000000000002/1733200000.5/16384/uzi", nil, id, nil), "reached a different database"},
		"another database":        {evCheckPin(1, nil, "7400000000000000001/1733200000.123456/16999/other", nil, id, nil), "reached a different database"},
		"empty identities":        {evCheckPin(1, nil, "", nil, "", nil), "reached a different database"},
	}
	for name, c := range cases {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) {
			t.Errorf("%s: want an error containing %q, got %v", name, c.want, c.err)
		}
	}
}

// TestEvidenceStatsCheckCompareObservations: a side whose TIMING or REQUEST lines are missing,
// duplicated or unexpected never yields a clean comparison (CodeRabbit review on PR #4984).
func TestEvidenceStatsCheckCompareObservations(t *testing.T) {
	t.Parallel()
	a := evSynthLog(evSynthOpts{sup: true})
	b := evSecondRun(a)
	repeat := func(x, y string) evCompareResult {
		return evCompareEvidence(x, y, evCompareRepeat, []string{evSynthSHA})
	}
	evExpectFailure(t, "side b without TIMING lines", repeat(a, evDropLines(b, "TIMING ")), `side b: 0 lines "TIMING rel-base rel-owner-30d-harness mode=custom"`)
	evExpectFailure(t, "side b without REQUEST lines", repeat(a, evDropLines(b, "REQUEST ")), "side b: no reliability REQUEST line at rel-base")
	evExpectFailure(t, "side b missing one timing line", repeat(a, evDropFirstLine(b, "TIMING rel-idx ")), `side b: 0 lines "TIMING rel-idx rel-admin-all-30d-harness mode=custom"`)
	// Both sides omitting the same line still fails: the expected lines come from the inventory.
	evExpectFailure(t, "both sides missing the same timing line",
		repeat(evDropFirstLine(a, "TIMING rel-idx "), evDropFirstLine(b, "TIMING rel-idx ")), `side a: 0 lines "TIMING rel-idx rel-admin-all-30d-harness mode=custom"`)
	evExpectFailure(t, "side b with a duplicated timing line",
		repeat(a, strings.Replace(b, "REQUEST rel-base rel-owner-30d-harness", "TIMING rel-base sup-owner-30d mode=generic n=20 reduced=false median=1.0ms p95=2.0ms max=3.0ms jit=off pid=1\nREQUEST rel-base rel-owner-30d-harness", 1)),
		`side b: 2 lines "TIMING rel-base sup-owner-30d mode=generic", want 1`)
	evExpectFailure(t, "side b with a timing line for no inventory workload",
		repeat(a, strings.Replace(b, "REQUEST rel-base rel-owner-30d-harness", "TIMING rel-base rel-ghost mode=custom n=20 reduced=false median=1.0ms p95=2.0ms max=3.0ms jit=off pid=1\nREQUEST rel-base rel-owner-30d-harness", 1)),
		`unexpected timing line "TIMING rel-base rel-ghost mode=custom"`)
	evExpectFailure(t, "side b without its supporting timing lines", repeat(a, evDropLines(b, "TIMING rel-base sup-")), `side b: 0 lines "TIMING rel-base sup-owner-30d mode=custom"`)
	evExpectFailure(t, "side b without its supporting-only request", repeat(a, evDropLines(b, "REQUEST rel-base rel-owner-30d-only")), "side b: no supporting-only REQUEST line")
	evExpectFailure(t, "side b missing a reliability request", repeat(a, evDropLines(b, "REQUEST rel-idx ")), "reliability REQUEST lines differ")
	evExpectFailure(t, "side b with a duplicated request",
		repeat(a, strings.Replace(b, "EVIDENCE-RUN COMPLETE", "REQUEST rel-base rel-owner-30d-harness n=20 timeouts=0 warm_timeouts=0 total median=1.0ms p95=2.0ms max=3.0ms | step medians: auth=0.1ms history=0.2ms cohort+decode=0.3ms latest=0.4ms supporting=0.5ms\nEVIDENCE-RUN COMPLETE", 1)), "side b: duplicate REQUEST line for rel-base rel-owner-30d-harness")
	// UZI_EVIDENCE_LABEL prefixes the phase of both TIMING and REQUEST lines. Two logs labelled
	// differently still validate, and every observation pairs with its counterpart.
	label := func(text, l string) string {
		text = strings.ReplaceAll(text, "TIMING rel-", "TIMING "+l+"rel-")
		return strings.ReplaceAll(text, "REQUEST rel-", "REQUEST "+l+"rel-")
	}
	la, lb := label(a, "one-"), label(b, "two-")
	res := repeat(la, lb)
	if len(res.Failures) != 0 {
		t.Fatalf("differently labelled logs must pass: %v", res.Failures)
	}
	parsed := evParseEvidenceLog(la)
	if want := 2 * (len(parsed.timings) + len(parsed.requests)); len(res.Side) != want {
		t.Errorf("side-by-side has %d lines, want %d", len(res.Side), want)
	}
	for _, l := range res.Side {
		if strings.Contains(l, "no matching line") {
			t.Errorf("an observation did not pair across differently labelled logs: %v", res.Side)
			break
		}
	}
	// A relabelled copy of one run is still one run given twice.
	evExpectFailure(t, "relabelled copy", repeat(label(a, "one-"), label(a, "two-")), "identical TIMING and REQUEST lines")
	// So is a reordered one: move the first TIMING and the first REQUEST line to the end of the run.
	reorder := func(text string) string {
		for _, prefix := range []string{"TIMING ", "REQUEST "} {
			lines := strings.Split(text, "\n")
			i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
			moved := lines[i]
			lines = slices.Delete(lines, i, i+1)
			text = strings.Replace(strings.Join(lines, "\n"), "EVIDENCE-RUN COMPLETE", moved+"\nEVIDENCE-RUN COMPLETE", 1)
		}
		return text
	}
	if ra := reorder(a); ra == a {
		t.Fatal("reorder left the log unchanged")
	}
	evExpectFailure(t, "reordered relabelled copy", repeat(label(a, "one-"), label(reorder(a), "two-")), "identical TIMING and REQUEST lines")

	// A repeated MODES entry would double every expected count and let duplicated lines match.
	dm := evSynthLog(evSynthOpts{sup: true, env: map[string]string{"MODES": "custom,custom"}})
	evExpectFailure(t, "repeated timing mode", repeat(dm, evSecondRun(dm)), `side a: EVIDENCE-ENV MODES="custom,custom" repeats timing mode "custom"`)

	// Key-only observations lack their measurements.
	evExpectFailure(t, "timing line without measurements",
		repeat(a, strings.Replace(b, " mode=generic n=20 reduced=false median=1.0ms p95=2.0ms max=3.0ms jit=off pid=1", " mode=generic", 1)),
		"side b: TIMING line without its measurements")
	evExpectFailure(t, "request line without measurements",
		repeat(a, strings.Replace(b, "REQUEST rel-idx rel-admin-all-30d-harness n=20 timeouts=0 warm_timeouts=0 total median=1.0ms p95=2.0ms max=3.0ms", "REQUEST rel-idx rel-admin-all-30d-harness", 1)),
		"side b: REQUEST line without its measurements")
	// A line cut after its totals has lost the rest of its measurements.
	evExpectFailure(t, "request line cut after max",
		repeat(a, strings.Replace(b, "max=3.0ms | step medians: auth=0.1ms history=0.2ms cohort+decode=0.3ms latest=0.4ms supporting=0.5ms\nREQUEST rel-idx", "max=3.0ms\nREQUEST rel-idx", 1)),
		"side b: REQUEST line without its measurements")
	evExpectFailure(t, "timing line cut after max",
		repeat(a, strings.Replace(b, " mode=generic n=20 reduced=false median=1.0ms p95=2.0ms max=3.0ms jit=off pid=1", " mode=generic n=20 reduced=false median=1.0ms p95=2.0ms max=3.0ms", 1)),
		"side b: TIMING line without its measurements")
	// Zero durations and timeout samples are valid measurements.
	zero := strings.ReplaceAll(b, "median=1.0ms p95=2.0ms max=3.0ms", "median=0.0ms p95=0.0ms max=0.0ms")
	zero = strings.ReplaceAll(zero, "n=20 timeouts=0 warm_timeouts=0", "n=20 timeouts=3 warm_timeouts=1")
	if zero == b {
		t.Fatal("the zero-measurement mutation did not apply")
	}
	if res := repeat(a, zero); len(res.Failures) != 0 {
		t.Fatalf("zero durations and timeout counts must pass: %v", res.Failures)
	}

	// Historical: the base carries no supporting evidence, the candidate must carry both classes.
	const baseSHA = "2222222222222222222222222222222222222222"
	hist := func(x, y string) evCompareResult {
		return evCompareEvidence(x, y, evCompareHistorical, []string{evSynthSHA, baseSHA})
	}
	cand := evSynthLog(evSynthOpts{sup: true})
	base := evSynthLog(evSynthOpts{commit: baseSHA})
	if res := hist(cand, base); len(res.Failures) != 0 {
		t.Fatalf("historical clean comparison: %v", res.Failures)
	}
	evExpectFailure(t, "historical candidate without supporting timing lines", hist(evDropLines(cand, "TIMING rel-base sup-"), base), `side a: 0 lines "TIMING rel-base sup-owner-30d mode=custom"`)
	evExpectFailure(t, "historical candidate without its supporting-only request", hist(evDropLines(cand, "REQUEST rel-base rel-owner-30d-only"), base), "side a: no supporting-only REQUEST line")
	evExpectFailure(t, "historical base without TIMING lines", hist(cand, evDropLines(base, "TIMING ")), `side b: 0 lines "TIMING rel-base rel-owner-30d-harness mode=custom"`)
	evExpectFailure(t, "historical base without REQUEST lines", hist(cand, evDropLines(base, "REQUEST ")), "side b: no reliability REQUEST line at rel-base")
	evExpectFailure(t, "historical base with a supporting-only request",
		hist(cand, strings.Replace(base, "EVIDENCE-RUN COMPLETE", "REQUEST rel-base rel-owner-30d-only n=20 timeouts=0 warm_timeouts=0 total median=1.0ms p95=2.0ms max=3.0ms | step medians: auth=0.1ms history=0.2ms cohort+decode=0.3ms latest=0.4ms supporting=0.5ms\nEVIDENCE-RUN COMPLETE", 1)),
		"side b: unexpected supporting-only REQUEST line")
}
