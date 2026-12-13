// Issue #5115 (O1): the Codex built-in model slugs for which the pinned runtime injects its own
// default reasoning effort, so a provider model-map entry with `effort: "off"` cannot be honoured
// for a gateway model of that name. This is the agent copy of the api set
// (providers.CodexBuiltinEffortSlugs); fixtures/provider-effort-wire/codex-builtin-slugs.json is the
// shared capture both copies are tested against. The set is tied to one runtime version: a bump of
// agent/codex/codex-package.lock must re-capture the fixture and update both copies.

/** The pinned Codex runtime version this slug set was captured with. */
export const CODEX_BUILTIN_EFFORT_SLUGS_RUNTIME = "0.177.3";

/** The built-in slugs whose catalog row carries a default reasoning level. */
export const CODEX_BUILTIN_EFFORT_SLUGS: readonly string[] = [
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
];

/**
 * The pinned slug whose built-in default effort a gateway model name may receive, or undefined when
 * there is none. Deliberately conservative (it may over-match the runtime's own namespaced prefix
 * rule): matches when, compared case-insensitively, the whole name or any segment after a "/" starts
 * with a pinned slug.
 */
export function codexBuiltinEffortSlug(model: string): string | undefined {
  for (const segment of model.toLowerCase().split("/")) {
    const slug = CODEX_BUILTIN_EFFORT_SLUGS.find(candidate => segment.startsWith(candidate));
    if (slug !== undefined) return slug;
  }
  return undefined;
}
