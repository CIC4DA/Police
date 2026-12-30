package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/CIC4DA/police/internal/config"
	"github.com/CIC4DA/police/internal/diff"
)

// ErrSuperseded is the cause a caller cancels a review's ctx with, through
// context.WithCancelCause, when a newer push makes the review stale. Run then
// posts nothing more.
var ErrSuperseded = errors.New("review: superseded by a newer push")

// postTimeout bounds each post made after the review's ctx is done, so findings
// from a review cut short by a timeout or SIGTERM still reach the merge request.
const postTimeout = 30 * time.Second

// postContext returns ctx while it is live or superseded, so a late post fails
// rather than posting for an old head, and otherwise a fresh context that lasts
// postTimeout. The caller must call the CancelFunc.
func postContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil || errors.Is(context.Cause(ctx), ErrSuperseded) {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), postTimeout)
}

// superseded reports whether ctx was cancelled with ErrSuperseded, logging it
// when so. Pass the review's own ctx: postContext's WithoutCancel drops the cause.
func superseded(ctx context.Context, log *slog.Logger) bool {
	if !errors.Is(context.Cause(ctx), ErrSuperseded) {
		return false
	}
	log.Info("not posting: a newer push superseded the review")
	return true
}

// MRReview reviews a merge request and posts the findings on it: inline
// comments for the most serious, and one summary note. Reviewer and Platform
// must be set.
type MRReview struct {
	Reviewer  *Reviewer // its Log, if set, gets the flow's progress too
	Platform  Platform
	ModelName string // shown in the summary
	Drafts    bool   // review even a draft when skip_drafts is set, as for an explicit request
}

// Run reviews the merge request ref with the settings in the .police.yml on
// its target branch, and posts what it found. It posts nothing when the
// settings turn reviews off or skip the draft, or when they can't be read.
//
// An error from the model, or a cancelled ctx, stops the review but not the
// posting: the findings so far are posted with a summary that says the review
// stopped early, and the error is returned with them. With no comments to
// post, only the summary is posted.
//
// A ctx cancelled with the cause ErrSuperseded is the exception. Run checks
// for it after fetching the diff, after the review and before the summary;
// once it sees it, Run makes no more Platform calls, so it posts nothing more,
// and returns an empty Result with the cause, which matches ErrSuperseded.
//
// The Result holds the findings chosen for comments, most serious first, and
// every file that wasn't reviewed.
func (m *MRReview) Run(ctx context.Context, ref MRRef) (Result, error) {
	log := m.Reviewer.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	// Non-nil slices, so the JSON output says [] rather than null.
	none := Result{Findings: []Finding{}, Skipped: []Skip{}}

	mr, err := m.Platform.MergeRequest(ctx, ref)
	if err != nil {
		return none, fmt.Errorf("review: fetching the merge request: %w", err)
	}
	log.Info("merge request", "mr", ref.String(), "target_branch", mr.TargetBranch, "draft", mr.Draft)

	cfg, err := m.settings(ctx, log, ref, mr.TargetBranch)
	if err != nil {
		return none, err
	}
	if !cfg.Enabled {
		log.Info("not reviewing: reviews are turned off in " + config.FileName)
		return none, nil
	}
	if mr.Draft && cfg.SkipDrafts && !m.Drafts {
		log.Info("not reviewing: the merge request is a draft")
		return none, nil
	}

	d, err := m.Platform.Diff(ctx, ref)
	// Ahead of err: a fetch cut short by a newer push is not a failure to report.
	if superseded(ctx, log) {
		return none, context.Cause(ctx)
	}
	if err != nil {
		return none, fmt.Errorf("review: fetching the diff: %w", err)
	}

	skipped := slices.Clone(d.Skipped)
	var files []diff.FileDiff
	for _, f := range d.Files {
		if cfg.Ignored(f.Path()) {
			log.Info("skipping", "file", f.Path(), "reason", "ignored by "+config.FileName)
			skipped = append(skipped, Skip{Path: f.Path(), Reason: "ignored by " + config.FileName})
			continue
		}
		files = append(files, f)
	}
	res, reviewErr := m.Reviewer.Review(ctx, files)
	if superseded(ctx, log) {
		return none, context.Cause(ctx)
	}
	skipped = append(skipped, res.Skipped...)

	kept, below, overCap := filterFindings(res.Findings, cfg)
	comments := make([]Comment, 0, len(kept))
	for _, f := range kept {
		comments = append(comments, Comment{
			Path:        f.File,
			OldPath:     f.oldPath,
			Line:        f.Line,
			OldLine:     f.oldLine,
			Body:        commentBody(f),
			Fingerprint: f.fingerprint(),
		})
	}

	var posted int
	var postErr error
	if len(comments) > 0 {
		postCtx, cancel := postContext(ctx)
		posted, postErr = m.Platform.PostComments(postCtx, ref, d.Refs, comments)
		cancel()
		if postErr != nil {
			postErr = fmt.Errorf("review: posting comments: %w", postErr)
		}
	}
	already := 0
	if postErr == nil {
		already = max(len(comments)-posted, 0)
	}
	body := summaryBody(mrSummary{
		HeadSHA:        d.Refs.HeadSHA,
		Model:          m.ModelName,
		Changed:        len(d.Files) + len(d.Skipped),
		Skipped:        skipped,
		Posted:         posted,
		AlreadyPosted:  already,
		BelowThreshold: below,
		OverCap:        overCap,
		MinSeverity:    cfg.MinSeverity,
		MinConfidence:  cfg.MinConfidence,
		MaxComments:    cfg.MaxComments,
		StoppedEarly:   reviewErr != nil,
		PostFailed:     postErr != nil,
	})
	if superseded(ctx, log) {
		return none, context.Cause(ctx)
	}
	// Decided afresh, so a ctx that ended while the comments were posted, or their
	// own timeout running out, doesn't leave the merge request a stale summary.
	summaryCtx, cancel := postContext(ctx)
	summaryErr := m.Platform.PostSummary(summaryCtx, ref, body)
	cancel()
	if summaryErr != nil {
		summaryErr = fmt.Errorf("review: posting the summary: %w", summaryErr)
	}

	log.Info("merge request reviewed", "posted", posted, "already_posted", already,
		"below_threshold", below, "over_cap", overCap, "skipped", len(skipped))
	if skipped == nil {
		skipped = []Skip{}
	}
	return Result{Findings: kept, Skipped: skipped}, errors.Join(reviewErr, postErr, summaryErr)
}

// settings reads the .police.yml on branch. Only a missing file means the
// defaults: on any other error, falling back would ignore an "enabled: false".
func (m *MRReview) settings(ctx context.Context, log *slog.Logger, ref MRRef, branch string) (config.Repo, error) {
	data, err := m.Platform.File(ctx, ref, branch, config.FileName)
	if errors.Is(err, ErrNotFound) {
		log.Info("using the default settings", "reason", "no "+config.FileName, "branch", branch)
		return config.Default(), nil
	}
	if err != nil {
		return config.Repo{}, fmt.Errorf("review: reading %s on %s: %w", config.FileName, branch, err)
	}
	cfg, warnings, err := config.Parse(data)
	if err != nil {
		return config.Repo{}, fmt.Errorf("review: target branch %s: %w", branch, err)
	}
	for _, w := range warnings {
		log.Warn(w)
	}
	log.Info("using the settings in "+config.FileName, "branch", branch)
	return cfg, nil
}

// filterFindings returns the findings at or above cfg's thresholds, most
// serious first, then most confident, then by file and line, keeping at most
// cfg.MaxComments. below and overCap count the findings it left out.
func filterFindings(fs []Finding, cfg config.Repo) (kept []Finding, below, overCap int) {
	minRank := slices.Index(severities, Severity(cfg.MinSeverity))
	kept = make([]Finding, 0, len(fs))
	for _, f := range fs {
		rank := slices.Index(severities, f.Severity)
		if rank < 0 || rank > minRank || f.Confidence < cfg.MinConfidence {
			below++
			continue
		}
		kept = append(kept, f)
	}
	slices.SortStableFunc(kept, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(slices.Index(severities, a.Severity), slices.Index(severities, b.Severity)),
			cmp.Compare(b.Confidence, a.Confidence),
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
		)
	})
	if limit := max(cfg.MaxComments, 0); len(kept) > limit {
		overCap = len(kept) - limit
		kept = kept[:limit]
	}
	return kept, below, overCap
}
