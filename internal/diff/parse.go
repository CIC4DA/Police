package diff

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ErrCombinedDiff is returned for combined ("--cc") diffs of merge commits.
// Their hunk headers carry one range per parent, so the two-range shape this
// parser expects does not fit them.
var ErrCombinedDiff = errors.New("diff: combined merge diff (--cc) is not supported")

// parseHunkHeader reads a hunk header line and fills in the four
// numbers and section text. The returned hunk has no lines yet;
// Parse fills those in.
// A range may leave out its count, as in "@@ -1 +1 @@", which means one line.
func parseHunkHeader(line string) (Hunk, error) {
	// Combined diffs start with "@@@" and hold one old range per parent.
	if strings.HasPrefix(line, "@@@") {
		return Hunk{}, ErrCombinedDiff
	}

	rest, ok := strings.CutPrefix(line, "@@ ")
	if !ok {
		return Hunk{}, fmt.Errorf("hunk header does not start with %q: %q", "@@ ", line)
	}

	// The ranges end at the next " @@". Anything after it is the section.
	// Index, not LastIndex: the section itself may contain "@@".
	end := strings.Index(rest, " @@")
	if end < 0 {
		return Hunk{}, fmt.Errorf("hunk header has no closing %q: %q", "@@", line)
	}
	ranges, section := rest[:end], rest[end+len(" @@"):]

	oldRange, newRange, ok := strings.Cut(ranges, " ")
	if !ok {
		return Hunk{}, fmt.Errorf("hunk header needs two ranges, got %q: %q", ranges, line)
	}

	var h Hunk
	var err error
	if h.OldStart, h.OldLines, err = parseRange(oldRange, '-'); err != nil {
		return Hunk{}, fmt.Errorf("hunk header %q: old range: %w", line, err)
	}
	if h.NewStart, h.NewLines, err = parseRange(newRange, '+'); err != nil {
		return Hunk{}, fmt.Errorf("hunk header %q: new range: %w", line, err)
	}

	// git writes " @@ section"; with no section the line ends right after "@@"
	h.Section = strings.TrimPrefix(section, " ")
	return h, nil
}

// parseRange reads one side of a hunk header, e.g. "-12,7" or "+1".
// sign is the byte the range must start with: '-' for old, '+' for new.
func parseRange(s string, sign byte) (start, count int, err error) {
	if len(s) == 0 || s[0] != sign {
		return 0, 0, fmt.Errorf("expected %q to start with %q", s, string(sign))
	}
	s = s[1:]

	startStr, countStr, hasCount := strings.Cut(s, ",")
	if start, err = strconv.Atoi(startStr); err != nil {
		return 0, 0, fmt.Errorf("bad start %q: %w", startStr, err)
	}

	// No comma means a one-line range: "@@ -1 +1 @@"
	count = 1
	if hasCount {
		if count, err = strconv.Atoi(countStr); err != nil {
			return 0, 0, fmt.Errorf("bad count %q: %w", countStr, err)
		}
	}
	if start < 0 || count < 0 {
		return 0, 0, fmt.Errorf("negative numbers in %q", s)
	}

	return start, count, nil
}

// parsePath reads one path from a file header line, with the line's marker already cut off:
//
//	"--- a/main.go"           -> parsePath("a/main.go", "a/")
//	"+++ /dev/null"           -> parsePath("/dev/null", "b/")
//	"rename from old name.go" -> parsePath("old name.go", "")
//
// It returns "" for /dev/null, the missing side of a new or deleted file.
// prefix is the "a/" or "b/" that git puts in front of the path; "rename
// from" and "rename to" lines have none, so they pass "".
func parsePath(s, prefix string) (string, error) {
	// git ends a "---"/"+++" path that contains a space with a tab, so the path stops at the first tab.
	// A tab inside a path is always quoted as "\t", so a raw tab can only be that end marker.
	s, _, _ = strings.Cut(s, "\t")

	if s == "/dev/null" {
		return "", nil
	}

	// git quotes a path with unusual chars in C style, writing non-ASCII
	// bytes as octal escapes: "a/caf\303\251.go". The quotes go around the prefix too,
	// so unquote first and cut the prefix after. Go's string escapes include all of
	// git's, so strconv.Unquote does the work.
	if strings.HasPrefix(s, `"`) {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return "", fmt.Errorf("bad quoted path %s: %w", s, err)
		}
		s = unquoted
	}

	path, ok := strings.CutPrefix(s, prefix)
	if !ok {
		// Seen when git config sets diff.noprefix or diff.mnemonicPrefix.
		return "", fmt.Errorf("path %q does not start with %q", s, prefix)
	}
	if path == "" {
		return "", fmt.Errorf("empty path in %q", s)
	}
	return path, nil
}

// diffGitPath reads the path from a "diff --git" line, with "diff --git "
// already cut off: "a/main.go b/main.go" gives "main.go". Parse needs it only
// for a file section with no "---"/"+++" lines (a mode-only change, a binary
// file, a new or deleted empty file), and in all of those both paths are the
// same. A rename has different paths, but its "rename from"/"rename to" lines
// give them.
//
// git doesn't quote spaces, so "a/my file b/my file" can't be split at a
// space. With both paths the same, though, both halves are the same length,
// so the line can be split in the middle. That works for quoted paths too.
func diffGitPath(rest string) (string, error) {
	// rest is "a/" + path + " b/" + path: an odd length, with the space
	// between the halves exactly in the middle.
	mid := len(rest) / 2
	if len(rest)%2 == 0 || rest[mid] != ' ' {
		return "", fmt.Errorf("diff --git line %q can't be split into two equal paths", rest)
	}

	oldPath, err := parsePath(rest[:mid], "a/")
	if err != nil {
		return "", fmt.Errorf("diff --git line %q: %w", rest, err)
	}
	newPath, err := parsePath(rest[mid+1:], "b/")
	if err != nil {
		return "", fmt.Errorf("diff --git line %q: %w", rest, err)
	}
	if oldPath != newPath {
		return "", fmt.Errorf("diff --git line %q has two different paths", rest)
	}
	return oldPath, nil
}

// maxLineSize is the longest line Parse accepts. bufio.Scanner stops at
// 64 KiB by default, and a minified file can put megabytes on one line.
const maxLineSize = 16 << 20 // 16 MiB

// Parse reads the output of "git diff" and returns one FileDiff per file,
// in the order the diff lists them.
//
// Lines before the first "diff --git" line, such as the commit message that
// "git show" prints, are skipped. A combined diff of a merge commit returns
// ErrCombinedDiff; any other error says which line of the input it is about.
func Parse(r io.Reader) ([]FileDiff, error) {
	var p parser // every field starts at its zero value, which is what Parse needs

	sc := bufio.NewScanner(r)
	// nil lets the scanner make its first buffer itself; it then grows it as
	// needed, up to maxLineSize.
	sc.Buffer(nil, maxLineSize)

	for sc.Scan() {
		p.lineNo++

		// Text is the line without its line ending. The scanner's default
		// split function, bufio.ScanLines, cuts "\r\n" as well as "\n", so a
		// file with Windows line endings needs no extra work.
		if err := p.parseLine(sc.Text()); err != nil {
			// A combined diff is about the whole input, not one line, and
			// ErrCombinedDiff's text already starts with "diff:".
			if errors.Is(err, ErrCombinedDiff) {
				return nil, err
			}
			return nil, fmt.Errorf("diff: line %d: %w", p.lineNo, err)
		}
	}
	// Scan returns false both at the end of the input and on an error. Err
	// tells them apart: it is nil at the end.
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("diff: line %d: %w", p.lineNo+1, err)
	}

	if p.hunk != nil {
		return nil, fmt.Errorf("diff: line %d: input ends inside a hunk that needs %d more old and %d more new lines",
			p.lineNo, p.oldRem, p.newRem)
	}
	if err := p.endFile(); err != nil {
		return nil, fmt.Errorf("diff: line %d: %w", p.lineNo, err)
	}
	return p.files, nil
}

// parser holds what Parse knows between one line and the next.
type parser struct {
	lineNo int        // the line being read, counting from 1
	files  []FileDiff // the files read so far

	file *fileSection // the file being read; nil before the first "diff --git"

	hunk           *Hunk // the hunk being read; nil between hunks
	oldRem, newRem int   // how many old and new lines the hunk still needs
	oldNum, newNum int   // the line numbers the next old and new line get
}

// fileSection is the file being read: its FileDiff so far, plus what its
// header lines said that FileDiff has no field for.
//
// FileDiff is embedded: it is listed with no field name, so its fields belong
// to fileSection too, and f.OldPath is short for f.FileDiff.OldPath.
type fileSection struct {
	FileDiff
	gitLine string // the "diff --git" line, without "diff --git "
	created bool   // the header had "new file mode"
	deleted bool   // the header had "deleted file mode"
}

// parseLine reads one line of the diff.
func (p *parser) parseLine(line string) error {
	// Inside a hunk, the header's counts say how many lines are still to come,
	// and each of them belongs to the hunk, whatever it looks like: deleting
	// the line "-- note" gives the hunk line "--- note".
	if p.hunk != nil {
		return p.hunkLine(line)
	}

	if rest, ok := strings.CutPrefix(line, "diff --git "); ok {
		return p.startFile(rest)
	}
	if strings.HasPrefix(line, "diff --cc ") || strings.HasPrefix(line, "diff --combined ") {
		return ErrCombinedDiff
	}
	if p.file == nil {
		return nil // not in a file yet
	}

	f := p.file
	var err error
	switch {
	case strings.HasPrefix(line, "@@"):
		err = p.startHunk(line)
	case strings.HasPrefix(line, "--- "):
		f.OldPath, err = parsePath(strings.TrimPrefix(line, "--- "), "a/")
	case strings.HasPrefix(line, "+++ "):
		f.NewPath, err = parsePath(strings.TrimPrefix(line, "+++ "), "b/")
	case strings.HasPrefix(line, "rename from "):
		f.OldPath, err = parsePath(strings.TrimPrefix(line, "rename from "), "")
	case strings.HasPrefix(line, "rename to "):
		f.NewPath, err = parsePath(strings.TrimPrefix(line, "rename to "), "")
	case strings.HasPrefix(line, "new file mode "):
		f.created = true
	case strings.HasPrefix(line, "deleted file mode "):
		f.deleted = true
	case strings.HasPrefix(line, "Binary files "), line == "GIT binary patch":
		f.IsBinary = true
	}
	// Any other line ("index ...", "similarity index ...", "old mode ...", or
	// a "\ No newline at end of file" after a hunk's last line) holds nothing
	// Parse keeps.
	return err
}

// startFile ends the file before, if there is one, and starts the next at its
// "diff --git" line. rest is that line without "diff --git ".
func (p *parser) startFile(rest string) error {
	if err := p.endFile(); err != nil {
		return err
	}
	p.file = &fileSection{gitLine: rest}
	return nil
}

// endFile adds the file being read, if there is one, to p.files.
//
// A file can't be added any sooner: only at the next file, or at the end of
// the input, is it certain that no "---"/"+++" line is coming. So an error
// here gives that later line's number, but it quotes the "diff --git" line.
func (p *parser) endFile() error {
	f := p.file
	if f == nil {
		return nil
	}

	// Only one side of a file is ever /dev/null, so if both paths are still
	// "", no "---"/"+++" or "rename" line named the file: it is a mode-only
	// change, a binary file, or a new or deleted empty file. Then only the
	// "diff --git" line has the path.
	if f.OldPath == "" && f.NewPath == "" {
		path, err := diffGitPath(f.gitLine)
		if err != nil {
			return err
		}
		if !f.created {
			f.OldPath = path
		}
		if !f.deleted {
			f.NewPath = path
		}
	}

	p.files = append(p.files, f.FileDiff)
	p.file = nil
	return nil
}

// startHunk starts a hunk at its "@@" header line.
func (p *parser) startHunk(line string) error {
	h, err := parseHunkHeader(line)
	if err != nil {
		return err
	}
	p.hunk = &h
	p.oldRem, p.newRem = h.OldLines, h.NewLines
	p.oldNum, p.newNum = h.OldStart, h.NewStart
	p.endHunkIfDone() // in case the header promised no lines at all
	return nil
}

// hunkLine reads one line of a hunk.
func (p *parser) hunkLine(line string) error {
	// An editor that trims trailing spaces turns the context line " ", an
	// empty line in the file, into "". git apply accepts that, so Parse does too.
	if line == "" {
		line = " "
	}

	l := Line{Content: line[1:]}
	var fromOld, fromNew bool // which files the line is in
	switch line[0] {
	case ' ':
		l.Kind, fromOld, fromNew = LineContext, true, true
	case '-':
		l.Kind, fromOld = LineRemoved, true
	case '+':
		l.Kind, fromNew = LineAdded, true
	case '\\':
		// "\ No newline at end of file" is about the line before it. It is
		// not a line of either file, so it takes from neither count.
		return nil
	default:
		return fmt.Errorf("hunk needs %d more old and %d more new lines, but got %q",
			p.oldRem, p.newRem, line)
	}

	if fromOld {
		if p.oldRem == 0 {
			return fmt.Errorf("hunk has more old lines than its header says: %q", line)
		}
		l.OldNum = p.oldNum
		p.oldNum++
		p.oldRem--
	}
	if fromNew {
		if p.newRem == 0 {
			return fmt.Errorf("hunk has more new lines than its header says: %q", line)
		}
		l.NewNum = p.newNum
		p.newNum++
		p.newRem--
	}

	p.hunk.Lines = append(p.hunk.Lines, l)
	p.endHunkIfDone()
	return nil
}

// endHunkIfDone adds the hunk to the file once it has all its lines.
func (p *parser) endHunkIfDone() {
	if p.oldRem == 0 && p.newRem == 0 {
		p.file.Hunks = append(p.file.Hunks, *p.hunk)
		p.hunk = nil
	}
}
