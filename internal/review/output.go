package review

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// severities lists the severities most serious first: the order findings are
// shown in.
var severities = []Severity{SeverityHigh, SeverityMedium, SeverityLow}

// WriteText writes res for a person to read: each finding as
// "file:line: severity: title", which editors and terminals can jump to,
// grouped by file in diff order and most serious first within a file. A list
// of what wasn't reviewed and a one-line summary follow.
func WriteText(w io.Writer, res Result) error {
	var b strings.Builder
	for _, f := range sorted(res.Findings) {
		fmt.Fprintf(&b, "%s:%d: %s: %s", oneLine(f.File), f.Line, f.Severity, oneLine(f.Title))
		var about []string
		if f.Category != "" {
			about = append(about, oneLine(f.Category))
		}
		about = append(about, "confidence "+strconv.FormatFloat(f.Confidence, 'f', -1, 64))
		fmt.Fprintf(&b, " (%s)\n", strings.Join(about, ", "))
		if strings.TrimSpace(f.Explanation) != "" {
			b.WriteString(indent(f.Explanation))
		}
		if strings.TrimSpace(f.Suggestion) != "" {
			b.WriteString(indent("Suggestion: " + f.Suggestion))
		}
		b.WriteString("\n")
	}
	if len(res.Skipped) > 0 {
		b.WriteString("Not reviewed:\n")
		for _, s := range res.Skipped {
			fmt.Fprintf(&b, "  %s: %s\n", oneLine(s.Path), oneLine(s.Reason))
		}
		b.WriteString("\n")
	}
	b.WriteString(summary(res))
	// One write, so an error from w (a closed pipe, say) is returned, not lost.
	_, err := io.WriteString(w, b.String())
	return err
}

// WriteJSON writes res as indented JSON for scripts, with findings in the same
// order as WriteText. Empty lists are written as [], never null.
func WriteJSON(w io.Writer, res Result) error {
	out := Result{Findings: sorted(res.Findings), Skipped: res.Skipped}
	if out.Findings == nil {
		out.Findings = []Finding{}
	}
	if out.Skipped == nil {
		out.Skipped = []Skip{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false) // keep "<", ">" and "&" in code readable
	return enc.Encode(out)
}

// sorted returns a copy of fs grouped by file, in the order each file first
// appears, then most serious first, then by line. Ties keep their order.
func sorted(fs []Finding) []Finding {
	fileOrder := map[string]int{}
	for _, f := range fs {
		if _, ok := fileOrder[f.File]; !ok {
			fileOrder[f.File] = len(fileOrder)
		}
	}
	out := slices.Clone(fs)
	slices.SortStableFunc(out, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(fileOrder[a.File], fileOrder[b.File]),
			cmp.Compare(slices.Index(severities, a.Severity), slices.Index(severities, b.Severity)),
			cmp.Compare(a.Line, b.Line),
		)
	})
	return out
}

// summary is the last line of the text output, such as
// "3 findings in 2 files: 1 high, 2 low. 1 skipped."
func summary(res Result) string {
	var s string
	if len(res.Findings) == 0 {
		s = "No findings."
	} else {
		files := map[string]bool{}
		count := map[Severity]int{}
		for _, f := range res.Findings {
			files[f.File] = true
			count[f.Severity]++
		}
		var parts []string
		for _, sev := range severities {
			if count[sev] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", count[sev], sev))
			}
		}
		s = fmt.Sprintf("%s in %s: %s.", plural(len(res.Findings), "finding"),
			plural(len(files), "file"), strings.Join(parts, ", "))
	}
	if len(res.Skipped) > 0 {
		s += fmt.Sprintf(" %d skipped.", len(res.Skipped))
	}
	return s + "\n"
}

// plural returns "1 file" or "2 files".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// oneLine makes s safe for a single line of output: runs of spaces and line
// breaks become one space.
func oneLine(s string) string {
	return strings.Join(strings.Fields(printable(s)), " ")
}

// indent returns s with each line indented, ending in a newline.
func indent(s string) string {
	s = strings.TrimSpace(printable(s))
	return "    " + strings.ReplaceAll(s, "\n", "\n    ") + "\n"
}

// printable replaces control characters other than newline and tab. Paths come
// from the diff and the rest from the model, and an escape sequence in either
// could recolour the terminal or hide lines.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}
