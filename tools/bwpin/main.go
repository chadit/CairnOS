// Command bwpin refreshes the pinned Bitwarden CLI release recorded in
// internal/cli/bwpin_gen.go. The work lives in internal/bwpin; this parses
// flags and turns a failure into an exit code.
//
// It takes only a release published before the cutoff, three days ago unless
// -cutoff names another time. -dry-run prints the move it would make, in the
// line format tools/releaseage prints, and downloads nothing. GH_TOKEN, when
// set, authenticates the release listing.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/chadit/CairnOS/internal/bwpin"
	"github.com/chadit/CairnOS/internal/releaseage"
)

// bwName is the name a dry run reports the pin under.
const bwName = "bw"

func main() {
	var (
		cfg    bwpin.Config
		dryRun bool
	)

	flag.StringVar(&cfg.Out, "out", bwpin.DefaultOut, "the generated pin file to rewrite")
	flag.StringVar(&cfg.API, "api", bwpin.DefaultAPI, "base URL of the GitHub API")
	flag.StringVar(&cfg.Download, "download", bwpin.DefaultDownload, "base URL of the release assets")
	flag.TextVar(&cfg.Cutoff, "cutoff", releaseage.Cutoff(time.Now()), "the latest publish time to allow, in RFC 3339")
	flag.BoolVar(&dryRun, "dry-run", false, "print the move instead of making it, and download nothing")
	flag.Parse()

	cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg.Token = os.Getenv("GH_TOKEN")

	refresh := bwpin.Run
	if dryRun {
		refresh = printNext
	}

	if err := refresh(context.Background(), &cfg); err != nil {
		cfg.Logger.Error("refresh the Bitwarden CLI pin", "error", err)

		os.Exit(1)
	}
}

// printNext prints the move Run would make, and nothing when the pin is
// current.
func printNext(ctx context.Context, cfg *bwpin.Config) error {
	bump, found, err := bwpin.Next(ctx, cfg)
	if err != nil {
		return fmt.Errorf("find the release to pin: %w", err)
	}

	if !found {
		return nil
	}

	update := releaseage.Update{Name: bwName, Current: bump.From, Next: bump.To, Released: bump.Published}
	if _, err := fmt.Println(update); err != nil {
		return fmt.Errorf("print the pending pin: %w", err)
	}

	return nil
}
