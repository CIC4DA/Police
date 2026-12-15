package review

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// mixed has findings in two files, out of order within each file.
var mixed = Result{
	Findings: []Finding{
		{File: "store/store.go", Line: 30, Severity: SeverityLow, Category: "style", Title: "Name could be shorter", Confidence: 0.4},
		{File: "store/store.go", Line: 12, Severity: SeverityHigh, Category: "bug", Title: "Slice end can be past the length",
			Explanation: "The loop reads items[i+1]\nwhen i is the last index.", Suggestion: "Stop at len(items)-1.", Confidence: 0.9},
		{File: "main.go", Line: 8, Severity: SeverityMedium, Title: "File is never closed", Explanation: "Open has no Close.", Confidence: 1},
		{File: "store/store.go", Line: 5, Severity: SeverityLow, Category: "style", Title: "Comment is out of date"},
	},
	Skipped: []Skip{{Path: "logo.png", Reason: "binary file"}, {Path: "go.sum", Reason: "lock file"}},
}

func TestWriteText(t *testing.T) {
	const want = `store/store.go:12: high: Slice end can be past the length (bug, confidence 0.9)
    The loop reads items[i+1]
    when i is the last index.
    Suggestion: Stop at len(items)-1.

store/store.go:5: low: Comment is out of date (style, confidence 0)

store/store.go:30: low: Name could be shorter (style, confidence 0.4)

main.go:8: medium: File is never closed (confidence 1)
    Open has no Close.

Not reviewed:
  logo.png: binary file
  go.sum: lock file

4 findings in 2 files: 1 high, 1 medium, 2 low. 2 skipped.
`
	before := slices.Clone(mixed.Findings)
	var b strings.Builder
	if err := WriteText(&b, mixed); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if !slices.Equal(mixed.Findings, before) {
		t.Error("WriteText reordered the caller's findings")
	}
}

func TestWriteTextSummary(t *testing.T) {
	one := Finding{File: "a.go", Line: 1, Severity: SeverityHigh, Title: "t"}
	tests := []struct {
		name string
		res  Result
		want string // the last line
	}{
		{"nothing", Result{}, "No findings."},
		{"only skips", Result{Skipped: []Skip{{"a.png", "binary file"}}}, "No findings. 1 skipped."},
		{"one", Result{Findings: []Finding{one}}, "1 finding in 1 file: 1 high."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			if err := WriteText(&b, tt.res); err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
			if got := lines[len(lines)-1]; got != tt.want {
				t.Errorf("last line = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestWriteTextUntrusted checks that text from the model or the diff can't
// break the layout or send escape sequences to the terminal.
func TestWriteTextUntrusted(t *testing.T) {
	res := Result{
		Findings: []Finding{{File: "a\x1b[2J.go", Line: 1, Severity: SeverityLow, Category: "bug\nfake",
			Title: "Two\nlines\r\x1b[31m red", Explanation: "  tab\there\x07\n", Suggestion: "\n"}},
		Skipped: []Skip{{Path: "b.go", Reason: "line\nbreak"}},
	}
	const want = "a\uFFFD[2J.go:1: low: Two lines\uFFFD\uFFFD[31m red (bug fake, confidence 0)\n" +
		"    tab\there\uFFFD\n" +
		"\n" +
		"Not reviewed:\n" +
		"  b.go: line break\n" +
		"\n" +
		"1 finding in 1 file: 1 low. 1 skipped.\n"
	var b strings.Builder
	if err := WriteText(&b, res); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
}

func TestWriteJSON(t *testing.T) {
	res := Result{
		Findings: []Finding{
			{File: "a.go", Line: 9, Severity: SeverityLow, Title: "x < y && z", Confidence: 0.5},
			{File: "a.go", Line: 2, Severity: SeverityHigh, Category: "bug", Title: "Nil map", Suggestion: "make it", Confidence: 1},
		},
		Skipped: []Skip{{Path: "go.sum", Reason: "lock file"}},
	}
	const want = `{
  "findings": [
    {
      "file": "a.go",
      "line": 2,
      "severity": "high",
      "category": "bug",
      "title": "Nil map",
      "explanation": "",
      "suggestion": "make it",
      "confidence": 1
    },
    {
      "file": "a.go",
      "line": 9,
      "severity": "low",
      "category": "",
      "title": "x < y && z",
      "explanation": "",
      "confidence": 0.5
    }
  ],
  "skipped": [
    {
      "path": "go.sum",
      "reason": "lock file"
    }
  ]
}
`
	var b strings.Builder
	if err := WriteJSON(&b, res); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestWriteJSONEmpty(t *testing.T) {
	var b strings.Builder
	if err := WriteJSON(&b, Result{}); err != nil {
		t.Fatal(err)
	}
	if got, want := b.String(), "{\n  \"findings\": [],\n  \"skipped\": []\n}\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// failWriter fails every write, like stdout piped to a program that has quit.
type failWriter struct{}

var errClosed = errors.New("closed")

func (failWriter) Write([]byte) (int, error) { return 0, errClosed }

func TestWriteErrors(t *testing.T) {
	for name, write := range map[string]func(Result) error{
		"text": func(r Result) error { return WriteText(failWriter{}, r) },
		"json": func(r Result) error { return WriteJSON(failWriter{}, r) },
	} {
		if err := write(mixed); !errors.Is(err, errClosed) {
			t.Errorf("%s: err = %v, want %v", name, err, errClosed)
		}
	}
}

// TestSortedKeepsTies checks that findings on the same line with the same
// severity stay in the order the model gave them, even when the sort has to
// move them past other findings.
func TestSortedKeepsTies(t *testing.T) {
	var fs, line1, line2 []Finding
	for i := range 40 {
		f := Finding{File: "a.go", Line: 2 - i%2, Severity: SeverityLow, Title: strconv.Itoa(i)}
		fs = append(fs, f)
		if f.Line == 1 {
			line1 = append(line1, f)
		} else {
			line2 = append(line2, f)
		}
	}
	if got, want := sorted(fs), append(line1, line2...); !slices.Equal(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}
