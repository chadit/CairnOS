package localmodel

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/chadit/CairnOS/internal/rootfile"
)

// MaxMemberBytes bounds one extracted archive member. The largest thing in a
// llama.cpp release is the server implementation library at roughly 9 MB, so
// 256 MiB is far above anything legitimate while still refusing an archive
// that would fill the disk. The shift form is a power-of-two byte count:
// 256 << 20 is 256 multiplied by 2^20.
const MaxMemberBytes = 256 << 20

// Extraction is one server install from a release archive: the build whose
// members are wanted, the directory they land in, and the per-member byte
// ceiling. Limit is MaxMemberBytes in every command path and a small figure in
// the test that proves an oversized member is refused.
type Extraction struct {
	Build *Build

	// root is DestDir opened by ExtractServer. Every member, link, and removal
	// goes through it, so nothing an archive writes can land outside DestDir,
	// not even through a link already sitting there.
	root *os.Root

	DestDir string
	Limit   int64
}

// ExtractServer installs llama-server and the shared libraries shipped beside
// it into extraction.DestDir. Every other executable is skipped: a release
// carries a dozen CLI tools CairnOS never runs.
func ExtractServer(archivePath string, extraction Extraction) error {
	if err := os.MkdirAll(extraction.DestDir, dirPerm); err != nil {
		return fmt.Errorf("create %s: %w", extraction.DestDir, err)
	}

	root, err := os.OpenRoot(extraction.DestDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", extraction.DestDir, err)
	}

	defer func() { _ = root.Close() }()

	extraction.root = root

	extract := extraction.extractTarGz
	if extraction.Build.Format == FormatZip {
		extract = extraction.extractZip
	}

	installed, err := extract(archivePath)
	if err != nil {
		return err
	}

	if installed == 0 {
		return fmt.Errorf("%w: %s", ErrNoServerInArchive, extraction.Build.Asset)
	}

	return nil
}

// extractTarGz walks a gzipped tarball, writing the members the server needs.
// It returns how many times the server binary itself was seen, so the caller
// can tell an archive that carried it from one that did not. A link at
// archivePath is followed wherever it leads, since Fetch has already checked
// the bytes against the pinned digest.
func (ex Extraction) extractTarGz(archivePath string) (int, error) {
	file, err := rootfile.OpenFollowingLinks(archivePath)
	if err != nil {
		return 0, fmt.Errorf("open the release archive: %w", err)
	}
	defer func() { _ = file.Close() }()

	zipped, err := gzip.NewReader(file)
	if err != nil {
		return 0, fmt.Errorf("read %s as gzip: %w", archivePath, err)
	}
	defer func() { _ = zipped.Close() }()

	return ex.walkTar(tar.NewReader(zipped))
}

// walkTar applies one tar stream's wanted members to the destination.
func (ex Extraction) walkTar(reader *tar.Reader) (int, error) {
	var servers int

	for {
		header, err := reader.Next()
		if err == io.EOF {
			return servers, nil
		}

		if err != nil {
			return 0, fmt.Errorf("read tar entry: %w", err)
		}

		name, want := memberName(header.Name, ex.Build)
		if !want {
			continue
		}

		if err := ex.writeTarMember(reader, header, name); err != nil {
			return 0, err
		}

		if name == ex.Build.Binary {
			servers++
		}
	}
}

// writeTarMember installs one wanted tar entry: a symlink is recreated as a
// symlink so the library soname chain survives, and a regular file is copied
// with the executable bit the loader and the supervisor both need.
func (ex Extraction) writeTarMember(reader io.Reader, header *tar.Header, name string) error {
	if header.Typeflag == tar.TypeSymlink {
		return ex.writeSymlink(header.Linkname, name)
	}

	if header.Typeflag != tar.TypeReg {
		return nil
	}

	return ex.copyMember(reader, name)
}

// writeSymlink recreates a library symlink. A link target naming anything but
// a sibling file is refused: the archives only ever point one soname at
// another in the same directory, and honoring a path would let an archive
// write outside the runtime directory.
func (ex Extraction) writeSymlink(linkname, name string) error {
	if linkname == "" || strings.ContainsAny(linkname, `/\`) {
		return fmt.Errorf("%w: link target %q is not a sibling file", ErrArchiveMember, linkname)
	}

	target := filepath.Join(ex.DestDir, name)

	if err := ex.root.Remove(name); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("replace %s: %w", target, err)
	}

	if err := ex.root.Symlink(linkname, name); err != nil {
		return fmt.Errorf("link %s: %w", target, err)
	}

	return nil
}

// extractZip walks a zip archive, writing the members the server needs. It
// follows a link at archivePath as extractTarGz does.
func (ex Extraction) extractZip(archivePath string) (int, error) {
	file, err := rootfile.OpenFollowingLinks(archivePath)
	if err != nil {
		return 0, fmt.Errorf("open the release archive: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", archivePath, err)
	}

	reader, err := zip.NewReader(file, info.Size())
	if err != nil {
		return 0, fmt.Errorf("open %s as zip: %w", archivePath, err)
	}

	var servers int

	for _, entry := range reader.File {
		name, want := memberName(entry.Name, ex.Build)

		// A zip records a symlink as a regular-looking entry whose body is the
		// link text, so copying it would install a file full of a path with the
		// execute bit set. The tar path already refuses everything but a file
		// and a symlink, and this is the same refusal for the same reason.
		if !want || !entry.FileInfo().Mode().IsRegular() {
			continue
		}

		if err := ex.copyZipMember(entry, name); err != nil {
			return 0, err
		}

		if name == ex.Build.Binary {
			servers++
		}
	}

	return servers, nil
}

// copyZipMember writes one zip entry under name.
func (ex Extraction) copyZipMember(entry *zip.File, name string) error {
	source, err := entry.Open()
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrArchiveMember, entry.Name, err)
	}
	defer func() { _ = source.Close() }()

	return ex.copyMember(source, name)
}

// copyMember writes one archive member under name with the executable bit
// set, which both the server and the libraries the loader opens need.
//
// A member over the limit is an error, not a truncation: installing a cut-off
// library surfaces later as the loader refusing a corrupt object instead of
// here, where the cause is plain.
func (ex Extraction) copyMember(source io.Reader, name string) error {
	target := filepath.Join(ex.DestDir, name)

	file, err := ex.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, filePerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", target, err)
	}
	defer func() { _ = file.Close() }()

	// The reader is capped one byte past the limit so a member that is exactly
	// at it still installs while anything larger announces itself in the count.
	written, err := io.Copy(file, io.LimitReader(source, ex.Limit+1))
	if err != nil {
		return fmt.Errorf("write %s: %w", target, err)
	}

	if written > ex.Limit {
		return fmt.Errorf("%w: %s is larger than the %d byte member ceiling", ErrArchiveMember, target, ex.Limit)
	}

	// Written at filePerm, the member turns runnable only once it is whole.
	if err := file.Chmod(execPerm); err != nil {
		return fmt.Errorf("mark %s executable: %w", target, err)
	}

	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", target, err)
	}

	return nil
}

// memberName decides whether an archive entry belongs in the install and what
// to write it under. Entries sit under Build.Prefix in the POSIX tarballs and
// at the root of the flat Windows zip. Anything nested deeper or reached
// through a parent traversal is refused, so a surviving name carries no path
// separator and cannot land outside the destination.
func memberName(entryName string, build *Build) (string, bool) {
	name, inside := strings.CutPrefix(path.Clean(entryName), build.Prefix)
	if !inside || name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return "", false
	}

	if name == build.Binary || IsSharedLib(name) {
		return name, true
	}

	return "", false
}

// IsSharedLib reports whether a file name is a shared library. Versioned
// sonames put the version after the extension ("libllama.so.0.4.0") on Linux
// and before it ("libggml.0.23.0.dylib") on macOS, so the check looks for the
// extension anywhere rather than only at the end.
func IsSharedLib(name string) bool {
	// The extensions cover both the libraries llama-server links against and
	// the CPU backends ggml opens at runtime, which no linker tool reports
	// because nothing links them.
	for _, suffix := range []string{".dylib", ".dll", ".so"} {
		if strings.HasSuffix(name, suffix) || strings.Contains(name, suffix+".") {
			return true
		}
	}

	return false
}
