package evalholdout

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

func decodeManifest(data []byte, input *manifestInput) error {
	if !utf8.Valid(data) || !validSurrogates(data) {
		return ErrJSON
	}
	return json.Unmarshal(data, input)
}

func (m *manifestInput) UnmarshalJSON(data []byte) error {
	return decodeObject(data, map[string]any{
		"version":      &m.Version,
		"files":        &m.Files,
		"build_argv":   &m.BuildArgv,
		"test_argv":    &m.TestArgv,
		"image_digest": &m.ImageDigest,
		"assertion":    &m.Assertion,
	})
}

func (f *overlayInput) UnmarshalJSON(data []byte) error {
	return decodeObject(data, map[string]any{"path": &f.Path, "content": &f.Content})
}

// encoding/json has already checked the enclosing value for JSON syntax.
// Consume each allowed key once, with exact case.
func decodeObject(data []byte, remaining map[string]any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return ErrJSON
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return ErrJSON
		}
		name, ok := token.(string)
		if !ok {
			return ErrJSON
		}
		dest, ok := remaining[name]
		if !ok {
			return ErrJSON
		}
		delete(remaining, name)
		if err := decoder.Decode(dest); err != nil {
			return ErrJSON
		}
	}
	return nil
}

// encoding/json replaces unpaired UTF-16 surrogate escapes with U+FFFD.
// Reject them before decoding so different inputs cannot silently alias.
func validSurrogates(data []byte) bool {
	for i := 0; i+1 < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if data[i] != 'u' || i+4 >= len(data) {
			continue
		}
		code, _ := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		i += 4
		switch {
		case code >= 0xDC00 && code <= 0xDFFF:
			return false
		case code >= 0xD800 && code <= 0xDBFF:
			if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
			if err != nil || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 6
		}
	}
	return true
}
