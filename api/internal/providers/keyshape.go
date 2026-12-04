package providers

import (
	"unicode/utf16"
	"unicode/utf8"
)

// The reasons CrossCheckKeyShape gives: a fixed vocabulary, never any part of the key. The spellings
// are the ones providerKeyShapeRefusal in agent/src/provider-verdict-guard.ts returns.
const (
	KeyShapeLength              = "length"
	KeyShapeCharacter           = "character"
	KeyShapeStructuralCharacter = "structural_character"
	KeyShapeNumberOnly          = "number_only"
)

// CrossCheckKeyShape reports why a provider-bound cross-check refuses to use key, or "" when it will.
// It is the Go mirror of providerKeyShapeRefusal in agent/src/provider-verdict-guard.ts (PRD #4322
// D38), checked in this order: a length outside MinKeyLen..MaxKeyLen UTF-16 code units (what the
// worker's string length counts), then a byte outside printable ASCII 0x21..0x7e, then any of the
// eight characters `"` `\` `,` `:` `[` `]` `{` `}`, then a key made only of JSON number characters
// (0-9 . e E + -). A rule change must change both sides and fixtures/provider-key-shape/cases.json,
// which both sides run. key is scanned in place and the result carries no part of it.
func CrossCheckKeyShape(key []byte) string {
	if n := utf16Units(key); n < MinKeyLen || n > MaxKeyLen {
		return KeyShapeLength
	}
	structural, numberOnly := false, true
	for _, b := range key {
		if b < 0x21 || b > 0x7e {
			return KeyShapeCharacter
		}
		structural = structural || isKeyStructural(b)
		numberOnly = numberOnly && isKeyNumber(b)
	}
	switch {
	case structural:
		return KeyShapeStructuralCharacter
	case numberOnly:
		return KeyShapeNumberOnly
	}
	return ""
}

// KeyShapeWarning is the advisory the API exposes when a provider key is saved or tested (issue
// #4948): CrossCheckKeyShape's result when it is KeyShapeStructuralCharacter or KeyShapeNumberOnly,
// else "". The length and character shapes are already refused by ValidateKey at the only two write
// sites, so the API never advises on them.
func KeyShapeWarning(key []byte) string {
	switch shape := CrossCheckKeyShape(key); shape {
	case KeyShapeStructuralCharacter, KeyShapeNumberOnly:
		return shape
	}
	return ""
}

// utf16Units is the length of key in UTF-16 code units, decoding it as UTF-8. A byte that is not
// part of a valid sequence counts as one unit, as utf8.RuneError does.
func utf16Units(key []byte) int {
	n := 0
	for len(key) > 0 {
		r, size := utf8.DecodeRune(key)
		n += utf16.RuneLen(r)
		key = key[size:]
	}
	return n
}

func isKeyStructural(b byte) bool {
	switch b {
	case '"', '\\', ',', ':', '[', ']', '{', '}':
		return true
	}
	return false
}

func isKeyNumber(b byte) bool {
	return b >= '0' && b <= '9' || b == '.' || b == 'e' || b == 'E' || b == '+' || b == '-'
}
