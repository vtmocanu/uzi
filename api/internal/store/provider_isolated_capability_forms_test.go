package store_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// PRD #4322 M3: a profile-bound PROVIDER job (a site-list job under a selected provider source) needs
// claude_provider_isolated_v1 on top of isolated_job_v1, at every isolated_job_v1 site: the term
//
//	AND (<run>.model_provider_key_mode IS NULL OR <run>.egress_profile_id IS NULL OR 'claude_provider_isolated_v1' = ANY(<caps>))
//
// follows each 'isolated_job_v1' clause inside the same job arm. The forms are read from the generated SQL
// constants (what the database receives), so a regenerated or hand-edited query that drops, reshapes,
// moves or mis-aliases one is named individually, by query and by occurrence. No database is needed.
//
// Three of the seven occurrences are inert by design (the unplaceable job arm and both saturation arms:
// both queries filter on a top-level r.egress_profile_id IS NULL), kept so every isolated_job_v1 site carries
// the same pair; the isolated-demand query (ListIsolatedQueuedRunsForEphemeral) is capability-blind and
// carries none.
func TestProviderIsolatedCapabilityClauseFormsPinned(t *testing.T) {
	read := func(file string) string {
		b, err := os.ReadFile(file) //nolint:gosec // G304: a fixed generated-file name in this package directory, read-only.
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	constant := func(src, name string) string {
		start := strings.Index(src, "const "+name+" = `-- name: ")
		if start < 0 {
			t.Fatalf("generated constant %s not found", name)
		}
		body := src[start:]
		end := strings.Index(body[len("const "):], "\n`")
		if end < 0 {
			t.Fatalf("generated constant %s is unterminated", name)
		}
		return body[:end+len("const ")]
	}
	runtime, jobs := read("runtime.sql.go"), read("jobs.sql.go")

	// term is the clause form of one occurrence: the run alias appears twice, the capability source once.
	term := func(run, caps string) string {
		return `AND \(` + run + `\.model_provider_key_mode IS NULL OR ` + run + `\.egress_profile_id IS NULL OR 'claude_provider_isolated_v1' = ANY\(` + caps + `\)\)`
	}
	type occurrence struct{ run, caps string }
	// boundCaps is the capability source of ClaimRun's primary clause: a bind parameter, whose number the
	// generated SQL fixes. The number is read from that occurrence's own isolated_job_v1 clause and the same
	// literal is then required in its provider term, so a term mis-sourced to another array parameter is named.
	const boundCaps = `\$\d+::text\[\]`
	boundParam := regexp.MustCompile(`^'isolated_job_v1' = ANY\((\$\d+)::text\[\]\)`)
	// Textual order within each constant: the primary ClaimRun clause precedes its fleet-spread peer mirror,
	// and the two saturation arms follow each other.
	sites := []struct {
		src, query  string
		occurrences []occurrence
	}{
		{jobs, "lockUnservableEphemeralJobWorkers", []occurrence{{"r", `w\.protocol_capabilities`}}},
		{runtime, "claimRun", []occurrence{{"r", boundCaps}, {"r", `p\.protocol_capabilities`}}},
		{runtime, "countOnlineWorkersClaimableForRun", []occurrence{{"run", `w\.protocol_capabilities`}}},
		{runtime, "listUnplaceableQueuedRunsForEphemeral", []occurrence{{"r", `wj\.protocol_capabilities`}}},
		{runtime, "listSaturationQueuedRunsForEphemeral", []occurrence{{"r", `w\.protocol_capabilities`}, {"r", `w\.protocol_capabilities`}}},
	}
	const isolatedJob = "'isolated_job_v1' = ANY("
	total := 0
	for _, site := range sites {
		sql := constant(site.src, site.query)
		var starts []int
		for from := 0; ; {
			i := strings.Index(sql[from:], isolatedJob)
			if i < 0 {
				break
			}
			starts = append(starts, from+i)
			from += i + len(isolatedJob)
		}
		if len(starts) != len(site.occurrences) {
			t.Errorf("%s carries %d isolated_job_v1 clauses, want %d: every one needs its provider pair pinned here", site.query, len(starts), len(site.occurrences))
			continue
		}
		for i, start := range starts {
			o := site.occurrences[i]
			if o.caps == boundCaps {
				m := boundParam.FindStringSubmatch(sql[start:])
				if m == nil {
					t.Errorf("%s occurrence %d: the isolated_job_v1 clause is not on a bind parameter array", site.query, i+1)
					continue
				}
				o.caps = regexp.QuoteMeta(m[1]) + `::text\[\]`
			}
			// Anchored to its own clause: the isolated_job_v1 clause on this capability source, then (past
			// the comment lines of the arm) this occurrence's term on the same run alias and source.
			anchored := regexp.MustCompile(`^'isolated_job_v1' = ANY\(` + o.caps + `\)\)\s*(?:--[^\n]*\n\s*)*` + term(o.run, o.caps))
			if !anchored.MatchString(sql[start:]) {
				t.Errorf("%s occurrence %d: the isolated_job_v1 clause on %s is not followed by %s", site.query, i+1, o.caps, term(o.run, o.caps))
			}
			total++
		}
		// The same query carries no further copy of the term: it is counted by form, comments aside.
		anyTerm := regexp.MustCompile(`model_provider_key_mode IS NULL OR \w+\.egress_profile_id IS NULL OR 'claude_provider_isolated_v1' = ANY\(`)
		if got := len(anyTerm.FindAllString(sql, -1)); got != len(site.occurrences) {
			t.Errorf("%s carries the isolated provider term %d times, want %d", site.query, got, len(site.occurrences))
		}
	}
	if total != 7 {
		t.Fatalf("pinned %d isolated_job_v1 occurrences, want 7 (one jobs, six runtime)", total)
	}

	// Exactly 2 in ClaimRun (primary and peer) and 2 in the saturation query, as their own assertions.
	anyTerm := regexp.MustCompile(`model_provider_key_mode IS NULL OR \w+\.egress_profile_id IS NULL OR 'claude_provider_isolated_v1' = ANY\(`)
	if got := len(anyTerm.FindAllString(constant(runtime, "claimRun"), -1)); got != 2 {
		t.Errorf("ClaimRun carries the isolated provider term %d times, want exactly 2 (primary and peer)", got)
	}
	if got := len(anyTerm.FindAllString(constant(runtime, "listSaturationQueuedRunsForEphemeral"), -1)); got != 2 {
		t.Errorf("ListSaturationQueuedRunsForEphemeral carries the isolated provider term %d times, want exactly 2", got)
	}

	// Occurrence 1 (LockUnservableEphemeralJobWorkers): INSIDE its NOT ( ... ) group. The sweep reaps a
	// worker for which the capability conjunction is FALSE, so the term must share the group with the other
	// capability terms: the NOT group's own closing parentheses (and the heartbeat group's) follow it
	// directly, ahead of the never-registered branch.
	unservable := constant(jobs, "lockUnservableEphemeralJobWorkers")
	inside := regexp.MustCompile(`'isolated_job_v1' = ANY\(w\.protocol_capabilities\)\)\s*(?:--[^\n]*\n\s*)*` +
		term("r", `w\.protocol_capabilities`) + `\)\)\s+OR \(w\.last_heartbeat_at IS NULL`)
	if !inside.MatchString(unservable) {
		t.Errorf("LockUnservableEphemeralJobWorkers: the isolated provider term does not sit inside the NOT group, directly before the never-registered branch")
	}

	// Occurrence 1 by its fixed anchors too: the heartbeat branch it must precede exists once.
	if got := strings.Count(unservable, "OR (w.last_heartbeat_at IS NULL"); got != 1 {
		t.Errorf("LockUnservableEphemeralJobWorkers carries %d never-registered branches, want 1", got)
	}

	// The isolated-demand query is capability-blind by design and carries no copy, in any generated file.
	if strings.Contains(constant(runtime, "listIsolatedQueuedRunsForEphemeral"), "claude_provider_isolated_v1") {
		t.Error("ListIsolatedQueuedRunsForEphemeral must not carry the isolated provider capability: demand is capability-blind")
	}
	files, err := filepath.Glob("*.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	all := 0
	for _, f := range files {
		all += len(anyTerm.FindAllString(read(f), -1))
	}
	if all != 7 {
		t.Errorf("the generated store code carries the isolated provider term %d times, want exactly the 7 pinned above", all)
	}
}
