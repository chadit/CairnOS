package bwinstall_test

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
)

// closedProxy is a proxy address nothing listens on.
var closedProxy = &url.URL{Scheme: "http", Host: "127.0.0.1:1"} //nolint:gochecknoglobals // a fixed address the one transport TestMain installs reads

// TestMain cuts this process off from every host but this machine before any
// case runs. Every case hands Install a fixture client, so only a regression
// that drops that client reaches the default transport, and there it is
// refused instead of fetching from GitHub.
func TestMain(m *testing.M) {
	blockNetwork()

	os.Exit(m.Run())
}

// blockNetwork replaces http.DefaultTransport with a clone that sends every
// request for a host off this machine to closedProxy, which refuses it. The
// transport is replaced rather than steered with the proxy variables, because
// net/http reads those once and a package that reads them during
// initialization would leave the guard off without a word.
func blockNetwork() {
	transport, isTransport := http.DefaultTransport.(*http.Transport)
	if !isTransport {
		panic("http.DefaultTransport is not an *http.Transport")
	}

	blocked := transport.Clone()
	blocked.Proxy = func(request *http.Request) (*url.URL, error) {
		if onThisMachine(request.URL.Hostname()) {
			return nil, nil //nolint:nilnil // a nil URL is how a Proxy function says to connect directly
		}

		return closedProxy, nil
	}

	http.DefaultTransport = blocked
}

// onThisMachine reports whether host names this machine.
func onThisMachine(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}
