package diff

import (
	"encoding/json"
	"testing"
)

func TestLineKindString(t *testing.T) {
	// A short table can leave out the field names: each row lists its values
	// in the order the struct declares them (kind, then want). Longer tables,
	// like the one in TestFileDiff, are easier to read with field names.
	tests := []struct {
		kind LineKind
		want string
	}{
		{LineContext, "context"},
		{LineAdded, "added"},
		{LineRemoved, "removed"},

		// Values without a name: LineKind is an int, so any int converts to
		// it, and String must still return something useful.
		{LineKind(42), "LineKind(42)"},
		{LineKind(-1), "LineKind(-1)"},
	}

	for _, tt := range tests {
		// The expected string is unique per row, so it doubles as the
		// subtest name.
		t.Run(tt.want, func(t *testing.T) {
			// "if x := ...; cond" declares x only for this if statement.
			if got := tt.kind.String(); got != tt.want {
				t.Errorf("LineKind(%d).String() = %q, want %q", int(tt.kind), got, tt.want)
			}
		})
	}
}

// TestLineZeroValue checks the promise in LineKind's comment: a Line you
// don't fill in is a context line.
func TestLineZeroValue(t *testing.T) {
	var l Line // every field holds its zero value

	if l.Kind != LineContext {
		// %v calls String, so a failure prints names, not numbers.
		t.Errorf("Line{}.Kind = %v, want %v", l.Kind, LineContext)
	}
}

func TestFileDiff(t *testing.T) {
	// The want fields are bools, and a bool you leave out is false (its zero
	// value). So each row only lists the methods that should return true.
	tests := []struct {
		name        string
		fd          FileDiff
		wantNew     bool
		wantDeleted bool
		wantRenamed bool
		wantPath    string
	}{
		{name: "modified", fd: FileDiff{OldPath: "a.go", NewPath: "a.go"}, wantPath: "a.go"},
		{name: "new", fd: FileDiff{NewPath: "a.go"}, wantNew: true, wantPath: "a.go"},
		{name: "deleted", fd: FileDiff{OldPath: "a.go"}, wantDeleted: true, wantPath: "a.go"},
		{name: "renamed", fd: FileDiff{OldPath: "old.go", NewPath: "new.go"}, wantRenamed: true, wantPath: "new.go"},
		{name: "moved to another folder", fd: FileDiff{OldPath: "a/x.go", NewPath: "b/x.go"}, wantRenamed: true, wantPath: "b/x.go"},

		// Never produced by a parser, but the methods shouldn't panic or
		// claim anything about it.
		{name: "zero value", fd: FileDiff{}, wantPath: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fd

			// t.Errorf, not t.Fatalf: the four checks don't depend on each
			// other, so one run should report every wrong answer.
			if got := f.IsNew(); got != tt.wantNew {
				t.Errorf("IsNew() = %v, want %v", got, tt.wantNew)
			}
			if got := f.IsDeleted(); got != tt.wantDeleted {
				t.Errorf("IsDeleted() = %v, want %v", got, tt.wantDeleted)
			}
			if got := f.IsRenamed(); got != tt.wantRenamed {
				t.Errorf("IsRenamed() = %v, want %v", got, tt.wantRenamed)
			}
			if got := f.Path(); got != tt.wantPath {
				t.Errorf("Path() = %q, want %q", got, tt.wantPath)
			}
		})
	}
}

func TestLineKindMarshalText(t *testing.T) {
	tests := []struct {
		kind LineKind
		want string
	}{
		{LineContext, `"context"`},
		{LineAdded, `"added"`},
		{LineRemoved, `"removed"`},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			got, err := json.Marshal(tt.kind)
			if err != nil {
				t.Fatalf("json.Marshal(%v) returned error: %v", tt.kind, err)
			}
			if string(got) != tt.want {
				t.Errorf("json.Marshal(%v) = %s, want %s", tt.kind, got, tt.want)
			}
		})
	}
}

func TestLineKindMarshalTextUnknown(t *testing.T) {
	if _, err := json.Marshal(LineKind(7)); err == nil {
		t.Error("json.Marshal(LineKind(7)) = nil error, want an error")
	}
}

func TestLineKindRoundTrip(t *testing.T) {
	want := Line{Kind: LineAdded, Content: "x := 1", NewNum: 42}

	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}

	var got Line
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("json.Unmarshal(%s) returned error: %v", data, err)
	}
	if got != want { // Line has no slices, so == works here
		t.Errorf("round trip through %s\n got %+v\nwant %+v", data, got, want)
	}
}

func TestLineKindUnmarshalText(t *testing.T) {
	tests := []struct {
		text string
		want LineKind
	}{
		{"context", LineContext},
		{"added", LineAdded},
		{"removed", LineRemoved},
	}

	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			// got is a variable, so Go passes &got to the pointer-receiver
			// method for you: no need to write (&got).UnmarshalText.
			var got LineKind
			if err := got.UnmarshalText([]byte(tt.text)); err != nil {
				t.Fatalf("UnmarshalText(%q) returned error: %v", tt.text, err)
			}
			if got != tt.want {
				t.Errorf("UnmarshalText(%q) = %v, want %v", tt.text, got, tt.want)
			}
		})
	}
}

func TestLineKindUnmarshalTextUnknown(t *testing.T) {
	var k LineKind
	if err := k.UnmarshalText([]byte("modified")); err == nil {
		t.Errorf("UnmarshalText(%q) = nil error, want an error", "modified")
	}
}
