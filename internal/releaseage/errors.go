package releaseage

import "errors"

// Failures this package reports on its own. They are exported because the
// caller that has to tell a young version from a bad network has nothing else
// to match on.
var (
	// ErrBadStatus reports a response that is neither 200 nor a missing
	// record, so an error page is never read as an empty list.
	ErrBadStatus = errors.New("unexpected HTTP status")

	// ErrIndexStuck reports an index page whose entries all carry the time it
	// was asked for. Asking again from that time would return the same page
	// forever.
	ErrIndexStuck = errors.New("the module index did not advance past")

	// ErrIndexBehind reports an index that ended, within the wait, before the
	// time the candidates were fetched. A version missing from it could be one
	// the proxy first cached seconds ago, so nothing missing can count as old.
	ErrIndexBehind = errors.New("the module index has not caught up")

	// ErrTooYoung reports versions in the final module graph that the rule
	// does not allow. Module resolution raised them there; nothing chose them.
	ErrTooYoung = errors.New("the module graph holds versions released after the cutoff or with no release date")

	// ErrNotRelease reports a version the plan cannot compare: a go line that
	// is not a Go release, or a package.json entry that is not an exact
	// version.
	ErrNotRelease = errors.New("not an exact release version")

	// errNotFound marks a 404 or 410, which a caller reads as a record the
	// source does not have rather than as a failure.
	errNotFound = errors.New("not found")

	// errTransient marks a failure that may not repeat: a transport error, a
	// body that broke partway, or a 5xx. An index page read tries it again.
	errTransient = errors.New("transient")
)
