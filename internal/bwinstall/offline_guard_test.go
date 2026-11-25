package bwinstall_test

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"
)

// guardProbeURL names a host off this machine that nothing resolves, so a
// guard that let the request out would fail at DNS instead of at the proxy.
const guardProbeURL = "https://guard-probe.invalid/"

// closedProxyAddr is the address TestMain sends every outside request to.
const closedProxyAddr = "127.0.0.1:1"

// TestTheSuiteReachesNoHostOffThisMachine proves the guard TestMain installs.
// Whichever client sends it, a request for a host off this machine is refused
// at the closed proxy before any name lookup.
func TestTheSuiteReachesNoHostOffThisMachine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		client *http.Client
		name   string
	}{
		{name: "the default client", client: http.DefaultClient}, //nolint:nodefaulthttpclient // the default client is what this case probes
		{name: "a client with no transport of its own", client: &http.Client{}},
		{
			// Install's default client sets a timeout and a redirect check and
			// leaves the transport to net/http.
			name: "a client shaped like the installer's default",
			client: &http.Client{
				Timeout:       time.Minute,
				CheckRedirect: func(*http.Request, []*http.Request) error { return nil },
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, guardProbeURL, http.NoBody)
			if err != nil {
				t.Fatalf("build the probe request: %v", err)
			}

			response, err := testCase.client.Do(request)
			if response != nil {
				_ = response.Body.Close()
			}

			assertRefusedAtTheClosedProxy(t, err)
		})
	}
}

// TestTheGuardStillReachesThisMachine is the other half: a server on this
// machine still answers through the default client.
func TestTheGuardStillReachesThisMachine(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}

	// No connection is kept for reuse, so none outlives the server.
	request.Close = true

	response, err := http.DefaultClient.Do(request) //nolint:nodefaulthttpclient // the default client is what this case probes
	if err != nil {
		t.Fatalf("a request to %s did not go through: %v", server.URL, err)
	}

	_ = response.Body.Close()

	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusNoContent)
	}
}

// assertRefusedAtTheClosedProxy proves err is the closed proxy refusing the
// connection and not a name lookup, which would mean the request got past the
// guard.
func assertRefusedAtTheClosedProxy(t *testing.T, err error) {
	t.Helper()

	if _, isDNS := errors.AsType[*net.DNSError](err); isDNS {
		t.Fatalf("the request reached a name lookup: %v", err)
	}

	proxyErr, isOp := errors.AsType[*net.OpError](err)
	if !isOp || proxyErr.Op != "proxyconnect" {
		t.Fatalf("error %v is not a proxy connection failure", err)
	}

	dialErr, isDial := errors.AsType[*net.OpError](proxyErr.Err)
	if !isDial || dialErr.Addr == nil || dialErr.Addr.String() != closedProxyAddr {
		t.Fatalf("error %v did not dial the closed proxy at %s", err, closedProxyAddr)
	}

	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("error %v is not a refused connection", err)
	}
}
