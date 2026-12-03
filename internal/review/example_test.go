// Examples usually live in their own test package, named after the package
// with "_test" added. It sits in the same folder but is compiled separately,
// so it can only use exported names, exactly like real users of the package.
// That's why everything below is written review.Finding, review.SeverityHigh.
package review_test

import (
	"encoding/json"
	"fmt"

	"github.com/CIC4DA/police/internal/review"
)

// ExampleFinding shows the JSON a Finding turns into.
//
// A function named ExampleXxx is an example. "go test" runs it and compares
// everything it printed with the "// Output:" comment at the end; if they
// differ, the test fails. The name ties it to what it documents
// (ExampleFinding goes with the Finding type), and doc sites such as
// pkg.go.dev show it there.
func ExampleFinding() {
	f := review.Finding{
		File:        "internal/server/handler.go",
		Line:        42,
		Severity:    review.SeverityHigh,
		Category:    "error-handling",
		Title:       "Error from Close is ignored",
		Explanation: "If Close fails, the written data may be lost and nobody is told.",
		Confidence:  0.8,
	}

	// MarshalIndent is Marshal with line breaks and indentation, which is
	// easier to read here. Suggestion is empty, so ",omitempty" leaves it out.
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(string(b))

	// Output:
	// {
	//   "file": "internal/server/handler.go",
	//   "line": 42,
	//   "severity": "high",
	//   "category": "error-handling",
	//   "title": "Error from Close is ignored",
	//   "explanation": "If Close fails, the written data may be lost and nobody is told.",
	//   "confidence": 0.8
	// }
}

// ExampleSeverity_Valid shows why Valid is needed. The name means "the Valid
// method of the Severity type".
func ExampleSeverity_Valid() {
	// JSON decoding only matches keys to fields. It does not check values:
	// "critical" goes into Severity without any error.
	var f review.Finding
	err := json.Unmarshal([]byte(`{"severity": "critical"}`), &f)

	fmt.Println("error:", err)
	fmt.Println("valid:", f.Severity.Valid())

	// Output:
	// error: <nil>
	// valid: false
}
