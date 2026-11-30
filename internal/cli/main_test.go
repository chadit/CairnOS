package cli_test

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"
	"golang.org/x/net/http/httpproxy"

	"github.com/chadit/CairnOS/internal/bwinstall"
	"github.com/chadit/CairnOS/internal/cli"
)

// cairnosName is the name a case links this test binary under to run it as
// the real command, in a process of its own with a terminal it controls.
const cairnosName = "cairnos"

// TestMain first cuts the process off from every host but this machine, which
// covers the bw and cairnos children too. It then dispatches on the launch
// name, because the bw client scrubs its child's environment: `bw` runs the
// fake and `cairnos` the command as cmd/cairnos does.
//
// Otherwise it hashes the test binary, isolates git and sweeps for leaks.
func TestMain(m *testing.M) {
	blockNetwork()

	// A re-executed child has no *testing.T to take a context from, so its
	// root context starts here, the way main's does.
	ctx := context.Background()

	switch filepath.Base(os.Args[0]) {
	case bwFakeName:
		os.Exit(runFakeBW(ctx, os.Args[1:]))
	case cairnosName:
		os.Exit(runAsCairnos(ctx, os.Args[1:]))
	}

	shareTestBinaryDigest()
	isolateGitConfig()
	goleak.VerifyTestMain(m)
}

// testBinaryDigestEnv carries the test binary's SHA-256 from TestMain to the
// cases. Nearly every case needs it, and hashing tens of megabytes per case
// would cost more than the cases themselves.
const testBinaryDigestEnv = "CLI_TEST_BINARY_SHA256"

// shareTestBinaryDigest hashes the binary running this suite and publishes the
// digest through testBinaryDigestEnv, the way isolateGitConfig hands its
// settings to every case.
func shareTestBinaryDigest() {
	self, err := os.Executable()
	if err != nil {
		panic("locate the test binary: " + err.Error())
	}

	digest, err := bwinstall.FileDigest(self)
	if err != nil {
		panic("hash the test binary: " + err.Error())
	}

	err = os.Setenv(testBinaryDigestEnv, digest)
	if err != nil {
		panic("set " + testBinaryDigestEnv + ": " + err.Error())
	}
}

// runAsCairnos is cmd/cairnos's main: the same signal trap around the same
// App, so a case driving it sees what an operator would, except that every
// Bitwarden install is refused instead of reaching the real installer.
func runAsCairnos(ctx context.Context, args []string) int {
	ctx, stop := cli.StopContext(ctx)
	defer stop()

	return cli.New(os.Stdout, os.Stderr).WithBitwardenInstaller(refuseInstall).Run(ctx, args)
}

// blockNetwork replaces http.DefaultTransport with a clone that sends every
// request for a host off this machine to the closed proxy at closedProxyAddr,
// which refuses it. net/http's proxy variables cannot do this: the MCP SDK
// reads them during package initialization, before TestMain runs, and net/http
// keeps that first answer. httpproxy sends localhost and loopback hosts
// direct, so httptest servers still answer.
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

// isolateGitConfig keeps the developer's git settings out of the git commands
// the code under test runs in its temp clones; the fixtures already do this per
// call. With core.fsmonitor on, the update loop's `git status` starts a detached
// daemon in the clone, still writing under .git when t.TempDir removes the
// tree, which fails the test with "directory not empty".
func isolateGitConfig() {
	for _, key := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
		if err := os.Setenv(key, os.DevNull); err != nil {
			panic("set " + key + ": " + err.Error())
		}
	}
}
