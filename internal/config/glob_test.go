package config

import (
	"path"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	tests := []struct {
		pattern string
		name    string
		want    bool
	}{
		{"**/*.lock", "x.lock", true},
		{"**/*.lock", "a/b.lock", true},
		{"**/*.lock", "a/b/c.lock", true},
		{"**/*.lock", "x.locks", false},
		{"**/*.lock", "a/x.lock/b.go", false}, // a directory named *.lock

		{"vendor/**", "vendor/a/b.go", true},
		{"vendor/**", "vendor/a.go", true},
		{"vendor/**", "vendor", true}, // ** matches zero segments
		{"vendor/**", "src/vendor.go", false},
		{"vendor/**", "vendorx/a.go", false},
		{"vendor/**", "src/vendor/a.go", false}, // anchored at the repo root

		{"*.lock", "x.lock", true},
		{"*.lock", "a/x.lock", false},
		{"*.lock", ".lock", true}, // dot files are not special
		{"*.LOCK", "x.lock", false},

		{"**", "a", true},
		{"**", "a/b/c.go", true},
		{"**", ".github/workflows/ci.yml", true},

		{"**/*_generated.go", "api_generated.go", true},
		{"**/*_generated.go", "internal/x/api_generated.go", true},
		{"**/*_generated.go", "internal/x/api_generated.go.txt", false},

		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/x/c", false},
		{"a/**/b", "x/a/b", false},
		{"**/test/**", "test/a.go", true},
		{"**/test/**", "x/test/y/z.go", true},
		{"**/test/**", "x/testing/y.go", false},
		{"**/**/a", "a", true},

		// ** inside a segment is two stars, so it stays within that segment.
		{"src/**.go", "src/a.go", true},
		{"src/**.go", "src/x/a.go", false},

		{"cmd/police/main.go", "cmd/police/main.go", true},
		{"cmd/police/main.go", "cmd/police/main.go.bak", false},
		{"cmd/police/main.go", "cmd/police", false},
		{"cmd/police", "cmd/police/main.go", false},

		{"file?.go", "file1.go", true},
		{"file?.go", "file10.go", false},
		{"file?.go", "file/.go", false},

		{"[abc].go", "a.go", true},
		{"[abc].go", "d.go", false},
		{"[a-c].go", "b.go", true},
		{"[^abc].go", "d.go", true},
		{"[^abc].go", "a.go", false},
		{`\*.go`, "*.go", true},
		{`\*.go`, "a.go", false},

		{"[", "[", false}, // a malformed pattern matches nothing
	}
	for _, tt := range tests {
		if got := match(tt.pattern, tt.name); got != tt.want {
			t.Errorf("match(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
		}
	}
}

func TestValidGlob(t *testing.T) {
	valid := []string{
		"**/*.lock",
		"vendor/**",
		"*.lock",
		"**",
		"a/**/b",
		"src/**.go",
		"a/[abc]/b",
		"[^abc].go",
		`\*.go`,
		"cmd/police/main.go",
		// Dots are only special as a whole segment.
		".github/**",
		".*",
		"*.d.ts",
		"a..b",
		"...",
	}
	for _, p := range valid {
		if err := validGlob(p); err != nil {
			t.Errorf("validGlob(%q) = %v, want nil", p, err)
		}
	}

	invalid := []string{
		"[",
		"docs/[ab",
		"**/[",
		"[/**",
		"a/[]/b",
		"[a-]",
		`src\`,
		// Paths are relative and have no empty segments, so these could
		// never match anything.
		"",
		"/vendor/**",
		"vendor/",
		"a//b",
		// Diff paths are clean, so . and .. segments never appear in them.
		"./secrets/**",
		"a/../b",
		"..",
		".",
		"a/.",
	}
	for _, p := range invalid {
		if err := validGlob(p); err == nil {
			t.Errorf("validGlob(%q) = nil, want an error", p)
		}
	}
}

// TestMatchManyDoubleStars checks that match does not try every split of the
// path for each **, which would take years on the first of these inputs. A
// slow matcher fails after a second instead of hanging the suite.
func TestMatchManyDoubleStars(t *testing.T) {
	prefix := strings.Repeat("a/", 29) // each path below has 30 segments
	tests := []struct {
		pattern string
		name    string
		want    bool
	}{
		{strings.Repeat("**/", 50) + "x", prefix + "b", false},
		{strings.Repeat("**/", 50) + "x", prefix + "x", true},
		{strings.Repeat("**/*/", 25) + "x", prefix + "b", false},
		{strings.Repeat("**/*/", 25) + "x", prefix + "x", true},
		{strings.Repeat("**/*/", 30) + "x", prefix + "x", false}, // needs 31 segments
	}
	for _, tt := range tests {
		desc := strings.Count(tt.pattern, "**")
		// Buffered, so a match still running when the test gives up can finish.
		done := make(chan bool, 1)
		go func() { done <- match(tt.pattern, tt.name) }()
		select {
		case got := <-done:
			if got != tt.want {
				t.Errorf("match(pattern with %d **, %q) = %v, want %v", desc, tt.name, got, tt.want)
			}
		case <-time.After(time.Second):
			t.Fatalf("match(pattern with %d **, %q) still running after 1s", desc, tt.name)
		}
	}
}

// slowMatch is match's definition written as plainly as possible: each **
// tries every split of the rest of the path. Its cost grows with the number
// of **, so it only runs on short inputs.
func slowMatch(pattern, name []string) bool {
	if len(pattern) == 0 {
		return len(name) == 0
	}
	if pattern[0] == "**" {
		for i := 0; i <= len(name); i++ {
			if slowMatch(pattern[1:], name[i:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	ok, _ := path.Match(pattern[0], name[0])
	return ok && slowMatch(pattern[1:], name[1:])
}

// sequences returns every list of 1 to n segments drawn from segs.
func sequences(segs []string, n int) [][]string {
	var all, level [][]string
	level = [][]string{nil}
	for range n {
		var next [][]string
		for _, p := range level {
			for _, s := range segs {
				next = append(next, append(slices.Clone(p), s))
			}
		}
		all = append(all, next...)
		level = next
	}
	return all
}

// TestMatchAgreesWithDefinition compares match with slowMatch on every short
// pattern and path, so a faster algorithm keeps exactly the same meaning.
func TestMatchAgreesWithDefinition(t *testing.T) {
	patterns := sequences([]string{"**", "*", "a", "b", "[ab]", "a*"}, 4)
	names := sequences([]string{"a", "b", "ab"}, 5)
	fails := 0
	for _, p := range patterns {
		ps := strings.Join(p, "/")
		for _, n := range names {
			ns := strings.Join(n, "/")
			if got, want := match(ps, ns), slowMatch(p, n); got != want {
				t.Errorf("match(%q, %q) = %v, want %v", ps, ns, got, want)
				if fails++; fails == 20 {
					t.Fatal("too many differences")
				}
			}
		}
	}
}
