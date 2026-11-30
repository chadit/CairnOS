package bitwarden

import (
	"errors"

	"github.com/chadit/CairnOS/internal/cairnerr"
)

// Unusable reports whether the CLI binary itself could not do the job, rather
// than the vault refusing what it was given. A failed login counts as the
// vault: bw exits the same way for a rejected API key and for a server it could
// not reach.
func Unusable(err error) bool {
	wrapped, ok := errors.AsType[*cairnerr.Error](err)
	if !ok {
		return false
	}

	switch wrapped.Code {
	// Starting the daemon, waiting for its listener, and reading stored status
	// all come before the vault has any say, so a failure at one of those is the
	// binary's own.
	case CodeStatus, CodeServe, CodeReady:
		return true
	// An unlock the daemon answered with an HTTP status is the vault's verdict on
	// the master password and reads the same from any build, while one that got
	// no answer is the transport failing again.
	case CodeUnlock:
		return !errors.Is(err, errAnswered)
	default:
		return false
	}
}
