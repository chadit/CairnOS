package unixsock

import "errors"

// ErrPathTooLong reports a socket path that no candidate folder could keep
// under the platform's limit.
var ErrPathTooLong = errors.New("unix socket path is over the platform limit")
