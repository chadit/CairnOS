// Package releaseage decides which dependency versions scripts/update-deps.sh
// may take: only those released at least MinAge ago. A hijacked release is
// usually found and pulled within days, so a version has to have been public
// that long before the updater considers it. The command that drives this is
// tools/releaseage; the work lives here so it can be tested from outside.
//
// A Go version's age comes from index.golang.org, which records when
// proxy.golang.org first cached it. The proxy sets that time, while the time a
// version's .info carries is its commit's, which a publisher can backdate, so
// a version has to be older than the cutoff by both. An npm version's age is
// the publish time the registry records.
//
// A version the rule skips is replaced by the newest older one it allows. A
// version with no release date is never taken, and the log says so.
package releaseage

import (
	"cmp"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// MinAge is how long a version must have been public before the updater takes
// it. Three days is long enough for a compromised release to be caught and
// pulled, and short enough that a security fix still lands within the week.
const MinAge = 72 * time.Hour

// Where the answers come from in production. Each is a Config field, which is
// what lets the suite answer from a fixture instead.
const (
	DefaultProxy    = "https://proxy.golang.org"
	DefaultIndex    = "https://index.golang.org"
	DefaultRegistry = "https://registry.npmjs.org"
)

// DefaultIndexRetryWait is the pause before an index page is asked for again.
// A reset stream or a 5xx from the feed clears in seconds or not at all.
const DefaultIndexRetryWait = 2 * time.Second

// DefaultIndexWait is how long tools/releaseage keeps reading an index that
// ends before the versions were fetched. The index records new versions within
// seconds, so a longer wait means the feed is stalled.
const DefaultIndexWait = 2 * time.Minute

// DefaultRequestTimeout bounds one fetch, its body included. The slowest is an
// npm package document of tens of megabytes, and a stalled body would
// otherwise hold the whole update open with nothing on screen.
const DefaultRequestTimeout = 5 * time.Minute

// Config is where versions and their dates are read from, and the cutoff they
// are judged against.
type Config struct {
	// Cutoff is the latest release time the rule allows. update-deps.sh passes
	// one cutoff to every step, so two steps never disagree about a version
	// released while the run was going.
	Cutoff time.Time

	// Client is the HTTP client the fetches use, and Logger where skipped and
	// held versions are reported. Both may be nil, which takes the defaults.
	Client *http.Client
	Logger *slog.Logger

	// Proxy is the Go module proxy, Index its feed of first-seen times, and
	// Registry the npm registry, each without a trailing slash.
	Proxy    string
	Index    string
	Registry string

	// IndexWait bounds how long an index read keeps polling for the entries
	// the candidates' fetches made. Zero reads once and fails if they are
	// missing.
	IndexWait time.Duration

	// IndexRetryWait is the pause between tries of one index page. Zero tries
	// again at once.
	IndexRetryWait time.Duration

	// RequestTimeout bounds each fetch from its start to the end of its body,
	// on Client or the default. Zero takes DefaultRequestTimeout.
	RequestTimeout time.Duration
}

// Cutoff returns the latest release time a run started at now may take. It is
// truncated to the second so that the time printed is the time compared.
func Cutoff(now time.Time) time.Time {
	return now.Add(-MinAge).UTC().Truncate(time.Second)
}

// Update is one move the rule allows: the dependency, the version pinned now,
// the version to move to, and when that version was released.
type Update struct {
	Released time.Time
	Name     string
	Current  string
	Next     string
}

// String renders the fields update-deps.sh reports and a scheduled check
// reads: tab-separated, with the date in UTC to the second.
func (u Update) String() string {
	return fmt.Sprintf("%s\t%s\t%s\t%s", u.Name, u.Current, u.Next, u.Released.UTC().Format(time.RFC3339))
}

// log resolves where progress lines go, so callers need no nil check.
func (c *Config) log() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}

	return slog.Default()
}

// httpClient resolves the client and sets the request limit on it, so a
// caller supplying its own cannot leave a fetch to wait forever. The default
// client's transport is http.DefaultTransport, which also gives up on a
// connection after 30 seconds and on a TLS handshake after 10.
func (c *Config) httpClient() *http.Client {
	var client http.Client
	if c.Client != nil {
		client = *c.Client
	}

	client.Timeout = cmp.Or(c.RequestTimeout, DefaultRequestTimeout)

	return &client
}

// tooYoung reports whether a release time is past the cutoff, which is what
// every source's check comes down to once its date is known.
func (c *Config) tooYoung(released time.Time) bool {
	return !released.Before(c.Cutoff)
}
