package main_test

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/nettest"
)

// The hosts the command reads in production, which the upstream fixture
// answers as.
const (
	proxyHost    = "proxy.golang.org"
	indexHost    = "index.golang.org"
	registryHost = "registry.npmjs.org"
)

// httpsPort is the port a CONNECT for an https host names.
const httpsPort = ":443"

// serveResultSlots gives ServeTLS's result channel one slot, so its goroutine
// exits once the server closes, before the cleanup reads the result.
const serveResultSlots = 1

// reply is what the upstream fixture answers one host and path with. A zero
// status is 200.
type reply struct {
	body   string
	status int
}

// serveUpstream stands in for the three hosts the command reads and returns
// what a run adds to its environment to reach them. HTTPS_PROXY sends the
// command through a CONNECT proxy here, and SSL_CERT_FILE makes it trust a
// certificate made for those three names alone, so the binary runs as it
// ships. replies is keyed by host and path.
func serveUpstream(t *testing.T, replies map[string]reply) []string {
	t.Helper()

	certificate, certFile := hostCertificate(t, proxyHost, indexHost, registryHost)

	pipe := nettest.NewPipe()
	hosts := &http.Server{
		Handler:           upstreamHandler(t, replies),
		ReadHeaderTimeout: time.Minute,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12},
	}

	served := make(chan error, serveResultSlots)

	go func() { served <- hosts.ServeTLS(pipe, "", "") }()

	t.Cleanup(func() {
		if err := hosts.Close(); err != nil {
			t.Errorf("stop the upstream hosts: %v", err)
		}

		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve the upstream hosts: %v", err)
		}
	})

	proxy := httptest.NewServer(tunnel(t, pipe))
	t.Cleanup(proxy.Close)

	return append(proxiedThrough(proxy.URL), "SSL_CERT_FILE="+certFile, "SSL_CERT_DIR=")
}

// proxiedThrough is the environment that sends every https request a run
// makes through proxy, under either spelling Go reads, with no host exempt.
func proxiedThrough(proxy string) []string {
	return []string{"HTTPS_PROXY=" + proxy, "https_proxy=" + proxy, "NO_PROXY=", "no_proxy="}
}

// upstreamHandler answers each request from replies, and a 404 for a path it
// has none for. Every index page ends with an entry stamped as it is served,
// the way the live feed is current to the second.
func upstreamHandler(t *testing.T, replies map[string]reply) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		answer, found := replies[request.Host+request.URL.Path]
		if request.Host == indexHost {
			answer.body += fmt.Sprintf(`{"Path":"example.com/live","Version":"v1.0.0","Timestamp":%q}`+"\n",
				time.Now().UTC().Format(time.RFC3339Nano))
			found = true
		}

		if !found {
			http.NotFound(writer, request)

			return
		}

		writer.WriteHeader(cmp.Or(answer.status, http.StatusOK))

		if _, err := io.WriteString(writer, answer.body); err != nil {
			t.Errorf("upstream: write %s%s: %v", request.Host, request.URL.Path, err)
		}
	})
}

// tunnel answers a CONNECT for one of the three hosts by joining the command's
// connection to the TLS server on pipe, and refuses every other request, so
// nothing the command sends leaves the test.
func tunnel(t *testing.T, pipe *nettest.Pipe) http.Handler {
	t.Helper()

	tunneled := map[string]bool{
		proxyHost + httpsPort: true, indexHost + httpsPort: true, registryHost + httpsPort: true,
	}

	var open tunnels

	t.Cleanup(func() { open.stop(t) })

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodConnect || !tunneled[request.Host] {
			http.Error(writer, http.StatusText(http.StatusForbidden), http.StatusForbidden)

			return
		}

		upstream, err := pipe.DialAddress(request.Context(), request.Host)
		if err != nil {
			http.Error(writer, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)

			return
		}

		client, _, err := http.NewResponseController(writer).Hijack()
		if err != nil {
			_ = upstream.Close()

			t.Errorf("tunnel: hijack the CONNECT for %s: %v", request.Host, err)

			return
		}

		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			_ = upstream.Close()
			_ = client.Close()

			return
		}

		open.start(upstream, client)
	})
}

// tunnels tracks the relays every CONNECT starts. Since a relay can outlive
// the case's body, it keeps its copy error for the cleanup to report instead
// of calling t itself.
type tunnels struct {
	conns  []net.Conn
	errs   []error
	relays sync.WaitGroup
	mu     sync.Mutex
}

// start joins upstream and client with one relay each way.
func (open *tunnels) start(upstream, client net.Conn) {
	open.mu.Lock()
	open.conns = append(open.conns, upstream, client)
	open.mu.Unlock()

	open.relays.Go(func() { open.relay(upstream, client) })
	open.relays.Go(func() { open.relay(client, upstream) })
}

// relay copies one way across a tunnel, then closes the far end so the copy
// the other way ends too. That close is why one copy of every pair fails: a
// read on a closed socket reports net.ErrClosed, and the in-memory pipe
// reports io.ErrClosedPipe for the same thing.
func (open *tunnels) relay(to, from net.Conn) {
	_, err := io.Copy(to, from)
	_ = to.Close()

	if err == nil || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		return
	}

	open.mu.Lock()
	open.errs = append(open.errs, err)
	open.mu.Unlock()
}

// stop closes every tunneled connection, waits for each relay to return so
// none outlives the test, and reports any copy that failed for another reason.
func (open *tunnels) stop(t *testing.T) {
	t.Helper()

	open.mu.Lock()
	for _, conn := range open.conns {
		_ = conn.Close()
	}
	open.mu.Unlock()

	open.relays.Wait()

	for _, err := range open.errs {
		t.Errorf("tunnel: relay: %v", err)
	}
}

// hostCertificate makes a self-signed certificate for hosts and writes it
// where SSL_CERT_FILE can name it. It is its own root, so trusting the file
// trusts these names and nothing else.
func hostCertificate(t *testing.T, hosts ...string) (tls.Certificate, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("make a key for the upstream certificate: %v", err)
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "releaseage test upstream"},
		DNSNames:              hosts,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("make the upstream certificate: %v", err)
	}

	path := filepath.Join(t.TempDir(), "upstream.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write the upstream certificate: %v", err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, path
}

// infoReply is a proxy .info answer carrying a commit time.
func infoReply(version string, committed time.Time) reply {
	return reply{body: fmt.Sprintf(`{"Version":%q,"Time":%q}`, version, committed.UTC().Format(time.RFC3339))}
}

// packageReply is a registry package document: the latest dist-tag, and each
// version published at its time.
func packageReply(t *testing.T, latest string, published map[string]time.Time) reply {
	t.Helper()

	versions := make(map[string]any, len(published))
	for _, version := range slices.Sorted(maps.Keys(published)) {
		versions[version] = map[string]string{"version": version}
	}

	body, err := json.Marshal(map[string]any{"dist-tags": map[string]string{"latest": latest}, "time": published, "versions": versions})
	if err != nil {
		t.Fatalf("encode a package document: %v", err)
	}

	return reply{body: string(body)}
}
