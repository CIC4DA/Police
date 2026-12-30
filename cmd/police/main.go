// Police reviews code changes with a language model and reports likely bugs.
//
// Usage:
//
//	police <command> [flags]
//
// The commands are:
//
//	review   review a unified diff, such as the output of git diff, or with
//	         --mr group/project!42 a GitLab merge request, posting the findings on it
//	serve    run a webhook server that reviews GitLab merge requests when they
//	         are opened, reopened, marked ready or pushed to, or on /police review
//	version  print the version
//	help     show this help
//
// For example, with a local Ollama:
//
//	export POLICE_MODEL_URL=http://localhost:11434/v1
//	export POLICE_MODEL=qwen2.5-coder:7b
//	git diff main | police review
//
// To review a merge request and post the findings on it, with a token that has
// the api scope in POLICE_GITLAB_TOKEN:
//
//	export POLICE_GITLAB_URL=https://gitlab.com
//	police review --mr 'group/project!42'
//
// To review each merge request of a project as GitLab's webhook reports it,
// with the same settings plus the webhook's secret token:
//
//	export POLICE_WEBHOOK_SECRET=<the webhook's secret token>
//	police serve --listen :8080
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// version is set when building a release:
//
//	go build -ldflags "-X main.version=v0.1.0" ./cmd/police
//
// It is a var because -X can set only variables.
var version = "dev"

// errUsage marks a mistake in how police was run; main exits with exitUsage for it.
var errUsage = errors.New("invalid usage")

// stopSignals cancel the run instead of killing it: Ctrl-C, and the SIGTERM
// that GitLab CI sends when it stops a job and docker stop sends to serve.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

const usage = `Usage: police <command> [flags]

Commands:
	review		review a diff or a GitLab merge request with a model
	serve		run a webhook server that reviews GitLab merge requests
	version		print the version
	help		show this help

Run "police <command> -h" for help on one command.
`

// Exit codes, named so main has no magic numbers
const (
	exitError = 1 // something failed while running
	exitUsage = 2 // the command line was wrong
)

// Rule for the whole program: run never prints errors and never exits. It
// returns them. Main is the one place that prints an error and calls os.Exit.
func main() {
	// Ctrl-C or SIGTERM cancels ctx instead of killing the program, so a review
	// can stop its model call and still print what it found so far.
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
	err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop() // before os.Exit, which skips deferred calls
	if err == nil {
		return // exit code 0
	}

	fmt.Fprintf(os.Stderr, "police: %v\n", err)

	if errors.Is(err, errUsage) {
		os.Exit(exitUsage)
	}
	os.Exit(exitError)
}

// Nothing here calls fmt.Println, which always prints to the real terminal.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return fmt.Errorf("%w: no command given", errUsage)
	}

	cmd, rest := args[0], args[1:]

	switch cmd {
	case "review":
		return runReview(ctx, rest, stdin, stdout, stderr)

	case "serve":
		return runServe(ctx, rest, stderr)

	case "version":
		return runVersion(rest, stdout, stderr)

	case "help", "-h", "-help", "--help":
		// Help was asked for, so it goes to stdout and is not an error
		fmt.Fprint(stdout, usage)
		return nil

	default:
		// %q prints the value in double quotes, so "police: invalid usage:"
		// unknown command "foo"" also makes empty strings and spaces visible.
		return fmt.Errorf("%w: unknown command %q", errUsage, cmd)
	}
}

// implements "police version"
// It has no flags yet, but it uses a FlagSet anyway: every subcommand gets its own
func runVersion(args []string, stdout, stderr io.Writer) error {
	// ContinueOnError makes Parse return errors to us. The default,
	// ExitOnError, would call os.Exit inside the flag package and kill tests.
	fs := flag.NewFlagSet("version", flag.ContinueOnError)

	// Send the flag package's own messages (help, "flag provided but not
	// defined") to our stderr, not straight to the terminal, so tests see them.
	fs.SetOutput(stderr)

	// Usage is called by the flag package for -h and for flag errors
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: police version")
		fmt.Fprintln(fs.Output(), "")
		fmt.Fprintln(fs.Output(), "Prints the version of police.")
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}

		return errUsage
	}

	if fs.NArg() > 0 {
		return fmt.Errorf("%w: version takes no arguments, got %q", errUsage, fs.Args())
	}

	fmt.Fprintf(stdout, "police %s\n", version)
	return nil
}
