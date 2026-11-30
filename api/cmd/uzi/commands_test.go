package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// fakeEnv builds an Env backed by the given fake client, with no config store
// (so no file IO) and a non-TTY stdout (so no colour). It takes the Client
// interface (not *FakeClient) so tests can inject bespoke fakes too.
func fakeEnv(fc uzicli.Client) Env {
	return Env{
		Stdout:    &bytes.Buffer{},
		Stderr:    &bytes.Buffer{},
		Stdin:     strings.NewReader(""),
		StdoutTTY: false,
		NewClient: func(uzicli.Settings) uzicli.Client { return fc },
		Store:     nil,
	}
}

// runCLI runs the CLI with fresh output buffers and returns stdout, stderr and
// the process exit code.
func runCLI(t *testing.T, env Env, args ...string) (string, string, int) {
	t.Helper()
	// Keep resolveSettings deterministic regardless of the dev shell.
	t.Setenv("UZI_URL", "")
	t.Setenv("UZI_TOKEN", "")
	var out, errb bytes.Buffer
	env.Stdout = &out
	env.Stderr = &errb
	code := Main(env, args)
	return out.String(), errb.String(), code
}

func TestCommandTree(t *testing.T) {
	root := newRootCmd(fakeEnv(&uzicli.FakeClient{}))

	topWant := []string{
		"login", "logout", "auth", "whoami", "run", "review", "findings",
		"worker", "token", "provider", "rate-limits", "repo", "env", "docs", "project-sync", "handoff", "job", "admin", "skill", "version",
	}
	for _, name := range topWant {
		if findCmd(root, name) == nil {
			t.Errorf("missing top-level command %q", name)
		}
	}

	subWant := map[string][]string{
		"run": {"list", "get", "logs", "wait", "review", "create", "approve", "reject", "revise", "cancel", "stop", "scope", "extend", "follow-up", "answer", "inputs", "expedite", "resume-now", "mr-rework", "ci-autofix", "pause", "resume", "rework", "export", "recovery", "discard", "fetches", "held", "lead-config"},
		// backlog is the PRD #98 M7 read; `file` (PRD #365 M2) files a recommendation
		// as a forge issue from the CLI, mirroring `findings file`.
		"review": {"show", "backlog", "resolve", "dismiss", "undo", "stats", "file"},
		// PRD #333 M6: the terminal form of the per-repo Findings backlog.
		"findings": {"list", "file", "dismiss", "resolve", "undo"},
		"worker":   {"list", "rm", "set-token"},
		"token":    {"list"},
		"provider": {"list", "create", "edit", "test", "retire"},
		"repo":     {"list", "remove"},
		"docs":     {"list", "show", "search"},
		// PRD #576 M7: read (status) + fix-loop re-seed (resync); Adopt/Provision are web-only.
		"project-sync": {"status", "resync"},
		"handoff":      {"rm", "review"},
		"job":          {"create", "get", "result", "cancel", "list", "files", "file"},
		"admin":        {"users", "runs", "workers", "usage", "rate-limits", "products", "review-bots", "maintenance", "run-writers"},
		"skill":        {"status", "install"},
		"auth":         {"token", "status"},
	}
	for parent, kids := range subWant {
		pc := findCmd(root, parent)
		if pc == nil {
			t.Errorf("missing parent command %q", parent)
			continue
		}
		for _, kid := range kids {
			if findCmd(pc, kid) == nil {
				t.Errorf("missing %q subcommand %q", parent, kid)
			}
		}
	}

	// PRD #1909 M7: the nested verbs `job file get` and `admin products skills`.
	for _, path := range [][]string{{"job", "file", "get"}, {"admin", "products", "skills"}, {"admin", "products", "egress-profiles"}} {
		c := root
		for _, name := range path {
			if c = findCmd(c, name); c == nil {
				t.Fatalf("missing command %v", path)
			}
		}
	}
	if f := findCmd(findCmd(root, "job"), "create").Flags().Lookup("file"); f == nil {
		t.Errorf("job create lacks --file")
	}

	// Global flags are the whole agent contract; assert they exist.
	for _, f := range []string{"json", "url", "quiet", "no-color"} {
		if root.PersistentFlags().Lookup(f) == nil {
			t.Errorf("missing global flag --%s", f)
		}
	}
}

func findCmd(parent *cobra.Command, name string) *cobra.Command {
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

func TestHelpRendersTree(t *testing.T) {
	out, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "--help")
	if code != uzicli.ExitOK {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	for _, want := range []string{"run", "worker", "repo", "admin", "skill", "version", "whoami", "--json"} {
		if !strings.Contains(out, want) {
			t.Errorf("--help output missing %q\n%s", want, out)
		}
	}
}

func TestWhoamiJSON(t *testing.T) {
	fc := &uzicli.FakeClient{User: apitypes.UserDTO{ID: "u1", Email: "a@example.com", IsAdmin: false}}
	out, _, code := runCLI(t, fakeEnv(fc), "whoami", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"id": "u1"`) || !strings.Contains(out, `"is_admin": false`) {
		t.Errorf("unexpected JSON:\n%s", out)
	}
}

func TestWhoamiTable(t *testing.T) {
	fc := &uzicli.FakeClient{User: apitypes.UserDTO{ID: "u1", Email: "a@example.com", IsAdmin: true, PlanCrossCheckEnabled: true}}
	out, _, code := runCLI(t, fakeEnv(fc), "whoami")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "EMAIL") || !strings.Contains(out, "a@example.com") || !strings.Contains(out, "PLAN CROSS-CHECK") || !strings.Contains(out, "true") {
		t.Errorf("unexpected table:\n%s", out)
	}
}

func TestRunListJSON(t *testing.T) {
	fc := &uzicli.FakeClient{Runs: []apitypes.RunListItemDTO{
		{RunDTO: apitypes.RunDTO{ID: "r1", Status: "running", Kind: "issue", IssueTitle: "fix"}},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "list", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"id": "r1"`) {
		t.Errorf("unexpected JSON:\n%s", out)
	}
}

func TestRunListTableTitle(t *testing.T) {
	fc := &uzicli.FakeClient{Runs: []apitypes.RunListItemDTO{
		{RunDTO: apitypes.RunDTO{ID: "r1", Status: "running", Kind: "issue", IssueTitle: "fix login"}},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "fix login") || !strings.Contains(out, "KIND") {
		t.Errorf("unexpected table:\n%s", out)
	}
}

func TestRunGetPresent(t *testing.T) {
	fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{"r1": {ID: "r1", Status: "queued"}}}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "get", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
}

func TestRunGetHealthReason(t *testing.T) {
	reason := "waiting for vault unlock"
	fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{
		"r1": {ID: "r1", Status: "queued", Health: "blocked", HealthReason: &reason},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "get", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "HEALTH_REASON") || !strings.Contains(out, reason) {
		t.Errorf("run get did not surface the health reason (Risk 4):\n%s", out)
	}
}

// TestRunGetStaleRequeuePinReason pins issue #2705 at the CLI: the "waiting until <deadline> for
// its previous worker" reason of a stale-requeued run rides the generic HEALTH rows, whole.
func TestRunGetStaleRequeuePinReason(t *testing.T) {
	reason := "waiting until 2026-07-12T12:19:00Z for its previous worker w1 to return; another worker may take it after that"
	fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{
		"r1": {ID: "r1", Status: "queued", Health: "waiting_worker", HealthReason: &reason},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "get", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "HEALTH_REASON") || !strings.Contains(out, reason) {
		t.Errorf("run get did not render the stale-requeue pin reason:\n%s", out)
	}
}

// TestRunGetLongToolCallHealth pins issue #2046 at the CLI: the long-tool-call flag is the
// stalled enum with its fixed reason, rendered through the generic HEALTH rows.
func TestRunGetLongToolCallHealth(t *testing.T) {
	reason := "a tool call has been in progress longer than the configured threshold"
	fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{
		"r1": {ID: "r1", Status: "running", Health: "stalled", HealthReason: &reason},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "get", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "stalled") || !strings.Contains(out, "HEALTH_REASON") || !strings.Contains(out, reason) {
		t.Errorf("run get did not surface the stalled health and long-tool-call reason:\n%s", out)
	}
}

// Branch advance diagnostics belong on STOP_REASON beside the stopped (cancelled) label.
func TestRunGetBranchAdvanceStopReason(t *testing.T) {
	const reason = "superseded by a concurrent branch advance; further publication stopped. cause=remote_branch_advanced; superseding_tip=0123456789abcdef0123456789abcdef01234567"
	for _, kind := range []string{"mr_rework", "ci_fix"} {
		t.Run(kind, func(t *testing.T) {
			stopKind, stopReason := "branch_moved", reason
			fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{
				"advanced": {ID: "advanced", Kind: kind, Status: "cancelled",
					StopKind: &stopKind, StopReason: &stopReason,
					FailureReason: nil, FailOrigin: nil},
			}}
			out, stderr, code := runCLI(t, fakeEnv(fc), "run", "get", "advanced")
			if code != uzicli.ExitOK || stderr != "" {
				t.Fatalf("run get exit = %d, stderr = %q", code, stderr)
			}
			rows := make(map[string]string)
			for _, line := range strings.Split(out, "\n") {
				fields := strings.Fields(line)
				if len(fields) > 1 {
					rows[fields[0]] = strings.Join(fields[1:], " ")
				}
			}
			for key, want := range map[string]string{
				"STATUS": "stopped (cancelled)", "STOP_KIND": "branch_moved", "STOP_REASON": reason,
			} {
				if rows[key] != want {
					t.Errorf("%s = %q, want %q:\n%s", key, rows[key], want, out)
				}
			}
			for _, key := range []string{"FAILURE_REASON", "FAIL_ORIGIN"} {
				if _, exists := rows[key]; exists {
					t.Errorf("neutral cancellation must omit %s:\n%s", key, out)
				}
			}
		})
	}
}

// PRD #108 M9b. An auto-stopped run must be distinguishable from a user cancel at
// the CLI, and the two are IDENTICAL on every other field: both end `failed`, and
// on the live-poller half the worker's own SetRunFailed overwrites failure_reason
// with "run cancelled". stop_kind is the only thing that tells them apart.
func TestRunGetSurfacesStopKind(t *testing.T) {
	autoStop, cancelled := "auto_stopped", "cancelled"
	// The SAME failure_reason on both, which is what the live half actually produces
	// — the point being that the reason cannot be the discriminator.
	reason := "run cancelled"
	// The operator's OPTIONAL free-text cancel reason (issue #525): stamped on the user
	// cancel, absent on the auto-stop (uzi stops carry no operator note) and on the plain
	// failure. It rides beside stop_kind and must surface on its own STOP_REASON row.
	cancelNote := "wrong \u202Ebranch\u200B, my mistake"
	fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{
		"auto":  {ID: "auto", Status: "failed", FailureReason: &reason, StopKind: &autoStop},
		"user":  {ID: "user", Status: "failed", FailureReason: &reason, StopKind: &cancelled, StopReason: &cancelNote},
		"plain": {ID: "plain", Status: "failed", FailureReason: &reason},
	}}

	autoOut, _, code := runCLI(t, fakeEnv(fc), "run", "get", "auto")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(autoOut, "STOP_KIND") || !strings.Contains(autoOut, "auto_stopped") {
		t.Fatalf("an auto-stopped run does not show its stop kind, so it is indistinguishable from a user cancel:\n%s", autoOut)
	}
	userOut, _, _ := runCLI(t, fakeEnv(fc), "run", "get", "user")
	if !strings.Contains(userOut, "cancelled") {
		t.Errorf("a user-cancelled run lost its stop kind:\n%s", userOut)
	}
	// issue #525: the operator's cancel reason surfaces on its own STOP_REASON row, and
	// like FAILURE_REASON it is untrusted free text run through sanitizeTTY — so the bidi
	// (U+202E) and zero-width (U+200B) runes above must be stripped from the rendered row.
	const cancelNoteScrubbed = "wrong branch, my mistake"
	if !strings.Contains(userOut, "STOP_REASON") || !strings.Contains(userOut, cancelNoteScrubbed) {
		t.Errorf("a user-cancelled run with a reason did not surface its sanitized STOP_REASON:\n%s", userOut)
	}
	if strings.ContainsRune(userOut, '\u202E') || strings.ContainsRune(userOut, '\u200B') {
		t.Errorf("STOP_REASON row leaked an unsanitized control rune:\n%s", userOut)
	}
	// The whole claim, stated as a comparison rather than as two substring checks:
	// the two outputs must actually DIFFER. Without this the assertions above would
	// pass on a build that printed the same constant for every run.
	if autoOut == userOut {
		t.Errorf("an auto-stop and a user cancel render identically; stop_kind is the only field that separates them:\n%s", autoOut)
	}
	// And a run that stopped for neither reason carries no row at all, rather than an
	// empty one — same shape as HEALTH_REASON and FAILURE_REASON above it.
	plainOut, plainErr, plainCode := runCLI(t, fakeEnv(fc), "run", "get", "plain")
	if plainCode != uzicli.ExitOK {
		t.Fatalf("plain run get failed: code = %d\n%s", plainCode, plainErr)
	}
	if strings.Contains(plainOut, "STOP_KIND") {
		t.Errorf("a genuine failure (no stop_kind) printed an empty STOP_KIND row:\n%s", plainOut)
	}
	// Same shape for the reason: a run with no stop_reason carries no STOP_REASON row.
	// The auto-stop (a stop_kind with no operator note) is the pointed case — it must
	// show STOP_KIND but not STOP_REASON.
	if strings.Contains(plainOut, "STOP_REASON") {
		t.Errorf("a run with no stop_reason printed an empty STOP_REASON row:\n%s", plainOut)
	}
	if strings.Contains(autoOut, "STOP_REASON") {
		t.Errorf("an auto-stop carries no operator reason, so it must show no STOP_REASON row:\n%s", autoOut)
	}
}

// TestRunGetSurfacesMilestones is the e2e proof (PRD #122 M5) that `uzi run get` renders
// a milestone-structured run's progress in both output modes: the human table carries the
// "reported complete" summary and every milestone title, and --json carries the raw
// milestone fields the whole-DTO marshal already serialises.
func TestRunGetSurfacesMilestones(t *testing.T) {
	iters, wall := 18, 5400
	fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{
		"m": {
			ID: "m", Status: "running", Kind: "issue", Health: "ok",
			Milestones: []apitypes.Milestone{
				{ID: "m1", Title: "Set up the schema"},
				{ID: "m2", Title: "Wire the API"},
				{ID: "m3", Title: "Write the docs"},
			},
			MilestonesCompleted:  []string{"m1"},
			MilestonesInProgress: []string{"m2"},
			BudgetMaxIterations:  &iters,
			BudgetWallSeconds:    &wall,
		},
	}}

	human, _, code := runCLI(t, fakeEnv(fc), "run", "get", "m")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	// The wording PRD Decision 6 requires — self-reported, never "verified".
	if !strings.Contains(human, "reported complete") || strings.Contains(human, "verified") {
		t.Errorf("human output must say 'reported complete' and never 'verified', got:\n%s", human)
	}
	for _, want := range []string{"1/3 reported complete", "Set up the schema", "Wire the API", "Write the docs"} {
		if !strings.Contains(human, want) {
			t.Errorf("human milestone output missing %q, got:\n%s", want, human)
		}
	}

	// --json is a whole-DTO marshal, so the milestone fields ride for free; assert the
	// keys are actually on the wire so a future omitempty/tag change would redden.
	jsonOut, _, code := runCLI(t, fakeEnv(fc), "run", "get", "m", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("--json exit = %d, want 0", code)
	}
	for _, want := range []string{`"milestones"`, `"milestones_completed"`, `"Wire the API"`} {
		if !strings.Contains(jsonOut, want) {
			t.Errorf("--json output missing %q, got:\n%s", want, jsonOut)
		}
	}
}

func TestRunGetMissingExit4(t *testing.T) {
	fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{}}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "get", "nope")
	if code != uzicli.ExitNotFound {
		t.Fatalf("exit = %d, want %d (not found)", code, uzicli.ExitNotFound)
	}
}

// A visible-but-unjudged run (200 {"review":null}) is exit 0 "not judged", NOT
// exit 4 (D21). The fake models it as a present-but-nil map entry.
func TestRunReviewNotJudgedExit0(t *testing.T) {
	fc := &uzicli.FakeClient{Reviews: map[string]*apitypes.ReviewDTO{"r1": nil}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0 (not judged)", code)
	}
	if !strings.Contains(out, "not judged") {
		t.Errorf("want a 'not judged' line, got:\n%s", out)
	}
	// The genuinely-unjudged case is the one PRD #119 does NOT change, so it must
	// not pick up the pending vocabulary either.
	if strings.Contains(out, "judge scheduled") || strings.Contains(out, "judge in progress") {
		t.Errorf("a run with NO judge in flight must not claim one is coming:\n%s", out)
	}
}

// The same review:null the test above covers, but with an ACTIVE judge for the
// target: the run is not "not judged", a verdict is being written right now. Both
// normalized states get their own phrase, and both are still exit 0 — a pending
// judge is a fact about the run, not a failure to read it.
func TestRunReviewPendingJudgePhrases(t *testing.T) {
	cases := []struct {
		state string
		want  string
	}{
		{"scheduled", "run r1: judge scheduled"},
		{"running", "run r1: judge in progress"},
		// Defensive arm: a state this CLI does not know (an older binary against a
		// newer server) must degrade to the in-progress wording, never print a blank
		// phrase. "" is the shape a fall-through server mapper would send.
		{"", "run r1: judge in progress"},
		{"awaiting_something_new", "run r1: judge in progress"},
	}
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			fc := &uzicli.FakeClient{
				Reviews:       map[string]*apitypes.ReviewDTO{"r1": nil},
				PendingJudges: map[string]*apitypes.PendingJudgeDTO{"r1": {State: tc.state}},
			}
			out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1")
			if code != uzicli.ExitOK {
				t.Fatalf("exit = %d, want 0", code)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("want %q, got:\n%s", tc.want, out)
			}
			if strings.Contains(out, "not judged") {
				t.Errorf("a run with a judge in flight still reads as never-judged:\n%s", out)
			}
		})
	}
}

// A present review WITH an active judge is a re-judge in flight: the verdict still
// renders in full (it is the current answer), plus a note that it is about to be
// replaced. The note sits with the "judge incomplete" caveat, and both print when
// both apply — they are different claims about the same review.
func TestRunReviewPendingJudgeOverExistingReview(t *testing.T) {
	fc := &uzicli.FakeClient{
		Reviews: map[string]*apitypes.ReviewDTO{
			// "issues" is a real workersvc.ReviewVerdicts value (ideal/ok/issues) — the
			// fake would accept anything, but a fixture staging a verdict the server
			// cannot send teaches the next reader the wrong enum.
			"r1": {Verdict: "issues", Status: "failed", SummaryMd: "partial"},
		},
		PendingJudges: map[string]*apitypes.PendingJudgeDTO{"r1": {State: "running"}},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "verdict: issues") {
		t.Errorf("the existing verdict disappeared behind the pending judge:\n%s", out)
	}
	if !strings.Contains(out, "note: judge in progress") {
		t.Errorf("want the re-judge note, got:\n%s", out)
	}
	if !strings.Contains(out, "note: judge incomplete") {
		t.Errorf("the pending note displaced the incomplete caveat; both apply here:\n%s", out)
	}
}

// A real 404 (absent id) is exit 4 — reserved, distinct from the null case above.
func TestRunReviewMissingExit4(t *testing.T) {
	fc := &uzicli.FakeClient{Reviews: map[string]*apitypes.ReviewDTO{}}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "review", "nope")
	if code != uzicli.ExitNotFound {
		t.Fatalf("exit = %d, want %d", code, uzicli.ExitNotFound)
	}
}

// status:"failed" renders the "judge incomplete" caveat (wire value is "failed",
// not "incomplete").
func TestRunReviewFailedCaveat(t *testing.T) {
	fc := &uzicli.FakeClient{Reviews: map[string]*apitypes.ReviewDTO{
		"r1": {Verdict: "needs_work", Status: "failed", SummaryMd: "partial"},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "judge incomplete") {
		t.Errorf("failed review missing the incomplete caveat:\n%s", out)
	}
}

// --json passes the {"review": ...} envelope through, including recommendations.
func TestRunReviewJSONEnvelope(t *testing.T) {
	fc := &uzicli.FakeClient{Reviews: map[string]*apitypes.ReviewDTO{
		"r1": {ID: "rv1", Verdict: "good", Status: "complete", Recommendations: []apitypes.RecommendationDTO{
			{Category: "improve_uzi", Target: "docs", Confidence: "high", RationaleMd: "add examples"},
		}},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"review"`) || !strings.Contains(out, `"verdict": "good"`) {
		t.Errorf("--json did not pass the envelope through:\n%s", out)
	}
}

func TestRunReviewNullJSONEnvelope(t *testing.T) {
	fc := &uzicli.FakeClient{Reviews: map[string]*apitypes.ReviewDTO{"r1": nil}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"review": null`) {
		t.Errorf("null review --json should emit {\"review\": null}:\n%s", out)
	}
	// pending_judge is present-and-null, not omitted. --json re-mints its own
	// envelope from the parsed DTOs (runReviewShow), so an absent key here would not
	// mean "the server said nothing" — it would mean the CLI dropped a key it had.
	// A consumer reading `"pending_judge": null` learns "no judge is coming"; one
	// reading nothing learns only that it is talking to a CLI that cannot tell.
	if !strings.Contains(out, `"pending_judge": null`) {
		t.Errorf("--json must carry pending_judge as an explicit null when no judge is in flight:\n%s", out)
	}
	// Same for skip (issue #3257): present-and-null, never omitted.
	if !strings.Contains(out, `"skip": null`) {
		t.Errorf("--json must carry skip as an explicit null when no judge was skipped:\n%s", out)
	}
}

// A recorded judge skip (issue #3257) is shown by `uzi review show` as fixed copy per reason,
// and --json carries it in the "skip" key (the envelope is re-minted in runReviewShow, so the
// key has to be named there).
func TestReviewShowJudgeSkip(t *testing.T) {
	at := time.Date(2026, 11, 10, 23, 30, 0, 0, time.UTC)
	cases := []struct {
		harness, reason, want string
	}{
		{"codex", "no_usable_credential", "Judge skipped 2026-11-10: Codex had no usable credential."},
		{"codex", "credential_disabled", "Judge skipped 2026-11-10: the Codex credential is disabled."},
		{"codex", "codex_pool_unavailable", "Judge skipped 2026-11-10: no pooled Codex account was available."},
		{"claude", "provider_lane_unsupported", "Judge skipped 2026-11-10: the selected source was a model provider, which the judge did not support at the time."},
		{"codex", "provider_lane_unsupported", "Judge skipped 2026-11-10: the selected Codex source is a model provider, which the Codex judge did not support at the time."},
		{"gemini", "provider_lane_unsupported", "Judge skipped 2026-11-10: the selected source is a model provider, which the judge does not support yet."},
		{"claude", "provider_source_unusable", "Judge skipped 2026-11-10: the selected model provider could not serve the judge."},
		{"claude", "provider_model_unmapped", "Judge skipped 2026-11-10: the model provider did not map the judge's model."},
		{"claude", "no_usable_credential", "Judge skipped 2026-11-10: Claude had no usable credential."},
	}
	for _, tc := range cases {
		t.Run(tc.harness+"/"+tc.reason, func(t *testing.T) {
			fc := &uzicli.FakeClient{
				Reviews:    map[string]*apitypes.ReviewDTO{"r1": nil},
				JudgeSkips: map[string]*apitypes.JudgeSkipDTO{"r1": {Harness: tc.harness, Reason: tc.reason, At: at}},
			}
			out, _, code := runCLI(t, fakeEnv(fc), "review", "show", "r1")
			if code != uzicli.ExitOK {
				t.Fatalf("exit = %d, want 0", code)
			}
			if !strings.Contains(out, tc.want) || strings.Contains(out, "not judged") {
				t.Errorf("table output = %q, want it to contain %q", out, tc.want)
			}
			jout, _, code := runCLI(t, fakeEnv(fc), "review", "show", "r1", "--json")
			if code != uzicli.ExitOK {
				t.Fatalf("--json exit = %d, want 0", code)
			}
			var env struct {
				Skip *apitypes.JudgeSkipDTO `json:"skip"`
			}
			if err := json.Unmarshal([]byte(jout), &env); err != nil {
				t.Fatalf("decode --json envelope: %v\n%s", err, jout)
			}
			if env.Skip == nil || env.Skip.Harness != tc.harness || env.Skip.Reason != tc.reason || !env.Skip.At.Equal(at) {
				t.Errorf("--json skip = %+v, want harness=%s reason=%s at=%s", env.Skip, tc.harness, tc.reason, at)
			}
		})
	}
	t.Run("an unknown reason is sanitised, not echoed raw", func(t *testing.T) {
		fc := &uzicli.FakeClient{
			Reviews:    map[string]*apitypes.ReviewDTO{"r1": nil},
			JudgeSkips: map[string]*apitypes.JudgeSkipDTO{"r1": {Harness: "codex", Reason: "x\x1b[31mred", At: at}},
		}
		out, _, _ := runCLI(t, fakeEnv(fc), "review", "show", "r1")
		if strings.Contains(out, "\x1b") {
			t.Errorf("an escape byte from the server reached the terminal: %q", out)
		}
	})
	t.Run("an unknown reason with a newline cannot forge extra lines", func(t *testing.T) {
		for _, harness := range []string{"codex", "gemini"} {
			fc := &uzicli.FakeClient{
				Reviews:    map[string]*apitypes.ReviewDTO{"r1": nil},
				JudgeSkips: map[string]*apitypes.JudgeSkipDTO{"r1": {Harness: harness, Reason: "other\nrun r2: FORGED ROW", At: at}},
			}
			out, _, _ := runCLI(t, fakeEnv(fc), "review", "show", "r1")
			if strings.Contains(out, "FORGED") || strings.Contains(out, "other") {
				t.Errorf("harness %s: server reason text reached the terminal: %q", harness, out)
			}
			if lines := strings.Split(strings.TrimRight(out, "\n"), "\n"); len(lines) != 1 {
				t.Errorf("harness %s: output has %d lines, want 1: %q", harness, len(lines), out)
			}
		}
	})
	t.Run("an unknown harness reads grammatically", func(t *testing.T) {
		fc := &uzicli.FakeClient{
			Reviews:    map[string]*apitypes.ReviewDTO{"r1": nil},
			JudgeSkips: map[string]*apitypes.JudgeSkipDTO{"r1": {Harness: "gemini", Reason: "credential_disabled", At: at}},
		}
		out, _, _ := runCLI(t, fakeEnv(fc), "review", "show", "r1")
		if !strings.Contains(out, "Judge skipped 2026-11-10: the judge's credential is disabled.") {
			t.Errorf("unexpected copy for an unknown harness: %q", out)
		}
	})
	t.Run("a pending judge outranks a stale skip", func(t *testing.T) {
		fc := &uzicli.FakeClient{
			Reviews:       map[string]*apitypes.ReviewDTO{"r1": nil},
			PendingJudges: map[string]*apitypes.PendingJudgeDTO{"r1": {State: "scheduled"}},
			JudgeSkips:    map[string]*apitypes.JudgeSkipDTO{"r1": {Harness: "codex", Reason: "no_usable_credential", At: at}},
		}
		out, _, _ := runCLI(t, fakeEnv(fc), "review", "show", "r1")
		if strings.Contains(out, "skipped") {
			t.Errorf("a pending judge must be shown instead of a skip: %q", out)
		}
	})
}

// The populated half of the pair: --json emits the pending judge with its
// server-normalized state and enqueue time, alongside a null review. This is the
// key the PRD calls out as the drop hazard — the DTO gaining the field is NOT
// enough, because runReviewShow re-serializes its own map rather than proxying the
// server body, so the field is invisible until it is named on that line.
func TestRunReviewPendingJudgeJSONEnvelope(t *testing.T) {
	enqueued := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	fc := &uzicli.FakeClient{
		Reviews:       map[string]*apitypes.ReviewDTO{"r1": nil},
		PendingJudges: map[string]*apitypes.PendingJudgeDTO{"r1": {State: "scheduled", EnqueuedAt: enqueued}},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	var env struct {
		Review       *apitypes.ReviewDTO       `json:"review"`
		PendingJudge *apitypes.PendingJudgeDTO `json:"pending_judge"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode --json envelope: %v\n%s", err, out)
	}
	if env.Review != nil {
		t.Errorf("review = %+v, want null", env.Review)
	}
	if env.PendingJudge == nil {
		t.Fatalf("--json dropped pending_judge entirely:\n%s", out)
	}
	if env.PendingJudge.State != "scheduled" || !env.PendingJudge.EnqueuedAt.Equal(enqueued) {
		t.Errorf("pending_judge = %+v, want state=scheduled enqueued_at=%s", env.PendingJudge, enqueued)
	}
}

func TestRunLogs(t *testing.T) {
	agent := "coder"
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {
			{Seq: 1, Kind: "assistant", Agent: &agent, Payload: []byte(`{"text":"hello"}`)},
			{Seq: 2, Kind: "tool", Payload: []byte(`{"name":"bash"}`)},
		},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "#1") || !strings.Contains(out, "assistant") || !strings.Contains(out, "hello") {
		t.Errorf("unexpected logs:\n%s", out)
	}
}

func TestRunLogsAfterFilter(t *testing.T) {
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {
			{Seq: 1, Kind: "assistant", Payload: []byte(`{"text":"one"}`)},
			{Seq: 2, Kind: "assistant", Payload: []byte(`{"text":"two"}`)},
		},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1", "--after", "1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if strings.Contains(out, "one") || !strings.Contains(out, "two") {
		t.Errorf("--after=1 should skip seq 1:\n%s", out)
	}
}

// TestRunLogsTail (PRD #1137 M3) covers `run logs --tail N`: it fetches the newest N
// via ONE RunLogsPage{Tail:N} (not the full-history RunLogs walk) and renders them.
func TestRunLogsTail(t *testing.T) {
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {
			{Seq: 1, Kind: "assistant", Payload: []byte(`{"text":"one"}`)},
			{Seq: 2, Kind: "assistant", Payload: []byte(`{"text":"two"}`)},
			{Seq: 3, Kind: "assistant", Payload: []byte(`{"text":"three"}`)},
		},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1", "--tail", "2")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if strings.Contains(out, "one") || !strings.Contains(out, "two") || !strings.Contains(out, "three") {
		t.Errorf("--tail 2 should show only the newest 2:\n%s", out)
	}
	if len(fc.RunLogsPageCalls) != 1 || fc.RunLogsPageCalls[0] != (uzicli.LogsPageQuery{Tail: 2}) {
		t.Errorf("RunLogsPageCalls = %+v, want exactly one {Tail:2}", fc.RunLogsPageCalls)
	}
}

// TestRunLogsTailWithAfterIsUsageError: the two flags select incompatible windows,
// so combining them is rejected before any request (ExitUsage, exit 2).
func TestRunLogsTailWithAfterIsUsageError(t *testing.T) {
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {{Seq: 1, Kind: "assistant", Payload: []byte(`{"text":"one"}`)}},
	}}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1", "--tail", "2", "--after", "1")
	if code != uzicli.ExitUsage {
		t.Fatalf("exit = %d, want ExitUsage(%d)", code, uzicli.ExitUsage)
	}
	if len(fc.RunLogsPageCalls) != 0 {
		t.Errorf("a usage error should make no page request, got %+v", fc.RunLogsPageCalls)
	}
}

// TestRunLogsNegativeTailIsUsageError: a non-positive --tail is rejected before any
// request, not silently fallen through to the full history.
func TestRunLogsNegativeTailIsUsageError(t *testing.T) {
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {{Seq: 1, Kind: "assistant", Payload: []byte(`{"text":"one"}`)}},
	}}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1", "--tail", "-5")
	if code != uzicli.ExitUsage {
		t.Fatalf("exit = %d, want ExitUsage(%d)", code, uzicli.ExitUsage)
	}
	if len(fc.RunLogsPageCalls) != 0 {
		t.Errorf("a usage error should make no page request, got %+v", fc.RunLogsPageCalls)
	}
}

// TestRunLogsTailThenFollow: with --follow, --tail N renders the newest N and then the
// drain loop continues polling from the HIGHEST tail seq (never re-fetching from 0).
func TestRunLogsTailThenFollow(t *testing.T) {
	var followAfters []int32
	fc := &uzicli.FakeClient{
		LogsByID: map[string][]apitypes.MessageDTO{
			"r1": {
				{Seq: 1, Kind: "assistant", Payload: []byte(`{"text":"one"}`)},
				{Seq: 2, Kind: "assistant", Payload: []byte(`{"text":"two"}`)},
				{Seq: 3, Kind: "assistant", Payload: []byte(`{"text":"three"}`)},
			},
		},
		// A completed run so --follow exits rather than polling forever.
		RunByID: map[string]apitypes.RunDTO{"r1": {ID: "r1", Status: "completed"}},
		// RunLogsHook drives the follow drain (RunLogsPage reads LogsByID directly and
		// is untouched by the hook), recording every `after` it is polled with.
		RunLogsHook: func(_ string, after int32) ([]apitypes.MessageDTO, error) {
			followAfters = append(followAfters, after)
			return nil, nil
		},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1", "--tail", "2", "--follow")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if strings.Contains(out, "one") || !strings.Contains(out, "two") || !strings.Contains(out, "three") {
		t.Errorf("--tail 2 --follow should print the newest 2 first:\n%s", out)
	}
	if len(fc.RunLogsPageCalls) != 1 || fc.RunLogsPageCalls[0] != (uzicli.LogsPageQuery{Tail: 2}) {
		t.Errorf("RunLogsPageCalls = %+v, want exactly one {Tail:2}", fc.RunLogsPageCalls)
	}
	if len(followAfters) == 0 {
		t.Fatal("--follow never polled RunLogs after the tail page")
	}
	for _, a := range followAfters {
		if a != 3 {
			t.Errorf("follow polled RunLogs from after=%d, want 3 (the highest tail seq) — never 0", a)
		}
	}
}

// ── PRD #99 M4: instance + label on the human line ───────────────────────────

// twoCoderLogs is the shape this milestone exists for: one lead frame with neither
// column, then two DISTINCT `coder` invocations. Before M4 the last two rows were
// byte-identical apart from their seq and payload, so `uzi run watch` could not tell
// which coder was doing what.
func twoCoderLogs() map[string][]apitypes.MessageDTO {
	lead, coder := "lead", "coder"
	instA, instB := "toolu_01AAAAAAAAAAAAAAAA3v6ptu", "toolu_01BBBBBBBBBBBBBBBB2k9xqf"
	labelA, labelB := "API wiring", "web gate UX"
	return map[string][]apitypes.MessageDTO{
		"r1": {
			{Seq: 1, Kind: "text", Agent: &lead, Payload: []byte(`{"text":"dispatching"}`)},
			{Seq: 2, Kind: "tool_use", Agent: &coder, AgentInstance: &instA, AgentLabel: &labelA, Payload: []byte(`{"name":"Edit"}`)},
			{Seq: 3, Kind: "tool_use", Agent: &coder, AgentInstance: &instB, AgentLabel: &labelB, Payload: []byte(`{"name":"Write"}`)},
		},
	}
}

// The headline requirement (Decision 10): two same-role instances must read
// DISTINCTLY in the text format. Asserted on the whole actor cell of each line, not
// on a substring floating anywhere in the output — a fragment test would pass even
// if both ids landed on one row.
func TestRunLogsDistinguishesSameRoleInstances(t *testing.T) {
	fc := &uzicli.FakeClient{LogsByID: twoCoderLogs()}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 message lines, got %d:\n%s", len(lines), out)
	}
	// The lead frame carries neither column, so its cell is the bare role: no "/"
	// short id and no " · " label. This is the legacy/pre-migration rendering.
	if strings.Contains(lines[0], "/") || strings.Contains(lines[0], " · ") {
		t.Errorf("a frame with no instance must render the bare role:\n%s", lines[0])
	}
	if !strings.Contains(lines[0], "lead") {
		t.Errorf("lead row lost its role:\n%s", lines[0])
	}
	// Both coder rows carry the role, their own short id, and their own label.
	if !strings.Contains(lines[1], "coder/3v6ptu") || !strings.Contains(lines[1], "API wiring") {
		t.Errorf("coder A row missing its instance or label:\n%s", lines[1])
	}
	if !strings.Contains(lines[2], "coder/2k9xqf") || !strings.Contains(lines[2], "web gate UX") {
		t.Errorf("coder B row missing its instance or label:\n%s", lines[2])
	}
	// …and the two rows are not each other's twin, which is the actual bug.
	if strings.Contains(lines[1], "2k9xqf") || strings.Contains(lines[2], "3v6ptu") {
		t.Errorf("the two coder invocations bled into each other:\n%s\n%s", lines[1], lines[2])
	}
}

// The short id is a TAIL, not a prefix. An SDK tool-use id begins with a constant
// `toolu_01`, so a first-N rule would render both invocations above identically —
// this pins the choice so a future "make it match shortRecID" tidy has to fail a
// test rather than silently collapse the column.
func TestShortInstanceIDUsesTheTail(t *testing.T) {
	const a = "toolu_01AAAAAAAAAAAAAAAA3v6ptu"
	const b = "toolu_01BBBBBBBBBBBBBBBB2k9xqf"
	if got := shortInstanceID(a); got != "3v6ptu" {
		t.Errorf("shortInstanceID(%q) = %q, want the last 6 runes", a, got)
	}
	if shortInstanceID(a) == shortInstanceID(b) {
		t.Errorf("two ids sharing the constant toolu_01 prefix must not collapse: %q", shortInstanceID(a))
	}
	// Shorter than the window: returned whole, never padded or panicking.
	if got := shortInstanceID("toolu_A"); got != "oolu_A" {
		t.Errorf("shortInstanceID(%q) = %q, want its 6-rune tail", "toolu_A", got)
	}
	if got := shortInstanceID("ab"); got != "ab" {
		t.Errorf("shortInstanceID(%q) = %q, want it unchanged", "ab", got)
	}
}

// --json parity is FREE (renderMessage marshals the DTO whole), but "free" is a
// claim, and an unpinned one would break the moment someone hand-rolls the JSON
// object. Agents read the FULL instance id here, never the display tail.
func TestRunLogsJSONCarriesFullInstanceAndLabel(t *testing.T) {
	fc := &uzicli.FakeClient{LogsByID: twoCoderLogs()}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 NDJSON lines, got %d:\n%s", len(lines), out)
	}
	var lead, coderA apitypes.MessageDTO
	if err := json.Unmarshal([]byte(lines[0]), &lead); err != nil {
		t.Fatalf("lead line is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &coderA); err != nil {
		t.Fatalf("coder line is not JSON: %v", err)
	}
	if lead.AgentInstance != nil || lead.AgentLabel != nil {
		t.Errorf("absent columns must stay null, got %v / %v", lead.AgentInstance, lead.AgentLabel)
	}
	if coderA.AgentInstance == nil || *coderA.AgentInstance != "toolu_01AAAAAAAAAAAAAAAA3v6ptu" {
		t.Errorf("--json must carry the FULL instance id, not the display tail: %v", coderA.AgentInstance)
	}
	if coderA.AgentLabel == nil || *coderA.AgentLabel != "API wiring" {
		t.Errorf("--json lost the label: %v", coderA.AgentLabel)
	}
	// Both keys present even when null (MessageDTO's tags are not omitempty).
	if !strings.Contains(lines[0], `"agent_instance":null`) || !strings.Contains(lines[0], `"agent_label":null`) {
		t.Errorf("NULL columns must be emitted as explicit nulls:\n%s", lines[0])
	}
}

// agent_label is FREE model-authored prose reaching a TTY — a wider class of
// untrusted than `agent`, which is a role from a fixed roster. A CSI sequence in it
// must be stripped on the human path exactly as the judge's free text is (Risk 13),
// while the visible characters survive.
//
// All THREE fields are covered, not just the label. The sanitization was real in
// code from M4 but only the label was tested, so dropping cellText from `agent` and
// from `agent_instance` each left the suite green (MEASURED at the M4 audit) — the
// worker supplies all three and none of them is trustworthy just because a healthy
// one looks like a role name.
func TestRunLogsSanitizesActorFieldsForTTY(t *testing.T) {
	const esc = "\x1b[2Jwipe" // CSI screen-clear
	inst := "toolu_01AAAAAAAAAAAAAAAA3v6ptu"
	benignRole, benignLabel := "coder", "API wiring"

	cases := []struct {
		name    string
		msg     apitypes.MessageDTO
		visible string
	}{
		{
			name:    "agent",
			msg:     apitypes.MessageDTO{Agent: ptr(esc), AgentInstance: &inst, AgentLabel: &benignLabel},
			visible: "[2Jwipe",
		},
		{
			name: "agent_instance",
			// The ESC must sit inside the LAST 6 RUNES or shortInstanceID cuts it away
			// before sanitizing ever runs, and the case proves nothing. Tail here is
			// "\x1bwipe" plus one leading A, so "wipe" is what must survive.
			msg:     apitypes.MessageDTO{Agent: &benignRole, AgentInstance: ptr("toolu_01AAAA\x1bwipe"), AgentLabel: &benignLabel},
			visible: "wipe",
		},
		{
			name:    "agent_label",
			msg:     apitypes.MessageDTO{Agent: &benignRole, AgentInstance: &inst, AgentLabel: ptr(esc)},
			visible: "[2Jwipe",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.msg
			m.Seq, m.Kind, m.Payload = 1, "text", []byte(`{}`)
			fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{"r1": {m}}}
			out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1")
			if code != uzicli.ExitOK {
				t.Fatalf("exit = %d, want 0", code)
			}
			if strings.Contains(out, "\x1b") {
				t.Errorf("an ESC in %s reached the TTY:\n%q", tc.name, out)
			}
			if !strings.Contains(out, tc.visible) {
				t.Errorf("sanitizing %s must drop the control byte only, keeping visible text:\n%s", tc.name, out)
			}
		})
	}
}

// A TAB in the actor cell keeps every invariant the code checks — `%-*s` pads in
// RUNES and a tab is one rune — while the terminal expands it to the next 8-column
// stop and walks the payload column right. That is the one way to defeat
// actorCellWidth without tripping the rune-based alignment test, so it is asserted
// on the RENDERED width, not the rune count. DEL rides along: it is outside
// sanitizeTTY's C0/C1 ranges and some terminals draw a glyph for it.
func TestRunLogsFoldsTabsAndDELInTheActorCell(t *testing.T) {
	// renderWidth expands tabs at 8-column stops, the way a terminal does.
	renderWidth := func(s string) int {
		col := 0
		for _, r := range s {
			if r == '\t' {
				col += 8 - (col % 8)
			} else {
				col++
			}
		}
		return col
	}
	role := "coder"
	inst := "toolu_01AAAAAAAAAAAAAAAA3v6ptu"
	benign, tabs, del := "API wiring", "x\t\t\t\t\t\t\t\ty", "a\x7fb"
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {
			{Seq: 1, Kind: "text", Agent: &role, AgentInstance: &inst, AgentLabel: &benign, Payload: []byte(`{"t":1}`)},
			{Seq: 2, Kind: "text", Agent: &role, AgentInstance: &inst, AgentLabel: &tabs, Payload: []byte(`{"t":2}`)},
			{Seq: 3, Kind: "text", Agent: &role, AgentInstance: &inst, AgentLabel: &del, Payload: []byte(`{"t":3}`)},
		},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got %d:\n%s", len(lines), out)
	}
	if strings.ContainsRune(out, '\t') {
		t.Errorf("a tab survived into the actor column:\n%q", out)
	}
	if strings.ContainsRune(out, 0x7f) {
		t.Errorf("a DEL survived into the actor column:\n%q", out)
	}
	// The payload starts at the same RENDERED column on every line. Before the fix
	// the stacked-tab line measured 107 here against the benign line's 58, while the
	// rune offset was a constant 58 on both.
	want := renderWidth(lines[0][:strings.Index(lines[0], `{"t":1}`)])
	for i, marker := range []string{`{"t":2}`, `{"t":3}`} {
		got := renderWidth(lines[i+1][:strings.Index(lines[i+1], marker)])
		if got != want {
			t.Errorf("line %d payload starts at rendered column %d, want %d\n%q", i+2, got, want, lines[i+1])
		}
	}
	// The fold is a space, not a deletion, and it is 1:1 — eight tabs become eight
	// spaces, so the label's word break survives while its rendered width no longer
	// depends on where the cell happens to start.
	if !strings.Contains(lines[1], "x"+strings.Repeat(" ", 8)+"y") {
		t.Errorf("each tab should fold to exactly one space:\n%q", lines[1])
	}
}

// The actor cell holds a `·` separator and a possibly non-ASCII label, and the
// payload column must start at the same RUNE offset on every line. Go's fmt pads
// `%-*s` by runes, so this passes — but pinning it guards against a future switch to
// a byte-based manual pad, written on the false belief that fmt pads by bytes.
//
// This comment used to claim such a helper had SHIPPED and that "the mutation test
// that should have caught it did not". Both halves are false, corrected at the M4
// audit: `git log --all -S padCell -- api/` finds nothing, so no commit ever carried
// it (the only hits anywhere are this PRD's prose and a commit message describing an
// uncommitted draft), and the byte-pad mutation IS killed by this very test —
// re-measured, it fails with "rune offset 51 vs 58". The guard works; the story
// attached to it did not.
//
// Rune alignment only: a CJK rune still takes two terminal columns, which this CLI
// does not model anywhere.
func TestRunLogsActorColumnAlignsAcrossMultibyteLabels(t *testing.T) {
	ascii, wide := "lead", "coder"
	inst := "toolu_01AAAAAAAAAAAAAAAA3v6ptu"
	label := "日本語" // 3 runes, 9 bytes
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {
			{Seq: 1, Kind: "text", Agent: &ascii, Payload: []byte(`{"t":1}`)},
			{Seq: 2, Kind: "text", Agent: &wide, AgentInstance: &inst, AgentLabel: &label, Payload: []byte(`{"t":2}`)},
		},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d:\n%s", len(lines), out)
	}
	// The payload starts at the same RUNE offset on both lines.
	at := func(line, want string) int { return utf8.RuneCountInString(line[:strings.Index(line, want)]) }
	if got, want := at(lines[1], `{"t":2}`), at(lines[0], `{"t":1}`); got != want {
		t.Errorf("multibyte label skewed the payload column: rune offset %d vs %d\n%s\n%s", got, want, lines[0], lines[1])
	}
	if !strings.Contains(lines[1], "· 日本語") {
		t.Errorf("the multibyte label did not survive:\n%s", lines[1])
	}
}

// An over-long label must not blow the column open; the short id — the part that
// actually disambiguates — must survive the truncation.
func TestRunLogsCapsTheActorCell(t *testing.T) {
	coder := "coder"
	inst := "toolu_01AAAAAAAAAAAAAAAA3v6ptu"
	label := strings.Repeat("x", 200)
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {{Seq: 1, Kind: "text", Agent: &coder, AgentInstance: &inst, AgentLabel: &label, Payload: []byte(`{"t":1}`)}},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	line := strings.TrimRight(out, "\n")
	if !strings.Contains(line, "coder/3v6ptu") {
		t.Errorf("truncation ate the short id, the one part that disambiguates:\n%s", line)
	}
	if !strings.Contains(line, "…") {
		t.Errorf("an over-long cell must be visibly truncated:\n%s", line)
	}
	// The whole actor cell fits its column: the payload starts right after it.
	if idx := strings.Index(line, `{"t":1}`); utf8.RuneCountInString(line[:idx]) != 6+17+actorCellWidth+1 {
		t.Errorf("actor cell overflowed its column, payload at rune %d:\n%s", utf8.RuneCountInString(line[:idx]), line)
	}
}

// Untrusted judge free text carrying ANSI escape/CSI sequences must render to the
// human TTY with the control bytes stripped (Risk 13 — no screen-clear, recolour,
// hide, or spoof). Only the C0/C1 control bytes go; visible text — including a
// multibyte codepoint whose UTF-8 bytes overlap the C1 byte range — survives,
// proving the strip is rune-wise, not byte-wise.
func TestRunReviewSanitizesHumanRender(t *testing.T) {
	const summary = "\x1b[2J\x1b[31mFAKE ERROR" // CSI screen-clear + red
	const target = "docs\u0085–end"             // C1 NEL (U+0085) + en dash (U+2013, 0xE2 0x80 0x93)
	const rationale = "before\x1b[1mafter"      // SGR bold
	fc := &uzicli.FakeClient{Reviews: map[string]*apitypes.ReviewDTO{
		"r1": {Verdict: "needs_work", Status: "complete", SummaryMd: summary,
			Recommendations: []apitypes.RecommendationDTO{
				{Category: "improve_uzi", Target: target, Confidence: "high", RationaleMd: rationale},
			}},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if strings.ContainsRune(out, 0x1b) {
		t.Errorf("human render leaked ESC (0x1b):\n%q", out)
	}
	if strings.ContainsRune(out, 0x85) {
		t.Errorf("human render leaked C1 control (U+0085):\n%q", out)
	}
	// The en dash's UTF-8 encoding contains a 0x80 byte; a byte-wise strip would
	// corrupt it, a rune-wise strip keeps "docs–end" intact.
	for _, want := range []string{"FAKE ERROR", "docs–end", "before", "after"} {
		if !strings.Contains(out, want) {
			t.Errorf("human render dropped visible text %q:\n%q", want, out)
		}
	}
}

// --json is the agent contract: it MUST NOT sanitize. The raw bytes survive the
// round-trip (encoding/json escapes the ESC byte as a \u sequence that decodes
// back to it), so a --json consumer sees exactly what the server sent.
func TestRunReviewJSONPreservesControlChars(t *testing.T) {
	const summary = "\x1b[2J\x1b[31mFAKE"
	fc := &uzicli.FakeClient{Reviews: map[string]*apitypes.ReviewDTO{
		"r1": {Verdict: "needs_work", Status: "complete", SummaryMd: summary},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "review", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	// Human render would strip the ESC; --json must instead carry it as a \u escape.
	if strings.ContainsRune(out, 0x1b) {
		t.Error("--json emitted a literal ESC byte; want it JSON-escaped, not raw")
	}
	var env struct {
		Review *apitypes.ReviewDTO `json:"review"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode --json envelope: %v\n%s", err, out)
	}
	got := "<nil review>"
	if env.Review != nil {
		got = env.Review.SummaryMd
	}
	if got != summary {
		t.Fatalf("--json must preserve raw bytes; summary_md = %q, want %q", got, summary)
	}
}

// followFake is a Client whose run flips to a terminal status after terminalAfter
// GetRun polls, so `run logs --follow` can be driven to completion
// deterministically. Every other method comes from the embedded FakeClient.
type followFake struct {
	*uzicli.FakeClient
	terminalAfter int
	getRunCalls   int
}

func (f *followFake) GetRun(_ context.Context, id string) (apitypes.RunDTO, error) {
	f.getRunCalls++
	st := "running"
	if f.getRunCalls >= f.terminalAfter {
		st = "completed"
	}
	return apitypes.RunDTO{ID: id, Status: st}, nil
}

// `run logs --follow` must terminate (exit 0) once the run reaches a terminal
// state, after draining remaining messages — not poll forever (the stated
// agent-audience footgun). A fake whose run goes terminal after 3 polls proves it
// returns rather than hanging.
func TestRunLogsFollowStopsOnTerminal(t *testing.T) {
	t.Setenv("UZI_URL", "")
	t.Setenv("UZI_TOKEN", "")
	old := logsPollInterval
	logsPollInterval = time.Millisecond
	defer func() { logsPollInterval = old }()

	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {{Seq: 1, Kind: "assistant", Payload: []byte(`{"text":"hi"}`)}},
	}}
	ff := &followFake{FakeClient: fc, terminalAfter: 3}

	var out bytes.Buffer
	env := fakeEnv(ff)
	env.Stdout = &out
	env.Stderr = &bytes.Buffer{}

	done := make(chan int, 1)
	go func() { done <- Main(env, []string{"run", "logs", "r1", "--follow"}) }()

	select {
	case code := <-done:
		if code != uzicli.ExitOK {
			t.Fatalf("--follow exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run logs --follow did not terminate on a terminal run (hung)")
	}
	if !strings.Contains(out.String(), "hi") {
		t.Errorf("--follow dropped the message before terminating:\n%s", out.String())
	}
	if ff.getRunCalls < 3 {
		t.Errorf("GetRun polled %d times, want >= 3 (should poll until terminal)", ff.getRunCalls)
	}
}

// The steer-queue table renders each follow-up's kind, body and its delivery state.
// A non-consumed input on a live run is "queued"; a consumed one is "received". The
// KIND column (PRD #634) labels a follow_up row "follow-up".
func TestRunInputsTableStates(t *testing.T) {
	consumed := time.Now().Add(-time.Minute)
	queued := "please add a test"
	delivered := "and fix the lint"
	fc := &uzicli.FakeClient{
		RunByID: map[string]apitypes.RunDTO{"r1": {ID: "r1", Status: "running", Kind: "issue"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"r1": {
			{ID: 2, Kind: "follow_up", Body: &delivered, CreatedAt: time.Now().Add(-30 * time.Second), ConsumedAt: &consumed, InclusionReported: true},
			{ID: 1, Kind: "follow_up", Body: &queued, CreatedAt: time.Now().Add(-2 * time.Minute)},
		}},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	for _, want := range []string{"KIND", "BODY", "STATE", "AGE", "follow-up", queued, "queued", delivered, "received"} {
		if !strings.Contains(out, want) {
			t.Errorf("inputs table missing %q:\n%s", want, out)
		}
	}
}

// PRD #634: the steer queue now also lists operator scope directives (kind='scope'),
// whose state IS their disposition — a scope row is never consumed. An applied ceiling
// reads "applied (finalized at the ceiling)"; a still-pending ceiling (NULL disposition
// on a live run) reads "active (scope ceiling set)". A follow_up sharing the queue keeps
// its consumed_at-derived state unchanged.
func TestRunInputsScopeDisposition(t *testing.T) {
	applied := "applied"
	appliedBody := "3"
	pendingBody := "5"
	followBody := "please add a test"
	fc := &uzicli.FakeClient{
		RunByID: map[string]apitypes.RunDTO{"r1": {ID: "r1", Status: "running", Kind: "issue"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"r1": {
			{ID: 3, Kind: "scope", Body: &pendingBody, CreatedAt: time.Now().Add(-10 * time.Second)},
			{ID: 2, Kind: "scope", Body: &appliedBody, CreatedAt: time.Now().Add(-time.Minute), Disposition: &applied},
			{ID: 1, Kind: "follow_up", Body: &followBody, CreatedAt: time.Now().Add(-2 * time.Minute)},
		}},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	for _, want := range []string{
		"scope", "applied (finalized at the ceiling)", "active (scope ceiling set)",
		"follow-up", "queued",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("inputs table missing %q:\n%s", want, out)
		}
	}
}

// PRD #634: `run scope --through N` submits a kind='scope' input whose body is N as a
// decimal string (the server parses + clamps it); a missing --through is a usage error.
func TestRunScopeSubmit(t *testing.T) {
	// inputOutcome carries a dedicated scope line (PRD #634 M3 P3a) so the confirmation
	// is not the generic "input submitted".
	if got := inputOutcome(kindScope, false); got != "scope directive sent" {
		t.Errorf("inputOutcome(kindScope,false) = %q, want %q", got, "scope directive sent")
	}

	fc := &uzicli.FakeClient{}
	out, errOut, code := runCLI(t, fakeEnv(fc), "run", "scope", "r1", "--through", "3")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if fc.LastInputKind != "scope" || fc.LastInputBody != "3" {
		t.Errorf("submitted kind/body = %q/%q, want scope/3", fc.LastInputKind, fc.LastInputBody)
	}
	if !strings.Contains(out, "scope directive sent") {
		t.Errorf("scope confirmation should read %q, got:\n%s", "scope directive sent", out)
	}
	if !strings.Contains(errOut, "uzi run inputs r1") {
		t.Errorf("scope confirmation should point at `uzi run inputs`, got:\n%s", errOut)
	}

	missing := &uzicli.FakeClient{}
	if _, _, code := runCLI(t, fakeEnv(missing), "run", "scope", "r1"); code != uzicli.ExitUsage {
		t.Fatalf("missing --through: exit = %d, want %d (usage)", code, uzicli.ExitUsage)
	}
	if missing.LastInputKind != "" {
		t.Errorf("a usage error must not submit an input, got kind %q", missing.LastInputKind)
	}
}

// --json emits the raw DTO list (id/body/created_at/consumed_at/applied_at/included_at/inclusion_reported); state is
// derived by the agent from these fields, so the CLI does NOT fetch the run in
// --json mode — proven here by the absence of any RunByID entry.
func TestRunInputsJSON(t *testing.T) {
	body := "queued msg"
	fc := &uzicli.FakeClient{InputsByID: map[string][]apitypes.SteerInputDTO{
		"r1": {{ID: 7, Body: &body, CreatedAt: time.Now()}},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"id": 7`) || !strings.Contains(out, `"consumed_at": null`) {
		t.Errorf("--json did not emit the raw DTO list:\n%s", out)
	}
}

// GET /inputs is owner-only (Decision 8): the caller reads its OWN run's queue,
// but another owner's run (absent from the fake, as the server 404s a non-owner)
// is exit 4 — never another user's steer text.
func TestRunInputsOwn200Foreign404(t *testing.T) {
	body := "mine"
	fc := &uzicli.FakeClient{InputsByID: map[string][]apitypes.SteerInputDTO{
		"mine": {{ID: 1, Body: &body, CreatedAt: time.Now()}},
	}}
	if _, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "mine", "--json"); code != uzicli.ExitOK {
		t.Fatalf("own run: exit = %d, want 0", code)
	}
	if _, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "someone-else"); code != uzicli.ExitNotFound {
		t.Fatalf("foreign run: exit = %d, want %d (not found)", code, uzicli.ExitNotFound)
	}
}

// The gate and terminal nuances (Decision 7) render when the run's status is
// known: a follow-up received at a plan gate reads "received (waits for approval)";
// an unconsumed one on a terminal run reads "not delivered".
func TestRunInputsGateAndTerminalStates(t *testing.T) {
	consumed := time.Now().Add(-time.Minute)
	atGate := "approve me"
	stranded := "too late"
	gate := &uzicli.FakeClient{
		RunByID:    map[string]apitypes.RunDTO{"g": {ID: "g", Status: "awaiting_approval", Kind: "issue"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"g": {{ID: 1, Body: &atGate, CreatedAt: time.Now(), ConsumedAt: &consumed, InclusionReported: true}}},
	}
	out, _, code := runCLI(t, fakeEnv(gate), "run", "inputs", "g")
	if code != uzicli.ExitOK {
		t.Fatalf("gate: exit = %d, want 0", code)
	}
	if !strings.Contains(out, "received (waits for approval)") {
		t.Errorf("gate state missing the approval nuance:\n%s", out)
	}
	term := &uzicli.FakeClient{
		RunByID:    map[string]apitypes.RunDTO{"t": {ID: "t", Status: "completed", Kind: "issue"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"t": {{ID: 1, Body: &stranded, CreatedAt: time.Now()}}},
	}
	out, _, code = runCLI(t, fakeEnv(term), "run", "inputs", "t")
	if code != uzicli.ExitOK {
		t.Fatalf("terminal: exit = %d, want 0", code)
	}
	if !strings.Contains(out, "not delivered (run finished)") {
		t.Errorf("terminal state missing 'not delivered':\n%s", out)
	}
}

// The chat caveat (N3) prints to stderr ONLY for a chat run (whose queue lists
// every chat turn); an issue run's output stays clean.
func TestRunInputsChatCaveatNote(t *testing.T) {
	body := "first turn"
	chat := &uzicli.FakeClient{
		RunByID:    map[string]apitypes.RunDTO{"c": {ID: "c", Status: "running", Kind: "chat"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"c": {{ID: 1, Body: &body, CreatedAt: time.Now()}}},
	}
	if _, errOut, code := runCLI(t, fakeEnv(chat), "run", "inputs", "c"); code != uzicli.ExitOK || !strings.Contains(errOut, "chat run") {
		t.Fatalf("chat run: exit=%d, stderr=%q — want exit 0 with the chat caveat", code, errOut)
	}
	issue := &uzicli.FakeClient{
		RunByID:    map[string]apitypes.RunDTO{"i": {ID: "i", Status: "running", Kind: "issue"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"i": {{ID: 1, Body: &body, CreatedAt: time.Now()}}},
	}
	if _, errOut, _ := runCLI(t, fakeEnv(issue), "run", "inputs", "i"); strings.Contains(errOut, "chat run") {
		t.Errorf("issue run must NOT print the chat caveat:\n%s", errOut)
	}
}

// An empty queue renders the header row and exits 0 without fetching the run
// (no RunByID entry present), proving the empty-queue fast path.
func TestRunInputsEmpty(t *testing.T) {
	fc := &uzicli.FakeClient{InputsByID: map[string][]apitypes.SteerInputDTO{"r1": {}}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "BODY") {
		t.Errorf("empty queue should still render the header row:\n%s", out)
	}
}

func TestAdminAuthErrorExit3(t *testing.T) {
	fc := &uzicli.FakeClient{Err: uzicli.Exitf(uzicli.ExitAuth, "admin scope required")}
	_, _, code := runCLI(t, fakeEnv(fc), "admin", "users")
	if code != uzicli.ExitAuth {
		t.Fatalf("exit = %d, want %d (auth)", code, uzicli.ExitAuth)
	}
}

// The read-only agent-source leaves call the client and render the config / status
// projections. `get` shows the config (including credential_configured but never the
// value); `status` shows the sync status + staged pending flag. Both are GET-only:
// there is no sync/apply/config write verb (ADR 0602).
func TestAdminAgentSourceGetAndStatus(t *testing.T) {
	fc := &uzicli.FakeClient{AgentSourceV: apitypes.AgentSourceDTO{
		Config: apitypes.AgentSourceConfigDTO{
			URL:                  "https://git.example/roles.git",
			Ref:                  "main",
			Enabled:              true,
			Interval:             "1h0m0s",
			CredentialConfigured: true,
		},
		Status: apitypes.AgentSourceStatusDTO{
			LastSyncStatus: "ok",
			LastSyncSHA:    "deadbeef",
			LastAppliedSHA: "cafef00d",
		},
		Staged: &apitypes.AgentSourceStagedDTO{
			FetchedSHA: "deadbeef",
			Counts:     apitypes.AgentSourceCountsDTO{Staged: 3, Changed: 2, Failed: 1},
			Pending:    true,
		},
	}}

	// get: config projection, credential presence without the value.
	out, _, code := runCLI(t, fakeEnv(fc), "admin", "agent-source", "get")
	if code != uzicli.ExitOK {
		t.Fatalf("get exit = %d, want 0", code)
	}
	if !strings.Contains(out, "https://git.example/roles.git") || !strings.Contains(out, "credential_configured") {
		t.Errorf("get output missing config fields:\n%s", out)
	}

	// status: sync status + staged pending flag.
	out, _, code = runCLI(t, fakeEnv(fc), "admin", "agent-source", "status")
	if code != uzicli.ExitOK {
		t.Fatalf("status exit = %d, want 0", code)
	}
	if !strings.Contains(out, "pending") || !strings.Contains(out, "deadbeef") {
		t.Errorf("status output missing status fields:\n%s", out)
	}

	// get --json emits the config sub-object.
	out, _, code = runCLI(t, fakeEnv(fc), "admin", "agent-source", "get", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("get --json exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"credential_configured": true`) {
		t.Errorf("get --json missing credential_configured:\n%s", out)
	}

	// The parent group is a container — it has no RunE, so both leaves exist under it.
	admin := findCmd(newRootCmd(fakeEnv(fc)), "admin")
	group := findCmd(admin, "agent-source")
	if group == nil {
		t.Fatal("missing `admin agent-source` group")
	}
	if group.RunE != nil || group.Run != nil {
		t.Error("`admin agent-source` must be a container group with no RunE")
	}
	if len(group.Commands()) != 2 {
		t.Errorf("`admin agent-source` must retain only the read-only get/status leaves, got %v", group.Commands())
	}
	for _, leaf := range []string{"get", "status"} {
		if findCmd(group, leaf) == nil {
			t.Errorf("missing `admin agent-source %s` subcommand", leaf)
		}
	}
}

// Status displays the server's stored update projection, including an explicit false,
// without adding a CLI update-check or apply action.
func TestAdminAgentSourceStatusUpdateProjection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available bool
		latest    string
	}{
		{"newer tag", true, "v1.10.0"},
		{"current tag", false, "v1.10.0"},
		{"no remote facts", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := apitypes.AgentSourceDTO{
				Status: apitypes.AgentSourceStatusDTO{
					LastSyncStatus: "ok", LastAppliedSHA: "cafef00d",
					UpdateAvailable: tc.available, LatestRef: tc.latest,
				},
				Staged: &apitypes.AgentSourceStagedDTO{
					FetchedSHA: "deadbeef", Pending: true,
					Counts: apitypes.AgentSourceCountsDTO{Staged: 3, Changed: 2, Failed: 1},
				},
			}
			fc := &uzicli.FakeClient{AgentSourceV: source}
			out, _, code := runCLI(t, fakeEnv(fc), "admin", "agent-source", "status", "--no-color")
			if code != uzicli.ExitOK {
				t.Fatalf("status exit = %d, want 0", code)
			}
			rows := map[string]string{}
			for _, line := range strings.Split(out, "\n") {
				fields := strings.Fields(line)
				if len(fields) == 2 {
					rows[fields[0]] = fields[1]
				}
			}
			wantAvailable := "false"
			if tc.available {
				wantAvailable = "true"
			}
			for field, want := range map[string]string{
				"update_available": wantAvailable, "last_applied_sha": "cafef00d",
				"pending": "true", "staged": "3", "changed": "2", "failed": "1",
			} {
				if rows[field] != want {
					t.Errorf("%s = %q, want %q:\n%s", field, rows[field], want, out)
				}
			}
			if tc.latest == "" {
				if _, exists := rows["latest_ref"]; exists {
					t.Errorf("absent latest tag rendered a latest_ref row:\n%s", out)
				}
			} else if rows["latest_ref"] != tc.latest {
				t.Errorf("latest_ref = %q, want %q", rows["latest_ref"], tc.latest)
			}

			out, _, code = runCLI(t, fakeEnv(fc), "admin", "agent-source", "status", "--json")
			if code != uzicli.ExitOK {
				t.Fatalf("status --json exit = %d, want 0", code)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("invalid status JSON: %v\n%s", err, out)
			}
			if len(got) != 2 || got["status"] == nil || got["staged"] == nil {
				t.Fatalf("status JSON must retain only status/staged projections: %s", out)
			}
			var status map[string]json.RawMessage
			if err := json.Unmarshal(got["status"], &status); err != nil {
				t.Fatal(err)
			}
			if string(status["update_available"]) != wantAvailable {
				t.Errorf("JSON update_available = %s, want %s", status["update_available"], wantAvailable)
			}
			var latest string
			if raw, exists := status["latest_ref"]; exists {
				if err := json.Unmarshal(raw, &latest); err != nil {
					t.Fatal(err)
				}
			}
			if latest != tc.latest {
				t.Errorf("JSON latest_ref = %q, want %q", latest, tc.latest)
			}
			var staged apitypes.AgentSourceStagedDTO
			if err := json.Unmarshal(got["staged"], &staged); err != nil {
				t.Fatal(err)
			}
			if staged.FetchedSHA != "deadbeef" || !staged.Pending || staged.Counts != source.Staged.Counts {
				t.Errorf("JSON staged projection changed: %+v", staged)
			}
		})
	}
}

func TestUnknownCommandExit2(t *testing.T) {
	_, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "bogus")
	if code != uzicli.ExitUsage {
		t.Fatalf("exit = %d, want %d (usage)", code, uzicli.ExitUsage)
	}
}

func TestUnknownFlagExit2(t *testing.T) {
	_, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "run", "list", "--nope")
	if code != uzicli.ExitUsage {
		t.Fatalf("exit = %d, want %d (usage)", code, uzicli.ExitUsage)
	}
}

// Every verb is now wired (M9 landed the last stubs: worker rm, skill
// status/install). `skill status` runs against a temp home and succeeds.
func TestSkillStatusRuns(t *testing.T) {
	env := fakeEnv(&uzicli.FakeClient{})
	env.SkillHome = t.TempDir()
	out, _, code := runCLI(t, env, "skill", "status")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "INSTALLED") {
		t.Errorf("skill status output missing INSTALLED:\n%s", out)
	}
}

func TestVersion(t *testing.T) {
	out, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "version")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, version) {
		t.Errorf("version output %q missing %q", out, version)
	}
}

// ptr is a local test helper: MessageDTO's string fields are pointers, and the
// table cases above need per-case literals rather than shared addressable vars.
func ptr(s string) *string { return &s }

// --json must be BYTE-EXACT: the human path's sanitize-and-fold is a TTY concern,
// and an agent decoding NDJSON needs the label the worker actually stored. JSON's
// own encoder escapes control bytes structurally, so nothing is unsafe about
// emitting them — sanitizing here would silently corrupt the payload instead.
//
// This was untested until the M4 audit: the existing --json test used a benign
// label, so moving compactText into the FormatJSON branch left the suite green
// (MEASURED). The fixture therefore carries a control byte, a tab and a DEL —
// exactly the three the human cell now folds — so the two paths cannot drift into
// agreement by accident.
func TestRunLogsJSONKeepsAgentLabelByteExact(t *testing.T) {
	raw := "wipe\x1b[2J\ttabbed\x7fdel"
	role := "coder"
	inst := "toolu_01AAAAAAAAAAAAAAAA3v6ptu"
	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {{Seq: 1, Kind: "text", Agent: &role, AgentInstance: &inst, AgentLabel: &raw, Payload: []byte(`{}`)}},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "logs", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	var got apitypes.MessageDTO
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &got); err != nil {
		t.Fatalf("unmarshal NDJSON line: %v\n%s", err, out)
	}
	if got.AgentLabel == nil || *got.AgentLabel != raw {
		t.Errorf("--json altered agent_label:\n got %q\nwant %q", derefOr(got.AgentLabel), raw)
	}
	// The full instance id rides the JSON, never the display tail.
	if got.AgentInstance == nil || *got.AgentInstance != inst {
		t.Errorf("--json must carry the FULL instance id, got %q", derefOr(got.AgentInstance))
	}
}

// capCell slices RUNES, not bytes: a byte slice through a multibyte codepoint emits
// invalid UTF-8, the house trap this repo has hit before (cli_auth_flow.go:148
// spells it out, and PRD #99's server-side cap was written against the same one).
// Untested until the M4 audit — making capCell byte-slice left the suite green.
func TestActorCellCapsOnRuneBoundaries(t *testing.T) {
	role := "coder"
	long := strings.Repeat("あ", 200) // 200 runes, 600 bytes
	cell := actorCell(apitypes.MessageDTO{Agent: &role, AgentLabel: &long})
	if !utf8.ValidString(cell) {
		t.Errorf("capping split a multibyte rune, emitting invalid UTF-8: %q", cell)
	}
	if n := utf8.RuneCountInString(cell); n != actorCellWidth {
		t.Errorf("capped cell is %d runes, want exactly %d: %q", n, actorCellWidth, cell)
	}
	if !strings.HasSuffix(cell, "…") {
		t.Errorf("a capped cell should end with the ellipsis: %q", cell)
	}
}

// derefOr renders a *string for a %q error message without panicking on nil.
func derefOr(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// PRD #108 M9b. docs/run-auto-stopped.md's first remedy for an auto-stopped run is
// "check the worker's version" — v0.10.1+ isolates a poisoned message itself, so an
// upgrade is the real fix. The web has shown it since PRD #42; the CLI did not, so
// the page shipped a remedy one of its two audiences could not follow.
func TestWorkerListShowsVersion(t *testing.T) {
	v := "v0.10.1"
	fc := &uzicli.FakeClient{Workers: []apitypes.WorkerDTO{
		{ID: "w1", Name: "alpha", Status: "online", Version: &v},
		{ID: "w2", Name: "beta", Status: "offline"}, // never registered a version
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "worker", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "VERSION") || !strings.Contains(out, v) {
		t.Fatalf("worker list does not surface the version, so the doc's first remedy is unfollowable from the CLI:\n%s", out)
	}
	if !strings.Contains(out, "-") {
		t.Errorf("a worker that never registered a version should render \"-\", not an empty cell:\n%s", out)
	}
}

// Issue #124: `version` is worker self-reported and Printer.Table Fprintln's cells through
// a tabwriter with no scrub of its own, so this was the ONE free-text sink in the CLI not
// routed through sanitizeTTY while every other one is. A bidi override here reorders a
// fleet-list row in an operator's terminal.
func TestWorkerListSanitizesVersion(t *testing.T) {
	spoof := "0.11\u202e.0\u200b"
	onlyFormat := "\u202e\u200b"
	fc := &uzicli.FakeClient{Workers: []apitypes.WorkerDTO{
		{ID: "w1", Name: "alpha", Status: "online", Version: &spoof},
		{ID: "w2", Name: "beta", Status: "online", Version: &onlyFormat},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "worker", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	for _, r := range out {
		if unicode.In(r, unicode.Cf) {
			t.Errorf("%U reached the terminal in a worker-list row:\n%s", r, out)
		}
	}
	if !strings.Contains(out, "0.11.0") {
		t.Errorf("the version must still be readable once stripped:\n%s", out)
	}
	// A version that is NOTHING but format characters compacts to "" and must still read
	// as the placeholder, not as a blank cell — which is why the sanitize runs before the
	// strOr fallback rather than after it.
	//
	// Asserted on beta's VERSION CELL, not on the whole output. `strings.Contains(out, "-")`
	// looks like it guards this and cannot fail: upgradeCell returns "-" for an empty
	// UpgradeStatus (worker.go), which BOTH fixture workers have, so the UPGRADE column
	// satisfies it whatever VERSION renders. Measured — with the placeholder removed
	// entirely, so an all-Cf version renders a blank cell, that assertion stayed green.
	// Columns are ID NAME STATUS UPTIME VERSION UPGRADE TOKEN RUNS LARGEST RUN OUTBOX. TOKEN is
	// empty for both fixtures so strings.Fields drops it, while RUNS, LARGEST RUN and OUTBOX all
	// render "-" (no reported runs, PRD #1390 M2c; no run sizes, PRD #1809 M6; no outbox, PRD
	// #1391 M5) and SURVIVE — so a healthy row has NINE fields and a blank VERSION would collapse
	// it to eight, which the length check
	// catches. Both workers are online with a nil OnlineSince, so their UPTIME cell renders "-"
	// (PRD #251) and VERSION sits at index 4.
	var betaRow []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[1] == "beta" {
			betaRow = f
			break
		}
	}
	if betaRow == nil {
		t.Fatalf("no row for worker beta:\n%s", out)
	}
	// SIZE ("-" for these kind-less fixtures) sits before UPTIME, so VERSION is at index 5 of 12.
	if len(betaRow) != 12 || betaRow[5] != "-" {
		t.Errorf("an all-format-character version must render \"-\" in the VERSION cell, got %q:\n%s", betaRow, out)
	}
}

// PRD #113 M5: the UPGRADE column. `uzi worker list` is a first-class second consumer of
// the same DTO the web badge reads, so a worker that is failing an upgrade must be visible
// here too — the CLI is where an operator already is when a run stalls.
func TestWorkerListShowsUpgradeStatus(t *testing.T) {
	v := "0.11.0"
	cur := "0.11.7"
	fc := &uzicli.FakeClient{Workers: []apitypes.WorkerDTO{
		{ID: "w1", Name: "behind", Status: "online", Version: &v, UpgradeStatus: "outdated", UpgradeTarget: "0.11.7"},
		{ID: "w2", Name: "broken", Status: "offline", Version: &v, UpgradeStatus: "upgrade_failed", UpgradeTarget: "0.11.7"},
		{ID: "w3", Name: "fine", Status: "online", Version: &cur, UpgradeStatus: "up_to_date", UpgradeTarget: "0.11.7"},
		{ID: "w4", Name: "local", Status: "online", UpgradeStatus: "unknown"},
	}}
	out, _, code := runCLI(t, fakeEnv(fc), "worker", "list")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "ROLL") {
		t.Fatalf("no UPGRADE column:\n%s", out)
	}
	for _, want := range []string{"outdated", "FAILED", "up to date"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not contain %q:\n%s", want, out)
		}
	}
	// `unknown` renders as "-", not as the word. An unstamped local build, an
	// unparseable report and a `dev` control plane all classify unknown, and none is a
	// finding — a column of "unknown" in front of every local developer trains them to
	// ignore this column entirely.
	if strings.Contains(out, "unknown") {
		t.Errorf("the unknown state rendered as the word rather than \"-\":\n%s", out)
	}
}

// parkFake walks a run through a scripted status sequence, one step per GetRun poll,
// repeating the last entry forever. It exists because the park behaviour under test is
// about TRANSITIONS — the notice fires on the edge into a park and again on the edge
// out — and a fake with a single status cannot express an edge at all.
type parkFake struct {
	*uzicli.FakeClient
	statuses []string
	calls    int
}

func (f *parkFake) GetRun(_ context.Context, id string) (apitypes.RunDTO, error) {
	i := f.calls
	f.calls++
	if i >= len(f.statuses) {
		i = len(f.statuses) - 1
	}
	retry := time.Now().Add(90 * time.Minute)
	rlt := "five_hour"
	return apitypes.RunDTO{
		ID: id, Status: f.statuses[i],
		RetryNotBefore: &retry, RateLimitType: &rlt, LimitWaitCount: 1,
	}, nil
}

// `uzi run logs --follow` must RIDE OUT a usage-limit park rather than exiting, and must
// say why it has gone quiet (PRD #35).
//
// Three properties, and the reason each is here:
//
//   - It does not exit. limit_wait is absent from terminalRunStatuses, so the loop keeps
//     polling. Exiting would truncate the capture mid-run on a run that completes
//     normally hours later — the failure this milestone exists to prevent.
//   - The notice fires ONCE per park, on the edge. The loop re-polls every 2s and a park
//     lasts hours, so a notice keyed on the status rather than the transition would emit
//     thousands of identical lines into an agent's stderr.
//   - The notices go to STDERR. Stdout is the Printer's, and `--json` streams NDJSON
//     there for an agent to parse line by line; a human-readable line on that stream
//     would corrupt the contract.
func TestRunLogsFollowRidesOutALimitWaitPark(t *testing.T) {
	t.Setenv("UZI_URL", "")
	t.Setenv("UZI_TOKEN", "")
	old := logsPollInterval
	logsPollInterval = time.Millisecond
	defer func() { logsPollInterval = old }()

	fc := &uzicli.FakeClient{LogsByID: map[string][]apitypes.MessageDTO{
		"r1": {{Seq: 1, Kind: "assistant", Payload: []byte(`{"text":"hi"}`)}},
	}}
	// 🔴 THE RESUMED STATUS CARRIES A NEWLINE, and the fake is the only place it can
	// come from — which is the point. runs_status_check makes this unreachable through
	// the API today, and the renderer's safety must not depend on a guarantee made in
	// another package (the same argument the ANTHROPIC_TOKEN test makes at length).
	// sanitizeTTY spares "\n"; only cellText folds it. With the weaker helper the
	// injected text lands on its own stderr line.
	pf := &parkFake{FakeClient: fc, statuses: []string{
		"running",
		"limit_wait", "limit_wait", "limit_wait", // one park, three polls
		"running\nINJECTED",
		"completed",
	}}

	var out, errBuf bytes.Buffer
	env := fakeEnv(pf)
	env.Stdout = &out
	env.Stderr = &errBuf

	done := make(chan int, 1)
	go func() { done <- Main(env, []string{"run", "logs", "r1", "--follow"}) }()

	select {
	case code := <-done:
		if code != uzicli.ExitOK {
			t.Fatalf("--follow exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run logs --follow hung; it must ride out a park and then terminate when the run completes")
	}

	// It got PAST the park rather than stopping in it: the completed status is only
	// reachable at poll 6.
	if pf.calls < 6 {
		t.Errorf("GetRun polled %d times, want >= 6 — --follow exited during the park instead of riding it out", pf.calls)
	}

	stderr := errBuf.String()
	// PRD #1190 D13: the park notice now reads "waiting: usage limit …" (reworded
	// from "paused:"), so the one-shot edge notice is counted by that distinctive prefix.
	if n := strings.Count(stderr, "waiting: usage limit"); n != 1 {
		t.Errorf("park notice appeared %d times, want exactly 1 — it must fire on the EDGE into the park, not on every poll of a park that lasts hours:\n%s", n, stderr)
	}
	if !strings.Contains(stderr, "five_hour") || !strings.Contains(stderr, "resumes in") {
		t.Errorf("the park notice must say which window and when it resumes, got:\n%s", stderr)
	}
	if !strings.Contains(stderr, "resumed") {
		t.Errorf("no notice on the way OUT of the park; a user told the run paused must be told it restarted, got:\n%s", stderr)
	}

	// The discriminator for cellText over sanitizeTTY on the resumed branch.
	if strings.Contains(stderr, "\nINJECTED") {
		t.Errorf("a newline in the run status injected a line onto stderr — the resumed notice must fold it (cellText), not spare it (sanitizeTTY), got:\n%q", stderr)
	}
	if !strings.Contains(stderr, "running INJECTED") {
		t.Errorf("the folded status lost its text entirely, got:\n%q", stderr)
	}

	// Stdout stays the message stream and nothing else.
	if !strings.Contains(out.String(), "hi") {
		t.Errorf("--follow dropped the message:\n%s", out.String())
	}
	if strings.Contains(out.String(), "paused") || strings.Contains(out.String(), "resumed") {
		t.Errorf("a park notice reached STDOUT, which is the --json NDJSON stream an agent parses line by line:\n%s", out.String())
	}
}

// TestRunCreateWaitOnLimitIsTriState is the whole point of the flag, and the case that
// makes it more than a switch: OMITTING it must send NOTHING, so the server stamps the
// run from the owner's Settings default (PRD #35 Decision 7, and the requirement
// specs/human.md states as "wait_on_limit on run creation for CLI/API callers").
//
// The fake keeps the POINTER, so all three states are distinguishable here. A bool
// capture would collapse the first two rows into one and the test would pass against
// exactly the implementation it exists to reject.
func TestRunCreateWaitOnLimitIsTriState(t *testing.T) {
	t.Setenv("UZI_URL", "")
	t.Setenv("UZI_TOKEN", "")

	run := func(t *testing.T, extra ...string) *uzicli.FakeClient {
		t.Helper()
		fc := &uzicli.FakeClient{CreatedRun: apitypes.RunDTO{ID: "r1", Kind: "issue", Status: "queued"}}
		env := fakeEnv(fc)
		env.Stdout = &bytes.Buffer{}
		env.Stderr = &bytes.Buffer{}
		args := append([]string{"run", "create", "--repo", "p1", "--issue", "42"}, extra...)
		if code := Main(env, args); code != uzicli.ExitOK {
			t.Fatalf("run create %v exit = %d, want 0", extra, code)
		}
		return fc
	}

	// 🔴 THE ROW THAT MATTERS. The flag is DEFINED with a default of false, so GetBool
	// returns false here — identical to an explicit --wait-on-limit=false. Passing that
	// through would send "wait_on_limit": false on every CLI-created run and silently
	// override the user's own Settings default. Only Changed() separates them.
	if got := run(t).LastCreateWaitOnLimit; got != nil {
		t.Errorf("omitting --wait-on-limit sent %v, want nil — an absent flag must send NO key so the server inherits the user's Settings default; sending false here silently opts every CLI-created run out", *got)
	}

	if got := run(t, "--wait-on-limit").LastCreateWaitOnLimit; got == nil || !*got {
		t.Errorf("--wait-on-limit sent %v, want an explicit true", got)
	}

	// Explicit false is a DIFFERENT statement from absent: "this run, specifically, must
	// not park", overriding a default that is on.
	if got := run(t, "--wait-on-limit=false").LastCreateWaitOnLimit; got == nil || *got {
		t.Errorf("--wait-on-limit=false sent %v, want an explicit false — it must override a user default of true, not fall back to it", got)
	}

	// The repo/issue arguments still ride through unchanged.
	fc := run(t, "--wait-on-limit")
	if fc.LastCreateRepoID != "p1" || fc.LastCreateIssueIID != 42 {
		t.Errorf("create sent repo=%q issue=%d, want p1/42", fc.LastCreateRepoID, fc.LastCreateIssueIID)
	}
}

// TestRunCreateMrReworkIsTriState mirrors TestRunCreateWaitOnLimitIsTriState for the
// per-run MR-rework override (PRD #841 M3): OMITTING --mr-rework must send NOTHING so the
// server inherits the account default; --mr-rework sends explicit true; --mr-rework=false
// sends explicit false. The fake keeps the POINTER so all three states are distinguishable
// — a bool capture would collapse absent and explicit-false into one and pass against the
// exact regression the Changed() guard exists to reject.
func TestRunCreateMrReworkIsTriState(t *testing.T) {
	t.Setenv("UZI_URL", "")
	t.Setenv("UZI_TOKEN", "")

	run := func(t *testing.T, extra ...string) *uzicli.FakeClient {
		t.Helper()
		fc := &uzicli.FakeClient{CreatedRun: apitypes.RunDTO{ID: "r1", Kind: "issue", Status: "queued"}}
		env := fakeEnv(fc)
		env.Stdout = &bytes.Buffer{}
		env.Stderr = &bytes.Buffer{}
		args := append([]string{"run", "create", "--repo", "p1", "--issue", "42"}, extra...)
		if code := Main(env, args); code != uzicli.ExitOK {
			t.Fatalf("run create %v exit = %d, want 0", extra, code)
		}
		return fc
	}

	// Absent flag → nil (inherit the account default), NOT the flag's false default.
	if got := run(t).LastCreateMrRework; got != nil {
		t.Errorf("omitting --mr-rework sent %v, want nil — an absent flag must send NO key so the server inherits the account default; sending false here silently opts every CLI-created run out of auto-rework", *got)
	}
	if got := run(t, "--mr-rework").LastCreateMrRework; got == nil || !*got {
		t.Errorf("--mr-rework sent %v, want an explicit true", got)
	}
	if got := run(t, "--mr-rework=false").LastCreateMrRework; got == nil || *got {
		t.Errorf("--mr-rework=false sent %v, want an explicit false — it must override an account default of on, not fall back to it", got)
	}
}

// TestRunCreateForceThreadsThrough covers the --force flag (issue #856). Unlike the
// tri-state flags, force is a plain bool: omitting it forwards false (respect the open-MR
// guard, the default), and --force forwards true (bypass ONLY the open-MR guard). It proves
// the CLI resolves the flag to the value the client's wire test then maps onto the body.
func TestRunCreateForceThreadsThrough(t *testing.T) {
	t.Setenv("UZI_URL", "")
	t.Setenv("UZI_TOKEN", "")

	run := func(t *testing.T, extra ...string) *uzicli.FakeClient {
		t.Helper()
		fc := &uzicli.FakeClient{CreatedRun: apitypes.RunDTO{ID: "r1", Kind: "issue", Status: "queued"}}
		env := fakeEnv(fc)
		env.Stdout = &bytes.Buffer{}
		env.Stderr = &bytes.Buffer{}
		args := append([]string{"run", "create", "--repo", "p1", "--issue", "42"}, extra...)
		if code := Main(env, args); code != uzicli.ExitOK {
			t.Fatalf("run create %v exit = %d, want 0", extra, code)
		}
		return fc
	}

	if got := run(t).LastCreateForce; got {
		t.Errorf("omitting --force forwarded true, want false — a plain create must respect the open-MR guard")
	}
	if got := run(t, "--force").LastCreateForce; !got {
		t.Errorf("--force forwarded false, want true — it must ask the server to bypass the open-MR guard")
	}
}

// TestRunMrReworkVerb covers `uzi run mr-rework <id>` (PRD #841 M3, acceptance #1). The
// verb is tri-state: a bare invocation and --enabled send true, --enabled=false sends
// false, and --clear sends nil (clear the override back to inherit). --clear together with
// an explicit --enabled is a usage error.
func TestRunMrReworkVerb(t *testing.T) {
	run := func(t *testing.T, extra ...string) *uzicli.FakeClient {
		t.Helper()
		fc := &uzicli.FakeClient{MrReworkRun: apitypes.RunDTO{ID: "r1", Kind: "issue", Status: "completed"}}
		args := append([]string{"run", "mr-rework", "r1"}, extra...)
		_, _, code := runCLI(t, fakeEnv(fc), args...)
		if code != uzicli.ExitOK {
			t.Fatalf("run mr-rework %v exit = %d, want 0", extra, code)
		}
		if fc.LastMrReworkRunID != "r1" {
			t.Errorf("targeted run %q, want r1", fc.LastMrReworkRunID)
		}
		return fc
	}

	// PRD acceptance #1: `--enabled=false` must send an explicit false.
	if got := run(t, "--enabled=false").LastMrReworkEnabled; got == nil || *got {
		t.Errorf("--enabled=false sent %v, want an explicit false", got)
	}
	// A bare invocation and --enabled both mean ON (the flag defaults to true).
	if got := run(t).LastMrReworkEnabled; got == nil || !*got {
		t.Errorf("bare mr-rework sent %v, want an explicit true", got)
	}
	if got := run(t, "--enabled").LastMrReworkEnabled; got == nil || !*got {
		t.Errorf("--enabled sent %v, want an explicit true", got)
	}
	// --clear sends nil so the server clears the override back to inherit.
	if got := run(t, "--clear").LastMrReworkEnabled; got != nil {
		t.Errorf("--clear sent %v, want nil (clear to inherit)", *got)
	}
}

// --clear and --enabled express opposite intents; passing both is a loud usage error
// rather than a silent precedence pick, and no write is made.
func TestRunMrReworkClearAndEnabledConflict(t *testing.T) {
	fc := &uzicli.FakeClient{MrReworkRun: apitypes.RunDTO{ID: "r1"}}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "mr-rework", "r1", "--clear", "--enabled=false")
	if code != uzicli.ExitUsage {
		t.Fatalf("exit = %d, want %d (usage)", code, uzicli.ExitUsage)
	}
	if fc.LastMrReworkRunID != "" {
		t.Error("a usage error still reached the write; the command must refuse before calling the API")
	}
}

// A foreign/absent run is a 404 → ExitNotFound (4); the CLI must propagate it.
func TestRunMrReworkNotFound(t *testing.T) {
	fc := &uzicli.FakeClient{SetRunMrReworkErr: uzicli.Exitf(uzicli.ExitNotFound, "run not found")}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "mr-rework", "r1", "--enabled=false")
	if code != uzicli.ExitNotFound {
		t.Fatalf("exit = %d, want %d (not found)", code, uzicli.ExitNotFound)
	}
	if fc.LastMrReworkRunID != "r1" {
		t.Errorf("targeted run %q, want r1 — the write must still have been reached", fc.LastMrReworkRunID)
	}
}

// TestRunCIAutofixVerb covers `uzi run ci-autofix <id>`: tri-state like mr-rework (bare and
// --enabled send true, --enabled=false sends false, --clear sends nil).
func TestRunCIAutofixVerb(t *testing.T) {
	run := func(t *testing.T, extra ...string) *uzicli.FakeClient {
		t.Helper()
		fc := &uzicli.FakeClient{CIAutofixResult: uzicli.SetRunCIAutofixResult{Run: apitypes.RunDTO{ID: "r1", Kind: "issue", Status: "completed"}}}
		args := append([]string{"run", "ci-autofix", "r1"}, extra...)
		_, _, code := runCLI(t, fakeEnv(fc), args...)
		if code != uzicli.ExitOK {
			t.Fatalf("run ci-autofix %v exit = %d, want 0", extra, code)
		}
		if fc.LastCIAutofixRunID != "r1" {
			t.Errorf("targeted run %q, want r1", fc.LastCIAutofixRunID)
		}
		return fc
	}
	if got := run(t).LastCIAutofixEnabled; got == nil || !*got {
		t.Errorf("bare ci-autofix sent %v, want an explicit true", got)
	}
	if got := run(t, "--enabled=false").LastCIAutofixEnabled; got == nil || *got {
		t.Errorf("--enabled=false sent %v, want an explicit false", got)
	}
	if got := run(t, "--clear").LastCIAutofixEnabled; got != nil {
		t.Errorf("--clear sent %v, want nil (clear to inherit)", *got)
	}
}

func TestRunCIAutofixClearAndEnabledConflict(t *testing.T) {
	fc := &uzicli.FakeClient{}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "ci-autofix", "r1", "--clear", "--enabled")
	if code != uzicli.ExitUsage {
		t.Fatalf("exit = %d, want %d (usage)", code, uzicli.ExitUsage)
	}
	if fc.LastCIAutofixRunID != "" {
		t.Error("a usage error still reached the write; the command must refuse before calling the API")
	}
}

func TestRunCIAutofixNotFound(t *testing.T) {
	fc := &uzicli.FakeClient{SetRunCIAutofixErr: uzicli.Exitf(uzicli.ExitNotFound, "run not found")}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "ci-autofix", "r1")
	if code != uzicli.ExitNotFound {
		t.Fatalf("exit = %d, want %d (not found)", code, uzicli.ExitNotFound)
	}
	if fc.LastCIAutofixRunID != "r1" {
		t.Errorf("targeted run %q, want r1 — the write must still have been reached", fc.LastCIAutofixRunID)
	}
}

// The human output is the run detail plus a governing-run note and an in-flight note, each
// only when the server sent the data.
func TestRunCIAutofixNotes(t *testing.T) {
	off := false
	gov := "gov-run-1"
	dto := apitypes.RunDTO{ID: "r1", Kind: "issue", Status: "completed", CiAutofixEnabled: &off}

	t.Run("both notes", func(t *testing.T) {
		fc := &uzicli.FakeClient{CIAutofixResult: uzicli.SetRunCIAutofixResult{
			Run: dto, GoverningRunID: &gov, InflightFixRunIDs: []string{"fix-a", "fix-b"},
		}}
		out, _, code := runCLI(t, fakeEnv(fc), "run", "ci-autofix", "r1", "--enabled=false")
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d", code)
		}
		for _, want := range []string{
			"run gov-run-1 governs automatic CI fixes on this branch; edit that run to change them",
			"CI fix run(s) fix-a, fix-b in flight on this branch keep their own setting; cancel them or set it on them too",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})
	t.Run("no notes", func(t *testing.T) {
		fc := &uzicli.FakeClient{CIAutofixResult: uzicli.SetRunCIAutofixResult{Run: dto, InflightFixRunIDs: []string{}}}
		out, _, code := runCLI(t, fakeEnv(fc), "run", "ci-autofix", "r1", "--enabled=false")
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d", code)
		}
		if strings.Contains(out, "governs automatic") || strings.Contains(out, "in flight") {
			t.Errorf("unexpected notes:\n%s", out)
		}
		if !strings.Contains(out, "CI_AUTOFIX") {
			t.Errorf("run detail should carry the CI_AUTOFIX row:\n%s", out)
		}
	})
	t.Run("json envelope", func(t *testing.T) {
		fc := &uzicli.FakeClient{CIAutofixResult: uzicli.SetRunCIAutofixResult{Run: dto, InflightFixRunIDs: []string{}}}
		out, _, code := runCLI(t, fakeEnv(fc), "run", "ci-autofix", "r1", "--enabled=false", "--json")
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d", code)
		}
		for _, want := range []string{`"ci_autofix_governing_run_id": null`, `"ci_autofix_inflight_fix_run_ids": []`, `"run":`} {
			if !strings.Contains(out, want) {
				t.Errorf("json output missing %q:\n%s", want, out)
			}
		}
	})
}

// `uzi run get` shows CI_AUTOFIX as inherit/on/off.
func TestRunGetShowsCIAutofix(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name string
		in   *bool
		want string
	}{{"inherit", nil, "inherit"}, {"on", &on, "on"}, {"off", &off, "off"}} {
		t.Run(tc.name, func(t *testing.T) {
			fc := &uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{"r1": {ID: "r1", Kind: "issue", Status: "completed", CiAutofixEnabled: tc.in}}}
			out, _, code := runCLI(t, fakeEnv(fc), "run", "get", "r1")
			if code != uzicli.ExitOK {
				t.Fatalf("exit = %d", code)
			}
			ok := false
			for _, line := range strings.Split(out, "\n") {
				f := strings.Fields(line)
				if len(f) == 2 && f[0] == "CI_AUTOFIX" && f[1] == tc.want {
					ok = true
				}
			}
			if !ok {
				t.Errorf("want CI_AUTOFIX row %q in:\n%s", tc.want, out)
			}
		})
	}
}

// `--wait-on-limit false` (a SPACE instead of `=`) must FAIL LOUDLY rather than
// silently meaning true. pflag reads a bare bool flag as true and leaves "false" as a
// positional argument; `create` is cobra.NoArgs, so the stray argument is a usage
// error. This pins that it stays loud — if `create` ever gains positional arguments,
// this inversion becomes silent and needs a guard of its own.
func TestRunCreateWaitOnLimitSpaceFormIsAUsageError(t *testing.T) {
	t.Setenv("UZI_URL", "")
	t.Setenv("UZI_TOKEN", "")
	fc := &uzicli.FakeClient{CreatedRun: apitypes.RunDTO{ID: "r1"}}
	env := fakeEnv(fc)
	env.Stdout = &bytes.Buffer{}
	env.Stderr = &bytes.Buffer{}

	code := Main(env, []string{"run", "create", "--repo", "p1", "--issue", "42", "--wait-on-limit", "false"})
	if code != uzicli.ExitUsage {
		t.Errorf("`--wait-on-limit false` exit = %d, want %d (usage) — the space form must not silently mean true", code, uzicli.ExitUsage)
	}
	if fc.LastCreateRepoID != "" {
		t.Error("a usage error still created a run; the command must refuse before calling the API")
	}
}

// PRD #320 M5: `uzi run expedite <id>` bumps a queued run to the front — it sends
// expedite=true and renders the returned run (now priority "expedited").
func TestRunExpedite(t *testing.T) {
	fc := &uzicli.FakeClient{PriorityRun: apitypes.RunDTO{ID: "r1", Status: "queued", Kind: "issue", Priority: "expedited"}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "expedite", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if fc.LastPriorityRunID != "r1" {
		t.Errorf("targeted run %q, want r1", fc.LastPriorityRunID)
	}
	if !fc.LastPriorityExpedite {
		t.Errorf("sent expedite=%v, want true", fc.LastPriorityExpedite)
	}
	if !strings.Contains(out, "r1") {
		t.Errorf("output missing run id:\n%s", out)
	}
}

// `--clear` undoes the manual bump: it sends expedite=false so the server clears the
// override back to the run's kind default.
func TestRunExpediteClear(t *testing.T) {
	fc := &uzicli.FakeClient{PriorityRun: apitypes.RunDTO{ID: "r1", Status: "queued", Kind: "issue", Priority: "normal"}}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "expedite", "r1", "--clear")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if fc.LastPriorityExpedite {
		t.Errorf("sent expedite=%v, want false (--clear)", fc.LastPriorityExpedite)
	}
}

// A non-queued run is a 409 → ExitConflict (5); the CLI must propagate it, not swallow it.
func TestRunExpediteConflict(t *testing.T) {
	fc := &uzicli.FakeClient{SetRunPriorityErr: uzicli.Exitf(uzicli.ExitConflict, "run is not queued")}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "expedite", "r1")
	if code != uzicli.ExitConflict {
		t.Fatalf("exit = %d, want %d (conflict)", code, uzicli.ExitConflict)
	}
	// The write must still have been REACHED with the right id.
	if fc.LastPriorityRunID != "r1" {
		t.Errorf("targeted run %q, want r1", fc.LastPriorityRunID)
	}
}

// --json emits the RunDTO (with its priority pill) for agents.
func TestRunExpediteJSON(t *testing.T) {
	fc := &uzicli.FakeClient{PriorityRun: apitypes.RunDTO{ID: "r1", Status: "queued", Kind: "issue", Priority: "expedited"}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "expedite", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"priority": "expedited"`) {
		t.Errorf("--json output = %q, want priority expedited", out)
	}
}

// PRD #754 M5: `uzi run resume-now <id>` releases a pool_wait hold and renders the
// returned run (now queued).
func TestRunResumeNow(t *testing.T) {
	fc := &uzicli.FakeClient{ResumedRun: apitypes.RunDTO{ID: "r1", Status: "queued", Kind: "issue"}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "resume-now", "r1")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if fc.LastResumeRunID != "r1" {
		t.Errorf("targeted run %q, want r1", fc.LastResumeRunID)
	}
	if !strings.Contains(out, "r1") {
		t.Errorf("output missing run id:\n%s", out)
	}
}

// A run that is not held is a 409 → ExitConflict (5); the CLI must propagate it.
func TestRunResumeNowConflict(t *testing.T) {
	fc := &uzicli.FakeClient{ResumeRunNowErr: uzicli.Exitf(uzicli.ExitConflict, "run is not waiting for a pooled token")}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "resume-now", "r1")
	if code != uzicli.ExitConflict {
		t.Fatalf("exit = %d, want %d (conflict)", code, uzicli.ExitConflict)
	}
	if fc.LastResumeRunID != "r1" {
		t.Errorf("targeted run %q, want r1", fc.LastResumeRunID)
	}
}

// --json emits the RunDTO for agents.
func TestRunResumeNowJSON(t *testing.T) {
	fc := &uzicli.FakeClient{ResumedRun: apitypes.RunDTO{ID: "r1", Status: "queued", Kind: "issue"}}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "resume-now", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, `"status": "queued"`) {
		t.Errorf("--json output = %q, want status queued", out)
	}
}

// PRD #1202 M3: `uzi run rework <id>` starts one on-demand MR-rework cycle. The guidance
// is OPTIONAL and rides from -m or, when -m is absent, stdin (like revise/follow-up) —
// but unlike those an empty guidance is a valid trigger, so a bare invocation still
// reaches the write. The fake gates the 404 on the run map, so a success case seeds it.
func TestRunReworkVerb(t *testing.T) {
	newFake := func() *uzicli.FakeClient {
		return &uzicli.FakeClient{
			RunByID:   map[string]apitypes.RunDTO{"r1": {ID: "r1", Kind: "issue", Status: "completed"}},
			ReworkRun: apitypes.RunDTO{ID: "r2", Kind: "mr_rework", Status: "queued"},
		}
	}

	// -m delivers the guidance verbatim.
	t.Run("message flag", func(t *testing.T) {
		fc := newFake()
		out, _, code := runCLI(t, fakeEnv(fc), "run", "rework", "r1", "-m", "please fix the failing tests")
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if fc.LastReworkRunID != "r1" {
			t.Errorf("targeted run %q, want r1", fc.LastReworkRunID)
		}
		if fc.LastReworkGuidance != "please fix the failing tests" {
			t.Errorf("guidance = %q, want the -m text", fc.LastReworkGuidance)
		}
		if !strings.Contains(out, "r2") {
			t.Errorf("output missing created run id r2:\n%s", out)
		}
	})

	// stdin delivers the guidance when -m is absent (non-TTY), mirroring revise/follow-up.
	t.Run("stdin", func(t *testing.T) {
		fc := newFake()
		env := fakeEnv(fc)
		env.Stdin = strings.NewReader("rework from stdin\n")
		env.StdinTTY = false
		_, _, code := runCLI(t, env, "run", "rework", "r1")
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if fc.LastReworkGuidance != "rework from stdin" {
			t.Errorf("guidance = %q, want the piped stdin text (trimmed)", fc.LastReworkGuidance)
		}
	})

	// A bare invocation with no -m and empty stdin still triggers: empty guidance is valid.
	t.Run("empty guidance is a valid trigger", func(t *testing.T) {
		fc := newFake()
		_, _, code := runCLI(t, fakeEnv(fc), "run", "rework", "r1")
		if code != uzicli.ExitOK {
			t.Fatalf("exit = %d, want 0", code)
		}
		if fc.LastReworkRunID != "r1" {
			t.Errorf("targeted run %q, want r1 — an empty guidance must still reach the write", fc.LastReworkRunID)
		}
		if fc.LastReworkGuidance != "" {
			t.Errorf("guidance = %q, want empty", fc.LastReworkGuidance)
		}
	})
}

// A refusal (disabled / not reworkable / already running / nothing new) is a 409 →
// ExitConflict (5); the CLI must propagate it AND surface the server message on stderr.
func TestRunReworkConflict(t *testing.T) {
	fc := &uzicli.FakeClient{RunReworkErr: uzicli.Exitf(uzicli.ExitConflict, "nothing to rework")}
	_, errOut, code := runCLI(t, fakeEnv(fc), "run", "rework", "r1")
	if code != uzicli.ExitConflict {
		t.Fatalf("exit = %d, want %d (conflict)", code, uzicli.ExitConflict)
	}
	if fc.LastReworkRunID != "r1" {
		t.Errorf("targeted run %q, want r1 — the write must still have been reached", fc.LastReworkRunID)
	}
	if !strings.Contains(errOut, "nothing to rework") {
		t.Errorf("stderr = %q, want the server 409 message", errOut)
	}
}

// A foreign/unknown run is a 404 → ExitNotFound (4); the CLI must propagate it.
func TestRunReworkNotFound(t *testing.T) {
	fc := &uzicli.FakeClient{RunReworkErr: uzicli.Exitf(uzicli.ExitNotFound, "run not found")}
	_, _, code := runCLI(t, fakeEnv(fc), "run", "rework", "r1")
	if code != uzicli.ExitNotFound {
		t.Fatalf("exit = %d, want %d (not found)", code, uzicli.ExitNotFound)
	}
	if fc.LastReworkRunID != "r1" {
		t.Errorf("targeted run %q, want r1 — the write must still have been reached", fc.LastReworkRunID)
	}
}

// --json emits the SAME {"run": <dto>} envelope `uzi run create` uses (a new run is
// created), NOT a bare RunDTO. Asserted structurally so a future re-wrap is caught.
func TestRunReworkJSON(t *testing.T) {
	fc := &uzicli.FakeClient{
		RunByID:   map[string]apitypes.RunDTO{"r1": {ID: "r1"}},
		ReworkRun: apitypes.RunDTO{ID: "r2", Kind: "mr_rework", Status: "queued"},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "rework", "r1", "--json")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	raw, ok := env["run"]
	if !ok {
		t.Fatalf("--json output has no top-level \"run\" key (want the run-create envelope):\n%s", out)
	}
	if _, isBareDTO := env["id"]; isBareDTO {
		t.Errorf("--json output is a bare RunDTO, want the {\"run\": ...} envelope:\n%s", out)
	}
	var run apitypes.RunDTO
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatalf("envelope \"run\" is not a RunDTO: %v", err)
	}
	if run.ID != "r2" || run.Kind != "mr_rework" {
		t.Errorf("envelope run = %+v, want the created mr_rework run r2", run)
	}
}

// TestRunInputsIncludedAndNotIncluded (issue #1800): the table reads "included in a prompt"
// once the turn carrying a follow-up started, and a finished run whose received follow-up
// has no confirmed prompt inclusion (a receipt can be lost at shutdown) reads "not confirmed (run finished)", never "delivered".
func TestRunInputsIncludedAndNotIncluded(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	inBody, outBody := "was in a prompt", "never in a prompt"
	fc := &uzicli.FakeClient{
		RunByID: map[string]apitypes.RunDTO{"d": {ID: "d", Status: "completed", Kind: "issue"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"d": {
			{ID: 2, Kind: "follow_up", Body: &inBody, CreatedAt: at, ConsumedAt: &at, AppliedAt: &at, IncludedAt: &at, InclusionReported: true},
			{ID: 1, Kind: "follow_up", Body: &outBody, CreatedAt: at, ConsumedAt: &at, AppliedAt: &at, InclusionReported: true},
		}},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "d")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	for _, want := range []string{"included in a prompt", "not confirmed (run finished)"} {
		if !strings.Contains(out, want) {
			t.Errorf("inputs table missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "delivered") {
		t.Errorf("inputs table says delivered for received follow-ups:\n%s", out)
	}
}

// TestRunInputsReceivedAtFollowUpPark (issue #1800): a follow-up the worker received while an
// interactive run waits for the owner's next follow-up reads "received (resumes the run)".
func TestRunInputsReceivedAtFollowUpPark(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	body := "keep going"
	fc := &uzicli.FakeClient{
		RunByID: map[string]apitypes.RunDTO{"p": {ID: "p", Status: "awaiting_followup", Kind: "task"}},
		InputsByID: map[string][]apitypes.SteerInputDTO{"p": {
			{ID: 1, Kind: "follow_up", Body: &body, CreatedAt: at, ConsumedAt: &at, InclusionReported: true},
		}},
	}
	out, _, code := runCLI(t, fakeEnv(fc), "run", "inputs", "p")
	if code != uzicli.ExitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(out, "received (resumes the run)") {
		t.Errorf("inputs table missing %q:\n%s", "received (resumes the run)", out)
	}
}
