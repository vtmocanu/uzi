package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// newProviderCmd — `uzi provider` manages the caller's model providers (PRD #4320): a named
// gateway for a Claude or Codex engine.
//
// The CLI covers list / create / edit / test / retire / use, which are RequireUser routes. The KEY
// (add, replace, remove, enable/disable), a destination change (base URL, auth style) and
// deleting a provider are cookie-only web actions on purpose: they mint or redirect a credential,
// which a stolen CLI token must not be able to do (the same reasoning as `uzi token`). So there is
// no key verb here and no flag that would accept a key.
func newProviderCmd(env Env, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "List, create, edit, test, retire and select your model providers",
		Long: "Manage model providers: named gateways for Claude or Codex.\n\n" +
			"The base URL must be one your operator allowed (UZI_PROVIDER_ALLOWED_BASE_URLS); ask\n" +
			"your operator which ones. Adding or replacing the provider's API key, changing its\n" +
			"base URL or auth style, and deleting it are web-only (Settings), because they handle\n" +
			"a credential or redirect where it is sent and must not be reachable from a CLI token.\n" +
			"A provider without a key cannot be used until you add one in the web Settings.",
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List your model providers (never keys)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			out, err := c.ListProviders(cmd.Context())
			if err != nil {
				return providerErr(err)
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				if out.Providers == nil {
					out.Providers = []apitypes.ProviderDTO{}
				}
				if out.AllowedBaseURLs == nil {
					out.AllowedBaseURLs = []string{}
				}
				return p.JSON(out)
			}
			if !out.Enabled {
				if !gf.quiet {
					p.Printf("Model providers are not enabled on this server. Ask your operator to set UZI_PROVIDER_ALLOWED_BASE_URLS.\n")
				}
				return nil
			}
			if len(out.Providers) == 0 {
				if !gf.quiet {
					p.Printf("No model providers yet. Create one with `uzi provider create`.\n")
					if len(out.AllowedBaseURLs) > 0 {
						p.Printf("Base URLs your operator allows:\n")
						for _, u := range out.AllowedBaseURLs {
							p.Printf("  %s\n", cellText(u))
						}
					}
				}
				return nil
			}
			rows := make([][]string, 0, len(out.Providers))
			for _, d := range out.Providers {
				rows = append(rows, []string{
					cellText(d.Name), cellText(d.Engine), cellText(d.BaseURL), cellText(d.AuthStyle),
					modelsCell(d.ModelMap), providerKeyCell(d), providerTestCell(d.Probe), boolStr(d.Retired),
					providerManagedCell(d),
				})
			}
			return p.Table([]string{"NAME", "ENGINE", "URL", "AUTH", "MODELS", "KEY", "TEST", "RETIRED", "MANAGED BY"}, rows)
		},
	}

	var cName, cBaseURL, cAuthStyle, cEngine string
	var cModels, cEfforts []string
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a model provider (add its key in the web Settings afterwards)",
		Long: "Create a model provider. --base-url must be one of the URLs your operator allowed, exactly\n" +
			"as listed (path included). --model maps an engine model slot to a gateway model and is repeatable:\n" +
			"alias=model[:context_window]. Claude: haiku (required), sonnet, opus, fable. Codex: default (required), gpt-6-astra,\n" +
			"gpt-5.6-sol, gpt-6-sol, gpt-6.1-sol, gpt-6.2-sol, gpt-6.2-astra, gpt-6.3-astra, gpt-6-luna. Codex requires bearer auth.\n" +
			"Set the context window to the gateway model's real window. Claude: the smallest window set on any\n" +
			"model applies to all of them; with none set, uzi assumes 200000.\n" +
			"Claude caveat: the Claude CLI may apply its own window to model names it recognizes as Anthropic\n" +
			"models (for example claude-sonnet-4-5), ignoring both a configured window and uzi's 200000\n" +
			"default (measured at Claude Code 2.1.325).\n\n" +
			modelEffortHelp +
			"The API key is added in the web Settings, never from the CLI.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(cName) == "" {
				return uzicli.Exitf(uzicli.ExitUsage, "--name is required")
			}
			if strings.TrimSpace(cBaseURL) == "" {
				return uzicli.Exitf(uzicli.ExitUsage, "--base-url is required; `uzi provider list --json` shows the URLs your operator allows")
			}
			if cAuthStyle != "bearer" && cAuthStyle != "x_api_key" {
				return uzicli.Exitf(uzicli.ExitUsage, "invalid --auth-style %q; use bearer or x_api_key", cAuthStyle)
			}
			mm, err := parseModelFlags(cModels)
			if err != nil {
				return err
			}
			if err := applyModelEfforts(&mm, cEfforts); err != nil {
				return err
			}
			protocol, err := providerProtocol(cEngine)
			if err != nil {
				return err
			}
			if err := validateCLIProfile(cEngine, protocol, cAuthStyle, mm); err != nil {
				return err
			}
			if cEngine == "claude" {
				warnClaudeWindow(env, mm)
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			d, err := c.CreateProvider(cmd.Context(), apitypes.ProviderCreateRequest{
				Name: strings.TrimSpace(cName), Engine: cEngine, Protocol: protocol,
				BaseURL: strings.TrimSpace(cBaseURL), AuthStyle: cAuthStyle, ModelMap: mm,
			})
			if err != nil {
				return providerErr(err)
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(d)
			}
			if !gf.quiet {
				printProvider(p, d)
				p.Printf("\nNext: add the provider's API key in the web Settings (keys are web-only), then run `uzi provider test %s`.\n", cellText(d.Name))
			}
			return nil
		},
	}
	create.Flags().StringVar(&cEngine, "engine", "claude", "provider engine: claude or codex")
	create.Flags().StringVar(&cName, "name", "", "provider name (unique among your providers, case-insensitively)")
	create.Flags().StringVar(&cBaseURL, "base-url", "", "gateway base URL, exactly as your operator allowed it")
	create.Flags().StringVar(&cAuthStyle, "auth-style", "bearer", "how the key is sent: bearer or x_api_key")
	create.Flags().StringArrayVar(&cModels, "model", nil, "alias=model[:context_window], repeatable; required: Claude haiku, Codex default (digits after the last colon are the window; a name ending in :0 or containing other colons stays whole)")
	create.Flags().StringArrayVar(&cEfforts, "model-effort", nil, modelEffortFlagUsage)

	var eName, eBaseURL, eAuthStyle string
	var eModels, eEfforts []string
	edit := &cobra.Command{
		Use:   "edit <name|id>",
		Short: "Rename a provider and/or replace its model map",
		Long: "Rename a provider (--name) and/or replace its model map (--model, repeatable, same form as\n" +
			"`create`). Giving any --model replaces the whole map, so repeat every alias you want to keep,\n" +
			"context windows included. The smallest window set on any model applies to all of them; with\n" +
			"none set, uzi assumes 200000. The Claude CLI may\n" +
			"apply its own window to model names it recognizes as Anthropic models (for example\n" +
			"claude-sonnet-4-5), ignoring both a configured window and uzi's 200000 default (measured\n" +
			"at Claude Code 2.1.325).\n\n" +
			modelEffortHelp +
			"--model-effort needs --model on edit: the map is replaced whole, so an effort you do not repeat is dropped.\n\n" +
			"Changing the base URL or auth style is web-only (Settings).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if eBaseURL != "" || eAuthStyle != "" {
				return uzicli.Exitf(uzicli.ExitUsage, "changing the base URL or auth style is web-only: use Settings in the web UI")
			}
			if len(eEfforts) > 0 && len(eModels) == 0 {
				return uzicli.Exitf(uzicli.ExitUsage, "--model-effort needs --model: edit replaces the whole model map, so give every --model you want to keep")
			}
			if eName == "" && len(eModels) == 0 {
				return uzicli.Exitf(uzicli.ExitUsage, "pass --name and/or --model")
			}
			req := apitypes.ProviderPatchRequest{}
			if eName != "" {
				n := strings.TrimSpace(eName)
				req.Name = &n
			}

			c, err := env.client(gf)
			if err != nil {
				return err
			}
			target, err := resolveProvider(cmd, c, args[0], resolveOwned)
			if err != nil {
				return err
			}
			if len(eModels) > 0 {
				mm, err := parseModelFlags(eModels)
				if err != nil {
					return err
				}
				if err := applyModelEfforts(&mm, eEfforts); err != nil {
					return err
				}
				if err := validateCLIProfile(target.Engine, target.Protocol, target.AuthStyle, mm); err != nil {
					return err
				}
				if target.Engine == "claude" {
					warnClaudeWindow(env, mm)
				}
				req.ModelMap = &mm
			}
			d, err := c.EditProvider(cmd.Context(), target.ID, req)
			if err != nil {
				return providerErr(err)
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(d)
			}
			if !gf.quiet {
				printProvider(p, d)
			}
			return nil
		},
	}
	edit.Flags().StringVar(&eName, "name", "", "new provider name")
	edit.Flags().StringArrayVar(&eModels, "model", nil, "alias=model[:context_window], repeatable; replaces the whole model map (digits after the last colon are the window)")
	edit.Flags().StringArrayVar(&eEfforts, "model-effort", nil, modelEffortFlagUsage+"; needs --model")
	// Offered only to explain: a destination change is a web-only action.
	edit.Flags().StringVar(&eBaseURL, "base-url", "", "web-only: change the base URL in Settings")
	edit.Flags().StringVar(&eAuthStyle, "auth-style", "", "web-only: change the auth style in Settings")
	_ = edit.Flags().MarkHidden("base-url")
	_ = edit.Flags().MarkHidden("auth-style")

	var tEffort string
	test := &cobra.Command{
		Use:   "test <name|id> [--effort <level>]",
		Short: "Probe a provider's gateway (auth, tool calls and effort); no result certifies compatibility",
		Long: "Send small probes to the provider's gateway from the api and print three separate results:\n" +
			"auth (ok, rejected, inconclusive), tool calls (passed, not_supported, inconclusive, not_run) and\n" +
			"an effort check (accepted, rejected, inconclusive, not run).\n" +
			"The effort check sends one request carrying the effort setting a real run sends, to the provider's\n" +
			"mapped probe model, and reports whether the gateway accepted it. Pass --effort " + strings.Join(crossCheckEffortLevels, ", ") + "\n" +
			"to choose the level. Without --effort the level is your own effort preference for this provider's\n" +
			"engine; when that preference is Runtime default, no effort level is sent and the check is not run;\n" +
			"when it is uzi's built-in default, a level set on the probe model's entry (--model-effort) is tested\n" +
			"instead. A probe model whose entry is off is never sent an effort: the check is not run, even with --effort.\n" +
			"A pass means only that the gateway accepted this one request; it may ignore effort, or behave\n" +
			"differently for another model, a run override or a subagent. No result certifies that the gateway\n" +
			"is fully compatible with its engine. The provider needs its key (added in the web Settings) to be\n" +
			"tested. Tests are rate limited per user, and a test can take up to 90 seconds.\n" +
			"Test may also print a warning when up-to-date workers would refuse cross-checks with the key.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("effort") && !slices.Contains(crossCheckEffortLevels, tEffort) {
				return uzicli.Exitf(uzicli.ExitUsage, "invalid effort %q; use %s", cellText(tEffort), strings.Join(crossCheckEffortLevels, ", "))
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			target, err := resolveProvider(cmd, c, args[0], resolveVisible)
			if err != nil {
				return err
			}
			res, err := c.TestProvider(cmd.Context(), target.ID, tEffort)
			if err != nil {
				return providerErr(err)
			}
			probe := res.Probe
			// The key-shape warning goes to stderr in every output mode (text, --json, --quiet),
			// printed before any stdout. Text stdout never mentions it; --json stdout carries only
			// the known constant, as a key_shape_warning member.
			warning, known := providerKeyShapeWarningLine(res.KeyShapeWarning)
			if known {
				_, _ = fmt.Fprintln(env.Stderr, warning)
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				out := struct {
					ID              string                     `json:"id"`
					Name            string                     `json:"name"`
					Probe           *apitypes.ProviderProbeDTO `json:"probe"`
					KeyShapeWarning string                     `json:"key_shape_warning,omitempty"`
					EffortCheck     *providerEffortCheckOut    `json:"effort_check,omitempty"`
				}{ID: target.ID, Name: target.Name, Probe: probe, EffortCheck: providerEffortCheckJSON(res.EffortCheck)}
				if known {
					out.KeyShapeWarning = res.KeyShapeWarning
				}
				return p.JSON(out)
			}
			if !gf.quiet {
				p.Printf("provider %q\n", cellText(target.Name))
				if probe == nil {
					p.Printf("no probe result was returned\n")
				} else {
					p.Printf("auth:  %s\n", cellText(probe.AuthResult))
					p.Printf("tools: %s\n", dashOr(cellText(probe.ToolResult)))
					if hint := probeHint(probe); hint != "" {
						p.Printf("%s\n", hint)
					}
				}
				p.Printf("%s\n", providerEffortCheckLine(res.EffortCheck))
				p.Printf("%s\n", providerEffortCaveat)
				p.Printf("No result certifies full compatibility with its engine.\n")
			}
			return nil
		},
	}
	test.Flags().StringVar(&tEffort, "effort", "", "effort level to check: "+strings.Join(crossCheckEffortLevels, ", ")+" (default: your effort preference for the provider's engine; a probe model set to effort off is never checked)")

	retire := &cobra.Command{
		Use:   "retire <name|id>",
		Short: "Retire a provider so it can no longer be used",
		Long: "Retire a provider. A retired provider stays in your list (and counts toward the 20-provider\n" +
			"limit) and cannot be edited, tested or selected. Deleting one is web-only.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			target, err := resolveProvider(cmd, c, args[0], resolveOwned)
			if err != nil {
				return err
			}
			d, err := c.RetireProvider(cmd.Context(), target.ID)
			if err != nil {
				return providerErr(err)
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(d)
			}
			if !gf.quiet {
				p.Printf("Retired provider %q\n", cellText(d.Name))
			}
			return nil
		},
	}

	var useNone bool
	var useEngine string
	use := &cobra.Command{
		Use:   "use <name|id> | --none",
		Short: "Select or clear a model provider for its engine",
		Long: "Select a provider for its engine. An optional --engine must match the profile.\n" +
			"Clear only one engine's selection with --none --engine claude|codex.\n" +
			"The provider needs an enabled key and an allowed base URL. Existing runs keep their binding.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if useNone == (len(args) == 1) {
				return uzicli.Exitf(uzicli.ExitUsage, "pass a provider name or id, or --none (not both)")
			}
			if useNone && !cmd.Flags().Changed("engine") {
				return uzicli.Exitf(uzicli.ExitUsage, "--none requires explicit --engine claude|codex")
			}
			if cmd.Flags().Changed("engine") {
				if _, err := providerProtocol(useEngine); err != nil {
					return err
				}
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			var want *string
			var name string
			var sharedTarget bool
			if !useNone {
				target, err := resolveProvider(cmd, c, args[0], resolveVisible)
				if err != nil {
					return err
				}
				if _, err := providerProtocol(target.Engine); err != nil {
					return err
				}
				if cmd.Flags().Changed("engine") && useEngine != target.Engine {
					return uzicli.Exitf(uzicli.ExitUsage, "--engine does not match provider engine")
				}
				useEngine = target.Engine
				if err := providerUsableRefusal(target); err != nil {
					return err
				}
				want, name, sharedTarget = &target.ID, target.Name, isSharedProvider(target)
			}
			var got *string
			if useEngine == "codex" {
				got, err = c.SetCodexProviderSource(cmd.Context(), want)
			} else {
				got, err = c.SetClaudeProviderSource(cmd.Context(), want)
			}
			if err != nil {
				return providerUseErr(err)
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(map[string]any{useEngine + "_provider_id": got, "name": nilIfEmpty(name)})
			}
			if !gf.quiet {
				if got == nil {
					if useEngine == "claude" {
						p.Printf("Claude runs now use Anthropic directly (no model provider selected).\n")
					} else {
						p.Printf("Codex runs now use their native source (no model provider selected).\n")
					}
				} else {
					suffix := ""
					if sharedTarget {
						suffix = " (shared by your admin)"
					}
					p.Printf("%s runs you start now use provider %q%s.\n", cellText(useEngine), cellText(name), suffix)
				}
			}
			return nil
		},
	}
	use.Flags().StringVar(&useEngine, "engine", "", "selection engine: claude or codex (required with --none)")
	use.Flags().BoolVar(&useNone, "none", false, "clear the selection for the explicit --engine")

	cmd.AddCommand(list, create, edit, test, retire, use)
	return cmd
}

// providerResolveMode says which definitions an argument may name (PRD #4324).
type providerResolveMode int

const (
	// resolveVisible: any definition the caller can see, owned or admin-shared (use, test). A name
	// shared by an owned and a shared definition is refused as ambiguous; an id is always exact.
	resolveVisible providerResolveMode = iota
	// resolveOwned: only the caller's own definitions (edit, retire). A shared definition is
	// managed by the admin, so naming only one is refused before any request.
	resolveOwned
)

// isSharedProvider reports an admin-shared definition (a non-nil credential mode).
func isSharedProvider(d apitypes.ProviderDTO) bool { return d.CredentialMode != nil }

// resolveProvider lists the providers visible to the caller and picks the one an argument names:
// an exact id, else a name matched case-insensitively (names are unique per owner
// case-insensitively, but an owned and a shared definition may share one). A feature-off server and
// an unknown name are distinct, readable errors raised before any write.
func resolveProvider(cmd *cobra.Command, c uzicli.Client, arg string, mode providerResolveMode) (apitypes.ProviderDTO, error) {
	arg = strings.TrimSpace(arg)
	out, err := c.ListProviders(cmd.Context())
	if err != nil {
		return apitypes.ProviderDTO{}, providerErr(err)
	}
	if !out.Enabled {
		return apitypes.ProviderDTO{}, uzicli.Exitf(uzicli.ExitConflict,
			"model providers are not enabled on this server; ask your operator to set UZI_PROVIDER_ALLOWED_BASE_URLS")
	}
	for _, d := range out.Providers {
		if d.ID == arg {
			if mode == resolveOwned && isSharedProvider(d) {
				return apitypes.ProviderDTO{}, sharedManagedRefusal(d)
			}
			return d, nil
		}
	}
	var named []apitypes.ProviderDTO
	for _, d := range out.Providers {
		if strings.EqualFold(d.Name, arg) {
			named = append(named, d)
		}
	}
	if mode == resolveOwned {
		var owned []apitypes.ProviderDTO
		for _, d := range named {
			if !isSharedProvider(d) {
				owned = append(owned, d)
			}
		}
		if len(owned) == 0 && len(named) > 0 {
			return apitypes.ProviderDTO{}, sharedManagedRefusal(named[0])
		}
		named = owned
	}
	switch len(named) {
	case 0:
	case 1:
		return named[0], nil
	default:
		ids := make([]string, 0, len(named))
		for _, d := range named {
			kind := "yours"
			if isSharedProvider(d) {
				kind = "admin"
			}
			ids = append(ids, fmt.Sprintf("%s (%s)", cellText(d.ID), kind))
		}
		return apitypes.ProviderDTO{}, uzicli.Exitf(uzicli.ExitUsage,
			// Ids first and the name capped: errors print through cellText (200-rune cap), so a
			// long or quote-heavy name truncates itself before any id (all ids fit for up to 4 matches;
			// 5+ EqualFold-equal names, e.g. s/U+017F variants, can still cut the last id).
			"pass an id: %s (%d providers are named \"%s\")",
			strings.Join(ids, ", "), len(named), capCell(cellText(arg), 40))
	}
	return apitypes.ProviderDTO{}, uzicli.Exitf(uzicli.ExitNotFound,
		"no provider named or with id %q; `uzi provider list` shows yours", cellText(arg))
}

// sharedManagedRefusal is the refusal for an edit or retire aimed at an admin-shared definition:
// only an admin changes it (in the web UI), so no request is sent.
func sharedManagedRefusal(d apitypes.ProviderDTO) error {
	// Errors print through cellText, which caps at 200 runes: the name is capped at 40 runes and
	// quoted plainly (no %q escaping growth), so the fix step is never cut off.
	hint := "; you can select it with `uzi provider use`"
	if d.Retired {
		hint = ""
	}
	return uzicli.Exitf(uzicli.ExitConflict,
		"provider \"%s\" is managed by your admin; only an admin can change it%s", capCell(cellText(d.Name), 40), hint)
}

// providerUsableRefusal refuses, before any write, a provider the list already shows cannot be the
// engine source, with the one step that fixes it. The server applies the same rules (and the
// operator allowlist, which the list does not show), so this only saves a round trip and names
// the fix; it is never the authority.
func providerUsableRefusal(d apitypes.ProviderDTO) error {
	switch {
	case d.Retired:
		return uzicli.Exitf(uzicli.ExitConflict, "provider %q is retired and cannot be used; pick another with `uzi provider list`", cellText(d.Name))
	case !d.HasKey:
		return uzicli.Exitf(uzicli.ExitConflict, "provider %q has no key; add its API key in the web Settings (keys are web-only), then run `uzi provider use %s`", cellText(d.Name), cellText(d.ID))
	case !d.KeyEnabled:
		return uzicli.Exitf(uzicli.ExitConflict, "provider %q has its key disabled; enable it in the web Settings, then run `uzi provider use %s`", cellText(d.Name), cellText(d.ID))
	}
	return nil
}

// providerUseErr maps the server's typed refusal of the source selection onto a message that
// names the fix. provider_source_unusable already carries the cause (retired, no key, key
// disabled, base URL not on the operator allowlist, provider gone); the next step is appended.
func providerUseErr(err error) error {
	var ee *uzicli.ExitError
	if errors.As(err, &ee) && ee.Reason == "provider_source_unusable" {
		return providerErr(&uzicli.ExitError{Code: ee.Code, Reason: ee.Reason, RetryAfter: ee.RetryAfter,
			Err: fmt.Errorf("%s; pick another provider or fix this one in the web Settings", strings.TrimSuffix(ee.Error(), "."))})
	}
	return providerErr(err)
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// providerErr appends the server's machine-readable reason to an error that carries one, so a
// refusal such as provider_base_url_not_allowed reads the same on a terminal as in a script.
func providerErr(err error) error {
	var ee *uzicli.ExitError
	if !errors.As(err, &ee) || ee.Reason == "" || strings.Contains(ee.Error(), ee.Reason) {
		return err
	}
	out := &uzicli.ExitError{Code: ee.Code, Err: fmt.Errorf("%s (reason: %s)", ee.Error(), ee.Reason),
		RetryAfter: ee.RetryAfter, Reason: ee.Reason}
	return out
}

// parseModelFlags turns repeated alias=model[:context_window] values into a model map. The
// context window is the part after the LAST colon, taken only when it is all digits, because a
// gateway model name may itself contain colons (for example a Bedrock id ending in ":0", which
// is kept whole; an id that ends in a non-zero ":<digits>" needs an explicit window too).
func parseModelFlags(vals []string) (apitypes.ModelMapDTO, error) {
	var mm apitypes.ModelMapDTO
	seen := map[string]bool{}
	for _, v := range vals {
		alias, rest, ok := strings.Cut(v, "=")
		alias = strings.ToLower(strings.TrimSpace(alias))
		rest = strings.TrimSpace(rest)
		if !ok || alias == "" || rest == "" {
			return mm, uzicli.Exitf(uzicli.ExitUsage, "invalid --model %q; use alias=model[:context_window], e.g. haiku=corp-haiku:200000", cellText(v))
		}
		entry := apitypes.ModelEntryDTO{Model: rest}
		if i := strings.LastIndex(rest, ":"); i > 0 && i < len(rest)-1 {
			// A zero suffix is never a window: it is the tail of an id such as "...-v1:0".
			if suffix := rest[i+1:]; isAllDigits(suffix) {
				n, err := strconv.Atoi(suffix)
				if err != nil {
					return mm, uzicli.Exitf(uzicli.ExitUsage, "invalid --model %q; the context window after the last colon is too large", cellText(v))
				}
				if n > 0 {
					entry = apitypes.ModelEntryDTO{Model: rest[:i], ContextWindow: &n}
				}
			}
		}
		if seen[alias] {
			return mm, uzicli.Exitf(uzicli.ExitUsage, "--model %s given more than once", cellText(alias))
		}
		seen[alias] = true
		switch alias {
		case "default":
			mm.Default = &entry
		case "gpt-6-astra":
			mm.GPT6Astra = &entry
		case "gpt-5.6-sol":
			mm.GPT56Sol = &entry
		case "gpt-6-sol":
			mm.GPT6Sol = &entry
		case "gpt-6.1-sol":
			mm.GPT61Sol = &entry
		case "gpt-6.2-sol":
			mm.GPT62Sol = &entry
		case "gpt-6.2-astra":
			mm.GPT62Astra = &entry
		case "gpt-6.3-astra":
			mm.GPT63Astra = &entry
		case "gpt-6-luna":
			mm.GPT6Luna = &entry
		case "haiku":
			mm.Haiku = entry
		case "sonnet":
			mm.Sonnet = &entry
		case "opus":
			mm.Opus = &entry
		case "fable":
			mm.Fable = &entry
		default:
			return mm, uzicli.Exitf(uzicli.ExitUsage, "unknown model alias %q; use a Claude alias or Codex model ID", cellText(alias))
		}
	}
	return mm, nil
}

const (
	modelEffortFlagUsage = "alias=LEVEL|off, repeatable; LEVEL is low, medium, high, xhigh or max, off sends no effort for that model; the alias must also be given with --model"
	modelEffortHelp      = "--model-effort alias=LEVEL|off sets the reasoning effort for one mapped model and is repeatable; the alias\n" +
		"must also be given with --model. LEVEL is low, medium, high, xhigh or max and replaces only uzi's built-in default:\n" +
		"any explicit choice (a run override, a template pin, your saved preference, an eval pin) still wins.\n" +
		"off sends no effort for that model whatever was requested. Without it the run's own effort applies.\n\n"
)

// applyModelEfforts sets the effort of the entries parseModelFlags built, from repeated alias=LEVEL|off
// values. An alias that no --model named, a repeat and a malformed value are usage errors; whether a value
// is a valid effort is left to validateCLIProfile, which shares the API's vocabulary and refusal text, so
// nothing here restates the level list.
func applyModelEfforts(mm *apitypes.ModelMapDTO, vals []string) error {
	seen := map[string]bool{}
	for _, v := range vals {
		alias, effort, ok := strings.Cut(v, "=")
		alias, effort = strings.ToLower(strings.TrimSpace(alias)), strings.TrimSpace(effort)
		if !ok || alias == "" || effort == "" {
			return uzicli.Exitf(uzicli.ExitUsage, "invalid --model-effort %q; use alias=LEVEL|off, e.g. haiku=high", cellText(v))
		}
		if seen[alias] {
			return uzicli.Exitf(uzicli.ExitUsage, "--model-effort %s given more than once", cellText(alias))
		}
		seen[alias] = true
		entry := modelEntryFor(mm, alias)
		if entry == nil {
			return uzicli.Exitf(uzicli.ExitUsage, "--model-effort %s: no --model %s was given; an effort applies only to a model in the --model set", cellText(alias), cellText(alias))
		}
		entry.Effort = effort
	}
	return nil
}

// modelEntryFor returns the mapped entry of an alias, or nil when the map does not carry it (or the alias is
// not one of the known ones).
func modelEntryFor(mm *apitypes.ModelMapDTO, alias string) *apitypes.ModelEntryDTO {
	switch alias {
	case "haiku":
		if mm.Haiku.Model == "" {
			return nil
		}
		return &mm.Haiku
	case "sonnet":
		return mm.Sonnet
	case "opus":
		return mm.Opus
	case "fable":
		return mm.Fable
	case "default":
		return mm.Default
	case "gpt-6-astra":
		return mm.GPT6Astra
	case "gpt-5.6-sol":
		return mm.GPT56Sol
	case "gpt-6-sol":
		return mm.GPT6Sol
	case "gpt-6.1-sol":
		return mm.GPT61Sol
	case "gpt-6.2-sol":
		return mm.GPT62Sol
	case "gpt-6.2-astra":
		return mm.GPT62Astra
	case "gpt-6.3-astra":
		return mm.GPT63Astra
	case "gpt-6-luna":
		return mm.GPT6Luna
	}
	return nil
}

// warnClaudeWindow prints a one-line plain-text stderr warning per mapped model name that contains
// "claude" (any case), whether or not a context window is set: the Claude CLI may apply its own
// window to names it recognizes as Anthropic models, ignoring both a configured window and uzi's
// 200000 default (measured at Claude Code 2.1.325). Only the fixed alias is echoed, never the
// untrusted model name.
func warnClaudeWindow(env Env, mm apitypes.ModelMapDTO) {
	h := mm.Haiku
	for _, e := range []struct {
		alias string
		m     *apitypes.ModelEntryDTO
	}{{"haiku", &h}, {"sonnet", mm.Sonnet}, {"opus", mm.Opus}, {"fable", mm.Fable}} {
		if e.m == nil || !strings.Contains(strings.ToLower(e.m.Model), "claude") {
			continue
		}
		_, _ = fmt.Fprintf(env.Stderr, "warning: --model %s: the Claude CLI may ignore the context window (configured or uzi's 200000 default) for model names it recognizes as Anthropic models, such as claude-sonnet-4-5 (measured at Claude Code 2.1.325)\n", e.alias)
	}
}

// providerKeyShapeWarningLine is the closed vocabulary of the key_shape_warning member of a
// provider Test result (PRD #4322 D38): the two reasons an up-to-date worker refuses cross-checks
// with the key. It returns the fixed stderr line for exactly those two values and known=false for
// anything else, including "", so a value the server sends outside the vocabulary is never echoed,
// printed or passed on to a script.
func providerKeyShapeWarningLine(v string) (line string, known bool) {
	const tail = " Runs, the judge, jobs and chat still use it; to use cross-check on this provider, replace the key in the web Settings."
	const head = "warning: up-to-date workers refuse cross-checks with this key: it "
	switch v {
	case "structural_character":
		return head + "contains a quote, backslash, comma, colon, bracket or brace." + tail, true
	case "number_only":
		return head + "is made only of number characters (digits, ., e, E, + or -)." + tail, true
	}
	return "", false
}

// providerEffortCaveat is the fixed line printed under the effort result: what a pass does not show.
const providerEffortCaveat = "A pass means only that the gateway accepted this one request; it may ignore effort, or behave differently for another model, a run override or a subagent."

// The closed vocabularies of the effort_check member of a provider Test result (issue #5112). A
// value the server sends outside them is never echoed: text prints a fixed word, --json drops it.
var (
	providerEffortOutcomes = []string{"accepted", "rejected", "inconclusive", "not_run"}
	providerEffortSources  = []string{"requested", "user_default", "provider_model", "builtin"}
	// providerEffortNotRunLabels maps a not_run reason to its fixed text.
	providerEffortNotRunLabels = map[string]string{
		"auth_not_ok":      "authentication did not succeed",
		"runtime_default":  "Runtime default (no effort level is sent)",
		"level_required":   "this provider is tested only with an explicit level (pass --effort)",
		"model_effort_off": "this provider model sets effort off (no effort level is sent)",
		"no_wire_value":    "this gateway has no effort value to send for this level",
	}
)

// providerEffortCheckLine is the one text line for the effort check, built only from the known
// vocabulary: an outcome or level outside it prints the word "unrecognised", a not_run reason outside
// it prints "reason not recognised", and the one free-form field, the model, passes through
// cellText. A nil check is a server that predates it.
func providerEffortCheckLine(ec *apitypes.ProviderEffortCheckDTO) string {
	if ec == nil {
		return "effort: not reported by this server"
	}
	if !slices.Contains(providerEffortOutcomes, ec.Outcome) {
		return "effort: unrecognised"
	}
	if ec.Outcome == "not_run" {
		// The same fixed wording as the web: "Effort check not run: <label>".
		label, ok := providerEffortNotRunLabels[ec.Reason]
		switch {
		case ec.Reason == "":
			return "Effort check not run"
		case !ok:
			return "Effort check not run: reason not recognised"
		}
		return "Effort check not run: " + label
	}
	level := "unrecognised level"
	if slices.Contains(crossCheckEffortLevels, ec.Level) {
		level = ec.Level
	}
	detail := level
	if model := cellText(ec.Model); model != "" {
		detail += ", model " + model
	}
	return "effort: " + ec.Outcome + " (" + detail + ")"
}

// providerEffortCheckOut is the --json form of the effort check: only values from the known
// vocabulary, plus the level and the cell-sanitised model.
type providerEffortCheckOut struct {
	Outcome string `json:"outcome"`
	Level   string `json:"level,omitempty"`
	Model   string `json:"model,omitempty"`
	Source  string `json:"source,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// providerEffortCheckJSON whitelists an effort check for --json. An unknown outcome drops the whole
// member; an unknown reason, source or level drops just that field. Nil in, nil out.
func providerEffortCheckJSON(ec *apitypes.ProviderEffortCheckDTO) *providerEffortCheckOut {
	if ec == nil || !slices.Contains(providerEffortOutcomes, ec.Outcome) {
		return nil
	}
	out := &providerEffortCheckOut{Outcome: ec.Outcome, Model: cellText(ec.Model)}
	if slices.Contains(crossCheckEffortLevels, ec.Level) {
		out.Level = ec.Level
	}
	if slices.Contains(providerEffortSources, ec.Source) {
		out.Source = ec.Source
	}
	if _, ok := providerEffortNotRunLabels[ec.Reason]; ok && ec.Outcome == "not_run" {
		out.Reason = ec.Reason
	}
	return out
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// modelsCell renders the model map for the MODELS column: alias=model[:window], then " (effort X)" when
// the entry pins an effort (issue #5115), in the order
// Claude aliases followed by Codex slots, skipping unmapped entries.
func modelsCell(m apitypes.ModelMapDTO) string {
	var parts []string
	add := func(alias string, e *apitypes.ModelEntryDTO) {
		if e == nil || e.Model == "" {
			return
		}
		s := alias + "=" + cellText(e.Model)
		if e.ContextWindow != nil {
			s += ":" + strconv.Itoa(*e.ContextWindow)
		}
		if e.Effort != "" {
			s += " (effort " + cellText(e.Effort) + ")"
		}
		parts = append(parts, s)
	}
	h := m.Haiku
	add("haiku", &h)
	add("sonnet", m.Sonnet)
	add("opus", m.Opus)
	add("fable", m.Fable)
	add("default", m.Default)
	add("gpt-6-astra", m.GPT6Astra)
	add("gpt-5.6-sol", m.GPT56Sol)
	add("gpt-6-sol", m.GPT6Sol)
	add("gpt-6.1-sol", m.GPT61Sol)
	add("gpt-6.2-sol", m.GPT62Sol)
	add("gpt-6.2-astra", m.GPT62Astra)
	add("gpt-6.3-astra", m.GPT63Astra)
	add("gpt-6-luna", m.GPT6Luna)
	return strings.Join(parts, " ")
}

// providerKeyCell renders KEY: "no" without a key, "disabled" with a key switched off, else "yes". For an
// organization-funded definition (credential mode operator_key, PRD #4540) the key is the organization's
// and not yours, so the cell names the mode: "organization key" when it is usable, "organization key
// (disabled)" when switched off and "organization key (none)" when no key is set. All values are fixed
// literals, so no server text is drawn here.
func providerKeyCell(d apitypes.ProviderDTO) string {
	if d.CredentialMode != nil && *d.CredentialMode == "operator_key" {
		switch {
		case !d.HasKey:
			return "organization key (none)"
		case !d.KeyEnabled:
			return "organization key (disabled)"
		default:
			return "organization key"
		}
	}
	switch {
	case !d.HasKey:
		return "no"
	case !d.KeyEnabled:
		return "disabled"
	default:
		return "yes"
	}
}

// providerTestCell renders TEST as "<auth>/<tool>", or "-" when the provider was never tested.
func providerTestCell(p *apitypes.ProviderProbeDTO) string {
	if p == nil {
		return "-"
	}
	return cellText(p.AuthResult) + "/" + dashOr(cellText(p.ToolResult))
}

// probeHint explains the two outcomes a user can act on; the result strings themselves are
// printed verbatim above it.
func probeHint(p *apitypes.ProviderProbeDTO) string {
	switch p.AuthResult {
	case "rejected":
		return "The gateway rejected the key: check the key and the auth style in the web Settings."
	case "inconclusive":
		return "The auth check was inconclusive: the gateway could not be judged (network error, timeout or unexpected reply)."
	}
	return ""
}

func printProvider(p *uzicli.Printer, d apitypes.ProviderDTO) {
	p.Printf("Provider %q (%s)\n", cellText(d.Name), cellText(d.ID))
	p.Printf("  engine: %s\n", cellText(d.Engine))
	p.Printf("  url:    %s\n", cellText(d.BaseURL))
	p.Printf("  auth:   %s\n", cellText(d.AuthStyle))
	p.Printf("  models: %s\n", dashOr(modelsCell(d.ModelMap)))
	p.Printf("  key:    %s\n", providerKeyCell(d))
}

// providerManagedCell renders MANAGED BY: "admin" for an admin-shared definition, "you" for your own.
// Both values are fixed literals, so no server text is drawn here.
func providerManagedCell(d apitypes.ProviderDTO) string {
	if isSharedProvider(d) {
		return "admin"
	}
	return "you"
}

// providerProtocol rejects absent or unknown stored engines rather than defaulting them.
func providerProtocol(engine string) (string, error) {
	switch engine {
	case providers.EngineClaude:
		return providers.ProtocolAnth, nil
	case providers.EngineCodex:
		return providers.ProtocolResponses, nil
	default:
		return "", uzicli.Exitf(uzicli.ExitUsage, "invalid provider engine %q; use claude or codex", cellText(engine))
	}
}

func validateCLIProfile(engine, protocol, auth string, mm apitypes.ModelMapDTO) error {
	// The DTO and shared core use the same wire vocabulary.
	data, err := json.Marshal(mm)
	if err != nil {
		return err
	}
	var models providers.ModelMap
	if err := json.Unmarshal(data, &models); err != nil {
		return err
	}
	if err := providers.ValidateProfile(engine, protocol, auth, models); err != nil {
		return uzicli.Exitf(uzicli.ExitUsage, "invalid provider profile: %s", err)
	}
	return nil
}
