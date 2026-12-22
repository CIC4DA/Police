// Package config reads a repository's review settings from its .police.yml,
// which Police takes from the merge request's target branch.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// FileName is the settings file, at the root of the repository.
const FileName = ".police.yml"

// commentLimit caps max_comments, so a noisy model can't bury a merge request.
const commentLimit = 50

// Repo is one repository's review settings.
type Repo struct {
	Enabled       bool     // false turns reviews off for the repository
	MaxComments   int      // the most findings posted as comments; 0 posts only the summary
	MinSeverity   string   // "low", "medium" or "high"; a string because config can't import review (review imports config)
	MinConfidence float64  // from 0 to 1; findings the model is less sure of are dropped
	SkipDrafts    bool     // draft merge requests aren't reviewed
	Ignore        []string // globs, matched against slash-separated paths from the repository root
}

// Default is the settings of a repository with no .police.yml.
func Default() Repo {
	return Repo{
		Enabled:       true,
		MaxComments:   10,
		MinSeverity:   "medium",
		MinConfidence: 0.7,
		SkipDrafts:    true,
	}
}

// file is .police.yml as written. The fields are pointers so that a key the
// file leaves out can be told from one set to its zero value.
type file struct {
	Enabled   *bool          `yaml:"enabled"`
	Review    *reviewSection `yaml:"review"`
	Ignore    *[]*string     `yaml:"ignore"` // *string, so a null item isn't silently dropped
	RulesFile *string        `yaml:"rules_file"`
}

// reviewSection is the review mapping in .police.yml.
type reviewSection struct {
	MaxComments   *wholeNumber `yaml:"max_comments"`
	MinSeverity   *string      `yaml:"min_severity"`
	MinConfidence *float64     `yaml:"min_confidence"`
	Verify        *bool        `yaml:"verify"`
	SkipDrafts    *bool        `yaml:"skip_drafts"`
}

// wholeNumber is an int that refuses a fraction, which the library would
// otherwise truncate without a word.
type wholeNumber int

// UnmarshalYAML returns a *yaml.TypeError, so the library lists it, with its
// line, alongside its own type errors.
func (n *wholeNumber) UnmarshalYAML(v *yaml.Node) error {
	if v.Kind == yaml.ScalarNode && v.ShortTag() == "!!float" {
		msg := fmt.Sprintf("line %d: cannot unmarshal !!float `%s` into int", v.Line, v.Value)
		return &yaml.TypeError{Errors: []string{msg}}
	}
	var i int
	if err := v.Decode(&i); err != nil {
		return err
	}
	*n = wholeNumber(i)
	return nil
}

// Parse reads the contents of a .police.yml. Keys the file leaves out keep
// their Default values. The warnings name keys that are accepted but do nothing yet.
func Parse(data []byte) (Repo, []string, error) {
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a misspelt key must fail, not fall back to its default
	switch err := dec.Decode(&f); {
	case errors.Is(err, io.EOF):
		// The file has no document: it is empty or only comments.
	case err != nil:
		return Repo{}, nil, decodeError(err)
	default:
		// A second document would otherwise be dropped without a word.
		if moreSettings(dec) {
			return Repo{}, nil, fmt.Errorf("config: %s: only one YAML document is allowed", FileName)
		}
	}

	r := Default()
	var warnings []string
	if f.Enabled != nil {
		r.Enabled = *f.Enabled
	}
	if s := f.Review; s != nil {
		if s.MaxComments != nil {
			r.MaxComments = int(*s.MaxComments)
		}
		if s.MinSeverity != nil {
			r.MinSeverity = *s.MinSeverity
		}
		if s.MinConfidence != nil {
			r.MinConfidence = *s.MinConfidence
		}
		if s.SkipDrafts != nil {
			r.SkipDrafts = *s.SkipDrafts
		}
		if s.Verify != nil {
			warnings = append(warnings, unsupported("review.verify"))
		}
	}
	if f.Ignore != nil {
		r.Ignore = make([]string, 0, len(*f.Ignore))
		for _, g := range *f.Ignore {
			if g == nil {
				g = new(string) // a null item, which validate then rejects as an empty pattern
			}
			r.Ignore = append(r.Ignore, *g)
		}
	}
	if f.RulesFile != nil {
		warnings = append(warnings, unsupported("rules_file"))
	}

	if err := r.validate(); err != nil {
		return Repo{}, nil, fmt.Errorf("config: %s: %w", FileName, err)
	}
	return r, warnings, nil
}

// moreSettings reports whether dec holds another document with a value in it. An
// empty one, as from a trailing "---", is harmless and skipped.
func moreSettings(dec *yaml.Decoder) bool {
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil || !emptyDocument(&doc) {
			return true
		}
	}
}

// emptyDocument reports whether doc holds nothing but null, or comments.
func emptyDocument(doc *yaml.Node) bool {
	if len(doc.Content) == 0 {
		return true
	}
	v := doc.Content[0]
	return v.Kind == yaml.ScalarNode && v.ShortTag() == "!!null"
}

// decodeError names the file in a decoding error. The library puts each type
// error on its own line; joining them keeps the error to one line in a CI log.
func decodeError(err error) error {
	msg := err.Error()
	var te *yaml.TypeError
	if errors.As(err, &te) {
		msg = strings.Join(te.Errors, "; ")
	}
	return fmt.Errorf("config: %s: %s", FileName, printable(msg))
}

// printable stops control characters quoted from the file, newlines too, from
// rewriting the CI log. It is local because review imports config, not the reverse.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

// unsupported is the warning for a key that is type-checked but has no effect yet.
func unsupported(key string) string {
	return fmt.Sprintf("%s: %s is not supported yet and is ignored", FileName, key)
}

// validate checks the values that YAML types alone can't rule out.
func (r Repo) validate() error {
	switch r.MinSeverity {
	case "low", "medium", "high":
	default:
		return fmt.Errorf("review.min_severity is %q; it must be low, medium or high", r.MinSeverity)
	}
	// NaN fails every comparison, so it needs its own check.
	if c := r.MinConfidence; math.IsNaN(c) || c < 0 || c > 1 {
		return fmt.Errorf("review.min_confidence is %v; it must be between 0 and 1", c)
	}
	if n := r.MaxComments; n < 0 || n > commentLimit {
		return fmt.Errorf("review.max_comments is %d; it must be between 0 and %d", n, commentLimit)
	}
	for _, g := range r.Ignore {
		if err := validGlob(g); err != nil {
			return fmt.Errorf("ignore: %q: %w", g, err)
		}
	}
	return nil
}

// Ignored reports whether any of r.Ignore matches path, which is
// slash-separated and relative to the repository root.
func (r Repo) Ignored(path string) bool {
	for _, g := range r.Ignore {
		if match(g, path) {
			return true
		}
	}
	return false
}
