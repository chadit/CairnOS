package cli_test

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"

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
// Otherwise it isolates git from the developer's config and sweeps for leaks.
func TestMain(m *testing.M) {
	blockNetwork()

	switch filepath.Base(os.Args[0]) {
	case bwFakeName:
		os.Exit(runFakeBW(os.Args[1:]))
	case cairnosName:
		os.Exit(runAsCairnos(os.Args[1:]))
	}

	isolateGitConfig()
	goleak.VerifyTestMain(m)
}

// runAsCairnos is cmd/cairnos's main: the same signal trap around the same
// App, so a case driving it sees what an operator would, except that every
// Bitwarden install is refused instead of reaching the real installer.
func runAsCairnos(args []string) int {
	ctx, stop := cli.StopContext(context.Background()) //nolint:contextbackground // the re-executed child has no *testing.T to take t.Context() from
	defer stop()

	return cli.New(os.Stdout, os.Stderr).WithBitwardenInstaller(refuseInstall).Run(ctx, args)
}

// closedProxy is a proxy address nothing listens on.
var closedProxy = &url.URL{Scheme: "http", Host: "127.0.0.1:1"} //nolint:gochecknoglobals // a fixed address the one transport TestMain installs reads

// blockNetwork replaces http.DefaultTransport with a clone that sends every
// request for a host off this machine to closedProxy, which refuses it.
// net/http's proxy variables cannot do this: the MCP SDK reads them during
// package initialization, before TestMain runs, and net/http keeps that first
// answer. Loopback hosts go direct, so httptest servers still answer.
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
