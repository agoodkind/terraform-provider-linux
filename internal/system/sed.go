package system

import (
	"context"
	"fmt"
	"strings"

	"github.com/agoodkind/terraform-provider-linux/internal/transport"
)

type sedOutcome string

const (
	sedOutcomeUnchanged sedOutcome = "unchanged"
	sedOutcomeChanged   sedOutcome = "changed"
)

// SedResult tells what applying sed expressions to a file did.
type SedResult struct {
	// Changed is true when the file content changed.
	Changed bool
	// Idempotent is false when applying the expressions again would change
	// the file again, e.g. s/a/aa/.
	Idempotent bool
}

// sedPrologue runs sed on $p into $tmp and leaves the script if that
// changes nothing.
func sedPrologue(filePath string, expressions []string, extended bool) []string {
	sed := sedCommand(expressions, extended) + ` -- "$p" > "$tmp"`

	return []string{
		shellSetE,
		"p=" + q(filePath),
		fmt.Sprintf(`[ -f "$p" ] || exit %d`, exitNotFound),
		`tmp=$(mktemp)`,
		`trap 'rm -f -- "$tmp"' EXIT`,
		sed,
		`if [ "$(sha256sum < "$tmp")" = "$(sha256sum < "$p")" ]; ` +
			`then echo unchanged; exit 0; fi`,
	}
}

func sedCommand(expressions []string, extended bool) string {
	args := []string{"sed"}
	if extended {
		args = append(args, "-E")
	}

	for _, expr := range expressions {
		args = append(args, "-e", expr)
	}

	return transport.Join(args...)
}

// SedPending reports whether applying expressions would modify filePath.
//
// The file is not modified; a temporary copy is compared by SHA-256 digest.
//
// Example return value when a substitution changes the file:
//
//	true, nil
func (c *Client) SedPending(
	ctx context.Context,
	filePath string,
	expressions []string,
	extended bool,
) (bool, error) {
	lines := append(sedPrologue(filePath, expressions, extended), "echo changed")
	out, err := c.exec(ctx, script(lines...), nil)
	if err != nil {
		return false, wrap(err, "sed", filePath)
	}

	return sedOutcome(strings.TrimSpace(string(out))) == sedOutcomeChanged, nil
}

// Sed applies expressions to filePath in place and reports the outcome.
//
// The file keeps its inode so ownership, permissions, and hard links remain
// intact, and a second pass checks whether the edit is idempotent.
//
// Example SedResult for an idempotent change:
//
//	SedResult{Changed: true, Idempotent: true}
func (c *Client) Sed(
	ctx context.Context,
	filePath string,
	expressions []string,
	extended bool,
) (SedResult, error) {
	defer c.lock("file:" + filePath)()
	lines := append(
		sedPrologue(filePath, expressions, extended),
		`cat -- "$tmp" > "$p"`,
		sedCommand(expressions, extended)+` -- "$p" > "$tmp"`,
		`if [ "$(sha256sum < "$tmp")" = "$(sha256sum < "$p")" ]; `+
			`then echo changed; else echo changed-again; fi`,
	)
	out, err := c.exec(ctx, script(lines...), nil)
	if err != nil {
		return SedResult{}, wrap(err, "sed", filePath)
	}

	switch sedOutcome(strings.TrimSpace(string(out))) {
	case sedOutcomeUnchanged:
		return SedResult{Idempotent: true}, nil
	case sedOutcomeChanged:
		return SedResult{Changed: true, Idempotent: true}, nil
	default:
		return SedResult{Changed: true}, nil
	}
}

// SedPreview returns the output of applying expressions to filePath.
//
// The target file on disk is never modified by SedPreview.
//
// Example output bytes for s/foo/bar/ on "foo\n":
//
//	"bar\n"
func (c *Client) SedPreview(
	ctx context.Context,
	filePath string,
	expressions []string,
	extended bool,
) ([]byte, error) {
	out, err := c.exec(
		ctx,
		script(
			"p="+q(filePath),
			fmt.Sprintf(`[ -f "$p" ] || exit %d`, exitNotFound),
			"exec "+sedCommand(expressions, extended)+` -- "$p"`,
		),
		nil,
	)

	return out, wrap(err, "sed", filePath)
}
