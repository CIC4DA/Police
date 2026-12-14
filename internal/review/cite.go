package review

import (
	"fmt"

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

// readReply reads the findings in reply, the model's answer to the prompt for
// chunk, and keeps those that cite a line chunk shows. skipped lists the
// findings left out and why: first those that failed their checks, then those
// on lines the chunk doesn't show. err wraps errBadReply when the reply has no
// findings object.
func readReply(reply string, chunk diff.FileDiff) (findings []Finding, skipped []string, err error) {
	findings, skipped, err = parseReply(reply, chunk.Path())
	if err != nil {
		return nil, nil, err
	}
	findings, uncited := dropUncited(findings, chunk)
	return findings, append(skipped, uncited...), nil
}
