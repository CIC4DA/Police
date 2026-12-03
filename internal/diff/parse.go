package diff

import (
	"errors"
	"fmt"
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

// parseRange reads one side of a hunk header, e.g. "-12,7" or "+1"
// sign is the byte the range must start with: '-' for old, '+' for new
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
