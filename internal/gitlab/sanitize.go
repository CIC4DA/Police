package gitlab

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// markerPrefix starts the hidden marker that ends every comment Police posts,
// "<!-- police:fp:<16 hex> -->". A rerun reads it to skip what is posted.
const markerPrefix = "<!-- police:fp:"

// markerSuffix ends a fingerprint marker.
const markerSuffix = " -->"

// summaryMarker ends the summary note, so a rerun updates the note rather
// than posting another.
const summaryMarker = "<!-- police:summary -->"

const (
	maxBodySize   = 60000 // bytes, before truncatedNote
	truncatedNote = "\n\n(truncated)"
	zeroWidth     = "\u200b" // breaks a mention or reference without changing how it reads
)

// sanitize makes body, Markdown partly written by the model, safe to post: it
// stops quick actions (a line starting with "/"), mentions, #1, !1 and &1
// references and HTML comments that could pass for Police's markers, outside
// code where GitLab ignores them, and caps the length. The note reads the same.
func sanitize(body string) string {
	body = plainText(body)
	out, _ := neutralise(body)
	if len(out) <= maxBodySize {
		return out
	}
	// Cut the input rather than the output, and neutralise the cut text afresh:
	// a code span or fence cut in two would otherwise expose text left as code.
	n := len(body)
	for len(out) > maxBodySize {
		// Escapes make the text longer, so cut in proportion and check again.
		n = min(n-1, int(int64(n)*maxBodySize/int64(len(out))))
		for n > 0 && !utf8.RuneStart(body[n]) {
			n--
		}
		var open string
		out, open = neutralise(body[:n])
		if open != "" {
			out += "\n" + open // close the fence, so the note's end isn't shown as code
		}
	}
	return out + truncatedNote
}

// plainText ends every line with "\n" and drops the other control characters
// except "\t": a lone "\r" ends a Markdown line too, which would hide where
// blocks start, and a control character could split a marker or a mention.
// Bidirectional embeddings, overrides and isolates go too: they can make the
// text read differently from what it says. So does the byte order mark, which
// GitLab drops at the start of a note, shifting the first line.
func plainText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), r == '\ufeff', '\u202a' <= r && r <= '\u202e', '\u2066' <= r && r <= '\u2069':
			return -1
		}
		return r
	}, s)
}

// neutralise does sanitize's work except the length cap. It also returns the
// fence still open at the end, such as "```", when the fences could be told
// apart.
func neutralise(body string) (string, string) {
	lines := strings.Split(body, "\n")
	quiet := quickActionCode(body, lines)
	code, open := renderedFences(lines)
	var spans [][][2]int
	if rawHTML(body) || frontMatter(lines) {
		// An HTML block, or the code block GitLab makes of front matter, can move
		// every fence and span after it, so nothing counts as code.
		code, open, spans = make([]bool, len(lines)), "", make([][][2]int, len(lines))
	} else {
		spans = trustedSpans(lines, code)
	}
	for i, line := range lines {
		if !code[i] {
			line = escapeTriggers(line, spans[i])
		}
		// Older GitLab skips code by quiet's rule, newer by how Markdown renders,
		// so a "/" line stays raw only where both see code.
		if !quiet[i] || !code[i] {
			line = escapeQuickAction(line)
		}
		lines[i] = line
	}
	// "<!--" first: escaping "-->" can't make a new "<!--", but the reverse order could.
	out := strings.ReplaceAll(strings.Join(lines, "\n"), "<!--", "&lt;!--")
	return strings.ReplaceAll(out, "-->", "--&gt;"), open
}

// frontMatter reports whether lines start, after blank lines, with a front
// matter delimiter (---, +++ or ;;;), or with one after an encoding comment.
func frontMatter(lines []string) bool {
	seen := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++") || strings.HasPrefix(line, ";;;") {
			return true
		}
		// GitLab allows a "coding:" line before the delimiter.
		if seen++; seen == 2 || !strings.Contains(line, "coding:") {
			return false
		}
	}
	return false
}

// escapeQuickAction puts a backslash before the "/" that starts line, after
// any blanks, so GitLab doesn't run it as a quick action. Markdown still shows
// the "/".
func escapeQuickAction(line string) string {
	i := len(line) - len(strings.TrimLeft(line, " \t"))
	if i < len(line) && line[i] == '/' {
		return line[:i] + `\` + line[i:]
	}
	return line
}

// gitlabCode matches a code block as older GitLab's quick action parser finds
// one: from a line starting with ``` to the next line that is exactly ```.
// Newer GitLab looks only in the paragraphs Markdown renders, which
// renderedFences models.
var gitlabCode = regexp.MustCompile("(?ms)^```.+?\n```$")

// gitlabHTML matches an HTML block that the same parser skips, starting where
// the text starts: from a line holding only "<...>" to a later one holding only
// "</...>". It accepts lines rawHTML lets through, such as "<3>" or "</details>".
var gitlabHTML = regexp.MustCompile(`(?ms)\A<[^>]+?>\n.+?\n</[^>]+?>$`)

// quickActionCode marks the lines of body that older GitLab's quick action
// parser skips as code. It marks none if an HTML or quote block, which the
// parser also skips, could start outside them and shift where they begin.
func quickActionCode(body string, lines []string) []bool {
	skip := make([]bool, len(lines))
	covered := make([]bool, len(lines))
	at, line := 0, 0 // a byte offset in body, and the line it is on
	for _, m := range gitlabCode.FindAllStringIndex(body, -1) {
		first := line + strings.Count(body[at:m[0]], "\n")
		last := first + strings.Count(body[m[0]:m[1]], "\n")
		for i := first; i <= last; i++ {
			covered[i] = true
			skip[i] = i > first && i < last
		}
		at, line = m[1], last
	}
	start := 0 // the byte offset of lines[i] in body
	for i, line := range lines {
		if !covered[i] && (strings.HasPrefix(line, ">>>") || strings.HasPrefix(line, "<") && gitlabHTML.MatchString(body[start:])) {
			return make([]bool, len(lines))
		}
		start += len(line) + 1
	}
	return skip
}

// policeTags are the only HTML tags in a note Police builds: the review writes
// them, and turns the model's "<" into "&lt;" outside code.
var policeTags = []string{"<sub>", "</sub>", "<details>", "</details>", "<summary>", "</summary>"}

// policeTag returns the tag of policeTags that starts line, if one does.
func policeTag(line string) (string, bool) {
	for _, t := range policeTags {
		if strings.HasPrefix(line, t) {
			return t, true
		}
	}
	return "", false
}

// rawHTML reports whether body holds anything that could open an HTML tag or
// block, a "<" before a letter, "/", "?" or "!", other than policeTags, in
// code or not. Such a block can sit in a list item, quote or footnote and run
// past blank lines; treating the whole body as holding no code keeps sanitize
// safe without parsing every kind of container.
func rawHTML(body string) bool {
	for i := strings.IndexByte(body, '<'); i >= 0; {
		rest := body[i:]
		if len(rest) > 1 && (isAlpha(rest[1]) || strings.IndexByte("/?!", rest[1]) >= 0) {
			if _, ours := policeTag(rest); !ours {
				return true
			}
		}
		j := strings.IndexByte(rest[1:], '<')
		if j < 0 {
			break
		}
		i += 1 + j
	}
	return false
}

func isAlpha(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// renderedFences marks the lines GitLab's Markdown renders as fenced code,
// fence lines included, and returns the fence still open at the end, if any.
// It trusts only fences opened at the start of a line, as the review's comment
// bodies leave them. An indented fence, a table, one of Police's HTML lines
// right before a fence, or a ">>>" quote, whose closing ">>>" also ends a fence
// inside it, could change their extent, so with any of those it marks nothing.
// Other HTML is rawHTML's to catch.
func renderedFences(lines []string) ([]bool, string) {
	code := make([]bool, len(lines))
	fence := ""
	pipe := false // the block since the last blank line or fence has a "|"
	html := false // it starts with one of Police's tags, which can open an HTML block
	for i, line := range lines {
		_, ours := policeTag(strings.TrimLeft(line, " \t")) // an HTML block may be indented up to three spaces
		switch {
		case fence != "":
			code[i] = true
			if closesFence(line, fence) {
				fence = ""
			}
		case openingFence(line) != "":
			// An HTML block runs on to a blank line, taking in any fence before it.
			if pipe || html {
				return make([]bool, len(lines)), ""
			}
			fence = openingFence(line)
			code[i] = true
		case ours:
			html = true
		case fenceStart(line) > 0 || strings.HasPrefix(strings.TrimLeft(line, " \t"), ">>>"):
			return make([]bool, len(lines)), ""
		case strings.Trim(line, " \t") == "":
			pipe, html = false, false
		default:
			pipe = pipe || strings.Contains(line, "|")
		}
	}
	return code, fence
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

// trustedSpans returns the code spans of each line outside fenced code, where
// mentions are left as they are. A block (lines between blank lines or fences)
// gets none if Markdown might pair its backticks differently from a reading
// line by line: then all of it is escaped.
func trustedSpans(lines []string, code []bool) [][][2]int {
	spans := make([][][2]int, len(lines))
	start := 0
	for i := 0; i <= len(lines); i++ {
		if i < len(lines) && !code[i] && strings.Trim(lines[i], " \t") != "" {
			continue
		}
		if found, ok := blockSpans(lines[start:i]); ok {
			copy(spans[start:i], found)
		}
		start = i + 1
	}
	return spans
}

// blockSpans returns the code spans of each line of block, and whether they
// are certainly the spans Markdown sees.
func blockSpans(block []string) ([][][2]int, bool) {
	text := strings.Join(block, "\n")
	if strings.Contains(text, "|") && strings.Contains(text, "`") {
		return nil, false // a table splits its cells at pipes, code spans included
	}
	found := make([][][2]int, len(block))
	threat := false // the text before the next span could take in its opening backtick
	for j, line := range block {
		sp, ok := codeSpans(line)
		if !ok {
			return nil, false // an unpaired backtick could pair with one on another line
		}
		// An HTML tag or autolink outranks a code span, and can hold a backtick.
		prev := 0
		for _, s := range sp {
			seg := line[prev:s[0]]
			if threat = threat || threatens(seg); threat || strings.Contains(seg, "<") {
				return nil, false
			}
			prev = s[1]
		}
		if strings.Contains(line[prev:], "<") {
			return nil, false
		}
		threat = threat || threatens(line[prev:])
		found[j] = sp
	}
	return found, true
}

// spanThreats start what GitLab's Markdown reads before a later code span and
// can run over its opening backtick: a bare URL (any scheme, or www.), a link's
// destination, title or {attributes}, a footnote or wiki link, and maths.
var spanThreats = []string{"://", "www.", "](", "][", "]{", "[^", "[[", "$"}

// threatens reports whether seg, text outside code spans, holds a spanThreat.
func threatens(seg string) bool {
	low := strings.ToLower(seg)
	for _, t := range spanThreats {
		if strings.Contains(low, t) {
			return true
		}
	}
	return false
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

// isASCIIPunct reports whether c is a character Markdown lets a backslash escape.
func isASCIIPunct(c byte) bool {
	return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0
}

// escapeTriggers puts a zero-width space after each "@" that could mention
// someone, and each "#", "!" or "&" that could reference an issue, merge
// request or epic, outside spans. Markdown decodes character references before
// GitLab looks, so "&#64;all" is treated as "@all".
func escapeTriggers(line string, spans [][2]int) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		if len(spans) > 0 && i == spans[0][0] {
			b.WriteString(line[i:spans[0][1]])
			i = spans[0][1]
			spans = spans[1:]
			continue
		}
		n, c := 1, line[i]
		if c == '&' {
			if m, r := charRef(line[i:]); m > 0 {
				n, c = m, r
			}
		}
		b.WriteString(line[i : i+n])
		i += n
		if i < len(line) && wakes(c, line[i]) {
			b.WriteString(zeroWidth)
		}
	}
	return b.String()
}

// wakes reports whether c followed by next could start a mention or a
// reference. A "&" next could be an encoded name character; a "\" could escape
// a "_" or ".", but never a digit.
func wakes(c, next byte) bool {
	switch c {
	case '@':
		// GitLab user and group paths may also start with ".".
		return next == '_' || next == '.' || next == '&' || next == '\\' || isAlnum(next)
	case '#', '!', '&':
		return next == '&' || '0' <= next && next <= '9'
	}
	return false
}

func isAlnum(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// namedTriggers are the named character references for "@", "#", "!" and "&".
var namedTriggers = map[string]byte{"commat": '@', "num": '#', "excl": '!', "amp": '&', "AMP": '&'}

// charRef reads a character reference at the start of s, such as "&#64;" or
// "&amp;". It returns its length and the ASCII character it stands for, or 0
// for any other character. n is 0 if s starts with no reference worth reading.
func charRef(s string) (n int, c byte) {
	// The longest HTML entity name has 31 characters.
	end := strings.IndexByte(s[:min(len(s), 40)], ';')
	if end < 2 {
		return 0, 0
	}
	name := s[1:end]
	if num, ok := strings.CutPrefix(name, "#"); ok {
		base, digits := 10, 7
		if hex, ok := strings.CutPrefix(num, "x"); ok {
			base, digits, num = 16, 6, hex
		} else if hex, ok := strings.CutPrefix(num, "X"); ok {
			base, digits, num = 16, 6, hex
		}
		if num == "" || len(num) > digits {
			return 0, 0
		}
		v, err := strconv.ParseUint(num, base, 32)
		if err != nil {
			return 0, 0
		}
		if v < utf8.RuneSelf {
			return end + 1, byte(v)
		}
		return end + 1, 0 // read whole, so a "#1" inside it isn't taken for a reference
	}
	if c, ok := namedTriggers[name]; ok {
		return end + 1, c
	}
	return 0, 0
}
