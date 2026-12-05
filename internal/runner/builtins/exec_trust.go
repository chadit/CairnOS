package builtins

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chadit/CairnOS/internal/source"
	"github.com/chadit/CairnOS/pkg/runner"
)

// trustCheckTimeout bounds the git reads one trust check makes. The load pass
// validates without a deadline, so without a bound a hung disk would hang a
// run's start.
const trustCheckTimeout = 10 * time.Second

// ExecTrust decides which files an exec action may come from. allow_actions
// counts only outside WorkflowsDirs, because whoever writes a definition through
// the API also picks its action names. A trusted source's committed files need
// no entry: they change only through an owner-reviewed push. Nothing is cached,
// since a kept answer could outlive a fetch that dropped the file.
type ExecTrust struct {
	// Git reads the trusted ref in each checkout.
	Git source.Git

	// WorkflowsDirs are the directories this process resolves workflow names
	// in: the one SaveWorkflow writes, plus MCP's when it lists another. An
	// empty list protects nothing, so allow_actions then admits nothing.
	WorkflowsDirs []string

	// Sources are the sources marked trusted; each one's Dest and Ref decide
	// which tree is trusted.
	Sources []source.Spec
}

// operatorFile reports whether the action was read from files, none of them in
// a workflows directory. An inline definition has no file, so it never passes.
// When the answer is no because a path could not be read, that path comes back
// too, so the refusal can say the gate could not tell rather than "inside".
func (t ExecTrust) operatorFile(definition []runner.DefinitionFile) (bool, string) {
	if len(definition) == 0 || len(t.WorkflowsDirs) == 0 {
		return false, ""
	}

	protected, unreadable := protectedDirs(t.WorkflowsDirs)
	if unreadable != "" {
		return false, unreadable
	}

	for _, file := range definition {
		if outside, unreadable := outsideAll(protected, file.Path); !outside {
			return false, unreadable
		}
	}

	return true, ""
}

// protectedDirs reads the identity of each workflows directory. One that does
// not exist yet holds no file, so it is skipped and `cairnos run` works on a
// fresh home. Any other failure returns the directory that could not be read.
func protectedDirs(dirs []string) ([]os.FileInfo, string) {
	infos := make([]os.FileInfo, 0, len(dirs))

	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, dir
		}

		infos = append(infos, info)
	}

	return infos, ""
}

// outsideAll reports whether no parent directory of path, as stamped or as it
// resolves, is one of protected. Identity decides, not spelling, so different
// letter case or a second mount still lands inside. The stamped walk catches a
// link in the directory pointing out; the resolved one, a link pointing in. An
// unreadable path fails and is returned.
func outsideAll(protected []os.FileInfo, path string) (bool, string) {
	stamped, err := filepath.Abs(path)
	if err != nil {
		return false, path
	}

	resolved, err := filepath.EvalSymlinks(stamped)
	if err != nil {
		return false, stamped
	}

	if outside, unreadable := parentsOutside(protected, stamped); !outside {
		return false, unreadable
	}

	return parentsOutside(protected, resolved)
}

// parentsOutside walks path's parent directories up to the root, failing on
// one that is a protected directory, or on one that cannot be read, which it
// returns.
func parentsOutside(protected []os.FileInfo, path string) (bool, string) {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil {
			return false, dir
		}

		if slices.ContainsFunc(protected, func(p os.FileInfo) bool { return os.SameFile(p, info) }) {
			return false, ""
		}

		if filepath.Dir(dir) == dir {
			return true, ""
		}
	}
}

// enabled reports whether any source is trusted, so a host without one pays a
// length check and no git call.
func (t ExecTrust) enabled() bool {
	return len(t.Sources) > 0 && t.Git != nil
}

// allows reports whether every file the action was read from is, byte for
// byte, the file at a trusted source's trusted ref. The workflow file picks the
// source, and each stdin_file it included must sit in the same one. An error
// means the check itself failed, which denies the action.
func (t ExecTrust) allows(ctx context.Context, definition []runner.DefinitionFile) (bool, error) {
	if !t.enabled() || len(definition) == 0 {
		return false, nil
	}

	for _, spec := range t.Sources {
		want, inside := relativeIDs(spec.Dest, definition)
		if !inside {
			continue
		}

		checkCtx, cancel := context.WithTimeout(ctx, trustCheckTimeout)
		allowed, err := source.CommittedAs(checkCtx, t.Git, spec, want)

		cancel()

		if err != nil {
			return false, fmt.Errorf("check %s against source %s: %w", definition[0].Path, spec.Name, err)
		}

		return allowed, nil
	}

	return false, nil
}

// relativeIDs maps each definition file's path relative to dest onto its
// object ID, or reports false when any file falls outside dest. Paths are
// resolved through symlinks first, so a link inside a checkout pointing
// elsewhere is judged by where it lands, and a checkout reached through a
// linked parent still matches.
func relativeIDs(dest string, definition []runner.DefinitionFile) (map[string]string, bool) {
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return nil, false
	}

	want := make(map[string]string, len(definition))

	for _, file := range definition {
		rel, inside := within(root, file.Path)
		if !inside {
			return nil, false
		}

		want[rel] = file.BlobID
	}

	return want, true
}

// within reports whether path resolves to somewhere strictly inside root,
// returning the slash-separated path git expects relative to it.
func within(root, path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}

	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}

	return filepath.ToSlash(rel), true
}
