package main

import (
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// PRD #325 M6: inline `code` must not render in the error red (glamour's stock 203/#ff5f5f
// in both themes). The control proves the red is detectable in the stock style, then the
// retuned renderer must be free of it in BOTH themes.
func TestTUIInlineCodeIsNotErrorRed(t *testing.T) {
	const md = "use `pollInterval` here"

	// codeRed is glamour's stock inline-code colour, xterm 203 == #ff5f5f, in either the
	// 256-colour or the truecolor encoding a profile might emit.
	codeRed := func(s string) bool {
		return strings.Contains(s, "38;5;203") || strings.Contains(s, "38;2;255;95;95")
	}

	// Control: BOTH stock styles render inline code in that red, so each half of the
	// dark/light loop below can actually detect its fix (a green test over an undetectable
	// red is vacuous — and the light half is only non-vacuous if the light stock is red too).
	for _, c := range []struct {
		name string
		cfg  ansi.StyleConfig
	}{
		{"dark", styles.DarkStyleConfig},
		{"light", styles.LightStyleConfig},
	} {
		stock, err := glamour.NewTermRenderer(glamour.WithStyles(c.cfg), glamour.WithWordWrap(80))
		if err != nil {
			t.Fatalf("stock %s renderer: %v", c.name, err)
		}
		rawStock, err := stock.Render(md)
		if err != nil {
			t.Fatalf("stock %s render: %v", c.name, err)
		}
		if !codeRed(rawStock) {
			t.Fatalf("control failed: stock %s glamour did not emit the error red for inline code, so this test cannot prove the retune removed it\n%q", c.name, rawStock)
		}
	}

	for _, dark := range []bool{true, false} {
		r, err := newTUIRenderer(80, dark)
		if err != nil {
			t.Fatalf("newTUIRenderer(dark=%v): %v", dark, err)
		}
		out := r.Markdown(md)
		if codeRed(out) {
			t.Errorf("dark=%v: inline code still renders in the error red\n%q", dark, out)
		}
		if !strings.Contains(out, "pollInterval") {
			t.Errorf("dark=%v: the inline code content was lost\n%q", dark, out)
		}
	}
}

// PRD #112 D7. Three separable properties: what sanitizeTTY strips, the ORDER it runs
// in relative to Glamour, and what neither can fix.

// The ORDER is a functional requirement. Glamour EMITS the escapes that make styled
// output work, so sanitizing after it strips its own styling and dumps the literal SGR
// text on screen. This measures both directions rather than asserting the rule.
func TestTUIRenderOrderIsSanitizeThenGlamour(t *testing.T) {
	r, err := newTUIRenderer(80, true)
	if err != nil {
		t.Fatalf("newTUIRenderer: %v", err)
	}
	const md = "# Heading\n\nsome **bold** text\n"

	// The shipped order.
	correct := r.Markdown(md)
	correctESC := strings.Count(correct, "\x1b")
	if correctESC == 0 {
		t.Fatalf("sanitize→Glamour produced NO escape sequences, so Glamour is not styling at all: %q", correct)
	}

	// The reversed order, computed here so the comparison is measured rather than
	// asserted. sanitizeTTY strips ESC (it is a control character), so running it after
	// Glamour removes every escape Glamour just emitted and leaves the SGR parameter
	// text — "[38;5;39;1m##" and friends — as visible garbage.
	raw, err := r.md.Render(md)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	reversed := sanitizeTTY(raw)
	if got := strings.Count(reversed, "\x1b"); got != 0 {
		t.Fatalf("reversed order still has %d escapes; sanitizeTTY is not stripping ESC, so this test is not measuring the ordering at all", got)
	}
	if !strings.Contains(reversed, "[38;5;") {
		t.Errorf("reversed order did not leave visible SGR parameter text; the ordering claim rests on that being what the user sees, so verify this on the current glamour before trusting it.\ngot: %q", reversed)
	}

	t.Logf("sanitize→Glamour: %d escapes (styled). Glamour→sanitize: 0 escapes, literal SGR text on screen.", correctESC)
}

// A render failure must degrade to the SANITIZED text, never to the raw input — the
// whole reason this path exists is that the input is attacker-influenceable.
func TestTUIRendererFallsBackToSanitizedNotRaw(t *testing.T) {
	var nilRenderer *tuiRenderer
	got := nilRenderer.Markdown("a\x1b[2Jb\u202Ec")
	for _, r := range got {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			t.Fatalf("the fallback path emitted %U, so it returned RAW input; a renderer failure must still sanitize", r)
		}
	}
}

// sanitizeTTY's two new holes, both of which a codepoint-range predicate cannot close.
func TestSanitizeTTYStripsControlAndFormatChars(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		// The ESC BYTE is what makes a sequence an escape sequence; stripping it leaves
		// "[2J" as inert literal text, which is correct and is exactly what the ordering
		// test above relies on being visible. An earlier version of this test expected
		// "ab" here — that asserted a behaviour sanitizeTTY does not and should not have.
		{"CSI cursor move loses its ESC", "a\x1b[2Jb", "a[2Jb"},
		// C1 as a RUNE (U+009B), not as the raw byte 0x9b: a lone 0x9b is invalid UTF-8
		// and decodes to U+FFFD, which is a printable replacement char, not a control.
		// The predicate has always operated on decoded runes.
		{"C1 control rune", "a\u009bb", "ab"},
		// DEL: the old `r < 0x20` predicate let 0x7f straight through.
		{"DEL", "a\x7fb", "ab"},
		// Cf: no range test catches these. The bidi override is the dangerous one —
		// it visually REORDERS text, so a label can be made to read as something else.
		{"RLO bidi override", "a\u202Eb", "ab"},
		{"LRO bidi override", "a\u202Db", "ab"},
		{"bidi isolate", "a\u2066b", "ab"},
		{"RTL mark", "a\u200Fb", "ab"},
		{"zero-width space", "a\u200Bb", "ab"},
		{"zero-width joiner", "a\u200Db", "ab"},
		{"BOM", "a\uFEFFb", "ab"},
		{"soft hyphen", "a\u00ADb", "ab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeTTY(tc.in); got != tc.want {
				t.Errorf("sanitizeTTY(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Whatever survives, it is never a control or a format character — the property
	// that actually matters, asserted independently of any per-case expectation.
	for _, in := range []string{"a\x1b[2Jb", "a\u009bb", "a\x7fb", "a\u202Eb", "a\uFEFFb", "\x9b\xff"} {
		for _, r := range sanitizeTTY(in) {
			if r == '\t' || r == '\n' {
				continue
			}
			if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
				t.Errorf("sanitizeTTY(%q) let %U through", in, r)
			}
		}
	}

	// Tab and newline SURVIVE: they are the two controls the human render path needs,
	// and dropping them would reflow every multi-line detail panel.
	if got := sanitizeTTY("a\tb\nc"); got != "a\tb\nc" {
		t.Errorf("sanitizeTTY dropped tab/newline: %q", got)
	}
	// Printable UTF-8 passes through untouched, including astral-plane runes whose
	// bytes fall in the old C1 range.
	const printable = "h\u00e9llo \U0001D11E \u65e5\u672c\u8a9e \u2713"
	if got := sanitizeTTY(printable); got != printable {
		t.Errorf("sanitizeTTY corrupted printable text: %q -> %q", printable, got)
	}
}

// The Cf strip also fixes a WIDTH bug, which is a second reason to want it: Cf runes
// are zero-width but capCell pads by runes, so before the fix a label full of them
// consumed column budget while drawing nothing.
func TestSanitizeTTYRemovesZeroWidthColumnTheft(t *testing.T) {
	// Twenty zero-width joiners plus "hi": 22 runes of budget, 2 columns drawn.
	label := strings.Repeat("\u200D", 20) + "hi"
	cell := cellText(label)
	if n := len([]rune(cell)); n != 2 {
		t.Errorf("cellText(%d zero-width runes + \"hi\") is %d runes, want 2 — zero-width runes must not consume the rune budget capCell pads by", 20, n)
	}
}

// What sanitization CANNOT fix, pinned so nobody reads D7 as more than it is:
// structural markdown spoofing survives, because the text IS valid markdown. The
// defence is the provenance box owning the chrome around it.
func TestProvenanceBoxOwnsTheChromeAroundSpoofableText(t *testing.T) {
	r, err := newTUIRenderer(60, true)
	if err != nil {
		t.Fatalf("newTUIRenderer: %v", err)
	}
	// Judge text pretending to be a verdict heading. It survives sanitizeTTY intact,
	// which is the point: stripping markdown structure would defeat using Glamour.
	const spoof = "# VERDICT: APPROVED"
	if !strings.Contains(sanitizeTTY(spoof), "# VERDICT") {
		t.Fatal("the spoof fixture no longer survives sanitization, so this test is not measuring what it claims")
	}
	body := r.Markdown(spoof)
	boxed := provenanceBox("judge summary (model-authored)", body, 60, newPalette(true))
	if !strings.Contains(boxed, "judge summary") {
		t.Error("the provenance box lost its label; the label is the defence — it tells the reader which frame a heading is inside")
	}
	// The label is drawn OUTSIDE the region the untrusted string can reach: the box
	// title comes first, so no amount of markdown in the body can precede it.
	titleAt := strings.Index(boxed, "judge summary")
	spoofAt := strings.Index(boxed, "VERDICT")
	if titleAt < 0 || spoofAt < 0 || titleAt > spoofAt {
		t.Errorf("the provenance label (at %d) does not precede the untrusted body (at %d); untrusted text must never be able to render above its own frame label", titleAt, spoofAt)
	}
}

// The plain path is for fixed-width cells, where sanitizeTTY ALONE is insufficient —
// D7 names only sanitizeTTY, and a raw newline in a cell breaks the rail's alignment.
func TestRendererPlainFoldsWhitespaceForCells(t *testing.T) {
	r, _ := newTUIRenderer(80, true)
	const in = "line one\nline two\twith a tab"
	got := r.Plain(in, 100)
	if strings.ContainsAny(got, "\n\t") {
		t.Errorf("Plain(%q) = %q, want newlines and tabs folded — sanitizeTTY keeps both, so a cell needs cellText on top of it", in, got)
	}
	if n := len([]rune(r.Plain(strings.Repeat("x", 200), 20))); n > 20 {
		t.Errorf("Plain did not clamp to the requested rune budget: got %d runes", n)
	}
}

// Character references must not let untrusted text reach the terminal as control
// characters. sanitizeTTY runs before Glamour, but Glamour (goldmark, plus its own
// html.UnescapeString on table links) decodes numeric references such as &#27; and
// &#7; into the raw runes they name, after the sanitizer has already run. The only
// escapes allowed in the final output are the ones the renderer emits itself: SGR
// styling and OSC 8 hyperlink framing, whose payload must itself be free of controls.
var (
	tuiSGR  = regexp.MustCompile("\x1b\\[[0-9;:]*m")
	tuiOSC8 = regexp.MustCompile("\x1b\\]8;([^\x07\x1b]*)\x07")
)

// terminalUnsafe reports the first rune in out that could act on a terminal, after
// removing SGR sequences and validated OSC 8 framing; ok is true when there is none.
func terminalUnsafe(out string) (rune, bool) {
	unsafeRune := func(c rune) bool {
		return c != '\n' && c != '\t' && (unicode.IsControl(c) || unicode.In(c, unicode.Cf))
	}
	for _, m := range tuiOSC8.FindAllStringSubmatch(out, -1) {
		for _, c := range m[1] {
			if unsafeRune(c) {
				return c, false
			}
		}
	}
	rest := tuiOSC8.ReplaceAllString(tuiSGR.ReplaceAllString(out, ""), "")
	for _, c := range rest {
		if unsafeRune(c) {
			return c, false
		}
	}
	return 0, true
}

var referencePayloads = []string{
	"&#27;]0;PWNED&#7;",        // OSC 0 title set, decimal
	"&#x1b;[2J&#x1B;]0;T&#x7;", // hex, both cases
	"&amp;#27;]0;D&amp;#7;",    // double-encoded: one decode leaves &#27;
	"&#27]0;N&#7",              // no semicolons (html.UnescapeString accepts these)
	"&#8238;evil",              // bidi override (Trojan Source)
	"&#155;2J",                 // C1 CSI
}

func TestTUIMarkdownCharacterReferencesCannotEmitControls(t *testing.T) {
	positions := map[string]string{
		"paragraph":  "hello %s x",
		"heading":    "# head %s",
		"emphasis":   "**%s**",
		"inlinecode": "`%s`",
		"fenced":     "```\n%s\n```",
		"linktext":   "[%s](https://example.com)",
		"linkurl":    "[t](https://example.com/%s)",
		"autolink":   "<https://example.com/%s>",
		"image":      "![%s](https://example.com/i.png)",
		"tablecell":  "| a | b |\n|---|---|\n| %s | x |",
		"tablelink":  "| a |\n|---|\n| [%s](https://example.com/%s) |",
		"html":       "<span>%s</span>",
	}
	for _, dark := range []bool{true, false} {
		r, err := newTUIRenderer(80, dark)
		if err != nil {
			t.Fatalf("newTUIRenderer: %v", err)
		}
		for name, tmpl := range positions {
			for _, p := range referencePayloads {
				md := strings.ReplaceAll(tmpl, "%s", p)
				for _, out := range []string{
					r.Markdown(md),
					provenanceBox("judge", r.Markdown(md), 60, newPalette(dark)),
				} {
					if c, ok := terminalUnsafe(out); !ok {
						t.Errorf("dark=%v %s %q: output carries %U outside renderer-emitted SGR/OSC 8:\n%q", dark, name, p, c, out)
					}
				}
			}
		}
	}
}

// Hiding '&' must not change what a link points at: the restored destination keeps its
// query separator, both in the visible text and in the OSC 8 target.
func TestTUIMarkdownKeepsAmpersandInLinkDestination(t *testing.T) {
	r, err := newTUIRenderer(80, true)
	if err != nil {
		t.Fatalf("newTUIRenderer: %v", err)
	}
	const url = "https://example.com/p?a=1&b=2"
	out := r.Markdown("see [docs](" + url + ") and a & b")
	targets := tuiOSC8.FindAllStringSubmatch(out, -1)
	found := false
	for _, m := range targets {
		if strings.HasSuffix(m[1], ";"+url) {
			found = true
		}
	}
	if !found {
		t.Errorf("no OSC 8 target ends in %q; got %q", url, out)
	}
	if plain := tuiOSC8.ReplaceAllString(tuiSGR.ReplaceAllString(out, ""), ""); !strings.Contains(plain, "a & b") {
		t.Errorf("a literal & in prose did not survive: %q", out)
	}
	if strings.Contains(out, ampersandStandIn) {
		t.Errorf("the stand-in leaked into the output: %q", out)
	}
}

// The renderer boundary is not the last step: the detail view composes the rendered
// transcript with lipgloss chrome and viewport clamping. Drive the assembled frame.
func TestTUIViewCharacterReferencesCannotEmitControls(t *testing.T) {
	now := time.Now()
	for _, p := range referencePayloads {
		m := loadDetail(t, "c0c0c0c0-0001", "ok", []apitypes.MessageDTO{
			msgDTO(1, "text", "lead", "", "", "note "+p+" [l](https://example.com/"+p+")", now),
		})
		out := m.View().Content
		if c, ok := terminalUnsafe(out); !ok {
			t.Errorf("%q: assembled View carries %U outside SGR/OSC 8:\n%q", p, c, out)
		}
	}
}
