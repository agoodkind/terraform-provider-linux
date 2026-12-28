package system

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
)

const (
	// DefaultFstab is the file system table of the host.
	DefaultFstab        = "/etc/fstab"
	defaultMountOptions = "defaults"
	fsTypeSwap          = "swap"
	minFstabFields      = 3
	fstabOptionsIndex   = 3
	fstabDumpIndex      = 4
	fstabPassIndex      = 5
	minMountFields      = 4
	octalEscapeLen      = 4
	octalEscapeAdvance  = 3
	bitSize8            = 8
)

// FstabEntry is a line of /etc/fstab. Swap entries have no mount point:
// Path is "none".
type FstabEntry struct {
	Device  string
	Path    string
	FSType  string
	Options string
	Dump    int
	Pass    int
}

// IsSwap reports whether entry describes a swap area.
//
// Swap entries use FSType "swap" and mount point "none" in fstab.
//
// Example result for FstabEntry{FSType: "swap"}:
//
//	true
func (e FstabEntry) IsSwap() bool {
	return e.FSType == fsTypeSwap
}

// Same reports whether e and other refer to the same mount target.
//
// Swap entries compare by Device; filesystem mounts compare by Path.
//
// Example result when both entries mount "/data":
//
//	true
func (e FstabEntry) Same(other FstabEntry) bool {
	if e.IsSwap() || other.IsSwap() {
		return e.IsSwap() && other.IsSwap() && e.Device == other.Device
	}

	return e.Path == other.Path
}

// String formats entry as a single six-field fstab line.
//
// Empty Options defaults to "defaults", and swap entries emit "none" as
// the mount point.
//
// Example return value:
//
//	"/dev/sdb1 /data ext4 defaults 0 2"
func (e FstabEntry) String() string {
	options := e.Options
	if options == "" {
		options = defaultMountOptions
	}

	mountPath := e.Path
	if e.IsSwap() {
		mountPath = valueNone
	}

	return strings.Join(
		[]string{
			escapeFstab(e.Device),
			escapeFstab(mountPath),
			escapeFstab(e.FSType),
			escapeFstab(options),
			strconv.Itoa(e.Dump),
			strconv.Itoa(e.Pass),
		},
		" ",
	)
}

// escapeFstab escapes the characters fstab fields cannot hold, as octal.
func escapeFstab(raw string) string {
	var buf strings.Builder

	for _, char := range raw {
		switch char {
		case ' ', '\t', '\n', '\\', '#':
			fmt.Fprintf(&buf, `\%03o`, char)
		default:
			buf.WriteRune(char)
		}
	}

	return buf.String()
}

// unescapeOctal decodes the \NNN escapes of fstab and /proc/mounts.
func unescapeOctal(raw string) string {
	if !strings.Contains(raw, `\`) {
		return raw
	}

	var buf strings.Builder

	for idx := 0; idx < len(raw); idx++ {
		if raw[idx] == '\\' && idx+octalEscapeLen <= len(raw) {
			if val, err := strconv.ParseUint(
				raw[idx+1:idx+octalEscapeLen],
				octalBase,
				bitSize8,
			); err == nil {
				buf.WriteByte(byte(val))
				idx += octalEscapeAdvance

				continue
			}
		}

		buf.WriteByte(raw[idx])
	}

	return buf.String()
}

// parseFstabLine parses a line of fstab, or returns false for comments,
// blank and malformed lines.
func parseFstabLine(line string) (FstabEntry, bool) {
	fields := strings.Fields(line)
	if len(fields) < minFstabFields || strings.HasPrefix(fields[0], "#") {
		return FstabEntry{}, false
	}

	entry := FstabEntry{
		Device:  unescapeOctal(fields[0]),
		Path:    unescapeOctal(fields[1]),
		FSType:  unescapeOctal(fields[2]),
		Options: defaultMountOptions,
	}
	if len(fields) > fstabOptionsIndex {
		entry.Options = unescapeOctal(fields[fstabOptionsIndex])
	}

	if len(fields) > fstabDumpIndex {
		entry.Dump, _ = strconv.Atoi(fields[fstabDumpIndex])
	}

	if len(fields) > fstabPassIndex {
		entry.Pass, _ = strconv.Atoi(fields[fstabPassIndex])
	}

	return entry, true
}

// FindFstabEntry searches content for an entry matching want.
//
// Comments and blank lines are skipped, and matching follows FstabEntry.Same.
//
// Example result when "/data" is present:
//
//	FstabEntry{Device: "/dev/sdb1", Path: "/data", FSType: "ext4"}, true
func FindFstabEntry(content string, want FstabEntry) (FstabEntry, bool) {
	for line := range strings.SplitSeq(content, "\n") {
		if entry, ok := parseFstabLine(line); ok && entry.Same(want) {
			return entry, true
		}
	}

	return FstabEntry{}, false
}

// SetFstabEntry replaces, appends, or removes entry in fstab content.
//
// Duplicate entries matching entry are collapsed; when remove is true all
// matching entries are omitted.
//
// Example output line:
//
//	"/dev/sdb1 /data ext4 defaults 0 2\n"
func SetFstabEntry(content string, entry FstabEntry, remove bool) string {
	var out []string
	written := remove
	lines := strings.Split(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	for _, line := range lines {
		parsed, ok := parseFstabLine(line)
		if !ok || !parsed.Same(entry) {
			out = append(out, line)

			continue
		}

		if !written {
			out = append(out, entry.String())
			written = true
		}
	}

	if !written {
		out = append(out, entry.String())
	}

	if len(out) == 0 {
		return ""
	}

	return strings.Join(out, "\n") + "\n"
}

// Fstab reads file on the target host, returning an empty string if absent.
//
// Any error other than [fs.ErrNotExist] is returned to the caller.
//
// Example return value for an empty fstab:
//
//	"", nil
func (c *Client) Fstab(ctx context.Context, file string) (string, error) {
	content, err := c.ReadFile(ctx, file)
	if IsNotExist(err) {
		return "", nil
	}

	return string(content), err
}

// EditFstab updates or removes entry in file and reloads systemd if needed.
//
// When DefaultFstab changes on a systemd host, EditFstab runs
// "systemctl daemon-reload" to refresh generated mount units.
//
// Example return value when fstab changed:
//
//	true, nil
func (c *Client) EditFstab(
	ctx context.Context,
	file string,
	entry FstabEntry,
	remove bool,
) (bool, error) {
	changed, err := c.EditFile(
		ctx,
		file,
		&Attributes{Mode: defaultFileMode},
		func(content []byte) ([]byte, error) {
			return []byte(SetFstabEntry(string(content), entry, remove)), nil
		},
	)
	if err != nil || !changed || file != DefaultFstab {
		return changed, err
	}

	// systemd generates mount units from fstab, and warns until reloaded.
	_, err = c.exec(
		ctx,
		"if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; "+
			"then systemctl daemon-reload; fi",
		nil,
	)

	return true, wrap(err, "reload systemd after editing", file)
}

// MountInfo describes what is mounted on a mount point.
type MountInfo struct {
	Device  string
	FSType  string
	Options string
}

// parseMounts returns the last mount on each mount point of /proc/mounts:
// the visible one.
func parseMounts(content string) map[string]MountInfo {
	mounts := map[string]MountInfo{}

	for line := range strings.SplitSeq(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < minMountFields {
			continue
		}

		mounts[unescapeOctal(fields[1])] = MountInfo{
			Device:  unescapeOctal(fields[0]),
			FSType:  fields[2],
			Options: fields[3],
		}
	}

	return mounts
}

// Mounted returns the active MountInfo at mountPath, or nil if unmounted.
//
// Information is read from /proc/self/mounts with octal escapes decoded.
//
// Example MountInfo value:
//
//	MountInfo{Device: "/dev/sdb1", FSType: "ext4", Options: "rw,relatime"}
func (c *Client) Mounted(ctx context.Context, mountPath string) (*MountInfo, error) {
	out, err := c.exec(ctx, "exec cat /proc/self/mounts", nil)
	if err != nil {
		slog.WarnContext(ctx, "failed to read mounts", "path", mountPath, "err", err)

		return nil, fmt.Errorf("reading mounts: %w", err)
	}

	if mount, ok := parseMounts(string(out))[mountPath]; ok {
		return &mount, nil
	}

	return nil, nil
}

// resolveDevice turns the device spec "$dev", such as UUID=..., into a
// device path in $resolved.
const resolveDevice = `case $dev in
  *=*) resolved=$(findfs "$dev" 2>/dev/null || ` +
	`blkid -o device -t "$dev" 2>/dev/null | head -n 1) || resolved= ;;
  *) resolved=$dev ;;
esac
[ -z "$resolved" ] || resolved=$(readlink -f -- "$resolved")`

// SwapActive reports whether swap device dev is currently active in
// /proc/swaps.
//
// Device specs such as UUID=... are resolved before comparing canonical
// paths.
//
// Example return value for an active swap device:
//
//	true, nil
func (c *Client) SwapActive(ctx context.Context, dev string) (bool, error) {
	out, err := c.exec(
		ctx,
		script(
			"dev="+q(dev),
			resolveDevice,
			`[ -n "$resolved" ] || exit 0`,
			`tail -n +2 /proc/swaps | while read -r name rest; do`,
			`  [ "$(readlink -f -- "$name")" = "$resolved" ] && echo active`,
			`done`,
			`exit 0`,
		),
		nil,
	)
	if err != nil {
		return false, wrap(err, "check swap", dev)
	}

	return strings.Contains(string(out), "active"), nil
}

// Mount mounts entry on the host, or runs swapon when entry is a swap area.
//
// Missing mount point directories are created before invoking mount.
//
// Example FstabEntry argument:
//
//	FstabEntry{Device: "/dev/sdb1", Path: "/data", FSType: "ext4"}
func (c *Client) Mount(ctx context.Context, entry FstabEntry) error {
	if entry.IsSwap() {
		_, err := c.exec(ctx, "exec swapon -- "+q(entry.Device), nil)

		return wrap(err, "enable swap", entry.Device)
	}

	options := entry.Options
	if options == "" {
		options = defaultMountOptions
	}

	_, err := c.exec(
		ctx,
		script(
			shellSetE,
			"mkdir -p -- "+q(entry.Path),
			"exec mount -t "+q(entry.FSType)+" -o "+q(options)+
				" -- "+q(entry.Device)+" "+q(entry.Path),
		),
		nil,
	)

	return wrap(err, "mount "+entry.Device+" on", entry.Path)
}

// Remount applies updated mount options to an active mount at mountPath.
//
// Empty options defaults to "defaults".
//
// Example arguments:
//
//	"/data", "noatime,nodiratime"
func (c *Client) Remount(ctx context.Context, mountPath, options string) error {
	if options == "" {
		options = defaultMountOptions
	}

	_, err := c.exec(ctx, "exec mount -o "+q("remount,"+options)+" -- "+q(mountPath), nil)

	return wrap(err, "remount", mountPath)
}

// Unmount unmounts entry.Path, or runs swapoff when entry is a swap area.
//
// Errors from umount or swapoff are returned wrapped with the target path.
//
// Example FstabEntry argument:
//
//	FstabEntry{Path: "/data", FSType: "ext4"}
func (c *Client) Unmount(ctx context.Context, entry FstabEntry) error {
	if entry.IsSwap() {
		_, err := c.exec(ctx, "exec swapoff -- "+q(entry.Device), nil)

		return wrap(err, "disable swap", entry.Device)
	}

	_, err := c.exec(ctx, "exec umount -- "+q(entry.Path), nil)

	return wrap(err, "unmount", entry.Path)
}
