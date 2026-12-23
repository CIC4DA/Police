package review

import (
	"context"
	"errors"
	"strconv"

	"github.com/CIC4DA/police/internal/diff"
)

// MRRef names one merge request on a platform.
type MRRef struct {
	Project string // full path, such as "group/sub/project"
	IID     int    // the 42 in group/project!42
}

// String returns the reference in GitLab's notation, such as
// "group/sub/project!42".
func (r MRRef) String() string {
	return r.Project + "!" + strconv.Itoa(r.IID)
}

// MergeRequest is what the review flow needs to know about a merge request.
type MergeRequest struct {
	Title, WebURL, TargetBranch string
	Draft                       bool
}

// DiffRefs are the commits an MR diff's line numbers refer to.
type DiffRefs struct{ BaseSHA, StartSHA, HeadSHA string }

// MRDiff is a merge request's changes, as the platform shows them.
type MRDiff struct {
	Refs    DiffRefs
	Files   []diff.FileDiff
	Skipped []Skip // files the platform could not supply a diff for, such as one too large to show
}

// Comment is one finding, ready to post as an inline comment.
type Comment struct {
	Path, OldPath string // OldPath: the path before the change; "" for a new file
	Line, OldLine int    // new-file line; OldLine is 0 for an added line
	Body          string // Markdown; the platform sanitises it before posting
	Fingerprint   string
}

// ErrNotFound is returned by a Platform, wrapped or not, for a missing file.
var ErrNotFound = errors.New("not found")

// Platform is a code host that holds merge requests, such as GitLab.
type Platform interface {
	// MergeRequest returns the merge request ref names.
	MergeRequest(ctx context.Context, ref MRRef) (MergeRequest, error)
	// File returns path as it is on branch, or an error wrapping ErrNotFound.
	File(ctx context.Context, ref MRRef, branch, path string) ([]byte, error)
	// Diff returns the merge request's changes and the commits they refer to.
	Diff(ctx context.Context, ref MRRef) (MRDiff, error)
	// PostComments posts cs as inline comments, skipping any already on the MR;
	// it counts fingerprints as a multiset, so two comments sharing one are both
	// posted the first time. It returns how many it posted.
	PostComments(ctx context.Context, ref MRRef, refs DiffRefs, cs []Comment) (posted int, err error)
	// PostSummary creates the MR's one summary note, or updates it if it exists.
	PostSummary(ctx context.Context, ref MRRef, body string) error
}
