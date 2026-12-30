package main

import (
	"context"
	"fmt"
	"net/http"

	"github.com/CIC4DA/police/internal/gitlab"
	"github.com/CIC4DA/police/internal/review"
)

// mrTarget is the merge request --mr names, and the GitLab it is on.
type mrTarget struct {
	ref      review.MRRef
	platform review.Platform
}

// newMRTarget reads the --mr reference and the GitLab settings, and talks to
// GitLab through hc (nil for the default client). Every mistake in them is a
// usage error, so a misconfigured CI job exits with 2.
func newMRTarget(ref string, hc *http.Client) (*mrTarget, error) {
	r, err := gitlab.ParseRef(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: --mr: %w", errUsage, err)
	}
	gl, err := newGitLab(hc)
	if err != nil {
		return nil, err
	}
	return &mrTarget{ref: r, platform: gl}, nil
}

// run reviews the merge request with r and posts the findings on it. model is
// the model's name, shown in the summary note.
func (t *mrTarget) run(ctx context.Context, r *review.Reviewer, model string) (review.Result, error) {
	m := review.MRReview{Reviewer: r, Platform: t.platform, ModelName: model}
	return m.Run(ctx, t.ref)
}
