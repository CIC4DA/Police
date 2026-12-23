package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/CIC4DA/police/internal/gitlab"
	"github.com/CIC4DA/police/internal/review"
)

// mrTarget is the merge request --mr names, and the GitLab it is on.
type mrTarget struct {
	ref      review.MRRef
	platform review.Platform
}

// newMRTarget reads the --mr reference and the GitLab settings. Every mistake
// in them is a usage error, so a misconfigured CI job exits with 2.
func newMRTarget(ref string) (*mrTarget, error) {
	r, err := gitlab.ParseRef(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: --mr: %w", errUsage, err)
	}
	// GitLab CI always sets CI_SERVER_URL, so a CI job needs no URL of its own.
	baseURL := cmp.Or(os.Getenv("POLICE_GITLAB_URL"), os.Getenv("CI_SERVER_URL"))
	if baseURL == "" {
		return nil, fmt.Errorf("%w: no GitLab URL: set POLICE_GITLAB_URL, such as https://gitlab.com (a GitLab CI job uses CI_SERVER_URL)", errUsage)
	}
	// The token is read from the environment only, so it stays out of shell
	// history and out of the process list.
	token := os.Getenv("POLICE_GITLAB_TOKEN")
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: no GitLab token: set POLICE_GITLAB_TOKEN to a token with the api scope", errUsage)
	}
	gl, err := gitlab.New(gitlab.Config{BaseURL: baseURL, Token: token})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUsage, err)
	}
	return &mrTarget{ref: r, platform: gl}, nil
}

// run reviews the merge request with r and posts the findings on it. model is
// the model's name, shown in the summary note.
func (t *mrTarget) run(ctx context.Context, r *review.Reviewer, model string) (review.Result, error) {
	m := review.MRReview{Reviewer: r, Platform: t.platform, ModelName: model}
	return m.Run(ctx, t.ref)
}
