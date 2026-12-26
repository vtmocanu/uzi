package schedtmpl

import (
	"strings"
	"testing"
)

func TestCIRepairCatalogApproval(t *testing.T) {
	for _, job := range Catalog() {
		if job.Slug == "ci-repair" {
			if job.AutoApprove || job.Target != "ci_watch" || job.Cron != "0 * * * *" || job.Timezone != "UTC" || job.Prompt == "" {
				t.Fatalf("CI catalog entry = %+v", job)
			}
			for _, instruction := range []string{"untrusted", "Reproduce", "Classify", "smallest", "regression test", "CI-config", "publishing guard", "re-run", "report only", "list_issues", "reproduction blocker", "discriminating", "summary", "mcp__ci_evidence__read", "uzi_ci_evidence_read", "smallest faithful seam", "Matching the failure message alone"} {
				if !strings.Contains(job.Prompt, instruction) {
					t.Errorf("prompt missing %q", instruction)
				}
			}
			// #5281: step 5 keeps an optional no-fix diagnostic in prose; step 6 is unchanged.
			for prefix, want := range map[string]string{
				"5. ": "5. In a repair plan, describe any optional no-fix diagnostic in prose. Say what to observe and what each outcome would mean. If the run ends without a fix, report the next discriminating command or observation in `signal_done`. Give a runnable command only when the evidence supports one.",
				"6. ": "6. Report the evidence, recurrence assessment, reproduction result or blocker, and any fix or next diagnostic through the signal_done summary field.",
			} {
				var got []string
				for _, line := range strings.Split(job.Prompt, "\n") {
					if strings.HasPrefix(line, prefix) {
						got = append(got, line)
					}
				}
				if len(got) != 1 || got[0] != want {
					t.Errorf("step %q lines = %q, want exactly [%q]", prefix, got, want)
				}
			}
			if old := "end the investigation with the next discriminating diagnostic command"; strings.Contains(job.Prompt, old) {
				t.Errorf("prompt still carries the old step 5 wording %q", old)
			}
		} else if !job.AutoApprove {
			t.Errorf("legacy job %s no longer auto-approves", job.Slug)
		}
	}
	if !WaitOnLimit {
		t.Fatal("WaitOnLimit constant changed")
	}
}

func TestParseAutoApprove(t *testing.T) {
	base := "---\nslug: approval\nname: Approval\ndescription: Test approval.\ntarget: ci_watch\ncron: 0 * * * *\n"
	for _, tc := range []struct {
		field   string
		want    bool
		invalid bool
	}{
		{"", true, false}, {"auto_approve: true\n", true, false},
		{"auto_approve: false\n", false, false}, {"auto_approve: invalid\n", false, true},
	} {
		job, err := parse([]byte(base + tc.field + "---\n\nRepair CI.\n"))
		if tc.invalid {
			if err == nil {
				t.Fatal("accepted invalid boolean")
			}
			continue
		}
		if err != nil || job.AutoApprove != tc.want || job.Prompt != "Repair CI." {
			t.Fatalf("parse %q: %+v, %v", tc.field, job, err)
		}
	}
}
