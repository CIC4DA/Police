package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// errBadReply is returned when a model's reply holds no {"findings": [...]}
// object that can be read. The caller may ask the model again.
var errBadReply = errors.New("review: no findings object in the model's reply")

// maxStarts caps how many "{" parseReply tries as the start of the JSON, so a
// long reply full of braces can't make it slow. Real replies need one or two.
const maxStarts = 50

// rawFinding is one finding as the model wrote it, before any checks.
// encoding/json matches keys without regard to case, so "Line" works too.
type rawFinding struct {
	Line        looseNumber `json:"line"`
	Code        string      `json:"code"`
	Severity    string      `json:"severity"`
	Category    string      `json:"category"`
	Title       string      `json:"title"`
	Explanation string      `json:"explanation"`
	Suggestion  string      `json:"suggestion"`
	Confidence  looseNumber `json:"confidence"`
}

// looseNumber is a JSON number that a model may also write as a string, as in
// "12" or "0.8". set is false when the field was missing or null.
type looseNumber struct {
	value float64
	set   bool
}

// UnmarshalJSON reads a number, a string holding a number, or null.
func (n *looseNumber) UnmarshalJSON(b []byte) error {
	s := string(b)
	if s == "null" {
		return nil
	}
	if unquoted, err := strconv.Unquote(s); err == nil {
		s = strings.TrimSpace(unquoted)
	}
	v, err := strconv.ParseFloat(s, 64)
	// ParseFloat also accepts "NaN" and "Inf", which are no use here.
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%s is not a number", b)
	}
	n.value, n.set = v, true
	return nil
}

// parseReply reads the findings in a model's reply to the review prompt for
// the file at path. The reply may wrap the JSON in a ``` fence or in prose.
//
// A finding that fails its checks is left out, and skipped says why, one line
// per finding. err is non-nil, and wraps errBadReply, only when the reply has
// no findings object at all.
func parseReply(reply, path string) (findings []Finding, skipped []string, err error) {
	raws, err := findingsJSON(reply)
	if err != nil {
		return nil, nil, err
	}
	findings = make([]Finding, 0, len(raws))
	for i, raw := range raws {
		f, err := toFinding(raw, path)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("finding %d: %v", i+1, err))
			continue
		}
		findings = append(findings, f)
	}
	return findings, skipped, nil
}

// findingsJSON returns the elements of the "findings" list in the first
// {"findings": ...} object in reply.
func findingsJSON(reply string) ([]json.RawMessage, error) {
	rest := reply
	for tries := 0; tries < maxStarts; tries++ {
		i := strings.IndexByte(rest, '{')
		if i < 0 {
			break
		}
		rest = rest[i:]

		// A Decoder reads one JSON value and stops, so prose or a closing
		// fence after the object doesn't matter. (Unmarshal would refuse it.)
		// Findings stays empty when the object has no "findings" key; a
		// "findings": null arrives as the text null.
		var obj struct {
			Findings json.RawMessage `json:"findings"`
		}
		err := json.NewDecoder(strings.NewReader(rest)).Decode(&obj)
		if err != nil || len(obj.Findings) == 0 {
			rest = rest[1:] // not our object: try the next "{"
			continue
		}

		// null leaves raws nil: no findings.
		var raws []json.RawMessage
		if err := json.Unmarshal(obj.Findings, &raws); err != nil {
			return nil, fmt.Errorf("%w: \"findings\" is not a list: %s", errBadReply, obj.Findings)
		}
		return raws, nil
	}
	return nil, errBadReply
}

// toFinding checks one finding from the reply and returns it as a Finding for
// the file at path.
func toFinding(raw json.RawMessage, path string) (Finding, error) {
	var r rawFinding
	if err := json.Unmarshal(raw, &r); err != nil {
		return Finding{}, err
	}

	line := r.Line.value
	if !r.Line.set {
		return Finding{}, errors.New("no line")
	}
	if line < 1 || line > math.MaxInt32 || line != math.Trunc(line) {
		return Finding{}, fmt.Errorf("line %v is not a line number", line)
	}

	severity := Severity(strings.ToLower(strings.TrimSpace(r.Severity)))
	if !severity.Valid() {
		return Finding{}, fmt.Errorf("severity %q is not high, medium or low", r.Severity)
	}

	title := strings.TrimSpace(r.Title)
	if title == "" {
		return Finding{}, errors.New("no title")
	}

	return Finding{
		File:        path,
		Line:        int(line),
		Severity:    severity,
		Category:    strings.ToLower(strings.TrimSpace(r.Category)),
		Title:       title,
		Explanation: strings.TrimSpace(r.Explanation),
		Suggestion:  strings.TrimSpace(r.Suggestion),
		// A missing confidence stays 0: the model didn't say it was sure.
		Confidence: min(max(r.Confidence.value, 0), 1),
		code:       strings.TrimSpace(r.Code),
	}, nil
}
