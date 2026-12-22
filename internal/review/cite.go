package review

import (
	"fmt"
	"slices"
	"strings"

	"github.com/CIC4DA/police/internal/diff"
)

// citableLines returns the new-file numbers of f's added and context lines:
// the lines the prompt showed with a number, and the only ones a finding may
// cite. Removed lines have no number in the new file.
func citableLines(f diff.FileDiff) map[int]bool {
	lines := make(map[int]bool)
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind != diff.LineRemoved {
				lines[l.NewNum] = true
			}
		}
	}
	return lines
}

// dropUncited returns the findings that cite a line f shows, in their order.
// f is the file, or the chunk of it, that the model was asked to review. Each
// finding left out gets a line in skipped saying why.
//
// A model often cites a line it wasn't shown, or one off from the right one.
// Such a finding can't be placed on the diff, so it is dropped, not moved.
func dropUncited(findings []Finding, f diff.FileDiff) (kept []Finding, skipped []string) {
	lines := citableLines(f)
	// A new slice, not findings[:0]: that would write over the caller's findings.
	kept = make([]Finding, 0, len(findings))
	for _, fd := range findings {
		if !lines[fd.Line] {
			skipped = append(skipped, fmt.Sprintf("line %d is not an added or context line in the diff (%q)", fd.Line, fd.Title))
			continue
		}
		kept = append(kept, fd)
	}
	return kept, skipped
}

// minQuote is the shortest quote anchorLines looks for inside a longer line.
// Shorter ones, like "}" or "err", are on too many lines to say which is meant.
const minQuote = 8

// shownLine is a line the prompt showed with a number, and its code with runs
// of spaces made single, as quotes are compared.
type shownLine struct {
	num  int
	code string
}

// anchorLines moves each finding whose cited line doesn't hold the code it
// quotes to the nearest line that does, since a model often copies the code
// right but cites a line or two off. A finding with no quote, or a quote f
// doesn't show, keeps its line. moved says which findings moved, and from where.
func anchorLines(findings []Finding, f diff.FileDiff) (out []Finding, moved []string) {
	var shown []shownLine
	codeAt := make(map[int]string) // by line number
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind != diff.LineRemoved {
				shown = append(shown, shownLine{l.NewNum, squeeze(l.Content)})
				codeAt[l.NewNum] = squeeze(l.Content)
			}
		}
	}

	out = make([]Finding, len(findings))
	for i, fd := range findings {
		out[i] = fd
		quote, _, _ := strings.Cut(fd.code, "\n") // the first line of a longer quote
		quote = squeeze(quote)
		if quote == "" || holds(codeAt[fd.Line], quote) {
			continue // no quote, or the cited line is right
		}
		best, found := 0, false
		for _, s := range shown {
			// The nearest match wins; on a tie, the earlier line.
			if holds(s.code, quote) && (!found || abs(s.num-fd.Line) < abs(best-fd.Line)) {
				best, found = s.num, true
			}
		}
		if found {
			moved = append(moved, fmt.Sprintf("line %d moved to %d, which holds the quoted code (%q)", fd.Line, best, fd.Title))
			out[i].Line = best
		}
	}
	return out, moved
}

// holds reports whether line is the quoted code, or holds a quote long enough
// to tell lines apart.
func holds(line, quote string) bool {
	return line == quote || (len(quote) >= minQuote && strings.Contains(line, quote))
}

// squeeze trims s and makes each run of spaces and tabs a single space, so a
// quote matches whatever indentation the model gave it.
func squeeze(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// dropRepeats drops each finding with the same line and title as one before
// it, since a small model sometimes repeats a finding word for word.
func dropRepeats(findings []Finding) (kept []Finding, skipped []string) {
	type key struct {
		line  int
		title string
	}
	seen := make(map[key]bool)
	kept = make([]Finding, 0, len(findings))
	for _, fd := range findings {
		k := key{fd.Line, strings.ToLower(squeeze(fd.Title))}
		if seen[k] {
			skipped = append(skipped, fmt.Sprintf("line %d: repeats an earlier finding (%q)", fd.Line, fd.Title))
			continue
		}
		seen[k] = true
		kept = append(kept, fd)
	}
	return kept, skipped
}

// locate fills in each finding's old path, old line number and line text from
// the line it cites in chunk, which GitLab needs to place an inline comment.
// A finding citing a line chunk doesn't show keeps them empty.
func locate(findings []Finding, chunk diff.FileDiff) []Finding {
	byNum := make(map[int]diff.Line) // added and context lines, by new-file number
	for _, h := range chunk.Hunks {
		for _, l := range h.Lines {
			if l.Kind != diff.LineRemoved {
				byNum[l.NewNum] = l
			}
		}
	}

	// A new slice, not findings[:0]: that would write over the caller's findings.
	out := make([]Finding, len(findings))
	for i, fd := range findings {
		out[i] = fd
		if l, ok := byNum[fd.Line]; ok {
			out[i].oldPath = chunk.OldPath
			out[i].oldLine = l.OldNum
			out[i].lineText = l.Content
		}
	}
	return out
}

// readReply reads the findings in reply, the model's answer to the prompt for
// chunk. It moves findings to the line their quoted code is on, then keeps
// those that cite a line chunk shows, once each, and locates each on its diff
// line. notes says what happened to each finding that was moved or left out,
// in that order: failed checks, moves, uncited lines, repeats. err wraps
// errBadReply when the reply has no findings object.
func readReply(reply string, chunk diff.FileDiff) (findings []Finding, notes []string, err error) {
	findings, notes, err = parseReply(reply, chunk.Path())
	if err != nil {
		return nil, nil, err
	}
	findings, moved := anchorLines(findings, chunk)
	findings, uncited := dropUncited(findings, chunk)
	findings, repeats := dropRepeats(findings)
	return locate(findings, chunk), slices.Concat(notes, moved, uncited, repeats), nil
}
