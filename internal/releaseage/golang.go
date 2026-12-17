package releaseage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// toolchainModule is the module the go command downloads a Go release as, and
// toolchainName the name the plan reports the go line under.
const (
	toolchainModule = "golang.org/toolchain"
	toolchainName   = "go"
)

// A Go release is one module version per platform, all published together, so
// the linux-amd64 build's date stands for the release.
const (
	toolchainPrefix = "v0.0.1-"
	toolchainSuffix = ".linux-amd64"
)

// goVersionPrefix starts a Go release name such as go1.22.0, which go.mod's
// go line spells without it.
const goVersionPrefix = "go"

// goRelease matches a finished Go release with its "go" prefix, leaving out
// release candidates and betas.
var goRelease = regexp.MustCompile(`^go\d+\.\d+\.\d+$`)

// listedModule is the part of one `go list -m -u -versions -json` record the
// plan reads. Versions is sorted and leaves out retracted releases, and Update
// is the version `go get -u` would move to.
type listedModule struct {
	Update   *moduleVersion `json:"Update"`   //nolint:tagliatelle // go list names its fields in Go style
	Path     string         `json:"Path"`     //nolint:tagliatelle // go list names its fields in Go style
	Version  string         `json:"Version"`  //nolint:tagliatelle // go list names its fields in Go style
	Versions []string       `json:"Versions"` //nolint:tagliatelle // go list names its fields in Go style
}

// moduleVersion is the version half of a go list Update record.
type moduleVersion struct {
	Version string `json:"Version"` //nolint:tagliatelle // go list names its fields in Go style
}

// graphModule is one record of `go list -m -json all`. The main module's
// record carries the go line.
type graphModule struct {
	Path      string `json:"Path"`      //nolint:tagliatelle // go list names its fields in Go style
	Version   string `json:"Version"`   //nolint:tagliatelle // go list names its fields in Go style
	GoVersion string `json:"GoVersion"` //nolint:tagliatelle // go list names its fields in Go style
	Main      bool   `json:"Main"`      //nolint:tagliatelle // go list names its fields in Go style
}

// infoRecord is the part of a proxy .info answer this reads: the commit time.
type infoRecord struct {
	Time time.Time `json:"Time"` //nolint:tagliatelle // the module proxy protocol names its fields in Go style
}

// release is a candidate that passed the commit-time check.
type release struct {
	committed time.Time
	version   string
}

// walk is one dependency's search, newest candidate first, for a version the
// rule allows. chosen is the candidate waiting on the index, and next the
// first candidate not yet looked at.
type walk struct {
	chosen     *release
	module     string
	candidates []string
	next       int
}

// Plan reads `go list -m -u -versions -json` records and returns, sorted by
// name, the newest version the rule allows for each module that has one.
// goLine is go.mod's go line, and a newer Go release the rule allows comes
// back as an Update named "go", spelled the way go.mod spells it.
func Plan(ctx context.Context, cfg *Config, listing io.Reader, goLine string) ([]Update, error) {
	modules, err := readListing(listing)
	if err != nil {
		return nil, err
	}

	walks := make([]*walk, 0, len(modules)+1)
	current := make(map[string]string, len(modules))

	for _, listed := range modules {
		walks = append(walks, &walk{module: listed.Path, candidates: listed.candidates()})
		current[listed.Path] = listed.Version
	}

	toolchain, err := toolchainWalk(ctx, cfg, goLine)
	if err != nil {
		return nil, err
	}

	if err := resolve(ctx, cfg, append(walks, toolchain)); err != nil {
		return nil, err
	}

	updates := make([]Update, 0, len(walks)+1)

	for _, found := range walks {
		if found.chosen != nil {
			updates = append(updates, Update{
				Name: found.module, Current: current[found.module],
				Next: found.chosen.version, Released: found.chosen.committed,
			})
		}
	}

	if toolchain.chosen != nil {
		updates = append(updates, Update{
			Name: toolchainName, Current: goLine,
			Next: goLineOf(toolchain.chosen.version), Released: toolchain.chosen.committed,
		})
	}

	slices.SortFunc(updates, func(left, right Update) int { return strings.Compare(left.Name, right.Name) })

	return updates, nil
}

// Check compares two `go list -m -json all` graphs and fails when a version
// only the after graph has is too young or has no release date, a changed go
// line included. Module resolution can raise a module past what the plan
// named, and this is the only step that sees the result.
func Check(ctx context.Context, cfg *Config, before, after io.Reader) error {
	previous, err := readGraph(before)
	if err != nil {
		return err
	}

	final, err := readGraph(after)
	if err != nil {
		return err
	}

	walks := changedVersions(previous, final)
	if len(walks) == 0 {
		return nil
	}

	if err := resolve(ctx, cfg, walks); err != nil {
		return err
	}

	var refused []string

	for _, checked := range walks {
		if checked.chosen == nil {
			refused = append(refused, checked.module+"@"+checked.candidates[0])
		}
	}

	if len(refused) > 0 {
		return fmt.Errorf("%w: %s", ErrTooYoung, strings.Join(refused, " "))
	}

	cfg.log().Info("every changed module version is older than the cutoff", "checked", len(walks))

	return nil
}

// candidates lists, newest first, the versions `go get -u` could move this
// module to: those after the current one, up to the upgrade go list offers,
// without pre-releases when that upgrade is a release. An upgrade go list does
// not list is the newest commit of an untagged module, the only candidate.
func (m listedModule) candidates() []string {
	if m.Update == nil {
		return nil
	}

	target := m.Update.Version
	if !slices.Contains(m.Versions, target) {
		return []string{target}
	}

	picked := make([]string, 0, len(m.Versions))

	for _, listed := range m.Versions {
		if !between(listed, m.Version, target) {
			continue
		}

		if semver.Prerelease(listed) != "" && semver.Prerelease(target) == "" {
			continue
		}

		picked = append(picked, listed)
	}

	slices.Reverse(picked)

	return picked
}

// between reports whether candidate sorts after current and no later than
// target.
func between(candidate, current, target string) bool {
	return semver.Compare(candidate, current) > 0 && semver.Compare(candidate, target) <= 0
}

// readListing decodes the stream of records go list prints.
func readListing(listing io.Reader) ([]listedModule, error) {
	var modules []listedModule

	decoder := json.NewDecoder(listing)

	for {
		var listed listedModule

		err := decoder.Decode(&listed)
		if errors.Is(err, io.EOF) {
			return modules, nil
		}

		if err != nil {
			return nil, fmt.Errorf("parse the go list records: %w", err)
		}

		modules = append(modules, listed)
	}
}

// readGraph decodes a module graph by path. The main module is kept under its
// own path, which no requirement shares.
func readGraph(graph io.Reader) (map[string]graphModule, error) {
	modules := map[string]graphModule{}

	decoder := json.NewDecoder(graph)

	for {
		var entry graphModule

		err := decoder.Decode(&entry)
		if errors.Is(err, io.EOF) {
			return modules, nil
		}

		if err != nil {
			return nil, fmt.Errorf("parse the module graph: %w", err)
		}

		modules[entry.Path] = entry
	}
}

// changedVersions returns one walk per version the final graph has that the
// previous one did not, each with that version as its only candidate.
func changedVersions(previous, final map[string]graphModule) []*walk {
	walks := make([]*walk, 0, len(final))

	for path, entry := range final {
		before, existed := previous[path]

		if entry.Main {
			if existed && before.GoVersion != entry.GoVersion {
				walks = append(walks, &walk{
					module: toolchainModule, candidates: []string{toolchainVersionOf("go" + entry.GoVersion)},
				})
			}

			continue
		}

		if !existed || before.Version != entry.Version {
			walks = append(walks, &walk{module: path, candidates: []string{entry.Version}})
		}
	}

	slices.SortFunc(walks, func(left, right *walk) int { return strings.Compare(left.module, right.module) })

	return walks
}

// toolchainWalk lists the Go releases newer than goLine, newest first, as the
// toolchain module versions the index records them under.
func toolchainWalk(ctx context.Context, cfg *Config, goLine string) (*walk, error) {
	current := "go" + goLine
	if !goRelease.MatchString(current) {
		return nil, fmt.Errorf("%w: the go line %q", ErrNotRelease, goLine)
	}

	body, _, err := open(ctx, cfg, cfg.Proxy+"/"+toolchainModule+"/@v/list")
	if err != nil {
		return nil, err
	}

	defer func() { _ = body.Close() }()

	var newer []string

	lines := bufio.NewScanner(io.LimitReader(body, maxBodyBytes))
	for lines.Scan() {
		name := strings.TrimSuffix(strings.TrimPrefix(lines.Text(), toolchainPrefix), toolchainSuffix)
		if goRelease.MatchString(name) && version.Compare(name, current) > 0 && lines.Text() == toolchainVersionOf(name) {
			newer = append(newer, name)
		}
	}

	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("read the Go release list: %w", err)
	}

	slices.SortFunc(newer, func(left, right string) int { return version.Compare(right, left) })

	candidates := make([]string, 0, len(newer))
	for _, name := range newer {
		candidates = append(candidates, toolchainVersionOf(name))
	}

	return &walk{module: toolchainModule, candidates: candidates}, nil
}

// toolchainVersionOf names the module version a Go release is published as.
func toolchainVersionOf(release string) string {
	return toolchainPrefix + release + toolchainSuffix
}

// goLineOf turns a toolchain module version back into go.mod's spelling.
func goLineOf(moduleVersion string) string {
	return strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(moduleVersion, toolchainPrefix), toolchainSuffix), goVersionPrefix)
}

// resolve moves each walk to the newest candidate the rule allows, or past its
// last one. Candidates' .info files are fetched before the index is read,
// because that fetch makes the proxy cache, and the index record, a version
// nobody asked for yet. The read has to reach the round's last fetch.
func resolve(ctx context.Context, cfg *Config, walks []*walk) error {
	seen := newFirstSeen(cfg.Cutoff, modulesOf(walks))

	for pending := walks; len(pending) > 0; {
		fetched, err := advanceAll(ctx, cfg, pending)
		if err != nil {
			return err
		}

		if err := seen.catchUp(ctx, cfg, fetched); err != nil {
			return err
		}

		pending = rejectYoung(cfg, seen, walks)
	}

	return nil
}

// advanceAll moves every pending walk on and returns when the round's last
// .info fetch was answered, by the proxy's clock when it says. A round that
// fetched nothing returns the local clock at its start.
func advanceAll(ctx context.Context, cfg *Config, pending []*walk) (time.Time, error) {
	fetched := time.Now()

	var paced progress

	for done, searching := range pending {
		last, err := searching.advance(ctx, cfg)
		if err != nil {
			return time.Time{}, err
		}

		if !last.IsZero() {
			fetched = last
		}

		if paced.due(done+1 == len(pending)) {
			cfg.log().Info("reading release dates from the module proxy", "checked", done+1, "total", len(pending))
		}
	}

	return fetched, nil
}

// rejectYoung clears every chosen candidate the index shows was first cached
// after the cutoff, and returns the walks that have to look further.
func rejectYoung(cfg *Config, seen *firstSeen, walks []*walk) []*walk {
	var pending []*walk

	for _, searching := range walks {
		if searching.chosen == nil {
			continue
		}

		if cached, young := seen.at(searching.module, searching.chosen.version); young {
			cfg.log().Info("skipped a version the proxy first saw after the cutoff",
				"module", searching.module, "version", searching.chosen.version, "first_seen", cached)

			searching.chosen = nil
			pending = append(pending, searching)
		}
	}

	return pending
}

// advance looks at candidates until one passes the commit-time check or none
// is left, and returns when its last fetch was answered, or the zero time when
// it fetched nothing. Each candidate it passes over is logged with the reason.
func (w *walk) advance(ctx context.Context, cfg *Config) (time.Time, error) {
	var last time.Time

	for w.chosen == nil && w.next < len(w.candidates) {
		candidate := w.candidates[w.next]
		w.next++

		committed, answered, err := commitTime(ctx, cfg, w.module, candidate)
		if err != nil {
			return time.Time{}, err
		}

		last = answered
		w.chosen = w.judge(cfg, candidate, committed)
	}

	return last, nil
}

// judge returns the candidate as a release when its commit time is before the
// cutoff. A zero time means the proxy has no date for it, and that version is
// held rather than guessed at.
func (w *walk) judge(cfg *Config, candidate string, committed time.Time) *release {
	if committed.IsZero() {
		cfg.log().Warn("held a version with no release date", "module", w.module, "version", candidate)

		return nil
	}

	if cfg.tooYoung(committed) {
		cfg.log().Info("skipped a version committed after the cutoff",
			"module", w.module, "version", candidate, "committed", committed)

		return nil
	}

	return &release{version: candidate, committed: committed}
}

// commitTime reads a version's .info from the proxy, and returns its commit
// time and when the proxy answered. A version the proxy has no record of, or
// one whose record carries no time, has the zero commit time; a missing one
// was never cached, so its answer time is the local clock.
func commitTime(ctx context.Context, cfg *Config, path, candidate string) (time.Time, time.Time, error) {
	escapedPath, err := module.EscapePath(path)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("escape the module path %s: %w", path, err)
	}

	escapedVersion, err := module.EscapeVersion(candidate)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("escape the version %s of %s: %w", candidate, path, err)
	}

	var info infoRecord

	answered, err := decode(ctx, cfg, cfg.Proxy+"/"+escapedPath+"/@v/"+escapedVersion+".info", &info)
	if errors.Is(err, errNotFound) {
		return time.Time{}, time.Now(), nil
	}

	return info.Time, answered, err
}

// modulesOf lists the module paths the walks search, so the index read keeps
// only those entries out of the hundreds of thousands it passes.
func modulesOf(walks []*walk) []string {
	paths := make([]string, 0, len(walks))
	for _, searching := range walks {
		paths = append(paths, searching.module)
	}

	return paths
}
