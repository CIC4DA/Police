package review

import (
	"strings"
	"testing"
	"text/template"

	"github.com/CIC4DA/police/internal/llm"
)

func TestBuildPrompt(t *testing.T) {
	f := parseOne(t, "diff --git a/main.go b/main.go\n"+
		"--- a/main.go\n"+
		"+++ b/main.go\n"+
		"@@ -3,2 +3,3 @@ func main() {\n"+
		" \tname := os.Args[1]\n"+
		"+\tf, _ := os.Open(name)\n"+
		" }\n")

	msgs, err := buildPrompt(f)
	if err != nil {
		t.Fatalf("buildPrompt: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Role != llm.RoleSystem || msgs[1].Role != llm.RoleUser {
		t.Fatalf("got %d messages %+v, want a system message, then a user message", len(msgs), msgs)
	}

	wantUser := "File: main.go\n" +
		"\n" +
		"@@ -3,2 +3,3 @@ func main() {\n" +
		"3   \tname := os.Args[1]\n" +
		"4 + \tf, _ := os.Open(name)\n" +
		"5   }\n"
	if msgs[1].Content != wantUser {
		t.Errorf("user message:\n got:\n%s\nwant:\n%s", msgs[1].Content, wantUser)
	}

	system := msgs[0].Content
	for _, want := range []string{
		`{"findings": [`,       // the JSON shape
		`"code": "<code>"`,     // the quote that anchors a finding's line
		"return an empty list", // so a clean file gets no made-up findings
		"line number in the new file",
	} {
		if !strings.Contains(system, want) {
			t.Errorf("system message has no %q", want)
		}
	}
	if strings.Contains(system, "{{") || strings.HasPrefix(system, "\n") || strings.HasSuffix(system, "\n") {
		t.Errorf("system message has template syntax or stray newlines:\n%q", system)
	}
}

// The prompt names every severity the parser accepts, so the two can't drift apart.
func TestPromptNamesEverySeverity(t *testing.T) {
	msgs, err := buildPrompt(parseOne(t, "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []Severity{SeverityLow, SeverityMedium, SeverityHigh} {
		if !strings.Contains(msgs[0].Content, `"`+string(s)+`"`) {
			t.Errorf("system message doesn't name severity %q", s)
		}
	}
}

func TestPromptFileStatus(t *testing.T) {
	tests := []struct {
		name     string
		diff     string
		wantLine string // the user message's first line
	}{
		{
			name:     "edited",
			diff:     "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n",
			wantLine: "File: a.go",
		},
		{
			name:     "new",
			diff:     "diff --git a/n.go b/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/n.go\n@@ -0,0 +1 @@\n+package n\n",
			wantLine: "File: n.go (new file)",
		},
		{
			name:     "deleted",
			diff:     "diff --git a/d.go b/d.go\ndeleted file mode 100644\n--- a/d.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-package d\n",
			wantLine: "File: d.go (deleted file)",
		},
		{
			name: "renamed",
			diff: "diff --git a/old.go b/new.go\nsimilarity index 90%\nrename from old.go\nrename to new.go\n" +
				"--- a/old.go\n+++ b/new.go\n@@ -1 +1 @@\n-a\n+b\n",
			wantLine: "File: new.go (renamed from old.go)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msgs, err := buildPrompt(parseOne(t, tt.diff))
			if err != nil {
				t.Fatal(err)
			}
			if first, _, _ := strings.Cut(msgs[1].Content, "\n"); first != tt.wantLine {
				t.Errorf("first line = %q, want %q", first, tt.wantLine)
			}
		})
	}
}

func TestBuildPromptTemplateErrors(t *testing.T) {
	// Swap in a template with a part missing, and put the real one back afterwards.
	for _, text := range []string{
		`{{define "user"}}u{{end}}`,   // no "system"
		`{{define "system"}}s{{end}}`, // no "user"
	} {
		saved := reviewTmpl
		reviewTmpl = template.Must(template.New("review").Parse(text))
		_, err := buildPrompt(parseOne(t, "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n"))
		reviewTmpl = saved
		if err == nil || !strings.Contains(err.Error(), "review: prompt:") {
			t.Errorf("template %s: err = %v, want a review: prompt: error", text, err)
		}
	}
}
