---
title: Model providers
order: 44
audience: user
---

# Model providers

A **model provider** is a named gateway (a company LLM proxy, for example) that you register
with its own API key and a map from an engine's model names to the gateway's models. A
**Claude** provider is Anthropic-compatible; a **Codex** provider is Responses-compatible
(OpenAI Responses protocol, Bearer auth). Settings has a **Custom providers** card for them,
and `uzi provider` covers the same ground from a terminal. Most of this page applies to both
engines; [Use a provider as your Codex source](#use-a-provider-as-your-codex-source) lists
what differs.

> **Runs through a provider are active, and the Claude CLI follows gateway redirects.** The
> pinned Claude CLI follows HTTP redirects from a gateway. A gateway that answers with a redirect
> can make the CLI re-send your key to another path on the same host under **both** auth styles,
> and re-send the request body (your prompts, plus code and tool output the agent read) to any
> host the redirect names. With `x_api_key` auth the key can also go to another host; Bearer auth
> drops the `Authorization` header across hosts. The owner accepted this risk on 2026-11-19 and
> parked the loopback relay that would remove it. The operator allowlist
> (`UZI_PROVIDER_ALLOWED_BASE_URLS`) is therefore the **only control** on where provider traffic
> starts: allowlist only gateways you trust not to redirect, and prefer Bearer auth, which limits
> cross-host key exposure.
>
> **Codex providers carry the same accepted risk.** The pinned Codex runtime follows redirects
> too, and can forward request bodies (your prompts, plus code and tool output) and the Bearer
> header beyond the approved URL. The allowlist is admission control, not confinement; the Test
> probe refuses redirects, the runtime does not (owner decision, 2026-11-19). The runtime also
> puts no byte limit on the model responses it reads from the gateway (HTTP bodies and SSE
> streams), so a hostile or broken gateway can exhaust that worker's memory and interrupt your concurrent
> runs on it (owner decision, 2026-11-22; limiter parked as #4600). Allowlist only gateways you
> trust. See [ADR-4320](../adr/4320-custom-model-providers.md#codex-engine-prd-4323-2026-11-23).
>
> Two operational notes. A worker image that predates providers never claims a provider run:
> the run stays queued with "no worker that supports model providers is online" until the worker
> is updated. And uzi blocks any push to the forge, including checkpoints, whose commits contain
> your provider key, so work that carries it stays on the worker and the run does not push it
> (`push_secret_blocked` / `secret_remediation_pending`). A held checkpoint says so on the run's
> activity feed, for example `checkpoint publish skipped: secret_remediation_pending
> (finding_on_source: exact-value match of the provider key, commit 1a2b3c4d5e6f)`: the reason
> class, that your key matched, and the commit (with a qualifier when it may not be the commit
> that added the key), never the key or a path. A scan that could not finish reads
> `(proof_unavailable)`; see [Publication withheld](./run-health.md#publication-withheld). Details:
> [ADR-4320](../adr/4320-custom-model-providers.md#known-accepted-limit-the-cli-follows-redirects-activated-without-the-relay).

## Which URLs you can use

Your operator decides where providers may point, with `UZI_PROVIDER_ALLOWED_BASE_URLS`
(see [Configuration](./configuration.md) for the operator side). A provider's base URL must
equal one entry **exactly, path included**, for example `https://gw.example.com/anthropic`.
Nothing is matched by host or prefix. The Settings form offers the allowed URLs to pick from,
and `uzi provider list --json` prints them as `allowed_base_urls`. If your operator has not
set the list, the feature is off: Settings says so, and `uzi provider list` prints a message
instead of a table. A Codex provider's URL is the one the Responses requests are sent under
(Test posts to `<base_url>/responses`), for example `https://gw.example.com/openai`.

## Create a provider

In Settings, open **Custom providers** and add one, or from the CLI:

```sh
uzi provider create --name corp-gw \
  --base-url https://gw.example.com/anthropic \
  --model haiku=corp-haiku:200000 \
  --model sonnet=corp-sonnet:200000
```

- **Engine.** `--engine claude` (the default) or `--engine codex`. The rest of this list is the
  Claude form; a Codex provider differs as described under
  [Use a provider as your Codex source](#use-a-provider-as-your-codex-source).
- **Name.** Unique among your providers, ignoring case. You can have up to 20, retired ones
  included.
- **Auth style.** `bearer` (the default) sends the key as a bearer token; `x_api_key` sends it
  in the `x-api-key` header. Use whichever your gateway expects. A Codex provider is Bearer only.
- **Model map.** `--model alias=model[:context_window]`, repeatable, with `alias` one of
  `haiku`, `sonnet`, `opus` or `fable`. **`haiku` is required**: Claude's background calls use
  the small/fast slot, which is `haiku`. Set `context_window` to the gateway model's real
  window.
  - **Default.** With no `context_window` on any mapped model, uzi assumes 200k tokens. The
    worker sets that value itself; the Claude CLI's own default for an unrecognized model name
    is now 1M (Claude Code 2.1.325), which would compact far too late on a smaller model.
  - **Configured windows.** The window is process-wide: the smallest `context_window` across
    all mapped models applies to the whole run, to the lead and to subagents alike. The CLI
    auto-compacts about 30k tokens below the window (measured: 50000 compacts at 20k, 400000 at
    370k).
  - **Partly configured map.** If only some models carry a `context_window`, the smallest
    explicit one applies to every model, including those you left blank. This is a known
    limitation.
  - **Measured exceptions.** Measured at Claude Code 2.1.325, the configured window was
    enforced for `corp-sonnet`, `claude-corp-custom` and `corp-claude-x`. It was **not
    honoured** for `claude-sonnet-4-5` and `us.anthropic.claude-sonnet-4-5`, with a configured
    window or with uzi's 200k default: no compaction was seen up to 605k reported tokens. The
    CLI logged no unrecognized-model warning for those ids, so it appears to recognize them; we
    record what was seen, not which window it applied, and other names the CLI recognizes as
    Anthropic models may behave the same. (The Claude Code 2.1.325 changelog says the setting
    now also applies to unrecognized ids starting with `claude-`, which matches
    `claude-corp-custom` being enforced there but not at 2.1.319.) The web form and
    `uzi provider create`/`edit` show a caveat for any model name containing "claude".
- **Effort (optional).** `--model-effort alias=LEVEL|off`, repeatable, pins a reasoning effort
  level or turns effort off for one mapped model. The alias must also be given with `--model`.
  See [Per-model reasoning effort](#per-model-reasoning-effort).

## Per-model reasoning effort

Each model-map entry can carry an optional **effort**: `low`, `medium`, `high`, `xhigh`, `max` or
`off`. An entry with none (**Not set**) changes nothing: the run's own effort applies, as before.
It works on Claude and Codex providers, and on your own, admin-shared and organization-funded
definitions. Set it with the per-model effort select on the Settings provider form and on
**Admin → Shared providers** (**Not set**, the five levels, or **off (send no effort)**), with
`--model-effort` on `uzi provider create` and `edit` ([CLI](./cli.md#model-providers-uzi-provider)),
or as `effort` on a model-map entry in the API. It is stored in the provider revision's model map,
so existing providers need no data migration; an edit creates a new revision for later runs and
older runs keep theirs ([What a run keeps](#what-a-run-keeps)).

- **What the API accepts.** Exactly those six strings. An empty string, `null`, a non-string, any
  other value and a key that is not spelled `effort` (for example `Effort`) are refused rather than
  ignored. Entries whose gateway models are equal, compared without regard to case, must agree on
  `off`: both or neither. A name cannot be both off and not off, because the Claude CLI applies it
  per gateway model name.
- **Precedence, per model call.**
  - **`off`** sends no reasoning effort for that model, whatever was requested: a run override, a
    template pin and your saved preference are all suppressed.
  - **A level** replaces only uzi's own built-in default: medium for the lead, high for cross-check
    and grading, low for the Codex summary and Now passes, and the passes that sent no effort
    before. Every explicit choice still wins over it: a run override, a template pin,
    an eval candidate pin, an explicit reviewer effort, your account's effort level and your
    account's **Runtime default**.
  - Each model call resolves against the entry of the model it uses, so a subagent on another
    mapped model follows that model's entry, not the lead's.
- **On the wire (Claude).** For an `off` model the Claude CLI sends no `output_config.effort` and
  no effort beta header. The worker does this through the CLI's model-capabilities setting for that
  gateway model, which a provisioned or user environment variable cannot add to or clear.
- **On the wire (Codex).** For an `off` model the request carries no `reasoning.effort`. It can
  still carry a `reasoning` object with other members, such as `summary`: the pinned runtime sends
  one, and uzi does not try to remove it (owner decision).
- **Codex built-in model names cannot be `off`.** The pinned Codex runtime applies its own default
  effort to a model name it recognizes as one of its built-in models, even when the request names
  none, so `off` could not be honoured. Saving `off` for such a gateway model on a Codex provider is
  refused: `effort off is not supported for gateway model "<name>": the Codex runtime applies its
  own default effort to built-in model "<slug>"`. The match is deliberately broad: without regard to
  case, the whole name or any segment after a `/` starts with a built-in slug, so `corp/gpt-6-astra`
  and `gpt-6-astra-mini` are both refused. A level on such a name is allowed. The slugs are
  `codex-auto-review`, `gpt-5.5`, `gpt-5.6-luna`, `gpt-5.6-sol`, `gpt-5.6-terra`, `gpt-6-astra`,
  `gpt-6-luna`, `gpt-6-sol`, `gpt-6.1-sol`, `gpt-6.1-terra`, `gpt-6.2-astra`, `gpt-6.2-sol`,
  `gpt-6.3-astra`, `gpt-daybreak-blue-latest` and `gpt-daybreak-red-latest`, pinned to the Codex
  runtime version in
  `agent/codex/codex-package.lock` (0.177.3); a runtime bump re-captures them. A worker also refuses
  a claim whose map holds such an entry (`provider_effort_off_unenforceable`) before sending anything.
- **Never silent.** When `off` replaced a level that was requested (or uzi's built-in default), or a
  mapped level replaced the built-in default, the run gets a status message, for example `provider
  model "corp-haiku" is mapped with effort off: no reasoning effort sent (requested high)` or
  `provider model "corp-haiku" maps effort low: it replaces medium (uzi default)`. It appears in the
  run's activity on the web run page and in `uzi run logs <run-id>`, once per claim for each model
  and outcome (a resumed run is a new claim and says it again). The run's effort view (the run
  page, `uzi run get`, `uzi run lead-config`) shows `configured: effort off for this provider model
  (requested high, this run)` apart from what the runtime reported, so a runtime that still reports
  a level stays visible beside it. The `configured` line records the provider revision's setting, not
  what the gateway received.
- **Worker capability.** A run, chat, judge, job, eval trial or grade, or cross-check whose frozen
  provider revision has any `effort` key, of any value, is placed and delivered only to a worker
  advertising `provider_model_effort_v1`. See [Operators: per-model effort rollout](#operators-per-model-effort-rollout).

### Operators: per-model effort rollout

- **Capability.** Every worker image that carries this feature advertises `provider_model_effort_v1`
  unconditionally. The api offers work bound to a provider revision with any `effort` key (whatever
  its value) only to a worker advertising it, and checks it three times: at placement, at claim
  assembly before the provider key is opened, and again at final delivery under the worker's row
  lock. Work that no online worker can take stays queued, and its health reads "no online worker
  supports per-model provider effort". That reason appears only when workers that meet the ordinary
  provider requirements exist but none advertises the capability; a fleet missing more keeps the
  other reasons ("no worker that supports model providers is online" and the like).
- **Enable it only after every API replica is upgraded.** There is no feature flag. An API
  replica that predates this change does not know the `effort` key or the capability, so it does not
  gate claiming or delivery on it. Save an `effort` on a provider (Settings, `--model-effort` or the API) only
  once no old replica is serving. The api rolls before the workers; effort-bearing work waits for an
  upgraded worker.
- **A pinned ephemeral job image without the capability fails the job.** A provider job whose
  revision has an `effort` key, run on a run-bound ephemeral worker that registered without
  `provider_model_effort_v1` (an old pinned image), fails with `no_job_capable_worker` and the worker
  is removed. This is accepted: update the pinned image, or take the `effort` keys off the provider.
- **Before rolling an API image back past this change, drain first.** Drain the affected runs and
  account for queued and resumable runs bound to effort-bearing revisions: an older version ignores
  the `effort` key, so a model mapped `off` would get an effort again. If those models must keep
  `off`, roll forward instead. The migration's Down (`00614_provider_model_effort_capability.sql`
  restores the previous placement function, then drops its helper) must run only with the API
  stopped or the older image serving: the current image re-applies the migration at boot, and its
  claim and count queries call the helper.
- **Evals keep their own decision.** Whether a trial's or grade's effort is uzi's built-in default,
  and so open to a mapped level, is frozen when the eval's settings are frozen. A later change to
  the provider's revision does not alter an existing eval's decision.
- **A delivery can occasionally be delayed.** The final-delivery check reads the worker's
  capabilities under a lock it does not wait for. When a concurrent write to that worker's row (a
  heartbeat, for example) holds it, the delivery is retried a few times; if every try misses, nothing
  is delivered and the claim is picked up again by the existing sweep of claims that never started.
  The cost is a short delay: the claim is not delivered to a worker without the capability.
- **A registration that drops the capability between placement and delivery** (an older image
  replacing the worker) sends a run or a chat back to the queue with nothing delivered. An eval trial
  cannot be re-queued, so it ends, and an eval grade settles as reviewer unavailable.

## The key

The API key is added in the web Settings only. It is 16 to 4096 printable ASCII characters,
stored encrypted, and **never shown again** once saved: you can replace or remove it, not read
it back. The CLI has no key verb and no flag that accepts one, so a stolen CLI token cannot
mint or swap a credential. A provider without a key cannot be tested or used. Changing a
provider's base URL or auth style, and deleting a provider, are web-only for the same reason.

**Cross-check is stricter about the key's shape.** A provider-bound plan or code cross-check
(Claude or Codex checker) refuses to run when the key is made only of number characters (digits,
`.`, `e`, `E`, `+`, `-`) or holds any of `"` `\` `,` `:` `[` `]` `{` `}`. It does so before any
model or gateway request. The check is unavailable, with the diagnostic `provider_key_shape` on
the checker run. A key like that could be written across several JSON tokens or re-encoded
when JSON is stored, so the worker could not show that it stayed out of the results.
See [Cross-check on a Claude provider](#cross-check-on-a-claude-provider).

**Organization-funded Codex eval claims apply the same shape rule (D38).** A key with either
shape is excluded from a Codex organization-funded trial or grade claim before credential delivery.
Admins can still save and Test it. The eval restriction applies at claim and leaves per-user eval
keys and Claude evals under their existing rules. Claude organization-funded grades keep per-string
redaction without the Codex output guard, an accepted residual (ADR-4324, "Accepted residual:
Claude organization-funded grading"). Replace the organization key with one that
passes the shape rule before using it for a Codex eval. See
[Use an organization-funded provider](./evals.md#use-an-organization-funded-provider).

**Settings and `uzi provider test` warn about that shape.** Saving a key (Settings) or testing it
(Settings, `uzi provider test`) shows a warning with a fixed reason when up-to-date workers would
refuse cross-check with it: the key holds one of those characters (`structural_character`) or is
made only of number characters (`number_only`). Saving and testing stay available. Ordinary runs, judges, and supported jobs and chat still accept
these shapes. The warning is not stored, so a later list or GET does not show it, and
no part of the key is ever shown. The warning describes the rule up-to-date workers apply: Codex
checker workers released before this rule do not enforce it until they are upgraded, and a
provider-bound Claude checker already needs an upgraded worker (both under **Worker capability and
rollout** in [Cross-check on a Claude provider](#cross-check-on-a-claude-provider)). No warning is
not a promise that cross-check will accept the key: only these two shapes are advised, and the
other refusals are in [Provider-bound checks and your
key](./cross-check.md#provider-bound-checks-and-your-key).

`uzi provider edit <name|id>` renames a provider and/or replaces its model map. Any `--model`
replaces the whole map, so repeat every alias you want to keep.

## Test

**Test** (Settings, or `uzi provider test <name|id>`) sends up to three small requests to the
gateway and reports them as three separate results:

- **auth**: `ok`, `rejected` or `inconclusive`. Does the key authenticate and does the endpoint
  speak the Messages protocol (for a Codex provider, the Responses protocol)?
- **tools**: `passed`, `not_supported`, `inconclusive` or `not_run` (Settings words them as plain sentences). Does the gateway return a
  tool call when asked for one? It is `not_run` when auth did not succeed.
- **effort**: `accepted`, `rejected`, `inconclusive` or `not_run`. Does the gateway accept one
  request carrying the effort setting a real run sends? It is sent to the provider's probe model
  (`haiku` for a Claude provider, `default` for a Codex one) after auth succeeds, whatever the tool
  result. A Claude provider gets `output_config.effort` with adaptive thinking and the
  `effort-2025-11-24` beta; a Codex provider gets `reasoning.effort` with `reasoning.context` set to
  `all_turns`. Both are the fields the pinned harness sends.

`inconclusive` means the gateway could not be judged (a network error, a timeout, a redirect or
an unexpected reply), which is not a failure of the key. **No result certifies full
compatibility with the engine.** A gateway can pass all three and still differ on streaming, long
contexts or other features. The Test response, including through a CLI token, may also carry the
fixed category of your own key's shape (`key_shape_warning`), never the key; see [The key](#the-key).

**Which effort level is checked.** Pick one beside Test, or pass
`uzi provider test <name|id> --effort <low|medium|high|xhigh|max>`. A level outside those five
is a 400 (`effort must be one of low, medium, high, xhigh, max`) before anything is sent. A picked
level is the one tested (source `requested`), unless the probe model's entry sets `off`. With no
level, a personal provider, and a shared definition tested with your own key, use your own effort
preference for that engine (Settings). With no saved preference that is uzi's built-in default
`medium` (source `builtin`), except that a level pinned on the probe model's entry (see [Per-model
reasoning effort](#per-model-reasoning-effort)) replaces it (source `provider_model`), as it
does for a run. A saved account level (source `user_default`) is tested as it is. A **Runtime
default** preference sends no effort, so the check is `not_run` with the reason `runtime_default`.
A probe model whose entry sets effort `off` sends no effort whatever was picked: the check is
`not_run` with the reason `model_effort_off`, even when you picked a level. An organization-key Test
(admin) checks `off` first, then needs an explicit level: without one the effort check is `not_run`
with the reason `level_required`, and the admin's own preference is never used. The other `not_run`
reasons are `auth_not_ok` and `no_wire_value`.
The effort check carries the outcome, level, probe model, where the level came from (`requested`,
`user_default`, `provider_model` or `builtin`) and the reason. It is returned only: it is not stored and not audited.
The Test response carries this invocation's own auth and tool results, so two overlapping Tests of
one key never mix their results.

**What a result means.** A pass means only that the gateway accepted this one request; it may
ignore effort, or behave differently for another model, a run override or a subagent.

- **accepted**: a valid success reply.
- **rejected**: a 400 or 422 whose error message names the effort field as unsupported or invalid.
  A message that names only the effort value (`'xhigh' is not supported`) is, on its own, `inconclusive`. In the
  quoted-list form (`unsupported <field> value: '<level>', expected one of (...)`) the field must be
  the effort field and the quoted value must equal the value sent. Alternatively, the error's typed
  `param` is one of the two effort paths (`output_config.effort` or `reasoning.effort`, matched
  case-insensitively) and its `code` is `unsupported_value`, `unsupported_parameter` or
  `invalid_value`; that works even when the error has no message. Either way nothing else may point
  at another cause: the message, `code` and `type` must not mention a key, token, credential,
  permission, rate or quota, the message must not refuse a different field (`max_tokens`,
  `model`, `stream` and the like), and a typed `param` that names another field (`max_tokens`,
  `stream`) also makes it `inconclusive`. A `param` that is blank, `none` or `null` (LiteLLM's proxy
  sometimes sends the string `"None"`) counts as absent.
- **inconclusive**: anything else, including a generic 400, an auth failure, 429, 5xx, a timeout
  and a malformed or oversized reply.

Known limits of `rejected`. Some real rejections read as `inconclusive`: a double-quoted value, a
wrapper other than a LiteLLM or `<Provider>Exception - ` prefix, a trailing period after a plain
"is not supported" message, a bare `allowed values` list (advisory, whatever it lists), a gateway that translates the level
before quoting it, and a message whose model-group or other text contains a word such as `key`.
Some replies read as `rejected` that are not purely about effort: one that names a second cause
without a recognised refusal word (for example `max_tokens exceeds the limit. reasoning_effort:
unsupported value`) or a field spelled other than its exact name ("max tokens", "streaming"). The
api reads at most 64 KiB of a 400 or 422 body, for this step only, and nothing from it is
returned, stored or logged.

The probe is dialed from the api directly, not from a worker, and it ignores proxy
environment variables. It admits private gateway addresses (RFC 1918, carrier-grade NAT,
IPv6 unique-local) and refuses link-local (including cloud metadata), unspecified, multicast
and broadcast addresses. Loopback is refused unless the operator turned on the development
flag. Limits: one test at a time per user, 30 per hour per user, and at most 4 tests running at once across the whole instance; the counts reset when the
api restarts. Past any of these limits the request fails with the reason `provider_probe_rate_limited`.

Each request keeps its own 20 second timeout, so a Test can take up to about 60 seconds of gateway
time, and the api's response deadline is 70 seconds. A Test holds its slot for at most about
60 seconds of probing (three 20 second steps), plus the result write described below. The bundled web proxy (Compose and the Helm chart) gives the two Test routes a 90 second
read timeout, so it does not cut a Test whose requests each stay within their 20 seconds. A proxy in
front of it can still cut one:

- An external proxy with a read timeout under about 75 seconds.
- A Gateway API route with a short timeout. With `web.httpRoute.enabled` and `web.httpRoute.rootTimeouts`
  left at its default `{}`, the chart sets no route timeout, so the gateway's own default applies
  (commonly 15 seconds for Envoy-based gateways). Set `web.httpRoute.rootTimeouts` (`request` and
  `backendRequest`, each a Gateway API duration such as `"90s"`) above about 75 seconds, or accept
  cut Tests.
- The chart's default Ingress (`web.ingress.annotations`) sets 3600 seconds for ingress-nginx, so it
  does not cut a Test.

`uzi provider test` waits up to 90 seconds.

If a change to the provider or your key is still being saved when the Test stores its result, the
Test waits for it. When the change finishes in time, the Test re-checks that the provider revision
and your key are still the ones it tested; if they are not, it stores no result and answers 409
(test again). Each lock the Test waits for while storing its result is bounded at 2 seconds,
separately for each lock, so the total wait is not bounded. When one of those waits runs out, the
Test stores no result, answers 409 (test again) and frees your Test slot.

## Choose a provider for one issue run

On an issue card or issue page, open **Options** beside **Start run**. In
**Provider**, choose **Account source**, **Vendor only**, or an available
named gateway. The dialog checks an explicit choice in the preview before
enabling **Start run**. The one-click **Start run** uses your account defaults.
Choices here apply to the run and leave both account sources in Settings
untouched. For a saved issue or sweep, see
[Choosing a provider for a schedule](./scheduling.md#choosing-a-provider-for-a-schedule).

- **Account source** uses normal harness and source resolution. If the run
  needs an account source that has become unusable, the start is refused.
- **Named provider** takes precedence over the account source and selects its
  own engine, bypassing automatic harness choice and overflow. A supplied
  harness must agree, and an invalid or conflicting issue harness label stops
  the start. Choose your own definition or an
  admin-shared definition with your own enabled key. Organization-funded keys
  can still be used through an authorized account source. A named choice
  requires the run's models to resolve through the provider's map and rules out
  a vendor token override.
- **Vendor only** bypasses both account provider sources for this start. Normal
  vendor harness and credential resolution applies, including compatible token
  overrides. If there is no usable vendor credential, the start is refused.

For `POST /api/repos/{id}/runs`, omit `provider` or send `null` to inherit,
send a provider name or UUID to choose a gateway, or send `"provider":"none"`
for vendor only.
For example, `{"issue_iid":42,"provider":"code-gw"}` starts issue 42 on the
Codex gateway `code-gw`, assuming the issue and the gateway are eligible. Use
a UUID for an ambiguous name or a provider whose name is a case variant of
`none`. The keyword is recognized regardless of case or surrounding whitespace.
A disabled or missing
key, retired definition, or disallowed URL stops the start with
`provider_source_unusable`. A deleted definition returns `provider_not_found`.
Repair the gateway or choose an available credential before retrying.

The created run records `provider_choice` as `named` or `none` for these
explicit choices. Inherited starts omit that field. A provider-bound run also
records its binding, including the provider UUID, revision and key identity.
Run details mark a named provider as **selected for this run** and show
**Vendor only** for an explicit vendor choice. The display uses the current
provider name when it can resolve it. The UUID is stored in the frozen binding.
Changing your account source or schedule choice affects future starts.
A resume or a successor that inherits the run keeps its original binding
and choice. See [CLI examples](./cli.md#commands).

## Use a provider as your Claude source

Your **Claude source** decides which credential your Claude runs and chats use. Unset (the
default), they use your Anthropic token exactly as before. Set to a provider, they use that
provider's gateway and key, with no Anthropic credential in the run, even if you also hold one.
The source is a separate setting, so your Anthropic token keeps its own default untouched.

In Settings, each provider row has **Use as Claude source** (disabled, with the reason, when the
provider is retired, has no key or has a disabled key); the selected one shows **Stop using** and
Settings names it as your current Claude source. From a terminal:

```sh
uzi provider use corp-gw     # select by name or id
uzi provider use --none --engine claude   # back to your Anthropic token
```

`use` sets the source of the provider's own engine, and clearing needs `--engine claude|codex`
(see [Use a provider as your Codex source](#use-a-provider-as-your-codex-source)). If the
operator turns custom providers off while one is selected, Settings still offers **Stop using**.
You can clear the source there or with `uzi provider use --none --engine claude` to use
Anthropic for new runs.

Both call `PUT /api/me/providers/claude-source` and accept a Bearer token, since selecting reveals no
key and cannot move a destination. The selection applies to runs you start afterwards. A selection is refused (409 `provider_source_unusable`)
unless the provider is yours (or an [admin-shared definition](#admin-shared-providers)), not retired, on the operator's allowlist and has an enabled key of yours. For an [organization-funded definition](#organization-key) you are granted, the key that must be set and enabled is the organization's, not yours; one you are not granted answers 404 like an unknown id.

- **A set source is never skipped.** If it becomes unusable (retired, its URL removed from the
  allowlist, its key missing or disabled), new runs are refused with `provider_source_unusable`.
  They do not fall back to your Anthropic token or to Codex.
- **Deleting a selected provider is refused** (`provider_in_use_as_source`). Clear the source first.
  Retiring is allowed and leaves the source set, so the next run is refused as above.
- **No overrides.** A per-run credential override (`--token`) and switching a running run's
  credential are refused on a provider-bound run.
- **Automatic harness choice and overflow skip Claude** while a provider is your source: unknown
  usage is never compared with vendor readings, and your run never moves to another engine's
  credential.
- **The judge runs on your provider.** A Claude judge for an owner whose Claude source is set runs
  on that provider, frozen when the judge is created, with your provider key and no Anthropic token.
  It never falls back to a vendor token. The one exception is a judge whose token you pinned to a
  specific Anthropic token in Run defaults, which stays a vendor judge. It needs `opus` (the built-in
  judge model) or your chosen judge model in the provider's map; otherwise the judge is skipped as
  `provider_model_unmapped`, and a source that cannot serve it is skipped as `provider_source_unusable`
  (**Run judge** refuses with the same typed 409). Details, failure behavior and data destinations:
  [A judge on a model provider](./judge.md#a-judge-on-a-model-provider). Before PRD #4322 M1a, this
  lane refused every owner whose Claude source was set with `provider_lane_unsupported`, so older
  runs can still show that skip.
- **Jobs run on your provider.** A [job](./jobs.md#jobs-on-a-model-provider) created through
  `/api/v1/jobs` for an owner whose Claude source is a provider runs on that provider, frozen when
  the job is created, with your provider key and no Anthropic token. A job that names a site list
  (`egress_profile`) runs on the isolated research lane and is admitted only when your operator listed
  the provider's host for that lane (see [Site-list jobs on a provider](./jobs.md#site-list-jobs-on-a-provider)). A job never parks: revocation (a removed allowlist entry or a replaced, disabled or deleted key) or a gateway rate limit fails it. The
  same redirect risk applies, and the job's agent can see your provider key in its environment. The
  worker scrubs the key from what the job publishes and withholds output files that carry it, but
  matching covers only the key's raw, JSON-escaped, `\/`, `\u`-escaped and percent-encoded forms (other
  encodings such as base64 are not detected), so this guards against accidental
  publication only, not a malicious or prompt-injected job; see [Jobs on a model
  provider](./jobs.md#jobs-on-a-model-provider).
- **Cross-check checkers run on your sources.** A plan or code check whose checker is Claude (the
  checker of a Codex lead) runs on your selected Claude source, and one whose checker is Codex on
  your selected Codex source, each frozen when the checker is created and never falling back to a
  vendor credential. With no Claude source, a Claude checker uses your Anthropic token as before
  beside a vendor Codex lead, and beside a Codex provider lead that pair is new (it was refused
  before PRD #4322 M2); with no Codex source, a Codex checker uses your vendor Codex credential, even for an owner with a
  Claude source or a lead bound to a provider (#4762). A selected source that is unusable makes the
  check unavailable instead, and a plan then goes to the human plan gate. See
  [Cross-check on a Claude provider](#cross-check-on-a-claude-provider) and
  [Cross-check on a Codex provider](#cross-check-on-a-codex-provider). Before PRD #4322 M2 a Claude
  checker was refused for such an owner, so older Codex-lead plans can show the human gate and older
  code checks the checker unavailable.
- **Site-list jobs need a gateway host your operator listed.** The isolated research lane has no
  internet: it reaches only its model host and the gateway hosts the operator listed
  (`workers.isolatedLane.providerHosts`, empty by default). A site-list job under a provider source
  is admitted only if the provider's base URL is `https` on port 443 and its host is on that list;
  otherwise the create is refused with 409 `provider_host_not_admitted_isolated` and no job is created.
  The host is checked again at every claim, so a host the operator removes while the job is queued
  fails it terminally at its next claim. The job keeps the lane's tools: it reads the web only
  through the fetch service, and only the model's traffic goes to your gateway. That traffic
  includes the pages the fetch tool saved, so fetched pages reach your gateway, and through any
  redirect it issues, as inputs do (the redirect warning above applies). A gateway that searches or
  proxies the web itself can add content that is not on the site list, so the "official sources
  only" property holds only for a gateway that does neither; your operator decides what to list. See
  [Site-list jobs on a provider](./jobs.md#site-list-jobs-on-a-provider) and, for operators,
  [Provider gateways on the lane](./isolated-research-lane.md#provider-gateways-on-the-lane).
  Hosted acceptance (a real gateway, Antrea and OVN reach, a private CA, shared and
  organization-funded keys, a mixed fleet) is pending in #4473 and is not verified here.
- **Where judged traces go.** A provider judge sends the judged run's trace to your gateway, including
  the trace of a run that used an Anthropic token. A pinned vendor judge sends a provider run's trace to
  Anthropic. Because the Claude CLI follows gateway redirects (the warning above), judged trace bodies
  can reach redirect destinations under either auth style, and the key can reach other paths on the
  same host, or other hosts with `x_api_key`. Bearer is recommended.
- **Where checked snapshots go.** A checker sends the plan (plan stage) or the code snapshot (code
  stage) it is asked to check, and the repository files it reads, to its own destination: its
  gateway when it runs on a provider, the vendor when it runs on a vendor credential. Both stages
  also send the issue title and description. The plan-stage checker adds the planning diff, the
  lead's questions with your answers, and your plan revise feedback, and the repository's root `CLAUDE.md` when both
  [repository-instructions consents](./cross-check.md#plan-checks-and-repository-instructions) are
  on; the code-stage checker adds the approved plan and milestones, the committed diff and the
  changed-path list, the repository's owner
  guidance when one is set, and `CLAUDE.md` when the toggle is on. For a Claude
  provider checker, because the Claude CLI follows gateway redirects (the warning above), those
  bodies can reach redirect destinations under either auth style, and the key can reach other paths
  on the same host, or other hosts only with `x_api_key`. Bearer is recommended. A Codex provider
  checker carries the Codex runtime's redirect risk instead (the second warning above).
- **Models.** Every model the run uses (the lead, each agent template, summaries and advice
  passes) must be in the provider's model map. An unmapped alias or a full Anthropic model id is
  refused with `provider_model_unmapped`; uzi never swaps it for another model.

### What a run keeps

A run freezes its provider, revision and key at creation. Continuations of that run (resume,
recovery, restart, automatic rework) and its follow-on rework, review and chat runs keep the
frozen binding, not whatever your source is later. CI-fix and handoff runs have no source run and
use your current source. Editing a provider's model map creates a new revision for later runs
and older ones keep theirs.

Revocation takes effect at the run's **next claim**, not mid-claim, and cancelling is the
immediate stop. If the operator removes the URL from the allowlist, the run (a job excepted, below)
pauses as `provider_destination_not_allowed` and resumes by itself once the URL is allowed again. If the
key was replaced, disabled or deleted, the run pauses as `provider_binding_stale`: it cannot
continue, so cancel it and start a new run, which uses the current key. A job never pauses: a
removed allowlist entry, or a replaced, disabled or deleted key, fails it with the same reason.
For an [organization-funded definition](#organization-key), losing your grant also stops the run at its next
claim, as `provider_not_granted`: an owner hold you Resume after an admin restores access.

### Gateway rate limits

If the gateway keeps answering 429 or overloaded on an **issue run**, the run parks and retries
1 minute later, then 5, then 15, then waits for you to Resume (see
[the schedule](./run-limit-wait.md#a-custom-providers-gateway-rate-limit)). A **chat** turn that
hits a gateway limit ends with an error naming `provider_gateway_limit`; ask again in a moment.
It does not park or retry. A provider **judge** that hits one ends failed with a fixed gateway-limit
reason; it never parks or waits ([details](./judge.md#a-judge-on-a-model-provider)).

### Usage and cost

A run card names the provider the run used (or "(name unavailable)" when the name is not known
for that view, for example after the provider was deleted; the TUI board's narrow column shows
"(no name)"), shows no Anthropic token for it, and hides the credential override. Usage and cost
show as **unknown** for provider runs: the model names are the gateway's, so the vendor price
table does not apply. Token counts are still recorded, and run, time and
concurrency limits still apply.

### Cross-check on a Claude provider

A Codex lead's plan or code check runs on a Claude checker. When your Claude source is a provider
(your own, an [admin-shared definition](#admin-shared-providers) with your key, or an
[organization-funded](#organization-key) one you are granted), that checker runs on it, frozen when
the checker is created, with your provider key and no Anthropic token. The decision is taken under
the same secret-mutation lock as the freeze, and it does not depend on the lead. A selected Claude
source that is unusable (retired, off the allowlist, key missing or disabled) makes the check
unavailable rather than falling back to your Anthropic token: the plan goes to the human plan gate
and the code stage records the checker as unavailable with no verdict (`provider_source_unusable`
internally; no new public reason). With no Claude source, the checker uses your Anthropic token as
before beside a vendor Codex lead; beside a Codex provider lead it is a new pair, because uzi
refused a Claude checker for a provider-bound lead before PRD #4322 M2.

- **Which pairs run.** Lead and checker, at both stages: a vendor Codex lead with a Claude provider
  checker, a Codex provider lead with a Claude provider checker, and a Codex provider lead with a
  vendor Claude checker (your Anthropic token, no Claude source). A Codex lead with no provider on
  either side runs as before; the three provider pairs are new, because a Claude checker was
  refused before #4322 M2 when you had a Claude source or the lead was provider-bound.
- **The checker's model must be in the map.** The checker's Claude model is your pin under
  [Settings → Models → Cross-check](./configuration.md#plan-cross-check-model-and-effort-pins),
  else your Claude worker default, else the first delivered lead template's Claude model, else
  `sonnet`. It resolves through the provider's model map: an alias key (`haiku`, `sonnet`, `opus` or
  `fable`) or a model id equal to a mapped model. A model that is not in the map makes the check
  unavailable; uzi never swaps it for another.
- **The same model cannot check itself.** The lead's and the checker's models are compared before
  any credential is delivered ([the guard](./cross-check.md#the-same-model-guard)). A Codex provider
  lead is identified by the model it reported sending, which is the mapped model in its provider's
  map, not the map key you picked, and it must equal a mapped model of that frozen map or the check
  is unavailable. A vendor Claude checker beside a Codex provider lead needs a model of its own: pin
  it, because with no pin, worker default or template model the check is always unavailable. Pin the
  full model id rather than an alias; an alias is compared as written, so it can pass as different
  from a gateway model that is the same one.
- **No structured output.** A Claude provider checker returns its verdict as plain text, with no
  SDK re-ask: a verdict that does not validate fails the check as malformed. The code stage keeps
  its tool budget. A vendor Claude checker is unchanged.
- **Your key is screened out of the result.** A key in the verdict is delivered masked, and the
  check fails instead of delivering a result, a message or a log line that still carries it in a
  spelling the worker screens for. This applies to Claude and Codex provider checks at both stages,
  with documented limits; see
  [Provider-bound checks and your key](./cross-check.md#provider-bound-checks-and-your-key). A key
  whose shape cannot be screened is refused up front (see [The key](#the-key)).
- **Worker capability and rollout.** A provider-bound Claude checker needs a worker advertising
  `claude_provider_checker_v1` in addition to `claude_provider_v1`; a worker advertises it with its
  cross-check slots (`WORKER_CROSS_CHECK_SLOTS` above zero). Claim, placement and the code-stage
  child, which runs on the lead's worker, all require it. A provider-bound Claude checker therefore
  needs an upgraded worker: with the API upgraded first, a plan-stage one waits until its deadline,
  then times out (`timed_out`) and the plan takes the human gate, and a code-stage one is
  unavailable at once. While a plan-stage checker waits, the lead run's health reads "no eligible
  cross-check worker"; only the checker's own run reads "no worker that supports model providers is
  online", and only once it has aged. Codex provider checks, shipped earlier with #4574, still
  reach workers released before this change: those advertise `codex_provider_checker_v1` and
  already mask the exact key forms in the verdict, run messages and log lines, but lack the fail-closed screening (duplicate
  and bound checks, residual or reconstructed keys, the message, checkpoint and log sinks) and the
  key-shape rule above until they are upgraded.
- **A revoked key never parks the checker.** A key rotated, disabled or deleted while the checker
  is queued, a destination removed from the allowlist, or (for an organization-funded definition)
  your grant revoked decides the check unavailable; the checker is not paused for you to resume.
- **Cost reads as unknown.** The checker's usage is tokens only, with no vendor pricing applied to
  a gateway model.

Hosted acceptance with a real gateway is pending and not verified here (#4473).

## Use a provider as your Codex source

A **Codex provider** (engine `codex`, protocol `openai_responses`) is a gateway that speaks the
OpenAI Responses protocol, at an operator-allowlisted exact base URL, with **Bearer auth only**.
The gateway may receive an occasional `GET /models` at startup and does not need to support it.

Your **Codex source** decides which credential your Codex runs use. It is separate from your
Claude source: each engine has its own selection. Unset (the default), Codex runs use your Codex
login or OpenAI key exactly as before. Set to a provider, they use that gateway and key only. No
Codex subscription login (`codex_auth`) and no OpenAI vendor key is forwarded, and a run never
falls back to one. You can select your own Codex provider, a shared provider with your own key, or an
[organization-funded Codex definition](#organization-key) your admin grants you.

```sh
uzi provider create --engine codex --name code-gw \
  --base-url https://gw.example.com/openai \
  --model default=gw-model-a:200000 \
  --model gpt-6-sol=gw-model-b:200000
uzi provider use code-gw                     # sets your Codex source (the provider's engine)
uzi provider use --none --engine codex       # back to your Codex login or OpenAI key
```

The key is added in the web Settings, as for a Claude provider, and is stored as its own kind
(`openai_compatible_key`): it is never an OpenAI vendor key, and a Claude provider's key cannot be
attached to a Codex provider or the reverse. In Settings, **Custom providers** has an engine
selector, and each row offers **Use as Codex source** or **Stop using**. `uzi provider use <name>`
picks the source from the provider's engine; clearing needs the engine named
(`--none --engine claude|codex`), because the two selections are independent. Both call
`PUT /api/me/providers/codex-source` or `.../claude-source` and accept a Bearer token.

- **Model map.** `default` is required. The optional keys are the Codex model ids uzi can send:
  `gpt-6-astra`, `gpt-5.6-sol`, `gpt-6-sol`, `gpt-6.1-sol`, `gpt-6.2-sol`, `gpt-6.2-astra`, `gpt-6.3-astra` and `gpt-6-luna`. Each entry is
  `model[:context_window]` as for Claude (8,192 to 10,000,000 tokens).
  - **An explicit model you pick** (`--model` on a run, or a model pinned on a schedule) resolves
    only through its own key. If the map has no such key the run is refused with
    `provider_model_unmapped` before any credential is sent.
  - **A model uzi picks** (the default model, the planning default, the task-review model and the
    Codex judge model) resolves through its own key when the map has one, otherwise through `default`.
  - **Effort.** An entry with no `effort` sends the run's own effort level to the gateway
    unchanged. An entry can instead pin a level or turn effort off; see
    [Per-model reasoning effort](#per-model-reasoning-effort), including which Codex model
    names cannot be set to `off` and what the request still carries.
  - **Context window.** A map entry's `context_window` sets the runtime's
    `model_context_window` for that model. Without one, the runtime's own fallback applies, which
    may not match the gateway model.
- **A set source is never skipped.** If it becomes unusable (retired, URL removed from the
  allowlist, key missing or disabled), new Codex runs are refused with `provider_source_unusable`,
  even when you hold a usable Codex login, OpenAI key or Claude token. Deleting a selected provider
  is refused (`provider_in_use_as_source`). A set source also turns automatic harness choice off.
- **No account switching or overrides.** A per-run credential override and in-place Codex account
  switching are refused for provider runs, and `codex_auth` is never delivered to them.
- **Usage and cost** are unknown for provider runs, as for Claude, and gateway model names are
  never priced from the vendor table.

### What a Codex run keeps

Codex issue, task, prompt and self-improve runs, including their in-run advice, summary and
task-review passes, use only the provider, revision and key frozen at creation: there is no
vendor fallback. Retries, resume and cold resume keep that binding. Rework (`mr_rework`) and
follow-up runs inherit it. CI-fix and handoff runs have no source run: they use your current
Codex source, and are refused when it is set but unusable.

Rotating or disabling the key, or a revision or allowlist change, takes effect at the run's
**next actual claim**, not mid-claim (cancel is the immediate stop), as the typed
`provider_binding_stale` outcome (cancel and start a new run) or, for a removed allowlist entry,
`provider_destination_not_allowed`. A gateway 429 or overloaded answer parks the run as
`provider_gateway_limit`, retried after 1, 5 and then 15 minutes, then it waits for you to
Resume ([the schedule](./run-limit-wait.md#a-custom-providers-gateway-rate-limit)).

### The Codex judge on a provider

A Codex judge for an owner whose **Codex** source is a provider (their own; shared Codex definitions are
#4633) runs on that provider, frozen when the judge is created, with no vendor
fallback. A selected Codex source always wins; there is no judge pin that keeps it a vendor judge. An
owner with only a Claude source gets a Codex judge on the vendor Codex credential, ignoring the Claude
source. The judge model resolves through the provider's model map: an exact key, else the required
`default` slot. A map without `default` is an unusable source, skipped as `provider_source_unusable`,
never `provider_model_unmapped`. Failure behavior, the `codex_provider_judge_v1` worker capability and the
trace destination: [A Codex judge on a model provider](./judge.md#a-codex-judge-on-a-model-provider). Older
`provider_lane_unsupported` skip rows for a Codex judge are historical.

### Cross-check on a Codex provider

A plan or code cross-check whose checker is Codex runs on your selected, usable Codex source,
frozen when the checker is created, with no vendor fallback. The decision is taken under the same
secret-mutation lock as the freeze, so a source edit made while the check is being created either
lands before it or affects only later checks. A selected Codex source that is unusable (for example
a disabled key or a map without `default`) refuses the check rather than falling back to the vendor
Codex credential: the plan goes to the human plan gate and the code stage records the checker as
unavailable with no verdict (`provider_source_unusable` internally; no new public reason).

- **Where a Codex checker runs.** A Codex checker with no Codex source is not refused: it runs
  on your vendor Codex credential (#4762), so a vendor Claude lead under a selected Claude source,
  and a Claude-provider lead, both get a vendor Codex checker. A selected but unusable Codex source
  is refused (plan: human plan gate; code: checker unavailable), with no vendor fallback. No
  checker row is refused any more: a Codex lead's Claude checker, refused with
  `provider_lane_unsupported` until #4322 M2, now runs as described under
  [Cross-check on a Claude provider](#cross-check-on-a-claude-provider).
- **A vendor Codex checker sends content to OpenAI.** With a Codex checker on your vendor
  credential, the lead's plan and diff go to vendor OpenAI even when you selected a Claude provider
  source: the Claude source governs only Claude lanes. A Claude-provider lead's content is sent
  the same way. If that is not acceptable, leave cross-check off, or select a Codex provider so
  the checker runs there.
- **Enabling cross-check.** An owner with a usable Claude source, no Codex source and a usable
  vendor Codex credential can enable plan and code cross-check (it was refused before #4762). Their
  Codex-lead checks run on a Claude checker on that Claude source (since #4322 M2; before it they
  went to the human plan gate or ended as checker unavailable).
- **The same model cannot check itself.** When either side is bound to a provider, the claim
  compares the lead's model with the checker's model; a match, or evidence that
  cannot be resolved, makes the check unavailable. The gateway host is compared only when both
  sides are bound to a provider; a lead on a Claude provider with a vendor Codex checker is
  compared by model id alone. See
  [the same-model guard](./cross-check.md#the-same-model-guard) for the inputs and limits.
- **Worker capability.** Only a worker advertising `codex_provider_checker_v1`, together with the
  Codex provider capabilities, can claim or be placed a provider checker. At the code stage the
  checker runs on the lead's worker, so a lead on a worker without it fails the check immediately;
  at the plan stage the checker waits up to its deadline for a capable worker, which also happens
  while an API rollout is ahead of the worker fleet. A worker released before #4322 M2 still
  advertises it and still runs a Codex provider check, and already masks the exact key forms in the
  verdict, run messages and log lines, but it lacks the fail-closed screening (duplicate and bound checks, residual or
  reconstructed keys, the message, checkpoint and log sinks) and the key-shape rule
  ([The key](#the-key)) until it is upgraded.
- **A revoked key never parks the checker.** A key revoked, rotated or disabled while the checker is
  queued, or a destination removed from the allowlist, decides the check unavailable; the
  checker is not paused for you to resume.
- **Private CA.** A provider checker receives the same worker extra-CA bundle as other Codex
  provider runs (see [Gateways behind a private CA](#gateways-behind-a-private-ca)); the same
  `workers.extraCA` upgrade note applies.
- **Cost reads as unknown.** The checker's usage is reported as tokens only: cost is unreported,
  and no vendor pricing is applied to a gateway model. A gateway 429 or overload is a non-pass
  with no vendor cooldown. A key echoed by the gateway is masked in the verdict, usage frames
  and logs for the whole claim, and a check whose output still carries it fails; see
  [Provider-bound checks and your key](./cross-check.md#provider-bound-checks-and-your-key). An
  explicit checker model pin that is missing from the provider's model map makes the check
  unavailable.

### What a Codex provider run does not do

- **Cross-check has no held rows.** Every checker pair runs since #4322 M2; a Codex provider
  lead's check on a Claude checker is described under
  [Cross-check on a Claude provider](#cross-check-on-a-claude-provider).
- **Chat and jobs** do not use Codex providers. The public job API and chat use Claude and
  follow your Claude source. The run resolver also refuses an explicit vendor Codex job request
  if either provider source is selected. See [Jobs](./jobs.md#jobs-on-a-model-provider).

### Operators: rollout and keys

- **Scheduled provider choices.** When upgrading from an image that predates per-schedule
  provider choices, stop the old API and scheduler and drain in-flight work, including
  **Run Now** requests. Confirm the old instances have exited before allowing
  provider-choice writes on the upgraded API so an old dispatch cannot still
  use the old inheritance rules. For a downgrade, follow [Rolling back the API image](./scheduling.md#rolling-back-the-api-image).
- **Organization-funded claims.** Workers also need `codex_provider_operator_v1` for organization-funded
  Codex runs, judges and checkers. This gates credential delivery to workers with provider-key screening.
  If otherwise eligible workers lack it, queued runs report “no worker that supports organization-funded
  Codex providers (codex_provider_operator_v1) is online”. Code checks are unavailable on an incapable
  lead worker. Plan checks wait for a capable worker until their deadline, then take the human gate.
  Update the API and worker images together. An upgraded worker that registered with the older API
  can advertise the capability through its first protocol-refresh heartbeat after the API upgrade.
- **Organization-funded eval claims.** Codex trials and grades also need
  `codex_provider_operator_eval_v1`, alongside `codex_provider_operator_v1` and the standard
  trial or grade requirements. Queued work waits for a worker with both capabilities. See
  [Use an organization-funded provider](./evals.md#use-an-organization-funded-provider).
- **Capability.** Workers advertise `codex_provider_v1` together with the Codex harness
  capabilities. The api admits a Codex provider claim only to a worker advertising
  `codex_provider_v1`, `codex_harness_v1`, `codex_runtime_v2`, `codex_runtime_v3` and `codex_runtime_v4` on the same
  worker; otherwise the run stays queued and its health reads "no worker that supports model
  providers is online" (it counts only workers with all five). Deploy the api before the workers.
  Update worker image overrides and separately managed workers to the current runtime too.
- **Old ephemeral workers.** A registered worker missing the current runtime capability can be reaped and replaced when its
  bound Codex provider run is queued and has never been claimed. Missing the current runtime capability alone does not
  authorize reaping a previously claimed run's worker; active assignments and open custody also
  prevent reaping. Provision/reap ticks and per-user caps bound rate and concurrency, but
  replacement cycles can continue indefinitely until the provisioned image advertises the current runtime capability.
- **Credential delivery.** A Codex provider claim carries the gateway key only in its provider
  object, with no vendor Codex credential block, so there is no vendor release or refresh for it
  (`/codex/release` and `/codex/refresh` refuse provider runs).
- **Key protection.** The key is redacted by its exact encodings (raw, JSON-escaped, `\/`, HTML-safe,
  percent-encoded) from model, review and summary output, PR text and forge pushes. Transformed
  encodings are not detected, and the private recovery archive is not scanned, as for Claude
  providers (#4505).
- **Runtime.** The worker's Codex runtime is pinned in `agent/codex/codex-package.lock`. The cited
  maintainer observation about the unset response body limit describes tag `rust-v0.169.0`
  on 2026-11-23. The owner-accepted model-response ingestion risk above still applies.

## Admin-shared providers

An admin can define a **Claude** or a **Codex** gateway once and share it with everyone on the
instance. You see it in Settings, **Custom providers**, next to your own, marked **Managed by your
admin**, and in `uzi provider list` with `admin` in the MANAGED BY column. The admin fixes its
engine, name, base URL, auth style and model map. **You supply and control your own key**: you attach
it, test it and select the definition as your Claude or Codex source (matching its engine) exactly as
for your own provider. The admin UI and API never show your key (the key is still sent to the gateway
endpoint, so whoever operates that gateway receives it), and you never see anyone else's key or Test
results.

- **Before you attach a key or select it**, Settings shows a disclosure. It says what the admin
  decides (the endpoint and auth style, fixed when the definition was created, so your admin cannot
  repoint your key to another gateway; the model map, which decides which gateway model and context
  window your own key pays for on your next fresh run, and which an admin edit changes without asking
  you) and what you hold (your own key, stored encrypted for your account only, which you can rotate,
  disable or delete at any time). It also repeats the redirect warning above: your key is sent to that
  endpoint on every request, a redirecting gateway can resend your prompts and code to another host
  and your key to another path on the same host. For a Claude definition with `x_api_key` auth it can
  also forward the key itself to another host. A shared Codex definition always uses Bearer, and the
  Codex runtime can forward the Bearer header to another host.
- **The key and Test are yours.** **Test** uses your key and shows only your own result ("Latest test
  of your key"). Replacing, rotating or disabling your key, or an admin model-map edit, makes your old
  result read as not tested again. Another user's pass or failure never shows on your row.
- **Select and clear.** **Use as Claude source** (or **Use as Codex source** for a Codex definition)
  opens the disclosure first; confirm to select. `uzi provider use <name|id>` selects it too (the CLI
  says "(shared by your admin)"). Clear it like any source (**Stop using**, or
  `uzi provider use --none --engine claude` / `--engine codex`). Without a key of your own, selecting
  is refused with `provider_source_unusable` and leaves your source unchanged. If your source for that
  engine is unset, new runs keep using your vendor credential when available. If an already-selected
  shared definition loses your key, new runs on that engine are refused without falling back to the
  vendor credential.
- **You cannot change the definition.** Rename, model map, endpoint, retire and delete are not
  offered for it. `uzi provider edit` and `uzi provider retire` refuse a shared definition ("managed by
  your admin") before sending any change. You can still disable or delete your own key on it.
- **When your admin changes it.** A model-map edit makes a new revision for your next fresh run;
  runs already started keep the one they froze. **Retiring** stops new selections and fresh runs. If
  you had it selected, it stays selected but is unusable until you choose another source, and Settings
  says so. **Deleting** is refused while any user has it selected (`provider_in_use_as_source`); once
  nobody does, it also deletes every user's attached key and Test results, and a run still
  bound to it stops at its next claim as `provider_binding_stale`.
- **Codex.** A shared Codex definition uses the `openai_responses` protocol with Bearer auth and a
  model map that has a `default` slot, and the key you attach to it is your own `openai_compatible_key`.
  It follows the same rules as a Claude one: a fresh Codex run freezes the current revision and your
  key, an admin edit makes a new revision for fresh runs only, and rotating, disabling or deleting your
  key makes the next claim of a bound run fail as `provider_binding_stale`. Retiring it refuses fresh
  runs while runs already started, including reclaimed ones, keep their binding. The key and Test
  results are yours alone; the admin sees counts only. Your Codex runs never fall back to the vendor
  Codex credential while it is your selected source.
- **The accepted redirect risk applies to a shared definition under either auth style** (owner
  decision, 2026-11-20), and the operator allowlist still governs where its URL may point.
- **Organization key: only if your admin granted it to you.** An admin can also define a Claude
  definition funded by one organization key (see [Organization key](#organization-key)). You see
  it, and can select it as your Claude source, only when an admin granted you access (or turned on
  access for all users). Until then it does not appear in your Settings or `uzi provider list`, and
  asking for it gets the same "not found" as an unknown id. You never attach, test or see that key.

### Admin: manage shared providers

In the web app, **Admin → Shared providers** (admin only). Create a definition (engine, name, one of
the allowed base URLs, auth style, model map; a per-user-key definition has no key, and an
[organization-funded](#organization-key) definition gets its key afterwards), edit its name and model map, retire it,
or delete it. **The engine is chosen at creation**: Claude is the default and Codex the alternative.
A Codex definition uses `openai_responses` with Bearer auth and needs a `default` model slot. When a
create request omits the protocol, it defaults to `anthropic_messages` for Claude and
`openai_responses` for Codex (creating your own provider does not default a Codex protocol). The
engine, base URL and auth style are fixed once created: to change any of them, create a new
definition, and each user must then select it and attach a key again. An edit checks the new model map
against the definition's own engine. Each row shows how many users
selected it and how many personal keys are attached. Delete is refused while anyone has it selected
and otherwise says how many keys go with it, then reports the count it removed. Selection counts cover both engines. Up to 50 shared
definitions can exist, retired ones included. Every change writes a structured `provider_audit` log
line with the actor and provider ids (never a key). All writes are browser-only (cookie and CSRF), and
a `uza_` token returns 401 on them.

**Per-user-key Codex redirect exposure.** The admin controls the base URL of the shared
definition. That URL receives each user's key as a Bearer token on their requests. The pinned Codex runtime follows
redirects and can forward request bodies and the Bearer header beyond the approved URL, and the
allowlist is admission control, not confinement to that host (see the Codex warning at the top of
this page). Share only a gateway you trust not to redirect; the create form says so. A mistake here
exposes every recipient who attached a key, not one user.

### Organization key

An admin can create an **organization-funded** shared definition for either Claude or Codex, set one key
for the definition, and verify it with admin **Test**. New definitions start with no recipients. A grant
lets a user select it as their source for its engine and use the organization key as their sole model
credential. Codex supports issue, task, prompt and self-improve runs, CI fixes, MR rework and other
supported successors, judges, cross-checks and evals. Codex chat and jobs cannot use the organization key.
See [PRD #5028](../prds/5028-codex-organization-funded-provider-keys.md).

- **Create.** In **Admin → Shared providers**, choose the engine and organization-key mode.
  Codex requires the OpenAI Responses protocol (`openai_responses`), Bearer auth and a
  `default` model slot. Creation requires the recipient-trust acknowledgment
  (`credential_mode: "operator_key"` and `acknowledge_recipient_trust: true` on
  `POST /api/admin/providers`; a missing or false acknowledgment returns 400).
  Granting runtime access lets recipients and code in their runs copy the key. Rotate it
  at the gateway to invalidate copies. A shared gateway identity can expose recipients'
  work to each other. Limit use to authorized users and set the key again after rotating
  `UZI_SECRET_KEY`.
  - **Claude.** A redirecting gateway can forward request bodies and the key, with
    differences by auth style. Bearer is recommended. Product-token jobs can spend the key
    as the granted user.
  - **Codex.** The pinned Codex runtime can forward request bodies and may forward the
    Bearer key beyond the allowlisted gateway when it follows redirects. The allowlist
    controls where requests start. Admin **Test** refuses redirects. The owner accepted this runtime
    risk and the risk of recipients copying the key ([D2 and D3](../prds/5028-codex-organization-funded-provider-keys.md#owner-decisions-and-residuals)).
- **The mode is fixed.** `credential_mode` (`per_user_key`, the default, or `operator_key`) cannot be
  changed afterwards: a PATCH naming it is refused. To switch, create a new definition.
- **The key.** It is sealed with the instance key (`UZI_SECRET_KEY`) with the definition's id bound
  into the encryption, so a copied ciphertext does not open under another definition. There is no
  reveal route and no API or CLI returns the key; only its presence, enablement, set time and last
  Test outcome are shown, plus the fixed key-shape warning on the admin's own save or Test, which is
  not stored. Key controls, all cookie and CSRF admin writes:

  | Control | Route | Effect |
  |---|---|---|
  | Set or replace | `PUT /api/admin/providers/{id}/key` | Stores the key (16 to 4096 printable ASCII characters, excluding space: 0x21 to 0x7E; a provider-bound cross-check refuses some shapes, see [The key](#the-key)); the key is still saved, and the 200 response carries `key_shape_warning` (`structural_character` or `number_only`) when up-to-date workers would refuse cross-checks with it, which the page shows as a warning. A replace makes a new key version, keeps enabled or disabled as it was, and makes the previous Test result read as not tested. Allowed on a retired definition. Retirement alone keeps a run's frozen binding valid; a replace makes a new key version, so a run bound to the old key then refuses with `provider_binding_stale`. |
  | Enable or disable | `PATCH /api/admin/providers/{id}/key/enabled` | Sets `{"enabled": true\|false}`. Changing it makes a new key version, so the previous Test result is hidden. Test is refused while the key is disabled. |
  | Delete | `DELETE /api/admin/providers/{id}/key` | Removes the key and its Test result. |

  A key route on a per-user-key definition returns 409; on a personal or unknown id it returns 404.
- **Test.** **Test** (`POST /api/admin/providers/{id}/test`) decrypts the key and probes the
  definition's allowlisted gateway. For Codex it sends Responses requests to
  `<base_url>/responses` with Bearer auth and the `default` model. It refuses before any outbound
  request (409) when the definition is retired, has no key or has a disabled key, and refuses a base
  URL that is no longer on the allowlist. The probe follows no redirects. Just before dialling it re-checks that the
  definition, its model map and its key have not changed, and refuses with 409 if they have. After a
  successful auth step it also sends the effort check of [Test](#test), but only when the admin names a
  level (`{"effort": "<level>"}` in the request body; the CLI has no admin Test verb): an organization key
  has no effort preference of its own, so without a level the effort check is `not_run` with the
  reason `level_required`, and the admin's own preference is never used. A probe model whose entry
  sets effort `off` is checked first: `not_run` with the reason `model_effort_off`, with or without a level. An invalid level is a 400 before
  any request is sent. The effort check is returned in the response only; it is neither stored nor
  written to the audit line. The result (auth and tool outcome, time) is stored for the current definition and key only, so editing
  the model map, replacing, disabling, enabling or deleting the key, or retiring the definition
  hides it: the page shows the current state, not history. A rename does not hide it. A change made
  after that last check can still let the probe already in flight use the key and endpoint it
  captured. If another admin change to the definition, its key or its recipients holds the provider
  while the result is being stored, the Test waits for it. A change that finishes within 2 seconds is
  waited for and the result re-checked as above. Each lock wait is bounded at 2 seconds, with no bound
  on the total wait: when one runs out the Test records nothing, answers 409 (test again; audit
  outcome `probed_lock_timeout`) and frees its Test slot. A Test is refused with 429 when another Test of the same definition is running, when 4
  provider Tests (admin and users' own) are already in flight, or after 30 Tests per hour for that
  definition. These limits are held in memory by the API process, so each API process counts them
  separately and they reset when it restarts. The web
  page shows the key controls on retired definitions too (set or replace, enable or disable and delete
  are allowed there; only Test is refused when the definition is retired).
- **Audit.** Each key change writes a `provider_audit` line (`admin_key_set`, `admin_key_replace`,
  `admin_key_enable`, `admin_key_disable`, `admin_key_delete`), and each Test admitted past the rate
  limiter (including one that ends `key_unavailable` or `key_read_error` before decrypting) writes one `admin_test` line with the provider id, key id and version, and an outcome
  (for example `probed_recorded`, `refused_not_allowed` or `changed_before_dial`). Recipient changes
  write `admin_grant_add` and `admin_grant_remove` (with the user id), `admin_all_users` (with
  `enabled` and whether it `changed`) and one aggregate `admin_revoke_recipients` (with
  `named_grants_removed` and the previous all-users value). A repeat PUT or DELETE of a grant that changes
  nothing writes no line. No line contains
  the key, a header or a response body. A process crash mid-Test writes no line.
- **Cap and delete.** Organization-funded definitions count toward the same 50-definition cap as
  per-user-key ones, retired included. Deleting one is refused while any user has it selected, a user
  whose access was revoked included (`provider_in_use_as_source`); otherwise it also deletes its key,
  Test result and grants, and a run still bound to it stops at its next claim as
  `provider_binding_stale`.

#### Recipients (admin)

For either engine, the recipients panel in **Admin → Shared providers** has an **All users**
switch, a list of named users with a **Remove** button each, a user picker (**Grant access to a user**)
and **Revoke all recipients**. A new definition has no recipients, so nobody can use it until you
grant access. Access is the union of the two groups: a user can use the definition if all users is on
or they have a named grant, so turning all users off keeps the named grants working. All writes are
cookie and CSRF admin; the read is available to an admin-read token.

| Control | Route | Effect |
|---|---|---|
| List recipients | `GET /api/admin/providers/{id}/grants?cursor=<user_id>&limit=<n>` | `{operator_all_users, named_grant_count, grants: [{user_id}], next_cursor}`, paged by `user_id`. `limit` defaults to 100 and a value below 1 or above 500 is a 400. Items carry no display name; the web page joins them to the user list. |
| Grant | `PUT /api/admin/providers/{id}/grants/{user_id}` | Grants one user. Idempotent: an existing grant answers 204 even at the cap. An unknown or deleted user is a 404 `user_not_found`; a new grant at the cap of 10,000 named grants per definition is a 409 `provider_grant_cap_reached`. |
| Remove a grant | `DELETE /api/admin/providers/{id}/grants/{user_id}` | Removes one grant. Idempotent: 204 when none exists, also after the user was deleted. |
| All users | `PUT /api/admin/providers/{id}/all-users` | Sets `{"enabled": true\|false}`, answering 204. Named grants are not touched. |
| Revoke all recipients | `POST /api/admin/providers/{id}/revoke-recipients` | Turns all users off and removes every named grant in one transaction; answers `{named_grants_removed}`. Either step alone would leave the other group's access in place. |

A recipient route on a per-user-key definition returns 409 `provider_not_operator_key`, and an
unknown definition 404. Writes stay allowed on a retired definition, so access can still be removed
after a retire. Bodies with unknown fields are refused.

On hosted deployments, keep named grants empty and **All users** off on all organization-funded
definitions until #4770 M1 passes or the owner revises #4540 D31. Admin create and Test can proceed.
The API accepts grant writes in M2, so the administrator enforces this rollout restriction.

#### What a recipient sees

- **The definition.** A granted user sees it in Settings under **Custom providers** with an
  **Organization key** badge (and a `credential_mode` of `operator_key` in `uzi provider list --json`), selects
  it with **Use as Claude source** or **Use as Codex source** (or `uzi provider use <name|id>`) and needs
  no key of their own. The row has
  no key controls, no **Test**, no latest-test result and no Edit, Retire or Delete; it reads "Managed
  by your admin; your organization provides the key."
- **Visible is not usable.** A granted user also sees an organization-funded definition that is
  retired, has no key or has a disabled key, but cannot select it: the row says why ("Your
  organization has no key for this provider yet. Ask an admin to add one", or that the key is disabled
  or the provider retired) and the server refuses with `provider_source_unusable`. The key's state
  shows as **No organization key** or **Organization key disabled**, never a "Set a key" prompt.
- **Evals.** A granted user can use it for a candidate on either engine (as that engine's selected
  source or by explicit provider ID) or for a lead or cross reviewer (by explicit provider). See
  [Use an organization-funded provider](./evals.md#use-an-organization-funded-provider).
- **Not granted.** A user who is not granted gets the same 404 or empty result as for an unknown id:
  the definition cannot be listed, read, selected or probed, and its name and URL are not disclosed.
  One exception: an eval you created while granted keeps showing you its frozen consent summary (the
  reviewer endpoint and provider ids) after a revoke, because you are its owner. It holds no key
  material, and a user who was never granted cannot obtain it.
- **Key routes.** For a granted user, Test, key set, key delete and key enable or disable are refused with a
  409 `provider_key_managed_by_organization` ("Your organization manages this provider's key"), before
  any key is read; an ungranted or revoked user gets the unknown-id 404.
- **After a revoke.** The user's selection stays set, so new runs are refused with
  `provider_source_unusable` (the effective-settings preview adds the detail `not_granted`); nothing falls back to a vendor token. Settings
  then shows "Your selected provider is no longer available." with a top-level **Stop using** (the same text for a
  deleted provider, so it discloses no name or URL). Clear it with `uzi provider use --none --engine claude`
  or `uzi provider use --none --engine codex` for the matching engine. The owner's runs show the provider's name only while the owner is currently
  granted.

#### Revocation and holds

For a run bound to an organization key, a revoke or rotation takes effect at its **next claim**.
A claim already delivered keeps its authority until the run ends. Cancel a run for an immediate
stop. A claim decides twice, once before
it opens the key (a denial there opens nothing) and again after the open and before delivery (a revoke
or key change committed in between delivers nothing), so a recipient never receives a key the
decision refused. A change committed after the final decision applies to the next claim. The checks run in
this order: the frozen key or revision changed (`provider_binding_stale`), then the grant
(`provider_not_granted`), then the destination allowlist (`provider_destination_not_allowed`).

- **`provider_not_granted` is an owner hold.** An issue, task or chat run whose owner is no longer
  granted parks as `paused` with `hold_reason: provider_not_granted`. It is never resumed by
  itself, and a later re-grant does not resume it or swap its key. Ask an admin for access, then
  **Resume** (`uzi run resume <id>`); the next claim checks again and parks again, opening nothing, if the grant
  is still missing. Or cancel it. See [the CLI reference](./cli.md#model-providers-uzi-provider) for how `uzi run get`, `run wait` and `run logs` show it.
- **A key change is final.** Replacing, disabling or deleting the organization key makes a queued
  run that was bound to the old key refuse with `provider_binding_stale` and never receive the new key;
  that hold cannot be resumed (cancel it and start a new run).
- **Judges and jobs end.** A judge or [job](./jobs.md#jobs-on-a-model-provider) bound to the key is
  not parked: when the grant is missing or the key changed it fails with the typed reason. A
  [Claude](#cross-check-on-a-claude-provider) or [Codex](#cross-check-on-a-codex-provider) checker
  bound to the key also finishes without parking. A revoked grant or a changed key decides the check
  unavailable at claim or at the final recheck. A Claude job a
  granted user starts with a product job token spends the key as that user's delegated authority; it is
  refused once the user is not granted.
- **Evals end.** An [eval](./evals.md#use-an-organization-funded-provider) trial bound to the key is not
  parked: at its next claim it fails with a reason that begins with the typed reason
  (`provider_not_granted`, `provider_binding_stale` or `provider_destination_not_allowed`; a detail can
  follow after a colon), and a retired definition fails a granted owner's not-yet-claimed trial as
  `configuration_invalidated`. A trial claim refused for these causes fails the whole eval with reason
  `configuration_invalidated`, so its remaining trials never start, and so does a trial admission refused
  for the same causes. A grade whose reviewer lost the grant, whose key changed or whose
  URL was removed before its grader input is delivered is refused before any model call and settles `reviewer_unavailable`, as is a grade whose
  definition was retired before the grade was admitted; retiring the
  definition after the grade was admitted does not stop it. An admin write
  that holds the definition past a short retry budget can also settle an in-flight grade
  `reviewer_unavailable`.
- **Inherited runs refuse.** A run that inherits its binding (MR rework, chat continuation, task
  review or then-fix) checks the same things before it is created, in the order identity, grant,
  destination, and answers 409 `provider_not_granted` when the user is no longer granted. Review and
  then-fix runs are created by the server, so their refusal is logged and no run is created.
  A schedule whose fire would inherit such a binding records the skip reason `provider_not_granted`
  (see [Scheduling](./scheduling.md#fire-outcomes)).
- **Retirement and source changes.** Retiring a definition stops new selections and fresh freezes,
  including CI fixes, judges and checkers that would use the retired source. Existing frozen runs and
  inheriting successors (MR rework, task review and then-fix) keep their binding while the grant, key
  and destination pass. Switching or clearing the source does not rebind them. New CI fixes, judges and
  checkers follow their own lane's current source and credential rules.
- **One observation limit.** A run held on a removed allowlist URL is re-queued once the URL is allowed
  again. If a revoke and a re-grant both land between two checks of that hold, the revoke is not
  observed and the run is re-queued. It is still safe, because its next claim decides again.

#### Stop access in an incident

These controls apply to both engines.

| Goal | Do | Effect |
|---|---|---|
| Stop everyone | Disable or delete the organization key | Takes effect at each run's next claim; bound runs that have not claimed go `provider_binding_stale`. Available after a retire. |
| Stop every recipient | **Revoke all recipients** (all users off and every named grant removed in one transaction) | Takes effect at the next claim. Removing only one of the two groups leaves the other group's access. |
| Stop new use | **Retire** | Stops new selections and fresh freezes. Existing frozen runs and inheriting successors keep their authority while the grant, key and destination still pass. |
| Take copies back | Rotate the key at the gateway | The only way: recipients, and code in their runs, receive the key and can copy it. |

Each admin control is labelled with its effect.

#### Residual risks and trust

These are accepted by the deploying organization; they are not promises of per-user isolation.

- **Recipients can copy the key.** A granted user and code in their runs can copy a key delivered
  to a worker on either engine. Revoking, disabling
  or deleting in uzi stops delivery to later claims. Rotate the key at the gateway to invalidate
  copies and set per-key spend limits there.
- **Claude runtime redirects.** A redirecting gateway can resend a selecting user's request body
  to the redirect destination and send the key to another path on the same host. With `x_api_key`
  it can also send the key to another host. Bearer auth is recommended.
- **Codex runtime redirects.** The pinned runtime can forward the request
  body and may forward the Bearer key beyond the allowlisted gateway. Admin **Test** refuses
  redirects on both engines.
- **Claude product-token jobs** may spend the key as the granted user (see above).
- **A shared identity at the gateway.** One key serves every recipient, so stored requests, logs or batches at
  the gateway may expose one recipient's work to another.
- **Instance custody.** The key is sealed under `UZI_SECRET_KEY`; rotating that invalidates it.
- **Revocation is at the next claim.** A delivered claim keeps its key until it ends.
- **No spend budget in uzi.** Use gateway-side limits.

- **Authorized users only.** Use of the key is restricted to the deploying organization's authorized users.
- **Boundaries.** The key is sealed under the instance key, not a user vault, so anyone who holds
  `UZI_SECRET_KEY` and database access can decrypt it ([vault threat model](./vault-threat-model.md)).
  Rotating `UZI_SECRET_KEY` makes it unreadable. Set it again after a rotation. For Codex, follow
  [Before rolling back an image (Codex organization keys)](#before-rolling-back-an-image-codex-organization-keys).
  For Claude, an image-only rollback to a release from before organization-funded definitions
  (before PR #4783) hides these definitions
  from that release's checks, so its 50-definition count can let the combined catalogue exceed 50. A
  later release lists and counts them. Their names also stay reserved: a pre-#4783 release refuses
  a new or renamed shared provider that reuses one (409 `provider_name_taken`) although its list does
  not show it. Use another name, or re-upgrade. Drain or cancel runs bound to an organization key
  before rolling back: an older image treats such a binding as stale, parking an issue, task or chat run as
  `provider_binding_stale` (a hold that survives a re-upgrade) and failing a judge or job. A schema
  rollback is refused once any operator-bound run exists, finished ones included; see
  [ADR-4324](../adr/4324-admin-shared-providers.md#amended-for-4540-m2-2026-11-29). For evals, also follow
  [Before rolling back an image (organization-funded evals)](#before-rolling-back-an-image-organization-funded-evals).

`uzi admin provider list` and `uzi admin provider get <id|name>`
are the read-only terminal view and need an admin-read token; they show each definition's mode and
whether an organization key is set, never key material, and `get` also shows whether all users is on and the
number of named grants. Design and the lock and rollback
details: [ADR-4324](../adr/4324-admin-shared-providers.md).

#### Before rolling back an image (Codex organization keys)

An image that predates #5028 M3 cannot use a Codex organization-funded eval binding. An image
that predates M2 also cannot use a Codex organization-funded source or run binding. Rolling back
past M1 also requires deleting the definitions. Retirement leaves the definition row in place.

1. **Drain or cancel affected work while the current API is running.** To roll back past M3, each
   eval owner drains or cancels the affected eval, waits for its trials and grades to end, saves any
   needed artifacts and deletes the eval with `uzi eval delete <eval-id>`. Follow step 1 of
   [Before rolling back an image (organization-funded evals)](#before-rolling-back-an-image-organization-funded-evals)
   for artifact export and holdout cleanup. To roll back past M2, also clear affected Codex selections
   with `uzi provider use --none --engine codex` as each selecting user and drain or cancel the
   remaining affected Codex runs.
2. **Stop the API and keep it stopped.** On Kubernetes, set `api.replicaCount: 0` in the authoritative
   GitOps source, sync it and wait until there are zero API pods. On Compose, stop the `api` service.
3. **Run the check** with `psql` against the API's primary database, inside `BEGIN READ ONLY;` and
   `ROLLBACK;`. It returns `blocker`, `user_id`, `provider_id`, `run_id` and `eval_id` in that
   order. Proceed only if the query succeeds and reports no blocker for the rollback target.

   ```sql
   SELECT 'codex_operator_definition' AS blocker, NULL::uuid AS user_id, p.id AS provider_id,
          NULL::uuid AS run_id, NULL::uuid AS eval_id
     FROM model_providers p WHERE p.engine = 'codex' AND p.credential_mode = 'operator_key'
   UNION ALL
   SELECT 'codex_operator_selection', u.id, u.codex_provider_id, NULL::uuid, NULL::uuid
     FROM users u JOIN model_providers p ON p.id = u.codex_provider_id
    WHERE p.engine = 'codex' AND p.credential_mode = 'operator_key'
   UNION ALL
   SELECT 'nonterminal_codex_operator_' || r.kind, r.user_id, r.model_provider_id, r.id, NULL::uuid
     FROM runs r
    WHERE r.model_provider_id IS NOT NULL AND r.harness = 'codex'
      AND r.model_provider_key_mode = 'operator_key'
      AND r.status NOT IN ('completed', 'failed', 'cancelled')
   UNION ALL
   SELECT DISTINCT 'codex_operator_eval_candidate', e.owner_user_id, c.provider_id, NULL::uuid, e.id
     FROM eval_candidates c JOIN evals e ON e.id = c.eval_id
    WHERE c.harness = 'codex' AND c.provider_key_mode = 'operator_key'
   UNION ALL
   SELECT 'codex_operator_eval_lead_reviewer', e.owner_user_id,
          (e.grade_config -> 'lead_reviewer' ->> 'provider')::uuid, NULL::uuid, e.id
     FROM evals e
    WHERE e.grade_config -> 'lead_reviewer' ->> 'harness' = 'codex'
      AND e.grade_config ->> 'provider_key_mode' = 'operator_key'
   UNION ALL
   SELECT 'codex_operator_eval_cross_reviewer', e.owner_user_id,
          (e.grade_config -> 'cross_reviewer' ->> 'provider')::uuid, NULL::uuid, e.id
     FROM evals e
    WHERE e.grade_config -> 'cross_reviewer' ->> 'harness' = 'codex'
      AND e.grade_config -> 'cross_binding' ->> 'provider_key_mode' = 'operator_key'
    ORDER BY 1, 2, 3, 4, 5;
   ```

4. **Resolve blockers on the current API, then stop it and repeat the check.**
   - **Past M3:** `codex_operator_eval_candidate`, `codex_operator_eval_lead_reviewer` and
     `codex_operator_eval_cross_reviewer` identify the eval by UUID in `eval_id`, with `run_id`
     NULL. The listed owner drains and deletes it as in step 1, including drafts and finished evals
     that still have a frozen binding. `nonterminal_codex_operator_eval_trial` and
     `nonterminal_codex_operator_eval_grade` also block this rollback, including runs left behind by
     a deleted eval. Use the run ID and the cancellation procedure in step 4 of
     [Before rolling back an image (organization-funded evals)](#before-rolling-back-an-image-organization-funded-evals).
     The M3 schema Down also refuses while any of the three Codex eval binding cases exists.
   - **Past M2:** `codex_operator_selection` and every `nonterminal_codex_operator_*` row block
     rollback. The listed user clears the selection or drains or cancels the listed run.
   - **Past M1:** `codex_operator_definition` also blocks rollback. Clear any selection that
     prevents deletion, then delete the definition through the admin
     `DELETE /api/admin/providers/{id}` route. The M1 migration Down also refuses while one exists.
5. **Replace the image while the API is still stopped.** Pin the older chart and API image with
   `api.replicaCount: 0` in GitOps, or pin the older image before starting the Compose service.
   Run any schema downgrade while the API is stopped. The M2 placement migration's Down is optional
   when rolling back to M1. Confirm the API is still stopped before image replacement and before
   restoring replicas or starting the service. If the current API restarted during the procedure,
   stop it and repeat from step 2.

#### Before rolling back an image (organization-funded evals)

An eval's Claude candidate or Claude reviewer can be bound to an organization key. An older image does
not know that a reviewer is organization-funded: it reads the reviewer as using a per-user key. And on an
older image, a grade run of a live eval still bound to an organization key can be claimed and handed the
key; only the older grader-input check stops the model call. So before rolling the image back past the release that
added organization-funded evals:

1. **Drain, with the current image running.** Every eval route is owner-scoped, so each eval's owner does
   this for their own evals. For every eval that carries organization-funded work, let it finish or cancel
   it (`uzi eval cancel`), and wait until its trial and grade runs have ended. Save anything you need
   (`uzi eval get`, `uzi eval report`, `uzi eval patch`): deleting an eval removes its trials, patches,
   grades, eval usage and holdout storage. Then delete it (`uzi eval delete`); a 409 "holdout cleanup is
   pending" means retry later. Never edit or delete `evals` or `eval_candidates` rows (`grade_config`
   included) with hand-written SQL: a delete bypasses the holdout teardown, and an edit can rewrite a
   frozen key mode. While an owner has not drained, the rollback stays blocked.
2. **Stop the API and keep it stopped.** While the API serves, a new organization-funded eval, admission or
   claim can appear after a clean check. Under GitOps with automated self-heal, set `api.replicaCount: 0`
   in the GitOps source (the sturdier option: a paused child Application can be re-synced by a parent
   app-of-apps), or first pause auto-sync and self-heal for the uzi Application; otherwise self-heal
   recreates the current API pod. Then scale the api Deployment to 0 and wait until its pod is
   gone. On compose, stop the `api` service. Confirm zero API replicas right before step 3 and again
   before step 4.
3. **Run the check below** with `psql` against the primary database, inside `BEGIN READ ONLY;` and
   `ROLLBACK;`. It needs `SELECT` on `eval_candidates`, `evals` and `runs`, and lists each blocker with its
   owner. Optionally, in the same session, `SELECT count(*) FROM pg_stat_activity WHERE datname =
   current_database() AND backend_type = 'client backend' AND pid <> pg_backend_pid()` must return 0. Run
   that probe as a superuser, the API's database role or a member of `pg_read_all_stats`: for other roles'
   sessions PostgreSQL hides `backend_type`, so the count would miss them. Run that way, another client,
   a monitor say, can only block the rollback here, never unblock it.
4. **Zero rows:** run any schema downgrade now, while the API is still stopped. Confirm zero API replicas
   again right before deploying the older image: under the pause-self-heal option of step 2, a parent
   app-of-apps can re-sync the paused Application, and a current image that restarts between the downgrade
   and that deploy re-applies the migrations on boot and could write a new organization-funded pin
   unchecked. If the current image came back, start over from step 2 and run the check again. Then deploy
   the older image, pinning the older chart version (a `0.*` target revision re-resolves to the newest
   chart), and restore `api.replicaCount` or self-heal. **Any rows:** start the current image again and
   find the rows with the step 3 check, which lists `blocker`, `owner_user_id`, `eval_id` and `run_id`; the
   run rows leave `eval_id` empty. Have the listed owners resolve them: for an `operator_candidate` or
   `operator_reviewer_pin` row, as in step 1; for a `nonterminal_operator_eval_trial` row, the owner runs
   `uzi run cancel <run-id>`, which ends the run if its eval was deleted. If that is refused with
   `eval_input_not_allowed`, the trial's eval still exists: find it with `uzi eval list` and `uzi eval get <eval-id> --json`, whose trials name their `run_id`. If the eval is still
   running, stop it with `uzi eval cancel <eval-id>`. If it has already finished, delete it with
   `uzi eval delete <eval-id>` and then run `uzi run cancel <run-id>` again. For a
   `nonterminal_operator_eval_grade` row, the owner runs `uzi run cancel <run-id>`. After the listed rows
   clear, repeat from step 2, including running the check again.

```sql
SELECT DISTINCT 'operator_candidate' AS blocker, e.owner_user_id AS owner_user_id, c.eval_id AS eval_id, NULL::uuid AS run_id
  FROM eval_candidates c
  JOIN evals e ON e.id = c.eval_id
 WHERE c.provider_key_mode = 'operator_key'
UNION ALL
SELECT 'operator_reviewer_pin', e.owner_user_id, e.id, NULL::uuid
  FROM evals e
 WHERE e.grade_config ->> 'provider_key_mode' = 'operator_key'
    OR e.grade_config -> 'cross_binding' ->> 'provider_key_mode' = 'operator_key'
UNION ALL
SELECT 'nonterminal_operator_' || r.kind, r.user_id, NULL::uuid, r.id
  FROM runs r
 WHERE r.model_provider_id IS NOT NULL
   AND r.kind IN ('eval_trial', 'eval_grade')
   AND r.model_provider_key_mode = 'operator_key'
   AND r.status NOT IN ('completed', 'failed', 'cancelled')
 ORDER BY 1, 2, 3, 4;
```

The run rows are a fail-closed backstop: a run of an eval that still exists is also listed by the
candidate or reviewer rows, and an eval delete leaves its runs behind, although their claims are refused
because the eval is gone. Only `completed`, `failed` and `cancelled` runs are finished; any other status,
`paused` or `recovery_wait` included, can still be claimed or resumed. Zero rows covers evals only:
every other organization-funded run, of any kind, follows the drain guidance above. The schema
downgrade itself refuses while an organization-funded candidate or reviewer exists, but it cannot see
runs or a newer image still running, which is why the API stays stopped and this check comes first.

## Gateways behind a private CA

For a Codex provider, the worker's extra-CA bundle is delivered to the Codex runtime with
TLS verification left on, so a private-CA gateway works there, but only on workers the controller recorded as
created with it (see the `workers.extraCA` upgrade note in [Configuration](./configuration.md)); a worker without
that record fails TLS until it is reprovisioned. The Codex provider cross-check checker passes the same
bundle to its runtime, so its private-CA gateway works under the same condition. A stalled connection fails with a
typed timeout (setup through the first model response is bounded at 10 seconds per runtime
root); it is reported as a certificate error only when the runtime reports one. This page does not
separately document the `workers.uidSplit` case for Codex; the paragraph below describes Claude.

The Test probe trusts the operator's `workers.extraCA` bundle (the chart also mounts it into the
api pod). For a Claude provider under the chart's `workers.uidSplit`, the Claude CLI runs as a different uid that
cannot read that bundle, so `workers.extraCA` reaches only the worker process there, not the CLI.
A private-CA gateway can therefore pass **Test** and still fail from a run on a uid-split worker.
Workers without `uidSplit` are covered. A site-list job runs on an isolated-lane worker, which
never takes the uid split, so `workers.extraCA` does reach its CLI even on a cluster that runs
`workers.uidSplit` for other workers (and the gateway must also be listed for the lane, see
[Provider gateways on the lane](./isolated-research-lane.md#listing-gateway-hosts); not yet
verified on a live cluster). Ask your operator which applies.

## Retire or delete

**Retire** (`uzi provider retire <name|id>`, or in Settings) takes a provider out of use but
keeps it in your list, where it still counts toward the 20-provider limit. A retired provider
cannot be edited or tested. **Delete** removes it for good and is web-only.

## From the CLI

`uzi provider list` shows NAME, ENGINE, URL, AUTH, MODELS, KEY (`yes`, `no` or `disabled`), TEST
(`<auth>/<tools>` from the last test, or `-`), RETIRED and MANAGED BY (`you`, or `admin` for an
[admin-shared definition](#admin-shared-providers), organization-funded ones included). For an
[organization-funded definition](#organization-key) you are granted, KEY shows the organization key's
state: `organization key`, `organization key (disabled)` or `organization key (none)` (the last two mean a
recipient cannot select it yet). `<name|id>` matches an id exactly or
a name ignoring case; when an owned and a shared definition have the same name, `use` and `test`
exit 2 and ask for an id. Refusals print the server's machine-readable `reason` after the message.
See [the CLI reference](./cli.md#model-providers-uzi-provider).
