// Command releaseage tells scripts/update-deps.sh which dependency versions
// have been public for three days. The work lives in internal/releaseage; this
// parses arguments, prints the moves the rule allows one per line, and turns a
// failure into an exit code.
//
// Usage:
//
//	releaseage plan -cutoff <time> -go <go line> < go-list-records
//	releaseage npm -cutoff <time> <package.json>
//	releaseage check -cutoff <time> <graph before> <graph after>
//
// update-deps.sh works out the cutoff and passes the same one to each command.
// plan reads the records of `go list -m -u -versions -json` on stdin. check
// reads two outputs of `go list -m -json all` and fails when the second holds a
// version the rule does not allow.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/chadit/CairnOS/internal/releaseage"
	"github.com/chadit/CairnOS/internal/rootfile"
)

// The commands this tool answers.
const (
	planCommand  = "plan"
	npmCommand   = "npm"
	checkCommand = "check"
)

// goFlag carries the go line to plan, which reports a newer Go release against
// it.
const goFlag = "go"

// tooYoungExitCode is how check tells update-deps.sh that the graph holds a
// version the rule refuses, apart from a check that could not finish.
const tooYoungExitCode = 3

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	if err := run(context.Background(), os.Args[1:], logger); err != nil {
		logger.Error("releaseage", "error", err)

		if errors.Is(err, releaseage.ErrTooYoung) {
			os.Exit(tooYoungExitCode)
		}

		os.Exit(1)
	}
}

// run parses one command line and carries it out.
func run(ctx context.Context, args []string, logger *slog.Logger) error {
	if len(args) == 0 {
		return errUsage
	}

	cfg := releaseage.Config{
		IndexWait:      releaseage.DefaultIndexWait,
		IndexRetryWait: releaseage.DefaultIndexRetryWait,
		Logger:         logger,
		Proxy:          releaseage.DefaultProxy,
		Index:          releaseage.DefaultIndex,
		Registry:       releaseage.DefaultRegistry,
	}

	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.TextVar(&cfg.Cutoff, "cutoff", time.Time{}, "the latest release time to allow, in RFC 3339")
	flags.String(goFlag, "", "the go line go.mod carries, for plan")

	if err := flags.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}

	if cfg.Cutoff.IsZero() {
		return fmt.Errorf("%w: -cutoff is required", errUsage)
	}

	return dispatch(ctx, &cfg, flags)
}

// dispatch runs the command a parsed flag set was named for.
func dispatch(ctx context.Context, cfg *releaseage.Config, flags *flag.FlagSet) error {
	switch command := flags.Name(); {
	case command == planCommand && flags.NArg() == 0:
		return report(releaseage.Plan(ctx, cfg, os.Stdin, flags.Lookup(goFlag).Value.String()))
	case command == npmCommand && flags.NArg() == 1:
		return withFile(flags.Arg(0), func(manifest io.Reader) error {
			return report(releaseage.NPM(ctx, cfg, manifest))
		})
	case command == checkCommand && flags.NArg() == 2:
		return withFile(flags.Arg(0), func(before io.Reader) error {
			return withFile(flags.Arg(1), func(after io.Reader) error {
				return releaseage.Check(ctx, cfg, before, after)
			})
		})
	default:
		return errUsage
	}
}

// report prints one line per allowed move, the output update-deps.sh reads.
func report(updates []releaseage.Update, err error) error {
	if err != nil {
		return err
	}

	for _, update := range updates {
		if _, err := fmt.Println(update); err != nil {
			return fmt.Errorf("print an update: %w", err)
		}
	}

	return nil
}

// withFile opens a file the caller named for read and hands it to use. The
// open is confined to the file's own directory, so a link that leads out of it
// or a name that is not a regular file is refused rather than read.
func withFile(path string, use func(io.Reader) error) error {
	file, err := rootfile.OpenIn(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return fmt.Errorf("open an input file: %w", err)
	}

	defer func() { _ = file.Close() }()

	return use(file)
}
