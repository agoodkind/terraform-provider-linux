package system

import (
	"bufio"
	"context"
	"slices"
	"strings"

	"github.com/agoodkind/terraform-provider-linux/internal/transport"
)

type unitProperty string

const (
	unitPropLoadState     unitProperty = "LoadState"
	unitPropActiveState   unitProperty = "ActiveState"
	unitPropSubState      unitProperty = "SubState"
	unitPropUnitFileState unitProperty = "UnitFileState"
)

// UnitStatus is the state of a systemd unit, as systemctl show reports it.
type UnitStatus struct {
	LoadState     string // loaded, not-found, masked...
	ActiveState   string // active, inactive, failed, activating...
	SubState      string // running, exited, dead...
	UnitFileState string // enabled, disabled, static, masked...
}

// Exists reports whether systemd knows the unit.
//
// A unit exists when LoadState is neither empty nor "not-found".
//
// Example result for LoadState "loaded":
//
//	true
func (s *UnitStatus) Exists() bool {
	return s.LoadState != "" && s.LoadState != "not-found"
}

// Active reports whether the unit is running or transitioning to active.
//
// States "active", "activating", "reloading", and "refreshing" return true.
//
// Example result for ActiveState "active":
//
//	true
func (s *UnitStatus) Active() bool {
	return slices.Contains(
		[]string{"active", "activating", "reloading", "refreshing"},
		s.ActiveState,
	)
}

// Enabled reports whether the unit starts automatically at boot.
//
// Both "enabled" and "enabled-runtime" unit file states return true.
//
// Example result for UnitFileState "enabled":
//
//	true
func (s *UnitStatus) Enabled() bool {
	return s.UnitFileState == "enabled" || s.UnitFileState == "enabled-runtime"
}

// Masked reports whether the unit is masked.
//
// Either LoadState "masked" or a UnitFileState prefixed with "masked"
// returns true.
//
// Example result for LoadState "masked":
//
//	true
func (s *UnitStatus) Masked() bool {
	return s.LoadState == "masked" || strings.HasPrefix(s.UnitFileState, "masked")
}

// CanBeEnabled reports whether systemctl enable and disable can change the
// unit.
//
// Static, generated, and transient units return false.
//
// Example result for UnitFileState "disabled":
//
//	true
func (s *UnitStatus) CanBeEnabled() bool {
	return slices.Contains(
		[]string{"enabled", "enabled-runtime", "disabled", "linked", "linked-runtime"},
		s.UnitFileState,
	)
}

// UnitStatus returns the systemd load, active, sub, and file states of unit.
//
// The values are parsed from "systemctl show --property=..." output.
//
// Example UnitStatus for a running service:
//
//	UnitStatus{LoadState: "loaded", ActiveState: "active", SubState: "running"}
func (c *Client) UnitStatus(ctx context.Context, unit string) (*UnitStatus, error) {
	out, err := c.exec(
		ctx,
		"exec "+transport.Join(
			"systemctl",
			"show",
			"--no-pager",
			"--property=LoadState,ActiveState,SubState,UnitFileState",
			"--",
			unit,
		),
		nil,
	)
	if err != nil {
		return nil, wrap(err, "systemctl show", unit)
	}

	return parseUnitStatus(string(out)), nil
}

func parseUnitStatus(out string) *UnitStatus {
	status := &UnitStatus{}

	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		key, value, _ := strings.Cut(scanner.Text(), "=")
		switch unitProperty(key) {
		case unitPropLoadState:
			status.LoadState = value
		case unitPropActiveState:
			status.ActiveState = value
		case unitPropSubState:
			status.SubState = value
		case unitPropUnitFileState:
			status.UnitFileState = value
		}
	}

	return status
}

// Systemctl runs a systemctl subcommand against zero or more units.
//
// When units are supplied, they are passed after "--" so unit names
// starting with a dash such as "-.mount" are handled safely.
//
// Example command and unit arguments:
//
//	"restart", "nginx.service"
func (c *Client) Systemctl(ctx context.Context, command string, units ...string) error {
	args := []string{"systemctl", command}
	if len(units) > 0 {
		// Unit names may start with a dash, like -.mount.
		args = append(append(args, "--"), units...)
	}

	_, err := c.exec(ctx, "exec "+transport.Join(args...), nil)

	return wrap(err, "systemctl", command+" "+strings.Join(units, " "))
}
