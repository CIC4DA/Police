package review

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// nilDeref is the finding most test replies hold, as the model writes it.
const nilDeref = `{"line": 12, "severity": "high", "category": "bug", "title": "f may be nil",` +
	` "explanation": "os.Open's error is ignored, so f is nil when it fails.",` +
	` "suggestion": "Check err before using f.", "confidence": 0.9}`

// nilDerefFinding is nilDeref as parseReply returns it for main.go.
var nilDerefFinding = Finding{
	File:        "main.go",
	Line:        12,
	Severity:    SeverityHigh,
	Category:    "bug",
	Title:       "f may be nil",
	Explanation: "os.Open's error is ignored, so f is nil when it fails.",
	Suggestion:  "Check err before using f.",
	Confidence:  0.9,
}

func TestParseReply(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  []Finding
	}{
		{
			name:  "plain JSON",
			reply: `{"findings": [` + nilDeref + `]}`,
			want:  []Finding{nilDerefFinding},
		},
		{
			name:  "in a fence",
			reply: "```json\n{\"findings\": [" + nilDeref + "]}\n```",
			want:  []Finding{nilDerefFinding},
		},
		{
			name:  "prose before and after",
			reply: "Here is my review.\n\n{\"findings\": [" + nilDeref + "]}\n\nLet me know if you need more.",
			want:  []Finding{nilDerefFinding},
		},
		{
			name:  "a brace in the prose first",
			reply: "The map{} on line 3 is fine. {\"findings\": [" + nilDeref + "]}",
			want:  []Finding{nilDerefFinding},
		},
		{
			name:  "another object first",
			reply: `{"note": "one problem"} {"findings": [` + nilDeref + `]}`,
			want:  []Finding{nilDerefFinding},
		},
		{
			name:  "no findings",
			reply: `{"findings": []}`,
			want:  nil,
		},
		{
			name:  "findings null",
			reply: `{"findings": null}`,
			want:  nil,
		},
		{
			name:  "keys in another case",
			reply: `{"Findings": [{"Line": 12, "Severity": "high", "Title": "f may be nil"}]}`,
			want:  []Finding{{File: "main.go", Line: 12, Severity: SeverityHigh, Title: "f may be nil"}},
		},
		{
			name:  "two findings keep their order",
			reply: `{"findings": [` + nilDeref + `, {"line": 3, "severity": "low", "title": "unused import"}]}`,
			want: []Finding{nilDerefFinding,
				{File: "main.go", Line: 3, Severity: SeverityLow, Title: "unused import"}},
		},
		{
			name: "fields tidied",
			reply: `{"findings": [{"line": "12", "severity": " HIGH ", "category": "Bug ",` +
				` "title": " f may be nil\n", "explanation": " os.Open's error is ignored, so f is nil when it fails. ",` +
				` "suggestion": "\nCheck err before using f.", "confidence": "0.9"}]}`,
			want: []Finding{nilDerefFinding},
		},
		{
			name:  "line written as 12.0",
			reply: `{"findings": [{"line": 12.0, "severity": "high", "title": "t"}]}`,
			want:  []Finding{{File: "main.go", Line: 12, Severity: SeverityHigh, Title: "t"}},
		},
		{
			name:  "confidence over 1",
			reply: `{"findings": [{"line": 12, "severity": "high", "title": "t", "confidence": 85}]}`,
			want:  []Finding{{File: "main.go", Line: 12, Severity: SeverityHigh, Title: "t", Confidence: 1}},
		},
		{
			name:  "confidence under 0",
			reply: `{"findings": [{"line": 12, "severity": "high", "title": "t", "confidence": -0.5}]}`,
			want:  []Finding{{File: "main.go", Line: 12, Severity: SeverityHigh, Title: "t"}},
		},
		{
			name:  "confidence null",
			reply: `{"findings": [{"line": 12, "severity": "high", "title": "t", "confidence": null}]}`,
			want:  []Finding{{File: "main.go", Line: 12, Severity: SeverityHigh, Title: "t"}},
		},
		{
			name:  "confidence exactly 1",
			reply: `{"findings": [{"line": 12, "severity": "high", "title": "t", "confidence": 1}]}`,
			want:  []Finding{{File: "main.go", Line: 12, Severity: SeverityHigh, Title: "t", Confidence: 1}},
		},
		{
			name:  "unknown fields ignored",
			reply: `{"summary": "ok", "findings": [{"line": 12, "severity": "medium", "title": "t", "file": "other.go"}]}`,
			want:  []Finding{{File: "main.go", Line: 12, Severity: SeverityMedium, Title: "t"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, skipped, err := parseReply(tt.reply, "main.go")
			if err != nil {
				t.Fatalf("parseReply: %v", err)
			}
			if len(skipped) != 0 {
				t.Errorf("skipped %q, want none", skipped)
			}
			// slices.Equal treats nil and empty alike, and Finding is comparable.
			if !slices.Equal(got, tt.want) {
				t.Errorf("parseReply:\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestParseReplySkips(t *testing.T) {
	tests := []struct {
		name    string
		finding string // put in the list after nilDeref
		why     string // part of the reason given
	}{
		{name: "no line", finding: `{"severity": "high", "title": "t"}`, why: "no line"},
		{name: "line null", finding: `{"line": null, "severity": "high", "title": "t"}`, why: "no line"},
		{name: "line 0", finding: `{"line": 0, "severity": "high", "title": "t"}`, why: "line 0 is not"},
		{name: "line negative", finding: `{"line": -1, "severity": "high", "title": "t"}`, why: "line -1 is not"},
		{name: "line not whole", finding: `{"line": 12.5, "severity": "high", "title": "t"}`, why: "line 12.5 is not"},
		{name: "line too big", finding: `{"line": 3e9, "severity": "high", "title": "t"}`, why: "line 3e+09 is not"},
		{name: "line a word", finding: `{"line": "twelve", "severity": "high", "title": "t"}`, why: `"twelve" is not a number`},
		{name: "line NaN", finding: `{"line": "NaN", "severity": "high", "title": "t"}`, why: `"NaN" is not a number`},
		{name: "line a list", finding: `{"line": [12], "severity": "high", "title": "t"}`, why: "[12] is not a number"},
		{name: "severity unknown", finding: `{"line": 12, "severity": "critical", "title": "t"}`, why: `severity "critical" is not`},
		{name: "no severity", finding: `{"line": 12, "title": "t"}`, why: `severity "" is not`},
		{name: "severity a number", finding: `{"line": 12, "severity": 3, "title": "t"}`, why: "cannot unmarshal number"},
		{name: "no title", finding: `{"line": 12, "severity": "high", "title": "  "}`, why: "no title"},
		{name: "not an object", finding: `"none"`, why: "cannot unmarshal string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reply := `{"findings": [` + nilDeref + `, ` + tt.finding + `]}`
			got, skipped, err := parseReply(reply, "main.go")
			if err != nil {
				t.Fatalf("parseReply: %v", err)
			}
			// The good finding next to the bad one is kept.
			if !slices.Equal(got, []Finding{nilDerefFinding}) {
				t.Errorf("findings:\n got %+v\nwant only the nil dereference", got)
			}
			if len(skipped) != 1 || !strings.HasPrefix(skipped[0], "finding 2: ") || !strings.Contains(skipped[0], tt.why) {
				t.Errorf("skipped = %q, want one reason starting \"finding 2: \" and containing %q", skipped, tt.why)
			}
		})
	}
}

func TestParseReplyErrors(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		why   string // part of the error message, if it says more than errBadReply
	}{
		{name: "empty", reply: ""},
		{name: "prose only", reply: "The change looks correct to me."},
		{name: "cut short", reply: `{"findings": [` + nilDeref[:40]},
		{name: "no findings key", reply: `{"result": "looks good"}`},
		{name: "a bare list", reply: `[` + nilDeref + `]`},
		{name: "findings not a list", reply: `{"findings": "none"}`, why: `"findings" is not a list: "none"`},
		{name: "findings an object", reply: `{"findings": ` + nilDeref + `}`, why: `"findings" is not a list: {"line": 12`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, skipped, err := parseReply(tt.reply, "main.go")
			if !errors.Is(err, errBadReply) {
				t.Errorf("err = %v, want errBadReply", err)
			} else if !strings.Contains(err.Error(), tt.why) {
				t.Errorf("err = %v, want it to contain %q", err, tt.why)
			}
			if got != nil || skipped != nil {
				t.Errorf("got findings %+v and skipped %q with the error, want neither", got, skipped)
			}
		})
	}
}

func TestParseReplyMaxStarts(t *testing.T) {
	reply := func(braces int) string {
		return strings.Repeat("{x} ", braces) + `{"findings": [` + nilDeref + `]}`
	}

	// The findings object is the maxStarts-th "{": still found.
	got, _, err := parseReply(reply(maxStarts-1), "main.go")
	if err != nil || len(got) != 1 {
		t.Errorf("after %d stray braces: got %d findings, err %v; want 1 finding", maxStarts-1, len(got), err)
	}

	// One more stray brace and parseReply gives up first.
	_, _, err = parseReply(reply(maxStarts), "main.go")
	if !errors.Is(err, errBadReply) {
		t.Errorf("after %d stray braces: err = %v, want errBadReply", maxStarts, err)
	}
}
