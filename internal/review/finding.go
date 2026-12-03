// Package review turns a diff into review findings.
package review

// Severity is how serious a finding is.
type Severity string

// The severities a finding can have, from least to most serious.
const (
	SeverityLow    Severity = "low"    // worth knowing; fine to leave as it is
	SeverityMedium Severity = "medium" // should be fixed, but doesn't block a merge
	SeverityHigh   Severity = "high"   // a likely bug or security problem; fix before merging
)

// Valid reports whether s is one of the known severities.
func (s Severity) Valid() bool {
	switch s {
	case SeverityLow, SeverityMedium, SeverityHigh:
		return true
	default:
		return false
	}
}

// Finding is one problem the reviewer found in a diff.
type Finding struct {
	File        string   `json:"file"`                 // File is the path of the file, as diff.FileDiff.Path returns it.
	Line        int      `json:"line"`                 // Line is the line number in the new version of the file: the NewNum of an added or context line in the diff.
	Severity    Severity `json:"severity"`             // Severity says how serious the problem is. Check it with Valid.
	Category    string   `json:"category"`             // Kind of problem; "bug", "security", "error-handling", etc
	Title       string   `json:"title"`                // One-line summary of the problem
	Explanation string   `json:"explanation"`          // What is wrong and why
	Suggestion  string   `json:"suggestion,omitempty"` // Suggestion is an optional fix
	Confidence  float64  `json:"confidence"`           // How sure the model is that the problem is real, from 0(guess) to 1(certain)
}
