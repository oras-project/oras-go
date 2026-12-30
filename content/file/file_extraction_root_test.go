//go:build !windows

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

// The store creates the extraction root of an unpack layer before it reads the
// layer. While that directory is still empty, a symlink entry whose path is
// the root, in the same layer or in another layer whose tree contains the
// root, could replace it, and the rest of the layer was then written wherever
// the link resolved.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content/memory"
)

// unpackLayer is a gzipped tar blob with the descriptor of an unpack layer.
type unpackLayer struct {
	desc ocispec.Descriptor
	blob []byte
}

// newUnpackLayer builds a layer that the file store unpacks into the
// directory named title.
func newUnpackLayer(t *testing.T, title string, headers ...*tar.Header) unpackLayer {
	t.Helper()

	var tarball bytes.Buffer
	tw := tar.NewWriter(&tarball)
	for _, h := range headers {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(bytes.Repeat([]byte{'x'}, int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	var blob bytes.Buffer
	zw := gzip.NewWriter(&blob)
	if _, err := zw.Write(tarball.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	return unpackLayer{
		desc: ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageLayerGzip,
			Digest:    digest.FromBytes(blob.Bytes()),
			Size:      int64(blob.Len()),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: title,
				AnnotationUnpack:        "true",
				AnnotationDigest:        digest.FromBytes(tarball.Bytes()).String(),
			},
		},
		blob: blob.Bytes(),
	}
}

func symlinkHeader(name, target string) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777}
}

func regularHeader(name string, size int64) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: size}
}

// rootReplacingLayers returns the two layers of the first form. The helper
// layer, titled "a", plants a/s -> ".". The payload layer, titled title, names
// its root as its first entry, a symlink to rootTarget: as text the target is
// the root itself, but the kernel resolves it through a/s elsewhere.
func rootReplacingLayers(t *testing.T, title, rootTarget string, padding int64) (helper, payload unpackLayer) {
	t.Helper()
	helper = newUnpackLayer(t, "a", symlinkHeader("a/s", "."))
	headers := []*tar.Header{
		symlinkHeader(title, rootTarget),
		regularHeader(title+"/created.txt", 8),
		regularHeader(title+"/existing.txt", 8),
	}
	if padding > 0 {
		headers = append(headers, regularHeader(title+"/padding.bin", padding))
	}
	return helper, newUnpackLayer(t, title, headers...)
}

// overlappingLayers returns the two layers of the second form. The outer
// layer, titled "a", plants a/s -> "." and a/b, a symlink that is a/b as text
// and two levels above the working directory for the kernel. The inner layer
// is titled "a/b" and holds regular files only.
func overlappingLayers(t *testing.T, outerRepeats int, padding int64) (outer, inner unpackLayer) {
	t.Helper()
	headers := []*tar.Header{symlinkHeader("a/s", ".")}
	for range max(outerRepeats, 1) {
		headers = append(headers, symlinkHeader("a/b", "s/s/s/../../../b"))
	}
	outer = newUnpackLayer(t, "a", headers...)
	innerHeaders := []*tar.Header{regularHeader("a/b/created.txt", 8)}
	if padding > 0 {
		innerHeaders = append(innerHeaders, regularHeader("a/b/padding.bin", padding))
	}
	return outer, newUnpackLayer(t, "a/b", innerHeaders...)
}

// sandbox returns a working directory and the directory named name two
// levels above it, which the layers target.
func sandbox(t *testing.T, name string) (workingDir, outside string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workingDir = filepath.Join(dir, "x", "y", "store")
	outside = filepath.Join(dir, "x", name)
	for _, d := range []string{workingDir, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "existing.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	return workingDir, outside
}

// assertOutsideUntouched fails the test if a layer created or changed a file
// in outside.
func assertOutsideUntouched(t *testing.T, outside string) {
	t.Helper()
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "existing.txt" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("files outside the working directory = %v, want [existing.txt]", names)
	}
	got, err := os.ReadFile(filepath.Join(outside, "existing.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original" {
		t.Errorf("existing.txt outside the working directory = %q, want %q", got, "original")
	}
}

func newTestStore(t *testing.T, workingDir string) *Store {
	t.Helper()
	s, err := New(workingDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStore_Dir_RootReplacedBySymlink(t *testing.T) {
	roots := []string{"d", "d/", "./d", "d/.", "d/x/.."}
	for _, rootEntry := range roots {
		t.Run(rootEntry, func(t *testing.T) {
			workingDir, outside := sandbox(t, "d")
			s := newTestStore(t, workingDir)

			helper := newUnpackLayer(t, "a", symlinkHeader("a/s", "."))
			payload := newUnpackLayer(t, "d",
				symlinkHeader(rootEntry, "a/s/s/../../../d"),
				regularHeader("d/created.txt", 8),
				regularHeader("d/existing.txt", 8),
			)
			if err := s.Push(t.Context(), helper.desc, bytes.NewReader(helper.blob)); err != nil {
				t.Fatalf("Push(helper) error = %v", err)
			}
			if err := s.Push(t.Context(), payload.desc, bytes.NewReader(payload.blob)); err == nil {
				t.Error("Push(payload) error = nil, want an error")
			}
			assertOutsideUntouched(t, outside)

			fi, err := os.Lstat(filepath.Join(workingDir, "d"))
			if err != nil {
				t.Fatal(err)
			}
			if !fi.IsDir() {
				t.Errorf("extraction root mode = %v, want a directory", fi.Mode())
			}
		})
	}
}

// A directory entry for the root before the symlink entry does not help.
func TestStore_Dir_RootReplacedBySymlink_AfterDirEntry(t *testing.T) {
	workingDir, outside := sandbox(t, "d")
	s := newTestStore(t, workingDir)

	helper := newUnpackLayer(t, "a", symlinkHeader("a/s", "."))
	payload := newUnpackLayer(t, "d",
		&tar.Header{Typeflag: tar.TypeDir, Name: "d/", Mode: 0o755},
		symlinkHeader("d", "a/s/s/../../../d"),
		regularHeader("d/created.txt", 8),
	)
	if err := s.Push(t.Context(), helper.desc, bytes.NewReader(helper.blob)); err != nil {
		t.Fatalf("Push(helper) error = %v", err)
	}
	if err := s.Push(t.Context(), payload.desc, bytes.NewReader(payload.blob)); err == nil {
		t.Error("Push(payload) error = nil, want an error")
	}
	assertOutsideUntouched(t, outside)
}

// The symlink can name any existing directory by its absolute path: ".." does
// not go above "/", so a long enough chain ends there.
func TestStore_Dir_RootReplacedBySymlink_AbsoluteTarget(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "existing.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	const hops = 24
	title := strings.TrimPrefix(filepath.ToSlash(outside), "/")
	target := strings.Repeat("../", strings.Count(title, "/")) +
		"a/" + strings.Repeat("s/", hops) +
		strings.Repeat("../", hops+1) +
		title

	s := newTestStore(t, workingDir)
	helper, payload := rootReplacingLayers(t, title, target, 0)
	if err := s.Push(t.Context(), helper.desc, bytes.NewReader(helper.blob)); err != nil {
		t.Fatalf("Push(helper) error = %v", err)
	}
	if err := s.Push(t.Context(), payload.desc, bytes.NewReader(payload.blob)); err == nil {
		t.Error("Push(payload) error = nil, want an error")
	}
	assertOutsideUntouched(t, outside)
}

// A pull that loses the race leaves a/s behind. Pulling the same artifact
// again into the same working directory must not write outside either.
func TestStore_Dir_RootReplacedBySymlink_SecondPull(t *testing.T) {
	workingDir, outside := sandbox(t, "d")
	helper, payload := rootReplacingLayers(t, "d", "a/s/s/../../../d", 0)
	for range 2 {
		s, err := New(workingDir)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Push(t.Context(), payload.desc, bytes.NewReader(payload.blob))
		_ = s.Push(t.Context(), helper.desc, bytes.NewReader(helper.blob))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	assertOutsideUntouched(t, outside)
}

// hookedReader calls hook once, before the first Read.
type hookedReader struct {
	r    io.Reader
	once sync.Once
	hook func()
}

func (h *hookedReader) Read(p []byte) (int, error) {
	h.once.Do(h.hook)
	return h.r.Read(p)
}

// The second form, with the outer layer unpacked after the store has created
// the inner layer's root and before it reads the inner layer.
func TestStore_Dir_RootReplacedByAnotherLayer(t *testing.T) {
	workingDir, outside := sandbox(t, "b")
	s := newTestStore(t, workingDir)

	outer, inner := overlappingLayers(t, 1, 0)
	content := &hookedReader{r: bytes.NewReader(inner.blob), hook: func() {
		if err := s.Push(t.Context(), outer.desc, bytes.NewReader(outer.blob)); err == nil {
			t.Error("Push(outer) error = nil, want an error")
		}
	}}
	if err := s.Push(t.Context(), inner.desc, content); err != nil {
		t.Errorf("Push(inner) error = %v", err)
	}
	assertOutsideUntouched(t, outside)

	got, err := os.ReadFile(filepath.Join(workingDir, "a", "b", "created.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "xxxxxxxx"; string(got) != want {
		t.Errorf("a/b/created.txt = %q, want %q", got, want)
	}
}

// The second form with the outer layer pushed first: the link is dangling
// while the outer layer is unpacked, and the inner layer must replace it with
// a directory instead of extracting through it.
func TestStore_Dir_RootReplacedByAnotherLayer_OuterFirst(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)

	outer, inner := overlappingLayers(t, 1, 0)
	_ = s.Push(t.Context(), outer.desc, bytes.NewReader(outer.blob))
	if err := s.Push(t.Context(), inner.desc, bytes.NewReader(inner.blob)); err != nil {
		t.Fatalf("Push(inner) error = %v", err)
	}
	fi, err := os.Lstat(filepath.Join(workingDir, "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.IsDir() {
		t.Errorf("a/b mode = %v, want a directory", fi.Mode())
	}
}

// pullLayers copies an artifact made of layers into a file store with the
// default copy options, as a pull does.
func pullLayers(t *testing.T, workingDir string, concurrency int, layers ...unpackLayer) {
	t.Helper()
	ctx := t.Context()
	src := memory.New()
	descs := make([]ocispec.Descriptor, 0, len(layers))
	for _, l := range layers {
		if err := src.Push(ctx, l.desc, bytes.NewReader(l.blob)); err != nil {
			t.Fatal(err)
		}
		descs = append(descs, l.desc)
	}
	manifest, err := oras.PackManifest(ctx, src, oras.PackManifestVersion1_1, "application/vnd.test",
		oras.PackManifestOptions{Layers: descs})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Tag(ctx, manifest, "test"); err != nil {
		t.Fatal(err)
	}
	dst, err := New(workingDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	opts := oras.DefaultCopyOptions
	opts.Concurrency = concurrency
	_, _ = oras.Copy(ctx, src, "test", dst, "test", opts)
}

func TestCopy_RootReplacedBySymlink(t *testing.T) {
	for _, tt := range []struct {
		name        string
		concurrency int
		padding     int64
		payload     bool // list the payload first
	}{
		{name: "default concurrency", padding: 1 << 20, payload: true},
		{name: "sequential", concurrency: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for range 10 {
				workingDir, outside := sandbox(t, "d")
				helper, payload := rootReplacingLayers(t, "d", "a/s/s/../../../d", tt.padding)
				layers := []unpackLayer{helper, payload}
				if tt.payload {
					layers = []unpackLayer{payload, helper}
				}
				pullLayers(t, workingDir, tt.concurrency, layers...)
				assertOutsideUntouched(t, outside)
			}
		})
	}
}

func TestCopy_RootReplacedByAnotherLayer(t *testing.T) {
	for range 10 {
		workingDir, outside := sandbox(t, "b")
		outer, inner := overlappingLayers(t, 1, 1<<20)
		pullLayers(t, workingDir, 0, outer, inner)
		assertOutsideUntouched(t, outside)
	}
}

// A fix that only narrows the window in which a root can be replaced would
// pass the tests above. This test pushes the two layers of the second form at
// the same time, with the outer layer rewriting a/b many times, so that the
// inner push creates its root at a random point while the outer layer is
// being unpacked.
func TestStore_Dir_RootReplacedByAnotherLayer_Concurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	outer, inner := overlappingLayers(t, 500, 0)

	// time the outer layer alone
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_ = s.Push(t.Context(), outer.desc, bytes.NewReader(outer.blob))
	outerTime := max(time.Since(began), time.Millisecond)
	_ = s.Close()

	for range 30 {
		workingDir, outside := sandbox(t, "b")
		s, err := New(workingDir)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			_ = s.Push(t.Context(), outer.desc, bytes.NewReader(outer.blob))
		})
		wg.Go(func() {
			time.Sleep(rand.N(outerTime))
			_ = s.Push(t.Context(), inner.desc, bytes.NewReader(inner.blob))
		})
		wg.Wait()
		_ = s.Close()
		assertOutsideUntouched(t, outside)
	}
}

// Legitimate symlinks, relative, absolute and dangling, are still extracted.
func TestStore_Dir_SymlinksInsideRoot(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)
	layer := newUnpackLayer(t, "app",
		&tar.Header{Typeflag: tar.TypeDir, Name: "app/", Mode: 0o755},
		&tar.Header{Typeflag: tar.TypeDir, Name: "app/v1/", Mode: 0o755},
		regularHeader("app/v1/data.txt", 4),
		symlinkHeader("app/current", "v1"),
		symlinkHeader("app/abs", filepath.Join(workingDir, "app", "v1", "data.txt")),
		symlinkHeader("app/dangling", "v2/data.txt"),
	)
	if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	for _, name := range []string{"current/data.txt", "abs"} {
		got, err := os.ReadFile(filepath.Join(workingDir, "app", name))
		if err != nil {
			t.Errorf("ReadFile(%s) error = %v", name, err)
			continue
		}
		if string(got) != "xxxx" {
			t.Errorf("%s = %q, want %q", name, got, "xxxx")
		}
	}
	if _, err := os.Lstat(filepath.Join(workingDir, "app", "dangling")); err != nil {
		t.Errorf("Lstat(dangling) error = %v", err)
	}
}

// A store whose working directory is the root of the file system extracts
// symlinks too. The title keeps every write inside the temp directory.
func TestStore_Dir_SymlinkWithFilesystemRoot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, "/")
	title := strings.TrimPrefix(dir, "/") + "/app"
	layer := newUnpackLayer(t, title,
		&tar.Header{Typeflag: tar.TypeDir, Name: title + "/", Mode: 0o755},
		regularHeader(title+"/data.txt", 4),
		symlinkHeader(title+"/link", "data.txt"),
	)
	if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "app", "link")); err != nil || string(got) != "xxxx" {
		t.Errorf("ReadFile(link) = %q, %v, want %q", got, err, "xxxx")
	}

	// A link that leaves its directory is still refused and removed.
	title = strings.TrimPrefix(dir, "/") + "/bad"
	layer = newUnpackLayer(t, title,
		&tar.Header{Typeflag: tar.TypeDir, Name: title + "/", Mode: 0o755},
		symlinkHeader(title+"/link", "mid/.."),
		symlinkHeader(title+"/mid", "."),
	)
	if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Errorf("Push() error = %v, want %v", err, ErrPathTraversalDisallowed)
	}
	if _, err := os.Lstat(filepath.Join(dir, "bad", "link")); !os.IsNotExist(err) {
		t.Errorf("Lstat(link) error = %v, want escaping symlink removed", err)
	}
}

// A file title below an unpacked directory is a duplicate name when that
// directory is the root of the file system too. The layer for it is empty.
func TestStore_File_Push_DuplicateName_FilesystemRoot(t *testing.T) {
	content := []byte("from file")
	fileDesc := func(title string) ocispec.Descriptor {
		return ocispec.Descriptor{
			MediaType:   "test",
			Digest:      digest.FromBytes(content),
			Size:        int64(len(content)),
			Annotations: map[string]string{ocispec.AnnotationTitle: title},
		}
	}
	for _, name := range []string{"directory", "file system root"} {
		// setup returns a store, a temp directory and its title prefix.
		setup := func(t *testing.T) (s *Store, dir, prefix string) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if name == "directory" {
				return newTestStore(t, dir), dir, ""
			}
			return newTestStore(t, "/"), dir, strings.TrimPrefix(dir, "/") + "/"
		}

		t.Run(name+"/file below the unpacked directory", func(t *testing.T) {
			s, dir, prefix := setup(t)
			layer := newUnpackLayer(t, ".")
			if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); err != nil {
				t.Fatalf("Push(layer) error = %v", err)
			}
			if err := s.Push(t.Context(), fileDesc(prefix+"a.txt"), bytes.NewReader(content)); !errors.Is(err, ErrDuplicateName) {
				t.Errorf("Push(a.txt) error = %v, want %v", err, ErrDuplicateName)
			}
			if _, err := os.Lstat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
				t.Errorf("Lstat(a.txt) error = %v, want no file written", err)
			}
		})

		t.Run(name+"/unpacked directory over the file", func(t *testing.T) {
			s, _, prefix := setup(t)
			if err := s.Push(t.Context(), fileDesc(prefix+"a.txt"), bytes.NewReader(content)); err != nil {
				t.Fatalf("Push(a.txt) error = %v", err)
			}
			layer := newUnpackLayer(t, ".")
			if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); !errors.Is(err, ErrDuplicateName) {
				t.Errorf("Push(layer) error = %v, want %v", err, ErrDuplicateName)
			}
		})

		t.Run(name+"/file next to the unpacked directory", func(t *testing.T) {
			s, dir, prefix := setup(t)
			layer := newUnpackLayer(t, prefix+"app", regularHeader(prefix+"app/data.txt", 4))
			if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); err != nil {
				t.Fatalf("Push(layer) error = %v", err)
			}
			if err := s.Push(t.Context(), fileDesc(prefix+"app.txt"), bytes.NewReader(content)); err != nil {
				t.Errorf("Push(app.txt) error = %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "app.txt")); err != nil || !bytes.Equal(got, content) {
				t.Errorf("ReadFile(app.txt) = %q, %v, want %q", got, err, content)
			}
		})
	}
}

// A blob whose absolute title passes through a symlink planted by an earlier
// unpack layer, then climbs out with "..", must not be written outside the
// working directory. The title is inside the working directory as text, but
// the kernel resolves the ".." after following the symlink.
func TestStore_File_AbsoluteTitleDotDotAfterSymlink(t *testing.T) {
	for _, name := range []string{"created.txt", "existing.txt"} {
		t.Run(name, func(t *testing.T) {
			workingDir, outside := sandbox(t, "victim")
			s := newTestStore(t, workingDir)

			// a/s -> "." stays inside the extraction directory a.
			helper := newUnpackLayer(t, "a", symlinkHeader("a/s", "."))
			if err := s.Push(t.Context(), helper.desc, bytes.NewReader(helper.blob)); err != nil {
				t.Fatal("Store.Push(helper) error =", err)
			}

			// As text, this is workingDir/victim/<name>. For the kernel, a/s/s
			// is a, so the three ".." reach two levels above workingDir.
			title := workingDir + "/a/s/s/../../../victim/" + name
			payload := []byte("PWNED")
			desc := ocispec.Descriptor{
				MediaType:   "test",
				Digest:      digest.FromBytes(payload),
				Size:        int64(len(payload)),
				Annotations: map[string]string{ocispec.AnnotationTitle: title},
			}
			if err := s.Push(t.Context(), desc, bytes.NewReader(payload)); err != nil {
				t.Fatal("Store.Push(blob) error =", err)
			}

			assertOutsideUntouched(t, outside)
			got, err := os.ReadFile(filepath.Join(workingDir, "victim", name))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("content = %q, want %q", got, payload)
			}
		})
	}
}

func TestStore_File_Push_DanglingSymlinkEscape(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)

	orig := []byte("original")
	origDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(orig),
		Size:        int64(len(orig)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "a.txt"},
	}
	if err := s.Push(t.Context(), origDesc, bytes.NewReader(orig)); err != nil {
		t.Fatalf("Push(a.txt) error = %v", err)
	}

	layer := newUnpackLayer(t, "base",
		&tar.Header{Typeflag: tar.TypeDir, Name: "base/", Mode: 0o755},
		&tar.Header{Typeflag: tar.TypeDir, Name: "base/x/", Mode: 0o755},
		symlinkHeader("base/x/inner", "mid/.."),
		symlinkHeader("base/x/mid", ".."),
	)
	err = s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob))
	if !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Fatalf("Push(layer) error = %v, want %v", err, ErrPathTraversalDisallowed)
	}
	if _, statErr := os.Lstat(filepath.Join(workingDir, "base", "x", "inner")); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(base/x/inner) error = %v, want escaping symlink removed", statErr)
	}
}

// A later layer can replace a symlink that a link of an earlier layer resolves
// through. The earlier link must not be left pointing outside its directory.
func TestStore_Dir_LaterLayerRetargetsSymlink(t *testing.T) {
	outer := newUnpackLayer(t, "a",
		&tar.Header{Typeflag: tar.TypeDir, Name: "a/", Mode: 0o755},
		&tar.Header{Typeflag: tar.TypeDir, Name: "a/d/", Mode: 0o755},
		&tar.Header{Typeflag: tar.TypeDir, Name: "a/d/sub/", Mode: 0o755},
		symlinkHeader("a/d/m", "sub"),
		symlinkHeader("a/x", "d/m/../.."), // resolves to a
	)
	tests := []struct {
		name  string
		inner []*tar.Header
	}{
		{
			name:  "layer is extracted",
			inner: []*tar.Header{symlinkHeader("a/d/m", ".")},
		},
		{
			name: "layer fails after replacing the symlink",
			inner: []*tar.Header{
				symlinkHeader("a/d/m", "."),
				symlinkHeader("a/d/bad", "../../.."),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workingDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s := newTestStore(t, workingDir)
			if err := s.Push(t.Context(), outer.desc, bytes.NewReader(outer.blob)); err != nil {
				t.Fatalf("Push(a) error = %v", err)
			}

			inner := newUnpackLayer(t, "a/d", tt.inner...)
			if err := s.Push(t.Context(), inner.desc, bytes.NewReader(inner.blob)); err == nil {
				t.Error("Push(a/d) error = nil, want an error")
			} else if tt.name == "layer is extracted" && !errors.Is(err, ErrPathTraversalDisallowed) {
				t.Errorf("Push(a/d) error = %v, want %v", err, ErrPathTraversalDisallowed)
			}
			if _, err := os.Lstat(filepath.Join(workingDir, "a", "x")); !os.IsNotExist(err) {
				t.Errorf("Lstat(a/x) error = %v, want escaping symlink removed", err)
			}
		})
	}
}

// Every link that escapes must be removed, whatever the order in which the links
// are checked. That includes a link that only escapes once another is removed,
// which would otherwise fail a later, unrelated layer.
func TestStore_Dir_LaterLayerRetargetsSymlinkChain(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)
	push := func(layer unpackLayer) error {
		return s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob))
	}

	headers := []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "a/", Mode: 0o755},
		{Typeflag: tar.TypeDir, Name: "a/b/", Mode: 0o755},
		{Typeflag: tar.TypeDir, Name: "a/d/", Mode: 0o755},
		{Typeflag: tar.TypeDir, Name: "a/d/sub/", Mode: 0o755},
		symlinkHeader("a/d/m", "sub"),
		symlinkHeader("a/x0", "d/m/../../b"), // resolves to a/b, later to b
		symlinkHeader("a/y", "x0/../a/d"),    // later resolves to a/d, until x0 is removed
	}
	for i := 1; i < 10; i++ {
		headers = append(headers, symlinkHeader(fmt.Sprintf("a/x%d", i), fmt.Sprintf("x%d", i-1)))
	}
	for _, layer := range []unpackLayer{
		newUnpackLayer(t, "b", regularHeader("b/data.txt", 4)),
		newUnpackLayer(t, "a", headers...),
	} {
		if err := push(layer); err != nil {
			t.Fatalf("Push() error = %v", err)
		}
	}

	if err := push(newUnpackLayer(t, "a/d", symlinkHeader("a/d/m", "."))); !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Errorf("Push(a/d) error = %v, want %v", err, ErrPathTraversalDisallowed)
	}
	entries, err := os.ReadDir(filepath.Join(workingDir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			t.Errorf("symlink a/%s is left, want it removed", e.Name())
		}
	}
	if err := push(newUnpackLayer(t, "other", regularHeader("other/data.txt", 4))); err != nil {
		t.Errorf("Push(other) error = %v", err)
	}
}

// Layers can still be unpacked over each other, and a link that a later layer
// replaces is bounded by the directory of that later layer.
func TestStore_Dir_OverlayKeepsSymlinks(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)
	for _, layer := range []unpackLayer{
		newUnpackLayer(t, "a/b",
			&tar.Header{Typeflag: tar.TypeDir, Name: "a/b/", Mode: 0o755},
			regularHeader("a/b/data.txt", 4),
			symlinkHeader("a/b/kept", "data.txt"),
			symlinkHeader("a/b/replaced", "data.txt"),
		),
		newUnpackLayer(t, "a",
			regularHeader("a/data.txt", 4),
			symlinkHeader("a/b/replaced", "../data.txt"),
		),
		newUnpackLayer(t, "other", regularHeader("other/data.txt", 4)),
	} {
		if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); err != nil {
			t.Fatalf("Push() error = %v", err)
		}
	}
	for _, name := range []string{"kept", "replaced"} {
		if _, err := os.Stat(filepath.Join(workingDir, "a", "b", name)); err != nil {
			t.Errorf("Stat(%s) error = %v", name, err)
		}
	}
}

// retargetParent replaces the directory workingDir/name with a symlink to
// outside, as an unpacked layer pushed concurrently can do after
// resolveWritePath has checked the path of a file under it.
func retargetParent(t *testing.T, workingDir, name, outside string) {
	t.Helper()
	dir := filepath.Join(workingDir, name)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
}

// A parent directory of a file replaced with a symlink after resolveWritePath
// checked it must not redirect the write outside the working directory.
func TestStore_File_ParentRetargetedAfterResolve(t *testing.T) {
	workingDir, outside := sandbox(t, "victim")
	s := newTestStore(t, workingDir)
	if err := os.Mkdir(filepath.Join(workingDir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	target, err := s.resolveWritePath("d/existing.txt")
	if err != nil {
		t.Fatalf("resolveWritePath() error = %v", err)
	}
	retargetParent(t, workingDir, "d", outside)

	content := []byte("attacker")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	if err := s.pushFile(t.Context(), target, desc, bytes.NewReader(content)); err == nil {
		t.Error("pushFile() error = nil, want an error")
	}
	assertOutsideUntouched(t, outside)
}

// A failed write must not remove a file outside the working directory when a
// parent directory is replaced with a symlink while the content is read.
func TestStore_File_ParentRetargetedBeforeFailedWriteRemoval(t *testing.T) {
	workingDir, outside := sandbox(t, "victim")
	s := newTestStore(t, workingDir)
	if err := os.Mkdir(filepath.Join(workingDir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	target, err := s.resolveWritePath("d/existing.txt")
	if err != nil {
		t.Fatalf("resolveWritePath() error = %v", err)
	}

	content := []byte("attacker")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes([]byte("something else")),
		Size:      int64(len(content)),
	}
	r := &hookedReader{
		r:    bytes.NewReader(content),
		hook: func() { retargetParent(t, workingDir, "d", outside) },
	}
	if err := s.pushFile(t.Context(), target, desc, r); err == nil {
		t.Error("pushFile() error = nil, want an error")
	}
	assertOutsideUntouched(t, outside)
}

// A failed write must not remove a file that the pull did not create when a
// parent directory is replaced, while the content is read, with a symlink to
// another directory inside the working directory, which the working directory
// root would follow.
func TestStore_File_ParentRetargetedInsideBeforeFailedWriteRemoval(t *testing.T) {
	workingDir, _ := sandbox(t, "victim")
	s := newTestStore(t, workingDir)
	for _, d := range []string{"d", "keep"} {
		if err := os.Mkdir(filepath.Join(workingDir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	victim := filepath.Join(workingDir, "keep", "existing.txt")
	if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	target, err := s.resolveWritePath("d/existing.txt")
	if err != nil {
		t.Fatalf("resolveWritePath() error = %v", err)
	}

	content := []byte("attacker")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes([]byte("something else")),
		Size:      int64(len(content)),
	}
	r := &hookedReader{
		r:    bytes.NewReader(content),
		hook: func() { retargetParent(t, workingDir, "d", "keep") },
	}
	if err := s.pushFile(t.Context(), target, desc, r); err == nil {
		t.Error("pushFile() error = nil, want an error")
	}
	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("file outside the pull was removed: %v", err)
	}
	if string(got) != "original" {
		t.Errorf("file outside the pull = %q, want %q", got, "original")
	}
}

// Replacing an existing file must not write, remove or leave anything outside
// the working directory when a parent directory, or the file itself, is replaced
// with a symlink while the content is read.
func TestStore_File_RetargetedWhileReplaced(t *testing.T) {
	blob := []byte("attacker")
	for _, tt := range []struct {
		name   string
		digest digest.Digest
		file   bool
	}{
		{name: "parent, verified content", digest: digest.FromBytes(blob)},
		{name: "parent, mismatched digest", digest: digest.FromString("something else")},
		{name: "file, verified content", digest: digest.FromBytes(blob), file: true},
		{name: "file, mismatched digest", digest: digest.FromString("something else"), file: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workingDir, outside := sandbox(t, "victim")
			s := newTestStore(t, workingDir)
			dir := filepath.Join(workingDir, "d")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dir, "existing.txt")
			if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
				t.Fatal(err)
			}

			desc := ocispec.Descriptor{MediaType: "test", Digest: tt.digest, Size: int64(len(blob))}
			r := &hookedReader{
				r: bytes.NewReader(blob),
				hook: func() {
					if !tt.file {
						retargetParent(t, workingDir, "d", outside)
						dir += ".old"
						return
					}
					if err := os.Remove(target); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(filepath.Join(outside, "existing.txt"), target); err != nil {
						t.Fatal(err)
					}
				},
			}
			err := s.pushFile(t.Context(), target, desc, r)
			if verified := tt.digest == digest.FromBytes(blob); (err == nil) != verified {
				t.Errorf("pushFile() error = %v, want an error: %v", err, !verified)
			}
			assertOutsideUntouched(t, outside)
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Errorf("directory of the file = %v, want only existing.txt", entries)
			}
		})
	}
}

// The temporary file must be closed, as some file systems only report a failed
// write then, and opened again before the existing file is given up.
func TestStore_File_Push_TemporaryFileLost_KeepsExistingFile(t *testing.T) {
	const name, old = "test.txt", "my own copy"
	blob := []byte("hello world")
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(old), 0644); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()

	desc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(blob),
		Size:        int64(len(blob)),
		Annotations: map[string]string{ocispec.AnnotationTitle: name},
	}
	r := &hookedReader{
		r: bytes.NewReader(blob),
		hook: func() {
			tmps, err := filepath.Glob(filepath.Join(dir, ".oras_file_*"))
			if err != nil || len(tmps) != 1 {
				t.Fatalf("temporary files = %v, %v, want one", tmps, err)
			}
			if err := os.Remove(tmps[0]); err != nil {
				t.Fatal(err)
			}
		},
	}
	if err := s.Push(t.Context(), desc, r); err == nil {
		t.Error("Store.Push() error = nil, want an error")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != old {
		t.Errorf("content = %q, want %q", got, old)
	}

	// the name can be pushed again
	if exists, err := s.Exists(t.Context(), desc); err != nil || exists {
		t.Errorf("Store.Exists() = %v, %v, want false", exists, err)
	}
	if err := s.Push(t.Context(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, err = os.ReadFile(path); err != nil || !bytes.Equal(got, blob) {
		t.Errorf("content = %q, %v, want %q", got, err, blob)
	}
}

// The layout of a pull in which a later layer retargets a symlink that an
// earlier layer's link resolves through, so that a file named through that
// link resolves outside the working directory. Whatever the order of the
// layers, the file must not be written or removed outside it.
func TestStore_File_UnderSymlinkRetargetedByLaterLayer(t *testing.T) {
	content := []byte("attacker")
	file := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(content),
		Size:        int64(len(content)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "x/y/c1/c2/D/existing.txt"},
	}
	for _, order := range []string{"first,file,second", "first,second,file"} {
		t.Run(order, func(t *testing.T) {
			workingDir, outside := sandbox(t, "victim")
			s := newTestStore(t, workingDir)
			// D is x/y/victim as text, and resolves to x/y/c1/c2/e/victim
			// through S -> e/e/e/e.
			first := newUnpackLayer(t, "x/y",
				&tar.Header{Typeflag: tar.TypeDir, Name: "x/y/c1/c2/e/e/e/e/", Mode: 0o755},
				&tar.Header{Typeflag: tar.TypeDir, Name: "x/y/c1/c2/e/victim/", Mode: 0o755},
				symlinkHeader("x/y/c1/c2/S", "e/e/e/e"),
				symlinkHeader("x/y/c1/c2/D", "S/../../../victim"),
			)
			// S -> ../../.. is x, which is inside the layer, but D then
			// resolves to outside.
			second := newUnpackLayer(t, "x", symlinkHeader("x/y/c1/c2/S", "../../.."))

			for _, step := range strings.Split(order, ",") {
				switch step {
				case "first":
					if err := s.Push(t.Context(), first.desc, bytes.NewReader(first.blob)); err != nil {
						t.Fatalf("Push(x/y) error = %v", err)
					}
				case "second":
					_ = s.Push(t.Context(), second.desc, bytes.NewReader(second.blob))
				case "file":
					if err := s.Push(t.Context(), file, bytes.NewReader(content)); err == nil {
						t.Error("Push(x/y/c1/c2/D/existing.txt) error = nil, want an error")
					}
				}
			}
			assertOutsideUntouched(t, outside)
		})
	}
}
