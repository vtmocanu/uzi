# uzi TUI — UX lab

A repeatable harness for **seeing** how `uzi tui` renders, in both light and dark terminal
themes and across every screen and state, without standing up the API + DB. Any agent (or
human) can regenerate the images and Read the PNGs to critique the visuals. It also carries a
**runnable demo** of the TUI.

The redesign that this lab was built to develop (PRD #325, the "factory shift board") is now
**the shipped TUI**. There is no separate prototype any more: the demo and the screenshots
both drive the real `tuiModel`, so what you see here is what users get. The one deliberate,
gated exception is the throwaway **sketch harness** for previewing a feature that does not
exist yet — see "Prototyping a new TUI feature (sketches)" below.

## Run the TUI live (no server)

```sh
cd api && go run ./cmd/uzi tui --demo      # or, from here: devbox run demo
```

Boots the SHIPPED TUI over seeded fixtures with a ticker that injects live frames — no API,
no DB, no auth, no network — in your terminal's own theme. `--demo` is a hidden flag on
`uzi tui` (`demo.go`): it swaps the real API client for an in-memory `uzicli.FakeClient` and
wraps the shipped model with a live-frame ticker, so the board, the plan gate, the focusable
panes and follow-live are all drivable.

Keys — board: `j`/`k` or arrows move, `enter` opens a run, `/` filters, `a` toggles the
all-crews board, `r` refresh, `q` quit. Detail: `←`/`→` (or `h`/`l`, or `tab`) focus the crew
rail / the transcript, `↑`/`↓` (or `j`/`k`) move within the focused pane (agents · scroll),
`g` follow live (jump to newest), `f` follow-up, `v` review, `y`/`n` approve/reject at a plan
gate, `esc` back, `?` help.

## Screenshots — one command

In a provisioned uzi run, for **both Claude and Codex**:

```sh
cd api/cmd/uzi/uxlab && ./build.sh
```

The repo owner must enable repo Devbox opt-in (`repo_devbox_opt_in`) in uzi. Check the
run feed for successful provisioning with **no package warnings** before rendering.
The runner installs tools before launching the harness; do not invoke Devbox or Nix
from run commands. Provisioning reads the root `devbox.json` packages, not the nested
uxlab scripts or lockfile. A warning can mean repo extras were skipped, so a started
run alone does not establish that `freeze` is available.

Generation runs `go test`, so the run environment needs the Go version named
by the `toolchain` directive in [api/go.mod](../../../go.mod) or a newer version. Provisioning
`freeze` does not fix the separate Go toolchain issue **#3305**.

Local contributors keep the Devbox entry point:

```sh
cd api/cmd/uzi/uxlab && devbox run build
```

Both entry points use `build.sh`: missing `freeze` fails before frames change, then
`gen.sh` drives the real `tuiModel` offline to `frames/*.ansi` and `render.sh` converts
them to `png/*.png`. The build rejects an empty frame inventory and requires a nonempty
PNG **strictly newer than its corresponding ANSI frame** for each generated frame.
After a code change, run the full build and inspect BOTH `png/<scene>-dark.png` and
`png/<scene>-light.png`. A timed-out render can leave stale PNGs; freshness checks do
not replace visual review.

A full build takes minutes, not seconds: rendering 324 frames took 8 min 34 s in one
sample on a 4-CPU worker, with frame generation (a Go compile) on top. In a Claude run,
pass an explicit command timeout, for example 20 minutes, because the default is 2 minutes.
Codex's default command limit is 60 minutes.

For partial operations with the required tools already on PATH:

- `./gen.sh` — generate frames; needs the Go toolchain above.
- `./render.sh` — render existing frames; needs `freeze`.

Local contributors can use `devbox run gen` / `devbox run render` for those halves.
Partial operations do not perform the full build's preflight and freshness checks.

Keep the `charm-freeze@0.2.2` pins in root `devbox.json` and uxlab `devbox.json` manually
in sync when upgrading. `gate:repo` includes `check:uxlab-freeze` to enforce version
parity. Worker provisioning uses a packages-only resolver: the package version is
pinned, but the nested Devbox lockfile's exact Nix store path is not guaranteed.

Outputs land in `png/`. Both `frames/` and `png/` are gitignored: they are large binaries
derived deterministically from the committed harness, so they are regenerated, not stored.

## How it works, and why this way

- **Offline render, not a live binary.** The TUI is a `bubbletea` model whose `Update` takes
  a message and whose `View()` returns a plain string. `../uxlab_gen_test.go` drives that seam
  directly (the same one `../tui_model_test.go` tests use) into a range of states, in both
  palettes, and writes each `View().Content` as raw ANSI. No server, no PTY, fully
  deterministic — and it reaches states like `limit_wait`, a stream degradation or a paused
  transcript that a live binary could not produce on demand.
- **In package `main`.** `tuiModel` and its render helpers are unexported and Go forbids
  importing a `main` package (see the header of `../tui.go`), so the generator lives beside
  the TUI as a `_test.go`, gated behind `UZI_UXLAB_GEN=1` (so `task gate:api` compiles it and
  skips it instantly). The demo lives in the same package for the same reason (`demo.go`), as
  a hidden `uzi tui --demo` flag rather than a `_test.go`, so the gate compiles and lints it.
- **lipgloss emits truecolor into the string.** In lipgloss v2 `Style.Render` writes 24-bit
  SGR escapes unconditionally; the profile downgrade happens only at write time, so the
  offline frame already carries the exact colours the TUI would draw.
- **freeze, fed the ANSI.** `render.sh` runs `freeze -l ansi`. Dark frames use freeze's
  default (light-on-dark) text colour; light frames pass `-t github` purely to get a dark
  DEFAULT foreground, because freeze's default is light and would wash out the board's
  un-styled text on a light background (a real light terminal draws it near-black). There is
  no drop shadow: frames have no margin, so it only tinted the corners and the dark
  background. Removing the drop shadow reduced render time and RSS in five sampled frames
  (8.2-34.1 s and 0.67-1.9 GB each with it, 1.4-2.1 s and 0.16-0.47 GB without).

## What's in `png/`

Every scene is rendered from the SHIPPED model, `-dark` and `-light`.

| Frame | State it captures |
|---|---|
| `board-populated` / `board-empty` / `board-admin` / `board-filter` | the run board: mixed statuses/health, empty state, factory-wide admin (OWNER), and the `/` filter |
| `board-check-states` / `detail-check-reworking` / `detail-check-gate` | completion and cross-check state words on the board, plus a reworking run with an advisory code check and a plan-check revision in the run detail (#4345) |
| `board-done-failures` / `board-done-failures-selected` | one dimmed red for DONE failure state tokens, their issue links and every DONE issues judge badge; full-red active issues badges and failure count; quiet human stops, with and without selection |
| `board-done-age` | recent finishes from older runs, legacy finish fallback, and unchanged active age |
| `board-done-run-length-160` | `board-done-age` at 160 columns: DONE rows show run length after the age (blank without a finish stamp; running row blank) |
| `detail-running` | detail, live, crew rail focused, ⇣ following |
| `detail-milestones-attributed` | two in-progress milestones each attributed to its subagent; the D3 unique-match lane also shows live age (PRD #1224) |
| `detail-focus-transcript` | detail with the transcript pane focused |
| `detail-paused` | transcript scrolled back: ⏸ N new · g ⇣ |
| `detail-stalled` | a stalled run (▲ stalled cue in the header) |
| `detail-awaiting-approval` / `detail-awaiting-input` | the two attention banners |
| `detail-limit-wait` / `detail-degraded` | usage-limit park / stream fell back to polling |
| `detail-steer-typing` / `detail-steer-confirm` / `detail-steer-queue` | steer states |
| `review-overlay` / `review-pending` | the judge review overlay (severity chip) |
| `help`, `quit` | the help overlay and quit modal |

## Files

| Path | What |
|---|---|
| `../uxlab_gen_test.go` | the screenshot generator: drives the shipped `tuiModel` into every scene (and, per sketch, `sketches`) |
| `../demo.go` | the `uzi tui --demo` showcase (shipped model + fake client + live ticker) |
| `../sketch.go` | the sketch harness: the `sketches` registry, its lipgloss primitives, and the Tier-A frame host |
| `build.sh` | provisioned-run entry point; preflight, generate, render and verify PNG freshness |
| `gen.sh` / `render.sh` | partial operations: regenerate ANSI frames / render them to PNG |
| `devbox.json` | pins `freeze`; scripts `demo`, `gen`, `render`, `build` |

## Prototyping a new TUI feature (sketches)

Everything above renders the **shipped** TUI — the `scenes` map and `--demo` both drive the
real `tuiModel`, so they can only show a view that already exists. A **sketch** is for the
step before that: previewing a feature whose render code does not exist yet, to answer "does
it look right, does it feel right to drive" before you build it for real.

Two rungs, pick the cheaper one first:

- **Tier A — static frames (the common case).** Supply a `frames func(dark bool) []string`
  that builds a few frames from the shared lipgloss primitives (`header`/`pane`/`statusbar`)
  and the shipped palette (`newPalette(dark)`). A generic host renders them fullscreen with
  paging (`n`/`p` or `←`/`→`), a light/dark toggle (`t`), help (`?`), and quit (`q`/esc) — no
  per-sketch UI code. This covers look, states, and both palettes in ~20 lines.
- **Tier B — a real `tea.Model` (opt-in).** Supply a `model func() tea.Model` for key-driven
  feel that static frames can't show. Use it only when the interaction itself is the thing
  you're prototyping.

**How to add one.** Add an entry to the `sketches` registry in `../sketch.go` — copy the
permanent `template` entry as a starting point, and build its `frames` only from the
`header`/`pane`/`statusbar` primitives plus `newPalette(dark)` so it inherits the shipped
palette rather than drifting into ad-hoc colours. Then:

```sh
cd api && go run ./cmd/uzi tui --sketch <name>   # live preview, no server
```

A bare `uzi tui --sketch` (or `--sketch list`, or an unknown name) prints the registered
sketch names. `cd api/cmd/uzi/uxlab && ./build.sh` in provisioned Claude/Codex runs
(local contributors: `devbox run build`) picks up any Tier-A sketch automatically — no generator
edit needed — and produces its `sketch-<name>-<frameIndex>-<theme>.png` alongside the shipped
scenes; a Tier-B-only sketch (no `frames`) is live-preview-only and isn't screenshotted.

**The point of a sketch is to be deleted.** A sketch is passed no `uzicli.Client` by
construction — wiring the real API into one defeats the purpose and is not supported. Once a
sketch has answered the "should we build this" question, lift its keepable lipgloss `View`
shape into the real `tuiModel` and **delete the sketch** rather than maintaining it. Feature
sketches are branch-local throwaways that should not merge to `main`: the harness ships
exactly one permanent entry, `template`, as the copyable example. This discipline is what
keeps the harness from becoming a second maintained TUI, the fate of the retired
`factoryui` prototype.

## Fixture-only interactive PTY check

From the primary checkout root, run the terminal interpreter unit controls:

```sh
python3 -B -m unittest discover -s api/cmd/uzi/uxlab -p demo_pty_test.py -v
```

Drive an **already compiled candidate** without a server or credentials.
From the primary checkout root, run one bounded
command (replace the binary path with the executable from the exact candidate
export; choose a fresh output directory):

```sh
python3 api/cmd/uzi/uxlab/demo-pty.py --binary /absolute/path/to/candidate/uzi --out "$PWD/.uzi/scratch/demo-pty-m3"
```

The driver launches only `<binary> tui --demo`, using Python's standard library
PTY support. It does not build, install tools, read other processes, run Git in
the export, change HOME, or repair a runtime. It limits the full drive to 150
seconds, each assertion to six seconds (live tick assertions to five), output
to 8 MiB, and cleanup to its own child PID with bounded waits. A failed step
stops dependent steps and still cleans up that child.

Artifacts stay in the primary checkout's `.uzi/scratch/demo-pty-m3/`:
`terminal.ansi` is diagnostic raw output; named `*.txt` files capture
the **current interpreted screen** at each checkpoint; `checks.jsonl` records
assertions and dimensions; `result.txt` records pass/failure. Assertions never
search accumulated terminal output.

Coverage includes worker filtering/selection and manual metadata, detail/help/back,
offline/automatic-drain/busy combinations, 80×12 / 80×34 / 160×60 resize and footer
retention, split focus/collapse/restore, and scheduler #418 transcript focus,
PgUp pause, new-message growth and `g` follow. Worker polls read static demo
fixtures every five seconds: they do **not** mutate cordon state. The live-update
check instead observes the demo's existing 1.2-second stream messages.

The interpreter implements cursor positioning, line/screen erasure, SGR, terminal
queries, alternate-screen modes and basic UTF-8 cell widths for this drive.
Unknown cursor/erase instructions fail the drive and leave artifacts for review;
this is not a general terminal emulator. Changes to terminal sequences, focus markers
or fixture text may require updating the driver. The child disables the CLI's
skill auto-upgrade and version check, so their pre-run hooks cannot write a skill
or contact an API before the demo starts. This command does not generate or
inspect PNGs; light/dark render inspection remains a separate verification step.

## Adding a state

Add a builder to the `scenes` map in `../uxlab_gen_test.go` (drive the real model with the
same message/key helpers the other builders use), then run
`cd api/cmd/uzi/uxlab && ./build.sh` in provisioned Claude/Codex runs (local contributors:
`devbox run build`). Inspect both themes as above. Name frames `<screen>-<state>-<theme>.png`.
