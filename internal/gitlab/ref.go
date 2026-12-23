package gitlab

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/CIC4DA/police/internal/review"
)

// ParseRef reads a merge request reference as GitLab writes one: the
// project's full path, "!" and the merge request's number (its IID), such as
// "group/sub/project!42".
func ParseRef(s string) (review.MRRef, error) {
	project, num, ok := strings.Cut(s, "!")
	if !ok {
		return review.MRRef{}, badRef(s, `it has no "!"`)
	}
	if strings.Contains(num, "!") {
		return review.MRRef{}, badRef(s, `it has more than one "!"`)
	}
	if why := checkProject(project); why != "" {
		return review.MRRef{}, badRef(s, why)
	}
	// Atoi alone would also take "+7".
	iid, err := strconv.Atoi(num)
	if err != nil || iid <= 0 || strings.Trim(num, "0123456789") != "" {
		return review.MRRef{}, badRef(s, "the merge request number after the \"!\" must be a positive whole number")
	}
	return review.MRRef{Project: project, IID: iid}, nil
}

// checkProject says what is wrong with a project path, or returns "".
func checkProject(project string) string {
	switch {
	case project == "":
		return "the project path is empty"
	case !strings.Contains(project, "/"):
		return "the project path needs its group, as in group/project"
	case strings.ContainsFunc(project, unicode.IsSpace):
		return "the project path holds a space"
	}
	for seg := range strings.SplitSeq(project, "/") {
		if seg == "" {
			return "the project path has an empty part"
		}
	}
	return ""
}

func badRef(s, why string) error {
	return fmt.Errorf("gitlab: merge request %q: %s; want one such as group/project!42", s, why)
}
