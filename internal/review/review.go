package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/CIC4DA/police/internal/diff"
	"github.com/CIC4DA/police/internal/llm"
)

// Model is anything that answers a chat request: the openai client, or a fake
// in tests.
type Model interface {
	Complete(ctx context.Context, req llm.Request) (llm.Response, error)
}

// retryTemperature is used when asking again after a reply with no findings
// object. At 0, the same prompt tends to bring back the same reply.
const retryTemperature = 0.3

// maxReplyTokens caps a reply. Real replies take up to about 600 tokens; a model
// that starts repeating itself would otherwise run until the request times out.
const maxReplyTokens = 1000

// A Reviewer reviews diffs with a model, one prompt per chunk of each file.
type Reviewer struct {
	Model Model

	// ContextTokens is the model's context window, in tokens. 0 means
	// DefaultContextTokens.
	ContextTokens int

	// Tests reviews test files too. They are skipped by default: a small model
	// finds little in them but noise about hard-coded data and repeated cases.
	Tests bool

	// Log gets progress, warnings and the reason for each dropped finding.
	// Nil means no logging.
	Log *slog.Logger
}

// Result is what a review found.
type Result struct {
	Findings []Finding `json:"findings"` // by file, then in the order the model gave them
	Skipped  []Skip    `json:"skipped"`  // files, or parts of files, that weren't reviewed
}

// A Skip is a file, or part of one, that wasn't reviewed, and why.
type Skip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Review reviews each of files. A file or chunk that can't be reviewed goes in
// Result.Skipped and the review goes on. An error from the model, or a
// cancelled ctx, stops the review: Review returns it with what was found so
// far, since a long review shouldn't lose its findings to one failed call.
func (r *Reviewer) Review(ctx context.Context, files []diff.FileDiff) (Result, error) {
	log := r.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	window := r.ContextTokens
	if window == 0 {
		window = DefaultContextTokens
	}

	var res Result
	for i, f := range files {
		reason := skipReason(f)
		if reason == "" && !r.Tests && isTestFile(f.Path()) {
			reason = "test file"
		}
		if reason != "" {
			log.Info("skipping", "file", f.Path(), "reason", reason)
			res.Skipped = append(res.Skipped, Skip{Path: f.Path(), Reason: reason})
			continue
		}
		prompts, err := buildPrompts(f, window)
		if errors.Is(err, errLineTooLong) {
			// Unwrap drops chunkFile's "review: <path>: " prefix; Skip has the path.
			res.Skipped = append(res.Skipped, Skip{Path: f.Path(), Reason: errors.Unwrap(err).Error()})
			continue
		}
		if err != nil {
			return res, err
		}

		for j, p := range prompts {
			log.Info("reviewing", "file", f.Path(), "files", fmt.Sprintf("%d/%d", i+1, len(files)),
				"part", fmt.Sprintf("%d/%d", j+1, len(prompts)))
			findings, err := r.reviewChunk(ctx, log, p)
			if errors.Is(err, errBadReply) {
				res.Skipped = append(res.Skipped, Skip{Path: f.Path(),
					Reason: fmt.Sprintf("part %d of %d: no findings object in the model's reply, even when asked again", j+1, len(prompts))})
				continue
			}
			if err != nil {
				return res, fmt.Errorf("review: %s: %w", f.Path(), err)
			}
			res.Findings = append(res.Findings, findings...)
		}
	}
	return res, nil
}

// reviewChunk asks the model to review one chunk, and asks once more if the
// reply has no findings object. It returns the findings that pass readReply.
func (r *Reviewer) reviewChunk(ctx context.Context, log *slog.Logger, p chunkPrompt) ([]Finding, error) {
	path := p.chunk.Path()
	req := llm.Request{Messages: p.messages, Temperature: new(0.0), JSON: true, MaxTokens: maxReplyTokens}

	for attempt := 1; ; attempt++ {
		resp, err := r.Model.Complete(ctx, req)
		if err != nil {
			return nil, err
		}
		if resp.FinishReason == "length" {
			log.Warn("reply cut short: the model ran out of tokens", "file", path)
		}

		findings, notes, err := readReply(resp.Text, p.chunk)
		if err != nil {
			if attempt == 2 {
				return nil, err
			}
			log.Warn("no findings object in the reply; asking again", "file", path)
			log.Debug("unreadable reply", "file", path, "reply", resp.Text)
			req.Temperature = new(retryTemperature)
			continue
		}

		for _, n := range notes {
			log.Debug("finding dropped or moved", "file", path, "note", n)
		}
		log.Debug("reply read", "file", path, "findings", len(findings),
			"prompt_tokens", resp.PromptTokens, "reply_tokens", resp.CompletionTokens)
		return findings, nil
	}
}
