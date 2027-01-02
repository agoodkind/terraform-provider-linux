package system

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/agoodkind/terraform-provider-linux/internal/transport"
)

const (
	maxAccountNameLen = 32
	userLookupLines   = 3
	passwdFieldCount  = 7
	groupFieldCount   = 4
)

var (
	accountName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]*\$?$`)

	errInvalidUserName     = errors.New("invalid user name")
	errInvalidGroupName    = errors.New("invalid group name")
	errUnexpectedUserOut   = errors.New("unexpected output")
	errUnexpectedPasswdRow = errors.New("unexpected passwd entry")
	errInvalidPasswordHash = errors.New("invalid hash")
	errUnexpectedGroupRow  = errors.New("unexpected group entry")
)

// ValidAccountName reports whether name is a valid Linux user or group
// name.
//
// Names must be at most 32 bytes, begin with a letter or underscore, and
// contain only POSIX account characters.
//
// Example result for "deploy":
//
//	true
func ValidAccountName(name string) bool {
	return len(name) <= maxAccountNameLen && accountName.MatchString(name)
}

// User describes a user account.
type User struct {
	Name    string
	UID     string
	GID     string
	Comment string
	Home    string
	Shell   string
	// Group is the primary group.
	Group string
	// Groups are the supplementary groups.
	Groups []string
}

// User returns account details for name, or an error satisfying IsNotExist.
//
// Primary and supplementary groups are queried via getent and id.
//
// Example User value:
//
//	User{Name: "deploy", UID: "1000", GID: "1000", Group: "deploy"}
func (c *Client) User(ctx context.Context, name string) (*User, error) {
	if !ValidAccountName(name) {
		slog.WarnContext(ctx, "invalid user name", "name", name)

		return nil, fmt.Errorf("%w %q", errInvalidUserName, name)
	}

	out, err := c.exec(
		ctx,
		script(
			"n="+q(name),
			`line=$(getent passwd "$n") || exit 44`,
			`printf '%s\n' "$line"`,
			`id -gn "$n"`,
			`id -Gn "$n"`,
		),
		nil,
	)
	if err != nil {
		return nil, wrap(err, "look up user", name)
	}

	user, err := parseUser(string(out))

	return user, wrap(err, "look up user", name)
}

func parseUser(out string) (*User, error) {
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != userLookupLines {
		slog.Warn("unexpected user lookup line count", "lines", len(lines))

		return nil, fmt.Errorf("%w %q", errUnexpectedUserOut, out)
	}

	fields := strings.Split(lines[0], ":")
	if len(fields) != passwdFieldCount {
		slog.Warn("unexpected passwd field count", "fields", len(fields))

		return nil, fmt.Errorf("%w %q", errUnexpectedPasswdRow, lines[0])
	}

	user := &User{
		Name:    fields[0],
		UID:     fields[2],
		GID:     fields[3],
		Comment: fields[4],
		Home:    fields[5],
		Shell:   fields[6],
		Group:   strings.TrimSpace(lines[1]),
		Groups:  []string{},
	}
	for group := range strings.FieldsSeq(lines[2]) {
		if group != user.Group && !slices.Contains(user.Groups, group) {
			user.Groups = append(user.Groups, group)
		}
	}

	slices.Sort(user.Groups)

	return user, nil
}

// UserOptions are the settings of a user account. Empty fields are left as
// they are, or to the system defaults on creation.
type UserOptions struct {
	UID     string
	Group   string
	Comment string
	Home    string
	Shell   string
	// Groups replaces the supplementary groups when SetGroups is true.
	Groups    []string
	SetGroups bool
}

func (o UserOptions) args() []string {
	var args []string

	for _, opt := range []struct{ flag, value string }{
		{"-u", o.UID},
		{"-g", o.Group},
		{"-c", o.Comment},
		{"-d", o.Home},
		{"-s", o.Shell},
	} {
		if opt.value != "" {
			args = append(args, opt.flag, opt.value)
		}
	}

	if o.SetGroups {
		args = append(args, "-G", strings.Join(o.Groups, ","))
	}

	return args
}

// CreateUser creates a Linux user account with useradd.
//
// Optional UID, group, comment, home, shell, and supplementary groups are
// passed from opts.
//
// Example UserOptions:
//
//	UserOptions{Shell: "/bin/bash", Groups: []string{"sudo"}}
func (c *Client) CreateUser(
	ctx context.Context,
	name string,
	opts UserOptions,
	system bool,
	createHome bool,
) error {
	// A new user has no supplementary groups unless some are given.
	opts.SetGroups = len(opts.Groups) > 0
	args := append([]string{"useradd"}, opts.args()...)
	if system {
		args = append(args, "-r")
	}

	if createHome {
		args = append(args, "-m")
	} else {
		args = append(args, "-M")
	}

	_, err := c.exec(ctx, "exec "+transport.Join(append(args, name)...), nil)

	return wrap(err, "create user", name)
}

// ModifyUser updates an existing Linux user account with usermod.
//
// When opts specifies no changes, ModifyUser returns nil without running
// usermod.
//
// Example UserOptions:
//
//	UserOptions{Shell: "/bin/zsh"}
func (c *Client) ModifyUser(ctx context.Context, name string, opts UserOptions) error {
	args := opts.args()
	if len(args) == 0 {
		return nil
	}

	_, err := c.exec(
		ctx,
		"exec "+transport.Join(append(append([]string{"usermod"}, args...), name)...),
		nil,
	)

	return wrap(err, "modify user", name)
}

// SetPasswordHash sets user name's crypt(3) password hash via chpasswd.
//
// The hash is delivered on standard input rather than the command line.
//
// Example arguments:
//
//	"deploy", "$6$rounds=5000$salt$hash"
func (c *Client) SetPasswordHash(ctx context.Context, name, hash string) error {
	if strings.ContainsAny(hash, ":\n") {
		slog.WarnContext(ctx, "invalid password hash format", "user", name)

		return fmt.Errorf("set password of %s: %w", name, errInvalidPasswordHash)
	}

	_, err := c.exec(ctx, "exec chpasswd -e", strings.NewReader(name+":"+hash+"\n"))

	return wrap(err, "set password of", name)
}

// DeleteUser removes Linux user name with userdel.
//
// When removeHome is true, userdel also deletes the user's home directory.
//
// Example arguments:
//
//	"deploy", true
func (c *Client) DeleteUser(ctx context.Context, name string, removeHome bool) error {
	args := []string{"userdel"}
	if removeHome {
		args = append(args, "-r")
	}

	_, err := c.exec(ctx, "exec "+transport.Join(append(args, name)...), nil)

	return wrap(err, "delete user", name)
}

// Group describes a group.
type Group struct {
	Name    string
	GID     string
	Members []string
}

// Group returns group details for name, or an error satisfying IsNotExist.
//
// Membership is parsed from the host's getent group entry.
//
// Example Group value:
//
//	Group{Name: "deploy", GID: "1000", Members: []string{"alice"}}
func (c *Client) Group(ctx context.Context, name string) (*Group, error) {
	if !ValidAccountName(name) {
		slog.WarnContext(ctx, "invalid group name", "name", name)

		return nil, fmt.Errorf("%w %q", errInvalidGroupName, name)
	}

	out, err := c.exec(ctx, script("n="+q(name), `getent group "$n" || exit 44`), nil)
	if err != nil {
		return nil, wrap(err, "look up group", name)
	}

	group, err := parseGroup(string(out))

	return group, wrap(err, "look up group", name)
}

func parseGroup(out string) (*Group, error) {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	fields := strings.Split(line, ":")
	if len(fields) != groupFieldCount {
		slog.Warn("unexpected group field count", "fields", len(fields))

		return nil, fmt.Errorf("%w %q", errUnexpectedGroupRow, line)
	}

	group := &Group{Name: fields[0], GID: fields[2], Members: []string{}}
	if fields[3] != "" {
		group.Members = strings.Split(fields[3], ",")
	}

	return group, nil
}

// CreateGroup creates a Linux group with groupadd.
//
// Optional numeric GID and system-group flag are forwarded to groupadd.
//
// Example arguments:
//
//	"deploy", "1000", false
func (c *Client) CreateGroup(ctx context.Context, name, gid string, system bool) error {
	args := []string{"groupadd"}
	if gid != "" {
		args = append(args, "-g", gid)
	}

	if system {
		args = append(args, "-r")
	}

	_, err := c.exec(ctx, "exec "+transport.Join(append(args, name)...), nil)

	return wrap(err, "create group", name)
}

// SetGroupID changes the numeric GID of group name with groupmod.
//
// Any failure from groupmod is returned wrapped with the group name.
//
// Example arguments:
//
//	"deploy", "1050"
func (c *Client) SetGroupID(ctx context.Context, name, gid string) error {
	_, err := c.exec(ctx, "exec "+transport.Join("groupmod", "-g", gid, name), nil)

	return wrap(err, "modify group", name)
}

// DeleteGroup deletes Linux group name with groupdel.
//
// Any failure from groupdel is returned wrapped with the group name.
//
// Example group name:
//
//	"deploy"
func (c *Client) DeleteGroup(ctx context.Context, name string) error {
	_, err := c.exec(ctx, "exec "+transport.Join("groupdel", name), nil)

	return wrap(err, "delete group", name)
}
