package main_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/chadit/CairnOS/internal/bwpin"
)

// The version the staged pin carries, and the CLI release the fixture host
// offers.
const (
	pinnedVersion = "2026.8.0"
	newerVersion  = "2026.10.0"
	newerTag      = "cli-v" + newerVersion
)

// The paths the fixture host answers, the GitHub API's and the release
// host's.
const (
	releasesPath   = "/repos/bitwarden/clients/releases"
	recordPath     = releasesPath + "/tags/" + newerTag
	downloadPrefix = "/download/"
)

// The flags the cases pass.
const (
	cutoffFlag   = "-cutoff"
	dryRunFlag   = "-dry-run"
	apiFlag      = "-api"
	downloadFlag = "-download"
	outFlag      = "-out"
)

// fixtureToken is the GH_TOKEN the token case sets.
const fixtureToken = "fixture-token"

// plainBase is a base URL an operator typed as http. The command refuses it
// before it dials anything, so the host never has to resolve.
const plainBase = "http://bwpin.invalid"

// offlineProxy is a loopback port nothing listens on. A request for a real
// host goes there and fails, so a case that would reach GitHub fails at once
// instead. Go sends nothing for a loopback address through a proxy, so the
// fixture host is still reached.
const offlineProxy = "http://127.0.0.1:1"

// cutoff is the -cutoff most cases pass, published ten days before it, when
// the newer release and its archives went up, and pinnedRelease when the
// pinned one did, long before any cutoff a case uses.
func cutoff() time.Time        { return time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC) }
func published() time.Time     { return cutoff().Add(-10 * 24 * time.Hour) }
func pinnedRelease() time.Time { return time.Date(2026, time.August, 5, 0, 0, 0, 0, time.UTC) }

// TestMain sweeps for goroutines a case left behind: the fixture host serves
// on goroutines of its own, and each run of the command copies its output on
// more.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// TestDryRunPrintsThePendingMoveAndWritesNothing covers -dry-run: one line in
// the format tools/releaseage prints, no archive downloaded, and the pin file
// left as it was.
func TestDryRunPrintsThePendingMoveAndWritesNothing(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	host := serveRelease(t, published())
	pin := stagePin(t, pinnedFile)

	ran := runCommand(t, binary, hostAccess{host: host},
		dryRunFlag, cutoffFlag, cutoff().Format(time.RFC3339), outFlag, pin)
	if ran.code != 0 {
		t.Fatalf("dry run exited %d, want 0; stderr:\n%s", ran.code, ran.stderr)
	}

	want := "bw\t" + pinnedVersion + "\t" + newerVersion + "\t" + published().Format(time.RFC3339) + "\n"
	if ran.stdout != want {
		t.Fatalf("dry run printed %q, want %q", ran.stdout, want)
	}

	if got := readFile(t, pin); got != pinnedFile {
		t.Fatalf("a dry run rewrote the pin:\n%s", got)
	}

	if downloads := host.downloads(); len(downloads) != 0 {
		t.Fatalf("a dry run downloaded %v, want nothing", downloads)
	}
}

// TestRunWritesTheNewPin covers the live run: both archives downloaded and
// hashed, the file -out names rewritten to the new release with each archive's
// digest, and nothing printed.
func TestRunWritesTheNewPin(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	host := serveRelease(t, published())
	pin := stagePin(t, pinnedFile)

	ran := runCommand(t, binary, hostAccess{host: host}, cutoffFlag, cutoff().Format(time.RFC3339), outFlag, pin)
	if ran.code != 0 || ran.stdout != "" {
		t.Fatalf("run exited %d and printed %q, want 0 and nothing; stderr:\n%s", ran.code, ran.stdout, ran.stderr)
	}

	version, err := bwpin.CurrentVersion(pin)
	if err != nil || version != newerVersion {
		t.Fatalf("the rewritten pin is at %q, %v, want %q", version, err, newerVersion)
	}

	rendered := readFile(t, pin)
	for _, sum := range []string{host.linuxSum, host.macosSum} {
		if !strings.Contains(rendered, sum) {
			t.Fatalf("the rewritten pin does not carry the archive digest %s:\n%s", sum, rendered)
		}
	}
}

// TestTheTokenGoesOnlyToTheGitHubAPI covers GH_TOKEN: the release listing and
// record carry it, and the asset downloads never do.
func TestTheTokenGoesOnlyToTheGitHubAPI(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	host := serveRelease(t, published())
	pin := stagePin(t, pinnedFile)

	ran := runCommand(t, binary, hostAccess{host: host, token: fixtureToken}, cutoffFlag, cutoff().Format(time.RFC3339), outFlag, pin)
	if ran.code != 0 {
		t.Fatalf("run exited %d, want 0; stderr:\n%s", ran.code, ran.stderr)
	}

	var api, assets int

	for _, seen := range host.seen() {
		want, sent := "Bearer "+fixtureToken, &api
		if strings.HasPrefix(seen.path, downloadPrefix) {
			want, sent = "", &assets
		}

		*sent++

		if seen.authorization != want {
			t.Errorf("%s carried Authorization %q, want %q", seen.path, seen.authorization, want)
		}
	}

	if api == 0 || assets == 0 {
		t.Fatalf("the run sent %d API and %d asset requests, want some of each", api, assets)
	}
}

// TestCutoffDecidesWhatIsOldEnough covers -cutoff and its default. A release
// published after the -cutoff given is not offered, and with no -cutoff the
// line is three days before now: a release four days old is offered and one
// two days old is not.
func TestCutoffDecidesWhatIsOldEnough(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	now := time.Now().UTC().Truncate(time.Second)

	for _, window := range []struct {
		published time.Time
		name      string
		cutoff    []string
		offered   bool
	}{
		{name: "a -cutoff before the release", published: published(), cutoff: []string{cutoffFlag, published().Add(-time.Hour).Format(time.RFC3339)}},
		{name: "a -cutoff after the release", published: published(), cutoff: []string{cutoffFlag, published().Add(time.Hour).Format(time.RFC3339)}, offered: true},
		{name: "no -cutoff and a release four days old", published: now.Add(-96 * time.Hour), offered: true},
		{name: "no -cutoff and a release two days old", published: now.Add(-48 * time.Hour)},
	} {
		t.Run(window.name, func(t *testing.T) {
			t.Parallel()

			host := serveRelease(t, window.published)
			pin := stagePin(t, pinnedFile)

			ran := runCommand(t, binary, hostAccess{host: host}, append([]string{dryRunFlag, outFlag, pin}, window.cutoff...)...)
			if ran.code != 0 {
				t.Fatalf("dry run exited %d, want 0; stderr:\n%s", ran.code, ran.stderr)
			}

			if offered := ran.stdout != ""; offered != window.offered {
				t.Fatalf("dry run printed %q, want a move printed: %t", ran.stdout, window.offered)
			}
		})
	}
}

// TestCommandFailsWithoutTouchingThePin covers what stops a refresh: a -cutoff
// or flag the command cannot read, a base URL that is not https, and a pin
// file with no version line. Each exits non-zero, prints no move, and leaves
// the pin file and the asset host alone.
func TestCommandFailsWithoutTouchingThePin(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)

	for _, failing := range []struct {
		name   string
		staged string
		args   []string
	}{
		{name: "a -cutoff that is not RFC 3339", staged: pinnedFile, args: []string{cutoffFlag, "yesterday"}},
		{name: "a flag the command does not have", staged: pinnedFile, args: []string{"-bogus"}},
		{name: "an http API base, for a dry run", staged: pinnedFile, args: []string{dryRunFlag, apiFlag, plainBase}},
		{name: "an http API base", staged: pinnedFile, args: []string{apiFlag, plainBase}},
		{name: "an http download base", staged: pinnedFile, args: []string{downloadFlag, plainBase + "/download"}},
		{name: "a pin file with no version line", staged: "package cli\n", args: []string{dryRunFlag}},
	} {
		t.Run(failing.name, func(t *testing.T) {
			t.Parallel()

			host := serveRelease(t, published())
			pin := stagePin(t, failing.staged)

			ran := runCommand(t, binary, hostAccess{host: host},
				append([]string{cutoffFlag, cutoff().Format(time.RFC3339), outFlag, pin}, failing.args...)...)
			if ran.code == 0 || ran.stdout != "" || ran.stderr == "" {
				t.Fatalf("exited %d, printed %q, and reported %q, want a failure with a reason on stderr",
					ran.code, ran.stdout, ran.stderr)
			}

			if got := readFile(t, pin); got != failing.staged {
				t.Fatalf("a failed refresh rewrote the pin:\n%s", got)
			}

			if downloads := host.downloads(); len(downloads) != 0 {
				t.Fatalf("a failed refresh downloaded %v, want nothing", downloads)
			}
		})
	}
}

// TestEveryReleaseTooYoungLeavesThePinAlone covers a feed whose CLI releases
// are all at or after -cutoff, which here falls before both releases or on the
// older one's publish time. That is the same as a pin already at the newest
// release the cutoff allows: exit 0, no move printed, nothing downloaded, and
// the pin file unchanged, in a run and a dry run.
func TestEveryReleaseTooYoungLeavesThePinAlone(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	beforeBoth := pinnedRelease().Add(-4 * 24 * time.Hour).Format(time.RFC3339)
	atTheOlder := pinnedRelease().Format(time.RFC3339)

	for _, young := range []struct {
		name string
		args []string
	}{
		{name: "a run, -cutoff before every release", args: []string{cutoffFlag, beforeBoth}},
		{name: "a dry run, -cutoff before every release", args: []string{dryRunFlag, cutoffFlag, beforeBoth}},
		{name: "a run, -cutoff at the older release's publish time", args: []string{cutoffFlag, atTheOlder}},
		{name: "a dry run, -cutoff at the older release's publish time", args: []string{dryRunFlag, cutoffFlag, atTheOlder}},
	} {
		t.Run(young.name, func(t *testing.T) {
			t.Parallel()

			host := serveRelease(t, published())
			pin := stagePin(t, pinnedFile)

			ran := runCommand(t, binary, hostAccess{host: host}, append([]string{outFlag, pin}, young.args...)...)
			if ran.code != 0 || ran.stdout != "" {
				t.Fatalf("exited %d and printed %q, want 0 and nothing; stderr:\n%s", ran.code, ran.stdout, ran.stderr)
			}

			if got := readFile(t, pin); got != pinnedFile {
				t.Fatalf("a feed of releases too young rewrote the pin:\n%s", got)
			}

			if downloads := host.downloads(); len(downloads) != 0 {
				t.Fatalf("a feed of releases too young downloaded %v, want nothing", downloads)
			}
		})
	}
}

// TestAFeedWithNoCLIReleaseFails covers the tag pattern moving: a feed that
// lists only another client's release fails a run and a dry run, prints no
// move, and leaves the pin file alone.
func TestAFeedWithNoCLIReleaseFails(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	webRelease := `[{"tag_name":"web-v2027.1.0","published_at":"` + published().Format(time.RFC3339) +
		`","draft":false,"prerelease":false,"assets":[]}]`

	for _, mode := range []struct {
		name string
		args []string
	}{
		{name: "a run"},
		{name: "a dry run", args: []string{dryRunFlag}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			host := startHost(t, map[string][]byte{releasesPath + "?page=1": []byte(webRelease)})
			pin := stagePin(t, pinnedFile)

			ran := runCommand(t, binary, hostAccess{host: host},
				append([]string{cutoffFlag, cutoff().Format(time.RFC3339), outFlag, pin}, mode.args...)...)
			if ran.code == 0 || ran.stdout != "" || ran.stderr == "" {
				t.Fatalf("exited %d, printed %q, and reported %q, want a failure with a reason on stderr",
					ran.code, ran.stdout, ran.stderr)
			}

			if got := readFile(t, pin); got != pinnedFile {
				t.Fatalf("a feed with no CLI release rewrote the pin:\n%s", got)
			}
		})
	}
}

// pinnedFile is a generated pin at pinnedVersion, as tools/bwpin last wrote it.
const pinnedFile = "// Code generated by tools/bwpin. DO NOT EDIT.\n\npackage cli\n\nconst (\n\tbwVersion = \"" + pinnedVersion + "\"\n)\n"

// seenRequest is one request the fixture host answered.
type seenRequest struct {
	path          string
	authorization string
}

// releaseHost answers as the GitHub API and the release host for two CLI
// releases, the pinned one and newerTag with its two archives, and keeps every
// request it answered.
type releaseHost struct {
	server   *httptest.Server
	certFile string
	linuxSum string
	macosSum string
	answered []seenRequest
	mutex    sync.Mutex
}

// serveRelease starts a release host whose feed lists newerTag, published with
// its archives at the given time, and the pinned release long before it.
func serveRelease(t *testing.T, uploaded time.Time) *releaseHost {
	t.Helper()

	linuxName, macosName := "bw-linux-"+newerVersion+".zip", "bw-macos-"+newerVersion+".zip"
	linuxArchive, linuxSum := zipHolding(t, "#!/bin/sh\necho linux\n")
	macosArchive, macosSum := zipHolding(t, "#!/bin/sh\necho macos\n")

	record := releaseRecord(t, newerVersion, uploaded)
	pinned := releaseRecord(t, pinnedVersion, pinnedRelease())

	host := startHost(t, map[string][]byte{
		releasesPath + "?page=1": []byte("[" + record + "," + pinned + "]"),
		recordPath:               []byte(record),
		downloadPrefix + newerTag + "/" + linuxName: linuxArchive,
		downloadPrefix + newerTag + "/" + macosName: macosArchive,
	})
	host.linuxSum, host.macosSum = linuxSum, macosSum

	return host
}

// startHost starts a TLS host that answers routes, keyed by path and, for the
// release listing, page, and writes its certificate where SSL_CERT_FILE can
// name it, so the command trusts that host and no other.
func startHost(t *testing.T, routes map[string][]byte) *releaseHost {
	t.Helper()

	host := &releaseHost{}

	host.server = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		host.mutex.Lock()
		host.answered = append(host.answered, seenRequest{path: request.URL.Path, authorization: request.Header.Get("Authorization")})
		host.mutex.Unlock()

		body, found := routes[request.URL.Path+pageQuery(request)]
		if !found {
			http.NotFound(writer, request)

			return
		}

		if _, err := writer.Write(body); err != nil {
			t.Errorf("release host: write %s: %v", request.URL, err)
		}
	}))
	t.Cleanup(host.server.Close)

	host.certFile = filepath.Join(t.TempDir(), "host.pem")

	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: host.server.Certificate().Raw})
	if err := os.WriteFile(host.certFile, certificate, 0o600); err != nil {
		t.Fatalf("write the host certificate: %v", err)
	}

	return host
}

// releaseRecord renders one CLI release as the GitHub API does, published with
// both archives at the given time.
func releaseRecord(t *testing.T, version string, uploaded time.Time) string {
	t.Helper()

	asset := func(id int, platform string) map[string]any {
		return map[string]any{"id": id, "name": "bw-" + platform + "-" + version + ".zip", "updated_at": uploaded}
	}

	return encode(t, map[string]any{
		"tag_name": "cli-v" + version, "published_at": uploaded, "draft": false, "prerelease": false,
		"assets": []any{asset(1, "linux"), asset(2, "macos")},
	})
}

// pageQuery keys a release listing request by its page, and every other
// request by its path alone.
func pageQuery(request *http.Request) string {
	if request.URL.Path != releasesPath {
		return ""
	}

	return "?page=" + request.URL.Query().Get("page")
}

// seen returns the requests the host answered, in order.
func (h *releaseHost) seen() []seenRequest {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	return slices.Clone(h.answered)
}

// downloads returns the archive paths the host was asked for.
func (h *releaseHost) downloads() []string {
	var paths []string

	for _, seen := range h.seen() {
		if strings.HasPrefix(seen.path, downloadPrefix) {
			paths = append(paths, seen.path)
		}
	}

	return paths
}

// outcome is what one run of the command left behind.
type outcome struct {
	stdout string
	stderr string
	code   int
}

// buildCommand compiles the command into the test's temp dir. The build cache
// makes a repeat compile cheap, and a binary per test keeps parallel tests
// apart.
func buildCommand(t *testing.T) string {
	t.Helper()

	binary := filepath.Join(t.TempDir(), "bwpin")

	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "github.com/chadit/CairnOS/tools/bwpin")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build bwpin: %v\n%s", err, output)
	}

	return binary
}

// hostAccess is the release host a run talks to and the GH_TOKEN it sends
// there, where an empty token unsets it.
type hostAccess struct {
	host  *releaseHost
	token string
}

// runCommand runs the command against access.host from an empty directory, so
// a run that lost -out cannot write into the tree. The -api and -download flags
// point at the host unless args name them again, since the flag package takes
// the last value given.
func runCommand(t *testing.T, binary string, access hostAccess, args ...string) outcome {
	t.Helper()

	var stdout, stderr strings.Builder

	host := access.host
	pointed := append([]string{apiFlag, host.server.URL, downloadFlag, host.server.URL + "/download"}, args...)
	command := exec.CommandContext(t.Context(), binary, pointed...)

	command.Env = append(os.Environ(),
		"SSL_CERT_FILE="+host.certFile, "SSL_CERT_DIR=", "GH_TOKEN="+access.token,
		"HTTPS_PROXY="+offlineProxy, "https_proxy="+offlineProxy, "NO_PROXY=", "no_proxy=")
	command.Dir = t.TempDir()
	command.Stdout = &stdout
	command.Stderr = &stderr

	err := command.Run()

	exited, isExit := errors.AsType[*exec.ExitError](err)
	if err != nil && !isExit {
		t.Fatalf("run bwpin %v: %v", pointed, err)
	}

	var code int
	if isExit {
		code = exited.ExitCode()
	}

	return outcome{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

// zipHolding renders a release archive holding one bw entry with body, and
// returns its bytes with their digest.
func zipHolding(t *testing.T, body string) ([]byte, string) {
	t.Helper()

	var archive bytes.Buffer

	writer := zip.NewWriter(&archive)

	entry, err := writer.Create("bw")
	if err != nil {
		t.Fatalf("add bw to the archive: %v", err)
	}

	if _, err := entry.Write([]byte(body)); err != nil {
		t.Fatalf("write bw into the archive: %v", err)
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("close the archive: %v", err)
	}

	sum := sha256.Sum256(archive.Bytes())

	return archive.Bytes(), hex.EncodeToString(sum[:])
}

// encode renders one fixture document through encoding/json.
func encode(t *testing.T, value any) string {
	t.Helper()

	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode a fixture: %v", err)
	}

	return string(raw)
}

// stagePin writes a pin file with body into the test's temp dir.
func stagePin(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "bwpin_gen.go")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("stage the pin file: %v", err)
	}

	return path
}

// readFile reads a file the case staged or the command wrote.
func readFile(t *testing.T, path string) string {
	t.Helper()

	body, err := os.ReadFile(path) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(body)
}
