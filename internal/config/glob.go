package config

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// match reports whether name matches pattern, both slash-separated paths. A
// "**" segment matches zero or more whole segments; any other segment follows
// path.Match within that one segment.
func match(pattern, name string) bool {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

// matchSegments is match on paths already split into segments. Only the latest
// "**" is ever retried, which keeps the cost to len(pattern) × len(name) steps.
func matchSegments(pattern, name []string) bool {
	p, n := 0, 0
	star, mark := -1, 0 // the latest "**" in pattern, and the name segments it has taken so far
	for n < len(name) {
		switch {
		case p < len(pattern) && pattern[p] == "**":
			star, mark = p, n
			p++
		case p < len(pattern) && segmentMatch(pattern[p], name[n]):
			p++
			n++
		case star >= 0:
			mark++ // let the latest "**" take one more segment, and retry what follows it
			p, n = star+1, mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == "**" {
		p++
	}
	return p == len(pattern)
}

// segmentMatch matches one segment that isn't "**".
func segmentMatch(pattern, name string) bool {
	// "**" inside a segment, as in a**b, is left to path.Match, where it acts like "*".
	// A malformed segment matches nothing; Parse has already rejected those.
	ok, _ := path.Match(pattern, name)
	return ok
}

// validGlob returns an error if pattern could never match a path, or is
// malformed under path.Match.
func validGlob(pattern string) error {
	if pattern == "" {
		return errors.New("empty pattern")
	}
	for _, seg := range strings.Split(pattern, "/") {
		if seg == "" {
			return errors.New("empty path segment: a leading, trailing or double slash")
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("segment %q can never match a path in a diff", seg)
		}
		// Match checks the whole pattern even when it fails to match the name.
		if _, err := path.Match(seg, ""); err != nil {
			return err
		}
	}
	return nil
}
