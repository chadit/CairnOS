package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/bwinstall"
	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/environ"
)

// errNoInstallExpected is what the default stand-in installer answers. Every
// App a case builds starts with it, so a case that reaches the install without
// asking for one fails on this error instead of reaching the real installer.
var errNoInstallExpected = errors.New("this case expected no Bitwarden install")

// refuseInstall is the installer every App a case builds starts with.
func refuseInstall(context.Context, *bwinstall.Options) (bwinstall.Result, error) {
	return bwinstall.Result{}, errNoInstallExpected
}

// fakeInstaller stands in for bwinstall.Install, so no case downloads or runs a
// real release. It records every call and fails the case unless an install
// carries the pin pinnedApp staged. refusal makes it fail, current makes it report the binary already in
// place, and otherwise it places a stand-in bw serving fields under settings.
type fakeInstaller struct {
	t        *testing.T
	refusal  error
	fields   map[string]string
	calls    []bwinstall.Options
	settings bwFakeSettings
	current  bool
}

// newFakeInstaller is a fake that installs a working stand-in reporting the
// pinned version and serving both fields.
func newFakeInstaller(t *testing.T) *fakeInstaller {
	t.Helper()

	return &fakeInstaller{
		t:        t,
		fields:   bothFields(),
		settings: bwFakeSettings{Version: cli.PinnedBitwardenVersion()},
	}
}

// install is the function the App calls in place of bwinstall.Install.
func (f *fakeInstaller) install(_ context.Context, opts *bwinstall.Options) (bwinstall.Result, error) {
	f.t.Helper()

	f.calls = append(f.calls, *opts)

	// pinnedApp stages nonReleaseSource and this test binary's digest, and the
	// stand-in placed below is a link to this test binary, so its digest is the
	// one the pin has to name.
	if opts.URL != nonReleaseSource {
		f.t.Errorf("the install asks for %s, want the staged pin's %s", opts.URL, nonReleaseSource)
	}

	if want := testBinaryDigest(f.t); opts.BinarySHA256 != want {
		f.t.Errorf("the install expects binary sha256 %q, want the stand-in's %s", opts.BinarySHA256, want)
	}

	if f.refusal != nil {
		return bwinstall.Result{}, f.refusal
	}

	if f.current {
		return bwinstall.Result{Path: opts.Dest, Version: f.settings.Version}, nil
	}

	if filepath.Base(opts.Dest) != bwFakeName {
		f.t.Errorf("the install destination %s is not named %s", opts.Dest, bwFakeName)
	}

	// A reinstall replaces what is there, the way the real installer renames
	// over it.
	if err := os.Remove(opts.Dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.t.Fatalf("clear %s for the stand-in: %v", opts.Dest, err)
	}

	stageFakeBWAt(f.t, filepath.Dir(opts.Dest), f.fields, f.settings)

	return bwinstall.Result{Path: opts.Dest, Version: f.settings.Version, Installed: true}, nil
}

// runWithInstaller drives one invocation like runEnvCLI, with installs going to
// installer instead of being refused.
func runWithInstaller(t *testing.T, installer *fakeInstaller, env map[string]string, args ...string) (int, string, string) {
	t.Helper()

	return runWithInstallAs(t, installer.install, normalUID, env, args...)
}

// runWithInstallAs is runWithInstaller run as the effective uid given, which
// is how a case drives a root run without the suite being root.
func runWithInstallAs(
	t *testing.T,
	install func(context.Context, *bwinstall.Options) (bwinstall.Result, error),
	uid int,
	env map[string]string,
	args ...string,
) (int, string, string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	// An empty stdin keeps a command that prompts off the developer's terminal.
	code := pinnedApp(t, &stdout, &stderr, testBinaryDigest(t)).
		WithBitwardenInstaller(install).
		WithEffectiveUID(uid).
		WithStdin(strings.NewReader("")).
		WithEnv(environ.Map(privateHome(t, env))).
		Run(t.Context(), args)

	return code, stdout.String(), stderr.String()
}

// only returns the one install the case expected, failing when there was not
// exactly one.
func (f *fakeInstaller) only() bwinstall.Options {
	f.t.Helper()

	if len(f.calls) != 1 {
		f.t.Fatalf("the command asked for %d installs, want one", len(f.calls))
	}

	return f.calls[0]
}
