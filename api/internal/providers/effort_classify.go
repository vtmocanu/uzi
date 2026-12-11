package providers

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

// Classification of the effort step's reply. Everything here is compare-only: the gateway's message,
// its clauses and the F3 captures decide a verdict and are then dropped. None of it is returned,
// logged, stored or wrapped in an error.

// rawString returns the JSON string in raw; ok is false for a missing, null or non-string value.
func rawString(raw json.RawMessage) (string, bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(b, &s) != nil {
		return "", false
	}
	return s, true
}

func rawObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func rawArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '[' {
		return nil, false
	}
	var a []json.RawMessage
	if json.Unmarshal(b, &a) != nil {
		return nil, false
	}
	return a, true
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// hasString reports whether m[key] is a JSON string.
func hasString(m map[string]json.RawMessage, key string) bool {
	_, ok := rawString(m[key])
	return ok
}

// effortAccepted is the minimum-envelope check for a 2xx effort reply. It is separate from the auth
// and tool validators, which stay as they are.
func effortAccepted(protocol string, body []byte) bool {
	if protocol == ProtocolResponses {
		return validEffortResponse(body)
	}
	return validEffortMessage(body)
}

func validEffortMessage(body []byte) bool {
	m, ok := rawObject(body)
	if !ok {
		return false
	}
	if typ, _ := rawString(m["type"]); typ != "message" {
		return false
	}
	if role, _ := rawString(m["role"]); role != "assistant" {
		return false
	}
	if !hasString(m, "id") || !hasString(m, "model") {
		return false
	}
	stop, present := m["stop_reason"]
	if !present || !isNull(stop) && !hasString(m, "stop_reason") {
		return false
	}
	blocks, ok := rawArray(m["content"])
	if !ok {
		return false
	}
	for _, raw := range blocks {
		b, ok := rawObject(raw)
		if !ok {
			return false
		}
		typ, ok := rawString(b["type"])
		if !ok {
			return false
		}
		switch typ {
		case "text":
			ok = hasString(b, "text")
		case "thinking":
			ok = hasString(b, "thinking")
		case "redacted_thinking":
			ok = hasString(b, "data")
		case "tool_use":
			_, obj := rawObject(b["input"])
			ok = hasString(b, "id") && hasString(b, "name") && obj
		}
		if !ok {
			return false
		}
	}
	return true
}

func validEffortResponse(body []byte) bool {
	m, ok := rawObject(body)
	if !ok {
		return false
	}
	if obj, _ := rawString(m["object"]); obj != "response" || !hasString(m, "id") {
		return false
	}
	if e, present := m["error"]; present && !isNull(e) {
		return false
	}
	switch status, _ := rawString(m["status"]); status {
	case "completed":
	case "incomplete":
		details, ok := rawObject(m["incomplete_details"])
		if !ok {
			return false
		}
		if reason, _ := rawString(details["reason"]); reason != "max_output_tokens" {
			return false
		}
	default:
		return false
	}
	items, ok := rawArray(m["output"])
	if !ok || len(items) == 0 {
		return false
	}
	for _, raw := range items {
		it, ok := rawObject(raw)
		if !ok {
			return false
		}
		typ, ok := rawString(it["type"])
		if !ok {
			return false
		}
		switch typ {
		case "message":
			ok = validResponseMessage(it)
		case "reasoning":
			ok = hasString(it, "id") && validReasoningSummary(it)
		case "function_call":
			ok = hasString(it, "name") && hasString(it, "arguments")
		}
		if !ok {
			return false
		}
	}
	return true
}

func validResponseMessage(it map[string]json.RawMessage) bool {
	if role, _ := rawString(it["role"]); role != "assistant" {
		return false
	}
	parts, ok := rawArray(it["content"])
	if !ok {
		return false
	}
	for _, raw := range parts {
		p, ok := rawObject(raw)
		if !ok {
			return false
		}
		typ, ok := rawString(p["type"])
		if !ok || typ == "output_text" && !hasString(p, "text") {
			return false
		}
	}
	return true
}

func validReasoningSummary(it map[string]json.RawMessage) bool {
	parts, ok := rawArray(it["summary"])
	if !ok {
		return false
	}
	for _, raw := range parts {
		p, ok := rawObject(raw)
		if !ok {
			return false
		}
		typ, ok := rawString(p["type"])
		if !ok || typ == "summary_text" && !hasString(p, "text") {
			return false
		}
	}
	return true
}

// f3Regexp compiles the observed gateway shape (F3) for one field set: a whole-clause, anchored
// match of `unsupported <field> value: '<v>', expected one of (<list>)` with an optional prefix of
// exactly one `<word>exception - ` token, itself optionally preceded by one LiteLLM 400/422 error
// class token. Group 1 is the field, group 2 the quoted value.
func f3Regexp(fields []string) *regexp.Regexp {
	alt := make([]string, len(fields))
	for i, f := range fields {
		alt[i] = regexp.QuoteMeta(f)
	}
	return regexp.MustCompile(`^(?:(?:litellm\.(?:badrequest|unprocessableentity|unsupportedparams)error: )?[a-z0-9_]+exception - )?` +
		`unsupported (` + strings.Join(alt, "|") + `) value: '([a-z0-9_-]+)',? ` +
		`expected one of [(\[]'[a-z0-9_-]+'(?:, ?'[a-z0-9_-]+')*,?[)\]]\.?$`)
}

var (
	f3Effort = f3Regexp(effortFields)
	f3Other  = f3Regexp(nonEffortFields)

	effortFieldSet    = stringSet(effortFields)
	nonEffortFieldSet = stringSet(nonEffortFields)
	effortPathSet     = stringSet(effortPaths)
)

// structuredCodes are the typed error codes that, with an effort param, say the effort was refused.
var structuredCodes = map[string]bool{"unsupported_value": true, "unsupported_parameter": true, "invalid_value": true}

// effortRejected reports whether a 400 or 422 body says the gateway refused the effort it was sent:
// at least one piece of effort-cause evidence and no conflicting cause anywhere in the message.
// wire is the string value sent in the effort field and level the submitted level.
func effortRejected(body []byte, level, wire string) bool {
	top, ok := rawObject(body)
	if !ok {
		return false
	}
	e, ok := rawObject(top["error"])
	if !ok {
		return false
	}
	param, _ := rawString(e["param"])
	code, _ := rawString(e["code"])
	errType, _ := rawString(e["type"])
	// An auth, key, quota or permission failure carried in the typed fields is not an effort rejection,
	// whatever the message says.
	if hasDisqualifier(strings.ToLower(code)) || hasDisqualifier(strings.ToLower(errType)) {
		return false
	}
	evidence := effortPathSet[strings.ToLower(strings.TrimSpace(param))] && structuredCodes[strings.ToLower(strings.TrimSpace(code))]

	msg, hasMsg := rawString(e["message"])
	if !hasMsg {
		return evidence
	}
	msg = strings.ToLower(msg)
	if hasDisqualifier(msg) {
		return false
	}
	fills := fillWords(level, wire)
	for _, clause := range splitClauses(msg) {
		toks := tokenize(clause)
		otherF2, _ := matchF2(toks, nonEffortFieldSet, fills)
		effortF2, effortDirect := matchF2(toks, effortFieldSet, fills)
		if matchF1(toks, nonEffortFieldSet, fills) || otherF2 || f3Other.MatchString(clause) || !effortDirect && otherFieldBeforeInd(toks) {
			return false
		}
		if evidence {
			continue
		}
		if matchF1(toks, effortFieldSet, fills) || effortF2 {
			evidence = true
		} else if m := f3Effort.FindStringSubmatch(clause); m != nil && m[2] == strings.ToLower(wire) {
			evidence = true
		}
	}
	return evidence
}

// splitClauses splits an already lower-cased message into clauses on ';', newline and ". ", in that
// order of precedence over whitespace handling: the split comes first, so a newline always ends a
// clause. Each clause then has its whitespace runs collapsed to one space and is trimmed; empty
// clauses are dropped.
func splitClauses(lower string) []string {
	parts := strings.FieldsFunc(strings.ReplaceAll(lower, ". ", ";"), func(r rune) bool { return r == ';' || r == '\n' })
	out := parts[:0]
	for _, p := range parts {
		if c := strings.Join(strings.Fields(p), " "); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// hasDisqualifier reports whether the lower-cased message names a cause that is not the effort:
// a credential, a key, a token, a rate or quota limit or a permission. Tokens are runs of [a-z0-9],
// so api_key, x-api-key and insufficient_quota split into their words; max_tokens yields "tokens",
// which is not disqualifying.
func hasDisqualifier(lower string) bool {
	for _, tok := range strings.FieldsFunc(lower, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) {
		switch tok {
		case "key", "keys", "token", "rate", "quota", "forbidden", "unauthorized", "unauthenticated":
			return true
		}
		if strings.HasPrefix(tok, "auth") || strings.HasPrefix(tok, "credential") || strings.HasPrefix(tok, "permission") {
			return true
		}
	}
	return false
}

// tokenize splits a clause on whitespace and commas. A quoted string that opens at the start of a
// token is kept whole (separators inside the quotes included), as are dotted paths and a trailing
// colon.
func tokenize(clause string) []string {
	var toks []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			toks = append(toks, string(cur))
			cur = cur[:0]
		}
	}
	rs := []rune(clause)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == ' ' || r == ',' || r == '\t':
			flush()
		case (r == '\'' || r == '"') && len(cur) == 0:
			cur = append(cur, r)
			for i++; i < len(rs); i++ {
				cur = append(cur, rs[i])
				if rs[i] == r {
					break
				}
			}
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return toks
}

// fillWords is the set of tokens that may stand between a field and its indicator: the submitted
// level, bare or quoted, and the fixed filler words.
func fillWords(level, wire string) map[string]bool {
	m := map[string]bool{}
	for _, v := range []string{level, wire} {
		v = strings.ToLower(v)
		m[v], m["'"+v+"'"], m[`"`+v+`"`] = true, true, true
	}
	return m
}

var (
	fillTokens  = stringSet([]string{"=", "is", "are", "was", "the", "a", "an", "value", "values", "parameter", "field", "extra", "inputs"})
	fill2Tokens = stringSet([]string{"the", "a", "value", "values", "parameter", "field", "argument", "option", "for", "of", "provided", "given"})
	tailWords   = stringSet([]string{"value", "parameter", "level"})
	fieldTails  = stringSet([]string{"parameter", "field", "value"})
)

// indicators are the phrases that say a value is refused; the last four may be followed by a value
// list.
var indicators = []struct {
	words []string
	list  bool
}{
	{[]string{"not", "supported"}, false},
	{[]string{"does", "not", "support"}, false},
	{[]string{"unsupported"}, false},
	{[]string{"invalid"}, false},
	{[]string{"not", "allowed"}, false},
	{[]string{"not", "permitted"}, false},
	{[]string{"must", "be", "one", "of"}, true},
	{[]string{"not", "one", "of"}, true},
	{[]string{"allowed", "values"}, true},
	{[]string{"input", "should", "be"}, true},
}

// matchInd returns the length of the indicator phrase starting at toks[i] (0 for none) and whether it
// may be followed by a value list.
func matchInd(toks []string, i int) (n int, list bool) {
	for _, ind := range indicators {
		if i+len(ind.words) > len(toks) {
			continue
		}
		match := true
		for k, w := range ind.words {
			if toks[i+k] != w {
				match = false
				break
			}
		}
		if match {
			return len(ind.words), ind.list
		}
	}
	return 0, false
}

func isField(tok string, fields map[string]bool) bool {
	return fields[strings.TrimSuffix(tok, ":")]
}

func isListItem(tok string) bool {
	if tok == "or" || tok == "and" {
		return true
	}
	tok = strings.TrimRight(strings.TrimLeft(tok, "([{"), ")]}.:")
	return len(tok) >= 2 && (tok[0] == '\'' || tok[0] == '"') && tok[len(tok)-1] == tok[0]
}

func skipList(toks []string, i int) int {
	for i < len(toks) && isListItem(toks[i]) {
		i++
	}
	return i
}

// skipModelTail consumes `for|with|by this|the [selected] model` at toks[i] and returns the new
// index, or i when the phrase is not there.
func skipModelTail(toks []string, i int) int {
	if i+2 >= len(toks) || toks[i] != "for" && toks[i] != "with" && toks[i] != "by" || toks[i+1] != "this" && toks[i+1] != "the" {
		return i
	}
	j := i + 2
	if toks[j] == "selected" {
		j++
	}
	if j < len(toks) && toks[j] == "model" {
		return j + 1
	}
	return i
}

// normField reduces a token to the field name it may carry: an `=...` suffix is dropped and any
// surrounding quotes, backticks or brackets and trailing colons are stripped, so `'max_tokens':`,
// `[max_tokens]` and `stream=true` read as max_tokens and stream. It is O(len) and is used only to
// spot a non-effort field; the F1/F2/F3 tokenisation is unchanged.
func normField(tok string) string {
	if i := strings.IndexByte(tok, '='); i >= 0 {
		tok = tok[:i]
	}
	for {
		t := strings.Trim(strings.TrimRight(tok, ":"), "'\"`()[]{}")
		if t == tok {
			return tok
		}
		tok = t
	}
}

// isOtherField reports whether tok names a non-effort field: the normalised token or its last dotted
// segment (`body.max_tokens`) is listed. An effort field, judged on the whole token, never is.
func isOtherField(tok string) bool {
	n := normField(tok)
	if effortFieldSet[n] {
		return false
	}
	if nonEffortFieldSet[n] {
		return true
	}
	if i := strings.LastIndexByte(n, '.'); i >= 0 {
		return nonEffortFieldSet[n[i+1:]]
	}
	return false
}

// otherFieldBeforeInd reports a clause in which a non-effort field token precedes a refusal indicator:
// the clause is about that field, whatever it names later. It catches what matchF1 and matchF2 miss
// when the clause does not end where their grammar does. The caller exempts an effort F2 direct-object
// match (`this model does not support the effort parameter`); an effort F3 clause needs no exemption,
// as its only prefix tokens are an error class and a `...exception` word, never a field.
func otherFieldBeforeInd(toks []string) bool {
	last := -1
	for i := range toks {
		if n, _ := matchInd(toks, i); n > 0 {
			last = i
		}
	}
	for i := 0; i < last; i++ {
		if isOtherField(toks[i]) {
			return true
		}
	}
	return false
}

// matchF1 is `FIELD FILL* IND TAIL? END` over the whole clause: a single left-to-right pass.
func matchF1(toks []string, fields, fills map[string]bool) bool {
	if len(toks) == 0 || !isField(toks[0], fields) {
		return false
	}
	i := 1
	for i < len(toks) && (fillTokens[toks[i]] || fills[toks[i]]) {
		i++
	}
	n, list := matchInd(toks, i)
	if n == 0 {
		return false
	}
	i += n
	if list {
		i = skipList(toks, i)
	}
	if i < len(toks) && tailWords[toks[i]] {
		i++
	} else {
		i = skipModelTail(toks, i)
	}
	return i == len(toks)
}

// matchF2 is `WORD* IND FILL2* FIELD FIELDTAIL? END` over the whole clause. The free prefix is any
// tokens, so every indicator start is tried once; the filler run that follows one cannot contain
// another indicator start, which keeps the scan linear. direct reports a match whose FILL2 run holds
// neither `for` nor `of` (`does not support the effort parameter`); a match with one of them is the
// purpose form (`invalid value for the effort parameter`), whose subject is the free prefix.
func matchF2(toks []string, fields, fills map[string]bool) (matched, direct bool) {
	for i := range toks {
		n, list := matchInd(toks, i)
		if n == 0 {
			continue
		}
		j := i + n
		if list {
			j = skipList(toks, j)
		}
		purpose := false
		for j < len(toks) && (fill2Tokens[toks[j]] || fills[toks[j]]) {
			purpose = purpose || toks[j] == "for" || toks[j] == "of"
			j++
		}
		if j >= len(toks) || !isField(toks[j], fields) {
			continue
		}
		j++
		if j < len(toks) && fieldTails[toks[j]] {
			j++
		} else {
			j = skipModelTail(toks, j)
		}
		if j == len(toks) {
			if !purpose {
				return true, true
			}
			matched = true
		}
	}
	return matched, false
}
