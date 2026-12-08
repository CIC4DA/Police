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
