package main_test

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/chadit/CairnOS/internal/symlinktest"
)

// offlineProxy is a loopback port nothing listens on. A run sent there fails
// at once on any request, which is how a case stands in for a network that
// cannot be reached. Go ignores a proxy variable it cannot parse, so the
// address has to be a real one.
const offlineProxy = "http://127.0.0.1:1"

// The subcommands the cases run.
const (
	checkCommand = "check"
	npmCommand   = "npm"
	planCommand  = "plan"
)

// The cutoff the cases pass, and the go line their graphs carry.
const (
	cutoffFlag  = "-cutoff"
	cutoffValue = "2026-11-20T00:00:00Z"
	goFlag      = "-go"
	goLine      = "1.27.2"
)

// The module the plan and check cases move, and the proxy paths of its
// versions' .info.
const (
	tagged     = "example.com/tagged"
	taggedV110 = "/" + tagged + "/@v/v1.1.0.info"
	taggedV120 = "/" + tagged + "/@v/v1.2.0.info"
	raisedV130 = "/example.com/raised/@v/v1.3.0.info"
)

// The toolchain list path, and the release past goLine the plan case offers.
const (
	toolchainList = "/golang.org/toolchain/@v/list"
	go1272        = "v0.0.1-go1.27.2.linux-amd64"
	go1273        = "v0.0.1-go1.27.3.linux-amd64"
)

// The graphs the check cases read: one before a run, and after it, tagged
// moved to v1.1.0 or v1.2.0, or a module new to the graph added.
const (
	mainRecord  = `{"Path":"example.com/main","Main":true,"GoVersion":"1.27.2"}` + "\n"
	graphBefore = mainRecord + `{"Path":"example.com/tagged","Version":"v1.0.0"}` + "\n"
	graphMoved  = mainRecord + `{"Path":"example.com/tagged","Version":"v1.1.0"}` + "\n"
	graphRaised = mainRecord + `{"Path":"example.com/tagged","Version":"v1.2.0"}` + "\n"
	graphAdded  = graphBefore + `{"Path":"example.com/raised","Version":"v1.3.0"}` + "\n"
)

// The package.json bodies the npm cases read.
const (
	noDependencies = `{"dependencies": {}, "devDependencies": {}}`
	pinnedExact    = `{"dependencies": {"left": "1.0.0"}}`
	pinnedRange    = `{"dependencies": {"left": "^1.0.0"}}`
)

// notJSON is a body no JSON decoder reads past its second byte.
const notJSON = "{]"

// oldTime is ten days before cutoffValue, and youngTime a day after it.
func oldTime() time.Time   { return time.Date(2026, time.November, 10, 0, 0, 0, 0, time.UTC) }
func youngTime() time.Time { return time.Date(2026, time.November, 21, 0, 0, 0, 0, time.UTC) }

// TestMain sweeps for goroutines a case left behind: the upstream fixture
// serves and tunnels on goroutines of its own, and each run of the command
// copies its output on more.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// TestPlanPrintsTheMovesTheRuleAllows covers plan end to end: the records on
// stdin, a newest tag too young so the one before it is taken, the go line
// raised to an old release, and one tab-separated line per move, sorted by
// name.
func TestPlanPrintsTheMovesTheRuleAllows(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	network := serveUpstream(t, map[string]reply{
		proxyHost + taggedV120:    infoReply("v1.2.0", youngTime()),
		proxyHost + taggedV110:    infoReply("v1.1.0", oldTime()),
		proxyHost + toolchainList: {body: go1272 + "\n" + go1273 + "\n"},
		proxyHost + "/golang.org/toolchain/@v/" + go1273 + ".info": infoReply(go1273, oldTime()),
	})

	records := `{"Path":"example.com/tagged","Version":"v1.0.0","Versions":["v1.0.0","v1.1.0","v1.2.0"],"Update":{"Version":"v1.2.0"}}`

	ran := runCommand(t, binary, runInput{network: network, stdin: records}, planCommand, cutoffFlag, cutoffValue, goFlag, goLine)
	if ran.code != 0 {
		t.Fatalf("plan exited %d, want 0; stderr:\n%s", ran.code, ran.stderr)
	}

	want := tagged + "\tv1.0.0\tv1.1.0\t2026-11-10T00:00:00Z\n" + "go\t1.27.2\t1.27.3\t2026-11-10T00:00:00Z\n"
	if ran.stdout != want {
		t.Fatalf("plan printed %q, want %q", ran.stdout, want)
	}
}

// TestNPMPrintsTheMovesTheRuleAllows covers npm end to end: the package.json
// file named on the command line, the registry's publish times, and one
// tab-separated line per move.
func TestNPMPrintsTheMovesTheRuleAllows(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	network := serveUpstream(t, map[string]reply{
		registryHost + "/left": packageReply(t, "1.1.0", map[string]time.Time{"1.0.0": oldTime(), "1.1.0": oldTime()}),
	})
	manifest := writeFile(t, t.TempDir(), "package.json", pinnedExact)

	ran := runCommand(t, binary, runInput{network: network}, npmCommand, cutoffFlag, cutoffValue, manifest)
	if ran.code != 0 {
		t.Fatalf("npm exited %d, want 0; stderr:\n%s", ran.code, ran.stderr)
	}

	if want := "left\t1.0.0\t1.1.0\t2026-11-10T00:00:00Z\n"; ran.stdout != want {
		t.Fatalf("npm printed %q, want %q", ran.stdout, want)
	}
}

// TestCheckExitStatusTellsAYoungVersionFromAFailure covers the three answers
// update-deps.sh reads from check: 0 when every changed version is old
// enough, 3 when the final graph holds a version the rule refuses, and 1 when
// the check could not finish. A refused version is one too young or with no
// release date, whether resolution raised it or added its module.
func TestCheckExitStatusTellsAYoungVersionFromAFailure(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	dir := t.TempDir()
	before := writeFile(t, dir, "before.json", graphBefore)

	for _, checked := range []struct {
		replies map[string]reply
		name    string
		after   string
		code    int
	}{
		{
			name: "every changed version old enough", after: graphMoved, code: 0,
			replies: map[string]reply{proxyHost + taggedV110: infoReply("v1.1.0", oldTime())},
		},
		{
			name: "a version resolution raised, committed after the cutoff", after: graphRaised, code: 3,
			replies: map[string]reply{proxyHost + taggedV120: infoReply("v1.2.0", youngTime())},
		},
		{
			name: "a module new to the graph, committed after the cutoff", after: graphAdded, code: 3,
			replies: map[string]reply{proxyHost + raisedV130: infoReply("v1.3.0", youngTime())},
		},
		{name: "a changed version with no release date", after: graphRaised, code: 3, replies: map[string]reply{}},
		{
			name: "a changed version whose .info answers 503", after: graphMoved, code: 1,
			replies: map[string]reply{proxyHost + taggedV110: {status: http.StatusServiceUnavailable}},
		},
	} {
		t.Run(checked.name, func(t *testing.T) {
			t.Parallel()

			after := writeFile(t, t.TempDir(), "after.json", checked.after)

			ran := runCommand(t, binary, runInput{network: serveUpstream(t, checked.replies)},
				checkCommand, cutoffFlag, cutoffValue, before, after)
			if ran.code != checked.code || ran.stdout != "" {
				t.Fatalf("check exited %d and printed %q, want %d and nothing; stderr:\n%s",
					ran.code, ran.stdout, checked.code, ran.stderr)
			}
		})
	}
}

// TestCommandSucceedsWithNothingToLookUp covers the runs that need no server:
// a check over a graph that did not change, and an npm plan over a
// package.json with nothing pinned. Each exits 0 offline and prints no move.
func TestCommandSucceedsWithNothingToLookUp(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	dir := t.TempDir()
	graph := writeFile(t, dir, "graph.json", graphBefore)
	manifest := writeFile(t, dir, "package.json", noDependencies)

	for _, quiet := range []struct {
		name string
		args []string
	}{
		{name: "check over a graph that did not change", args: []string{checkCommand, cutoffFlag, cutoffValue, graph, graph}},
		{name: "npm over a package.json with nothing pinned", args: []string{npmCommand, cutoffFlag, cutoffValue, manifest}},
	} {
		t.Run(quiet.name, func(t *testing.T) {
			t.Parallel()

			ran := runCommand(t, binary, runInput{network: offline()}, quiet.args...)
			if ran.code != 0 || ran.stdout != "" {
				t.Fatalf("%v exited %d and printed %q, want 0 and nothing; stderr:\n%s",
					quiet.args, ran.code, ran.stdout, ran.stderr)
			}
		})
	}
}

// TestCommandExitsOneOnAnyFailureButAYoungVersion covers every failure that is
// not a refused version: a command line the tool does not understand, a
// missing or malformed -cutoff, an input that will not read, and a server that
// cannot be reached. Each exits 1, prints no move, and says why on stderr.
// The rest reach an upstream where they would otherwise succeed.
func TestCommandExitsOneOnAnyFailureButAYoungVersion(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	dir := t.TempDir()
	before := writeFile(t, dir, "before.json", graphBefore)
	moved := writeFile(t, dir, "moved.json", graphMoved)
	broken := writeFile(t, dir, "broken.json", notJSON)
	quiet := writeFile(t, dir, "quiet.json", noDependencies)
	exact := writeFile(t, dir, "exact.json", pinnedExact)
	ranged := writeFile(t, dir, "range.json", pinnedRange)
	missing := filepath.Join(dir, "missing.json")

	for _, failing := range []struct {
		name    string
		stdin   string
		args    []string
		offline bool
	}{
		{name: "no command"},
		{name: "a command the tool does not have", args: []string{"bogus", cutoffFlag, cutoffValue}},
		{name: "plan without -cutoff", args: []string{planCommand, goFlag, goLine}},
		{name: "npm without -cutoff", args: []string{npmCommand, quiet}},
		{name: "check without -cutoff", args: []string{checkCommand, before, before}},
		{name: "a -cutoff that is not RFC 3339", args: []string{checkCommand, cutoffFlag, "yesterday", before, before}},
		{name: "a flag the tool does not have", args: []string{checkCommand, cutoffFlag, cutoffValue, "-bogus", before, before}},
		{name: "plan with an argument", args: []string{planCommand, cutoffFlag, cutoffValue, goFlag, goLine, before}},
		{name: "npm with no package.json", args: []string{npmCommand, cutoffFlag, cutoffValue}},
		{name: "npm with two package.json files", args: []string{npmCommand, cutoffFlag, cutoffValue, quiet, quiet}},
		{name: "check with one graph", args: []string{checkCommand, cutoffFlag, cutoffValue, before}},
		{name: "check with three graphs", args: []string{checkCommand, cutoffFlag, cutoffValue, before, before, before}},
		{name: "check over a graph that does not parse", args: []string{checkCommand, cutoffFlag, cutoffValue, before, broken}},
		{name: "check over a graph file that is not there", args: []string{checkCommand, cutoffFlag, cutoffValue, missing, before}},
		{name: "check that cannot reach the proxy", offline: true, args: []string{checkCommand, cutoffFlag, cutoffValue, before, moved}},
		{name: "npm over a package.json that is not there", args: []string{npmCommand, cutoffFlag, cutoffValue, missing}},
		{name: "npm over a range", args: []string{npmCommand, cutoffFlag, cutoffValue, ranged}},
		{name: "npm that cannot reach the registry", offline: true, args: []string{npmCommand, cutoffFlag, cutoffValue, exact}},
		{name: "plan over a go line that is not a release", args: []string{planCommand, cutoffFlag, cutoffValue, goFlag, "1.27"}},
		{name: "plan over records that do not parse", stdin: notJSON, args: []string{planCommand, cutoffFlag, cutoffValue, goFlag, goLine}},
		{name: "plan that cannot reach the proxy", offline: true, args: []string{planCommand, cutoffFlag, cutoffValue, goFlag, goLine}},
	} {
		t.Run(failing.name, func(t *testing.T) {
			t.Parallel()

			network := offline()
			if !failing.offline {
				network = serveUpstream(t, map[string]reply{proxyHost + toolchainList: {body: go1272 + "\n"}})
			}

			ran := runCommand(t, binary, runInput{network: network, stdin: failing.stdin}, failing.args...)
			if ran.code != 1 {
				t.Fatalf("%v exited %d, want 1; stderr:\n%s", failing.args, ran.code, ran.stderr)
			}

			if ran.stdout != "" || ran.stderr == "" {
				t.Fatalf("%v printed %q and reported %q, want no output and a reason on stderr",
					failing.args, ran.stdout, ran.stderr)
			}
		})
	}
}

// TestCommandRefusesAnInputLinkThatLeadsOutOfItsDirectory covers the inputs
// named on the command line: each is read only from its own directory, so a
// link to a file elsewhere exits 1 and says why, where the same file named
// directly would pass offline.
func TestCommandRefusesAnInputLinkThatLeadsOutOfItsDirectory(t *testing.T) {
	t.Parallel()

	binary := buildCommand(t)
	elsewhere := t.TempDir()
	graph := writeFile(t, elsewhere, "graph.json", graphBefore)
	manifest := writeFile(t, elsewhere, "package.json", noDependencies)

	dir := t.TempDir()
	graphLink := filepath.Join(dir, "graph.json")
	manifestLink := filepath.Join(dir, "package.json")

	symlinktest.Link(t, graph, graphLink)
	symlinktest.Link(t, manifest, manifestLink)

	for _, linked := range []struct {
		name string
		args []string
	}{
		{name: "check over a linked graph", args: []string{checkCommand, cutoffFlag, cutoffValue, graphLink, graph}},
		{name: "npm over a linked package.json", args: []string{npmCommand, cutoffFlag, cutoffValue, manifestLink}},
	} {
		t.Run(linked.name, func(t *testing.T) {
			t.Parallel()

			ran := runCommand(t, binary, runInput{network: offline()}, linked.args...)
			if ran.code != 1 || ran.stdout != "" || !strings.Contains(ran.stderr, "symlink") {
				t.Fatalf("%v exited %d, printed %q and reported %q, want 1, no output and a reason naming the symlink",
					linked.args, ran.code, ran.stdout, ran.stderr)
			}
		})
	}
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

	binary := filepath.Join(t.TempDir(), "releaseage")

	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "github.com/chadit/CairnOS/tools/releaseage")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build releaseage: %v\n%s", err, output)
	}

	return binary
}

// offline is the environment of a run whose network cannot be reached.
func offline() []string {
	return proxiedThrough(offlineProxy)
}

// runInput is what a run reads besides its args: its stdin, and the network
// entries added to its environment.
type runInput struct {
	stdin   string
	network []string
}

// runCommand runs the command from an empty directory with input and args, and
// fails the case only when the command could not be started.
func runCommand(t *testing.T, binary string, input runInput, args ...string) outcome {
	t.Helper()

	var stdout, stderr strings.Builder

	command := exec.CommandContext(t.Context(), binary, args...)

	command.Env = append(os.Environ(), input.network...)
	command.Dir = t.TempDir()
	command.Stdin = strings.NewReader(input.stdin)
	command.Stdout = &stdout
	command.Stderr = &stderr

	err := command.Run()

	exited, isExit := errors.AsType[*exec.ExitError](err)
	if err != nil && !isExit {
		t.Fatalf("run releaseage %v: %v", args, err)
	}

	var code int
	if isExit {
		code = exited.ExitCode()
	}

	return outcome{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

// writeFile writes one input file into dir and returns its path.
func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}

	return path
}
