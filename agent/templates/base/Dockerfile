# syntax=docker/dockerfile:1

# The `base` worker template (PRD #18): the minimal image every worker starts
# from. Heavy/system-dependency variants (e.g. templates/jvm) FROM this same node
# base and add layers on top; they MUST keep every guardrail-relevant layer here
# intact (the PRD #51 worker/runner uid split + root-entry setpriv drop, tini, no
# secrets). `docker compose` selects the template via the WORKER_TEMPLATE
# build/compose var (default `base`).
#
# Unlike the api image (distroless), the worker CANNOT be distroless: M3's Claude
# Agent SDK spawns a real Bash tool and the git flow needs git + coreutils. This
# is a minimal Node 26 + git + bash base (digest shared with web/Dockerfile), run
# as a non-root user (PRD §Worker runtime).
FROM node:26-alpine@sha256:40cd011b55415bc894e45b02fdd5a5dfde056921b7d23a64c74f80497af48797 AS runtime
WORKDIR /app

# git for clone/fetch/worktree (git-daemon for git-http-backend); bash for the SDK Bash tool (M3); tini as PID 1 so
# SIGTERM reaches the worker and it shuts down cleanly. curl + xz + tar for the
# pinned nix/devbox downloads below. setpriv (util-linux) is the PRD #51 A1 drop
# wrapper the root entrypoint uses to drop root -> worker keeping only
# CAP_SETUID/SETGID ambient; the busybox setpriv applet CANNOT `--reuid`, so the
# grep asserts the util-linux binary is the one on /bin/setpriv (fails the build
# otherwise).
#
# docker-cli + docker-cli-compose + docker-cli-buildx (Alpine community, PRD #83
# Decision 1): the docker CLIENT only — there is NO `dockerd` in any image. It is
# INERT without a daemon: DOCKER_HOST is NOT baked (Q3/keystone set it at run time
# only when a sidecar is wired), so `docker …` on a sidecar-less worker fails loudly
# ("cannot connect to the Docker daemon") rather than reaching for a host socket, and
# the Bash guardrail denies docker outright until a daemon is wired. compose ships the
# v2 subcommand plugin (`docker compose`), buildx the build plugin.
# Retry apk on a transient Alpine-mirror blip (issue #739). 5 attempts, n*3s backoff;
# the setpriv assertion stays outside the loop (it is not a network step).
# /bin/stat and /usr/bin/timeout (busybox applets) are the fixed runner-uid helpers agent/src/claude-global-config.ts runs
# (a bounded `stat -c` probe and the timeout wrapper); the assertion fails the build if either is missing or
# `stat -c` does not print the expected fields.
# Each assertion runs in its own `{ ... || fail "<label>"; }` group, so a failed build prints one
# `worker image assertion failed: <label>` line naming it; the root-ownership label also prints the record
# the build step observed for / (the builder's view only, not proof of a host cause). Acceptance is unchanged.
# acl (#4486): /usr/bin/getfacl is the managed-bare ACL observer the epoch proof runs by absolute path.
# git-daemon: Alpine ships git-http-backend only in this subpackage; native smart-HTTP tests
# (handler recovery-restore LiveDB, pushbroker, e2e/forge-fake mr-get) need it. Inert: nothing starts git-daemon.
# uuidgen (#5272): names changelog fragment files as the fragment guide documents (util-linux subpackage; busybox has no applet).
RUN fail() { echo "worker image assertion failed: $*" >&2; exit 1; }; n=0; until apk add --no-cache git git-daemon bash tini curl xz tar setpriv acl uuidgen docker-cli docker-cli-compose docker-cli-buildx; do n=$((n+1)); [ "$n" -ge 5 ] && { echo "apk add: giving up after $n attempts" >&2; exit 1; }; echo "apk add failed (attempt $n/5); retrying in $((n*3))s" >&2; sleep "$((n*3))"; done \
    && { /bin/setpriv --help 2>&1 | grep -q -- --reuid || fail "setpriv lacks --reuid"; } \
    && { test -x /bin/stat && test -x /usr/bin/timeout || fail "stat/timeout helpers missing"; } \
    && { root_stat=$(/usr/bin/timeout -s KILL 2 /bin/stat -c '%u|%g|%a|%F|%n' -- /) || :; printf '%s\n' "$root_stat" | grep -q '^0|0|[0-7]*|directory|/$' || fail "builder root ownership: stat of / in the build step printed '$root_stat', want 0|0|<mode>|directory|/ (see e2e/codex-private-ca/README.md 'Build failure triage')"; } \
    && { test -x /usr/bin/getfacl && /usr/bin/getfacl --version | grep -q '^getfacl ' || fail "getfacl missing or unexpected"; } \
    && { test -x /usr/bin/setfacl || fail "setfacl missing"; } \
    && { test -x "$(git --exec-path)/git-http-backend" || fail "git-http-backend missing"; } \
    && { uuidgen --random | grep -E -q '^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$' || fail "uuidgen output not a lowercase v4 UUID"; }

# Three runtime uids (PRD #51 A1 + PRD #1171 M1). `worker` (uid 10001) holds the run
# credentials (join token, forge PAT, Anthropic token) and does all credentialed work;
# `runner` (uid 10002) is the distinct, cap-less uid the worker spawns the untrusted
# code-execution surfaces under (M4). uid 10003 (`runner-cmd`) is the PRD #1171
# credential-free command-root identity (the Codex adapter's shell + fileop callbacks),
# OS-isolated from the provider credential (uid 10002) -- a distinct uid means it cannot
# read the provider root's mode-0400 /proc/<pid>/environ, its owner-only trees, or the
# dedicated-group managed-auth session path. It is given NO credential/PAT and is
# outside both `worker` and `codex-session`; its primary group `runner-cmd`
# (gid 10003) lets setpriv `--regid 10003` resolve, and it joins group `runner` as a
# supplementary member so `--init-groups` grants the `runner` group -- letting a command
# root write the shared setgid group=runner, group-writable run worktree and read the
# group-accessible /nix toolchain (`/nix` is worker:runner),
# exactly as the `runner` uid does today. Numbered to match the k8s remote-worker design
# intent (worker 10001 / runner 10002 / runner-cmd 10003). `worker` joins group `runner`
# so it can reach runner-group trees. A dedicated `codex-session` group (gid 10004)
# contains only worker + provider runner, so managed-auth roots can expose traverse-only
# parents plus credential-free sessions without granting the provider the broad `worker`
# group; `runner-cmd` is deliberately excluded. The group is added in a late layer so it
# does not invalidate the heavy toolchain cache.
# The accounts are created EARLY so /nix + /data can be chowned to them
# below; the entrypoint drops root -> worker at run time.
RUN addgroup -g 10001 worker && adduser -u 10001 -G worker -h /home/worker -D worker \
    && addgroup -g 10002 runner && adduser -u 10002 -G runner -h /home/runner -D runner \
    && addgroup -g 10003 runner-cmd && adduser -u 10003 -G runner-cmd -h /home/runner-cmd -D runner-cmd \
    && addgroup worker runner \
    && addgroup runner-cmd runner
# The worker's HOME: the image default is /root (setpriv does not set HOME), so pin
# a worker-owned home for the worker's git/npm metadata. Per-run SDK HOME is
# overridden onto /data (buildSdkEnv) regardless.
ENV HOME=/home/worker

# --- PRD #18 M3/M4: nix + devbox for per-run tool provisioning ------------------
# The worker installs a run's tier-1 tool packages with devbox (nix under the hood)
# before the SDK starts (see agent/src/provision.ts). Alpine/musl is CONFIRMED
# working for nix (tester live smoke: nix closures ship their own glibc). Two hard
# rules learned from that smoke:
#   * Everything is installed at BUILD time and PINNED — no floating install
#     script piped to a shell, no runtime downloads (both were blockers: the
#     self-updating launcher fetched an unpinned devbox + tried to sudo-bootstrap
#     nix at first run).
#   * The /nix store stays at its DEFAULT path — relocating it (NIX_STORE_DIR)
#     changes store-path hashes and forfeits cache.nixos.org binary substitution.
#     Warm-start across container recreation is instead provided by a named volume
#     at /nix (docker-compose `agentnix`), which Docker seeds from this image's /nix
#     on first use.
#
# NOTE: the exact installer invocation + store ownership below are implemented per
# the tester's B1/B2/B3 findings but are NOT built in this workspace — the tester
# re-runs the live worker-user provision + warm-start smoke against this image.

# TARGETARCH drives the arch of both downloads below: nix-installer uses the
# GNU-triple arch (x86_64/aarch64), devbox the Go arch (amd64/arm64). Buildkit
# auto-populates it, so a compose build is native on x86_64 AND Apple-Silicon
# hosts — but ONLY buildkit does. Kaniko implements none of buildkit's automatic
# platform args, so the retired GitLab pipeline's kaniko jobs passed --build-arg
# TARGETARCH explicitly. GitHub Actions builds with buildx, which auto-populates it,
# so no --build-arg is needed there (see .github/workflows/ci.yml).
#
# Deliberately NO default: a builder that forgets to set this must fail loudly on
# the empty value, not silently bake an image for the wrong architecture.
ARG TARGETARCH

# nix, single-user, installed as root then chowned to the worker (group `runner`,
# the M4 forward hook) so the non-root worker can realize packages without a
# daemon. The worker owns /nix (nix's owner check) and does all provisioning
# pre-split; group-write for the runner is set up in M4 with a live nix test.
# Determinate
# nix-installer, pinned by release tag; `--init none` = no systemd (container),
# sandbox off (can't nest in a build), flakes on (devbox needs them).
ARG NIX_INSTALLER_VERSION=3.21.5
RUN NIX_ARCH="$(case "${TARGETARCH}" in amd64) echo x86_64 ;; arm64) echo aarch64 ;; *) echo "unsupported TARGETARCH ${TARGETARCH}" >&2; exit 1 ;; esac)" \
    && curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 --connect-timeout 15 -o /tmp/nix-installer \
      "https://github.com/DeterminateSystems/nix-installer/releases/download/v${NIX_INSTALLER_VERSION}/nix-installer-${NIX_ARCH}-linux" \
    && chmod +x /tmp/nix-installer \
    && /tmp/nix-installer install linux --init none --no-confirm \
        --extra-conf "sandbox = false" \
        --extra-conf "experimental-features = nix-command flakes" \
    && rm -f /tmp/nix-installer \
    && chown -R worker:runner /nix
# Single-user runtime (no daemon in the container): empty NIX_REMOTE = direct store
# access, and the default profile bin is on PATH so `nix` resolves for worker. /sbin
# must remain on PATH — nix build tooling shells out to it (see provision.ts).
ENV NIX_REMOTE=""
ENV PATH="/nix/var/nix/profiles/default/bin:${PATH}"

# devbox: the pinned release BINARY (not the self-updating launcher), verified
# against the release's own checksums, installed mode 0755 so a non-owner runtime
# user (worker/runner) can exec it (the launcher shipped 0711 root-owned → "Permission denied").
# The tarball is saved under its EXACT release filename so `sha256sum -c` (which
# opens the filename named in checksums.txt) finds it.
ARG DEVBOX_VERSION=0.17.5
# set -o pipefail: BusyBox `sha256sum -c -` exits 0 on EMPTY stdin, so without it a
# grep that matches no checksum line would SKIP verification silently. pipefail
# makes the grep no-match (exit 1) fail the build.
RUN set -o pipefail \
    && cd /tmp \
    && TARBALL="devbox_${DEVBOX_VERSION}_linux_${TARGETARCH}.tar.gz" \
    && curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 --connect-timeout 15 -o "${TARBALL}" \
      "https://github.com/jetify-com/devbox/releases/download/${DEVBOX_VERSION}/${TARBALL}" \
    && curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 --connect-timeout 15 -o checksums.txt \
      "https://github.com/jetify-com/devbox/releases/download/${DEVBOX_VERSION}/checksums.txt" \
    && grep " ${TARBALL}\$" checksums.txt | sha256sum -c - \
    && mkdir -p devbox-extract \
    && tar -xzf "${TARBALL}" -C devbox-extract \
    && install -m 0755 "$(find devbox-extract -type f -name devbox | head -n1)" /usr/local/bin/devbox \
    && rm -rf "${TARBALL}" checksums.txt devbox-extract

# --- PRD #83 M1 (Q2): go + python default toolchain via devbox-global (build-time) ------
# The owner's "the default worker should have docker/python/go available" set, delivered
# through the ONE nix/devbox path (PRD #18 — no second apk package path, no version drift)
# and PRE-WARMED into the baked /nix so first use is instant instead of paying the cold
# closure fetch. The committed pinned manifest (agent/devbox-global/devbox.json) is the
# single source of truth for WHICH packages (13 as of 0.11.11 -- read the file, do not
# trust a count quoted here); `devbox global install` realizes their closures into the
# DEFAULT /nix (baked into this image layer) and builds the global profile. Runs AFTER the
# nix chown (line ~88) and the devbox binary install above, per the M1 spec.
#
# UNVERIFIED in this workspace (the Dockerfile-header convention, lines 57-59): the tester
# re-runs the live worker-user build and confirms the EXACT `devbox global` invocation
# (`devbox global install` from the copied manifest, or the equivalent
# `devbox global add go python3 python3Packages.pip`), the resulting `devbox.lock`, and
# that the manifest's packages land on the AGENT PATH. HOME=/home/worker (set above), so devbox's
# global config resolves under $HOME/.local/share/devbox/global/default; ENV PATH below
# adds that profile's bin dir. jvm mirrors this stanza (it is NOT `FROM base`).
RUN mkdir -p /home/worker/.local/share/devbox/global/default
COPY agent/devbox-global/devbox.json /home/worker/.local/share/devbox/global/default/devbox.json
# The committed lock PINS the nixpkgs revision for EVERY package. Without this COPY the
# image never sees it and the pin FLOATS per rebuild — it must sit BEFORE the install.
COPY agent/devbox-global/devbox.lock /home/worker/.local/share/devbox/global/default/devbox.lock
RUN devbox global install \
    && chown -R worker:runner /home/worker/.local/share/devbox /nix
# PRD #92 M1: expose the realized toolchain at a STABLE, immutable path independent of
# devbox's mutable `default` profile symlink (which advances with every image roll and
# strands stale-seeded /nix volumes). `/opt/uzi-toolchain` is the stable, PATH-facing handle
# (root-owned image path — deliberately NOT runner-writable); an INDIRECT nix GC root keeps
# the seed tar carrying the profile and stops a runner-triggered `nix-collect-garbage`
# (issue #91) from reaping it; `/etc/uzi-toolchain-profile` is the store-hash marker the
# version-aware seed (M2) keys on to decide reseed — the STORE HASH, NOT appVersion.
RUN PROFILE="$(readlink -f /home/worker/.local/share/devbox/global/default/.devbox/nix/profile/default)" \
    && ln -sfn "$PROFILE" /opt/uzi-toolchain \
    && mkdir -p /nix/var/nix/gcroots \
    && ln -sfn /opt/uzi-toolchain /nix/var/nix/gcroots/uzi-toolchain \
    && readlink -f /opt/uzi-toolchain > /etc/uzi-toolchain-profile \
    && chown -R worker:runner /nix/var/nix/gcroots \
    && chown -h worker:runner /nix/var/nix/gcroots/uzi-toolchain
# issue #3153: image-baked layout marker. The controller's `runner-init` init container
# (controller/internal/kube, before dind) creates the /data/runner/.tmp carve-out ONLY when
# it reads `runner-shared-v1` as the first line of this file. It is the fail-closed gate
# that proves this image's entrypoint (a2b legacy loop skips .tmp; a3 Docker-lane scratch is
# adopt-or-refuse) matches the controller's runner-shared layout. Bump the token together
# with the controller check. Root-owned 0644, deliberately not runner-writable.
RUN printf 'runner-shared-v1\n' > /etc/uzi-runner-layout \
    && chown root:root /etc/uzi-runner-layout \
    && chmod 0644 /etc/uzi-runner-layout
# Put the STABLE toolchain bin on the image PATH so the baked toolchain resolves for BOTH the
# worker's provision subprocess and the agent (whose SDK PATH = runnerPath() = the image
# PATH). Points at /opt/uzi-toolchain/bin — the immutable handle above — NOT the mutable
# `.devbox/.../default/bin` symlink. A per-run `devbox shellenv` still PREPENDS run tools,
# so the baked set stays reachable underneath as a durable floor.
ENV PATH="/opt/uzi-toolchain/bin:${PATH}"
# PRD #92 M1 fail-closed guard (the "UNVERIFIED" stanza never had one): a broken toolchain
# fails the BUILD here (resolving against /opt/uzi-toolchain/bin) instead of shipping a
# silent 127 to every subagent at run time.
#
# DRIFT-PROOF SINCE 0.11.11. This was a hardcoded `command -v python3 && ... && openssl`
# line, and it never grew as devbox.json did: chromium/fontconfig/dejavu_fonts (PRD #87)
# and then file/perl/coreutils/kubernetes-helm/kubeconform were all baked WITHOUT guard
# coverage, so the guard passed on 5 of 13 packages while `publish:agent` reported green.
# The guard now cross-checks its own coverage against what devbox actually installed, so
# adding a package to devbox.json without a row in toolchain-guard.tsv FAILS THE BUILD.
# MIRRORED in jvm (it is NOT `FROM base`) -- keep the two in lockstep.
COPY agent/devbox-global/toolchain-guard.tsv /tmp/toolchain-guard.tsv
COPY agent/devbox-global/assert-toolchain.sh /tmp/assert-toolchain.sh
RUN bash /tmp/assert-toolchain.sh /tmp/toolchain-guard.tsv \
    && rm -f /tmp/assert-toolchain.sh /tmp/toolchain-guard.tsv

# #3305: validate the committed lock against the actual baked Go. Module requirements
# belong to the release stage below, so go.mod edits do not invalidate the runtime cache.
COPY agent/devbox-global/devbox.json /tmp/worker-toolchain/agent/devbox-global/devbox.json
COPY agent/devbox-global/devbox.lock /tmp/worker-toolchain/agent/devbox-global/devbox.lock
COPY scripts/check-worker-toolchain.py /tmp/worker-toolchain/scripts/check-worker-toolchain.py
RUN python3 /tmp/worker-toolchain/scripts/check-worker-toolchain.py --skip-modules \
      --installed-go "$(/opt/uzi-toolchain/bin/go version)" --arch "$TARGETARCH" \
    && rm -rf /tmp/worker-toolchain

# The wrapper trusts only its pinned archive hash and re-verifies a private copy on
# every invocation. Keep the baked archive under /usr, an existing command read root.
ENV UZI_SQLC_DIR=/usr/local/share/uzi-sqlc
COPY scripts/sqlc.sh /tmp/worker-sqlc.sh
RUN SQLC_PIN="$(awk -F '"' '/^SQLC_LINUX_AMD64_VERSION=/{print $2}' /tmp/worker-sqlc.sh)" \
    && sh /tmp/worker-sqlc.sh "$SQLC_PIN" version \
    && chmod -R a+rX "$UZI_SQLC_DIR" \
    && rm -f /tmp/worker-sqlc.sh

# PRD #974 M2: bake the pinned gitleaks so the finalize pre-push secret scan needs NO run-time
# module fetch (the restricted worker tier blocks proxy.golang.org). `go` resolves via the
# toolchain ENV above; GOBIN=/usr/local/bin puts the binary on the image PATH (agent-browser is
# installed there too and used). GOFLAGS=-buildvcs=false avoids VCS stamping. The trailing
# `gitleaks version` is a fail-closed BUILD-time check (mirrors the toolchain guard idiom) so a
# broken install fails the BUILD, not every run. Pinned to the same version as the repo's gate:repo
# scan (Taskfile.yml GITLEAKS_VERSION; scripts/scan-secrets.sh takes the version as an argument). Renovate moves the three
# gitleaks pins (this one, the other worker template's and Taskfile.yml's); the vendored rule-id list in
# agent/src/gitleaks-rule-ids.ts must then be regenerated with scripts/gen-gitleaks-rule-ids.sh (enforced by
# agent/test/gitleaks-rule-ids.test.ts). CI-verified: this image build cannot run in
# the worker itself. MIRRORED in templates/jvm (jvm is NOT `FROM base`) — keep in lockstep.
# renovate: datasource=github-releases depName=gitleaks/gitleaks
RUN GOFLAGS=-buildvcs=false GOBIN=/usr/local/bin go install github.com/zricethezav/gitleaks/v8@v8.30.1 && gitleaks version

# Yarn Classic for repos with a yarn.lock (agent/src/js-deps.ts). node:24-alpine shipped
# yarn 1.22.22; node:26-alpine ships none, so it is installed here at that exact version
# with its own lifecycle scripts off, and the version is asserted so a drift fails the
# BUILD. Repo installs keep YARN_IGNORE_PATH=1 and --ignore-scripts (js-deps.ts).
# MIRRORED in templates/jvm (jvm is NOT `FROM base`) — keep in lockstep.
RUN n=0; until npm install --global --ignore-scripts yarn@1.22.22; do n=$((n+1)); [ "$n" -ge 5 ] && { echo "yarn install: giving up after $n attempts" >&2; exit 1; }; echo "yarn install failed (attempt $n/5); retrying in $((n*3))s" >&2; sleep "$((n*3))"; done \
 && test "$(yarn --version)" = 1.22.22

# pnpm for repos with a pnpm-lock.yaml (agent/src/js-deps.ts, issue #3906). Pinned to the
# 10.x line on purpose: pnpm 11 removed `managePackageManagerVersions` (replaced by
# `pmOnFail`), and js-deps.ts's audited `--config.manage-package-manager-versions=false` is
# what stops pnpm fetching and running the pnpm version a repo declares. A pnpm 11 pin needs
# that control re-audited first. NO Corepack: its shims pick and download the
# repo-declared manager BEFORE pnpm ever sees the protective flags. The tarball is fetched
# with `npm pack`, its sha512 checked against the registry integrity recorded when the pin
# was reviewed, then installed from the local file with lifecycle scripts off; version and
# path are asserted so a drift fails the BUILD. The release stage below EXECUTES the baked
# pnpm through js-deps (agent/test/js-deps-pnpm-real.test.ts) offline as the runner uid.
# MIRRORED in templates/jvm (jvm is NOT `FROM base`) — keep in lockstep.
RUN set -eu; d="$(mktemp -d)"; cd "$d"; \
    n=0; until npm pack --silent pnpm@10.34.9 >/dev/null; do n=$((n+1)); [ "$n" -ge 5 ] && { echo "pnpm pack: giving up after $n attempts" >&2; exit 1; }; echo "pnpm pack failed (attempt $n/5); retrying in $((n*3))s" >&2; sleep "$((n*3))"; done; \
    node -e 'const c=require("node:crypto"),f=require("node:fs");const h="sha512-"+c.createHash("sha512").update(f.readFileSync(process.argv[1])).digest("base64");if(h!==process.argv[2]){console.error("pnpm tarball integrity mismatch: got "+h);process.exit(1)}' pnpm-10.34.9.tgz "sha512-9JtajqD97bRLs8DB1ldQkqU8KVDZW3rRXfEfF5dId6LeOgHAfpNOmyjOcW5RwJqUlixzBtCb4uHksYqMh2L9Mg=="; \
    npm install --global --ignore-scripts --no-audit --no-fund ./pnpm-10.34.9.tgz; \
    cd /; rm -rf "$d"; \
    test "$(pnpm --version)" = 10.34.9; \
    test "$(command -v pnpm)" = /usr/local/bin/pnpm

# Install deps first for layer caching. Only runtime deps (tsx) are needed — the
# worker runs its TypeScript directly via tsx, matching the bottega reference.
# The build context is the REPO ROOT (PRD #39 Decision 5), so the worker's own
# files are under agent/ — the per-Dockerfile ignore (Dockerfile.dockerignore next
# to this file) trims the context to source only.
COPY agent/package.json agent/package-lock.json ./
# Retry the registry fetch on a transient npm-registry blip (issue #739). 5 attempts, n*3s backoff.
RUN n=0; until npm ci --omit=dev; do n=$((n+1)); [ "$n" -ge 5 ] && { echo "npm ci: giving up after $n attempts" >&2; exit 1; }; echo "npm ci failed (attempt $n/5); retrying in $((n*3))s" >&2; sleep "$((n*3))"; done

# --- PRD #87: prebaked browser (chromium + agent-browser) for the web-ux role -----------
# The browser rides the SHARED devbox-global toolchain (chromium + fontconfig + dejavu_fonts
# in agent/devbox-global/devbox.json — the owner's chosen delivery), so it is already
# realized into /opt/uzi-toolchain by the stanza above; agent-browser is the pinned npm CLI
# baked by `npm ci` above. This block wires the four things devbox.json cannot express: font
# discovery, the M4 launch ENV, the M1 crash-close shim, and a fail-closed build guard.
# MIRRORED in templates/jvm (jvm is NOT `FROM base` — no ENV inheritance); keep in lockstep.
#
# Fonts: a nix Chromium closure ships NO fonts, so every screenshot renders tofu without a
# font pkg + a fontconfig that can find it. Point fontconfig at the STABLE toolchain font dir
# (#92 handle — never a rolling /nix/store path) via a minimal self-contained config, and
# pre-warm the cache at build time (as root, so the runtime runner uid never needs to write
# it; fc-cache is best-effort — libfontconfig reads the config regardless). UNVERIFIED
# without an image build: legible-vs-tofu is only provable by M7's screenshot.
RUN mkdir -p /etc/fonts /var/cache/fontconfig \
    && printf '%s\n' \
      '<?xml version="1.0"?>' \
      '<!DOCTYPE fontconfig SYSTEM "urn:fontconfig:fonts.dtd">' \
      '<fontconfig>' \
      '  <dir>/opt/uzi-toolchain/share/fonts</dir>' \
      '  <cachedir>/var/cache/fontconfig</cachedir>' \
      '</fontconfig>' > /etc/fonts/fonts.conf
ENV FONTCONFIG_FILE=/etc/fonts/fonts.conf
RUN if command -v fc-cache >/dev/null 2>&1; then fc-cache -f || true; fi

# M4 runtime ENV (the actual M0 fix): devbox.json puts chromium on PATH but cannot express
# launch flags. Point agent-browser at the prebaked chromium via the STABLE
# /opt/uzi-toolchain/bin handle (#92 — a raw /nix/store path rolls per rebuild); force
# --no-sandbox (mandatory under the PRD #51 hardening: unprivileged uid + cap_drop:ALL +
# no-new-privileges make Chromium's setuid sandbox impossible) and --disable-dev-shm-usage
# (compose sets no shm_size => 64MB /dev/shm); AGENT_BROWSER_IDLE_TIMEOUT_MS closes an idle
# daemon so a wedged one can't silently no-op corrected launch options (M0 secondary).
# agent-browser 0.34.0 reads all three env vars (== --executable-path / --args / idle
# timeout). NOTE: the SDK hands the agent a SPARSE env (agent/src/sdk-env.ts REPLACES the
# subprocess env), so these baked vars do NOT reach the agent's Bash tool by themselves —
# the shim below re-establishes them for the agent-browser process. Since issue #3907 the
# Claude-lane command env (and the Codex one under commandSandbox off) also carries AGENT_BROWSER_EXECUTABLE_PATH / CHROME_PATH pointing
# at the /usr/local/bin/uzi-chromium wrapper; the image ENV below keeps the RAW toolchain
# path for the worker/build context and the build guard. MIRRORED in jvm.
ENV AGENT_BROWSER_EXECUTABLE_PATH=/opt/uzi-toolchain/bin/chromium
ENV AGENT_BROWSER_ARGS="--no-sandbox,--disable-dev-shm-usage"
ENV AGENT_BROWSER_IDLE_TIMEOUT_MS=60000

# M1 crash-close shim on PATH ahead of the real CLI: a browser-driving agent that finds no
# runnable browser exits cleanly (exit 0 + a clear message) instead of a raw Chromium SUID
# abort (M0), keyed on the missing-browser FAILURE not the role name. /usr/local/bin is on
# PATH; the real npm bin (/app/node_modules/.bin/agent-browser) is NOT. The shim execs the
# real CLI by absolute path (no PATH recursion) when a browser resolves, and injects the M4
# launch config the sparse SDK env would otherwise drop. Root-owned 0755. MIRRORED in jvm.
#
# The layout above is NOT on its own what makes a bare `agent-browser` hit the shim: the
# CMD below is `npm run start`, and npm's run-script PREPENDS /app/node_modules/.bin to the
# PATH the worker sees, which SHADOWED the shim on the non-root (#58 k8s) start until issue
# #120. The invariant is held by agent/templates/entrypoint.sh exporting UZI_RUNNER_PATH =
# the untouched image PATH on BOTH branches — see the shim header for the full account.
COPY --chmod=0755 agent/bin/agent-browser /usr/local/bin/agent-browser

# Issue #3907: launch wrapper for the prebaked Chromium. The Claude-lane command env (and the Codex one under commandSandbox off) points
# AGENT_BROWSER_EXECUTABLE_PATH / CHROME_PATH at it (not at the raw toolchain binary) so any
# browser launch gets --no-sandbox, --disable-dev-shm-usage, a writable run-private XDG dir
# and a per-invocation profile. Root-owned 0755. MIRRORED in the other template.
COPY --chmod=0755 agent/bin/uzi-chromium /usr/local/bin/uzi-chromium

# Fail-closed BUILD guard: the image FAILS to build if agent-browser does not resolve, the
# baked CLI is missing OR cannot RUN, OR an exit-bounded headless Chromium launch fails — so a
# broken browser/font/lib set is caught here, not shipped as a run-time crash. The
# `agent-browser --version` step runs the CLI end-to-end through the shim and exercises the
# real native musl binary (a file-check alone would miss an unrunnable wrapper — e.g.
# an engines.node floor the base image does not meet, or a failed native-binary postinstall). `timeout` turns
# a hung launch into a build failure; --dump-dom actually starts Chromium (unlike a bare
# --version). CAVEAT: this runs in the BUILDER (root, no cap_drop, builder /dev), so it
# validates the binary + shared libs, NOT the runtime hardening posture — only M7 does that.
# MIRRORED in jvm.
#
# Issue #1082 adds two steps. (a) The `--version` step is REPEATED behind a fake glibc `ldd`
# first on PATH: that is exactly what a run sees when its repo devbox.json provisions a nix
# package dragging glibc.bin ahead of /usr/bin (uzi's own `ruby@4.0.6` does), and it made the
# npm JS launcher's PATH-based isMusl() spawn the glibc binary on this musl image. The shim now
# picks the native binary by the loader on disk; this step reddens the build if that pick ever
# becomes PATH-dependent again. The plain image PATH can NOT catch it — its `ldd` IS musl's,
# which is why this guard stayed green while runs were broken. (b) One headless
# `open about:blank` THROUGH the shim, then `close`: the CLI→daemon→Chromium path end to end,
# not only the CLI (`--version`) and Chromium (`--dump-dom`) separately. Session-scoped so the
# close is exact. Nothing root-owned may be baked, and the daemon OUTLIVES `close` (it exits on
# its idle timeout, 60s by default), so the pair runs under a THROWAWAY HOME with a 2s idle
# timeout and the cleanup waits for the daemon to be gone before removing that HOME — a plain
# `rm` right after `close` races a live daemon that recreates `$HOME/.agent-browser`, and HOME
# here is /home/worker, where a root-owned `.agent-browser` would block the runtime uid's daemon
# from creating its socket, i.e. bake the very failure this guard exists to catch. Measured on
# node:24-alpine (agent-browser 0.35.1): the daemon is still alive right after `close` and gone
# 4s later under a 2s timeout; the trailing assertion makes the "not baked" claim fail-closed.
RUN command -v agent-browser \
    && command -v chromium \
    && [ -x /app/node_modules/.bin/agent-browser ] \
    && mkdir -p /tmp/uzi-ab-home \
    && HOME=/tmp/uzi-ab-home timeout 30 agent-browser --version >/dev/null \
    && mkdir -p /tmp/uzi-ab-fake-glibc \
    && printf '#!/bin/sh\necho "ldd (GNU libc) 2.42"\n' > /tmp/uzi-ab-fake-glibc/ldd \
    && chmod 0755 /tmp/uzi-ab-fake-glibc/ldd \
    && HOME=/tmp/uzi-ab-home PATH="/tmp/uzi-ab-fake-glibc:$PATH" timeout 30 agent-browser --version >/dev/null \
    && timeout 90 "$AGENT_BROWSER_EXECUTABLE_PATH" \
        --headless --no-sandbox --disable-dev-shm-usage \
        --user-data-dir=/tmp/uzi-chromium-buildcheck --dump-dom about:blank >/dev/null \
    && mkdir -p /tmp/uzi-chromium-wrap-home \
    && HOME=/tmp/uzi-chromium-wrap-home \
        timeout 90 /usr/local/bin/uzi-chromium --headless --dump-dom about:blank >/dev/null \
    && HOME=/tmp/uzi-ab-home AGENT_BROWSER_IDLE_TIMEOUT_MS=2000 \
        timeout 90 agent-browser --session uzi-buildcheck open about:blank >/dev/null \
    && HOME=/tmp/uzi-ab-home AGENT_BROWSER_IDLE_TIMEOUT_MS=2000 \
        timeout 30 agent-browser --session uzi-buildcheck close >/dev/null \
    && HOME=/tmp/uzi-ab-home AGENT_BROWSER_EXECUTABLE_PATH=/usr/local/bin/uzi-chromium \
        AGENT_BROWSER_IDLE_TIMEOUT_MS=2000 \
        timeout 90 agent-browser --session uzi-buildcheck-wrap open about:blank >/dev/null \
    && HOME=/tmp/uzi-ab-home AGENT_BROWSER_EXECUTABLE_PATH=/usr/local/bin/uzi-chromium \
        AGENT_BROWSER_IDLE_TIMEOUT_MS=2000 \
        timeout 30 agent-browser --session uzi-buildcheck-wrap close >/dev/null \
    && sleep 4 \
    && rm -rf /tmp/uzi-chromium-buildcheck /tmp/uzi-ab-fake-glibc /tmp/uzi-ab-home /tmp/uzi-chromium-wrap-home \
    && [ ! -e "$HOME/.agent-browser" ] && [ ! -e /tmp/uzi-ab-home ] \
    && [ ! -e /tmp/uzi-chromium-wrap-home ] \
    && [ ! -e "$HOME/.uzi-chromium" ] && [ ! -e "$HOME/.uzi-agent-browser" ] \
    && ! ls -d /tmp/uzi-agent-browser.* >/dev/null 2>&1 \
    && ! ls -d /tmp/uzi-chromium.* >/dev/null 2>&1

# BUG 1 (issue #114) store-perm normalization — MUST run AFTER the build guard above, not
# after the earlier `chown -R worker:runner /nix`. Root cause: the guard's `--dump-dom`
# launch runs chromium AS ROOT, and chromium creates its bundled `libexec/chromium/extensions`
# dir INSIDE its own read-only (0555) nix store path — a write only root's CAP_DAC_OVERRIDE
# permits — as `root:root 0700`. That happens after the chown, so the chown never covers it
# (the parent `.../libexec/chromium` is worker:runner 0555 from the chown; only this guard-
# created child is root:root — verified live in a 0.11.0 pod). The `seed-nix` init container
# runs NON-ROOT (uid 10001) and tars the store; it cannot open a root:root 0700 dir → tar
# fails → Init:CrashLoopBackOff. Normalize the whole store world-traversable/readable here,
# where the dir now exists. `a+rX` only ADDS bits (read for all; search/execute for dirs and
# already-executable files) so it cannot strip a needed perm; the store is already world-
# readable (0555/0444) by nix default, so in practice this only reopens the guard-created
# 0700 dirs. Safe: the toolchain store holds no secrets. As root here, busybox `chmod -R`
# does not hit the un-chmodable-root abort the non-root seed would.
# Then drop group write on the store root (only its owner writes it): entrypoint (a1).
RUN chmod -R a+rX /nix \
    && chmod g-w /nix/store

# --- PRD #1156 M3a: package pinned Codex 0.163.0 (CLI + code-mode host) ------------------
# Install the COMBINED native package (not the bare CLI) into a stable, immutable,
# root-owned root at /opt/uzi-codex/<version>/ — OUTSIDE writable /app, /data and the
# per-run homes, and on NO PATH: the launcher resolves Codex by absolute path only, so a
# bundled codex-path/rg or resource shell can never shadow Claude's existing toolchain.
# The pin, per-arch artifact + SHA256, expected members and expected codex-package.json
# fields all live in agent/codex/codex-package.lock, consumed IDENTICALLY here and by
# templates/jvm — the ONE packaging + integrity path, so the two images cannot drift.
#
# install-codex.sh downloads the pinned artifact for ${TARGETARCH} (the ARG declared
# above), verifies its SHA256 fail-closed and rejects a missing member, a mismatched
# manifest field or an unsupported arch BEFORE installing. assert-codex.sh is the
# build-time runner-uid guard: it execs `codex --version` as the cap-less `runner` uid
# (setpriv --reuid runner, fresh throwaway HOME, replaced env, bounded timeout), asserting EXACTLY
# `codex-cli 0.177.3` + exit 0 AND the fake-GNU-ldd PATH case AND the code-mode host
# sibling — so a broken binary/loader or a missing host fails the BUILD, not a run. The
# helpers + lock are removed after (no residue); NO auth/config/session state is baked.
# MIRRORED in templates/jvm (jvm is NOT `FROM base`) — keep the two in lockstep.
COPY agent/codex/codex-package.lock /tmp/codex/codex-package.lock
COPY agent/codex/install-codex.sh /tmp/codex/install-codex.sh
COPY agent/codex/assert-codex.sh /tmp/codex/assert-codex.sh
RUN bash /tmp/codex/install-codex.sh "${TARGETARCH}"
RUN bash /tmp/codex/assert-codex.sh \
    && rm -rf /tmp/codex

# --- PRD #1156 M3a: the static Go supervisor (immutable trusted supervision helper) ------
# The isolated Codex launcher runs its untrusted per-root process tree under a trusted
# process-supervision helper (establish + verify Linux child-subreaping before fork, then
# reap the whole tree with pidfds + Wait4(__WALL) until an observed ECHILD). That helper
# is the TRUST ANCHOR, so it cannot be a script an interpreter reads: under the PRD #51 A1
# uid split /nix is runner-WRITABLE, so the toolchain Python (which lives in /nix) is NOT a
# trust anchor. The supervisor is therefore a STATICALLY LINKED Go binary — CGO_ENABLED=0,
# no dynamic loader/libs, no /nix dependency — baked here root-owned 0555 on the read-only
# image layer, immutable to the same-uid runner it supervises.
#
# Built OFFLINE from the module's committed vendor/ tree (GOFLAGS -mod=vendor), so no
# network module fetch happens in the image build; -buildvcs=false skips VCS stamping (the
# copied /build dir carries no .git, and stamping otherwise fails in a linked worktree).
# `go` resolves via the image PATH /opt/uzi-toolchain/bin set earlier. The build runs as
# root, so the output is root-owned by default; chmod 0555 makes it read+exec for all and
# writable by none, and the /build source tree is removed after (no residue, no source
# baked). It is intentionally on NO PATH: the launcher resolves it by absolute path
# (/usr/local/bin/uzi-codex-supervisor) as a trusted, caller-supplied argv0 — never model-
# controlled. NOTE the executable COPY/RUN lines are byte-identical to templates/jvm; keep
# them in lockstep (jvm is NOT `FROM base`).
#
# The SAME module ships two more static commands: uzi-codex-fileop (the [B2] openat2
# worktree-confined file-operation helper, `./fileop`). It is built in the same RUN off the
# same vendored tree (identical GOTOOLCHAIN/CGO/GOFLAGS env), installed root-owned 0555 at
# /usr/local/bin/uzi-codex-fileop (matching FILEOP_BIN in agent/src/codex/codex-executor.ts),
# then the /build source tree is removed. The Codex adapter spawns it as the credential-free
# command identity with a scrubbed env; like the supervisor it is on NO PATH and resolved by
# absolute path only. uzi-codex-command-sandbox applies the fail-closed Landlock
# filesystem allowlist before any uid-10003 shell/fileop child runs; it is likewise
# root-owned 0555, absent from PATH, and selected only by the trusted executor.
COPY agent/codex/supervisor /build/uzi-codex-supervisor
RUN cd /build/uzi-codex-supervisor && export GOTOOLCHAIN=local CGO_ENABLED=0 GOFLAGS="-mod=vendor -buildvcs=false" && go build -trimpath -o /usr/local/bin/uzi-codex-supervisor . && chmod 0555 /usr/local/bin/uzi-codex-supervisor && go build -trimpath -o /usr/local/bin/uzi-codex-fileop ./fileop && chmod 0555 /usr/local/bin/uzi-codex-fileop && go build -trimpath -o /usr/local/bin/uzi-codex-command-sandbox ./cmdsandbox && chmod 0555 /usr/local/bin/uzi-codex-command-sandbox && rm -rf /build/uzi-codex-supervisor
RUN addgroup -g 10004 codex-session && addgroup worker codex-session && addgroup runner codex-session
# Issue #1598: the Codex command-cache ROOT. The supervisor's uid-10003 cache holder puts
# ONE random per-run dir here carrying GOMODCACHE, GOCACHE and the npm cache, instead of a
# per-command /tmp dir that re-downloads the module cache on every command. Baked root-owned
# 0755 only so the path exists; the ROOT-started entrypoint re-owns it runner-cmd
# (10003:10003) 0700 every boot, so worker 10001 and runner 10002 cannot traverse it. A
# storage boundary, not a trust boundary. In compose it lives in the container writable
# layer; on k8s the controller mounts a worker-only emptyDir over it. Per-run cleanup (the
# supervisor's reaper) bounds its size.
RUN mkdir -p /var/cache/uzi-codex-cmd && chmod 0755 /var/cache/uzi-codex-cmd

# --- #1720: runtime / release stage boundary -------------------------------------------
# Everything ABOVE is the `runtime` stage: the expensive, slow-moving toolchain (packages,
# nix/devbox, Chromium + agent-browser, gitleaks, npm deps, Codex, the supervisor).
# release.yml publishes it as ghcr.io/vtmocanu/uzi/agent-runtime-<template>:<input key>
# (scripts/agent-runtime-key.sh) and builds it only when that key is absent, then builds
# the stage BELOW on top of it with `--build-context runtime=docker-image://<base>@<digest>`,
# which replaces this stage outright. Every other build (compose, e2e, KinD, PR CI) builds
# both stages from this one file, unchanged. The key covers the runtime stage's text and
# every file it COPYs, so anything added above this line is keyed automatically; the key
# script fails closed on any form it cannot account for (ADD, COPY --from, RUN --mount...).
# The release stage is ALWAYS built, so a release image never aliases another release
# (ADR-1720).
FROM runtime AS release
ARG TARGETARCH

COPY agent/tsconfig.json ./
COPY agent/src ./src

# --- PRD #39 M2: bake uzi's own source, read-only, for the `chat` run kind --------
# The chat agent answers questions about uzi itself from a read-only snapshot of the
# repo baked here at build time — never a clone, no PAT, matched exactly to the
# deployed image. Copied as root (the runtime worker/runner uids are non-root) and never
# chowned below, so the agent can read it but never mutate it. The context is
# the repo root and the per-Dockerfile Dockerfile.dockerignore hard-excludes .env*,
# .git, inspiration/, node_modules and build artifacts — its patterns resolve
# relative to the CONTEXT ROOT, which is why the compose build context is the root.
# BUILD_INFO stamps the deployed commit (UZI_SRC_SHA build arg, empty acceptable)
# and build date; the chat system prompt points the model at it.
ARG UZI_SRC_SHA=
COPY . /opt/uzi-src
# Used only by the dedicated holdout worker entrypoint. Build offline from
# the exact release source so workers never acquire an executable at runtime.
RUN cd /opt/uzi-src/api && GOTOOLCHAIN=local GOPROXY=off CGO_ENABLED=0 /opt/uzi-toolchain/bin/go build -mod=readonly -trimpath -buildvcs=false -o /usr/local/bin/uzi-holdout-acquire ./cmd/uzi-holdout-acquire && chmod 0555 /usr/local/bin/uzi-holdout-acquire
RUN python3 /opt/uzi-src/scripts/check-worker-toolchain.py \
      --installed-go "$(/opt/uzi-toolchain/bin/go version)" --arch "$TARGETARCH"
RUN printf 'uzi source baked into the worker image (PRD #39 chat)\ncommit: %s\nbuilt:  %s\n' \
      "${UZI_SRC_SHA:-unknown}" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > /opt/uzi-src/BUILD_INFO

# UZI_DATA_DIR holds the bare-clone cache, worktrees, and (M3) the pinned SDK
# session dir; it is expected to be a persistent volume. devbox/nix per-user
# metadata (profiles, GC roots) lands HOME-derived under here too; the big store is
# on the separate /nix volume.
ENV UZI_DATA_DIR=/data

# Bake the RELEASE this image was built from, so the worker's self-reported
# `version` means something (PRD #113 M1). CI's publish:agent passes the git tag
# (`--build-arg UZI_AGENT_VERSION=$CI_COMMIT_TAG`) and the ${...#v} strip drops a
# leading v, so the stamped value is the bare Model-B coordinate == image tag ==
# chart appVersion — the same normalization api/Dockerfile applies to
# main.version. UNSET IS EMPTY, deliberately: a local or MR validation build
# stamps nothing, the worker reports no version, and the api classifies it
# `unknown`. That is the honest answer, and the reason the frozen "0.1.0-m4"
# default was retired — a fake SemVer is indistinguishable from a real report.
# MIRRORED in templates/jvm (jvm is NOT `FROM base`); keep in lockstep.
#
# PLACEMENT IS DELIBERATE, not tidiness: this ARG changes value on EVERY release,
# and a changed ARG invalidates the build cache from its declaration onward. Down
# here it only invalidates the trailing cheap layers. Moved up, it would invalidate
# the ~2.6 GiB nix/Chromium layers above, whose cache pressure already OOM'd a
# runner at exit 137 (see --compressed-caching=false in the retired GitLab pipeline) — a
# release-time build failure, not a style regression. ARG UZI_SRC_SHA sits just
# above for the same reason; keep both below the expensive layers.
ARG UZI_AGENT_VERSION=
ENV UZI_AGENT_VERSION=${UZI_AGENT_VERSION#v}

# Links this package to the repository on the registry (GHCR reads this label).
# Kept below the expensive nix/Chromium layers with the version stamp above.
LABEL org.opencontainers.image.source="https://github.com/vtmocanu/uzi"
# #1720: release identity, read back from the registry by release.yml's
# assert-agent-version job without pulling the image. RUNTIME_BASE_REF names the published
# runtime base (<repo>@sha256:<digest>) a release was built on; `local` for every other build.
ARG RUNTIME_BASE_REF=local
LABEL org.opencontainers.image.version="${UZI_AGENT_VERSION}" \
      org.opencontainers.image.revision="${UZI_SRC_SHA}" \
      io.github.vtmocanu.uzi.runtime-base="${RUNTIME_BASE_REF}"

# Bake the template identity into the image so the worker self-reports the image
# it was actually built from (PRD #18 register `template`). This is a HARDCODED
# literal per template — deliberately NOT the WORKER_TEMPLATE build arg echoed
# back (that would make reported==declared always and kill the drift signal). The
# server compares this reported value with the declared choice and badges drift.
# Soft signal only (observability, not security — a hostile worker can lie); the
# join token stays the trust anchor.
ENV UZI_WORKER_TEMPLATE=base
RUN mkdir -p /data && chown -R worker:worker /app /data
# A ROOT-owned, non-writable (0555) empty dir the worker points git's core.hooksPath at
# on every invocation (agent/src/git.ts, M10 audit). Neither the worker nor the runner
# uid can create a child inside a root-owned 0555 dir, so no code-execution surface
# (self_improve agent, SDK agent) can plant a pre-push (or any) hook there. MUST be
# created as root; the image baseline stays root and the entrypoint drops later. Each
# template bakes this stanza EXPLICITLY: jvm builds from the same upstream node image,
# NOT `FROM base`, so it carries its own copy.
RUN mkdir -p /usr/share/uzi-git-nohooks && chmod 0555 /usr/share/uzi-git-nohooks

# Prove the final toolchain as the command uid, without network. Keeping this in
# the release build avoids exporting/loading the multi-GB image just for a probe.
# Issue #3906: EXECUTE the baked pnpm through the worker's real js-deps install path,
# offline (loopback only), proving --ignore-scripts / --ignore-pnpmfile / the
# packageManager-handoff flag / the virtual-store and per-run store pins hold, each with
# a flag-removal control. UZI_PNPM_XFS_DIR=/dev/shm (the tmpfs every build container has,
# a second filesystem) lets the test prove the private store still imports across
# filesystems; UZI_PNPM_XFS_REQUIRED=1 fails the build if that tmpfs is unusable.
# MIRRORED in both templates.
USER runner
RUN --network=none set -eu; cd /app; UZI_PNPM_IMAGE_PROOF=1 UZI_PNPM_XFS_DIR=/dev/shm UZI_PNPM_XFS_REQUIRED=1 node --import tsx --test --test-timeout=120000 /opt/uzi-src/agent/test/js-deps-pnpm-real.test.ts
RUN --network=none set -eu; cd /opt/uzi-src; \
    which -a go; test "$(which -a go | wc -l)" -eq 1; \
    go version; \
    SQLC_PIN="$(awk -F '"' '/^SQLC_LINUX_AMD64_VERSION=/{print $2}' scripts/sqlc.sh)"; \
    scripts/sqlc.sh "$SQLC_PIN" version; \
    cd api; go version; cd ../controller; go version
USER root

# PRD #51 A1: the image runs as ROOT and the entrypoint (a minimal root startup window
# that migrates the persisted volumes to the worker uid and forces the join token to
# 0400 worker) setpriv-drops to the unprivileged `worker` uid, keeping only
# CAP_SETUID/CAP_SETGID (ambient) so the worker can spawn `runner`-uid children (M4).
# The final image USER is root; runner is used only for the build proof above.
# The drop happens in the entrypoint, under
# compose's cap_add + no-new-privileges. The script is shared by every template (copied
# explicitly; jvm is NOT `FROM base`), root-owned 0755.
# Epoch startup dependencies belong to the release layer; no toolchain rebuild
# is required when adding the lifetime lock to an existing runtime.
RUN n=0; until apk add --no-cache flock; do n=$((n+1)); [ "$n" -ge 5 ] && exit 1; sleep "$((n*3))"; done \
    && /usr/bin/flock --version | grep -F -q util-linux
# PRD #3430: container-local npm/tsx bootstrap before Node owns the epoch.
RUN mkdir /tmp/uzi-epoch-bootstrap \
    && chown worker:worker /tmp/uzi-epoch-bootstrap \
    && chmod 0700 /tmp/uzi-epoch-bootstrap \
    && mkdir -p /usr/local/lib/uzi \
    && touch /usr/local/lib/uzi/epoch-global.npmrc \
    && chmod 0644 /usr/local/lib/uzi/epoch-global.npmrc
# Plain shell validator and the TypeScript wrapper's relative require both use
# image-baked, root-owned copies, after the /app ownership migration layer.
COPY --chown=0:0 --chmod=0644 agent/templates/pod-epoch-init.cjs /usr/local/lib/uzi/pod-epoch-init.cjs
COPY --chown=0:0 --chmod=0644 agent/templates/pod-epoch-init.cjs /app/templates/pod-epoch-init.cjs
# COPY --chmod can synthesize the parent as 0644; restore traversal after COPY.
RUN chown root:root /app/templates && chmod 0755 /app/templates && chmod g-s /app/templates
COPY --chmod=0755 agent/templates/entrypoint.sh /usr/local/sbin/uzi-entrypoint
# /data persists the clone cache + devbox/nix per-user metadata; /nix persists the
# nix store (warm-start). Compose backs these with the agentdata + agentnix volumes.
VOLUME ["/data", "/nix"]

# tini stays PID 1 (SIGTERM -> clean worker shutdown); the entrypoint execs it as the
# dropped worker: uzi-entrypoint -> setpriv (drop) -> tini -> npm run start.
ENTRYPOINT ["/usr/local/sbin/uzi-entrypoint"]
CMD ["npm", "run", "start"]
