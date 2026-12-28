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

// Package file provides implementation of a content store based on file system.
package file

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/internal/cas"
	"oras.land/oras-go/v2/internal/graph"
	"oras.land/oras-go/v2/internal/ioutil"
	"oras.land/oras-go/v2/internal/resolver"
)

// bufPool is a pool of byte buffers that can be reused for copying content
// between files.
var bufPool = sync.Pool{
	New: func() any {
		// the buffer size should be larger than or equal to 128 KiB
		// for performance considerations.
		// we choose 1 MiB here so there will be less disk I/O.
		buffer := make([]byte, 1<<20) // buffer size = 1 MiB
		return &buffer
	},
}

const (
	// AnnotationDigest is the annotation key for the digest of the uncompressed content.
	AnnotationDigest = "io.deis.oras.content.digest"
	// AnnotationUnpack is the annotation key for indication of unpacking.
	AnnotationUnpack = "io.deis.oras.content.unpack"
	// defaultBlobMediaType specifies the default blob media type.
	defaultBlobMediaType = ocispec.MediaTypeImageLayer
	// defaultBlobDirMediaType specifies the default blob directory media type.
	defaultBlobDirMediaType = ocispec.MediaTypeImageLayerGzip
	// defaultFallbackPushSizeLimit specifies the default size limit for pushing no-name contents.
	defaultFallbackPushSizeLimit = 1 << 22 // 4 MiB
)

// Store represents a file system based store, which implements `oras.Target`.
//
// In the file store, the contents described by names are location-addressed
// by file paths. Meanwhile, the file paths are mapped to a virtual CAS
// where all metadata are stored in the memory.
//
// A pushed file must not overlap another pushed name: pushing a file whose
// path lies inside the path of another pushed name, or a name whose path
// contains a pushed file, fails with [ErrDuplicateName]. For example, "data"
// unpacked as a directory and "data/a.txt" pushed as a file are rejected, even
// when the contents would not clash, because the store cannot tell which push
// writes last. Directories unpacked into one another, such as "a" and "a/b",
// are allowed: layers are meant to overlay each other, and the symlinks of
// every unpacked layer are checked again after each one.
//
// The contents that are not described by names are stored in a fallback storage,
// which is a limited memory CAS by default.
// As all the metadata are stored in the memory, the file store
// cannot be restored from the file system.
//
// After use, the file store needs to be closed by calling the [Store.Close] function.
// The file store cannot be used after being closed.
type Store struct {
	// TarReproducible controls if the tarballs generated
	// for the added directories are reproducible.
	// When specified, some metadata such as change time
	// will be removed from the files in the tarballs. Default value: false.
	TarReproducible bool
	// AllowPathTraversalOnWrite controls if path traversal is allowed
	// when writing files. When specified, writing files
	// outside the working directory will be allowed. Default value: false.
	AllowPathTraversalOnWrite bool
	// DisableOverwrite controls if push operations can overwrite existing files.
	// When specified, saving files to existing paths will be disabled.
	// Default value: false.
	DisableOverwrite bool
	// ForceCAS controls if files with same content but different names are
	// deduped after push operations. When a DAG is copied between CAS
	// targets, nodes are deduped by content. By default, file store restores
	// deduped successor files after a node is copied. This may result in two
	// files with identical content. If this is not the desired behavior,
	// ForceCAS can be specified to enforce CAS style dedup.
	// Default value: false.
	ForceCAS bool
	// IgnoreNoName controls if push operations should ignore descriptors
	// without a name. When specified, corresponding content will be discarded.
	// Otherwise, content will be saved to a fallback storage.
	// A typical scenario is pulling an arbitrary artifact masqueraded as OCI
	// image to file store. This option can be specified to discard unnamed
	// manifest and config file, while leaving only named layer files.
	// Default value: false.
	IgnoreNoName bool
	// SkipUnpack controls if push operations should skip unpacking files. This
	// value overrides the [AnnotationUnpack].
	// Default value: false.
	SkipUnpack bool
	// PreservePermissions controls whether to preserve file permissions when unpacking,
	// disregarding the active umask, similar to tar's `--preserve-permissions`
	PreservePermissions bool

	workingDir    string          // the working directory of the file store
	closed        int32           // if the store is closed - 0: false, 1: true.
	digestToPath  sync.Map        // map[digest.Digest]string
	nameToStatus  sync.Map        // map[string]*nameStatus
	tmpFiles      sync.Map        // map[string]bool
	pushedMu      sync.Mutex      // protects pushedPaths and pushedParents
	pushedPaths   map[string]bool // write path of pushed names -> unpacked as a directory
	pushedParents map[string]bool // parents of every checked path; never removed, as an extra one only costs a full comparison

	symlinksLock sync.Mutex
	symlinks     map[string]layerSymlink // symlinks of unpacked layers by path

	fallbackStorage content.Storage
	resolver        content.TagResolver
	graph           *graph.Memory
}

// layerSymlink is a symlink extracted from an unpacked layer.
type layerSymlink struct {
	root    string // the directory name is relative to
	name    string
	target  string
	dirPath string // the extraction directory the symlink must resolve inside
}

// nameStatus contains a flag indicating if a name exists,
// and a RWMutex protecting it.
type nameStatus struct {
	sync.RWMutex
	exists bool
}

// New creates a file store, using a default limited memory CAS
// as the fallback storage for contents without names.
// When pushing content without names, the size of content being pushed
// cannot exceed the default size limit: 4 MiB.
func New(workingDir string) (*Store, error) {
	return NewWithFallbackLimit(workingDir, defaultFallbackPushSizeLimit)
}

// NewWithFallbackLimit creates a file store, using a default
// limited memory CAS as the fallback storage for contents without names.
// When pushing content without names, the size of content being pushed
// cannot exceed the size limit specified by the `limit` parameter.
func NewWithFallbackLimit(workingDir string, limit int64) (*Store, error) {
	m := cas.NewMemory()
	ls := content.LimitStorage(m, limit)
	return NewWithFallbackStorage(workingDir, ls)
}

// NewWithFallbackStorage creates a file store,
// using the provided fallback storage for contents without names.
func NewWithFallbackStorage(workingDir string, fallbackStorage content.Storage) (*Store, error) {
	workingDirAbs, err := filepath.Abs(workingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve absolute path for %s: %w", workingDir, err)
	}

	return &Store{
		workingDir:      workingDirAbs,
		fallbackStorage: fallbackStorage,
		resolver:        resolver.NewMemory(),
		graph:           graph.NewMemory(),
	}, nil
}

// Close closes the file store and cleans up all the temporary files used by it.
// The store cannot be used after being closed.
// This function is not go-routine safe.
func (s *Store) Close() error {
	if s.isClosedSet() {
		return nil
	}
	s.setClosed()

	var errs []string
	s.tmpFiles.Range(func(name, _ any) bool {
		if err := os.Remove(name.(string)); err != nil {
			errs = append(errs, err.Error())
		}
		return true
	})

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Fetch fetches the content identified by the descriptor.
// It returns [content.ErrMismatchedDigest] if the size of the file on disk
// differs from the size in the descriptor, for example because the file was
// replaced after it was stored. A replacement of the same size is not detected.
func (s *Store) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	if s.isClosedSet() {
		return nil, ErrStoreClosed
	}

	// if the target has name, check if the name exists.
	name := target.Annotations[ocispec.AnnotationTitle]
	if name != "" && !s.nameExists(name) {
		return nil, fmt.Errorf("%s: %s: %w", name, target.MediaType, errdef.ErrNotFound)
	}

	// check if the content exists in the store
	val, exists := s.digestToPath.Load(target.Digest)
	if exists {
		path := val.(string)

		fp, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("%s: %s: %w", target.Digest, target.MediaType, errdef.ErrNotFound)
			}
			return nil, err
		}

		// hashing the file on every fetch is too expensive, so only compare sizes
		fi, err := fp.Stat()
		if err != nil {
			fp.Close()
			return nil, err
		}
		if fi.Size() != target.Size {
			fp.Close()
			return nil, fmt.Errorf("%s: %s: %s has size %d, want %d: %w", target.Digest, target.MediaType, path, fi.Size(), target.Size, content.ErrMismatchedDigest)
		}

		return fp, nil
	}

	// if the content does not exist in the store,
	// then fall back to the fallback storage.
	return s.fallbackStorage.Fetch(ctx, target)
}

// Push pushes the content, matching the expected descriptor.
// If name is not specified in the descriptor, the content will be pushed to
// the fallback storage by default, or will be discarded when
// Store.IgnoreNoName is true.
func (s *Store) Push(ctx context.Context, expected ocispec.Descriptor, content io.Reader) error {
	if s.isClosedSet() {
		return ErrStoreClosed
	}

	if err := s.push(ctx, expected, content); err != nil {
		if !errors.Is(err, errSkipUnnamed) {
			return err
		}
		// The unnamed node is discarded, but the named successors of a
		// manifest that were deduped by content must still be restored. The
		// manifest is not stored, so it is read from the pushed content.
		if !s.ForceCAS {
			if err := s.restoreDuplicates(ctx, readerFetcher(content), expected); err != nil {
				return fmt.Errorf("failed to restore duplicated file: %w", err)
			}
		}
		return nil
	}

	if !s.ForceCAS {
		if err := s.restoreDuplicates(ctx, s, expected); err != nil {
			return fmt.Errorf("failed to restore duplicated file: %w", err)
		}
	}

	return s.graph.Index(ctx, s, expected)
}

// push pushes the content, matching the expected descriptor.
// If name is not specified in the descriptor, the content will be pushed to
// the fallback storage by default, or will be discarded when
// Store.IgnoreNoName is true.
func (s *Store) push(ctx context.Context, expected ocispec.Descriptor, content io.Reader) error {
	name := expected.Annotations[ocispec.AnnotationTitle]
	if name == "" {
		if s.IgnoreNoName {
			return errSkipUnnamed
		}
		return s.fallbackStorage.Push(ctx, expected, content)
	}

	// check the status of the name
	status := s.status(name)
	status.Lock()
	defer status.Unlock()

	if status.exists {
		return fmt.Errorf("%s: %w", name, ErrDuplicateName)
	}

	target, err := s.resolveWritePath(name)
	if err != nil {
		return fmt.Errorf("failed to resolve path for writing: %w", err)
	}

	unpack := expected.Annotations[AnnotationUnpack] == "true" && !s.SkipUnpack
	if err := s.reservePushedPath(name, target, unpack); err != nil {
		return err
	}

	if unpack {
		err = s.pushDir(name, target, expected, content)
	} else {
		err = s.pushFile(target, expected, content)
	}
	if err != nil {
		s.releasePushedPath(target)
		return err
	}

	// update the name status as existed
	status.exists = true
	return nil
}

// reservePushedPath returns ErrDuplicateName if target lies inside, or
// contains, a path that was pushed or is being pushed, and either of the two
// is a file. Pushes run concurrently and in any order, so such an overlap is
// rejected even when it would not overwrite a file. Directories unpacked into
// one another are allowed, as layers are meant to overlay each other. Otherwise
// it records target in the same critical section, so concurrent pushes cannot
// both pass the check. Names that resolve to the same path are rejected by
// status.
func (s *Store) reservePushedPath(name, target string, unpack bool) error {
	s.pushedMu.Lock()
	defer s.pushedMu.Unlock()

	if s.pushedPaths == nil {
		s.pushedPaths = make(map[string]bool)
		s.pushedParents = make(map[string]bool)
	}

	for path, dir := target, filepath.Dir(target); dir != path; path, dir = dir, filepath.Dir(dir) {
		if isDir, ok := s.pushedPaths[dir]; ok && !(unpack && isDir) {
			return fmt.Errorf("%s: overlaps %s: %w", name, dir, ErrDuplicateName)
		}
		s.pushedParents[dir] = true
	}
	// comparing target with every pushed path is slow in a store with many
	// files, so only do it if one of them can be inside target
	if s.pushedParents[target] {
		for path, isDir := range s.pushedPaths {
			if !(unpack && isDir) && isNestedPath(target, path) {
				return fmt.Errorf("%s: overlaps %s: %w", name, path, ErrDuplicateName)
			}
		}
	}
	s.pushedPaths[target] = unpack
	return nil
}

// releasePushedPath removes the reservation of a push that failed.
func (s *Store) releasePushedPath(target string) {
	s.pushedMu.Lock()
	defer s.pushedMu.Unlock()

	delete(s.pushedPaths, target)
}

// isNestedPath returns true if path lies strictly inside the directory dir.
// Both must be lexically clean.
func isNestedPath(dir, path string) bool {
	return path != dir && strings.HasPrefix(path, dirPrefix(dir))
}

// restoreDuplicates restores successor files with same content but different
// names. The content of desc is fetched from fetcher.
// See Store.ForceCAS for more info.
func (s *Store) restoreDuplicates(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) error {
	successors, err := content.Successors(ctx, fetcher, desc)
	if err != nil {
		return err
	}
	for _, successor := range successors {
		name := successor.Annotations[ocispec.AnnotationTitle]
		if name == "" || s.nameExists(name) {
			continue
		}
		if err := func() error {
			desc := ocispec.Descriptor{
				MediaType: successor.MediaType,
				Digest:    successor.Digest,
				Size:      successor.Size,
			}
			rc, err := s.Fetch(ctx, desc)
			if err != nil {
				return fmt.Errorf("%q: %s: %w", name, desc.MediaType, err)
			}
			defer rc.Close()
			if err := s.push(ctx, successor, rc); err != nil {
				return fmt.Errorf("%q: %s: %w", name, desc.MediaType, err)
			}
			return nil
		}(); err != nil {
			switch {
			case errors.Is(err, errdef.ErrNotFound):
				// allow pushing manifests before blobs
			case errors.Is(err, ErrDuplicateName):
				// in case multiple goroutines are pushing or restoring the same
				// named content, the error is ignored
			default:
				return err
			}
		}
	}
	return nil
}

// readerFetcher returns a fetcher that reads the content of a node being
// pushed from r.
func readerFetcher(r io.Reader) content.Fetcher {
	return content.FetcherFunc(func(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
		return io.NopCloser(r), nil
	})
}

// Exists returns true if the described content exists.
func (s *Store) Exists(ctx context.Context, target ocispec.Descriptor) (bool, error) {
	if s.isClosedSet() {
		return false, ErrStoreClosed
	}

	// if the target has name, check if the name exists.
	name := target.Annotations[ocispec.AnnotationTitle]
	if name != "" && !s.nameExists(name) {
		return false, nil
	}

	// check if the content exists in the store
	_, exists := s.digestToPath.Load(target.Digest)
	if exists {
		return true, nil
	}

	// if the content does not exist in the store,
	// then fall back to the fallback storage.
	return s.fallbackStorage.Exists(ctx, target)
}

// Resolve resolves a reference to a descriptor.
func (s *Store) Resolve(ctx context.Context, ref string) (ocispec.Descriptor, error) {
	if s.isClosedSet() {
		return ocispec.Descriptor{}, ErrStoreClosed
	}

	if ref == "" {
		return ocispec.Descriptor{}, errdef.ErrMissingReference
	}

	return s.resolver.Resolve(ctx, ref)
}

// Tag tags a descriptor with a reference string.
func (s *Store) Tag(ctx context.Context, desc ocispec.Descriptor, ref string) error {
	if s.isClosedSet() {
		return ErrStoreClosed
	}

	if ref == "" {
		return errdef.ErrMissingReference
	}

	exists, err := s.Exists(ctx, desc)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%s: %s: %w", desc.Digest, desc.MediaType, errdef.ErrNotFound)
	}

	return s.resolver.Tag(ctx, desc, ref)
}

// Predecessors returns the nodes directly pointing to the current node.
// Predecessors returns nil without error if the node does not exists in the
// store.
func (s *Store) Predecessors(ctx context.Context, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	if s.isClosedSet() {
		return nil, ErrStoreClosed
	}

	return s.graph.Predecessors(ctx, node)
}

// Add adds a file or a directory into the file store.
// Hard links within the directory are treated as regular files.
func (s *Store) Add(ctx context.Context, name, mediaType, path string) (ocispec.Descriptor, error) {
	if s.isClosedSet() {
		return ocispec.Descriptor{}, ErrStoreClosed
	}

	if name == "" {
		return ocispec.Descriptor{}, ErrMissingName
	}

	// check the status of the name
	status := s.status(name)
	status.Lock()
	defer status.Unlock()

	if status.exists {
		return ocispec.Descriptor{}, fmt.Errorf("%s: %w", name, ErrDuplicateName)
	}

	if path == "" {
		path = name
	}
	path = s.absPath(path)

	fi, err := os.Stat(path)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("failed to stat %s: %w", path, err)
	}

	// generate descriptor
	var desc ocispec.Descriptor
	if fi.IsDir() {
		desc, err = s.descriptorFromDir(ctx, name, mediaType, path)
	} else {
		desc, err = s.descriptorFromFile(fi, mediaType, path)
	}
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("failed to generate descriptor from %s: %w", path, err)
	}

	if desc.Annotations == nil {
		desc.Annotations = make(map[string]string)
	}
	desc.Annotations[ocispec.AnnotationTitle] = name

	// update the name status as existed
	status.exists = true
	return desc, nil
}

// saveFile saves content matching the descriptor to the given file.
func (s *Store) saveFile(fp *os.File, expected ocispec.Descriptor, content io.Reader) (err error) {
	defer func() {
		closeErr := fp.Close()
		if err == nil {
			err = closeErr
		}
	}()
	path := fp.Name()

	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	if err := ioutil.CopyBuffer(fp, content, *buf, expected); err != nil {
		return fmt.Errorf("failed to copy content to %s: %w", path, err)
	}

	s.digestToPath.Store(expected.Digest, path)
	return nil
}

// pushFile saves content matching the descriptor to the target path.
//
// resolveWritePath checks the ancestors of target once, but an unpacked layer
// pushed concurrently can replace one of them with a symlink afterwards, so
// every operation on target goes through a root bounded by the working
// directory. A path that resolves outside it then fails instead of creating,
// truncating or removing a file there.
//
// The working directory root still follows a symlink that stays inside it, so
// a parent directory replaced during the download could make a later removal
// by path delete a file that the pull did not create. The parent directory of
// target is therefore opened once, before the download, and the file is
// created in and removed from that directory.
func (s *Store) pushFile(target string, expected ocispec.Descriptor, content io.Reader) (err error) {
	root, rel, err := s.openFileRoot(target)
	if err != nil {
		return err
	}
	defer func() {
		closeErr := root.Close()
		if err == nil {
			err = closeErr
		}
	}()

	dir, name := filepath.Dir(rel), filepath.Base(rel)
	parent := root
	if dir != "." {
		if err := root.MkdirAll(dir, 0777); err != nil {
			return fmt.Errorf("failed to ensure directories of the target path: %w", err)
		}
		if parent, err = root.OpenRoot(dir); err != nil {
			return fmt.Errorf("failed to open the directory of the target path: %w", err)
		}
		defer func() {
			closeErr := parent.Close()
			if err == nil {
				err = closeErr
			}
		}()
	}

	// A symlink at target itself, e.g. one planted by an earlier unpacked
	// layer, would redirect the write. Replace such a symlink with a regular
	// file, and refuse to follow one planted after this check.
	// (GHSA-2hhj-vj64-hx3j)
	if err := removeSymlinkIn(parent, name); err != nil {
		return err
	}
	fp, err := createNoFollowIn(parent, name, 0666)
	if err != nil {
		return fmt.Errorf("failed to create file %s: %w", target, err)
	}

	if err := s.saveFile(fp, expected, content); err != nil {
		// Do not leave content that failed verification, or was only partly
		// written, at the target path, where it looks like a pulled file.
		if removeErr := parent.Remove(name); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errors.Join(err, fmt.Errorf("failed to remove %s: %w", target, removeErr))
		}
		return err
	}
	return nil
}

// pushDir saves content matching the descriptor to the target directory.
func (s *Store) pushDir(name, target string, expected ocispec.Descriptor, content io.Reader) (err error) {
	root, dirRel, err := s.openExtractionRoot(target)
	if err != nil {
		return err
	}
	defer func() {
		closeErr := root.Close()
		if err == nil {
			err = closeErr
		}
	}()

	// A symlink at target would make the directory, and everything extracted
	// into it, resolve outside the working directory. (GHSA-2hhj-vj64-hx3j)
	if err := removeSymlinkIn(root, dirRel); err != nil {
		return err
	}
	if err := root.MkdirAll(dirRel, 0777); err != nil {
		return fmt.Errorf("failed to ensure directories of the target path: %w", err)
	}

	gz, err := s.tempFile()
	if err != nil {
		return err
	}

	gzPath := gz.Name()
	// the digest of the gz is verified while saving
	if err := s.saveFile(gz, expected, content); err != nil {
		return fmt.Errorf("failed to save gzip to %s: %w", gzPath, err)
	}

	checksum := expected.Annotations[AnnotationDigest]
	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	var symlinks []extractedSymlink
	if err = extractTarGzipIn(root, dirRel, target, name, gzPath, checksum, *buf, s.PreservePermissions, &symlinks); err != nil {
		err = fmt.Errorf("failed to extract tar to %s: %w", target, err)
	}
	// A layer that failed halfway may already have replaced a symlink.
	if linkErr := s.recheckLayerSymlinks(root, target, symlinks); linkErr != nil {
		return errors.Join(err, linkErr)
	}
	return err
}

// recheckLayerSymlinks records the symlinks that a layer extracted to dirPath,
// then re-validates those of every layer unpacked so far. A later layer can
// replace a symlink that a link of an earlier layer resolves through, so that
// the earlier link points outside its extraction directory. Such a link is
// removed.
func (s *Store) recheckLayerSymlinks(root *os.Root, dirPath string, extracted []extractedSymlink) error {
	s.symlinksLock.Lock()
	defer s.symlinksLock.Unlock()

	if s.symlinks == nil {
		s.symlinks = make(map[string]layerSymlink)
	}
	for _, l := range extracted {
		// a missing target means the link was removed or replaced since
		if target, err := root.Readlink(l.name); err == nil {
			s.symlinks[filepath.Join(root.Name(), l.name)] = layerSymlink{
				root:    root.Name(),
				name:    l.name,
				target:  target,
				dirPath: dirPath,
			}
		}
	}

	// Removing a link changes how the links that go through it resolve. Find
	// every escaping link before removing any, so that none is left dangling,
	// and repeat, as a link can also start to escape because of a removal.
	var errs []error
	links := maps.Clone(s.symlinks)
	for {
		escaping := escapingSymlinks(links)
		if len(escaping) == 0 {
			return errors.Join(errs...)
		}
		for _, path := range escaping {
			l := links[path]
			delete(links, path)
			errs = append(errs, fmt.Errorf("symlink %q to %q: %w", path, l.target, ErrPathTraversalDisallowed))
			if err := removeLayerSymlink(l); err != nil {
				errs = append(errs, err)
			}
		}
	}
}

// escapingSymlinks returns the sorted paths of the links that resolve outside
// their extraction directory.
func escapingSymlinks(links map[string]layerSymlink) []string {
	var paths []string
	for path, l := range links {
		// A link that was replaced belongs to the layer that replaced it. One
		// that cannot be resolved, for example because it is below a regular
		// file or an unreadable directory, does not lead anywhere.
		if target, err := os.Readlink(path); err != nil || target != l.target {
			continue
		}
		if err := checkResolvedLinkEscape(l.dirPath, path); errors.Is(err, ErrPathTraversalDisallowed) {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

// removeLayerSymlink removes l without following a symlink out of its root.
func removeLayerSymlink(l layerSymlink) error {
	root, err := os.OpenRoot(l.root)
	if err != nil {
		return err
	}
	defer root.Close()

	err = removeSymlinkIn(root, l.name)
	if !errors.Is(err, os.ErrPermission) {
		return err
	}
	// The layer may have left the directory of the link read-only. Give the
	// owner access for the removal, then restore the mode.
	dir := filepath.Dir(l.name)
	fi, err := root.Stat(dir)
	if err != nil {
		return err
	}
	if err := root.Chmod(dir, fi.Mode()|0700); err != nil {
		return err
	}
	return errors.Join(removeSymlinkIn(root, l.name), root.Chmod(dir, fi.Mode()))
}

// openExtractionRoot opens the directory that bounds the extraction of a
// directory to target, and returns it with the path of target inside it.
//
// The bound is the working directory, not target itself: target is created
// before the layer is read, and an entry of this or another layer can replace
// it with a symlink in the meantime. Opening target would follow that link.
//
// When path traversal is allowed, target can be outside the working directory
// and is used as the bound instead.
func (s *Store) openExtractionRoot(target string) (*os.Root, string, error) {
	base, err := filepath.Abs(s.workingDir)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == ".." || strings.HasPrefix(filepath.ToSlash(rel), "../") {
		if !s.AllowPathTraversalOnWrite {
			return nil, "", ErrPathTraversalDisallowed
		}
		// A symlink at target would be followed by os.OpenRoot.
		// (GHSA-2hhj-vj64-hx3j)
		if err := removeSymlink(target); err != nil {
			return nil, "", err
		}
		base, rel = target, "."
	}
	if err := ensureDir(base); err != nil {
		return nil, "", fmt.Errorf("failed to ensure directories of the target path: %w", err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", err
	}
	return root, rel, nil
}

// openFileRoot opens the directory that bounds the write of a file to target,
// and returns it with the path of target inside it.
//
// The bound is the working directory, as for openExtractionRoot. When path
// traversal is allowed, target can be outside the working directory, and its
// parent directory is used as the bound instead.
func (s *Store) openFileRoot(target string) (*os.Root, string, error) {
	base, err := filepath.Abs(s.workingDir)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(filepath.ToSlash(rel), "../") {
		if !s.AllowPathTraversalOnWrite {
			return nil, "", ErrPathTraversalDisallowed
		}
		base, rel = filepath.Dir(target), filepath.Base(target)
	}
	if err := ensureDir(base); err != nil {
		return nil, "", fmt.Errorf("failed to ensure directories of the target path: %w", err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", err
	}
	return root, rel, nil
}

// descriptorFromDir generates descriptor from the given directory.
func (s *Store) descriptorFromDir(ctx context.Context, name, mediaType, dir string) (desc ocispec.Descriptor, err error) {
	// make a temp file to store the gzip
	gz, err := s.tempFile()
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer func() {
		closeErr := gz.Close()
		if err == nil {
			err = closeErr
		}
	}()

	// compress the directory
	gzDigester := digest.Canonical.Digester()
	gzw := gzip.NewWriter(io.MultiWriter(gz, gzDigester.Hash()))
	defer func() {
		closeErr := gzw.Close()
		if err == nil {
			err = closeErr
		}
	}()

	tarDigester := digest.Canonical.Digester()
	tw := io.MultiWriter(gzw, tarDigester.Hash())
	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	if err := tarDirectory(ctx, dir, name, tw, s.TarReproducible, *buf); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("failed to tar %s: %w", dir, err)
	}

	// flush all
	if err := gzw.Close(); err != nil {
		return ocispec.Descriptor{}, err
	}
	if err := gz.Sync(); err != nil {
		return ocispec.Descriptor{}, err
	}

	fi, err := gz.Stat()
	if err != nil {
		return ocispec.Descriptor{}, err
	}

	// map gzip digest to gzip path
	gzDigest := gzDigester.Digest()
	s.digestToPath.Store(gzDigest, gz.Name())

	// generate descriptor
	if mediaType == "" {
		mediaType = defaultBlobDirMediaType
	}

	return ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    gzDigest, // digest for the compressed content
		Size:      fi.Size(),
		Annotations: map[string]string{
			AnnotationDigest: tarDigester.Digest().String(), // digest fot the uncompressed content
			AnnotationUnpack: "true",                        // the content needs to be unpacked
		},
	}, nil
}

// descriptorFromFile generates descriptor from the given file.
func (s *Store) descriptorFromFile(fi os.FileInfo, mediaType, path string) (desc ocispec.Descriptor, err error) {
	fp, err := os.Open(path)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer func() {
		closeErr := fp.Close()
		if err == nil {
			err = closeErr
		}
	}()

	dgst, err := digest.FromReader(fp)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	// map digest to file path
	s.digestToPath.Store(dgst, path)

	// generate descriptor
	if mediaType == "" {
		mediaType = defaultBlobMediaType
	}

	return ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    dgst,
		Size:      fi.Size(),
	}, nil
}

// resolveWritePath resolves the path to write for the given name.
func (s *Store) resolveWritePath(name string) (string, error) {
	path := s.absPath(name)
	if !s.AllowPathTraversalOnWrite {
		base, err := filepath.Abs(s.workingDir)
		if err != nil {
			return "", err
		}
		target, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(base, target)
		if err != nil {
			return "", ErrPathTraversalDisallowed
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "../") || rel == ".." {
			return "", ErrPathTraversalDisallowed
		}
		// The lexical check above prevents "../" escapes but does not resolve
		// symlinks. A symlink component under workingDir (e.g. "out" -> "/outside")
		// passes the lexical check yet directs writes outside workingDir.
		// Re-check after resolving symlinks in the parent path to close that gap.
		if err := checkSymlinkEscape(base, target); err != nil {
			return "", err
		}
	}
	if s.DisableOverwrite {
		if _, err := os.Stat(path); err == nil {
			return "", ErrOverwriteDisallowed
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	return path, nil
}

// status returns the nameStatus for the given name.
// It is keyed by the path the name is written to, so names that alias the
// same file, such as "a.txt" and "./a.txt", share a status.
func (s *Store) status(name string) *nameStatus {
	v, _ := s.nameToStatus.LoadOrStore(s.absPath(name), &nameStatus{sync.RWMutex{}, false})
	status := v.(*nameStatus)
	return status
}

// nameExists returns if the given name exists in the file store.
func (s *Store) nameExists(name string) bool {
	status := s.status(name)
	status.RLock()
	defer status.RUnlock()

	return status.exists
}

// tempFile creates a temp file with the file name format "oras_file_randomString",
// and returns the pointer to the temp file.
func (s *Store) tempFile() (*os.File, error) {
	tmp, err := os.CreateTemp("", "oras_file_*")
	if err != nil {
		return nil, err
	}

	s.tmpFiles.Store(tmp.Name(), true)
	return tmp, nil
}

// absPath returns the absolute path of the path.
//
// The result is always lexically clean. resolveWritePath checks the cleaned
// path, so the path written to must be the same one: the kernel resolves ".."
// after following symlinks, so a raw "<symlink>/.." can point elsewhere.
func (s *Store) absPath(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(s.workingDir, path)
}

// isClosedSet returns true if the `closed` flag is set, otherwise returns false.
func (s *Store) isClosedSet() bool {
	return atomic.LoadInt32(&s.closed) == 1
}

// setClosed sets the `closed` flag.
func (s *Store) setClosed() {
	atomic.StoreInt32(&s.closed, 1)
}

// ensureDir ensures the directories of the path exists.
func ensureDir(path string) error {
	return os.MkdirAll(path, 0777)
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
