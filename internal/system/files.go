package system

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strconv"
	"strings"
)

const (
	defaultFileMode = "0644"
	minModeDigits   = 3
	maxModeDigits   = 4
	octalBase       = 8
	decimalBase     = 10
	bitSize32       = 32
	bitSize64       = 64
	statFieldCount  = 7
	sha256HexLen    = 64
	baseScriptLines = 3
)

var (
	errPathNotAbsolute = errors.New("must be an absolute path")
	errPathNotClean    = errors.New("must be in canonical form")
	errPathIsRoot      = errors.New("must not be the root directory")
	errInvalidMode     = errors.New("invalid mode")
	errUnexpectedStat  = errors.New("unexpected stat output")
	errUnexpectedMode  = errors.New("unexpected stat mode")
	errUnexpectedSize  = errors.New("unexpected stat size")
	errUnexpectedHash  = errors.New("unexpected sha256sum output")
)

type statFileKind string

const (
	statKindRegular      statFileKind = "regular file"
	statKindRegularEmpty statFileKind = "regular empty file"
	statKindDirectory    statFileKind = "directory"
	statKindSymlink      statFileKind = "symbolic link"
)

// FileType is the kind of a file.
type FileType string

// Supported FileType values returned by Stat and StatFollow.
const (
	TypeFile      FileType = "file"
	TypeDirectory FileType = "directory"
	TypeSymlink   FileType = "symlink"
	TypeOther     FileType = "other"
)

// FileInfo describes a file. Symbolic links are not followed.
type FileInfo struct {
	Type FileType
	// Mode holds the permission bits as four octal digits, e.g. "0644".
	Mode string
	// Owner and Group are names, or IDs when the host has no name for them.
	Owner string
	Group string
	UID   string
	GID   string
	Size  int64
}

// Attributes are the ownership and permissions of a file. Empty fields are
// left as they are.
type Attributes struct {
	Mode  string
	Owner string
	Group string
}

// commands returns the commands applying the attributes to target, a
// quoted shell word.
func (a Attributes) commands(target string) []string {
	var lines []string
	// chown may clear setuid and setgid bits, so it runs before chmod.
	switch {
	case a.Owner != "" && a.Group != "":
		lines = append(lines, "chown -- "+q(a.Owner+":"+a.Group)+" "+target)
	case a.Owner != "":
		lines = append(lines, "chown -- "+q(a.Owner)+" "+target)
	case a.Group != "":
		lines = append(lines, "chgrp -- "+q(a.Group)+" "+target)
	}

	if a.Mode != "" {
		lines = append(lines, "chmod -- "+q(a.Mode)+" "+target)
	}

	return lines
}

// CheckPath validates that filePath is absolute, canonical, and not "/".
//
// Relative paths, uncleaned segments, and the root directory return a
// descriptive error.
//
// Example valid input:
//
//	"/etc/app/config.yaml"
func CheckPath(filePath string) error {
	switch {
	case !path.IsAbs(filePath):
		return errPathNotAbsolute
	case path.Clean(filePath) != filePath:
		slog.Warn("non-canonical path", "path", filePath, "clean", path.Clean(filePath))

		return fmt.Errorf("%w (%s)", errPathNotClean, path.Clean(filePath))
	case filePath == "/":
		return errPathIsRoot
	}

	return nil
}

// ParseMode parses permission bits written as 3 or 4 octal digits.
//
// Strings shorter than 3 or longer than 4 characters, or containing
// non-octal digits, return an error.
//
// Example input and output:
//
//	"0755" -> 493, nil
func ParseMode(raw string) (uint32, error) {
	if len(raw) < minModeDigits || len(raw) > maxModeDigits {
		slog.Warn("invalid file mode length", "mode", raw)

		return 0, fmt.Errorf("%w %q: expected 3 or 4 octal digits", errInvalidMode, raw)
	}

	mode, err := strconv.ParseUint(raw, octalBase, bitSize32)
	if err != nil {
		slog.Warn("invalid file mode digits", "mode", raw, "err", err)

		return 0, fmt.Errorf("%w %q: expected 3 or 4 octal digits", errInvalidMode, raw)
	}

	return uint32(mode), nil
}

// FormatMode formats permission bits as a four-digit octal string.
//
// Leading zeros are preserved so values match POSIX chmod notation.
//
// Example input and output:
//
//	0o644 -> "0644"
func FormatMode(mode uint32) string {
	return fmt.Sprintf("%04o", mode)
}

// Stat describes the entry at filePath without following symbolic links.
//
// Missing entries return an error satisfying IsNotExist.
//
// Example FileInfo for a regular file:
//
//	FileInfo{Type: TypeFile, Mode: "0644", Owner: "root", Group: "root"}
func (c *Client) Stat(ctx context.Context, filePath string) (*FileInfo, error) {
	return c.stat(ctx, filePath, false)
}

// StatFollow describes the entry at filePath after following symlinks.
//
// Missing targets or broken symbolic links return an error satisfying
// IsNotExist.
//
// Example FileInfo for a directory target:
//
//	FileInfo{Type: TypeDirectory, Mode: "0755", Owner: "root", Group: "root"}
func (c *Client) StatFollow(ctx context.Context, filePath string) (*FileInfo, error) {
	return c.stat(ctx, filePath, true)
}

func (c *Client) stat(ctx context.Context, filePath string, follow bool) (*FileInfo, error) {
	exists, stat := `[ -e "$p" ] || [ -L "$p" ]`, "stat"
	if follow {
		exists, stat = `[ -e "$p" ]`, "stat -L"
	}

	out, err := c.exec(
		ctx,
		script(
			"p="+q(filePath),
			fmt.Sprintf(`%s || exit %d`, exists, exitNotFound),
			`exec `+stat+` -c '%F|%a|%U|%u|%G|%g|%s' -- "$p"`,
		),
		nil,
	)
	if err != nil {
		return nil, wrap(err, "stat", filePath)
	}

	info, err := parseStat(string(out))

	return info, wrap(err, "stat", filePath)
}

func parseStat(out string) (*FileInfo, error) {
	fields := strings.Split(strings.TrimSpace(out), "|")
	if len(fields) != statFieldCount {
		slog.Warn("unexpected stat field count", "output", out)

		return nil, fmt.Errorf("%w %q", errUnexpectedStat, out)
	}

	mode, err := strconv.ParseUint(fields[1], octalBase, bitSize32)
	if err != nil {
		slog.Warn("unexpected stat mode", "mode", fields[1], "err", err)

		return nil, fmt.Errorf("%w %q", errUnexpectedMode, fields[1])
	}

	size, err := strconv.ParseInt(fields[6], decimalBase, bitSize64)
	if err != nil {
		slog.Warn("unexpected stat size", "size", fields[6], "err", err)

		return nil, fmt.Errorf("%w %q", errUnexpectedSize, fields[6])
	}

	info := &FileInfo{
		Mode:  FormatMode(uint32(mode)),
		Owner: fields[2],
		UID:   fields[3],
		Group: fields[4],
		GID:   fields[5],
		Size:  size,
	}
	if info.Owner == "UNKNOWN" {
		info.Owner = info.UID
	}

	if info.Group == "UNKNOWN" {
		info.Group = info.GID
	}

	switch statFileKind(fields[0]) {
	case statKindRegular, statKindRegularEmpty:
		info.Type = TypeFile
	case statKindDirectory:
		info.Type = TypeDirectory
	case statKindSymlink:
		info.Type = TypeSymlink
	default:
		info.Type = TypeOther
	}

	return info, nil
}

// ReadFile returns the raw contents of filePath on the target host.
//
// Missing files return an error satisfying IsNotExist.
//
// Example output for "/etc/hostname":
//
//	"web-01\n"
func (c *Client) ReadFile(ctx context.Context, filePath string) ([]byte, error) {
	out, err := c.exec(
		ctx,
		script(
			"p="+q(filePath),
			fmt.Sprintf(`[ -e "$p" ] || exit %d`, exitNotFound),
			`exec cat -- "$p"`,
		),
		nil,
	)

	return out, wrap(err, "read", filePath)
}

// FileSHA256 returns the lowercase hex SHA-256 digest of filePath.
//
// Missing files return an error satisfying IsNotExist.
//
// Example return value:
//
//	"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", nil
func (c *Client) FileSHA256(ctx context.Context, filePath string) (string, error) {
	out, err := c.exec(
		ctx,
		script(
			"p="+q(filePath),
			fmt.Sprintf(`[ -e "$p" ] || exit %d`, exitNotFound),
			`sha256sum < "$p"`,
		),
		nil,
	)
	if err != nil {
		return "", wrap(err, "hash", filePath)
	}

	sum, _, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	if len(sum) != sha256HexLen {
		slog.WarnContext(ctx, "unexpected sha256sum output", "path", filePath)

		return "", fmt.Errorf("hash %s: %w %q", filePath, errUnexpectedHash, out)
	}

	return sum, nil
}

// WriteFile atomically replaces filePath with content and applies attrs.
//
// Content is staged in a temporary file beside filePath and renamed into
// place. Empty Mode defaults to 0644.
//
// Example Attributes:
//
//	Attributes{Mode: "0640", Owner: "root", Group: "app"}
func (c *Client) WriteFile(
	ctx context.Context,
	filePath string,
	content io.Reader,
	attrs Attributes,
	createParents bool,
) error {
	if attrs.Mode == "" {
		attrs.Mode = defaultFileMode
	}

	lines := []string{
		shellSetE,
		"p=" + q(filePath),
		"d=" + q(path.Dir(filePath)),
		`if [ -d "$p" ]; then echo "$p is a directory" >&2; exit 1; fi`,
	}
	if createParents {
		lines = append(lines, `mkdir -p -- "$d"`)
	}

	lines = append(
		lines,
		// The temporary file lives next to filePath, so that mv is a rename.
		`tmp=$(mktemp "$d/.terraform-provider-linux.XXXXXX")`,
		`trap 'rm -f -- "$tmp"' EXIT`,
		`cat > "$tmp"`,
	)
	lines = append(lines, attrs.commands(`"$tmp"`)...)
	lines = append(lines, `mv -f -- "$tmp" "$p"`, "trap - EXIT")
	_, err := c.exec(ctx, script(lines...), content)

	return wrap(err, "write", filePath)
}

// SetAttributes updates ownership and permission bits on filePath.
//
// Ownership changes run before chmod so setuid and setgid bits are kept.
//
// Example Attributes:
//
//	Attributes{Mode: "0644", Owner: "root", Group: "root"}
func (c *Client) SetAttributes(ctx context.Context, filePath string, attrs Attributes) error {
	attrCmds := attrs.commands(`"$p"`)
	lines := make([]string, 0, baseScriptLines+len(attrCmds))
	lines = append(
		lines,
		shellSetE,
		"p="+q(filePath),
		fmt.Sprintf(`[ -e "$p" ] || exit %d`, exitNotFound),
	)
	lines = append(lines, attrCmds...)
	_, err := c.exec(ctx, script(lines...), nil)

	return wrap(err, "chmod/chown", filePath)
}

// Mkdir ensures directory filePath exists and applies attrs.
//
// When createParents is true, missing parent directories are created.
//
// Example path and Attributes:
//
//	"/etc/app", Attributes{Mode: "0755"}
func (c *Client) Mkdir(
	ctx context.Context,
	filePath string,
	attrs Attributes,
	createParents bool,
) error {
	mkdir := `mkdir -- "$p"`
	if createParents {
		mkdir = `mkdir -p -- "$p"`
	}

	attrCmds := attrs.commands(`"$p"`)
	lines := make([]string, 0, baseScriptLines+len(attrCmds))
	lines = append(lines, shellSetE, "p="+q(filePath), `[ -d "$p" ] || `+mkdir)
	lines = append(lines, attrCmds...)
	_, err := c.exec(ctx, script(lines...), nil)

	return wrap(err, "mkdir", filePath)
}

// Remove deletes filePath if it exists after validating the path.
//
// Missing files succeed without error; root and non-canonical paths fail.
//
// Example path:
//
//	"/tmp/stale.conf"
func (c *Client) Remove(ctx context.Context, filePath string) error {
	if err := CheckPath(filePath); err != nil {
		return wrap(err, "remove", filePath)
	}

	_, err := c.exec(ctx, "exec rm -f -- "+q(filePath), nil)

	return wrap(err, "remove", filePath)
}

// RemoveDir deletes directory filePath if it exists.
//
// Unless recursive is true, filePath must be empty.
//
// Example path:
//
//	"/tmp/app-cache"
func (c *Client) RemoveDir(ctx context.Context, filePath string, recursive bool) error {
	if err := CheckPath(filePath); err != nil {
		return wrap(err, "remove", filePath)
	}

	rm := `exec rmdir -- "$p"`
	if recursive {
		rm = `exec rm -rf -- "$p"`
	}

	_, err := c.exec(ctx, script("p="+q(filePath), `[ -e "$p" ] || exit 0`, rm), nil)

	return wrap(err, "remove", filePath)
}

// EditFile transforms filePath with edit while serializing concurrent edits.
//
// Existing permissions and ownership are preserved. When filePath is
// absent, it is created with create or fails when create is nil.
//
// Example return value when content changed:
//
//	true, nil
func (c *Client) EditFile(
	ctx context.Context,
	filePath string,
	create *Attributes,
	edit func(content []byte) ([]byte, error),
) (bool, error) {
	defer c.lock("file:" + filePath)()

	content, err := c.ReadFile(ctx, filePath)
	var attrs Attributes
	created := false
	switch {
	case IsNotExist(err) && create != nil:
		attrs, created = *create, true
	case err != nil:
		return false, err
	default:
		info, err := c.Stat(ctx, filePath)
		if err != nil {
			return false, err
		}

		attrs = Attributes{Mode: info.Mode, Owner: info.UID, Group: info.GID}
	}

	edited, err := edit(content)
	if err != nil {
		return false, wrap(err, "edit", filePath)
	}

	if !created && bytes.Equal(edited, content) {
		return false, nil
	}

	return true, c.WriteFile(ctx, filePath, bytes.NewReader(edited), attrs, create != nil)
}

// Readlink returns the link target stored in the symbolic link filePath.
//
// Non-symlink or missing paths return an error satisfying IsNotExist.
//
// Example return value:
//
//	"/usr/bin/python3", nil
func (c *Client) Readlink(ctx context.Context, filePath string) (string, error) {
	out, err := c.exec(
		ctx,
		script(
			"p="+q(filePath),
			fmt.Sprintf(`[ -L "$p" ] || exit %d`, exitNotFound),
			`exec readlink -- "$p"`,
		),
		nil,
	)
	if err != nil {
		return "", wrap(err, "readlink", filePath)
	}

	return strings.TrimSuffix(string(out), "\n"), nil
}

// Symlink creates or replaces symbolic link filePath pointing to target.
//
// Existing files or symlinks are replaced; existing directories cause an
// error.
//
// Example arguments:
//
//	"/opt/app/v2", "/opt/app/current", true
func (c *Client) Symlink(ctx context.Context, target, filePath string, createParents bool) error {
	lines := []string{
		shellSetE,
		"p=" + q(filePath),
		`if [ -d "$p" ] && [ ! -L "$p" ]; then echo "$p is a directory" >&2; exit 1; fi`,
	}
	if createParents {
		lines = append(lines, "mkdir -p -- "+q(path.Dir(filePath)))
	}

	lines = append(lines, "ln -sfn -- "+q(target)+` "$p"`)
	_, err := c.exec(ctx, script(lines...), nil)

	return wrap(err, "symlink", filePath)
}
