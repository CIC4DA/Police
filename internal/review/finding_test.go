package review

import (
	"regexp"
	"testing"

	"github.com/CIC4DA/police/internal/diff"
)

func TestSeverityValid(t *testing.T) {
	tests := []struct {
		name string
		sev  Severity
		want bool
	}{
		{name: "low", sev: SeverityLow, want: true},
		{name: "medium", sev: SeverityMedium, want: true},
		{name: "high", sev: SeverityHigh, want: true},

		// Things a model might send back. Severity("...") converts a string
		// to a Severity; the conversion always works, which is why Valid
		// exists.
		{name: "empty", sev: Severity(""), want: false},
		{name: "unknown word", sev: Severity("critical"), want: false},
		{name: "wrong case", sev: Severity("High"), want: false},
		{name: "trailing space", sev: Severity("low "), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.sev.Valid(); got != tt.want {
				t.Errorf("Severity(%q).Valid() = %v, want %v", tt.sev, got, tt.want)
			}
		})
	}
}

// fingerprintPattern is the form a fingerprint takes: 16 lowercase hex digits.
var fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

func TestFingerprint(t *testing.T) {
	base := Finding{File: "main.go", Line: 11, Severity: SeverityHigh, Category: "bug", Title: "err is ignored",
		Explanation: "f is nil when Open fails.", Confidence: 0.9, code: "f, err := os.Open(name)",
		oldPath: "main.go", lineText: "\tf, err := os.Open(name)"}

	// Pinned because a new formula would stop every comment already posted from
	// matching its finding. The first 16 hex digits of
	// sha256("main.go\x00bug\x00f, err := os.Open(name)"), from sha256sum.
	const want = "756442bbbec781c0"
	if got := base.fingerprint(); got != want {
		t.Errorf("fingerprint = %q, want %q", got, want)
	}

	tests := []struct {
		name   string
		change func(*Finding)
		same   bool
	}{
		// Things that change between runs while the problem stays the same.
		{"line moved", func(f *Finding) { f.Line = 40 }, true},
		{"old position changed", func(f *Finding) { f.oldPath, f.oldLine = "old.go", 12 }, true},
		{"more indentation", func(f *Finding) { f.lineText = "\t\t\tf, err := os.Open(name)" }, true},
		{"spaces for a tab", func(f *Finding) { f.lineText = "    f, err := os.Open(name)" }, true},
		{"no indentation", func(f *Finding) { f.lineText = "f, err := os.Open(name)" }, true},
		{"inner runs of spaces", func(f *Finding) { f.lineText = "\tf,   err\t:=  os.Open(name)" }, true},
		{"trailing spaces", func(f *Finding) { f.lineText = "\tf, err := os.Open(name) \t\r" }, true},
		{"the model's wording", func(f *Finding) {
			f.Severity, f.Title, f.Explanation, f.Suggestion = SeverityMedium, "Unchecked error", "", "Check err."
			f.Confidence, f.code = 0.5, "os.Open(name)"
		}, true},

		// A different problem, or the same one on different code.
		{"file", func(f *Finding) { f.File = "cmd/main.go" }, false},
		{"category", func(f *Finding) { f.Category = "error-handling" }, false},
		{"line text", func(f *Finding) { f.lineText = "\tf, err := os.Create(name)" }, false},
		{"case of the line text", func(f *Finding) { f.lineText = "\tF, err := os.Open(name)" }, false},
		{"a space where there was none", func(f *Finding) { f.lineText = "\tf, err := os. Open(name)" }, false},
		{"no line text", func(f *Finding) { f.lineText = "" }, false},
		// Without a separator, "main.gob"+"ug" would hash like "main.go"+"bug".
		{"file and category split elsewhere", func(f *Finding) { f.File, f.Category = "main.gob", "ug" }, false},
		{"category and line text split elsewhere", func(f *Finding) {
			f.Category, f.lineText = "bugf", ", err := os.Open(name)"
		}, false},
	}
	ref := base.fingerprint()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := base
			tt.change(&f)
			got := f.fingerprint()
			if !fingerprintPattern.MatchString(got) {
				t.Errorf("fingerprint = %q, want 16 lowercase hex digits", got)
			}
			if (got == ref) != tt.same {
				t.Errorf("fingerprint = %q, base's is %q; want them equal: %v", got, ref, tt.same)
			}
		})
	}
}

func TestFingerprintForm(t *testing.T) {
	for _, f := range []Finding{
		{},
		{File: "naïve/日本.go", Category: "bug", lineText: "\ts := \"\x00\xff\""},
		{File: "a.go", Category: "bug", lineText: string(make([]byte, 10000))},
	} {
		if got := f.fingerprint(); !fingerprintPattern.MatchString(got) {
			t.Errorf("fingerprint of %q %q = %q, want 16 lowercase hex digits", f.File, f.Category, got)
		}
	}
}

// TestFingerprintFollowsTheCode checks, through readReply, that a finding keeps
// its fingerprint when its code moves down the file and the model words,
// rates and quotes it differently.
func TestFingerprintFollowsTheCode(t *testing.T) {
	const header = "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n"
	// The first run adds the line at 11; in the second it is old code at 31.
	first := parseOne(t, header+"@@ -10,2 +10,3 @@\n \tname := os.Args[1]\n+\tf, err := os.Open(name)\n \tdefer f.Close()\n")
	second := parseOne(t, header+"@@ -29,3 +29,4 @@\n \tname := os.Args[1]\n+\tlog.Print(name)\n \tf, err := os.Open(name)\n \tdefer f.Close()\n")

	read := func(chunk diff.FileDiff, reply string) Finding {
		t.Helper()
		got, _, err := readReply(reply, chunk)
		if err != nil || len(got) != 1 {
			t.Fatalf("readReply = %+v, %v; want one finding", got, err)
		}
		return got[0]
	}
	a := read(first, `{"findings": [{"line": 11, "code": "f, err := os.Open(name)", "severity": "high",`+
		` "category": "bug", "title": "err is ignored"}]}`)
	// No quote this time, so the line text can only have come from the diff.
	b := read(second, `{"findings": [{"line": 31, "severity": "medium", "category": "Bug",`+
		` "title": "The error from Open is never checked"}]}`)
	if a.fingerprint() != b.fingerprint() {
		t.Errorf("fingerprints differ: %q for %+v, %q for %+v", a.fingerprint(), a, b.fingerprint(), b)
	}

	// Another line of the same file is another finding.
	c := read(second, `{"findings": [{"line": 30, "severity": "high", "category": "bug", "title": "err is ignored"}]}`)
	if c.fingerprint() == a.fingerprint() {
		t.Errorf("a finding on another line has the same fingerprint %q", c.fingerprint())
	}
}
