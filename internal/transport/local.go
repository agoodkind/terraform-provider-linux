package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"time"
)

// waitDelay bounds how long a finished or cancelled command may keep its
// output pipes open, e.g. because it left a background process behind.
const waitDelay = 10 * time.Second

// Local runs scripts on the machine running Terraform.
type Local struct{}

// NewLocal returns a Runner that executes shell scripts on the local
// machine.
//
// Scripts run through /bin/sh with a bounded wait delay for background
// processes that keep stdout or stderr pipes open after exit.
//
// Example description returned by String:
//
//	"local"
func NewLocal() *Local {
	return &Local{}
}

// Run executes script through /bin/sh on the local machine with optional
// stdin.
//
// A non-zero exit code returns an *ExitError wrapping the captured stdout,
// stderr, and exit status.
//
// Example Result for "printf ok":
//
//	Result{ExitCode: 0}
func (*Local) Run(ctx context.Context, script string, stdin io.Reader) (*Result, error) {
	slog.DebugContext(ctx, "running local shell script", "bytes", len(script))

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Stdin = stdin
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = waitDelay

	err := cmd.Run()
	res := &Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err != nil && ctx.Err() != nil {
		slog.WarnContext(ctx, "local command canceled", "err", ctx.Err())

		return res, fmt.Errorf("local command canceled: %w", ctx.Err())
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		res.ExitCode = exitErr.ExitCode()

		return res, &ExitError{Result: res}
	}

	if err != nil {
		slog.WarnContext(ctx, "local command failed", "err", err)

		return res, fmt.Errorf("running local command: %w", err)
	}

	return res, nil
}

// Close releases resources held by the local runner.
//
// Local holds no persistent connections, so Close always returns nil.
//
// Example return value:
//
//	nil
func (*Local) Close() error { return nil }

// String returns the target label for the local runner.
//
// The label identifies local execution in error messages and logs.
//
// Example return value:
//
//	"local"
func (*Local) String() string { return "local" }
