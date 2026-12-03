package diff

import (
	"errors"
	"reflect"
	"testing"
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
