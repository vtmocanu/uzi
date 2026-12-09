package handler

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes/apitypestest"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// The api ⇄ SPA JSON wire-contract for the HANDLER-PACKAGE DTOs (PRD #982 M3).
// These DTOs are UNEXPORTED (boardDTO, cardDTO, columnDTO, skillDTO,
// settingsResponse, brandingResponse, chatListDTO, agentTemplateDTO), served by
// cookie-only routes, so their Go half lives HERE (package handler, an in-package
// test) rather than in apitypes/contract_test.go. The vitest half is the same
// web/src/lib/apiContract.test.ts. Neither reads the other: each side checks the
// SAME recorded fixtures under fixtures/api-contract/ with its OWN production
// definition (this Go struct, the TS type), so a failure names the side that drifted.
//
// The populator (apitypestest.Populate) is the SHARED, stdlib-only leaf the apitypes
// half uses too. It reflects on exported FIELDS, so an unexported struct TYPE is fine.
//
// 🔴 THE FIXTURES ARE RECORDED, NOT AUTHORED, AND THERE IS NO -update FLAG. On a
// mismatch this test prints the FULL marshaled JSON so a deliberate wire change is a
// copy-paste into the fixture (the fixtures/run-usage house rule).
//
// 🔴 RUN THIS PACKAGE WITH -count=1 AFTER A FIXTURE-ONLY EDIT. fixtures/ sits ABOVE
// api/, so a fixture-only edit contributes nothing to this package's cache key: a
// fixture-only edit leaves `go test` printing "ok (cached)". See the README.
const contractFixtureDir = "../../../fixtures/api-contract"

// contractCase is one DTO's contract row. zero/full are the recorded values;
// decode round-trips full.json back through the struct with DisallowUnknownFields,
// the request-body direction that catches the runtime-400 class the PRD names.
type contractCase struct {
	name   string
	zero   any
	full   any
	decode func([]byte) (any, error)
}

// newContractCase builds a case for DTO type T: the zero value, a fully populated
// value, and a strict decoder. Generic so adding a DTO is one line.
func newContractCase[T any](name string) contractCase {
	var zero T
	var full T
	apitypestest.Populate(&full)
	return contractCase{
		name: name,
		zero: zero,
		full: full,
		decode: func(b []byte) (any, error) {
			var v T
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&v); err != nil {
				return nil, err
			}
			return v, nil
		},
	}
}

func contractCases() []contractCase {
	return []contractCase{
		// M3 — the handler-package hot set. Card is BOTH its own pair AND the element
		// type of boardDTO.Cards (the populator gives arrays one element, so board.full.json
		// exercises the nested Card shape too).
		newContractCase[boardDTO]("board"),
		newContractCase[cardDTO]("card"),
		newContractCase[columnDTO]("column"),
		newContractCase[skillDTO]("skill"),
		newContractCase[settingsResponse]("settings"),
		newContractCase[sessionResponse]("auth_session"),
		newContractCase[vault.Status]("vault_status"),
		newContractCase[vaultToggleResponse]("vault_toggle"),
		newContractCase[userSettingsDTO]("settings_user_settings"),
		newContractCase[brandingResponse]("branding"),
		newContractCase[chatListDTO]("chat"),
		newContractCase[agentTemplateDTO]("agent_template"),
		// PRD #4814: the Evals list row and the eval view share repo_id/issue_iid, the
		// fields the web Evals tab filters and links by.
		newContractCase[evalsvc.EvalListItem]("eval_list_item"),
		newEvalViewContractCase(),
	}
}

// newEvalViewContractCase is newContractCase[evalsvc.View] with one adjustment: every
// Trials[i].CostUSD is a *json.Number, which Populate fills with the string "x", and
// json.Number("x") does not marshal. The populated cost is set to a valid number
// instead (the same kind of exception as provider_test_result in the apitypes half).
func newEvalViewContractCase() contractCase {
	c := newContractCase[evalsvc.View]("eval_view")
	full := c.full.(evalsvc.View)
	for i := range full.Trials {
		cost := json.Number("1.5")
		full.Trials[i].CostUSD = &cost
	}
	c.full = full
	return c
}

// readContractFixture is fatal on any failure, never a skip. A skipped contract
// check is indistinguishable from a passing one (the false-green shape this repo
// documents repeatedly), so a missing or unreadable fixture must FAIL loudly.
func readContractFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(contractFixtureDir, name)) //nolint:gosec // G304: test reads a fixture from the fixed contractFixtureDir path
	if err != nil {
		t.Fatalf("fixture unreadable: %s: %v -- this contract asserts nothing without it, "+
			"and skipping would look identical to passing", name, err)
	}
	return b
}

func mustMarshalIndent(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return b
}

// assertFixtureEqual compares a freshly marshaled value against the recorded
// fixture byte-for-byte and, on mismatch, prints the full marshaled JSON so
// re-recording is a copy-paste.
func assertFixtureEqual(t *testing.T, name string, got []byte) {
	t.Helper()
	want := readContractFixture(t, name)
	if !bytes.Equal(bytes.TrimRight(want, "\n"), bytes.TrimRight(got, "\n")) {
		t.Errorf("fixture %s is stale -- re-record it from this exact output "+
			"(recorded, not authored; there is no -update flag):\n%s", name, got)
	}
}

// TestContractFixturesMatchMarshal is assertion (a): the zero and populated
// values must marshal byte-equal to the recorded fixtures.
func TestContractFixturesMatchMarshal(t *testing.T) {
	for _, c := range contractCases() {
		t.Run(c.name, func(t *testing.T) {
			assertFixtureEqual(t, c.name+".zero.json", mustMarshalIndent(t, c.zero))
			assertFixtureEqual(t, c.name+".full.json", mustMarshalIndent(t, c.full))
		})
	}
}

// TestContractFullFixtureDecodesStrict is assertion (b): full.json must decode
// into the struct with DisallowUnknownFields (a wire key the struct lacks is the
// runtime-400 class) AND re-marshal byte-equal to what it decoded.
func TestContractFullFixtureDecodesStrict(t *testing.T) {
	for _, c := range contractCases() {
		t.Run(c.name, func(t *testing.T) {
			raw := readContractFixture(t, c.name+".full.json")
			v, err := c.decode(raw)
			if err != nil {
				t.Fatalf("full.json for %s did not decode with DisallowUnknownFields: %v -- "+
					"a wire key the struct lacks is a runtime 400", c.name, err)
			}
			assertFixtureEqual(t, c.name+".full.json", mustMarshalIndent(t, v))
		})
	}
}
