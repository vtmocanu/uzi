---
title: Vault threat model
order: 40
audience: operator
---

# Vault threat model (per-user password-wrapped secrets)

The per-user vault (PRD #32) exists to make one class of attack materially
harder for **protected** users: a **passive operator read** of personal
Anthropic, OpenAI and Codex credentials. Before
the vault, every user's token was sealed under one master key
(`UZI_SECRET_KEY`) that lives in the API's environment — so anyone who could read
both the env (`kubectl describe`/exec, the Secret, Infisical, etcd) and the DB
could decrypt those tokens. Protected mode removes the personal credential's
DEK from persistent storage in plaintext. **Unprotected (Off)** mode deliberately
uses server-key sealing instead: DB plus server-key theft exposes those values,
as with forge bot tokens. A compromised running server can read credentials
while a protected vault is unlocked.

Design rationale lives in the PRD
([../prds/done/32-user-vault-password-wrapped-secrets.md](../prds/done/32-user-vault-password-wrapped-secrets.md));
this page is the as-built residual-risk list and the operator hardening steps.
[ADR-3507](../adr/3507-optional-credential-vault.md) records optional protection,
conversion and compatibility boundaries; [ADR-3508](../adr/3508-browser-vault-reunlock.md)
records browser re-unlock and its rollback boundary. Users should start at
[Vault choice](./anthropic-token.md#vault-choice).

## What the vault protects — and what it does not

- **Protected mode**: the user's `user_secrets` rows — four kinds today
  (`anthropic_token`, `openai_api_key`, `codex_auth`; the latter two share one
  default slot per user, separate from the Anthropic token's own default; and
  `anthropic_compatible_key`, a provider-bound gateway key that is never a
  default, never auto-eligible and never sent to Anthropic) —
  plus the per-account Codex login material in `codex_provider_account`. They
  are sealed with a per-user 256-bit DEK under normal operation. The DEK is
  stored wrapped under the password KEK: `secretbox(KEK, DEK)` where
  `KEK = Argon2id(login password, per-user salt)`. Eligible HTTPS browsers
  also receive a second, cookie-keyed DEK wrapper in `vault_browser_slots`
  (see [Browser re-unlock](#browser-re-unlock)). The KEK is derived at
  interactive unlock and discarded; the plaintext DEK lives in API process
  memory while unlocked and is gone on lock or restart. Persistent vault
  storage contains neither the KEK nor the plaintext DEK. **One narrow
  exception**: a Codex account's *recovery* slot (a successful provider result retained while
  its live commit cannot finish) is sealed under `UZI_SECRET_KEY` with the
  owner/kind-bound `master_aad` marker instead, but only when the owner's vault
  is locked at the exact moment a refresh needs to protect newly-rotated material — never the live,
  in-use login. A later reconcile pass re-seals that recovery copy under the
  user's DEK once the vault unlocks. This same protected login is what the
  Codex account-meter poller (PRD #1209 — see
  [rate-limits.md](rate-limits.md#codex-account-limits)) opens to read usage;
  it hands back only a sanitized reading and never the token itself, so it
  adds no new decrypted-secret surface beyond the one already covered here.
- **Not protected (by design)**: the forge **bot PAT**
  (`forge_connections.token_ciphertext`). The poller syncs issues 24/7 with no
  user present, so its credential cannot be password-wrapped. It stays sealed
  under `UZI_SECRET_KEY`, which therefore remains — for connection-level secrets
  and unprotected personal credentials. An operator can still recover the bot
  PAT; its blast radius is bounded by
  PRD #5's least-privilege checks (a Developer-role bot on protected repos).
- **Not protected (by design)**: an **organization key** for an admin-shared
  provider definition (`credential_mode = operator_key`,
  [Organization key](./providers.md#organization-key),
  `model_provider_operator_keys`). It belongs to the instance, not to a user, so
  it has no user DEK or password KEK: it is sealed with `UZI_SECRET_KEY` (the
  instance secretbox) with additional authenticated data bound to the
  definition's id, which stops a ciphertext copied to another definition from
  opening. An admin or operator who holds `UZI_SECRET_KEY` and database access
  can decrypt it. No route or CLI reveals it; the admin Test path is the only
  place the API process decrypts it, and it clears the plaintext copies it
  controls, not the Go strings the HTTP decoder and request builder make.
  Rotating `UZI_SECRET_KEY` makes it unreadable; there is no re-encrypt path,
  so the admin must set it again. Granted recipients' runs also receive it
  (the claim path is the second place the API process decrypts it), and
  recipients can copy it: see residual 10 below.

## OIDC-only users: the vault passphrase (PRD #45)

An OIDC-only user (JIT-provisioned or linked via SSO with no password ever
set) has no login password for the KEK above to derive from. When protected
or explicitly enabling protection, this user sets a dedicated **vault
passphrase** through a create-only endpoint,
running the exact same Argon2id derivation path (`api/internal/vault/vault.go`)
and enforcing 12–1024 UTF-8 bytes — the KEK's
real strength (residual risk 1, below) is unchanged by which secret feeds it.
The DEK hierarchy underneath is identical; the vault has no notion of whether
the string it was handed at creation was a password or a passphrase. Changing
or recovering a lost passphrase is deferred (deleting and re-creating the
vault would lose already-sealed secrets) — a documented limitation, not an
oversight. See [auth-design.md](auth-design.md#oidc-single-sign-on) for how
this fits into the OIDC login flow. Off users need no passphrase or wrapper.
Linking SSO to an existing password account retains its mode and password
semantics.

## Browser re-unlock

A verified interactive password login, vault unlock or enrollment can mint a
browser keyslot for a protected user on HTTPS. It adds a second DEK wrapper;
the password wrapper remains. The random 256-bit wrapping key travels in
`__Host-uzi_vault_slot`, a **Secure, HttpOnly, SameSite=Strict, host-only**
cookie (no Domain) with **Path=/**. The `__Host-` prefix stops a same-site
sibling origin from planting a cookie of that name to drain the unlock budget;
the web server logs no requests. Cookies are not isolated by port: any other
HTTPS service on the same hostname receives this cookie (as it does the
session cookie) and can replace it, so deployments must not run untrusted
services on uzi's hostname, on any port. The database stores the wrapped DEK, owner,
slot/browser IDs, expiry, token version, vault epoch and slot generation.
Neither `UZI_SECRET_KEY`, the JWT secret nor other server-at-rest material
opens that wrapper without the cookie key. AES-GCM AAD binds it to the
owner and slot ID (`browserAAD` in `api/internal/vault/browser.go`).

**Residual:** a stolen keyslot cookie plus a database snapshot containing its wrapped DEK permits offline DEK recovery, without a valid session.
This is a new bearer unlock capability: theft of the keyslot and a valid
session also permits online restoration while authorized, with that session's
CSRF token. Server-side expiry and revocation prevent future online restores
but cannot invalidate copied key material.

Online restore additionally requires a valid session and the existing
incoming JWT-bound **X-CSRF-Token**, including on **GET/HEAD**. Strict
protects across sites, not sibling origins on the same site; HttpOnly does
not prevent an active same-origin script from issuing authenticated requests.
Missing or invalid CSRF leaves normal safe-read behavior unchanged, with
no slot access, unlock-limiter reservation, restore or promotion
(`browserAuthHook` in `api/internal/handler/browser_session.go`).
Eligible attempts share the owner's manual-unlock limiter; failures consume
budget and successful restore refunds its reservation. A definitive rejection
(malformed cookie, missing, expired or revoked slot, wrong key, stale session)
also clears the slot cookie, so a grant revoked from another browser stops
draining that budget; transient failures keep the cookie.

**Re-unlock automatically in this browser** is default-on **account-wide**
permission, despite its label. Turning it off revokes every browser's slots;
turning it on alone mints nothing. Minting waits for a verified interactive
unlock, password login or enrollment. Seed/boot unlock, the OIDC callback,
restore and CLI authentication cannot mint. HTTP deployments never mint or
emit a secret keyslot cookie and require manual unlock after restart.

Browser identity is signed into the session JWT, stable across rolling
refresh; a fresh login gets a new ID. Legacy JWTs remain compatible with
normal authentication; an interactive HTTPS unlock can add an ID without
extending their expiry. At most **32 browser slots per user** are retained;
minting replaces that browser's slot, removes expired rows and trims oldest
other slots. The admin setting `vault_reunlock_days` defaults to **7** and
accepts **1–30** days. Expiry is fixed at mint time to the earlier of that
lifetime and the minting session's expiry. Refresh and restore do not extend
it; lowering the setting affects new slots. Slot expiry does not evict a
DEK already cached in API memory.

Explicit **Lock vault** durably revokes the owner's slots and evicts the
cached DEK. Global logout revokes sessions and slots but retains an already
cached DEK on acknowledged success. Password changes, disabling automatic
re-unlock, switching protection Off, vault recreation and deactivation revoke
slots. Revocation uses a monotonic slot generation separate from the
ciphertext-mode epoch; mint, restore and lifecycle changes serialize under
the owner lifecycle mutex and transactional owner fences. Restore checks
the original authentication snapshot and expiry after waiting, then publishes
the DEK after acknowledged commit.

The web client marks hidden-tab requests passive; passive requests and
WebSocket connections do not restore. Opening or focusing a tab makes a
foreground status request eligible to restore, attempt to clear the lock-notice
episode and best-effort promote the owner's `vault_locked` recovery parks.
Runs of a user who keeps the vault still wait after a restart until that user opens or focuses a uzi tab.

The CLI does not get a keyslot here.
Unattended continuity is outside this feature's scope.

Losing a password/passphrase does not imply immediate loss while usable key
material remains (for example a cached DEK or usable browser grant). Losing
both the password/passphrase and remaining usable key material makes protected
contents unrecoverable; this feature adds no passphrase-change or recovery
workflow. The only way back is the destructive
[admin-issued account reset](#admin-issued-account-reset) below.

This threat-model review records the bearer capability and accepted residuals.
Executed checks and independent security review evidence belong in the
implementation PR; this analysis does not certify those checks.

## Admin-issued account reset

An admin can issue a one-time reset link for another active, non-seed user
(PRD #3989; flow in [Auth design](./auth-design.md#accepted-limitations)). It
never restores vault contents; a `password` link also restores password access,
and a `vault_only` link grants no access.

- **What redemption deletes.** Every `user_secrets` row of every kind and every
  Codex account (live and recovery slots), whatever their sealing marker, plus
  the vault wrapper and all browser re-unlock grants. The account becomes
  protected with no wrapper; after a `password` link the next password login
  creates a fresh vault (after a `vault_only` link, see below). The
  reset never rewraps or reuses a cached key, even while the vault is unlocked,
  so it cannot be used to read the user's credentials. Forge connections,
  repos, schedules, run history, settings, CLI tokens and product OAuth grants
  are untouched apart from credential references: the sidebar's Codex account
  list is cleared, references to deleted credentials in judge, worker, run and
  schedule settings and in run credential history become empty, and per-credential
  rate-limit and Codex account state is deleted with its credential.
- **Admin takeover.** An admin can take over any non-seed account that has a
  password, other admins included, by issuing a `password` link and redeeming it
  themselves with a password they choose. A `vault_only` link cannot do this: it
  sets no password and signs no one in, so its holder can delete the user's
  credentials, vault and sessions without proving identity but cannot take the
  account over. The admin never learns the user's old password and cannot read the
  deleted credentials, but then controls the account's non-vault data. Issuing
  needs no admin re-authentication. Issue and redeem are logged
  (`reset link issued`, `reset link redeemed`, with user ids and whether the
  target is an admin, never the token). The seed admin and the issuer's own
  account are refused. A link is void if its issuer is later deactivated or
  demoted.
- **SSO-only instances.** With password login disabled, the web app offers no
  way to create the fresh vault: it is created at the first password sign-in
  once an administrator turns password sign-in on, or through
  `POST /api/vault/enable` with the new password from an SSO session. Until
  then the user can sign in through SSO but cannot store model credentials. This
  applies to a `password` link redeemed on such an instance. A user with no
  password (SSO-only account) gets a `vault_only` link instead (below).
- **Vault-only reset (users with no password).** An admin can issue a
  `kind=vault_only` link for an account that has no password. Redeeming it asks
  for no password, ends the user's browser sessions (`token_version` bump) and
  denies approved CLI login requests. It deletes the same credentials, Codex
  logins and vault as a password reset and leaves the account protected with no
  vault. The user signs in through SSO, the app-wide banner asks for a new vault
  passphrase through the existing create path (`POST /api/vault/passphrase`),
  and they add their credentials again. An account linked to both SSO and a
  password gets a `password` link. The seed admin, the issuer's own account and
  deactivated targets are still refused.
- **Running runs.** A run already executing keeps the credential its worker was
  issued until it ends; stopping or fencing active runs is out of scope. The
  same holds for a claim whose delivery committed before the reset (the reset
  waits for it). A Claude or chat claim for a run created before the reset,
  assembled but not yet delivered when the reset commits, delivers nothing:
  it parks on `credentials_reset` (a job, judge or cross_check claim fails
  instead). A run created while the reset transaction is still open is not
  covered by this check, since the reset marker carries the transaction's
  start time: if its claim opened the old credential before the reset
  committed, it is delivered on that credential. A running run's
  Codex refresh writes against a deleted account fail closed. Queued runs are
  not claimed until the new vault exists and is unlocked. After that, a
  Claude-harness or chat run created before the reset that finds no model
  credential at claim parks (`paused`, `hold_reason` `credentials_reset`)
  instead of failing. It resumes automatically when the owner adds a credential
  (promoted on secret create, vault unlock and the periodic sweep), parks again
  if the credential vanishes before the claim, and refuses manual resume with
  409. Judge, job and cross_check runs are unchanged, and runs created after the
  reset fail without a credential. A Codex run created before the reset has its
  Codex login binding frozen and its bound login deleted, so it fails terminally
  ("the bound Codex login is unavailable after your account reset; start a new
  run", `fail_origin` `credential_unavailable`). Claude runs that resolve to an
  auto-bound worker wait in the credential pool (`pool_wait`) until a credential
  exists.
- **Uncertain outcome.** If the commit cannot be confirmed the redeem call
  returns `503` with "the reset could not be confirmed; try signing in with the
  new password, or ask for a new link" for a `password` link, or "...try signing
  in with single sign-on, or ask for a new link" for a `vault_only` link.

## CLI unlock: authenticated guessing and key custody

`GET /api/vault/status` and `POST /api/vault/unlock` accept either a session
cookie or a Bearer CLI token. A stolen `uzc_` token therefore exposes an
authenticated online guessing surface for its owner's login password or
OIDC vault passphrase. Authentication runs before the unlock limiter;
cookie sessions and every CLI token for the same user share the per-user
unlock budget. Changing tokens or client IPs does not grant that user a
fresh budget. Rate-limited requests return HTTP 429 with `Retry-After`;
the CLI submits once, reports a sanitized retry hint, and does not retry
automatically.

Cookie CSRF protections are unchanged: cookie-authenticated unlock POSTs
still require CSRF validation. Bearer authentication takes its own path
without CSRF, ignores cookies, and never falls back to a cookie session
after a token failure. `POST /api/vault/lock` and
`POST /api/vault/passphrase` remain cookie-only.

Unlock never creates a vault. Wrong-password and no-vault attempts both
return HTTP 403 with `incorrect password` (CLI exit 3), so the unlock
response does not disclose whether a vault exists. The no-vault path
performs the same-cost derivation burn used for timing equalization.

CLI unlock adds no CLI key custody or browser slot; it uses the password
wrapper and existing API memory cache. The CLI accepts the owner's secret
through hidden terminal input or explicit non-terminal `--password-stdin`, with a 1 MiB
input bound; it has no password-valued flags, arguments, environment
setting, or persisted re-unlock key. Terminal input fails closed on cleanup
failure and no password is submitted. Agents must direct the owner to
unlock without soliciting or reading the secret. See
[CLI vault usage](cli.md#vault-check-status-and-unlock).

## Residual risks (accepted)

1. **`users.password_hash` is an offline brute-force oracle — the dominant
   residual.** An operator with the DB can crack the login password against the
   stored Argon2id hash; recovering it yields KEK → DEK → tokens. The vault's real
   strength is therefore **password entropy + Argon2 cost**, not the 256-bit DEK.
   As shipped, the KEK derivation uses the same Argon2id cost as the login hash
   (t=2, 19 MiB, p=1) and the password floor is 12 characters. Raising the KEK
   cost for a vault-protected deployment is a one-line change in
   `api/internal/vault/vault.go` (the `kek*` consts); the no-vault unlock
   timing-equalization burn derives with those same params, so it tracks any bump
   automatically. Consider also raising the password floor.
2. **The seed admin is exempt.** `UZI_SEED_PASSWORD` and
   `UZI_SEED_ANTHROPIC_TOKEN` are environment variables: an operator reads the
   token directly or derives the KEK from the seeded password. A **protected**
   seed admin is **boot-unlocked** when the seed password remains configured,
   keeping its DEK in memory. An Off seed admin skips boot unlock and is not
   implicitly enrolled. See the hardening steps below.
3. **A credential that ever existed master-sealed may remain exposed in backups.**
   This includes values stored Off, legacy material and the protected Codex
   recovery exception. Enabling protection or lazy rewrap improves current
   storage but cannot erase earlier DB snapshots readable with the server key.
   **Rotate credentials** to address that exposure; enabling displays rotation
   advice. The admin migration count reports remaining master-sealed secrets.
4. **A live-pod memory dump captures cached DEKs and in-flight plaintext.** With
   until-restart caching and overnight autopilot, DEK-in-RAM is the *common* state.
   `kubectl debug` + `SYS_PTRACE` on `/proc/1/mem` wins. This is an active, noisy,
   auditable attack (unlike the passive read the vault closes). Environmental
   mitigations: admission policy blocking ephemeral/privileged containers, and
   audit alerts on `pods/exec` and `pods/ephemeralcontainers`. An optional
   idle-timeout auto-lock is a possible future knob (off by default — it would
   break overnight runs).
5. **A trojaned uzi image** that logs passwords or tokens at next use defeats
   everything. Mitigations are environmental: GitOps drift detection and image
   signing.
6. **The worker holds the plaintext token for a run's duration** (delivered in the
   claim payload). Unchanged by this PRD; short-lived per-run tokens are a future
   PRD.
7. **The DEK cache is per-process.** A singleton API with coordinated
   **Recreate** replacement is a required compatibility boundary. Mixed-version
   API operation is unsupported; independently unlocking replicas is not a
   supported alternative. Do not replicate DEKs across pods. The chart already
   enforces this deployment shape; see [ADR-3507](../adr/3507-optional-credential-vault.md).
8. **The AAD no longer pins a ciphertext to a *row*, only to `(user, kind)`
   (PRD #104).** Each sealed secret is bound to `user_id || 0x00 || kind` as
   additional authenticated data (the raw 16-byte UUID, one zero byte, then
   the kind bytes), for both DEK and new `master_aad` personal material. Legacy
   `master` remains readable with nil AAD; unknown markers fail closed. Thus a
   DB-write operator who moves a ciphertext
   between users or between kinds gets a GCM authentication failure rather than a
   working key. That guarantee is intact. What changed is that a user may now hold
   several `anthropic_token` rows, and all of them share one AAD — so swapping two
   of the *same user's own* tokens between rows authenticates cleanly. The
   consequence is a mislabeled credential, not disclosure: nothing is decrypted
   that the operator could not already decrypt, and the swap is confined to one
   account. Accepted deliberately: widening the AAD to include `user_secrets.id`
   would be strictly better, but it is not backward compatible — every existing
   ciphertext was sealed without the id and would stop opening — so it needs a
   re-seal migration of its own. This residual sits inside the DB-write threat
   model, which is already outside the passive-read model the vault was built for.
9. **A provider key is bound to its provider by an unsealed pointer.** An
   `anthropic_compatible_key` row names its provider through
   `user_secrets.provider_id`, and the provider's `base_url` lives unsealed in
   `model_provider_revisions`. A database-write adversary could re-point
   `provider_id` (with its `provider_scope_id`) at another provider the same
   user may use, that is one of their own or an admin-shared definition
   ([ADR-4324](../adr/4324-admin-shared-providers.md)), or rewrite the
   provider's `base_url`, and so redirect where the key is sent. Binding the
   provider id into the AAD would not close this: the URL is unsealed, so the
   adversary can change the destination without touching the ciphertext. The
   api limits the destination to the operator allowlist at save time; a
   database-write adversary is outside that check, which is the same threat
   model as residual 8. The api fixes a shared definition's `base_url` and auth
   style at creation and its admin edit cannot change them, but that is an api
   rule, not a database one: a database-write adversary who rewrites a shared
   revision's `base_url` redirects every user's key attached to it, not one
   user's. Each user's key stays sealed under that user's own `(user, kind)`
   AAD, and the admin never holds it.
10. **An organization key is spent by every recipient, and a copy cannot be
    taken back.** A user an admin grants an organization-funded definition
    ([Organization key](./providers.md#organization-key)), and code in that
    user's runs, receive the key in the run's provider credential and can copy
    it. Revoking a grant, switching all users off, disabling the key or deleting
    it stops the key reaching later claims at each run's next claim; a claim
    already delivered keeps it until the run ends, and a copy already taken is
    revoked only by rotating the key at the gateway. Accepted by the owner
    (PRD #4540 D4); use gateway-side spend limits. A redirecting gateway can
    resend a selecting user's request body to the redirect destination, and can
    send the key to another path on the same host (or to another host under
    `x_api_key`); bearer auth is recommended, not required, and the allowlist
    controls where requests start, not where redirects go (D6). A job started
    with a product job token for a granted user may spend the key as that user's
    delegated authority (D9). One gateway key is a shared identity, so
    gateway-side stored requests, logs or batches may expose recipients' work to
    one another. The key's recipients are trusted for this; uzi does not
    provide per-user isolation at the gateway. Recipients are the users an admin
    named (or all users, when switched on): the database-write adversary of
    residuals 8 and 9 can also add a grant, so the grant table is inside the same
    threat model.

## Hosted worker join tokens (PRD #58)

[Hosted workers](hosted-workers.md) (k8s only) introduce a second secret this
vault does not touch: the worker's own join token. Two residuals, both
accepted and bounded rather than closed:

1. **The token is plaintext in etcd for the worker's lifetime.** The
   controller delivers it as a file-mounted k8s Secret (never an env var —
   the same `/proc/<pid>/environ` leak class [proc-hardening.md](proc-hardening.md)
   closes for the worker's own credentials), and a k8s Secret is
   base64-encoded, not encrypted, at that layer by default — even with etcd
   encryption-at-rest enabled, protection needs an encrypting provider
   configured for the `secrets` resource specifically (an
   `EncryptionConfiguration` with the resource merely listed is not enough),
   and it is not retroactive: a Secret written before that provider was
   configured stays plaintext in etcd until something rewrites it, so a
   worker join token already delivered is not automatically protected just
   because the cluster operator turns on encryption-at-rest later. Anyone
   who can read it can
   impersonate that worker: claim its owner's runs, and receive their
   decrypted forge PAT and Anthropic token in the claim response. Bounded by
   the worker namespace holding nothing else and the controller's own RBAC
   being create/delete-only on Secrets (it never reads one back, so a
   controller compromise cannot harvest the whole fleet's tokens in one
   call). Per-worker rotation is a future PRD.
2. **While a token is pending delivery, its sealed copy sits in Postgres
   under `UZI_SECRET_KEY`** — the very key this vault exists to stop relying
   on for the Anthropic token. This is temporary: the api destroys the
   sealed copy the moment the worker actually authenticates with it, proving
   delivery. `WORKER_HOSTING_PENDING_TOKEN_TTL` (default 1h) bounds the
   worst case — a controller that never picks the token up (chart not
   deployed, controller down, hosting disabled mid-flight) — by expiring the
   buffer instead of leaving it at rest indefinitely. The expiry sweep runs
   regardless of whether hosting is currently enabled, since a stack that
   provisioned workers and then turned hosting off is exactly the case that
   would otherwise strand ciphertext.

See `ARCHITECTURE.md`'s [worker controller](../ARCHITECTURE.md#worker-controller-k8s-only)
section for the RBAC this leans on, and the PRD's Decision 3 for the full
reasoning.

## Operator hardening

For the seed admin, after first boot:

1. Confirm **Protect my credentials with my password (vault)** is On in
   Settings; enable it if the account is Off, then confirm the protected vault
   is unlocked. Fresh seed accounts start Off, so re-saving a token alone does
   not add password protection. Use a strong account password: this feature
   adds no change-password endpoint, and re-registering does not rewrap an
   existing account's DEK. Protected accounts unlock with their current password.
2. Rotate `UZI_SEED_ANTHROPIC_TOKEN` (it was readable from the env) and save the
   replacement only after confirming protected/unlocked status. That save is
   DEK-sealed under the protected vault. If the account remains Off, the
   replacement remains server-key-sealed and does not meet this hardening
   objective. See [Vault choice](anthropic-token.md#vault-choice).
3. Once the account and credentials are self-sufficient, remove `UZI_SEED_*`
   (including `UZI_SEED_PASSWORD` and `UZI_SEED_ANTHROPIC_TOKEN`) from the
   deployed environment. This stops seed boot-unlock; a protected account
   then needs an eligible browser restore or interactive unlock after a restart.

## Rollout note

The original PRD #32 rollout required existing users to unlock before work
could claim. Protected users now need an eligible browser restore or
interactive unlock after restart. Off users need no unlock after restart and receive no vault-lock notice.

Migration 00373 sets existing users to protected, including wrapperless users,
without migrating ciphertext. If any users exist, it seeds Required policy;
an empty database gets Optional before seed-admin creation. New enrollment
chooses an explicit mode under current policy; login, seed boot unlock and
ordinary unlock do not enroll Off users. Admin policy changes neither convert
nor re-seal existing material. Required leaves existing Off users runnable with
a persistent enrollment prompt.

Enabling/disabling atomically converts personal secrets and both live/recovery
Codex account slots. Limits are **10,000 material rows, 64 MiB ciphertext per
user**, with **64-row/1 MiB batches** and a **two-minute lifecycle deadline**.
Recovery slots count separately; an account's live/recovery pair must fit
1 MiB together. Disabled secrets and unused/orphan accounts count. Resource-limit
refusal reports measured totals and limits and leaves material and mode
unchanged. Use existing credential-management removal controls before retrying;
removing aliases need not free canonical accounts. Orphan-account remediation,
including a dedicated deletion API, index or UI, remains deferred; there is no
orphan cleanup workflow to follow.

A confirmed abort rolls back the conversion. A lost commit acknowledgment is
**uncertain**, not proof that the database is unchanged: the unpublished key
is discarded, reconciliation uses a fresh connection and applicable locks,
and the user must refresh status and unlock if protected. Do not compensate
by deleting a wrapper.

Keep the API singleton and replace it with Recreate; do not run mixed API
versions. Additive columns use constant defaults to avoid user/ciphertext
rewrites, but ALTER TABLE locks and immediate CHECK validation scans have
production-dependent duration. Plan maintenance and backups; no production
size or migration-duration claim has been established. Down migration refuses
any unprotected user or `master_aad` in secrets or either account slot. Use
the **new binary** to convert safely before down; simply starting an older
binary is unsafe because it rejects `master_aad`. See
[ADR-3507](../adr/3507-optional-credential-vault.md) for the protocol and measured
fixture evidence.

Migration **00379** adds browser-slot storage and the users revocation trigger.
Its immediate CHECK validation and ACCESS EXCLUSIVE locks have
production-dependent, unmeasured duration and availability impact; constant
defaults do not eliminate those costs. Keep singleton/Recreate deployment.

**Before starting a pre-keyslot binary, delete or invalidate all browser
slots, in this order:** stop every keyslot-aware API instance and let
in-flight requests drain, then delete the slots (for example with migration
00379 Down, which drops `vault_browser_slots`), and only then start the older
binary. While a keyslot-aware API still serves requests, an interactive unlock
can mint a slot after the deletion. An older binary does not enforce
these revocations; retained rows could otherwise survive logout/lock there.
A compatible re-upgrade must not resurrect pre-rollback grants. Migration
00379 Down drops the slots table; this is separate from 00373's mode and
ciphertext rollback restrictions above. See [ADR-3508](../adr/3508-browser-vault-reunlock.md).

## Vault-lock Slack notice (PRD #890)

A restart drops protected users' cached DEKs (see residual #7), causing the
stall this section describes until browser restore or interactive unlock.
This applies after later restarts as well as the first vault rollout.
Browser grants do not unlock at boot. A boot
reconciler now closes the "nothing tells the user" gap directly: for each
protected, vault-having, Slack-linked user whose locked vault is blocking `queued`/
`awaiting_approval`/`awaiting_input` work or a due schedule, it DMs them to
unlock, once per lock-episode — deduped on `user_vaults.lock_notified_at`
(atomic across replicas) and cleared on successful interactive unlock or
browser restore. A notice may already have been sent before a tab restores the vault. It is
gated by `UZI_VAULT_LOCK_NOTICE_ENABLED` (default on) and the same per-user
`slack_notify` gate every other DM uses.

**Nothing new is leaked.** The DM goes only to the owner's own confirmed
Slack DM, and the owner already sees their own lock state in-app (the
`VaultLockedBanner` and `GET /api/vault/status` / `/api/me`) — lock/unlock
state is not a protected secret; the indistinguishability requirement above
is about an unauthenticated or other-user probe, not about telling the
authenticated owner their own state. The DM body is a fixed, cause-neutral
title and text plus an in-app deep link — never the password, KEK, or DEK.

**Residual #7 interaction.** Lock state is per-process; the singleton/Recreate
requirement avoids cross-pod cache and notice inconsistencies. Off users have
no wrapper or lock-notice episode.
