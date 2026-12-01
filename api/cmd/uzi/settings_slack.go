package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// slackAlwaysPostedLine names the Slack posts no preference turns off.
const slackAlwaysPostedLine = "Always posted: decisions, holds that need you, scope-capped completions, credential switches, account notices"

// slackPrefClass describes one configurable Slack notification class (PRD #4849): its flag, the
// values the server accepts for it (wire spelling) and how `get` labels it.
type slackPrefClass struct {
	flag    string
	label   string
	allowed []string
}

var slackPrefClasses = []slackPrefClass{
	{"outcome", "Run finished (outcome)", []string{apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly}},
	{"progress", "Progress", []string{apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly}},
	{"health", "Health", []string{apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly}},
	{"automation", "Automation", []string{apitypes.SlackNotifyPing, apitypes.SlackNotifyOff}},
}

// newSettingsSlackCmd is `uzi settings slack` (PRD #4849): read and set which Slack events ping you.
func newSettingsSlackCmd(env Env, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "slack",
		Short: "Show or set which Slack events ping you",
		Long: "Show or set which Slack events ping you. Each class is either ping (a Slack message\n" +
			"that notifies you) or card only (the live run card updates quietly); automation can\n" +
			"also be off. Decisions, holds that need you, scope-capped completions, credential\n" +
			"switches and account notices always post.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newSettingsSlackGetCmd(env, gf), newSettingsSlackSetCmd(env, gf))
	return cmd
}

func newSettingsSlackGetCmd(env Env, gf *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "get",
		Short: "Show your Slack notification preferences",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			prefs, err := c.GetMySlackPrefs(cmd.Context())
			if err != nil {
				return err
			}
			return printSlackPrefs(env.printer(gf), prefs)
		},
	}
}

func newSettingsSlackSetCmd(env Env, gf *globalFlags) *cobra.Command {
	values := make(map[string]*string, len(slackPrefClasses))
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Set which Slack events ping you",
		Long: "Set which Slack events ping you. Pass one or more flags; a class you omit keeps its\n" +
			"current value.\n\n" +
			"--outcome, --progress and --health take ping or card-only. --automation takes ping or off.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var req uzicli.SlackPrefsUpdate
			targets := map[string]**string{
				"outcome": &req.Outcome, "progress": &req.Progress, "health": &req.Health, "automation": &req.Automation,
			}
			changed := 0
			for _, class := range slackPrefClasses {
				if !cmd.Flags().Changed(class.flag) {
					continue
				}
				wire, err := parseSlackPrefValue(class, *values[class.flag])
				if err != nil {
					return uzicli.Exitf(uzicli.ExitUsage, "%v", err)
				}
				*targets[class.flag] = &wire
				changed++
			}
			if changed == 0 {
				return uzicli.Exitf(uzicli.ExitUsage, "nothing to set: pass at least one of --outcome, --progress, --health or --automation")
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			prefs, err := c.SetMySlackPrefs(cmd.Context(), req)
			if err != nil {
				return err
			}
			return printSlackPrefs(env.printer(gf), prefs)
		},
	}
	for _, class := range slackPrefClasses {
		values[class.flag] = new(string)
		cmd.Flags().StringVar(values[class.flag], class.flag, "", "ping or "+slackPrefChoices(class)[1])
	}
	return cmd
}

// slackPrefChoices is the CLI spelling of a class's two values: card_only is shown as card-only.
func slackPrefChoices(class slackPrefClass) []string {
	out := make([]string, len(class.allowed))
	for i, v := range class.allowed {
		out[i] = strings.ReplaceAll(v, "_", "-")
	}
	return out
}

// parseSlackPrefValue maps the CLI spelling (card-only, also card_only) to the wire value and
// rejects anything the class does not accept. The server revalidates; this only gives the early,
// readable message before any request.
func parseSlackPrefValue(class slackPrefClass, s string) (string, error) {
	wire := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "_")
	for _, a := range class.allowed {
		if wire == a {
			return a, nil
		}
	}
	choices := slackPrefChoices(class)
	return "", fmt.Errorf("invalid --%s %q: use %s or %s", class.flag, s, choices[0], choices[1])
}

// slackPrefValues returns the DTO's value for each class, in slackPrefClasses order.
func slackPrefValues(p apitypes.SlackNotifyPrefsDTO) []string {
	return []string{p.Outcome, p.Progress, p.Health, p.Automation}
}

// slackValueWords renders a wire value for people: card_only is "card only". The Printer
// (uzicli Printer.Println -> sanitizeArgs) is the primary guard that keeps an unknown value from
// a newer server from injecting control sequences into text output; crossCheckPlain here is
// defence in depth.
func slackValueWords(v string) string {
	if v == "" {
		return "unknown"
	}
	return crossCheckPlain(strings.ReplaceAll(v, "_", " "))
}

// printSlackPrefs renders the preferences for `settings slack get` and `settings slack set`: the
// DTO under --json, else one line per class and the line naming what always posts.
func printSlackPrefs(p *uzicli.Printer, prefs apitypes.SlackNotifyPrefsDTO) error {
	if p.Format == uzicli.FormatJSON {
		return p.JSON(prefs)
	}
	for i, v := range slackPrefValues(prefs) {
		word := slackValueWords(v)
		if v == apitypes.SlackNotifyPing {
			word = "ping me"
		}
		p.Println(slackPrefClasses[i].label + ": " + word)
	}
	p.Println(slackAlwaysPostedLine)
	return nil
}

// slackSummaryLine is the one-line form `settings get` appends.
func slackSummaryLine(prefs apitypes.SlackNotifyPrefsDTO) string {
	names := []string{"run finished", "progress", "health", "automation"}
	parts := make([]string, len(names))
	for i, v := range slackPrefValues(prefs) {
		parts[i] = names[i] + " " + slackValueWords(v)
	}
	return "Slack pings: " + strings.Join(parts, " · ")
}
