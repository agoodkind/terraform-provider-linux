package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// deviceWait bounds how long operations wait for a device that is not
	// there yet, such as a volume being attached.
	deviceWait         = 2 * time.Minute
	devicePollInterval = 2 * time.Second
	gptBackupSectors   = 34
	hexBase            = 16
	hexEscapeLen       = 4
	hexEscapeAdvance   = 3
	kibShift           = 10
	mibShift           = 20
	gibShift           = 30
	tibShift           = 40
	maxSizeBitShift    = 62
	minGrowBytes       = 1 << mibShift
)

type deviceInfoField string

const (
	devFieldPath       deviceInfoField = "path"
	devFieldSize       deviceInfoField = "size"
	devFieldSectorSize deviceInfoField = "sectorsize"
)

type filesystemType string

const (
	fsExt2  filesystemType = "ext2"
	fsExt3  filesystemType = "ext3"
	fsExt4  filesystemType = "ext4"
	fsXFS   filesystemType = "xfs"
	fsBtrfs filesystemType = "btrfs"
	fsVFAT  filesystemType = "vfat"
	fsSwap  filesystemType = fsTypeSwap
)

var (
	errUnexpectedDeviceInfo = errors.New("unexpected device information")
	errInvalidSizeFormat    = errors.New("not a size such as 512M, 20G or 1T")
	errNonPositiveSize      = errors.New("not a positive size")
	errSizeTooLarge         = errors.New("size is too large")
	errRefusePartition      = errors.New("refusing to partition device with existing signature")
	errNoPartitionTable     = errors.New("no partition table")
	errUnsupportedPartTable = errors.New("only GPT partition tables are supported")
	errPartitionMissing     = errors.New("partition missing after writing it")
	errNoSuchPartition      = errors.New("no such partition")
	errShrinkUnsupported    = errors.New("shrinking partitions is not supported")
	errUnsupportedFS        = errors.New("unsupported file system")
	errUnscalableFS         = errors.New("file system cannot be grown")
)

// BlockDevice describes a disk, a partition or another block device, as
// lsblk reports it.
type BlockDevice struct {
	Path       string
	KernelName string
	Type       string
	Size       int64
	Model      string
	Serial     string
	WWN        string
	FSType     string
	UUID       string
	Label      string
	PartUUID   string
	PartLabel  string
	Mountpoint string
	Parent     string
	ReadOnly   bool
}

const lsblkColumns = "NAME,KNAME,TYPE,SIZE,MODEL,SERIAL,WWN,FSTYPE," +
	"UUID,LABEL,PARTUUID,PARTLABEL,MOUNTPOINT,PKNAME,RO"

var lsblkPair = regexp.MustCompile(`([A-Z_:-]+)="([^"]*)"`)

// parseLsblkPairs parses the output of lsblk --pairs.
func parseLsblkPairs(out string) []map[string]string {
	var rows []map[string]string

	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}

		row := map[string]string{}

		for _, match := range lsblkPair.FindAllStringSubmatch(line, -1) {
			row[match[1]] = unescapeHex(match[2])
		}

		rows = append(rows, row)
	}

	return rows
}

// unescapeHex decodes the \xHH escapes lsblk and blkid use.
func unescapeHex(raw string) string {
	if !strings.Contains(raw, `\x`) {
		return raw
	}

	var buf strings.Builder

	for idx := 0; idx < len(raw); idx++ {
		if raw[idx] == '\\' && idx+hexEscapeAdvance < len(raw) && raw[idx+1] == 'x' {
			if val, err := strconv.ParseUint(
				raw[idx+2:idx+hexEscapeLen],
				hexBase,
				bitSize8,
			); err == nil {
				buf.WriteByte(byte(val))
				idx += hexEscapeAdvance

				continue
			}
		}

		buf.WriteByte(raw[idx])
	}

	return buf.String()
}

func parseBlockDevices(out string) []BlockDevice {
	rows := parseLsblkPairs(out)
	devices := make([]BlockDevice, 0, len(rows))

	for _, row := range rows {
		size, _ := strconv.ParseInt(row["SIZE"], decimalBase, bitSize64)
		devices = append(
			devices,
			BlockDevice{
				Path:       row["NAME"],
				KernelName: path.Base(row["KNAME"]),
				Type:       row["TYPE"],
				Size:       size,
				Model:      strings.TrimSpace(row["MODEL"]),
				Serial:     strings.TrimSpace(row["SERIAL"]),
				WWN:        row["WWN"],
				FSType:     row["FSTYPE"],
				UUID:       row["UUID"],
				Label:      row["LABEL"],
				PartUUID:   row["PARTUUID"],
				PartLabel:  row["PARTLABEL"],
				Mountpoint: row["MOUNTPOINT"],
				Parent:     row["PKNAME"],
				ReadOnly:   row["RO"] == "1",
			},
		)
	}

	return devices
}

// BlockDevices lists block devices on the host and returns the root disk.
//
// Device properties come from lsblk --pairs and the root disk is resolved
// through findmnt and lsblk --inverse.
//
// Example root disk return value:
//
//	"/dev/sda"
func (c *Client) BlockDevices(ctx context.Context) ([]BlockDevice, string, error) {
	out, err := c.exec(
		ctx,
		script(
			shellSetE,
			"lsblk --bytes --pairs --paths --output "+lsblkColumns,
			"echo ---root---",
			// The disk under /, through partitions, LVM or RAID.
			`src=$(findmnt -n -o SOURCE / 2>/dev/null) || src=`,
			`src=${src%%\[*}`,
			`case $src in /dev/*) `+
				`lsblk --pairs --paths --inverse --output NAME,TYPE -- "$src" `+
				`2>/dev/null || true ;; esac`,
		),
		nil,
	)
	if err != nil {
		slog.WarnContext(ctx, "failed to list block devices", "err", err)

		return nil, "", fmt.Errorf("listing block devices: %w", err)
	}

	devicesOut, rootOut, _ := strings.Cut(string(out), "---root---\n")
	root := ""

	for _, row := range parseLsblkPairs(rootOut) {
		if row["TYPE"] == "disk" {
			root = row["NAME"]

			break
		}
	}

	return parseBlockDevices(devicesOut), root, nil
}

// DeviceInfo describes a block device, with what it holds.
type DeviceInfo struct {
	// Path is the canonical path of the device, symbolic links resolved.
	Path       string
	Size       int64
	SectorSize int64
	// Probe holds the signature found on the device by blkid: TYPE, UUID
	// and LABEL for a file system, PTTYPE for a partition table.
	Probe map[string]string
	// Table is the partition table, or nil when there is none.
	Table *PartitionTable
}

// Signature summarizes the filesystem or partition table found on d.
//
// Empty strings indicate blkid and sfdisk found no signature on the device.
//
// Example return value for an ext4 device:
//
//	"ext4 signature"
func (d *DeviceInfo) Signature() string {
	switch {
	case d.Probe["TYPE"] != "":
		return d.Probe["TYPE"] + " signature"
	case d.Probe["PTTYPE"] != "" || d.Table != nil:
		return "partition table"
	}

	return ""
}

// PartitionTable is a partition table, as sfdisk --json reports it.
type PartitionTable struct {
	Label      string      `json:"label"`
	Device     string      `json:"device"`
	SectorSize int64       `json:"sectorsize"`
	Partitions []Partition `json:"partitions"`
}

// Partition is an entry of a partition table. Start and Size are in
// sectors.
type Partition struct {
	Node  string `json:"node"`
	Start int64  `json:"start"`
	Size  int64  `json:"size"`
	Type  string `json:"type"`
	UUID  string `json:"uuid"`
	Name  string `json:"name"`
}

var trailingDigits = regexp.MustCompile(`[0-9]+$`)

// Number extracts the trailing partition index from p.Node.
//
// Device names such as "/dev/nvme0n1p2" or "/dev/sdb1" yield their final
// numeric suffix.
//
// Example result for "/dev/sdb1":
//
//	1
func (p *Partition) Number() int {
	val, _ := strconv.Atoi(trailingDigits.FindString(p.Node))

	return val
}

// Partition returns the partition entry with the given number, or nil.
//
// Entries are matched by Partition.Number across t.Partitions.
//
// Example result when partition 1 exists:
//
//	Partition{Node: "/dev/sdb1", Start: 2048}
func (t *PartitionTable) Partition(number int) *Partition {
	for i := range t.Partitions {
		if t.Partitions[i].Number() == number {
			return &t.Partitions[i]
		}
	}

	return nil
}

// MaxEnd returns the highest sector part can grow to on a GPT disk.
//
// Growth stops before the next partition or before the 34-sector GPT backup
// header at the end of totalSectors.
//
// Example result for a 20480-sector disk with one partition:
//
//	20446
func (t *PartitionTable) MaxEnd(part *Partition, totalSectors int64) int64 {
	// A GPT ends with a backup header and 32 sectors of entries.
	end := totalSectors - gptBackupSectors

	for _, other := range t.Partitions {
		if other.Start > part.Start && other.Start-1 < end {
			end = other.Start - 1
		}
	}

	return end
}

func parseDeviceInfo(out string) (*DeviceInfo, error) {
	head, rest, _ := strings.Cut(out, "---blkid---\n")
	probeOut, tableOut, _ := strings.Cut(rest, "---sfdisk---\n")
	info := &DeviceInfo{Probe: map[string]string{}}

	for line := range strings.SplitSeq(head, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch deviceInfoField(key) {
		case devFieldPath:
			info.Path = value
		case devFieldSize:
			info.Size, _ = strconv.ParseInt(value, decimalBase, bitSize64)
		case devFieldSectorSize:
			info.SectorSize, _ = strconv.ParseInt(value, decimalBase, bitSize64)
		}
	}

	if info.Path == "" || info.Size <= 0 || info.SectorSize <= 0 {
		slog.Warn("unexpected device information", "header", head)

		return nil, fmt.Errorf("%w %q", errUnexpectedDeviceInfo, head)
	}

	for line := range strings.SplitSeq(probeOut, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			info.Probe[key] = unescapeHex(value)
		}
	}

	if strings.TrimSpace(tableOut) != "" {
		var parsed struct {
			PartitionTable *PartitionTable `json:"partitiontable"`
		}
		if err := json.Unmarshal([]byte(tableOut), &parsed); err != nil {
			slog.Warn("failed to parse sfdisk JSON output", "err", err)

			return nil, fmt.Errorf("parsing sfdisk output: %w", err)
		}

		info.Table = parsed.PartitionTable
	}

	return info, nil
}

// DeviceInfo inspects block device dev, waiting up to deviceWait for it.
//
// Size, sector size, blkid probe values, and any sfdisk partition table are
// populated in the returned DeviceInfo.
//
// Example DeviceInfo:
//
//	DeviceInfo{Path: "/dev/sdb", Size: 10737418240, SectorSize: 512}
func (c *Client) DeviceInfo(ctx context.Context, dev string) (*DeviceInfo, error) {
	return c.deviceInfo(ctx, dev, true)
}

// DeviceInfoNow inspects block device dev immediately without waiting.
//
// Missing devices return an error recognized by IsNotExist.
//
// Example DeviceInfo:
//
//	DeviceInfo{Path: "/dev/sdb1", Size: 5368709120, SectorSize: 512}
func (c *Client) DeviceInfoNow(ctx context.Context, dev string) (*DeviceInfo, error) {
	return c.deviceInfo(ctx, dev, false)
}

func (c *Client) deviceInfo(ctx context.Context, dev string, wait bool) (*DeviceInfo, error) {
	var out []byte
	inspect := func() error {
		var err error
		out, err = c.exec(
			ctx,
			script(
				shellSetE,
				"d=$(readlink -f -- "+q(dev)+")",
				fmt.Sprintf(`[ -b "$d" ] || exit %d`, exitNotFound),
				`echo "path=$d"`,
				`echo "size=$(blockdev --getsize64 "$d")"`,
				`echo "sectorsize=$(blockdev --getss "$d")"`,
				"echo ---blkid---",
				// blkid exits with 2 when it finds nothing.
				`blkid -p -o export -- "$d" || [ $? -eq 2 ]`,
				"echo ---sfdisk---",
				`sfdisk --json -- "$d" 2>/dev/null || true`,
			),
			nil,
		)

		return err
	}
	var err error
	if wait {
		err = c.waitForDevice(ctx, inspect)
	} else {
		err = inspect()
	}

	if err != nil {
		return nil, wrap(err, "inspect", dev)
	}

	info, err := parseDeviceInfo(string(out))

	return info, wrap(err, "inspect", dev)
}

// waitForDevice runs check until it does not report a missing device, for at
// most deviceWait.
func (c *Client) waitForDevice(ctx context.Context, check func() error) error {
	deadline := time.Now().Add(deviceWait)

	for {
		err := check()
		if !IsNotExist(err) || time.Now().After(deadline) {
			if IsNotExist(err) {
				slog.WarnContext(
					ctx,
					"block device did not appear",
					"timeout",
					deviceWait,
					"err",
					err,
				)

				return fmt.Errorf(
					"not a block device, or did not appear within %s: %w",
					deviceWait,
					err,
				)
			}

			return err
		}

		select {
		case <-ctx.Done():
			slog.WarnContext(ctx, "device wait canceled", "err", ctx.Err())

			return fmt.Errorf("waiting for device: %w", ctx.Err())
		case <-time.After(devicePollInterval):
		}
	}
}

// PartitionTypes maps GPT partition type short names to their GUIDs.
var PartitionTypes = map[string]string{
	"linux":     "0FC63DAF-8483-4772-8E79-3D69D8477DE4",
	fsTypeSwap:  "0657FD6D-A4AB-43C4-84E5-0933C84B4F4F",
	"efi":       "C12A7328-F81F-11D2-BA4B-00A0C93EC93B",
	"lvm":       "E6D6D379-F507-44C2-A23C-238F2A3DF928",
	"raid":      "A19D880F-05FC-4D3B-A006-743F0F84911E",
	"bios_boot": "21686148-6449-6E6F-744E-656564454649",
}

// PartitionTypeGUID resolves a short name or raw GUID to an uppercase GUID.
//
// Known short names are looked up in PartitionTypes; any other input is
// uppercased and returned directly.
//
// Example input and output:
//
//	"linux" -> "0FC63DAF-8483-4772-8E79-3D69D8477DE4"
func PartitionTypeGUID(partType string) string {
	if guid, ok := PartitionTypes[partType]; ok {
		return guid
	}

	return strings.ToUpper(partType)
}

var sizePattern = regexp.MustCompile(`^([0-9]+)([KMGT])$`)

// ParseSize converts a binary size string such as "512M" or "20G" to bytes.
//
// Units K, M, G, and T use powers of 1024; zero or overflowing values
// return an error.
//
// Example input and output:
//
//	"512M" -> 536870912, nil
func ParseSize(raw string) (int64, error) {
	match := sizePattern.FindStringSubmatch(raw)
	if match == nil {
		slog.Warn("invalid size format", "size", raw)

		return 0, fmt.Errorf("%q: %w", raw, errInvalidSizeFormat)
	}

	amount, err := strconv.ParseInt(match[1], decimalBase, bitSize64)
	if err != nil || amount == 0 {
		slog.Warn("non-positive size", "size", raw)

		return 0, fmt.Errorf("%q: %w", raw, errNonPositiveSize)
	}

	shift := map[string]uint{
		"K": kibShift,
		"M": mibShift,
		"G": gibShift,
		"T": tibShift,
	}[match[2]]
	if amount > (1<<maxSizeBitShift)>>shift {
		slog.Warn("size overflows int64", "size", raw)

		return 0, fmt.Errorf("%q: %w", raw, errSizeTooLarge)
	}

	return amount << shift, nil
}

// PartitionSpec describes a partition to create.
type PartitionSpec struct {
	Number int
	// Size is in bytes, or 0 for all the free space following the start.
	Size int64
	Type string
	Name string
}

// tellKernel makes the kernel pick up the partition table of "$d", even
// when some of its partitions are in use, and waits for udev.
const tellKernel = `blockdev --rereadpt "$d" 2>/dev/null || ` +
	`{ partx -a -- "$d" 2>/dev/null; partx -u -- "$d" 2>/dev/null; } || true` + "\n" +
	`if command -v udevadm >/dev/null 2>&1; then udevadm settle || true; fi`

// sfdisk writes a partition table change with sfdisk, reading the
// sfdisk script from the standard input.
func (c *Client) sfdisk(ctx context.Context, dev, args, input string) error {
	_, err := c.exec(
		ctx,
		script(
			shellSetE,
			"d="+q(dev),
			"sfdisk --quiet --no-reread "+args+` -- "$d"`+" <<'EOF'",
			input,
			"EOF",
			tellKernel,
		),
		nil,
	)

	return err
}

// EnsurePartition ensures GPT partition spec.Number exists on disk dev.
//
// An empty disk receives a GPT table; disks holding another signature are
// refused. Returns updated DeviceInfo and whether the partition was created.
//
// Example PartitionSpec:
//
//	PartitionSpec{Number: 1, Type: "linux", Name: "data"}
func (c *Client) EnsurePartition(
	ctx context.Context,
	dev string,
	spec PartitionSpec,
) (*DeviceInfo, bool, error) {
	disk, err := c.DeviceInfo(ctx, dev)
	if err != nil {
		return nil, false, err
	}
	defer c.lock("disk:" + disk.Path)()
	// Read it again under the lock.
	if disk, err = c.DeviceInfo(ctx, disk.Path); err != nil {
		return nil, false, err
	}

	if disk.Table == nil {
		if sig := disk.Signature(); sig != "" {
			slog.WarnContext(ctx, "refusing to partition non-empty device", "dev", dev, "sig", sig)

			return nil, false, fmt.Errorf("%s has a %s: %w", dev, sig, errRefusePartition)
		}

		if err := c.sfdisk(ctx, disk.Path, "", "label: gpt"); err != nil {
			return nil, false, wrap(err, "create partition table on", dev)
		}

		if disk, err = c.DeviceInfo(ctx, disk.Path); err != nil {
			return nil, false, err
		}

		if disk.Table == nil {
			slog.WarnContext(ctx, "partition table missing after write", "dev", dev)

			return nil, false, fmt.Errorf(
				"create partition table on %s: %w",
				dev,
				errNoPartitionTable,
			)
		}
	}

	if disk.Table.Label != "gpt" {
		slog.WarnContext(ctx, "unsupported partition table", "dev", dev, "label", disk.Table.Label)

		return nil, false, fmt.Errorf(
			"%s has a %s partition table: %w",
			dev,
			disk.Table.Label,
			errUnsupportedPartTable,
		)
	}

	if disk.Table.Partition(spec.Number) != nil {
		return disk, false, nil
	}

	fields := []string{"type=" + PartitionTypeGUID(spec.Type)}
	if spec.Size > 0 {
		fields = append(fields, "size="+strconv.FormatInt(spec.Size/disk.SectorSize, decimalBase))
	}

	if spec.Name != "" {
		fields = append(fields, "name="+strconv.Quote(spec.Name))
	}

	if err := c.sfdisk(
		ctx,
		disk.Path,
		"-N "+strconv.Itoa(spec.Number),
		strings.Join(fields, ", "),
	); err != nil {
		return nil, false, wrap(err, fmt.Sprintf("create partition %d on", spec.Number), dev)
	}

	disk, err = c.DeviceInfo(ctx, disk.Path)
	if err != nil {
		return nil, false, err
	}

	part := disk.Table.Partition(spec.Number)
	if part == nil {
		slog.WarnContext(ctx, "partition missing after creation", "dev", dev, "number", spec.Number)

		return nil, false, fmt.Errorf(
			"create partition %d on %s: %w",
			spec.Number,
			dev,
			errPartitionMissing,
		)
	}

	return disk, true, c.waitForNode(ctx, part.Node)
}

// waitForNode waits for the device node of a new partition.
func (c *Client) waitForNode(ctx context.Context, node string) error {
	err := c.waitForDevice(
		ctx,
		func() error {
			_, err := c.exec(ctx, fmt.Sprintf("[ -b %s ] || exit %d", q(node), exitNotFound), nil)

			return err
		},
	)

	return wrap(err, "wait for", node)
}

// GrowPartition expands partition number on dev to size bytes or max space.
//
// When size is 0, the partition grows to the maximum contiguous free space.
// Requests smaller than the current partition size are rejected.
//
// Example arguments:
//
//	"/dev/sdb", 1, 0
func (c *Client) GrowPartition(ctx context.Context, dev string, number int, size int64) error {
	disk, err := c.DeviceInfo(ctx, dev)
	if err != nil {
		return err
	}
	defer c.lock("disk:" + disk.Path)()
	// After the disk was enlarged, the backup GPT is not at its end: move it
	// there first. Older sfdisk versions do not know this option.
	_, _ = c.exec(ctx, "sfdisk --quiet --relocate gpt-bak-std -- "+q(disk.Path)+" 2>/dev/null", nil)
	if disk, err = c.DeviceInfo(ctx, disk.Path); err != nil {
		return err
	}

	if disk.Table == nil {
		slog.WarnContext(ctx, "cannot grow partition without table", "dev", dev, "number", number)

		return fmt.Errorf("grow partition %d of %s: %w", number, dev, errNoPartitionTable)
	}

	part := disk.Table.Partition(number)
	if part == nil {
		slog.WarnContext(ctx, "cannot grow missing partition", "dev", dev, "number", number)

		return fmt.Errorf("grow partition %d of %s: %w", number, dev, errNoSuchPartition)
	}

	sectors := disk.Size / disk.SectorSize
	newSize := disk.Table.MaxEnd(part, sectors) - part.Start + 1
	if size > 0 {
		newSize = size / disk.SectorSize
	}

	switch {
	case newSize < part.Size:
		slog.WarnContext(
			ctx,
			"refusing to shrink partition",
			"dev",
			dev,
			"number",
			number,
			"requested_bytes",
			size,
		)

		return fmt.Errorf(
			"partition %d of %s is larger than %d bytes: %w",
			number,
			dev,
			size,
			errShrinkUnsupported,
		)
	case newSize == part.Size:
		return nil
	}

	if err := c.sfdisk(
		ctx,
		disk.Path,
		"-N "+strconv.Itoa(number),
		", "+strconv.FormatInt(newSize, decimalBase),
	); err != nil {
		return wrap(err, fmt.Sprintf("grow partition %d of", number), dev)
	}

	return nil
}

// SetPartitionType updates the GPT type GUID of partition number on dev.
//
// Short names defined in PartitionTypes are translated to their GUIDs.
//
// Example arguments:
//
//	"/dev/sdb", 1, "linux"
func (c *Client) SetPartitionType(
	ctx context.Context,
	dev string,
	number int,
	partType string,
) error {
	return c.setPartitionField(ctx, dev, number, "--part-type", PartitionTypeGUID(partType), "type")
}

// SetPartitionName updates the GPT partition label of partition number.
//
// The disk is locked while sfdisk updates the partition table and notifies
// the kernel.
//
// Example arguments:
//
//	"/dev/sdb", 1, "data"
func (c *Client) SetPartitionName(ctx context.Context, dev string, number int, name string) error {
	return c.setPartitionField(ctx, dev, number, "--part-label", name, "name")
}

func (c *Client) setPartitionField(
	ctx context.Context,
	dev string,
	number int,
	option string,
	value string,
	what string,
) error {
	disk, err := c.DeviceInfo(ctx, dev)
	if err != nil {
		return err
	}
	defer c.lock("disk:" + disk.Path)()
	_, err = c.exec(
		ctx,
		script(
			shellSetE,
			"d="+q(disk.Path),
			fmt.Sprintf(`sfdisk --quiet --no-reread %s -- "$d" %d %s`, option, number, q(value)),
			tellKernel,
		),
		nil,
	)

	return wrap(err, fmt.Sprintf("set %s of partition %d of", what, number), dev)
}

// PartitionGrowable reports whether part on disk can grow by at least 1 MiB.
//
// Returns false when disk has no partition table or fewer than 1 MiB of
// contiguous free space follows part.
//
// Example return value when free space follows part:
//
//	true
func PartitionGrowable(disk *DeviceInfo, part *Partition) bool {
	if disk.Table == nil {
		return false
	}

	end := part.Start + part.Size - 1

	return (disk.Table.MaxEnd(part, disk.Size/disk.SectorSize)-end)*disk.SectorSize >= minGrowBytes
}

// FilesystemTypes lists the filesystem types supported by EnsureFilesystem.
var FilesystemTypes = []string{
	string(fsExt2),
	string(fsExt3),
	string(fsExt4),
	string(fsXFS),
	string(fsBtrfs),
	string(fsVFAT),
	string(fsSwap),
}

// GrowableFilesystemTypes can be grown by GrowFilesystem.
var GrowableFilesystemTypes = []string{
	string(fsExt2),
	string(fsExt3),
	string(fsExt4),
	string(fsXFS),
	string(fsBtrfs),
}

// ErrFormatted reports a device that already holds something.
var ErrFormatted = errors.New("the device is not empty")

// FormatResult tells what EnsureFilesystem did.
type FormatResult struct {
	// Formatted is false when an existing file system was kept.
	Formatted bool
	UUID      string
	Label     string
	Size      int64
}

func mkfsCommand(fsType, label string, options []string, overwrite bool) string {
	var cmd []string
	switch filesystemType(fsType) {
	case fsExt2, fsExt3, fsExt4:
		// -F: the device was checked, do not ask for a confirmation.
		cmd = []string{"mkfs." + fsType, "-F", "-q"}
		if label != "" {
			cmd = append(cmd, "-L", q(label))
		}
	case fsXFS, fsBtrfs:
		cmd = []string{"mkfs." + fsType, "-q"}
		if overwrite {
			cmd = append(cmd, "-f")
		}

		if label != "" {
			cmd = append(cmd, "-L", q(label))
		}
	case fsVFAT:
		cmd = []string{"mkfs.vfat"}
		if label != "" {
			cmd = append(cmd, "-n", q(label))
		}
	case fsSwap:
		cmd = []string{"mkswap"}
		if overwrite {
			cmd = append(cmd, "-f")
		}

		if label != "" {
			cmd = append(cmd, "-L", q(label))
		}
	}

	for _, opt := range options {
		cmd = append(cmd, q(opt))
	}

	return strings.Join(append(cmd, `-- "$d"`), " ")
}

// EnsureFilesystem ensures dev holds a filesystem of type fsType.
//
// Matching filesystems are preserved with only their label updated; other
// signatures return ErrFormatted unless overwrite is true.
//
// Example FormatResult:
//
//	FormatResult{Formatted: true, UUID: "550e8400-e29b-41d4-a716-446655440000"}
func (c *Client) EnsureFilesystem(
	ctx context.Context,
	dev string,
	fsType string,
	label string,
	options []string,
	overwrite bool,
) (*FormatResult, error) {
	info, err := c.DeviceInfo(ctx, dev)
	if err != nil {
		return nil, err
	}
	defer c.lock("fs:" + info.Path)()

	switch existing := info.Probe["TYPE"]; {
	case existing == fsType && !overwrite:
		if label != "" && info.Probe["LABEL"] != label {
			if err := c.SetFilesystemLabel(ctx, info.Path, fsType, label); err != nil {
				return nil, err
			}
		}

		return c.filesystemResult(ctx, dev, false)
	case info.Signature() != "" && !overwrite:
		what := info.Signature()
		if existing != "" {
			what = existing + " file system"
			if existingLabel := info.Probe["LABEL"]; existingLabel != "" {
				what += fmt.Sprintf(" labelled %q", existingLabel)
			}
		}

		slog.WarnContext(ctx, "refusing to format non-empty device", "dev", dev, "existing", what)

		return nil, fmt.Errorf(
			"%s already holds a %s: %w. Refusing to format it: set type to match it to use it "+
				"as it is, or set overwrite to erase it",
			dev,
			what,
			ErrFormatted,
		)
	}

	lines := []string{shellSetE, "d=" + q(info.Path)}
	if overwrite {
		lines = append(lines, `wipefs -a -q -- "$d"`)
	}

	lines = append(
		lines,
		mkfsCommand(fsType, label, options, overwrite)+" </dev/null",
		"if command -v udevadm >/dev/null 2>&1; then udevadm settle || true; fi",
	)
	if _, err := c.exec(ctx, script(lines...), nil); err != nil {
		return nil, wrap(err, "format", dev)
	}

	return c.filesystemResult(ctx, dev, true)
}

func (c *Client) filesystemResult(
	ctx context.Context,
	dev string,
	formatted bool,
) (*FormatResult, error) {
	info, err := c.DeviceInfo(ctx, dev)
	if err != nil {
		return nil, err
	}

	return &FormatResult{
		Formatted: formatted,
		UUID:      info.Probe["UUID"],
		Label:     info.Probe["LABEL"],
		Size:      info.Size,
	}, nil
}

// SetFilesystemLabel updates the volume label of the filesystem on dev.
//
// Dispatches to e2label, xfs_admin, btrfs, fatlabel, or swaplabel based on
// fsType.
//
// Example arguments:
//
//	"/dev/sdb1", "ext4", "data"
func (c *Client) SetFilesystemLabel(ctx context.Context, dev, fsType, label string) error {
	var cmd string
	switch filesystemType(fsType) {
	case fsExt2, fsExt3, fsExt4:
		cmd = `e2label "$d" "$l"`
	case fsXFS:
		cmd = `xfs_admin -L "$l" "$d"`
	case fsBtrfs:
		cmd = `btrfs filesystem label "$d" "$l"`
	case fsVFAT:
		cmd = `fatlabel "$d" "$l"`
	case fsSwap:
		cmd = `swaplabel -L "$l" "$d"`
	default:
		slog.WarnContext(ctx, "unsupported filesystem for label", "dev", dev, "fs_type", fsType)

		return fmt.Errorf("set label of %s: %w %q", dev, errUnsupportedFS, fsType)
	}

	_, err := c.exec(ctx, script(shellSetE, "d="+q(dev), "l="+q(label), cmd), nil)

	return wrap(err, "set label of", dev)
}

// GrowFilesystem expands the filesystem on dev to fill its block device.
//
// XFS and Btrfs filesystems require an active mount point; ext2, ext3, and
// ext4 resize directly via resize2fs.
//
// Example arguments:
//
//	"/dev/sdb1", "ext4"
func (c *Client) GrowFilesystem(ctx context.Context, dev, fsType string) error {
	var cmd string
	switch filesystemType(fsType) {
	case fsExt2, fsExt3, fsExt4:
		cmd = `resize2fs "$d"`
	case fsXFS, fsBtrfs:
		grow := `xfs_growfs "$mp"`
		if filesystemType(fsType) == fsBtrfs {
			grow = `btrfs filesystem resize max "$mp"`
		}

		cmd = script(
			`mp=$(findmnt -n -o TARGET --source "$d" | head -n 1)`,
			`[ -n "$mp" ] || { echo "$d must be mounted to grow its `+
				fsType+` file system" >&2; exit 1; }`,
			grow,
		)
	case fsVFAT, fsSwap:
		slog.WarnContext(ctx, "filesystem cannot be grown", "dev", dev, "fs_type", fsType)

		return fmt.Errorf("grow %s: %s: %w", dev, fsType, errUnscalableFS)
	default:
		slog.WarnContext(ctx, "filesystem cannot be grown", "dev", dev, "fs_type", fsType)

		return fmt.Errorf("grow %s: %s: %w", dev, fsType, errUnscalableFS)
	}

	_, err := c.exec(ctx, script(shellSetE, "d=$(readlink -f -- "+q(dev)+")", cmd), nil)

	return wrap(err, "grow file system on", dev)
}
