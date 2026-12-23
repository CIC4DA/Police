package review

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// commentBody is the Markdown of f's inline comment. The model wrote its
// category, title, explanation and suggestion, so they pass through
// safeMarkdown; the platform still sanitises the body and adds its own
// fingerprint marker.
func commentBody(f Finding) string {
	about := oneLine(modelText(f.Title))
	if c := oneLine(modelText(f.Category)); c != "" {
		about = c + ": " + about
	}
	parts := []string{"**" + capitalise(string(f.Severity)) + "** · " + safeInline(about)}
	if e := strings.TrimSpace(modelText(f.Explanation)); e != "" {
		parts = append(parts, safeMarkdown(e))
	}
	if s := strings.TrimSpace(modelText(f.Suggestion)); s != "" {
		sep := " "
		if first, _, _ := strings.Cut(s, "\n"); openingFence(first) != "" {
			sep = "\n" // a fence opens only at the start of a line
		}
		parts = append(parts, "**Suggestion:**"+sep+safeMarkdown(s))
	}
	parts = append(parts, "<sub>Police · confidence "+formatConfidence(f.Confidence)+"</sub>")
	return strings.Join(parts, "\n\n") + "\n"
}

// safeMarkdown neutralises raw HTML and images in model-written Markdown. The
// model's output is untrusted, and an image would load from a host it chose.
//
// Code is left as it is, where its extent is certain, and a fence left open is
// closed so it can't swallow what follows. A fence keeps its info string only
// for a plain language. Anything less certain, such as an indented fence that
// may belong to a list item, gets everything escaped. It applies modelText
// itself, so it is safe without the caller's help.
func safeMarkdown(s string) string {
	lines := strings.Split(modelText(s), "\n")
	if out, ok := fencedMarkdown(lines); ok {
		return out
	}
	return flatMarkdown(lines)
}

// safeInline is safeMarkdown for text in the middle of a line, where no block,
// such as a fence, can start.
func safeInline(s string) string {
	return strings.Join(escapeBlock(strings.Split(modelText(s), "\n")), "\n")
}

// modelText strips control characters other than newline and tab: renderers disagree on them.
func modelText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\v' || r == '\f':
			return ' '
		case r == '\n' || r == '\t' || !unicode.IsControl(r):
			return r
		default:
			return -1
		}
	}, newlines(s))
}

// newlines makes every line end in "\n": Markdown ends a line at a lone "\r"
// too, which would otherwise hide a closing fence.
func newlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// fencedMarkdown escapes the lines outside fenced code. It returns false for a
// fence whose extent depends on more Markdown than it follows.
func fencedMarkdown(lines []string) (string, bool) {
	var out, block []string // block holds the text lines since a blank line or fence
	fence := ""             // the open fence, such as "```"
	for _, line := range lines {
		switch {
		case fence != "":
			out = append(out, line)
			if closesFence(line, fence) {
				fence = ""
			}
		case openingFence(line) != "":
			// A table's rows run on to a blank line, and could take in the fence line.
			if slices.ContainsFunc(block, delimiterRow) {
				return "", false
			}
			fence = openingFence(line)
			out = append(append(out, escapeBlock(block)...), plainFence(line, fence))
			block = nil
		case fenceStart(line) > 0:
			return "", false // an indented fence may sit in a list item, which ends it early
		case strings.Trim(line, " \t") == "":
			out = append(append(out, escapeBlock(block)...), line)
			block = nil
		default:
			block = append(block, line)
		}
	}
	out = append(out, escapeBlock(block)...)
	if fence != "" {
		out = append(out, fence)
	}
	return strings.Join(out, "\n"), true
}

// flatMarkdown escapes every line, code included. escapeText breaks every
// fence, so none is left open.
func flatMarkdown(lines []string) string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = escapeText(line)
	}
	return strings.Join(out, "\n")
}

// delimiterRow reports whether line could be a table's delimiter row, such as
// "|---|:-:|", ":--" or "--". Three or more hyphens alone always make a rule or
// a heading underline; fewer can be a delimiter on a lazy line after a list item.
func delimiterRow(line string) bool {
	return strings.Trim(line, "|-: \t\v\f") == "" && strings.Contains(line, "-") &&
		(strings.ContainsAny(line, "|:") || strings.Count(line, "-") < 3)
}

// openingFence returns the fence that line opens, such as "```" or "~~~~", or
// "" if it opens none. The fence must start the line.
func openingFence(line string) string {
	if line == "" || (line[0] != '`' && line[0] != '~') {
		return ""
	}
	n := len(line) - len(strings.TrimLeft(line, line[:1]))
	if n < 3 || (line[0] == '`' && strings.Contains(line[n:], "`")) {
		return "" // a backtick fence's info string can't hold a backtick
	}
	return line[:n]
}

// plainLanguages are the fence languages whose info string is kept. GitLab
// renders others, such as plantuml, by fetching URLs, or offers to apply them.
var plainLanguages = map[string]bool{
	"go": true, "golang": true, "js": true, "javascript": true, "jsx": true,
	"ts": true, "typescript": true, "tsx": true, "py": true, "python": true,
	"java": true, "kotlin": true, "kt": true, "c": true, "h": true, "cpp": true,
	"c++": true, "cc": true, "cs": true, "csharp": true, "rb": true, "ruby": true,
	"rs": true, "rust": true, "php": true, "swift": true, "scala": true,
	"sh": true, "bash": true, "shell": true, "zsh": true, "console": true,
	"sql": true, "yaml": true, "yml": true, "json": true, "toml": true, "ini": true,
	"xml": true, "html": true, "css": true, "scss": true, "diff": true,
	"text": true, "plaintext": true, "txt": true, "makefile": true,
	"dockerfile": true, "proto": true, "graphql": true, "lua": true, "perl": true,
	"r": true,
}

// plainFence returns the opening fence line to post: the fence and its first
// word when that is a plain language, and otherwise the bare fence. Words after
// the first are dropped, since a renderer may read them as options.
func plainFence(line, fence string) string {
	// CommonMark splits an info string only at spaces and tabs, not at NBSP.
	words := strings.FieldsFunc(line[len(fence):], func(r rune) bool { return r == ' ' || r == '\t' })
	if len(words) > 0 && plainLanguages[strings.ToLower(words[0])] {
		return fence + words[0]
	}
	return fence
}

// closesFence reports whether line closes fence: the same character, at least
// as many times, indented by up to three spaces, with only spaces or tabs after.
func closesFence(line, fence string) bool {
	indent := len(line) - len(strings.TrimLeft(line, " "))
	if indent > 3 {
		return false
	}
	rest := line[indent:]
	n := len(rest) - len(strings.TrimLeft(rest, fence[:1]))
	return n >= len(fence) && strings.Trim(rest[n:], " \t") == ""
}

// fenceStart returns where a fence would start in line after its indentation,
// or -1 if line can't open one.
func fenceStart(line string) int {
	i := len(line) - len(strings.TrimLeft(line, " \t"))
	if openingFence(line[i:]) == "" {
		return -1
	}
	return i
}

// escapeBlock escapes a run of text lines outside their code spans. It keeps
// the spans only where their pairing is certain, and otherwise escapes them too.
func escapeBlock(lines []string) []string {
	// A table splits its rows at pipes, code spans included.
	trust := !slices.ContainsFunc(lines, delimiterRow)
	spans := make([][][2]int, len(lines))
	var t spanThreat
	for i, line := range lines {
		var ok bool
		if spans[i], ok = codeSpans(line); !ok {
			trust = false // an unpaired backtick could pair with one on another line
		}
		t.autolink = false
		prev := 0
		for _, sp := range spans[i] {
			t.scan(line[prev:sp[0]])
			trust = trust && !t.block && !t.autolink
			prev = sp[1]
		}
		t.scan(line[prev:])
	}

	out := make([]string, len(lines))
	for i, line := range lines {
		if !trust {
			out[i] = escapeText(line)
			continue
		}
		var b strings.Builder
		prev := 0
		for _, sp := range spans[i] {
			b.WriteString(escapeText(line[prev:sp[0]]))
			b.WriteString(line[sp[0]:sp[1]])
			prev = sp[1]
		}
		b.WriteString(escapeText(line[prev:]))
		out[i] = b.String()
	}
	return out
}

// spanThreat tracks, through a block's text outside code spans, what Markdown
// reads before code spans and could run over a later backtick.
type spanThreat struct {
	bracket  bool // an unescaped "[", which could open a link
	block    bool // a link's destination, label or {attributes}, a footnote or maths: these cross lines
	autolink bool // a bare URL, which ends at the end of its line at the latest
}

// scan reads seg, text outside code spans, as escapeText will leave it.
func (t *spanThreat) scan(seg string) {
	low := strings.ToLower(seg)
	t.autolink = t.autolink || strings.Contains(low, "://") || strings.Contains(low, "www.")
	t.block = t.block || strings.Contains(seg, "$")
	for i := 0; i < len(seg); i++ {
		next := byte(0)
		if i+1 < len(seg) {
			next = seg[i+1]
		}
		switch c := seg[i]; {
		case c == '\\' && isASCIIPunct(next):
			i++
		case c == '!' && next == '[':
			i++ // escapeText makes it "!\[", which opens nothing
		case c == '[':
			t.bracket = true
			t.block = t.block || next == '^' || next == '['
		case c == ']' && t.bracket && (next == '(' || next == '[' || next == '{'):
			t.block = true
		}
	}
}

// codeSpans returns the byte ranges of line's code spans, backticks included,
// paired as CommonMark pairs them. ok is false if a backtick run is unpaired.
func codeSpans(line string) (spans [][2]int, ok bool) {
	ok = true
	for i := 0; i < len(line); {
		switch {
		case line[i] == '\\' && i+1 < len(line) && isASCIIPunct(line[i+1]):
			i += 2 // an escaped backtick opens nothing
		case line[i] == '`':
			n := len(line[i:]) - len(strings.TrimLeft(line[i:], "`"))
			end := closingRun(line, i+n, n)
			if end < 0 {
				ok = false
				i += n
				continue
			}
			spans = append(spans, [2]int{i, end})
			i = end
		default:
			i++
		}
	}
	return spans, ok
}

// closingRun returns the end of the first run of exactly n backticks in line
// from index from, or -1.
func closingRun(line string, from, n int) int {
	for j := from; j < len(line); {
		if line[j] != '`' {
			j++
			continue
		}
		m := len(line[j:]) - len(strings.TrimLeft(line[j:], "`"))
		if m == n {
			return j + m
		}
		j += m
	}
	return -1
}

// escapeText escapes "<" and ">", so no raw HTML is left, "![", so no image is,
// and every run of three or more backticks or tildes, so no fence opens, as one
// can after a list marker. A character already escaped is left as it is.
func escapeText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			b.WriteString(s[i : i+2])
			i++
		case c == '<':
			b.WriteString("&lt;")
		case c == '>':
			b.WriteString("&gt;")
		case c == '!' && i+1 < len(s) && s[i+1] == '[':
			b.WriteString(`!\`)
		case c == '`' || c == '~':
			n := len(s[i:]) - len(strings.TrimLeft(s[i:], s[i:i+1]))
			if n >= 3 {
				b.WriteByte('\\')
			}
			b.WriteString(s[i : i+n])
			i += n - 1
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// isASCIIPunct reports whether c is a character Markdown lets a backslash escape.
func isASCIIPunct(c byte) bool {
	return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0
}

// mrSummary is what the merge request's summary note reports. The name summary
// is taken by the text output.
type mrSummary struct {
	HeadSHA string // the reviewed commit
	Model   string
	Changed int    // changed files, including those the platform had no diff for
	Skipped []Skip // files, or parts of files, that weren't reviewed

	Posted         int // comments posted by this run
	AlreadyPosted  int // comments already on the merge request from an earlier run
	BelowThreshold int // findings under MinSeverity or MinConfidence
	OverCap        int // findings past MaxComments

	MinSeverity   string
	MinConfidence float64
	MaxComments   int

	StoppedEarly bool // the review ended before every file was reviewed
	PostFailed   bool // posting the comments returned an error
}

// summaryBody is the Markdown of the merge request's summary note. It never
// holds error text, which can name internal hosts; the job log has the errors.
func summaryBody(s mrSummary) string {
	reviewed := "Reviewed"
	if s.HeadSHA != "" {
		reviewed += " " + codeSpan(s.HeadSHA[:min(len(s.HeadSHA), 8)])
	}
	if s.Model != "" {
		reviewed += " with " + codeSpan(s.Model)
	}
	// Count files, not entries: a file can be skipped once per chunk.
	skippedFiles := map[string]bool{}
	for _, sk := range s.Skipped {
		skippedFiles[sk.Path] = true
	}
	parts := []string{
		"### Police review",
		fmt.Sprintf("%s: %s, %d skipped.", reviewed, plural(s.Changed, "changed file"), len(skippedFiles)),
	}

	// A failed post leaves the counts unknown, so it never reads as "no problems".
	switch none := s.Posted+s.AlreadyPosted+s.BelowThreshold+s.OverCap == 0 && !s.PostFailed; {
	case none && s.StoppedEarly:
		// Files went unreviewed, so "no problems" could be wrong; the stopped-early line says enough.
	case none:
		parts = append(parts, "No problems found.")
	default:
		comments := "- " + plural(s.Posted, "new comment")
		// After a failed post, how many were already there is unknown.
		if !s.PostFailed {
			comments += fmt.Sprintf(", %d already on this merge request", s.AlreadyPosted)
		}
		list := []string{comments}
		if s.BelowThreshold > 0 {
			list = append(list, fmt.Sprintf("- %s below the thresholds (min severity %s, min confidence %s)",
				plural(s.BelowThreshold, "finding"), oneLine(s.MinSeverity), formatConfidence(s.MinConfidence)))
		}
		if s.OverCap > 0 {
			list = append(list, fmt.Sprintf("- %s over the limit of %s",
				plural(s.OverCap, "more finding"), plural(s.MaxComments, "comment")))
		}
		parts = append(parts, strings.Join(list, "\n"))
	}

	if len(s.Skipped) > 0 {
		var b strings.Builder
		b.WriteString("<details><summary>Skipped files</summary>\n\n")
		for _, sk := range s.Skipped {
			fmt.Fprintf(&b, "- %s: %s\n", codeSpan(sk.Path), oneLine(sk.Reason))
		}
		// The blank line ends the list, so </details> isn't read as part of it.
		b.WriteString("\n</details>")
		parts = append(parts, b.String())
	}
	if s.StoppedEarly {
		parts = append(parts, "**Stopped early:** not every file was reviewed. See the CI job log.")
	}
	if s.PostFailed {
		parts = append(parts, "**Some comments could not be posted.** See the CI job log.")
	}
	return strings.Join(parts, "\n\n") + "\n"
}

// formatConfidence writes a confidence as WriteText does: 0.9, not 0.900000.
func formatConfidence(c float64) string {
	return strconv.FormatFloat(c, 'f', -1, 64)
}

// capitalise upper-cases the first letter of s: "high" becomes "High".
func capitalise(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// codeSpan puts s on one line in a Markdown code span. Its fence is longer than
// any run of backticks in s, and the padding stops an edge backtick from joining it.
func codeSpan(s string) string {
	s = oneLine(s)
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	if longest > 0 {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}
