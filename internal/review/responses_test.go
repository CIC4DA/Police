package review

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/CIC4DA/police/internal/llm"
	"github.com/CIC4DA/police/internal/llm/openai"
)

// Both flags belong to this package only: run them as
// go test ./internal/review -run ... -capture (or -update), never with ./...
var (
	capture = flag.Bool("capture", false, "send the capture fixtures to the model at POLICE_TEST_OLLAMA and save its replies")
	update  = flag.Bool("update", false, "rewrite the golden files in testdata/responses and testdata/mr")
)

// responsesDir holds model replies, real and hand-made. A reply's name says
// which prompt it answers: <fixture>_<n>.txt is the reply to prompt n of the
// diff fixture, counting from 0 over all its files. A hand-made reply adds a
// label, as in police-1.1-core-types_3_cut-short.txt.
const responsesDir = "testdata/responses"

// captureFixtures are the diffs -capture sends to the model: Police's own
// first commits, 9 prompts in all.
var captureFixtures = []string{"police-1.0-cli-skeleton", "police-1.1-core-types"}

// fixturePrompts returns the prompts for every file of a diff fixture, in order.
func fixturePrompts(t *testing.T, fixture string) []chunkPrompt {
	t.Helper()
	var all []chunkPrompt
	for _, f := range loadFixture(t, fixture+".diff") {
		prompts, err := buildPrompts(f, DefaultContextTokens)
		if err != nil {
			t.Fatalf("%s: %v", fixture, err)
		}
		all = append(all, prompts...)
	}
	return all
}

// TestCaptureReplies asks a real model to review the capture fixtures and
// saves each reply as it came. It runs only with -capture, and overwrites the
// replies saved before. Run TestReplies with -update afterwards, and read the
// golden files it writes before committing them.
func TestCaptureReplies(t *testing.T) {
	if !*capture {
		t.Skip("run with -capture to save new replies from a real model")
	}
	base := os.Getenv("POLICE_TEST_OLLAMA")
	if base == "" {
		t.Fatal("-capture needs POLICE_TEST_OLLAMA, such as http://localhost:11434/v1")
	}
	model := cmp.Or(os.Getenv("POLICE_TEST_MODEL"), "qwen2.5-coder:7b")
	c, err := openai.New(openai.Config{BaseURL: base, Model: model})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(responsesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, fixture := range captureFixtures {
		for n, p := range fixturePrompts(t, fixture) {
			resp, err := c.Complete(t.Context(), llm.Request{Messages: p.messages, Temperature: new(0.0), JSON: true})
			if err != nil {
				t.Fatalf("%s prompt %d: %v", fixture, n, err)
			}
			name := fmt.Sprintf("%s_%d.txt", fixture, n)
			if err := os.WriteFile(filepath.Join(responsesDir, name), []byte(resp.Text), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: %s with %s, finish %q, %d prompt and %d reply tokens",
				name, p.chunk.Path(), model, resp.FinishReason, resp.PromptTokens, resp.CompletionTokens)
		}
	}
}

// replyPrompt reads a reply's file name: the fixture and the prompt number.
func replyPrompt(name string) (fixture string, n int, err error) {
	parts := strings.Split(strings.TrimSuffix(name, ".txt"), "_")
	if len(parts) < 2 || len(parts) > 3 {
		return "", 0, fmt.Errorf("%s: want <fixture>_<n>.txt or <fixture>_<n>_<label>.txt", name)
	}
	n, err = strconv.Atoi(parts[1])
	if err != nil || n < 0 {
		return "", 0, fmt.Errorf("%s: prompt number %q is not a number", name, parts[1])
	}
	return parts[0], n, nil
}

func TestReplyPrompt(t *testing.T) {
	for name, want := range map[string]string{
		"mixed_0.txt":                           "mixed 0 <nil>",
		"police-1.1-core-types_3_cut-short.txt": "police-1.1-core-types 3 <nil>",
	} {
		fixture, n, err := replyPrompt(name)
		if got := fmt.Sprint(fixture, " ", n, " ", err); got != want {
			t.Errorf("replyPrompt(%q) = %s, want %s", name, got, want)
		}
	}
	for _, name := range []string{"mixed.txt", "mixed_x.txt", "mixed_-1.txt", "a_1_b_c.txt"} {
		if _, _, err := replyPrompt(name); err == nil {
			t.Errorf("replyPrompt(%q): no error", name)
		}
	}
}

// replyResult is what readReply makes of a saved reply, as its golden file records it.
type replyResult struct {
	File     string    `json:"file"`
	Findings []Finding `json:"findings"`
	Skipped  []string  `json:"skipped,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// TestReplies runs readReply on every saved reply against the chunk it answers,
// and compares the result with the reply's .golden.json; -update rewrites those.
func TestReplies(t *testing.T) {
	names, err := filepath.Glob(filepath.Join(responsesDir, "*.txt"))
	if err != nil || len(names) == 0 {
		t.Fatalf("no replies in %s (%v)", responsesDir, err)
	}
	prompts := make(map[string][]chunkPrompt) // by fixture, built once each

	for _, path := range names {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			fixture, n, err := replyPrompt(name)
			if err != nil {
				t.Fatal(err)
			}
			if prompts[fixture] == nil {
				prompts[fixture] = fixturePrompts(t, fixture)
			}
			if n >= len(prompts[fixture]) {
				t.Fatalf("%s has %d prompts, not %d", fixture, len(prompts[fixture]), n+1)
			}
			chunk := prompts[fixture][n].chunk

			reply, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			findings, skipped, err := readReply(string(reply), chunk)
			got := replyResult{File: chunk.Path(), Findings: findings, Skipped: skipped}
			if err != nil {
				got.Error = err.Error()
			}

			// Whatever the reply, every finding kept is for this file, on a line it shows.
			lines := citableLines(chunk)
			for _, f := range findings {
				if f.File != chunk.Path() || !lines[f.Line] {
					t.Errorf("kept %s:%d, which the prompt didn't show", f.File, f.Line)
				}
				// The golden JSON omits the position, so it is checked against the chunk here.
				if l, _ := lineAt(chunk, f.Line); f.oldPath != chunk.OldPath || f.oldLine != l.OldNum || f.lineText != l.Content {
					t.Errorf("%s:%d located at %q:%d %q, want %q:%d %q",
						f.File, f.Line, f.oldPath, f.oldLine, f.lineText, chunk.OldPath, l.OldNum, l.Content)
				}
			}

			checkGolden(t, strings.TrimSuffix(path, ".txt")+".golden.json", got)
		})
	}
}

// checkGolden compares v, as indented JSON, with the golden file at path, or
// writes it there under -update.
func checkGolden(t *testing.T, path string, v any) {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep <, > and & as they are: they are common in code
	enc.SetIndent("", "\t")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}

	if *update {
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("result differs from %s (check it, then run with -update):\n got %s\nwant %s", path, buf.Bytes(), want)
	}
}
