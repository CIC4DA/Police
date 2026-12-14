package review

import (
	"errors"
	"fmt"

	"github.com/CIC4DA/police/internal/diff"
	"github.com/CIC4DA/police/internal/llm"
)

// DefaultContextTokens is Ollama's default context window. Longer prompts are cut silently.
const DefaultContextTokens = 4096

// replyTokens is the part of the context window kept free for the model's answer.
const replyTokens = 1024

// errLineTooLong is returned for a line that can't fit in a prompt even on its own.
var errLineTooLong = errors.New("line too long to review")

// estimateTokens over-estimates how many tokens s takes. Rendered code diffs
// measured 2.55 to 3.5 bytes per token with qwen2.5-coder; this counts 2.5.
func estimateTokens(s string) int {
	return (len(s)*2 + 4) / 5
}

// lineTokens over-estimates a diff line's tokens in the prompt: its text plus up
// to 11 bytes for the number, mark, spaces and newline.
func lineTokens(l diff.Line) int {
	return estimateTokens(l.Content) + 5
}

// headerTokens over-estimates h's header line, for h or any piece cut from it.
func headerTokens(h diff.Hunk) int {
	return estimateTokens(fmt.Sprintf("@@ -%d,%d +%d,%d @@ %s\n",
		h.OldStart+h.OldLines, h.OldLines, h.NewStart+h.NewLines, h.NewLines, h.Section))
}

// hunkTokens over-estimates h's tokens in the prompt, whatever width its numbers get.
func hunkTokens(h diff.Hunk) int {
	n := headerTokens(h)
	for _, l := range h.Lines {
		n += lineTokens(l)
	}
	return n
}

// A chunkPrompt is one chunk of a file and the prompt that asks for its review.
type chunkPrompt struct {
	chunk    diff.FileDiff // the hunks the prompt shows; findings may cite only their lines
	messages []llm.Message
}

// buildPrompts returns one prompt per chunk of f, each small enough for a model
// with contextTokens of context to read it and still have room to answer.
func buildPrompts(f diff.FileDiff, contextTokens int) ([]chunkPrompt, error) {
	// The prompt without any hunks: the room it takes is the same for every chunk.
	empty := f
	empty.Hunks = nil
	base, err := buildPrompt(empty)
	if err != nil {
		return nil, err
	}
	budget := contextTokens - replyTokens - estimateTokens(base[0].Content) - estimateTokens(base[1].Content)
	if budget < 100 {
		return nil, fmt.Errorf("review: a context of %d tokens leaves no room for the diff", contextTokens)
	}

	chunks, err := chunkFile(f, budget)
	if err != nil {
		return nil, err
	}
	prompts := make([]chunkPrompt, 0, len(chunks))
	for _, c := range chunks {
		msgs, err := buildPrompt(c)
		if err != nil {
			return nil, err
		}
		prompts = append(prompts, chunkPrompt{chunk: c, messages: msgs})
	}
	return prompts, nil
}

// chunkFile splits f into copies of it whose hunks take at most budget tokens
// each, cutting a hunk into pieces where it is too big on its own.
func chunkFile(f diff.FileDiff, budget int) ([]diff.FileDiff, error) {
	var chunks []diff.FileDiff
	cur := f
	cur.Hunks = nil
	used := 0
	for _, h := range f.Hunks {
		pieces, err := splitHunk(h, budget)
		if err != nil {
			return nil, fmt.Errorf("review: %s: %w", f.Path(), err)
		}
		for _, p := range pieces {
			n := hunkTokens(p)
			if used > 0 && used+n > budget {
				chunks = append(chunks, cur)
				cur.Hunks = nil // not cur.Hunks[:0]: that would write over the chunk just appended
				used = 0
			}
			cur.Hunks = append(cur.Hunks, p)
			used += n
		}
	}
	return append(chunks, cur), nil
}

// splitHunk cuts h into pieces of at most budget tokens, each with a header
// that matches its lines.
func splitHunk(h diff.Hunk, budget int) ([]diff.Hunk, error) {
	if hunkTokens(h) <= budget {
		return []diff.Hunk{h}, nil
	}

	// The line before each side's first line; git numbers an empty side that way.
	oldBefore, newBefore := h.OldStart-1, h.NewStart-1
	if h.OldLines == 0 {
		oldBefore = h.OldStart
	}
	if h.NewLines == 0 {
		newBefore = h.NewStart
	}

	header := headerTokens(h)
	var pieces []diff.Hunk
	var lines []diff.Line
	used := header
	for _, l := range h.Lines {
		n := lineTokens(l)
		if header+n > budget {
			return nil, fmt.Errorf("%w: line %d (about %d tokens)", errLineTooLong, max(l.NewNum, l.OldNum), n)
		}
		if used+n > budget {
			p := pieceOf(lines, h.Section, oldBefore, newBefore)
			pieces = append(pieces, p)
			oldBefore += p.OldLines
			newBefore += p.NewLines
			lines = nil
			used = header
		}
		lines = append(lines, l)
		used += n
	}
	return append(pieces, pieceOf(lines, h.Section, oldBefore, newBefore)), nil
}

// pieceOf makes a hunk of lines cut from a bigger one. oldBefore and newBefore
// are the numbers of the lines just before them on each side.
func pieceOf(lines []diff.Line, section string, oldBefore, newBefore int) diff.Hunk {
	p := diff.Hunk{Section: section, Lines: lines, OldStart: oldBefore, NewStart: newBefore}
	for _, l := range lines {
		if l.Kind != diff.LineAdded {
			p.OldLines++
		}
		if l.Kind != diff.LineRemoved {
			p.NewLines++
		}
	}
	// A side with lines starts at its first line; an empty side keeps the line before.
	if p.OldLines > 0 {
		p.OldStart++
	}
	if p.NewLines > 0 {
		p.NewStart++
	}
	return p
}
