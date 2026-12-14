package review

import (
	"strings"
	"testing"

	"github.com/CIC4DA/police/internal/diff"
)

// parseOne parses a diff of one file.
func parseOne(t *testing.T, text string) diff.FileDiff {
	t.Helper()
	files, err := diff.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatalf("diff.Parse: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("diff.Parse returned %d files, want 1", len(files))
	}
	return files[0]
}

func TestRenderHunks(t *testing.T) {
	tests := []struct {
		name string
		diff string
		want string
	}{
		{
			name: "added, removed and context lines",
			diff: "diff --git a/main.go b/main.go\n" +
				"--- a/main.go\n" +
				"+++ b/main.go\n" +
				"@@ -3,4 +3,5 @@ func main() {\n" +
				" \tname := os.Args[1]\n" +
				"-\tf, err := os.Open(name)\n" +
				"+\tf, _ := os.Open(name)\n" +
				"+\tdefer f.Close()\n" +
				" \tio.Copy(os.Stdout, f)\n" +
				" }\n",
			want: "@@ -3,4 +3,5 @@ func main() {\n" +
				"3   \tname := os.Args[1]\n" +
				"  - \tf, err := os.Open(name)\n" +
				"4 + \tf, _ := os.Open(name)\n" +
				"5 + \tdefer f.Close()\n" +
				"6   \tio.Copy(os.Stdout, f)\n" +
				"7   }\n",
		},
		{
			name: "numbers line up across hunks",
			diff: "diff --git a/a.go b/a.go\n" +
				"--- a/a.go\n" +
				"+++ b/a.go\n" +
				"@@ -8,2 +8,3 @@\n" +
				" x := 1\n" +
				"+y := 2\n" +
				" z := 3\n" +
				"@@ -120,2 +121,1 @@ func tail() {\n" +
				"-\told()\n" +
				" }\n",
			want: "@@ -8,2 +8,3 @@\n" +
				"  8   x := 1\n" +
				"  9 + y := 2\n" +
				" 10   z := 3\n" +
				"@@ -120,2 +121,1 @@ func tail() {\n" +
				"    - \told()\n" +
				"121   }\n",
		},
		{
			name: "width set by the last line, not the first",
			diff: "diff --git a/a.go b/a.go\n" +
				"--- a/a.go\n" +
				"+++ b/a.go\n" +
				"@@ -98,2 +98,3 @@\n" +
				" a()\n" +
				"+b()\n" +
				" c()\n",
			want: "@@ -98,2 +98,3 @@\n" +
				" 98   a()\n" +
				" 99 + b()\n" +
				"100   c()\n",
		},
		{
			name: "empty lines leave no trailing space",
			diff: "diff --git a/a.go b/a.go\n" +
				"--- a/a.go\n" +
				"+++ b/a.go\n" +
				"@@ -1,2 +1,3 @@\n" +
				" package a\n" +
				"+\n" +
				" \n",
			want: "@@ -1,2 +1,3 @@\n" +
				"1   package a\n" +
				"2 +\n" +
				"3\n",
		},
		{
			name: "deleted file",
			diff: "diff --git a/old.go b/old.go\n" +
				"deleted file mode 100644\n" +
				"--- a/old.go\n" +
				"+++ /dev/null\n" +
				"@@ -1,2 +0,0 @@\n" +
				"-package old\n" +
				"-var x = 1\n",
			want: "@@ -1,2 +0,0 @@\n" +
				"  - package old\n" +
				"  - var x = 1\n",
		},
		{
			name: "binary file has no hunks",
			diff: "diff --git a/logo.png b/logo.png\n" +
				"Binary files a/logo.png and b/logo.png differ\n",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renderHunks(parseOne(t, tt.diff))
			if got != tt.want {
				t.Errorf("renderHunks:\n got:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}
