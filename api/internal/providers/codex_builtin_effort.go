package providers

import "strings"

// CodexBuiltinEffortSlugsRuntime is the Codex runtime version CodexBuiltinEffortSlugs was captured from. It
// must equal CODEX_VERSION in agent/codex/codex-package.lock (TestCodexBuiltinEffortSlugsPinMatchesLock).
const CodexBuiltinEffortSlugsRuntime = "0.177.3"

// CodexBuiltinEffortSlugs are the model names the pinned Codex runtime resolves to a built-in catalog entry
// (sorted). For such a name Codex injects that entry's default reasoning effort when the caller sends none,
// so a model-map entry with effort off cannot use one (issue #5115). The agent keeps its own copy; both are
// checked against fixtures/provider-effort-wire/codex-builtin-slugs.json.
var CodexBuiltinEffortSlugs = []string{
	"codex-auto-review",
	"gpt-5.5",
	"gpt-5.6-luna",
	"gpt-5.6-sol",
	"gpt-5.6-terra",
	"gpt-6-astra",
	"gpt-6-luna",
	"gpt-6-sol",
	"gpt-6.1-sol",
	"gpt-6.1-terra",
	"gpt-6.2-astra",
	"gpt-6.2-sol",
	"gpt-6.3-astra",
	"gpt-daybreak-blue-latest",
	"gpt-daybreak-red-latest",
}

// CodexBuiltinEffortSlug reports the pinned slug a gateway model name may resolve to a Codex built-in entry
// for, and whether there is one. It is a deliberate superset of the runtime rule recorded in the fixture
// (slug prefix, optionally behind a single namespace segment): it matches, case-insensitively, when the whole
// name or any segment after a "/" starts with a pinned slug (the whole name is segment zero, so one loop over
// the "/"-separated segments covers both). Over-matching only refuses more names; it must never miss one the
// runtime injects effort for.
func CodexBuiltinEffortSlug(model string) (string, bool) {
	segments := strings.Split(strings.ToLower(model), "/")
	for _, seg := range segments {
		for _, slug := range CodexBuiltinEffortSlugs {
			if strings.HasPrefix(seg, slug) {
				return slug, true
			}
		}
	}
	return "", false
}
