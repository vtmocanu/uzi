package main

// eval_extend.go holds `uzi eval extend` (issue #5142): the owner of a running eval adds time to every
// running trial's wall limit, and to the limit every later trial is stamped with. One request carries one
// idempotency key, so a retry after a lost reply cannot add the time twice.

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/shellquote"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// evalExtendRetries bounds the same-key retries of an extension whose outcome is unknown.
const evalExtendRetries = 2

// evalExtendContendedReason is the server's one ambiguous refusal (evalsvc.ReasonExtendContended): the
// retries ran out before the request could be decided, so it may be a replay of an extension that
// committed. It is spelled out here because the CLI does not link the server's packages.
const evalExtendContendedReason = "eval_extend_contended"

// evalExtendMaxKeyBytes bounds a key the caller names. The server takes up to 256 bytes, but Main prints a
// failure as one line cut at 200 characters, and the line that names the key to re-run with has to fit
// whole: the recovery text is about 70 characters, so a key of 100 bytes leaves room to spare.
const evalExtendMaxKeyBytes = 100

// evalExtendSleep waits between same-key retries. It starts as the fresh-resume wait and honors the same
// context cancellation; tests replace it.
var evalExtendSleep = freshResumeSleep

type evalExtendRequest struct {
	Seconds        int    `json:"seconds"`
	IdempotencyKey string `json:"idempotency_key"`
}

func newEvalExtendCmd(env Env, gf *globalFlags) *cobra.Command {
	var by, keyFlag string
	cmd := &cobra.Command{
		Use:   "extend <eval>",
		Short: "Add time to a running eval's trial limit (owner-only): --by 1h",
		Long: "Add time to the wall-clock limit of every running trial of an eval, and to the limit every later " +
			"trial starts with. The time stacks on the current limit. Only the eval's owner can extend it.\n\n" +
			"--by takes a duration: Go's `1h`, `90m`, `1h30m`, plus a `d` (day = 24h) unit. It must be at least " +
			"60 seconds; a smaller, negative or unparseable value is a usage error (exit 2). The instance's " +
			"per-request cap, wall ceiling and worker support decide whether the server accepts it: a refusal is " +
			"a 409 (exit 5) that names its reason (for example eval_extend_over_cap) and, when it has a limit, " +
			"the limit and the room left.\n\n" +
			"The command prints the idempotency key to stderr before it sends anything. It retries up to twice with " +
			"the same key, so the time is added once, when the connection fails, when the server answers a 5xx or " +
			"429 that names no reason, or when it answers eval_extend_contended. If it still cannot tell, the " +
			"extension may have been recorded: re-run with the same --idempotency-key instead of a new request. A " +
			"5xx or 429 that names a reason, and a 401 or 403 that names none, are not retried but end the same " +
			"way.\n\n" +
			"The eval get and eval report commands show the new limit, each extension and whether the worker applied " +
			"it, and how much of its limit each running trial has used.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := evalUUID(args[0], "eval")
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("by") {
				return uzicli.Exitf(uzicli.ExitUsage, "eval extend needs --by <duration> (e.g. --by 1h, --by 90m, --by 1h30m, --by 1d)")
			}
			seconds, err := parseExtendDuration(by)
			if err != nil {
				return err
			}
			key, err := evalExtendKey(cmd.Flags().Changed("idempotency-key"), keyFlag)
			if err != nil {
				return err
			}
			// Fail on a missing login before the key is printed: the key is only worth printing when a
			// request can follow it.
			if _, err := env.client(gf); err != nil {
				return err
			}
			// Print the key first: a request that dies mid-flight (a closed terminal, a killed process)
			// leaves it as the only way to ask the server what happened.
			_, _ = fmt.Fprintf(env.Stderr, "idempotency key: %s\n", key)
			body, err := postEvalExtend(cmd.Context(), env, gf, id, seconds, key)
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format != uzicli.FormatJSON {
				if gf.quiet {
					return nil
				}
				p.Printf("Extended eval %s by %s.\n", id, evalWallDuration(int64(seconds)))
			}
			return renderEvalResponse(env, gf, body)
		},
	}
	cmd.Flags().StringVar(&by, "by", "", "how much time to add to each running trial's limit: 1h, 90m, 1h30m, 1d (day = 24h); required, at least 60 seconds")
	cmd.Flags().StringVar(&keyFlag, "idempotency-key", "", "reuse this key to retry an extension whose outcome is unknown (defaults to a generated UUID; up to 100 bytes of printable text)")
	return cmd
}

// evalExtendKey returns the key to send: the one the caller named, or a fresh UUID for this invocation. A
// named key must survive CellText unchanged, so what the command prints and what a re-run must pass are
// the same text, and fit evalExtendMaxKeyBytes.
func evalExtendKey(named bool, raw string) (string, error) {
	if !named {
		key, err := uuid.NewRandom()
		if err != nil {
			return "", fmt.Errorf("generate eval idempotency key: %w", err)
		}
		return key.String(), nil
	}
	if raw == "" || len(raw) > evalExtendMaxKeyBytes || uzicli.CellText(raw) != raw {
		return "", uzicli.Exitf(uzicli.ExitUsage, "--idempotency-key must be 1 to %d bytes of printable text with no control characters or edge spaces", evalExtendMaxKeyBytes)
	}
	return raw, nil
}

// postEvalExtend sends the extension and retries the SAME key while its outcome is unknown. Two kinds of
// outcome are retried, with a bounded wait and at most evalExtendRetries retries in all: an
// ExitUnreachable with no server reason (a transport failure, or a 5xx or 429 that names none), and the
// server's eval_extend_contended refusal. Every other outcome is final and is not retried.
//
// Three kinds of outcome are ambiguous, meaning the extension may have been recorded: an
// ExitUnreachable, with or without a server reason (a transport failure, a 5xx or a 429), the contended
// 409, and a 401 or 403 with no server reason (ExitAuth with an empty Reason: a session, CSRF or
// read-only refusal). A 401 or 403 that carries a reason is the server's own decision. After any
// ambiguous attempt, every final failure names the key so the owner re-runs the same request instead of
// sending a new one. Ambiguous does not mean retried: a 5xx or 429 that names a reason, and a reasonless
// 401 or 403, end the command at once.
func postEvalExtend(ctx context.Context, env Env, gf *globalFlags, id string, seconds int, key string) ([]byte, error) {
	path := evalPath + "/" + id + "/extend"
	req := evalExtendRequest{Seconds: seconds, IdempotencyKey: key}
	unknown := false
	for attempt := 0; ; attempt++ {
		body, err := evalRequest(ctx, env, gf, http.MethodPost, path, req, false)
		if err == nil {
			return body, nil
		}
		var ee *uzicli.ExitError
		if !errors.As(err, &ee) {
			return nil, evalExtendFailure(err, unknown, key)
		}
		transport := ee.Code == uzicli.ExitUnreachable
		contended := ee.Code == uzicli.ExitConflict && ee.Reason == evalExtendContendedReason
		authAmbiguous := ee.Code == uzicli.ExitAuth && ee.Reason == ""
		unknown = unknown || transport || contended || authAmbiguous
		if ((transport && ee.Reason == "") || contended) && attempt < evalExtendRetries && ctx.Err() == nil {
			evalExtendSleep(ctx, freshResumeBackoff(ee, attempt))
			continue
		}
		return nil, evalExtendFailure(err, unknown, key)
	}
}

// evalExtendFailure is the final failure of an extension: err itself when every attempt was decided, else
// the key to re-run with followed by err. The recovery text comes first because Main cuts the failure line
// at 200 characters, and a server message long enough to be cut must not take the key with it. The exit
// code, reason and retry hint of an ExitError carry over.
func evalExtendFailure(err error, unknown bool, key string) error {
	if !unknown {
		return err
	}
	hint := "the extension may have been recorded; re-run with --idempotency-key " + evalExtendKeyArg(key)
	var ee *uzicli.ExitError
	if !errors.As(err, &ee) {
		return fmt.Errorf("%s (%w)", hint, err)
	}
	return &uzicli.ExitError{Code: ee.Code, Err: fmt.Errorf("%s (%v)", hint, ee.Err), RetryAfter: ee.RetryAfter, Reason: ee.Reason}
}

// evalExtendKeyArg quotes a key for a shell with the repo's one quoting rule (shellquote.Quote), so the
// command the failure suggests can be pasted as it is. A hand-rolled set would miss a case: a word starting
// with '=' is a command path to zsh, and a re-run with a different key would extend a second time.
func evalExtendKeyArg(key string) string {
	return shellquote.Quote(key)
}
