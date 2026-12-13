package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/autoselect"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/toolprofile"
)

// Judge scan caps (PRD #46 Decision 4 + audit L1): the command-not-found pre-scan
// runs off the hot request path (at claim assembly) and bounds what it inspects so a
// pathological run can't make it expensive.
const (
	// judgeToolTraceRowCap bounds the trace fetch. It was 2000 while the query
	// returned tool_result ONLY; PRD #121 M3 widened it to both kinds, which
	// interleave roughly 1:1, so leaving it at 2000 would have HALVED the existing
	// detection's reach — the widening would have made the scan worse. The extra
	// rows are short tool_use command payloads; the fetch was never byte-bounded
	// (judgeScanByteBudget bounds SCANNING, not fetching).
	judgeToolTraceRowCap int32 = 4000
	// judgeScanByteBudget counts tool_result text ONLY, exactly as before the
	// widening, so the existing detection's per-byte reach is unchanged.
	judgeScanByteBudget = 512 * 1024
	// judgeCommandByteBudget bounds the tool_use command index that feeds
	// suppression. Its own, much smaller budget: commands are short, and spending
	// the scan budget on them would shrink the detection it exists to refine.
	judgeCommandByteBudget = 128 * 1024
	judgeMaxMissingTools   = 20  // distinct missing tools reported
	judgeEvidenceMaxLen    = 200 // per-hit evidence cap (chars)
	// judgeMissCandidateCap is how many candidates the scan collects BEFORE
	// suppression. judgeMaxMissingTools both caps and short-circuits the scan, so
	// collecting only 20 would let suppression shrink the reported set below what
	// the cap was ever meant to allow (20 candidates, 15 suppressed → 5 reported,
	// while 5 further genuine misses went unscanned). Collect double, then truncate.
	//
	// This NARROWS that gap; it does not close it, and the truncation is SILENT
	// either way — nothing in JudgeSignal marks a run whose misses were cut off.
	// With 25 of 40 candidates suppressed you report 15 while further genuine misses
	// went unscanned. Measured: 60 distinct missing tools → 40 candidates → 20
	// reported, no marker anywhere. The 20-cap silence is pre-existing behaviour
	// (the old scan capped identically); doubling only makes it rarer. A run
	// legitimately missing 40 tools is broken in a way one signal cannot convey.
	judgeMissCandidateCap = 2 * judgeMaxMissingTools
)

// judgeKnownTargetsCap bounds the improve_uzi target menu delivered on a judge claim
// (issue #232). Bounded so a user with a large backlog cannot bloat the claim/prompt.
const judgeKnownTargetsCap int32 = 50

// JudgeSignal is the API-side deterministic pre-scan the judge claim carries (PRD #46
// Decision 4): command-not-found / missing-executable hits found in the reviewed
// run's tool_result output. The judge interprets them (which tool, which agent) and,
// if the model call fails, they are the deterministic fallback recommendation.
type JudgeSignal struct {
	MissingTools []ToolMiss `json:"missing_tools"`
}

// ToolMiss is one deterministic command-not-found hit: the executable a shell could
// not find and the trimmed line that flagged it (bounded — never raw output wholesale).
type ToolMiss struct {
	Command  string `json:"command"`
	Evidence string `json:"evidence"`
}

// missCandidate is a command-not-found hit BEFORE suppression: the ToolMiss fields
// plus the seq of the trace row that produced it (PRD #121 M3). The seq is what makes
// "the same run LATER ran this tool green" an ordering claim the code can state and a
// test can pin. Before the trace widened, "later" was expressible only as "a larger
// slice index" — correct solely by virtue of the query's ORDER BY, which the pure
// scan function could neither see nor assert.
type missCandidate struct {
	Command  string
	Evidence string
	Seq      int32
}

// Command-not-found patterns, ordered high- to lower-confidence. They only FLAG
// missing-executable evidence for the judge to interpret; none decides anything.
var (
	reCmdNotFound    = regexp.MustCompile(`([A-Za-z0-9_.+-]+): command not found`)                    // bash: `foo: command not found`
	reCmdNotFoundZsh = regexp.MustCompile(`command not found: ([A-Za-z0-9_.+-]+)`)                    // zsh: `command not found: foo`
	reExecNotFound   = regexp.MustCompile(`exec: "?([A-Za-z0-9_./+-]+)"?: executable file not found`) // Go exec.LookPath
	reShNotFound     = regexp.MustCompile(`([A-Za-z0-9_.+-]+): not found\b`)                          // dash/busybox: `foo: not found`
)

// Shell FUNCTION DEFINITION patterns. shellFunctionNames uses these to index the
// names a repo defines as shell functions, so a bare-name `command not found` for a
// function (e.g. a repo-local `db_psql` whose body a subshell could not resolve) is
// suppressed rather than reported as a missing worker tool. Both are constrained to the
// SHELL definition shapes so a printed source line in ANOTHER language does not read as a
// shell-function def and over-suppress a genuine miss: judge tool_result payloads
// routinely carry source code (a cat/grep of a file under review), and a JS
// `function serve(opts) {` or a Go `func build() {` would otherwise index `serve`/`build`
// and cancel a real `serve`/`build: command not found`. The captured group ([1]) is the
// function name.
//
// Residual, accepted (this file's conservative-under-suppression philosophy, matching
// pinned/invoked): a COLUMN-0 (unindented) statement-leading ZERO-ARG `name() {` in another
// language — or such a def written into a file via a heredoc body, whose lines are also at
// column 0 — is indistinguishable from a shell def and is still indexed. Dropping a real miss
// that shares a name with such a def is the safe direction — a false "install this tool" is
// worse than a missed one. INDENTED foreign methods (`  serve() {` in a cat'd class body) and
// `(`-preceded function expressions (a JS IIFE/callback) are NOT indexed: the anchor is
// column 0 or a `;&|` separator, deliberately not indentation and not `(`.
var (
	// reShellFuncPosix matches the POSIX form `name() { … }` (optionally `function name() {`).
	// (?m) so `^` matches each LINE start (a def sits deep in a cat'd script, preceded by a
	// real newline, not at string start). Anchored on a statement boundary that is COLUMN 0
	// (line start, NO leading indentation) or right after a `;&|` command separator — NOT on
	// bare whitespace and NOT on indentation, so a `func name()` in printed Go/C source (its
	// name is not statement-leading; `func ` precedes it) and an INDENTED zero-arg method
	// `  serve() {` in a cat'd class body are both excluded. The empty `()` is required, so a
	// `name(args) {` never matches here.
	reShellFuncPosix = regexp.MustCompile(`(?m)(?:^|[;&|]\s*)(?:function\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*\(\s*\)\s*\{`)
	// reShellFuncKeyword matches the ksh/bash keyword form `function name { … }` (optionally
	// `function name() {`). Like reShellFuncPosix it is (?m) and anchored on a statement
	// boundary that is COLUMN 0 or right after a `;&|` separator (NOT indentation, NOT after
	// `(`), and the trailing shell body brace `{` is required. So a JS `function serve(opts) {`
	// (non-empty parens), a zero-arg `export function serve() {` or `const f = function serve()
	// {` (not statement-leading), a `(`-preceded `setTimeout(function tick() {` (an IIFE/
	// callback), and a prose "the function serve" (no brace) are all excluded, while
	// `function db_psql {` and `function db_psql() {` at a statement boundary match.
	reShellFuncKeyword = regexp.MustCompile(`(?m)(?:^|[;&|]\s*)function\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:\(\s*\)\s*)?\{`)
)

// shellNames are the interpreters that REPORT a missing command; they are never the
// missing command themselves, so the bash/zsh forms (`zsh: command not found: foo`)
// would otherwise flag the shell prefix. Filtered out of the results.
//
// The path entries (`/bin/sh`, `/bin/bash`, `/usr/bin/env`) are now UNREACHABLE, since
// normalizeCommandToken basenames before this map is consulted and the bare names below
// already cover them. Kept rather than deleted: harmless, and removing them would make
// this map silently wrong again if the basenaming were ever reverted.
var shellNames = map[string]bool{
	"bash": true, "zsh": true, "sh": true, "dash": true, "ash": true, "ksh": true,
	"fish": true, "/bin/sh": true, "/bin/bash": true, "/usr/bin/env": true, "env": true,
}

// noisyShToken matches tokens the low-confidence `X: not found` (sh/busybox) form
// commonly mis-flags but that are never a missing WORKER TOOL: HTTP status / line
// numbers (404, 1) and shared-object / archive / header files (libssl.so.1, foo.o,
// bar.h). Applied ONLY to reShNotFound; the explicit "command not found" forms are
// high-confidence and unfiltered. A generic English word ("key: not found") still
// matches here, but is now handled downstream: scanCommandNotFound corroborates the
// low-confidence hit against the run's invoked commands (invokedExecutables), so a
// token in this form the run never actually invoked as a command is dropped rather
// than passed to the judge.
var noisyShToken = regexp.MustCompile(`(?i)^\d+$|\.(so|a|o|h|dll|dylib|la|lo)(\.\d+)*$`)

// forEachNotFound applies every command-not-found pattern to one payload's text,
// calling fn(command, evidence, lowConfidence) per hit with the noise filter already
// applied to the low-confidence sh form. lowConfidence is false for the three explicit
// "command not found" / exec forms and true for the reShNotFound (`X: not found`)
// dash/busybox shape, so callers can corroborate only the weak form. Single
// implementation so the scan and the same-result veto (observedGreenTools) can never
// disagree about what "reports X missing" means.
func forEachNotFound(text string, fn func(cmd, evidence string, lowConfidence bool)) {
	for _, m := range reCmdNotFound.FindAllStringSubmatch(text, -1) {
		fn(m[1], m[0], false)
	}
	for _, m := range reCmdNotFoundZsh.FindAllStringSubmatch(text, -1) {
		fn(m[1], m[0], false)
	}
	for _, m := range reExecNotFound.FindAllStringSubmatch(text, -1) {
		fn(m[1], m[0], false)
	}
	for _, m := range reShNotFound.FindAllStringSubmatch(text, -1) {
		if noisyShToken.MatchString(m[1]) {
			continue
		}
		fn(m[1], m[0], true)
	}
}

// payloadText renders a raw jsonb payload for pattern matching. tool_result payloads
// are jsonb, so embedded quotes arrive escaped as \" — unescape them so the
// exec: "cmd" form (Go's exec.LookPath error) matches.
func payloadText(p []byte) string {
	return strings.ReplaceAll(string(p), `\"`, `"`)
}

// normalizeCommandToken trims whitespace and surrounding quotes off a flagged
// executable name, then reduces it to its BASENAME.
//
// The basename is not cosmetic. reExecNotFound captures `/` and `.`, so Go's
// exec.LookPath error arrives as a full path, and without this the scan carried it
// through in two damaging ways: the recommendation's target became `/usr/bin/jq`
// rather than `jq` — and `(category, target)` is the coordinate the cross-run backlog
// dedupes on, so the same tool split into separate rows per invocation path — and the
// `seen` map keyed on the raw token, so one run hitting both `jq: command not found`
// and `exec: "/usr/bin/jq"` produced TWO candidates for one tool, consuming two of the
// judgeMissCandidateCap slots.
//
// It also repairs a THIRD defect that predates the denylist work: executablesIn already
// basenames (basenameToken), so the `green` index and the same-result veto have always
// been keyed on basenames. A path-form candidate could therefore never match its own
// green entry — `/usr/bin/helm` against `helm` — which meant suppressResolved could not
// suppress it and observedGreenTools could not veto it. All three now agree.
func normalizeCommandToken(cmd string) string {
	trimmed := strings.Trim(strings.TrimSpace(cmd), `"'`)
	if trimmed == "" {
		return ""
	}
	return path.Base(trimmed)
}

// scanCommandNotFound flags missing-executable evidence in a run's tool_result
// payloads (PRD #46 Decision 4). It bounds the bytes inspected (judgeScanByteBudget),
// dedupes by command keeping the first evidence line AND its seq, and caps the
// candidate count. Pure over its input so it is unit-testable without a DB.
//
// It corroborates the low-confidence reShNotFound (`X: not found`) hits against
// invokedExecutables(rows): a token in that form the run never invoked as a command is
// a generic output word ("key: not found"), not a missing worker tool, and is dropped.
// The three high-confidence forms are unfiltered.
//
// It also suppresses names that are not gaps at all: the denylisted credential CLIs
// (toolprofile.DeniedExecutable), tools reached via a pinned `go run <module>@<version>`
// ref (goRunPinnedTools), and names the run DEFINES as a shell function anywhere in the
// trace (shellFunctionNames) — a subshell that cannot see a repo-local function reports
// `db_psql: command not found`, but nothing is missing to install.
//
// 🔴 THE REGEXES RUN OVER tool_result ROWS ONLY. That is load-bearing, not an
// optimization. Since PRD #121 M3 the trace carries both kinds; a tool_use payload
// holds the command the agent TYPED, which by definition never ran. Feeding those to
// these patterns would make an agent typing `echo "foo: command not found"` report
// `foo` as a missing tool — a brand-new false positive the widening itself would
// introduce, in the function whose whole job this milestone is to make more accurate.
//
// It ALSO ignores tool_result rows produced by a NON-execution tool (Read/Edit/Grep/Glob,
// indexed by nonExecToolUseIDs): that content is FILE TEXT surfaced by the tool, not shell
// stderr, so a `<tool>: command not found` quoted inside a fixture, comment or doc must not
// read as a missing worker tool (issue #326). A tool_result whose originating tool_use is
// ABSENT from the window is deliberately still scanned — the high-confidence forms must
// report even with no invocation to corroborate against.
func scanCommandNotFound(rows []store.ListToolTraceForRunRow) []missCandidate {
	return scanCommandNotFoundScrubbed(rows, nil)
}

// scanCommandNotFoundScrubbed is scanCommandNotFound with an optional row-text scrub (a
// provider-bound judge, PRD #4322 M1a) applied to each whole tool_result payload BEFORE the
// scan budget cut, the pattern match and the evidence clip. nil keeps vendor mode byte-identical.
func scanCommandNotFoundScrubbed(rows []store.ListToolTraceForRunRow, scrub func(string) string) []missCandidate {
	invoked := invokedExecutables(rows)
	pinned := goRunPinnedTools(rows)
	funcs := shellFunctionNames(rows)
	fileReads := nonExecToolUseIDs(rows)
	var out []missCandidate
	seen := map[string]bool{}
	scanned := 0

	for _, row := range rows {
		if row.Kind != "tool_result" {
			continue
		}
		// 🔴 issue #326: a Read/Edit/Grep/Glob result is FILE CONTENT surfaced by a
		// non-execution tool, not shell stderr — a `<tool>: command not found` quoted in a
		// fixture, comment or doc is not a missing worker tool. Skip such results. An
		// ABSENT originating tool_use is NOT skipped (the row window can start mid-run),
		// preserving the no-invocation high-confidence contract.
		if id, _ := toolResultOutcome(row.Payload); fileReads[id] {
			continue
		}
		if scanned >= judgeScanByteBudget || len(out) >= judgeMissCandidateCap {
			break
		}
		var texts []string
		if scrub != nil {
			// Provider judge: inspect only WHOLE rows, decoded. The budget cut, the pattern match
			// (it stops at `/` or `%`) and a JSON-escaped invisible separator (`\u001b`) can each
			// split a key into pieces the scrub no longer recognises, so a row that does not fit
			// the remaining budget, or does not decode, is omitted rather than cut. Each decoded
			// string value is scrubbed (key forms replaced, also across invisible runs, with
			// separators outside a key kept) and matched on its own, so fields never combine.
			// Command identity stays as extracted for the suppression lookups.
			if scanned+len(row.Payload) > judgeScanByteBudget {
				continue
			}
			decoded, ok := decodedPayloadStrings(row.Payload)
			if !ok {
				continue
			}
			scanned += len(row.Payload)
			for _, d := range decoded {
				texts = append(texts, scrub(d))
			}
		} else {
			text := string(row.Payload)
			if scanned+len(text) > judgeScanByteBudget {
				text = text[:judgeScanByteBudget-scanned]
			}
			scanned += len(text)
			texts = []string{payloadText([]byte(text))}
		}

		for _, text := range texts {
			forEachNotFound(text, func(cmd, evidence string, lowConfidence bool) {
				cmd = normalizeCommandToken(cmd)
				// A denylisted credential-bearing CLI (glab/gh/aws/az/…) is not a gap: it is
				// barred by Decision 6 and rejected when an admin allowlists it
				// (toolprofile.Denied). Recommending its installation can never be actioned,
				// so observing it absent is the policy working rather than a finding.
				//
				// FILTERED HERE, at collection, and that placement is load-bearing rather than
				// incidental: judgeMissCandidateCap short-circuits this loop, so a denied CLI
				// caught later (in suppressResolved, or downstream at recommendation time)
				// would still consume a candidate slot and crowd out a genuine miss — the
				// precise failure the cap's own comment above documents at length.
				//
				// SCOPE: this covers the DETERMINISTIC path only. The judge MODEL also reads
				// the sampled trace and can emit the same recommendation on its own; both
				// observed `glab` recommendations (runs b64b98f3, 1dfc65b4) came from a
				// `complete` model review, not from fallbackReview. JUDGE_SYSTEM_PROMPT names
				// the barred class so the model reclassifies to adjust_template/improve_agent,
				// which is the actionable category — that prompt line, not this filter, is
				// what addresses those two.
				//
				// pinned[cmd] is the same shape of not-a-gap: a tool the run invokes via
				// `go run <module>@<version>` is reached THROUGH that pinned ref and needs no
				// bare executable, so its `command not found` is by-design, not a missing
				// worker tool to install (judge rec run eaa26abe: golangci-lint reached via
				// `go run …/golangci-lint@v2.12.2`, then flagged missing). Filtered HERE for
				// the same candidate-slot reason as the denylist above. Presence-based, not
				// green/seq-gated like suppressResolved: the ref's mere presence proves the
				// canonical invocation does not need PATH, and the bare-name probe often comes
				// AFTER the successful `go run`.
				//
				// funcs[cmd] is the same shape of not-a-gap: a name the run DEFINES as a shell
				// function anywhere in the trace (shellFunctionNames) is not a missing worker
				// tool — a subshell that could not see the function reports `db_psql: command
				// not found`, but installing anything would be wrong. Presence-based, like
				// pinned above.
				if cmd == "" || shellNames[cmd] || toolprofile.DeniedExecutable(cmd) || pinned[cmd] || funcs[cmd] ||
					(lowConfidence && !invoked[cmd]) || seen[cmd] || len(out) >= judgeMissCandidateCap {
					return
				}
				seen[cmd] = true
				evidence = strings.TrimSpace(evidence)
				if len(evidence) > judgeEvidenceMaxLen {
					evidence = evidence[:judgeEvidenceMaxLen]
				}
				out = append(out, missCandidate{Command: cmd, Evidence: evidence, Seq: row.Seq})
			})
		}
	}
	return out
}

// invokedExecutables indexes the basenamed executables the run actually RAN as
// commands — every executable-position token of each tool_use Bash command, across
// the whole trace. It exists to corroborate the low-confidence `X: not found`
// (dash/busybox) form: a token in that form that the run never invoked as a command
// is a generic output word ("key: not found"), not a missing worker tool, and must
// not become a ToolMiss. This reuses tool_use command TEXT as an allow-signal only —
// it deliberately does NOT run the not-found patterns over tool_use payloads (see the
// load-bearing note on scanCommandNotFound). Bounded by judgeCommandByteBudget with
// the same check-before-add pattern as observedGreenTools so the constant is a true
// bound; a non-Bash tool_use yields an empty command and is skipped.
//
// Residual, stated rather than discovered later: a genuine miss that surfaces ONLY via
// the low-confidence `X: not found` form AND was invoked INDIRECTLY (protoc shelled out
// from `make build`, never typed in executable position) is not in this index, so it is
// dropped. That is the conservative direction this fix commits to — it favours killing
// the false positive over reporting an indirect miss, and the high-confidence forms and
// directly-invoked misses are unaffected.
func invokedExecutables(rows []store.ListToolTraceForRunRow) map[string]bool {
	invoked := map[string]bool{}
	cmdBytes := 0
	for _, row := range rows {
		if row.Kind != "tool_use" {
			continue
		}
		_, cmd := toolUseCommand(row.Payload)
		if cmd == "" {
			continue
		}
		if cmdBytes+len(cmd) > judgeCommandByteBudget {
			continue
		}
		cmdBytes += len(cmd)
		for _, name := range executablesIn(cmd) {
			invoked[name] = true
		}
	}
	return invoked
}

// nonExecToolUseIDs indexes the tool_use ids of NON-execution tools in the trace — a
// Read/Edit/Grep/Glob whose payload carries no input.command (toolUseCommand yields "").
// scanCommandNotFound skips those tools' tool_result rows: their content is FILE TEXT
// surfaced by the tool, not shell stderr, so a `<tool>: command not found` quoted inside a
// fixture, comment or doc must not read as a missing worker tool (issue #326). A
// tool_result whose originating tool_use is ABSENT from the window is deliberately NOT
// skipped — the high-confidence forms must still report with no invocation to corroborate
// against (fixture case 8, TestPrescanHighConfidenceFormsSurviveWithoutInvocation).
func nonExecToolUseIDs(rows []store.ListToolTraceForRunRow) map[string]bool {
	ids := map[string]bool{}
	for _, row := range rows {
		if row.Kind != "tool_use" {
			continue
		}
		if id, cmd := toolUseCommand(row.Payload); id != "" && cmd == "" {
			ids[id] = true
		}
	}
	return ids
}

// goRunPinnedRef matches a pinned Go module reference — a module path with an
// `@version` suffix, as `go run` accepts it (`…/cmd/golangci-lint@v2.12.2`,
// `example.com/tool@latest`). The captured group is the path before the `@`, whose last
// segment is the tool name.
var goRunPinnedRef = regexp.MustCompile(`^(\S+)@[^@\s]+$`)

// goRunPinnedNames returns the tool names a shell command provides via
// `go run <module>@<version>`. Such a tool is reached THROUGH the pinned module ref and
// needs no bare executable on PATH, so a later `command not found` for its name is
// by-design rather than a missing worker tool (scanCommandNotFound consults this).
//
// The name is the last path segment before the `@version` (`…/cmd/govulncheck@v1.1.4`
// → `govulncheck`). Only `go` in EXECUTABLE POSITION unlocks it — `echo go run …` and
// `grep "go run" Makefile` do not — reusing the same position discipline as
// executablesIn so a MENTION never counts. `go run`'s grammar is
// `go run [build flags] <package> [args…]`, so the FIRST non-flag token after `run` is
// the package; an unpinned one (`go run .`, `go run ./cmd/foo`) yields nothing, since
// the version pin is the signal. Residual (safe under-suppression, per this file's
// philosophy): a space-separated build flag whose value is non-flag-shaped
// (`go run -exec wrapper pkg@v1`) shadows the package token, leaving the tool reported.
func goRunPinnedNames(command string) []string {
	toks := shellTokens(command)
	var out []string
	execNext := true
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if shellSeparators[t] {
			execNext = true
			continue
		}
		if !execNext {
			continue
		}
		if envAssignment.MatchString(t) {
			continue // a FOO=bar prefix; the executable is still ahead
		}
		execNext = false
		if basenameToken(t) != "go" || i+1 >= len(toks) || toks[i+1] != "run" {
			continue
		}
		for j := i + 2; j < len(toks) && !shellSeparators[toks[j]]; j++ {
			arg := toks[j]
			if strings.HasPrefix(arg, "-") {
				continue // a build flag to `go run` (e.g. -mod=mod, -tags=…)
			}
			if m := goRunPinnedRef.FindStringSubmatch(arg); m != nil {
				if name := basenameToken(m[1]); name != "" {
					out = append(out, name)
				}
			}
			break // the first non-flag token is the package; the rest are its args
		}
	}
	return out
}

// goRunPinnedTools indexes the tool names a run provides via `go run <module>@<version>`
// across its tool_use commands. See goRunPinnedNames for why such a name's bare-executable
// absence is by-design. Bounded by judgeCommandByteBudget with the same check-before-add
// discipline as invokedExecutables, so the constant is a true bound.
func goRunPinnedTools(rows []store.ListToolTraceForRunRow) map[string]bool {
	pinned := map[string]bool{}
	cmdBytes := 0
	for _, row := range rows {
		if row.Kind != "tool_use" {
			continue
		}
		_, cmd := toolUseCommand(row.Payload)
		if cmd == "" {
			continue
		}
		if cmdBytes+len(cmd) > judgeCommandByteBudget {
			continue
		}
		cmdBytes += len(cmd)
		for _, name := range goRunPinnedNames(cmd) {
			pinned[name] = true
		}
	}
	return pinned
}

// shellFunctionNames indexes the names a run defines as SHELL FUNCTIONS anywhere in its
// trace, so scanCommandNotFound can suppress a bare-name `command not found` for a
// repo-local function (e.g. `db_psql`) — that absence is a subshell not inheriting the
// function, not a missing worker tool to install. Structural twin of goRunPinnedTools.
//
// It applies reShellFuncPosix and reShellFuncKeyword to DECODED text — toolResultText
// for tool_result rows, toolUseCommand for tool_use rows — NOT the scan's raw
// payloadText: the def regexes are anchored on real command separators/newlines, and in
// a raw jsonb payload a newline is the escaped two-char `\n`, so they would match
// nothing on raw text.
//
// The two kinds are byte-budgeted SEPARATELY (per-kind accumulators), matching each
// index's own budget: tool_result text by judgeScanByteBudget (512 KB), tool_use text by
// judgeCommandByteBudget (128 KB), each a true bound via the same check-before-add
// discipline as goRunPinnedTools/invokedExecutables. The larger tool_result window
// matters: a definition sitting in the 128 KB–512 KB slice of a tool_result payload is
// still indexed and still suppresses its miss, while that miss itself is still detected
// (scanCommandNotFound applies the same 512 KB tool_result budget — though it counts the
// RAW jsonb payload length while this indexer counts the DECODED text length, so the two
// reach slightly different depths into the trace; that only shifts WHICH rows are
// in-budget, never correctness, since leaving a miss unsuppressed is the safe direction).
func shellFunctionNames(rows []store.ListToolTraceForRunRow) map[string]bool {
	funcs := map[string]bool{}
	resultBytes := 0
	cmdBytes := 0
	add := func(text string) {
		for _, m := range reShellFuncPosix.FindAllStringSubmatch(text, -1) {
			funcs[m[1]] = true
		}
		for _, m := range reShellFuncKeyword.FindAllStringSubmatch(text, -1) {
			funcs[m[1]] = true
		}
	}
	for _, row := range rows {
		switch row.Kind {
		case "tool_result":
			text := toolResultText(row.Payload)
			if text == "" {
				continue
			}
			if resultBytes+len(text) > judgeScanByteBudget {
				continue
			}
			resultBytes += len(text)
			add(text)
		case "tool_use":
			_, cmd := toolUseCommand(row.Payload)
			if cmd == "" {
				continue
			}
			if cmdBytes+len(cmd) > judgeCommandByteBudget {
				continue
			}
			cmdBytes += len(cmd)
			add(cmd)
		}
	}
	return funcs
}

// suppressResolved drops a candidate whose tool the SAME run demonstrably ran green
// at a LATER seq, then truncates to judgeMaxMissingTools (PRD #121 M3). This is the
// fix for the tsc/vitest/eslint false positives: a single command-not-found text hit
// used to be enough to report a tool missing even when `npm run typecheck` went on to
// succeed with it (run e7c31999, #115).
//
// Suppression is safe in the direction that matters: a genuinely absent tool cannot
// later run green, so a real miss survives. The strictly-later requirement is what
// keeps `helm` green early then absent later reported — an absence that arrives
// during a run is exactly the kind worth telling the judge about.
func suppressResolved(cands []missCandidate, green map[string]int32) []ToolMiss {
	var out []ToolMiss
	for _, c := range cands {
		if len(out) >= judgeMaxMissingTools {
			break
		}
		if at, ok := green[c.Command]; ok && at > c.Seq {
			continue
		}
		out = append(out, ToolMiss{Command: c.Command, Evidence: c.Evidence})
	}
	return out
}

// observedGreenTools indexes the executables a run demonstrably RAN without error,
// mapping each to the LATEST seq at which it did (PRD #121 M3). It walks the trace
// once, joining tool_result rows back to their originating tool_use by tool_use_id —
// never by "some later row mentions X", which an invocation with no result would
// satisfy without anything having executed.
//
// The predicate is deliberately "ran GREEN", not "ran". The semantically correct test
// for a MISSING-tool flag is "later executed" — a tsc exiting 1 on real type errors is
// present, not missing — but PRD #121's risk section asks for the conservative
// direction and the motivating trace (`npm run typecheck` SUCCEEDED) costs nothing
// under the stricter rule. RECORDED SO THE NEXT READER KNOWS IT WAS A CHOICE: a run
// where the tool exists but its suite legitimately fails keeps a false missing-tool
// flag. Relaxing this is a one-line change — drop the isErr check — and the fixture's
// "green requirement" case is the test that would flip.
func observedGreenTools(rows []store.ListToolTraceForRunRow) map[string]int32 {
	commands := make(map[string]string) // tool_use id -> Bash command text
	green := make(map[string]int32)
	cmdBytes := 0

	for _, row := range rows {
		switch row.Kind {
		case "tool_use":
			id, cmd := toolUseCommand(row.Payload)
			if id == "" || cmd == "" {
				continue
			}
			// Checked BEFORE the add, against this command's own length, so the
			// constant is a true bound. Testing the running total first made the real
			// bound "the budget plus one command": a single 384 KB command was indexed
			// in full and every later invocation dropped. Skipping the oversized one
			// instead keeps the rest of the run observable, and dropping an invocation
			// only ever under-suppresses.
			if cmdBytes+len(cmd) > judgeCommandByteBudget {
				continue
			}
			cmdBytes += len(cmd)
			commands[id] = cmd
		case "tool_result":
			id, isErr := toolResultOutcome(row.Payload)
			if isErr || id == "" {
				continue
			}
			cmd, ok := commands[id]
			if !ok {
				// No originating tool_use in the fetched window (or a non-Bash tool):
				// nothing to attribute the green to. Silence, never a guess.
				continue
			}
			// Same-result veto: an exit-0 `npm run lint` whose output says
			// `eslint: not found` is not evidence that eslint ran. Checked against
			// THIS payload, so it cannot reach across to an unrelated result.
			vetoed := map[string]bool{}
			forEachNotFound(payloadText(row.Payload), func(cmd, _ string, _ bool) {
				vetoed[normalizeCommandToken(cmd)] = true
			})
			// A bare `tool --version`/`-V`/`version` probe is answered by a Claude Code
			// shell-function shim, so its green is not proof of a resolvable binary
			// (issue #282). Exclude a probe-only executable so a genuine `command not
			// found` for the same shimmed name survives suppressResolved.
			probeOnly := versionProbeOnlyExecutables(cmd)
			for _, tool := range observedTools(cmd, row.Payload) {
				if vetoed[tool] || probeOnly[tool] {
					continue
				}
				// LATEST, not earliest. suppressResolved asks an EXISTENTIAL — "is
				// there a green at a seq above this candidate's?" — and max is that
				// question's reduction; min answers the stricter "is the FIRST green
				// above it?", which is wrong for green → miss → green. Measured:
				// helm green @10, miss @30, helm green @50 kept reporting helm under
				// min, though helm demonstrably ran after the miss. The two agree
				// everywhere except that shape, which is why fixture case 10 is the
				// gate here and not a unit assertion on the map.
				if at, ok := green[tool]; !ok || row.Seq > at {
					green[tool] = row.Seq
				}
			}
		}
	}
	return green
}

// observedTools derives the executables a green tool_result proves ran, from two
// channels: the originating command's executable positions, and — only for an
// npm/pnpm/yarn/bun `run` invocation — the script lines the package manager echoes
// into its own output.
func observedTools(command string, payload []byte) []string {
	out := executablesIn(command)
	if isScriptRunnerCommand(command) {
		out = append(out, scriptEchoTools(toolResultText(payload))...)
	}
	return out
}

// scriptRunners are the package managers whose `run` subcommand echoes the wrapped
// command into stdout, which is what makes the script-echo channel possible at all.
var scriptRunners = map[string]bool{"npm": true, "pnpm": true, "yarn": true, "bun": true}

// execWrappers run their next argument AS the executable, so that argument is itself
// in executable position (`npx vitest`, `bunx tsc`).
var execWrappers = map[string]bool{"npx": true, "bunx": true}

// envAssignment matches a `FOO=bar` prefix, which precedes the executable rather than
// being one.
var envAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// reScriptEcho matches a package manager's echo of the command it is about to run.
// npm and pnpm prefix with `> `, yarn 1 and bun with `$ `. The `> pkg@1.0.0 typecheck`
// header yields a junk token that can never match a miss candidate — harmless, and
// cheaper than trying to pick the right line out of the pair.
//
// Applied per line inside the header block only — see judgeScriptEchoMaxLines.
var reScriptEcho = regexp.MustCompile(`^[ \t]*[>$][ \t]+(\S+)`)

// judgeScriptEchoMaxLines bounds how far into a result the script-echo channel reads.
//
// 🔴 SCANNING THE WHOLE RESULT LETS A TEST'S OWN OUTPUT FAKE A GREEN. Measured: an
// `npm run test` whose vitest output contains a docs golden printing
// `    $ shellcheck x.sh` marked shellcheck green and suppressed a real miss. Any
// suite printing a shell transcript does this — CLI usage goldens, README-driven
// tests, markdown snapshots — and uzi's own repo has a CLI with docs, so this is live
// rather than hypothetical.
//
// A package manager's echo lives in the first few lines and nowhere else: npm and pnpm
// emit a blank line, the `> pkg@1.0.0 script` header, the `> command` line, then a
// blank line; yarn 1 emits `yarn run v1.x` then `$ command`; bun emits `$ command`
// first. Five lines covers all four with room to spare, and the blank-line stop ends
// the block earlier still for npm/pnpm — yarn is the one that needs the line cap,
// since its command output follows with no blank line between.
//
// Residual: a nested script (`npm run build` whose script runs `npm run compile`)
// pushes the inner echo past this window, so its tool is not observed. That
// under-suppresses, which is the safe direction.
const judgeScriptEchoMaxLines = 5

// executablesIn returns the basenamed executables in EXECUTABLE POSITION of a shell
// command: the first token, tokens after a command separator, and the token an exec
// wrapper wraps.
//
// 🔴 NOT strings.Contains, and that distinction is the point. `grep tsc package.json`
// mentions tsc without running it; counting that as "tsc ran green" would suppress a
// genuine miss, which is the over-suppression PRD #121's risk section names.
func executablesIn(command string) []string {
	var out []string
	for _, pair := range execPositions(command) {
		if name := basenameToken(pair[0]); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// versionProbeOnlyExecutables returns the basenamed executables whose EVERY
// invocation in `command` is a bare version/help PROBE (`tool --version`, `tool -V`,
// `tool version`) — the executable followed by exactly one version token and nothing
// else in that command segment. A Claude Code shell-function shim answers such a probe,
// so a green result for a probe-only executable is NOT proof the tool resolves to a real
// binary (issue #282): a shim-blind context — a subshell, exec.LookPath, a subagent —
// then reports `command not found` for the same name. An executable that ALSO appears in
// a non-probe segment of the same command (`rg --version && rg pat`) is NOT returned — it
// did real work, so its green stands.
//
// Deliberately CONSERVATIVE: anything ambiguous is treated as a non-probe, so the
// executable stays credited and its miss stays suppressed exactly as before this fix.
// That is NOT the report-safe direction — a credited tool has its miss dropped by
// suppressResolved when the green is later — it is chosen to bound THIS fix's blast
// radius: only a clear-cut bare-version probe is excluded, so a real tool is never newly
// reported missing on an ambiguous invocation. The probe set is narrow on purpose:
// `-v`/`-h`/`--help` are overloaded (`rm -v`, `df -h`) and are NOT version probes.
func versionProbeOnlyExecutables(command string) map[string]bool {
	inProbe := map[string]bool{}
	inNonProbe := map[string]bool{}

	toks := shellTokens(command)
	execNext := true
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if shellSeparators[t] {
			execNext = true
			continue
		}
		if !execNext {
			continue // an argument of the current segment, not an executable position
		}
		if envAssignment.MatchString(t) {
			continue // a FOO=bar prefix; the executable is still ahead
		}
		execNext = false
		name := basenameToken(t)
		// The segment's arguments: the tokens up to the next separator or the end. Left
		// in place for the loop to skip via execNext=false; gathered here only to classify.
		var args []string
		for j := i + 1; j < len(toks) && !shellSeparators[toks[j]]; j++ {
			args = append(args, toks[j])
		}
		if name == "" {
			continue
		}
		if len(args) == 1 && isVersionProbeToken(args[0]) {
			inProbe[name] = true
		} else {
			inNonProbe[name] = true
		}
	}

	out := map[string]bool{}
	for name := range inProbe {
		if !inNonProbe[name] {
			out[name] = true
		}
	}
	return out
}

// isVersionProbeToken reports whether a lone argument is a bare version probe. Narrow by
// design (see versionProbeOnlyExecutables): only the three unambiguous forms.
func isVersionProbeToken(arg string) bool {
	switch arg {
	case "--version", "-V", "version":
		return true
	default:
		return false
	}
}

// isScriptRunnerCommand reports whether the command is an `npm|pnpm|yarn|bun run …`
// invocation — the only shape whose output the script-echo channel may be read from.
// The runner must itself be in executable position, so `grep "npm run" Makefile` does
// not unlock the channel for grep's output.
//
// Residual, stated rather than discovered later: the no-`run` aliases (`npm test`,
// `npm start`) echo identically and are NOT matched here. That is the conservative
// direction — it can only leave a miss reported, never suppress a real one — and it
// follows the shape the design note prescribed.
func isScriptRunnerCommand(command string) bool {
	for _, pair := range execPositions(command) {
		if scriptRunners[basenameToken(pair[0])] && pair[1] == "run" {
			return true
		}
	}
	return false
}

// scriptEchoTools pulls the wrapped executables out of a package manager's echoed
// script lines. Needs REAL line boundaries, which is why it takes decoded text rather
// than the raw jsonb payload the regex scan reads (there, a newline is a literal \n).
func scriptEchoTools(text string) []string {
	var out []string
	seenContent := false
	for i, line := range strings.SplitN(text, "\n", judgeScriptEchoMaxLines+1) {
		if i >= judgeScriptEchoMaxLines {
			break // the final piece is the unsplit remainder; never inspect it
		}
		if strings.TrimSpace(line) == "" {
			if seenContent {
				break // the header block ended; the rest is the command's own output
			}
			continue // npm and pnpm open with a blank line
		}
		seenContent = true
		if m := reScriptEcho.FindStringSubmatch(line); m != nil {
			if name := basenameToken(m[1]); name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

// execPositions returns each executable-position token of a shell command paired with
// the token that immediately follows it (or "" at the end) — the follower is what
// distinguishes `npm run lint` from `npm ci`.
func execPositions(command string) [][2]string {
	toks := shellTokens(command)
	var out [][2]string
	execNext := true
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if shellSeparators[t] {
			execNext = true
			continue
		}
		if !execNext {
			continue
		}
		if envAssignment.MatchString(t) {
			continue // a FOO=bar prefix; the executable is still ahead
		}
		execNext = false
		next := ""
		if i+1 < len(toks) && !shellSeparators[toks[i+1]] {
			next = toks[i+1]
		}
		out = append(out, [2]string{t, next})

		switch name := basenameToken(t); {
		case execWrappers[name]:
			execNext = true
		case scriptRunners[name] && (next == "exec" || next == "dlx"):
			// `dlx` is pnpm's and Berry's npx, so it wraps exactly like `exec`.
			// The set is deliberately narrow otherwise: `time tsc`, `sudo helm`,
			// `xargs -n1 tsc`, `sh -c "tsc"` all leave the tool unobserved, which
			// under-suppresses — the safe direction this parser commits to.
			i++ // consume the subcommand; `pnpm exec tsc` puts tsc in exec position
			execNext = true
		}
	}
	return out
}

// shellSeparators are the tokens that begin a new command within one Bash invocation,
// so whatever follows is back in executable position. `(` and `)` are included
// because a subshell or command substitution also starts one.
var shellSeparators = map[string]bool{
	"|": true, "||": true, "&": true, "&&": true, "|&": true,
	";": true, ";;": true, "\n": true, "(": true, ")": true,
}

// shellTokens splits a command into tokens, emitting the separators above as tokens
// of their own even when unspaced, and treating a quoted region as opaque (never a
// separator, never a split point).
//
// Deliberately a POSITION parser, not a shell. Anything it cannot resolve degrades to
// "not in executable position", which leaves a miss REPORTED — the conservative
// direction, since over-suppression is the risk PRD #121 names and under-suppression
// only preserves today's behaviour.
//
// 🔴 A HEREDOC LATCHES OFF EVERY SEPARATOR FOR THE REST OF THE COMMAND, and that is a
// correctness fix, not tidiness. `\n` is a genuine command separator, so without this
// every line of a heredoc BODY put its first word in executable position:
//
//	cat > build.sh <<'EOF'
//	tsc --noEmit
//	EOF
//
// parsed as [cat tsc EOF], the write succeeded, and a GENUINE `tsc` miss was suppressed
// by an agent merely writing tsc into a file. Silent, and strictly worse than the false
// positive this milestone removes. The two events are correlated rather than
// independent: the tool an agent just failed to invoke is exactly the tool likely to
// appear in the wrapper script it writes next.
//
// Latching off `; | & ( )` too, not just `\n`, is deliberate — a body line reading
// `foo; tsc` would otherwise reopen the same hole one level down. Everything after a
// `<<` is data as far as this scan is concerned, so no later token on that command can
// be an executable. That under-suppresses a real command following a heredoc, which is
// the safe direction and the philosophy stated above.
func shellTokens(command string) []string {
	var toks []string
	var cur strings.Builder
	// heredoc latches true at the first `<<` (or `<<-`) and never clears: from there
	// the remainder of this command yields data tokens only.
	heredoc := false
	flush := func() {
		if cur.Len() > 0 {
			toks = append(toks, cur.String())
			cur.Reset()
		}
	}
	runes := []rune(command)
	for i := 0; i < len(runes); i++ {
		switch c := runes[i]; c {
		case '\'', '"':
			for i++; i < len(runes) && runes[i] != c; i++ {
				cur.WriteRune(runes[i])
			}
		case '\\':
			if i+1 < len(runes) {
				i++
				if runes[i] != '\n' {
					cur.WriteRune(runes[i])
				}
			}
		case '<':
			cur.WriteRune(c)
			// `<<` and `<<-` open a heredoc; a single `<` is an ordinary redirect and
			// `<<<` (herestring) latches too, which costs only under-suppression.
			if i+1 < len(runes) && runes[i+1] == '<' {
				cur.WriteRune('<')
				i++
				heredoc = true
			}
		case ' ', '\t', '\r':
			flush()
		case '\n', ';', '|', '&', '(', ')':
			// `2>&1` is a redirect, not a separator. Treating it as one flushed `2>`
			// and put the trailing `1` in executable position — a phantom executable
			// per redirect. Harmless downstream (noisyShToken drops pure digits, so it
			// could never match a candidate) but the parser should not invent it.
			if c == '&' && strings.HasSuffix(cur.String(), ">") {
				cur.WriteRune(c)
				continue
			}
			flush()
			if heredoc {
				continue // structure inside heredoc data is not structure
			}
			sep := string(c)
			if i+1 < len(runes) && (c == ';' || c == '|' || c == '&') &&
				(runes[i+1] == '|' || runes[i+1] == '&' || (c == ';' && runes[i+1] == ';')) {
				sep += string(runes[i+1])
				i++
			}
			toks = append(toks, sep)
		default:
			cur.WriteRune(c)
		}
	}
	flush()
	return toks
}

// basenameToken reduces a path form to the executable name (`./node_modules/.bin/tsc`
// → `tsc`) and rejects anything that is plainly not one (a flag, an empty token).
func basenameToken(tok string) string {
	tok = normalizeCommandToken(tok)
	if tok == "" || strings.HasPrefix(tok, "-") {
		return ""
	}
	if i := strings.LastIndexByte(tok, '/'); i >= 0 {
		tok = tok[i+1:]
	}
	return tok
}

// toolUseCommand extracts (block id, Bash command) from a tool_use payload. The
// shapes come from the worker's sdk-messages mapping (tool_use carries {id, name,
// input}); a non-Bash tool has no input.command and yields "". JSON-parsed, never
// regexed over raw bytes — the toolCallHash / toolUseID precedent in health.go.
func toolUseCommand(payload []byte) (string, string) {
	var p struct {
		ID    string `json:"id"`
		Input struct {
			Command string `json:"command"`
		} `json:"input"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", ""
	}
	return p.ID, p.Input.Command
}

// toolResultOutcome extracts (originating tool_use id, is_error) from a tool_result
// payload. is_error is normalized worker-side to a strict boolean, but ABSENT must
// read as false for rows written by any other producer. An unparseable payload
// reports an error so it can never be counted as green.
func toolResultOutcome(payload []byte) (string, bool) {
	var p struct {
		ToolUseID string `json:"tool_use_id"`
		IsError   bool   `json:"is_error"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", true
	}
	return p.ToolUseID, p.IsError
}

// toolResultText decodes a tool_result payload's content into plain text. The SDK
// passes content through as-is, so it is either a string or an array of content
// blocks; both shapes are handled and anything else yields "".
func toolResultText(payload []byte) string {
	var p struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(payload, &p); err != nil || len(p.Content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(p.Content, &s); err == nil {
		return s
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(p.Content, &blocks); err != nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(blk.Text)
	}
	return b.String()
}

// judgeChoice resolves WHICH credential a JUDGE-lane claim (a judge run, or a
// self_improve run that follows the judge binding) spends, from the user's three-valued
// judge bind mode (PRD #1140 M2). It is the judge-lane peer of claimSecretID's run-lane
// resolution and returns the same secretChoice, so a judge run records auto /
// best_of_pool / pool_stale / pool_empty / open_failed with headroom exactly as an
// issue run does — no new vocabulary.
//
//   - pinned + pointer → staticChoice(id, judge): that named credential, reason `judge`.
//   - pinned + NULL pointer, or default → staticChoice(nil, judge), which records
//     `default`: an unbound judge lane really did spend the owner's default (D6).
//   - auto → the SAME autoChoice ranker the run lane uses (D7). On a genuinely empty
//     pool (errAutoPoolEmpty) the judge lane does NOT hold like the run lane (D4);
//     it spends the default, recorded honestly as `pool_empty`.
//
// A lookup error is propagated, never swallowed into "use the default": treating a
// failed read as "unbound" would silently spend the wrong account, which is R4's
// failure mode — a resolution bug that costs money and raises nothing. The claim
// fails instead, and the run is retried.
func (s *Service) judgeChoice(ctx context.Context, run store.Run) (secretChoice, error) {
	bound, err := s.q.GetUserJudgeAnthropicBinding(ctx, run.UserID)
	if err != nil {
		return secretChoice{}, fmt.Errorf("judge binding lookup: %w", err)
	}
	switch bound.JudgeAnthropicBindMode {
	case BindModePinned:
		if bound.JudgeAnthropicSecretID.Valid {
			id := uuid.UUID(bound.JudgeAnthropicSecretID.Bytes)
			return staticChoice(&id, selectReasonJudge), nil
		}
		// pinned with a NULL pointer resolves as default (D6), recorded honestly as
		// default — staticChoice(nil, …) discards the bound reason on a nil id.
		return judgeDefaultChoice(staticChoice(nil, selectReasonJudge)), nil
	case BindModeAuto:
		choice, aerr := s.autoChoice(ctx, run)
		if aerr != nil {
			if errors.Is(aerr, errAutoPoolEmpty) {
				// D4: the judge lane does NOT hold on an empty pool the way the run
				// lane does. Build the choice DIRECTLY (not via staticChoice, which
				// would rewrite the reason to `default`) so openAnthropic(nil) resolves
				// the owner's default and recordRunCredential logs reason=pool_empty
				// with the default's id and NULL headroom.
				// PRD #1732 D2: the #1140 fallback spends only the enabled default; with no
				// default at all (every token disabled) the run parks instead.
				return judgeDefaultChoice(secretChoice{reason: string(autoselect.ReasonPoolEmpty)}), nil
			}
			return secretChoice{}, aerr
		}
		return choice, nil
	default:
		// BindModeDefault, and any unrecognised value: the safe direction is the
		// owner's default token (what the judge lane spent before it had a bind mode).
		return judgeDefaultChoice(staticChoice(nil, selectReasonJudge)), nil
	}
}

// judgeDefaultChoice marks a Judge-lane choice of the owner default so an empty Anthropic
// slot whose tokens are all disabled parks the run instead of failing it (PRD #1732 D2/D4).
func judgeDefaultChoice(c secretChoice) secretChoice {
	c.parkOnEmptyDefault = true
	return c
}

// assembleJudgeClaim builds the claim payload for a judge run (PRD #46 Decisions 1, 3
// & 4). Unlike the ordinary run lane it does NOT call GetRunClaimContext (no repo, no
// forge connection) and NEVER opens the bot PAT: least privilege, and a judge must
// not spuriously fail when the reviewed run's forge connection is gone (audit H2). It
// delivers the reviewed run's id (its trace is fetched out-of-band), the judge model,
// and the deterministic command-not-found pre-scan. The trace itself never rides the
// claim (it can be MB).
//
// PRD #1429 M3 (D4): harness-authoritative, the judge-lane repair mirroring the ordinary
// lane's claim_assembly.go one. A vendor Codex judge run (run.Harness == harnessCodex) NEVER calls
// judgeChoice / openWithAutoRetry / recordRunCredential: it opens no Anthropic credential,
// writes no run_credential_epochs Anthropic row, and AnthropicOAuthToken stays "". Its
// Secrets.Codex is attached below through the SAME codexClaimSecrets authority path the
// ordinary lane uses — which is why this now takes the CLAIMING WORKER (wkr); codexClaimSecrets
// needs it. A provider-bound judge (Claude or Codex) never reaches codexClaimSecrets and carries
// only secrets.provider, its frozen binding. A vendor Claude judge run is byte-identical to before
// this repair. The judge lane still
// forks BEFORE GetRunClaimContext (a judge run has no repo) — that fork lives in
// claim_assembly.go's assembleClaim, unchanged.
func (s *Service) assembleJudgeClaim(ctx context.Context, wkr store.Worker, run store.Run) (*ClaimPayload, error) {
	// PRD #4322 M1a / #4574 M1: a provider-bound judge (Claude or Codex) claims against its frozen
	// binding (D-F): it never calls judgeChoice, reserveGateFrom, openWithAutoRetry or
	// recordRunCredential, and a Codex one never reaches codexClaimSecrets, so no vendor credential
	// is opened, minted or recorded.
	providerJudge := providerBoundRun(run)
	var providerBinding *ClaimProviderBinding
	if providerJudge {
		b, err := s.assembleProviderBinding(ctx, wkr, run)
		if err != nil {
			return nil, err
		}
		providerBinding = b
	}
	var anthropic []byte
	recordedLastSeq := run.LastSeq
	if run.Harness != harnessCodex && !providerJudge {
		// The run owner's JUDGE binding resolves the credential — and deliberately NOT the
		// claiming worker's binding, even though a judge run is claimed by an ordinary
		// worker through the same ClaimRun lane. Under PRD #104 D1 the judge lane is bound
		// per USER: which credential reviews your work is a property of you, not of
		// whichever worker happened to pick the retrospective up, which would otherwise
		// bill the same retrospective to different accounts run to run for no reason a user
		// could see. judgeChoice reads the three-valued judge bind mode (PRD #1140 M2):
		// default/pinned resolve statically, auto runs the pool ranker with D4's empty-pool
		// fallback. Self-improve runs ride the run lane but follow this same resolution.
		choice, err := s.judgeChoice(ctx, run)
		if err != nil {
			return nil, err
		}
		// PRD #3522 M3: the weekly usage reserve gates the judge lane on the credential judgeChoice
		// resolved (a pinned judge token, the default, or the empty-pool default fallback); the
		// auto ranker inside judgeChoice already filtered its pool. A nil gate is today's behaviour.
		if herr := reserveGateFrom(ctx).checkChoice(choice); herr != nil {
			return nil, herr
		}
		// Open with the SAME open-failed retry the run lane uses (PRD #1140 M2): before the
		// extraction the judge lane opened directly, so an `auto` judge pick that would not
		// decrypt failed terminally while the run lane floored onto another pooled token.
		cred, choice, err := s.openWithAutoRetry(ctx, run, choice)
		if err != nil {
			return nil, err
		}
		// The judge lane records what it spent exactly as the run lane does (PRD #111
		// M1). It is the lane where this matters MOST: the judge binding exists so
		// retrospectives can be billed to a different account, and until now nothing in
		// the data said whether they actually were. The reason is whatever judgeChoice
		// resolved — `judge` for a pin, `default` for an unbound lane, or auto /
		// best_of_pool / pool_stale / pool_empty / open_failed for the auto mode — so the
		// run view names the MODE with no new vocabulary (D20).
		// emitSwitchMessage=false: the judge lane is not switchable (D10 — the verb refuses it), so it
		// never emits a 'credential_switch' message. The returned last_seq is discarded — the judge
		// lane never emits a switch message, so it never diverges from run.LastSeq.
		if _, err := s.recordRunCredential(ctx, run, cred, choice, false); err != nil {
			return nil, err
		}
		anthropic = cred.Token
	}

	var targetRunID *string
	var signal *JudgeSignal
	var failureClass *string
	var targetCostStatus *string
	var targetCostUSD *float64
	if run.TargetRunID.Valid {
		id := uuid.UUID(run.TargetRunID.Bytes).String()
		targetRunID = &id
		// PRD #4322 M1a: a provider-bound judge scrubs its key forms from the evidence before the
		// pre-scan clips it (a cut key would reach the worker as an unmatchable partial prefix).
		var scrub func(string) string
		if providerBinding != nil {
			scrub = judgeProviderScrub(providerBinding.Credential)
		}
		signal = s.judgeSignal(ctx, uuid.UUID(run.TargetRunID.Bytes), scrub)
		// PRD #69 M7a Pass B: surface the reviewed run's TRUSTED failure ORIGIN
		// (runs.fail_origin, the closed enum stamped at each failed write) so the judge
		// can weigh the failure CLASS — e.g. no retry/backoff advice for a policy/config
		// block. The claim carries the JUDGE run, not the reviewed row, so load the
		// target. Best-effort, mirroring judgeSignal's posture above: a load error logs
		// and proceeds with no class (never fails the claim). A NULL/blank origin (a
		// completed run, or a failure with no recognised origin) leaves it nil.
		if target, terr := s.q.GetRunByID(ctx, uuid.UUID(run.TargetRunID.Bytes)); terr != nil {
			slog.Warn("judge claim: load target run for failure class", "target", uuid.UUID(run.TargetRunID.Bytes).String(), "error", terr)
		} else if target.FailOrigin.Valid && strings.TrimSpace(target.FailOrigin.String) != "" {
			fc := target.FailOrigin.String
			failureClass = &fc
		}
		// PRD #1429 M3 (D7): the reviewed target's own folded cost-observability status, so
		// the judge PROMPT can name whether its total is a real metered dollar figure, an
		// unmetered subscription spend, or unreported (tokens only) — never a
		// subscription/unreported total silently rendered as a complete $0.
		targetCostStatus, targetCostUSD = s.targetCostContext(ctx, uuid.UUID(run.TargetRunID.Bytes))
	}

	// Judge model resolution is per harness lane (PRD #3245): the run owner's lane value
	// for the judge run's harness > the instance value for that harness > the built-in,
	// via agenttmpl.ResolveJudgeModel. A stored value invalid for its lane (legacy data)
	// is skipped with ONE visible fallback note and resolution continues, so the claim
	// always carries a concrete model valid for the harness. The whole thing stays inside
	// the s.settings != nil guard (a nil-settings deployment never enqueues judges). A read
	// error on either tier is logged and that tier is treated as unset: a claim never
	// fails on it, and an empty model is never sent to the SDK.
	var judgeModel *string
	if providerJudge {
		// Strict (PRD #4322 D-F): a read error is terminal (never a guessed model), and a model the
		// frozen provider's map does not carry is refused as provider_model_unmapped, nothing delivered.
		// A Codex provider judge skips the modelMapped refusal: the worker maps key-or-default.
		harness := Harness(run.Harness)
		model, dropped, merr := s.resolveJudgeModelFor(ctx, s.q, run.UserID, harness, true)
		if merr != nil {
			return nil, fmt.Errorf("%w: judge model: %w", errCredentialUnavailable, merr)
		}
		if harness == HarnessClaude && !modelMapped(providerBinding.ModelMap, model) {
			return nil, &providerClaimRefusal{Reason: holdProviderModelUnmapped, Detail: fmt.Sprintf("model %q (judge) is not mapped by the provider", model)}
		}
		judgeModel = &model
		if len(dropped) > 0 {
			recordedLastSeq = s.recordHarnessModelFallbackNote(ctx, run, recordedLastSeq, harness, dropped[0])
		}
	} else if s.settings != nil {
		harness := Harness(run.Harness)
		// strict=false: a read error is logged and that tier treated as unset, so this never errs.
		model, dropped, _ := s.resolveJudgeModelFor(ctx, s.q, run.UserID, harness, false)
		judgeModel = &model
		if len(dropped) > 0 {
			recordedLastSeq = s.recordHarnessModelFallbackNote(ctx, run, recordedLastSeq, harness, dropped[0])
		}
	}

	// The owner's existing improve_uzi target coordinates (issue #232), read best-effort:
	// a lookup failure must NOT fail the claim — the menu is an optimization that helps the
	// judge reuse an exact target string, and the review still lands without it. Warn and
	// proceed with a nil menu, mirroring judgeSignal's best-effort posture above. Owner-
	// scoped (run.UserID), so it can never carry another user's targets.
	var knownTargets []string
	if kt, err := s.q.ListKnownImproveUziTargetsForUser(ctx, store.ListKnownImproveUziTargetsForUserParams{
		UserID: run.UserID,
		Lim:    judgeKnownTargetsCap,
	}); err != nil {
		slog.Warn("judge claim: list known improve_uzi targets", "user", run.UserID.String(), "error", err)
	} else {
		knownTargets = kt
	}

	// The owner's per-user default reasoning effort (issue #1157): resolve it to the level
	// the judge SDK call uses — the owner's explicit choice, or the uzi default medium when
	// NULL/blank (or no level at all for the owner's Runtime default, PRD #3247).
	// Best-effort to preserve the judge's no-spurious-fail design (audit H2): on a
	// read error, log and fall back to medium (resolveHarnessEffortPtr on the zero pgtype.Text yields it),
	// exactly as the judge-model read above falls back rather than failing the claim.
	defaultEffort, err := s.readUserDefaultEffort(ctx, run.UserID, Harness(run.Harness))
	if err != nil {
		slog.Warn("judge claim: read user default effort", "user", run.UserID.String(), "error", err)
		// defaultEffort is the zero pgtype.Text (invalid) here → resolveHarnessEffortPtr → medium
	}

	frozenMemoryPolicy, policyErr := optionalMemoryPolicy(run.MemoryPolicy)
	if policyErr != nil {
		return nil, policyErr
	}
	payload := &ClaimPayload{
		MemoryEpisode:           run.MemoryEpisode,
		MemoryInterventionCount: run.MemoryInterventionCount,
		MemoryPolicy:            frozenMemoryPolicy,
		RunID:                   run.ID.String(),
		Kind:                    run.Kind,
		// PRD #1247 M2 fix round: the judge lane forks here BEFORE assembleClaim's ordinary
		// `ClaimGeneration: run.ClaimGeneration` (claim_assembly.go), so this literal must carry
		// the field itself. ClaimRun has already incremented the judge run's row to >= 1, and the
		// judge runner threads this onto its running/completed reports + usage batch — omitting it
		// (a non-pointer int64, so 0) makes the server fence every capability worker's judge as
		// stale (ErrMissingClaimGeneration / staleClaim), silently breaking the whole judge lane.
		ClaimGeneration:            run.ClaimGeneration,
		WorkerRecoveryEpisode:      claimRecoveryEpisode(run),
		WorkerRecoveryOwnerEpisode: run.WorkerRecoveryEpisode,
		IssueTitle:                 run.IssueTitle,
		IssueDescription:           run.IssueDescription,
		Status:                     run.Status,
		TargetRunID:                targetRunID,
		JudgeModel:                 judgeModel,
		JudgeSignal:                signal,
		FailureClass:               failureClass,
		TargetCostStatus:           targetCostStatus,
		TargetCostUSD:              targetCostUSD,
		KnownImproveUziTargets:     knownTargets,
		SessionID:                  textPtr(run.SessionID),
		// PRD #1429 M3: recordedLastSeq starts at run.LastSeq and only advances if the D6
		// model-fallback note above landed one — the judge lane never emits a
		// 'credential_switch' message (recordRunCredential's return is discarded above), so
		// this is the ONLY thing that can move it off run.LastSeq.
		LastSeq:        recordedLastSeq,
		IterationCount: run.IterationCount,
		RequeueCount:   run.RequeueCount,
		Secrets: ClaimSecrets{
			// ForgeUsername/ForgePAT are left empty by design: a judge never touches a
			// repo. The wire still carries the (empty) forge_pat key because a judge run
			// rides the ordinary ClaimPayload; the no-PAT guarantee is that assembly
			// never decrypts one, asserted in judge_test.go.
			AnthropicOAuthToken: string(anthropic),
			// Set only for a provider-bound Claude or Codex judge (then AnthropicOAuthToken is empty
			// and, for Codex, Secrets.Codex stays nil).
			Provider: providerBinding,
		},
		Agents:        []ClaimAgent{},
		Skills:        []ClaimSkill{},
		SkillsDropped: []ClaimSkillDrop{},
		Config: ClaimConfig{
			RunTimeoutSeconds:      int(s.p.RunTimeout.Seconds()),
			IdleTimeoutSeconds:     int(s.p.RunIdleTimeout.Seconds()),
			IterationParkVersion:   1,
			MaxIterations:          s.p.RunMaxIterations,
			PlanMaxRevisions:       s.p.PlanMaxRevisions,
			QuestionMax:            s.p.QuestionMax,
			QuestionTimeoutSeconds: s.p.QuestionTimeoutSeconds,
			DefaultEffort:          resolveHarnessEffortPtr(Harness(run.Harness), defaultEffort),
			// The same resolution that produced DefaultEffort (issue #5115).
			DefaultEffortBuiltin: resolveHarnessEffortBuiltin(Harness(run.Harness), defaultEffort),
			ToolPackages:         []string{},
			DeniedToolPackages:   toolprofile.DenylistNames(),
		},
	}

	// PRD #1429 M3 (D4 auditor invariant): a Codex judge run's Codex secrets are attached
	// here, through the SAME codexClaimSecrets authority path the ordinary lane uses
	// (claim_assembly.go) — never a separate/duplicated construction. Mirrors that lane's
	// error handling: errVaultLocked/errRunVanished pass through untouched (transient
	// requeue / drop by identity). Every other codex error is wrapped as
	// errCredentialUnavailable with %w, so the judge fails closed rather than falling back to
	// Claude; a judge never parks (PRD #1590 D7). The one exception is an ambiguous capability
	// mint (errCodexMintAmbiguous, preserved through the wrap): finishRunClaim returns no
	// payload and makes no mutation, because the mint write may have landed.
	// A provider-bound Codex judge is excluded: its credential rides Secrets.Provider.
	if run.Harness == harnessCodex && !providerJudge {
		codex, err := s.codexClaimSecrets(ctx, wkr, run)
		if err != nil {
			// errCredentialDisabled passes through as well: a disabled frozen alias parks the
			// judge on credential_disabled (PRD #1732 D2/D14), the one park a judge takes.
			if errors.Is(err, errVaultLocked) || errors.Is(err, errRunVanished) || errors.Is(err, errCredentialDisabled) {
				return nil, err
			}
			return nil, wrapJudgeCodexClaimError(err)
		}
		payload.Secrets.Codex = codex
	}

	if err := assertClaimSecretsExclusive(payload.Secrets); err != nil {
		return nil, fmt.Errorf("%w: %w", errCredentialUnavailable, err)
	}
	return payload, nil
}

// Preserve Codex mint sentinels and the private epoch/hash through judge assembly.
func wrapJudgeCodexClaimError(err error) error {
	return fmt.Errorf("%w: %w", errCredentialUnavailable, err)
}

// targetCostContext reads the reviewed run's folded cost-observability status (PRD #1429
// M3, D7) for the judge PROMPT: whether its total is a real metered dollar figure, an
// unmetered subscription spend, or unreported (token totals only, no dollar figure).
// Best-effort, mirroring judgeSignal's posture: a missing usage row (pgx.ErrNoRows — the
// target never posted a result frame) or a read error yields (nil, nil), never failing
// the claim.
func (s *Service) targetCostContext(ctx context.Context, targetID uuid.UUID) (*string, *float64) {
	row, err := s.q.GetRunUsageTotal(ctx, targetID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("judge claim: read target run usage totals", "target", targetID.String(), "error", err)
		}
		return nil, nil
	}
	status := row.CostStatus
	cost := numericToFloat64(row.CostUsd)
	return &status, &cost
}

// judgeSignal runs the deterministic command-not-found scan over the reviewed run's
// tool trace (PRD #46 Decision 4), off the hot request path (it runs at claim
// assembly, a separate worker poll). Best-effort — a scan error never fails the claim;
// the judge still runs, it just loses the deterministic hint. Returns nil when there
// is nothing to report so the claim omits the signal entirely.
//
// Two passes over one fetch (PRD #121 M3): the not-found scan reads tool_result rows
// only, while the green index reads both kinds and joins them by tool_use_id. The
// order is scan → index → suppress, and the wire contract is unchanged — a suppressed
// miss is simply absent from MissingTools.
func (s *Service) judgeSignal(ctx context.Context, targetID uuid.UUID, scrub func(string) string) *JudgeSignal {
	rows, err := s.q.ListToolTraceForRun(ctx, store.ListToolTraceForRunParams{
		RunID: targetID,
		Lim:   judgeToolTraceRowCap,
	})
	if err != nil {
		slog.Warn("judge signal: list tool trace", "target", targetID, "error", err)
		return nil
	}
	misses := suppressResolved(scanCommandNotFoundScrubbed(rows, scrub), observedGreenTools(rows))
	if len(misses) == 0 {
		return nil
	}
	return &JudgeSignal{MissingTools: misses}
}
