# Holdout launcher

Build this Linux command from the API module and install it at
`/usr/local/bin/uzi-holdout-launcher` in the approved holdout image. Invoke it
with zero arguments. Send one validated v1 holdout manifest as UTF-8 JSON on
stdin, then close the input stream. The existing manifest parser applies the
2 MiB wire limit and validates all fields, including `files` and `image_digest`.
The launcher uses the staged tree and the image provided by the caller.

The first entry of each argv is a bare executable name. The launcher searches
`/usr/local/bin:/usr/bin:/bin` in order and executes the resolved path directly.
Both commands run in `/stage` with this `PATH` and with `HOME` and `TMPDIR`
set to `/scratch`. Child stdin, stdout and stderr go to the null device. The
test argv must contain exactly one literal `{UZI_JUNIT_PATH}` in a
non-executable argument. It may be part of an argument such as
`--report={UZI_JUNIT_PATH}`. After the build exits zero, the launcher replaces
the token with an absolute path in a new mode-0700 directory under
`/scratch`. The test must write and close its report before exiting.

Stdout contains exactly one UTF-8 JSON line, terminated by LF, and the launcher
exits zero when it writes that frame. The longest frame is 66 bytes.

- `{"kind":"setup_failed"}` covers invalid invocation or input, build failure,
  report-directory setup failure, and a test that could not start or that died
  by signal.
- `{"kind":"test_completed","exitCode":0,"declaredCase":"passed"}` gives
  the test's normal exit code (0 through 255) and the exact declared case
  verdict. The verdict is `passed`, `failed`, or `invalid`. An absent,
  unreadable, oversized, or invalid report produces `invalid`.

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
