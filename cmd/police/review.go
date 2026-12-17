package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/CIC4DA/police/internal/diff"
	"github.com/CIC4DA/police/internal/llm/openai"
	"github.com/CIC4DA/police/internal/review"
)

// reviewUsage is printed for "police review -h", above the flags.
const reviewUsage = `Usage: git diff main | police review [flags]
       police review --file changes.diff [flags]

Reviews a unified diff with a model and prints what it finds.

The model is any OpenAI-compatible API, set with the flags or with
POLICE_MODEL_URL and POLICE_MODEL. POLICE_MODEL_API_KEY is sent as a bearer
token if set; local servers don't need one. For a local Ollama:

	export POLICE_MODEL_URL=http://localhost:11434/v1
	export POLICE_MODEL=qwen2.5-coder:7b

Flags:
`

// runReview implements "police review": it reads a diff, reviews it with the
// model and writes the result to stdout. Progress goes to stderr through slog.
func runReview(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "read the diff from this file instead of stdin")
	modelURL := fs.String("model-url", "", "base URL of the model's API, such as http://localhost:11434/v1 (default $POLICE_MODEL_URL)")
	model := fs.String("model", "", "the model's name at that API, such as qwen2.5-coder:7b (default $POLICE_MODEL)")
	format := fs.String("format", "text", "output format: text or json")
	tests := fs.Bool("tests", false, "also review test files, which are skipped by default")
	verbose := fs.Bool("verbose", false, "also log each dropped finding and the tokens each reply used")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), reviewUsage)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errUsage // the flag package has already said what was wrong
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: review takes no arguments, got %q (use --file for a diff file)", errUsage, fs.Args())
	}

	var write func(io.Writer, review.Result) error
	switch *format {
	case "text":
		write = review.WriteText
	case "json":
		write = review.WriteJSON
	default:
		return fmt.Errorf("%w: --format must be text or json, got %q", errUsage, *format)
	}

	// A flag wins over the environment; cmp.Or returns the first non-empty one.
	// The API key is read from the environment only, so it stays out of shell
	// history and out of the process list.
	cfg := openai.Config{
		BaseURL: cmp.Or(*modelURL, os.Getenv("POLICE_MODEL_URL")),
		Model:   cmp.Or(*model, os.Getenv("POLICE_MODEL")),
		APIKey:  os.Getenv("POLICE_MODEL_API_KEY"),
	}
	if cfg.BaseURL == "" || cfg.Model == "" {
		return fmt.Errorf("%w: no model: set --model-url and --model, or POLICE_MODEL_URL and POLICE_MODEL", errUsage)
	}
	client, err := openai.New(cfg)
	if err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}

	in := stdin
	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	} else if isCharDevice(stdin) {
		// Nothing was piped in: without this, the review would sit waiting
		// for someone to type a diff.
		return fmt.Errorf("%w: no diff: pipe one in (git diff main | police review) or use --file", errUsage)
	}
	files, err := diff.Parse(in)
	if err != nil {
		return fmt.Errorf("reading the diff: %w", err)
	}

	log := newLogger(stderr, *verbose)
	if len(files) == 0 {
		log.Warn("the diff is empty: nothing to review")
	}

	r := review.Reviewer{Model: client, Tests: *tests, Log: log}
	res, err := r.Review(ctx, files)
	// Write what was found even if the review stopped early: a model error or
	// Ctrl-C partway through shouldn't throw away the findings so far.
	return errors.Join(err, write(stdout, res))
}

// newLogger returns a logger that writes "level=INFO msg=..." lines to w, at
// debug level when verbose. The time is left out: this is a command's
// progress, not a server's log.
func newLogger(w io.Writer, verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && len(groups) == 0 {
				return slog.Attr{} // an empty Attr is left out
			}
			return a
		},
	}))
}

// isCharDevice reports whether r is a character device, such as a terminal:
// what stdin is when nothing was piped in.
func isCharDevice(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
