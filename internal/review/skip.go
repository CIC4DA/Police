package review

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/CIC4DA/police/internal/diff"
)

// maxDiffLines is the most diff lines a file may have and still be reviewed.
// On a CPU-only model a chunk of about 100 lines takes some 40 seconds, so
// 1,500 lines is already 10 minutes for one file.
const maxDiffLines = 1500

// lockFiles are the base names of files that package managers write. Their
// diffs are long, machine-made and never the place a bug comes from.
var lockFiles = map[string]bool{
	"go.sum": true, "go.work.sum": true,
	"package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "bun.lockb": true,
	"Cargo.lock": true, "poetry.lock": true, "Pipfile.lock": true, "uv.lock": true,
	"Gemfile.lock": true, "composer.lock": true, "flake.lock": true,
}

// vendorDirs are directories that hold other people's code.
var vendorDirs = []string{"vendor", "node_modules"}

// generated matches the line Go's tools put at the top of a generated file
// (see "go help generate").
var generated = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// skipReason says why f shouldn't be sent to the model, or returns "" if it
// should. Each rule saves a model call that couldn't find anything useful.
func skipReason(f diff.FileDiff) string {
	p := f.Path()
	switch {
	case f.IsBinary:
		return "binary file"
	case f.IsDeleted():
		return "deleted file: no lines left to comment on"
	case len(f.Hunks) == 0:
		return "no changed lines" // a pure rename, a mode change or an empty file
	case lockFiles[path.Base(p)]:
		return "lock file"
	case inDir(p, vendorDirs):
		return "vendored code"
	case strings.HasSuffix(p, ".min.js") || strings.HasSuffix(p, ".min.css"):
		return "minified file"
	case hasGeneratedMarker(f):
		return "generated file"
	}
	if n := diffLines(f); n > maxDiffLines {
		return fmt.Sprintf("too large to review: %d diff lines, more than %d", n, maxDiffLines)
	}
	return ""
}

// inDir reports whether any directory in p is one of dirs.
func inDir(p string, dirs []string) bool {
	for _, dir := range strings.Split(path.Dir(p), "/") {
		if slices.Contains(dirs, dir) {
			return true
		}
	}
	return false
}

// hasGeneratedMarker reports whether the diff shows a "Code generated ... DO
// NOT EDIT." line in the new file. An edit far from the top won't show it.
func hasGeneratedMarker(f diff.FileDiff) bool {
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if l.Kind != diff.LineRemoved && generated.MatchString(l.Content) {
				return true
			}
		}
	}
	return false
}

// diffLines counts the lines in f's hunks: what the model would be shown.
func diffLines(f diff.FileDiff) int {
	n := 0
	for _, h := range f.Hunks {
		n += len(h.Lines)
	}
	return n
}

// testDirs are directories that hold only tests or test data.
var testDirs = []string{"testdata", "__tests__"}

// isTestFile reports whether p is a test or test data, by the usual names in
// Go, JavaScript, TypeScript and Python.
func isTestFile(p string) bool {
	base := path.Base(p)
	name, ext := strings.TrimSuffix(base, path.Ext(base)), path.Ext(base)
	switch {
	case strings.HasSuffix(base, "_test.go"):
		return true
	case strings.HasSuffix(name, ".test"), strings.HasSuffix(name, ".spec"):
		return true // app.test.ts, app.spec.js
	case ext == ".py" && (strings.HasPrefix(name, "test_") || strings.HasSuffix(name, "_test")):
		return true
	}
	return inDir(p, testDirs)
}
