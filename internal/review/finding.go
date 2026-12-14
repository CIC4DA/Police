// Package review turns a diff into review findings. For each file it builds
// prompts that fit the model's context window, each showing the hunks with
// their new-file line numbers, then reads the model's JSON replies and keeps
// only the findings that pass their checks and cite a line the prompt showed.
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

// Finding is one problem the reviewer found in a diff. A finding read from a
// model's reply has passed every check below, and its text fields are trimmed.
type Finding struct {
	File        string   `json:"file"`                 // as diff.FileDiff.Path gives it; Police fills it in, not the model
	Line        int      `json:"line"`                 // new-file number of an added or context line in the diff
	Severity    Severity `json:"severity"`             // one of the three severities
	Category    string   `json:"category"`             // kind of problem, lowercase: "bug", "security", "error-handling", ...
	Title       string   `json:"title"`                // one-line summary; never empty
	Explanation string   `json:"explanation"`          // what is wrong and why
	Suggestion  string   `json:"suggestion,omitempty"` // a fix, if the model gave one
	Confidence  float64  `json:"confidence"`           // how sure the model is, from 0 (a guess, or not given) to 1 (certain)
}
