package rootfile_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/rootfile"
	"github.com/chadit/CairnOS/internal/symlinktest"
)

// fileBody is what every regular file in these cases holds.
const fileBody = "body"

// The names stageDir and the link cases put in the directory.
const (
	plainName  = "plain.txt"
	linkName   = "link.txt"
	outsideTxt = "outside.txt"
)

// stageDir makes a directory holding a regular file plain.txt and a nested
// sub/inner.txt, plus outside.txt beside the directory for a link to reach out
// to. It returns the directory and the outside file.
func stageDir(t *testing.T) (string, string) {
	t.Helper()

	base := t.TempDir()
	dir := filepath.Join(base, "dir")

	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	outside := filepath.Join(base, outsideTxt)

	for _, path := range []string{filepath.Join(dir, plainName), filepath.Join(dir, "sub", "inner.txt"), outside} {
		if err := os.WriteFile(path, []byte(fileBody), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	return dir, outside
}

// TestReadInReadsRegularFilesAndLinksThatStayInside covers what a confined
// read is meant to read: a file in the directory, one below a subdirectory,
// and a relative link to a sibling, which stays inside.
func TestReadInReadsRegularFilesAndLinksThatStayInside(t *testing.T) {
	t.Parallel()

	dir, _ := stageDir(t)
	symlinktest.Link(t, plainName, filepath.Join(dir, linkName))

	for _, name := range []string{plainName, filepath.Join("sub", "inner.txt"), linkName} {
		data, err := rootfile.ReadIn(dir, name)
		if err != nil {
			t.Fatalf("ReadIn(%s): %v", name, err)
		}

		if string(data) != fileBody {
			t.Fatalf("ReadIn(%s) = %q, want %q", name, data, fileBody)
		}
	}
}

// TestOpenInStreamsARegularFile covers the streaming form, and that the file
// is still readable once OpenIn has closed its root.
func TestOpenInStreamsARegularFile(t *testing.T) {
	t.Parallel()

	dir, _ := stageDir(t)

	file, err := rootfile.OpenIn(dir, plainName)
	if err != nil {
		t.Fatalf("OpenIn: %v", err)
	}

	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read the opened file: %v", err)
	}

	if string(data) != fileBody {
		t.Fatalf("OpenIn read %q, want %q", data, fileBody)
	}
}

// TestReadInMissingIsNotExist covers both ways a file can be absent, so a
// caller that treats absence as ordinary needs one errors.Is test.
func TestReadInMissingIsNotExist(t *testing.T) {
	t.Parallel()

	dir, _ := stageDir(t)

	for _, testCase := range []struct {
		name string
		dir  string
		file string
	}{
		{name: "missing file", dir: dir, file: "absent.txt"},
		{name: "missing directory", dir: filepath.Join(dir, "absent"), file: plainName},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if _, err := rootfile.ReadIn(testCase.dir, testCase.file); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("ReadIn error = %v, want fs.ErrNotExist", err)
			}
		})
	}
}

// TestReadInRefusesWhatLeavesOrIsNotARegularFile covers the refusals of a
// confined read. Each message names the path once and says what the file is
// or why the link is refused, since a bare "not a regular file" would leave an
// operator who linked a file from elsewhere guessing.
func TestReadInRefusesWhatLeavesOrIsNotARegularFile(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		wantErr  error
		name     string
		file     string
		wantText string
		// linkTo, when set, makes file a link to it. A target of outsideTxt is
		// replaced by the outside file's absolute path.
		linkTo string
	}{
		{
			name: "link with an absolute target", file: linkName, linkTo: outsideTxt,
			wantErr: rootfile.ErrEscapes, wantText: "is a symlink to the absolute path",
		},
		{
			name: "relative link that climbs out", file: linkName, linkTo: filepath.Join("..", outsideTxt),
			wantErr: rootfile.ErrEscapes, wantText: "is a symlink to " + filepath.Join("..", outsideTxt) + ", which climbs out with ..",
		},
		{
			name: "relative link that climbs out and back in", file: linkName, linkTo: filepath.Join("..", "dir", plainName),
			wantErr: rootfile.ErrEscapes, wantText: "is a symlink to " + filepath.Join("..", "dir", plainName) + ", which climbs out with ..",
		},
		{name: "a directory", file: "sub", wantErr: rootfile.ErrNotRegular, wantText: "is a directory: not a regular file"},
		{name: "a parent reference", file: filepath.Join("..", outsideTxt), wantErr: rootfile.ErrEscapes, wantText: "leads out of its directory"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir, outside := stageDir(t)

			switch testCase.linkTo {
			case "":
			case outsideTxt:
				symlinktest.Link(t, outside, filepath.Join(dir, testCase.file))
			default:
				symlinktest.Link(t, testCase.linkTo, filepath.Join(dir, testCase.file))
			}

			data, err := rootfile.ReadIn(dir, testCase.file)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("ReadIn(%s) = %q, %v; want %v", testCase.file, data, err, testCase.wantErr)
			}

			assertMessage(t, err, testCase.file, testCase.wantText)
		})
	}
}

// TestReadInBlamesOnlyTheLinkThatLeaves covers a refusal caused by a link
// further along than the name: a link to a sibling that links out, and a link
// through a linked directory with an absolute target. The message must not
// name the first link's target, which is inside, as the way out.
func TestReadInBlamesOnlyTheLinkThatLeaves(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		stage func(t *testing.T, dir, outside string)
		name  string
		file  string
	}{
		{
			name: "link to a sibling that links out", file: "a.md",
			stage: func(t *testing.T, dir, outside string) {
				t.Helper()
				symlinktest.Link(t, outside, filepath.Join(dir, "b.md"))
				symlinktest.Link(t, "b.md", filepath.Join(dir, "a.md"))
			},
		},
		{
			name: "link through a directory linked by absolute path", file: "viaabs.md",
			stage: func(t *testing.T, dir, _ string) {
				t.Helper()
				symlinktest.Link(t, filepath.Join(dir, "sub"), filepath.Join(dir, "abssub"))
				symlinktest.Link(t, filepath.Join("abssub", "inner.txt"), filepath.Join(dir, "viaabs.md"))
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir, outside := stageDir(t)
			testCase.stage(t, dir, outside)

			_, err := rootfile.ReadIn(dir, testCase.file)
			if !errors.Is(err, rootfile.ErrEscapes) {
				t.Fatalf("ReadIn(%s) error = %v, want %v", testCase.file, err, rootfile.ErrEscapes)
			}

			assertMessage(t, err, testCase.file, testCase.file+" leads out of its directory")
		})
	}
}

// TestReadUsesTheCallersRoot covers a caller that opens the root once and
// reads several names through it.
func TestReadUsesTheCallersRoot(t *testing.T) {
	t.Parallel()

	dir, outside := stageDir(t)
	symlinktest.Link(t, outside, filepath.Join(dir, linkName))

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root: %v", err)
	}

	defer func() { _ = root.Close() }()

	if data, err := rootfile.Read(root, plainName); err != nil || string(data) != fileBody {
		t.Fatalf("Read(%s) = %q, %v; want %q", plainName, data, err, fileBody)
	}

	if _, err := rootfile.Read(root, linkName); !errors.Is(err, rootfile.ErrEscapes) {
		t.Fatalf("Read(%s) error = %v, want %v", linkName, err, rootfile.ErrEscapes)
	}
}

// TestReadInRefusingLinksRefusesEveryLink covers the strict read: a link is
// refused even when it stays in the directory, and a regular file still reads.
func TestReadInRefusingLinksRefusesEveryLink(t *testing.T) {
	t.Parallel()

	dir, _ := stageDir(t)
	symlinktest.Link(t, plainName, filepath.Join(dir, linkName))

	if data, err := rootfile.ReadInRefusingLinks(dir, plainName); err != nil || string(data) != fileBody {
		t.Fatalf("ReadInRefusingLinks(%s) = %q, %v; want %q", plainName, data, err, fileBody)
	}

	_, err := rootfile.ReadInRefusingLinks(dir, linkName)
	if !errors.Is(err, rootfile.ErrNotRegular) {
		t.Fatalf("ReadInRefusingLinks(%s) error = %v, want %v", linkName, err, rootfile.ErrNotRegular)
	}

	assertMessage(t, err, linkName, "is a symlink, and links are not followed here")
}

// TestOpenFollowingLinksFollowsALinkAnywhere covers the read for files checked
// another way: a link out of the directory, absolute or relative, reaches its
// target, and a missing target reads as missing.
func TestOpenFollowingLinksFollowsALinkAnywhere(t *testing.T) {
	t.Parallel()

	dir, outside := stageDir(t)
	absolute := filepath.Join(dir, "absolute.txt")
	relative := filepath.Join(dir, "relative.txt")

	symlinktest.Link(t, outside, absolute)
	symlinktest.Link(t, filepath.Join("..", outsideTxt), relative)

	for _, path := range []string{absolute, relative} {
		file, err := rootfile.OpenFollowingLinks(path)
		if err != nil {
			t.Fatalf("OpenFollowingLinks(%s): %v", path, err)
		}

		data, err := io.ReadAll(file)
		_ = file.Close()

		if err != nil || string(data) != fileBody {
			t.Fatalf("OpenFollowingLinks(%s) read %q, %v; want %q", path, data, err, fileBody)
		}
	}

	if _, err := rootfile.OpenFollowingLinks(filepath.Join(dir, "absent.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenFollowingLinks(absent) error = %v, want fs.ErrNotExist", err)
	}
}

// assertMessage checks that err says what the case expects and names the file
// once, since a message that repeats a name reads as two problems.
func assertMessage(t *testing.T, err error, name, want string) {
	t.Helper()

	message := err.Error()

	if !strings.Contains(message, want) {
		t.Errorf("message = %q, want it to contain %q", message, want)
	}

	if count := strings.Count(message, filepath.Base(name)); count != 1 {
		t.Errorf("message = %q names %s %d times, want once", message, filepath.Base(name), count)
	}
}
