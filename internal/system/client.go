// Package system implements operations on a Linux host (files, directories,
// systemd units...) as shell scripts run through a transport.Runner.
package system

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"sync"

	"github.com/agoodkind/terraform-provider-linux/internal/transport"
)

// exitNotFound is the exit status scripts use to report a missing file.
const (
	exitNotFound = 44
	shellSetE    = "set -e"
	valueNone    = "none"
)

// preamble makes command output independent of the host locale.
const preamble = "LC_ALL=C; export LC_ALL\n"

// Client performs operations on a Linux host.
type Client struct {
	runner transport.Runner

	// locks holds a *sync.Mutex per key, see lock.
	locks sync.Map

	packageManagerMu sync.Mutex
	packageManager   string
}

// New returns a Client running its scripts through runner.
//
// All host operations serialize per-resource mutations and share the
// detected package manager across calls on the returned Client.
//
// Example String output for a local runner:
//
//	"local"
func New(runner transport.Runner) *Client {
	return &Client{runner: runner}
}

// String returns the target description of the underlying runner.
//
// The value matches the wrapped transport.Runner String output.
//
// Example return value:
//
//	"local"
func (c *Client) String() string {
	return c.runner.String()
}

// Run executes a user-provided shell script on the target host.
//
// Stdout, stderr, and exit code are captured in the returned Result, and
// non-zero exit statuses return a wrapped *transport.ExitError.
//
// Example Result for "printf ok":
//
//	Result{ExitCode: 0}
func (c *Client) Run(
	ctx context.Context,
	script string,
	stdin io.Reader,
) (*transport.Result, error) {
	slog.DebugContext(ctx, "running script", "target", c.runner.String(), "bytes", len(script))
	res, err := c.runner.Run(ctx, script, stdin)
	if err != nil {
		slog.WarnContext(ctx, "script failed", "target", c.runner.String(), "err", err)

		return res, fmt.Errorf("running script on %s: %w", c.runner.String(), err)
	}

	slog.DebugContext(ctx, "script succeeded", "target", c.runner.String())

	return res, nil
}

// exec runs one of the provider's own scripts and returns its stdout.
func (c *Client) exec(ctx context.Context, script string, stdin io.Reader) ([]byte, error) {
	res, err := c.Run(ctx, preamble+script, stdin)
	if err != nil {
		if code, ok := transport.ExitCode(err); ok && code == exitNotFound {
			return nil, fs.ErrNotExist
		}

		return nil, err
	}

	return res.Stdout, nil
}

// lock serializes the operations on key, such as the edits of a file, and
// returns the function releasing it. Terraform applies resources in
// parallel, and two resources editing the same file must not interleave.
func (c *Client) lock(key string) func() {
	value, _ := c.locks.LoadOrStore(key, &sync.Mutex{})
	mu, _ := value.(*sync.Mutex)
	mu.Lock()

	return mu.Unlock
}

// IsNotExist reports whether err indicates a missing file or unit.
//
// Scripts exit with status 44 to signal absence, which Client translates to
// [fs.ErrNotExist].
//
// Example return value for [fs.ErrNotExist]:
//
//	true
func IsNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

// script joins lines into a shell script. Values interpolated in the lines
// must be quoted with q.
func script(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

func q(s string) string {
	return transport.Quote(s)
}

func wrap(err error, action, target string) error {
	if err == nil {
		return nil
	}

	slog.Warn("system operation failed", "op", action, "target", target, "err", err)

	return fmt.Errorf("%s %s: %w", action, target, err)
}
