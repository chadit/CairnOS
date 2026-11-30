//go:build windows

package unixsock

// fallback has nowhere to go on Windows, which has no short shared folder like
// /tmp, so the socket path that did not fit stays an error naming the limit.
func fallback(_, _ string, tooLong error) (string, error) {
	return "", tooLong
}
