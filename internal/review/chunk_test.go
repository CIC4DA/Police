package review

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"text/template"

	"github.com/CIC4DA/police/internal/diff"
)

// loadFixture parses one of the diff parser's fixtures.
func loadFixture(t *testing.T, name string) []diff.FileDiff {
	t.Helper()
	data, err := os.ReadFile("../diff/testdata/diffs/" + name)
	if err != nil {
		t.Fatal(err)
	}
	files, err := diff.Parse(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return files
}

// header formats h's ranges as git does, to compare pieces in one string.
func header(h diff.Hunk) string {
	return fmt.Sprintf("-%d,%d +%d,%d", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
}

func TestEstimateTokens(t *testing.T) {
	for _, tt := range []struct {
		s    string
		want int
	}{
		{"", 0},
		{"a", 1},
		{"abcde", 2},
		{"abcdef", 3},
		{strings.Repeat("x", 1000), 400},
	} {
		if got := estimateTokens(tt.s); got != tt.want {
			t.Errorf("estimateTokens(%d bytes) = %d, want %d", len(tt.s), got, tt.want)
		}
	}
}

func TestSplitHunk(t *testing.T) {
	tests := []struct {
		name string
		diff string
		want []string // each piece's header ranges
	}{
		{
			name: "edit",
			diff: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n" +
				"@@ -10,4 +10,5 @@ func f() {\n a\n-b\n+B\n+C\n d\n e\n",
			// Two lines a piece: [a -b] [+B +C] [d e]. The middle piece has no old
			// lines, so its old side names the line before it, as git does.
			want: []string{"-10,2 +10,1", "-11,0 +11,2", "-12,2 +13,2"},
		},
		{
			name: "new file",
			diff: "diff --git a/n.go b/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/n.go\n" +
				"@@ -0,0 +1,4 @@\n+a\n+b\n+c\n+d\n",
			want: []string{"-0,0 +1,2", "-0,0 +3,2"},
		},
		{
			name: "deleted file",
			diff: "diff --git a/d.go b/d.go\ndeleted file mode 100644\n--- a/d.go\n+++ /dev/null\n" +
				"@@ -1,3 +0,0 @@\n-a\n-b\n-c\n",
			want: []string{"-1,2 +0,0", "-3,1 +0,0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := parseOne(t, tt.diff).Hunks[0]
			budget := headerTokens(h) + 2*lineTokens(h.Lines[0]) // room for two short lines

			pieces, err := splitHunk(h, budget)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range pieces {
				got = append(got, header(p))
				if p.Section != h.Section {
					t.Errorf("piece %s: Section = %q, want %q", header(p), p.Section, h.Section)
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("pieces = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSplitHunkFits(t *testing.T) {
	h := parseOne(t, "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n").Hunks[0]
	pieces, err := splitHunk(h, hunkTokens(h))
	if err != nil || len(pieces) != 1 || !reflect.DeepEqual(pieces[0], h) {
		t.Errorf("a hunk that fits: got %v, %v; want it back unchanged", pieces, err)
	}
}

// TestChunkFileFixtures splits real diffs at several budgets and checks what
// must always hold: nothing over budget, no line lost or repeated, headers that
// match their lines.
func TestChunkFileFixtures(t *testing.T) {
	var files []diff.FileDiff
	for _, name := range []string{"xcrypto-v0.57.0-v0.58.0.diff", "police-1.0-cli-skeleton.diff", "police-1.1-core-types.diff", "mixed.diff"} {
		files = append(files, loadFixture(t, name)...)
	}

	for _, budget := range []int{300, 800, 2500} {
		for _, f := range files {
			chunks, err := chunkFile(f, budget)
			if errors.Is(err, errLineTooLong) && hasLineOver(f, budget) {
				continue // xcrypto has a 2.7 KB line of test data
			}
			if err != nil {
				t.Fatalf("budget %d, %s: %v", budget, f.Path(), err)
			}

			var lines []diff.Line
			for i, c := range chunks {
				if c.OldPath != f.OldPath || c.NewPath != f.NewPath || c.IsBinary != f.IsBinary {
					t.Errorf("budget %d, %s chunk %d: paths or IsBinary changed", budget, f.Path(), i)
				}
				used := 0
				for _, h := range c.Hunks {
					used += hunkTokens(h)
					checkHeader(t, f.Path(), h)
					lines = append(lines, h.Lines...)
				}
				if used > budget || estimateTokens(renderHunks(c)) > budget {
					t.Errorf("budget %d, %s chunk %d: %d tokens by hunk, %d rendered", budget, f.Path(), i,
						used, estimateTokens(renderHunks(c)))
				}
			}

			var want []diff.Line
			for _, h := range f.Hunks {
				want = append(want, h.Lines...)
			}
			if !reflect.DeepEqual(lines, want) {
				t.Errorf("budget %d, %s: the chunks' lines differ from the file's", budget, f.Path())
			}
		}
	}
}

// hasLineOver reports whether a line of f can't fit in budget even on its own.
func hasLineOver(f diff.FileDiff, budget int) bool {
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if headerTokens(h)+lineTokens(l) > budget {
				return true
			}
		}
	}
	return false
}

// checkHeader checks that h's counts and starts match its lines.
func checkHeader(t *testing.T, path string, h diff.Hunk) {
	t.Helper()
	oldLines, newLines, oldFirst, newFirst := 0, 0, 0, 0
	for _, l := range h.Lines {
		if l.Kind != diff.LineAdded {
			oldLines++
			if oldFirst == 0 {
				oldFirst = l.OldNum
			}
		}
		if l.Kind != diff.LineRemoved {
			newLines++
			if newFirst == 0 {
				newFirst = l.NewNum
			}
		}
	}
	if h.OldLines != oldLines || h.NewLines != newLines ||
		(oldLines > 0 && h.OldStart != oldFirst) || (newLines > 0 && h.NewStart != newFirst) {
		t.Errorf("%s: header %s doesn't match its lines (old %d from %d, new %d from %d)",
			path, header(h), oldLines, oldFirst, newLines, newFirst)
	}
}

func TestChunkFileOneChunk(t *testing.T) {
	f := parseOne(t, "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n@@ -9 +9 @@\n-c\n+d\n")
	chunks, err := chunkFile(f, 10000)
	if err != nil || len(chunks) != 1 || !reflect.DeepEqual(chunks[0], f) {
		t.Errorf("a file that fits: got %d chunks, %v; want the file back unchanged", len(chunks), err)
	}
}

func TestChunkFileLineTooLong(t *testing.T) {
	f := loadFixture(t, "long-line.diff")[0]
	_, err := chunkFile(f, 2000)
	if !errors.Is(err, errLineTooLong) || !strings.Contains(err.Error(), f.Path()) {
		t.Errorf("err = %v, want errLineTooLong naming %s", err, f.Path())
	}

	// A line fits only with room for its header too.
	f = parseOne(t, "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+"+strings.Repeat("x", 200)+"\n")
	h := f.Hunks[0]
	fits := headerTokens(h) + lineTokens(h.Lines[1])
	if _, err := chunkFile(f, fits-1); !errors.Is(err, errLineTooLong) {
		t.Errorf("budget %d: err = %v, want errLineTooLong", fits-1, err)
	}
	if _, err := chunkFile(f, fits); err != nil {
		t.Errorf("budget %d: %v", fits, err)
	}
}

func TestBuildPrompts(t *testing.T) {
	var big diff.FileDiff
	for _, f := range loadFixture(t, "xcrypto-v0.57.0-v0.58.0.diff") {
		if f.Path() == "acme/rfc8555_test.go" {
			big = f
		}
	}

	prompts, err := buildPrompts(big, DefaultContextTokens)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts) < 2 {
		t.Fatalf("got %d prompts for an 8 KB diff, want it split", len(prompts))
	}
	for i, p := range prompts {
		if n := estimateTokens(p.messages[0].Content) + estimateTokens(p.messages[1].Content); n > DefaultContextTokens-replyTokens {
			t.Errorf("prompt %d: about %d tokens, over %d", i, n, DefaultContextTokens-replyTokens)
		}
		if p.messages[0].Content != prompts[0].messages[0].Content {
			t.Errorf("prompt %d: the system message differs from the first prompt's", i)
		}
		// Each prompt shows exactly its own chunk.
		if want, _ := buildPrompt(p.chunk); !reflect.DeepEqual(p.messages, want) {
			t.Errorf("prompt %d: messages are not buildPrompt of its chunk", i)
		}
	}

	small := parseOne(t, "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n")
	prompts, err = buildPrompts(small, DefaultContextTokens)
	want, _ := buildPrompt(small)
	if err != nil || len(prompts) != 1 || !reflect.DeepEqual(prompts[0], chunkPrompt{chunk: small, messages: want}) {
		t.Errorf("a small file: got %d prompts, %v; want the whole file with buildPrompt's messages", len(prompts), err)
	}
}

func TestBuildPromptsErrors(t *testing.T) {
	small := parseOne(t, "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n")

	// The diff needs at least 100 tokens beside the reply and the prompt's own text.
	empty := small
	empty.Hunks = nil
	base, _ := buildPrompt(empty)
	least := replyTokens + estimateTokens(base[0].Content) + estimateTokens(base[1].Content) + 100
	if _, err := buildPrompts(small, least-1); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("a %d-token context: err = %v, want one about no room", least-1, err)
	}
	if _, err := buildPrompts(small, least); err != nil {
		t.Errorf("a %d-token context: %v", least, err)
	}
	if _, err := buildPrompts(loadFixture(t, "long-line.diff")[0], DefaultContextTokens); !errors.Is(err, errLineTooLong) {
		t.Errorf("a 70 KB line: err = %v, want errLineTooLong", err)
	}

	// A template that fails at once, and one that fails only once there are hunks.
	for _, text := range []string{
		`{{define "user"}}u{{end}}`,
		`{{define "system"}}s{{end}}{{define "user"}}{{if .Hunks}}{{template "missing"}}{{end}}{{end}}`,
	} {
		saved := reviewTmpl
		reviewTmpl = template.Must(template.New("review").Parse(text))
		_, err := buildPrompts(small, DefaultContextTokens)
		reviewTmpl = saved
		if err == nil || !strings.Contains(err.Error(), "review: prompt:") {
			t.Errorf("template %s: err = %v, want a review: prompt: error", text, err)
		}
	}
}
