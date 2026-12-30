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

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/errdef"
)

func TestStore_Push_SymlinkAliasAfterFailedRootLayer(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)

	// A root-titled layer creates alias -> real, then fails its checksum.
	// The symlink is left on disk while the path reservation is released.
	layer := newUnpackLayer(t, ".", symlinkHeader("alias", "real"))
	layer.desc.Annotations[AnnotationDigest] = digest.FromBytes([]byte("wrong")).String()
	if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); err == nil {
		t.Fatal("Push(failed root layer) error = nil, want checksum error")
	}
	if fi, err := os.Lstat(filepath.Join(workingDir, "alias")); err != nil {
		t.Fatalf("Lstat(alias) error = %v, want the symlink left by the failed layer", err)
	} else if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("alias mode = %v, want symlink", fi.Mode())
	}

	first := []byte("first")
	firstDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(first),
		Size:        int64(len(first)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "real/file.txt"},
	}
	if err := s.Push(t.Context(), firstDesc, bytes.NewReader(first)); err != nil {
		t.Fatalf("Push(real/file.txt) error = %v", err)
	}

	second := []byte("second")
	secondDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(second),
		Size:        int64(len(second)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "alias/file.txt"},
	}
	err = s.Push(t.Context(), secondDesc, bytes.NewReader(second))
	if !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Push(alias/file.txt) error = %v, want %v", err, ErrDuplicateName)
	}
	got, err := os.ReadFile(filepath.Join(workingDir, "real", "file.txt"))
	if err != nil {
		t.Fatalf("ReadFile(real/file.txt) error = %v", err)
	}
	if !bytes.Equal(got, first) {
		t.Errorf("real/file.txt = %q, want %q (the alias push must not overwrite it)", got, first)
	}
}

func TestStore_Push_SymlinkAliasDanglingBeforeTarget(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)

	// A root-titled layer creates alias -> real and fails before real exists,
	// leaving a dangling alias.
	layer := newUnpackLayer(t, ".", symlinkHeader("alias", "real"))
	layer.desc.Annotations[AnnotationDigest] = digest.FromBytes([]byte("wrong")).String()
	if err := s.Push(t.Context(), layer.desc, bytes.NewReader(layer.blob)); err == nil {
		t.Fatal("Push(failed root layer) error = nil, want checksum error")
	}

	first := []byte("first")
	firstDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(first),
		Size:        int64(len(first)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "alias/file.txt"},
	}
	if err := s.Push(t.Context(), firstDesc, bytes.NewReader(first)); err != nil {
		t.Fatalf("Push(alias/file.txt) error = %v", err)
	}
	// Add compares names as written; pushing through the alias does not mark
	// the canonical name as taken.
	if _, err := s.Add(t.Context(), "real/file.txt", "", filepath.Join(workingDir, "real", "file.txt")); err != nil {
		t.Errorf("Add(real/file.txt) after Push(alias/file.txt) error = %v", err)
	}

	second := []byte("second")
	secondDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(second),
		Size:        int64(len(second)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "real/file.txt"},
	}
	err = s.Push(t.Context(), secondDesc, bytes.NewReader(second))
	if !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Push(real/file.txt) error = %v, want %v", err, ErrDuplicateName)
	}
	got, err := os.ReadFile(filepath.Join(workingDir, "real", "file.txt"))
	if err != nil {
		t.Fatalf("ReadFile(real/file.txt) error = %v", err)
	}
	if !bytes.Equal(got, first) {
		t.Errorf("real/file.txt = %q, want %q", got, first)
	}
}

func TestStore_canonicalWritePath(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)

	// A symlink in a parent component resolves; the final component stays as
	// written so it can be replaced instead of followed.
	realDir := filepath.Join(workingDir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(workingDir, "alias")); err != nil {
		t.Skip("symlinks not available:", err)
	}
	got, err := s.canonicalWritePath(filepath.Join(workingDir, "alias", "file.txt"))
	if err != nil {
		t.Fatalf("canonicalWritePath(alias/file.txt) error = %v", err)
	}
	if want := filepath.Join(realDir, "file.txt"); got != want {
		t.Errorf("canonicalWritePath(alias/file.txt) = %q, want %q", got, want)
	}
	got, err = s.canonicalWritePath(filepath.Join(workingDir, "alias"))
	if err != nil {
		t.Fatalf("canonicalWritePath(alias) error = %v", err)
	}
	if want := filepath.Join(workingDir, "alias"); got != want {
		t.Errorf("canonicalWritePath(alias) = %q, want %q (final component must stay verbatim)", got, want)
	}

	// A dangling symlink whose target traverses before any missing component
	// cannot be resolved safely and is rejected.
	if err := os.Symlink("missing/../real", filepath.Join(workingDir, "bad")); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(workingDir, "bad", "file.txt")
	if _, err := s.canonicalWritePath(badPath); !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Errorf("canonicalWritePath(bad/file.txt) error = %v, want %v", err, ErrPathTraversalDisallowed)
	}

	// With path traversal allowed, the unresolved path is kept as before.
	s.AllowPathTraversalOnWrite = true
	got, err = s.canonicalWritePath(badPath)
	if err != nil {
		t.Fatalf("canonicalWritePath(bad/file.txt) with traversal allowed error = %v", err)
	}
	if got != badPath {
		t.Errorf("canonicalWritePath(bad/file.txt) with traversal allowed = %q, want %q", got, badPath)
	}

	// A symlink loop in the working directory cannot be resolved as a base.
	loopBase := t.TempDir()
	if err := os.Symlink("loop", filepath.Join(loopBase, "loop")); err != nil {
		t.Fatal(err)
	}
	loopStore, err := New(filepath.Join(loopBase, "loop"))
	if err != nil {
		t.Fatal(err)
	}
	defer loopStore.Close()
	if _, err := loopStore.canonicalWritePath(filepath.Join(loopBase, "file.txt")); !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Errorf("canonicalWritePath with looping workingDir error = %v, want %v", err, ErrPathTraversalDisallowed)
	}
}

func TestStore_Push_SymlinkWorkingDir(t *testing.T) {
	setup := func(t *testing.T) (workingDir, realDir string) {
		t.Helper()
		base := t.TempDir()
		realDir = filepath.Join(base, "real")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		workingDir = filepath.Join(base, "link")
		if err := os.Symlink(realDir, workingDir); err != nil {
			t.Skip("symlinks not available:", err)
		}
		return workingDir, realDir
	}

	t.Run("named file", func(t *testing.T) {
		workingDir, realDir := setup(t)
		s := newTestStore(t, workingDir)

		content := []byte("hello")
		desc := ocispec.Descriptor{
			MediaType:   "test",
			Digest:      digest.FromBytes(content),
			Size:        int64(len(content)),
			Annotations: map[string]string{ocispec.AnnotationTitle: "a.txt"},
		}
		if err := s.Push(t.Context(), desc, bytes.NewReader(content)); err != nil {
			t.Fatalf("Push(a.txt) error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(realDir, "a.txt"))
		if err != nil {
			t.Fatalf("ReadFile(a.txt) error = %v", err)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("a.txt = %q, want %q", got, content)
		}
		path, err := s.canonicalWritePath(filepath.Join(workingDir, "a.txt"))
		if err != nil {
			t.Fatalf("canonicalWritePath(a.txt) error = %v", err)
		}
		if want := filepath.Join(workingDir, "a.txt"); path != want {
			t.Errorf("canonicalWritePath(a.txt) = %q, want %q", path, want)
		}
	})

	t.Run("working-dir title", func(t *testing.T) {
		workingDir, _ := setup(t)
		s := newTestStore(t, workingDir)

		// A title of "." resolves to the working directory itself; its parent is
		// above the working directory, so it must not be resolved that way.
		got, err := s.canonicalWritePath(workingDir)
		if err != nil {
			t.Fatalf("canonicalWritePath(workingDir) error = %v", err)
		}
		if got != workingDir {
			t.Errorf("canonicalWritePath(workingDir) = %q, want %q", got, workingDir)
		}
	})
}

func TestStore_Push_DisableOverwrite_DuplicateName(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)
	s.DisableOverwrite = true

	desc := func(data []byte) ocispec.Descriptor {
		return ocispec.Descriptor{
			MediaType:   "test",
			Digest:      digest.FromBytes(data),
			Size:        int64(len(data)),
			Annotations: map[string]string{ocispec.AnnotationTitle: "a.txt"},
		}
	}
	first := []byte("first")
	second := []byte("second")
	if err := s.Push(t.Context(), desc(first), bytes.NewReader(first)); err != nil {
		t.Fatalf("Push(first) error = %v", err)
	}
	err = s.Push(t.Context(), desc(second), bytes.NewReader(second))
	if !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Push(second) error = %v, want %v", err, ErrDuplicateName)
	}
	if errors.Is(err, ErrOverwriteDisallowed) {
		t.Errorf("Push(second) error = %v, must not be %v", err, ErrOverwriteDisallowed)
	}
	err = s.Push(t.Context(), desc(first), bytes.NewReader(first))
	if !errors.Is(err, ErrDuplicateName) || !errors.Is(err, errdef.ErrAlreadyExists) {
		t.Errorf("Push(same content) error = %v, want %v and %v", err, ErrDuplicateName, errdef.ErrAlreadyExists)
	}
	if errors.Is(err, ErrOverwriteDisallowed) {
		t.Errorf("Push(same content) error = %v, must not be %v", err, ErrOverwriteDisallowed)
	}
}

func TestStore_Push_AliasAfterFileInSymlinkedDir(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)
	realDir := filepath.Join(workingDir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(workingDir, "alias")); err != nil {
		t.Skip("symlinks not available:", err)
	}

	first := []byte("first")
	firstDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(first),
		Size:        int64(len(first)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "alias/file.txt"},
	}
	if err := s.Push(t.Context(), firstDesc, bytes.NewReader(first)); err != nil {
		t.Fatalf("Push(alias/file.txt) error = %v", err)
	}

	second := []byte("second")
	aliasDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(second),
		Size:        int64(len(second)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "alias"},
	}
	err = s.Push(t.Context(), aliasDesc, bytes.NewReader(second))
	if !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Push(alias) error = %v, want %v", err, ErrDuplicateName)
	}
	fi, err := os.Lstat(filepath.Join(workingDir, "alias"))
	if err != nil {
		t.Fatalf("Lstat(alias) error = %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Error("alias is no longer a symlink; the rejected push replaced it")
	}
	got, err := os.ReadFile(filepath.Join(workingDir, "alias", "file.txt"))
	if err != nil {
		t.Fatalf("ReadFile(alias/file.txt) error = %v", err)
	}
	if !bytes.Equal(got, first) {
		t.Errorf("alias/file.txt = %q, want %q", got, first)
	}
}

func TestStore_Add_SymlinkAliasNames(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)
	realDir := filepath.Join(workingDir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("x")
	if err := os.WriteFile(filepath.Join(realDir, "x.so"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(workingDir, "alias")); err != nil {
		t.Skip("symlinks not available:", err)
	}

	// Adding two names that resolve to the same file is allowed: Add only
	// reads, so the second name cannot overwrite the first.
	first, err := s.Add(t.Context(), "real/x.so", "", filepath.Join(workingDir, "real", "x.so"))
	if err != nil {
		t.Fatalf("Add(real/x.so) error = %v", err)
	}
	second, err := s.Add(t.Context(), "alias/x.so", "", filepath.Join(workingDir, "alias", "x.so"))
	if err != nil {
		t.Fatalf("Add(alias/x.so) error = %v", err)
	}
	if first.Digest != second.Digest {
		t.Errorf("Add digests = %v and %v, want the same content digest", first.Digest, second.Digest)
	}
	if second.Annotations[ocispec.AnnotationTitle] != "alias/x.so" {
		t.Errorf("title = %q, want alias/x.so", second.Annotations[ocispec.AnnotationTitle])
	}

	// The same name twice is still a duplicate.
	if _, err := s.Add(t.Context(), "alias/x.so", "", filepath.Join(workingDir, "alias", "x.so")); !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Add(alias/x.so) again error = %v, want %v", err, ErrDuplicateName)
	}

	// Both added names are fetchable.
	for _, desc := range []ocispec.Descriptor{first, second} {
		rc, err := s.Fetch(t.Context(), desc)
		if err != nil {
			t.Fatalf("Fetch(%s) error = %v", desc.Annotations[ocispec.AnnotationTitle], err)
		}
		got, err := io.ReadAll(rc)
		if closeErr := rc.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatalf("read %s: %v", desc.Annotations[ocispec.AnnotationTitle], err)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("%s = %q, want %q", desc.Annotations[ocispec.AnnotationTitle], got, content)
		}
	}
}

func TestStore_Push_SameNameAfterAdd(t *testing.T) {
	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, workingDir)
	realDir := filepath.Join(workingDir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("x")
	if err := os.WriteFile(filepath.Join(realDir, "x.so"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(workingDir, "alias")); err != nil {
		t.Skip("symlinks not available:", err)
	}
	if _, err := s.Add(t.Context(), "alias/x.so", "", filepath.Join(workingDir, "alias", "x.so")); err != nil {
		t.Fatalf("Add(alias/x.so) error = %v", err)
	}

	desc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(content),
		Size:        int64(len(content)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "alias/x.so"},
	}
	if err := s.Push(t.Context(), desc, bytes.NewReader(content)); !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Push(alias/x.so) error = %v, want %v", err, ErrDuplicateName)
	}
}

func TestStore_Push_UnpackedDirsThroughSymlink(t *testing.T) {
	newStore := func(t *testing.T) (string, *Store) {
		t.Helper()
		workingDir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		s := newTestStore(t, workingDir)
		if err := os.MkdirAll(filepath.Join(workingDir, "lib"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("lib", filepath.Join(workingDir, "lib64")); err != nil {
			t.Skip("symlinks not available:", err)
		}
		return workingDir, s
	}
	layer := func(title, entry string) unpackLayer {
		return newUnpackLayer(t, title, regularHeader(entry, 1))
	}
	push := func(t *testing.T, s *Store, l unpackLayer) {
		t.Helper()
		if err := s.Push(t.Context(), l.desc, bytes.NewReader(l.blob)); err != nil {
			t.Fatalf("Push(%s) error = %v", l.desc.Annotations[ocispec.AnnotationTitle], err)
		}
	}
	read := func(t *testing.T, path string) {
		t.Helper()
		if _, err := os.ReadFile(path); err != nil {
			t.Fatalf("ReadFile(%s) error = %v", path, err)
		}
	}
	filePush := func(t *testing.T, s *Store, title string) error {
		t.Helper()
		content := []byte("file")
		desc := ocispec.Descriptor{
			MediaType:   "test",
			Digest:      digest.FromBytes(content),
			Size:        int64(len(content)),
			Annotations: map[string]string{ocispec.AnnotationTitle: title},
		}
		return s.Push(t.Context(), desc, bytes.NewReader(content))
	}

	t.Run("alias directory after real directory", func(t *testing.T) {
		workingDir, s := newStore(t)
		push(t, s, layer("lib/foo", "lib/foo/a.txt"))
		push(t, s, layer("lib64/foo", "lib64/foo/b.txt"))
		read(t, filepath.Join(workingDir, "lib", "foo", "a.txt"))
		read(t, filepath.Join(workingDir, "lib", "foo", "b.txt"))
	})

	t.Run("real directory after alias directory", func(t *testing.T) {
		workingDir, s := newStore(t)
		push(t, s, layer("lib64/foo", "lib64/foo/b.txt"))
		push(t, s, layer("lib/foo", "lib/foo/a.txt"))
		read(t, filepath.Join(workingDir, "lib", "foo", "a.txt"))
		read(t, filepath.Join(workingDir, "lib", "foo", "b.txt"))
	})

	t.Run("same name twice is rejected", func(t *testing.T) {
		for _, title := range []string{"lib/foo", "lib64/foo"} {
			t.Run(title, func(t *testing.T) {
				_, s := newStore(t)
				l := layer(title, title+"/a.txt")
				push(t, s, l)
				if err := s.Push(t.Context(), l.desc, bytes.NewReader(l.blob)); !errors.Is(err, ErrDuplicateName) || !errors.Is(err, errdef.ErrAlreadyExists) {
					t.Errorf("Push(%s) again error = %v, want %v and %v", title, err, ErrDuplicateName, errdef.ErrAlreadyExists)
				}
			})
		}
	})

	t.Run("same name twice takes precedence over DisableOverwrite", func(t *testing.T) {
		_, s := newStore(t)
		s.DisableOverwrite = true
		l := layer("lib/foo", "lib/foo/a.txt")
		push(t, s, l)
		err := s.Push(t.Context(), l.desc, bytes.NewReader(l.blob))
		if !errors.Is(err, ErrDuplicateName) || !errors.Is(err, errdef.ErrAlreadyExists) {
			t.Errorf("Push(lib/foo) again error = %v, want %v and %v", err, ErrDuplicateName, errdef.ErrAlreadyExists)
		}
		if errors.Is(err, ErrOverwriteDisallowed) {
			t.Errorf("Push(lib/foo) again error = %v, must not be %v", err, ErrOverwriteDisallowed)
		}
	})

	t.Run("overlay does not change the digest reserved for a name", func(t *testing.T) {
		_, s := newStore(t)
		first := layer("lib/foo", "lib/foo/a.txt")
		push(t, s, first)
		second := layer("lib64/foo", "lib64/foo/b.txt")
		push(t, s, second)

		// The overlay has a different digest from the one lib/foo was first
		// pushed with. Pushing lib/foo again with the overlay's digest is still
		// a duplicate without ErrAlreadyExists.
		replay := second.desc
		replay.Annotations = map[string]string{ocispec.AnnotationTitle: "lib/foo"}
		err := s.Push(t.Context(), replay, bytes.NewReader(second.blob))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Push(lib/foo again) error = %v, want %v", err, ErrDuplicateName)
		}
		if errors.Is(err, errdef.ErrAlreadyExists) {
			t.Errorf("Push(lib/foo again) error = %v, must not be %v", err, errdef.ErrAlreadyExists)
		}
	})

	t.Run("file inside an unpacked directory through the alias is rejected", func(t *testing.T) {
		_, s := newStore(t)
		push(t, s, layer("lib/foo", "lib/foo/a.txt"))
		if err := filePush(t, s, "lib64/foo/extra.txt"); !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Push(lib64/foo/extra.txt) error = %v, want %v", err, ErrDuplicateName)
		}
	})

	t.Run("failed alias overlay releases only its own reservation", func(t *testing.T) {
		workingDir, s := newStore(t)
		push(t, s, layer("lib/foo", "lib/foo/a.txt"))

		corrupt := layer("lib64/foo", "lib64/foo/bad.txt")
		corrupt.desc.Annotations[AnnotationDigest] = digest.FromBytes([]byte("wrong")).String()
		if err := s.Push(t.Context(), corrupt.desc, bytes.NewReader(corrupt.blob)); err == nil {
			t.Fatal("Push(corrupt alias overlay) error = nil, want checksum error")
		}
		// The first push's reservation is still in force.
		if err := filePush(t, s, "lib/foo/extra.txt"); !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Push(lib/foo/extra.txt) error = %v, want %v", err, ErrDuplicateName)
		}
		// The failed push released its own name, so the alias overlay can be retried.
		push(t, s, layer("lib64/foo", "lib64/foo/b.txt"))
		read(t, filepath.Join(workingDir, "lib", "foo", "a.txt"))
		read(t, filepath.Join(workingDir, "lib", "foo", "b.txt"))
	})
}
