package main

// UX-LAB FRAME GENERATOR — see api/cmd/uzi/uxlab/README.md.
//
// This is NOT a gate test. It is an in-package renderer that drives the real tuiModel
// (the same seam tui_model_test.go uses: Update -> a message, View() -> a string) into a
// range of representative states, in BOTH the dark and light palettes, and writes each
// frame as a raw-ANSI file under uxlab/frames/. A separate step (uxlab/render.sh) turns
// those into PNGs with charmbracelet/freeze so any agent can Read them.
//
// It lives in package main because tuiModel and its ~30 render helpers are unexported and
// Go forbids importing a main package — the same reason tui.go gives for the whole TUI
// living here. It is gated behind UZI_UXLAB_GEN=1 so `task gate:api` compiles it and skips
// it instantly; it never runs in CI.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// frameWidth/frameHeight are the terminal box every frame is rendered at. 100x34 is a
// comfortable, common terminal size and keeps the split-pane detail view legible.
const (
	frameWidth  = 100
	frameHeight = 34
)

func sp(s string) *string       { return &s }
func ip(n int64) *int64         { return &n }
func ip32(n int) *int           { return &n }
func tp(t time.Time) *time.Time { return &t }

// uxModel builds a model at the lab's fixed size and theme. The renderer is rebuilt
// after width+theme are set, because newTUIModel built it at the default width/dark.
func uxModel(c uzicli.Client, startRun string, dark bool) tuiModel {
	m := newTUIModel(context.Background(), c, startRun)
	m.width, m.height = frameWidth, frameHeight
	m.dark = dark
	m.pal = newPalette(dark)
	m.renderer, _ = newTUIRenderer(m.transcriptWidth(), dark)
	return m
}

// step applies one message through the real Update path and returns the new model,
// discarding the command (offline: no command is ever executed).
func step(m tuiModel, msg tea.Msg) tuiModel {
	next, _ := m.Update(msg)
	return next.(tuiModel)
}

// updatePromptScene drives the real update-prompt path for a brew-owned (uzi-cli) v0.83.0
// binary offered v0.85.0 while the tap's uzi-cli formula installs formulaTag. The offline
// installed-version probe reports the still-older running version, so the modal shows
// instead of the restart hint. The package-level version stamp is restored on return.
func updatePromptScene(dark bool, formulaTag string) string {
	oldVersion := version
	version = "v0.83.0"
	defer func() { version = oldVersion }()
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	m.skewCheck, m.showVersion = true, true
	m.updatePrompt.owner, m.updatePrompt.brewKnown = "uzi-cli", true
	m.installedVersion = func(string) (string, error) { return "v0.83.0", nil }
	next, cmd := m.Update(buildInfoMsg{
		version: "v0.85.0",
		latest: &apitypes.LatestReleaseDTO{
			Version:  "v0.85.0",
			Name:     "Calmer board footer",
			NotesURL: "https://github.com/vtmocanu/uzi/releases/tag/v0.85.0",
		},
		formulas: &apitypes.HomebrewFormulasDTO{UziCLI: formulaTag},
	})
	m = next.(tuiModel)
	if cmd != nil {
		// Run the installed-version probe offline and feed its result back.
		m = step(m, cmd())
	}
	return m.View().Content
}

// key drives one keypress through the real key path (no *testing.T dependency, unlike the
// sibling press helper).
func key(m tuiModel, k string) tuiModel {
	next, _ := m.handleKey(k)
	return next.(tuiModel)
}

func TestGenerateUXLabFrames(t *testing.T) {
	if os.Getenv("UZI_UXLAB_GEN") != "1" {
		t.Skip("set UZI_UXLAB_GEN=1 to (re)generate the ux-lab frames")
	}

	outDir := os.Getenv("UZI_UXLAB_OUT_DIR")
	if outDir == "" {
		outDir = filepath.Join("uxlab", "frames")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil { //nolint:gosec // G301: dev-tool frame output dir holds non-sensitive generated artifacts; 0755 keeps it browsable
		t.Fatal(err)
	}

	now := time.Now()

	// scenes maps a base name to a builder that returns the rendered frame for a theme.
	scenes := map[string]func(dark bool) string{
		"board-human-stop-own-unselected":   func(d bool) string { return humanStopBoardScene(d, false, false) },
		"board-human-stop-own-selected":     func(d bool) string { return humanStopBoardScene(d, false, true) },
		"board-human-stop-admin-unselected": func(d bool) string { return humanStopBoardScene(d, true, false) },
		"board-human-stop-admin-selected":   func(d bool) string { return humanStopBoardScene(d, true, true) },
		"detail-human-stop-cancel":          func(d bool) string { return humanStopDetailScene(d, "cancel") },
		"detail-human-stop-reject":          func(d bool) string { return humanStopDetailScene(d, "reject") },
		"detail-human-stop-stop":            func(d bool) string { return humanStopDetailScene(d, "stop") },
		"detail-human-stop-failure":         func(d bool) string { return humanStopDetailScene(d, "failure") },
		"board-wide-title-120":              func(d bool) string { return boardWideTitleScene(d, now, 120) },
		"board-wide-title-200":              func(d bool) string { return boardWideTitleScene(d, now, 200) },
		"board-accounts-one-each-100":       func(d bool) string { return boardAccountScene(d, now, 1, 100) },
		"board-accounts-two-plus-one-100":   func(d bool) string { return boardAccountScene(d, now, 2, 100) },
		"board-accounts-one-each":           func(d bool) string { return boardAccountScene(d, now, 1, 140) },
		"board-accounts-two-plus-one":       func(d bool) string { return boardAccountScene(d, now, 2, 140) },
		"board-populated":                   func(d bool) string { return boardPopulated(d, now) },
		"board-check-states":                func(d bool) string { return boardCheckStates(d, now) },
		"detail-check-reworking":            func(d bool) string { return detailCheckState(d, now, "c0de0004-1111-2222-3333-444444444444") },
		"detail-check-gate":                 func(d bool) string { return detailCheckState(d, now, "b2c3d4e5-1111-2222-3333-444444444444") },
		"board-worker-name-tail":            func(d bool) string { return boardWorkerNameTailScene(d, now) },
		"board-rejected":                    func(d bool) string { return rejectedScene(d, "board", 0, false) },
		"board-rejected-selected":           func(d bool) string { return rejectedScene(d, "board", 0, true) },
		"detail-rejected":                   func(d bool) string { return rejectedScene(d, "detail", 0, false) },
		"detail-rejected-failure-control":   func(d bool) string { return rejectedScene(d, "detail", 1, false) },
		"detail-rejected-stop-control":      func(d bool) string { return rejectedScene(d, "detail", 2, false) },
		"worker-rejected-cached":            func(d bool) string { return rejectedScene(d, "worker", 0, false) },
		"board-done-failures":               func(d bool) string { return boardDoneFailures(d, false) },
		"board-done-failures-selected":      func(d bool) string { return boardDoneFailures(d, true) },
		"board-done-age":                    func(d bool) string { return boardDoneAge(d, now, frameWidth) },
		"board-done-run-length-160":         func(d bool) string { return boardDoneAge(d, now, 160) },
		"board-codex":                       func(d bool) string { return boardCodex(d, now) },
		"board-empty":                       boardEmpty,
		"board-restart-hint": func(d bool) string {
			m := uxModel(&uzicli.FakeClient{}, "", d)
			m.showVersion = true
			m.updatePrompt.installedVersion = "v0.85.0"
			return m.View().Content
		},
		// The startup update prompt for a brew-owned stable binary (#4314): the owning formula
		// is still at v0.84.0 (notes only) vs already at the offered v0.85.0 (Update now).
		"update-prompt-brew-notes":      func(d bool) string { return updatePromptScene(d, "v0.84.0") },
		"update-prompt-brew-ready":      func(d bool) string { return updatePromptScene(d, "v0.85.0") },
		"board-admin":                   boardAdmin,
		"board-filter":                  func(d bool) string { return boardFilter(d, now) },
		"board-planning":                func(d bool) string { return boardPlanning(d, now) },
		"board-revising":                func(d bool) string { return boardRevising(d, now) },
		"board-milestones":              func(d bool) string { return boardMilestones(d, now) },
		"board-progress":                func(d bool) string { return boardProgress(d, now) },
		"detail-plan-running-top":       func(d bool) string { return detailLongPlan(d, now, "running", false).View().Content },
		"detail-plan-running-bottom":    func(d bool) string { return detailLongPlan(d, now, "running", true).View().Content },
		"detail-plan-completed-top":     func(d bool) string { return detailLongPlan(d, now, "completed", false).View().Content },
		"detail-plan-completed-bottom":  func(d bool) string { return detailLongPlan(d, now, "completed", true).View().Content },
		"detail-harness-at-creation":    func(d bool) string { return harnessDecisionScene(d, now).View().Content },
		"detail-harness-automatic":      func(d bool) string { return harnessDecisionAutoScene(d, now).View().Content },
		"detail-harness-excluded":       func(d bool) string { return harnessDecisionExcludedScene(d, now).View().Content },
		"detail-running":                func(d bool) string { return detailRunning(d, now) },
		"detail-accounting-backfill":    func(d bool) string { return detailAccountingBackfill(d, now).View().Content },
		"detail-codex":                  func(d bool) string { return detailCodex(d, now) },
		"detail-blocked-by":             func(d bool) string { return detailBlockedBy(d, now) },
		"detail-milestones-attributed":  func(d bool) string { return detailMilestonesAttributed(d, now) },
		"detail-rail-wide":              func(d bool) string { return detailRailScene(d, now, 200, false) },
		"detail-rail-numbered":          func(d bool) string { return detailRailScene(d, now, frameWidth, true) },
		"detail-rail-numbered-wide":     func(d bool) string { return detailRailScene(d, now, 200, true) },
		"detail-crew-autofold":          func(d bool) string { return detailCrewAutofold(d, now) },
		"detail-planning":               func(d bool) string { return detailPlanning(d, now) },
		"detail-focus-transcript":       func(d bool) string { return detailFocusTranscript(d, now) },
		"detail-paused":                 func(d bool) string { return detailPaused(d, now) },
		"detail-pause-lead":             func(d bool) string { return detailPauseOrigin(d, now, "lead_park", 120) },
		"detail-pause-owner":            func(d bool) string { return detailPauseOrigin(d, now, "owner", 120) },
		"detail-pause-neutral":          func(d bool) string { return detailPauseOrigin(d, now, "", 120) },
		"detail-pause-lead-narrow":      func(d bool) string { return detailPauseOrigin(d, now, "lead_park", 60) },
		"detail-pause-owner-narrow":     func(d bool) string { return detailPauseOrigin(d, now, "owner", 60) },
		"detail-pause-neutral-narrow":   func(d bool) string { return detailPauseOrigin(d, now, "", 60) },
		"detail-pause-lead-plain":       func(d bool) string { return detailPauseOrigin(d, now, "lead_park", 60, true) },
		"detail-pause-owner-plain":      func(d bool) string { return detailPauseOrigin(d, now, "owner", 60, true) },
		"detail-pause-neutral-plain":    func(d bool) string { return detailPauseOrigin(d, now, "", 60, true) },
		"detail-pause-lead-40":          func(d bool) string { return detailPauseOrigin(d, now, "lead_park", 40) },
		"detail-pause-owner-40":         func(d bool) string { return detailPauseOrigin(d, now, "owner", 40) },
		"detail-pause-neutral-40":       func(d bool) string { return detailPauseOrigin(d, now, "", 40) },
		"detail-pause-lead-40-plain":    func(d bool) string { return detailPauseOrigin(d, now, "lead_park", 40, true) },
		"detail-pause-owner-40-plain":   func(d bool) string { return detailPauseOrigin(d, now, "owner", 40, true) },
		"detail-pause-neutral-40-plain": func(d bool) string { return detailPauseOrigin(d, now, "", 40, true) },
		"detail-memory-hold-known":      func(d bool) string { return detailMemoryHold(d, now, true) },
		"detail-memory-hold-missing":    func(d bool) string { return detailMemoryHold(d, now, false) },
		"detail-stalled":                func(d bool) string { return detailStalled(d, now) },
		"detail-awaiting-approval":      func(d bool) string { return detailAwaitingApproval(d, now) },
		"detail-awaiting-input":         func(d bool) string { return detailAwaitingInput(d, now) },
		"detail-awaiting-input-collapsed": func(d bool) string {
			return detailInputScene(d, now, "collapsed").View().Content
		},
		"detail-awaiting-input-24row": func(d bool) string {
			return detailInputScene(d, now, "24row").View().Content
		},
		"detail-awaiting-input-24row-collapsed": func(d bool) string {
			return detailInputScene(d, now, "24row-collapsed").View().Content
		},
		"detail-awaiting-input-single": func(d bool) string {
			return detailInputScene(d, now, "single").View().Content
		},
		"detail-answer-transcript": func(d bool) string {
			return detailInputScene(d, now, "answer").View().Content
		},
		"detail-limit-wait":         func(d bool) string { return detailLimitWait(d, now) },
		"detail-degraded":           func(d bool) string { return detailDegraded(d, now) },
		"detail-steer-typing":       func(d bool) string { return detailSteerTyping(d, now) },
		"detail-steer-confirm":      func(d bool) string { return detailSteerConfirm(d, now) },
		"detail-steer-queue":        func(d bool) string { return detailSteerQueue(d, now) },
		"review-overlay":            func(d bool) string { return reviewOverlay(d, now) },
		"review-pending":            func(d bool) string { return reviewPending(d, now) },
		"pulls-populated":           func(d bool) string { return pullsPopulated(d, now) },
		"pulls-empty":               func(d bool) string { return pullsEmpty(d, now) },
		"ci-populated":              func(d bool) string { return ciPopulated(d, now) },
		"ci-unsupported":            func(d bool) string { return ciUnsupported(d, now) },
		"pr-live":                   func(d bool) string { return prLive(d, now) },
		"pr-changes-requested":      func(d bool) string { return prChangesRequested(d, now) },
		"pr-failing":                func(d bool) string { return prFailing(d, now) },
		"cirun-running":             func(d bool) string { return ciRunRunning(d, now) },
		"cirun-failing":             func(d bool) string { return ciRunFailing(d, now) },
		"help":                      helpFrame,
		"quit":                      quitFrame,
		"split-floor-focus":         func(d bool) string { return splitScene(d, now, "floor") },
		"split-ci-focus":            func(d bool) string { return splitScene(d, now, "ci") },
		"split-pulls-focus":         func(d bool) string { return splitScene(d, now, "pulls") },
		"split-min":                 func(d bool) string { return splitScene(d, now, "min") },
		"split-80col":               func(d bool) string { return splitScene(d, now, "80col") },
		"split-needs-you-unfocused": func(d bool) string { return splitScene(d, now, "needs-you") },
		"split-ci-empty":            func(d bool) string { return splitScene(d, now, "ci-empty") },
		"split-filtering":           func(d bool) string { return splitScene(d, now, "filtering") },
	}

	for _, scene := range []string{"board", "board-versioned", "board-marked", "board-admin", "ci", "pulls-linked"} {
		scenes["footer-80-"+scene] = func(dark bool) string {
			if scene == "board-versioned" {
				oldVersion := version
				version = "v0.84.0"
				defer func() { version = oldVersion }()
			}
			m := uxModel(&uzicli.FakeClient{}, "", dark)
			m.width, m.height, m.splitMode = 80, 34, "off"
			m.renderer, _ = newTUIRenderer(m.transcriptWidth(), dark)
			m = step(m, reposMsg{repos: []apitypes.RepoDTO{oneRepo(), oneRepo()}})
			m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: boardRuns(now)})
			m.board.admin = scene == "board-admin"
			m.showVersion = scene == "board-versioned"
			m.serverVersion = "0.85.0"
			if scene == "board-marked" {
				m.selfUsageReady = true
				m.selfUsage.Last7SubscriptionRunCount = 1
			}
			if scene == "ci" {
				m.setListView(viewCI)
				m.ci.runs, m.ci.loaded = sampleCIRuns(now), true
			}
			if scene == "pulls-linked" {
				m.setListView(viewPulls)
				m.pulls.pulls, m.pulls.loaded = samplePulls(now), true
				if len(m.pulls.pulls) > 0 {
					m.pulls.pulls[0].RunID = sp("footer-linked-run")
				}
			}
			return m.View().Content
		}
	}

	for _, name := range append(append([]string{}, workerSceneNames...), workerDetailSceneNames...) {
		scenes[name] = func(dark bool) string { return workersScene(dark, name).View().Content }
	}

	for _, split := range []bool{false, true} {
		for _, width := range []int{200, 80} {
			for _, active := range []int{0, 1} {
				surface := "board"
				if split {
					surface = "split"
				}
				state := "idle"
				if active != 0 {
					state = "active"
				}
				name := surface + "-cross-checks-" + state + "-" + itoa(width)
				scenes[name] = func(dark bool) string {
					m := crossCheckFleetScene(dark, split, width, active)
					m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: boardRuns(now)})
					if split {
						m = step(m, reposMsg{repos: []apitypes.RepoDTO{oneRepo()}})
						m = step(m, ciMsg{reqID: m.ci.waitID, runs: sampleCIRuns(now)})
					}
					return m.View().Content
				}
			}
		}
	}

	for _, scene := range uxAnswerScenes() {
		scenes[scene.name] = func(dark bool) string { return scene.build(dark, now).model.View().Content }
	}

	names := make([]string, 0, len(scenes))
	for n := range scenes {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		for _, dark := range []bool{true, false} {
			theme := "dark"
			if !dark {
				theme = "light"
			}
			body := scenes[name](dark)
			path := filepath.Join(outDir, fmt.Sprintf("%s-%s.ansi", name, theme))
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil { //nolint:gosec // G306: generated ANSI frame is non-sensitive; 0644 keeps it readable by render.sh/freeze
				t.Fatalf("write %s: %v", path, err)
			}
			t.Logf("wrote %s (%d bytes)", path, len(body))
		}
	}

	// Screenshot every Tier-A sketch from the shared registry (sketch.go), so a sketch
	// authored once is previewable live AND rendered to static frames with no per-sketch
	// generator code here. A Tier-B-only sketch (frames == nil) is live-preview-only and
	// has no static frame to render, so it is skipped; a Tier-B sketch that ALSO supplies
	// frames IS screenshotted. Filenames are sketch-<name>-<frameIndex>-<theme>.ansi —
	// theme LAST so render.sh's *-light detection works, frameIndex before it because a
	// Tier-A sketch has many frames per theme (unlike a scene, which is one string).
	sketchKeys := make([]string, 0, len(sketches))
	for name := range sketches {
		sketchKeys = append(sketchKeys, name)
	}
	sort.Strings(sketchKeys)

	for _, name := range sketchKeys {
		sk := sketches[name]
		if sk.frames == nil {
			continue // Tier-B-only: live preview only, no static frame to render.
		}
		for _, dark := range []bool{true, false} {
			theme := "dark"
			if !dark {
				theme = "light"
			}
			for i, body := range sk.frames(dark) {
				path := filepath.Join(outDir, fmt.Sprintf("sketch-%s-%d-%s.ansi", name, i, theme))
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil { //nolint:gosec // G306: generated ANSI frame is non-sensitive; 0644 keeps it readable by render.sh/freeze
					t.Fatalf("write %s: %v", path, err)
				}
				t.Logf("wrote %s (%d bytes)", path, len(body))
			}
		}
	}
}

// splitScene exercises the real resize path. Each scene owns its terminal size.
func splitScene(dark bool, now time.Time, scene string) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "vtmocanu/uzi", Enabled: true,
		WebURL: "https://github.com/vtmocanu/uzi"}
	fake := &uzicli.FakeClient{Runs: boardRuns(now), Repos: []apitypes.RepoDTO{repo}}
	if scene == "needs-you" {
		fake.Runs = []apitypes.RunListItemDTO{fake.Runs[1]}
		fake.Runs[0].CurrentActivity = activityFor("lead", "Review the plan before approval", now)
	}
	m := uxModel(fake, "", dark)
	width, height := 100, 60
	if scene == "min" {
		height = splitMinHeight + 2
	}
	if scene == "80col" {
		width = 80
	}
	m = step(m, tea.WindowSizeMsg{Width: width, Height: height})
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: fake.Runs})
	m = step(m, reposMsg{repos: fake.Repos})
	ciRuns := sampleCIRuns(now)
	if scene == "ci-empty" {
		ciRuns = nil // an empty successful CI reply, so the bottom pane shows its empty state
	}
	m = step(m, ciMsg{reqID: m.ci.waitID, runs: ciRuns})
	switch scene {
	case "ci", "needs-you", "filtering":
		m = key(m, keyViewCI)
	case "pulls":
		m = key(m, keyViewPulls)
		m = step(m, pullsMsg{reqID: m.pulls.waitID, pulls: samplePulls(now)})
	}
	if scene == "filtering" {
		m = key(m, keyFilter)
		m = key(m, "r")
		m = key(m, "u")
	}
	return m.View().Content
}

// crossCheckFleetScene shares the shipped render path with the regression fixtures.
// The offline worker's activity and capacity must not contribute to the title.
func crossCheckFleetScene(dark bool, split bool, width, active int) tuiModel {
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	height := 16
	if split {
		height = 60
	}
	m = step(m, tea.WindowSizeMsg{Width: width, Height: height})
	m.workers.rows = []workerRow{
		{w: apitypes.WorkerDTO{ID: "online-a", Name: "online-a", Status: "online", MaxConcurrentRuns: ip32(2), MaxCrossCheckSlots: ip32(2), ActiveCrossChecks: active}},
		{w: apitypes.WorkerDTO{ID: "online-b", Name: "online-b", Status: "online", MaxConcurrentRuns: ip32(2), MaxCrossCheckSlots: ip32(2)}},
		{w: apitypes.WorkerDTO{ID: "offline", Name: "offline", Status: "offline", MaxConcurrentRuns: ip32(9), MaxCrossCheckSlots: ip32(9), ActiveCrossChecks: 7}},
	}
	return m
}

var workerSceneNames = []string{"workers-manual-160", "workers-manual-120", "workers-manual-80", "workers-list-120", "workers-list-80", "workers-factory", "workers-cordoned", "split-workers-top", "floor-fleet", "workers-stale-stats"}

var workerDetailSceneNames = []string{"worker-manual-80", "worker-manual-combined-80", "worker-manual", "worker-manual-combined", "worker-upgrade-failed", "worker-outcome-outbox", "worker-holding", "worker-capacity-blocked", "worker-provisioning", "worker-provisioning-failed"}

// workersScene uses the shipped model and the interactive demo's client.
func workersScene(dark bool, name string) tuiModel {
	narrowDetail := name == "worker-manual-80" || name == "worker-manual-combined-80"
	if narrowDetail {
		name = strings.TrimSuffix(name, "-80")
	}
	fake := newDemoClient()
	if name == "workers-stale-stats" {
		for i := range fake.Workers {
			w := &fake.Workers[i]
			if w.Name == "forge-small" {
				w.StatsCPUPct = fPtr(100)
				w.StatsMemBytes = i64(12 << 30)
				w.StatsMemLimitBytes = i64(16 << 30)
				w.StatsDiskDataBytes = i64(100)
				w.StatsDiskDataTotalBytes = i64(100)
			}
		}
	}
	target := map[string]string{"worker-manual": "forge-m-2", "worker-manual-combined": "forge-small", "worker-capacity-blocked": "forge-small", "worker-provisioning": "forge-small", "worker-provisioning-failed": "forge-small", "worker-upgrade-failed": "forge-small", "worker-outcome-outbox": "forge-docker", "worker-holding": "recovery"}[name]
	if target != "" {
		// Scene-local samples keep the demo fleet's state and attention counts intact.
		for i := range fake.Workers {
			w := &fake.Workers[i]
			if w.Name != target {
				continue
			}
			switch name {
			case "worker-manual-combined":
				holds := 1
				w.CustodyDecisionsNeeded = &holds
				w.RetainingUnpublishedWork = true
			case "worker-capacity-blocked":
				w.UpgradeStatus = "capacity_blocked"
				w.UpgradeBlockingKind = strPtrT("scheduler_capacity")
				w.UpgradeBlockingContainer = nil
				w.UpgradeBlockingReason = strPtrT("scheduler capacity: insufficient memory")
				w.UpgradeDetail = w.UpgradeBlockingReason
			case "worker-provisioning", "worker-provisioning-failed":
				w.UpgradeStatus = strings.TrimPrefix(name, "worker-")
				w.UpgradeStatus = strings.ReplaceAll(w.UpgradeStatus, "-", "_")
				w.Version = nil
				w.UpgradeDetail = strPtrT("provisioning: not ready")
			}
			if w.StatsDiskDataBytes != nil {
				w.StatsDiskDataBytes = i64(*w.StatsDiskDataBytes << 30)
				w.StatsDiskDataTotalBytes = i64(100 << 30)
			}
			if target == "forge-docker" {
				w.StatsDiskDindBytes, w.StatsDiskDindTotalBytes = i64(20<<30), i64(50<<30)
			}
			if target != "forge-small" {
				runID := fake.Runs[0].ID
				if len(w.ReportedRuns) > 0 {
					runID = w.ReportedRuns[0].RunID
				} else {
					for _, run := range fake.Runs {
						if run.Status == "failed" {
							runID = run.ID
							break
						}
					}
				}
				w.RunDisk = []apitypes.WorkerRunDiskDTO{{RunID: runID, HomeBytes: 8 << 30, CacheBytes: 2 << 30, Truncated: true, SampledAt: time.Now().Add(-2 * time.Minute)}}
			}
		}
	}
	m := uxModel(fake, "", dark)
	width, height := 120, 34
	if target != "" && !narrowDetail {
		height = 52
	}
	if name == "workers-manual-160" {
		width = 160
	}
	if narrowDetail || name == "workers-list-80" || name == "workers-manual-80" {
		width = 80
	}
	if name == "split-workers-top" {
		height = 60
	}
	m = step(m, tea.WindowSizeMsg{Width: width, Height: height})
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: fake.Runs})
	if name != "floor-fleet" {
		m = key(m, keyViewWorkers)
	}
	if name == "workers-factory" || name == "workers-cordoned" {
		m = key(m, keyAdmin)
	}
	msg := m.fetchWorkersCmd(m.board.admin, m.workers.waitID)()
	m = step(m, msg)
	if strings.HasPrefix(name, "workers-manual-") {
		for i, r := range m.workers.visible(time.Now()) {
			if r.w.Name == "recovery" {
				m.workers.cursor, m.workers.selectedID = i, r.w.ID
			}
		}
	}
	if name == "workers-cordoned" {
		for i, r := range m.workers.visible(time.Now()) {
			if r.w.Name == "b-runner" {
				m.workers.cursor = i
				m.workers.selectedID = r.w.ID
			}
		}
	}
	if target != "" {
		for i, r := range m.workers.visible(time.Now()) {
			if r.w.Name == target {
				m.workers.cursor, m.workers.selectedID = i, r.w.ID
			}
		}
		m = key(m, keyEnter)
	}
	if name == "split-workers-top" {
		m = step(m, reposMsg{repos: []apitypes.RepoDTO{oneRepo()}})
		m = step(m, ciMsg{reqID: m.ci.waitID, runs: sampleCIRuns(time.Now())})
	}
	return m
}

func TestWorkerDetailScenesContentAndBounds(t *testing.T) {
	for _, name := range workerDetailSceneNames {
		for _, dark := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dark=%t", name, dark), func(t *testing.T) {
				m := workersScene(dark, name)
				if m.view != viewWorker || m.workerDetail.workerID == "" {
					t.Fatal("scene did not enter the production worker detail")
				}
				out := stripANSI(m.View().Content)
				last := -1
				for _, section := range []string{"attention", "reported runs", "resources", "configuration"} {
					at := strings.Index(out, section)
					if at <= last {
						t.Fatalf("missing or reordered %s:\n%s", section, out)
					}
					last = at
				}
				requireWorkerText(t, out, "nix", "token", "template", "enter/→ run", "esc/← back")
				switch name {
				case "worker-upgrade-failed":
					requireWorkerText(t, out, "forge-small", "upgrade failed", "seed-nix", "ImagePullBackOff", "last-known, stale", "cpu", "~ ?", "memory", "? / ?", "0.85.0", "target 0.85.1")
				case "worker-outcome-outbox":
					requireWorkerText(t, out, "forge-docker", "outcome pending", "not yet delivered/acknowledged", "outbox", "14", "worker phase running", "gen 1", "data", "41%", "dind", "40%", "largest HOME", "≥8.0 GiB", "sampled 2m ago", "token         auto")
				case "worker-holding":
					requireWorkerText(t, out, "recovery", "unpublished work", "none", "data", "48%", "largest HOME", "≥8.0 GiB", "sampled 2m ago", "token         default")
				}
				assertNoRawControls(t, name, out)
				if len(strings.Split(out, "\n")) > m.height {
					t.Fatal("scene exceeds physical height")
				}
				for _, line := range strings.Split(out, "\n") {
					if visualWidth(line) > m.width {
						t.Fatalf("scene exceeds width: %q", line)
					}
				}
			})
		}
	}
}

// ---- board fixtures -------------------------------------------------------

func boardRuns(now time.Time) []apitypes.RunListItemDTO {
	// Ages use creation time for live rows and finish time for DONE rows. The offsets
	// land on relAge's buckets; fixtures carry both timestamps for terminal rows.
	mk := func(id, kind, status, title, health string, verdict *string, todo int, age time.Duration) apitypes.RunListItemDTO {
		r := apitypes.RunListItemDTO{
			RunDTO: apitypes.RunDTO{ID: id, Kind: kind, Status: status, IssueTitle: title, Health: health,
				CreatedAt: now.Add(-age), UpdatedAt: now.Add(-age)},
			JudgeVerdict: verdict, JudgeTodoCount: todo,
		}
		if runBandOf(r) == bandDone {
			r.FinishedAt = tp(r.UpdatedAt)
		}
		if kind == "chat" {
			r.Title = sp(title)
			r.IssueTitle = ""
		}
		return r
	}
	runs := []apitypes.RunListItemDTO{
		mk("a1b2c3d4-1111-2222-3333-444444444444", "issue", "running", "Add rate-limit headroom to the scheduler poll", "", nil, 0, 4*time.Minute),
		mk("b2c3d4e5-1111-2222-3333-444444444444", "ci_fix", "awaiting_approval", "Fix flaky pipeline on main", "", nil, 0, 2*time.Minute),
		mk("c3d4e5f6-1111-2222-3333-444444444444", "issue", "running", "Refactor the forge sync loop for the GitHub driver", "stalled", nil, 0, 51*time.Minute),
		mk("d4e5f6a7-1111-2222-3333-444444444444", "chat", "running", "Explain the run lifecycle state machine", "", nil, 0, time.Minute),
		mk("c9d0e1f2-1111-2222-3333-444444444444", "issue", "running", "Tighten the retry backoff jitter", "looping", nil, 0, 12*time.Minute),
		mk("e5f6a7b8-1111-2222-3333-444444444444", "issue", "completed", "Wire the OIDC login button into the header", "", sp("ideal"), 0, 3*time.Hour),
		mk("f6a7b8c9-1111-2222-3333-444444444444", "issue", "limit_wait", "Port the judge to per-model usage folding", "", nil, 0, 22*time.Minute),
		mk("a7b8c9d0-1111-2222-3333-444444444444", "issue", "failed", "Migrate per-user secrets into the vault hierarchy", "", sp("issues"), 3, 5*time.Hour),
		mk("b8c9d0e1-1111-2222-3333-444444444444", "ci_fix", "completed", "Repair the changelog assertion gate", "", sp("ok"), 0, 25*time.Hour),
	}
	// PRD #379: milestone-structured runs so the board's MILE column is exercised — one
	// mid-flight (▰▰▱▱) and one that has reported nothing yet (all-empty ▱▱▱, graphical 0/3).
	// The rest stay blank, which is the common case and the alignment worth checking.
	runs[0].Milestones = milestoneList
	runs[0].MilestonesCompleted = []string{"m1", "m2"}
	runs[0].MilestonesInProgress = []string{"m3"}
	runs[6].Milestones = []apitypes.Milestone{{ID: "m1"}, {ID: "m2"}, {ID: "m3"}}
	// PRD #295: WHICH Anthropic credential each run spent, so the board's credential column is
	// exercised offline — meta and personal labels, drawn muted with no dot (the select reason is
	// realistic data but the board deliberately does not surface it). The rest stay blank (pre-#111
	// or unclaimed), the common case and the alignment worth checking.
	runs[0].AnthropicSecretID, runs[0].AnthropicSecretLabel, runs[0].AnthropicSelectReason = sp("sec-meta"), sp("meta"), sp("auto")
	runs[2].AnthropicSecretID, runs[2].AnthropicSecretLabel, runs[2].AnthropicSelectReason = sp("sec-personal"), sp("personal"), sp("pool_stale")
	runs[6].AnthropicSecretID, runs[6].AnthropicSecretLabel, runs[6].AnthropicSelectReason = sp("sec-personal"), sp("personal"), sp("best_of_pool")
	// PRD #519: stamp forge issue ids on the issue-kind runs so the board's clickable #<iid>
	// OSC-8 link is exercised by the generated frames. The ci_fix runs (b2c3d4e5 "Fix flaky
	// pipeline", b8c9d0e1) and the chat run keep a nil id — the no-id case, which draws no #.
	iurl := func(n int64) *string { return sp(fmt.Sprintf("https://github.com/vtmocanu/uzi/issues/%d", n)) }
	runs[0].IssueIID, runs[0].IssueWebURL = ip(452), iurl(452)
	runs[2].IssueIID, runs[2].IssueWebURL = ip(477), iurl(477)
	runs[4].IssueIID, runs[4].IssueWebURL = ip(468), iurl(468)
	runs[5].IssueIID, runs[5].IssueWebURL = ip(419), iurl(419)
	runs[6].IssueIID, runs[6].IssueWebURL = ip(463), iurl(463)
	runs[7].IssueIID, runs[7].IssueWebURL = ip(408), iurl(408)
	// PRD #650 / #1429 M5: attach Usage to a spread of runs so the board's COST column and floor
	// total are exercised with all four states plus the blank cell visible together — $N (a
	// normal rounded metered cost), $1187 (a big metered cost), <$1 (a real sub-dollar metered
	// cost), n/a (stored legacy subscription usage without an estimate), and blank
	// (nil Usage, the common case worth checking for alignment). runs[0]'s cost is kept identical
	// to the detail-running scene, which reuses this same run id.
	runs[0].Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 9.55, InputTokens: 2_400_000, CacheReadTokens: 14_200_000, CacheCreationTokens: 120_000, OutputTokens: 88_400}          // → $10
	runs[2].Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 1187.0, InputTokens: 40_000_000, CacheReadTokens: 900_000_000, CacheCreationTokens: 2_000_000, OutputTokens: 3_200_000} // → $1187
	runs[5].Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 0.32, InputTokens: 8_000, CacheReadTokens: 40_000, CacheCreationTokens: 500, OutputTokens: 900}                         // → <$1
	runs[6].Usage = &apitypes.UsageDTO{CostStatus: "subscription", CostUSD: 0, InputTokens: 120_000, CacheReadTokens: 300_000, CacheCreationTokens: 0, OutputTokens: 5_000}                    // → n/a
	// PRD #2602: the merged milestone/percentage cell — a percent (55% here: 2 of 4 done), a
	// stalled run, a looping run (also stalled), a run waiting on the plan gate, and a parked run.
	pct := 55
	runs[0].Progress = &apitypes.RunProgress{State: "percent", Pct: &pct, MilestoneDone: 2, MilestoneTotal: 4, ActiveMilestoneID: "m3"}
	runs[1].Progress = &apitypes.RunProgress{State: "waiting"}
	runs[2].Progress = &apitypes.RunProgress{State: "stalled"}
	runs[4].Progress = &apitypes.RunProgress{State: "stalled"}
	runs[6].Progress = &apitypes.RunProgress{State: "parked"}
	return runs
}

// milestoneList is a representative frozen milestone list shared by the board's
// milestone-structured run and the detail-running scene, so the two stay coherent (#379).
var milestoneList = []apitypes.Milestone{
	{ID: "m1", Title: "Wire headroom into the poll loop"},
	{ID: "m2", Title: "Clamp the near-cap branch at 10%"},
	{ID: "m3", Title: "Add the regression sweep"},
	{ID: "m4", Title: "Update the scheduler docs"},
}

// boardMeters is a representative set of the viewer's own per-token rate-limit meters,
// mirroring demo.go's SelfMeters: the default "personal" token (ok/warn) and the non-default
// "meta" token (danger/warn) both show, "unlisted" is readable but hidden, "throttled" is
// dropped (status != "ok"). Shared by the ux-lab board frame so the strip is exercised (#519).
func boardMeters() []apitypes.TokenRateLimitDTO {
	return []apitypes.TokenRateLimitDTO{
		{SecretID: "sec-personal", Label: "personal", IsDefault: true, Limits: apitypes.RateLimitDTO{
			Status: "ok", FiveHour: &apitypes.RateLimitWindow{Pct: 35}, SevenDay: &apitypes.RateLimitWindow{Pct: 62}}},
		{SecretID: "sec-meta", Label: "meta", Limits: apitypes.RateLimitDTO{
			Status: "ok", FiveHour: &apitypes.RateLimitWindow{Pct: 88}, SevenDay: &apitypes.RateLimitWindow{Pct: 44}}},
		{SecretID: "sec-unlisted", Label: "unlisted", Limits: apitypes.RateLimitDTO{
			Status: "ok", FiveHour: &apitypes.RateLimitWindow{Pct: 12}, SevenDay: &apitypes.RateLimitWindow{Pct: 20}}},
		{SecretID: "sec-throttled", Label: "throttled", Limits: apitypes.RateLimitDTO{Status: "unavailable"}},
	}
}

// codexMeters is a representative set of the viewer's own per-account Codex rate-limit meters,
// mirroring demo.go's SelfCodexMeters: every account carries the main "codex" bucket (ID
// codexMainBucketID, so no bucket name is drawn) with a 5h primary (limit_window_seconds 18000)
// and, where present, a 7d secondary (604800), PRD #1653. The default "primary" account and the
// listed "team" account both show (ok/warn/danger bands across their windows), "unlisted" is
// readable but hidden, "archive" is stale (shown DIMMED) and listed, a no_reading account never
// appears. No extra named bucket: at the lab's 100 cols it would push the stale "archive" account
// off the board line (TestBoardCodexExtraBucketKeepsName covers that case instead). Shared by the
// ux-lab Codex frames so the Codex meters (PRD #1209 M3) are exercised offline on both the board
// strip and the detail rail.
func codexMeters() []apitypes.CodexAccountRateLimitDTO {
	win := func(pct float64, secs int64) *apitypes.CodexRateLimitWindowDTO {
		return &apitypes.CodexRateLimitWindowDTO{UsedPercent: fPtr(pct), LimitWindowSeconds: i64Ptr(secs)}
	}
	const fiveHour, sevenDay = 18000, 604800
	return []apitypes.CodexAccountRateLimitDTO{
		{AccountID: "cx-primary", Aliases: []string{"primary"}, IsDefault: true, Status: "fresh",
			Buckets: []apitypes.CodexRateLimitBucketDTO{{ID: "codex", Primary: win(41, fiveHour), Secondary: win(63, sevenDay)}}},
		{AccountID: "cx-team", Aliases: []string{"team"}, Status: "fresh",
			Buckets: []apitypes.CodexRateLimitBucketDTO{{ID: "codex", Primary: win(88, fiveHour), Secondary: win(52, sevenDay)}}},
		{AccountID: "cx-unlisted", Aliases: []string{"unlisted"}, Status: "fresh",
			Buckets: []apitypes.CodexRateLimitBucketDTO{{ID: "codex", Primary: win(12, fiveHour)}}},
		{AccountID: "cx-old", Aliases: []string{"archive"}, Status: "stale", Stale: boolPtr(true),
			Buckets: []apitypes.CodexRateLimitBucketDTO{{ID: "codex", Primary: win(70, fiveHour)}}},
		{AccountID: "cx-pending", Aliases: []string{"pending"}, Status: "no_reading"},
	}
}

// codexSidebar is the ux-lab Codex sidebar selection, matching demo.go: the listed "cx-team"
// plus the stale "cx-old" (so the stale-dimmed path renders); the default "cx-primary" always
// shows regardless.
func codexSidebar() []string { return []string{"cx-team", "cx-old"} }

// Issue #2965: recent finishes must look recent despite old creation dates. At 160 columns the
// DONE rows also show their run length (first start to finish) after the age: 1h12m, 4h5m, and
// blank for the legacy row with no finish stamp; the running row's cell stays blank.
func boardDoneAge(dark bool, now time.Time, width int) string {
	runs := []apitypes.RunListItemDTO{
		{RunDTO: apitypes.RunDTO{ID: "active01-1", Kind: "issue", Status: "running",
			IssueTitle: "Active age still uses creation", CreatedAt: now.Add(-48*time.Hour - 30*time.Minute), UpdatedAt: now,
			FirstStartedAt: tp(now.Add(-47 * time.Hour))}},
		{RunDTO: apitypes.RunDTO{ID: "recent01-2", Kind: "issue", Status: "completed",
			IssueTitle: "Older creation, latest finish", CreatedAt: now.Add(-48 * time.Hour),
			UpdatedAt: now, FirstStartedAt: tp(now.Add(-74 * time.Minute)), FinishedAt: tp(now.Add(-2 * time.Minute))}},
		{RunDTO: apitypes.RunDTO{ID: "earlier1-3", Kind: "issue", Status: "failed",
			IssueTitle: "Earlier finish sorts below recent finish", CreatedAt: now.Add(-8 * time.Hour),
			UpdatedAt: now, FirstStartedAt: tp(now.Add(-7*time.Hour - 5*time.Minute)), FinishedAt: tp(now.Add(-3 * time.Hour))}},
		{RunDTO: apitypes.RunDTO{ID: "legacy01-4", Kind: "issue", Status: "cancelled",
			IssueTitle: "Legacy finish falls back to last update", CreatedAt: now.Add(-24 * time.Hour),
			UpdatedAt: now.Add(-5 * time.Hour), FirstStartedAt: tp(now.Add(-23 * time.Hour))}},
	}
	fake := &uzicli.FakeClient{Runs: runs}
	m := uxModel(fake, "", dark)
	m.width = width
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: runs})
	return m.View().Content
}

func boardPopulated(dark bool, now time.Time) string {
	fake := &uzicli.FakeClient{Runs: boardRuns(now)}
	m := uxModel(fake, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: fake.Runs})
	// >1 token so the own board clears the credential gate (PRD #295) and the column renders.
	m = step(m, secretsMsg{count: 2})
	// The viewer's own rate-limit meters + the sidebar selection so the rate-limit strip renders
	// under the wordmark (#519).
	m = step(m, rateLimitsMsg{tokens: boardMeters()})
	m = step(m, settingsMsg{settings: apitypes.UserSettingsDTO{SidebarTokenIds: []string{"sec-meta"}}})
	return m.View().Content
}

func boardCheckStates(dark bool, now time.Time) string {
	var rows []apitypes.RunListItemDTO
	for _, row := range demoRuns(now) {
		word := runStateWord(row)
		if word == "checking" || word == "reworking" || word == "compl blocked" ||
			word == "xchecking" || word == "xchk revise" || word == "xchk blocked" || word == "xchk n/a" {
			rows = append(rows, row)
		}
	}
	m := uxModel(&uzicli.FakeClient{Runs: rows}, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: rows})
	return m.View().Content
}

func detailCheckState(dark bool, now time.Time, id string) string {
	for _, row := range demoRuns(now) {
		if row.ID == id {
			m := uxModel(&uzicli.FakeClient{}, id, dark)
			m = applyDetail(m, row.RunDTO, nil)
			return m.View().Content
		}
	}
	return "missing demo check run"
}

// boardCodex is boardPopulated PLUS the viewer's own Codex meters and Codex sidebar selection, so
// the board's adaptive header meters render (PRD 1519 M4): boardMeterLayout combines the Claude and
// Codex meters onto one line when they fit m.width, else falls the Codex meters back to a second
// line under the Claude strip. At the lab's 100 cols with this configuration (2 Claude + 3 Codex
// accounts) they take the two-line fallback. The single settings message carries BOTH sidebar
// selections (Claude + Codex) so both provider sections show.
func boardCodex(dark bool, now time.Time) string {
	fake := &uzicli.FakeClient{Runs: boardRuns(now)}
	m := uxModel(fake, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: fake.Runs})
	m = step(m, secretsMsg{count: 2})
	m = step(m, rateLimitsMsg{tokens: boardMeters()})
	m = step(m, codexRateLimitsMsg{accounts: codexMeters()})
	m = step(m, settingsMsg{settings: apitypes.UserSettingsDTO{
		SidebarTokenIds:        []string{"sec-meta"},
		SidebarCodexAccountIds: codexSidebar(),
	}})
	return m.View().Content
}

func boardEmpty(dark bool) string {
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: nil})
	return m.View().Content
}

func boardAdmin(dark bool) string {
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, "", dark)
	now := time.Now()
	m = key(m, keyAdmin)
	// The admin factory board ALWAYS shows the credential column (PRD #295), naming which account
	// each user's run billed — meta / personal labels, drawn muted with no dot.
	m = step(m, boardRunsMsg{reqID: m.board.waitID, admin: true, runs: []apitypes.RunListItemDTO{
		{RunDTO: apitypes.RunDTO{ID: "a1b2c3d4-1111", Kind: "issue", Status: "running", IssueTitle: "Add rate-limit headroom to the scheduler poll", CreatedAt: now.Add(-4 * time.Minute), AnthropicSecretID: sp("sec-meta"), AnthropicSecretLabel: sp("meta"), AnthropicSelectReason: sp("auto")}, OwnerEmail: sp("dana@example.com")},
		{RunDTO: apitypes.RunDTO{ID: "c3d4e5f6-1111", Kind: "issue", Status: "claimed", IssueTitle: "Refactor the forge sync loop", Health: "stalled", CreatedAt: now.Add(-51 * time.Minute), AnthropicSecretID: sp("sec-personal"), AnthropicSecretLabel: sp("personal"), AnthropicSelectReason: sp("pool_stale")}, OwnerEmail: sp("priya@example.com")},
		{RunDTO: apitypes.RunDTO{ID: "b2c3d4e5-1111", Kind: "ci_fix", Status: "awaiting_approval", IssueTitle: "Fix flaky pipeline on main", CreatedAt: now.Add(-2 * time.Minute), AnthropicSecretID: sp("sec-meta"), AnthropicSecretLabel: sp("meta"), AnthropicSelectReason: sp("auto")}, OwnerEmail: sp("sam@example.com")},
	}})
	return m.View().Content
}

func boardFilter(dark bool, now time.Time) string {
	fake := &uzicli.FakeClient{Runs: boardRuns(now)}
	m := uxModel(fake, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: fake.Runs})
	m = key(m, keyFilter)
	for _, k := range []string{"f", "i", "x"} {
		m = key(m, k)
	}
	return m.View().Content
}

// boardPlanning renders a board carrying a planning run (running + IsPlanning) beside a
// plain running run and a stalled run, so the indigo "planning" chip and its hollow spine
// glyph can be compared against running's green/filled dot offline.
func boardPlanning(dark bool, now time.Time) string {
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: []apitypes.RunListItemDTO{
		{RunDTO: apitypes.RunDTO{ID: "d0e1f2a3-1111-2222-3333-444444444444", Kind: "issue", Status: "running", IsPlanning: true, IssueTitle: "Draft the plan for webhook delivery retries", CreatedAt: now.Add(-90 * time.Second)}},
		{RunDTO: apitypes.RunDTO{ID: "a1b2c3d4-1111-2222-3333-444444444444", Kind: "issue", Status: "running", IssueTitle: "Add rate-limit headroom to the scheduler poll", CreatedAt: now.Add(-4 * time.Minute)}},
		{RunDTO: apitypes.RunDTO{ID: "c3d4e5f6-1111-2222-3333-444444444444", Kind: "issue", Status: "running", Health: "stalled", IssueTitle: "Refactor the forge sync loop for the GitHub driver", CreatedAt: now.Add(-51 * time.Minute)}},
	}})
	return m.View().Content
}

// boardRevising renders a board carrying a mid-"revise" replan run (issue #750: status stays
// awaiting_approval but IsRevising is true) beside a genuine plan-gate run. The revising run
// drops to ON THE FLOOR and is excluded from the ⚑ summary count, so the frame shows the fixed
// treatment — the cluster reads ⚑ 1 with two awaiting_approval runs on the board.
func boardRevising(dark bool, now time.Time) string {
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: []apitypes.RunListItemDTO{
		{RunDTO: apitypes.RunDTO{ID: "b2c3d4e5-1111-2222-3333-444444444444", Kind: "ci_fix", Status: "awaiting_approval", IssueTitle: "Fix flaky pipeline on main", CreatedAt: now.Add(-2 * time.Minute)}},
		{RunDTO: apitypes.RunDTO{ID: "d0e1f2a3-1111-2222-3333-444444444444", Kind: "issue", Status: "awaiting_approval", IssueTitle: "Re-plan webhook delivery retries after steer", CreatedAt: now.Add(-90 * time.Second), IsRevising: true}},
		{RunDTO: apitypes.RunDTO{ID: "a1b2c3d4-1111-2222-3333-444444444444", Kind: "issue", Status: "running", IssueTitle: "Add rate-limit headroom to the scheduler poll", CreatedAt: now.Add(-4 * time.Minute)}},
	}})
	return m.View().Content
}

// boardMilestones renders an own board whose MILE micro-bar column is on show (#379): a
// run mid-flight (▰▰▱▱, 2 of 4 reported) beside one that has reported nothing yet, which
// draws an all-empty ▱▱▱ bar — the graphical 0/N, never –/N text. No credential labels, so
// the MILE column clears the width gate at the lab's 100 cols instead of being dropped.
func boardMilestones(dark bool, now time.Time) string {
	pct55 := 55
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, "", dark)
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: []apitypes.RunListItemDTO{
		{RunDTO: apitypes.RunDTO{ID: "a1b2c3d4-1111", Kind: "issue", Status: "running", IssueTitle: "Add rate-limit headroom to the scheduler poll", CreatedAt: now.Add(-4 * time.Minute), Milestones: milestoneList, MilestonesCompleted: []string{"m1", "m2"}, MilestonesInProgress: []string{"m3", "m4"}, Progress: &apitypes.RunProgress{State: "percent", Pct: &pct55}}}, // two in flight (#1176)
		{RunDTO: apitypes.RunDTO{ID: "d4e5f6a7-1111", Kind: "issue", Status: "running", IssueTitle: "Port the judge to per-model usage folding", CreatedAt: now.Add(-1 * time.Minute), Milestones: []apitypes.Milestone{{ID: "m1"}, {ID: "m2"}, {ID: "m3"}}}},                                                                                                                 // nil completed ⇒ never reported
		{RunDTO: apitypes.RunDTO{ID: "c9d0e1f2-1111", Kind: "issue", Status: "running", IssueTitle: "Tighten the retry backoff jitter", CreatedAt: now.Add(-12 * time.Minute)}},                                                                                                                                                                                               // no frozen list ⇒ no bar
	}})
	return m.View().Content
}

// boardProgress renders the merged milestone/percentage cell at 116 columns.
// Status words carry ordinary state flags; waiting under stalled health is an exception.
func boardProgress(dark bool, now time.Time) string {
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, "", dark)
	m = step(m, tea.WindowSizeMsg{Width: 116, Height: frameHeight})
	pct := 55
	mk := func(id, status, title string, age time.Duration, p *apitypes.RunProgress) apitypes.RunListItemDTO {
		return apitypes.RunListItemDTO{RunDTO: apitypes.RunDTO{ID: id, Kind: "issue", Status: status, IssueTitle: title, CreatedAt: now.Add(-age),
			Milestones: milestoneList, MilestonesCompleted: []string{"m1", "m2"}, Progress: p}}
	}
	stalled := mk("c3d4e5f6-1111", "running", "Refactor the forge sync loop for the GitHub driver", 51*time.Minute, &apitypes.RunProgress{State: "stalled"})
	stalled.Health = "stalled"
	waiting := mk("f6a7b8c9-1111", "awaiting_approval", "Approve the retry plan while stalled", 15*time.Minute, &apitypes.RunProgress{State: "waiting"})
	waiting.Health = "stalled"
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: []apitypes.RunListItemDTO{
		mk("a1b2c3d4-1111", "running", "Add rate-limit headroom to the scheduler poll", 4*time.Minute, &apitypes.RunProgress{State: "percent", Pct: &pct, MilestoneDone: 2, MilestoneTotal: 4}),
		mk("b2c3d4e5-1111", "awaiting_input", "Pick the retry policy for webhook delivery", 9*time.Minute, &apitypes.RunProgress{State: "waiting"}),
		stalled,
		waiting,
		mk("d4e5f6a7-1111", "limit_wait", "Port the judge to per-model usage folding", 22*time.Minute, &apitypes.RunProgress{State: "parked"}),
		mk("e5f6a7b8-1111", "queued", "Tighten the retry backoff jitter", time.Minute, &apitypes.RunProgress{State: "queued"}),
	}})
	return m.View().Content
}

// ---- detail fixtures ------------------------------------------------------

const detailRunID = "a1b2c3d4-1111-2222-3333-444444444444"

// laneMsgs is a representative multi-lane transcript: the lead orchestrating, plus two
// live subagents with task labels.
func laneMsgs(now time.Time) []apitypes.MessageDTO {
	return []apitypes.MessageDTO{
		msgDTO(1, "text", "lead", "", "", "Planning the change. I'll split this into a scheduler tweak and a test, then dispatch a coder and a tester.", now.Add(-4*time.Minute)),
		msgDTO(2, "tool_use", "coder", "toolu_01aaaaaa3v6ptu", "scheduler headroom", "`Edit`", now.Add(-90*time.Second)),
		msgDTO(3, "text", "coder", "toolu_01aaaaaa3v6ptu", "scheduler headroom", "Adjusted `pollInterval` to back off when the usage window is within 10% of the cap. Running the unit tests now.", now.Add(-40*time.Second)),
		msgDTO(4, "tool_use", "tester", "toolu_01bbbbbb2k9xqf", "regression sweep", "`Bash`", now.Add(-8*time.Second)),
		// A lead text frame carrying a cool/quiet context reading (pct 62, below the 70 molten
		// cutoff) so it renders un-accented (faint) — matching the issue's mock, which shows 62%.
		// This exercises the crew rail's inline context-window meter (#565) in the regenerated scenes.
		// Production rides the reading on the lead's ordinary text frames ({text, usage, context}),
		// never on a standalone "usage"-kind frame, which the transcript would draw as raw JSON.
		// Placed LAST so the fixture's slice order is ascending seq (1,2,3,4,5); addFrame appends in
		// slice order without sorting, matching production's always-ascending seq.
		leadTextCtxMsg(5, "Both subagents are on it. I'll review the diff once the regression sweep is green.", 124000, 200000, 62, now.Add(-30*time.Second)),
	}
}

// leadTextCtxMsg is a lead text frame that also carries a usage object and a top-level
// "context" reading, the production shape the crew rail's context meter reads (#565).
func leadTextCtxMsg(seq int32, text string, used, window, pct float64, at time.Time) apitypes.MessageDTO {
	agent := "lead"
	payload := fmt.Sprintf(`{"text":%s,"usage":{"input_tokens":1},"context":{"used":%v,"window":%v,"pct":%v}}`, quoteJSON(text), used, window, pct)
	return apitypes.MessageDTO{Seq: seq, Kind: "text", CreatedAt: at, Agent: &agent, Payload: json.RawMessage(payload)}
}

// detailAccountingBackfill drives retained lead/child accounting through the real
// model while history is loading. Only the lead and implementation lanes should appear.
func detailAccountingBackfill(dark bool, now time.Time) tuiModel {
	m := uxModel(&uzicli.FakeClient{}, detailRunID, dark)
	msgs := []apitypes.MessageDTO{
		msgDTO(10, "text", "lead", "", "", "Reviewing the implementation.", now.Add(-time.Minute)),
		msgDTO(11, "text", "coder", "implementation", "implementation", "Running focused tests.", now.Add(-10*time.Second)),
		accountingMsg(12, "lead", "", now),
		accountingMsg(13, "coder", "accounting-only-child", now),
	}
	return applyDetail(m, apitypes.RunDTO{ID: detailRunID, Status: "running", Health: "ok", IssueTitle: "Codex accounting stays behind the transcript"}, msgs)
}

func detailBase(dark bool, run apitypes.RunDTO, now time.Time, allow bool) tuiModel {
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, detailRunID, dark)
	m = applyDetail(m, run, laneMsgs(now))
	// The viewer's own rate-limit meters + sidebar selection so the crew rail's stacked
	// account block renders under the milestones (#530). Reuses the board fixture's meters
	// (boardMeters) and the same sidebar selection, so the detail rail and the board strip
	// show the SAME accounts — the two surfaces share selectedRateMeters.
	m = step(m, rateLimitsMsg{tokens: boardMeters()})
	m = step(m, settingsMsg{settings: apitypes.UserSettingsDTO{SidebarTokenIds: []string{"sec-meta"}}})
	if allow {
		m = step(m, runInputsMsg{runID: detailRunID, err: nil})
	}
	return m
}

func withLiveStream(m tuiModel) tuiModel {
	return step(m, streamReadyMsg{gen: m.detail.gen, runID: detailRunID, stream: uzicli.NewRunStream(context.Background(), nil)})
}

// detailLongPlan shows a retained plan through the shipped transcript and navigation.
func detailLongPlan(dark bool, now time.Time, status string, bottom bool) tuiModel {
	plan := "# Implementation plan\n\nPreserve the approved approach throughout the run.\n\n"
	for i := 1; i <= 12; i++ {
		plan += fmt.Sprintf("## Step %d\n\n- Implement the scoped change.\n- Verify the public behavior.\n\n", i)
	}
	plan += "## Final acceptance\n\nThe complete plan remains readable through this final line."
	m := uxModel(&uzicli.FakeClient{}, detailRunID, dark)
	m = applyDetail(m, apitypes.RunDTO{
		ID: detailRunID, Kind: "issue", Status: status, Health: "ok",
		IssueTitle: "Keep the full plan readable in the run transcript",
		StartedAt:  tp(now.Add(-4 * time.Minute)),
	}, []apitypes.MessageDTO{leadMsg(1, "plan", `{"plan_md":`+quoteJSON(plan)+`}`, now)})
	if status == "running" {
		m = withLiveStream(m)
	}
	m = key(m, keyRight)
	// Both navigation passes are bounded by 200 presses, beyond this fixture's length.
	for range 200 {
		m = key(m, keyUp)
	}
	if bottom {
		for range 200 {
			m = key(m, keyDown)
		}
	}
	return m
}

func detailRunning(dark bool, now time.Time) string {
	return detailRunningSceneH(dark, now, nil, 0)
}

// detailRunningWithNoteH is detailRunning (light theme) with the PROGRESS block's Now note drawn, at a
// chosen terminal height (width stays 100); an empty text draws no note.
func detailRunningWithNoteH(now time.Time, text string, at time.Time, height int) string {
	var note *apitypes.ProgressNote
	if text != "" {
		note = &apitypes.ProgressNote{Text: text, At: at}
	}
	return detailRunningSceneH(false, now, note, height)
}

func detailRunningSceneH(dark bool, now time.Time, note *apitypes.ProgressNote, height int) string {
	// A milestone-structured run so the crew rail's milestone block renders (#379), coherent
	// with the board's M2/4 for the same run id.
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		// PRD #519: an issue id + url so the detail header renders the clickable #<iid> beside
		// the crumb, coherent with the board's #452 for this same run id.
		IssueIID:            ip(452),
		IssueWebURL:         sp("https://github.com/vtmocanu/uzi/issues/452"),
		StartedAt:           tp(now.Add(-4 * time.Minute)), // header elapsed WORK time (`● running · 4m`)
		Milestones:          milestoneList,
		MilestonesCompleted: []string{"m1", "m2"}, MilestonesInProgress: []string{"m3", "m4"}, // two in flight (#1176)
		// PRD #2602: the crew rail's PROGRESS block (TUI mock 2).
		Progress: &apitypes.RunProgress{State: "percent", Pct: ip32(70), MilestoneDone: 2, MilestoneTotal: 4,
			ActiveMilestoneID: "m3", Phase: "implement", NowNote: note}}
	// The credential label rides the right of the header's first line, before the transport tag
	// (PRD #295), coherent with the board's meta label for this same run id.
	run.AnthropicSecretID, run.AnthropicSecretLabel = sp("sec-meta"), sp("meta")
	// PRD #650: usage so the header's cost tag and the crew-rail SPEND block render, coherent with
	// the board's runs[0] for this same run id (identical cost value).
	run.Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 9.55, InputTokens: 2_400_000, CacheReadTokens: 14_200_000, CacheCreationTokens: 120_000, OutputTokens: 88_400}
	m := detailBase(dark, run, now, true)
	if height > 0 {
		m.height = height
	}
	m = withLiveStream(m)
	return m.View().Content
}

// detailBlockedBy is a run waiting on a question that mentions another live run: the PROGRESS
// block draws the waits-on-you flag and the may-be-blocked-by hint (TUI mock 3).
func detailBlockedBy(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "awaiting_input", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll", StatusSince: tp(now.Add(-12 * time.Minute)),
		Milestones: milestoneList, MilestonesCompleted: []string{"m1"},
		Progress: &apitypes.RunProgress{State: "waiting", MilestoneDone: 1, MilestoneTotal: 4,
			MaybeBlockedByRunID: sp("fca7a801-3b1c-4d52-9e0a-6c1f2d7e8a90")}}
	m := detailBase(dark, run, now, true)
	return m.View().Content
}

// detailCodex is detailRunning's run (a milestone-structured run with SPEND and the run's own
// `meta` Claude account) PLUS the viewer's own Codex meters and Codex sidebar selection, so the
// crew rail draws its CODEX block under the Claude ACCOUNTS block (PRD #1209 M3). It uses the
// compact laneMsgs roster so the rail stays expanded at 100x34 and every block — MILESTONES,
// SPEND, ACCOUNTS, CODEX — is on show; the stale "archive" account renders dimmed. A single
// settings message carries BOTH sidebar selections so the Claude and Codex accounts show together.
func detailCodex(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle:          "Add rate-limit headroom to the scheduler poll",
		IssueIID:            ip(452),
		IssueWebURL:         sp("https://github.com/vtmocanu/uzi/issues/452"),
		StartedAt:           tp(now.Add(-4 * time.Minute)),
		Milestones:          milestoneList,
		MilestonesCompleted: []string{"m1", "m2"}, MilestonesInProgress: []string{"m3", "m4"}}
	run.AnthropicSecretID, run.AnthropicSecretLabel = sp("sec-meta"), sp("meta")
	run.Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 9.55, InputTokens: 2_400_000, CacheReadTokens: 14_200_000, CacheCreationTokens: 120_000, OutputTokens: 88_400}
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, detailRunID, dark)
	m = applyDetail(m, run, laneMsgs(now))
	m = step(m, rateLimitsMsg{tokens: boardMeters()})
	m = step(m, codexRateLimitsMsg{accounts: codexMeters()})
	m = step(m, settingsMsg{settings: apitypes.UserSettingsDTO{
		SidebarTokenIds:        []string{"sec-meta"},
		SidebarCodexAccountIds: codexSidebar(),
	}})
	m = step(m, runInputsMsg{runID: detailRunID, err: nil})
	m = withLiveStream(m)
	return m.View().Content
}

// detailMilestonesAttributed renders the crew rail with PRD #1224 per-milestone agent attribution:
// m3 and m4 are both in progress and BOTH declare the subagent working them, so each in-progress
// milestone carries its own DECLARED role + label now-line (railMilestoneAgentLines) rather than
// the single first-in-progress line. The live activity is the tester's regression-sweep frame
// (laneMsgs' latest tool_use), so m3 (tester) is the D3 unique-matching lane and additionally shows
// the live age; m4 (coder) shows its declared role + label only. Coherent with detailRunning's run
// (same id, milestone list and completed/in-progress sets) so the two scenes read as one run.
func detailMilestonesAttributed(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle:           "Add rate-limit headroom to the scheduler poll",
		IssueIID:             ip(452),
		IssueWebURL:          sp("https://github.com/vtmocanu/uzi/issues/452"),
		StartedAt:            tp(now.Add(-4 * time.Minute)),
		Milestones:           milestoneList,
		MilestonesCompleted:  []string{"m1", "m2"},
		MilestonesInProgress: []string{"m3", "m4"},
		MilestonesAgents: []apitypes.MilestoneAgent{
			{ID: "m3", Agent: "tester", AgentLabel: "regression sweep"},
			{ID: "m4", Agent: "coder", AgentLabel: "scheduler docs"},
		}}
	run.AnthropicSecretID, run.AnthropicSecretLabel = sp("sec-meta"), sp("meta")
	run.Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 9.55, InputTokens: 2_400_000, CacheReadTokens: 14_200_000, CacheCreationTokens: 120_000, OutputTokens: 88_400}
	m := detailBase(dark, run, now, true)
	m = withLiveStream(m)
	return m.View().Content
}

// crewAutofoldMsgs is a WIDE multi-lane transcript — a lead orchestrating a large crew of
// subagents, mirroring the reference instance's 15+-lane run — so the expanded roster plus the
// MILESTONES, SPEND and ACCOUNTS blocks cannot fit the 100x34 rail. Kept local to the
// detail-crew-autofold scene (NOT in the shared laneMsgs), so the other detail scenes keep their
// compact roster and stay expanded. Repeated roles (researcher x3, coder x2) exercise the ·N
// ordinal suffix (laneSuffixes) the reference run shows.
func crewAutofoldMsgs(now time.Time) []apitypes.MessageDTO {
	return []apitypes.MessageDTO{
		msgDTO(1, "text", "lead", "", "", "Planning the change across the scheduler, the tests, the web surface and the docs; dispatching the crew now.", now.Add(-6*time.Minute)),
		msgDTO(2, "tool_use", "researcher", "toolu_res01aaaa", "Research scheduler poll", "`Grep`", now.Add(-5*time.Minute)),
		msgDTO(3, "tool_use", "researcher", "toolu_res02bbbb", "Research usage folding", "`Read`", now.Add(-5*time.Minute)),
		msgDTO(4, "tool_use", "researcher", "toolu_res03cccc", "Research web + CLI surface", "`Read`", now.Add(-4*time.Minute)),
		msgDTO(5, "tool_use", "coder", "toolu_cod01dddd", "Implement scheduler backoff", "`Edit`", now.Add(-3*time.Minute)),
		msgDTO(6, "tool_use", "coder", "toolu_cod02eeee", "Write the near-cap test", "`Write`", now.Add(-3*time.Minute)),
		msgDTO(7, "tool_use", "tester", "toolu_tes01ffff", "Regression sweep", "`Bash`", now.Add(-2*time.Minute)),
		msgDTO(8, "tool_use", "reviewer", "toolu_rev01gggg", "Review the backoff diff", "`Read`", now.Add(-90*time.Second)),
		msgDTO(9, "tool_use", "auditor", "toolu_aud01hhhh", "Audit the trust boundary", "`Grep`", now.Add(-80*time.Second)),
		msgDTO(10, "tool_use", "documenter", "toolu_doc01iiii", "Update the scheduler docs", "`Edit`", now.Add(-30*time.Second)),
		// A lead text frame carrying a context reading so the crew rail's inline context-window meter (#565) shows on the
		// lead lane, matching detail-running. Placed last: addFrame appends in ascending seq.
		leadTextCtxMsg(11, "Crew dispatched; waiting on the regression sweep.", 124000, 200000, 62, now.Add(-20*time.Second)),
	}
}

// detailCrewAutofold is detail-running's run (a milestone-structured run with SPEND and the run's
// own `meta` account) but with the WIDE crew of crewAutofoldMsgs, so at 100x34 the expanded roster
// would push MILESTONES / SPEND / ACCOUNTS off the height-clamped, non-scrolling rail and
// railAutoFolded folds the crew by itself (PRD #1257): the count caret (`N ▸`) + the selected lane,
// with all three protected blocks in view. No `c` key is pressed — the fold is the auto decision.
func detailCrewAutofold(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle:          "Add rate-limit headroom to the scheduler poll",
		IssueIID:            ip(452),
		IssueWebURL:         sp("https://github.com/vtmocanu/uzi/issues/452"),
		StartedAt:           tp(now.Add(-6 * time.Minute)),
		Milestones:          milestoneList,
		MilestonesCompleted: []string{"m1", "m2"}, MilestonesInProgress: []string{"m3", "m4"}}
	run.AnthropicSecretID, run.AnthropicSecretLabel = sp("sec-meta"), sp("meta")
	run.Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 9.55, InputTokens: 2_400_000, CacheReadTokens: 14_200_000, CacheCreationTokens: 120_000, OutputTokens: 88_400}
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, detailRunID, dark)
	m = applyDetail(m, run, crewAutofoldMsgs(now))
	// The viewer's own rate-limit meters + the sec-meta sidebar selection, exactly as detailBase
	// wires them, so the crew rail's ACCOUNTS block renders the run's own `meta` entry.
	m = step(m, rateLimitsMsg{tokens: boardMeters()})
	m = step(m, settingsMsg{settings: apitypes.UserSettingsDTO{SidebarTokenIds: []string{"sec-meta"}}})
	m = step(m, runInputsMsg{runID: detailRunID, err: nil})
	m = withLiveStream(m)
	return m.View().Content
}

// detailPlanning mirrors detailRunning but with IsPlanning set, so the detail header
// renders the indigo "planning" chip rather than the running one.
func detailPlanning(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", IsPlanning: true, Health: "ok",
		IssueTitle: "Draft the plan for webhook delivery retries"}
	m := detailBase(dark, run, now, true)
	m = withLiveStream(m)
	return m.View().Content
}

func detailFocusTranscript(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		StartedAt:  tp(now.Add(-4 * time.Minute))} // header elapsed WORK time (`● running · 4m`)
	m := detailBase(dark, run, now, true)
	m = withLiveStream(m)
	m = key(m, "l") // focus the transcript pane
	return m.View().Content
}

func detailPaused(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		StartedAt:  tp(now.Add(-4 * time.Minute))} // header elapsed WORK time (`● running · 4m`)
	lines := []string{
		"Planning the change: a scheduler backoff plus a near-cap test.",
		"Dispatched a coder and a tester; watching for the first diff.",
		"Coder reports the backoff is in. Reviewing the near-cap branch.",
		"Asked the tester to add a boundary case before I sign off.",
		"Tester is green on the near-cap case. Reading the full diff.",
		"The constant should be shared with the poller; sending it back.",
		"Coder extracted the shared constant. Re-running the sweep.",
		"Sweep green. Preparing the MR against a feature branch.",
	}
	var msgs []apitypes.MessageDTO
	for i, ln := range lines {
		msgs = append(msgs, msgDTO(int32(i+1), "text", "lead", "", "", ln, now.Add(-time.Duration(len(lines)-i)*time.Minute)))
	}
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, detailRunID, dark)
	m.height = 22 // smaller viewport so the transcript overflows and can be scrolled back
	m = applyDetail(m, run, msgs)
	m = step(m, runInputsMsg{runID: detailRunID, err: nil})
	m = withLiveStream(m)
	m = key(m, "l") // focus the transcript
	for i := 0; i < 4; i++ {
		m = key(m, "k") // scroll up → detach follow → PAUSED ↓4 new
	}
	return m.View().Content
}

// detailMemoryHold uses the shared memoryHeldRun fixture through the shipped model.
// Neither scene asserts current source/archive availability or latest edits.
func detailMemoryHold(dark bool, now time.Time, knownAllowance bool) string {
	run := memoryHeldRun()
	run.ID = detailRunID
	run.IssueTitle = "Add rate-limit headroom to the scheduler poll"
	run.StartedAt = tp(now.Add(-4 * time.Minute))
	run.WorkerRecovery = nil
	run.RecoveryRetryNotBefore = nil
	run.RequeueCount = 0
	run.CheckpointContainsLatest = nil
	if !knownAllowance {
		run.MemoryHold = nil
	}
	msgs := []apitypes.MessageDTO{
		msgDTO(1, "text", "lead", "", "", "Reviewing the scheduler backoff and its boundary case.", now.Add(-2*time.Minute)),
	}
	m := uxModel(&uzicli.FakeClient{}, detailRunID, dark)
	m = applyDetail(m, run, msgs)
	m = step(m, runInputsMsg{runID: detailRunID, err: nil})
	return m.View().Content
}

func detailStalled(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "stalled",
		IssueTitle: "Refactor the forge sync loop for the GitHub driver",
		StartedAt:  tp(now.Add(-51 * time.Minute))} // header elapsed WORK time (`▲ stalled · 51m`)
	m := detailBase(dark, run, now, true)
	m = withLiveStream(m)
	return m.View().Content
}

func detailAwaitingApproval(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "awaiting_approval", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		StartedAt:  tp(now.Add(-2 * time.Minute))} // header elapsed WORK time beside the ⚑ token
	msgs := []apitypes.MessageDTO{
		msgDTO(1, "text", "lead", "", "", "## Plan\n\n1. Back off `pollInterval` when the usage window is within 10% of the cap.\n2. Add a unit test for the near-cap case.\n3. Open an MR against a feature branch.\n\nReady for approval.", now.Add(-2*time.Minute)),
	}
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, detailRunID, dark)
	m = applyDetail(m, run, msgs)
	m = step(m, runInputsMsg{runID: detailRunID, err: nil})
	m = withLiveStream(m)
	return m.View().Content
}

// These are real question payloads: the pinned card and transcript share the
// production decoder, including the full option descriptions and overflow.
const uxHistoryCapQuestion = `{
	"header": "History cap",
	"question": "Security review found that full Git integrity checking can decompress unbounded objects. May the replacement verifier retain and fail a run when decoded prerequisite history exceeds 1 GiB, even if its thin archive is under 64 MiB?",
	"options": [
		{"label": "Allow 1 GiB cap", "description": "Adds a bounded verification limit; over-limit work and custody remain retained."},
		{"label": "Preserve existing size policy", "description": "Do not add a decoded-history cap that narrows the approved thin-capture success rule."}
	]
}`

const uxGitBoundaryQuestion = `{
	"header": "Git boundary",
	"question": "May the replacement verifier use a cgroup limit for Git integrity checking, or should it preserve the existing resource boundary?",
	"options": [
		{"label": "Stronger resource boundary", "description": "Use a cgroup limit to bound Git integrity checking."},
		{"label": "Preserve existing boundary", "description": "Keep the existing resource boundary for Git integrity checking."}
	]
}`

func detailAwaitingInput(dark bool, now time.Time) string {
	return detailInputScene(dark, now, "").View().Content
}

// detailInputScene keeps the populated crew/accounts beside the transcript.
// The short scenes resize through Update; collapse uses the actual z key path.
// An answer scene replays an answer DTO without executing an answering command.
func detailInputScene(dark bool, now time.Time, scene string) tuiModel {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "awaiting_input", Health: "ok",
		IssueTitle:          "Bound Git integrity verification",
		StartedAt:           tp(now.Add(-4 * time.Minute)),
		Milestones:          milestoneList,
		MilestonesCompleted: []string{"m1", "m2"}, MilestonesInProgress: []string{"m3"},
		Usage: &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 9.55, InputTokens: 2_400_000, OutputTokens: 88_400}}
	if scene == "answer" {
		run.Status = "running"
	}
	m := detailBase(dark, run, now, true)
	if strings.HasPrefix(scene, "24row") {
		m = step(m, tea.WindowSizeMsg{Width: frameWidth, Height: 24})
	}
	questions := uxHistoryCapQuestion
	if scene != "single" {
		questions += "," + uxGitBoundaryQuestion
	}
	msgs := []apitypes.MessageDTO{
		{Seq: 6, Kind: "question", Agent: sp("lead"), CreatedAt: now.Add(-time.Minute),
			Payload: json.RawMessage(`{"question_id":"git-verification","questions":[` + questions + `]}`)},
	}
	if scene == "answer" {
		msgs = append(msgs, apitypes.MessageDTO{
			Seq: 7, Kind: "answer", CreatedAt: now.Add(-30 * time.Second),
			Payload: json.RawMessage(`{"question_id":"git-verification","answers":["Allow 1 GiB cap","Stronger resource boundary"]}`),
		})
	}
	m = step(m, detailPageMsg{runID: detailRunID, gen: m.detail.gen, kind: pageCatchup, msgs: msgs})
	m = withLiveStream(m)
	if strings.HasSuffix(scene, "collapsed") {
		m = key(m, "z")
	}
	return m
}

func detailLimitWait(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "limit_wait", Health: "ok",
		IssueTitle:    "Port the judge to per-model usage folding",
		StartedAt:     tp(now.Add(-22 * time.Minute)), // header elapsed WORK time beside the ~ token
		RateLimitType: sp("five_hour"), RetryNotBefore: tp(now.Add(42 * time.Minute)), LimitWaitCount: 2}
	m := detailBase(dark, run, now, true)
	m = withLiveStream(m)
	return m.View().Content
}

func detailDegraded(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		StartedAt:  tp(now.Add(-4 * time.Minute))} // header elapsed WORK time (`● running · 4m`)
	m := detailBase(dark, run, now, true)
	m = step(m, streamReadyMsg{gen: m.detail.gen, runID: detailRunID, err: uzicli.Exitf(uzicli.ExitUnreachable, "dial tcp: connection refused")})
	return m.View().Content
}

func detailSteerTyping(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		StartedAt:  tp(now.Add(-4 * time.Minute))} // header elapsed WORK time (`● running · 4m`)
	m := detailBase(dark, run, now, true)
	m = withLiveStream(m)
	m = key(m, "f")
	for _, r := range "add a test for the near-cap boundary" {
		if r == ' ' {
			m = key(m, keySpaceName)
			continue
		}
		m = key(m, string(r))
	}
	return m.View().Content
}

func detailSteerConfirm(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		StartedAt:  tp(now.Add(-4 * time.Minute))} // header elapsed WORK time (`● running · 4m`)
	m := detailBase(dark, run, now, true)
	m = withLiveStream(m)
	m = key(m, "x")
	return m.View().Content
}

func detailSteerQueue(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll",
		StartedAt:  tp(now.Add(-4 * time.Minute))} // header elapsed WORK time (`● running · 4m`)
	m := detailBase(dark, run, now, false)
	m = step(m, runInputsMsg{runID: detailRunID, err: nil, inputs: []apitypes.SteerInputDTO{
		{ID: 1, Body: sp("prefer table-driven tests here"), CreatedAt: now.Add(-3 * time.Minute), ConsumedAt: tp(now.Add(-2 * time.Minute)), AppliedAt: tp(now.Add(-2 * time.Minute)), IncludedAt: tp(now.Add(-100 * time.Second)), InclusionReported: true},
		{ID: 2, Body: sp("also cover the seven-day window"), CreatedAt: now.Add(-30 * time.Second)},
	}})
	m = withLiveStream(m)
	return m.View().Content
}

// ---- review fixtures ------------------------------------------------------

func reviewOverlay(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "completed", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll"}
	review := &apitypes.ReviewDTO{
		ID: "rev-1", TargetRunID: detailRunID, Verdict: "issues",
		SummaryMd: "The change is sound and well-tested, but the near-cap backoff constant is duplicated between the scheduler and the poller, and one new export is never used outside its test.",
		Recommendations: []apitypes.RecommendationDTO{
			{ID: "9f2a1b3c", Category: "improve_uzi", Target: "api/internal/poller/scheduler.go", Confidence: "high", RationaleMd: "`nearCapRatio` is defined here and again in `poller.go`. Extract one constant so the two cannot drift."},
			{ID: "7c4d2e1a", Category: "adjust_template", Target: "coder", Confidence: "medium", RationaleMd: "The coder added an exported helper used only by its own test. Prefer an unexported one."},
			{ID: "3b8e5f0d", Category: "enable_tool", Target: "worker: gofumpt", Confidence: "low", RationaleMd: "Formatting drift showed up twice this run; consider enabling the formatter tool."},
		},
		Dispositions: []apitypes.DispositionDTO{
			{Category: "improve_uzi", Target: "api/internal/poller/scheduler.go", Status: "done", SetAt: now.Add(-time.Minute)},
		},
		Triage: apitypes.TriageDTO{Total: 3, Todo: 2, Done: 1},
	}
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, detailRunID, dark)
	m = applyDetail(m, run, laneMsgs(now))
	m = key(m, "v")
	m = step(m, reviewLoadedMsg{runID: detailRunID, review: review})
	return m.View().Content
}

func reviewPending(dark bool, now time.Time) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "completed", Health: "ok",
		IssueTitle: "Add rate-limit headroom to the scheduler poll"}
	fake := &uzicli.FakeClient{}
	m := uxModel(fake, detailRunID, dark)
	m = applyDetail(m, run, laneMsgs(now))
	m = key(m, "v")
	m = step(m, reviewLoadedMsg{runID: detailRunID, review: nil, pendingJudge: &apitypes.PendingJudgeDTO{State: "running", EnqueuedAt: now.Add(-30 * time.Second)}})
	return m.View().Content
}

// ---- pulls fixtures -------------------------------------------------------

// pullsPopulated renders the forge `pulls` list (PRD #1255 M4a) with a realistic spread of
// open PRs across the three bands (NEEDS YOU / IN FLIGHT / READY), scoped to one enabled repo.
func pullsPopulated(dark bool, now time.Time) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "vtmocanu/uzi", Enabled: true,
		WebURL: "https://github.com/vtmocanu/uzi"}
	fake := &uzicli.FakeClient{Repos: []apitypes.RepoDTO{repo}, PullsResult: samplePulls(now)}
	m := uxModel(fake, "", dark)
	m = step(m, reposMsg{repos: fake.Repos})
	m = key(m, keyViewPulls)
	m = step(m, pullsMsg{reqID: m.pulls.waitID, pulls: samplePulls(now)})
	return m.View().Content
}

// pullsEmpty renders the `pulls` list for a repo with no open PRs (the empty state).
func pullsEmpty(dark bool, now time.Time) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "vtmocanu/uzi", Enabled: true,
		WebURL: "https://github.com/vtmocanu/uzi"}
	fake := &uzicli.FakeClient{Repos: []apitypes.RepoDTO{repo}}
	m := uxModel(fake, "", dark)
	m = step(m, reposMsg{repos: fake.Repos})
	m = key(m, keyViewPulls)
	m = step(m, pullsMsg{reqID: m.pulls.waitID, pulls: nil})
	return m.View().Content
}

// ---- ci fixtures ----------------------------------------------------------

// ciPopulated renders the forge `ci` list (PRD #1255 M4b) with a realistic spread of CI runs
// across the three bands (RUNNING / FAILED / RECENT), scoped to one enabled repo. The RUNNING
// rows carry the `▰▱ done/total` jobs micro-bar (D8).
func ciPopulated(dark bool, now time.Time) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "vtmocanu/uzi", Enabled: true,
		WebURL: "https://github.com/vtmocanu/uzi"}
	fake := &uzicli.FakeClient{Repos: []apitypes.RepoDTO{repo}, CIRunsResult: sampleCIRuns(now)}
	m := uxModel(fake, "", dark)
	m = step(m, reposMsg{repos: fake.Repos})
	m = key(m, keyViewCI)
	m = step(m, ciMsg{reqID: m.ci.waitID, runs: sampleCIRuns(now)})
	return m.View().Content
}

// ciUnsupported renders the `ci` list's degrade state: a forge version without the runs endpoint
// returns an empty list plus a sentence (ErrForgeVersionUnsupported), drawn verbatim (D5/R2).
func ciUnsupported(dark bool, now time.Time) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "acme/legacy", Enabled: true,
		WebURL: "https://forge.example/acme/legacy"}
	fake := &uzicli.FakeClient{Repos: []apitypes.RepoDTO{repo},
		CIRunsUnsupported: "CI runs need Forgejo v16.0.0 or newer on this connection."}
	m := uxModel(fake, "", dark)
	m = step(m, reposMsg{repos: fake.Repos})
	m = key(m, keyViewCI)
	m = step(m, ciMsg{reqID: m.ci.waitID, unsupported: fake.CIRunsUnsupported})
	return m.View().Content
}

// ---- pr drill-in fixtures -------------------------------------------------

// openPRScene drives the model to the PR drill-in (PRD #1255 M5) the real way: repos load, the
// user opens the pulls list, the list lands, enter opens the PR view (minting the first fetch), and
// the detail reply is applied. It returns the rendered frame.
func openPRScene(dark bool, detail apitypes.PullDetailDTO) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "vtmocanu/uzi", Enabled: true,
		WebURL: "https://github.com/vtmocanu/uzi"}
	fake := &uzicli.FakeClient{Repos: []apitypes.RepoDTO{repo}, PullDetailResult: detail}
	m := uxModel(fake, "", dark)
	m = step(m, reposMsg{repos: fake.Repos})
	m = key(m, keyViewPulls)
	m = step(m, pullsMsg{reqID: m.pulls.waitID, pulls: []apitypes.PullDTO{detail.PullDTO}})
	m = key(m, keyEnter) // open the PR drill-in
	m = step(m, prMsg{reqID: m.pr.waitID, gen: m.pr.gen, detail: detail})
	return m.View().Content
}

func prBasePull(now time.Time) apitypes.PullDTO {
	return apitypes.PullDTO{
		IID: 1254, Title: "Completion interlock M4–M6: rollout switch + permit finalize",
		Author: "uzi-bot", SourceBranch: "agent/issue-1246", TargetBranch: "main",
		HeadSHA: "f8064ef5deadbeef", WebURL: "https://github.com/vtmocanu/uzi/pull/1254",
		RunID:     sp("f8064ef5-1111-2222-3333-444444444444"),
		Additions: 842, Deletions: 131, Commits: 14,
		CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-3 * time.Minute),
	}
}

func ckURL(job string) string {
	return "https://github.com/vtmocanu/uzi/actions/runs/34677104577/job/" + job
}

// prLive renders the PR view while checks are still landing (the mock's live frame): five in
// progress, five passed — so the header rollup reads `● 5 pending · ✓ 5/10`.
func prLive(dark bool, now time.Time) string {
	pull := prBasePull(now)
	pull.ReviewDecision = "review_required"
	checks := []apitypes.CheckDTO{
		{Name: "CodeRabbit", Status: "in_progress", Description: "Waiting for status — Review in progress", Source: "coderabbitai", WebURL: ckURL("103508797991"), StartedAt: now.Add(-3 * time.Minute)},
		{Name: "CodeQL / Analyze (javascript-typescript)", Status: "in_progress", Description: "in progress", StartedAt: now.Add(-68 * time.Second)},
		{Name: "CI / test-api", Status: "in_progress", Description: "in progress", StartedAt: now.Add(-130 * time.Second)},
		{Name: "CI / test-web", Status: "in_progress", Description: "in progress", StartedAt: now.Add(-96 * time.Second)},
		{Name: "CodeQL", Status: "queued", Description: "waiting on 1 analysis"},
		{Name: "CodeQL / Analyze (actions)", Status: "completed", Conclusion: "success", StartedAt: now.Add(-90 * time.Second), CompletedAt: now.Add(-45 * time.Second)},
		{Name: "CodeQL / Analyze (go)", Status: "completed", Conclusion: "success", StartedAt: now.Add(-5 * time.Minute), CompletedAt: now.Add(-3 * time.Minute)},
		{Name: "CodeQL / Analyze (python)", Status: "completed", Conclusion: "success", StartedAt: now.Add(-110 * time.Second), CompletedAt: now.Add(-55 * time.Second)},
		{Name: "CI / lint-api", Status: "completed", Conclusion: "success", StartedAt: now.Add(-4 * time.Minute), CompletedAt: now.Add(-90 * time.Second)},
		{Name: "KinD Smoke", Status: "completed", Conclusion: "success", StartedAt: now.Add(-30 * time.Second), CompletedAt: now.Add(-14 * time.Second)},
	}
	detail := apitypes.PullDetailDTO{
		PullDTO: pull,
		Checks:  checks,
		Reviews: []apitypes.PullReviewDTO{
			{Author: "coderabbitai", State: "commented", SubmittedAt: now.Add(-3 * time.Minute)},
			{Author: "vtmocanu", State: "pending", SubmittedAt: now.Add(-2 * time.Hour)},
		},
		Merge: apitypes.MergeStateDTO{Conflicts: bp(false), RequiredChecksPassed: false, MergeableState: "blocked"},
	}
	return openPRScene(dark, detail)
}

// prChangesRequested renders the settled frame: all ten checks green, CodeRabbit requested changes
// — so the rollup reads `✓ 10/10 · ✎ changes requested` and MERGE is blocked on the review.
func prChangesRequested(dark bool, now time.Time) string {
	pull := prBasePull(now)
	pull.ReviewDecision = "changes_requested"
	var checks []apitypes.CheckDTO
	names := []string{"CodeRabbit", "CodeQL", "CodeQL / Analyze (actions)", "CodeQL / Analyze (go)",
		"CodeQL / Analyze (python)", "CI / lint-api", "CI / test-api", "CI / test-web",
		"CI / lint-web", "KinD Smoke"}
	for i, n := range names {
		checks = append(checks, apitypes.CheckDTO{Name: n, Status: "completed", Conclusion: "success",
			StartedAt: now.Add(-time.Duration(5+i) * time.Minute), CompletedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	checks[0].Description = "Review completed"
	checks[0].WebURL = ckURL("103508797991")
	detail := apitypes.PullDetailDTO{
		PullDTO: pull,
		Checks:  checks,
		Reviews: []apitypes.PullReviewDTO{
			{Author: "coderabbitai", State: "changes_requested", SubmittedAt: now.Add(-30 * time.Second)},
			{Author: "vtmocanu", State: "pending", SubmittedAt: now.Add(-2 * time.Hour)},
		},
		Merge: apitypes.MergeStateDTO{Conflicts: bp(false), RequiredChecksPassed: true,
			BlockedReason: "changes requested · admin override", MergeableState: "blocked"},
	}
	return openPRScene(dark, detail)
}

// prFailing renders a PR with a failing check (the rollup reads `✗ 1 failing`) and a conflict with
// the target branch, so both NEEDS-YOU carriers are on show.
func prFailing(dark bool, now time.Time) string {
	pull := prBasePull(now)
	pull.ReviewDecision = "review_required"
	pull.Conflicts = bp(true)
	checks := []apitypes.CheckDTO{
		{Name: "CI / lint-api", Status: "completed", Conclusion: "failure", Description: "golangci-lint: 2 issues", WebURL: ckURL("103508700001"), StartedAt: now.Add(-6 * time.Minute), CompletedAt: now.Add(-4 * time.Minute)},
		{Name: "CI / test-api", Status: "in_progress", Description: "in progress", StartedAt: now.Add(-3 * time.Minute)},
		{Name: "CodeQL / Analyze (go)", Status: "completed", Conclusion: "success", StartedAt: now.Add(-5 * time.Minute), CompletedAt: now.Add(-3 * time.Minute)},
		{Name: "KinD Smoke", Status: "completed", Conclusion: "skipped", Description: "skipped"},
	}
	detail := apitypes.PullDetailDTO{
		PullDTO: pull,
		Checks:  checks,
		Reviews: []apitypes.PullReviewDTO{
			{Author: "vtmocanu", State: "pending", SubmittedAt: now.Add(-90 * time.Minute)},
		},
		Merge: apitypes.MergeStateDTO{Conflicts: bp(true), RequiredChecksPassed: false,
			BlockedReason: "1 required check failing", MergeableState: "dirty"},
	}
	return openPRScene(dark, detail)
}

// ---- ci run drill-in fixtures ---------------------------------------------

// ciRunRunning drives the model to the CI-run drill-in (PRD #1255 M6) the real way: repos load, the
// user opens the ci list, the list lands, enter opens the CI-run view (minting the first fetch), and
// the detail reply (jobs + steps, one running) is applied. The selected job (cursor 0) expands its
// steps beneath it and draws its faint ↗ URL line.
func ciRunRunning(dark bool, now time.Time) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "vtmocanu/uzi", Enabled: true,
		WebURL: "https://github.com/vtmocanu/uzi"}
	detail := sampleCIRunDetail(now)
	fake := &uzicli.FakeClient{Repos: []apitypes.RepoDTO{repo}, CIRunDetailResult: detail,
		CIRunsResult: []apitypes.CIRunDTO{detail.CIRunDTO}}
	m := uxModel(fake, "", dark)
	m = step(m, reposMsg{repos: fake.Repos})
	m = key(m, keyViewCI)
	m = step(m, ciMsg{reqID: m.ci.waitID, runs: []apitypes.CIRunDTO{detail.CIRunDTO}})
	m = key(m, keyEnter) // open the CI-run drill-in
	m = step(m, ciRunMsg{reqID: m.cirun.waitID, gen: m.cirun.gen, detail: detail})
	return m.View().Content
}

// ciRunFailing drives the model to the CI-run drill-in (PRD #1255 M6) with a FAILED job at cursor 0
// whose expanded steps include a FAILED step in the alarm tone — the spec's headline visual, the
// ci-run twin of pr-failing. Opened the real way (repos load, ci list lands, enter, detail reply);
// the selected job (cursor 0) expands its steps beneath it and draws its faint ↗ URL line.
func ciRunFailing(dark bool, now time.Time) string {
	repo := apitypes.RepoDTO{ID: "r1", PathWithNamespace: "vtmocanu/uzi", Enabled: true,
		WebURL: "https://github.com/vtmocanu/uzi"}
	detail := sampleCIRunFailingDetail(now)
	fake := &uzicli.FakeClient{Repos: []apitypes.RepoDTO{repo}, CIRunDetailResult: detail,
		CIRunsResult: []apitypes.CIRunDTO{detail.CIRunDTO}}
	m := uxModel(fake, "", dark)
	m = step(m, reposMsg{repos: fake.Repos})
	m = key(m, keyViewCI)
	m = step(m, ciMsg{reqID: m.ci.waitID, runs: []apitypes.CIRunDTO{detail.CIRunDTO}})
	m = key(m, keyEnter) // open the CI-run drill-in
	m = step(m, ciRunMsg{reqID: m.cirun.waitID, gen: m.cirun.gen, detail: detail})
	return m.View().Content
}

// sampleCIRunFailingDetail is a GitHub-shaped run that finished with a failure: the FIRST job
// (lint-api, cursor 0) failed, and its expanded steps include a failed `golangci-lint` step drawn in
// the alarm tone; the other two jobs passed. The run's own Conclusion is failure, so the header
// rollup and JOBS heading read the failing count.
func sampleCIRunFailingDetail(now time.Time) apitypes.CIRunDetailDTO {
	return apitypes.CIRunDetailDTO{
		CIRunDTO: apitypes.CIRunDTO{
			ID: 1041, Name: "CI", Number: 1041, Event: "pull_request", Branch: "agent/issue-1246",
			SHA: "deadbeefcafef00d", Status: "completed", Conclusion: "failure",
			Title: "PRD #1226 continuation: rework the forge sync loop",
			Actor: "uzi-bot", WebURL: "https://github.com/vtmocanu/uzi/actions/runs/1041",
			StartedAt: now.Add(-3 * time.Minute), CreatedAt: now.Add(-3 * time.Minute), UpdatedAt: now,
			JobsDone: 3, JobsTotal: 3},
		Jobs: []apitypes.CIJobDTO{
			{ID: 1, Name: "lint-api", Status: "completed", Conclusion: "failure",
				WebURL:    "https://github.com/vtmocanu/uzi/actions/runs/1041/job/1",
				StartedAt: now.Add(-3 * time.Minute), FinishedAt: now.Add(-2 * time.Minute),
				Steps: []apitypes.CIStepDTO{
					{Name: "Set up job", Status: "completed", Conclusion: "success", Number: 1, StartedAt: now.Add(-3 * time.Minute), CompletedAt: now.Add(-170 * time.Second)},
					{Name: "golangci-lint", Status: "completed", Conclusion: "failure", Number: 2, StartedAt: now.Add(-170 * time.Second), CompletedAt: now.Add(-2 * time.Minute)},
				}},
			{ID: 2, Name: "test-api", Status: "completed", Conclusion: "success",
				WebURL:    "https://github.com/vtmocanu/uzi/actions/runs/1041/job/2",
				StartedAt: now.Add(-170 * time.Second), FinishedAt: now.Add(-30 * time.Second),
				Steps: []apitypes.CIStepDTO{{Name: "go test ./...", Status: "completed", Conclusion: "success", Number: 1, StartedAt: now.Add(-170 * time.Second), CompletedAt: now.Add(-30 * time.Second)}}},
			{ID: 3, Name: "test-web", Status: "completed", Conclusion: "success",
				WebURL:    "https://github.com/vtmocanu/uzi/actions/runs/1041/job/3",
				StartedAt: now.Add(-160 * time.Second), FinishedAt: now.Add(-20 * time.Second),
				Steps: []apitypes.CIStepDTO{{Name: "npm test", Status: "completed", Conclusion: "success", Number: 1, StartedAt: now.Add(-160 * time.Second), CompletedAt: now.Add(-20 * time.Second)}}},
		},
	}
}

// ---- overlays -------------------------------------------------------------

func helpFrame(dark bool) string {
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	m = key(m, keyHelp)
	return m.View().Content
}

func quitFrame(dark bool) string {
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	m = key(m, keyQuit)
	return m.View().Content
}

// humanStopBoardScene includes conflicting cancellation metadata, stale health,
// landing metadata, a genuine failure and active work in the shipped board.
func humanStopBoardScene(dark, admin, selected bool) string {
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	m.board.admin = admin
	m = step(m, boardRunsMsg{reqID: m.board.waitID, admin: admin, runs: humanStopRows()})
	if selected {
		for i, r := range m.board.visible() {
			if r.ID == "reject" {
				m.board.cursor = i
				break
			}
		}
	}
	return m.View().Content
}

func humanStopDetailScene(dark bool, id string) string {
	m := uxModel(&uzicli.FakeClient{}, id, dark)
	for _, r := range humanStopRows() {
		if r.ID == id {
			m = applyDetail(m, r.RunDTO, nil)
			break
		}
	}
	return m.View().Content
}

// Mixed credentials share measured cells across the needs-you, floor and done bands.
func boardAccountScene(dark bool, now time.Time, claudeCount, width int) string {
	runs := boardRuns(now)[:4]
	for i := range runs {
		runs[i].AnthropicSecretID, runs[i].AnthropicSecretLabel = sp("claude-id"), sp("default")
	}
	runs[0].Harness = "codex"
	runs[0].CodexSecretID, runs[0].CodexSecretLabel = sp("codex-id"), sp("default")
	runs[0].Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 3}
	if claudeCount > 1 {
		runs[2].AnthropicSecretLabel = sp("acct-a")
	}
	runs[2].Usage = &apitypes.UsageDTO{CostStatus: "metered", CostUSD: 10}
	runs[3].Status = "completed"
	runs[3].AnthropicSecretLabel, runs[3].AnthropicSecretID = nil, nil
	fake := &uzicli.FakeClient{Runs: runs}
	m := uxModel(fake, "", dark)
	m.width = width
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: runs})
	m = step(m, secretsMsg{count: claudeCount, codexCount: 1})
	return m.View().Content
}

// Long hosted names retain distinct suffixes in the reserved worker column.
func boardWorkerNameTailScene(dark bool, now time.Time) string {
	runs := boardRuns(now)[:4]
	for i, name := range []string{"base.l-highmem-a32f", "base.l-highmem-b917", "界界界界界界界界-a32f", "short-a32f"} {
		runs[i].WorkerName = sp(name)
	}
	m := uxModel(&uzicli.FakeClient{Runs: runs}, "", dark)
	m.width = 160
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: runs})
	return m.View().Content
}

// Wide titles consume the space before the reserved judge and worker columns.
func boardWideTitleScene(dark bool, now time.Time, width int) string {
	runs := boardRuns(now)[:4]
	runs[0].IssueTitle = strings.Repeat("Keep account labels readable while aligning costs and judge markers across the board. ", 5)
	runs[0].JudgeVerdict, runs[0].JudgeTodoCount = sp("issues"), 2
	for i := range runs {
		runs[i].WorkerName = sp("worker-a")
	}
	fake := &uzicli.FakeClient{Runs: runs}
	m := uxModel(fake, "", dark)
	m.width = width
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: runs})
	m = step(m, secretsMsg{count: 2, codexCount: 1})
	return m.View().Content
}

// detailPauseOrigin drives the shipped model with a loaded current suffix.
func detailPauseOrigin(dark bool, now time.Time, origin string, width int, plain ...bool) string {
	run := pausedFixture()
	run.ID = detailRunID
	run.StatusSince = tp(now.Add(-5 * time.Minute))
	run.StartedAt = tp(now.Add(-10 * time.Minute))
	run.UpdatedAt = *run.StatusSince
	m := uxModel(&uzicli.FakeClient{}, detailRunID, dark)
	m.width = width
	m.renderer, _ = newTUIRenderer(m.transcriptWidth(), dark)
	m = applyDetail(m, run, []apitypes.MessageDTO{pauseMarker(101, *run.StatusSince, origin)})
	if len(plain) > 0 && plain[0] {
		var output bytes.Buffer
		m = step(m, tea.ColorProfileMsg{Profile: colorprofile.Ascii})
		writer := colorprofile.NewWriter(&output, []string{"NO_COLOR=1"})
		_, _ = writer.Write([]byte(m.View().Content))
		return output.String()
	}
	return m.View().Content
}

// rejectedScene keeps base divergence beside agent failure and an explicit human stop.
// Worker-reported phases stay running so the matching board cache supplies the stage.
func rejectedScene(dark bool, view string, index int, selected bool) string {
	rows := rejectedRows()
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	switch view {
	case "detail":
		r := rows[index].RunDTO
		m = uxModel(&uzicli.FakeClient{}, r.ID, dark)
		m = applyDetail(m, r, nil)
	case "worker":
		m = workerRenderModel(dark)
		m.height = 52
		m.board.runs, m.board.runsAdmin = rows, m.board.admin
		for _, r := range rows {
			m.workers.rows[0].w.ReportedRuns = append(m.workers.rows[0].w.ReportedRuns, apitypes.WorkerReportedRunDTO{RunID: r.ID, Phase: "running"})
		}
	default:
		rows = append([]apitypes.RunListItemDTO{{RunDTO: apitypes.RunDTO{ID: "active01", Status: "running", IssueTitle: "Active implementation"}}}, rows...)
		m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: rows})
		if selected {
			m.board.cursor = 1
		}
	}
	return m.View().Content
}

// boardDoneFailures shows shared DONE alarm ink beside an active judge issues badge.
func boardDoneFailures(dark, selected bool) string {
	m := uxModel(&uzicli.FakeClient{}, "", dark)
	rows := append([]apitypes.RunListItemDTO{{RunDTO: apitypes.RunDTO{ID: "active01", Status: "running", IssueTitle: "Active implementation"}}}, doneFailureRows()...)
	for i := range rows {
		rows[i].JudgeVerdict, rows[i].JudgeTodoCount = sp("issues"), 2
	}
	m = step(m, boardRunsMsg{reqID: m.board.waitID, runs: rows})
	if selected {
		m.board.cursor = 1
	}
	return m.View().Content
}

// detailRailScene is a running milestone run whose titles mix model-written M<n> prefixes with
// bare titles (issue #3406), rendered at the given terminal width with [tui] milestone_numbers
// on or off, to show the responsive rail width and the positional numbering.
func detailRailScene(dark bool, now time.Time, width int, numbers bool) string {
	run := apitypes.RunDTO{ID: detailRunID, Kind: "issue", Status: "running", Health: "ok",
		IssueTitle:  "Add rate-limit headroom to the scheduler poll",
		IssueIID:    ip(452),
		IssueWebURL: sp("https://github.com/vtmocanu/uzi/issues/452"),
		StartedAt:   tp(now.Add(-4 * time.Minute)),
		Milestones: []apitypes.Milestone{
			{ID: "m1", Title: "Merge base a86d6146 and rebase onto main"},
			{ID: "m2", Title: "M2 range review of the scheduler change"},
			{ID: "m3", Title: "M3 isolated mutation testing"},
			{ID: "m4", Title: "m4 - records, single-commit history"},
		},
		MilestonesCompleted:  []string{"m1"},
		MilestonesInProgress: []string{"m2"}}
	run.AnthropicSecretID, run.AnthropicSecretLabel = sp("sec-meta"), sp("meta")
	m := detailBase(dark, run, now, true)
	m.milestoneNumbers = numbers
	m = step(m, tea.WindowSizeMsg{Width: width, Height: frameHeight})
	m = withLiveStream(m)
	return m.View().Content
}
