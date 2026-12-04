package providers

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The Go half of the provider key-shape contract (PRD #4322 D38). The TS half is
// agent/test/provider-key-shape-fixture.test.ts, which runs providerKeyShapeRefusal in
// agent/src/provider-verdict-guard.ts over the same fixture. Both sides hold their own production rule
// to fixtures/provider-key-shape/cases.json, so a rule change on one side goes red until the other
// side and the fixture follow. An unreadable or empty fixture is a failure, never a skip.
const keyShapeFixture = "../../../fixtures/provider-key-shape/cases.json"

const keyShapeStructuralChars = "\"\\,:[]{}"

type keyShapeExplicit struct {
	Name    string  `json:"name"`
	Input   string  `json:"input"`
	Refusal *string `json:"refusal"`
}

type keyShapeRepeat struct {
	Name    string  `json:"name"`
	Unit    string  `json:"unit"`
	Count   int     `json:"count"`
	Refusal *string `json:"refusal"`
}

type keyShapeSweep struct {
	Prefix     string `json:"prefix"`
	Structural string `json:"structural"`
	Number     string `json:"number"`
}

type keyShapeFile struct {
	Cases       []keyShapeExplicit `json:"cases"`
	RepeatCases []keyShapeRepeat   `json:"repeat_cases"`
	Sweep       *keyShapeSweep     `json:"sweep"`
}

type keyShapeCase struct {
	name  string
	input string
	want  string
}

func keyShapeWant(t *testing.T, name string, refusal *string) string {
	t.Helper()
	if refusal == nil {
		return ""
	}
	switch *refusal {
	case KeyShapeLength, KeyShapeCharacter, KeyShapeStructuralCharacter, KeyShapeNumberOnly:
		return *refusal
	}
	t.Fatalf("case %q: refusal %q is not in the vocabulary", name, *refusal)
	return ""
}

func loadKeyShapeFixture(t *testing.T) (keyShapeFile, []keyShapeCase) {
	t.Helper()
	raw, err := os.ReadFile(keyShapeFixture)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var f keyShapeFile
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	var cases []keyShapeCase
	for _, c := range f.Cases {
		cases = append(cases, keyShapeCase{c.Name, c.Input, keyShapeWant(t, c.Name, c.Refusal)})
	}
	for _, c := range f.RepeatCases {
		if c.Unit == "" || c.Count < 1 {
			t.Fatalf("repeat case %q needs a unit and a positive count", c.Name)
		}
		cases = append(cases, keyShapeCase{c.Name, strings.Repeat(c.Unit, c.Count), keyShapeWant(t, c.Name, c.Refusal)})
	}
	if len(cases) == 0 {
		t.Fatal("fixture has no cases")
	}
	seen := map[string]bool{}
	for _, c := range cases {
		if seen[c.name] {
			t.Fatalf("duplicate case name %q", c.name)
		}
		seen[c.name] = true
	}
	return f, cases
}

func TestCrossCheckKeyShapeFixture(t *testing.T) {
	_, cases := loadKeyShapeFixture(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CrossCheckKeyShape([]byte(c.input)); got != c.want {
				t.Fatalf("case %q: got %q, want %q", c.name, got, c.want)
			}
		})
	}
}

func TestKeyShapeWarningFixture(t *testing.T) {
	_, cases := loadKeyShapeFixture(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := ""
			if c.want == KeyShapeStructuralCharacter || c.want == KeyShapeNumberOnly {
				want = c.want
			}
			if got := KeyShapeWarning([]byte(c.input)); got != want {
				t.Fatalf("case %q: got %q, want %q", c.name, got, want)
			}
		})
	}
}

func TestCrossCheckKeyShapeSweep(t *testing.T) {
	f, _ := loadKeyShapeFixture(t)
	if f.Sweep == nil {
		t.Fatal("fixture has no sweep block")
	}
	s := f.Sweep
	suffixed, repeated := 0, 0
	for c := byte(0x21); c <= 0x7e; c++ {
		ch := string(rune(c))
		structural := strings.Contains(s.Structural, ch)
		number := strings.Contains(s.Number, ch)

		wantSuffixed := ""
		if structural {
			wantSuffixed = KeyShapeStructuralCharacter
		}
		if got := CrossCheckKeyShape([]byte(s.Prefix + ch)); got != wantSuffixed {
			t.Errorf("sweep suffix 0x%02x: got %q, want %q", c, got, wantSuffixed)
		}
		suffixed++

		wantRepeated := ""
		switch {
		case structural:
			wantRepeated = KeyShapeStructuralCharacter
		case number:
			wantRepeated = KeyShapeNumberOnly
		}
		if got := CrossCheckKeyShape([]byte(strings.Repeat(ch, 16))); got != wantRepeated {
			t.Errorf("sweep repeat 0x%02x: got %q, want %q", c, got, wantRepeated)
		}
		repeated++
	}
	if suffixed != 94 || repeated != 94 {
		t.Fatalf("sweep generated %d suffixed and %d repeated inputs, want 94 of each", suffixed, repeated)
	}
}

// The fixture's explicit cases must keep covering what the sweep and the order checks stand on.
func TestKeyShapeFixtureCoverage(t *testing.T) {
	_, cases := loadKeyShapeFixture(t)
	counts := map[string]int{}
	for _, c := range cases {
		counts[c.want]++
	}
	for _, shape := range []string{"", KeyShapeLength, KeyShapeCharacter, KeyShapeStructuralCharacter, KeyShapeNumberOnly} {
		if counts[shape] == 0 {
			t.Errorf("no fixture case expects %q", shape)
		}
	}
	for _, ch := range keyShapeStructuralChars {
		covered := false
		for _, c := range cases {
			if c.want == KeyShapeStructuralCharacter && strings.ContainsRune(c.input, ch) {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("no structural_character case holds %q", ch)
		}
	}
}

// The fixture is JSON, so it cannot hold a byte that is not valid UTF-8; the length count of such a
// byte is Go-only. Each counts as one UTF-16 unit, as utf8.RuneError does.
func TestCrossCheckKeyShapeInvalidUTF8(t *testing.T) {
	cases := []struct {
		name string
		key  []byte
		want string
	}{
		{"nil", nil, KeyShapeLength},
		{"fifteen invalid bytes", bytes.Repeat([]byte{0xff}, 15), KeyShapeLength},
		{"sixteen invalid bytes", bytes.Repeat([]byte{0xff}, 16), KeyShapeCharacter},
		{"one invalid byte and fifteen letters", append([]byte{0xff}, bytes.Repeat([]byte("a"), 15)...), KeyShapeCharacter},
		{"truncated multi-byte sequence", append([]byte("abcdefghijklmno"), 0xc3), KeyShapeCharacter},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CrossCheckKeyShape(c.key); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
