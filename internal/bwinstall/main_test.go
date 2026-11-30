package bwinstall_test

import (
	"net/http"
	"net/url"
	"os"
	"testing"

	"golang.org/x/net/http/httpproxy"
)

// TestMain cuts this process off from every host but this machine before any
// case runs. Every case hands Install a fixture client, so only a regression
// that drops that client reaches the default transport, and there it is
// refused instead of fetching from GitHub.
func TestMain(m *testing.M) {
	blockNetwork()

	os.Exit(m.Run())
}

// blockNetwork replaces http.DefaultTransport with a clone that sends every
// request for a host off this machine to the closed proxy at closedProxyAddr,
// which refuses it; httpproxy sends localhost and loopback hosts direct. The
// proxy variables cannot do this: net/http reads them once, so a package that
// reads them during initialization would leave the guard off without a word.
func blockNetwork() {
	transport, isTransport := http.DefaultTransport.(*http.Transport)
	if !isTransport {
		panic("http.DefaultTransport is not an *http.Transport")
	}

	closedProxy := "http://" + closedProxyAddr
	proxyFor := (&httpproxy.Config{HTTPProxy: closedProxy, HTTPSProxy: closedProxy}).ProxyFunc()

	blocked := transport.Clone()
	blocked.Proxy = func(request *http.Request) (*url.URL, error) {
		return proxyFor(request.URL)
	}

	http.DefaultTransport = blocked
}
