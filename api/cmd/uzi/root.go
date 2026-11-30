package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/producttoken"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// realGit is the production Env.Git: it runs `git <args>` in dir, returning the
// trimmed stdout on success. On failure the returned error carries git's stderr
// so the caller can report a clean, actionable message. Stdin and stderr are
// connected to the process so an interactive credential helper can prompt on a
// push/delete (the user's own creds — PRD #400 Decision 6); stdout is captured so
// a value read like `git remote get-url --push --all origin` is returned rather than printed.
// stderr is BOTH streamed (so the prompt is visible) and captured (so the error
// message is clean) via an io.MultiWriter.
func realGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...) //nolint:gosec // G204: the CLI's own git shell-out seam — `git <args>` where args are internal command literals (`git remote get-url --push --all origin`, `push … uzi/task/<id>`), never remote/untrusted input; running the operator's git with the operator's creds is the intended behaviour (PRD #400 M3).
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(&stderr, os.Stderr)
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// realBrew is the production Env.Brew: it runs `brew <args>` (PRD #1251 M1's startup
// update prompt). It has two modes, matching how the TUI uses the seam:
//
//   - foreground == false: a QUIET detection probe (`brew --prefix --installed <formula>` for both formulas).
//     stdout is captured, with a shared 64 KiB stdout+stderr budget for at most 10 seconds,
//     and no output reaches the terminal — a `brew: command not found` here just means
//     "unknown ownership", not an error the user should see.
//   - foreground == true: the selected formula upgrade, run AFTER the TUI has exited
//     (D1). The subprocess stdout/stderr are wired to the real os.Stdout/os.Stderr so the
//     from-source compile progress and any failure are visible; nothing is captured.
//
// Same injection-seam contract as Git/NewClient above: DefaultEnv wires this, tests
// inject a fake that records (foreground, args) and returns canned output without forking
// brew.
func realBrew(foreground bool, args ...string) (string, error) {
	if foreground {
		return "", foregroundBrewCommand(args...).Run()
	}
	return quietProcess(runProcess, "brew", args, nil)
}

func foregroundBrewCommand(args ...string) *exec.Cmd {
	cmd := exec.Command("brew", args...) //nolint:gosec // G204: the CLI's own brew seam; args are allowlisted `upgrade vtmocanu/tap/uzi-cli` or `upgrade vtmocanu/tap/uzi-cli-rc` literals.
	// Homebrew refuses to run when its inherited working directory was deleted.
	cmd.Dir = "/"
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

var errBrewProbeOverflow = errors.New("brew probe output exceeds 64 KiB")

// version is stamped at build time via -ldflags "-X main.version=vX.Y.Z"
// (the brew formula does this). It equals the uzi v* tag the binary was built
// from, making `uzi version` == the API version it was compiled against.
var version = "dev"

// Env holds the injectable dependencies of the CLI: where output goes, how the
// API client is built, and the config store. Tests build an Env with a fake
// client and an in-memory store; DefaultEnv wires the real ones.
type Env struct {
	Stdout    io.Writer
	Stderr    io.Writer
	Stdin     io.Reader
	StdoutTTY bool
	// StdinTTY reports whether stdin is a terminal. `uzi auth token` uses it to
	// decide between prompting (TTY) and reading a piped token (non-TTY); the
	// credential is never taken from argv (PRD #64).
	StdinTTY bool

	// ReadVaultPassword reads terminal input without echo; tests inject a reader.
	ReadVaultPassword func(context.Context, io.Reader) ([]byte, error)

	// NewClient builds the API client from resolved settings. M3 wires the
	// real-client stub; tests inject a fake; M7 replaces the default with the
	// live HTTP client.
	NewClient func(uzicli.Settings) uzicli.Client

	// Git runs `git <args>` in dir and returns its trimmed stdout, or an error
	// whose message includes git's stderr on failure. It is the CLI's one
	// shell-out seam (PRD #400 M3): `uzi handoff` uses it to detect the repo's
	// origin and to push local HEAD to the server-named uzi/task/<id> branch with
	// the USER's own credentials. DefaultEnv wires the real exec.Command (with
	// stdin/stderr connected so a credential helper can prompt); tests inject a
	// fake that records calls and returns canned output/errors, so no command test
	// forks git. Same injection-seam contract as NewClient above.
	Git func(dir string, args ...string) (string, error)

	// SSHConfig runs `ssh <args>` (always `-G ... -- host`) and returns its stdout, capped
	// at 64 KiB; `uzi handoff` uses it to learn which host an ssh origin really resolves
	// to. ssh -G does not connect, but it EVALUATES the user's ssh config, including
	// `Match exec` blocks that can run local commands. DefaultEnv wires realSSHConfig;
	// tests inject a fake that records argv, so no test forks ssh. A nil seam reports an
	// error through the sshConfig accessor, which handoff treats as an unresolved host.
	// The probe mirrors the ssh git push starts: run from the worktree root, with git's
	// repository-local variables removed from the environment (sshProbe).
	SSHConfig func(ctx context.Context, p sshProbe) (string, error)

	// LookupEnv is the presence-aware environment lookup (a variable that is set but
	// empty is distinguishable from an unset one). `uzi handoff` reads GIT_SSH and
	// GIT_SSH_COMMAND through it. DefaultEnv wires os.LookupEnv; a nil seam reads as
	// unset, never os.LookupEnv, for the same isolation reason as Getenv.
	LookupEnv func(string) (string, bool)

	// Brew runs `brew <args>` for the TUI startup update prompt (PRD #1251 M1): brew
	// detection (`brew --prefix --installed <formula>` for both formulas) and the
	// selected formula upgrade hand-off on foreground exit. foreground==false captures output quietly for a
	// detection probe; foreground==true wires the subprocess to os.Stdout/os.Stderr so
	// the from-source compile is visible (D1). DefaultEnv wires realBrew; tests inject a
	// fake that records the (foreground, args) call and returns canned output, so no test
	// forks brew. Same injection-seam contract as Git above; may be nil (a test that never
	// exercises the prompt), read through the brew() accessor which then reports unknown ownership.
	Brew       func(foreground bool, args ...string) (string, error)
	Executable func() (string, error)
	// InstalledCLI probes the formula-owned executable quietly, returning its version
	// and verified path. A nil seam reports verification failure; tests inject a fake
	// without launching processes.
	InstalledCLI func(formula string) (installedCLI, error)
	// Exec replaces this process with argv run from path (syscall.Exec), so a verified
	// "Update now" restarts the TUI on the new binary. Tests inject a recorder; a nil
	// seam reports that the restart failed.
	Exec func(path string, argv, envv []string) error
	// Args is the argument slice Main was invoked with (without the program name),
	// recorded so the post-upgrade relaunch repeats the exact invocation.
	Args []string

	// Store reads config/credentials. May be nil (e.g. no home dir), in which
	// case only env/flags supply settings.
	Store *uzicli.Store

	// Getenv is the environment-lookup seam used for skill target resolution
	// ($CODEX_HOME). DefaultEnv wires os.Getenv; tests inject a deterministic lookup
	// so a developer's exported $CODEX_HOME can never leak into a temp-home test. A
	// nil Getenv reads as the empty string (see getenv) — deliberately NOT a fallback
	// to os.Getenv, which would break that isolation (PRD #1143 M1/D8).
	Getenv func(string) string

	// SkillHome is the base dir the bundled skill installs under (the fixed Claude
	// tail .claude/skills/uzi-cli/ and the fixed Codex tail .agents/skills/uzi-cli/).
	// Empty means os.UserHomeDir(). This is a TEST/INJECTION SEAM only — DefaultEnv
	// leaves it empty (real home) and it is never populated from a flag/env/config.
	// The only environment-derived path component is the Codex hook/config home, taken
	// from $CODEX_HOME via the Getenv seam, validated absolute and cleaned — so the "no
	// untrusted input reaches a path component" property (PRD #64/#1143) holds. Tests
	// point it at a temp dir.
	SkillHome string

	// AutoUpgradeSkill enables the best-effort skill self-upgrade run before every
	// command. DefaultEnv enables it; command tests leave it false so unrelated
	// tests do no filesystem writes. UZI_SKILL_AUTO_UPGRADE=0 disables it at runtime.
	AutoUpgradeSkill bool

	// CheckServerVersion enables the best-effort CLI-vs-server skew warning run
	// before every command (and inline in `uzi version`). DefaultEnv enables it;
	// command tests leave it false so unrelated tests make no network call and no
	// filesystem write. UZI_VERSION_CHECK=0 disables it at runtime.
	//
	// Same seam and same reasoning as AutoUpgradeSkill, deliberately: a test that has
	// to opt IN to a background behaviour is the only shape under which adding one
	// does not silently rewrite what every existing test exercises.
	CheckServerVersion bool
}

// DefaultEnv wires the real dependencies.
func DefaultEnv() Env {
	store, _ := uzicli.DefaultStore() // nil store tolerated; env/flags still work
	return Env{
		Stdout:             os.Stdout,
		Stderr:             os.Stderr,
		Stdin:              os.Stdin,
		StdoutTTY:          uzicli.IsTerminal(os.Stdout),
		StdinTTY:           uzicli.IsTerminal(os.Stdin),
		ReadVaultPassword:  readVaultTerminalPassword,
		NewClient:          func(s uzicli.Settings) uzicli.Client { return uzicli.NewHTTPClient(s) },
		Git:                realGit,
		SSHConfig:          realSSHConfig,
		LookupEnv:          os.LookupEnv,
		Brew:               realBrew,
		Executable:         os.Executable,
		InstalledCLI:       realInstalledCLI,
		Exec:               syscall.Exec,
		Store:              store,
		Getenv:             os.Getenv,
		AutoUpgradeSkill:   true,
		CheckServerVersion: true,
	}
}

// getenv is the nil-safe accessor for the Env.Getenv seam. A nil Getenv reads as
// "" — NEVER os.Getenv — so a test that leaves it unset gets a deterministic empty
// environment and cannot pick up a developer's exported $CODEX_HOME.
func (e Env) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

// envSet is the nil-safe presence check over Env.LookupEnv: a nil seam reads as unset.
// It reports set even for an empty value.
func (e Env) envSet(k string) bool {
	if e.LookupEnv == nil {
		return false
	}
	_, ok := e.LookupEnv(k)
	return ok
}

// sshConfig is the nil-safe accessor for Env.SSHConfig: a nil seam is an error.
func (e Env) sshConfig(ctx context.Context, p sshProbe) (string, error) {
	if e.SSHConfig == nil {
		return "", errors.New("ssh config lookup is unavailable")
	}
	return e.SSHConfig(ctx, p)
}

// sshConfigMaxOutput caps the stdout realSSHConfig will accept from ssh -G.
const sshConfigMaxOutput = 64 << 10

var errSSHConfigOverflow = errors.New("ssh -G output exceeds 64 KiB")

// sshCapture collects stdout up to a byte cap; on overflow it cancels the command's
// context and every later write fails.
type sshCapture struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	max    int
	over   bool
	cancel context.CancelFunc
}

func (c *sshCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.over {
		return 0, errSSHConfigOverflow
	}
	if room := c.max - c.buf.Len(); len(p) > room {
		c.buf.Write(p[:room])
		c.over = true
		c.cancel()
		return room, errSSHConfigOverflow
	}
	return c.buf.Write(p)
}

// sshProbe is one ssh -G invocation shaped like the ssh git push starts: git chdirs to
// the worktree root and removes its repository-local variables before running ssh, so
// relative paths and environment tests in a `Match exec` rule see the same values.
type sshProbe struct {
	dir   string   // worktree root (git rev-parse --show-toplevel)
	unset []string // git rev-parse --local-env-vars
	args  []string // -G [-l user] [-p port] -- host command
}

// newSSHConfigCmd builds the ssh command: argv only, run in p.dir, stdin not connected
// and stderr discarded (nil), WaitDelay bounding pipe waits after a kill. Its
// environment is uzi's minus p.unset, never nil.
func newSSHConfigCmd(ctx context.Context, p sshProbe) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "ssh", p.args...) //nolint:gosec // G204: argv-only `ssh -G [-l user] [-p port] -- host`; handoff validates host/user/port against a leading '-' and passes `--` before the host, and runs no shell.
	cmd.WaitDelay = time.Second
	cmd.Dir = p.dir
	cmd.Env = envWithout(os.Environ(), p.unset)
	return cmd
}

// envWithout returns environ minus every KEY=... entry whose KEY is in unset. The result
// is never nil, so exec never falls back to the full inherited environment.
func envWithout(environ, unset []string) []string {
	drop := make(map[string]bool, len(unset))
	for _, k := range unset {
		drop[k] = true
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			out = append(out, kv)
		}
	}
	return out
}

// realSSHConfig is the production Env.SSHConfig. ssh -G does not connect, but it
// EVALUATES the user's ssh config, including `Match exec` blocks that can run local
// commands: it is configuration evaluation, not a side-effect-free lookup. The ctx
// kills the direct ssh child and WaitDelay bounds the pipe waits; neither guarantees
// that descendants started by a Match exec block terminate.
func realSSHConfig(ctx context.Context, p sshProbe) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := newSSHConfigCmd(ctx, p)
	c := &sshCapture{max: sshConfigMaxOutput, cancel: cancel}
	cmd.Stdout = c
	err := cmd.Run()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.over {
		return "", errSSHConfigOverflow
	}
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}
	if err != nil {
		return "", err
	}
	return c.buf.String(), nil
}

// globalFlags are the persistent flags shared by every command.
type globalFlags struct {
	json    bool
	url     string
	quiet   bool
	noColor bool
	context string
}

// Main builds the command tree, runs it, prints any error to stderr, and maps
// the result to a process exit code.
func Main(env Env, args []string) int {
	return mainContext(context.Background(), env, args)
}

// mainContext is Main with an explicit command context, so a test can cancel a running command
// and still read the error line Main prints.
func mainContext(ctx context.Context, env Env, args []string) int {
	env.Args = args
	root := newRootCmd(env)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	if err != nil {
		// CellText, and this one line covers more untrusted text than any other in the
		// CLI (#180): statusError folds the server's {"error": "..."} body verbatim into
		// the message, so EVERY failing command prints server-supplied bytes here. It
		// does not go through the Printer, so the boundary in uzicli/output.go cannot
		// reach it.
		//
		// CellText, not SanitizeTTY: this is a one-line report with a fixed "uzi: "
		// prefix, so a newline in a server error would print a second line that carries
		// no prefix and reads as the CLI's own voice.
		//
		// The LOCAL cellText, not uzicli.CellText: the server's {"error": "..."} body is
		// read via a 32 MiB io.LimitReader in uzicli, and CellText does not truncate, so a
		// hostile server's megabyte-long error would print here in full. The local helper
		// adds compactText's 200-char cap on top of the SAME strip/fold, keeping this
		// broadest untrusted-text line bounded (#220).
		_, _ = fmt.Fprintln(env.Stderr, "uzi:", cellText(err.Error()))
	}
	return uzicli.ExitCodeFor(err)
}

func newRootCmd(env Env) *cobra.Command {
	gf := &globalFlags{}

	root := &cobra.Command{
		Use:   "uzi",
		Short: "Terminal control of the uzi factory, for humans and agents",
		Long: "uzi drives the factory from the terminal: list and follow runs, approve plan\n" +
			"gates, manage workers, and read admin state. Humans get tables; agents get\n" +
			"--json and documented exit codes.",
		Version: version,
		// We print errors and map exit codes ourselves in Main; silence cobra's
		// own error/usage dumping so output stays under our control.
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	// Best-effort skill self-upgrade before every command, so an agent always
	// drives the CLI with a SKILL.md matching THIS binary. It is deliberately
	// skipped for the `uzi skill ...` verbs (which manage the skill directly, and
	// would otherwise race their own report). Never fatal, never blocking: any
	// error warns on stderr and the real command still runs — a read-only $HOME in
	// CI must not break `uzi run list --json`.
	//
	// 🔴 THIS SEAM IS SINGLE-OCCUPANCY AND NOW HAS TWO CONSUMERS. cobra walks
	// ancestors and BREAKS at the first command carrying a PersistentPreRun, and
	// EnableTraverseRunHooks is unset, so a subcommand that later sets its own hook
	// silently disables BOTH of these with nothing failing anywhere. Add work HERE
	// rather than on a subcommand.
	//
	// The skew check runs SECOND, after the purely local skill work: it is the one
	// that may make a network call, and ordering the local work first means a slow
	// or hanging endpoint cannot delay it.
	root.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		if env.AutoUpgradeSkill && !underSkillCmd(cmd) {
			maybeAutoUpgradeSkill(env)
		}
		maybeWarnVersionSkew(cmd, env, gf)
	}
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	if env.Stdin != nil {
		root.SetIn(env.Stdin)
	}
	// Wrap cobra's flag parse errors (unknown/invalid flag) into an *ExitError so
	// they map to the usage exit code (2), keeping ExitCodeFor's default free to be
	// the generic error (1) for anything that leaks unwrapped.
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return uzicli.Exitf(uzicli.ExitUsage, "%v", err)
	})

	pf := root.PersistentFlags()
	pf.BoolVar(&gf.json, "json", false, "machine-readable JSON output (for agents)")
	pf.StringVar(&gf.url, "url", "", "uzi API base URL (overrides config and $UZI_URL)")
	pf.BoolVar(&gf.quiet, "quiet", false, "suppress non-essential output")
	pf.BoolVar(&gf.noColor, "no-color", false, "disable colour output")
	pf.StringVarP(&gf.context, "context", "c", "", "named context to use (overrides $UZI_CONTEXT and config current)")

	root.AddCommand(
		newLoginCmd(env, gf),
		newLogoutCmd(env, gf),
		newAuthCmd(env, gf),
		newContextCmd(env, gf),
		newWhoamiCmd(env, gf),
		newVaultCmd(env, gf),
		newSettingsCmd(env, gf),
		newAgentTemplateCmd(env, gf),
		newRunCmd(env, gf),
		newEvalCmd(env, gf),
		newPRCmd(env, gf),
		newCICmd(env, gf),
		newScheduleCmd(env, gf),
		newTUICmd(env, gf),
		newReviewCmd(env, gf),
		newFindingsCmd(env, gf),
		newWorkerCmd(env, gf),
		newTokenCmd(env, gf),
		newProviderCmd(env, gf),
		newRateLimitsCmd(env, gf),
		newMemoryCmd(env, gf),
		newEnvCmd(env, gf),
		newDocsCmd(env, gf),
		newRepoCmd(env, gf),
		newIssueTrackerCmd(env, gf),
		newProjectSyncCmd(env, gf),
		newHandoffCmd(env, gf),
		newJobCmd(env, gf),
		newAdminCmd(env, gf),
		newSkillCmd(env, gf),
		newVersionCmd(env, gf),
	)
	return root
}

// resolveContextName returns the active context name and whether it was chosen
// explicitly. Precedence (PRD #427 D1): --context/-c flag > $UZI_CONTEXT >
// config.Current > "default". An empty flag or empty $UZI_CONTEXT is treated as
// unset (the same `!= ""` "set" test resolveSettings uses for $UZI_URL), so
// `-c ""` falls through. `explicit` is true when the name came from the flag,
// $UZI_CONTEXT, or config.Current, and false only for the implicit "default"
// fallback — D9's existence check keys on that bit.
//
// It resolves the NAME ONLY; it does not validate that the context exists. A
// LoadConfig failure is surfaced as the error return rather than swallowed. When
// env.Store is nil there is no config, so the implicit "default" is returned.
func resolveContextName(env Env, gf *globalFlags) (string, bool, error) {
	if gf.context != "" {
		return gf.context, true, nil
	}
	if v := os.Getenv("UZI_CONTEXT"); v != "" {
		return v, true, nil
	}
	if env.Store == nil {
		return "default", false, nil
	}
	cfg, err := env.Store.LoadConfig()
	if err != nil {
		return "", false, err
	}
	if cfg.Current != "" {
		return cfg.Current, true, nil
	}
	return "default", false, nil
}

// resolveSettings resolves the active context (PRD #427 D1), reads its stored
// URL/token, applies D3 URL inheritance from the default context, then layers
// env vars and flags on top. Precedence for the URL: --url > $UZI_URL > active
// context URL > default context URL; for the token: $UZI_TOKEN > active context
// token. There is deliberately no --token flag — a credential must never land on
// argv (PRD #64).
func resolveSettings(env Env, gf *globalFlags) (uzicli.Settings, error) {
	name, explicit, err := resolveContextName(env, gf)
	if err != nil {
		return uzicli.Settings{}, uzicli.Exitf(uzicli.ExitAuth, "%v", err)
	}

	var s uzicli.Settings
	if env.Store != nil {
		cfg, err := env.Store.LoadConfig()
		if err != nil {
			return s, uzicli.Exitf(uzicli.ExitAuth, "%v", err)
		}
		creds, err := env.Store.LoadCredentials()
		if err != nil {
			return s, uzicli.Exitf(uzicli.ExitAuth, "%v", err)
		}
		// D9: an explicitly named context that exists in neither map is an error
		// before any client is built. The implicit "default" fallback must never
		// error on absence — a fresh user's first `uzi --url … login` has no
		// stored default context yet.
		if explicit {
			_, inCfg := cfg.Contexts[name]
			_, inCreds := creds.Contexts[name]
			if !inCfg && !inCreds {
				return s, uzicli.Exitf(uzicli.ExitUsage, "unknown context %q", name)
			}
		}
		s, err = env.Store.Resolve(name)
		if err != nil {
			return s, uzicli.Exitf(uzicli.ExitAuth, "%v", err)
		}
	}
	// URL layering — D3 inheritance plus $UZI_URL/--url — is factored into
	// resolveURL so `login` (which must resolve a URL for a brand-new --context
	// name that D9 would reject) shares the exact same precedence and cannot drift
	// from it. The result overrides s.URL from Resolve above (resolveURL re-reads
	// the same stored URL), so the two are equivalent for an existing context.
	u, err := resolveURL(env, gf, name)
	if err != nil {
		return s, err
	}
	s.URL = u
	if v := os.Getenv("UZI_TOKEN"); v != "" {
		s.Token = v
	}
	if err := rejectProductToken(s.Token); err != nil {
		return uzicli.Settings{}, err
	}
	return s, nil
}

// msgProductTokenCLI is the fixed message for a product token handed to the CLI. It
// names the prefix constant only and never interpolates the credential, so the
// token value cannot reach stderr.
const msgProductTokenCLI = "product tokens (" + producttoken.Prefix + ") only work on /api/v1; " +
	"the uzi CLI needs a CLI token (uzc_ or uza_): unset UZI_TOKEN if it holds this token, " +
	"then run \"uzi login\" or mint a CLI token in Settings > Access"

// rejectProductToken fails fast when the resolved credential ($UZI_TOKEN or the
// active context's stored token) is a product token (PRD #1907 M6). A product
// token is for an external product's own integration, never for the CLI (`uzi job`
// calls /api/v1 with a uzc_ user token), so refusing here names the fix before any
// request is built. resolveSettings is the one place
// both token sources merge, and env.client builds every authenticated client from
// it.
func rejectProductToken(token string) error {
	if producttoken.HasPrefix(token) {
		return uzicli.Exitf(uzicli.ExitAuth, "%s", msgProductTokenCLI)
	}
	return nil
}

// resolveURL resolves the API base URL for the named context with the same
// precedence resolveSettings applies — --url > $UZI_URL > the context's own
// stored URL > the default context's stored URL (D3 inheritance) — but WITHOUT
// D9's existence gate and without touching credentials. `login` uses it: a login
// is a WRITE that D4 lets CREATE a brand-new --context name, so it must resolve a
// URL for a context resolveSettings would reject as unknown, and it needs only the
// URL (the token comes fresh from the server).
func resolveURL(env Env, gf *globalFlags, name string) (string, error) {
	var u string
	if env.Store != nil {
		cfg, err := env.Store.LoadConfig()
		if err != nil {
			return "", uzicli.Exitf(uzicli.ExitAuth, "%v", err)
		}
		u = cfg.Contexts[name].URL
		// D3: a context with no stored URL inherits the default context's URL.
		if u == "" && name != "default" {
			u = cfg.Contexts["default"].URL
		}
	}
	if v := os.Getenv("UZI_URL"); v != "" {
		u = v
	}
	if gf.url != "" {
		u = gf.url
	}
	return u, nil
}

// client resolves settings and builds the API client.
func (env Env) client(gf *globalFlags) (uzicli.Client, error) {
	s, err := resolveSettings(env, gf)
	if err != nil {
		return nil, err
	}
	return env.NewClient(s), nil
}

// msgAdminTokenJob is the fixed message for an admin (uza_) token handed to a job command:
// /api/v1 accepts user tokens only and would answer 401.
const msgAdminTokenJob = "the job commands need a uzc_ user token; admin (" + clitoken.PrefixAdmin +
	") tokens are not accepted by /api/v1: use a context or token holding a uzc_ token"

// jobClient is env.client for the `uzi job` commands, which call /api/v1: it refuses an
// admin (uza_) token up front with a usage error rather than letting the request 401.
func (env Env) jobClient(gf *globalFlags) (uzicli.Client, error) {
	s, err := resolveSettings(env, gf)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(s.Token, clitoken.PrefixAdmin) {
		return nil, uzicli.Exitf(uzicli.ExitUsage, "%s", msgAdminTokenJob)
	}
	return env.NewClient(s), nil
}

// printer builds the output renderer for the current global flags.
func (env Env) printer(gf *globalFlags) *uzicli.Printer {
	return uzicli.NewPrinter(env.Stdout, env.StdoutTTY, gf.json, gf.noColor, gf.quiet)
}
