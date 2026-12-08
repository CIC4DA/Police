// Package diff parses a unified diff, the output of "git diff", into files,
// hunks and lines, and gives every line its number in the old and new file.
package diff

import "fmt"

// LineKind says whether a line in a hunk was added, removed or left as it was.
type LineKind int

// The three kinds of line, numbered 0, 1 and 2 by iota. LineContext comes
// first on purpose. A variable you don't set holds its type's zero value,
// which for LineKind is 0, so an empty Line{} is a context line.
const (
	LineContext LineKind = iota // in both files; " " in the diff
	LineAdded                   // only in the new file; "+" in the diff
	LineRemoved                 // only in the old file; "-" in the diff
)

// String returns the kind's name: "context", "added" or "removed".
//
// Having this method makes LineKind satisfy the fmt.Stringer interface, so
// fmt.Println and %v print the name instead of a number.
func (k LineKind) String() string {
	switch k {
	case LineContext:
		return "context"
	case LineAdded:
		return "added"
	case LineRemoved:
		return "removed"
	default:
		// Any other number, e.g. LineKind(7). Print it as a plain int: using
		// %v with k itself would call this String method again, forever.
		return fmt.Sprintf("LineKind(%d)", int(k))
	}
}

// Line is one line of a hunk.
type Line struct {
	Kind    LineKind
	Content string // the text, without the leading "+", "-" or " " and without the line ending
	OldNum  int    // line number in the old file; 0 for added lines
	NewNum  int    // line number in the new file; 0 for removed lines
}

// Hunk is one block of changes. In the diff it starts with a header like
//
//	@@ -12,7 +12,9 @@ func handle(w http.ResponseWriter)
//
// which means: 7 lines starting at line 12 of the old file became 9 lines
// starting at line 12 of the new file.
type Hunk struct {
	OldStart int    // first line number in the old file
	OldLines int    // number of lines from the old file
	NewStart int    // first line number in the new file
	NewLines int    // number of lines from the new file
	Section  string // text after the second "@@", often the enclosing function; may be ""
	Lines    []Line // in the order the diff lists them
}

// FileDiff is the diff of one file. Its paths are as they are in the
// repository: git's "a/" and "b/" prefixes and any quoting are removed.
type FileDiff struct {
	OldPath  string // "" when the file is new
	NewPath  string // "" when the file was deleted
	IsBinary bool   // git only printed "Binary files ... differ"
	Hunks    []Hunk // none for a binary file, a pure rename, a mode-only change or an empty file
}

// IsNew reports whether the diff adds the file.
func (f FileDiff) IsNew() bool {
	return f.OldPath == "" && f.NewPath != ""
}

// IsDeleted reports whether the diff deletes the file.
func (f FileDiff) IsDeleted() bool {
	return f.OldPath != "" && f.NewPath == ""
}

// IsRenamed reports whether the diff moves or renames the file.
func (f FileDiff) IsRenamed() bool {
	return f.OldPath != "" && f.NewPath != "" && f.OldPath != f.NewPath
}

// Path returns the name to show for the file: the new path, or the old path
// if the file was deleted.
func (f FileDiff) Path() string {
	if f.NewPath == "" {
		return f.OldPath
	}
	return f.NewPath
}

// MarshalText makes LineKind encode as its name, so a Line marshals to
// {"Kind":"added",...} instead of {"Kind":1,...}. A LineKind other than the
// three constants is an error.
func (k LineKind) MarshalText() ([]byte, error) {
	switch k {
	case LineContext, LineAdded, LineRemoved:
		return []byte(k.String()), nil
	default:
		return nil, fmt.Errorf("diff: cannot marshal unknown LineKind(%d)", int(k))
	}
}

// UnmarshalText is the reverse of MarshalText: it turns "context", "added"
// or "removed" back into a LineKind, so JSON such as a golden file decodes.
// Any other text is an error.
func (k *LineKind) UnmarshalText(text []byte) error {
	switch string(text) {
	case "context":
		*k = LineContext
	case "added":
		*k = LineAdded
	case "removed":
		*k = LineRemoved
	default:
		return fmt.Errorf("diff: unknown LineKind %q", text)
	}
	return nil
}
