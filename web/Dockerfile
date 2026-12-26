# syntax=docker/dockerfile:1

# The build context is the REPO ROOT (see docker-compose.yml `web.build.context`),
# not web/, so the docs viewer can bundle docs/ as a sibling of web/. The Vite
# raw-glob in web/src/lib/docs.ts resolves `../../../docs`, which only works if
# that web/ <-> docs/ sibling layout is preserved here (web at /app/web, docs at
# /app/docs). The root .dockerignore keeps the context lean and, crucially, does
# NOT blanket-exclude *.md — those are the files this image bundles.

# --- build stage ---
# Runs on the BUILD platform: its output (dist/) is static assets, identical for every
# target, and `npm ci --ignore-scripts` builds no native addons. Only the nginx stage
# below is per-target, and it has no RUN, so a multi-arch publish needs no QEMU.
FROM --platform=$BUILDPLATFORM node:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS build
WORKDIR /app/web

COPY web/package.json web/package-lock.json ./
# --ignore-scripts: no dependency in this closure needs a lifecycle script to
# build the SPA, and this stage produces the bundle served to users. Verified
# 2026-08-03 at 5ea4d2f8 by building the image both ways: 16 files, 1829546
# bytes, tree hash dadcc2d7 either way. The control that makes that mean
# something: injecting one file moves the hash to e497e256, so the instrument
# is sensitive rather than reading nothing.
# esbuild is the only dependency here that ships a postinstall, and its platform
# binary arrives as one of 26 optional deps (`@esbuild/linux-x64`), which npm
# installs without running anything -- the script only validates a binary that
# is already in place. This repo has already been bitten by the general
# mechanism: `agent-browser`'s postinstall rewrites a HOST-GLOBAL symlink
# (see CLAUDE.md). Today zero packages in web's lockfile-tree that this stage
# installs would execute; the flag is what keeps that true after the next
# lockfile refresh, which is when nobody will be looking.
# NOT to be copied to agent/templates/base/Dockerfile: that image WANTS its
# postinstall, which is what bakes the agent-browser CLI into the worker.
# Retry the registry fetch on a transient npm-registry blip (issue #739): a single reset
# should not redden a CI validation or release-publish build. 5 attempts, n*3s backoff.
RUN n=0; until npm ci --ignore-scripts; do n=$((n+1)); [ "$n" -ge 5 ] && { echo "npm ci: giving up after $n attempts" >&2; exit 1; }; echo "npm ci failed (attempt $n/5); retrying in $((n*3))s" >&2; sleep "$((n*3))"; done

COPY web/ ./
COPY docs/ /app/docs/
# The in-app changelog bundles the repo-root CHANGELOG.md the same way the docs
# viewer bundles docs/: web/src/lib/changelog.ts resolves `../../../CHANGELOG.md`,
# which lands at /app/CHANGELOG.md only if this sibling layout is preserved here.
COPY CHANGELOG.md /app/CHANGELOG.md
# The API-contract tests (web/src/lib/apiContract.test.ts) import the recorded wire
# fixtures as typed JSON modules (compile-time keyof/typeof checks), resolving
# `../../../fixtures/api-contract/*.json`, which lands at /app/fixtures/api-contract/
# only if this sibling layout is preserved here. `tsc --noEmit` (in `npm run build`)
# typechecks the test files, so a missing fixtures dir fails the build with TS2307.
COPY fixtures/api-contract/ /app/fixtures/api-contract/
# Recovery owner-pin parity cases are statically imported by the web tests.
COPY fixtures/recovery-prerequisite-closure/ /app/fixtures/recovery-prerequisite-closure/
# Same reason for the per-milestone attribution fixture: milestoneAttribution.fixture.test.ts
# statically imports `../../../fixtures/milestone-attribution/cases.json` as a typed JSON module,
# so `tsc --noEmit` needs this sibling dir present too (else TS2307). Mirrors api-contract above.
COPY fixtures/milestone-attribution/ /app/fixtures/milestone-attribution/
# Same reason for the PR size-line cases (PRD #1798): DeliveredCard.test.tsx statically imports
# `../../../../fixtures/pr-size-line/cases.json`, shared with the agent's size-line renderer.
COPY fixtures/pr-size-line/ /app/fixtures/pr-size-line/
# Same reason for the grouped findings draft: Findings.test.tsx statically imports
# `../../../fixtures/finding-group-draft/response.json`, shared with the CLI's draft test.
COPY fixtures/finding-group-draft/ /app/fixtures/finding-group-draft/
# Same reason for the shared schedule presets (#2344): schedulePresets.test.ts statically imports
# `../../../fixtures/schedule-presets/canonical.json`, shared with the Go preset tests.
COPY fixtures/schedule-presets/ /app/fixtures/schedule-presets/
# Same reason for the TUI/web answer parity fixture (#2550): runQuestion.test.ts and
# QuestionPanel.test.tsx statically import `../../../fixtures/run-question-answer.json`.
COPY fixtures/run-question-answer.json /app/fixtures/run-question-answer.json
# PlanPanel.test.tsx statically imports this typed JSON fixture.
COPY fixtures/plan-revision/ /app/fixtures/plan-revision/
# runProgressParity.test.ts and mocks/runProgress.test.ts import the run-progress parity fixture (#2602).
COPY fixtures/run-progress/ /app/fixtures/run-progress/
# codexModels/modelSettings tests and the judge-model mock parity test import these (#3245).
COPY fixtures/codex-models/ /app/fixtures/codex-models/
COPY fixtures/model-settings/ /app/fixtures/model-settings/
# leadConfig.test.ts imports the lead-config display contract (#3244).
COPY fixtures/lead-config/ /app/fixtures/lead-config/
# mockApi.effortDefaults.test.ts imports the effort-defaults parity fixture (#3247).
COPY fixtures/effort-defaults/ /app/fixtures/effort-defaults/
# mockApi.providerEffort.test.ts imports the built-in Codex effort slug fixture (#5115).
COPY fixtures/provider-effort-wire/ /app/fixtures/provider-effort-wire/
# issue #3607: the policy-hold wording table the web panel and the CLI share.
COPY fixtures/policy-hold/ /app/fixtures/policy-hold/
# issue #3250: the hold presentation table and the run start-options cases the web and the CLI share.
COPY fixtures/hold-reasons/ /app/fixtures/hold-reasons/
COPY fixtures/run-start-options/ /app/fixtures/run-start-options/
# Same reason for the planning-defaults cases (PRD #3252): mockApi.planningDefaults.test.ts statically imports
# `../../../fixtures/settings/planning-defaults-cases.json`, shared with the Go handler test.
COPY fixtures/settings/ /app/fixtures/settings/
RUN npm run build

# --- runtime stage ---
# nginx-unprivileged runs as a non-root user (uid 101) and listens on 8080.
FROM nginxinc/nginx-unprivileged:1.30-alpine@sha256:f5116ed4606f3eb015dd4a8e28cb9b351476dc0ad4bc6e9f93b19cec130cdf03
# Links this package to the repository on the registry (GHCR reads this label).
LABEL org.opencontainers.image.source="https://github.com/vtmocanu/uzi"
COPY web/nginx.conf /etc/nginx/conf.d/default.conf
# Runtime web modules (PRD #4686). The main nginx.conf is the base image's own plus a
# load_module for njs and a js_import (scripts/assert-web-nginx.sh diffs it against the pinned
# image and allows exactly those two lines). The uzi-modules dir holds the empty defaults
# (`[]`, no locations); the chart or compose mounts real ones over it, so the image never
# needs a rebuild to enable a module. COPY keeps the files root-owned and world-readable
# (mode 0644 from git, dirs 0755), which the unprivileged nginx user (uid 101) can read.
# COPY keeps the build-context modes, so a checkout with a restrictive umask would produce an
# image nginx cannot read; the context modes are what matter, not the base image's.
COPY web/nginx-main.conf /etc/nginx/nginx.conf
COPY web/nginx-modules.js /etc/nginx/uzi-modules.js
COPY web/nginx-modules-default/ /etc/nginx/uzi-modules/
COPY --from=build /app/web/dist /usr/share/nginx/html
EXPOSE 8080
