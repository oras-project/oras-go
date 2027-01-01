/*
Copyright The ORAS Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package file

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/ioutil"
)

// tarDirectory walks the directory specified by path, and tar those files with a new
// path prefix.
func tarDirectory(ctx context.Context, root, prefix string, w io.Writer, modTime *time.Time, buf []byte) (err error) {
	tw := tar.NewWriter(w)
	defer func() {
		closeErr := tw.Close()
		if err == nil {
			err = closeErr
		}
	}()

	return filepath.Walk(root, func(path string, info os.FileInfo, err error) (returnErr error) {
		if err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Rename path
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name = filepath.Join(prefix, name)
		name = filepath.ToSlash(name)

		// Generate header
		// NOTE: We don't support hard links and treat it as regular files
		var link string
		mode := info.Mode()
		if mode&os.ModeSymlink != 0 {
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		header.Name = name
		header.Uid = 0
		header.Gid = 0
		header.Uname = ""
		header.Gname = ""

		if modTime != nil {
			if header.ModTime.After(*modTime) {
				header.ModTime = *modTime
			}
			header.AccessTime = header.ModTime
			header.ChangeTime = header.ModTime
		}

		// Write file
		if err := tw.WriteHeader(header); err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		if mode.IsRegular() {
			fp, err := os.Open(path)
			if err != nil {
				return err
			}
			defer func() {
				closeErr := fp.Close()
				if returnErr == nil {
					returnErr = closeErr
				}
			}()

			if _, err := ioutil.CopyWithBuffer(tw, fp, buf); err != nil {
				return fmt.Errorf("failed to copy to %s: %w", path, err)
			}
		}

		return nil
	})
}

// extractTarGzipIn decompresses the gzip and extracts the tar file to the
// directory dirRel inside root. dirPath is the absolute path of that
// directory. Every file system operation goes through root, so no entry can
// be created, modified or followed outside of it, even when a symlink is
// planted concurrently, for example by another layer. The symlinks that were
// extracted are appended to symlinks, also when the extraction fails.
func extractTarGzipIn(root *os.Root, dirRel, dirPath, dirName, gzPath, checksumKey, checksum string, buf []byte, preservePermissions bool, maxUnpackSize int64, symlinks *[]extractedSymlink) (err error) {
	// A non-empty checksum that cannot be parsed must not silently disable
	// the verification of the tar stream.
	var expectedDigest digest.Digest
	if checksum != "" {
		expectedDigest, err = parseTarDigest(checksumKey, checksum)
		if err != nil {
			return err
		}
	}

	fp, err := os.Open(gzPath)
	if err != nil {
		return err
	}
	defer func() {
		closeErr := fp.Close()
		if err == nil {
			err = closeErr
		}
	}()

	gzr, err := gzip.NewReader(fp)
	if err != nil {
		return err
	}
	defer func() {
		closeErr := gzr.Close()
		if err == nil {
			err = closeErr
		}
	}()

	var r io.Reader = gzr
	var verifier digest.Verifier
	if checksum != "" {
		verifier = expectedDigest.Verifier()
		r = io.TeeReader(r, verifier)
	}
	// The stream limit and the entry-size limit are separate. One shared
	// budget would count ordinary file bytes twice. Sparse holes are only
	// in the entry-size budget, because they are not in this stream.
	var entryBudget *unpackBudget
	if maxUnpackSize > 0 {
		r = &unpackLimitReader{r: r, budget: &unpackBudget{remain: maxUnpackSize, limited: true}}
		entryBudget = &unpackBudget{remain: maxUnpackSize, limited: true}
	}
	if err := extractTarDirectoryIn(root, dirRel, dirPath, dirName, r, buf, preservePermissions, entryBudget, symlinks); err != nil {
		return err
	}
	if verifier != nil {
		// the tar reader stops at the end-of-archive marker, so read the
		// padding that may follow it into the digest as well
		if _, err := ioutil.CopyWithBuffer(io.Discard, r, buf); err != nil {
			return err
		}
		if !verifier.Verified() {
			return errors.New("content digest mismatch")
		}
	}
	return nil
}

// unpackBudget counts bytes against MaxUnpackSize. A nil budget is unlimited.
// The decompressed stream and the sum of entry sizes each have their own budget.
type unpackBudget struct {
	remain   int64
	limited  bool
	exceeded bool
}

func (b *unpackBudget) charge(n int64) error {
	if b == nil || !b.limited {
		return nil
	}
	if b.exceeded || n < 0 || n > b.remain {
		b.exceeded = true
		return errdef.ErrSizeExceedsLimit
	}
	b.remain -= n
	return nil
}

// unpackLimitReader reads at most the budget's remaining bytes from r. A
// stream that ends on the last allowed byte succeeds. One further byte
// returns errdef.ErrSizeExceedsLimit rather than a silent EOF, which would
// look like a truncated archive.
type unpackLimitReader struct {
	r      io.Reader
	budget *unpackBudget
}

func (l *unpackLimitReader) Read(p []byte) (int, error) {
	if l.budget.exceeded {
		return 0, errdef.ErrSizeExceedsLimit
	}
	if len(p) == 0 {
		return 0, nil
	}
	if l.budget.remain == 0 {
		// Distinguish a stream that ended on the limit from one that continues.
		var b [1]byte
		n, err := l.r.Read(b[:])
		if n > 0 {
			l.budget.exceeded = true
			return 0, errdef.ErrSizeExceedsLimit
		}
		return 0, err
	}
	if int64(len(p)) > l.budget.remain {
		p = p[:l.budget.remain]
	}
	n, err := l.r.Read(p)
	if n > 0 {
		if cErr := l.budget.charge(int64(n)); cErr != nil {
			return n, cErr
		}
	}
	return n, err
}

// extractTarDirectoryIn extracts the tar stream r to the directory dirRel
// inside root. dirPath is the absolute path of that directory and dirName its
// name in the archive.
//
// The lexical checks on entry names and link targets below are policy: they
// keep each entry, and each symlink as written, inside the extraction
// directory. They cannot guarantee containment on their own, because the
// kernel resolves ".." after a symlink differently from a lexical join, and
// because the tree can change between a check and its use. Containment is
// enforced by root, which resolves every path component by component and
// refuses to leave the directory it was opened on.
func extractTarDirectoryIn(root *os.Root, dirRel, dirPath, dirName string, r io.Reader, buf []byte, preservePermissions bool, budget *unpackBudget, symlinks *[]extractedSymlink) error {
	tr := tar.NewReader(r)
	var dirModes []dirMode
	var dirTimes []dirTime
	var rechecked bool
	defer func() {
		if !rechecked && len(*symlinks) > 0 {
			_ = recheckSymlinks(root, dirPath, *symlinks)
		}
	}()
	for {
		header, err := tr.Next()
		if err != nil {
			if err == io.EOF {
				rechecked = true
				if err := recheckSymlinks(root, dirPath, *symlinks); err != nil {
					return err
				}
				// Restore directory times before the modes: Chtimes only needs
				// ownership, but a directory set read-only first may not be
				// updated on every platform. Modes do not change mtime.
				if err := restoreDirTimes(root, dirPath, dirTimes); err != nil {
					return err
				}
				return restoreDirModes(root, dirPath, dirModes)
			}
			return err
		}

		// Name check
		filename := header.Name
		filePathRel, err := resolveRelToBase(dirPath, dirName, filename)
		if err != nil {
			return err
		}
		// Only a directory entry may name the extraction directory itself.
		// Any other entry would replace it, and the entries that follow would
		// be written wherever the replacement resolves.
		if filepath.Clean(filePathRel) == "." && header.Typeflag != tar.TypeDir {
			return fmt.Errorf("entry %q replaces the extraction directory %q: %w", filename, dirName, ErrPathTraversalDisallowed)
		}
		filePath := filepath.Join(dirPath, filePathRel)
		name := filepath.Join(dirRel, filePathRel) // the path inside root

		// resolveRelToBase only performs lexical and per-component Lstat checks,
		// which a chain of previously-extracted symlinks can bypass. Re-verify
		// containment with symlinks fully resolved before mutating the
		// filesystem, matching the check on the pushFile path.
		// (GHSA-m37j-52j7-pjw7)
		if err := checkSymlinkEscape(dirPath, filePath); err != nil {
			return err
		}
		// Charge the logical size before writing. Sparse holes are filled in
		// while copying and never appear in the decompressed stream.
		if err := budget.charge(header.Size); err != nil {
			return err
		}

		// Create content
		var existed bool // the path was there before this directory entry
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeGNUSparse:
			// GNU tar --sparse gives a regular file with holes its own type
			// flag. The tar reader fills in the holes.
			err = writeFileIn(root, name, tr, header.FileInfo().Mode(), buf)
		case tar.TypeDir:
			_, statErr := root.Lstat(name)
			existed = statErr == nil
			err = makeDirIn(root, name, header.FileInfo().Mode())
		case tar.TypeLink:
			// NOTE: ORAS does not generate hard links when creating tarballs.
			// If a hard link is found in the tarball, it will be extracted.
			// If the target link already exists, os.Link will throw an error.
			// This is a known limitation and will not be addressed.
			err = extractHardLink(root, dirRel, dirPath, dirName, name, header.Linkname)
		case tar.TypeSymlink:
			var target string
			target, err = ensureLinkPath(dirPath, dirName, filePath, header.Linkname)
			if err != nil {
				return err
			}
			if err := makeSymlinkIn(root, name, target, dirPath, filePath); err != nil {
				return err
			}
			// Re-check every link, not only dangling ones: a later entry can
			// retarget a symlink this one resolves through.
			*symlinks = append(*symlinks, extractedSymlink{name: name, target: target})
			// os.Chtimes and os.Chmod follow symlinks, so restoring the
			// metadata of a symlink entry would modify its target, which may
			// resolve outside the extraction root (GHSA-jh75-xv39-vhvx).
			// Leave the symlink's own metadata as created.
			continue
		default:
			continue // Non-regular files are skipped
		}
		if err != nil {
			return err
		}

		// Never restore metadata through a symlink (GHSA-jh75-xv39-vhvx).
		fi, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			continue
		}

		// Change access time and modification time if possible (error ignored).
		// A directory's time changes again when the entries inside it, or a
		// directory inside it, are written, so record it and restore the time
		// of the last entry for each directory once extraction ends.
		if header.Typeflag == tar.TypeDir {
			dirTimes = append(dirTimes, dirTime{path: name, atime: header.AccessTime, mtime: header.ModTime})
		} else {
			_ = root.Chtimes(name, header.AccessTime, header.ModTime)
		}

		// The entries below a directory that its owner cannot read, write or
		// search would fail to extract. Give the owner access now and set the
		// mode after the last entry. A directory that was already there keeps
		// its mode unless permissions are preserved.
		if header.Typeflag == tar.TypeDir && (preservePermissions || !existed) {
			mode := fi.Mode()
			if preservePermissions {
				mode = header.FileInfo().Mode()
			}
			if mode&0700 != 0700 {
				if err := root.Chmod(name, fi.Mode()|0700); err != nil {
					return err
				}
				dirModes = append(dirModes, dirMode{path: name, mode: mode})
				continue
			}
		}

		// Restore full mode bits. header.Mode holds POSIX mode bits, so it is
		// converted through header.FileInfo().Mode() rather than cast, the same
		// way the entry was created above.
		if preservePermissions && (header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeGNUSparse || header.Typeflag == tar.TypeDir) {
			if err := root.Chmod(name, header.FileInfo().Mode()); err != nil {
				return err
			}
		}
	}
}

// dirMode is the mode to set on a directory once all entries are extracted.
type dirMode struct {
	path string // the path inside the root
	mode os.FileMode
}

// dirTime is the times to set on a directory once all entries are extracted.
type dirTime struct {
	path  string // the path inside the root
	atime time.Time
	mtime time.Time
}

// restoreDirTimes sets the times of dirs, the last recorded directory first so
// that a directory is set after the directories inside it, which would change
// its mtime. Only the last entry recorded for a directory is applied, so a
// directory named by several entries keeps the time of the last one. A path
// that is no longer a directory is skipped, so a symlink is never followed
// (GHSA-jh75-xv39-vhvx). Errors setting the times are ignored, like those of
// the entries extracted above.
func restoreDirTimes(root *os.Root, dirPath string, times []dirTime) error {
	restored := make(map[string]struct{}, len(times))
	for i := len(times) - 1; i >= 0; i-- {
		if _, ok := restored[times[i].path]; ok {
			continue
		}
		restored[times[i].path] = struct{}{}
		if err := checkSymlinkEscape(dirPath, filepath.Join(root.Name(), times[i].path)); err != nil {
			return err
		}
		fi, err := root.Lstat(times[i].path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if !fi.IsDir() {
			continue
		}
		_ = root.Chtimes(times[i].path, times[i].atime, times[i].mtime)
	}
	return nil
}

// restoreDirModes sets the modes of dirs, the last recorded directory first so
// that a directory is set after the directories inside it. A path that is no
// longer a directory is skipped, so a symlink is never followed.
func restoreDirModes(root *os.Root, dirPath string, dirs []dirMode) error {
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := checkSymlinkEscape(dirPath, filepath.Join(root.Name(), dirs[i].path)); err != nil {
			return err
		}
		fi, err := root.Lstat(dirs[i].path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if !fi.IsDir() {
			continue
		}
		if err := root.Chmod(dirs[i].path, dirs[i].mode); err != nil {
			return err
		}
	}
	return nil
}

// extractHardLink creates a hard link at name, a path inside root, to the file
// named by linkname. Unlike a symlink target, a tar hard link target is a path
// from the archive root, the same convention as entry names, so it is resolved
// against dirPath and not against the directory of the link.
func extractHardLink(root *os.Root, dirRel, dirPath, dirName, name, linkname string) error {
	rel, err := resolveRelToBase(dirPath, dirName, linkname)
	if err != nil {
		return err
	}
	if err := checkSymlinkEscape(dirPath, filepath.Join(dirPath, rel)); err != nil {
		return err
	}
	target := filepath.Join(dirRel, rel)
	// link(2) may follow a symlink target on some platforms, and the checks
	// above only inspect the ancestors of target, so refuse a symlink target.
	info, err := root.Lstat(target)
	if err != nil {
		return fmt.Errorf("hard link %q: %w", linkname, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("hard link target %q is a symbolic link", linkname)
	}
	return root.Link(target, name)
}

// resolveRelToBase ensures the target path is in the base path,
// returning its relative path to the base path.
// target can be either an absolute path or a relative path.
func resolveRelToBase(baseAbs, baseRel, target string) (string, error) {
	base := baseRel
	if filepath.IsAbs(target) {
		// ensure base and target are consistent
		base = baseAbs
	}
	path, err := filepath.Rel(base, target)
	if err != nil {
		return "", err
	}
	cleanPath := filepath.ToSlash(filepath.Clean(path))
	if cleanPath == ".." || strings.HasPrefix(cleanPath, "../") {
		return "", fmt.Errorf("%q is outside of %q", target, baseRel)
	}

	// No symbolic link allowed in the relative path
	dir := filepath.Dir(path)
	for dir != "." {
		if info, err := os.Lstat(filepath.Join(baseAbs, dir)); err != nil {
			if !os.IsNotExist(err) {
				return "", err
			}
		} else if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("no symbolic link allowed between %q and %q", baseRel, target)
		}
		dir = filepath.Dir(dir)
	}

	return path, nil
}

// ensureLinkPath ensures the target path pointed by the link is in the base
// path. It returns target path if validated.
func ensureLinkPath(baseAbs, baseRel, link, target string) (string, error) {
	// resolve link
	path := target
	if !filepath.IsAbs(target) {
		path = filepath.Join(filepath.Dir(link), target)
	}
	// ensure path is under baseAbs or baseRel
	if _, err := resolveRelToBase(baseAbs, baseRel, path); err != nil {
		return "", err
	}
	return target, nil
}

// removeSymlink removes path if it is a symlink, so that a subsequent write to
// path does not follow it. It is a no-op if path does not exist or is not a
// symlink.
func removeSymlink(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("failed to remove symlink %s: %w", path, err)
	}
	return nil
}

// checkSymlinkEscape returns ErrPathTraversalDisallowed if resolving symlinks
// in target's ancestor directories causes it to escape base. target may not
// yet exist, so symlinks are resolved on its deepest existing ancestor.
func checkSymlinkEscape(base, target string) error {
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // base doesn't exist yet; no symlinks to follow
		}
		return err
	}
	realTarget, err := realPathForWrite(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(realBase, realTarget)
	if err != nil {
		return ErrPathTraversalDisallowed
	}
	rel = filepath.ToSlash(rel)
	if strings.HasPrefix(rel, "../") || rel == ".." {
		return ErrPathTraversalDisallowed
	}
	return nil
}

// realPathForWrite resolves symlinks in the deepest existing ancestor of path
// and returns the resulting absolute path. Non-existent path components are
// appended verbatim, matching the semantics of a file about to be created.
func realPathForWrite(path string) (string, error) {
	dir := filepath.Dir(path)
	suffix := filepath.Base(path)
	for {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(real, suffix), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return path, nil // reached filesystem root
		}
		suffix = filepath.Join(filepath.Base(dir), suffix)
		dir = parent
	}
}

// makeDirIn creates the directory name inside root.
func makeDirIn(root *os.Root, name string, perm os.FileMode) error {
	// MkdirAll follows a terminal symlink and returns nil if it resolves to
	// an existing directory, so a directory entry whose path was already
	// created as a symlink by an earlier archive entry would silently reuse
	// that link, and the metadata restored afterwards would be applied to the
	// directory it points to (GHSA-jh75-xv39-vhvx). Remove any such symlink
	// first so a real directory is created at name, as writeFileIn does for
	// regular files.
	if err := removeSymlinkIn(root, name); err != nil {
		return err
	}
	// root.MkdirAll accepts permission bits only, not the os.ModeDir of a tar
	// header. The special bits are set afterwards when permissions are
	// preserved.
	return root.MkdirAll(name, perm.Perm())
}

// dirPrefix returns the prefix of every path inside dir, which must be lexically
// clean. Only the root of a file system already ends with a separator.
func dirPrefix(dir string) string {
	sep := string(filepath.Separator)
	return strings.TrimSuffix(dir, sep) + sep
}

type extractedSymlink struct {
	name   string
	target string
}

// recheckSymlinks re-validates all extracted symlinks once the full archive has
// been extracted. Later archive entries can populate or retarget intermediate
// symlinks in a way that causes an earlier link to resolve outside the
// extraction directory.
func recheckSymlinks(root *os.Root, dirPath string, links []extractedSymlink) error {
	rootDir := filepath.Clean(root.Name())
	rootPrefix := dirPrefix(rootDir)
	var errs []error
	for _, l := range links {
		clean := filepath.ToSlash(filepath.Clean(l.name))
		if filepath.IsAbs(l.name) || clean == ".." || strings.HasPrefix(clean, "../") {
			return ErrPathTraversalDisallowed
		}
		linkPath := filepath.Join(rootDir, l.name)
		if !strings.HasPrefix(linkPath, rootPrefix) {
			return ErrPathTraversalDisallowed
		}
		fi, err := root.Lstat(l.name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if err := checkResolvedLinkEscape(dirPath, linkPath); err != nil {
			_ = root.Remove(l.name)
			errs = append(errs, fmt.Errorf("symlink %q to %q: %w", l.name, l.target, err))
		}
	}
	return errors.Join(errs...)
}

// checkResolvedLinkEscape is checkLinkEscape for a link that may still be
// dangling: it resolves the link as far as it exists instead of accepting it.
func checkResolvedLinkEscape(base, link string) error {
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return err
	}
	hops := 0
	realLink, _, err := resolvePartial(link, &hops)
	if err != nil {
		return err
	}
	return checkRelWithinBase(realBase, realLink)
}

// resolvePartial resolves the absolute path p component by component, the way
// the kernel does, up to the first component that does not exist, and appends
// the rest verbatim. complete reports whether every component existed. A ".."
// after a missing component is rejected: what it climbs out of is not known
// until a later write creates that component.
func resolvePartial(p string, hops *int) (resolved string, complete bool, err error) {
	vol := filepath.VolumeName(p)
	cur := vol + string(filepath.Separator)
	parts := strings.Split(filepath.ToSlash(p[len(vol):]), "/")
	for i, c := range parts {
		switch c {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, c)
		fi, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			return finishPartial(cur, parts[i:])
		}
		if err != nil {
			return "", false, err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", false, err
		}
		*hops++
		if *hops > 40 {
			return "", false, ErrPathTraversalDisallowed
		}
		if !filepath.IsAbs(target) {
			// Concatenate rather than Join: Join would clean ".." lexically.
			target = cur + string(filepath.Separator) + target
		}
		cur, complete, err = resolvePartial(target, hops)
		if err != nil {
			return "", false, err
		}
		if !complete {
			return finishPartial(cur, parts[i+1:])
		}
	}
	return cur, true, nil
}

func finishPartial(cur string, rest []string) (string, bool, error) {
	for _, r := range rest {
		if r == ".." {
			return "", false, ErrPathTraversalDisallowed
		}
	}
	return filepath.Join(append([]string{cur}, rest...)...), false, nil
}

// makeSymlinkIn creates the symlink name inside root, pointing to target. An
// existing file or symlink at name is replaced, as tar does. An existing
// directory is not: replacing a directory with a link would redirect whatever
// is extracted into it later, for example the entries of another layer
// unpacked below it.
//
// link is the absolute path of name, and the symlink must resolve inside
// dirPath, the directory the lexical check on target bounds it to.
func makeSymlinkIn(root *os.Root, name, target, dirPath, link string) error {
	err := root.Symlink(target, name)
	if errors.Is(err, fs.ErrExist) {
		fi, statErr := root.Lstat(name)
		if statErr != nil {
			return statErr
		}
		if fi.IsDir() {
			return fmt.Errorf("symlink %q would replace a directory: %w", name, ErrPathTraversalDisallowed)
		}
		// link already exists, remove the old one and try again
		if err := root.Remove(name); err != nil {
			return err
		}
		err = root.Symlink(target, name)
	}
	if err != nil {
		return err
	}
	// The target was checked lexically, but the kernel resolves ".." after a
	// symlink from where that symlink points, so a target that is inside the
	// extraction directory as text can resolve outside of it. root refuses to
	// follow such a link, so writes through it already fail; remove it as
	// well, so that it is not left for whoever reads the extracted files.
	if err := checkLinkEscape(dirPath, link); err != nil {
		_ = root.Remove(name)
		return fmt.Errorf("symlink %q to %q: %w", name, target, err)
	}
	return nil
}

// checkLinkEscape returns ErrPathTraversalDisallowed if the symlink link,
// resolved the way the kernel resolves it, points outside base. A dangling
// link is accepted: it is checked when a write goes through it and re-checked
// once extraction completes.
func checkLinkEscape(base, link string) error {
	realLink, err := filepath.EvalSymlinks(link)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return err
	}
	return checkRelWithinBase(realBase, realLink)
}

func checkRelWithinBase(realBase, realLink string) error {
	rel, err := filepath.Rel(realBase, realLink)
	if err != nil {
		return ErrPathTraversalDisallowed
	}
	rel = filepath.ToSlash(rel)
	if strings.HasPrefix(rel, "../") || rel == ".." {
		return ErrPathTraversalDisallowed
	}
	return nil
}

// removeSymlinkIn removes name inside root if it is a symlink, so that a
// subsequent write to name does not follow it. It is a no-op if name does not
// exist or is not a symlink.
func removeSymlinkIn(root *os.Root, name string) error {
	fi, err := root.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	if err := root.Remove(name); err != nil {
		return fmt.Errorf("failed to remove symlink %s: %w", name, err)
	}
	return nil
}

// createNoFollowIn creates or truncates the file name inside root for writing
// with the given permission, failing instead of writing through a symlink at
// its final component.
func createNoFollowIn(root *os.Root, name string, perm os.FileMode) (*os.File, error) {
	fp, err := openNoFollowIn(root, name, perm)
	if err != nil {
		return nil, err
	}
	if err := fp.Truncate(0); err != nil {
		fp.Close()
		return nil, err
	}
	return fp, nil
}

// openNoFollowIn opens the file name inside root for writing without truncating
// it, creating it with the given permission if needed, and failing instead of
// following a symlink at its final component.
//
// The file is opened with O_CREATE even if it is known to exist, since Linux
// only refuses to open a file that another user planted in a shared directory
// such as /tmp when that flag is set (fs.protected_regular).
//
// root refuses a symlink that resolves outside it, but follows one that stays
// inside, even with O_NOFOLLOW, so the write could still land on another file
// in the working directory. The file must therefore only be truncated once name
// is confirmed to be the opened regular file. A symlink planted after the open
// no longer matters, as the write goes to the opened file.
// (GHSA-2hhj-vj64-hx3j)
func openNoFollowIn(root *os.Root, name string, perm os.FileMode) (fp *os.File, err error) {
	fp, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE, perm)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			fp.Close()
		}
	}()

	fi, err := fp.Stat()
	if err != nil {
		return nil, err
	}
	lfi, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !lfi.Mode().IsRegular() || !os.SameFile(fi, lfi) {
		return nil, fmt.Errorf("%s is not a regular file: %w", name, ErrPathTraversalDisallowed)
	}
	return fp, nil
}

// createTempIn creates a temporary file inside root and returns it with its
// name. The caller removes it.
func createTempIn(root *os.Root) (*os.File, string, error) {
	name := ".oras_file_" + rand.Text()
	fp, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, "", err
	}
	return fp, name, nil
}

// overwriteFile replaces the content of fp, the file name inside root described
// by fi, with the content of tmp, which has the given size, and closes fp.
// tmpName is the name of tmp inside root, or empty if tmp is elsewhere.
func overwriteFile(root *os.Root, name string, fi os.FileInfo, fp, tmp *os.File, tmpName string, size int64, buf []byte) error {
	// Write what exceeds the old size first. If the disk is full, that can be
	// undone, and the rest needs no more space.
	oldSize := fi.Size()
	err := copyRange(fp, tmp, oldSize, size, buf)
	kept := err != nil && fp.Truncate(oldSize) == nil
	if err == nil {
		// The old content is lost from here on.
		err = copyRange(fp, tmp, 0, min(oldSize, size), buf)
	}
	if err == nil {
		err = fp.Truncate(size)
	}
	// Some file systems only report a failed write, such as an exceeded quota,
	// on close.
	if closeErr := fp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		return nil
	}

	// The disk may be full. Moving tmp needs no space. The setuid and setgid
	// bits are not kept, as the owner may differ.
	if tmpName != "" && tmp.Chmod(fi.Mode().Perm()) == nil && root.Rename(tmpName, name) == nil {
		return nil
	}
	if kept {
		return err
	}
	// Do not leave a partly written file, which looks like a pulled one.
	if removeErr := root.Remove(name); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return errors.Join(err, fmt.Errorf("failed to remove %s: %w", name, removeErr))
	}
	return err
}

// copyRange copies the bytes of src from offset start to end to the same
// offset of dst. It does nothing if start is not before end.
func copyRange(dst, src *os.File, start, end int64, buf []byte) error {
	if start >= end {
		return nil
	}
	n, err := ioutil.CopyWithBuffer(io.NewOffsetWriter(dst, start), io.NewSectionReader(src, start, end-start), buf)
	if err == nil && n < end-start {
		return io.ErrUnexpectedEOF
	}
	return err
}

// writeFileIn writes content to the file name inside root.
func writeFileIn(root *os.Root, name string, r io.Reader, perm os.FileMode, buf []byte) (err error) {
	// Opening a file follows a terminal symlink, so a regular-file entry whose
	// path was already created as a symlink by an earlier archive entry would
	// be written through that link (GHSA-m37j-52j7-pjw7). Remove any such
	// symlink first so the content is written to a regular file at name
	// itself. A link planted after this check is followed, but only inside
	// root.
	if err := removeSymlinkIn(root, name); err != nil {
		return err
	}
	const flag = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	// root.OpenFile accepts permission bits only. The special bits are set
	// afterwards when permissions are preserved.
	perm = perm.Perm()
	file, err := root.OpenFile(name, flag, perm)
	if errors.Is(err, fs.ErrPermission) {
		// A read-only file, such as one written by an earlier extraction of
		// the same directory, cannot be truncated. Replace it, as tar does.
		if root.Remove(name) == nil {
			file, err = root.OpenFile(name, flag, perm)
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
	}()

	_, err = ioutil.CopyWithBuffer(file, r, buf)
	return err
}

// parseTarDigest parses the digest of an uncompressed tar stream, as recorded
// in the specified directory digest annotation. It returns an error wrapping
// [errdef.ErrUnsupported] if the digest algorithm is not available, and an
// error wrapping [errdef.ErrInvalidDigest] if the value is malformed.
func parseTarDigest(key, checksum string) (digest.Digest, error) {
	d, err := digest.Parse(checksum)
	switch {
	case err == nil:
		return d, nil
	case errors.Is(err, digest.ErrDigestUnsupported):
		return "", fmt.Errorf("%s %q: %v: %w", key, checksum, err, errdef.ErrUnsupported)
	default:
		return "", fmt.Errorf("%s %q: %v: %w", key, checksum, err, errdef.ErrInvalidDigest)
	}
}
