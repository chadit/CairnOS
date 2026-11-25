package bwinstall_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/chadit/CairnOS/internal/bwinstall"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/nettest"
)

// The version the fake binary reports, and the shell that reports it. A script
// stands in for the real CLI because the install path only ever runs it with
// --version. olderPin is the binary an earlier pin would have installed.
const (
	fakeVersion = "2026.8.0"
	fakeScript  = "#!/bin/sh\necho " + fakeVersion + "\n"
	olderPin    = "#!/bin/sh\necho 2026.7.0\n"
)

// installPerm is the mode an installed binary carries: runnable by everyone,
// writable only by its owner. entryName is the one file the release archive
// holds, and filePerm the mode a case writes its own plain files with.
const (
	installPerm = 0o755
	entryName   = "bw"
	filePerm    = 0o600
)

// othersMayAccess are the permission bits an owner-only file must not carry.
const othersMayAccess = 0o077

// busyHold is how long the busy case keeps its write handle open. It ends well
// inside the window the probe keeps retrying a busy binary, about 30 ms, which
// is the one internal number this case depends on.
const busyHold = 5 * time.Millisecond

// wrongDigest is a well-formed sha256 that matches nothing.
const wrongDigest = "0000000000000000000000000000000000000000000000000000000000000000"

// abcText and abcDigest are the FIPS 180-2 sample message and its sha256, so a
// digest check compares against a published value instead of a second hash.
const (
	abcText   = "abc"
	abcDigest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
)

// shortBudget is the timeout a case hands a download or a probe it expects to
// stop, and promptlyStopped the longest that stop may take. The gap covers a
// loaded host; the package defaults are minutes, so a lost bound still fails.
const (
	shortBudget     = 200 * time.Millisecond
	promptlyStopped = 10 * time.Second
)

// redirectHopLimit is the standard library's own hop limit, which the install
// promises to keep.
const redirectHopLimit = 10

// errFixtureDial is the cause a failing transport reports, so a case can check
// that the install's error still carries it.
var errFixtureDial = errors.New("connection refused")

// fixtureArchive is the release archive URL a served case downloads, in the
// bw-bit- shape Bitwarden's releases carry from 2026.11.0 on.
const fixtureArchive = bwinstall.ReleaseBase + "/cli-v" + fakeVersion + "/bw-bit-linux-" + fakeVersion + ".zip"

// digestOf hashes one string the way the installer hashes bytes.
func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))

	return hex.EncodeToString(sum[:])
}

// zipEntry is one file a served archive holds. A zero mode stores a regular
// file, which is what every Bitwarden release carries.
type zipEntry struct {
	name    string
	content string
	mode    fs.FileMode
}

// buildZip renders an archive of regular files, and returns the bytes with
// their digest, so a case can serve a body whose checksum it knows.
func buildZip(t *testing.T, entries map[string]string) ([]byte, string) {
	t.Helper()

	files := make([]zipEntry, 0, len(entries))
	for name, content := range entries {
		files = append(files, zipEntry{name: name, content: content})
	}

	return buildZipOf(t, files...)
}

// buildZipOf renders an archive whose entries may carry a mode of their own,
// which is how a case serves a symlink or a device node.
func buildZipOf(t *testing.T, entries ...zipEntry) ([]byte, string) {
	t.Helper()

	var body bytes.Buffer

	archive := zip.NewWriter(&body)

	for _, file := range entries {
		header := &zip.FileHeader{Name: file.name, Method: zip.Deflate}
		if file.mode != 0 {
			header.SetMode(file.mode)
		}

		entry, err := archive.CreateHeader(header)
		if err != nil {
			t.Fatalf("add %s to the archive: %v", file.name, err)
		}

		if _, err := entry.Write([]byte(file.content)); err != nil {
			t.Fatalf("write %s into the archive: %v", file.name, err)
		}
	}

	if err := archive.Close(); err != nil {
		t.Fatalf("close the archive: %v", err)
	}

	digest := sha256.Sum256(body.Bytes())

	return body.Bytes(), hex.EncodeToString(digest[:])
}

// serveBody returns the release URL the installer checks and a client that
// answers it from handler in this process. The fixture transport serves the
// handler whatever the URL says, so nothing reaches GitHub.
func serveBody(handler http.Handler) (string, *http.Client) {
	return fixtureArchive, nettest.Client(handler)
}

// archiveServer serves a fixed body.
func archiveServer(t *testing.T, body []byte) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if _, err := writer.Write(body); err != nil {
			t.Errorf("archive server: write body: %v", err)
		}
	})
}

// refusingClient answers every request with an error status and counts it,
// for a case whose point is that the install sends nothing at all.
func refusingClient() (*http.Client, *atomic.Int64) {
	var requests atomic.Int64

	client := nettest.Client(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(writer, "this case expected no request", http.StatusTeapot)
	}))

	return client, &requests
}

// options builds one install against a served archive. An empty sum takes the
// archive's real digest, and the binary digest always matches the entry, so a
// case states only what it is about.
func options(t *testing.T, entries map[string]string, sum string) *bwinstall.Options {
	t.Helper()

	body, actual := buildZip(t, entries)
	if sum == "" {
		sum = actual
	}

	url, client := serveBody(archiveServer(t, body))

	return &bwinstall.Options{
		Env:           scopedEnv(t),
		URL:           url,
		Client:        client,
		ArchiveSHA256: sum,
		BinarySHA256:  digestOf(entries[entryName]),
		Version:       fakeVersion,
		Dest:          filepath.Join(t.TempDir(), entryName),
	}
}

// The two variables the version probe forwards to its child.
const (
	homeKey = "HOME"
	pathKey = "PATH"
)

// scopedEnv is the environment every install a case runs is handed: this
// process's PATH, so a stand-in script finds sleep and touch, and a home of the
// case's own, so no probe child ever sees the developer's.
func scopedEnv(t *testing.T) environ.Lookup {
	t.Helper()

	return environ.Map(map[string]string{pathKey: os.Getenv(pathKey), homeKey: t.TempDir()})
}

// installPin runs one install of a pin whose binary is script into dest, which
// is how a case starts from what an earlier run of this tool left behind.
func installPin(t *testing.T, dest, script string) {
	t.Helper()

	opts := options(t, map[string]string{entryName: script}, "")
	opts.Dest = dest

	if _, err := bwinstall.Install(t.Context(), opts); err != nil {
		t.Fatalf("install the earlier pin into %s: %v", dest, err)
	}
}

// TestInstallPlacesTheVerifiedBinary is the happy path: both digests match, the
// one entry comes out, and the directory holds only the binary and the digest
// record the README says sits beside it. The download is a temp file there, so
// a stopped cleanup would leave the release zip beside it.
func TestInstallPlacesTheVerifiedBinary(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	if !result.Installed || result.Path != opts.Dest || result.Version != fakeVersion || result.Previous != "" {
		t.Fatalf("result = %+v, want a fresh install of version %s at %s", result, fakeVersion, opts.Dest)
	}

	info, err := os.Stat(opts.Dest)
	if err != nil {
		t.Fatalf("stat the installed binary: %v", err)
	}

	if info.Mode().Perm() != installPerm {
		t.Fatalf("installed mode = %04o, want %04o", info.Mode().Perm(), installPerm)
	}

	assertContents(t, opts.Dest, fakeScript)

	recordBeside(t, opts.Dest)
}

// TestInstallRecordsTheDigestAtTheModeItPromises covers the record itself. It
// sits in a personal bin directory next to the binary it vouches for, so it is
// owner-only like the credentials file, not world-readable like the binary.
func TestInstallRecordsTheDigestAtTheModeItPromises(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")

	if _, err := bwinstall.Install(t.Context(), opts); err != nil {
		t.Fatalf("install: %v", err)
	}

	record := recordBeside(t, opts.Dest)

	info, err := os.Stat(record)
	if err != nil {
		t.Fatalf("stat the digest record: %v", err)
	}

	if mode := info.Mode().Perm(); mode&othersMayAccess != 0 {
		t.Fatalf("record %s is mode %04o, want it closed to every other account", record, mode)
	}
}

// TestInstallReplacesTheBinaryItWroteBefore is the upgrade a host takes on its
// own. The file at the destination is off the pin but an earlier install put
// it there, so --force would be asking the operator to approve replacing its
// own work.
func TestInstallReplacesTheBinaryItWroteBefore(t *testing.T) {
	t.Parallel()

	dest := filepath.Join(t.TempDir(), entryName)
	installPin(t, dest, olderPin)

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Dest = dest

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install over the earlier pin: %v", err)
	}

	if !result.Installed || result.Version != fakeVersion {
		t.Fatalf("result = %+v, want the pinned version installed", result)
	}

	if !strings.EqualFold(result.Previous, digestOf(olderPin)) {
		t.Fatalf("result.Previous = %q, want the digest of the binary it replaced", result.Previous)
	}

	assertContents(t, dest, fakeScript)
}

// TestInstallRefusesABinaryTheRecordDoesNotVouchFor is the other half. An
// earlier install left its record, then something replaced the binary, which
// is the shape a wrapper dropped over a real install takes. The record names
// the earlier pin, not the file that is there, so the refusal has to stand.
func TestInstallRefusesABinaryTheRecordDoesNotVouchFor(t *testing.T) {
	t.Parallel()

	const wrapper = olderPin + "# and then something else\n"

	dest := filepath.Join(t.TempDir(), entryName)
	installPin(t, dest, olderPin)
	stageBinary(t, dest, wrapper)

	client, requests := refusingClient()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Dest = dest
	opts.Client = client

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeExisting)

	if count := requests.Load(); count != 0 {
		t.Fatalf("a refused install sent %d requests, want none", count)
	}

	assertContents(t, dest, wrapper)
}

// TestInstallHonoursARecordAnEarlierBuildLeft is the one case that spells the
// record out. The README's install-bw section promises that a later pin bump
// tells its own previous install from a stranger, and a pin bump ships in a
// newer build, so the record an earlier build wrote is a promise to every host
// that build ran on.
func TestInstallHonoursARecordAnEarlierBuildLeft(t *testing.T) {
	t.Parallel()

	// Builds since commit 517f289 write the record beside the binary under
	// this suffix, holding the lower-case hex digest and a newline.
	const earlierRecordSuffix = ".cairnos-sha256"

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	stageBinary(t, opts.Dest, olderPin)

	earlierRecord := []byte(digestOf(olderPin) + "\n")
	if err := os.WriteFile(opts.Dest+earlierRecordSuffix, earlierRecord, filePerm); err != nil {
		t.Fatalf("stage the record an earlier build left: %v", err)
	}

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install over a binary an earlier build recorded: %v", err)
	}

	if !result.Installed || !strings.EqualFold(result.Previous, digestOf(olderPin)) {
		t.Fatalf("result = %+v, want the pin installed over the digest %s", result, digestOf(olderPin))
	}
}

// TestInstallRecordsAMatchingBinarySoTheNextPinCanReplaceIt covers hosts that
// predate the record. A re-run over a binary already at the pin is the one
// chance to write a record for it, and without one the next pin bump would
// refuse that binary as a stranger.
func TestInstallRecordsAMatchingBinarySoTheNextPinCanReplaceIt(t *testing.T) {
	t.Parallel()

	const newerPin = "#!/bin/sh\necho 2026.9.0\n"

	dest := filepath.Join(t.TempDir(), entryName)
	stageBinary(t, dest, fakeScript)

	client, _ := refusingClient()

	current := options(t, map[string]string{entryName: fakeScript}, "")
	current.Dest = dest
	current.Client = client

	if _, err := bwinstall.Install(t.Context(), current); err != nil {
		t.Fatalf("re-run over the pinned binary: %v", err)
	}

	next := options(t, map[string]string{entryName: newerPin}, "")
	next.Dest = dest

	result, err := bwinstall.Install(t.Context(), next)
	if err != nil {
		t.Fatalf("the next pin refused the binary the re-run vouched for: %v", err)
	}

	if !result.Installed || !strings.EqualFold(result.Previous, digestOf(fakeScript)) {
		t.Fatalf("result = %+v, want the next pin installed over the digest %s", result, digestOf(fakeScript))
	}
}

// TestInstallRefusesAChecksumMismatch is the case the whole package exists for:
// a body that is not the pinned artifact must not reach the disk, whatever it
// claims to be.
func TestInstallRefusesAChecksumMismatch(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, wrongDigest)

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeChecksum)

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallRefusesABinaryThatIsNotThePinnedOne covers the second digest: the
// archive is the published one, and what came out of it is not what this build
// pinned.
func TestInstallRefusesABinaryThatIsNotThePinnedOne(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.BinarySHA256 = wrongDigest

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeChecksum)

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallAcceptsDigestsInUpperCase covers a pin written in capital hex.
// Both digests are compared without regard to case, on the way in and on the
// re-run that finds the binary already in place.
func TestInstallAcceptsDigestsInUpperCase(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.ArchiveSHA256 = strings.ToUpper(opts.ArchiveSHA256)
	opts.BinarySHA256 = strings.ToUpper(opts.BinarySHA256)

	if result, err := bwinstall.Install(t.Context(), opts); err != nil || !result.Installed {
		t.Fatalf("install with upper-case digests = %+v, %v, want an install", result, err)
	}

	client, requests := refusingClient()
	opts.Client = client

	if result, err := bwinstall.Install(t.Context(), opts); err != nil || result.Installed {
		t.Fatalf("re-run with upper-case digests = %+v, %v, want the binary left in place", result, err)
	}

	if count := requests.Load(); count != 0 {
		t.Fatalf("the re-run sent %d requests, want none", count)
	}
}

// TestInstallRefusesAnArchiveWithATraversalEntry covers the shape that would
// write outside the install directory. The entry is refused for the same reason
// any other unexpected name is: the pinned release holds one file called bw.
func TestInstallRefusesAnArchiveWithATraversalEntry(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{"../../bw": fakeScript}, "")

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeArchive)

	assertNothingLeftBehind(t, opts.Dest)

	escaped := filepath.Join(filepath.Dir(opts.Dest), "..", "..", entryName)
	if _, statErr := os.Stat(escaped); statErr == nil {
		t.Fatalf("the traversal entry was written to %s", escaped)
	}
}

// TestInstallRefusesAnEntryThatIsNotARegularFile covers a bw entry stored as
// something other than a file. Written out as a regular file it would hold the
// link target or the device's bytes, so it is refused before anything lands.
func TestInstallRefusesAnEntryThatIsNotARegularFile(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string
		mode    fs.FileMode
	}{
		{name: "a symlink to a file outside the directory", content: "/etc/passwd", mode: fs.ModeSymlink | 0o777},
		{name: "a device node", content: fakeScript, mode: fs.ModeDevice | 0o644},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			body, sum := buildZipOf(t, zipEntry{name: entryName, content: testCase.content, mode: testCase.mode})
			url, client := serveBody(archiveServer(t, body))

			opts := &bwinstall.Options{
				Env:           scopedEnv(t),
				URL:           url,
				Client:        client,
				ArchiveSHA256: sum,
				BinarySHA256:  digestOf(testCase.content),
				Version:       fakeVersion,
				Dest:          filepath.Join(t.TempDir(), entryName),
			}

			_, err := bwinstall.Install(t.Context(), opts)
			assertCode(t, err, bwinstall.CodeArchive)

			assertNothingLeftBehind(t, opts.Dest)
		})
	}
}

// TestInstallTakesOnlyTheBinaryOutOfTheArchive covers an archive carrying more
// than bw. The binary is installed and the other entry is never written, so a
// release that grows a second file cannot drop it into a bin directory. The
// record is the only other file the directory may hold.
func TestInstallTakesOnlyTheBinaryOutOfTheArchive(t *testing.T) {
	t.Parallel()

	const extra = "extra"

	opts := options(t, map[string]string{entryName: fakeScript, extra: "not part of the pin\n"}, "")

	if result, err := bwinstall.Install(t.Context(), opts); err != nil || !result.Installed {
		t.Fatalf("install = %+v, %v, want the binary installed", result, err)
	}

	if record := recordBeside(t, opts.Dest); filepath.Base(record) == extra {
		t.Fatalf("the archive's %s entry was written beside the binary", extra)
	}
}

// TestInstallRefusesABodyThatIsNotAZip covers a body whose digest matches the
// pin but which does not open as an archive, which is what a pin generated
// over the wrong asset looks like.
func TestInstallRefusesABodyThatIsNotAZip(t *testing.T) {
	t.Parallel()

	const body = "not an archive"

	url, client := serveBody(archiveServer(t, []byte(body)))

	opts := &bwinstall.Options{
		Env:           scopedEnv(t),
		URL:           url,
		Client:        client,
		ArchiveSHA256: digestOf(body),
		BinarySHA256:  wrongDigest,
		Version:       fakeVersion,
		Dest:          filepath.Join(t.TempDir(), entryName),
	}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeArchive)

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallRefusesAnOversizedDownload pins the cap that stops a redirected or
// hostile response from writing until the disk fills. The body is plain bytes
// that match no digest, so only the size check reports a download failure.
func TestInstallRefusesAnOversizedDownload(t *testing.T) {
	t.Parallel()

	url, client := serveBody(archiveServer(t, bytes.Repeat([]byte("a"), 4096)))

	opts := &bwinstall.Options{
		Env:             scopedEnv(t),
		URL:             url,
		Client:          client,
		ArchiveSHA256:   wrongDigest,
		BinarySHA256:    wrongDigest,
		Version:         fakeVersion,
		Dest:            filepath.Join(t.TempDir(), entryName),
		MaxArchiveBytes: 512,
	}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeDownload)

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallRefusesAnOversizedEntry pins the other cap. The archive is small
// and both digests match, so only the decompressed size can stop this, which
// is the zip-bomb shape. The empty directory also proves the binary is
// assembled elsewhere and renamed in.
func TestInstallRefusesAnOversizedEntry(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: strings.Repeat("a", 8192)}, "")
	opts.MaxBinaryBytes = 512

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeInstall)

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallRefusesANonOKResponse covers a release host answering with an
// error page. Without the status check the body would flow into the digest
// comparison and fail there, which reports the wrong problem.
func TestInstallRefusesANonOKResponse(t *testing.T) {
	t.Parallel()

	url, client := serveBody(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "gone", http.StatusInternalServerError)
	}))

	opts := &bwinstall.Options{
		Env:           scopedEnv(t),
		URL:           url,
		Client:        client,
		ArchiveSHA256: wrongDigest,
		BinarySHA256:  wrongDigest,
		Version:       fakeVersion,
		Dest:          filepath.Join(t.TempDir(), entryName),
	}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeDownload)

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallReportsAFetchThatNeverReachedTheHost covers a dial failure. It is
// reported as a download failure that still carries the transport's cause, so
// a caller can tell a refused connection from a timeout.
func TestInstallReportsAFetchThatNeverReachedTheHost(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Client = &http.Client{Transport: nettest.Unreachable(errFixtureDial)}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeDownload)

	if !errors.Is(err, errFixtureDial) {
		t.Fatalf("the error %v does not carry the transport's cause", err)
	}

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallGivesUpOnADownloadPastItsTimeout covers a release host that takes
// the request and never answers. The handler holds the response until the
// request is abandoned, so only the download timeout ends the wait.
func TestInstallGivesUpOnADownloadPastItsTimeout(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Timeout = shortBudget
	opts.Client = nettest.Client(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))

	started := time.Now()

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeDownload)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the error %v does not report the deadline", err)
	}

	if elapsed := time.Since(started); elapsed > promptlyStopped {
		t.Fatalf("the download ran for %s with a %s timeout", elapsed, shortBudget)
	}

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallRefusesARedirectOutOfHTTPS covers a release host that sends the
// download to plain http. The guard has to hold for an injected client too,
// since that is the only client a caller can hand in. Nothing is requested
// over http and nothing is installed.
func TestInstallRefusesARedirectOutOfHTTPS(t *testing.T) {
	t.Parallel()

	body, sum := buildZip(t, map[string]string{entryName: fakeScript})
	plain := "http://" + strings.TrimPrefix(fixtureArchive, "https://")

	var plainRequests atomic.Int64

	opts := &bwinstall.Options{
		Env: scopedEnv(t),
		URL: fixtureArchive,
		Client: nettest.Client(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Scheme == "https" {
				http.Redirect(writer, request, plain, http.StatusFound)

				return
			}

			plainRequests.Add(1)

			if _, err := writer.Write(body); err != nil {
				t.Errorf("archive server: write body: %v", err)
			}
		})),
		ArchiveSHA256: sum,
		BinarySHA256:  digestOf(fakeScript),
		Version:       fakeVersion,
		Dest:          filepath.Join(t.TempDir(), entryName),
	}

	_, err := bwinstall.Install(t.Context(), opts)

	if codes := codesIn(err); !slices.Equal(codes, []string{bwinstall.CodeDownload, bwinstall.CodeSource}) {
		t.Fatalf("error codes = %v, want the download failing on the source refusal: %v", codes, err)
	}

	if count := plainRequests.Load(); count != 0 {
		t.Fatalf("the install followed the redirect to %s %d times, want none", plain, count)
	}

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallStopsAnEndlessRedirect covers a host that redirects the download
// back to itself. The guard replaces the standard library's redirect policy, so
// it has to keep that policy's hop limit or the loop runs until the timeout.
func TestInstallStopsAnEndlessRedirect(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Timeout = promptlyStopped
	opts.Client = nettest.Client(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		http.Redirect(writer, request, fixtureArchive, http.StatusFound)
	}))

	_, err := bwinstall.Install(t.Context(), opts)

	if codes := codesIn(err); !slices.Equal(codes, []string{bwinstall.CodeDownload, bwinstall.CodeDownload}) {
		t.Fatalf("error codes = %v, want the download failing on the hop limit: %v", codes, err)
	}

	if count := requests.Load(); count > redirectHopLimit {
		t.Fatalf("the install sent %d requests, want at most %d", count, redirectHopLimit)
	}

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallDownloadsTheRecordedArchive covers the path the pin drives: the
// install fetches exactly the archive URL it was given, which the CLI builds
// from the archive name the pin recorded.
func TestInstallDownloadsTheRecordedArchive(t *testing.T) {
	t.Parallel()

	body, sum := buildZip(t, map[string]string{entryName: fakeScript})

	var (
		mutex     sync.Mutex
		requested []string
	)

	_, client := serveBody(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()

		requested = append(requested, request.URL.String())

		mutex.Unlock()

		if _, err := writer.Write(body); err != nil {
			t.Errorf("archive server: write body: %v", err)
		}
	}))

	opts := &bwinstall.Options{
		Env:           scopedEnv(t),
		URL:           fixtureArchive,
		Client:        client,
		ArchiveSHA256: sum,
		BinarySHA256:  digestOf(fakeScript),
		Version:       fakeVersion,
		Dest:          filepath.Join(t.TempDir(), entryName),
	}

	if _, err := bwinstall.Install(t.Context(), opts); err != nil {
		t.Fatalf("install: %v", err)
	}

	mutex.Lock()
	defer mutex.Unlock()

	if len(requested) != 1 || requested[0] != fixtureArchive {
		t.Fatalf("install fetched %v, want only %s", requested, fixtureArchive)
	}
}

// TestInstallRefusesASourceOutsideTheReleases covers a pin edited by hand or a
// new caller: anything but a zip in a cli-v release of bitwarden/clients is
// refused before a request goes out. Two cases carry a real release URL inside
// a longer one, or spell the host with another character where its dot goes.
func TestInstallRefusesASourceOutsideTheReleases(t *testing.T) {
	t.Parallel()

	for _, source := range []string{
		"https://github.com/bitwarden/clients/releases/download/cli-v2026.11.0/../../../evil/bw.zip",
		"https://github.com/bitwarden/clients/releases/download/web-v2026.11.0/bw-bit-linux-2026.11.0.zip",
		"https://github.com/bitwarden/clients/releases/download/cli-v2026.11.0/bw-bit-linux-2026.11.0.tar.gz",
		"https://github.com/bitwarden/clients/releases/download/cli-v2026.11.0/bw.zip?token=x",
		"https://github.com/someone/clients/releases/download/cli-v2026.11.0/bw-bit-linux-2026.11.0.zip",
		"https://objects.example.com/bitwarden/clients/releases/download/cli-v2026.11.0/bw.zip",
		"http://github.com/bitwarden/clients/releases/download/cli-v2026.11.0/bw-bit-linux-2026.11.0.zip",
		"https://github.com/bitwarden/clients/releases/download/cli-v2026.11.0/x?y.zip",
		"https://github.com/bitwarden/clients/releases/download/cli-v2026.11.0/x#.zip",
		"https://github.com/bitwarden/clients/releases/download/cli-v2026.11.0/..%2F..%2Fx.zip",
		"https://evil.example/https://github.com/bitwarden/clients/releases/download/cli-v1.0/bw.zip",
		"https://githubXcom/bitwarden/clients/releases/download/cli-v1.0/bw.zip",
	} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()

			client, requests := refusingClient()

			opts := options(t, map[string]string{entryName: fakeScript}, "")
			opts.Client = client
			opts.URL = source

			_, err := bwinstall.Install(t.Context(), opts)
			assertCode(t, err, bwinstall.CodeSource)

			if count := requests.Load(); count != 0 {
				t.Fatalf("a refused source was fetched %d times, want none", count)
			}
		})
	}
}

// TestInstallStopsAProbeThatHangs pins the probe's timeout. A bw that never
// answers --version would otherwise hold the install open with nothing on
// screen.
func TestInstallStopsAProbeThatHangs(t *testing.T) {
	t.Parallel()

	const sleeper = "#!/bin/sh\nsleep 120\n"

	opts := options(t, map[string]string{entryName: sleeper}, "")
	opts.ProbeTimeout = 200 * time.Millisecond

	started := time.Now()

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeVersion)

	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("the probe ran for %s, so its timeout is not bounding it", elapsed)
	}
}

// TestInstallLeavesTheProbeWithoutVaultCredentials covers the child's
// environment. `secrets pull` can read the vault API key and master password
// from the environment serve runs under, and a version probe has no business
// seeing either. The staged fake echoes the marker, so its output says what it
// got.
func TestInstallLeavesTheProbeWithoutVaultCredentials(t *testing.T) {
	t.Parallel()

	const marker = "BW_PROBE_MARKER"

	reporter := "#!/bin/sh\necho \"${" + marker + ":-" + fakeVersion + "}\"\n"

	opts := options(t, map[string]string{entryName: reporter}, "")
	opts.Env = environ.Map(map[string]string{
		pathKey: os.Getenv(pathKey),
		homeKey: t.TempDir(),
		marker:  "should-not-reach-the-child",
	})

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	if result.Version != fakeVersion {
		t.Fatalf("the probe passed %s through to the child: %q", marker, result.Version)
	}
}

// TestInstallRunsItsProbeInTheOptionsEnvironment covers where the version probe
// takes its HOME and PATH from. The stand-in prints both, and what it printed
// is the version the install reports, so the case reads what the child saw.
func TestInstallRunsItsProbeInTheOptionsEnvironment(t *testing.T) {
	t.Parallel()

	const reporter = "#!/bin/sh\necho \"$HOME $PATH\"\n"

	home, path := t.TempDir(), t.TempDir()

	opts := options(t, map[string]string{entryName: reporter}, "")
	opts.Env = environ.Map(map[string]string{homeKey: home, pathKey: path})

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	if want := home + " " + path; result.Version != want {
		t.Fatalf("the probe saw %q, want the options' HOME and PATH %q", result.Version, want)
	}
}

// TestInstallLeavesAMatchingBinaryAlone keeps a re-run cheap by hashing the
// file rather than asking it what it is. Nothing is downloaded.
func TestInstallLeavesAMatchingBinaryAlone(t *testing.T) {
	t.Parallel()

	client, requests := refusingClient()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Client = client
	stageBinary(t, opts.Dest, fakeScript)

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	if result.Installed || result.Path != opts.Dest || result.Version != fakeVersion {
		t.Fatalf("result = %+v, want version %s left in place at %s", result, fakeVersion, opts.Dest)
	}

	if count := requests.Load(); count != 0 {
		t.Fatalf("a re-run over the pinned binary sent %d requests, want none", count)
	}
}

// TestInstallWarnsWhenItCannotRecordAMatchingBinary covers the record failing
// on a re-run. Nothing was downloaded and the binary is the pinned one, so the
// run succeeds and says, as a warning, which record it could not write.
func TestInstallWarnsWhenItCannotRecordAMatchingBinary(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	client, _ := refusingClient()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Client = client
	opts.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	stageBinary(t, opts.Dest, fakeScript)
	blocked := blockRecord(t, opts.Dest)

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil || result.Installed {
		t.Fatalf("install = %+v, %v, want the binary left in place without an error", result, err)
	}

	if !loggedWarning(t, &logs, blocked) {
		t.Fatalf("no warning names %s:\n%s", blocked, logs.String())
	}
}

// TestInstallFailsWhenItCannotRecordAFreshBinary is the other side of that
// rule. After a download, a missing record would make the next pin bump refuse
// this binary, so the install reports the failure instead of a success.
func TestInstallFailsWhenItCannotRecordAFreshBinary(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	blockRecord(t, opts.Dest)

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeInstall)
}

// TestInstallRefusesAnImpostorThatPrintsTheRightVersion is the reason the skip
// hashes the file. A wrapper that answers --version with the pinned string and
// forwards everything else would otherwise be left in place forever, holding
// the vault API key and the master password every time the CLI runs.
func TestInstallRefusesAnImpostorThatPrintsTheRightVersion(t *testing.T) {
	t.Parallel()

	const impostor = fakeScript + "# and then something else\n"

	client, requests := refusingClient()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Client = client
	stageBinary(t, opts.Dest, impostor)

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeExisting)

	if count := requests.Load(); count != 0 {
		t.Fatalf("a refused install sent %d requests, want none", count)
	}

	assertContents(t, opts.Dest, impostor)
}

// TestInstallRefusesADestinationItCannotHash covers a destination that exists
// and cannot be read as a file. Without a digest there is no telling what it
// is, so the install stops rather than replacing it.
func TestInstallRefusesADestinationItCannotHash(t *testing.T) {
	t.Parallel()

	client, requests := refusingClient()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Client = client

	if err := os.Mkdir(opts.Dest, 0o700); err != nil {
		t.Fatalf("stage a directory at the destination: %v", err)
	}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeChecksum)

	if count := requests.Load(); count != 0 {
		t.Fatalf("a refused install sent %d requests, want none", count)
	}
}

// TestInstallReplacesOnForce is what --force is for: the operator said to take
// the pinned release over whatever is there.
func TestInstallReplacesOnForce(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Force = true

	stageBinary(t, opts.Dest, "#!/bin/sh\necho 2020.1.0\n")

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	if !result.Installed || result.Version != fakeVersion {
		t.Fatalf("result = %+v, want the pinned version installed", result)
	}

	assertContents(t, opts.Dest, fakeScript)
}

// TestInstallCreatesAMissingBinDir covers a host with no personal bin directory
// yet. The install makes it, and makes it so no other account can write it.
func TestInstallCreatesAMissingBinDir(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Dest = filepath.Join(t.TempDir(), "home", ".local", "bin", entryName)

	if result, err := bwinstall.Install(t.Context(), opts); err != nil || !result.Installed {
		t.Fatalf("install = %+v, %v, want an install into the new directory", result, err)
	}

	info, err := os.Stat(filepath.Dir(opts.Dest))
	if err != nil {
		t.Fatalf("stat the created directory: %v", err)
	}

	if mode := info.Mode().Perm(); mode&0o022 != 0 {
		t.Fatalf("the created directory is mode %04o, which another account can write", mode)
	}
}

// TestInstallReportsABinDirItCannotCreate covers a destination whose parent is
// a regular file, so the directory cannot be made. Nothing is downloaded.
func TestInstallReportsABinDirItCannotCreate(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("file"), filePerm); err != nil {
		t.Fatalf("stage a file where the directory goes: %v", err)
	}

	client, requests := refusingClient()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Client = client
	opts.Dest = filepath.Join(blocker, "bin", entryName)

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeInstall)

	if count := requests.Load(); count != 0 {
		t.Fatalf("an install with no directory sent %d requests, want none", count)
	}
}

// TestInstallRefusesAWorldWritableBinDir covers the directory the binary lands
// in. Verifying the artifact at install time proves nothing if anyone else can
// swap it afterwards.
func TestInstallRefusesAWorldWritableBinDir(t *testing.T) {
	t.Parallel()

	client, requests := refusingClient()

	opts := options(t, map[string]string{entryName: fakeScript}, "")
	opts.Client = client

	dir := filepath.Dir(opts.Dest)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatalf("loosen the install directory: %v", err)
	}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeBinDir)

	if count := requests.Load(); count != 0 {
		t.Fatalf("a refused directory still led to %d requests, want none", count)
	}
}

// TestInstallRefusesAGroupWritableBinDirOfASharedGroup covers the group bit
// outside the user-private-group layout. A group with other members is another
// account that could swap the binary, so the exception does not reach it.
func TestInstallRefusesAGroupWritableBinDirOfASharedGroup(t *testing.T) {
	t.Parallel()

	opts := options(t, map[string]string{entryName: fakeScript}, "")

	dir := filepath.Dir(opts.Dest)
	requireSharedGroup(t, dir)

	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatalf("open the install directory to its group: %v", err)
	}

	_, err := bwinstall.Install(t.Context(), opts)
	assertCode(t, err, bwinstall.CodeBinDir)

	assertNothingLeftBehind(t, opts.Dest)
}

// TestInstallAcceptsAUserPrivateGroupBinDir covers the stock Ubuntu layout.
// ~/.local/bin arrives as 0775 owned by a group named after the account and
// holding only that account, so refusing the group bit there would fail the
// install on every default host while protecting nothing.
func TestInstallAcceptsAUserPrivateGroupBinDir(t *testing.T) {
	t.Parallel()

	requirePrivateGroup(t)

	opts := options(t, map[string]string{entryName: fakeScript}, "")

	dir := filepath.Dir(opts.Dest)
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatalf("set the install directory to the stock bin-dir mode: %v", err)
	}

	result, err := bwinstall.Install(t.Context(), opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	if !result.Installed {
		t.Fatalf("install wrote nothing into %s, want the pinned binary", dir)
	}
}

// TestProbeVersionReportsWhatTheBinaryPrints is the probe's happy path: the
// answer to --version comes back without its trailing newline.
func TestProbeVersionReportsWhatTheBinaryPrints(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), entryName)
	stageBinary(t, path, fakeScript)

	version, err := bwinstall.ProbeVersion(t.Context(), scopedEnv(t), path, promptlyStopped)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}

	if version != fakeVersion {
		t.Fatalf("probe = %q, want %q", version, fakeVersion)
	}
}

// TestProbeVersionReportsABinaryThatCannotAnswer covers the two ways a probe
// fails at once: nothing at the path, and a binary that exits with an error.
// Each is a version failure that still carries what the process reported.
func TestProbeVersionReportsABinaryThatCannotAnswer(t *testing.T) {
	t.Parallel()

	const failingExit = 3

	cases := []struct {
		carriesCause func(error) bool
		name         string
		script       string
	}{
		{
			name:         "no file at the path",
			carriesCause: func(err error) bool { return errors.Is(err, fs.ErrNotExist) },
		},
		{
			name:   "a binary that exits with status 3",
			script: "#!/bin/sh\nexit " + strconv.Itoa(failingExit) + "\n",
			carriesCause: func(err error) bool {
				exit, isExit := errors.AsType[*exec.ExitError](err)

				return isExit && exit.ExitCode() == failingExit
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), entryName)
			if testCase.script != "" {
				stageBinary(t, path, testCase.script)
			}

			_, err := bwinstall.ProbeVersion(t.Context(), scopedEnv(t), path, promptlyStopped)
			assertCode(t, err, bwinstall.CodeVersion)

			if !testCase.carriesCause(err) {
				t.Fatalf("the error %v does not carry what the process reported", err)
			}
		})
	}
}

// TestProbeVersionRunsInTheEnvironmentItIsGiven covers where the probe child
// takes its HOME and PATH from. The stand-in prints both, so the answer is what
// the child saw, and neither comes from this process's own environment.
func TestProbeVersionRunsInTheEnvironmentItIsGiven(t *testing.T) {
	t.Parallel()

	home, path := t.TempDir(), t.TempDir()
	binary := filepath.Join(t.TempDir(), entryName)
	stageBinary(t, binary, "#!/bin/sh\necho \"$HOME $PATH\"\n")

	seen, err := bwinstall.ProbeVersion(t.Context(), environ.Map(map[string]string{homeKey: home, pathKey: path}),
		binary, promptlyStopped)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}

	if want := home + " " + path; seen != want {
		t.Fatalf("the probe child saw %q, want the given HOME and PATH %q", seen, want)
	}
}

// TestProbeVersionStopsABinaryThatNeverAnswers pins the probe's own timeout.
// The script execs into sleep, so the process the timeout kills is the one
// holding the output open.
func TestProbeVersionStopsABinaryThatNeverAnswers(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), entryName)
	stageBinary(t, path, "#!/bin/sh\nexec sleep 120\n")

	started := time.Now()

	_, err := bwinstall.ProbeVersion(t.Context(), scopedEnv(t), path, shortBudget)
	assertCode(t, err, bwinstall.CodeVersion)

	if elapsed := time.Since(started); elapsed > promptlyStopped {
		t.Fatalf("the probe ran for %s with a %s timeout", elapsed, shortBudget)
	}
}

// TestProbeVersionRetriesABusyBinary covers a binary held open for writing for
// a moment, which is what a concurrent fork does to the file this tool just
// wrote (Go issue 22315). Linux refuses to run such a file, so the probe has to
// keep trying until the handle closes. macOS runs it anyway, so there the case
// passes without any retry.
func TestProbeVersionRetriesABusyBinary(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), entryName)
	stageBinary(t, path, fakeScript)

	writer, err := os.OpenFile(path, os.O_WRONLY, installPerm) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("hold the staged binary open for writing: %v", err)
	}

	release := sync.OnceFunc(func() { _ = writer.Close() })
	t.Cleanup(release)

	timer := time.AfterFunc(busyHold, release)

	t.Cleanup(func() { timer.Stop() })

	version, err := bwinstall.ProbeVersion(t.Context(), scopedEnv(t), path, promptlyStopped)
	if err != nil {
		t.Fatalf("probe of a binary busy for %s: %v", busyHold, err)
	}

	if version != fakeVersion {
		t.Fatalf("probe = %q, want %q", version, fakeVersion)
	}
}

// TestFileDigestHashesTheFile checks the digest against the published sample,
// which is the value the vault commands compare a host bw against.
func TestFileDigestHashesTheFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sample")
	if err := os.WriteFile(path, []byte(abcText), filePerm); err != nil {
		t.Fatalf("stage the sample: %v", err)
	}

	digest, err := bwinstall.FileDigest(path)
	if err != nil {
		t.Fatalf("hash the sample: %v", err)
	}

	if digest != abcDigest {
		t.Fatalf("digest = %s, want %s", digest, abcDigest)
	}
}

// TestFileDigestReportsAFileItCannotRead covers a path with nothing there and a
// path that is a directory. Each is a checksum failure, and the missing file
// still reads as fs.ErrNotExist to a caller that asks.
func TestFileDigestReportsAFileItCannotRead(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "absent")

	_, err := bwinstall.FileDigest(missing)
	assertCode(t, err, bwinstall.CodeChecksum)

	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the error for %s does not carry fs.ErrNotExist: %v", missing, err)
	}

	_, err = bwinstall.FileDigest(t.TempDir())
	assertCode(t, err, bwinstall.CodeChecksum)
}

// TestEntryDigestHashesTheStream checks a stream against the same published
// sample, since tools/bwpin's generated pin depends on the two agreeing.
func TestEntryDigestHashesTheStream(t *testing.T) {
	t.Parallel()

	digest, err := bwinstall.EntryDigest(strings.NewReader(abcText))
	if err != nil {
		t.Fatalf("hash the sample: %v", err)
	}

	if digest != abcDigest {
		t.Fatalf("digest = %s, want %s", digest, abcDigest)
	}
}

// TestEntryDigestReportsAFailedRead covers a stream that breaks part way. The
// failure is a checksum failure that still carries the reader's own error.
func TestEntryDigestReportsAFailedRead(t *testing.T) {
	t.Parallel()

	_, err := bwinstall.EntryDigest(iotest.ErrReader(errFixtureDial))
	assertCode(t, err, bwinstall.CodeChecksum)

	if !errors.Is(err, errFixtureDial) {
		t.Fatalf("the error %v does not carry the reader's error", err)
	}
}

// requirePrivateGroup skips unless the account running the test sits in the
// user-private-group layout the acceptance case is about. CI accounts vary: a
// runner whose primary group is shared, such as a user in "staff" or "users",
// is a directory the installer is supposed to keep refusing.
func requirePrivateGroup(t *testing.T) {
	t.Helper()

	current, err := user.Current()
	if err != nil {
		t.Skipf("cannot read the current account: %v", err)
	}

	group, err := user.LookupGroupId(current.Gid)
	if err != nil {
		t.Skipf("cannot read group %s: %v", current.Gid, err)
	}

	if group.Name != current.Username {
		t.Skipf("account %q has primary group %q, so this host has no user-private group",
			current.Username, group.Name)
	}
}

// requireSharedGroup skips unless the directory's group is something other
// than the account's own private group, which is the layout the refusal case
// is about. macOS gives a new directory its parent's group, often "staff".
func requireSharedGroup(t *testing.T, dir string) {
	t.Helper()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}

	stat, isUnix := info.Sys().(*syscall.Stat_t)
	if !isUnix {
		t.Skipf("%s reports no Unix owner", dir)
	}

	current, err := user.Current()
	if err != nil {
		t.Skipf("cannot read the current account: %v", err)
	}

	group, err := user.LookupGroupId(strconv.FormatUint(uint64(stat.Gid), 10))
	if err != nil {
		t.Skipf("cannot read group %d: %v", stat.Gid, err)
	}

	if group.Name == current.Username {
		t.Skipf("%s belongs to the private group %q", dir, group.Name)
	}
}

// assertCode proves the failure carries the canonical code a caller branches
// on. The codes are the package's contract; the wording around them is not.
func assertCode(t *testing.T, err error, want string) {
	t.Helper()

	structured, isStructured := errors.AsType[*cairnerr.Error](err)
	if !isStructured {
		t.Fatalf("error %v carries no code, want %s", err, want)
	}

	if structured.Code != want {
		t.Fatalf("error code = %s, want %s: %v", structured.Code, want, err)
	}
}

// codesIn lists the code of each cairnerr.Error in the chain, outermost first.
// A redirect refusal reaches the caller inside the download failure, through
// the HTTP client's own wrapper.
func codesIn(err error) []string {
	var codes []string

	for {
		structured, found := errors.AsType[*cairnerr.Error](err)
		if !found {
			return codes
		}

		codes = append(codes, structured.Code)
		err = structured.Unwrap()
	}
}

// loggedWarning reports whether a JSON log holds a warning with path among its
// values.
func loggedWarning(t *testing.T, logs *bytes.Buffer, path string) bool {
	t.Helper()

	for line := range strings.Lines(logs.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse the log line %q: %v", line, err)
		}

		if record[slog.LevelKey] == slog.LevelWarn.String() && slices.Contains(slices.Collect(maps.Values(record)), any(path)) {
			return true
		}
	}

	return false
}

// recordBeside returns the path of the one file an install left beside dest
// other than the binary. The README promises a digest record beside the
// binary, not its name, so a case finds it this way instead of spelling it.
func recordBeside(t *testing.T, dest string) string {
	t.Helper()

	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatalf("read the install directory: %v", err)
	}

	others := slices.DeleteFunc(entryNamesOf(entries), func(name string) bool { return name == filepath.Base(dest) })
	if len(others) != 1 {
		t.Fatalf("beside %s the install left %v, want only its digest record", dest, others)
	}

	return filepath.Join(filepath.Dir(dest), others[0])
}

// blockRecord puts a directory where an install would write the digest record
// for dest, and returns that path. The name comes from an install into another
// directory, since nothing promises what the record is called.
func blockRecord(t *testing.T, dest string) string {
	t.Helper()

	scratch := filepath.Join(t.TempDir(), filepath.Base(dest))
	installPin(t, scratch, fakeScript)

	blocked := filepath.Join(filepath.Dir(dest), filepath.Base(recordBeside(t, scratch)))
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatalf("stage a directory where the record goes: %v", err)
	}

	return blocked
}

// stageBinary puts a runnable stand-in at the destination.
func stageBinary(t *testing.T, path, script string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(script), installPerm); err != nil {
		t.Fatalf("stage a binary at %s: %v", path, err)
	}
}

// assertContents proves the file at path holds exactly want.
func assertContents(t *testing.T, path, want string) {
	t.Helper()

	body, err := os.ReadFile(path) // #nosec G304 -- the path is built by the test
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	if string(body) != want {
		t.Fatalf("%s holds %q, want %q", path, string(body), want)
	}
}

// assertNothingLeftBehind proves a refused install wrote neither the binary nor
// a temp file next to it.
func assertNothingLeftBehind(t *testing.T, dest string) {
	t.Helper()

	if _, err := os.Stat(dest); err == nil {
		t.Fatalf("a refused install wrote %s", dest)
	}

	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatalf("read the install directory: %v", err)
	}

	if len(entries) != 0 {
		t.Fatalf("a refused install left %v behind", entryNamesOf(entries))
	}
}

// entryNamesOf renders a directory listing for a failure message.
func entryNamesOf(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}
