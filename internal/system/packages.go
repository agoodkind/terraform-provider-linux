package system

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
)

type packageManager string

const (
	pmApt    packageManager = "apt"
	pmDnf    packageManager = "dnf"
	pmYum    packageManager = "yum"
	pmZypper packageManager = "zypper"
	pmApk    packageManager = "apk"
	pmPacman packageManager = "pacman"
)

var (
	errUnsupportedPackageManager = errors.New("no supported package manager found")
	errInvalidPackageName        = errors.New("invalid package name")
	errInvalidPackageVersion     = errors.New("invalid package version")
	errPacmanVersionUnsupported  = errors.New("pacman cannot install a given version of a package")
)

// PackageManagers lists the supported package managers, in the order they
// are looked for.
var PackageManagers = []string{
	string(pmApt),
	string(pmDnf),
	string(pmYum),
	string(pmZypper),
	string(pmApk),
	string(pmPacman),
}

var (
	packageName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+:@-]*$`)
	packageVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+:~-]*$`)
)

// ValidPackageName reports whether name matches the allowed package format.
//
// Package names start with an alphanumeric character and may include
// letters, digits, dots, underscores, plus, colon, at-sign, and hyphens.
//
// Example result for "nginx":
//
//	true
func ValidPackageName(name string) bool {
	return packageName.MatchString(name)
}

// ValidPackageVersion reports whether version matches the allowed format.
//
// Versions start with an alphanumeric character and allow standard Debian,
// RPM, Alpine, and Arch version punctuation.
//
// Example result for "1.24.0-1":
//
//	true
func ValidPackageVersion(version string) bool {
	return packageVersion.MatchString(version)
}

// detectPackageManager prints the first package manager found.
const detectPackageManager = `for pm in apt-get dnf yum zypper apk pacman; do
	if command -v "$pm" >/dev/null 2>&1; then
		[ "$pm" = apt-get ] && pm=apt
		echo "$pm"
		exit 0
	fi
done
echo none`

// PackageManager returns the detected package manager of the target host.
//
// Detection runs once per Client and caches one of the names in
// PackageManagers.
//
// Example return value on Debian or Ubuntu:
//
//	"apt", nil
func (c *Client) PackageManager(ctx context.Context) (string, error) {
	c.packageManagerMu.Lock()
	defer c.packageManagerMu.Unlock()
	if c.packageManager != "" {
		return c.packageManager, nil
	}

	out, err := c.exec(ctx, detectPackageManager, nil)
	if err != nil {
		slog.WarnContext(ctx, "failed to detect package manager", "err", err)

		return "", fmt.Errorf("detecting the package manager: %w", err)
	}

	detected := strings.TrimSpace(string(out))
	if detected == valueNone {
		slog.WarnContext(ctx, "no supported package manager found")

		return "", fmt.Errorf(
			"%w: expected one of %s",
			errUnsupportedPackageManager,
			strings.Join(PackageManagers, ", "),
		)
	}

	c.packageManager = detected

	return detected, nil
}

// Package returns the installed version of name on the target host.
//
// When the package is not installed, Package returns an error satisfying
// IsNotExist.
//
// Example return value for an installed package:
//
//	"1.24.0-1", nil
func (c *Client) Package(ctx context.Context, name string) (string, error) {
	if !ValidPackageName(name) {
		slog.WarnContext(ctx, "invalid package name", "name", name)

		return "", fmt.Errorf("%w %q", errInvalidPackageName, name)
	}

	detected, err := c.PackageManager(ctx)
	if err != nil {
		return "", err
	}

	var query string
	switch packageManager(detected) {
	case pmApt:
		query = `out=$(dpkg-query -W -f='${Status}\t${Version}\n' "$n" 2>/dev/null) || exit 44` +
			"\n" +
			`printf '%s\n' "$out" | awk -F '\t' '$1 ~ / installed$/ ` +
			`{ print $2; found = 1; exit } END { if (!found) exit 44 }'`
	case pmDnf, pmYum, pmZypper:
		query = `rpm -q --qf '%{VERSION}-%{RELEASE}\n' "$n" 2>/dev/null || exit 44`
	case pmApk:
		// The database format is the same for apk-tools 2 and 3.
		query = `awk -v p="P:$n" '$0 == p { found = 1; next } ` +
			`found && /^V:/ { print substr($0, 3); exit } /^$/ { found = 0 }' ` +
			`/lib/apk/db/installed | grep . || exit 44`
	case pmPacman:
		query = `out=$(pacman -Q "$n" 2>/dev/null) || exit 44` + "\n" +
			`printf '%s\n' "${out#* }"`
	}

	out, err := c.exec(ctx, script("n="+q(name), query), nil)
	if err != nil {
		return "", wrap(err, "query package", name)
	}

	version, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")

	return version, nil
}

// InstallPackage installs name on the target host, pinned when version is
// set.
//
// Package mutations are serialized with an internal lock so concurrent
// Terraform resources do not contend on the package manager database.
//
// Example arguments:
//
//	"nginx", "1.24.0-1"
func (c *Client) InstallPackage(ctx context.Context, name, version string) error {
	if !ValidPackageName(name) {
		slog.WarnContext(ctx, "invalid package name", "name", name)

		return fmt.Errorf("%w %q", errInvalidPackageName, name)
	}

	if version != "" && !ValidPackageVersion(version) {
		slog.WarnContext(ctx, "invalid package version", "version", version)

		return fmt.Errorf("%w %q", errInvalidPackageVersion, version)
	}

	detected, err := c.PackageManager(ctx)
	if err != nil {
		return err
	}
	defer c.lock("packages")()

	var cmd string
	switch packageManager(detected) {
	case pmApt:
		spec, extra := name, ""
		if version != "" {
			spec, extra = name+"="+version, " --allow-downgrades"
		}

		install := aptGet + extra + " install " + q(spec)
		// A fresh host may not have package lists yet.
		cmd = "export DEBIAN_FRONTEND=noninteractive\n" +
			install + " || { " + aptGet + " update && " + install + "; }"
	case pmDnf, pmYum:
		spec := name
		if version != "" {
			spec = name + "-" + version
		}

		cmd = detected + " -y install " + q(spec)
		if version != "" {
			cmd += " || " + detected + " -y downgrade " + q(spec)
		}
	case pmZypper:
		if version != "" {
			cmd = "zypper --non-interactive install --oldpackage " + q(name+"="+version)
		} else {
			cmd = "zypper --non-interactive install " + q(name)
		}
	case pmApk:
		spec := name
		if version != "" {
			spec = name + "=" + version
		}

		cmd = "apk add " + q(spec)
	case pmPacman:
		if version != "" {
			return errPacmanVersionUnsupported
		}

		cmd = "pacman -S --noconfirm --needed " + q(name)
	}

	_, err = c.exec(ctx, cmd, nil)

	return wrap(err, "install package", name)
}

// aptGet runs apt-get without prompts, waiting for the dpkg lock and
// keeping modified configuration files.
const aptGet = "apt-get -q -y -o DPkg::Lock::Timeout=300 " +
	"-o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold"

// RemovePackage uninstalls name from the target host.
//
// Package mutations are serialized with an internal lock to avoid database
// lock contention.
//
// Example package name:
//
//	"nginx"
func (c *Client) RemovePackage(ctx context.Context, name string) error {
	if !ValidPackageName(name) {
		slog.WarnContext(ctx, "invalid package name", "name", name)

		return fmt.Errorf("%w %q", errInvalidPackageName, name)
	}

	detected, err := c.PackageManager(ctx)
	if err != nil {
		return err
	}
	defer c.lock("packages")()

	var cmd string
	switch packageManager(detected) {
	case pmApt:
		cmd = "export DEBIAN_FRONTEND=noninteractive\n" + aptGet + " remove " + q(name)
	case pmDnf, pmYum:
		cmd = detected + " -y remove " + q(name)
	case pmZypper:
		cmd = "zypper --non-interactive remove " + q(name)
	case pmApk:
		cmd = "apk del " + q(name)
	case pmPacman:
		cmd = "pacman -R --noconfirm " + q(name)
	}

	_, err = c.exec(ctx, cmd, nil)

	return wrap(err, "remove package", name)
}
