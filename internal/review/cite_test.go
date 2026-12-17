package review

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/CIC4DA/police/internal/diff"
)

// twoHunks is an edit with two hunks. Its added and context lines are new-file
// lines 10–13, 41 and 42; the removed lines were old lines 11 and 41.
const twoHunks = "diff --git a/main.go b/main.go\n" +
	"--- a/main.go\n" +
	"+++ b/main.go\n" +
	"@@ -10,3 +10,4 @@ func main() {\n" +
	" \tname := os.Args[1]\n" +
	"-\tf := open(name)\n" +
	"+\tf, err := os.Open(name)\n" +
	"+\t_ = err\n" +
	" \tdefer f.Close()\n" +
	"@@ -40,2 +41,2 @@ func helper() {\n" +
	" \tx := 1\n" +
	"-\ty := 2\n" +
	"+\ty := 3\n"

// at returns a finding on line, told apart by its title.
func at(line int, title string) Finding {
	return Finding{File: "main.go", Line: line, Severity: SeverityHigh, Title: title}
}

func TestCitableLines(t *testing.T) {
	tests := []struct {
		name string
		diff string
		want []int
	}{
		{name: "edit", diff: twoHunks, want: []int{10, 11, 12, 13, 41, 42}},
		{
			name: "new file",
			diff: "diff --git a/n.go b/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/n.go\n" +
				"@@ -0,0 +1,2 @@\n+package n\n+\n",
			want: []int{1, 2},
		},
		{
			name: "deleted file",
			diff: "diff --git a/d.go b/d.go\ndeleted file mode 100644\n--- a/d.go\n+++ /dev/null\n" +
				"@@ -1,2 +0,0 @@\n-package d\n-\n",
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := slices.Sorted(maps.Keys(citableLines(parseOne(t, tt.diff))))
			if !slices.Equal(got, tt.want) {
				t.Errorf("citableLines = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDropUncited(t *testing.T) {
	f := parseOne(t, twoHunks)
	findings := []Finding{
		at(9, "before the first hunk"),
		at(10, "first context line"),
		at(11, "first added line"),
		at(12, "second added line"),
		at(13, "last line of the first hunk"),
		at(14, "between the hunks"),
		at(40, "old number of a context line"),
		at(41, "first line of the second hunk"),
		at(42, "last added line"),
		at(43, "past the end"),
	}
	before := slices.Clone(findings)

	kept, skipped := dropUncited(findings, f)

	wantKept := []Finding{
		at(10, "first context line"),
		at(11, "first added line"),
		at(12, "second added line"),
		at(13, "last line of the first hunk"),
		at(41, "first line of the second hunk"),
		at(42, "last added line"),
	}
	if !slices.Equal(kept, wantKept) {
		t.Errorf("kept:\n got %+v\nwant %+v", kept, wantKept)
	}

	wantSkipped := []string{
		`line 9 is not an added or context line in the diff ("before the first hunk")`,
		`line 14 is not an added or context line in the diff ("between the hunks")`,
		`line 40 is not an added or context line in the diff ("old number of a context line")`,
		`line 43 is not an added or context line in the diff ("past the end")`,
	}
	if !slices.Equal(skipped, wantSkipped) {
		t.Errorf("skipped:\n got %q\nwant %q", skipped, wantSkipped)
	}

	// The caller's slice is left as it was.
	if !slices.Equal(findings, before) {
		t.Errorf("dropUncited changed its argument:\n got %+v\nwant %+v", findings, before)
	}
}

func TestDropUncitedNothingToDrop(t *testing.T) {
	f := parseOne(t, twoHunks)
	kept, skipped := dropUncited(nil, f)
	if len(kept) != 0 || skipped != nil {
		t.Errorf("dropUncited(nil) = %+v, %q; want no findings and nil skipped", kept, skipped)
	}

	kept, skipped = dropUncited([]Finding{at(11, "ok")}, f)
	if !slices.Equal(kept, []Finding{at(11, "ok")}) || skipped != nil {
		t.Errorf("one good finding: got %+v, %q; want it kept and nil skipped", kept, skipped)
	}
}

func TestReadReply(t *testing.T) {
	f := parseOne(t, twoHunks)
	reply := "```json\n" + `{"findings": [` +
		`{"line": 14, "severity": "high", "title": "between the hunks"},` +
		`{"line": 11, "severity": "high", "title": "first added line"},` +
		`{"line": 12, "severity": "critical", "title": "bad severity"}` +
		"]}\n```"

	got, skipped, err := readReply(reply, f)
	if err != nil {
		t.Fatalf("readReply: %v", err)
	}
	if !slices.Equal(got, []Finding{at(11, "first added line")}) {
		t.Errorf("findings:\n got %+v\nwant only line 11", got)
	}
	// The finding that failed its checks comes first, then the uncited one.
	wantSkipped := []string{
		`finding 3: severity "critical" is not high, medium or low`,
		`line 14 is not an added or context line in the diff ("between the hunks")`,
	}
	if !slices.Equal(skipped, wantSkipped) {
		t.Errorf("skipped:\n got %q\nwant %q", skipped, wantSkipped)
	}

	got, skipped, err = readReply("Looks fine to me.", f)
	if !errors.Is(err, errBadReply) || got != nil || skipped != nil {
		t.Errorf("a reply with no JSON: got %+v, %q, %v; want only errBadReply", got, skipped, err)
	}
}

// quoting returns a finding on line that quotes code, told apart by its title.
func quoting(line int, code, title string) Finding {
	fd := at(line, title)
	fd.code = code
	return fd
}

func TestAnchorLines(t *testing.T) {
	// Lines 1 and 5 hold the same code, for the nearest-line and tie cases.
	same := parseOne(t, "diff --git a/s.go b/s.go\n--- a/s.go\n+++ b/s.go\n@@ -1,4 +1,5 @@\n"+
		" call()\n y := 2\n+z := 3\n w := 4\n call()\n")
	tests := []struct {
		name     string
		f        diff.FileDiff
		fd       Finding
		wantLine int
	}{
		{"no quote", parseOne(t, twoHunks), quoting(10, "", "a"), 10},
		{"cited line holds it", parseOne(t, twoHunks), quoting(11, "f, err := os.Open(name)", "a"), 11},
		{"another line holds it", parseOne(t, twoHunks), quoting(13, "f, err := os.Open(name)", "a"), 11},
		{"other spacing", parseOne(t, twoHunks), quoting(13, "  f,  err := os.Open(name) ", "a"), 11},
		{"part of a line", parseOne(t, twoHunks), quoting(10, "os.Open(name)", "a"), 11},
		{"part too short", parseOne(t, twoHunks), quoting(10, "_ = er", "a"), 10},
		{"short but whole", parseOne(t, twoHunks), quoting(42, "x := 1", "a"), 41},
		{"in no line", parseOne(t, twoHunks), quoting(14, "return nil", "a"), 14},
		{"removed line", parseOne(t, twoHunks), quoting(10, "f := open(name)", "a"), 10},
		{"first line of a longer quote", parseOne(t, twoHunks), quoting(10, "defer f.Close()\n}", "a"), 13},
		{"nearest wins", same, quoting(4, "call()", "a"), 5},
		{"tie goes to the earlier", same, quoting(3, "call()", "a"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := []Finding{tt.fd}
			got, moved := anchorLines(in, tt.f)
			if len(got) != 1 || got[0].Line != tt.wantLine {
				t.Fatalf("anchorLines = %+v, want line %d", got, tt.wantLine)
			}
			if wantMoved := tt.wantLine != tt.fd.Line; (len(moved) == 1) != wantMoved || len(moved) > 1 {
				t.Errorf("moved = %q, want a note only when the line changes", moved)
			}
			if in[0] != tt.fd {
				t.Errorf("anchorLines changed its argument: %+v", in[0])
			}
		})
	}
}

func TestDropRepeats(t *testing.T) {
	findings := []Finding{
		at(11, "f is never closed"),
		at(11, "F is never  closed "), // the same title but for case and spacing
		at(12, "f is never closed"),   // the same title on another line
		at(11, "err is ignored"),      // another title on the same line
		at(11, "f is never closed"),
	}
	before := slices.Clone(findings)

	kept, skipped := dropRepeats(findings)
	want := []Finding{at(11, "f is never closed"), at(12, "f is never closed"), at(11, "err is ignored")}
	if !slices.Equal(kept, want) {
		t.Errorf("kept:\n got %+v\nwant %+v", kept, want)
	}
	wantSkipped := []string{
		`line 11: repeats an earlier finding ("F is never  closed ")`,
		`line 11: repeats an earlier finding ("f is never closed")`,
	}
	if !slices.Equal(skipped, wantSkipped) {
		t.Errorf("skipped:\n got %q\nwant %q", skipped, wantSkipped)
	}
	if !slices.Equal(findings, before) {
		t.Errorf("dropRepeats changed its argument:\n got %+v\nwant %+v", findings, before)
	}
}

// TestReadReplyAnchors checks that readReply moves findings before it checks
// their lines, then drops repeats, and notes each in that order.
func TestReadReplyAnchors(t *testing.T) {
	f := parseOne(t, twoHunks)
	reply := `{"findings": [` +
		`{"line": 14, "code": "  defer f.Close()  ", "severity": "high", "title": "moved onto the diff"},` +
		`{"line": 99, "code": "not in the diff", "severity": "high", "title": "off the diff"},` +
		`{"line": 13, "code": "defer f.Close()", "severity": "high", "title": "moved onto the diff"}` +
		`]}`

	got, notes, err := readReply(reply, f)
	if err != nil {
		t.Fatalf("readReply: %v", err)
	}
	want := quoting(13, "defer f.Close()", "moved onto the diff")
	if len(got) != 1 || got[0] != want {
		t.Errorf("findings:\n got %+v\nwant [%+v]", got, want)
	}
	wantNotes := []string{
		`line 14 moved to 13, which holds the quoted code ("moved onto the diff")`,
		`line 99 is not an added or context line in the diff ("off the diff")`,
		`line 13: repeats an earlier finding ("moved onto the diff")`,
	}
	if !slices.Equal(notes, wantNotes) {
		t.Errorf("notes:\n got %q\nwant %q", notes, wantNotes)
	}
}
