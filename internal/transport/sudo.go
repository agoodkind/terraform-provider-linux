package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

var errSudoLineBreak = errors.New("sudo password must not contain line breaks")

// Sudo wraps a Runner so that every script runs as root through sudo.
type Sudo struct {
	inner    Runner
	password string
}

// NewSudo wraps inner with sudo for elevated command execution.
//
// When password is empty, sudo runs non-interactively using NOPASSWD or
// cached credentials. Passwords containing line breaks are rejected.
//
// Example description returned by String:
//
//	"local (sudo)"
func NewSudo(inner Runner, password string) (*Sudo, error) {
	if strings.ContainsAny(password, "\r\n") {
		return nil, errSudoLineBreak
	}

	return &Sudo{inner: inner, password: password}, nil
}

// Run executes script through sudo using the wrapped runner.
//
// When a password is set, Run prepends it to stdin so the password never
// appears on the command line.
//
// Example Result for "id -u":
//
//	Result{ExitCode: 0}
func (s *Sudo) Run(ctx context.Context, script string, stdin io.Reader) (*Result, error) {
	if s.password == "" {
		res, err := s.inner.Run(ctx, "exec sudo -n -- /bin/sh -c "+Quote(script), stdin)
		if err != nil {
			slog.WarnContext(ctx, "sudo command failed", "target", s.String(), "err", err)

			return res, fmt.Errorf("running sudo command: %w", err)
		}

		return res, nil
	}

	if stdin == nil {
		stdin = strings.NewReader("")
	}

	// The password travels on stdin, never on a command line, where any
	// user of the host could read it.
	stdin = io.MultiReader(strings.NewReader(s.password+"\n"), stdin)

	res, err := s.inner.Run(ctx, fmt.Sprintf(sudoElevationScript, Quote(script)), stdin)
	if err != nil {
		slog.WarnContext(ctx, "sudo command failed", "target", s.String(), "err", err)

		return res, fmt.Errorf("running sudo command: %w", err)
	}

	return res, nil
}

// Close releases resources held by the wrapped runner.
//
// Any error returned by the inner runner is wrapped and logged.
//
// Example return value on success:
//
//	nil
func (s *Sudo) Close() error {
	if err := s.inner.Close(); err != nil {
		slog.Warn("closing sudo runner failed", "target", s.String(), "err", err)

		return fmt.Errorf("closing sudo runner: %w", err)
	}

	return nil
}

// String returns the target label with a sudo suffix.
//
// The inner runner's label is preserved before " (sudo)".
//
// Example return value:
//
//	"local (sudo)"
func (s *Sudo) String() string { return s.inner.String() + " (sudo)" }

// sudoElevationScript reads the first stdin line, then runs the script through
// sudo with the rest of stdin. The line is only sent to sudo when sudo requires
// authentication, otherwise it would end up on the script's stdin.
const sudoElevationScript = `IFS= read -r __sudo_input || exit 125
if sudo -n true 2>/dev/null; then
	unset __sudo_input
	exec sudo -n -- /bin/sh -c %[1]s
fi
{ printf '%%s\n' "$__sudo_input"; unset __sudo_input; exec cat; } | sudo -S -k -p '' -- /bin/sh -c %[1]s`
