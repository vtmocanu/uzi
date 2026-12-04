# Holdout launcher

Build this Linux command from the API module and install it at
`/usr/local/bin/uzi-holdout-launcher` in the approved holdout image. Invoke it
with zero arguments. Send one validated v1 holdout manifest as UTF-8 JSON on
stdin, then close the input stream. The existing manifest parser applies the
2 MiB wire limit and validates all fields, including `files` and `image_digest`.
The launcher uses the staged tree and the image provided by the caller.

Ordinary build and test commands use a bare executable name. The launcher
searches `/usr/local/bin:/usr/bin:/bin` in order and executes the resolved
path directly. These commands run in `/stage` with this `PATH` and with
`HOME` and `TMPDIR` set to `/scratch`. All child stdin, stdout and stderr go
to the null device. The test argv must contain exactly one literal
`{UZI_JUNIT_PATH}` in a non-executable argument. It may be part of an argument
such as `--report={UZI_JUNIT_PATH}`. After a successful build and descendant
cleanup, the launcher replaces the token with an absolute path in a new
mode-0700 directory under `/scratch`. The test must write and close its
report before exiting.

## Python build adapter

Set `build_argv` to an array such as
`["uzi-holdout-python-build", "src/app.py", "src/helpers.py"]`. Supply at least one
stage-relative `.py` path. Each component must be a regular directory or,
for the final component, a regular file. The adapter refuses symlinks,
absolute paths, and traversal. It compiles only the named files in memory
and writes no bytecode. The test command runs after the build succeeds.

A Python-enabled approved image must ship CPython 3.9 or later at
`/usr/local/bin/python3` and a regular distribution inventory at
`/usr/local/share/uzi-holdout/python-inventory.txt`. Generate that inventory
from the distributions provided by the image and keep it accurate for its
immutable digest. Each line declares `name==version`. An empty inventory
is valid. The launcher supplies embedded Python code, isolated startup
flags (`-I -S -B`), an empty environment, and working directory `/`.
Compilation does not execute or import the staged files.

The adapter checks only the optional `/stage/requirements.txt`. Both this
file and the image inventory have a 64 KiB limit and use ASCII text.
Requirements use `name==version` with a unique distribution name per line.
Blank lines and hash comments are allowed. Separate inline comments from
the declaration with a space or tab. Names compare case-insensitively
with runs of hyphens, underscores, and periods normalized to one hyphen.
Pins compare by exact version text. Versions begin with an ASCII letter or
digit and may also contain periods, exclamation marks, plus signs,
underscores, and hyphens. The adapter treats other requirement syntax
(including ranges, markers, extras, URLs, and includes) as setup failure.
It reads no alternative dependency files and installs nothing.

## Result stream

Stdout contains exactly one UTF-8 JSON line, terminated by LF, and the launcher
exits zero when it writes that frame. The longest frame is 66 bytes.

- `{"kind":"setup_failed"}` covers invalid invocation or input, ordinary
  build failure, indeterminate Python build failure, report-directory
  setup failure, and a test that could not start or that died by signal.
- `{"kind":"compile_failed"}` means the Python adapter found a syntax
  error in a named source after accepting the offline dependency inputs.
- `{"kind":"dependency_unavailable"}` means a supported Python requirement
  has no matching entry in the image inventory.
- `{"kind":"test_completed","exitCode":0,"declaredCase":"passed"}` gives
  the test's normal exit code (0 through 255) and the exact declared case
  verdict. The verdict is `passed`, `failed`, or `invalid`. An absent,
  unreadable, oversized, or invalid report produces `invalid`.

Only the Python adapter can emit a typed build result. Exit codes and
diagnostics from ordinary builds carry no typed evidence.

Accept evidence only after container exit zero and receipt of exactly one
well-formed frame. Treat a missing, extra, or invalid frame or abnormal
container exit as setup failure. Preserve the exit code and case verdict so
the runner can classify contradictions as `inconsistent_result`. Use an
attached, non-TTY stream with stderr separated from stdout. Attach before
start, deliver stdin through EOF, and collect the bounded frame from the
attached stdout stream. The runner config disables persistent container logs.

Provision the launcher as PID 1 of a fresh private PID namespace, with the
read-only staged tree, bounded `nodev` scratch, dropped capabilities and
the outer execution deadline. The launcher requires Linux
`PR_SET_DUMPABLE` to protect its attach file descriptors from same-UID
children. Scratch and remaining processes are cleaned up with the one-shot
container. Code executing in the test process can see the argument and write
its report. The fresh path protects against reports pre-seeded at fixed paths.
