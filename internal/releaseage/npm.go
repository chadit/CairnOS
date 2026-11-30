package releaseage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"time"

	"golang.org/x/mod/semver"
)

// exactVersion matches the only spelling web/package.json uses: an exact
// release, which the updater moves and nothing else floats.
var exactVersion = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// latestTag is the dist-tag a package's maintainers point at the release they
// mean users to install, which is what npm-check-updates moves a pin toward.
const latestTag = "latest"

// manifest is the part of web/package.json the plan reads.
type manifest struct {
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"` //nolint:tagliatelle // package.json names its fields in camel case
}

// packument is the part of a registry package document the plan reads. Time
// maps each version to when the registry published it, and Versions lists the
// versions still published: an unpublished one keeps its time entry.
type packument struct {
	DistTags map[string]string    `json:"dist-tags"` //nolint:tagliatelle // the npm registry names this field with a hyphen
	Time     map[string]time.Time `json:"time"`
	Versions map[string]struct{}  `json:"versions"`
}

// NPM reads web/package.json and returns, sorted by name, the newest release
// the rule allows for each package that has a newer one, up to the version its
// latest dist-tag names. It does not apply the peer limits npm-check-updates
// --peer does, so it can report a move the live run holds back.
func NPM(ctx context.Context, cfg *Config, packageJSON io.Reader) ([]Update, error) {
	var pins manifest
	if err := json.NewDecoder(packageJSON).Decode(&pins); err != nil {
		return nil, fmt.Errorf("parse package.json: %w", err)
	}

	pinned := maps.Clone(pins.Dependencies)
	if pinned == nil {
		pinned = map[string]string{}
	}

	maps.Copy(pinned, pins.DevDependencies)

	var (
		updates []Update
		paced   progress
	)

	for done, name := range slices.Sorted(maps.Keys(pinned)) {
		update, found, err := newestPackage(ctx, cfg, name, pinned[name])
		if err != nil {
			return nil, err
		}

		if found {
			updates = append(updates, update)
		}

		if paced.due(done+1 == len(pinned)) {
			cfg.log().Info("reading publish times from the npm registry", "checked", done+1, "total", len(pinned))
		}
	}

	return updates, nil
}

// newestPackage finds the newest release of one package the rule allows past
// the pinned version, and false when there is none.
func newestPackage(ctx context.Context, cfg *Config, name, current string) (Update, bool, error) {
	if !exactVersion.MatchString(current) {
		return Update{}, false, fmt.Errorf("%w: %s is pinned at %q", ErrNotRelease, name, current)
	}

	var document packument
	if _, err := decode(ctx, cfg, cfg.Registry+"/"+url.PathEscape(name), &document); err != nil {
		return Update{}, false, err
	}

	latest := document.DistTags[latestTag]

	for _, candidate := range newerReleases(document, current, latest) {
		published, dated := document.Time[candidate]
		if dated && !cfg.tooYoung(published) {
			return Update{Name: name, Current: current, Next: candidate, Released: published}, true, nil
		}

		cfg.reportSkipped(name, candidate, published)
	}

	return Update{}, false, nil
}

// newerReleases lists, newest first, the published releases after current and
// no later than latest. Pre-releases are left out the way npm-check-updates
// leaves them out of its latest target.
func newerReleases(document packument, current, latest string) []string {
	releases := make([]string, 0, len(document.Versions))

	for candidate := range document.Versions {
		if exactVersion.MatchString(candidate) && between("v"+candidate, "v"+current, "v"+latest) {
			releases = append(releases, candidate)
		}
	}

	slices.SortFunc(releases, func(left, right string) int { return semver.Compare("v"+right, "v"+left) })

	return releases
}

// reportSkipped logs why a package release was passed over: no publish time
// at all, or one after the cutoff.
func (c *Config) reportSkipped(name, candidate string, published time.Time) {
	if published.IsZero() {
		c.log().Warn("held a package release with no publish time", "package", name, "version", candidate)

		return
	}

	c.log().Info("skipped a package release published after the cutoff",
		"package", name, "version", candidate, "published", published)
}
