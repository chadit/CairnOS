package bitwarden

import (
	"errors"

	"github.com/chadit/CairnOS/internal/cairnerr"
)

// ErrMissingCredentials matches the error LoadCredentials returns when the file
// and the environment together still lack a value that opens the vault, so a
// caller can tell the operator how to supply them.
var ErrMissingCredentials = errors.New("vault credentials are missing")

// ErrNotRootOwned matches the refusal a run as root gives a credentials file
// root does not own, so a caller can tell it apart from a file that failed to
// parse.
var ErrNotRootOwned = errors.New("a run as root reads only a credentials file root owns")

// errServeExited marks a child that died before it answered, which on a busy
// host means it lost the port between this process releasing it and the child
// binding it.
var errServeExited = errors.New("bw serve exited before it answered")

// errServeSilent marks a child that stayed up and never answered. A port the
// host has stopped carrying traffic for looks exactly like this, so it is the
// second failure another port can fix.
var errServeSilent = errors.New("bw serve never answered")

// errAnswered matches every statusError under errors.Is, so a caller can tell a
// call the daemon replied to from one the transport lost, whatever the code.
var errAnswered = errors.New("the bw daemon answered")

// vaultError builds a failure this package found in what the vault or bw
// answered, formatting the message at the one place that does it. It returns
// the concrete type on purpose: a constructor never returns nil, so the
// typed-nil interface trap cannot apply, and a caller holding the result keeps
// Code and Details without a type assertion.
func vaultError(code, format string, args ...any) *cairnerr.Error {
	return cairnerr.Newf(code, format, args...)
}
