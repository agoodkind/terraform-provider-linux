package system

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

	errUnexpectedSHA256      = errors.New("unexpected sha256sum output")
	errUnsupportedArchiveFmt = errors.New("unsupported archive format")
	errUnknownArchiveFmt     = errors.New("unknown archive format, set it explicitly")
	errInvalidGzName         = errors.New("the name of a gz file must end with .gz")
	errNoFilesToExtract      = errors.New("no file to extract")
	errInvalidRelativePath   = errors.New("invalid relative path")
)

// Download fetches url into filePath on the host and returns its SHA-256 hex
// digest.
//
// The file is downloaded with curl or wget, optionally verified against
// wantSHA256, and moved into place atomically with mode defaulting to 0644.
//
// Example return value on success:
//
//	"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", nil
func (c *Client) Download(
	ctx context.Context,
	url string,
	filePath string,
	wantSHA256 string,
	attrs Attributes,
	createParents bool,
) (string, error) {
	if attrs.Mode == "" {
		attrs.Mode = defaultFileMode
	}

	lines := []string{
		shellSetE,
		"p=" + q(filePath),
		"d=" + q(path.Dir(filePath)),
		"url=" + q(url),
		"want=" + q(wantSHA256),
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
		`if command -v curl >/dev/null 2>&1; then`,
		`  curl --fail --silent --show-error --location --retry 3 --output "$tmp" --url "$url"`,
		`elif command -v wget >/dev/null 2>&1; then`,
		`  wget -q -O "$tmp" -- "$url"`,
		`else`,
		`  echo "downloading needs curl or wget on the host" >&2`,
		`  exit 1`,
		`fi`,
		`sum=$(sha256sum < "$tmp")`,
		`sum=${sum%% *}`,
		`if [ -n "$want" ] && [ "$sum" != "$want" ]; then`,
		`  echo "checksum mismatch: the downloaded file has the SHA-256 digest `+
			`$sum, expected $want" >&2`,
		`  exit 1`,
		`fi`,
	)
	lines = append(lines, attrs.commands(`"$tmp"`)...)
	lines = append(lines, `mv -f -- "$tmp" "$p"`, "trap - EXIT", `echo "$sum"`)
	out, err := c.exec(ctx, script(lines...), nil)
	if err != nil {
		return "", wrap(err, "download "+url+" to", filePath)
	}

	sum := strings.TrimSpace(string(out))
	if !sha256Pattern.MatchString(sum) {
		slog.WarnContext(ctx, "unexpected sha256sum output", "url", url, "path", filePath)

		return "", fmt.Errorf("download %s to %s: %w %q", url, filePath, errUnexpectedSHA256, out)
	}

	return sum, nil
}

// Archive formats supported by ExtractArchive.
const (
	FormatTar    = "tar"
	FormatTarGz  = "tar.gz"
	FormatTarBz2 = "tar.bz2"
	FormatTarXz  = "tar.xz"
	FormatZip    = "zip"
	FormatGz     = "gz"
)

// ArchiveFormats lists the supported archive formats.
var ArchiveFormats = []string{
	FormatTar,
	FormatTarGz,
	FormatTarBz2,
	FormatTarXz,
	FormatZip,
	FormatGz,
}

// archiveExtensions maps file name suffixes to formats. Longer suffixes
// come first, so that .tar.gz is not taken for .gz.
var archiveExtensions = []struct{ suffix, format string }{
	{".tar.gz", FormatTarGz},
	{".tgz", FormatTarGz},
	{".tar.bz2", FormatTarBz2},
	{".tbz2", FormatTarBz2},
	{".tbz", FormatTarBz2},
	{".tar.xz", FormatTarXz},
	{".txz", FormatTarXz},
	{".tar", FormatTar},
	{".zip", FormatZip},
	{".gz", FormatGz},
}

// ArchiveFormat infers the archive format of filePath from its filename.
//
// Multi-part suffixes such as ".tar.gz" are checked before ".gz", and
// unrecognized filenames return an empty string and false.
//
// Example result for "/tmp/app.tar.gz":
//
//	"tar.gz", true
func ArchiveFormat(filePath string) (string, bool) {
	name := strings.ToLower(path.Base(filePath))

	for _, ext := range archiveExtensions {
		if strings.HasSuffix(name, ext.suffix) && len(name) > len(ext.suffix) {
			return ext.format, true
		}
	}

	return "", false
}

// extractCommand returns the command extracting the archive "$src" into
// the current directory. Archive owners are not restored: extracted files
// belong to the user running the command. A gz file is decompressed into
// gzName.
func extractCommand(format, gzName string) (string, error) {
	switch format {
	case FormatTar:
		return `tar -xo -f "$src"`, nil
	case FormatTarGz:
		return `tar -xzo -f "$src"`, nil
	case FormatTarBz2:
		return `tar -xjo -f "$src"`, nil
	case FormatTarXz:
		return `tar -xJo -f "$src"`, nil
	case FormatZip:
		return `unzip -q -o "$src"`, nil
	case FormatGz:
		// Decompress a copy: gzip -d would delete the source.
		return `gzip -dc < "$src" > ` + q(gzName), nil
	}

	slog.Warn("unsupported archive format", "format", format)

	return "", fmt.Errorf("%w %q", errUnsupportedArchiveFmt, format)
}

// ExtractArchive unpacks src into dest and returns sorted relative paths.
//
// Leading path components are removed according to stripComponents, and
// existing files in dest are replaced atomically by renaming.
//
// Example return value:
//
//	["bin/app", "share/readme.txt"], nil
func (c *Client) ExtractArchive(
	ctx context.Context,
	src string,
	format string,
	dest string,
	stripComponents int,
) ([]string, error) {
	if format == "" {
		detected, ok := ArchiveFormat(src)
		if !ok {
			slog.WarnContext(ctx, "unknown archive format", "src", src)

			return nil, fmt.Errorf("extract %s: %w", src, errUnknownArchiveFmt)
		}

		format = detected
	}

	// The file in a gz archive is named after the archive.
	gzName := path.Base(src)
	if format == FormatGz {
		if gzName = strings.TrimSuffix(gzName, ".gz"); gzName == path.Base(src) {
			slog.WarnContext(ctx, "invalid gz archive filename", "src", src)

			return nil, fmt.Errorf("extract %s: %w", src, errInvalidGzName)
		}
	}

	extract, err := extractCommand(format, gzName)
	if err != nil {
		return nil, wrap(err, "extract", src)
	}

	// Each file is moved to its place: mv over an existing file is a
	// rename, which works even when the file is a running program.
	const move = `dest=$1 strip=$2
shift 2
for f; do
  rel=${f#./}
  i=0
  while [ "$i" -lt "$strip" ]; do
    case $rel in
      */*) rel=${rel#*/} ;;
      *) rel= ; break ;;
    esac
    i=$((i + 1))
  done
  [ -n "$rel" ] || continue
  case $rel in */*) mkdir -p -- "$dest/${rel%/*}" ;; esac
  if [ -d "$dest/$rel" ] && [ ! -L "$dest/$rel" ]; then
    echo "$dest/$rel is a directory" >&2
    exit 1
  fi
  mv -f -- "$f" "$dest/$rel"
  printf '%s\0' "$rel"
done`

	out, err := c.exec(
		ctx,
		script(
			shellSetE,
			"src="+q(src),
			"dest="+q(dest),
			fmt.Sprintf(
				`[ -f "$src" ] || { echo "$src is not a file" >&2; exit %d; }`,
				exitNotFound,
			),
			`mkdir -p -- "$dest"`,
			`tmp=$(mktemp -d "$dest/.terraform-provider-linux.XXXXXX")`,
			`trap 'rm -rf -- "$tmp"' EXIT`,
			`cd "$tmp"`,
			extract,
			"find . ! -type d -exec sh -c "+q(move)+" sh \"$dest\" "+strconv.Itoa(
				stripComponents,
			)+" {} +",
		),
		nil,
	)
	if err != nil {
		return nil, wrap(err, "extract", src)
	}

	files := splitNul(out)
	if len(files) == 0 {
		slog.WarnContext(
			ctx,
			"archive produced no files",
			"src",
			src,
			"strip_components",
			stripComponents,
		)

		return nil, fmt.Errorf(
			"extract %s: %w (strip_components = %d)",
			src,
			errNoFilesToExtract,
			stripComponents,
		)
	}

	return files, nil
}

// splitNul splits NUL-terminated strings, dropping duplicates, and sorts
// them.
func splitNul(out []byte) []string {
	seen := map[string]bool{}
	var list []string

	for part := range bytes.SplitSeq(out, []byte{0}) {
		if entry := string(part); entry != "" && !seen[entry] {
			seen[entry] = true
			list = append(list, entry)
		}
	}

	slices.Sort(list)

	return list
}

// checkRelative reports whether rel is a path the provider may manage
// under a directory: relative, canonical and inside it.
func checkRelative(rel string) error {
	if rel == "" || path.IsAbs(rel) || path.Clean(rel) != rel || rel == ".." ||
		strings.HasPrefix(rel, "../") {
		slog.Warn("invalid relative path", "path", rel)

		return fmt.Errorf("%w %q", errInvalidRelativePath, rel)
	}

	return nil
}

// MissingFiles returns the subset of files under dir that do not exist.
//
// If dir itself does not exist, MissingFiles returns files unchanged.
//
// Example return value when "bin/app" is missing:
//
//	["bin/app"], nil
func (c *Client) MissingFiles(ctx context.Context, dir string, files []string) ([]string, error) {
	lines := []string{fmt.Sprintf("cd %s 2>/dev/null || exit %d", q(dir), exitNotFound)}

	for _, rel := range files {
		if err := checkRelative(rel); err != nil {
			return nil, wrap(err, "check files in", dir)
		}

		lines = append(
			lines,
			fmt.Sprintf("[ -e %[1]s ] || [ -L %[1]s ] || printf '%%s\\0' %[1]s", q(rel)),
		)
	}

	out, err := c.exec(ctx, script(lines...), nil)
	if IsNotExist(err) {
		return files, nil
	}

	if err != nil {
		return nil, wrap(err, "check files in", dir)
	}

	return splitNul(out), nil
}

// RemoveFiles deletes files relative to dir and prunes empty child dirs.
//
// Parent directories are removed deepest-first while leaving dir itself
// intact.
//
// Example arguments:
//
//	"/opt/app", ["bin/app", "share/readme.txt"]
func (c *Client) RemoveFiles(ctx context.Context, dir string, files []string) error {
	if err := CheckPath(dir); err != nil {
		return wrap(err, "remove files in", dir)
	}

	dirs := map[string]bool{}
	lines := []string{"cd " + q(dir) + " 2>/dev/null || exit 0"}

	for _, rel := range files {
		if err := checkRelative(rel); err != nil {
			return wrap(err, "remove files in", dir)
		}

		lines = append(lines, "rm -f -- "+q(rel))
		for parent := path.Dir(rel); parent != "."; parent = path.Dir(parent) {
			dirs[parent] = true
		}
	}

	// Deepest directories first.
	ordered := make([]string, 0, len(dirs))
	for parent := range dirs {
		ordered = append(ordered, parent)
	}

	slices.SortFunc(
		ordered,
		func(left, right string) int {
			if cmpDepth := cmp.Compare(
				strings.Count(right, "/"),
				strings.Count(left, "/"),
			); cmpDepth != 0 {
				return cmpDepth
			}

			return cmp.Compare(left, right)
		},
	)

	for _, parent := range ordered {
		lines = append(lines, "rmdir -- "+q(parent)+" 2>/dev/null || true")
	}

	_, err := c.exec(ctx, script(lines...), nil)

	return wrap(err, "remove files in", dir)
}
