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
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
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
