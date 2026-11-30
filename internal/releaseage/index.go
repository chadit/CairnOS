package releaseage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"
)

// indexPageSize is the most entries index.golang.org returns in one page.
const indexPageSize = 2000

// freshParam carries a value no earlier request used. The index is served
// through a cache keyed on the URL that keeps an answer for five minutes, so
// asking again for the page that ended the last scan would return the copy
// from before the versions this run just fetched were recorded.
const freshParam = "fresh"

// nonceBase is the base the fresh value is written in, chosen only for a
// short URL.
const nonceBase = 36

// indexTries is how many times one index page is asked for before the read
// fails. A long read of three days of the feed sometimes meets a reset stream
// or a 5xx, and one of those should not cost the whole run.
const indexTries = 3

// indexPollInterval is the longest catchUp waits between reads of an index
// that has not yet recorded anything at or after the time it must reach. The
// live index records a version every few seconds, so one or two polls is
// normal, and Config.IndexWait bounds the whole wait.
const indexPollInterval = 5 * time.Second

// indexEntry is one line of the index feed.
type indexEntry struct {
	Timestamp time.Time `json:"Timestamp"` //nolint:tagliatelle // the module index names its fields in Go style
	Path      string    `json:"Path"`      //nolint:tagliatelle // the module index names its fields in Go style
	Version   string    `json:"Version"`   //nolint:tagliatelle // the module index names its fields in Go style
}

// firstSeen records when proxy.golang.org first cached each version of the
// modules a run asks about, for every version it first cached after the
// cutoff. A version missing from it was cached before the cutoff, provided
// something fetched it before the read that would have recorded it.
type firstSeen struct {
	modules map[string]bool
	seen    map[string]time.Time
	since   time.Time
}

// newFirstSeen starts a record that reads the index from the cutoff on and
// keeps only the entries for modules.
func newFirstSeen(cutoff time.Time, modules []string) *firstSeen {
	wanted := make(map[string]bool, len(modules))
	for _, module := range modules {
		wanted[module] = true
	}

	return &firstSeen{modules: wanted, seen: map[string]time.Time{}, since: cutoff}
}

// at returns when the proxy first cached a version, and false when that was
// before the cutoff.
func (f *firstSeen) at(module, version string) (time.Time, bool) {
	cached, recorded := f.seen[module+"@"+version]

	return cached, recorded
}

// catchUp reads the index on from where the last read stopped until it sees an
// entry stamped at or after reached, the time the .info fetches began. An
// index that ends earlier, empty included, may lack those fetches, and a
// version missing from it would pass as old. It is read again until
// cfg.IndexWait runs out, then fails.
func (f *firstSeen) catchUp(ctx context.Context, cfg *Config, reached time.Time) error {
	// The wait starts at the first read that ends short, so a backlog of full
	// pages, or one slow read, cannot spend IndexWait before any re-read.
	var deadline time.Time

	var paced progress

	for pages := 1; ; pages++ {
		count, err := f.readPage(ctx, cfg)
		if err != nil {
			return err
		}

		caughtUp := count < indexPageSize && !f.since.Before(reached)
		if paced.due(caughtUp) {
			cfg.log().Info("reading the module index", "pages", pages, "read_through", f.since, "until", reached)
		}

		if count == indexPageSize {
			continue
		}

		if caughtUp {
			return nil
		}

		if deadline.IsZero() {
			deadline = time.Now().Add(cfg.IndexWait)
		}

		if err := f.wait(ctx, cfg, deadline, reached); err != nil {
			return err
		}
	}
}

// wait pauses before the next read of an index that ends before reached, and
// fails once the deadline has passed.
func (f *firstSeen) wait(ctx context.Context, cfg *Config, deadline, reached time.Time) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("%w: it ends at %s, and the versions were fetched from %s on",
			ErrIndexBehind, f.since.UTC().Format(time.RFC3339Nano), reached.UTC().Format(time.RFC3339Nano))
	}

	cfg.log().Info("the module index ends before the versions were fetched; reading it again",
		"index_end", f.since, "fetched", reached)

	timer := time.NewTimer(min(remaining, indexPollInterval))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for the module index: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// readPage reads one page from the current position and moves the position to
// the newest entry on it. The feed's since is inclusive, so that entry comes
// back first on the next page, which is harmless for a record keyed on it.
func (f *firstSeen) readPage(ctx context.Context, cfg *Config) (int, error) {
	started := f.since

	entries, err := fetchPage(ctx, cfg, started)
	if err != nil {
		return 0, err
	}

	f.record(entries)

	if len(entries) == indexPageSize && !f.since.After(started) {
		return 0, fmt.Errorf("%w %s", ErrIndexStuck, started.Format(time.RFC3339Nano))
	}

	return len(entries), nil
}

// fetchPage asks for the page that starts at since up to indexTries times. A
// transport error, a body that breaks partway, or a 5xx is tried again after
// cfg.IndexRetryWait; anything else, a 4xx included, fails at once. Only a
// page read to its end comes back, so a broken try leaves nothing behind.
func fetchPage(ctx context.Context, cfg *Config, since time.Time) ([]indexEntry, error) {
	for try := 1; ; try++ {
		entries, err := tryPage(ctx, cfg, since)
		if err == nil || !errors.Is(err, errTransient) {
			return entries, err
		}

		if try == indexTries {
			return nil, fmt.Errorf("read the module index page from %s, %d tries: %w",
				since.UTC().Format(time.RFC3339Nano), indexTries, err)
		}

		cfg.log().Info("an index page read failed; trying it again", "since", since, "try", try, "error", err)

		if err := pause(ctx, cfg.IndexRetryWait); err != nil {
			return nil, err
		}
	}
}

// tryPage reads one page of the feed to its end, or returns nothing.
func tryPage(ctx context.Context, cfg *Config, since time.Time) ([]indexEntry, error) {
	query := url.Values{}
	query.Set("since", since.UTC().Format(time.RFC3339Nano))
	query.Set("limit", strconv.Itoa(indexPageSize))
	query.Set(freshParam, strconv.FormatInt(time.Now().UnixNano(), nonceBase))

	target := cfg.Index + "/index?" + query.Encode()

	body, _, err := open(ctx, cfg, target)
	if err != nil {
		return nil, err
	}

	defer func() { _ = body.Close() }()

	decoder := json.NewDecoder(io.LimitReader(body, maxBodyBytes))
	entries := make([]indexEntry, 0, indexPageSize)

	for {
		var entry indexEntry

		err := decoder.Decode(&entry)
		if errors.Is(err, io.EOF) {
			return entries, nil
		}

		if err != nil {
			return nil, fmt.Errorf("%w: parse %s at entry %d: %w", errTransient, target, len(entries)+1, err)
		}

		entries = append(entries, entry)
	}
}

// record keeps every entry of a page that names a wanted module, and moves
// the position to the newest entry.
func (f *firstSeen) record(entries []indexEntry) {
	for _, entry := range entries {
		if entry.Timestamp.After(f.since) {
			f.since = entry.Timestamp
		}

		if f.modules[entry.Path] {
			f.seen[entry.Path+"@"+entry.Version] = entry.Timestamp
		}
	}
}

// pause waits before the next try of a page, and gives up when the context
// ends first.
func pause(ctx context.Context, wait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("retry an index page: %w", err)
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("retry an index page: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}
