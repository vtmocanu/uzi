package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4952: an active live card renders compact (no note, last activity or details line; the
// health/deadline flag and the PR link kept) unless the owner stored show_run_details = true.

// ---- fakes and helpers ----

// fakeCardDetails is a CardDetailsStore with its own read counter. It answers def (or err when set)
// for every owner.
type fakeCardDetails struct {
	mu    sync.Mutex
	def   bool
	err   error
	reads int
}

func (f *fakeCardDetails) GetSlackShowRunDetails(context.Context, uuid.UUID) (bool, error) {
	f.mu.Lock()
	f.reads++
	def, err := f.def, f.err
	f.mu.Unlock()
	return def, err
}

func (f *fakeCardDetails) set(v bool) {
	f.mu.Lock()
	f.def = v
	f.mu.Unlock()
}

func (f *fakeCardDetails) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// withDetails wires a details store onto the env's notifier.
func (e *writerCardEnv) withDetails(f *fakeCardDetails) *fakeCardDetails {
	e.n.cardDetails = f
	return f
}

// showDetails opts the env in to the details-on card: a store that stores true for every owner.
func (e *writerCardEnv) showDetails() *fakeCardDetails {
	return e.withDetails(&fakeCardDetails{def: true})
}

func blockIDsOf(blocks []slack.Block) []string {
	var out []string
	for _, b := range blocks {
		out = append(out, b.ID())
	}
	return out
}

func hasBlockID(blocks []slack.Block, id string) bool {
	for _, b := range blocks {
		if b.ID() == id {
			return true
		}
	}
	return false
}

// contextElementTexts is the text of every element of the context block with the id, in order.
func contextElementTexts(blocks []slack.Block, id string) []string {
	var out []string
	for _, b := range blocks {
		cb, ok := b.(*slack.ContextBlock)
		if !ok || cb.BlockID != id {
			continue
		}
		for _, el := range cb.ContextElements.Elements {
			if t, ok := el.(*slack.TextBlockObject); ok {
				out = append(out, t.Text)
			}
		}
	}
	return out
}

func marshalBlocks(t *testing.T, blocks []slack.Block) string {
	t.Helper()
	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// compactDropped are the block ids a compact live card never carries.
var compactDropped = []string{"card_note", "card_activity", "card_details"}

// wantCompact fails unless the blocks are a compact card; wantDetailsOn unless they are details-on.
func wantCompact(t *testing.T, what string, blocks []slack.Block) {
	t.Helper()
	for _, id := range compactDropped {
		if hasBlockID(blocks, id) {
			t.Fatalf("%s: a compact card carries %s: %v", what, id, blockIDsOf(blocks))
		}
	}
}

func wantDetailsOn(t *testing.T, what string, blocks []slack.Block) {
	t.Helper()
	for _, id := range compactDropped {
		if !hasBlockID(blocks, id) {
			t.Fatalf("%s: a details-on card lacks %s: %v", what, id, blockIDsOf(blocks))
		}
	}
}

// compactExtraCases are the active cases the shared golden tables lack: a stalled health flag on a
// card whose progress state is percent (the status line then does not already say stalled).
func compactExtraCases() []cardGoldenCase {
	rc := cardRCUsage(cardRC())
	rc.Health = healthStalled
	prAndHealth := cardRCUsage(cardRC())
	prAndHealth.Health = healthSlow
	prAndHealth.MrWebUrl = pgtype.Text{String: "https://github.com/acme/api/pull/4744", Valid: true}
	prAndHealth.MrIid = pgtype.Int8{Int64: 4744, Valid: true}
	return []cardGoldenCase{
		{name: "compact_stalled_health", rc: rc, dto: cardDTO(), cap: cardTestCap},
		{name: "compact_pr_and_slow_health", rc: prAndHealth, dto: cardDTO(), cap: cardTestCap},
	}
}

func goldenCaseNamed(t *testing.T, name string) cardGoldenCase {
	t.Helper()
	for _, c := range cardGoldenTable() {
		if c.name == name {
			return c
		}
	}
	for _, c := range compactExtraCases() {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("no golden case %q", name)
	return cardGoldenCase{}
}

// ---- renderer: goldens, terminal parity, property ----

// The compact goldens. New files only: the details-on goldens are never rewritten.
func TestCardCompactGoldens(t *testing.T) {
	for _, c := range []struct{ golden, source string }{
		{"compact_percent_with_pr", "percent_with_pr"}, // PR, note, activity and plan on the details-on card
		{"compact_plan_fallback", "plan_fallback"},
		{"compact_plan_overflow", "plan_overflow"},
		{"compact_held", "held_iteration"},
		{"compact_queued", "queued"},
		{"compact_stalled_health", "compact_stalled_health"}, // card_health, progress state percent
		{"compact_near_deadline", "near_deadline"},           // card_health with the deadline
		{"compact_extend_active", "extend_near"},             // Cancel and Extend in the action row
	} {
		t.Run(c.golden, func(t *testing.T) {
			renderGolden(t, c.golden, goldenCaseNamed(t, c.source).compactView())
		})
	}
}

// A terminal card never reads Compact: every terminal case rendered with Compact set equals its
// details-on golden byte for byte.
func TestCardCompactTerminalParity(t *testing.T) {
	n := 0
	for _, c := range cardGoldenTable() {
		if !c.view().Terminal {
			continue
		}
		n++
		t.Run(c.name, func(t *testing.T) { renderGolden(t, c.name, c.compactView()) })
	}
	if n < 6 {
		t.Fatalf("only %d terminal cases were compared", n)
	}
}

func TestCardCompactProperty(t *testing.T) {
	cases := append(cardGoldenTable(), compactExtraCases()...)
	var withHealth, withPR, withDeadline, active int
	for _, c := range cases {
		v := c.view()
		if v.Terminal {
			continue
		}
		active++
		t.Run(c.name, func(t *testing.T) {
			on, _ := cardBlocks(c.view(), cardBase, fixedNonce)
			compact, _ := cardBlocks(c.compactView(), cardBase, fixedNonce)
			wantCompact(t, c.name, compact)

			wantHealth := v.HealthLabel != ""
			wantDeadline := v.ShowDeadline && v.Timing.DeadlineAt != nil
			var wantTexts []string
			if wantHealth {
				withHealth++
				wantTexts = append(wantTexts, "⚠️ "+v.HealthLabel)
			}
			if wantDeadline {
				withDeadline++
				wantTexts = append(wantTexts, "deadline "+dateToken(*v.Timing.DeadlineAt))
			}
			if got := hasBlockID(compact, "card_health"); got != (wantHealth || wantDeadline) {
				t.Fatalf("card_health present = %v, want %v", got, wantHealth || wantDeadline)
			}
			if got := contextElementTexts(compact, "card_health"); strings.Join(got, "|") != strings.Join(wantTexts, "|") {
				t.Fatalf("card_health = %q, want exactly %q", got, wantTexts)
			}
			if got := hasBlockID(compact, "card_pr"); got != (v.MRURL != "") {
				t.Fatalf("card_pr present = %v, want %v", got, v.MRURL != "")
			}
			if v.MRURL != "" {
				withPR++
				pr := contextElementTexts(compact, "card_pr")
				if len(pr) != 1 || !strings.Contains(pr[0], "🔀") || !strings.Contains(pr[0], v.MRURL) {
					t.Fatalf("card_pr = %q, want the PR link", pr)
				}
			}
			all := emittedText(t, compact).all()
			for _, banned := range []string{"⏱ Started", "budget used", "min used", "🤖", "🔢", "💲"} {
				if strings.Contains(all, banned) {
					t.Fatalf("a compact card carries %q: %s", banned, all)
				}
			}
			// Everything else is the details-on card unchanged: the plan blocks, the action row and
			// the rest keep their order and bytes.
			rest := func(blocks []slack.Block) []slack.Block {
				var out []slack.Block
				for _, b := range blocks {
					switch b.ID() {
					case "card_note", "card_activity", "card_details", "card_health", "card_pr":
					default:
						out = append(out, b)
					}
				}
				return out
			}
			if a, b := marshalBlocks(t, rest(on)), marshalBlocks(t, rest(compact)); a != b {
				t.Fatalf("a block other than note, activity and details differs between the modes\n--- details-on\n%s\n--- compact\n%s", a, b)
			}
			// The compact blocks sit where card_details sat: before the plan and the action row.
			if hasBlockID(on, "card_details") || v.MRURL != "" || wantHealth || wantDeadline {
				at := func(blocks []slack.Block, ids ...string) int {
					for i, b := range blocks {
						for _, id := range ids {
							if b.ID() == id {
								return i
							}
						}
					}
					return -1
				}
				first := at(compact, "card_health", "card_pr")
				if first >= 0 {
					for i, b := range compact {
						if _, isPlan := b.(planBlock); isPlan && i < first {
							t.Fatalf("the plan sits above the compact blocks: %v", blockIDsOf(compact))
						}
						if _, isRow := b.(*slack.ActionBlock); isRow && i < first {
							t.Fatalf("the action row sits above the compact blocks: %v", blockIDsOf(compact))
						}
					}
				}
			}
		})
	}
	if active < 20 || withHealth < 2 || withPR < 2 || withDeadline < 2 {
		t.Fatalf("the property did not exercise the cases: active=%d health=%d pr=%d deadline=%d", active, withHealth, withPR, withDeadline)
	}
}

// ---- fingerprint ----

// stripDetails clears everything the details-on card_details, card_note and card_activity show, so
// prOnlyView and healthOnlyView carry one element the compact card moves to card_pr or card_health:
// block ids aside, the two modes would render the same bytes.
func stripDetails(v cardView) cardView {
	v.Timing.FirstStartedAt, v.BudgetUsedMin, v.BudgetTotalMin = nil, nil, nil
	v.ShowDeadline = false
	v.Engine, v.Usage, v.Activity = CardEngine{}, nil, nil
	if v.Progress != nil {
		p := *v.Progress
		p.NowNote = ""
		v.Progress = &p
	}
	v.HealthLabel, v.MRURL, v.MRLabel = "", "", ""
	return v
}

func prOnlyView() cardView {
	rc := cardRCUsage(cardRC())
	rc.MrWebUrl = pgtype.Text{String: "https://github.com/acme/api/pull/4744", Valid: true}
	rc.MrIid = pgtype.Int8{Int64: 4744, Valid: true}
	v := projectCard(cardDTO(), rc, nil, cardRead)
	pr, label := v.MRURL, v.MRLabel
	v = stripDetails(v)
	v.MRURL, v.MRLabel = pr, label
	return v
}

func healthOnlyView() cardView {
	rc := cardRCUsage(cardRC())
	rc.Health = healthStalled
	v := projectCard(cardDTO(), rc, nil, cardRead)
	label := v.HealthLabel
	v = stripDetails(v)
	v.HealthLabel = label
	return v
}

func TestCardCompactFingerprint(t *testing.T) {
	w := newCardWriter(nil)
	render := func(v cardView) (blocks []slack.Block, fallback, fp string) { return w.renderCard(v, cardBase) }

	// Details-on and terminal fingerprints are cardFingerprint exactly.
	on := withTestControls(projectCard(cardDTO(), cardRCUsage(cardRC()), nil, cardRead), cardRCUsage(cardRC()), cardTestCap)
	blocks, fallback, fp := render(on)
	if want := cardFingerprint(fallback, blocks); fp == "" || fp != want {
		t.Fatalf("details-on fingerprint = %q, want cardFingerprint %q", fp, want)
	}
	for _, c := range cardGoldenTable() {
		if !c.view().Terminal {
			continue
		}
		for _, v := range []cardView{c.view(), c.compactView()} {
			blocks, fallback, fp := render(v)
			if want := cardFingerprint(fallback, blocks); fp == "" || fp != want {
				t.Fatalf("terminal %s: fingerprint = %q, want cardFingerprint %q", c.name, fp, want)
			}
		}
	}

	// A compact card differs from the details-on card of the same view, also when only one element
	// moves between card_details and card_pr or card_health (the block ids the fingerprint strips).
	for name, v := range map[string]cardView{"pr only": prOnlyView(), "health only": healthOnlyView(), "full": on} {
		onFP := func() string { _, _, fp := render(v); return fp }()
		cv := v
		cv.Compact = true
		_, _, compactFP := render(cv)
		if onFP == "" || compactFP == "" || onFP == compactFP {
			t.Fatalf("%s: the compact fingerprint %q equals the details-on one %q", name, compactFP, onFP)
		}
	}

	// Two compact renders with different plan nonces are equal.
	cv := on
	cv.Compact = true
	b1, f1 := cardBlocks(cv, cardBase, func() string { return "aaaa" })
	b2, f2 := cardBlocks(cv, cardBase, func() string { return "bbbb" })
	if a, b := cardFingerprint(f1, b1), cardFingerprint(f2, b2); a != b {
		t.Fatalf("raw fingerprints depend on the nonce: %q vs %q", a, b)
	}
	if _, _, a := render(cv); a == "" || a != compactFingerprint(cardFingerprint(f1, b1)) {
		t.Fatalf("compact fingerprint = %q, want the mode-marked cardFingerprint", a)
	}
	// An empty fingerprint (a render that could not be hashed) stays empty.
	w.fingerprint = func(string, []slack.Block) string { return "" }
	if _, _, fp := render(cv); fp != "" {
		t.Fatalf("an unhashable compact render must keep an empty fingerprint, got %q", fp)
	}
}

// ---- the writer's mode ----

func TestCardShowsDetailsNilStoreReadsNothing(t *testing.T) {
	// A notifier without the store has no card writer here: a read attempt would dereference it.
	if (&Notifier{}).cardShowsDetails(context.Background(), uuid.New()) {
		t.Fatal("no store must not show details")
	}
}

func TestCardWriterModeFollowsTheStoredPreference(t *testing.T) {
	cases := []struct {
		name        string
		store       func() *fakeCardDetails // nil: no store wired
		wantDetails bool
		wantLog     string
	}{
		{"no store", nil, false, ""},
		{"no row", func() *fakeCardDetails { return &fakeCardDetails{err: pgx.ErrNoRows} }, false, ""},
		{"stored false", func() *fakeCardDetails { return &fakeCardDetails{def: false} }, false, ""},
		{"stored true", func() *fakeCardDetails { return &fakeCardDetails{def: true} }, true, ""},
		{"read error", func() *fakeCardDetails { return &fakeCardDetails{def: true, err: errors.New("db down")} }, false, "load run details preference"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			var f *fakeCardDetails
			if c.store != nil {
				f = e.withDetails(c.store())
			}
			e.steady("running")
			blocks := e.rootBlocks()
			if c.wantDetails {
				wantDetailsOn(t, c.name, blocks)
			} else {
				wantCompact(t, c.name, blocks)
				if !hasBlockID(blocks, "card_progress") || !hasBlockID(blocks, "card_status") {
					t.Fatalf("the compact card keeps the status and progress: %v", blockIDsOf(blocks))
				}
			}
			if f != nil && f.count() == 0 {
				t.Fatal("the store was never read")
			}
			if c.wantLog != "" && !strings.Contains(e.logs.String(), c.wantLog) {
				t.Fatalf("a failed lookup must be logged (%q): %s", c.wantLog, e.logs.String())
			}
			if c.wantLog == "" && strings.Contains(e.logs.String(), "load run details preference") {
				t.Fatalf("no row and a plain false are not errors: %s", e.logs.String())
			}
		})
	}
}

// A terminal card is the final card for every setting, and never reads the preference.
func TestCardTerminalCardIgnoresTheDetailsPreference(t *testing.T) {
	render := func(f *fakeCardDetails) string {
		e := newWriterCardEnv(t, "completed")
		if f != nil {
			e.withDetails(f)
		}
		e.publish("completed")
		e.settle()
		blocks := e.rootBlocks()
		if !hasBlockID(blocks, "card_status") {
			t.Fatalf("no final card: %v", blockIDsOf(blocks))
		}
		if !e.final() {
			t.Fatalf("the card must be final: %+v", e.row())
		}
		// Each env is its own run: the footer link carries the run id.
		return strings.ReplaceAll(marshalBlocks(t, blocks), e.id.String(), "RUN")
	}
	base := render(nil)
	for name, f := range map[string]*fakeCardDetails{"true": {def: true}, "false": {def: false}, "no row": {err: pgx.ErrNoRows}} {
		if got := render(f); got != base {
			t.Fatalf("%s: the final card differs\n--- none\n%s\n--- %s\n%s", name, base, name, got)
		}
		if f.count() != 0 {
			t.Fatalf("%s: a terminal card read the preference %d times", name, f.count())
		}
	}
}

func TestCardCompactKeepsTheActionRow(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(10*time.Minute, 0)
	e.withDetails(&fakeCardDetails{def: false})
	e.steady("running")
	wantCompact(t, "compact", e.rootBlocks())
	btns := e.buttons()
	if btns[ActionCardExtend] == nil || btns[ActionCardCancel] == nil || len(btns) != 2 {
		t.Fatalf("a compact card keeps Extend and Cancel run: %+v", btns)
	}
}

// A stored flip between two writes of a card that has a note and activity edits it on the next write.
func TestCardStoredFlipEditsOnTheNextWrite(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	f := e.showDetails()
	e.steady("running")
	wantDetailsOn(t, "first card", e.rootBlocks())
	base := e.edits()

	f.set(false)
	e.clk.advance(time.Minute)
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != base+1 {
		t.Fatalf("the flip to compact must edit the card once: %d edits", e.edits()-base)
	}
	wantCompact(t, "after the flip", e.rootBlocks())

	f.set(true)
	e.clk.advance(time.Minute)
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != base+2 {
		t.Fatalf("the flip back must edit the card once: %d edits", e.edits()-base)
	}
	wantDetailsOn(t, "after the flip back", e.rootBlocks())
}

// A card whose only difference between the modes is the PR link, or only the health flag, must still
// be edited by a flip, both ways. Without the mode-aware fingerprint both hash the same (the block ids
// are stripped) and the flip is skipped as an unchanged render.
func TestCardFlipEditsAPROnlyAndAHealthOnlyCard(t *testing.T) {
	bare := func(e *writerCardEnv) {
		e.src.mu.Lock()
		defer e.src.mu.Unlock()
		d := e.src.dto
		p := *d.Progress
		p.NowNote = nil
		d.Progress = &p
		d.CurrentActivity, d.FirstStartedAt, d.DeadlineAt = nil, nil, nil
		d.BudgetUsedSeconds, d.BudgetTotalSeconds = nil, nil
		d.LeadConfig, d.Usage, d.Harness = nil, nil, ""
		e.src.dto = d
	}
	for _, c := range []struct {
		name   string
		setup  func(e *writerCardEnv)
		pickID string // the block a compact card carries instead of card_details
		text   string
	}{
		{"pr only", func(e *writerCardEnv) {
			e.rc().MrWebUrl = pgtype.Text{String: "https://github.com/acme/api/pull/4744", Valid: true}
			e.rc().MrIid = pgtype.Int8{Int64: 4744, Valid: true}
		}, "card_pr", "pull/4744"},
		{"health only", func(e *writerCardEnv) { e.rc().Health = healthStalled }, "card_health", "⚠️ stalled"},
	} {
		t.Run(c.name+"/details to compact to details", func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			f := e.showDetails()
			bare(e)
			c.setup(e)
			e.steady("running")
			if first := e.rootBlocks(); !hasBlockID(first, "card_details") || hasBlockID(first, c.pickID) {
				t.Fatalf("the details-on card carries card_details, not %s: %v", c.pickID, blockIDsOf(first))
			}
			base := e.edits()
			f.set(false)
			e.clk.advance(time.Minute)
			e.n.markCard(e.id, PriorityStatus)
			e.writer()
			if e.edits() != base+1 {
				t.Fatalf("the flip to compact made %d edits, want 1", e.edits()-base)
			}
			blocks := e.rootBlocks()
			if !hasBlockID(blocks, c.pickID) || hasBlockID(blocks, "card_details") || !strings.Contains(marshalBlocks(t, blocks), c.text) {
				t.Fatalf("the compact card must carry %s with %q: %v", c.pickID, c.text, blockIDsOf(blocks))
			}
			f.set(true)
			e.clk.advance(time.Minute)
			e.n.markCard(e.id, PriorityStatus)
			e.writer()
			if e.edits() != base+2 || !hasBlockID(e.rootBlocks(), "card_details") || hasBlockID(e.rootBlocks(), c.pickID) {
				t.Fatalf("the flip back must restore card_details: edits=%d %v", e.edits()-base, blockIDsOf(e.rootBlocks()))
			}
		})
		t.Run(c.name+"/first post is compact", func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.withDetails(&fakeCardDetails{def: false})
			bare(e)
			c.setup(e)
			e.steady("running")
			blocks := e.fp.posted[0]
			if !hasBlockID(blocks, c.pickID) || hasBlockID(blocks, "card_details") {
				t.Fatalf("the posted card must carry %s: %v", c.pickID, blockIDsOf(blocks))
			}
		})
	}
}

// Saving the preference does not redraw: the card changes at the next ordinary mark.
func TestCardSaveThenRedrawChangesNothingUntilTheNextMark(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	f := e.showDetails()
	e.steady("running")
	posts, edits, reads := len(e.fp.posted), e.edits(), f.count()

	f.set(false) // the owner saves; nothing marks the run
	e.clk.advance(time.Minute)
	if got := e.writer(); got != 0 {
		t.Fatalf("a saved preference must not mark a run: %d served", got)
	}
	if len(e.fp.posted) != posts || e.edits() != edits || f.count() != reads || len(e.fp.updateBlocks) != edits {
		t.Fatalf("no Slack call and no read without a mark: posts=%d edits=%d reads=%d", len(e.fp.posted)-posts, e.edits()-edits, f.count()-reads)
	}

	e.n.markCard(e.id, PriorityStatus) // the next ordinary mark
	e.writer()
	if e.edits() != edits+1 {
		t.Fatalf("the next mark must render the saved value: %d edits", e.edits()-edits)
	}
	wantCompact(t, "after the mark", e.rootBlocks())
}

// Compact idle runs no longer age by the budget bucket: the budget figure is not on the card.
func TestCardCompactIdleRunDoesNotAgeByBudgetBucket(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running") // no store: compact
	base := e.edits()
	e.clk.advance(3 * time.Minute)
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	e.clk.advance(6 * time.Minute) // the next 10-minute bucket
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != base {
		t.Fatalf("a compact idle card shows no budget, so the next bucket must not edit it: %d edits", e.edits()-base)
	}
}

// ---- Health = Card only, compact ----

// With Health = Card only and no stored details preference, the held-back stalled nudge stays held
// back and the compact card still shows the flag: the contract that makes holding the nudge safe.
func TestPrefsHealthCardOnlyCompactCardStillShowsTheFlag(t *testing.T) {
	for _, c := range []struct {
		name  string
		store *fakeCardDetails
	}{
		{"no store", nil},
		{"no row", &fakeCardDetails{err: pgx.ErrNoRows}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCardPrefsRun(t, healthCardOnlyRow(), parityRunSpec{extCap: 57600})
			if c.store != nil {
				r.n.cardDetails = c.store
			}
			r.rc.StartedAt = ts(parityT0)
			r.rc.BudgetWallSeconds = pgtype.Int4{Int32: 7200, Valid: true}
			ctx := context.Background()

			r.rc.Health = healthStalled // the progress state stays percent
			r.n.handleHealth(ctx, healthEvent{runID: r.id, health: healthStalled, reason: "no tool output for 14 minutes", nudge: true})
			r.writer()
			r.wantThreadPosts(0, "stalled nudge")
			r.wantCard("stalled", "⚠️ stalled")
			fp := r.fp.fakePoster
			var health string
			for i, c := range fp.updateBlocks { // the newest edit of the root, its card_health block
				if c.ts != r.row().RootTs {
					continue
				}
				for _, b := range fp.updateRaw[i] {
					if b.ID() == "card_health" {
						raw, err := json.Marshal(b)
						if err != nil {
							t.Fatal(err)
						}
						health = string(raw)
					}
				}
			}
			if !strings.Contains(health, "⚠️ stalled") {
				t.Fatalf("the flag must sit inside the card_health block: %q", health)
			}
			r.wantNotCard("compact", "Last activity", "Wiring the attempt counter", "min budget used")
			if r.n.holdsNudge(r.id) {
				t.Fatal("a held-back nudge must not be kept for a relink")
			}
		})
	}
}

// ---- the lookup's own deadline ----

// stallDetails is the lookup of a store that hangs for one owner: it signals entered, waits for the
// lookup's context (or proceed), then returns the context's error. Other owners get no row.
type stallDetails struct {
	owner   uuid.UUID
	entered chan struct{}
	proceed chan struct{}
	// holdUntilProceed makes the lookup wait on proceed only (not the context) before it waits for
	// its context's end, so a test can queue work while the lookup is provably still running.
	holdUntilProceed bool
	mu               sync.Mutex
	stalls           int
	lastErr          error
}

func newStallDetails(owner uuid.UUID) *stallDetails {
	return &stallDetails{owner: owner, entered: make(chan struct{}, 16), proceed: make(chan struct{})}
}

func (s *stallDetails) returned() error { s.mu.Lock(); defer s.mu.Unlock(); return s.lastErr }

func (s *stallDetails) GetSlackShowRunDetails(ctx context.Context, user uuid.UUID) (bool, error) {
	if user != s.owner {
		return false, pgx.ErrNoRows
	}
	s.mu.Lock()
	s.stalls++
	s.mu.Unlock()
	select {
	case s.entered <- struct{}{}:
	default:
	}
	if s.holdUntilProceed {
		<-s.proceed
	} else {
		select {
		case <-s.proceed:
		case <-ctx.Done():
		}
	}
	<-ctx.Done()
	s.mu.Lock()
	s.lastErr = ctx.Err()
	s.mu.Unlock()
	return false, ctx.Err()
}

func (s *stallDetails) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.stalls }

// stallEnv is a writer env whose owner's lookup hangs until the few-millisecond child deadline.
func stallEnv(t *testing.T, status string) (*writerCardEnv, *stallDetails) {
	t.Helper()
	e := newWriterCardEnv(t, status)
	s := newStallDetails(e.rc().UserID)
	e.n.cardDetails = s
	e.n.cards.detailsReadTimeout = 5 * time.Millisecond
	return e, s
}

func wantAllNil(t *testing.T, what string, errs []error) {
	t.Helper()
	if len(errs) == 0 {
		t.Fatalf("%s: the poster was never called", what)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("%s: call %d saw a dead context: %v", what, i, err)
		}
	}
}

// (1) The lookup times out on a run with no anchor yet: the card is posted, compact, on the live
// parent context, and the gate follows through the reconcile. Parent-context observations here and
// in (2) and (3) are regression pins: the lookup's deadline lives on a child context only.
func TestCardLookupTimeoutStillPostsTheFirstRootAndTheGate(t *testing.T) {
	e, s := stallEnv(t, "awaiting_approval")
	e.withPlan()
	e.publish("awaiting_approval")
	e.writer()

	if s.count() != 1 || e.rootPosts() != 1 {
		t.Fatalf("the lookup must have stalled once and the root been posted: stalls=%d posts=%d", s.count(), e.rootPosts())
	}
	wantCompact(t, "first root", e.fp.posted[0])
	if !strings.Contains(e.logs.String(), "load run details preference") || !strings.Contains(e.logs.String(), "deadline exceeded") {
		t.Fatalf("the failed lookup must be logged: %s", e.logs.String())
	}
	if _, queued := e.n.reconcileQueued.Load(e.id); !queued {
		t.Fatal("the reconcile that posts the gate must be enqueued")
	}
	e.drain()
	gates := 0
	for _, b := range e.fp.blocks {
		if b.thread != "" && len(b.actionIDs) > 0 {
			gates++
		}
	}
	if gates != 1 {
		t.Fatalf("the gate must be posted in the thread after the timed-out lookup: %+v", e.fp.blocks)
	}
	wantAllNil(t, "PostBlocks", e.fp.postCtxErr)
}

// (2) The lookup times out on a mismatched anchor: the replacement root is posted on the live parent
// context and the gate follows into the new thread (cf. TestCardRelinkWithChatUpdateBlockedStillPostsCardAndGate).
func TestCardLookupTimeoutStillReplacesAMismatchedAnchor(t *testing.T) {
	e, s := stallEnv(t, "running")
	e.withPlan()
	e.steady("running")
	stallsBefore := s.count()
	e.fp.updateErr = errors.New("blocked") // chat.update fully blocked, so the root can only be replaced
	e.cl.slackID = "U2"
	mark := len(e.fp.blocks)
	e.publish("awaiting_approval")
	e.settle()

	if s.count() <= stallsBefore {
		t.Fatal("the lookup never stalled on the replacement write")
	}
	got := e.fp.blocks[mark:]
	if len(got) < 1 || got[0].channel != "D2" || got[0].thread != "" {
		t.Fatalf("the replacement root must be posted in the new DM: %+v", got)
	}
	if e.row().ChannelID != "D2" || len(e.cl.swapped) != 1 {
		t.Fatalf("the anchor must have moved: %+v", e.row())
	}
	wantCompact(t, "replacement root", e.fp.posted[len(e.fp.posted)-len(got)])
	wantAllNil(t, "PostBlocks", e.fp.postCtxErr)
	for i, err := range e.fp.updCtxErr { // any edit that did run saw a live context too
		if err != nil {
			t.Fatalf("UpdateBlocks call %d saw a dead context: %v", i, err)
		}
	}
}

// planCountSpy records the context state CountRunPlanMessages is called with.
type planCountSpy struct {
	*cardLive
	mu   sync.Mutex
	errs []error
}

func (p *planCountSpy) CountRunPlanMessages(ctx context.Context, id uuid.UUID) (int64, error) {
	p.mu.Lock()
	p.errs = append(p.errs, ctx.Err())
	p.mu.Unlock()
	return p.cardLive.CountRunPlanMessages(ctx, id)
}

// (3) A usable anchor, the run awaiting approval, content unchanged: after the lookup timed out the
// thread work check still runs on the live parent context and queues the reconcile.
func TestCardLookupTimeoutStillQueuesThreadWorkOnTheParentContext(t *testing.T) {
	e, s := stallEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval") // the gate is posted
	e.drain()
	spy := &planCountSpy{cardLive: e.cl}
	e.n.store, e.n.cardStore = spy, spy
	e.cl.planCount = 2 // a newer plan than the gate's generation: the thread has work
	stalls, edits := s.count(), e.edits()

	e.n.MarkDecision(e.id)
	e.writer()
	if s.count() <= stalls {
		t.Fatal("the lookup never stalled")
	}
	if e.edits() != edits {
		t.Fatalf("the content is unchanged, so no edit: %d", e.edits()-edits)
	}
	if _, queued := e.n.reconcileQueued.Load(e.id); !queued {
		t.Fatal("cardThreadWork must queue the reconcile")
	}
	wantAllNil(t, "CountRunPlanMessages", spy.errs)
}

// (4) A stalled lookup holds the writes queued behind it only until its lookup returns, then lets them
// through: run A's telemetry pass is held inside its lookup while a decision for run B (another owner)
// is queued; once the child deadline cancels A's lookup, A's pass completes, then B's pass writes its
// card and the reconcile posts B's gate in B's thread. No elapsed-time bound is asserted.
func TestCardStalledLookupDelaysQueuedWritesOnlyUntilItsDeadline(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	e.drain()

	runA, runB := e.id, uuid.New()
	ownerA, ownerB := e.rc().UserID, uuid.New()
	st := &perRunAnchors{
		distinctOwnerStore: &distinctOwnerStore{cardLive: e.cl, owners: map[uuid.UUID]uuid.UUID{runB: ownerB}, bad: map[uuid.UUID]bool{}},
		rows:               map[uuid.UUID]*store.SlackRunMessage{runA: e.cl.row},
	}
	e.n.store, e.n.cardStore = st, st
	e.n.verifier = NewDeliveryVerifier(st, e.fp, nil)
	s := newStallDetails(ownerA)
	s.holdUntilProceed = true
	e.n.cardDetails = s
	e.n.cards.detailsReadTimeout = 5 * time.Millisecond

	e.clk.advance(time.Minute) // past the telemetry floor
	e.n.markCard(runA, PriorityTelemetry)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.n.cards.pass(context.Background())
	}()
	select {
	case <-s.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("run A's lookup never started")
	}
	e.n.MarkDecision(runB) // queued while A is provably still inside its lookup (held on proceed)
	close(s.proceed)       // now the lookup waits out its 5 ms child deadline and returns
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the deadline never cancelled run A's lookup")
	}
	if err := s.returned(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run A's lookup must have returned the child deadline error: %v", err)
	}
	if e.rootPosts() != 1 {
		t.Fatalf("run B must not have been written by A's pass: %d root posts", e.rootPosts())
	}
	if s.count() != 1 {
		t.Fatalf("only run A's owner stalls: %d stalls", s.count())
	}

	e.writer() // B's pass: its owner's lookup answers at once
	if e.rootPosts() != 2 {
		t.Fatalf("run B's card must be posted after A's pass completed: %d root posts", e.rootPosts())
	}
	if s.count() != 1 {
		t.Fatalf("run B must not stall: %d stalls", s.count())
	}
	if _, queued := e.n.reconcileQueued.Load(runB); !queued {
		t.Fatal("run B's reconcile must be enqueued")
	}
	rowB := st.rows[runB]
	if rowB == nil {
		t.Fatal("run B has no anchor")
	}
	before := len(e.fp.blocks)
	e.drain()
	gate := false
	for _, b := range e.fp.blocks[before:] {
		if b.thread == rowB.RootTs && len(b.actionIDs) > 0 {
			gate = true
		}
	}
	if !gate {
		t.Fatalf("run B's gate card must be posted in B's thread %q: %+v", rowB.RootTs, e.fp.blocks[before:])
	}
	wantAllNil(t, "PostBlocks", e.fp.postCtxErr)
}

// (5) Extend while the lookup fails: an Extend-eligible running card is posted compact with the Extend
// button in its action row. The wake is preservation coverage only: it is armed as it is without a store.
func TestCardExtendSurvivesAFailedLookup(t *testing.T) {
	ref := newWriterCardEnv(t, "running")
	ref.enableExtend(cardTestCap)
	ref.startRun(40*time.Minute, 0)
	ref.steady("running")

	e, s := stallEnv(t, "running")
	e.enableExtend(cardTestCap)
	e.startRun(10*time.Minute, 0)
	e.steady("running")
	if s.count() == 0 {
		t.Fatal("the lookup never stalled")
	}
	wantCompact(t, "extend card", e.rootBlocks())
	if btn := e.buttons()[ActionCardExtend]; btn == nil || btn.Text.Text != "Extend 1 h" {
		t.Fatalf("the compact card must offer Extend: %+v", e.buttons())
	}

	w, _ := stallEnv(t, "running")
	w.enableExtend(cardTestCap)
	w.startRun(40*time.Minute, 0)
	w.steady("running")
	if got, want := len(w.wakeKeys()), len(ref.wakeKeys()); got != want || want == 0 {
		t.Fatalf("a failed lookup must not change the armed wake: %d vs %d", got, want)
	}
}
