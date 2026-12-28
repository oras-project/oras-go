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
