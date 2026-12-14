package review

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/CIC4DA/police/internal/diff"
)

// marks holds the character the diff puts before each kind of line.
var marks = [...]byte{
	diff.LineContext: ' ',
	diff.LineAdded:   '+',
	diff.LineRemoved: '-',
}

// renderHunks writes f's hunks for the prompt, each line with its number in the
// new file, so the model can cite real lines. Removed lines get no number.
func renderHunks(f diff.FileDiff) string {
	// One width for the whole file, so the numbers line up from hunk to hunk.
	last := 0
	for _, h := range f.Hunks {
		last = max(last, h.NewStart+h.NewLines-1)
	}
	width := len(strconv.Itoa(last))

	var b strings.Builder
	for _, h := range f.Hunks {
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
		if h.Section != "" {
			b.WriteString(" " + h.Section)
		}
		b.WriteByte('\n')

		for _, l := range h.Lines {
			num := ""
			if l.Kind != diff.LineRemoved {
				num = strconv.Itoa(l.NewNum)
			}
			// %*s pads num to width; TrimRight drops the padding an empty line leaves.
			line := fmt.Sprintf("%*s %c %s", width, num, marks[l.Kind], l.Content)
			b.WriteString(strings.TrimRight(line, " "))
			b.WriteByte('\n')
		}
	}
	return b.String()
}
