// Package textedit edits the content of text files line by line: single
// lines in the manner of Ansible's lineinfile, blocks between marker lines
// like blockinfile, and crontab entries.
package textedit

import (
	"regexp"
	"slices"
	"strings"
)

// lines is the content of a file split into lines without terminators.
type lines struct {
	items []string
	// eol tells whether the last line ended with a newline.
	eol bool
}

func split(content string) *lines {
	if content == "" {
		return &lines{eol: true}
	}

	items := strings.Split(content, "\n")
	eol := items[len(items)-1] == ""
	if eol {
		items = items[:len(items)-1]
	}

	return &lines{items: items, eol: eol}
}

func (l *lines) String() string {
	if len(l.items) == 0 {
		return ""
	}

	s := strings.Join(l.items, "\n")
	if l.eol {
		s += "\n"
	}

	return s
}

func (l *lines) insert(idx int, items ...string) {
	if idx == len(l.items) {
		// Appending: the previous last line needs its newline back.
		l.eol = true
	}

	l.items = append(l.items[:idx], append(items, l.items[idx:]...)...)
}

func (l *lines) index(line string) int {
	for i, item := range l.items {
		if item == line {
			return i
		}
	}

	return -1
}

func (l *lines) firstMatch(re *regexp.Regexp) int {
	for i, item := range l.items {
		if re.MatchString(item) {
			return i
		}
	}

	return -1
}

func (l *lines) lastMatch(re *regexp.Regexp) int {
	for i, item := range slices.Backward(l.items) {
		if re.MatchString(item) {
			return i
		}
	}

	return -1
}

// Position tells where to insert new lines. The zero value appends them.
type Position struct {
	// After inserts after the last line matching it.
	After *regexp.Regexp
	// Before inserts before the first line matching it. It takes precedence
	// over After.
	Before *regexp.Regexp
}

// index returns where to insert in doc: the end when nothing matches.
func (p Position) index(doc *lines) int {
	if p.Before != nil {
		if i := doc.firstMatch(p.Before); i >= 0 {
			return i
		}
	}

	if p.After != nil {
		if i := doc.lastMatch(p.After); i >= 0 {
			return i + 1
		}
	}

	return len(doc.items)
}

// Line describes a line that must be present in a file.
type Line struct {
	Line string
	// Match, when set, selects the line to replace: the last one matching.
	// It should match Line too, so that a replaced line is found again.
	Match *regexp.Regexp
	// Position tells where to insert Line when no line matches Match.
	Position Position
}

// Present reports whether content contains the configured line.
//
// When Match is set, the last matching line must equal Line; otherwise any
// line in content may equal Line.
//
// Example result for Line{Line: "a=1"} on "a=1\nb=2\n":
//
//	true
func (s Line) Present(content string) bool {
	doc := split(content)
	if s.Match != nil {
		if i := doc.lastMatch(s.Match); i >= 0 {
			return doc.items[i] == s.Line
		}
	}

	return doc.index(s.Line) >= 0
}

// Ensure returns content with s.Line present.
//
// When Match matches an existing line, the last match is replaced;
// otherwise s.Line is inserted using Position when not already present.
//
// Example input and output for Line{Line: "a=2"}:
//
//	"a=1\n" -> "a=1\na=2\n"
func (s Line) Ensure(content string) string {
	doc := split(content)
	if s.Match != nil {
		if i := doc.lastMatch(s.Match); i >= 0 {
			doc.items[i] = s.Line

			return doc.String()
		}
	}

	if doc.index(s.Line) >= 0 {
		return content
	}

	doc.insert(s.Position.index(doc), s.Line)

	return doc.String()
}

// Remove returns content without any lines equal to s.Line.
//
// All other lines and the trailing newline convention are preserved.
//
// Example input and output for Line{Line: "b=2"}:
//
//	"a=1\nb=2\n" -> "a=1\n"
func (s Line) Remove(content string) string {
	return RemoveLines(
		content,
		func(line string) bool {
			return line == s.Line
		},
	)
}

// RemoveLines returns content without lines for which drop returns true.
//
// Remaining lines keep their original order and trailing newline state.
//
// Example input and output when dropping "b":
//
//	"a\nb\nc\n" -> "a\nc\n"
func RemoveLines(content string, drop func(string) bool) string {
	doc := split(content)

	kept := doc.items[:0]
	for _, item := range doc.items {
		if !drop(item) {
			kept = append(kept, item)
		}
	}

	doc.items = kept

	return doc.String()
}

// Block is a group of lines kept between two marker lines.
type Block struct {
	Begin string
	End   string
	// Content is the text between the markers.
	Content string
	// Position tells where to insert the block when the markers are absent.
	Position Position
}

// Find returns the text between Begin and End markers and whether they
// exist.
//
// When either marker is missing, Find returns an empty string and false.
//
// Example result for "# BEGIN\nx=1\n# END\n":
//
//	"x=1\n", true
func (b Block) Find(content string) (string, bool) {
	doc := split(content)
	begin, end := b.find(doc)
	if begin < 0 {
		return "", false
	}

	inner := &lines{items: doc.items[begin+1 : end], eol: true}

	return inner.String(), true
}

// Ensure returns content with the marked block set to b.Content.
//
// An existing block is replaced in place; a missing block is inserted at
// b.Position.
//
// Example output block:
//
//	# BEGIN
//	x=1
//	# END
func (b Block) Ensure(content string) string {
	doc := split(content)
	block := append([]string{b.Begin}, split(b.Content).items...)
	block = append(block, b.End)
	if begin, end := b.find(doc); begin >= 0 {
		doc.items = append(doc.items[:begin], append(block, doc.items[end+1:]...)...)

		return doc.String()
	}

	doc.insert(b.Position.index(doc), block...)

	return doc.String()
}

// Remove returns content without the block and its marker lines.
//
// When the markers are absent, content is returned unchanged.
//
// Example input and output:
//
//	"keep\n# BEGIN\nx=1\n# END\n" -> "keep\n"
func (b Block) Remove(content string) string {
	doc := split(content)
	begin, end := b.find(doc)
	if begin < 0 {
		return content
	}

	doc.items = append(doc.items[:begin], doc.items[end+1:]...)

	return doc.String()
}

// find returns the indexes of the markers, or -1.
func (b Block) find(doc *lines) (int, int) {
	begin := doc.index(b.Begin)
	if begin < 0 {
		return -1, -1
	}

	for i := begin + 1; i < len(doc.items); i++ {
		if doc.items[i] == b.End {
			return begin, i
		}
	}

	return -1, -1
}

// SameText reports whether two strings match after stripping one trailing
// newline.
//
// Internal newlines and whitespace remain significant.
//
// Example inputs:
//
//	"alpha\nbeta\n", "alpha\nbeta"
//
// Result:
//
//	true
func SameText(a, b string) bool {
	return strings.TrimSuffix(a, "\n") == strings.TrimSuffix(b, "\n")
}
