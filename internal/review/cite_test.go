package review

import (
	"errors"
	"maps"
	"slices"
	"testing"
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
