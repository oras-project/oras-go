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
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/cas"
	"github.com/oras-project/oras-go/v3/internal/descriptor"
	"github.com/oras-project/oras-go/v3/internal/graph"
	"github.com/oras-project/oras-go/v3/internal/ioutil"
	"github.com/oras-project/oras-go/v3/internal/resolver"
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
	AnnotationDigest = "land.oras.content.digest"
	// AnnotationUnpack is the annotation key for indication of unpacking.
	AnnotationUnpack = "land.oras.content.unpack"
	// AnnotationDigestLegacy is the annotation key used before v3 for the
	// digest of the uncompressed content. It is still written by Add and read
	// by Push so that artifacts interoperate with older clients.
	//
	// Deprecated: use AnnotationDigest instead.
	AnnotationDigestLegacy = "io.deis.oras.content.digest"
	// AnnotationUnpackLegacy is the annotation key used before v3 for the
	// indication of unpacking. It is still written by Add and read by Push so
	// that artifacts interoperate with older clients.
	//
	// Deprecated: use AnnotationUnpack instead.
	AnnotationUnpackLegacy = "io.deis.oras.content.unpack"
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
	// TarModTime, when not nil, sets the upper bound for the timestamps in the
	// tarballs generated for the added directories. Any entry with a
	// modification time later than TarModTime is clamped down to TarModTime,
	// while entries older than it are left unchanged. Access and change times
	// are set to the same clamped value.
	// This allows callers to implement SOURCE_DATE_EPOCH style reproducible
	// builds. Reference: https://reproducible-builds.org/specs/source-date-epoch/
	// TarModTime takes precedence over TarReproducible when both are set.
	// Default value: nil.
	TarModTime *time.Time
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
	// MaxUnpackSize limits unpacking a directory layer during Push. The
	// decompressed tar stream and the sum of entry sizes are each capped at
	// this value, so a normal file is not counted twice. The stream count
	// includes headers and, when a content digest is present, the padding
	// drained after the end-of-archive marker. A sparse hole counts only
	// toward the entry-size cap. A value less than or equal to zero, the
	// default, means no limit.
	//
	// A Push that exceeds this limit returns [errdef.ErrSizeExceedsLimit] and
	// can leave a partially extracted directory, as other extraction errors do.
	MaxUnpackSize int64

	workingDir      string                   // the working directory of the file store
	digestAlgorithm digest.Algorithm         // the algorithm for digests computed by Add
	closed          int32                    // if the store is closed - 0: false, 1: true.
	digestToPath    sync.Map                 // map[digest.Digest]string
	nameToStatus    sync.Map                 // map[string]*nameStatus
	tmpFiles        sync.Map                 // map[string]bool
	pushedMu        sync.Mutex               // protects pushedPaths, pushedParents and pushedNames
	pushedPaths     map[string]pushedPath    // write path of pushed names -> unpacked state and digest
	pushedParents   map[string]bool          // parents of every checked path; never removed, as an extra one only costs a full comparison
	pushedNames     map[string]digest.Digest // requested path of each push -> its digest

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

// nameStatus contains a flag indicating if a name exists, the digest of its
// content, whether it was pushed as an unpacked directory, and a RWMutex
// protecting them.
type nameStatus struct {
	sync.RWMutex
	exists   bool
	digest   digest.Digest
	unpacked bool
}

// pushedPath is a write path reserved by push.
type pushedPath struct {
	unpacked bool
	digest   digest.Digest
}

// New creates a file store with the default options: SHA-256 digests and a
// limited memory CAS as the fallback storage for contents without names.
// When pushing content without names, the size of content being pushed
// cannot exceed the default size limit: 4 MiB.
//
// Use [NewWithOptions] to configure the store.
func New(workingDir string) (*Store, error) {
	return NewWithOptions(workingDir, StoreOptions{})
}

// StoreOptions contains options for [NewWithOptions].
// The zero value gives the same store as [New].
type StoreOptions struct {
	// DigestAlgorithm is the algorithm used for the digests that [Store.Add]
	// computes: the digest of an added file, and both the digest of a packed
	// directory and its [AnnotationDigest] annotation.
	//
	// It governs Add only. Content received via [Store.Push] keeps the digest
	// of its descriptor, whatever the algorithm, so a file store is not
	// guaranteed to hold content of a single algorithm.
	//
	// If empty, [digest.Canonical] (SHA-256) is used. Otherwise it must be
	// one of SHA-256, SHA-384 and SHA-512, and must be available, which
	// requires its hash package to be linked into the binary (for example by
	// importing crypto/sha512). Unsupported or unavailable algorithms make
	// [NewWithOptions] return [errdef.ErrUnsupported].
	DigestAlgorithm digest.Algorithm

	// FallbackStorage is the storage for contents without names.
	// If nil, a limited memory CAS is used, with the size limit set by
	// FallbackLimit.
	//
	// For a fallback storage without a size limit, set it to an unlimited
	// store such as memory.New() from package
	// github.com/oras-project/oras-go/v3/content/memory.
	//
	// FallbackStorage and FallbackLimit cannot both be set.
	FallbackStorage content.Storage

	// FallbackLimit is the size limit, in bytes, of the default fallback
	// storage, which is used when FallbackStorage is nil.
	// If zero, the default size limit, 4 MiB, is used. It must not be
	// negative.
	//
	// FallbackStorage and FallbackLimit cannot both be set.
	FallbackLimit int64
}

// NewWithOptions creates a file store with the given options.
//
// It returns [errdef.ErrUnsupported] if opts.DigestAlgorithm is not supported
// or not available, and [ErrInvalidStoreOptions] if both opts.FallbackStorage
// and opts.FallbackLimit are set, or if opts.FallbackLimit is negative.
func NewWithOptions(workingDir string, opts StoreOptions) (*Store, error) {
	alg := opts.DigestAlgorithm
	if alg == "" {
		alg = digest.Canonical
	}
	if !descriptor.IsSupportedAlgorithm(alg) || !alg.Available() {
		return nil, fmt.Errorf("digest algorithm %q: %w", alg, errdef.ErrUnsupported)
	}
	if opts.FallbackLimit < 0 {
		return nil, fmt.Errorf("negative FallbackLimit %d: %w", opts.FallbackLimit, ErrInvalidStoreOptions)
	}
	if opts.FallbackStorage != nil && opts.FallbackLimit != 0 {
		return nil, fmt.Errorf("FallbackStorage and FallbackLimit are mutually exclusive: %w", ErrInvalidStoreOptions)
	}

	fallbackStorage := opts.FallbackStorage
	if fallbackStorage == nil {
		limit := opts.FallbackLimit
		if limit == 0 {
			limit = defaultFallbackPushSizeLimit
		}
		fallbackStorage = content.LimitStorage(cas.NewMemory(), limit)
	}

	workingDirAbs, err := filepath.Abs(workingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve absolute path for %s: %w", workingDir, err)
	}
	return &Store{
		workingDir:      workingDirAbs,
		digestAlgorithm: alg,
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
	name := descriptorName(target)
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
	name := descriptorName(expected)
	if name == "" {
		if s.IgnoreNoName {
			return errSkipUnnamed
		}
		return s.fallbackStorage.Push(ctx, expected, content)
	}

	dirAnnots, err := resolveDirAnnotations(expected.Annotations)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	originalTarget, err := s.resolveWritePathRaw(name)
	if err != nil {
		return fmt.Errorf("%s: failed to resolve path for writing: %w", name, err)
	}
	// Resolve symlinks in the existing components of target before using it
	// as the identity of the pushed name. The filesystem resolves "alias" to
	// "real", so "alias/file" and "real/file" are the same file and must share
	// a path reservation; a symlink left behind by a failed extraction must
	// not let the second name overwrite the first.
	target, err := s.canonicalWritePath(originalTarget)
	if err != nil {
		return fmt.Errorf("%s: failed to resolve path for writing: %w", name, err)
	}

	unpack := dirAnnots.unpack && !s.SkipUnpack

	// Check both the status of the requested path and of its canonical path.
	// The requested path keeps the behavior of Add, which records a name as
	// written; the canonical path catches a name that reaches the same file
	// through a symlink. Lock in path order so concurrent pushes that share a
	// canonical path cannot deadlock.
	originalStatus := s.statusPath(originalTarget)
	canonicalStatus := s.statusPath(target)
	first, second := originalStatus, canonicalStatus
	if target < originalTarget {
		first, second = canonicalStatus, originalStatus
	}
	first.Lock()
	defer first.Unlock()
	if second != first {
		second.Lock()
		defer second.Unlock()
	}

	// Check the requested name before the status loop: pushing the same name
	// twice is a duplicate even when it unpacked a directory, and must take
	// precedence over DisableOverwrite like it does on main.
	if err := s.checkPushedName(name, originalTarget, expected.Digest); err != nil {
		return err
	}

	for _, status := range []*nameStatus{originalStatus, canonicalStatus} {
		if !status.exists {
			continue
		}
		// Unpacked directories may overlay each other, including through a
		// symlinked parent. A duplicate of the same requested name is rejected
		// when the push reserves its paths.
		if unpack && status.unpacked {
			continue
		}
		return duplicateNameError(name, status.digest, expected.Digest)
	}

	// Keep the duplicate-name check before the overwrite check: a name that
	// this store already pushed is a duplicate even when DisableOverwrite is
	// set, and callers such as restoreDuplicates rely on ErrDuplicateName.
	if err := s.checkOverwrite(originalTarget); err != nil {
		return fmt.Errorf("%s: failed to resolve path for writing: %w", name, err)
	}

	// Reserve both the name's own path and its canonical path. The canonical
	// path catches pushes that alias an already pushed file; the original path
	// catches a later push of the alias itself, which would replace the symlink
	// the earlier push resolved through.
	added, err := s.reservePushedPaths(name, unpack, expected.Digest, originalTarget, target)
	if err != nil {
		return err
	}

	if unpack {
		err = s.pushDir(name, target, expected, dirAnnots.checksumKey, dirAnnots.checksum, content)
	} else {
		err = s.pushFile(ctx, target, expected, content)
	}
	if err != nil {
		s.releasePushedPaths(originalTarget, added...)
		return err
	}

	// Record the requested name so Fetch finds it. The canonical path is
	// reserved in pushedPaths instead of being marked as a name, so Add keeps
	// treating names as written.
	originalStatus.exists = true
	originalStatus.digest = expected.Digest
	originalStatus.unpacked = unpack
	return nil
}

// duplicateNameError returns the error for pushing a name that already exists.
// Matching content also matches errdef.ErrAlreadyExists, as on main.
func duplicateNameError(name string, existing, incoming digest.Digest) error {
	if existing == incoming {
		return fmt.Errorf("%s: %w: %w", name, ErrDuplicateName, errdef.ErrAlreadyExists)
	}
	return fmt.Errorf("%s: %w", name, ErrDuplicateName)
}

// checkPushedName returns a duplicate-name error if the requested path has
// already been reserved by a push that is still in force. pushedNames stores
// the digest because an overlay through a symlink can overwrite the status
// digest.
func (s *Store) checkPushedName(name, originalTarget string, expectedDigest digest.Digest) error {
	s.pushedMu.Lock()
	defer s.pushedMu.Unlock()

	if existingDigest, ok := s.pushedNames[originalTarget]; ok {
		return duplicateNameError(name, existingDigest, expectedDigest)
	}
	return nil
}

// reservePushedPaths returns ErrDuplicateName if any target lies inside, or
// contains, a path that was pushed or is being pushed, and either of the two
// is a file. Pushes run concurrently and in any order, so such an overlap is
// rejected even when it would not overwrite a file. Directories unpacked into
// one another, or over the same directory through a symlink, are allowed, as
// layers are meant to overlay each other. Otherwise it records every target in
// the same critical section, so concurrent pushes cannot both pass the check.
// Names that resolve to the same path are rejected by status or by an
// existing path reservation. The returned paths are the ones this push added,
// so a failed push releases only them.
func (s *Store) reservePushedPaths(name string, unpack bool, expectedDigest digest.Digest, originalTarget, target string) ([]string, error) {
	s.pushedMu.Lock()
	defer s.pushedMu.Unlock()

	if s.pushedPaths == nil {
		s.pushedPaths = make(map[string]pushedPath)
		s.pushedParents = make(map[string]bool)
	}
	if s.pushedNames == nil {
		s.pushedNames = make(map[string]digest.Digest)
	}
	if existingDigest, ok := s.pushedNames[originalTarget]; ok {
		return nil, duplicateNameError(name, existingDigest, expectedDigest)
	}

	var paths []string
	seen := make(map[string]struct{}, 2)
	targets := []string{originalTarget, target}
	for _, target := range targets {
		if target == "" {
			continue
		}
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		paths = append(paths, target)
	}

	// Check every path before recording any, so a rejected push leaves no
	// partial reservation.
	for _, target := range paths {
		if existing, ok := s.pushedPaths[target]; ok && !(unpack && existing.unpacked) {
			return nil, duplicateNameError(name, existing.digest, expectedDigest)
		}
		if err := s.checkPushedPathOverlap(name, target, unpack); err != nil {
			return nil, err
		}
	}
	// A push can reserve two paths for the same file (an alias path and its
	// canonical path); reject if they overlap each other.
	for i, a := range paths {
		for _, b := range paths[i+1:] {
			if isNestedPath(a, b) || isNestedPath(b, a) {
				return nil, fmt.Errorf("%s: overlaps %s: %w", name, b, ErrDuplicateName)
			}
		}
	}
	var added []string
	for _, target := range paths {
		if _, ok := s.pushedPaths[target]; !ok {
			added = append(added, target)
			s.pushedPaths[target] = pushedPath{unpacked: unpack, digest: expectedDigest}
		}
		for path, dir := target, filepath.Dir(target); dir != path; path, dir = dir, filepath.Dir(dir) {
			s.pushedParents[dir] = true
		}
	}
	s.pushedNames[originalTarget] = expectedDigest
	return added, nil
}

// checkPushedPathOverlap reports an overlap between target and the paths
// already recorded by push.
func (s *Store) checkPushedPathOverlap(name, target string, unpack bool) error {
	for path, dir := target, filepath.Dir(target); dir != path; path, dir = dir, filepath.Dir(dir) {
		if existing, ok := s.pushedPaths[dir]; ok && !(unpack && existing.unpacked) {
			return fmt.Errorf("%s: overlaps %s: %w", name, dir, ErrDuplicateName)
		}
	}
	// comparing target with every pushed path is slow in a store with many
	// files, so only do it if one of them can be inside target
	if s.pushedParents[target] {
		for path, existing := range s.pushedPaths {
			if !(unpack && existing.unpacked) && isNestedPath(target, path) {
				return fmt.Errorf("%s: overlaps %s: %w", name, path, ErrDuplicateName)
			}
		}
	}
	return nil
}

// releasePushedPaths removes the name and path reservations of a push that
// failed. targets are only the paths that push added, so a shared reservation
// from an earlier push is kept.
func (s *Store) releasePushedPaths(originalTarget string, targets ...string) {
	s.pushedMu.Lock()
	defer s.pushedMu.Unlock()

	delete(s.pushedNames, originalTarget)
	for _, target := range targets {
		delete(s.pushedPaths, target)
	}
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
		name := descriptorName(successor)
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
	name := descriptorName(target)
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
// Names are compared as written: Add only reads the file, so two names that
// resolve to the same file through a symlink are distinct names.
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
	status.digest = desc.Digest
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
func (s *Store) pushFile(ctx context.Context, target string, expected ocispec.Descriptor, content io.Reader) (err error) {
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

	// Overwriting a file truncates it, so keep it until the new content is
	// verified.
	if fi, err := parent.Lstat(name); err == nil && fi.Mode().IsRegular() {
		return s.replaceFile(ctx, parent, name, fi, expected, content)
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

// replaceFile overwrites name, an existing regular file inside parent described
// by fi, with content matching the descriptor. The file is left untouched
// unless the content is complete and verified.
//
// The verified content is copied into the file rather than renamed over it, to
// keep its owner, permissions and hard links, and since a file that is a mount
// point cannot be renamed over.
func (s *Store) replaceFile(ctx context.Context, parent *os.Root, name string, fi os.FileInfo, expected ocispec.Descriptor, content io.Reader) error {
	// Open the file first, so that one that is not writable fails before the
	// download.
	fp, err := openNoFollowIn(parent, name, 0666)
	if err != nil {
		return fmt.Errorf("failed to open file %s: %w", filepath.Join(parent.Name(), name), err)
	}
	defer fp.Close()
	path := fp.Name()

	// Use the directory of the file, as the default directory for temporary
	// files may be too small, unless only the file itself is writable.
	tmp, tmpName, dirErr := createTempIn(parent)
	if dirErr == nil {
		defer func() { _ = parent.Remove(tmpName) }()
	} else if tmp, err = s.tempFile(); err != nil {
		return fmt.Errorf("failed to create a temporary file: %w; %w", dirErr, err)
	}
	defer tmp.Close()

	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	if err := ioutil.CopyBuffer(tmp, content, *buf, expected); err != nil {
		return fmt.Errorf("failed to copy content to %s: %w", path, err)
	}
	// Some file systems, such as NFS, only report a failed write on close.
	// Close the temporary file while the existing one is still intact.
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to copy content to %s: %w", path, err)
	}
	if tmpName != "" {
		tmp, err = parent.OpenFile(tmpName, os.O_RDWR, 0)
	} else {
		tmp, err = os.Open(tmp.Name())
	}
	if err != nil {
		return fmt.Errorf("failed to open the temporary file: %w", err)
	}
	defer tmp.Close()
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := overwriteFile(parent, name, fi, fp, tmp, tmpName, expected.Size, *buf); err != nil {
		return fmt.Errorf("failed to copy content to %s: %w", path, err)
	}
	s.digestToPath.Store(expected.Digest, path)
	return nil
}

// dirAnnotations holds the directory annotations of a descriptor, resolved
// from both the current and the deprecated annotation keys.
type dirAnnotations struct {
	unpack      bool
	checksum    string
	checksumKey string
}

// resolveDirAnnotations resolves the directory annotations of a descriptor.
// [AnnotationDigest] and [AnnotationUnpack] take precedence over
// [AnnotationDigestLegacy] and [AnnotationUnpackLegacy] when non-empty.
// It returns an error if both unpack annotations imply different decisions
// or both non-empty digest annotations conflict while unpacking is enabled.
func resolveDirAnnotations(annotations map[string]string) (dirAnnotations, error) {
	var resolved dirAnnotations

	unpack := annotations[AnnotationUnpack]
	legacyUnpack := annotations[AnnotationUnpackLegacy]

	if unpack != "" && legacyUnpack != "" &&
		(unpack == "true") != (legacyUnpack == "true") {
		return resolved, fmt.Errorf("conflicting %s and %s annotations: %q != %q",
			AnnotationUnpack, AnnotationUnpackLegacy, unpack, legacyUnpack)
	}

	if unpack == "" {
		unpack = legacyUnpack
	}
	resolved.unpack = unpack == "true"

	if !resolved.unpack {
		return resolved, nil
	}

	checksum := annotations[AnnotationDigest]
	legacyChecksum := annotations[AnnotationDigestLegacy]

	switch {
	case checksum != "" && legacyChecksum != "" && checksum != legacyChecksum:
		return resolved, fmt.Errorf("conflicting %s and %s annotations: %q != %q: %w",
			AnnotationDigest, AnnotationDigestLegacy, checksum, legacyChecksum, errdef.ErrInvalidDigest)
	case checksum != "":
		resolved.checksum = checksum
		resolved.checksumKey = AnnotationDigest
	case legacyChecksum != "":
		resolved.checksum = legacyChecksum
		resolved.checksumKey = AnnotationDigestLegacy
	}

	return resolved, nil
}

// pushDir saves content matching the descriptor to the target directory.
// checksum, when not empty, is the expected digest of the uncompressed content.
func (s *Store) pushDir(name, target string, expected ocispec.Descriptor, checksumKey, checksum string, content io.Reader) (err error) {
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

	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	var symlinks []extractedSymlink
	if err = extractTarGzipIn(root, dirRel, target, name, gzPath, checksumKey, checksum, *buf, s.PreservePermissions, s.MaxUnpackSize, &symlinks); err != nil {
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
	base := s.workingDir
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
	base := s.workingDir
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

// returns upper bound for the timestamps in the tarballs generated for the added directories.
func (s *Store) tarModTime() *time.Time {
	if s.TarModTime != nil {
		return s.TarModTime
	}

	// to ensure reproducible builds when TarModTime is not set, use zero time
	if s.TarReproducible {
		return &time.Time{}
	}
	return nil
}

// descriptorFromDir generates descriptor from the given directory.
func (s *Store) descriptorFromDir(ctx context.Context, name, mediaType, dir string) (desc ocispec.Descriptor, err error) {
	// the walk does not descend into a root that is a symlink
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return ocispec.Descriptor{}, err
	}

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
	gzDigester := s.digestAlgorithm.Digester()
	gzw := gzip.NewWriter(io.MultiWriter(gz, gzDigester.Hash()))
	defer func() {
		closeErr := gzw.Close()
		if err == nil {
			err = closeErr
		}
	}()

	tarDigester := s.digestAlgorithm.Digester()
	tw := io.MultiWriter(gzw, tarDigester.Hash())
	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	if err := tarDirectory(ctx, dir, name, tw, s.tarModTime(), *buf); err != nil {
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

	tarDigest := tarDigester.Digest().String()
	return ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    gzDigest, // digest for the compressed content
		Size:      fi.Size(),
		Annotations: map[string]string{
			AnnotationDigest:       tarDigest, // digest for the uncompressed content
			AnnotationUnpack:       "true",    // the content needs to be unpacked
			AnnotationDigestLegacy: tarDigest,
			AnnotationUnpackLegacy: "true",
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

	dgst, err := s.digestAlgorithm.FromReader(fp)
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
	path, err := s.resolveWritePathRaw(name)
	if err != nil {
		return "", err
	}
	if err := s.checkOverwrite(path); err != nil {
		return "", err
	}
	return path, nil
}

// resolveWritePathRaw resolves the path to write for the given name without
// applying DisableOverwrite. push runs the overwrite check after its
// duplicate-name check, so the error precedence for an existing name is
// unchanged.
func (s *Store) resolveWritePathRaw(name string) (string, error) {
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
		// (GHSA-8xwf-rjm4-xvhv)
		if err := checkSymlinkEscape(base, target); err != nil {
			return "", err
		}
	}
	return path, nil
}

// checkOverwrite returns ErrOverwriteDisallowed when DisableOverwrite is set
// and path already exists.
func (s *Store) checkOverwrite(path string) error {
	if s.DisableOverwrite {
		if _, err := os.Stat(path); err == nil {
			return ErrOverwriteDisallowed
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// canonicalWritePath resolves symlinks in the existing components of path's
// parent and appends the final component verbatim, so that a dangling alias
// still maps to the path it points at while a symlink at the final component
// keeps its existing replace-don't-follow semantics. The result is expressed
// relative to the resolved working directory and joined back onto
// s.workingDir, so callers that compare it with the (possibly symlinked)
// working directory still see a contained path. The resolved path must stay
// inside workingDir unless path traversal is allowed.
func (s *Store) canonicalWritePath(path string) (string, error) {
	// A title of "." resolves to the working directory itself. Resolving its
	// parent would step above the working directory, and for a symlinked
	// working directory would leave the resolved base immediately.
	if filepath.Clean(path) == filepath.Clean(s.workingDir) {
		return path, nil
	}
	dir := filepath.Dir(path)
	hops := 0
	resolvedDir, _, err := resolvePartial(dir, &hops)
	if err != nil {
		if s.AllowPathTraversalOnWrite && errors.Is(err, ErrPathTraversalDisallowed) {
			return path, nil
		}
		return "", err
	}
	resolved := filepath.Join(resolvedDir, filepath.Base(path))
	baseHops := 0
	realBase, _, err := resolvePartial(s.workingDir, &baseHops)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realBase, resolved)
	if err != nil {
		if s.AllowPathTraversalOnWrite {
			return resolved, nil
		}
		return "", ErrPathTraversalDisallowed
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == ".." || strings.HasPrefix(relSlash, "../") {
		if s.AllowPathTraversalOnWrite {
			return resolved, nil
		}
		return "", ErrPathTraversalDisallowed
	}
	return filepath.Join(s.workingDir, rel), nil
}

// status returns the nameStatus for the given name, keyed by the path the name
// names literally. Add only reads the file, so two names that resolve to the
// same file through a symlink are different names there. Push checks the
// canonical path separately because it writes.
func (s *Store) status(name string) *nameStatus {
	return s.statusPath(s.absPath(name))
}

// statusPath returns the nameStatus keyed by the given canonical path.
func (s *Store) statusPath(path string) *nameStatus {
	v, _ := s.nameToStatus.LoadOrStore(path, &nameStatus{})
	status := v.(*nameStatus)
	return status
}

// nameExists returns if the given name exists in the file store.
func (s *Store) nameExists(name string) bool {
	return s.statusExists(s.absPath(name))
}

// statusExists reports whether the nameStatus at path exists.
func (s *Store) statusExists(path string) bool {
	status := s.statusPath(path)
	status.RLock()
	defer status.RUnlock()
	return status.exists
}

func descriptorName(desc ocispec.Descriptor) string {
	if descriptor.IsManifest(desc) {
		return ""
	}
	return desc.Annotations[ocispec.AnnotationTitle]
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
