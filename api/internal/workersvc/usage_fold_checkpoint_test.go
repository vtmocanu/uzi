package workersvc

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func checkpointFrame(seq int32, in, out int64) IncomingMessage {
	p, _ := json.Marshal(map[string]any{
		"event":   "codex_usage_checkpoint",
		"subtype": "cross_check",
		"modelUsage": map[string]any{
			"gpt-x": map[string]any{"inputTokens": in, "outputTokens": out, "costStatus": "subscription"},
		},
	})
	return IncomingMessage{Seq: seq, Kind: "status", Agent: "cross-checker", Payload: p}
}

func checkpointRun(w store.Worker, kind, harness string) store.Run {
	return store.Run{ID: uuid.New(), WorkerID: pgconv.UUID(w.ID), Kind: kind, Harness: harness, ClaimGeneration: 1, SessionID: pgconv.TextOrNull("sess")}
}

func TestCheckpointFoldEligibilityGate(t *testing.T) {
	cases := []struct {
		name    string
		kind    string
		harness string
		frame   func() IncomingMessage
		want    int
	}{
		{"codex cross_check folds", runkind.CrossCheck, harnessCodex, func() IncomingMessage { return checkpointFrame(2, 10, 3) }, 1},
		{"codex issue does not", runkind.Issue, harnessCodex, func() IncomingMessage { return checkpointFrame(2, 10, 3) }, 0},
		{"claude cross_check does not", runkind.CrossCheck, harnessClaude, func() IncomingMessage { return checkpointFrame(2, 10, 3) }, 0},
		{"error-kind frame does not", runkind.CrossCheck, harnessCodex, func() IncomingMessage {
			m := checkpointFrame(2, 10, 3)
			m.Kind = "error"
			return m
		}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := worker()
			fs := &fakeStore{runOwned: checkpointRun(w, c.kind, c.harness)}
			svc := New(fs, newBox(t), testParams())
			if err := svc.AppendMessages(context.Background(), w, fs.runOwned.ID, []IncomingMessage{c.frame()}); err != nil {
				t.Fatal(err)
			}
			if len(fs.upsertedUsage) != c.want {
				t.Fatalf("upserts = %d, want %d", len(fs.upsertedUsage), c.want)
			}
			if c.want == 1 {
				u := fs.upsertedUsage[0]
				if u.Model != "gpt-x" || u.InputTokens != 10 || u.OutputTokens != 3 || u.Harness != harnessCodex {
					t.Fatalf("upsert = %+v", u)
				}
			}
		})
	}
}

// The persisted-only fold input is copied before the batch stamps its fenced generation, so the
// upsert must carry the claim generation the append was fenced under.
func TestCheckpointFoldUpsertCarriesClaimGeneration(t *testing.T) {
	w := worker()
	fs := &fakeStore{runOwned: checkpointRun(w, runkind.CrossCheck, harnessCodex)}
	svc := New(fs, newBox(t), testParams())
	gen := fs.runOwned.ClaimGeneration
	if err := svc.AppendMessagesForClaim(context.Background(), w, fs.runOwned.ID, []IncomingMessage{checkpointFrame(2, 10, 3)}, &gen); err != nil {
		t.Fatal(err)
	}
	if len(fs.upsertedUsage) != 1 {
		t.Fatalf("upserts = %d, want 1", len(fs.upsertedUsage))
	}
	got := fs.upsertedUsage[0].ClaimGeneration
	if !got.Valid || got.Int64 != gen {
		t.Fatalf("upsert ClaimGeneration = %+v, want %d", got, gen)
	}
}

func TestCheckpointFoldEmptyModelUsageFoldsNothing(t *testing.T) {
	w := worker()
	fs := &fakeStore{runOwned: checkpointRun(w, runkind.CrossCheck, harnessCodex)}
	svc := New(fs, newBox(t), testParams())
	frame := IncomingMessage{Seq: 2, Kind: "status", Payload: json.RawMessage(`{"event":"codex_usage_checkpoint","modelUsage":{}}`)}
	if err := svc.AppendMessages(context.Background(), w, fs.runOwned.ID, []IncomingMessage{frame}); err != nil {
		t.Fatal(err)
	}
	if len(fs.upsertedUsage) != 0 {
		t.Fatalf("upserts = %d, want 0", len(fs.upsertedUsage))
	}
}

// An eligible run folds only the frames this call persisted: a resend of a stored seq with
// different content is ignored. A non-eligible run keeps folding every delivered frame.
func TestCheckpointFoldInputIsPersistedOnlyForEligibleRuns(t *testing.T) {
	resultFrame := func(seq int32, in int64) IncomingMessage {
		return IncomingMessage{Seq: seq, Kind: "status", Payload: json.RawMessage(
			fmt.Sprintf(`{"event":"result","modelUsage":{"gpt-x":{"inputTokens":%d,"outputTokens":1}}}`, in)),
		}
	}
	cases := []struct {
		name       string
		kind       string
		wantTokens []int64
	}{
		{"eligible folds inserted only", runkind.CrossCheck, []int64{10}},
		{"ineligible folds every delivered frame", runkind.Issue, []int64{10, 99}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := worker()
			fs := &fakeStore{runOwned: checkpointRun(w, c.kind, harnessCodex)}
			svc := New(fs, newBox(t), testParams())
			if err := svc.AppendMessages(context.Background(), w, fs.runOwned.ID, []IncomingMessage{resultFrame(5, 10)}); err != nil {
				t.Fatal(err)
			}
			// Conflicting resend of the same seq.
			if err := svc.AppendMessages(context.Background(), w, fs.runOwned.ID, []IncomingMessage{resultFrame(5, 99)}); err != nil {
				t.Fatal(err)
			}
			var got []int64
			for _, u := range fs.upsertedUsage {
				got = append(got, u.InputTokens)
			}
			if len(got) != len(c.wantTokens) {
				t.Fatalf("upsert tokens = %v, want %v", got, c.wantTokens)
			}
			for i := range got {
				if got[i] != c.wantTokens[i] {
					t.Fatalf("upsert tokens = %v, want %v", got, c.wantTokens)
				}
			}
		})
	}
}

func TestOnlyUsageSideChannelCheckpointClassification(t *testing.T) {
	cp := checkpointFrame(2, 1, 1)
	text := IncomingMessage{Seq: 3, Kind: "text", Payload: json.RawMessage(`{"text":"hi"}`)}
	note := IncomingMessage{Seq: 4, Kind: KindProgressNote, Payload: json.RawMessage(`{"text":"x"}`)}
	plainStatus := IncomingMessage{Seq: 5, Kind: "status", Payload: json.RawMessage(`{"event":"init"}`)}
	errCp := cp
	errCp.Kind = "error"
	eligible := store.Run{Kind: runkind.CrossCheck, Harness: harnessCodex}
	cases := []struct {
		name string
		run  store.Run
		msgs []IncomingMessage
		want bool
	}{
		{"eligible checkpoint only", eligible, []IncomingMessage{cp}, true},
		{"eligible checkpoint and note", eligible, []IncomingMessage{cp, note}, true},
		{"eligible checkpoint and text", eligible, []IncomingMessage{cp, text}, false},
		{"eligible checkpoint and other status", eligible, []IncomingMessage{cp, plainStatus}, false},
		{"eligible error-kind checkpoint", eligible, []IncomingMessage{errCp}, false},
		{"codex issue", store.Run{Kind: runkind.Issue, Harness: harnessCodex}, []IncomingMessage{cp}, false},
		{"codex ci_fix", store.Run{Kind: runkind.CIFix, Harness: harnessCodex}, []IncomingMessage{cp}, false},
		{"claude cross_check", store.Run{Kind: runkind.CrossCheck, Harness: harnessClaude}, []IncomingMessage{cp}, false},
		{"ineligible note only unchanged", store.Run{Kind: runkind.Issue, Harness: harnessClaude}, []IncomingMessage{note}, true},
		{"empty", eligible, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := onlyUsageSideChannel(c.run, c.msgs); got != c.want {
				t.Fatalf("onlyUsageSideChannel = %v, want %v", got, c.want)
			}
		})
	}
}

func TestCheckpointOnlyBatchIsQuietActivityThroughAppend(t *testing.T) {
	w := worker()
	spy := &quietSpy{fakeStore: &fakeStore{runOwned: checkpointRun(w, runkind.CrossCheck, harnessCodex)}}
	svc := New(spy, newBox(t), testParams())
	if err := svc.AppendMessages(context.Background(), w, spy.runOwned.ID, []IncomingMessage{checkpointFrame(2, 1, 1)}); err != nil {
		t.Fatal(err)
	}
	if len(spy.quiet) != 1 || !spy.quiet[0] {
		t.Fatalf("QuietActivity calls = %v, want [true]", spy.quiet)
	}
}
