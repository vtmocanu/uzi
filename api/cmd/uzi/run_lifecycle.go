package main

// run_lifecycle.go holds the run lifecycle verbs — create/approve/reject/cancel/
// stop (PRD #1009 M4).

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// newRunCreateCmd builds `uzi run create`.
func newRunCreateCmd(env Env, gf *globalFlags) *cobra.Command {
	create := &cobra.Command{
		Use:   "create",
		Short: "Start a run on a repo's PRD issue",
		Args:  validateCreateProviderArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoID, _ := cmd.Flags().GetString("repo")
			issue, _ := cmd.Flags().GetInt64("issue")
			if strings.TrimSpace(repoID) == "" {
				return uzicli.Exitf(uzicli.ExitUsage, "--repo is required (a repo id from `uzi repo list`)")
			}
			if issue <= 0 {
				return uzicli.Exitf(uzicli.ExitUsage, "--issue must be a positive issue IID")
			}
			seed, agentSource, err := seededPlanFlag(env, cmd)
			if err != nil {
				return err
			}
			// The pure flag checks run before the client and the --token label lookup
			// (a ListSecrets request), so their usage errors precede any request.
			harness, err := runHarnessFlag(cmd)
			if err != nil {
				return err
			}
			model, effort, err := runStartChoiceFlags(cmd)
			if err != nil {
				return err
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			credOverride, err := credentialOverrideFlag(cmd, c)
			if err != nil {
				return err
			}
			force, _ := cmd.Flags().GetBool("force")
			waitOnLimit, rework := waitOnLimitFlag(cmd), mrReworkFlag(cmd)
			var run uzicli.CreatedRunResult
			if provider := modelProviderFlag(cmd); provider != nil {
				run, err = c.CreateRunWithProvider(cmd.Context(), repoID, issue, waitOnLimit, rework, force, seed, agentSource, credOverride, harness, model, effort, provider)
			} else {
				run, err = c.CreateRun(cmd.Context(), repoID, issue, waitOnLimit, rework, force, seed, agentSource, credOverride, harness, model, effort)
			}
			if err != nil {
				return err
			}
			return renderCreatedRun(env, gf, run.RunDTO, run.Notice)
		},
	}
	create.Flags().String("repo", "", "repo id to run against (see 'uzi repo list')")
	create.Flags().Int64("issue", 0, "the PRD issue IID to run")
	create.Flags().Bool("wait-on-limit", false,
		"park this run until the Anthropic usage window reopens instead of failing it; "+
			"omit to inherit your Settings default, or pass --wait-on-limit=false to force off")
	create.Flags().Bool("mr-rework", false,
		"enable or disable auto-rework of this run's MR review comments; "+
			"omit to inherit the account default, or pass --mr-rework=false to force off")
	create.Flags().Bool("force", false,
		"re-run even if the issue already has an open MR from a completed run "+
			"(bypasses only the open-MR guard; a run already in progress is never bypassed)")
	create.Flags().String("plan-file", "",
		"seed the run with a pre-written plan from this file (or '-' for stdin), skipping "+
			"the planning turn and the approval gate (PRD #209)")
	create.Flags().String("agent-source", "",
		"which subagent roster this run uses: own|repo; overrides your repo default "+
			"(with --plan-file, the seeded run's roster)")
	create.Flags().StringSlice("exclude-agents", nil,
		"subagents to drop from the chosen source (requires --agent-source and --plan-file)")
	// PRD #209 M4 staleness guard. --planned-commit records the commit the plan was
	// written against; the worker warns (or, with --require-base, fails) if the clone's
	// base has moved since. Both require --plan-file, and --require-base requires
	// --planned-commit.
	create.Flags().String("planned-commit", "",
		"the commit the seeded plan was written against; the worker warns if the clone's "+
			"base has moved since (requires --plan-file)")
	create.Flags().Bool("require-base", false,
		"fail the run instead of warning if the clone's base differs from --planned-commit "+
			"(requires --planned-commit)")
	// PRD #1247 M2: the per-run Anthropic credential choice. Three-way like --wait-on-limit
	// and --mr-rework: omitted inherits the worker binding; a keyword forces a mode; any
	// other value is a token label resolved to a pinned choice.
	create.Flags().String("token", "",
		"which Anthropic token this run spends: a token label (pins the run to it), "+
			"'auto' (auto-select from your pool), 'default' (your default token), or 'inherit' "+
			"(the worker's binding); omit to inherit")
	// PRD #1429 M5: the run's explicit harness selection. Same tri-state precedent as --token:
	// only sent when the flag was Changed, so an omitted flag stays byte-identical to a
	// pre-#1429 create and the server resolves the effective harness itself (D11).
	create.Flags().String("harness", "",
		"which harness this run uses: claude or codex; omit to let the server resolve it "+
			"(your effective default, D11)")
	create.Flags().String("provider", "", "model provider name or UUID, or 'none' for vendor credentials only; omit to use the account selection")
	// PRD #3250: the model and reasoning effort chosen for this run, frozen at create. Only
	// sent when the flag was passed, verbatim; the server checks the model against the
	// run's harness and refuses an incompatible pair.
	create.Flags().String("model", "",
		"the model this run uses (a Claude alias or model id, or a Codex model id); omit to "+
			"use your Settings default")
	create.Flags().String("effort", "",
		"the reasoning effort this run uses: low, medium, high, xhigh or max; omit to use "+
			"your Settings default")
	return create
}

// validateCreateProviderArgs runs before the root hook can probe the server version.
func validateCreateProviderArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.NoArgs(cmd, args); err != nil {
		return err
	}
	if provider := modelProviderFlag(cmd); provider != nil && strings.TrimSpace(*provider) == "" {
		return uzicli.Exitf(uzicli.ExitUsage, "--provider must be a non-blank provider name or UUID, or 'none'")
	}
	return nil
}

// modelProviderFlag leaves name and UUID resolution to the API.
func modelProviderFlag(cmd *cobra.Command) *string {
	if !cmd.Flags().Changed("provider") {
		return nil
	}
	value, _ := cmd.Flags().GetString("provider")
	return &value
}

// runStartEfforts is the closed --effort set, the same levels the server accepts at create.
var runStartEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// runStartChoiceFlags resolves `run create --model` / `--effort` (PRD #3250). Each value is
// sent only when its flag was Changed, and verbatim (no trimming): "" means the flag was
// omitted. A passed --model that is empty or contains whitespace, and a passed --effort
// outside the closed set, are usage errors before any request; whether the model fits the
// run's harness is the server's call (its 422 text is printed as-is).
func runStartChoiceFlags(cmd *cobra.Command) (model, effort string, err error) {
	if cmd.Flags().Changed("model") {
		model, _ = cmd.Flags().GetString("model")
		if model == "" || strings.IndexFunc(model, unicode.IsSpace) >= 0 {
			return "", "", uzicli.Exitf(uzicli.ExitUsage, "--model must be a non-empty model id without whitespace")
		}
	}
	if cmd.Flags().Changed("effort") {
		effort, _ = cmd.Flags().GetString("effort")
		if !slices.Contains(runStartEfforts, effort) {
			return "", "", uzicli.Exitf(uzicli.ExitUsage, "--effort must be one of: %s", strings.Join(runStartEfforts, ", "))
		}
	}
	return model, effort, nil
}

// runHarnessFlag resolves `run create --harness` into the wire value (PRD #1429 M5), the
// same tri-state precedent as credentialOverrideFlag/--token: the flag OMITTED sends no
// selection ("" — the server never sees a harness key with meaning, so the create stays
// byte-identical to a pre-#1429 request and resolves the effective harness itself, D11).
// A PASSED value is validated CLIENT-SIDE against the closed claude|codex enum before any
// request — a create has no existing pin to retain, so (unlike the schedule edit flag)
// there is no explicit-clear sentinel here; every Changed value must name a harness.
func runHarnessFlag(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed("harness") {
		return "", nil
	}
	v, _ := cmd.Flags().GetString("harness")
	v = strings.TrimSpace(v)
	switch v {
	case "claude", "codex":
		return v, nil
	default:
		return "", uzicli.Exitf(uzicli.ExitUsage, "--harness must be one of: claude, codex")
	}
}

// credentialOverrideFlag resolves `uzi run create --token` into the wire credential override
// (PRD #1247 M2). It is three-way like waitOnLimitFlag/mrReworkFlag and mirrors `worker
// set-token` / `token pool`'s CLIENT-SIDE label resolution:
//
//   - flag OMITTED                    → nil (send no credential_override; inherit the worker
//     binding, byte-identical to a pre-#1247 create)
//   - --token auto|default|inherit    → that mode, carrying no secret
//   - --token <label>                 → resolve the label to an anthropic_token id via
//     ListSecrets + findSecretByLabel; a no-match is a clean CLIENT-SIDE refusal naming the
//     read commands (never a round-trip), and a match sends {pinned, secret_id}
//
// ListSecrets is called ONLY for a label (the three keywords need no server round-trip).
func credentialOverrideFlag(cmd *cobra.Command, c uzicli.Client) (*uzicli.CreateRunCredentialOverride, error) {
	if !cmd.Flags().Changed("token") {
		return nil, nil
	}
	val, _ := cmd.Flags().GetString("token")
	ov, err := resolveTokenFlagValue(cmd, c, val)
	if err != nil {
		return nil, err
	}
	// The create and set-token override types are identical field-for-field; the create
	// path carries its own nil-able type (a nil pointer sends no credential_override key).
	return &uzicli.CreateRunCredentialOverride{Mode: ov.Mode, SecretID: ov.SecretID}, nil
}

// resolveTokenFlagValue resolves a single `--token` string-flag VALUE
// (auto|default|inherit|<label>) into the wire credential override — the CLIENT-SIDE
// resolution shared by `run create --token` (PRD #1247 M2) and `run approve --token`
// (M5b, D8), so both parse `--token` identically and share `run set-token`'s label
// semantics (D12). The three keywords ride as a bare mode with NO server round-trip; any
// other value is a token LABEL resolved to an anthropic_token id via ListSecrets +
// findSecretByLabel (kind-filtered, since a credential override re-points Anthropic spend
// only). An unknown label is a clean usage refusal naming `uzi token list`, and a label
// carried only by a NON-anthropic secret names that secret's kind so the refusal reads
// true — both before any request.
//
// It returns a SetRunCredentialOverride (what SetRunCredential takes); the create path
// converts it to its own field-identical CreateRunCredentialOverride.
func resolveTokenFlagValue(cmd *cobra.Command, c uzicli.Client, val string) (uzicli.SetRunCredentialOverride, error) {
	switch val {
	case "auto", "default", "inherit":
		return uzicli.SetRunCredentialOverride{Mode: val}, nil
	}
	secrets, err := c.ListSecrets(cmd.Context())
	if err != nil {
		return uzicli.SetRunCredentialOverride{}, err
	}
	target, ok := findSecretByLabel(secrets, kindAnthropicToken, val)
	if !ok {
		if other, found := findSecretByLabel(secrets, "", val); found {
			return uzicli.SetRunCredentialOverride{}, uzicli.Exitf(uzicli.ExitUsage,
				"--token accepts only Anthropic tokens; %q is a %s credential", val, tokenKindAlias(other.Kind))
		}
		return uzicli.SetRunCredentialOverride{}, uzicli.Exitf(uzicli.ExitUsage,
			"no Anthropic token labelled %q; `uzi token list` shows yours", val)
	}
	return uzicli.SetRunCredentialOverride{Mode: "pinned", SecretID: target.ID}, nil
}

// newRunApproveCmd builds `uzi run approve`.
//
// PRD #1247 M5b (D8): `--token` composes a held-state credential switch AHEAD of the plan
// approval. When set, SetRunCredential is called FIRST — it validates the override, writes
// the columns, and on an `awaiting_approval` held run stamps the switch (which needs the
// worker to advertise credential_switch_v1) — THEN the `approve_plan` input is posted as
// today. The server's consume-nothing rule buffers the approve under the pending switch;
// the worker releases and the reclaim resumes at the gate with the buffered approval
// applied, so the run implements on the new token. Without `--token`, approve is
// byte-identical to today (no SetRunCredential round-trip at all).
func newRunApproveCmd(env Env, gf *globalFlags) *cobra.Command {
	approve := &cobra.Command{
		Use:   "approve <run-id>",
		Short: "Approve a run's plan gate (optionally switching its Anthropic token first)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			// Validate the client-side selection flags FIRST, before any server call — a
			// malformed invocation (e.g. --exclude-agents without --agent-source) is detectable
			// with zero round-trips, so it must NOT stamp a credential switch it then abandons.
			// This mirrors `run set-token`, which resolves/validates before its server call.
			source, _ := cmd.Flags().GetString("agent-source")
			exclude, _ := cmd.Flags().GetStringSlice("exclude-agents")
			overrideCapabilities, _ := cmd.Flags().GetBool("override-capabilities")
			sel, err := approveSelection(source, exclude)
			if err != nil {
				return err
			}
			reset, err := resetApprovalOptions(cmd, sel)
			if err != nil {
				return err
			}
			if reset != nil {
				reset.OverrideCapabilities = overrideCapabilities
				res, err := c.SubmitRunInputWithOptions(cmd.Context(), args[0], *reset)
				if err != nil {
					return err
				}
				p := env.printer(gf)
				if p.Format == uzicli.FormatJSON {
					return p.JSON(res)
				}
				if !gf.quiet {
					p.Printf("%s: %s\n", sanitizeTTY(args[0]), inputOutcome(kindApprovePlan, res.ServerSide))
				}
				return nil
			}
			// PRD #1795 D5: the revision is fixed at invocation, BEFORE the credential switch,
			// so the approve names the plan that was at the gate when the owner decided.
			expected, semantic, err := resolveSemanticApproval(env, cmd, c, args[0])
			if err != nil {
				return err
			}
			// --token FIRST among the SERVER steps: the override/switch must land before the
			// approval, so on any error we return WITHOUT approving — the composition failed.
			// Gated on Changed (like `run create --token`), so an explicit --token "" is a
			// client-side refusal, not a silent no-op; omitting --token skips the round-trip
			// entirely, keeping approve byte-identical to today.
			tokenSwitched := false
			if cmd.Flags().Changed("token") {
				token, _ := cmd.Flags().GetString("token")
				override, err := resolveTokenFlagValue(cmd, c, token)
				if err != nil {
					return err
				}
				_, warning, err := c.SetRunCredential(cmd.Context(), args[0], override)
				if err != nil {
					return err
				}
				// Route the D6 warning to STDERR regardless of --format, mirroring
				// `run set-token`, so a scripted/--json consumer still sees the advisory.
				if warning != "" {
					_, _ = fmt.Fprintf(env.Stderr, "warning: %s\n", sanitizeTTY(warning))
				}
				tokenSwitched = true
			}
			err = submitBoundInput(env, gf, c, cmd, args[0], kindApprovePlan, "", sel, false, overrideCapabilities, expected, semantic)
			// PRD #1795 D5: the revision is read BEFORE the switch (above), so a gate refused as
			// stale can arrive after the switch already landed. The switch is not rolled back;
			// say so, so the owner re-runs the approve without repeating it.
			var ee *uzicli.ExitError
			if tokenSwitched && errors.As(err, &ee) && (ee.Reason == uzicli.ReasonGateRevisionMismatch || ee.Reason == uzicli.ReasonPlanExpired) {
				return &uzicli.ExitError{
					Code: ee.Code,
					Err: fmt.Errorf("%w; the --token switch WAS applied to run %s, so re-run the approve without --token",
						ee.Err, args[0]),
					Reason:              ee.Reason,
					CurrentGateRevision: ee.CurrentGateRevision,
				}
			}
			return err
		},
	}
	approve.Flags().String("semantic-approval", "", "exact semantic_gate.approval JSON reviewed from run get --json")
	approve.Flags().Bool("override-capabilities", false, "clear this run's required capabilities and approve even if its worker cannot satisfy them")
	approve.Flags().String("agent-source", "", "which subagent roster to run: own|repo (default: the run's own default)")
	approve.Flags().StringSlice("exclude-agents", nil, "subagents to drop from the chosen source (requires --agent-source)")
	// PRD #1247 M5b (D8): switch the run's Anthropic token as part of the approval. Same
	// three-way string form as `run create --token`: a token label pins the run to it, or
	// 'auto'/'default'/'inherit' force a mode. Omit to approve without switching.
	approve.Flags().String("token", "",
		"switch which Anthropic token this run spends BEFORE approving: a token label (pins "+
			"the run to it), 'auto' (auto-select from your pool), 'default' (your default token), "+
			"or 'inherit' (the worker's binding); omit to approve without switching")
	approve.Flags().Bool("reset-milestones", false, "replace the frozen milestone contract and clear prior progress/decisions")
	approve.Flags().String("reason", "", "owner reason for resetting milestones")
	approve.Flags().String("expected-reset-state-digest", "", "reviewed reset state SHA-256 digest")
	approve.Flags().String("expected-completion-revision", "", "reviewed positive completion revision or literal null")
	addExpectedGateRevisionFlag(approve)
	return approve
}

// newRunRejectCmd builds `uzi run reject`.
func newRunRejectCmd(env Env, gf *globalFlags) *cobra.Command {
	reject := &cobra.Command{
		Use:   "reject <run-id>",
		Short: "Reject a run's plan gate",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			msg, _ := cmd.Flags().GetString("message")
			msg = resolveMessage(env, msg)
			if strings.TrimSpace(msg) == "" {
				return uzicli.Exitf(uzicli.ExitUsage, "a rejection needs a reason: pass -m <reason> or pipe it on stdin")
			}
			expected, err := resolveExpectedGateRevision(cmd, c, args[0])
			if err != nil {
				return err
			}
			return submitInput(env, gf, c, cmd, args[0], kindRejectPlan, msg, false, expected)
		},
	}
	reject.Flags().StringP("message", "m", "", "reason to send back to the agent (or pipe it on stdin)")
	addExpectedGateRevisionFlag(reject)
	return reject
}

// newRunCancelCmd builds `uzi run cancel`.
func newRunCancelCmd(env Env, gf *globalFlags) *cobra.Command {
	cancel := &cobra.Command{
		Use:   "cancel <run-id>",
		Short: "Cancel a run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			// PRD #503 M3: the cancel reason is OPTIONAL — unlike reject, no empty check.
			msg, _ := cmd.Flags().GetString("message")
			msg = resolveMessage(env, msg)
			// PRD #1391 Run B M3d (D13): a run whose executor journaled a terminal (esp. blocked)
			// outcome on its worker refuses a plain cancel with a typed 409 rather than silently
			// discarding that outcome. This non-TTY flag is the explicit, no-prompt confirmation
			// the owner passes to discard it and cancel.
			discard, _ := cmd.Flags().GetBool("discard-pending-outcome")
			return submitInput(env, gf, c, cmd, args[0], kindCancel, msg, discard, nil)
		},
	}
	cancel.Flags().StringP("message", "m", "", "reason for cancelling (optional; or pipe it on stdin)")
	cancel.Flags().Bool("discard-pending-outcome", false,
		"discard a terminal outcome held on the run's worker (a completed/failed/blocked result the "+
			"executor journaled but the server has not accepted) and cancel anyway; required for such a run")
	return cancel
}

// newRunStopCmd builds `uzi run stop`.
func newRunStopCmd(env Env, gf *globalFlags) *cobra.Command {
	stop := &cobra.Command{
		Use:   "stop <run-id>",
		Short: "Gracefully stop a run: interactive (finalize) or milestone (cap at completed count)",
		Long: "Gracefully wind down a run (PRD #517, #634). Unlike `cancel`, which aborts mid-turn, " +
			"`stop` lets the worker FINALIZE.\n\n" +
			"On an interactive task run it finishes the current turn, pushes the branch, opens the " +
			"merge request (when the run requested one), and reports `completed`. The stop is " +
			"serviced ahead of any buffered follow-up.\n\n" +
			"On a milestone-structured issue run it maps to a scope ceiling at the ALREADY-COMPLETED " +
			"milestone count: the run finalizes the committed slice (pushes the branch, opens the " +
			"merge request when requested) and starts no further milestone — the same graceful " +
			"finalize, just scoped to what is already done. Use `run scope --through N` instead to " +
			"complete through a later milestone before finalizing. On an interlocked issue run, closing " +
			"directives in earlier commits hold publication before push instead of opening the partial PR. " +
			"A Stop gets no further lead turn to reword them: cancel and manually deliver the preserved " +
			"work with corrected messages. Partial or accept decisions do not fix this hold.\n\n" +
			"Stop is unavailable for Iteration limit reached; use Resume or Cancel.\n\n" +
			"An optional message can accompany the stop (pass -m or pipe it on stdin). A stop on a " +
			"run that has already finished answers 409 (exit 5).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			// The stop message is OPTIONAL, like a cancel reason — no empty check.
			msg, _ := cmd.Flags().GetString("message")
			msg = resolveMessage(env, msg)
			return submitInput(env, gf, c, cmd, args[0], kindStop, msg, false, nil)
		},
	}
	stop.Flags().StringP("message", "m", "", "an optional message to accompany the stop (or pipe it on stdin)")
	return stop
}
