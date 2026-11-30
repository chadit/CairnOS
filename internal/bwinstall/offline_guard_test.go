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

// ipv4LoopbackAny asks for a free port on this machine's IPv4 loopback.
const ipv4LoopbackAny = "127.0.0.1:0"

// TestTheSuiteReachesNoHostOffThisMachine proves the guard TestMain installs.
// Whichever client sends it, a request for a host off this machine is refused
// at the closed proxy before any name lookup.
func TestTheSuiteReachesNoHostOffThisMachine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		client *http.Client
		name   string
	}{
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
// machine still answers through the guarded default transport. The fullwidth
// and zoned spellings map to this machine, so the guard sends them direct, and
// the answer coming from the test's own server shows nothing left it.
func TestTheGuardStillReachesThisMachine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		listen string
		host   string
	}{
		{name: "the server's own address", listen: ipv4LoopbackAny, host: "127.0.0.1"},
		{name: "localhost in fullwidth letters", listen: ipv4LoopbackAny, host: "ｌｏｃａｌｈｏｓｔ"},
		{name: "127.0.0.1 in fullwidth digits", listen: ipv4LoopbackAny, host: "１２７.０.０.１"},
		{name: "::1 zoned to the loopback interface", listen: "[::1]:0", host: "::1%25" + loopbackInterface(t)},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			server := startNoContentServer(t, testCase.listen)

			_, port, err := net.SplitHostPort(server.Listener.Addr().String())
			if err != nil {
				t.Fatalf("read the server's port: %v", err)
			}

			target := "http://" + net.JoinHostPort(testCase.host, port) + "/"

			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
			if err != nil {
				t.Fatalf("build the request: %v", err)
			}

			// No connection is kept for reuse, so none outlives the server.
			request.Close = true

			client := &http.Client{Timeout: time.Minute}

			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("a request to %s did not go through: %v", target, err)
			}

			_ = response.Body.Close()

			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusNoContent)
			}
		})
	}
}

// startNoContentServer serves 204 No Content on address until the test ends.
// A host without IPv6 loopback skips the test rather than failing it.
func startNoContentServer(t *testing.T, address string) *httptest.Server {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Skipf("this machine cannot listen on %s: %v", address, err)
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return server
}

// loopbackInterface names this machine's loopback interface, the zone a scoped
// ::1 takes: lo0 on macOS, lo on Linux.
func loopbackInterface(t *testing.T) string {
	t.Helper()

	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("list the network interfaces: %v", err)
	}

	for _, candidate := range interfaces {
		if candidate.Flags&net.FlagLoopback != 0 {
			return candidate.Name
		}
	}

	t.Fatal("this machine has no loopback interface")

	return ""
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
