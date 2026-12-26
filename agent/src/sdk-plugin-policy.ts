import type { Options as SdkOptions } from "@anthropic-ai/claude-agent-sdk";

/** Inline settings only: a settings file cannot be merged without loading another source. */
type InlineSettings = Exclude<NonNullable<SdkOptions["settings"]>, string>;

/** Vendor builtins are explicit runtime configuration, independent of settingSources/plugins. */
const DISABLED_BUILTINS = { "cc-plugin-privacy@builtin": false } as const;
const DISABLED_ISOLATED_BUILTINS = {
  "agents-md@builtin": false,
  "cc-plugin-plugin-authoring@builtin": false,
  // CLI 2.1.337 (SDK 0.3.337) loads this builtin by default; an isolated init admits only the lane's expected plugins.
  "cc-plugin-verbs@builtin": false,
  // CLI 2.1.358 (SDK 0.3.358) loads both builtins by default.
  "cc-plugin-flag-gate@builtin": false,
  "cc-plugin-flag@builtin": false,
} as const;

/**
 * Preserve caller settings while making the worker's builtin denials authoritative.
 * Every builder pins `settingsDelivery: "argv"` beside these settings (#5231), so they reach the CLI on
 * its command line, readable by other users of the machine: they must never carry a secret.
 */
export function claudeSdkSettings(settings: SdkOptions["settings"] = {}, isolated = false): InlineSettings {
  if (typeof settings === "string") throw new Error("Claude SDK settings must be inline to enforce builtin plugin denials");
  return {
    ...settings,
    enabledPlugins: {
      ...settings.enabledPlugins,
      ...(isolated ? DISABLED_ISOLATED_BUILTINS : {}),
      ...DISABLED_BUILTINS,
    },
  };
}
