package review

import (
	_ "embed" // for the //go:embed line below
	"fmt"
	"strings"
	"text/template"

	"github.com/CIC4DA/police/internal/diff"
	"github.com/CIC4DA/police/internal/llm"
)

// reviewTmplText is prompts/review.tmpl, built into the binary at compile time.
//
//go:embed prompts/review.tmpl
var reviewTmplText string

// reviewTmpl is parsed once, at start-up; Must panics if the template is broken.
var reviewTmpl = template.Must(template.New("review").Parse(reviewTmplText))

// promptData is what the template's "user" part shows about a file.
type promptData struct {
	Path   string
	Status string // "new file", "deleted file", "renamed from x", or "" for an edit
	Hunks  string // renderHunks' output
}

// buildPrompt returns the system and user messages that ask the model to review f.
func buildPrompt(f diff.FileDiff) ([]llm.Message, error) {
	data := promptData{Path: f.Path(), Status: fileStatus(f), Hunks: renderHunks(f)}

	var system, user strings.Builder
	if err := reviewTmpl.ExecuteTemplate(&system, "system", data); err != nil {
		return nil, fmt.Errorf("review: prompt: %w", err)
	}
	if err := reviewTmpl.ExecuteTemplate(&user, "user", data); err != nil {
		return nil, fmt.Errorf("review: prompt: %w", err)
	}
	return []llm.Message{
		{Role: llm.RoleSystem, Content: system.String()},
		{Role: llm.RoleUser, Content: user.String()},
	}, nil
}

// fileStatus says what happened to f as a whole, for the prompt.
func fileStatus(f diff.FileDiff) string {
	switch {
	case f.IsNew():
		return "new file"
	case f.IsDeleted():
		return "deleted file"
	case f.IsRenamed():
		return "renamed from " + f.OldPath
	default:
		return ""
	}
}
