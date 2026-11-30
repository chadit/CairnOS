//go:build !windows

package unixsock

// fallback puts the socket folder under /tmp, because a deep TMPDIR can push
// the socket path past the platform's sun_path limit and /tmp is short on
// every unix. The folder there is as private as the first: MkdirTemp names it
// at random and creates it 0700.
func fallback(prefix, socketName string, _ error) (string, error) {
	return fitDir("/tmp", prefix, socketName)
}
