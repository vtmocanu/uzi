package workersvc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// checker_lane_test.go is PRD #4574 M2's lane decision (checkerLaneDecision), the no-transaction arms
// and the consent toggle over in-memory stores. The LiveDB twins (the create transaction, the lock
// order and the races) are in checker_lane_livedb_test.go.

func laneRow(claude, codex bool) store.GetUserProviderLaneSourcesRow {
	var r store.GetUserProviderLaneSourcesRow
	if claude {
		r.ClaudeProviderID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	}
	if codex {
		r.CodexProviderID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	}
	return r
}

// TestCheckerLaneDecisionTable is the full decision table (PRD #4574 M2 and PRD #4322 M2 lines on the Codex
// and Claude checker): every combination of the checker engine and the two selected sources. The lead's
// provider-boundness is not an input, so it has no key. The expected values are written out, never derived
// from the predicate.
func TestCheckerLaneDecisionTable(t *testing.T) {
	const (
		R = checkerLaneRefused
		V = checkerLaneVendor
		P = checkerLaneProvider
	)
	type key struct {
		claudeSet, codexSet bool
		engine              Harness
	}
	want := map[key]checkerLaneKind{
		// Codex checker: a selected Codex source is always Provider; otherwise Vendor, whatever a selected
		// Claude source (CV/XV and CP/XV run vendor, #4762); a Codex checker is never Refused.
		{false, false, HarnessCodex}: V,
		{true, false, HarnessCodex}:  V,
		{false, true, HarnessCodex}:  P,
		{true, true, HarnessCodex}:   P,
		// Claude checker: a selected Claude source is Provider (XV/CP and XP/CP, PRD #4322 M2); otherwise
		// Vendor (CV and XP/CV), whatever a Codex source; a Claude checker is never Refused either.
		{false, false, HarnessClaude}: V,
		{true, false, HarnessClaude}:  P,
		{false, true, HarnessClaude}:  V,
		{true, true, HarnessClaude}:   P,
	}
	if len(want) != 8 {
		t.Fatalf("table has %d rows, want 8", len(want))
	}
	for k, w := range want {
		name := fmt.Sprintf("claude=%t/codex=%t/%s", k.claudeSet, k.codexSet, k.engine)
		if got := checkerLaneDecision(k.engine, laneRow(k.claudeSet, k.codexSet)); got != w {
			t.Errorf("%s: decision = %d, want %d", name, got, w)
		}
	}
	for _, bad := range []Harness{"", "unknown"} {
		if got := checkerLaneDecision(bad, laneRow(false, true)); got != R {
			t.Errorf("engine %q: decision = %d, want Refused", bad, got)
		}
	}
}

// checkerLaneFake is an in-memory resolver store with selectable sources and a Codex vendor credential.
type checkerLaneFake struct {
	poolFakeStore
	lanes       store.GetUserProviderLaneSourcesRow
	codexSrc    store.GetUserProviderSourceRow
	claudeSrc   store.GetUserProviderSourceRow
	laneReads   int
	sourceReads int
}

func (f *checkerLaneFake) GetUserProviderLaneSources(context.Context, uuid.UUID) (store.GetUserProviderLaneSourcesRow, error) {
	f.laneReads++
	return f.lanes, nil
}

func (f *checkerLaneFake) GetUserProviderSource(_ context.Context, p store.GetUserProviderSourceParams) (store.GetUserProviderSourceRow, error) {
	f.sourceReads++
	if p.Engine == providers.EngineCodex {
		return f.codexSrc, nil
	}
	return f.claudeSrc, nil
}

func claudeSourceRowFor() store.GetUserProviderSourceRow {
	r := codexSourceRow()
	r.Engine.String = providers.EngineClaude
	r.Protocol.String = providers.ProtocolAnth
	r.KeyKind.String = store.KindAnthropicCompatibleKey
	r.ModelMap = []byte(pvDefaultMap)
	return r
}

// with sets a selected source's presence on the lane read and its resolution row.
func (f *checkerLaneFake) withCodex(usable bool) *checkerLaneFake {
	f.codexSrc = codexSourceRow()
	if !usable {
		f.codexSrc.KeySecretID = pgtype.UUID{}
	}
	f.lanes.CodexProviderID = f.codexSrc.ProviderID
	return f
}

func (f *checkerLaneFake) withClaude(usable bool) *checkerLaneFake {
	f.claudeSrc = claudeSourceRowFor()
	if !usable {
		f.claudeSrc.KeySecretID = pgtype.UUID{}
	}
	f.lanes.ClaudeProviderID = f.claudeSrc.ProviderID
	return f
}

func (f *checkerLaneFake) service() *Service {
	svc := &Service{q: f}
	svc.p.ProviderAllowedBaseURLs = []string{pvBase}
	return svc
}

// TestCheckerLaneNoTransactionArms: both no-transaction arms (createRunResolved's in-memory arm and
// createRunAtomic with no transaction beginner) compute checkerLaneDecision from one source read where
// refuseProviderLane was called. ONLY a Provider decision is errProviderCreateRequiresTx (a Claude checker
// under a selected Claude source included, PRD #4322 M2); an unrecognized engine or a missing explicit
// harness keeps ErrProviderLaneUnsupported; Vendor keeps today's outcome per checker engine. Every row
// asserts the exact error and the insert count.
func TestCheckerLaneNoTransactionArms(t *testing.T) {
	codexVendor := func() *checkerLaneFake {
		return &checkerLaneFake{poolFakeStore: poolFakeStore{hasAnthropic: true, totalCodex: 1, enabledCodex: 1, apiDefault: subDefault()}}
	}
	for _, tc := range []struct {
		name     string
		build    func() *checkerLaneFake
		explicit *Harness
		// resolved is the createRunResolved (in-memory) arm; atomic is createRunAtomic with no beginner.
		resolvedErr, atomicErr         error
		resolvedInserts, atomicInserts int
	}{
		{name: "provider decision", build: func() *checkerLaneFake { return codexVendor().withCodex(true) }, explicit: laneHarness(HarnessCodex),
			resolvedErr: errProviderCreateRequiresTx, atomicErr: errProviderCreateRequiresTx},
		{name: "provider decision, unusable source", build: func() *checkerLaneFake { return codexVendor().withCodex(false) }, explicit: laneHarness(HarnessCodex),
			resolvedErr: errProviderCreateRequiresTx, atomicErr: errProviderCreateRequiresTx},
		// CV/XV and CP/XV (#4762): a Codex checker with no Codex source is Vendor under a selected Claude
		// source, with the same outcomes as the plain vendor Codex checker.
		{name: "vendor codex checker, claude source selected", build: func() *checkerLaneFake { return codexVendor().withClaude(true) }, explicit: laneHarness(HarnessCodex),
			resolvedErr: errNoCredentialForHarness, atomicErr: errCodexCreateRequiresTx},
		// XV/CP and XP/CP (PRD #4322 M2): a Claude checker under a selected Claude source is a Provider
		// decision, usable or not (the freeze needs the atomic create), never Refused and never vendor.
		{name: "provider decision, claude source, claude checker", build: func() *checkerLaneFake { return codexVendor().withClaude(true) }, explicit: laneHarness(HarnessClaude),
			resolvedErr: errProviderCreateRequiresTx, atomicErr: errProviderCreateRequiresTx},
		{name: "provider decision, unusable claude source, claude checker", build: func() *checkerLaneFake { return codexVendor().withClaude(false) }, explicit: laneHarness(HarnessClaude),
			resolvedErr: errProviderCreateRequiresTx, atomicErr: errProviderCreateRequiresTx},
		{name: "refused: no explicit harness", build: codexVendor, explicit: nil,
			resolvedErr: ErrProviderLaneUnsupported, atomicErr: ErrProviderLaneUnsupported},
		// A Claude checker with only a Codex source selected is Vendor: the in-memory arm inserts; the
		// atomic no-beginner arm has no *store.Queries in this fake (its Claude insert is LiveDB-proved).
		{name: "vendor claude checker, codex source selected", build: func() *checkerLaneFake { return codexVendor().withCodex(true) }, explicit: laneHarness(HarnessClaude),
			resolvedInserts: 1, atomicErr: errHarnessStoreUnavailable},
		{name: "vendor claude checker, no source", build: codexVendor, explicit: laneHarness(HarnessClaude),
			resolvedInserts: 1, atomicErr: errHarnessStoreUnavailable},
		// A Codex checker with no Codex source keeps today's Codex outcomes.
		{name: "vendor codex checker", build: codexVendor, explicit: laneHarness(HarnessCodex),
			resolvedErr: errNoCredentialForHarness, atomicErr: errCodexCreateRequiresTx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := harnessCreationOrigin{CheckerLane: true}
			for _, arm := range []string{"createRunResolved", "createRunAtomic"} {
				f := tc.build()
				svc := f.service()
				inserts := 0
				var err error
				if arm == "createRunResolved" {
					_, err = svc.createRunResolved(context.Background(), uuid.New(), tc.explicit, func(Store, resolvedHarness) (store.Run, error) {
						inserts++
						return store.Run{}, nil
					}, origin)
				} else {
					_, _, err = svc.createRunAtomic(context.Background(), uuid.New(), tc.explicit, func(*store.Queries, resolvedHarness) (store.Run, error) {
						inserts++
						return store.Run{}, nil
					}, origin)
				}
				wantErr, wantInserts := tc.resolvedErr, tc.resolvedInserts
				if arm == "createRunAtomic" {
					wantErr, wantInserts = tc.atomicErr, tc.atomicInserts
				}
				if wantErr == nil && err != nil || wantErr != nil && !errors.Is(err, wantErr) || inserts != wantInserts {
					t.Errorf("%s: err = %v inserts = %d, want %v and %d", arm, err, inserts, wantErr, wantInserts)
				}
				// A Provider decision must never have reached the vendor Codex credential reads.
				if tc.name == "provider decision" && f.poolReadCalls != 0 {
					t.Errorf("%s: a provider decision read the vendor pool", arm)
				}
			}
		})
	}
}

// TestBothHarnessesUsableFollowsTheLaneDecision is the consent toggle's service matrix (PRD #4574 M2,
// owner decision Q3). Each case isolates one half: every refusal has the other half usable, and every
// success has the half that should count its source WITHOUT a vendor credential, so a wrong vendor
// fallback cannot pass.
func TestBothHarnessesUsableFollowsTheLaneDecision(t *testing.T) {
	vendorCodex := poolFakeStore{totalCodex: 1, enabledCodex: 1, apiDefault: subDefault()}
	for _, tc := range []struct {
		name  string
		build func() *checkerLaneFake
		want  bool
	}{
		{"usable codex source, no vendor codex, vendor anthropic", func() *checkerLaneFake {
			return (&checkerLaneFake{poolFakeStore: poolFakeStore{hasAnthropic: true}}).withCodex(true)
		}, true},
		{"usable claude source, no vendor anthropic, usable codex source", func() *checkerLaneFake {
			return (&checkerLaneFake{}).withCodex(true).withClaude(true)
		}, true},
		{"unusable codex source beats a usable vendor codex credential", func() *checkerLaneFake {
			f := &checkerLaneFake{poolFakeStore: vendorCodex}
			f.hasAnthropic = true
			return f.withCodex(false)
		}, false},
		{"unusable claude source beats a vendor anthropic token", func() *checkerLaneFake {
			return (&checkerLaneFake{poolFakeStore: poolFakeStore{hasAnthropic: true}}).withCodex(true).withClaude(false)
		}, false},
		{"usable claude source with no codex source and a vendor codex credential is usable", func() *checkerLaneFake {
			return (&checkerLaneFake{poolFakeStore: vendorCodex}).withClaude(true)
		}, true},
		{"usable claude source, no codex source, no vendor codex", func() *checkerLaneFake {
			return (&checkerLaneFake{}).withClaude(true)
		}, false},
		{"unusable claude source with no codex source is refused by the claude half", func() *checkerLaneFake {
			return (&checkerLaneFake{poolFakeStore: vendorCodex}).withClaude(false)
		}, false},
		{"vendor/vendor, both usable", func() *checkerLaneFake {
			f := &checkerLaneFake{poolFakeStore: vendorCodex}
			f.hasAnthropic = true
			return f
		}, true},
		{"vendor/vendor, no anthropic token", func() *checkerLaneFake { return &checkerLaneFake{poolFakeStore: vendorCodex} }, false},
		{"vendor/vendor, no codex credential", func() *checkerLaneFake {
			return &checkerLaneFake{poolFakeStore: poolFakeStore{hasAnthropic: true}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.build()
			got, err := f.service().BothHarnessesUsable(context.Background(), uuid.New())
			if err != nil || got != tc.want {
				t.Fatalf("BothHarnessesUsable = %t, %v; want %t", got, err, tc.want)
			}
			if f.laneReads != 1 {
				t.Errorf("lane source reads = %d, want 1", f.laneReads)
			}
		})
	}
}

// TestBothHarnessesUsableUnchangedByClaudeCheckerLane pins that the Claude checker lane (PRD #4322 M2: a
// selected Claude source is Provider, otherwise Vendor) leaves the consent toggle's answer exactly as it
// was before M2: both halves over every source state (none, usable, unusable) and every vendor credential
// combination. Each half needs its own credential source (a selected source decides alone, usable or not;
// with none selected the vendor credential decides) and the toggle needs both halves. The expected values
// are the pre-M2 results written out per row, not derived from the function: the columns are the vendor
// Codex credential and the vendor Anthropic token being (absent, absent), (absent, present),
// (present, absent) and (present, present).
func TestBothHarnessesUsableUnchangedByClaudeCheckerLane(t *testing.T) {
	type state int
	const (
		none state = iota
		usable
		unusable
	)
	vendorCodexCred := poolFakeStore{totalCodex: 1, enabledCodex: 1, apiDefault: subDefault()}
	build := func(codex, claude state, vendorCodex, vendorAnthropic bool) *checkerLaneFake {
		f := &checkerLaneFake{}
		if vendorCodex {
			f.poolFakeStore = vendorCodexCred
		}
		f.hasAnthropic = vendorAnthropic
		switch codex {
		case usable:
			f.withCodex(true)
		case unusable:
			f.withCodex(false)
		}
		switch claude {
		case usable:
			f.withClaude(true)
		case unusable:
			f.withClaude(false)
		}
		return f
	}
	for _, tc := range []struct {
		name          string
		codex, claude state
		// want is indexed by the vendor credentials: [vendor Codex][vendor Anthropic] as 2*codex+anthropic.
		want [4]bool
	}{
		{"codex usable, claude usable", usable, usable, [4]bool{true, true, true, true}},
		{"codex usable, claude none", usable, none, [4]bool{false, true, false, true}},
		{"codex usable, claude unusable", usable, unusable, [4]bool{false, false, false, false}},
		{"codex none, claude usable", none, usable, [4]bool{false, false, true, true}},
		{"codex none, claude none", none, none, [4]bool{false, false, false, true}},
		{"codex none, claude unusable", none, unusable, [4]bool{false, false, false, false}},
		{"codex unusable, claude usable", unusable, usable, [4]bool{false, false, false, false}},
		{"codex unusable, claude none", unusable, none, [4]bool{false, false, false, false}},
		{"codex unusable, claude unusable", unusable, unusable, [4]bool{false, false, false, false}},
	} {
		for i := range tc.want {
			vendorCodex, vendorAnthropic := i/2 == 1, i%2 == 1
			t.Run(fmt.Sprintf("%s/vendor codex=%t anthropic=%t", tc.name, vendorCodex, vendorAnthropic), func(t *testing.T) {
				f := build(tc.codex, tc.claude, vendorCodex, vendorAnthropic)
				got, err := f.service().BothHarnessesUsable(context.Background(), uuid.New())
				if err != nil || got != tc.want[i] {
					t.Fatalf("BothHarnessesUsable = %t, %v; want %t", got, err, tc.want[i])
				}
			})
		}
	}
}

// TestVerifyRunBindingCrossCheckArmChecksOnlyTheMap: a checker child is verified against its frozen map
// alone (PRD #4574 M2): no lead or template model is read (a nil query surface would panic on any read,
// and a Claude-engine source would reach resolveLeadSettings without the arm), and an invalid map for the
// engine is an internal binding mismatch.
func TestVerifyRunBindingCrossCheckArmChecksOnlyTheMap(t *testing.T) {
	for _, engine := range []string{providers.EngineCodex, providers.EngineClaude} {
		t.Run(engine, func(t *testing.T) {
			row := codexSourceRow()
			if engine == providers.EngineClaude {
				row = claudeSourceRowFor()
			}
			src := EvaluateProviderSource(engine, row, allowOnly(pvBase)).Source
			res := resolvedHarness{Harness: Harness(engine), ProviderSource: &src}
			b := bindingOf(res)
			run := store.Run{Kind: "cross_check", Harness: engine, Model: pgtype.Text{String: "not-in-any-map", Valid: true},
				ModelProviderID: b.ProviderID, ModelProviderRevision: b.Revision, ModelProviderKeyMode: b.KeyMode, ModelProviderKeySecretID: b.KeySecret, ModelProviderKeyRev: b.KeyRev}
			if err := (&Service{}).verifyRunBinding(context.Background(), nil, run, res); err != nil {
				t.Fatalf("a valid map must verify with no model reads: %v", err)
			}
			src.ModelMap = providers.ModelMap{"not-a-vocabulary-key": {Model: "x"}}
			if err := (&Service{}).verifyRunBinding(context.Background(), nil, run, res); !errors.Is(err, errProviderBindingMismatch) {
				t.Fatalf("an invalid map err = %v, want errProviderBindingMismatch", err)
			}
		})
	}
}
