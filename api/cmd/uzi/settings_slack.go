package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// slackUnaffectedLine names the Slack posts the per-class choices do not turn off, and says what
// quiet hours do to them: all but account notices can wait for the window to end, decisions only
// with the opt-in.
const slackUnaffectedLine = "Not affected by the ping choices above: decisions, holds that need you, scope-capped completions, credential switches, account notices. " +
	"Quiet hours can hold all but account notices until the window ends (decisions only with --decisions-respect-quiet)."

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
			"also be off. Decisions, holds that need you, scope-capped completions and credential\n" +
			"switches are not affected by these choices, and account notices always post.\n\n" +
			"Quiet hours hold pings back until the window ends, then post one summary. They hold\n" +
			"back holds that need you, scope-capped completions and credential switches too, and\n" +
			"decisions only with --decisions-respect-quiet; account notices are never held. The\n" +
			"window is read in your Slack time zone, or UTC when Slack did not report one.\n\n" +
			"The live run card is compact unless run card details are on (--show-run-details);\n" +
			"finished-run cards are unchanged.",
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
	var quiet string
	var decisionsRespectQuiet, showRunDetails bool
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Set which Slack events ping you",
		Long: "Set which Slack events ping you. Pass one or more flags; a setting you omit keeps its\n" +
			"current value.\n\n" +
			"--outcome, --progress and --health take ping or card-only. --automation takes ping or off.\n\n" +
			"--quiet takes a window as HH:MM-HH:MM (24-hour, in your Slack time zone, for example\n" +
			"22:00-08:00; it may cross midnight and the two times must differ; the en dash that get\n" +
			"prints works too), or off to turn quiet hours off. --decisions-respect-quiet makes\n" +
			"plans and questions that need you wait for the window to end too;\n" +
			"--decisions-respect-quiet=false turns that off.\n\n" +
			"The live run card in Slack is compact unless --show-run-details is on, which adds the\n" +
			"Now note, last activity and details line; --show-run-details=false returns to the\n" +
			"compact card. Finished-run cards are unchanged.",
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
			if cmd.Flags().Changed("quiet") {
				start, end, err := parseSlackQuiet(quiet)
				if err != nil {
					return uzicli.Exitf(uzicli.ExitUsage, "%v", err)
				}
				req.QuietStart, req.QuietEnd = &start, &end
				changed++
			}
			if cmd.Flags().Changed("decisions-respect-quiet") {
				v := decisionsRespectQuiet
				req.DecisionsRespectQuiet = &v
				changed++
			}
			if cmd.Flags().Changed("show-run-details") {
				v := showRunDetails
				req.ShowRunDetails = &v
				changed++
			}
			if changed == 0 {
				return uzicli.Exitf(uzicli.ExitUsage, "nothing to set: pass at least one of --outcome, --progress, --health, --automation, --quiet, --decisions-respect-quiet or --show-run-details")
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
	cmd.Flags().StringVar(&quiet, "quiet", "", "quiet hours as HH:MM-HH:MM in your Slack time zone (for example 22:00-08:00), or off")
	cmd.Flags().BoolVar(&decisionsRespectQuiet, "decisions-respect-quiet", false, "let plans and questions that need you wait for quiet hours to end too (=false to turn off)")
	cmd.Flags().BoolVar(&showRunDetails, "show-run-details", false, "show the Now note, last activity and details line on the live run card (=false for the compact card)")
	return cmd
}

// parseSlackQuiet reads the --quiet value: off (both times empty, which turns quiet hours off) or
// a window as exactly HH:MM-HH:MM, with 00:00 to 23:59 on each side and different times. The
// separator may also be the en dash `settings slack get` prints, so its output pastes back. The
// server revalidates; this only gives the early, readable message before any request.
func parseSlackQuiet(s string) (start, end string, err error) {
	v := strings.TrimSpace(s)
	if strings.EqualFold(v, "off") {
		return "", "", nil
	}
	start, end, ok := strings.Cut(strings.ReplaceAll(v, "–", "-"), "-")
	if !ok || !validSlackClock(start) || !validSlackClock(end) {
		return "", "", fmt.Errorf("invalid --quiet %q: use HH:MM-HH:MM in 24-hour time (for example 22:00-08:00), or off", s)
	}
	if start == end {
		return "", "", fmt.Errorf("invalid --quiet %q: the start and end times must be different", s)
	}
	return start, end, nil
}

// validSlackClock reports whether s is exactly "HH:MM" with two digits each, 00:00 to 23:59.
func validSlackClock(s string) bool {
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return (s[0]-'0')*10+(s[1]-'0') < 24 && (s[3]-'0')*10+(s[4]-'0') < 60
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

// slackQuietWords renders the quiet window as "22:00–08:00", or "off" when it is not set. Both
// times must be present: a half-set window from a misbehaving server reads as off, never as a
// window the server would not apply.
func slackQuietWords(p apitypes.SlackNotifyPrefsDTO) string {
	if p.QuietStart == "" || p.QuietEnd == "" {
		return "off"
	}
	return crossCheckPlain(p.QuietStart) + "–" + crossCheckPlain(p.QuietEnd)
}

// slackRunCardWords renders the show-run-details preference for people.
func slackRunCardWords(p apitypes.SlackNotifyPrefsDTO) string {
	if p.ShowRunDetails {
		return "shown"
	}
	return "hidden (compact card)"
}

// slackZoneLine says which time zone the quiet window is read in and where it came from. A server
// that predates quiet hours reports neither a zone nor a source, so it prints no line.
func slackZoneLine(p apitypes.SlackNotifyPrefsDTO) string {
	tz := crossCheckPlain(p.TZ)
	if tz == "" {
		tz = "unknown"
	}
	switch p.TZSource {
	case apitypes.SlackTZSourceSlack:
		return "Time zone: " + tz + " (from Slack)"
	case apitypes.SlackTZSourceUTCFallback:
		return "Time zone: UTC (Slack did not report a time zone)"
	}
	if p.TZ == "" {
		return ""
	}
	return "Time zone: " + tz
}

// printSlackPrefs renders the preferences for `settings slack get` and `settings slack set`: the
// DTO under --json, else one line per class, the Run card details line, the quiet hours and their
// zone, and the line naming what the class choices leave alone.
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
	p.Println("Run card details: " + slackRunCardWords(prefs))
	p.Println("Quiet hours: " + slackQuietWords(prefs))
	decisions := "no"
	if prefs.DecisionsRespectQuiet {
		decisions = "yes"
	}
	p.Println("Decisions wait during quiet hours: " + decisions)
	if line := slackZoneLine(prefs); line != "" {
		p.Println(line)
	}
	p.Println(slackUnaffectedLine)
	return nil
}

// slackSummaryLine is the one-line form `settings get` appends. Quiet hours appear only when set;
// the run card details setting is always named, in the words `get` uses.
func slackSummaryLine(prefs apitypes.SlackNotifyPrefsDTO) string {
	names := []string{"run finished", "progress", "health", "automation"}
	parts := make([]string, 0, len(names)+2)
	for i, v := range slackPrefValues(prefs) {
		parts = append(parts, names[i]+" "+slackValueWords(v))
	}
	if quiet := slackQuietWords(prefs); quiet != "off" {
		parts = append(parts, "quiet hours "+quiet)
	}
	parts = append(parts, "run card details "+slackRunCardWords(prefs))
	return "Slack pings: " + strings.Join(parts, " · ")
}
