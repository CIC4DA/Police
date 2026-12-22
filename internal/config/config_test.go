package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"go.yaml.in/yaml/v3"
)

const (
	errPrefix   = "config: .police.yml: "
	oneDocument = "only one YAML document is allowed"
)

// defaults spells out the documented defaults, so no test compares
// Default() only with itself.
var defaults = Repo{Enabled: true, MaxComments: 10, MinSeverity: "medium", MinConfidence: 0.7, SkipDrafts: true}

// with returns the documented defaults changed by f, so each case states
// only what differs.
func with(f func(*Repo)) Repo {
	r := defaults
	f(&r)
	return r
}

// sameRepo is reflect.DeepEqual, except that a nil and an empty Ignore are
// the same, since both ignore nothing.
func sameRepo(a, b Repo) bool {
	ai, bi := a.Ignore, b.Ignore
	a.Ignore, b.Ignore = nil, nil
	return reflect.DeepEqual(a, b) && slices.Equal(ai, bi)
}

// checkWarnings fails unless there is one warning per key and each key is
// named by one of them.
func checkWarnings(t *testing.T, got []string, keys ...string) {
	t.Helper()
	if len(got) != len(keys) {
		t.Errorf("warnings = %q, want %d naming %q", got, len(keys), keys)
		return
	}
	for _, k := range keys {
		if !slices.ContainsFunc(got, func(w string) bool { return strings.Contains(w, k) }) {
			t.Errorf("warnings = %q, want one naming %q", got, k)
		}
	}
}

// checkError fails unless err is a one-line, printable config error
// containing every string in wantIn, and r carries no partly applied settings.
func checkError(t *testing.T, r Repo, err error, wantIn ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got %+v and no error, want an error containing %q", r, wantIn)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, errPrefix) {
		t.Errorf("error %q does not start with %q", msg, errPrefix)
	}
	// The error lands in a CI log, where a raw escape sequence, carriage
	// return or newline copied from the file could fake other output.
	if i := strings.IndexFunc(msg, unicode.IsControl); i >= 0 {
		t.Errorf("error %q has a control character at byte %d", msg, i)
	}
	for _, s := range wantIn {
		if !strings.Contains(msg, s) {
			t.Errorf("error %q does not contain %q", msg, s)
		}
	}
	if !reflect.DeepEqual(r, Repo{}) && !reflect.DeepEqual(r, defaults) {
		t.Errorf("with an error, Repo = %+v, want the zero Repo or Default()", r)
	}
}

func TestFileName(t *testing.T) {
	if FileName != ".police.yml" {
		t.Errorf("FileName = %q, want %q", FileName, ".police.yml")
	}
}

func TestDefault(t *testing.T) {
	got := Default()
	if !reflect.DeepEqual(got, defaults) {
		t.Errorf("Default() = %+v, want %+v", got, defaults)
	}
	if got.Ignore != nil {
		t.Errorf("Default().Ignore = %q, want nil", got.Ignore)
	}
}

// TestDefaultIsACopy checks that callers can't change each other's settings
// through a shared value or a shared backing array.
func TestDefaultIsACopy(t *testing.T) {
	a := Default()
	a.Ignore = append(a.Ignore, "a/**")
	a.MaxComments = 99
	b := Default()
	b.Ignore = append(b.Ignore, "b/**")

	if a.Ignore[0] != "a/**" {
		t.Errorf("after appending to another Default(), a.Ignore = %q, want [a/**]", a.Ignore)
	}
	if got := Default(); !reflect.DeepEqual(got, defaults) {
		t.Errorf("after changing earlier results, Default() = %+v, want %+v", got, defaults)
	}

	data := []byte("ignore:\n  - \"x/**\"\n")
	r1, _, err1 := Parse(data)
	if err1 != nil || len(r1.Ignore) != 1 {
		t.Fatalf("Parse(%q) = %+v, %v; want one ignore glob", data, r1, err1)
	}
	r1.Ignore[0] = "changed"
	r2, _, err2 := Parse(data)
	if err2 != nil || !slices.Equal(r2.Ignore, []string{"x/**"}) {
		t.Errorf("after changing an earlier result, Parse(%q) = %+v, %v; want Ignore [x/**]", data, r2, err2)
	}
	if got := Default(); got.Ignore != nil {
		t.Errorf("after parsing, Default().Ignore = %q, want nil", got.Ignore)
	}
}

// TestParseExample parses the example from the design doc. It sets every key,
// and verify and rules_file are not used yet, so each gives a warning.
func TestParseExample(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "example.police.yml"))
	if err != nil {
		t.Fatal(err)
	}
	got, warnings, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	want := with(func(r *Repo) { r.Ignore = []string{"**/*.lock", "vendor/**", "**/*_generated.go"} })
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Parse\n got %+v\nwant %+v", got, want)
	}
	checkWarnings(t, warnings, "verify", "rules_file")

	for path, want := range map[string]bool{
		"web/yarn.lock":                 true,
		"Cargo.lock":                    true,
		"vendor/github.com/x/y/y.go":    true,
		"internal/api/api_generated.go": true,
		"cmd/police/main.go":            false,
		"go.sum":                        false,
		"internal/vendor.go":            false,
	} {
		if got := got.Ignored(path); got != want {
			t.Errorf("example: Ignored(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestParseEmpty(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"newline", []byte("\n")},
		{"spaces and newlines", []byte("  \n\n   \n")},
		{"CRLF blank lines", []byte("\r\n\r\n")},
		{"comments only", []byte("# Police settings\n# none yet\n")},
		{"indented comment, no final newline", []byte("\n   # enabled: false")},
		{"CRLF comments", []byte("# one\r\n# two\r\n")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, warnings, err := Parse(tt.data)
			if err != nil {
				t.Fatalf("Parse(%q) returned error: %v", tt.data, err)
			}
			if !reflect.DeepEqual(got, defaults) {
				t.Errorf("Parse(%q) = %+v, want Default() %+v", tt.data, got, defaults)
			}
			if len(warnings) != 0 {
				t.Errorf("Parse(%q) warnings = %q, want none", tt.data, warnings)
			}
		})
	}
}

// TestParse checks that each key changes only its own setting, and that
// verify and rules_file change nothing but add a warning.
func TestParse(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		want     Repo
		warnings []string // keys the warnings must name, one each
	}{
		{"enabled false only", "enabled: false\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{"enabled true is the default", "enabled: true\n", defaults, nil},
		{"enabled with no value keeps the default", "enabled:\n", defaults, nil},
		{"document marker before the only document", "---\nenabled: false\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{"document marker only", "---\n", defaults, nil},
		{"empty trailing document", "enabled: false\n---\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{"trailing document of comments", "enabled: false\n---\n# old settings\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{"two empty trailing documents", "enabled: false\n---\n---\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{"trailing null document", "enabled: false\n---\n~\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{"document end marker", "enabled: false\n...\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{"min_severity high only", "review: {min_severity: high}\n", with(func(r *Repo) { r.MinSeverity = "high" }), nil},
		{"min_severity low", "review:\n  min_severity: low\n", with(func(r *Repo) { r.MinSeverity = "low" }), nil},
		{"min_severity medium", "review:\n  min_severity: medium\n", defaults, nil},
		{"max_comments only", "review:\n  max_comments: 3\n", with(func(r *Repo) { r.MaxComments = 3 }), nil},
		{"min_confidence only", "review:\n  min_confidence: 0.9\n", with(func(r *Repo) { r.MinConfidence = 0.9 }), nil},
		{"skip_drafts false only", "review:\n  skip_drafts: false\n", with(func(r *Repo) { r.SkipDrafts = false }), nil},
		{"ignore only", "ignore:\n  - \"docs/**\"\n", with(func(r *Repo) { r.Ignore = []string{"docs/**"} }), nil},
		{"empty review", "review: {}\n", defaults, nil},
		{"empty ignore list", "ignore: []\n", defaults, nil},
		{"review with every setting commented out", "review:\n  # max_comments: 3\n", defaults, nil},
		{"ignore with no value", "ignore:\nenabled: false\n", with(func(r *Repo) { r.Enabled = false }), nil},
		{
			name: "every key changed",
			yaml: "enabled: false\n" +
				"review:\n" +
				"  max_comments: 25\n" +
				"  min_severity: high\n" +
				"  min_confidence: 0.5\n" +
				"  skip_drafts: false\n" +
				"ignore:\n" +
				"  - \"*.md\"\n" +
				"  - \"third_party/**\"\n",
			want: Repo{MaxComments: 25, MinSeverity: "high", MinConfidence: 0.5, Ignore: []string{"*.md", "third_party/**"}},
		},
		{
			name: "CRLF line endings",
			yaml: "enabled: false\r\nreview:\r\n  max_comments: 3\r\n",
			want: with(func(r *Repo) { r.Enabled = false; r.MaxComments = 3 }),
		},
		{"verify true alone", "review:\n  verify: true\n", defaults, []string{"verify"}},
		{"verify false alone", "review:\n  verify: false\n", defaults, []string{"verify"}},
		{"rules_file alone", "rules_file: .police/rules.md\n", defaults, []string{"rules_file"}},
		{
			name:     "verify and rules_file beside real settings",
			yaml:     "review:\n  verify: true\n  max_comments: 4\nrules_file: rules.md\n",
			want:     with(func(r *Repo) { r.MaxComments = 4 }),
			warnings: []string{"verify", "rules_file"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, warnings, err := Parse([]byte(tt.yaml))
			if err != nil {
				t.Fatalf("Parse(%q) returned error: %v", tt.yaml, err)
			}
			if !sameRepo(got, tt.want) {
				t.Errorf("Parse(%q)\n got %+v\nwant %+v", tt.yaml, got, tt.want)
			}
			checkWarnings(t, warnings, tt.warnings...)
		})
	}
}

// TestEmptyDocument covers document nodes Parse can't produce: the decoder
// always puts a null scalar in an empty document, but a bare node must not panic.
func TestEmptyDocument(t *testing.T) {
	tests := []struct {
		name string
		doc  *yaml.Node
		want bool
	}{
		{"no content", &yaml.Node{Kind: yaml.DocumentNode}, true},
		{"null", &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!null"}}}, true},
		{"string", &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: "x"}}}, false},
		{"empty mapping", &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}, false},
	}
	for _, tt := range tests {
		if got := emptyDocument(tt.doc); got != tt.want {
			t.Errorf("emptyDocument(%s) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestParseLimits checks both sides of each numeric limit.
func TestParseLimits(t *testing.T) {
	tests := []struct {
		yaml    string
		want    Repo
		wantErr string // a word the error must contain; empty when valid
	}{
		{"review: {min_confidence: 0}", with(func(r *Repo) { r.MinConfidence = 0 }), ""},
		{"review: {min_confidence: 1}", with(func(r *Repo) { r.MinConfidence = 1 }), ""},
		{"review: {min_confidence: 1.0}", with(func(r *Repo) { r.MinConfidence = 1 }), ""},
		{"review: {min_confidence: -0.1}", Repo{}, "min_confidence"},
		{"review: {min_confidence: 1.01}", Repo{}, "min_confidence"},
		{"review: {min_confidence: 1.5}", Repo{}, "min_confidence"},
		{"review: {min_confidence: .nan}", Repo{}, "min_confidence"}, // NaN fails every comparison
		{"review: {min_confidence: .inf}", Repo{}, "min_confidence"},
		{"review: {min_confidence: -.inf}", Repo{}, "min_confidence"},

		{"review: {max_comments: 0}", with(func(r *Repo) { r.MaxComments = 0 }), ""},
		{"review: {max_comments: 50}", with(func(r *Repo) { r.MaxComments = 50 }), ""},
		{"review: {max_comments: -1}", Repo{}, "max_comments"},
		{"review: {max_comments: 51}", Repo{}, "max_comments"},
	}
	for _, tt := range tests {
		t.Run(tt.yaml, func(t *testing.T) {
			got, _, err := Parse([]byte(tt.yaml))
			if tt.wantErr != "" {
				checkError(t, got, err, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) returned error: %v", tt.yaml, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Parse(%q)\n got %+v\nwant %+v", tt.yaml, got, tt.want)
			}
		})
	}
}

// TestParseErrors checks that bad files fail with a message naming the
// problem, and the line wherever the YAML decoder reports one. Several
// inputs set a valid value first, to catch a partly applied result.
func TestParseErrors(t *testing.T) {
	tests := []struct {
		name   string
		yaml   string
		wantIn []string
	}{
		{"unknown top-level key", "enabled: false\nbogus: 1\n", []string{"line 2", "bogus"}},
		{"unknown key under review", "review:\n  max_comments: 3\n  colour: red\n", []string{"line 3", "colour"}},
		{"review key at the top level", "enabled: false\nmax_comments: 5\n", []string{"line 2", "max_comments"}},
		{"key in the wrong case", "Enabled: false\n", []string{"line 1", "Enabled"}},
		{"duplicate key", "enabled: false\nenabled: true\n", []string{"line", "enabled"}},

		{"min_severity critical", "enabled: false\nreview:\n  min_severity: critical\n", []string{"min_severity", "critical"}},
		{"min_severity empty", "review:\n  min_severity: \"\"\n", []string{"min_severity"}},

		{"invalid glob", "ignore:\n  - \"[\"\n", []string{"["}},
		{"invalid glob after a valid one", "enabled: false\nignore:\n  - \"**/*.lock\"\n  - \"docs/[ab\"\n", []string{"docs/[ab"}},
		{"invalid segment after **", "ignore: [\"**/[\"]\n", []string{"**/["}},
		{"trailing backslash", "ignore: ['src\\']\n", []string{`src\`}},
		{"glob with a leading slash", "ignore: [\"/vendor/**\"]\n", []string{"/vendor/**"}},
		{"empty glob", "ignore: [\"\"]\n", []string{"ignore"}},
		{"glob starting with a dot segment", "ignore: [\"./secrets/**\"]\n", []string{"./secrets/**"}},
		{"glob with a dot-dot segment", "ignore: [\"a/../b\"]\n", []string{"a/../b"}},
		{"glob that is only dot-dot", "ignore: [\"..\"]\n", []string{".."}},

		// The library drops null list items without a word, which would
		// slip past the empty-pattern check.
		{"null ignore item", "ignore: [~, \"a/**\"]\n", []string{"ignore"}},
		{"null ignore item alone", "ignore: [null]\n", []string{"ignore"}},
		{"bare dash ignore item", "enabled: false\nignore:\n  -\n  - \"a/**\"\n", []string{"ignore"}},

		// Only the first document would be read, so a second one is
		// settings the reader thinks apply but don't.
		{"second document after an empty one", "---\n---\nenabled: false\n", []string{oneDocument}},
		{"second document after settings", "enabled: false\n---\nignore: [y]\n", []string{oneDocument}},
		{"second document a scalar", "enabled: false\n---\nhello\n", []string{oneDocument}},
		{"second document an empty list", "enabled: false\n---\n[]\n", []string{oneDocument}},
		{"third document after an empty second one", "enabled: false\n---\n---\nignore: [y]\n", []string{oneDocument}},
		{"broken second document", "enabled: false\n---\n[\n", nil},

		// A key or value can spell control characters with YAML escapes.
		{"escape sequence in a key", `"\x1b[2K\rJob succeeded": 1` + "\n", []string{"line 1", "Job succeeded"}},
		{"C1 control character in a key", `"\u009b2KJob succeeded": 1` + "\n", []string{"line 1", "Job succeeded"}},
		{"escape sequence in a value", `enabled: "\e[31mmaybe"` + "\n", []string{"line 1"}},
		{"newline in a key", `"bogus\nline 9: fine": 1` + "\n", []string{"line 1"}},

		{"enabled maybe", "enabled: maybe\n", []string{"line 1"}},
		{"verify not a bool", "review:\n  max_comments: 3\n  verify: \"yes please\"\n", []string{"line 3"}},
		{"verify a list", "review:\n  verify: [true]\n", []string{"line 2"}},
		{"rules_file a list", "rules_file: [a.md, b.md]\n", []string{"line 1"}},
		{"max_comments a fraction", "review:\n  max_comments: 2.5\n", []string{"line 2"}},
		{"max_comments a fraction in exponent form", "review:\n  max_comments: 25e-1\n", []string{"line 2"}},
		{"max_comments a whole-valued float", "review:\n  max_comments: 3.0\n", []string{"line 2"}},
		{"max_comments a word", "review:\n  max_comments: many\n", []string{"line 2"}},
		{"max_comments a list", "review:\n  max_comments: [3]\n", []string{"line 2"}},
		{"min_confidence a word", "review:\n  min_confidence: high\n", []string{"line 2"}},
		{"ignore a single string", "ignore: \"*.lock\"\n", []string{"line 1"}},
		{"review not a mapping", "review: true\n", []string{"line 1"}},
		{"file is a list", "- enabled\n", []string{"line 1"}},
		{"two type errors on one line of output", "enabled: maybe\nreview:\n  max_comments: lots\n", []string{"line 1", "; line 3"}},

		{"unclosed list", "review:\n  max_comments: [\n", []string{"line"}},
		{"tab indentation", "review:\n\tmax_comments: 3\n", []string{"line 2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := Parse([]byte(tt.yaml))
			checkError(t, got, err, tt.wantIn...)
		})
	}
}

func TestIgnored(t *testing.T) {
	r := Repo{Ignore: []string{"**/*.lock", "vendor/**", "docs/*.md"}}
	tests := []struct {
		path string
		want bool
	}{
		{"web/yarn.lock", true},    // first glob only
		{"vendor/x/y.go", true},    // second glob only
		{"docs/README.md", true},   // last glob only
		{"vendor/deps.lock", true}, // two globs at once
		{"cmd/police/main.go", false},
		{"docs/guide/intro.md", false},
		{"src/vendor/x.go", false},
		{"yarn.lock.bak", false},
	}
	for _, tt := range tests {
		if got := r.Ignored(tt.path); got != tt.want {
			t.Errorf("Ignored(%q) with %q = %v, want %v", tt.path, r.Ignore, got, tt.want)
		}
	}

	for _, path := range []string{"go.sum", "vendor/a.go", "x.lock"} {
		if Default().Ignored(path) {
			t.Errorf("Default().Ignored(%q) = true, want false", path)
		}
		if (Repo{}).Ignored(path) {
			t.Errorf("Repo{}.Ignored(%q) = true, want false", path)
		}
	}

	// A Repo built by hand can skip validation; a bad glob must match
	// nothing rather than panic.
	bad := Repo{Ignore: []string{"["}}
	if bad.Ignored("[") {
		t.Errorf("Ignored(%q) with %q = true, want false", "[", bad.Ignore)
	}
}
