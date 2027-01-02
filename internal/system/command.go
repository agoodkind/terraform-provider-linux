package system

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/agoodkind/terraform-provider-linux/internal/transport"
)

var errInvalidEnvName = errors.New("invalid environment variable name")

// Command is a user-provided shell script.
type Command struct {
	Script string
	// Env holds variables exported to the script.
	Env map[string]string
	// Dir is the directory the script runs in, when set.
	Dir string
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidEnvName reports whether name is a valid POSIX shell variable name.
//
// Names must start with an ASCII letter or underscore and contain only
// ASCII letters, digits, and underscores.
//
// Example result for "APP_ENV":
//
//	true
func ValidEnvName(name string) bool {
	return envName.MatchString(name)
}

// commandWrapper runs the script it reads on stdin, so that neither the
// script nor its environment, which may hold secrets, shows up on a command
// line other users of the host can read. The script gets an empty stdin.
const commandWrapper = `__terraform_script=$(cat) || exit 125
exec </dev/null
eval "unset __terraform_script
$__terraform_script"`

// RunCommand executes cmd with /bin/sh using its environment and directory.
//
// A non-zero exit status returns a wrapped *transport.ExitError alongside
// the captured Result.
//
// Example input Command:
//
//	Command{Script: "pwd", Dir: "/tmp"}
func (c *Client) RunCommand(ctx context.Context, cmd Command) (*transport.Result, error) {
	var buf strings.Builder

	for _, name := range slices.Sorted(maps.Keys(cmd.Env)) {
		if !ValidEnvName(name) {
			slog.WarnContext(ctx, "invalid environment variable name", "name", name)

			return nil, fmt.Errorf("%w %q", errInvalidEnvName, name)
		}

		fmt.Fprintf(&buf, "%s=%s; export %s\n", name, q(cmd.Env[name]), name)
	}

	if cmd.Dir != "" {
		fmt.Fprintf(&buf, "cd -- %s || exit\n", q(cmd.Dir))
	}

	buf.WriteString(cmd.Script)

	return c.Run(ctx, commandWrapper, strings.NewReader(buf.String()))
}
