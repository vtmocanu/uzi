# Holdout acquisition helper

Build this command from the `api` module with `go build ./cmd/uzi-holdout-acquire` for the worker's Linux architecture. The trusted worker image supplies `/bin/bash` with `ulimit -v`, `/usr/bin/git` with SHA-1 repository support, and the system TLS trust store. The holdout worker mounts the existing worker-only 448 MiB memory emptyDir at `/var/lib/uzi-holdout/acquisition`. The helper relies on that mount for the disk quota and on its isolation from the daemon, sandbox and candidate. The mount must start empty and be writable by the worker. The helper creates its own mode-0700 directory inside it.

The worker invokes the helper with no arguments. It writes a single JSON object of at most 16 KiB to stdin and closes the pipe. All three fields are required strings.

```json
{"repoUrl":"https://forge.example/team/repo.git","authorization":"","sha":"0123456789abcdef0123456789abcdef01234567"}
```

The trusted worker supplies the forge-validated URL and exact lowercase SHA-1 pin. The authorization field is the full HTTP Authorization value, or an empty string for anonymous acquisition. Keep the request out of logs, argv and environment variables. The helper accepts no owner bundle. HTTPS acquisition uses Git smart HTTP v0 with side-band-64k and requests the exact pin at depth one when the server advertises shallow support and allows that want. If the pin is no longer advertised and the server does not advertise permission to request a reachable SHA, the helper requests a depth-32 pack from the advertised HEAD when shallow fetch is available. The original pin must still resolve to an exact commit in the received pack. Servers without shallow support can supply a full pack for a permitted direct want. The HTTPS exchange has a two-minute timeout, a 192 MiB response-body budget, and preflight ceilings of 128 MiB packed, 272 MiB inflated, 256 MiB per object and 20,000 pack entries. Discovery accepts up to 20,000 ref records, and shallow negotiation accepts up to 1,024 boundary commits. The helper uses the boundary list during strict unpacking and removes it before publication. After fetch, Git runs under a 384 MiB address-space limit per command and a shared one-minute ingestion deadline. Large repositories can exceed these limits.

On exit 0, pass `/var/lib/uzi-holdout/acquisition/git` as the Git directory to `createHoldoutStager` in `agent/src/eval-holdout-stage.ts`. Keep the acquisition directory private and stable while staging reads its loose objects. Mount only the staged tree into the sandbox. The worker retires acquisition storage after staging. On failure the helper removes its own partial directory. If the process is forcibly killed or cleanup fails, retire the attempt and its volume before reuse.

The helper emits no stdout or stderr diagnostics. The exit statuses are:

| Status | Meaning |
| --- | --- |
| 0 | Acquisition published |
| 1 | Invalid request or stdin timed out |
| 2 | Workspace unavailable, unclean or already reserved |
| 3 | HTTPS fetch or pack preflight failed |
| 4 | Git ingestion, pin verification or publication failed |
| 5 | Partial workspace cleanup failed |

The focused Go tests use the real local Bash and Git binaries with synthetic packs. They run without a forge or Kubernetes. The hosted worker images install the helper, and the one-shot holdout worker invokes it. The controller reconciles the private volumes during teardown.
