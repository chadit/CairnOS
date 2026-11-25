package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/chadit/CairnOS/internal/bitwarden"
	"github.com/chadit/CairnOS/internal/bwinstall"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/environ"
)

// CodeBitwardenCLIPath marks a [secrets.bitwarden] cli_path that names
// something this account cannot run. It stops the command rather than falling
// through, because a binary the operator chose and cannot reach is a setup
// mistake to fix, not a gap the pinned copy should hide.
const CodeBitwardenCLIPath = "cli.bitwarden_cli_path"

// bwToolsDir is the directory under the CairnOS home that holds the pinned
// copy, and bwToolsDirPerm keeps it to its owner. That binary runs with the
// vault credentials, so another account being able to swap it would undo the
// digest check that put it there.
const (
	bwToolsDir     = "tools"
	bwToolsDirPerm = 0o700
)

// The reasons a resolution reports, so one log line says why this bw and not
// the other one.
const (
	bwReasonHostCurrent        = "the host CLI is at or past the pinned version"
	bwReasonNoHost             = "no bw on the host"
	bwReasonHostOlder          = "the host CLI is older than the pinned version"
	bwReasonHostUnread         = "the host CLI did not report a readable version"
	bwReasonHostFailed         = "the host CLI could not reach the vault"
	bwReasonConfigured         = "the CLI cli_path names is at or past the pinned version"
	bwReasonConfiguredFailed   = "the CLI cli_path names could not reach the vault"
	bwReasonUnpinned           = "no release is pinned for " + runtime.GOOS
	bwReasonUnpinnedConfigured = "no release is pinned for " + runtime.GOOS + " and no bw is on PATH, so the CLI cli_path names runs"
)

// unknownVersion stands in when a binary is used without its version being
// read, which is only the unpinned-platform path.
const unknownVersion = "unknown"

// bwChoice is the Bitwarden CLI one command runs: where it is, what version it
// reports, and why it was picked over the alternative.
type bwChoice struct {
	path    string
	version string
	reason  string

	// pinned marks the copy CairnOS installed and verified itself. It is the
	// end of the line: a failure through it has no second binary to try.
	pinned bool
}

// PinnedBitwardenVersion is the Bitwarden CLI release this build carries the
// digests for. A host CLI at or past it is used as it is, and anything behind
// it falls back to this release.
func PinnedBitwardenVersion() string {
	return bwVersion
}

// bwPinnedPath is where the pinned copy lives under home, which pinnedToolsHome
// picks: the CairnOS home, or the system folder on a root run. It is keyed by
// version so a pin bump installs beside the old one, and named bw because the
// binary reads its own argv0.
func bwPinnedPath(home string) string {
	return filepath.Join(home, bwToolsDir, bwBinary, bwVersion, bwBinary)
}

// pinnedToolsHome is the folder the pinned copy is kept and run under. A
// restricted run uses the root-owned system folder instead of the CairnOS
// home, because the account that controls the home could swap a copy kept
// there between the hash check and a start, and root would run its program.
func (a *App) pinnedToolsHome(opts pullOptions) string {
	if opts.restricted {
		return a.systemDir
	}

	return opts.dir
}

// readVaultItem opens the vault and returns the item, through whichever bw the
// host, the config and the pin decide on. A host or configured CLI that turns
// out to be unusable is retried once through the pinned copy, so a broken or
// unreachable CLI costs a moment rather than a failed deploy.
func (a *App) readVaultItem(
	ctx context.Context, opts pullOptions, creds bitwarden.Credentials, itemName string,
) (bitwarden.Item, error) {
	choice, err := a.resolveBitwarden(ctx, opts)
	if err != nil {
		return bitwarden.Item{}, err
	}

	item, err := a.readThrough(ctx, choice, creds, itemName)
	if err == nil {
		return item, nil
	}

	if choice.pinned || !bitwarden.Unusable(err) {
		return bitwarden.Item{}, err
	}

	pinned, found := a.pinnedAfterFailure(ctx, opts, choice, err)
	if !found {
		return bitwarden.Item{}, err
	}

	return a.readThrough(ctx, pinned, creds, itemName)
}

// pinnedAfterFailure returns the pinned copy to retry through, after the host
// or configured CLI failed in a way that says the binary is the problem. A
// pinned copy that cannot be had is reported as not found, which leaves the
// first failure as the one the operator reads, since that is the binary they
// have to act on.
func (a *App) pinnedAfterFailure(ctx context.Context, opts pullOptions, failed bwChoice, cause error) (bwChoice, bool) {
	a.logger.Warn("the Bitwarden CLI could not reach the vault; trying the pinned copy",
		"path", failed.path, "error", cause)

	reason := bwReasonHostFailed
	if failed.reason == bwReasonConfigured {
		reason = bwReasonConfiguredFailed
	}

	choice, err := a.pinnedBitwarden(ctx, a.pinnedToolsHome(opts), reason)
	if err != nil {
		a.logger.Warn("the pinned Bitwarden CLI is not available", "error", err)

		return bwChoice{}, false
	}

	return choice, true
}

// readThrough records which binary is about to run and runs it. Every vault
// call goes through here, so a deploy log always says which bw answered and
// why that one.
func (a *App) readThrough(
	ctx context.Context, choice bwChoice, creds bitwarden.Credentials, itemName string,
) (bitwarden.Item, error) {
	a.logger.Info("using the Bitwarden CLI",
		"path", choice.path, "version", choice.version, "reason", choice.reason)

	client := &bitwarden.Client{
		Binary: choice.path,
		Logger: a.logger,
		Env:    a.envLookup(),
		Clock:  a.bwClock,
	}

	item, err := client.Read(ctx, creds, itemName)
	if err != nil {
		return bitwarden.Item{}, fmt.Errorf("read the vault: %w", err)
	}

	return item, nil
}

// resolveBitwarden picks the Bitwarden CLI a vault command runs. A bw the host
// already has wins when it is at least the pinned version, since the operator
// maintains it. Next comes the bw cli_path names, under the same rule and never
// for a root run. Anything else falls back to the copy CairnOS installs and
// verifies itself.
func (a *App) resolveBitwarden(ctx context.Context, opts pullOptions) (bwChoice, error) {
	if _, err := a.bwPin(runtime.GOOS); err != nil {
		return a.unpinnedBitwarden(ctx, opts, err)
	}

	choice, usable := a.hostBitwarden(ctx)
	if usable {
		return choice, nil
	}

	configured, found, err := a.configuredBitwarden(ctx, opts)
	if err != nil {
		return bwChoice{}, err
	}

	if found {
		return configured, nil
	}

	return a.pinnedBitwarden(ctx, a.pinnedToolsHome(opts), choice.reason)
}

// hostBitwarden reads the version of the bw the host already has and decides
// whether CairnOS can use it. The three false cases carry the reason the pinned
// copy is logged under: no binary, a version that does not parse, and a version
// behind the pin.
func (a *App) hostBitwarden(ctx context.Context) (bwChoice, bool) {
	binary, err := lookBitwardenBinary(a.envLookup())
	if err != nil {
		return bwChoice{reason: bwReasonNoHost}, false
	}

	version, err := a.probeAgainstPin(ctx, binary)
	if errors.Is(err, errBWVersionOlder) {
		return bwChoice{reason: bwReasonHostOlder}, false
	}

	if err != nil {
		a.logger.Debug("the bw on the host has no usable version", "path", binary, "error", err)

		return bwChoice{reason: bwReasonHostUnread}, false
	}

	return bwChoice{path: binary, version: version, reason: bwReasonHostCurrent}, true
}

// configuredBitwarden returns the bw cli_path names when the key is set and
// that binary passes the pin rule. Nothing at the path, or a binary that is old
// or unreadable, gets one warning and the lookup goes on, since the pinned copy
// can still be used. A path this account cannot run is the error that stops
// the command.
func (a *App) configuredBitwarden(ctx context.Context, opts pullOptions) (bwChoice, bool, error) {
	if a.restrictedSkipsCLIPath(opts) {
		return bwChoice{}, false, nil
	}

	binary, set, err := configuredCLIPath(opts)
	if !set {
		return bwChoice{}, false, nil
	}

	var version string
	if err == nil {
		version, err = a.probeAgainstPin(ctx, binary)
		if refused := startRefused(binary, err); refused != nil {
			err = refused
		}
	}

	if cliPathMisconfigured(err) {
		return bwChoice{}, false, err
	}

	if err != nil {
		a.logger.Warn("skipping the Bitwarden CLI cli_path names", "path", binary, "error", err)

		return bwChoice{}, false, nil
	}

	return bwChoice{path: binary, version: version, reason: bwReasonConfigured}, true, nil
}

// configuredCLIPath resolves [secrets.bitwarden] cli_path the way
// credentials_file resolves and checks only that it names a file that is not
// a directory and, outside Windows, has any execute bit set. It reports whether
// the key is set. A failure comes back with the path, so the warning or the
// refusal can name it.
func configuredCLIPath(opts pullOptions) (string, bool, error) {
	written := cliPathOf(opts)
	if written == "" {
		return "", false, nil
	}

	path, err := resolveHomePath(opts.dir, written, opts.lookup)
	if err != nil {
		return written, true, err
	}

	if _, err := environ.LookPath(opts.lookup, path); err != nil {
		return path, true, unrunnableCLIPath(path, err)
	}

	return path, true, nil
}

// cliPathOf is cli_path as the config wrote it, empty when the key is unset.
func cliPathOf(opts pullOptions) string {
	if opts.cfg == nil || opts.cfg.Secrets.Bitwarden == nil {
		return ""
	}

	return opts.cfg.Secrets.Bitwarden.CLIPath
}

// restrictedSkipsCLIPath reports whether a restricted run passes cli_path
// over, warning once when the key is set. The account that controls the home
// wrote the config, so a cli_path it chose would otherwise run its own program
// as root with the master password.
func (a *App) restrictedSkipsCLIPath(opts pullOptions) bool {
	if !opts.restricted || cliPathOf(opts) == "" {
		return false
	}

	a.logger.Warn(restrictedKeyWarning, "key", "cli_path")

	return true
}

// unrunnableCLIPath says why the check refused path. Nothing there, a missing
// file or a parent that is a file, is a gap the next step can fill. Anything
// else, a directory, a file with no execute bit, or a path this account may not
// stat, is the operator's misconfiguration.
func unrunnableCLIPath(path string, lookErr error) error {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("check cli_path: %w", lookErr)
	}

	if err != nil {
		return cliPathRefusal(path, err)
	}

	if info.IsDir() {
		return cliPathRefusal(path, errCLIPathIsDir)
	}

	return cliPathRefusal(path, errCLIPathNotExecutable)
}

// startRefused turns a --version start the system refused into the
// misconfiguration it is: a permission error, which a file only another
// account may run reaches past environ.LookPath's any-bit check, or an exec
// format error. Any other failure, a missing #! interpreter included since it
// reads like a file that has gone, is nil and stays a warning.
func startRefused(path string, probeErr error) error {
	if !errors.Is(probeErr, fs.ErrPermission) && !errors.Is(probeErr, syscall.ENOEXEC) {
		return nil
	}

	// The start's own error says what was refused; the layers wrapped around
	// it only repeat the path.
	if pathErr, isPath := errors.AsType[*fs.PathError](probeErr); isPath {
		return cliPathRefusal(path, pathErr)
	}

	return cliPathRefusal(path, probeErr)
}

// cliPathRefusal is the error that stops a command over cli_path, naming the
// key and the path the operator has to fix.
func cliPathRefusal(path string, cause error) error {
	return cairnerr.Wrapf(cause, CodeBitwardenCLIPath,
		"[secrets.bitwarden] cli_path %s cannot be run by this account: %v", path, cause)
}

// cliPathMisconfigured reports whether err is a cliPathRefusal.
func cliPathMisconfigured(err error) bool {
	refusal, ok := errors.AsType[*cairnerr.Error](err)

	return ok && refusal.Code == CodeBitwardenCLIPath
}

// probeAgainstPin asks binary for its version, inside the App's environment,
// and holds it to the pin: errBWVersionUnread when there is no answer or one
// that does not compare, errBWVersionOlder when it is behind.
func (a *App) probeAgainstPin(ctx context.Context, binary string) (string, error) {
	version, err := bwinstall.ProbeVersion(ctx, a.envLookup(), binary, 0)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errBWVersionUnread, err)
	}

	order, ordered := compareBWVersion(version, bwVersion)
	if !ordered {
		return "", fmt.Errorf("%w: %q", errBWVersionUnread, version)
	}

	if order < 0 {
		return "", fmt.Errorf("%w: %s", errBWVersionOlder, version)
	}

	return version, nil
}

// pinnedBitwarden returns the copy CairnOS keeps in its own directory,
// installing it when it is missing and fetching it again when the file there
// does not hash to the pin. Nothing here reads or writes anything on PATH.
func (a *App) pinnedBitwarden(ctx context.Context, home, reason string) (bwChoice, error) {
	pin, err := a.bwPin(runtime.GOOS)
	if err != nil {
		return bwChoice{}, err
	}

	dest := bwPinnedPath(home)

	dir := filepath.Dir(dest)
	if prepErr := prepareToolsDir(dir); prepErr != nil {
		return bwChoice{}, prepErr
	}

	if matchesPin(dest, pin.binarySum) {
		return bwChoice{path: dest, version: bwVersion, reason: reason, pinned: true}, nil
	}

	result, err := a.installBitwarden(ctx, dir, true)
	if err != nil {
		return bwChoice{}, err
	}

	return bwChoice{path: result.Path, version: result.Version, reason: reason, pinned: true}, nil
}

// matchesPin reports whether the file CairnOS installed is still the pinned
// release. It hashes the file rather than asking the binary, because one that
// prints the right version is no evidence of what it does with a master
// password.
func matchesPin(dest, want string) bool {
	digest, err := bwinstall.FileDigest(dest)
	if err != nil {
		return false
	}

	return strings.EqualFold(digest, want)
}

// unpinnedBitwarden accepts the operator's own bw on a platform this build pins
// nothing for: the one on PATH, and failing that the one cli_path names. There
// is no digest and no version to compare against there, and refusing a working
// command over it would leave nothing to get past.
func (a *App) unpinnedBitwarden(ctx context.Context, opts pullOptions, cause error) (bwChoice, error) {
	if !errors.Is(cause, errNoPinnedBitwarden) {
		return bwChoice{}, cause
	}

	binary, reason, err := a.unpinnedCandidate(opts)
	if err != nil {
		return bwChoice{}, err
	}

	version, err := bwinstall.ProbeVersion(ctx, a.envLookup(), binary, 0)
	if refused := startRefused(binary, err); refused != nil && reason == bwReasonUnpinnedConfigured {
		return bwChoice{}, refused
	}

	if err != nil {
		version = unknownVersion
	}

	return bwChoice{path: binary, version: version, reason: reason}, nil
}

// unpinnedCandidate finds the bw an unpinned platform runs, with the reason it
// is logged under. A cli_path with nothing there, or any cli_path on a root
// run, is skipped with a warning, and with nothing on PATH either the
// platform's own error stands. A cli_path this account cannot run stops the
// command instead.
func (a *App) unpinnedCandidate(opts pullOptions) (string, string, error) {
	binary, err := lookBitwardenBinary(a.envLookup())
	if err == nil {
		return binary, bwReasonUnpinned, nil
	}

	if a.restrictedSkipsCLIPath(opts) {
		return "", "", err
	}

	configured, set, configErr := configuredCLIPath(opts)
	if !set {
		return "", "", err
	}

	if cliPathMisconfigured(configErr) {
		return "", "", configErr
	}

	if configErr != nil {
		a.logger.Warn("skipping the Bitwarden CLI cli_path names", "path", configured, "error", configErr)

		return "", "", err
	}

	return configured, bwReasonUnpinnedConfigured, nil
}

// prepareToolsDir creates the directory and keeps it to its owner. MkdirAll
// leaves an existing directory's mode alone, so the chmod is what makes the
// guarantee hold on a home created before this directory existed. The chmod
// goes through a Root opened on the directory, naming the directory itself.
func prepareToolsDir(dir string) error {
	if err := os.MkdirAll(dir, bwToolsDirPerm); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}

	defer func() { _ = root.Close() }()

	if err := root.Chmod(".", bwToolsDirPerm); err != nil {
		return fmt.Errorf("set the mode of %s: %w", dir, err)
	}

	return nil
}

// compareBWVersion orders two dotted numeric versions and reports whether they
// could be ordered at all. bw publishes calendar versions like 2026.8.0, so
// each component compares as a number; anything with a suffix or a non-numeric
// component is unreadable, which is a case that falls back to the pin.
func compareBWVersion(left, right string) (int, bool) {
	first, numeric := splitVersion(left)
	if !numeric {
		return 0, false
	}

	second, numeric := splitVersion(right)
	if !numeric {
		return 0, false
	}

	for index := range max(len(first), len(second)) {
		if order := cmp.Compare(componentAt(first, index), componentAt(second, index)); order != 0 {
			return order, true
		}
	}

	return 0, true
}

// splitVersion parses the dot-separated components, refusing an empty or
// non-numeric one so a pre-release or build suffix never compares as a number.
func splitVersion(version string) ([]int, bool) {
	fields := strings.Split(strings.TrimSpace(version), ".")
	components := make([]int, 0, len(fields))

	for _, field := range fields {
		value, err := strconv.Atoi(field)
		if err != nil || value < 0 {
			return nil, false
		}

		components = append(components, value)
	}

	return components, true
}

// componentAt reads one component, treating a missing trailing one as zero so
// 2026.9 and 2026.9.0 compare equal.
func componentAt(components []int, index int) int {
	if index < len(components) {
		return components[index]
	}

	return 0
}
