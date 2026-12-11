package providers

import (
	"strconv"
	"strings"
	"testing"
)

// The observed gateway error that motivated the check (issue #5112): an OpenAI-compatible gateway
// that accepts only low, high, xhigh and off refuses medium.
const observedEffortError = `unsupported reasoning_effort value: 'medium', expected one of ('xhigh','high','low','off')`

// errorShapes are the error bodies a gateway may answer a 400 or 422 with, for one message.
var errorShapes = []struct {
	name string
	body func(msg string) string
}{
	{"anthropic", func(m string) string {
		return `{"type":"error","error":{"type":"invalid_request_error","message":` + jsonString(m) + `}}`
	}},
	{"openai", func(m string) string {
		return `{"error":{"message":` + jsonString(m) + `,"param":null,"code":"400"}}`
	}},
	{"openai numeric code", func(m string) string {
		return `{"error":{"message":` + jsonString(m) + `,"param":null,"code":400}}`
	}},
}

type errCase struct {
	name  string
	msg   string
	level string // the submitted level; "medium" when empty
	want  string
}

func (c errCase) submitted() string {
	if c.level == "" {
		return "medium"
	}
	return c.level
}

// runErrorCases serves each case's message as a 400 and a 422 in each shape, after a successful
// auth and tool step, on both protocols, and checks the effort outcome and that exactly three
// requests were made.
func runErrorCases(t *testing.T, cases []errCase, shapes int) {
	t.Helper()
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, status := range []int{400, 422} {
			for _, shape := range errorShapes[:shapes] {
				for _, c := range cases {
					t.Run(pr.name+"/"+shape.name+"/"+strconv.Itoa(status)+"/"+c.name, func(t *testing.T) {
						res, reqs := probeEffort(t, g, pr, c.submitted(), pr.okAuth(), pr.okTool(), reply{status: status, body: shape.body(c.msg)})
						if len(reqs) != 3 {
							t.Fatalf("%d requests, want 3", len(reqs))
						}
						if res.Auth != AuthOK || res.Effort != c.want || res.EffortReason != "" {
							t.Fatalf("result = %+v, want effort %q", res, c.want)
						}
					})
				}
			}
		}
	}
}

func TestEffortObservedGatewayError(t *testing.T) {
	cases := []errCase{
		// rejected: the gateway names the effort field and the level that was sent
		{"bare", observedEffortError, "", EffortRejected},
		{"OpenAIException prefix", "OpenAIException - " + observedEffortError, "", EffortRejected},
		{"litellm wrapped", "litellm.BadRequestError: OpenAIException - " + observedEffortError, "", EffortRejected},
		{"litellm wrapped with a model group line", "litellm.BadRequestError: OpenAIException - " + observedEffortError + "\nReceived Model Group=corp-group", "", EffortRejected},
		{"prefixed with a model group line", "OpenAIException - " + observedEffortError + "\nReceived Model Group=corp-group", "", EffortRejected},
		{"other litellm 400/422 classes", "litellm.UnprocessableEntityError: OpenAIException - " + observedEffortError, "", EffortRejected},
		{"trailing period", observedEffortError + ".", "", EffortRejected},
		{"a model group sentence after a period", observedEffortError + ". Received Model Group=corp-group", "", EffortRejected},
		{"upper case and spacing", "OPENAIEXCEPTION  -  Unsupported  Reasoning_Effort Value: 'Medium',  Expected One Of ('XHIGH','HIGH','LOW','OFF')", "", EffortRejected},
		{"bracketed list", strings.Replace(strings.Replace(observedEffortError, "(", "[", 1), ")", "]", 1), "", EffortRejected},
		{"bare reasoning.effort field", strings.Replace(observedEffortError, "reasoning_effort", "reasoning.effort", 1), "", EffortRejected},
		{"bare effort field", strings.Replace(observedEffortError, "reasoning_effort", "effort", 1), "", EffortRejected},
		{"another level", "unsupported reasoning_effort value: 'xhigh', expected one of ('high','low','off')", "xhigh", EffortRejected},

		// inconclusive: the controls
		{"different field", "unsupported max_tokens value: 'medium', expected one of ('xhigh','high','low','off')", "", EffortInconclusive},
		{"different field with the prefix", "OpenAIException - unsupported max_tokens value: 'medium', expected one of ('xhigh','high','low','off')", "", EffortInconclusive},
		{"different level", "unsupported reasoning_effort value: 'high', expected one of ('xhigh','high','low','off')", "", EffortInconclusive},
		{"a conflicting field beside the effort", observedEffortError + "; unsupported max_tokens value: 'medium', expected one of ('xhigh','high','low','off')", "", EffortInconclusive},
		{"invalid api key", "OpenAIException - " + observedEffortError + "; invalid api key", "", EffortInconclusive},
		{"authentication failed", "OpenAIException - " + observedEffortError + "; authentication failed", "", EffortInconclusive},
		{"bad api_key", "OpenAIException - " + observedEffortError + "; bad api_key", "", EffortInconclusive},
		{"missing x-api-key header", "OpenAIException - " + observedEffortError + "; missing x-api-key header", "", EffortInconclusive},
		{"invalid credentials", "OpenAIException - " + observedEffortError + "; invalid credentials", "", EffortInconclusive},
		{"insufficient_quota", "OpenAIException - " + observedEffortError + "; insufficient_quota", "", EffortInconclusive},
		{"rate_limit_exceeded", "OpenAIException - " + observedEffortError + "; rate_limit_exceeded", "", EffortInconclusive},
		{"bare with a conflicting cause", observedEffortError + "; invalid api key", "", EffortInconclusive},
		{"conflicting cause before it", "invalid api key; " + observedEffortError, "", EffortInconclusive},
		{"conflicting cause on a later line", observedEffortError + "\nauthentication failed", "", EffortInconclusive},
		// narrow misses, stated in docs/providers.md
		{"double-quoted values", `unsupported reasoning_effort value: "medium", expected one of ("xhigh","high","low","off")`, "", EffortInconclusive},
		{"another wrapper", "gateway error: " + observedEffortError, "", EffortInconclusive},
		{"a dotted exception token", "openai.exception - " + observedEffortError, "", EffortInconclusive},
		{"two exception tokens", "foo bar exception - " + observedEffortError, "", EffortInconclusive},
		{"an unlisted litellm class", "litellm.AuthenticationError: OpenAIException - " + observedEffortError, "", EffortInconclusive},
		{"a model group name that is a disqualifier word", observedEffortError + "\nReceived Model Group=my-key-group", "", EffortInconclusive},
		{"text before the shape", "request failed. " + observedEffortError + " trailing", "", EffortInconclusive},
		{"an empty list", "unsupported reasoning_effort value: 'medium', expected one of ()", "", EffortInconclusive},
	}
	runErrorCases(t, cases, len(errorShapes))
}

func TestEffortRejectionGrammar(t *testing.T) {
	cases := []errCase{
		{"reasoning.effort: unsupported value", "reasoning.effort: unsupported value", "", EffortRejected},
		{"quoted level is not supported", "reasoning_effort 'medium' is not supported", "", EffortRejected},
		{"quoted level is not supported for this model", "reasoning_effort 'medium' is not supported for this model", "", EffortRejected},
		{"the model does not support the parameter", "this model does not support the effort parameter", "", EffortRejected},
		{"extra inputs are not permitted", "output_config.effort: extra inputs are not permitted", "", EffortRejected},
		{"input should be a list", "effort: input should be 'low' or 'high'", "", EffortRejected},
		{"unsupported value for the field", "unsupported value 'medium' for reasoning_effort", "", EffortRejected},
		{"the structured message alone, with no param", "Unsupported value: 'medium' is not supported with this model.", "", EffortInconclusive},
		{"a leading subject", "the gateway does not support the reasoning.effort field", "", EffortRejected},
		{"must be one of", "reasoning_effort must be one of 'low', 'high'", "", EffortRejected},
		{"messages-side field", "output_config.effort: invalid value", "", EffortRejected},
		{"the level is not alone enough", "medium", "", EffortInconclusive},
		{"a level word alone", "unsupported value 'medium'", "", EffortInconclusive},
		{"two clauses, one carries the evidence", "bad request; reasoning.effort: unsupported value", "", EffortRejected},
		{"a newline ends a clause", "bad request\nreasoning.effort: unsupported value", "", EffortRejected},

		{"effort field with an invalid model", "reasoning_effort request has an invalid model", "", EffortInconclusive},
		{"effort invalid and model unsupported", "effort is invalid; model is unsupported", "", EffortInconclusive},
		{"api key invalid for effort requests", "API key invalid for reasoning_effort requests", "", EffortInconclusive},
		{"invalid model then check effort", "invalid model; check effort after selecting a supported model", "", EffortInconclusive},
		{"max_tokens invalid with level max", "max_tokens: invalid value", "max", EffortInconclusive},
		{"max_output_tokens invalid beside effort", "max_output_tokens: invalid value; reasoning.effort: unsupported value", "", EffortInconclusive},
		{"thinking.budget_tokens beside effort", "thinking.budget_tokens: must be one of 'a'; effort: invalid", "", EffortInconclusive},
		{"stream unsupported beside effort", "stream: unsupported; effort: invalid", "", EffortInconclusive},
		{"tools unsupported beside effort", "this model does not support the tools parameter; reasoning_effort is invalid", "", EffortInconclusive},
		{"a generic 400", "bad request", "", EffortInconclusive},
		{"an empty message", "", "", EffortInconclusive},
		{"quota and effort", "reasoning_effort is not supported; insufficient_quota", "", EffortInconclusive},
		{"rate and effort", "reasoning.effort: unsupported value; rate limit reached", "", EffortInconclusive},
		{"token and effort", "reasoning.effort: unsupported value; token expired", "", EffortInconclusive},
		{"permission and effort", "reasoning.effort: unsupported value; permissions missing", "", EffortInconclusive},
		{"forbidden and effort", "reasoning.effort: unsupported value; forbidden", "", EffortInconclusive},
		{"unauthorized and effort", "reasoning.effort: unsupported value; unauthorized", "", EffortInconclusive},
		{"x-api-key and effort", "reasoning.effort: unsupported value; x-api-key missing", "", EffortInconclusive},

		// another field's own error is not the effort's, whatever it goes on to name
		{"max_tokens invalid for the effort parameter", "max_tokens: invalid value for the effort parameter", "", EffortInconclusive},
		{"max_tokens is invalid for effort", "max_tokens is invalid for effort", "", EffortInconclusive},
		{"max_tokens is not supported for effort", "max_tokens is not supported for effort", "", EffortInconclusive},
		{"stream is not supported for effort", "stream is not supported for effort", "", EffortInconclusive},

		// the field may sit anywhere before the indicator and be quoted, bracketed, dotted or carry a value
		{"a leading article", "The max_tokens: invalid value for the effort parameter", "", EffortInconclusive},
		{"a leading article, no colon", "the max_tokens value is invalid for effort", "", EffortInconclusive},
		{"a stream with an article", "a stream is not supported for effort", "", EffortInconclusive},
		{"single-quoted field", "'max_tokens': invalid value for the effort parameter", "", EffortInconclusive},
		{"double-quoted field", `"max_tokens": invalid value for the effort parameter`, "", EffortInconclusive},
		{"backticked field", "`max_tokens`: invalid value for the effort parameter", "", EffortInconclusive},
		{"a doubled colon", "max_tokens:: invalid value for the effort parameter", "", EffortInconclusive},
		{"a parenthesised field", "(max_tokens) invalid value for the effort parameter", "", EffortInconclusive},
		{"a bracketed field", "[max_tokens] invalid value for the effort parameter", "", EffortInconclusive},
		{"an error: prefix", "error: max_tokens: invalid value for the effort parameter", "", EffortInconclusive},
		{"a request rejected prefix", "request rejected: max_tokens is invalid for effort", "", EffortInconclusive},
		{"a field label", "field max_tokens: invalid value for the effort parameter", "", EffortInconclusive},
		{"a parameter label", "parameter max_tokens: invalid value for the effort parameter", "", EffortInconclusive},
		{"a dotted path", "body.max_tokens: invalid value for the effort parameter", "", EffortInconclusive},
		{"a field with a value", "stream=true is not supported for effort", "", EffortInconclusive},
		{"the same with another level", "the max_tokens value is invalid for effort", "high", EffortInconclusive},
		{"a clause outside the grammar beside structured-style evidence", "reasoning.effort: unsupported value; max_tokens is invalid, see docs", "", EffortInconclusive},
		{"a later clause naming another subject", "reasoning.effort: unsupported value; Model: gpt-x is invalid", "", EffortInconclusive},

		// the same purpose form with no other field in front is the effort's own, and so is a direct object
		{"purpose form with no prefix", "invalid value for the effort parameter", "", EffortRejected},
		{"a model name before a direct object", "model gpt-x does not support the effort parameter", "", EffortRejected},
		{"a model name before a direct reasoning_effort", "Model o3-mini does not support reasoning_effort", "", EffortRejected},

		// a conflicting clause two or more clauses after the evidence is still seen
		{"a conflict two clauses after the evidence", "reasoning.effort: unsupported value; bad request; max_tokens: invalid value", "", EffortInconclusive},
		{"a conflict three clauses after the evidence", "reasoning.effort: unsupported value\nbad request\nsomething else; stream: unsupported", "", EffortInconclusive},

		// the direct-object form is the effort's own whatever model it names; `model` is the only exempt token
		{"this model, article a", "this model does not support a reasoning_effort parameter", "", EffortRejected},
		{"this model, article an", "this model does not support an effort parameter", "", EffortRejected},
		{"this model, the submitted level as filler", "this model does not support the 'medium' effort parameter", "", EffortRejected},

		// another field before the last indicator vetoes, even when the clause ends in a direct effort object
		{"tools then the model", "tools are not allowed and the model does not support reasoning_effort", "", EffortInconclusive},
		{"messages then the model", "messages are not allowed and the model does not support reasoning_effort", "", EffortInconclusive},
		{"max_tokens then the model", "max_tokens exceeds the limit and does not support reasoning_effort", "", EffortInconclusive},
		{"a field as the subject of a direct object", "stream does not support reasoning_effort", "", EffortInconclusive},
		{"max_tokens as the subject of a direct object", "max_tokens does not support the effort parameter", "", EffortInconclusive},
		{"a labelled subject of a direct object", "max_tokens: does not support the effort parameter", "", EffortInconclusive},
		{"a field refusal then the model's", "stream: not supported, and this model does not support the effort parameter", "", EffortInconclusive},
		{"a field invalid then the model's", "max_tokens: invalid, this model does not support the effort parameter", "", EffortInconclusive},
		{"a field invalid and the model's", "max_tokens is invalid and the model does not support reasoning_effort", "", EffortInconclusive},

		// the model exemption needs the direct match to be the clause's first indicator
		{"a model refusal before the model's", "the model is invalid and this model does not support the effort parameter", "", EffortInconclusive},
		{"a model refusal in the first indicator", "this model is not supported, and does not support the effort parameter", "", EffortInconclusive},

		// the purpose forms: given is not a direct object, so `model` keeps counting
		{"the model is invalid given the effort", "this model is invalid given the effort parameter", "", EffortInconclusive},
		{"the model is invalid for the effort", "this model is invalid for the effort parameter", "", EffortInconclusive},
		{"the model is invalid provided the effort", "this model is invalid provided the effort parameter", "", EffortInconclusive},
		// given after a field
		{"given after a labelled field", "max_tokens: invalid value given the effort parameter", "", EffortInconclusive},
		{"given after a bare field", "max_tokens is invalid given the effort parameter", "", EffortInconclusive},

		// the field is found whatever surrounds it
		{"curly single quotes", "\u2018max_tokens\u2019: invalid value for the effort parameter", "", EffortInconclusive},
		{"curly double quotes", "\u201cmax_tokens\u201d: invalid value for the effort parameter", "", EffortInconclusive},
		{"guillemets", "\u00abmax_tokens\u00bb invalid value for the effort parameter", "", EffortInconclusive},
		{"angle brackets", "<max_tokens> is invalid for effort", "", EffortInconclusive},
		{"asterisks", "*max_tokens* is invalid for effort", "", EffortInconclusive},
		{"a fullwidth colon", "max_tokens\uff1ainvalid value for the effort parameter", "", EffortInconclusive},
		{"a parenthesised value", "max_tokens(16) is invalid for effort", "", EffortInconclusive},
		{"a colon-separated value", "max_tokens:16 is invalid for effort", "", EffortInconclusive},
		{"an indexed body field", "body[max_tokens] is invalid for effort", "", EffortInconclusive},
		{"a dotted messages path", "messages.0.content: invalid value for the effort parameter", "", EffortInconclusive},
		{"a dotted tools path", "tools.0.input_schema: invalid value for the effort parameter", "", EffortInconclusive},
		{"a trailing dot", "max_tokens. is not supported for effort", "", EffortInconclusive},
		{"a quoted trailing colon", "'max_tokens:' is invalid for effort", "", EffortInconclusive},
		{"the last indicator decides", "unsupported max_tokens: invalid value for reasoning_effort", "", EffortInconclusive},
	}
	runErrorCases(t, cases, 2)
}

// A refusal whose object is another field vetoes the clause even with trailing words after the field,
// a value list holding the submitted level is no refusal of it, and a refusal of the Responses
// companion field reasoning.context is not an effort rejection.
func TestEffortRefusalObjectAndAllowedList(t *testing.T) {
	cases := []errCase{
		{"another field refused with trailing words", "reasoning.effort: invalid; unsupported max_output_tokens on this endpoint", "", EffortInconclusive},
		{"another field as the purpose object with trailing words", "reasoning_effort: invalid; invalid value for max_tokens on this endpoint", "", EffortInconclusive},
		{"the effort clause alone", "reasoning.effort: invalid", "", EffortRejected},
		{"an allowed list holding the submitted level", "allowed values 'medium' or 'high' for reasoning_effort", "", EffortInconclusive},
		{"an allowed list without the submitted level", "allowed values 'low' or 'high' for reasoning_effort", "", EffortInconclusive},
		{"a field label before an allowed list", "reasoning_effort: allowed values", "", EffortInconclusive},
		{"an allowed list for the field", "allowed values for reasoning_effort", "", EffortInconclusive},
		{"must be one of stays a refusal", "reasoning_effort must be one of 'low', 'high'", "", EffortRejected},
		{"a refusal of the companion field", "reasoning.context is invalid for the effort parameter", "", EffortInconclusive},
		{"a prefixed companion field", "body.reasoning.context: invalid value for the effort parameter", "", EffortInconclusive},
		{"must be one of holding the submitted level", "reasoning_effort must be one of 'medium', 'high'", "", EffortInconclusive},
		{"must be one of for the field holding the submitted level", "must be one of 'medium' or 'high' for reasoning_effort", "", EffortInconclusive},
		{"must be one of for the field without the submitted level", "must be one of 'low' or 'high' for reasoning_effort", "", EffortRejected},
	}
	runErrorCases(t, cases, 2)
}

// The field detector gives an effort field no way to read as a non-effort one: none of its dotted
// segments is in the non-effort list, so the detector needs no effort-field guard.
func TestEffortFieldsHaveNoNonEffortSegment(t *testing.T) {
	for _, f := range effortFields {
		if isOtherField(f) {
			t.Errorf("effort field %q reads as a non-effort field", f)
		}
	}
}

// An auth, key, quota or permission cause in the error's typed `code` or `type` is inconclusive on a
// 400 or 422, whatever the message says; the codes and types a real rejection carries are not.
func TestEffortAuthCauseInCodeOrType(t *testing.T) {
	const msg = "reasoning_effort is invalid"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai invalid_api_key code", `{"error":{"code":"invalid_api_key","param":null,"message":` + jsonString(msg) + `}}`, EffortInconclusive},
		{"anthropic authentication_error type", `{"type":"error","error":{"type":"authentication_error","message":` + jsonString(msg) + `}}`, EffortInconclusive},
		{"anthropic permission_error type", `{"type":"error","error":{"type":"permission_error","message":` + jsonString(msg) + `}}`, EffortInconclusive},
		{"anthropic rate_limit_error type", `{"type":"error","error":{"type":"rate_limit_error","message":` + jsonString(msg) + `}}`, EffortInconclusive},
		{"insufficient_quota code", `{"error":{"code":"insufficient_quota","param":null,"message":` + jsonString(msg) + `}}`, EffortInconclusive},
		{"auth code beside effort evidence", `{"error":{"code":"invalid_api_key","param":"reasoning.effort","message":"unsupported value"}}`, EffortInconclusive},
		{"auth type with no message", `{"error":{"type":"authentication_error","param":"reasoning.effort","code":"unsupported_value"}}`, EffortInconclusive},
		{"model_not_found code beside an effort phrase", `{"error":{"code":"model_not_found","param":null,"message":` + jsonString(msg) + `}}`, EffortInconclusive},
		{"not_found_error type beside an effort phrase", `{"type":"error","error":{"type":"not_found_error","message":` + jsonString(msg) + `}}`, EffortInconclusive},
		{"generic code with a model-not-found clause", `{"error":{"code":"400","param":null,"message":"Model not found. reasoning_effort: unsupported value"}}`, EffortInconclusive},
		{"generic code with a quoted model not found", `{"error":{"code":"400","param":null,"message":"model 'x-1' not found; reasoning_effort is invalid"}}`, EffortInconclusive},
		{"generic code with a model that does not support the effort parameter", `{"error":{"code":"400","param":null,"message":"this model does not support the effort parameter"}}`, EffortRejected},
		{"model_not_found code beside the observed F3 message", `{"error":{"code":"model_not_found","param":null,"message":` + jsonString(observedEffortError) + `}}`, EffortInconclusive},

		{"invalid_request_error type", `{"type":"error","error":{"type":"invalid_request_error","message":` + jsonString(msg) + `}}`, EffortRejected},
		{"string 400 code", `{"error":{"code":"400","param":null,"message":` + jsonString(msg) + `}}`, EffortRejected},
		{"unsupported_value code", `{"error":{"type":"invalid_request_error","code":"unsupported_value","param":"reasoning.effort","message":"bad"}}`, EffortRejected},
		{"unsupported_parameter code", `{"error":{"type":"invalid_request_error","code":"unsupported_parameter","param":"output_config.effort","message":"bad"}}`, EffortRejected},
		{"invalid_value code", `{"error":{"type":"invalid_request_error","code":"invalid_value","param":"reasoning.effort","message":"bad"}}`, EffortRejected},
	}
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, status := range []int{400, 422} {
			for _, c := range cases {
				t.Run(pr.name+"/"+strconv.Itoa(status)+"/"+c.name, func(t *testing.T) {
					res, reqs := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), reply{status: status, body: c.body})
					if len(reqs) != 3 || res.Effort != c.want {
						t.Fatalf("result = %+v, %d requests, want effort %q", res, len(reqs), c.want)
					}
				})
			}
		}
	}
}

// "tokens" (from max_tokens), "generate" and "accurate" are whole words that are not disqualifiers.
func TestEffortDisqualifiersAreWholeTokens(t *testing.T) {
	cases := []errCase{
		{"accurate and generate are fine", "reasoning.effort: unsupported value; cannot generate an accurate answer", "", EffortRejected},
		{"tokens is fine", "reasoning.effort: unsupported value; tokens are counted elsewhere", "", EffortRejected},
		{"the observed shape tokens", "OpenAIException - " + observedEffortError, "", EffortRejected},
		{"token alone vetoes", "reasoning.effort: unsupported value; token", "", EffortInconclusive},
		{"auth prefix vetoes", "reasoning.effort: unsupported value; authorise it", "", EffortInconclusive},
		{"credential prefix vetoes", "reasoning.effort: unsupported value; credentialed", "", EffortInconclusive},
	}
	runErrorCases(t, cases, 1)
}

type structuredCase struct {
	name  string
	param string // a JSON value
	code  string // a JSON value
	msg   string
	want  string
	level string
}

func TestEffortStructuredEvidence(t *testing.T) {
	cases := []structuredCase{
		{"reasoning.effort and unsupported_value", `"reasoning.effort"`, `"unsupported_value"`, "Unsupported value: 'medium' is not supported with this model.", EffortRejected, ""},
		{"output_config.effort and unsupported_parameter", `"output_config.effort"`, `"unsupported_parameter"`, "Unsupported parameter", EffortRejected, ""},
		{"reasoning.effort and invalid_value", `"reasoning.effort"`, `"invalid_value"`, "bad", EffortRejected, ""},
		{"a translated level still counts: the structured path has no level condition", `"reasoning.effort"`, `"unsupported_value"`, "Unsupported value: 'high' is not supported", EffortRejected, ""},
		{"effort param with a key-invalid message", `"reasoning.effort"`, `"unsupported_value"`, "Invalid API key provided", EffortInconclusive, ""},
		{"effort param with a rate message", `"reasoning.effort"`, `"unsupported_value"`, "rate limit", EffortInconclusive, ""},
		{"effort param with a conflicting field", `"reasoning.effort"`, `"unsupported_value"`, "max_tokens: invalid value", EffortInconclusive, ""},
		{"effort param with a conflicting field in a later clause", `"reasoning.effort"`, `"unsupported_value"`, "bad; something; max_tokens: invalid value", EffortInconclusive, ""},
		{"effort param with another code", `"reasoning.effort"`, `"invalid_api_key"`, "bad", EffortInconclusive, ""},
		{"effort param with a numeric code", `"reasoning.effort"`, `400`, "bad", EffortInconclusive, ""},
		{"effort param with no code", `"reasoning.effort"`, `null`, "bad", EffortInconclusive, ""},
		{"another param", `"max_tokens"`, `"unsupported_value"`, "bad", EffortInconclusive, ""},
		{"a non-string param", `["reasoning.effort"]`, `"unsupported_value"`, "bad", EffortInconclusive, ""},
		{"a leaf name is not a whole path", `"effort"`, `"unsupported_value"`, "bad", EffortInconclusive, ""},
		// LiteLLM's proxy sometimes sends the string "None" for a missing param: no veto, and no
		// structured evidence either, so the observed message decides.
		{"a None param string with the observed message", `"None"`, `"400"`, observedEffortError, EffortRejected, ""},
		{"a null param string with the observed message", `"null"`, `"400"`, observedEffortError, EffortRejected, ""},
		{"a padded mixed-case None param with the observed message", `"  NoNe "`, `"400"`, observedEffortError, EffortRejected, ""},
		{"a blank param with the observed message", `"   "`, `"400"`, observedEffortError, EffortRejected, ""},
		{"a None param with an unrelated message", `"None"`, `"400"`, "bad", EffortInconclusive, ""},
		{"a None param is no structured evidence", `"None"`, `"unsupported_value"`, "bad", EffortInconclusive, ""},
		{"a None param with a conflicting field", `"None"`, `"400"`, "max_tokens: " + observedEffortError, EffortInconclusive, ""},
	}
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, status := range []int{400, 422} {
			for _, c := range cases {
				t.Run(pr.name+"/"+strconv.Itoa(status)+"/"+c.name, func(t *testing.T) {
					body := `{"error":{"message":` + jsonString(c.msg) + `,"param":` + c.param + `,"code":` + c.code + `}}`
					res, reqs := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), reply{status: status, body: body})
					if len(reqs) != 3 || res.Effort != c.want {
						t.Fatalf("result = %+v, %d requests, want effort %q", res, len(reqs), c.want)
					}
				})
			}
		}
	}
}

// Structured evidence stands on its own: with no usable message there is no text to conflict with it.
func TestEffortStructuredEvidenceWithoutMessage(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"no message key", `{"error":{"param":"reasoning.effort","code":"unsupported_value"}}`, EffortRejected},
		{"message null", `{"error":{"message":null,"param":"output_config.effort","code":"unsupported_parameter"}}`, EffortRejected},
		{"message a number is malformed", `{"error":{"message":7,"param":"reasoning.effort","code":"invalid_value"}}`, EffortInconclusive},
		{"message an array is malformed", `{"error":{"message":[],"param":"reasoning.effort","code":"invalid_value"}}`, EffortInconclusive},
		{"message an object is malformed", `{"error":{"message":{},"param":"reasoning.effort","code":"invalid_value"}}`, EffortInconclusive},
		{"message a bool is malformed", `{"error":{"message":true,"param":"output_config.effort","code":"unsupported_value"}}`, EffortInconclusive},
		{"no message and a code that is not structured evidence", `{"error":{"param":"reasoning.effort","code":"400"}}`, EffortInconclusive},
		{"no message and another param", `{"error":{"param":"max_tokens","code":"unsupported_value"}}`, EffortInconclusive},
		{"no message and no param", `{"error":{"code":"unsupported_value"}}`, EffortInconclusive},
	}
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, status := range []int{400, 422} {
			for _, c := range cases {
				t.Run(pr.name+"/"+strconv.Itoa(status)+"/"+c.name, func(t *testing.T) {
					res, reqs := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), reply{status: status, body: c.body})
					if len(reqs) != 3 || res.Effort != c.want {
						t.Fatalf("result = %+v, %d requests, want effort %q", res, len(reqs), c.want)
					}
				})
			}
		}
	}
}

// A typed param that names another field vetoes the effort reading of the message. Effort aliases
// are effort fields for the veto but are not structured evidence.
func TestEffortConflictingTypedParam(t *testing.T) {
	const f3 = observedEffortError
	cases := []struct {
		name  string
		param string // a JSON value, or "" to omit the key
		code  string
		msg   string
		want  string
	}{
		{"param max_tokens with an effort-worded message", `"max_tokens"`, `"invalid_value"`, "invalid value for reasoning_effort", EffortInconclusive},
		{"param stream with an effort-worded message", `"stream"`, `"invalid_value"`, "invalid value for reasoning_effort", EffortInconclusive},
		{"param max_tokens with the observed F3 message", `"max_tokens"`, `"invalid_value"`, f3, EffortInconclusive},
		{"param nested max_tokens", `"body.max_tokens"`, `"invalid_value"`, "invalid value for reasoning_effort", EffortInconclusive},
		{"param max_tokens in other case with spaces", `"  Max_Tokens "`, `"invalid_value"`, "invalid value for reasoning_effort", EffortInconclusive},
		{"param an unknown field", `"foo"`, `"invalid_value"`, "invalid value for reasoning_effort", EffortInconclusive},
		{"param reasoning_effort with the observed F3 message", `"reasoning_effort"`, `"invalid_value"`, f3, EffortRejected},
		{"param effort with the observed F3 message", `"effort"`, `"invalid_value"`, f3, EffortRejected},
		{"param Reasoning_Effort padded with the observed F3 message", `" Reasoning_Effort "`, `null`, f3, EffortRejected},
		{"param reasoning.effort with an effort-worded message", `"reasoning.effort"`, `"invalid_value"`, "invalid value for reasoning_effort", EffortRejected},
		{"param null with the observed F3 message", `null`, `"invalid_value"`, f3, EffortRejected},
		{"param empty string with the observed F3 message", `""`, `"invalid_value"`, f3, EffortRejected},
		{"param absent with the observed F3 message", ``, `"invalid_value"`, f3, EffortRejected},
		{"param an array naming another field", `["max_tokens"]`, `"invalid_value"`, f3, EffortInconclusive},
		{"param a number", `7`, `"invalid_value"`, f3, EffortInconclusive},
		{"param an object", `{"name":"max_tokens"}`, `"invalid_value"`, f3, EffortInconclusive},
		{"param a bool", `true`, `"invalid_value"`, f3, EffortInconclusive},
		{"alias param is not structured evidence", `"reasoning_effort"`, `"unsupported_value"`, "bad", EffortInconclusive},
		{"leaf param is not structured evidence", `"effort"`, `"unsupported_value"`, "bad", EffortInconclusive},
	}
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, status := range []int{400, 422} {
			for _, c := range cases {
				t.Run(pr.name+"/"+strconv.Itoa(status)+"/"+c.name, func(t *testing.T) {
					body := `{"error":{"message":` + jsonString(c.msg)
					if c.param != "" {
						body += `,"param":` + c.param
					}
					body += `,"code":` + c.code + `}}`
					res, reqs := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), reply{status: status, body: body})
					if len(reqs) != 3 || res.Effort != c.want {
						t.Fatalf("result = %+v, %d requests, want effort %q", res, len(reqs), c.want)
					}
				})
			}
		}
	}
}

func TestEffortStatusAndBodyShapes(t *testing.T) {
	rejection := `{"error":{"message":"reasoning.effort: unsupported value","param":null,"code":"400"}}`
	pad := strings.Repeat("a", MaxProbeResponseBytes)
	cases := []struct {
		name string
		rep  reply
	}{
		{"401 with the rejection text", reply{status: 401, body: rejection}},
		{"403 with the rejection text", reply{status: 403, body: rejection}},
		{"404 with the rejection text", reply{status: 404, body: rejection}},
		{"429 with the rejection text", reply{status: 429, body: rejection}},
		{"500 with the rejection text", reply{status: 500, body: rejection}},
		{"503 with the rejection text", reply{status: 503, body: rejection}},
		{"400 without a body", reply{status: 400}},
		{"400 html", reply{status: 400, ctype: "text/html", body: htmlBody}},
		{"400 not json", reply{status: 400, body: "{not json"}},
		{"400 json null", reply{status: 400, body: "null"}},
		{"400 an array", reply{status: 400, body: "[" + rejection + "]"}},
		{"400 error is a string", reply{status: 400, body: `{"error":"reasoning.effort: unsupported value"}`}},
		{"400 error is null", reply{status: 400, body: `{"error":null}`}},
		{"400 message is a number", reply{status: 400, body: `{"error":{"message":7}}`}},
		{"400 message is null", reply{status: 400, body: `{"error":{"message":null}}`}},
		{"400 top-level message only", reply{status: 400, body: `{"message":"reasoning.effort: unsupported value"}`}},
		{"400 indicator past the cap", reply{status: 400, body: `{"error":{"message":"` + pad + ` reasoning.effort: unsupported value"}}`}},
		{"422 indicator past the cap", reply{status: 422, body: `{"error":{"message":"` + pad + `; reasoning.effort: unsupported value"}}`}},
		{"204", reply{status: 204}},
		{"302 with the rejection text", reply{status: 302, body: rejection, location: "/x"}},
	}
	g := newEffortGateway(t)
	for _, pr := range effortProtos {
		for _, c := range cases {
			t.Run(pr.name+"/"+c.name, func(t *testing.T) {
				res, reqs := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), c.rep)
				if len(reqs) != 3 || res.Effort != EffortInconclusive || res.EffortReason != "" {
					t.Fatalf("result = %+v, %d requests, want inconclusive", res, len(reqs))
				}
			})
		}
	}
	t.Run("a rejection just under the cap is still read", func(t *testing.T) {
		pad := strings.Repeat("a", MaxProbeResponseBytes-len(rejection)-40)
		body := `{"pad":"` + pad + `","error":{"message":"reasoning.effort: unsupported value","param":null,"code":"400"}}`
		if len(body) > MaxProbeResponseBytes {
			t.Fatalf("fixture is %d bytes", len(body))
		}
		for _, pr := range effortProtos {
			res, _ := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), reply{status: 400, body: body})
			if res.Effort != EffortRejected {
				t.Errorf("%s: effort = %q", pr.name, res.Effort)
			}
		}
	})
}

func TestEffortSuccessEnvelopeMessages(t *testing.T) {
	const ok = effortMessage
	replace := func(old, new string) string {
		if !strings.Contains(ok, old) {
			t.Fatalf("%q is not in the base body", old)
		}
		return strings.Replace(ok, old, new, 1)
	}
	blocks := func(b string) string { return replace(`[{"type":"text","text":"hi"}]`, b) }
	cases := []struct {
		name string
		body string
		want string
	}{
		{"valid", ok, EffortAccepted},
		{"stop_reason null", replace(`"end_turn"`, `null`), EffortAccepted},
		{"stop_reason max_tokens", replace(`"end_turn"`, `"max_tokens"`), EffortAccepted},
		{"empty content", blocks(`[]`), EffortAccepted},
		{"thinking block", blocks(`[{"type":"thinking","thinking":"hmm","signature":"s"},{"type":"text","text":"x"}]`), EffortAccepted},
		{"redacted_thinking block", blocks(`[{"type":"redacted_thinking","data":"zz"}]`), EffortAccepted},
		{"tool_use block", blocks(`[{"type":"tool_use","id":"t","name":"n","input":{}}]`), EffortAccepted},
		{"unknown block type with odd fields", blocks(`[{"type":"weird","id":5}]`), EffortAccepted},

		{"stop_reason missing", replace(`,"stop_reason":"end_turn"`, ``), EffortInconclusive},
		{"stop_reason a number", replace(`"end_turn"`, `7`), EffortInconclusive},
		{"stop_reason an object", replace(`"end_turn"`, `{}`), EffortInconclusive},
		{"id missing", replace(`"id":"msg_1",`, ``), EffortInconclusive},
		{"id null", replace(`"msg_1"`, `null`), EffortInconclusive},
		{"id a number", replace(`"msg_1"`, `1`), EffortInconclusive},
		{"model missing", replace(`"model":"corp-haiku",`, ``), EffortInconclusive},
		{"model null", replace(`"corp-haiku"`, `null`), EffortInconclusive},
		{"model a number", replace(`"corp-haiku"`, `3`), EffortInconclusive},
		{"type missing", replace(`"type":"message",`, ``), EffortInconclusive},
		{"type error", replace(`"type":"message"`, `"type":"error"`), EffortInconclusive},
		{"role user", replace(`"assistant"`, `"user"`), EffortInconclusive},
		{"role missing", replace(`"role":"assistant",`, ``), EffortInconclusive},
		{"content missing", replace(`"content":[{"type":"text","text":"hi"}],`, ``), EffortInconclusive},
		{"content null", blocks(`null`), EffortInconclusive},
		{"content a string", blocks(`"hi"`), EffortInconclusive},
		{"block a number", blocks(`[1]`), EffortInconclusive},
		{"block null", blocks(`[null]`), EffortInconclusive},
		{"block without a type", blocks(`[{}]`), EffortInconclusive},
		{"block type a number", blocks(`[{"type":7}]`), EffortInconclusive},
		{"text without text", blocks(`[{"type":"text"}]`), EffortInconclusive},
		{"text null", blocks(`[{"type":"text","text":null}]`), EffortInconclusive},
		{"text a number", blocks(`[{"type":"text","text":7}]`), EffortInconclusive},
		{"thinking without thinking", blocks(`[{"type":"thinking"}]`), EffortInconclusive},
		{"redacted_thinking without data", blocks(`[{"type":"redacted_thinking"}]`), EffortInconclusive},
		{"tool_use without id", blocks(`[{"type":"tool_use","name":"n","input":{}}]`), EffortInconclusive},
		{"tool_use without name", blocks(`[{"type":"tool_use","id":"t","input":{}}]`), EffortInconclusive},
		{"tool_use input missing", blocks(`[{"type":"tool_use","id":"t","name":"n"}]`), EffortInconclusive},
		{"tool_use input an array", blocks(`[{"type":"tool_use","id":"t","name":"n","input":[]}]`), EffortInconclusive},
		{"a good block beside a bad one", blocks(`[{"type":"text","text":"hi"},{"type":"text"}]`), EffortInconclusive},
		{"empty object", `{}`, EffortInconclusive},
		{"json null", `null`, EffortInconclusive},
		{"an array", `[` + ok + `]`, EffortInconclusive},
		{"an error body on 200", `{"type":"error","error":{"type":"api_error","message":"x"}}`, EffortInconclusive},
		{"html", htmlBody, EffortInconclusive},
		{"truncated", truncatedBody, EffortInconclusive},
		{"empty", ``, EffortInconclusive},
		{"oversized", strings.Replace(ok, `"hi"`, `"`+strings.Repeat("a", MaxProbeResponseBytes)+`"`, 1), EffortInconclusive},
		{"oversized but valid json", ok + strings.Repeat(" ", MaxProbeResponseBytes), EffortInconclusive},
	}
	runEnvelopeCases(t, effortProtos[0], cases)
}

func TestEffortSuccessEnvelopeResponses(t *testing.T) {
	const ok = effortRespOK
	replace := func(old, new string) string {
		if !strings.Contains(ok, old) {
			t.Fatalf("%q is not in the base body", old)
		}
		return strings.Replace(ok, old, new, 1)
	}
	output := func(items string) string {
		return replace(`[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]`, items)
	}
	status := func(s string) string { return replace(`"status":"completed"`, s) }
	cases := []struct {
		name string
		body string
		want string
	}{
		{"valid", ok, EffortAccepted},
		{"error null", replace(`"model"`, `"error":null,"model"`), EffortAccepted},
		{"budget-limited incomplete", status(`"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`), EffortAccepted},
		{"budget-limited incomplete with no output", strings.Replace(status(`"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`), `[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]`, `[]`, 1), EffortAccepted},
		{"reasoning item with a summary", output(`[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"t"}]},{"type":"message","role":"assistant","content":[]}]`), EffortAccepted},
		{"reasoning item with an empty summary", output(`[{"type":"reasoning","id":"rs_1","summary":[]}]`), EffortAccepted},
		{"function_call", output(`[{"type":"function_call","name":"n","arguments":"{}"}]`), EffortAccepted},
		{"unknown item type with odd fields", output(`[{"type":"web_search_call","id":5}]`), EffortAccepted},
		{"unknown content part type", output(`[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":5}]}]`), EffortAccepted},

		{"minimal object and empty output", `{"object":"response","output":[]}`, EffortInconclusive},
		{"id missing", replace(`"id":"resp_1",`, ``), EffortInconclusive},
		{"id a number", replace(`"resp_1"`, `7`), EffortInconclusive},
		{"object wrong", replace(`"object":"response"`, `"object":"chat.completion"`), EffortInconclusive},
		{"status missing", replace(`"status":"completed",`, ``), EffortInconclusive},
		{"status null", status(`"status":null`), EffortInconclusive},
		{"status failed", status(`"status":"failed"`), EffortInconclusive},
		{"status failed with an error", status(`"status":"failed","error":{"code":"x","message":"y"}`), EffortInconclusive},
		{"status in_progress", status(`"status":"in_progress"`), EffortInconclusive},
		{"status queued", status(`"status":"queued"`), EffortInconclusive},
		{"status cancelled", status(`"status":"cancelled"`), EffortInconclusive},
		{"completed with a non-null error", replace(`"model"`, `"error":{"message":"x"},"model"`), EffortInconclusive},
		{"incomplete without details", status(`"status":"incomplete"`), EffortInconclusive},
		{"incomplete with null details", status(`"status":"incomplete","incomplete_details":null`), EffortInconclusive},
		{"incomplete for content_filter", status(`"status":"incomplete","incomplete_details":{"reason":"content_filter"}`), EffortInconclusive},
		{"incomplete with a numeric reason", status(`"status":"incomplete","incomplete_details":{"reason":5}`), EffortInconclusive},
		{"incomplete with an empty reason", status(`"status":"incomplete","incomplete_details":{}`), EffortInconclusive},
		{"output empty", output(`[]`), EffortInconclusive},
		{"output missing", replace(`,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]`, ``), EffortInconclusive},
		{"output null", output(`null`), EffortInconclusive},
		{"output an object", output(`{}`), EffortInconclusive},
		{"item a number", output(`[1]`), EffortInconclusive},
		{"item null", output(`[null]`), EffortInconclusive},
		{"item without a type", output(`[{}]`), EffortInconclusive},
		{"item type a number", output(`[{"type":7}]`), EffortInconclusive},
		{"message role user", output(`[{"type":"message","role":"user","content":[]}]`), EffortInconclusive},
		{"message without content", output(`[{"type":"message","role":"assistant"}]`), EffortInconclusive},
		{"message content null", output(`[{"type":"message","role":"assistant","content":null}]`), EffortInconclusive},
		{"content part null", output(`[{"type":"message","role":"assistant","content":[null]}]`), EffortInconclusive},
		{"content part without a type", output(`[{"type":"message","role":"assistant","content":[{}]}]`), EffortInconclusive},
		{"output_text without text", output(`[{"type":"message","role":"assistant","content":[{"type":"output_text"}]}]`), EffortInconclusive},
		{"output_text with null text", output(`[{"type":"message","role":"assistant","content":[{"type":"output_text","text":null}]}]`), EffortInconclusive},
		{"reasoning without an id", output(`[{"type":"reasoning","summary":[]}]`), EffortInconclusive},
		{"reasoning without a summary", output(`[{"type":"reasoning","id":"rs_1"}]`), EffortInconclusive},
		{"reasoning summary null", output(`[{"type":"reasoning","id":"rs_1","summary":null}]`), EffortInconclusive},
		{"reasoning summary is [null]", output(`[{"type":"reasoning","id":"rs_1","summary":[null]}]`), EffortInconclusive},
		{"reasoning summary a string", output(`[{"type":"reasoning","id":"rs_1","summary":"x"}]`), EffortInconclusive},
		{"summary_text without text", output(`[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text"}]}]`), EffortInconclusive},
		{"function_call without a name", output(`[{"type":"function_call","arguments":"{}"}]`), EffortInconclusive},
		{"function_call without arguments", output(`[{"type":"function_call","name":"n"}]`), EffortInconclusive},
		{"function_call arguments a number", output(`[{"type":"function_call","name":"n","arguments":7}]`), EffortInconclusive},
		{"a good item beside a bad one", output(`[{"type":"message","role":"assistant","content":[]},{"type":"reasoning","id":"rs_1","summary":[null]}]`), EffortInconclusive},
		{"empty object", `{}`, EffortInconclusive},
		{"json null", `null`, EffortInconclusive},
		{"an error body on 200", `{"error":{"message":"x","code":"y"}}`, EffortInconclusive},
		{"html", htmlBody, EffortInconclusive},
		{"truncated", `{"id":"resp_1","object":"resp`, EffortInconclusive},
		{"oversized", replace(`"hi"`, `"`+strings.Repeat("a", MaxProbeResponseBytes)+`"`), EffortInconclusive},
		{"oversized but valid json", ok + strings.Repeat(" ", MaxProbeResponseBytes), EffortInconclusive},
	}
	runEnvelopeCases(t, effortProtos[1], cases)
}

func runEnvelopeCases(t *testing.T, pr effortProto, cases []struct {
	name string
	body string
	want string
}) {
	t.Helper()
	g := newEffortGateway(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, reqs := probeEffort(t, g, pr, "medium", pr.okAuth(), pr.okTool(), reply{status: 200, body: c.body})
			if len(reqs) != 3 || res.Effort != c.want || res.EffortReason != "" {
				t.Fatalf("result = %+v, %d requests, want effort %q", res, len(reqs), c.want)
			}
		})
	}
}
