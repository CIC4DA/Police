package gitlab

import (
	"context"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/CIC4DA/police/internal/review"
)

const zw = "\u200b" // the zero-width space sanitize puts after a trigger character

func TestSanitize(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		// Quick actions: GitLab runs a line that starts with "/".
		{"quick action", "/merge", `\/merge`},
		{"indented quick action", "  /approve", `  \/approve`},
		{"tab-indented quick action", "\t/close", "\t\\/close"},
		{"quick action with a mention", "/assign @me", `\/assign @` + zw + "me"},
		{"quick action mid-body", "Fine.\n/merge\nThanks", "Fine.\n\\/merge\nThanks"},
		{"quick action with CRLF", "a\r\n/merge\r\nb", "a\n\\/merge\nb"},
		{"quick action after a lone CR", "ok\r/merge", "ok\n\\/merge"},
		{"slash mid-line", "use a/b or /c", "use a/b or /c"},
		{"quick action in a fence", "```\n/merge\n```", "```\n/merge\n```"},
		{"quick action after a fence", "```go\nx := 1\n```\n/merge", "```go\nx := 1\n```\n\\/merge"},
		// A "/" line stays raw only where GitLab's quick action parser (``` to
		// the next ``` line) and Markdown (CommonMark fences) both see code.
		{"tilde fence hides a backtick line", "~~~\n```\n~~~\n/merge\n```", "~~~\n```\n~~~\n\\/merge\n```"},
		{"longer fence hides a shorter one", "````\n```\n````\n/approve\n```", "````\n```\n````\n\\/approve\n```"},

		// Mentions.
		{"@all", "ping @all now", "ping @" + zw + "all now"},
		{"@user", "@user", "@" + zw + "user"},
		{"@group/sub", "cc @group/sub", "cc @" + zw + "group/sub"},
		{"@ with digit and underscore", "@1x @_bot", "@" + zw + "1x @" + zw + "_bot"},
		{"lone @", "a @ b", "a @ b"},
		{"@ before a dot", "@.name", "@" + zw + ".name"},
		{"@ before an escaped underscore", `@\_name`, "@" + zw + `\_name`},
		{"mention in a code span", "call `@all` here", "call `@all` here"},
		{"mention in a fence", "```\n@all\n```", "```\n@all\n```"},
		{"mention in a tilde fence", "~~~\n@all\n~~~", "~~~\n@all\n~~~"},

		// References.
		{"issue", "fixes #12", "fixes #" + zw + "12"},
		{"merge request", "see !3", "see !" + zw + "3"},
		{"epic", "part of &4", "part of &" + zw + "4"},
		{"heading anchor", "see #heading-word", "see #heading-word"},
		{"markdown heading", "## Details", "## Details"},
		{"bang word", "!important", "!important"},
		{"entity", "a &amp; b", "a &amp; b"},
		{"entities from commentBody", "an &lt;img&gt; tag", "an &lt;img&gt; tag"},
		{"escaped image from commentBody", `!\[alt](x.png)`, `!\[alt](x.png)`},
		{"escaped comment from commentBody", "&lt;!-- x --&gt;", "&lt;!-- x --&gt;"},

		// Markdown decodes character references before GitLab looks for
		// mentions, so an encoded trigger must be neutralised too.
		{"encoded @, decimal", "&#64;all", "&#64;" + zw + "all"},
		{"encoded @, hex", "&#x40;all", "&#x40;" + zw + "all"},
		{"encoded @, named", "&commat;all", "&commat;" + zw + "all"},
		{"encoded #", "&#35;12", "&#35;" + zw + "12"},
		{"encoded & before a digit", "&amp;12", "&amp;" + zw + "12"},
		{"encoded digit after #", "#&#49;", "#" + zw + "&#49;"},
		{"encoded digit after !", "!&#50;", "!" + zw + "&#50;"},
		{"encoded digit after &", "&&#51;", "&" + zw + "&#51;"},
		{"non-ASCII reference before a digit", "&#9731;1", "&#9731;1"},
		{"byte order marks", "\ufeffa\ufeffb", "ab"},

		// Fence extents.
		{"longer fence holds a shorter one", "````\n@all\n```\n@x\n````", "````\n@all\n```\n@x\n````"},
		{"tilde fence closed by a longer one", "~~~\n@all\n~~~~\n@x", "~~~\n@all\n~~~~\n@" + zw + "x"},
		{"indented fence is not trusted", "  ```\n@all\n  ```", "  ```\n@" + zw + "all\n  ```"},

		// Hidden HTML comments, which could fake a marker.
		{"marker", "<!-- police:fp:deadbeefdeadbeef -->", "&lt;!-- police:fp:deadbeefdeadbeef --&gt;"},
		{"summary marker", "<!-- police:summary -->", "&lt;!-- police:summary --&gt;"},
		{"comment close alone", "a --> b", "a --&gt; b"},

		// Police's own Markdown is left as it is.
		{"comment body",
			"**High** · resource-leak: File is never closed\n\nOpen's file stays open when Decode fails.\n\n" +
				"**Suggestion:** Add `defer f.Close()` after the error check.\n\n<sub>Police · confidence 0.9</sub>\n",
			"**High** · resource-leak: File is never closed\n\nOpen's file stays open when Decode fails.\n\n" +
				"**Suggestion:** Add `defer f.Close()` after the error check.\n\n<sub>Police · confidence 0.9</sub>\n"},
		{"summary body",
			"### Police review\n\nReviewed `01234567` with `qwen2.5-coder:7b`: 5 changed files, 3 skipped.\n\n" +
				"<details><summary>Skipped files</summary>\n\n- `vendor/x.go`: ignored by .police.yml\n\n</details>",
			"### Police review\n\nReviewed `01234567` with `qwen2.5-coder:7b`: 5 changed files, 3 skipped.\n\n" +
				"<details><summary>Skipped files</summary>\n\n- `vendor/x.go`: ignored by .police.yml\n\n</details>"},
		{"suggestion fence", "```suggestion\nif err != nil {\n```", "```suggestion\nif err != nil {\n```"},
		{"empty", "", ""},

		// Control characters go first, so they can't split a trigger and
		// survive; only "\n" and "\t" stay, and every line ending becomes "\n".
		{"NUL", "a\x00b", "ab"},
		{"ESC sequences", "\x1b[31mred\x1b[0m \x1b]0;title\x07", "[31mred[0m ]0;title"},
		{"C1 CSI", "a\u009b2Jb", "a2Jb"},
		{"DEL", "a\x7fb", "ab"},
		{"tab kept", "a\tb", "a\tb"},
		{"CRLF", "one\r\ntwo\r\n", "one\ntwo\n"},
		{"lone CR", "one\rtwo", "one\ntwo"},
		{"CR CR LF", "one\r\r\ntwo", "one\n\ntwo"},
		{"control in a fence", "```\nx\x00y\r\n```", "```\nxy\n```"},
		{"NUL inside a mention", "@\x00all", "@" + zw + "all"},
		{"NUL inside a reference", "#\x0012", "#" + zw + "12"},
		{"NUL before a quick action", "\x00/merge", `\/merge`},
		{"controls inside a comment opener", "<!\x00-\x1b- x -\u009b->", "&lt;!-- x --&gt;"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitize(tt.in); got != tt.want {
				t.Errorf("sanitize(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
		})
	}
}

// Every comment Police posts ends with its "<sub>" line, so code in a fence
// must survive that line too: an escape there would show, and a zero-width
// space would break code copied or applied from the note.
func TestSanitizeLeavesCodeInCommentBody(t *testing.T) {
	const trailer = "\n\n<sub>Police · confidence 0.9</sub>\n"
	tests := []struct{ name, in string }{
		{"shell suggestion", "**High** · bug: stderr is lost\n\n**Suggestion:** Use:\n\n```sh\n/usr/bin/env foo 2>&1 && echo @all #1\n```" + trailer},
		{"annotation", "**Medium** · style: Missing override\n\n```java\n@Override\npublic void run() {}\n```" + trailer},
		{"details block", "<details><summary>More</summary>\n\nx\n\n</details>\n\n```go\nx := a && b // @todo !2\n```"},
		{"second fence", "```\na\n```\n\n```sh\n/usr/bin/x\n```"},
		{"details and footer", "**High** · bug: stderr is lost\n\n<details><summary>Why</summary>\n\nThe pipe drops it.\n\n</details>\n\n" +
			"```sh\n/usr/bin/env foo 2>&1 && echo @all\n```" + trailer},
		// A "<" that can't start a tag leaves the code alone.
		{"less-than with a space", "a < b\n\n```sh\n/usr/bin/x @all\n```"},
		{"channel receive", "<-ch\n\n```sh\n/usr/bin/x @all\n```"},
		{"heart", "<3\n\n```sh\n/usr/bin/x @all\n```"},
		// Older GitLab's HTML block needs a later line holding only a closing
		// tag; with none, "<3>" hides nothing.
		{"tag-shaped line with no closing line", "<3>\n\n```sh\n/usr/bin/x\n```"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitize(tt.in); got != tt.in {
				t.Errorf("sanitize(%q)\n got %q\nwant it unchanged", tt.in, got)
			}
		})
	}
}

// A line Police never writes that opens an HTML or quote block can change
// where code starts, for Markdown or for GitLab's quick action parser, so then
// nothing is trusted as code and the fence's content is escaped too.
func TestSanitizeForeignBlockEscapesAll(t *testing.T) {
	const fence = "```sh\n/close\necho @all #1\n```"
	all := []string{`\/close`, "@" + zw + "all", "#" + zw + "1"}
	tests := []struct {
		name, in string
		want     []string
	}{
		{"pre block", "<pre>\nx\n</pre>\n\n" + fence, all},
		{"pre after the fence", fence + "\n\n<pre>x</pre>", all},
		{"foreign tag with Police's footer", "<img src=x>\n\n" + fence + "\n\n<sub>Police · confidence 0.9</sub>", all},
		// A >>> block can take a fence's opening line with it, both for
		// GitLab's quick action parser and for its Markdown, so after one
		// nothing is trusted as code.
		{"quote block", ">>>\nquoted\n>>>\n\n" + fence, []string{`\/close`}},
		{"quote swallowing a fence opener", ">>>\n```\n>>>\n/close\n```", []string{`\/close`}},
		{"quote swallowing a fence opener, mentions", ">>>\n```\n>>>\n@all #12\n```", []string{"@" + zw + "all", "#" + zw + "12"}},
		// Markdown sees two fences, but older GitLab's parser knows no ~~~
		// fence, so its >>> block runs from line 2 to line 5 and takes the ```
		// opener, leaving /merge live.
		{"quote inside a tilde fence", "~~~\n>>>\n~~~\n```\n>>>\n/merge\n```", []string{`\/merge`}},
		// Older GitLab's HTML block runs from a line that is one tag to a later
		// line that is one closing tag, and takes the ``` opener between them.
		{"old HTML block closed by </details>", "<3>\n```\n</details>\n/merge\n```", []string{`\/merge`}},
		{"old HTML block closed by </summary>", "<3>\n```\n</summary>\n/merge\n```", []string{`\/merge`}},
		{"old HTML block over two lines", "<3\n4>\n```\n</x>\n/merge\n```", []string{`\/merge`}},
		// Police's tags, indented, are not Police's lines: Markdown may start an
		// HTML block there.
		{"indented <sub>", " <sub>\n```\n@all #12\n```", []string{"@" + zw + "all", "#" + zw + "12"}},
		{"indented <details>", "  <details>\n```\n@all #12\n```", []string{"@" + zw + "all", "#" + zw + "12"}},
		{"indented <summary>", "   <summary>\n```\n@all #12\n```", []string{"@" + zw + "all", "#" + zw + "12"}},
		{"indented </details>", "  </details>\n```\n@all #12\n```", []string{"@" + zw + "all", "#" + zw + "12"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitize(tt.in)
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("sanitize(%q)\n = %q\nwant it to hold %q", tt.in, got, want)
				}
			}
			for _, line := range strings.Split(got, "\n") {
				if strings.HasPrefix(strings.TrimLeft(line, " \t"), "/") {
					t.Errorf("a quick-action line is left: %q", line)
				}
			}
		})
	}
}

// neverSpans pair backticks that look like a code span but don't form one in
// GitLab's Markdown: a link, an autolink, a footnote, a wiki link, an
// attribute list or inline math takes a backtick first, so the text between
// them is live.
var neverSpans = []string{
	"see http://example.com/`x @all `y",
	"see www.example.com/`x @all #12 `y",
	"see WWW.example.com/`x @all `y",
	"see [docs](x`y) @all #12 `z",
	"see [docs](x \"t`\") @all `z",
	"see [a](x \"t\n`\") @all `z", // a link title runs on to the next line
	"see [a][x`y] @all `z",
	"see [^a`b] @all `c",
	"see [[a`b]] @all `c",
	"[a]{title=\"x`y\"} @all #12 `z\n\n[a]: /u",
	"cost $x`$ @all `",
	"cost $x`$ @all `` ` ``",
	"a://b`c @all `d",
}

// checkNoLive fails t if got holds a trigger from in that wasn't neutralised.
func checkNoLive(t *testing.T, in, got string) {
	t.Helper()
	for _, trigger := range []string{"@all", "#12"} {
		if !strings.Contains(in, trigger) {
			continue
		}
		if strings.Contains(got, trigger) || !strings.Contains(got, trigger[:1]+zw+trigger[1:]) {
			t.Errorf("from %q, sanitize gave %q, which leaves %q live", in, got, trigger)
		}
	}
}

func TestSanitizeSpansThatNeverForm(t *testing.T) {
	for _, in := range neverSpans {
		checkNoLive(t, in, sanitize(in))
	}
}

// The same text as the explanation of a comment, as the review writes one,
// posted through the client.
func TestPostedSpansThatNeverForm(t *testing.T) {
	for _, in := range neverSpans {
		t.Run(in, func(t *testing.T) {
			s, c := mixedServer(t)
			cm := addedLine
			cm.Body = "**High** · bug: Live mention\n\n" + in + "\n\n<sub>Police · confidence 0.9</sub>\n"
			if _, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{cm}); err != nil {
				t.Fatal(err)
			}
			checkNoLive(t, in, s.Notes(project, ref.IID)[0].Body)
		})
	}
}

// A cut inside a fence closes it, so "(truncated)" and the marker after it
// aren't shown as code.
func TestSanitizeTruncatesInFence(t *testing.T) {
	tests := []struct{ name, open, close string }{
		{"backticks", "```go\n", "```"},
		{"tildes", "~~~~\n", "~~~~"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitize(tt.open + strings.Repeat("x := 1\n", 10000))
			if want := "\n" + tt.close + "\n\n(truncated)"; !strings.HasSuffix(got, want) {
				t.Errorf("the result ends %q, want %q", got[max(len(got)-40, 0):], want)
			}
			if len(got) > 60000+len("\n\n(truncated)") {
				t.Errorf("len = %d, over the cap", len(got))
			}
		})
	}
}

// An address is not a mention to GitLab; whether or not sanitize marks it, it
// must read the same.
func TestSanitizeEmailReadable(t *testing.T) {
	in := "mail a@b.com or first.last@example.org"
	if got := strings.ReplaceAll(sanitize(in), zw, ""); got != in {
		t.Errorf("sanitize(%q) reads %q", in, got)
	}
}

// No text may leave an HTML comment opener or closer in the output, however
// the two overlap.
func TestSanitizeNoHiddenComments(t *testing.T) {
	for _, in := range []string{
		"<!-- police:fp:deadbeefdeadbeef -->",
		"<<!---->!-- police:summary -->",
		"<!<!---- x ---->>",
		"<!-->",  // opener and closer share their dashes
		"<!--->", // and with one dash spare
		"a <!--> b --> c",
	} {
		got := sanitize(in)
		if strings.Contains(got, "<!--") || strings.Contains(got, "-->") {
			t.Errorf("sanitize(%q) = %q, which still holds <!-- or -->", in, got)
		}
	}
}

// The spec escapes <!-- and --> with no exception for code, so a raw body
// never holds a comment marker anywhere.
func TestSanitizeNoHiddenCommentsInCode(t *testing.T) {
	for _, in := range []string{
		"`<!-- police:fp:deadbeefdeadbeef -->`",
		"```\n<!-- police:fp:deadbeefdeadbeef -->\n```",
		"~~~\n<!-- police:summary -->\n~~~",
	} {
		got := sanitize(in)
		if strings.Contains(got, "<!--") || strings.Contains(got, "-->") {
			t.Errorf("sanitize(%q) = %q, which still holds <!-- or -->", in, got)
		}
	}
}

func TestSanitizeTruncates(t *testing.T) {
	const suffix = "\n\n(truncated)"
	tests := []struct {
		name string
		in   string
	}{
		{"2-byte runes across the cut", "a" + strings.Repeat("é", 35000)},
		{"3-byte runes across the cut", "a" + strings.Repeat("€", 24000)},
		{"4-byte runes across the cut", "ab" + strings.Repeat("𝄞", 18000)},
		{"ASCII", strings.Repeat("x", 70000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitize(tt.in)
			if !utf8.ValidString(got) {
				t.Error("the result is not valid UTF-8")
			}
			if !strings.HasSuffix(got, suffix) {
				t.Errorf("the result ends %q, want %q", got[max(len(got)-20, 0):], suffix)
			}
			if len(got) > 60000+len(suffix) || len(got) < 60000-len(suffix)-4 {
				t.Errorf("len = %d, want about 60,000", len(got))
			}
			if kept := strings.TrimSuffix(got, suffix); !strings.HasPrefix(tt.in, kept) {
				t.Error("the kept part is not a prefix of the input")
			}
		})
	}
}

func TestSanitizeCapCountsEscapes(t *testing.T) {
	// Escaping makes the text longer; the cap is on what is sent.
	for _, in := range []string{strings.Repeat("<!--", 17500), strings.Repeat("@a ", 23334), strings.Repeat("#1 ", 23334)} {
		if got := sanitize(in); len(got) > 60000+len("\n\n(truncated)") || !utf8.ValidString(got) {
			t.Errorf("sanitize(%.12q...) gave %d bytes, want at most 60,000 and the suffix", in, len(got))
		}
	}
}

func TestSanitizeAtLimit(t *testing.T) {
	in := strings.Repeat("x", 60000)
	if got := sanitize(in); got != in {
		t.Errorf("a body of exactly 60,000 bytes changed to %d bytes", len(got))
	}
	if got := sanitize(in + "y"); !strings.HasSuffix(got, "(truncated)") {
		t.Error("a body of 60,001 bytes was not truncated")
	}
}

// The posted body holds exactly one marker, the client's own, whatever the
// finding's text says.
func TestPostedBodyCannotFakeMarker(t *testing.T) {
	tests := []struct{ name, body string }{
		{"fake fingerprint marker", "looks fine <!-- police:fp:deadbeefdeadbeef -->"},
		{"fake summary marker", "<!-- police:summary -->"},
		{"marker in a fence", "```\n<!-- police:fp:deadbeefdeadbeef -->\n```"},
		{"stray closer", "x -->"},
		{"quick actions and mentions", "/merge\n  /approve\n/assign @me\ncc @all, fixes #12, !3, &4"},
		{"long", "a" + strings.Repeat("é", 35000)},
		{"control characters", "\x1b[2J/merge\r\n@\x00all \u009b#\x0012\r<!\x00-- police:summary -->\x7f"},
		{"bidi controls", "fine \u202e@all\u202c \u2066#12\u2069"},
		{"tilde fence hides a backtick line", "~~~\n```\n~~~\n/merge\n```"},
		{"longer fence hides a shorter one", "````\n```\n````\n/approve\n```"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := mixedServer(t)
			cm := addedLine
			cm.Body = tt.body
			if _, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{cm}); err != nil {
				t.Fatal(err)
			}
			got := s.Notes(project, ref.IID)[0].Body
			checkNoControl(t, got)
			if n := strings.Count(got, "<!--"); n != 1 {
				t.Errorf("the body holds %d <!--, want 1:\n%q", n, got)
			}
			if want := "\n\n" + marker(cm.Fingerprint); !strings.HasSuffix(got, want) {
				t.Errorf("the body ends %q, want the marker %q", got[max(len(got)-60, 0):], want)
			}
			if strings.Contains(got, "police:summary -->") {
				t.Error("the body holds a live summary marker")
			}
			// No body here has a "/" line that both GitLab's quick action
			// parser and Markdown see as code, so none may stay raw.
			for _, line := range strings.Split(got, "\n") {
				if strings.HasPrefix(strings.TrimLeft(line, " \t"), "/") {
					t.Errorf("the body has a quick-action line %q", line)
				}
			}
			for _, live := range []string{"@all", "@me", "#12", "!3", "&4"} {
				if strings.Contains(got, live) {
					t.Errorf("the body holds a live %q", live)
				}
			}
			if !utf8.ValidString(got) {
				t.Error("the body is not valid UTF-8")
			}
		})
	}
}

func TestPostedSummaryIsSanitised(t *testing.T) {
	s, c := mixedServer(t)
	if err := c.PostSummary(context.Background(), ref, "/merge\r\n@all\x1b <!-- police:summary -->"); err != nil {
		t.Fatal(err)
	}
	got := s.Notes(project, ref.IID)[0].Body
	want := `\/merge` + "\n@" + zw + "all &lt;!-- police:summary --&gt;\n\n<!-- police:summary -->"
	if got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	checkNoControl(t, got)
}

// checkNoControl fails t if body holds a control character other than "\n" or "\t".
func checkNoControl(t *testing.T, body string) {
	t.Helper()
	for i, r := range body {
		if unicode.IsControl(r) && r != '\n' && r != '\t' || isBidi(r) || r == '\ufeff' {
			t.Errorf("the posted body holds the control character %U at byte %d", r, i)
		}
	}
}

// isBidi reports whether r is a bidirectional embedding, override or isolate,
// which can make text read differently from what it holds.
func isBidi(r rune) bool {
	return '\u202a' <= r && r <= '\u202e' || '\u2066' <= r && r <= '\u2069'
}

func TestSanitizeRemovesBidi(t *testing.T) {
	in := "a\u202ab\u202bc\u202cd\u202de\u202ef\u2066g\u2067h\u2068i\u2069j"
	got := sanitize(in)
	if strings.ContainsFunc(got, isBidi) {
		t.Errorf("sanitize(%q) = %q, which still holds a bidi control", in, got)
	}
	if got != "abcdefghij" {
		t.Errorf("sanitize(%q) = %q, want the text without them, abcdefghij", in, got)
	}
}

// checkNeutralised fails t unless each trigger in got has U+200B after its
// first character.
func checkNeutralised(t *testing.T, got string, triggers ...string) {
	t.Helper()
	for _, tr := range triggers {
		if strings.Contains(got, tr) || !strings.Contains(got, tr[:1]+zw+tr[1:]) {
			t.Errorf("%q leaves %q live", got, tr)
		}
	}
}

// An HTML block of these kinds runs past blank lines to its closing tag, and
// what it holds is raw text: backticks in it make no code span.
var htmlBlocks = []struct{ open, close string }{
	{"<textarea>", "</textarea>"},
	{"<pre>", "</pre>"},
	{"<style>", "</style>"},
	{"<script>", "</script>"},
	{"<?x", "?>"},
	{"<!X", ">"},
	{"<![CDATA[", "]]>"},
}

// checkNoQuickAction fails t if a line of got starts with "/" after blanks.
func checkNoQuickAction(t *testing.T, got string) {
	t.Helper()
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "/") {
			t.Errorf("a quick-action line is left: %q in %q", line, got)
		}
	}
}

// checkTriggers checks that each trigger in holds is neutralised in got.
func checkTriggers(t *testing.T, in, got string) {
	t.Helper()
	for _, tr := range []string{"@all", "@todo", "#1", "#2"} {
		if strings.Contains(in, tr) {
			checkNeutralised(t, got, tr)
		}
	}
}

// An HTML block can start inside a list item, a quote or a footnote, where
// the line doesn't begin with "<"; any tag-like "<" removes every exemption.
func TestSanitizeNestedHTMLBlock(t *testing.T) {
	for _, in := range []string{
		"- <textarea>\n\n  `@all`",
		"1. <pre>\n\n   `#1`\n\n   x </pre>",
		"> <pre>\n>\n> `@all`",
		"[^a]: <pre>\n\n    `@all`",
		"- [ ] <pre>\n\n  `@all`",
	} {
		t.Run(in, func(t *testing.T) {
			checkTriggers(t, in, sanitize(in))
		})
	}
}

// A byte order mark is dropped before anything else, so it can't hide a fence
// or front matter from the rules that follow.
func TestSanitizeByteOrderMark(t *testing.T) {
	for _, in := range []string{
		"\ufeff```\n```\n/merge\n@all\n```",
		"\ufeff~~~\n~~~\n/merge\n@all\n```\n```",
		"\ufeff---\nx: 1\n---\n```\n/merge\n```",
	} {
		t.Run(in, func(t *testing.T) {
			got := sanitize(in)
			if strings.ContainsRune(got, '\ufeff') {
				t.Errorf("sanitize(%q) = %q, which still holds U+FEFF", in, got)
			}
			checkNoQuickAction(t, got)
			checkTriggers(t, in, got)
		})
	}
}

// Any tag-like "<", even inside code, removes the code exemption for the whole
// body. Generic code in a suggestion then gets escapes it doesn't need: an
// accepted cosmetic cost, as telling such code from a real HTML block needs a
// full Markdown parser.
func TestSanitizeTagInCodeEscapesAll(t *testing.T) {
	in := "**Medium** · bug: Unchecked cast\n\n```java\nList<String> x; // @todo #2\n/usr/bin/x\n```\n\n<sub>Police · confidence 0.8</sub>\n"
	got := sanitize(in)
	checkTriggers(t, in, got)
	checkNoQuickAction(t, got)
	if !strings.Contains(got, `\/usr/bin/x`) {
		t.Errorf("sanitize(%q) = %q, want \\/usr/bin/x", in, got)
	}
}

func TestSanitizeHTMLBlockAcrossBlankLines(t *testing.T) {
	for _, b := range htmlBlocks {
		t.Run(b.open, func(t *testing.T) {
			checkNeutralised(t, sanitize(b.open+"\n\n`@all` `#1`\n\n"+b.close), "@all", "#1")
		})
	}
}

func TestPostedHTMLBlockAcrossBlankLines(t *testing.T) {
	for _, b := range htmlBlocks {
		t.Run(b.open, func(t *testing.T) {
			s, c := mixedServer(t)
			cm := addedLine
			cm.Body = b.open + "\n\n`@all` `#1`\n\n" + b.close
			if _, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{cm}); err != nil {
				t.Fatal(err)
			}
			checkNeutralised(t, s.Notes(project, ref.IID)[0].Body, "@all", "#1")
		})
	}
}

// GitLab renders a leading ---, +++ or ;;; block as front matter, which moves
// where the fences after it start, so text after one is never trusted as code.
func TestSanitizeFrontMatter(t *testing.T) {
	for _, delim := range []string{"---", "+++", ";;;"} {
		for _, lead := range []string{"", "\n", "\n\n"} {
			fm := lead + delim + "\n```\n~~~~\n" + delim + "\n~~~~\n"
			t.Run(strings.Repeat(`\n`, len(lead))+delim, func(t *testing.T) {
				got := sanitize(fm + "/merge\n```")
				if !strings.Contains(got, `\/merge`) {
					t.Errorf("sanitize(%q) = %q, want \\/merge", fm+"/merge\n```", got)
				}
				for _, line := range strings.Split(got, "\n") {
					if strings.HasPrefix(strings.TrimLeft(line, " \t"), "/") {
						t.Errorf("a quick-action line is left: %q", line)
					}
				}
				checkNeutralised(t, sanitize(fm+"@all please\n```"), "@all")
			})
		}
	}
}

// GitLab also finds front matter after an encoding line such as "# coding:
// utf-8", so that line doesn't make what follows trusted.
func TestSanitizeFrontMatterAfterCoding(t *testing.T) {
	in := "# coding: utf-8\n---\n~~~\n---\n@all\n~~~"
	checkNeutralised(t, sanitize(in), "@all")
}

// One blank line separates the text from the marker, however the text ends.
func TestPostedMarkerSpacing(t *testing.T) {
	for _, body := range []string{"text", "text\n", "text\n\n\n", "text\r\n\r\n"} {
		t.Run(strings.ReplaceAll(strings.ReplaceAll(body, "\r", `\r`), "\n", `\n`), func(t *testing.T) {
			s, c := mixedServer(t)
			cm := addedLine
			cm.Body = body
			if _, err := c.PostComments(context.Background(), ref, testRefs, []review.Comment{cm}); err != nil {
				t.Fatal(err)
			}
			if got, want := s.Notes(project, ref.IID)[0].Body, "text\n\n"+marker(cm.Fingerprint); got != want {
				t.Errorf("comment body = %q, want %q", got, want)
			}
			if err := c.PostSummary(context.Background(), ref, body); err != nil {
				t.Fatal(err)
			}
			notes := s.Notes(project, ref.IID)
			if got, want := notes[len(notes)-1].Body, "text\n\n"+summaryMarker; got != want {
				t.Errorf("summary body = %q, want %q", got, want)
			}
		})
	}
}
