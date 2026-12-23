package gitlab

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CIC4DA/police/internal/diff"
	"github.com/CIC4DA/police/internal/review"
)

const (
	// GitLab fills in a new merge request's diff_refs in the background, so
	// they can be null for a few seconds after it is created.
	refsAttempts = 6 // the first GET and 5 retries
	refsWait     = 2 * time.Second
)

// apiMR holds the parts of a merge request that Police uses.
type apiMR struct {
	Title          string   `json:"title"`
	WebURL         string   `json:"web_url"`
	TargetBranch   string   `json:"target_branch"`
	Draft          bool     `json:"draft"`
	WorkInProgress bool     `json:"work_in_progress"` // draft's name before GitLab 14
	DiffRefs       *apiRefs `json:"diff_refs"`        // nil until GitLab has computed the diff
}

type apiRefs struct {
	BaseSHA  string `json:"base_sha"`
	StartSHA string `json:"start_sha"`
	HeadSHA  string `json:"head_sha"`
}

// apiFile is one entry of a merge request's diffs.
type apiFile struct {
	OldPath       string `json:"old_path"`
	NewPath       string `json:"new_path"`
	Diff          string `json:"diff"` // the hunks only, from the first "@@"
	NewFile       bool   `json:"new_file"`
	DeletedFile   bool   `json:"deleted_file"`
	GeneratedFile bool   `json:"generated_file"`
	TooLarge      bool   `json:"too_large"`
	Collapsed     bool   `json:"collapsed"`
}

// MergeRequest returns the merge request ref names.
func (c *Client) MergeRequest(ctx context.Context, ref review.MRRef) (review.MergeRequest, error) {
	mr, err := c.getMR(ctx, ref)
	if err != nil {
		return review.MergeRequest{}, err
	}
	if mr.TargetBranch == "" {
		return review.MergeRequest{}, fmt.Errorf("gitlab: merge request %s has no target branch", ref)
	}
	return review.MergeRequest{
		Title:        mr.Title,
		WebURL:       mr.WebURL,
		TargetBranch: mr.TargetBranch,
		Draft:        mr.Draft || mr.WorkInProgress,
	}, nil
}

func (c *Client) getMR(ctx context.Context, ref review.MRRef) (apiMR, error) {
	p, err := mrPath(ref)
	if err != nil {
		return apiMR{}, err
	}
	data, _, err := c.do(ctx, request{method: http.MethodGet, path: p, limit: maxResponseSize})
	if err != nil {
		return apiMR{}, err
	}
	var mr apiMR
	if err := json.Unmarshal(data, &mr); err != nil {
		return apiMR{}, fmt.Errorf("gitlab: GET %s: decode response: %w (body: %q)", p, err, snippet(data))
	}
	return mr, nil
}

// File returns path as it is on branch of ref's project, or an error wrapping
// review.ErrNotFound if there is no such file.
func (c *Client) File(ctx context.Context, ref review.MRRef, branch, path string) ([]byte, error) {
	p, err := projectPath(ref)
	if err != nil {
		return nil, err
	}
	if branch == "" || path == "" {
		return nil, fmt.Errorf("gitlab: reading a file needs a branch and a path, got %q and %q", branch, path)
	}
	// The file path is one segment too, its slashes escaped as %2F.
	data, _, err := c.do(ctx, request{
		method: http.MethodGet,
		path:   p + "/repository/files/" + url.PathEscape(path) + "/raw",
		query:  url.Values{"ref": {branch}},
		limit:  maxFileSize,
	})
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("gitlab: %s on branch %s: %w: %w", path, branch, review.ErrNotFound, err)
	}
	return data, err
}

// Diff returns the merge request's changes and the commits their line numbers
// refer to. A file GitLab won't show, being too large or generated, is in
// Skipped rather than Files.
//
// The diff is read between two reads of the merge request's diff_refs, and
// read again if they differ, so the files and the commits come from the same
// push: comments placed with stale commits would be rejected.
func (c *Client) Diff(ctx context.Context, ref review.MRRef) (review.MRDiff, error) {
	p, err := mrPath(ref)
	if err != nil {
		return review.MRDiff{}, err
	}
	refs, err := c.diffRefs(ctx, ref)
	if err != nil {
		return review.MRDiff{}, err
	}
	for restarted := false; ; restarted = true {
		files, err := getAll[apiFile](ctx, c, p+"/diffs", maxPageSize)
		if err != nil {
			return review.MRDiff{}, err
		}
		now, err := c.diffRefs(ctx, ref)
		if err != nil {
			return review.MRDiff{}, err
		}
		if now == refs {
			return mrDiff(refs, files)
		}
		if restarted {
			return review.MRDiff{}, fmt.Errorf("gitlab: merge request %s changed twice while its diff was being read", ref)
		}
		refs = now // a push landed: read the diff again
	}
}

// diffRefs returns the merge request's diff_refs, waiting for GitLab to
// compute them if need be.
func (c *Client) diffRefs(ctx context.Context, ref review.MRRef) (review.DiffRefs, error) {
	for attempt := 1; ; attempt++ {
		mr, err := c.getMR(ctx, ref)
		if err != nil {
			return review.DiffRefs{}, err
		}
		if r := mr.DiffRefs; r != nil && r.BaseSHA != "" && r.StartSHA != "" && r.HeadSHA != "" {
			return review.DiffRefs{BaseSHA: r.BaseSHA, StartSHA: r.StartSHA, HeadSHA: r.HeadSHA}, nil
		}
		if attempt == refsAttempts {
			return review.DiffRefs{}, fmt.Errorf("gitlab: merge request %s: GitLab has not computed this merge request's diff yet", ref)
		}
		if err := sleep(ctx, refsWait); err != nil {
			return review.DiffRefs{}, fmt.Errorf("gitlab: %w while waiting for GitLab to compute the diff of %s", err, ref)
		}
	}
}

// mrDiff turns GitLab's file diffs into the review's.
func mrDiff(refs review.DiffRefs, files []apiFile) (review.MRDiff, error) {
	d := review.MRDiff{Refs: refs}
	for _, f := range files {
		path := cmp.Or(f.NewPath, f.OldPath)
		switch {
		case f.TooLarge || f.Collapsed:
			d.Skipped = append(d.Skipped, review.Skip{Path: path, Reason: "too large for GitLab to show"})
		case f.GeneratedFile:
			d.Skipped = append(d.Skipped, review.Skip{Path: path, Reason: "marked generated by GitLab"})
		default:
			fd, err := fileDiff(f)
			if err != nil {
				return review.MRDiff{}, err
			}
			d.Files = append(d.Files, fd)
		}
	}
	return d, nil
}

// fileDiff parses one file's hunks. GitLab sends them without git's file
// header, so a placeholder one goes in front, and the real paths, which would
// need quoting in a header, come from the API's fields.
func fileDiff(f apiFile) (diff.FileDiff, error) {
	text := f.Diff
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	name := cmp.Or(f.NewPath, f.OldPath)
	fds, err := diff.Parse(strings.NewReader("diff --git a/x b/x\n" + text))
	if err != nil {
		return diff.FileDiff{}, fmt.Errorf("gitlab: the diff of %s: %w", name, err)
	}
	if len(fds) != 1 {
		return diff.FileDiff{}, fmt.Errorf("gitlab: the diff of %s reads as %d files, not 1", name, len(fds))
	}
	fd := fds[0]
	fd.OldPath, fd.NewPath = f.OldPath, f.NewPath
	if f.NewFile {
		fd.OldPath = ""
	}
	if f.DeletedFile {
		fd.NewPath = ""
	}
	return fd, nil
}
