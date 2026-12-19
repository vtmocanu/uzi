# Provider effort wire fixture

`wire.json` pins which effort fields the real, pinned harnesses send to a provider gateway at each
effort level. The provider Test effort check (issue #5112) builds its effort request from it, so a
gateway is tested with the fields a real run would send.

The fixture stores an allowlisted projection of one captured request per protocol and level. It never
stores a raw header or body.

## Captures

Two tests drive the real harness against a loopback gateway, project the first matching request and
assert it equals this fixture. Neither rewrites it.

| Protocol | Harness (pinned) | Capture test |
|---|---|---|
| `anthropic_messages` | Claude Agent SDK 0.3.346 with CLI 2.1.346, driven through `query()` with the provider-mode env `buildSdkEnv` builds, `options.effort` set to the level, `options.model` the haiku slot | `agent/test/provider-effort-wire.integration.test.ts` (both auth styles; the projection must be identical across them) |
| `openai_responses` | Codex app-server 0.177.3 (`agent/codex/codex-package.lock`), run through `CodexExecutor` with a provider execution authority; the level enters as the claim's `config.default_effort`, which the executor sends as `turn/start` `effort` | `e2e/codex-m4/provider-effort-wire.test.ts` |

Both tests share the projection and positive-control code in `agent/test/provider-effort-wire-capture.ts`.

`captured_with` records the versions captured. The Claude test fails if the installed SDK version or the CLI
version in the request's user-agent differs; the Codex test fails if the locked Codex version differs.
A pin bump therefore turns a test red until this file is re-captured and edited by hand.

## Projection rules

For each level the capture records:

- **`effort_fields`**: dotted path to JSON string value of every effort-bearing field. A field is a property of
  the request body, found by walking nested objects (arrays are not entered: `messages`, `tools` and `input`
  carry prompt and tool content), whose key contains `effort`. Claude sends `output_config.effort`;
  Codex sends `reasoning.effort`. Both send the level verbatim, so the level names map one to one.
- **`companion_body`**: Claude records `thinking.type`. `thinking.display` is ignored (a display preference the CLI
  itself drops when it retries) and `context_management` is not effort-related. Any other `thinking` member,
  `thinking.budget_tokens` included, fails the capture instead of being dropped, because it would raise the
  probe's minimum output budget (see Composed budget). Codex records every other member of the `reasoning`
  object (`context`), so a new member, a budget included, differs from the fixture.
- **`companion_headers`**: only `anthropic-beta`, projected to the tokens starting with `effort-`. The key is
  present only when the request carries that header. Any other request header whose name contains `effort` or
  `reasoning` fails the capture. Every other transport header is ignored.
- **`budget`**: the output-budget field the harness sent (`max_tokens` for Claude, `max_output_tokens` for Codex)
  with its value, or `null` when none is sent. Any other top-level body member whose name contains `budget` or
  `tokens` fails the capture.

## Composed budget

The provider Test effort check composes its own output budget; it does not reuse the harness's `budget` above.

| Protocol | Field | Composed value | Why |
|---|---|---|---|
| `anthropic_messages` | `max_tokens` | 16 | no `thinking.budget_tokens` is sent |
| `openai_responses` | `max_output_tokens` | 64 | no budget field is sent (`budget` is `null`) |

A `thinking.budget_tokens` (Messages) or any budget field (Responses) appearing in a capture means these
values must be revisited: the Messages minimum output budget rises with `thinking.budget_tokens` (the plan's
Decision 11). That is why the capture fails on one rather than matching the fixture.

A capture fails, and writes nothing, when:

- an otherwise matching request carries no effort field;
- an effort field is not a JSON string;
- the request carries a budget-bearing member the projection does not record (`thinking.budget_tokens` or any
  other unknown `thinking` member);
- the harness raises an error naming effort before it sends: the Claude capture keeps a bounded, sanitised
  diagnostic of the harness error (message and last 500 characters of stderr, control characters stripped, the
  key redacted) and, when no request meets the positive control and the diagnostic contains `effort`, fails with
  "harness refused effort level <level> before sending (decision 9 contingency)"; without `effort` it fails as
  "no request met the positive control". Either way no fixture entry is produced;
- an unprojected header carries effort semantics.

Those cases are material changes to what the effort check can send. They are reported, not worked around.

## Positive control

A projection is taken only from a request that meets every condition below; no such request (a timeout, a
provisioning failure, a missing request) fails the capture.

- It hits the gateway's messages or responses path.
- It carries the synthetic key in the credential header of the auth style:
  - Claude bearer: `authorization: Bearer <key>` and no `x-api-key`;
  - Claude `x_api_key`: `x-api-key: <key>` and no `authorization`;
  - Codex: bearer.
- Its `content-type` is JSON.
- It names the probe's mapped model: the haiku slot's id for Claude, the map's `default` id for Codex.
- Its prompt text contains a unique per-level marker.

The credential and content-type are checked but never stored.

## What the capture observed

Claude (CLI 2.1.346), first request at every level:

- Request body keys: `model`, `messages`, `system`, `tools`, `metadata`, `max_tokens`, `thinking`,
  `context_management`, `output_config`, `stream`.
- `max_tokens` is `32000` at every level. `thinking` is `{"type":"adaptive","display":"updates"}`; no
  `thinking.budget_tokens` is sent. After a gateway error the CLI retries without `display`.
- The `anthropic-beta` list carries `effort-2025-11-24` at every level.

Codex (app-server 0.177.3), first request at every level:

- The HTTP loopback capture received only `POST /v1/responses` traffic.
- Request body keys: `model`, `stream`, `input`, `tool_choice`, `parallel_tool_calls`, `reasoning`, `store`,
  `include`, `prompt_cache_key`, `text`, `client_metadata`.
- `reasoning` is `{"effort":"<level>","context":"all_turns"}`; no `reasoning.summary` is sent.
- No `max_output_tokens` (or any other output-budget field) is sent, so `budget` is `null`.
- `client_metadata["x-codex-turn-metadata"]` is a JSON string whose content repeats the level as
  `reasoning_effort`. It is telemetry inside a string value, not a request parameter, and is deliberately not
  projected.

## Updating

Run both capture tests after a pin bump. A red test prints the projection it observed; review it, edit
`wire.json` by hand and rerun. Anything that consumes this fixture must be updated with it.

## Codex built-in slugs (issue #5115)

`codex-builtin-slugs.json` pins which gateway model names the pinned Codex runtime (`codex_version`,
`agent/codex/codex-package.lock`) resolves to a built-in model entry. For such a name Codex injects that
entry's default `reasoning.effort` into the request when the caller sends no effort, so a custom-provider
model-map entry that must send no effort (`off`) cannot use one. The Go validator and the agent worker both
test against this file.

- **`slugs`**: every model the runtime catalog lists. Captured by driving `codex app-server` with no
  `model_catalog_json` and calling `model/list` with `includeHidden: true`, following `nextCursor` until it is
  null (page size 5, three pages, 14 models; hidden entries are included). Each entry carries a default
  reasoning effort. The list equals the catalog extracted from the binary.
- **`match`**: the name-lookup rule, `slug_prefix_namespaced`. A name resolves to a built-in entry when the
  name starts with a slug, or when the name has the form `<ns>/<rest>` and `<rest>` starts with a slug. `<ns>`
  is one or more of `A-Za-z0-9_-`, and `<rest>` contains no `/`. The comparison is case sensitive and no
  trimming is done (a trailing space or newline still matches, a leading space does not). No slug is a
  prefix of another, so longest-prefix and any-prefix give the same answer for this catalog.
- **`observed`**: names sent through a custom provider config (the shape `buildCodexProviderConfigToml` writes),
  as the thread model with no `turn/start` effort, against a loopback Responses server. `effort_injected` is
  whether the request carried `reasoning.effort`. An unknown name sends `reasoning: {"summary":"auto"}` only.
  A matcher built from `slugs` and `match` must agree with every row.

A Codex bump (`agent/codex/codex-package.lock`) requires re-capturing this file: re-list the catalog, re-run
the wire check for the `observed` names and edit the file by hand.
