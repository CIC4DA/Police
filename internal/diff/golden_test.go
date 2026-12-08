package diff

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// update is true when the tests run as "go test ./internal/diff -update".
// flag.Bool adds the flag and returns a pointer to its value. go test reads
// the command line before any test starts, so by then *update is set.
var update = flag.Bool("update", false, "rewrite testdata/diffs/*.golden.json from Parse's output")

// TestParseGolden parses each fixture, x.diff, and compares the result, as
// JSON, with x.golden.json. A golden file pins every path, hunk and line
// number, which matters most for the large real diffs: TestParseLargeFixtures
// only checks their totals.
//
// When Parse's output changes on purpose, run "go test ./internal/diff -update"
// to rewrite the golden files, and read the change with "git diff" before
// committing it: -update writes whatever Parse returns, right or wrong.
func TestParseGolden(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "diffs", "*.diff"))
	if err != nil {
		t.Fatal(err)
	}
	// With no fixtures the loop below would run nothing, and the test would
	// pass while checking nothing.
	if len(paths) == 0 {
		t.Fatal("no fixtures in testdata/diffs")
	}

	for _, path := range paths {
		file := filepath.Base(path)
		if file == "merge-combined.diff" {
			continue // Parse rejects it; TestParseCombinedFixture checks that
		}

		t.Run(file, func(t *testing.T) {
			files := parseFixture(t, file)
			got := encodeGolden(t, files)
			golden := strings.TrimSuffix(path, ".diff") + ".golden.json"

			if *update {
				// 0o644 is an octal number: the owner may read and write the
				// file, everyone else may only read it.
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("%v; to create it, run: go test ./internal/diff -update", err)
			}
			if !bytes.Equal(got, want) {
				n, gotLine, wantLine := firstDiffLine(got, want)
				// %.200s prints at most 200 characters: long-line.diff has a
				// 70,000-character line.
				t.Errorf("Parse(%s) differs from %s, first at line %d:\n got %.200s\nwant %.200s\n"+
					"If the change is meant, run: go test ./internal/diff -update, then check it with git diff.",
					file, filepath.Base(golden), n, gotLine, wantLine)
			}

			// The golden file must hold everything Parse returned. JSON can
			// lose things: it can only carry valid UTF-8 text, so it would
			// turn the bytes of a Latin-1 line into "\ufffd", and it skips
			// unexported struct fields. Decoding the JSON back (UnmarshalText
			// reads each "Kind") must give exactly what Parse returned.
			var back []FileDiff
			if err := json.Unmarshal(got, &back); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, files) {
				t.Errorf("Parse(%s): the JSON doesn't decode back to what Parse returned", file)
			}
		})
	}
}

// encodeGolden returns what a golden file holds: files as indented JSON,
// ending in a newline.
func encodeGolden(t *testing.T, files []FileDiff) []byte {
	t.Helper()

	// A bytes.Buffer is an io.Writer that keeps what is written to it in
	// memory. The Encoder writes its JSON there.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// By default the encoder writes <, > and & as \u003c, \u003e and \u0026,
	// so that JSON can go inside an HTML page safely. Go code is full of
	// them, so keep them readable.
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "\t")
	if err := enc.Encode(files); err != nil { // Encode ends with a newline
		t.Fatal(err)
	}
	return buf.Bytes()
}

// firstDiffLine returns the number of the first line, counting from 1, that
// differs between got and want, and that line from each.
func firstDiffLine(got, want []byte) (n int, gotLine, wantLine string) {
	g := strings.Split(string(got), "\n")
	w := strings.Split(string(want), "\n")
	// "range" over a number counts from 0 up to it, leaving it out.
	for i := range max(len(g), len(w)) {
		gotLine, wantLine = "(end of file)", "(end of file)"
		if i < len(g) {
			gotLine = g[i]
		}
		if i < len(w) {
			wantLine = w[i]
		}
		if gotLine != wantLine {
			return i + 1, gotLine, wantLine
		}
	}
	return 0, "", ""
}
