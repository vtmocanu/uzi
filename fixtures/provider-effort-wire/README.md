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
| `anthropic_messages` | Claude Agent SDK 0.3.332 with CLI 2.1.332, driven through `query()` with the provider-mode env `buildSdkEnv` builds, `options.effort` set to the level, `options.model` the haiku slot | `agent/test/provider-effort-wire.integration.test.ts` (both auth styles; the projection must be identical across them) |
| `openai_responses` | Codex app-server 0.172.0 (`agent/codex/codex-package.lock`), run through `CodexExecutor` with a provider execution authority; the level enters as the claim's `config.default_effort`, which the executor sends as `turn/start` `effort` | `e2e/codex-m4/provider-effort-wire.test.ts` |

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
- **`companion_body`**: Claude records `thinking.type` only (`thinking.display` is a display preference the CLI itself
  drops when it retries, and `context_management` is not effort-related). Codex records the other members of
  the `reasoning` object (`context`).
- **`companion_headers`**: only `anthropic-beta`, projected to the tokens starting with `effort-`. The key is
  present only when the request carries that header. Any other request header whose name contains `effort` or
  `reasoning` fails the capture. Every other transport header is ignored.
- **`budget`**: the output-budget field the harness sent (`max_tokens` for Claude, `max_output_tokens` for Codex)
  with its value, or `null` when none is sent.

A capture fails, and writes nothing, when:

- an otherwise matching request carries no effort field;
- an effort field is not a JSON string;
- the harness raises an error naming effort before it sends;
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

Claude (CLI 2.1.332), first request at every level:

- Request body keys: `model`, `messages`, `system`, `tools`, `metadata`, `max_tokens`, `thinking`,
  `context_management`, `output_config`, `stream`.
- `max_tokens` is `32000` at every level. `thinking` is `{"type":"adaptive","display":"updates"}`; no
  `thinking.budget_tokens` is sent. After a gateway error the CLI retries without `display`.
- The `anthropic-beta` list carries `effort-2025-11-24` at every level.

Codex (app-server 0.172.0), first request at every level:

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
