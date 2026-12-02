package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

func slackPrefsFixture() *apitypes.SlackNotifyPrefsDTO {
	return &apitypes.SlackNotifyPrefsDTO{Outcome: "ping", Progress: "card_only", Health: "ping", Automation: "off"}
}

func TestSettingsSlackGetText(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "get")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want := "Run finished (outcome): ping me\n" +
		"Progress: card only\n" +
		"Health: ping me\n" +
		"Automation: off\n" +
		"Always posted: decisions, holds that need you, scope-capped completions, credential switches, account notices\n"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
	if fc.SlackPrefsGets != 1 || fc.SlackPrefsSets != 0 {
		t.Fatalf("gets=%d sets=%d", fc.SlackPrefsGets, fc.SlackPrefsSets)
	}
}

func TestSettingsSlackGetJSON(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture()}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "slack", "get", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var got apitypes.SlackNotifyPrefsDTO
	if err := json.Unmarshal([]byte(out), &got); err != nil || got != *slackPrefsFixture() {
		t.Fatalf("json = %q (%v)", out, err)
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
	cases := []struct {
		name string
		args []string
		want uzicli.SlackPrefsUpdate
	}{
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
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fc := &uzicli.FakeClient{}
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

func TestSettingsSlackSetRejectsBeforeRequest(t *testing.T) {
	cases := [][]string{
		{"--outcome", "off"},
		{"--progress", "off"},
		{"--health", "off"},
		{"--automation", "card-only"},
		{"--automation", "card_only"},
		{"--outcome", "digest-only"},
		{"--outcome", "digest_only"},
		{"--automation", "digest-only"},
		{"--health", ""},
		{"--progress", "loud"},
		// One bad value refuses the whole command, even beside a valid flag.
		{"--outcome", "ping", "--automation", "card-only"},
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
		if len(args) == 0 && !strings.Contains(stderr, "--outcome") {
			t.Errorf("no-flag error should name the flags: %q", stderr)
		}
	}
	// A positional argument is not a value.
	fc := &uzicli.FakeClient{}
	if _, _, code := runCLI(t, fakeEnv(fc), "settings", "slack", "set", "ping"); code == 0 || fc.SlackPrefsSets != 0 {
		t.Errorf("positional argument accepted: exit %d, sets %d", code, fc.SlackPrefsSets)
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
		"Always posted: decisions,",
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
	want := apitypes.SlackNotifyPrefsDTO{Outcome: "card_only", Progress: "card_only", Health: "ping", Automation: "off"}
	if got != want {
		t.Fatalf("json = %+v, want %+v", got, want)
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

func TestSettingsGetSlackSummaryLine(t *testing.T) {
	fc := &uzicli.FakeClient{SlackPrefs: slackPrefsFixture(), Effective: &apitypes.EffectiveSettingsDTO{}}
	out, stderr, code := runCLI(t, fakeEnv(fc), "settings", "get")
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want := "Slack pings: run finished ping · progress card only · health ping · automation off\n"
	if !strings.HasSuffix(out, "\n"+want) {
		t.Fatalf("settings get lacks the Slack summary as its last line: %s", out)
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
