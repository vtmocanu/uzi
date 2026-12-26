// Package prdpath is the one definition of what a repo-relative PRD file path
// looks like (PRD #72 M4/M5).
//
// It exists because two milestones must agree on that grammar: M4 validates the
// path a run's lead declares via `signal_done`, and M5 finds and rewrites that
// path inside an issue description. The agreement IS the contract, so it gets one
// home rather than two implementations that can drift.
//
// stdlib only, so no import cycle is possible from either consumer
// (`workersvc`, `forgesvc`).
//
// NOT a replacement for `forgesvc.prdLinkRe`. That regex gates run creation and
// the board's warning badge; changing its behaviour is out of scope for this PRD.
// This package is the natural eventual home for it — follow-up, not now.
package prdpath

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// MaxPathLen bounds a declared PRD path. The worker mirrors this as a transport
// clamp (agent/src/sdk-executor.ts PRD_DONE_PATH_MAX_LEN); THIS constant is the
// authority.
//
// The duplication crosses a language boundary and nothing can pin it, so it is
// worth saying what drift actually costs: NOTHING that reaches a bypass. The api
// validates the string it RECEIVES rather than trusting the worker's clamp, so a
// worker clamping too long means the api rejects and warns, and a worker clamping
// too short means the api never sees the tail. Both degrade to "the value is
// dropped and logged", which is this field's designed failure mode anyway.
const MaxPathLen = 512

// Root is the directory every PRD path is rooted at, and Ext the required suffix.
const (
	Root = "prds/"
	Ext  = ".md"
)

// Validate reports whether p is a well-formed repo-relative PRD file path.
//
// Every rule here exists because `forgesvc.prdLinkRe` fails it. That regex is
// unexported, UNANCHORED (so it validates by substring: `rm -rf / prds/x.md`
// passes), accepts a blob-URL prefix and `#`/`?` suffixes, and its `[\w.-]+`
// segment class matches `..` (so `prds/../../../x.md` passes). It is a link
// DETECTOR for prose, and it is unusable as a validator — do not reach for it.
//
// The caller decides what a failure means. M4's caller drops the value and warns;
// it must never fail the run's terminal report on a technicality.
func Validate(p string) error {
	if p == "" {
		return fmt.Errorf("empty path")
	}
	if len(p) > MaxPathLen {
		return fmt.Errorf("path exceeds %d bytes", MaxPathLen)
	}
	// Control bytes, DEL, and backslashes. NUL is caught here, before it can reach
	// the database and raise a 22021; backslash keeps a Windows-style separator
	// from smuggling a segment past the `/` split below.
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return fmt.Errorf("path contains a control character or backslash at byte %d", i)
		}
	}
	// Rooted. This one rule also rejects absolute paths (`/prds/…` has no `prds/`
	// prefix) and every non-PRD directory.
	if !strings.HasPrefix(p, Root) {
		return fmt.Errorf("path is not rooted at %q", Root)
	}
	if !strings.HasSuffix(p, Ext) {
		return fmt.Errorf("path does not end in %q", Ext)
	}
	// A whole-string predicate, never a search — this is what `prdLinkRe` lacks.
	for _, seg := range strings.Split(p, "/") {
		if err := validateSegment(seg); err != nil {
			return err
		}
	}
	// Canonical form: rejects `//`, a trailing `/`, a leading `./`, and traversal.
	if path.Clean(p) != p {
		return fmt.Errorf("path is not in canonical form")
	}
	return nil
}

// NOTE for anyone mutation-testing traversal: THREE rules independently reject
// `..`, so no single-line mutant here is killable and the survival of one is not
// a gap. Measured 2026-07-26 by removing each in turn, then in pairs:
//
//	removed                                    | `prds/../x.md`
//	-------------------------------------------|----------------
//	the `.`/`..` segment check                  | still rejected
//	`path.Clean(p) != p`                        | still rejected
//	the dotfile-prefix check (`..` starts `.`)  | still rejected
//	any TWO of the three                        | still rejected
//	all three                                   | ACCEPTED — tests redden
//
// So the design note calling the explicit `.`/`..` check "the traversal fix" and
// `path.Clean` "belt-and-braces" has it the wrong way round: each is sufficient
// alone, and the dotfile rule (added for `.git`, not for traversal) is a third.
// All three are kept deliberately — this validator gates a forge write against a
// user's issue description, and depth is worth more here than a line count.
//
// Two further asymmetries worth knowing before trusting a red/green here, and the
// first one is a trap rather than a curiosity.
//
// `prds/../../../etc/passwd` proves NOTHING about traversal, in ANY configuration.
// The reason is stronger than "it survives the all-three mutant" and stronger than
// "all eight combinations agree": the `.md` SUFFIX check returns BEFORE the segment
// loop and before `path.Clean`, so for that input the three traversal guards are
// UNREACHABLE. That is provable by reading the control flow and holds for every
// input of that shape, not just the ones anyone mutated. Use `prds/../x.md`, which
// ends in `.md` and so actually reaches the traversal rules.
//
// (The general form, since this is the kind of thing that gets over-applied:
// control flow proves REACHABILITY, and reachability settles behaviour only when
// the skipped code is side-effect-free. It is here — Validate is pure and the
// guards only return errors. Where that does not hold, control flow narrows what
// you must mutate; it does not replace mutating it.)
//
// The second asymmetry: `prds/.md` and `prds/.git/x.md` are held ONLY by the
// dotfile rule, which is why removing that one alone does redden. What is pinned is
// the accept/reject SETS in prdpath_test.go, not any one rule.

// linkRe finds CANDIDATE PRD-path spans in free text. Its charset is the same one
// validateSegment enforces, which is what makes a path M4 accepts a path M5 can
// find. It is a fixed literal pattern with NO interpolation — see ReplacePath's
// note on why that matters and what to do if a future variant needs one.
var linkRe = regexp.MustCompile(`prds/(?:[A-Za-z0-9._-]+/)*[A-Za-z0-9._-]+\.md`)

// pathByte reports whether c is in the shared segment charset.
func pathByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '.', c == '_', c == '-':
		return true
	}
	return false
}

// boundaryAligned reports whether the span description[start:end] stands alone as a
// path rather than being a fragment of a longer token. This is the one definition
// of "path-aligned", shared by Links and ReplacePath.
//
// Done in Go rather than in the regexp because RE2 has no lookbehind.
//
//   - The byte BEFORE may be `/` (so a blob URL matches: `…/-/blob/main/` +
//     `prds/72-x.md`) or anything outside the segment charset (so `xprds/72-x.md`
//     does not match).
//   - The byte AFTER must be outside the charset, which stops `prds/72-x.md.bak`
//     while letting `#L4`, `?ref=main`, `)`, whitespace and end-of-string through.
//
// KNOWN RESIDUAL MISSES, measured across 27 realistic prose shapes (24 matched):
// an ellipsis (`see prds/72-x.md...`) and a period with no following character of
// any kind other than another period. The rule below handles exactly ONE trailing
// `.`; a second one looks like a token continuation. Both are rare and both fail
// SAFE — a missed link yields empty targets, which settles without a forge write.
// The ellipsis is the one that actually occurs in prose if this is ever worth
// closing.
//
// ONE REFINEMENT ON THE DESIGN, and it is not cosmetic: a trailing `.` that is NOT
// itself followed by a path byte is a SENTENCE TERMINATOR, not a token
// continuation. The design's rule as written rejected the single most common way a
// PRD is referenced in prose — `Implements prds/72-x.md.` — because `.` is in the
// segment charset. Caught by this package's own test rather than reasoned about:
// the fixture was written the way a human writes a sentence and returned nothing.
// The `.bak` case the rule exists for is unaffected, because there the `.` IS
// followed by a path byte. Only `.` gets this treatment; a trailing `-` or `_` is
// vanishingly rare in prose and stays a rejection.
func boundaryAligned(s string, start, end int) bool {
	if start > 0 {
		if b := s[start-1]; b != '/' && pathByte(b) {
			return false
		}
	}
	if end < len(s) {
		after := s[end]
		if pathByte(after) {
			// A sentence-ending period: `.` with nothing token-like behind it.
			if after != '.' || (end+1 < len(s) && pathByte(s[end+1])) {
				return false
			}
		}
	}
	return true
}

// Links returns the well-formed, path-aligned `prds/`-rooted `.md` paths occurring
// in description, in order of appearance, deduplicated.
//
// It is a FINDER over untrusted text, not a validator: a malformed or
// traversal-bearing occurrence is simply not returned, so a caller can only ever
// act on paths that satisfy Validate.
//
// THE `Validate` CALL IS STRUCTURAL, NOT A BELT-AND-BRACES PASS. Validate's
// acceptance set is narrower than any charset regexp, by rules a charset cannot
// express (the `.`/`..` check, the dotfile-prefix rule, path.Clean). A Links built
// on the charset alone would extract `prds/.git/x.md` from a description — a path
// Validate would never accept — and hand it to ReplacePath as an oldPath, which an
// agent declaring `prds/done/x.md` could then target, since the caller matches on
// basename alone. Filtering through Validate means Links cannot drift from it,
// because it CALLS it; two parallel charsets would need re-aligning by hand every
// time Validate gains a rule.
func Links(description string) []string {
	var out []string
	seen := make(map[string]bool)
	// Rescan from start+1 after a rejected span, rather than continuing from the
	// end of it. FindAllStringIndex returns NON-OVERLAPPING matches, so a
	// well-formed path nested inside a misaligned one would otherwise be lost:
	// `aprds/x.mdprds/y.md` yielded [] and missed `prds/y.md` at offset 10. The
	// failure direction was safe (a missed link means empty targets, which settles
	// without a forge write), but ReplacePath eleven lines below deliberately does
	// rescan, and an unexplained asymmetry between the two reads as an oversight.
	for i := 0; i < len(description); {
		loc := linkRe.FindStringIndex(description[i:])
		if loc == nil {
			break
		}
		start, end := i+loc[0], i+loc[1]
		cand := description[start:end]
		if !boundaryAligned(description, start, end) {
			i = start + 1
			continue
		}
		i = end
		if Validate(cand) != nil || seen[cand] {
			continue
		}
		seen[cand] = true
		out = append(out, cand)
	}
	return out
}

// ReplacePath returns description with every path-aligned occurrence of oldPath
// replaced by newPath, and the number of occurrences it changed.
//
// oldPath is a LITERAL, never a pattern: the scan is `strings.Index`, so `.` and
// `-` cannot act as regexp metacharacters. That is deliberate even though
// Validate's charset happens to exclude everything dangerous — relying on the
// charset would be deriving an invariant here from a decision made in another file,
// and Validate is exactly the thing a later change might loosen. linkRe above is a
// fixed pattern with no interpolation; if a future variant ever interpolates a
// stored path into a pattern, it takes regexp.QuoteMeta.
//
// A blob-URL prefix and a `#L4` / `?ref=` suffix survive BY CONSTRUCTION rather
// than by being preserved: they are never inside the matched span, so no code here
// can reach them. That is stronger than preserving them explicitly.
//
// EVERY occurrence, not just the first. A description linking the same PRD twice
// (once bare, once as a blob URL) would otherwise be left half-broken.
//
// ONE EXCEPTION: an occurrence that lies inside a full, path-aligned occurrence of
// newPath is left alone. A newPath that contains oldPath at `/` boundaries (linked
// `prds/x.md`, declared `prds/done/prds/x.md`, `prds/x.md/prds/x.md` or
// `prds/a/prds/x.md/x.md`) still contains it after the rewrite, and the PRD-link patch
// pass replays this call when its settle fails after a successful write (#5270).
// Without the exception each replay nested the path once more
// (`prds/done/prds/done/prds/x.md`). Every independent oldPath occurrence is still
// rewritten.
func ReplacePath(description, oldPath, newPath string) (string, int) {
	// Nothing to do, and a span already equal to newPath is not a change.
	if oldPath == "" || oldPath == newPath {
		return description, 0
	}
	// The spans of the description that already hold an aligned newPath. Only a newPath
	// longer than oldPath can contain it, so the scan is skipped otherwise.
	var kept [][2]int
	if len(newPath) > len(oldPath) && strings.Contains(newPath, oldPath) {
		for k := 0; k < len(description); {
			j := strings.Index(description[k:], newPath)
			if j < 0 {
				break
			}
			s := k + j
			if boundaryAligned(description, s, s+len(newPath)) {
				kept = append(kept, [2]int{s, s + len(newPath)})
			}
			k = s + 1
		}
	}
	// kept is in text order and every span has the same length, so ends ascend too; the
	// oldPath matches below also arrive in text order. One advancing cursor drops the
	// spans ending before the current match, and the first remaining span (the earliest
	// start among those reaching the match's end) contains the match iff it starts at or
	// before it. Linear in the number of spans and matches.
	c := 0
	inKept := func(start, end int) bool {
		for c < len(kept) && kept[c][1] < end {
			c++
		}
		return c < len(kept) && kept[c][0] <= start
	}
	var b strings.Builder
	changed := 0
	i := 0
	for i < len(description) {
		j := strings.Index(description[i:], oldPath)
		if j < 0 {
			break
		}
		start := i + j
		end := start + len(oldPath)
		b.WriteString(description[i:start])
		if boundaryAligned(description, start, end) {
			if inKept(start, end) {
				// Already part of an aligned newPath: keep it byte-identical.
				b.WriteString(oldPath)
			} else {
				b.WriteString(newPath)
				changed++
			}
			i = end
			continue
		}
		// Not path-aligned (e.g. `prds/x.md.bak`): copy one byte and rescan, so an
		// occurrence starting inside this one is still found.
		b.WriteByte(description[start])
		i = start + 1
	}
	b.WriteString(description[i:])
	return b.String(), changed
}

// validateSegment enforces the per-segment charset and the traversal rejection.
//
// The charset is exactly `prdLinkRe`'s `[\w.-]` minus `\w`'s Unicode reach, and
// that alignment is load-bearing rather than cosmetic: it is what guarantees a
// path M4 ACCEPTS is a path M5 can FIND in an issue description. Widening it here
// creates paths that validate and then never match, which fails silently in both
// directions. Do not widen one without the other.
//
// The `.`/`..` rejection here is ONE OF THREE independent traversal rejections —
// see the NOTE above Links for the measured table. The character class alone
// admits `..`, which is precisely `prdLinkRe`'s bug, so the class is not the guard.
func validateSegment(seg string) error {
	if seg == "" {
		return fmt.Errorf("path contains an empty segment")
	}
	if seg == "." || seg == ".." {
		return fmt.Errorf("path contains a %q traversal segment", seg)
	}
	// No dotfiles: keeps `.git`, `.claude`, `.ssh` out of a declared path even
	// though the charset would otherwise admit them.
	if strings.HasPrefix(seg, ".") {
		return fmt.Errorf("path segment %q starts with a dot", seg)
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == '-':
		default:
			return fmt.Errorf("path segment %q contains an illegal character %q", seg, c)
		}
	}
	return nil
}
