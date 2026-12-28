// Package patch applies unified diffs to the content of a single file.
//
// Hunks must match exactly (no fuzz), but may be found away from the line
// numbers they announce, the way patch(1) handles offsets. Applying in
// reverse undoes a patch, which also tells whether a patch is applied.
package patch

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
)

var (
	errMultipleFiles   = errors.New("the diff touches more than one file")
	errNoHunk          = errors.New("no hunk found: expected a unified diff (diff -u)")
	errMalformedHeader = errors.New("malformed header")
	errUnexpectedLine  = errors.New("unexpected line")
	errTooManyLines    = errors.New("more lines than announced in the header")
	errTooFewLines     = errors.New("fewer lines than announced in the header")
	errHunkMismatch    = errors.New("hunk does not match")
)

// Patch is a parsed unified diff touching a single file.
type Patch struct {
	Hunks []Hunk
}

// Hunk is a contiguous change. Lines keep their line terminator, except a
// last line marked "\ No newline at end of file".
type Hunk struct {
	OldStart int
	NewStart int
	Old      []string
	New      []string
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// Parse reads a unified diff into a Patch containing one or more hunks.
//
// File headers outside hunks are ignored, and diffs modifying more than one
// file return an error.
//
// Example input diff:
//
//	--- a/file.txt
//	+++ b/file.txt
//	@@ -1,2 +1,2 @@
//	-old
//	+new
//	 keep
func Parse(diff string) (*Patch, error) {
	lines := splitLines(diff)
	parsed := &Patch{}
	files := 0

	for idx := 0; idx < len(lines); {
		line := lines[idx]
		switch {
		case strings.HasPrefix(
			line,
			"--- ",
		) && idx+1 < len(lines) && strings.HasPrefix(lines[idx+1], "+++ "):
			files++
			if files > 1 {
				return nil, errMultipleFiles
			}

			idx += 2
		case strings.HasPrefix(line, "@@ "):
			hunk, consumed, err := parseHunk(lines[idx:])
			if err != nil {
				slog.Warn("failed to parse patch hunk", "hunk", len(parsed.Hunks)+1, "error", err)

				return nil, fmt.Errorf("hunk #%d: %w", len(parsed.Hunks)+1, err)
			}

			parsed.Hunks = append(parsed.Hunks, hunk)
			idx += consumed
		default:
			idx++
		}
	}

	if len(parsed.Hunks) == 0 {
		return nil, errNoHunk
	}

	return parsed, nil
}

func parseHunk(lines []string) (Hunk, int, error) {
	match := hunkHeader.FindStringSubmatch(lines[0])
	if match == nil {
		slog.Warn("malformed patch hunk header", "header", strings.TrimRight(lines[0], "\r\n"))

		return Hunk{}, 0, fmt.Errorf(
			"%w %q",
			errMalformedHeader,
			strings.TrimRight(lines[0], "\r\n"),
		)
	}

	hunk := Hunk{OldStart: atoi(match[1]), NewStart: atoi(match[3])}
	oldCount, newCount := 1, 1
	if match[2] != "" {
		oldCount = atoi(match[2])
	}

	if match[4] != "" {
		newCount = atoi(match[4])
	}

	// lastOld and lastNew tell which blocks the previous line went to, for
	// the "\ No newline at end of file" marker.
	var lastOld, lastNew bool

	consumed := 1
	for ; consumed < len(lines); consumed++ {
		line := lines[consumed]
		if strings.HasPrefix(line, `\`) {
			if lastOld {
				hunk.Old[len(hunk.Old)-1] = strings.TrimSuffix(hunk.Old[len(hunk.Old)-1], "\n")
			}

			if lastNew {
				hunk.New[len(hunk.New)-1] = strings.TrimSuffix(hunk.New[len(hunk.New)-1], "\n")
			}

			lastOld, lastNew = false, false

			continue
		}

		if len(hunk.Old) == oldCount && len(hunk.New) == newCount {
			break
		}

		var text string
		var opcode byte = ' '
		if line != "\n" && line != "\r\n" {
			// Editors often strip the space of empty context lines.
			opcode, text = line[0], line[1:]
		} else {
			text = line
		}

		// Every line ends with a newline unless marked otherwise, even the
		// last line of a diff that lacks one.
		text = strings.TrimSuffix(text, "\n") + "\n"

		switch opcode {
		case ' ':
			hunk.Old = append(hunk.Old, text)
			hunk.New = append(hunk.New, text)
			lastOld, lastNew = true, true
		case '-':
			hunk.Old = append(hunk.Old, text)
			lastOld, lastNew = true, false
		case '+':
			hunk.New = append(hunk.New, text)
			lastOld, lastNew = false, true
		default:
			slog.Warn("unexpected line in patch hunk", "line", strings.TrimRight(line, "\r\n"))

			return Hunk{}, 0, fmt.Errorf(
				"%w %q",
				errUnexpectedLine,
				strings.TrimRight(line, "\r\n"),
			)
		}

		if len(hunk.Old) > oldCount || len(hunk.New) > newCount {
			return Hunk{}, 0, errTooManyLines
		}
	}

	if len(hunk.Old) != oldCount || len(hunk.New) != newCount {
		return Hunk{}, 0, errTooFewLines
	}

	return hunk, consumed, nil
}

// Apply transforms content by applying or reverting every hunk in parsed.
//
// When reverse is true, Apply replaces each hunk's new lines with its old
// lines. An unmatched hunk returns an error.
//
// Example input and output:
//
//	"old\nkeep\n" -> "new\nkeep\n"
func Apply(content string, parsed *Patch, reverse bool) (string, error) {
	lines := splitLines(content)
	var out []string
	pos := 0    // lines before pos have been copied to out
	offset := 0 // shift between announced and actual positions so far

	for idx, hunk := range parsed.Hunks {
		from, replacement, start := hunk.Old, hunk.New, hunk.OldStart
		if reverse {
			from, replacement, start = hunk.New, hunk.Old, hunk.NewStart
		}

		// A hunk without old lines inserts after line start; otherwise its
		// first line is line start.
		expected := start
		if len(from) > 0 {
			expected--
		}

		found := find(lines, from, expected+offset, pos)
		if found < 0 {
			slog.Warn("patch hunk did not match", "hunk", idx+1, "line", start)

			return "", fmt.Errorf("hunk #%d (line %d): %w", idx+1, start, errHunkMismatch)
		}

		offset = found - expected
		out = append(out, lines[pos:found]...)
		out = append(out, replacement...)
		pos = found + len(from)
	}

	out = append(out, lines[pos:]...)

	return strings.Join(out, ""), nil
}

// Status describes how a patch relates to some content.
type Status int

const (
	// Conflict means the patch can neither be applied nor reverted.
	Conflict Status = iota
	// Applied means the content already contains the patch.
	Applied
	// Applicable means the patch can be applied to the content.
	Applicable
)

// Check reports whether parsed is applied, applicable, or conflicting.
//
// Check tries reverting parsed first to detect Applied, then tries applying
// parsed to detect Applicable, and otherwise returns Conflict.
//
// Example result when parsed matches content:
//
//	Applicable
func Check(content string, parsed *Patch) Status {
	if _, err := Apply(content, parsed, true); err == nil {
		return Applied
	}

	if _, err := Apply(content, parsed, false); err == nil {
		return Applicable
	}

	return Conflict
}

// find returns the index of block in lines closest to want, not before
// first, or -1.
func find(lines, block []string, want, first int) int {
	last := len(lines) - len(block)
	if last < first {
		return -1
	}

	want = max(first, min(want, last))

	for delta := 0; ; delta++ {
		before, after := want-delta, want+delta
		if before < first && after > last {
			return -1
		}

		if after <= last && matches(lines[after:], block) {
			return after
		}

		if delta > 0 && before >= first && matches(lines[before:], block) {
			return before
		}
	}
}

func matches(lines, block []string) bool {
	for i, line := range block {
		if lines[i] != line {
			return false
		}
	}

	return true
}

// splitLines splits s after each newline.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}

	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	return lines
}

func atoi(s string) int {
	val, _ := strconv.Atoi(s)

	return val
}
