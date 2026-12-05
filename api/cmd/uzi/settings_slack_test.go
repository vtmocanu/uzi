package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// slackPrefsFixture is a stored row with no quiet hours, read in the UTC fallback zone.
func slackPrefsFixture() *apitypes.SlackNotifyPrefsDTO {
	return &apitypes.SlackNotifyPrefsDTO{
		Outcome: "ping", Progress: "card_only", Health: "ping", Automation: "off",
		TZ: "UTC", TZSource: apitypes.SlackTZSourceUTCFallback,
	}
}

// slackPrefsQuietFixture is a stored row with an overnight window, decisions opted in, and a zone
// Slack reported.
func slackPrefsQuietFixture() *apitypes.SlackNotifyPrefsDTO {
	p := slackPrefsFixture()
	p.QuietStart, p.QuietEnd, p.DecisionsRespectQuiet = "22:00", "08:00", true
	p.TZ, p.TZSource = "Europe/Bucharest", apitypes.SlackTZSourceSlack
	return p
}

// slackUnaffectedText is the last line of `get` and `set`: what the class choices leave alone and
// what quiet hours may still hold.
const slackUnaffectedText = "Not affected by the ping choices above: decisions, holds that need you, scope-capped completions, credential switches, account notices. " +
	"Quiet hours can hold all but account notices until the window ends (decisions only with --decisions-respect-quiet).\n"

// slackPrefsDigestFixture is slackPrefsQuietFixture with a daily digest at 08:30.
func slackPrefsDigestFixture() *apitypes.SlackNotifyPrefsDTO {
	p := slackPrefsQuietFixture()
	at := "08:30"
	p.DigestAt = &at
	return p
}

const slackClassLines = "Run finished (outcome): ping me\n" +
	"Progress: card only\n" +
	"Health: ping me\n" +
	"Automation: off\n" +
	"Run card details: hidden (compact card)\n"

func TestSettingsSlackGetRunCardDetails(t *testing.T) {
	for _, c := range []struct {
		shown bool
		want  string
	}{{true, "Run card details: shown\n"}, {false, "Run card details: hidden (compact card)\n"}} {
		p := slackPrefsFixture()
		p.ShowRunDetails = c.shown
		out, stderr, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: p}), "settings", "slack", "get")
		if code != 0 || stderr != "" || !strings.Contains(out, "Automation: off\n"+c.want+"Quiet hours: off\n") {
			t.Errorf("shown=%v: exit %d stderr %q output %q", c.shown, code, stderr, out)
		}
		jout, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: p}), "settings", "slack", "get", "--json")
		if want := `"show_run_details": ` + map[bool]string{true: "true", false: "false"}[c.shown]; code != 0 || !strings.Contains(jout, want) {
			t.Errorf("shown=%v: json lacks %s: %s", c.shown, want, jout)
		}
	}
}

func TestSettingsSlackSetShowRunDetails(t *testing.T) {
	for _, c := range []struct{ args, body, line string }{
		{"--show-run-details", `{"show_run_details":true}`, "Run card details: shown\n"},
		{"--show-run-details=true", `{"show_run_details":true}`, "Run card details: shown\n"},
		{"--show-run-details=false", `{"show_run_details":false}`, "Run card details: hidden (compact card)\n"},
	} {
		fc := &uzicli.FakeClient{}
		out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", c.args)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", c.args, code, stderr)
		}
		got, _ := json.Marshal(fc.LastSlackPrefsUpdate)
		if string(got) != c.body || !strings.Contains(out, c.line) {
			t.Errorf("%s: sent %s, output %q", c.args, got, out)
		}
	}
	// Other flags leave it out of the body.
	fc := &uzicli.FakeClient{}
	if _, _, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--outcome", "ping"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got, _ := json.Marshal(fc.LastSlackPrefsUpdate); strings.Contains(string(got), "show_run_details") {
		t.Errorf("unset flag sent: %s", got)
	}
	// Nothing to set names the new flag.
	_, stderr, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "settings", "slack", "set")
	if code != uzicli.ExitUsage || !strings.Contains(stderr, "--decisions-respect-quiet, --digest or --show-run-details") {
		t.Errorf("exit %d stderr %q", code, stderr)
	}
}

func TestSettingsGetSlackSummaryRunCardDetails(t *testing.T) {
	p := slackPrefsFixture()
	p.ShowRunDetails = true
	out, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: p, Effective: &apitypes.EffectiveSettingsDTO{}}), "settings", "get")
	want := "Slack pings: run finished ping · progress card only · health ping · automation off · run card details shown · daily digest off\n"
	if code != 0 || !strings.HasSuffix(out, "\n"+want) {
		t.Fatalf("exit %d: summary lacks %q: %s", code, want, out)
	}
}

func TestSettingsSlackGetText(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "get")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want := slackClassLines +
		"Quiet hours: off\n" +
		"Decisions wait during quiet hours: no\n" +
		"Daily digest: off\n" +
		"Time zone: UTC (Slack did not report a time zone)\n" +
		slackUnaffectedText
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
	if fc.SlackPrefsGets != 1 || fc.SlackPrefsSets != 0 {
		t.Fatalf("gets=%d sets=%d", fc.SlackPrefsGets, fc.SlackPrefsSets)
	}
}

func TestSettingsSlackGetQuietHours(t *testing.T) {
	halfSet := slackPrefsQuietFixture()
	halfSet.QuietEnd = ""
	legacy := slackPrefsFixture()
	legacy.TZ, legacy.TZSource = "", ""
	unknownSource := slackPrefsQuietFixture()
	unknownSource.TZSource = "future_source"
	cases := []struct {
		name  string
		prefs *apitypes.SlackNotifyPrefsDTO
		want  string
	}{
		{"window, decisions wait, zone from Slack", slackPrefsQuietFixture(),
			"Quiet hours: 22:00–08:00\nDecisions wait during quiet hours: yes\nDaily digest: off\nTime zone: Europe/Bucharest (from Slack)\n"},
		{"window, UTC fallback", func() *apitypes.SlackNotifyPrefsDTO {
			p := slackPrefsQuietFixture()
			p.DecisionsRespectQuiet, p.TZ, p.TZSource = false, "UTC", apitypes.SlackTZSourceUTCFallback
			return p
		}(), "Quiet hours: 22:00–08:00\nDecisions wait during quiet hours: no\nDaily digest: off\nTime zone: UTC (Slack did not report a time zone)\n"},
		{"opted in while quiet hours are off", func() *apitypes.SlackNotifyPrefsDTO {
			p := slackPrefsFixture()
			p.DecisionsRespectQuiet = true
			return p
		}(), "Quiet hours: off\nDecisions wait during quiet hours: yes\nDaily digest: off\nTime zone: UTC (Slack did not report a time zone)\n"},
		{"half-set window reads as off", halfSet,
			"Quiet hours: off\nDecisions wait during quiet hours: yes\nDaily digest: off\nTime zone: Europe/Bucharest (from Slack)\n"},
		{"server that predates quiet hours prints no zone", legacy,
			"Quiet hours: off\nDecisions wait during quiet hours: no\nDaily digest: off\n"},
		{"unknown zone source still names the zone", unknownSource,
			"Quiet hours: 22:00–08:00\nDecisions wait during quiet hours: yes\nDaily digest: off\nTime zone: Europe/Bucharest\n"},
		{"digest time with the zone from Slack", slackPrefsDigestFixture(),
			"Quiet hours: 22:00–08:00\nDecisions wait during quiet hours: yes\nDaily digest: 08:30\nTime zone: Europe/Bucharest (from Slack)\n"},
		{"digest time while quiet hours are off, UTC fallback", func() *apitypes.SlackNotifyPrefsDTO {
			p := slackPrefsFixture()
			at := "07:05"
			p.DigestAt = &at
			return p
		}(), "Quiet hours: off\nDecisions wait during quiet hours: no\nDaily digest: 07:05\nTime zone: UTC (Slack did not report a time zone)\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, stderr, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: c.prefs}), "settings", "slack", "get")
			if code != 0 || stderr != "" {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			want := slackClassLines + c.want +
				slackUnaffectedText
			if out != want {
				t.Fatalf("output = %q, want %q", out, want)
			}
		})
	}
}

func TestSettingsSlackGetJSON(t *testing.T) {
	for name, fixture := range map[string]*apitypes.SlackNotifyPrefsDTO{
		"quiet hours off": slackPrefsFixture(),
		"quiet hours set": slackPrefsQuietFixture(),
		"digest set":      slackPrefsDigestFixture(),
	} {
		fc := &uzicli.FakeClient{SlackPrefs: fixture}
		out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "get", "--json")
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", name, code, stderr)
		}
		// DeepEqual, not !=: DigestAt is a pointer, and the values must match, not the addresses.
		var got apitypes.SlackNotifyPrefsDTO
		if err := json.Unmarshal([]byte(out), &got); err != nil || !reflect.DeepEqual(got, *fixture) {
			t.Fatalf("%s: json = %q (%v)", name, out, err)
		}
	}
	// The wire names are the server's, so a script can read them.
	out, _, _ := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsDigestFixture()}), "settings", "slack", "get", "--json")
	for _, key := range []string{`"quiet_start": "22:00"`, `"quiet_end": "08:00"`, `"decisions_respect_quiet": true`, `"digest_at": "08:30"`, `"tz": "Europe/Bucharest"`, `"tz_source": "slack"`} {
		if !strings.Contains(out, key) {
			t.Errorf("json lacks %s: %s", key, out)
		}
	}
	// Digest off is a null, not a missing key.
	out, _, _ = runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}), "settings", "slack", "get", "--json")
	if !strings.Contains(out, `"digest_at": null`) {
		t.Errorf("digest off should print digest_at null: %s", out)
	}
	// A server that predates the digest sent no key, so the JSON has none either.
	out, _, _ = runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsFixture(), SlackPrefsOmitDigest: true}), "settings", "slack", "get", "--json")
	if strings.Contains(out, "digest_at") || !strings.Contains(out, `"tz_source": "utc_fallback"`) {
		t.Errorf("older server json must omit digest_at and keep the rest: %s", out)
	}
}

// get against a server that sends digest_at: null prints "off", and one that omits the key prints
// no digest line at all (it never claims "off" for a server that does not know the digest).
func TestSettingsSlackGetDigestLine(t *testing.T) {
	out, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}), "settings", "slack", "get")
	if code != 0 || !strings.Contains(out, "Daily digest: off\n") {
		t.Fatalf("null digest_at: exit %d, output %q", code, out)
	}
	out, _, code = runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsDigestFixture()}), "settings", "slack", "get")
	if code != 0 || !strings.Contains(out, "Daily digest: 08:30\nTime zone: Europe/Bucharest (from Slack)\n") {
		t.Fatalf("digest time with its zone: exit %d, output %q", code, out)
	}
	out, _, code = runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsFixture(), SlackPrefsOmitDigest: true}), "settings", "slack", "get")
	if code != 0 || strings.Contains(strings.ToLower(out), "digest") {
		t.Fatalf("older server (no digest_at): exit %d, output must name no digest: %q", code, out)
	}
	if !strings.Contains(out, "Time zone: UTC (Slack did not report a time zone)\n") {
		t.Errorf("the zone line must remain: %q", out)
	}
}

func TestSettingsSlackGetErrorExits(t *testing.T) {
	// The unstubbed fake answers 404, like a server that predates the route.
	_, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "settings", "slack", "get")
	if code != uzicli.ExitNotFound {
		t.Fatalf("exit %d, want %d", code, uzicli.ExitNotFound)
	}
}

func TestSettingsSlackSetFlagMapping(t *testing.T) {
	cardOnly, ping, off := "card_only", "ping", "off"
	nightStart, nightEnd, dayStart, dayEnd, midnight, lastMinute, none := "22:00", "08:00", "08:00", "17:30", "00:00", "23:59", ""
	yes, no := true, false
	digestOnly, digestAt, digestMidnight, digestLast := "digest_only", "08:30", "00:00", "23:59"
	cases := []struct {
		name string
		args []string
		want uzicli.SlackPrefsUpdate
	}{
		{"automation digest-only", []string{"--automation", "digest-only"}, uzicli.SlackPrefsUpdate{Automation: &digestOnly}},
		{"automation digest_only", []string{"--automation", "digest_only"}, uzicli.SlackPrefsUpdate{Automation: &digestOnly}},
		{"automation digest-only mixed case", []string{"--automation", " Digest-Only "}, uzicli.SlackPrefsUpdate{Automation: &digestOnly}},
		{"digest time", []string{"--digest", "08:30"}, uzicli.SlackPrefsUpdate{DigestAt: &digestAt}},
		{"digest time with equals", []string{"--digest=08:30"}, uzicli.SlackPrefsUpdate{DigestAt: &digestAt}},
		{"digest padded", []string{"--digest", " 08:30 "}, uzicli.SlackPrefsUpdate{DigestAt: &digestAt}},
		{"digest midnight", []string{"--digest", "00:00"}, uzicli.SlackPrefsUpdate{DigestAt: &digestMidnight}},
		{"digest last minute", []string{"--digest", "23:59"}, uzicli.SlackPrefsUpdate{DigestAt: &digestLast}},
		{"digest off", []string{"--digest", "off"}, uzicli.SlackPrefsUpdate{DigestAt: &none}},
		{"digest off mixed case", []string{"--digest", " OFF "}, uzicli.SlackPrefsUpdate{DigestAt: &none}},
		{"digest-only automation with its time", []string{"--digest", "08:30", "--automation", "digest-only"},
			uzicli.SlackPrefsUpdate{Automation: &digestOnly, DigestAt: &digestAt}},
		{"outcome card-only", []string{"--outcome", "card-only"}, uzicli.SlackPrefsUpdate{Outcome: &cardOnly}},
		{"outcome card_only", []string{"--outcome", "card_only"}, uzicli.SlackPrefsUpdate{Outcome: &cardOnly}},
		{"progress ping", []string{"--progress", "ping"}, uzicli.SlackPrefsUpdate{Progress: &ping}},
		{"progress card-only", []string{"--progress=card-only"}, uzicli.SlackPrefsUpdate{Progress: &cardOnly}},
		{"health card_only", []string{"--health", "card_only"}, uzicli.SlackPrefsUpdate{Health: &cardOnly}},
		{"health mixed case", []string{"--health", " Card-Only "}, uzicli.SlackPrefsUpdate{Health: &cardOnly}},
		{"automation off", []string{"--automation", "off"}, uzicli.SlackPrefsUpdate{Automation: &off}},
		{"automation ping", []string{"--automation", "ping"}, uzicli.SlackPrefsUpdate{Automation: &ping}},
		{"several", []string{"--outcome", "ping", "--health", "card-only", "--automation", "off"},
			uzicli.SlackPrefsUpdate{Outcome: &ping, Health: &cardOnly, Automation: &off}},
		{"quiet overnight", []string{"--quiet", "22:00-08:00"}, uzicli.SlackPrefsUpdate{QuietStart: &nightStart, QuietEnd: &nightEnd}},
		{"quiet with the en dash get prints", []string{"--quiet", "22:00–08:00"}, uzicli.SlackPrefsUpdate{QuietStart: &nightStart, QuietEnd: &nightEnd}},
		{"quiet with equals", []string{"--quiet=22:00-08:00"}, uzicli.SlackPrefsUpdate{QuietStart: &nightStart, QuietEnd: &nightEnd}},
		{"quiet within a day", []string{"--quiet", " 08:00-17:30 "}, uzicli.SlackPrefsUpdate{QuietStart: &dayStart, QuietEnd: &dayEnd}},
		{"quiet from midnight to the last minute", []string{"--quiet", "00:00-23:59"}, uzicli.SlackPrefsUpdate{QuietStart: &midnight, QuietEnd: &lastMinute}},
		{"quiet off", []string{"--quiet", "off"}, uzicli.SlackPrefsUpdate{QuietStart: &none, QuietEnd: &none}},
		{"quiet off mixed case", []string{"--quiet", " OFF "}, uzicli.SlackPrefsUpdate{QuietStart: &none, QuietEnd: &none}},
		{"decisions respect quiet", []string{"--decisions-respect-quiet"}, uzicli.SlackPrefsUpdate{DecisionsRespectQuiet: &yes}},
		{"decisions respect quiet true", []string{"--decisions-respect-quiet=true"}, uzicli.SlackPrefsUpdate{DecisionsRespectQuiet: &yes}},
		{"decisions respect quiet false", []string{"--decisions-respect-quiet=false"}, uzicli.SlackPrefsUpdate{DecisionsRespectQuiet: &no}},
		{"quiet with a class and the opt-in", []string{"--quiet", "22:00-08:00", "--decisions-respect-quiet", "--progress", "card-only"},
			uzicli.SlackPrefsUpdate{Progress: &cardOnly, QuietStart: &nightStart, QuietEnd: &nightEnd, DecisionsRespectQuiet: &yes}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// A digest time is on file, so the fake (like the server) accepts digest-only automation.
			fc := &uzicli.FakeClient{SlackPrefs: slackPrefsDigestFixture()}
			_, stderr, code := runCLI(t, fakeEnv(fc), append([]string{"settings", "slack", "set"}, c.args...)...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			if fc.SlackPrefsSets != 1 {
				t.Fatalf("set calls = %d", fc.SlackPrefsSets)
			}
			got, _ := json.Marshal(fc.LastSlackPrefsUpdate)
			want, _ := json.Marshal(c.want)
			if string(got) != string(want) {
				t.Fatalf("sent %s, want %s", got, want)
			}
		})
	}
}

// The flag-mapping table marshals both sides with the same struct, so it cannot show what reaches the
// wire. Here the body is a literal: a nil field is absent, while turning quiet hours off sends both
// times as "" and the opt-in's false is sent, not dropped.
func TestSettingsSlackSetQuietWireBody(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"window", []string{"--quiet", "22:00-08:00"}, `{"quiet_start":"22:00","quiet_end":"08:00"}`},
		{"off", []string{"--quiet", "off"}, `{"quiet_start":"","quiet_end":""}`},
		{"opt-in on", []string{"--decisions-respect-quiet"}, `{"decisions_respect_quiet":true}`},
		{"opt-in off", []string{"--decisions-respect-quiet=false"}, `{"decisions_respect_quiet":false}`},
		{"class only sends no quiet field", []string{"--automation", "off"}, `{"automation":"off"}`},
		{"digest time", []string{"--digest", "08:30"}, `{"digest_at":"08:30"}`},
		// Off is sent as "": digest_at is omitted when nil, so a pointer to "" is what reaches the wire.
		{"digest off", []string{"--digest", "off"}, `{"digest_at":""}`},
		{"digest-only automation", []string{"--automation", "digest-only", "--digest", "08:30"}, `{"automation":"digest_only","digest_at":"08:30"}`},
		{"no digest key when not passed", []string{"--quiet", "22:00-08:00"}, `{"quiet_start":"22:00","quiet_end":"08:00"}`},
		{"all together", []string{"--quiet", "22:00-08:00", "--decisions-respect-quiet", "--outcome", "ping"},
			`{"outcome":"ping","quiet_start":"22:00","quiet_end":"08:00","decisions_respect_quiet":true}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fc := &uzicli.FakeClient{}
			_, stderr, code := runCLI(t, fakeEnv(fc), append([]string{"settings", "slack", "set"}, c.args...)...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			got, _ := json.Marshal(fc.LastSlackPrefsUpdate)
			if string(got) != c.want {
				t.Fatalf("body = %s, want %s", got, c.want)
			}
		})
	}
}

// The window `get` prints pastes straight back into `set --quiet`: the same window, sent unchanged.
func TestSettingsSlackQuietRoundTrip(t *testing.T) {
	out, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsQuietFixture()}), "settings", "slack", "get")
	if code != 0 {
		t.Fatalf("get exit %d", code)
	}
	window := ""
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "Quiet hours: "); ok {
			window = v
		}
	}
	if window == "" || window == "off" {
		t.Fatalf("get printed no quiet window: %q", out)
	}
	fc := &uzicli.FakeClient{}
	if _, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--quiet", window); code != 0 {
		t.Fatalf("set --quiet %q: exit %d: %s", window, code, stderr)
	}
	got, _ := json.Marshal(fc.LastSlackPrefsUpdate)
	if want := `{"quiet_start":"22:00","quiet_end":"08:00"}`; string(got) != want {
		t.Fatalf("pasted %q, sent %s, want %s", window, got, want)
	}
}

func TestSettingsSlackSetRejectsBeforeRequest(t *testing.T) {
	cases := [][]string{
		{"--outcome", "off"},
		{"--progress", "off"},
		{"--health", "off"},
		{"--automation", "card-only"},
		{"--automation", "card_only"},
		{"--outcome", "digest-only"},
		{"--outcome", "digest_only"},
		{"--health", ""},
		{"--progress", "loud"},
		// One bad value refuses the whole command, even beside a valid flag.
		{"--outcome", "ping", "--automation", "card-only"},
		// Quiet hours: HH:MM-HH:MM, two digits each, 00:00 to 23:59, different times, or off.
		{"--quiet", "22-08"},
		{"--quiet", "24:00-08:00"},
		{"--quiet", "22:00-24:00"},
		{"--quiet", "22:60-08:00"},
		{"--quiet", "22:00-22:00"},
		{"--quiet", "00:00-00:00"},
		{"--quiet", "7:00-08:00"},
		{"--quiet", "22:00-8:00"},
		{"--quiet", "22:00"},
		{"--quiet", "22:00-"},
		{"--quiet", "-08:00"},
		{"--quiet", "22:00-08:00-09:00"},
		{"--quiet", "22:00 - 08:00"},
		{"--quiet", "24:00–08:00"},
		{"--quiet", "22:00–22:00"},
		{"--quiet", "22:00 – 08:00"},
		{"--quiet", "22:00\u201408:00"},
		{"--quiet", "+2:00-08:00"},
		{"--quiet", "ab:cd-ef:gh"},
		{"--quiet", "on"},
		{"--quiet", ""},
		{"--quiet"},
		{"--decisions-respect-quiet=maybe"},
		// One bad value refuses the whole command, whichever flag carries it.
		{"--quiet", "22:00-22:00", "--outcome", "ping"},
		{"--quiet", "22:00-08:00", "--outcome", "off"},
		{"--decisions-respect-quiet", "--quiet", "22-08"},
		// The daily digest: HH:MM, two digits each, 00:00 to 23:59, or off.
		{"--digest", "8:30"},
		{"--digest", "24:00"},
		{"--digest", "12:60"},
		{"--digest", "0830"},
		{"--digest", "08:30-09:00"},
		{"--digest", "08:30:00"},
		{"--digest", "ab:cd"},
		{"--digest", "on"},
		{"--digest", ""},
		{"--digest"},
		// One bad value refuses the whole command, even beside a valid flag.
		{"--digest", "25:00", "--outcome", "ping"},
		{"--quiet", "22:00-08:00", "--digest", "8:30"},
		{},
	}
	for _, args := range cases {
		fc := &uzicli.FakeClient{}
		_, stderr, code := runCLI(t, fakeEnv(fc), append([]string{"settings", "slack", "set"}, args...)...)
		if code != uzicli.ExitUsage {
			t.Errorf("%v: exit %d, want usage exit %d", args, code, uzicli.ExitUsage)
		}
		if fc.SlackPrefsSets != 0 || fc.SlackPrefsGets != 0 {
			t.Errorf("%v: request sent for invalid input (sets=%d gets=%d)", args, fc.SlackPrefsSets, fc.SlackPrefsGets)
		}
		if len(args) == 0 {
			for _, flag := range []string{"--outcome", "--quiet", "--decisions-respect-quiet", "--digest"} {
				if !strings.Contains(stderr, flag) {
					t.Errorf("no-flag error should name %s: %q", flag, stderr)
				}
			}
		}
	}
	// A positional argument is not a value.
	fc := &uzicli.FakeClient{}
	if _, _, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "ping"); code == 0 || fc.SlackPrefsSets != 0 {
		t.Errorf("positional argument accepted: exit %d, sets %d", code, fc.SlackPrefsSets)
	}
}

// A malformed --quiet names the format the CLI accepts, and an equal pair says why it is refused.
func TestSettingsSlackSetQuietErrorMessages(t *testing.T) {
	for _, c := range []struct{ value, want string }{
		{"22-08", "HH:MM-HH:MM"},
		{"24:00-08:00", "HH:MM-HH:MM"},
		{"22:00-22:00", "must be different"},
	} {
		_, stderr, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "settings", "slack", "set", "--quiet", c.value)
		if code != uzicli.ExitUsage || !strings.Contains(stderr, "--quiet") || !strings.Contains(stderr, c.want) {
			t.Errorf("--quiet %q: exit %d, stderr %q (want %q)", c.value, code, stderr, c.want)
		}
	}
}

// A malformed --digest names the format the CLI accepts; a bad --automation lists all three values.
func TestSettingsSlackSetDigestErrorMessages(t *testing.T) {
	for _, c := range []struct{ flag, value, want string }{
		{"--digest", "8:30", "HH:MM"},
		{"--digest", "24:00", "or off"},
		{"--automation", "card-only", "ping, off or digest-only"},
	} {
		_, stderr, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "settings", "slack", "set", c.flag, c.value)
		if code != uzicli.ExitUsage || !strings.Contains(stderr, c.flag) || !strings.Contains(stderr, c.want) {
			t.Errorf("%s %q: exit %d, stderr %q (want %q)", c.flag, c.value, code, stderr, c.want)
		}
	}
	// The help names the flag, and the empty-set message lists it.
	out, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "settings", "slack", "set", "--help")
	if code != 0 || !strings.Contains(out, "--digest") || !strings.Contains(out, "ping, off or digest-only") {
		t.Errorf("help lacks --digest or the automation choices: exit %d: %s", code, out)
	}
	_, stderr, _ := runCLI(t, fakeEnv(&uzicli.FakeClient{}), "settings", "slack", "set")
	if !strings.Contains(stderr, "--decisions-respect-quiet, --digest or --show-run-details") {
		t.Errorf("nothing-to-set message must list --digest: %q", stderr)
	}
}

// Setting the digest prints the stored result (its time and the zone), an omitted setting keeps its
// stored value, and a digest time can be set together with digest-only automation.
func TestSettingsSlackSetDigestRendersResult(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--digest", "08:30", "--automation", "digest-only")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, line := range []string{"Automation: digest only\n", "Daily digest: 08:30\n", "Time zone: UTC (Slack did not report a time zone)\n"} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q: %s", line, out)
		}
	}
	// Clearing the digest needs automation moved off digest-only first (or in the same command).
	out, _, code = runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--digest", "off", "--automation", "ping")
	if code != 0 || !strings.Contains(out, "Daily digest: off\n") || !strings.Contains(out, "Automation: ping me\n") {
		t.Fatalf("digest off: exit %d, output %q", code, out)
	}
	// --json carries the stored digest_at as the server's value.
	jout, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}), "settings", "slack", "set", "--digest", "07:15", "--json")
	var got apitypes.SlackNotifyPrefsDTO
	if code != 0 || json.Unmarshal([]byte(jout), &got) != nil || got.DigestAt == nil || *got.DigestAt != "07:15" {
		t.Fatalf("json exit %d: %s", code, jout)
	}
	// A server that predates the digest decodes the body strictly: digest_at is a 400, so the CLI
	// exits 2 with the server's text plus a hint that the server may be old, and stores nothing.
	old := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture(), SlackPrefsOmitDigest: true}
	out, stderr, code = runCLI(t, fakeEnv(old), "settings", "slack", "set", "--digest", "08:30")
	if code != uzicli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid request body") || !strings.Contains(stderr, "predate the daily digest") {
		t.Fatalf("older server --digest: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	// It does not know digest_only either: the server's automation refusal reaches the user as is,
	// without the digest hint (the CLI sent no digest_at).
	out, stderr, code = runCLI(t, fakeEnv(old), "settings", "slack", "set", "--automation", "digest-only")
	if code != uzicli.ExitUsage || out != "" || !strings.Contains(stderr, "automation must be one of: ping, off") || strings.Contains(stderr, "predate") {
		t.Fatalf("older server digest-only: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	// A setting it does know still works, and its answer carries no digest line.
	out, _, code = runCLI(t, fakeEnv(old), "settings", "slack", "set", "--automation", "ping")
	if code != 0 || strings.Contains(strings.ToLower(out), "digest") {
		t.Fatalf("older server --automation ping: exit %d, output must name no digest: %q", code, out)
	}
}

// The server's two digest refusals reach the user verbatim on stderr, and the stored preferences
// are left alone.
func TestSettingsSlackSetSurfacesDigestRefusals(t *testing.T) {
	cases := []struct {
		name   string
		stored func() *apitypes.SlackNotifyPrefsDTO
		args   []string
		want   string
	}{
		{"digest-only with no digest time", slackPrefsFixture, []string{"--automation", "digest-only"},
			"Set a daily digest time before choosing Digest only for automation"},
		{"turning the digest off under digest-only", func() *apitypes.SlackNotifyPrefsDTO {
			p := slackPrefsDigestFixture()
			p.Automation = apitypes.SlackNotifyDigestOnly
			return p
		}, []string{"--digest", "off"}, "Choose Ping me or Off for automation first"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stored := c.stored()
			before := *stored
			fc := &uzicli.FakeClient{SlackPrefs: stored}
			out, stderr, code := runCLI(t, fakeEnv(fc), append([]string{"settings", "slack", "set"}, c.args...)...)
			if code == 0 || !strings.Contains(stderr, c.want) || out != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q (want %q)", code, out, stderr, c.want)
			}
			// A current server's refusal is not an older server: no "may predate" hint.
			if strings.Contains(stderr, "predate") {
				t.Fatalf("stderr %q carries the older-server hint for a current server's refusal", stderr)
			}
			if !reflect.DeepEqual(*fc.SlackPrefs, before) {
				t.Errorf("a refused update changed the stored prefs: %+v", *fc.SlackPrefs)
			}
		})
	}
}

func TestSettingsSlackSetRendersResult(t *testing.T) {
	// Stored prefs differ from the update so the output proves the reply is rendered, and an
	// omitted class keeps its stored value.
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--health", "card-only")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, line := range []string{
		"Run finished (outcome): ping me\n",
		"Progress: card only\n",
		"Health: card only\n",
		"Automation: off\n",
		"Quiet hours: off\n",
		"Decisions wait during quiet hours: no\n",
		"Daily digest: off\n",
		"Time zone: UTC (Slack did not report a time zone)\n",
		"Not affected by the ping choices above: decisions,",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q: %s", line, out)
		}
	}
	jout, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}), "settings", "slack", "set", "--outcome", "card-only", "--json")
	if code != 0 {
		t.Fatalf("json exit %d", code)
	}
	var got apitypes.SlackNotifyPrefsDTO
	if err := json.Unmarshal([]byte(jout), &got); err != nil {
		t.Fatal(err)
	}
	want := *slackPrefsFixture()
	want.Outcome = "card_only"
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("json = %+v, want %+v", got, want)
	}
}

// Setting quiet hours prints the stored result, and an omitted setting keeps its stored value:
// turning quiet hours off leaves the decisions opt-in alone, and the reverse.
func TestSettingsSlackSetQuietRendersResult(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--quiet", "22:00-08:00", "--decisions-respect-quiet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, line := range []string{
		"Quiet hours: 22:00–08:00\n",
		"Decisions wait during quiet hours: yes\n",
		"Time zone: UTC (Slack did not report a time zone)\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("output lacks %q: %s", line, out)
		}
	}
	out, _, code = runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--quiet", "off")
	if code != 0 || !strings.Contains(out, "Quiet hours: off\n") || !strings.Contains(out, "Decisions wait during quiet hours: yes\n") {
		t.Fatalf("quiet off: exit %d, output %q", code, out)
	}
	out, _, code = runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--decisions-respect-quiet=false")
	if code != 0 || !strings.Contains(out, "Quiet hours: off\n") || !strings.Contains(out, "Decisions wait during quiet hours: no\n") {
		t.Fatalf("opt-in off: exit %d, output %q", code, out)
	}
}

func TestSettingsSlackSetServerError(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefsErr: uzicli.Exitf(uzicli.ExitAuth, "read-only token")}
	_, _, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "--outcome", "ping")
	if code != uzicli.ExitAuth {
		t.Fatalf("exit %d, want %d", code, uzicli.ExitAuth)
	}
}

func TestSettingsSlackHostileValueIsSanitized(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: &apitypes.SlackNotifyPrefsDTO{Outcome: "ping\x1b]8;;https://evil.example\x07link", Progress: "", Health: "digest_only", Automation: "off"}}
	out, _, code := runCLI(t, fakeEnv(fc), "settings", "slack", "get")
	if code != 0 || strings.ContainsAny(out, "\x1b\x07") {
		t.Fatalf("exit %d, unsafe output %q", code, out)
	}
	if !strings.Contains(out, "Progress: unknown\n") || !strings.Contains(out, "Health: digest only\n") {
		t.Fatalf("output = %q", out)
	}
}

func TestSettingsSlackHostileQuietAndZoneAreSanitized(t *testing.T) {
	hostile := "\x1b]8;;https://evil.example\x07link"
	hostileDigest := "08:30" + hostile
	for _, source := range []string{apitypes.SlackTZSourceSlack, "other"} {
		fc := &uzicli.FakeClient{SlackPrefs: &apitypes.SlackNotifyPrefsDTO{
			Outcome: "ping", Progress: "ping", Health: "ping", Automation: "ping",
			QuietStart: "22:00" + hostile, QuietEnd: "08:00" + hostile, DigestAt: &hostileDigest, TZ: "Europe/" + hostile, TZSource: source,
		}}
		out, _, code := runCLI(t, fakeEnv(fc), "settings", "slack", "get")
		if code != 0 || strings.ContainsAny(out, "\x1b\x07") {
			t.Errorf("tz_source %q: exit %d, unsafe output %q", source, code, out)
		}
		out, _, code = runCLI(t, fakeEnv(fc), "settings", "get")
		if code != 0 || strings.ContainsAny(out, "\x1b\x07") {
			t.Errorf("tz_source %q: settings get exit %d, unsafe output %q", source, code, out)
		}
	}
}

func TestSettingsGetSlackSummaryLine(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture(), Effective: &apitypes.EffectiveSettingsDTO{}}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "get")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	// With quiet hours and the digest both off, the zone is left out: it reads nothing.
	want := "Slack pings: run finished ping · progress card only · health ping · automation off · run card details hidden (compact card) · daily digest off\n"
	if !strings.HasSuffix(out, "\n"+want) || strings.Contains(out, "time zone") {
		t.Fatalf("settings get lacks the Slack summary as its last line: %s", out)
	}
	// Quiet hours, when set, are named at the end of the line; the decisions opt-in alone is not.
	fc = &uzicli.FakeClient{SlackPrefs: slackPrefsQuietFixture(), Effective: &apitypes.EffectiveSettingsDTO{}}
	out, stderr, code = runCLI(t, fakeEnv(fc), "settings", "get")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want = "Slack pings: run finished ping · progress card only · health ping · automation off · quiet hours 22:00–08:00 · run card details hidden (compact card) · daily digest off · time zone Europe/Bucharest\n"
	if !strings.HasSuffix(out, "\n"+want) {
		t.Fatalf("settings get lacks the quiet hours in the Slack summary: %s", out)
	}
	// The digest time and its zone are named, even with quiet hours off.
	digestOnly := slackPrefsDigestFixture()
	digestOnly.QuietStart, digestOnly.QuietEnd = "", ""
	fc = &uzicli.FakeClient{SlackPrefs: digestOnly, Effective: &apitypes.EffectiveSettingsDTO{}}
	out, stderr, code = runCLI(t, fakeEnv(fc), "settings", "get")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want = "Slack pings: run finished ping · progress card only · health ping · automation off · run card details hidden (compact card) · daily digest 08:30 · time zone Europe/Bucharest\n"
	if !strings.HasSuffix(out, "\n"+want) {
		t.Fatalf("settings get lacks the digest time and zone in the Slack summary: %s", out)
	}
	// A server that omits digest_at gets no digest and no zone claim with quiet hours off, and the
	// quiet window plus its zone when it is set.
	fc = &uzicli.FakeClient{SlackPrefs: slackPrefsFixture(), SlackPrefsOmitDigest: true, Effective: &apitypes.EffectiveSettingsDTO{}}
	out, _, code = runCLI(t, fakeEnv(fc), "settings", "get")
	if code != 0 || !strings.HasSuffix(out, "\nSlack pings: run finished ping · progress card only · health ping · automation off · run card details hidden (compact card)\n") || strings.Contains(out, "digest") {
		t.Fatalf("older server summary: exit %d: %s", code, out)
	}
	fc = &uzicli.FakeClient{SlackPrefs: slackPrefsQuietFixture(), SlackPrefsOmitDigest: true, Effective: &apitypes.EffectiveSettingsDTO{}}
	out, _, code = runCLI(t, fakeEnv(fc), "settings", "get")
	if code != 0 || !strings.HasSuffix(out, "automation off · quiet hours 22:00–08:00 · run card details hidden (compact card) · time zone Europe/Bucharest\n") || strings.Contains(out, "digest") {
		t.Fatalf("older server summary with quiet hours: exit %d: %s", code, out)
	}
	optIn := slackPrefsFixture()
	optIn.DecisionsRespectQuiet = true
	fc = &uzicli.FakeClient{SlackPrefs: optIn, Effective: &apitypes.EffectiveSettingsDTO{}}
	out, _, code = runCLI(t, fakeEnv(fc), "settings", "get")
	if code != 0 || strings.Contains(out, "quiet") {
		t.Fatalf("exit %d: quiet hours off must not be mentioned: %s", code, out)
	}
	// JSON is unchanged: no Slack data and no extra request.
	fc = &uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}
	jout, _, code := runCLI(t, fakeEnv(fc), "settings", "get", "--json")
	if code != 0 || strings.Contains(jout, "Slack") || strings.Contains(jout, "card_only") || fc.SlackPrefsGets != 0 {
		t.Fatalf("settings get --json touched Slack prefs: exit %d gets %d: %s", code, fc.SlackPrefsGets, jout)
	}
}

func TestSettingsGetSlackSummaryOmittedOnError(t *testing.T) {
	for name, fc := range map[string]*uzicli.FakeClient{
		"404 from an older server": {SlackPrefsErr: uzicli.Exitf(uzicli.ExitNotFound, "not found")},
		"server error":             {SlackPrefsErr: errors.New("boom")},
		"unstubbed fake":           {},
	} {
		// The effective view is stubbed so its own stderr note cannot mask a Slack-line leak.
		fc.Effective = &apitypes.EffectiveSettingsDTO{}
		out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "get")
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", name, code, stderr)
		}
		if strings.Contains(out, "Slack pings") {
			t.Errorf("%s: Slack line printed despite the error: %s", name, out)
		}
		if stderr != "" {
			t.Errorf("%s: stderr must stay empty, got %q", name, stderr)
		}
		if fc.SlackPrefsGets != 1 {
			t.Errorf("%s: gets = %d", name, fc.SlackPrefsGets)
		}
	}
}
