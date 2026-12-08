package diff

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

func TestParseHunkHeader(t *testing.T) {
	tests := []struct {
		name string
		line string
		want Hunk
	}{
		{
			name: "full ranges and section",
			line: "@@ -12,7 +12,9 @@ func handle(w http.ResponseWriter)",
			want: Hunk{OldStart: 12, OldLines: 7, NewStart: 12, NewLines: 9, Section: "func handle(w http.ResponseWriter)"},
		},
		{
			name: "no section",
			line: "@@ -1,3 +1,4 @@",
			want: Hunk{OldStart: 1, OldLines: 3, NewStart: 1, NewLines: 4},
		},
		{
			name: "missing counts mean one line",
			line: "@@ -1 +1 @@",
			want: Hunk{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1},
		},
		{
			name: "missing count on one side only",
			line: "@@ -1 +1,3 @@",
			want: Hunk{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 3},
		},
		{
			name: "new file starts at zero",
			line: "@@ -0,0 +1,2 @@",
			want: Hunk{OldStart: 0, OldLines: 0, NewStart: 1, NewLines: 2},
		},
		{
			name: "deleted file",
			line: "@@ -1 +0,0 @@",
			want: Hunk{OldStart: 1, OldLines: 1, NewStart: 0, NewLines: 0},
		},
		{
			name: "section containing @@",
			line: "@@ -1,2 +1,2 @@ func f() // @@ marker",
			want: Hunk{OldStart: 1, OldLines: 2, NewStart: 1, NewLines: 2, Section: "func f() // @@ marker"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseHunkHeader(tt.line)
			if err != nil {
				t.Fatalf("parseHunkHeader(%q) returned error: %v", tt.line, err)
			}
			// Hunk holds a []Line, and slices can't be compared with ==,
			// so the whole struct can't be either. DeepEqual walks into it.
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseHunkHeader(%q)\n got %+v\nwant %+v", tt.line, got, tt.want)
			}
		})
	}
}

func TestParseHunkHeaderErrors(t *testing.T) {
	tests := []struct {
		name string
		line string
	}{
		{"empty", ""},
		{"not a hunk header", "diff --git a/x b/x"},
		{"no closing at-at", "@@ -1,2 +1,2"},
		{"only one range", "@@ -1,2 @@"},
		{"old range has wrong sign", "@@ +1,2 +1,2 @@"},
		{"new range has wrong sign", "@@ -1,2 -1,2 @@"},
		{"start is not a number", "@@ -x,2 +1,2 @@"},
		{"count is not a number", "@@ -1,x +1,2 @@"},
		{"negative start", "@@ --1,2 +1,2 @@"},
		{"negative count", "@@ -1,-2 +1,2 @@"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseHunkHeader(tt.line); err == nil {
				t.Errorf("parseHunkHeader(%q) = nil error, want an error", tt.line)
			}
		})
	}
}

func TestParseHunkHeaderCombined(t *testing.T) {
	// A merge commit's combined diff: three "@" and one old range per parent.
	const line = "@@@ -1,5 -1,5 +1,5 @@@"
	_, err := parseHunkHeader(line)
	if !errors.Is(err, ErrCombinedDiff) {
		t.Errorf("parseHunkHeader(%q) error = %v, want ErrCombinedDiff", line, err)
	}
}

func TestParsePath(t *testing.T) {
	tests := []struct {
		name   string
		s      string
		prefix string
		want   string
	}{
		{"old side", "a/main.go", "a/", "main.go"},
		{"new side, nested", "b/internal/diff/parse.go", "b/", "internal/diff/parse.go"},
		{"dev null", "/dev/null", "a/", ""},
		{"space in path ends in a tab", "a/my file.txt\t", "a/", "my file.txt"},
		// "\xc3\xa9" is é spelled as bytes, the way the fixture script does it,
		// so no editor can turn it into a different but similar-looking é.
		{"quoted, prefix inside the quotes", `"a/caf\303\251.go"`, "a/", "caf\xc3\xa9.go"},
		{"quoted tab and quote", `"b/say \"hi\"\there.txt"`, "b/", "say \"hi\"\there.txt"},
		{"rename line has no prefix", "old name.txt", "", "old name.txt"},
		{"quoted rename line", `"caf\303\251.go"`, "", "caf\xc3\xa9.go"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePath(tt.s, tt.prefix)
			if err != nil {
				t.Fatalf("parsePath(%q, %q) returned error: %v", tt.s, tt.prefix, err)
			}
			if got != tt.want {
				t.Errorf("parsePath(%q, %q) = %q, want %q", tt.s, tt.prefix, got, tt.want)
			}
		})
	}
}

func TestParsePathErrors(t *testing.T) {
	tests := []struct {
		name   string
		s      string
		prefix string
	}{
		{"empty", "", "a/"},
		{"prefix only", "a/", "a/"},
		{"wrong side", "b/main.go", "a/"},
		{"no prefix (diff.noprefix)", "main.go", "a/"},
		{"mnemonic prefix", "i/main.go", "a/"},
		{"unterminated quote", `"a/caf\303\251.go`, "a/"},
		{"bad escape", `"a/x\q.go"`, "a/"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := parsePath(tt.s, tt.prefix); err == nil {
				t.Errorf("parsePath(%q, %q) = %q, nil error; want an error", tt.s, tt.prefix, got)
			}
		})
	}
}

func TestDiffGitPath(t *testing.T) {
	tests := []struct {
		name string
		rest string
		want string
	}{
		{"plain", "a/main.go b/main.go", "main.go"},
		{"space in path", "a/my file.txt b/my file.txt", "my file.txt"},
		{"path containing b/", "a/x b/y b/x b/y", "x b/y"},
		{"quoted", `"a/caf\303\251.go" "b/caf\303\251.go"`, "caf\xc3\xa9.go"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := diffGitPath(tt.rest)
			if err != nil {
				t.Fatalf("diffGitPath(%q) returned error: %v", tt.rest, err)
			}
			if got != tt.want {
				t.Errorf("diffGitPath(%q) = %q, want %q", tt.rest, got, tt.want)
			}
		})
	}
}

func TestDiffGitPathErrors(t *testing.T) {
	tests := []struct {
		name string
		rest string
	}{
		{"empty", ""},
		{"even length", "a/x b/xy"},
		{"no space in the middle", "a/xy_b/xy"},
		{"rename", "a/old.txt b/new.txt"},
		{"bad old prefix", "b/x.go a/x.go"},
		{"bad new prefix", "a/x.go c/x.go"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := diffGitPath(tt.rest); err == nil {
				t.Errorf("diffGitPath(%q) = %q, nil error; want an error", tt.rest, got)
			}
		})
	}
}

// TestPathsFromFixtures runs the path helpers on header lines that git
// really wrote, so the hand-made cases above can't drift from git's format.
func TestPathsFromFixtures(t *testing.T) {
	// Functions are values in Go: these three each fix the prefix, so every
	// row's parse field has the same type as diffGitPath.
	oldSide := func(s string) (string, error) { return parsePath(s, "a/") }
	newSide := func(s string) (string, error) { return parsePath(s, "b/") }
	noPrefix := func(s string) (string, error) { return parsePath(s, "") }

	tests := []struct {
		file   string // in testdata/diffs
		marker string // the header line starts with this
		parse  func(string) (string, error)
		want   string
	}{
		{"quoted-path.diff", "--- ", oldSide, "caf\xc3\xa9.go"},
		{"quoted-path.diff", "+++ ", newSide, "caf\xc3\xa9.go"},
		{"quoted-path.diff", "diff --git ", diffGitPath, "caf\xc3\xa9.go"},
		{"space-in-path.diff", "--- ", oldSide, "my file.txt"},
		{"space-in-path.diff", "diff --git ", diffGitPath, "my file.txt"},
		{"new-file.diff", "--- ", oldSide, ""},
		{"new-file.diff", "+++ ", newSide, "new.txt"},
		{"deleted-file.diff", "+++ ", newSide, ""},
		{"rename-pure.diff", "rename from ", noPrefix, "oldname.txt"},
		{"rename-pure.diff", "rename to ", noPrefix, "newname.txt"},
		{"mode-only.diff", "diff --git ", diffGitPath, "exec.sh"},
		{"binary.diff", "diff --git ", diffGitPath, "bin.png"},
	}

	for _, tt := range tests {
		name := fmt.Sprintf("%s %s", tt.file, strings.TrimSpace(tt.marker))
		t.Run(name, func(t *testing.T) {
			line := fixtureLine(t, tt.file, tt.marker)
			got, err := tt.parse(line)
			if err != nil {
				t.Fatalf("%q returned error: %v", line, err)
			}
			if got != tt.want {
				t.Errorf("%q gave %q, want %q", line, got, tt.want)
			}
		})
	}
}

// fixtureLine returns the first line of testdata/diffs/<file> that starts
// with marker, with the marker cut off.
func fixtureLine(t *testing.T, file, marker string) string {
	t.Helper() // failures point at the caller's line, not this one

	data, err := os.ReadFile(filepath.Join("testdata", "diffs", file))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, marker); ok {
			return rest
		}
	}
	t.Fatalf("%s has no line starting with %q", file, marker)
	return "" // never reached: t.Fatalf stops the test, but Go still wants a return
}

// lines joins its arguments into the text of a diff, one per line. Test input
// written this way shows each line's leading space; in a multi-line raw
// string, an editor's auto-indent could add or remove one unseen.
func lines(ls ...string) string {
	return strings.Join(ls, "\n") + "\n"
}

// contextLine, removedLine and addedLine build the Lines a test expects,
// which keeps the tables below short.
func contextLine(content string, oldNum, newNum int) Line {
	return Line{Kind: LineContext, Content: content, OldNum: oldNum, NewNum: newNum}
}

func removedLine(content string, oldNum int) Line {
	return Line{Kind: LineRemoved, Content: content, OldNum: oldNum}
}

func addedLine(content string, newNum int) Line {
	return Line{Kind: LineAdded, Content: content, NewNum: newNum}
}

func TestParse(t *testing.T) {
	// Two cases below parse to the same thing: a.txt with its one line
	// changed from "old" to "new".
	oneLineChanged := []FileDiff{{
		OldPath: "a.txt",
		NewPath: "a.txt",
		Hunks: []Hunk{{
			OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1,
			Lines: []Line{removedLine("old", 1), addedLine("new", 1)},
		}},
	}}

	tests := []struct {
		name  string
		input string
		want  []FileDiff
	}{
		{
			name:  "empty input",
			input: "",
			want:  nil,
		},
		{
			name: "line numbers in both files",
			input: lines(
				"diff --git a/f.go b/f.go",
				"index 1111111..2222222 100644",
				"--- a/f.go",
				"+++ b/f.go",
				"@@ -3,4 +3,5 @@ func f() {",
				" keep",
				"-gone",
				"+new1",
				"+new2",
				" keep2",
				" keep3",
				"@@ -20,2 +21 @@",
				"-x",
				" y",
			),
			want: []FileDiff{{
				OldPath: "f.go",
				NewPath: "f.go",
				Hunks: []Hunk{
					{
						OldStart: 3, OldLines: 4, NewStart: 3, NewLines: 5, Section: "func f() {",
						Lines: []Line{
							contextLine("keep", 3, 3),
							removedLine("gone", 4),
							addedLine("new1", 4),
							addedLine("new2", 5),
							contextLine("keep2", 5, 6), // one line further down in the new file
							contextLine("keep3", 6, 7),
						},
					},
					{
						// Each hunk counts from its own header, not from the hunk before.
						OldStart: 20, OldLines: 2, NewStart: 21, NewLines: 1,
						Lines: []Line{
							removedLine("x", 20),
							contextLine("y", 21, 21),
						},
					},
				},
			}},
		},
		{
			name: "files with no hunks",
			input: lines(
				"diff --git a/run.sh b/run.sh",
				"old mode 100644",
				"new mode 100755",
				"diff --git a/empty.txt b/empty.txt",
				"new file mode 100644",
				"index 0000000..e69de29",
				"diff --git a/old.txt b/old.txt",
				"deleted file mode 100644",
				"index e69de29..0000000",
				"diff --git a/logo.png b/logo.png",
				"index 68a4d3c..aec67a1 100644",
				"Binary files a/logo.png and b/logo.png differ",
				"diff --git a/old name.txt b/new name.txt",
				"similarity index 100%",
				"rename from old name.txt",
				"rename to new name.txt",
			),
			want: []FileDiff{
				{OldPath: "run.sh", NewPath: "run.sh"}, // mode change only
				{NewPath: "empty.txt"},                 // new and empty
				{OldPath: "old.txt"},                   // deleted; it was empty
				{OldPath: "logo.png", NewPath: "logo.png", IsBinary: true},
				{OldPath: "old name.txt", NewPath: "new name.txt"}, // renamed, not edited
			},
		},
		{
			name: "text before the first file is skipped",
			input: lines(
				"commit 0123456789abcdef0123456789abcdef01234567",
				"",
				"    Explain --- and @@ in the commit message",
				"",
				"diff --git a/a.txt b/a.txt",
				"--- a/a.txt",
				"+++ b/a.txt",
				"@@ -1 +1 @@",
				"-old",
				"+new",
			),
			want: oneLineChanged,
		},
		{
			name: "no newline at end of file",
			input: lines(
				"diff --git a/a.txt b/a.txt",
				"--- a/a.txt",
				"+++ b/a.txt",
				"@@ -1 +1 @@",
				"-old",
				`\ No newline at end of file`,
				"+new",
				`\ No newline at end of file`,
			),
			want: oneLineChanged,
		},
		{
			name: "context line trimmed to empty",
			input: lines(
				"diff --git a/a.txt b/a.txt",
				"--- a/a.txt",
				"+++ b/a.txt",
				"@@ -1,3 +1,3 @@",
				" first",
				"", // was " ", an empty line of the file, until an editor trimmed the space
				"-old",
				"+new",
			),
			want: []FileDiff{{
				OldPath: "a.txt",
				NewPath: "a.txt",
				Hunks: []Hunk{{
					OldStart: 1, OldLines: 3, NewStart: 1, NewLines: 3,
					Lines: []Line{
						contextLine("first", 1, 1),
						contextLine("", 2, 2),
						removedLine("old", 3),
						addedLine("new", 3),
					},
				}},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(strings.NewReader(tt.input))
			if err != nil {
				t.Fatalf("Parse returned error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Parse\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	// head starts a file section; most cases below go on from it.
	const head = "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n"

	tests := []struct {
		name     string
		input    string
		wantLine int // the line the error should name
	}{
		{"input ends inside a hunk", head + lines("@@ -1,2 +1,2 @@", " x"), 5},
		{"next file starts inside a hunk", head + lines("@@ -1,2 +1,2 @@", " x", "diff --git a/b.txt b/b.txt"), 6},
		{"more old lines than the header says", head + lines("@@ -1 +1,2 @@", "-x", "-y"), 6},
		{"more new lines than the header says", head + lines("@@ -1,2 +1 @@", "+x", "+y"), 6},
		{"bad hunk header", head + lines("@@ -x +1 @@"), 4},
		{"bad path", lines("diff --git a/a.txt b/a.txt", "--- x/a.txt"), 2},
		{"no path, at the end of the input", lines("diff --git a/old.txt b/new.txt", "old mode 100644"), 2},
		{"no path, when the next file starts", lines("diff --git a/old.txt b/new.txt", "diff --git a/b.txt b/b.txt"), 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(strings.NewReader(tt.input))
			if err == nil {
				t.Fatalf("Parse = %+v, nil error; want an error", got)
			}
			if want := fmt.Sprintf("diff: line %d: ", tt.wantLine); !strings.HasPrefix(err.Error(), want) {
				t.Errorf("error %q does not start with %q", err, want)
			}
		})
	}
}

func TestParseCombined(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"diff --cc line", lines("diff --cc a.txt", "index 65548d2,b6c67c2..291236f")},
		{"@@@ hunk header", lines("diff --git a/a.txt b/a.txt", "--- a/a.txt", "+++ b/a.txt", "@@@ -1 -1 +1 @@@")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(tt.input)); !errors.Is(err, ErrCombinedDiff) {
				t.Errorf("Parse error = %v, want ErrCombinedDiff", err)
			}
		})
	}
}

// TestParseReadError checks that Parse reports an error from its reader, such
// as a broken pipe, instead of taking it for the end of the input.
func TestParseReadError(t *testing.T) {
	errRead := errors.New("read failed")
	// MultiReader reads its readers one after the other: here one line of
	// diff, then a reader that always fails.
	r := io.MultiReader(strings.NewReader("diff --git a/a.txt b/a.txt\n"), iotest.ErrReader(errRead))

	_, err := Parse(r)
	if !errors.Is(err, errRead) {
		t.Fatalf("Parse error = %v, want %v", err, errRead)
	}
	if want := "diff: line 2: "; !strings.HasPrefix(err.Error(), want) {
		t.Errorf("error %q does not start with %q", err, want)
	}
}

// parseFixture parses testdata/diffs/<file> and fails the test on an error.
func parseFixture(t *testing.T, file string) []FileDiff {
	t.Helper()

	f, err := os.Open(filepath.Join("testdata", "diffs", file))
	if err != nil {
		t.Fatal(err)
	}
	// defer runs f.Close when parseFixture returns, whichever way it returns,
	// so the file is closed even when Parse fails and t.Fatalf stops the test.
	defer f.Close()

	files, err := Parse(f) // an *os.File is an io.Reader, so Parse reads it as it is
	if err != nil {
		t.Fatalf("Parse(%s) returned error: %v", file, err)
	}
	return files
}

// fixtureWants is what each small fixture should parse to, keyed by file
// name. It is a map rather than a test table so that TestParseMixed can look
// fixtures up by name.
var fixtureWants = map[string][]FileDiff{
	// Two files, three hunks; the second hunk of a.txt has a section.
	"multi-file-multi-hunk.diff": {
		{OldPath: "a.txt", NewPath: "a.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 5, NewStart: 1, NewLines: 5, Lines: []Line{
				contextLine("alpha", 1, 1),
				removedLine("bravo", 2),
				addedLine("bravo-CHANGED", 2),
				contextLine("charlie", 3, 3),
				contextLine("delta", 4, 4),
				contextLine("echo", 5, 5),
			}},
			{OldStart: 7, OldLines: 6, NewStart: 7, NewLines: 6, Section: "foxtrot", Lines: []Line{
				contextLine("golf", 7, 7),
				contextLine("hotel", 8, 8),
				contextLine("india", 9, 9),
				removedLine("juliet", 10),
				addedLine("juliet-CHANGED", 10),
				contextLine("kilo", 11, 11),
				contextLine("lima", 12, 12),
			}},
		}},
		{OldPath: "b.txt", NewPath: "b.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 3, NewStart: 1, NewLines: 4, Lines: []Line{
				contextLine("one", 1, 1),
				contextLine("two", 2, 2),
				contextLine("three", 3, 3),
				addedLine("four", 4),
			}},
		}},
	},

	// "--- /dev/null": no old path; the hunk starts at -0,0.
	"new-file.diff": {
		{NewPath: "new.txt", Hunks: []Hunk{
			{OldStart: 0, OldLines: 0, NewStart: 1, NewLines: 2, Lines: []Line{
				addedLine("brand new", 1),
				addedLine("second line", 2),
			}},
		}},
	},

	// "+++ /dev/null": no new path; the hunk ends at +0,0.
	"deleted-file.diff": {
		{OldPath: "gone.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 1, NewStart: 0, NewLines: 0, Lines: []Line{
				removedLine("doomed", 1),
			}},
		}},
	},

	// No "---"/"+++" lines and no hunks: the rename lines give both paths.
	"rename-pure.diff": {
		{OldPath: "oldname.txt", NewPath: "newname.txt"},
	},

	// A rename plus a hunk.
	"rename-edit.diff": {
		{OldPath: "renmod.txt", NewPath: "renamed-mod.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 4, NewStart: 1, NewLines: 4, Lines: []Line{
				contextLine("a", 1, 1),
				removedLine("b", 2),
				addedLine("B", 2),
				contextLine("c", 3, 3),
				contextLine("d", 4, 4),
			}},
		}},
	},

	// Only the mode changed: no "---"/"+++" lines, so the path comes from
	// the "diff --git" line.
	"mode-only.diff": {
		{OldPath: "exec.sh", NewPath: "exec.sh"},
	},

	// "Binary files ... differ" and no hunks.
	"binary.diff": {
		{OldPath: "bin.png", NewPath: "bin.png", IsBinary: true},
	},

	// "\ No newline at end of file" is not a line of the file.
	"no-newline-eof.diff": {
		{OldPath: "nonl.txt", NewPath: "nonl.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 2, NewStart: 1, NewLines: 2, Lines: []Line{
				contextLine("line1", 1, 1),
				removedLine("line2", 2),
				addedLine("line2", 2),
			}},
		}},
	},

	// Every hunk line ends in "\r\n"; no "\r" may end up in Content.
	"crlf.diff": {
		{OldPath: "crlf.txt", NewPath: "crlf.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 3, NewStart: 1, NewLines: 3, Lines: []Line{
				contextLine("win1", 1, 1),
				removedLine("win2", 2),
				addedLine("win2-CHANGED", 2),
				contextLine("win3", 3, 3),
			}},
		}},
	},

	// The removed line "-- note" shows as "--- note", which looks like a
	// file header.
	"removed-double-dash.diff": {
		{OldPath: "dashes.txt", NewPath: "dashes.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 3, NewStart: 1, NewLines: 2, Lines: []Line{
				contextLine("keep", 1, 1),
				removedLine("-- note", 2),
				contextLine("tail", 3, 2),
			}},
		}},
	},

	// The " " of an empty context line was trimmed to "".
	"empty-context-line.diff": {
		{OldPath: "blank.txt", NewPath: "blank.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 4, NewStart: 1, NewLines: 4, Lines: []Line{
				contextLine("first", 1, 1),
				contextLine("", 2, 2),
				contextLine("third", 3, 3),
				removedLine("fourth", 4),
				addedLine("FOURTH", 4),
			}},
		}},
	},

	// A quoted path with octal escapes; "\xc3\xa9" is é as bytes.
	"quoted-path.diff": {
		{OldPath: "caf\xc3\xa9.go", NewPath: "caf\xc3\xa9.go", Hunks: []Hunk{
			{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 3, Lines: []Line{
				contextLine("package cafe", 1, 1),
				addedLine("", 2),
				addedLine("func Brew() {}", 3),
			}},
		}},
	},

	// A path with a space: the "---"/"+++" lines end in a tab.
	"space-in-path.diff": {
		{OldPath: "my file.txt", NewPath: "my file.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []Line{
				removedLine("hello", 1),
				addedLine("hello there", 1),
			}},
		}},
	},

	// "@@ -1 +1 @@": no counts, so one line each.
	"one-line-ranges.diff": {
		{OldPath: "oneline.txt", NewPath: "oneline.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []Line{
				removedLine("solo", 1),
				addedLine("duo", 1),
			}},
		}},
	},

	// A 70,001-byte line, past bufio.Scanner's default 64 KiB limit.
	"long-line.diff": {
		{OldPath: "long.txt", NewPath: "long.txt", Hunks: []Hunk{
			{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 2, Lines: []Line{
				contextLine("short", 1, 1),
				addedLine(strings.Repeat("X", 70_000), 2), // "_" only makes the number easier to read
			}},
		}},
	},
}

// TestParseFixtures parses each small fixture, real git output made for one
// edge case, and compares the whole result.
func TestParseFixtures(t *testing.T) {
	// Ranging over a map visits its keys in a random order, on purpose: Go
	// changes it from run to run so no code can come to depend on one.
	for file, want := range fixtureWants {
		t.Run(file, func(t *testing.T) {
			got := parseFixture(t, file)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Parse(%s)\n got %+v\nwant %+v", file, got, want)
			}
		})
	}
}

// TestParseMixed checks that nothing carries over from one file to the next:
// mixed.diff holds 15 of the small fixtures' files back to back, and must
// parse to their results in the same order.
func TestParseMixed(t *testing.T) {
	// In mixed.diff, blank.txt's empty context line still has its " ". It
	// parses the same as the trimmed one in empty-context-line.diff.
	order := []string{
		"multi-file-multi-hunk.diff", // a.txt and b.txt
		"binary.diff",
		"empty-context-line.diff",
		"quoted-path.diff",
		"crlf.diff",
		"removed-double-dash.diff",
		"mode-only.diff",
		"deleted-file.diff",
		"space-in-path.diff",
		"new-file.diff",
		"rename-pure.diff",
		"no-newline-eof.diff",
		"one-line-ranges.diff",
		"rename-edit.diff",
	}

	var want []FileDiff
	for _, file := range order {
		// "..." passes the slice's elements one by one, so append adds all
		// of that fixture's files, not the slice as one element.
		want = append(want, fixtureWants[file]...)
	}

	got := parseFixture(t, "mixed.diff")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Parse(mixed.diff)\n got %+v\nwant %+v", got, want)
	}
}

// TestParseLargeFixtures checks the bigger real diffs by their totals.
// "git apply --numstat" gives the same files and line counts, and
// "grep -c '^@@'" the same number of hunks.
func TestParseLargeFixtures(t *testing.T) {
	tests := []struct {
		file                         string
		files, hunks, added, removed int
	}{
		{"police-1.0-cli-skeleton.diff", 4, 4, 200, 0},
		{"police-1.1-core-types.diff", 5, 5, 314, 0},
		{"xcrypto-v0.57.0-v0.58.0.diff", 43, 103, 3592, 174},
	}

	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			got := parseFixture(t, tt.file)

			var hunks, added, removed int
			for _, f := range got {
				hunks += len(f.Hunks)
				for _, h := range f.Hunks {
					for _, l := range h.Lines {
						switch l.Kind {
						case LineAdded:
							added++
						case LineRemoved:
							removed++
						}
					}
				}
			}

			if len(got) != tt.files || hunks != tt.hunks || added != tt.added || removed != tt.removed {
				t.Errorf("got %d files, %d hunks, +%d -%d; want %d files, %d hunks, +%d -%d",
					len(got), hunks, added, removed, tt.files, tt.hunks, tt.added, tt.removed)
			}
		})
	}
}

func TestParseCombinedFixture(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "diffs", "merge-combined.diff"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if _, err := Parse(f); !errors.Is(err, ErrCombinedDiff) {
		t.Errorf("Parse error = %v, want ErrCombinedDiff", err)
	}
}
