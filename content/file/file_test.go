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
	"compress/gzip"
	"context"
	"crypto/sha1"
	_ "crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/cas"
	"github.com/oras-project/oras-go/v3/internal/descriptor"
	"github.com/oras-project/oras-go/v3/internal/spec"
	"golang.org/x/sync/errgroup"
)

// storageTracker tracks storage API counts.
type storageTracker struct {
	content.Storage
	fetch  int64
	push   int64
	exists int64
}

func (t *storageTracker) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	atomic.AddInt64(&t.fetch, 1)
	return t.Storage.Fetch(ctx, target)
}

func (t *storageTracker) Push(ctx context.Context, expected ocispec.Descriptor, content io.Reader) error {
	atomic.AddInt64(&t.push, 1)
	return t.Storage.Push(ctx, expected, content)
}

func (t *storageTracker) Exists(ctx context.Context, target ocispec.Descriptor) (bool, error) {
	atomic.AddInt64(&t.exists, 1)
	return t.Storage.Exists(ctx, target)
}

type storageMock struct {
	content.Storage

	OnFetch func(ctx context.Context, desc ocispec.Descriptor) error
}

func (m *storageMock) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	if m.OnFetch != nil {
		if err := m.OnFetch(ctx, desc); err != nil {
			return nil, err
		}
	}
	return m.Storage.Fetch(ctx, desc)
}

func TestStoreInterface(t *testing.T) {
	var store any = &Store{}
	if _, ok := store.(oras.Target); !ok {
		t.Error("&Store{} does not conform oras.Target")
	}
	if _, ok := store.(content.PredecessorFinder); !ok {
		t.Error("&Store{} does not conform content.PredecessorFinder")
	}
}

func TestStore_Success(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	blob := []byte("hello world")
	name := "test.txt"
	mediaType := "test"
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	path := filepath.Join(tempDir, name)
	if err := os.WriteFile(path, blob, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	// test blob add
	gotDesc, err := s.Add(ctx, name, mediaType, path)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	if descriptor.FromOCI(gotDesc) != descriptor.FromOCI(desc) {
		t.Fatal("got descriptor mismatch")
	}

	// test blob exists
	exists, err := s.Exists(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test blob fetch
	rc, err := s.Fetch(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, blob) {
		t.Errorf("Store.Fetch() = %v, want %v", got, blob)
	}

	// test push config
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: "config",
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "config.blob",
		},
	}
	if err := s.Push(ctx, configDesc, bytes.NewReader(config)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test push manifest
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers: []ocispec.Descriptor{
			gotDesc,
		},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test tag
	ref := "foobar"
	if err := s.Tag(ctx, manifestDesc, ref); err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	// test resolve
	gotManifestDesc, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotManifestDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotManifestDesc, manifestDesc)
	}

	// test fetch
	exists, err = s.Exists(ctx, gotManifestDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	mrc, err := s.Fetch(ctx, gotManifestDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err = io.ReadAll(mrc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = mrc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, manifestJSON) {
		t.Errorf("Store.Fetch() = %v, want %v", got, manifestJSON)
	}
}

func TestStore_RelativeRoot_Success(t *testing.T) {
	tempDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("error calling filepath.EvalSymlinks(), error =", err)
	}
	currDir, err := os.Getwd()
	if err != nil {
		t.Fatal("error calling Getwd(), error=", err)
	}
	t.Chdir(tempDir)
	s, err := New(".")
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	if want := tempDir; s.workingDir != want {
		t.Errorf("Store.workingDir = %s, want %s", s.workingDir, want)
	}
	// cd back to allow the temp directory to be removed
	t.Chdir(currDir)
	ctx := context.Background()

	blob := []byte("hello world")
	name := "test.txt"
	mediaType := "test"
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	path := filepath.Join(tempDir, name)
	if err := os.WriteFile(path, blob, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	// test blob add
	gotDesc, err := s.Add(ctx, name, mediaType, path)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	if descriptor.FromOCI(gotDesc) != descriptor.FromOCI(desc) {
		t.Fatal("got descriptor mismatch")
	}

	// test blob exists
	exists, err := s.Exists(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test blob fetch
	rc, err := s.Fetch(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, blob) {
		t.Errorf("Store.Fetch() = %v, want %v", got, blob)
	}

	// test push config
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: "config",
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "config.blob",
		},
	}
	if err := s.Push(ctx, configDesc, bytes.NewReader(config)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test push manifest
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers: []ocispec.Descriptor{
			gotDesc,
		},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test tag
	ref := "foobar"
	if err := s.Tag(ctx, manifestDesc, ref); err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	// test resolve
	gotManifestDesc, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotManifestDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotManifestDesc, manifestDesc)
	}

	// test fetch
	exists, err = s.Exists(ctx, gotManifestDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	mrc, err := s.Fetch(ctx, gotManifestDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err = io.ReadAll(mrc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = mrc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, manifestJSON) {
		t.Errorf("Store.Fetch() = %v, want %v", got, manifestJSON)
	}
}

func TestStore_Close(t *testing.T) {
	content := []byte("hello world")
	name := "test.txt"
	mediaType := "test"
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}
	ref := "foobar"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	ctx := context.Background()

	// test push
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}

	// test close
	if err := s.Close(); err != nil {
		t.Error("Store.Close() error =", err)
	}
	// test close twice
	if err := s.Close(); err != nil {
		t.Error("Store.Close() error =", err)
	}

	// test add after closed
	if _, err := s.Add(ctx, name, mediaType, ""); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("Store.Add() = %v, want %v", err, ErrStoreClosed)
	}

	// test push after closed
	if err = s.Push(ctx, desc, bytes.NewReader(content)); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("Store.Push() = %v, want %v", err, ErrStoreClosed)
	}

	// test exists after closed
	if _, err := s.Exists(ctx, desc); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("Store.Exists() = %v, want %v", err, ErrStoreClosed)
	}

	// test tag after closed
	if err := s.Tag(ctx, desc, ref); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("Store.Tag() = %v, want %v", err, ErrStoreClosed)
	}

	// test resolve after closed
	if _, err := s.Resolve(ctx, ref); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("Store.Resolve() = %v, want %v", err, ErrStoreClosed)
	}

	// test fetch after closed
	if _, err := s.Fetch(ctx, desc); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("Store.Fetch() = %v, want %v", err, ErrStoreClosed)
	}

	// test Predecessors after closed
	if _, err := s.Predecessors(ctx, desc); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("Store.Predecessors() = %v, want %v", err, ErrStoreClosed)
	}
}

func TestStore_File_Push(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "test.txt",
		},
	}
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}
}

func TestStore_Dir_Push(t *testing.T) {
	tempDir := t.TempDir()
	dirName := "testdir"
	dirPath := filepath.Join(tempDir, dirName)
	if err := os.MkdirAll(dirPath, 0777); err != nil {
		t.Fatal("error calling Mkdir(), error =", err)
	}

	content := []byte("hello world")
	fileName := "test.txt"
	if err := os.WriteFile(filepath.Join(dirPath, fileName), content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add
	desc, err := s.Add(ctx, dirName, "", dirPath)
	if err != nil {
		t.Fatal("Store.Add() error=", err)
	}

	val, ok := s.digestToPath.Load(desc.Digest)
	if !ok {
		t.Fatal("failed to find internal gz")
	}
	tmpPath := val.(string)
	zrc, err := os.Open(tmpPath)
	if err != nil {
		t.Fatal("failed to open internal gz")
	}
	gz, err := io.ReadAll(zrc)
	if err != nil {
		t.Fatal("failed to read internal gz")
	}
	if err := zrc.Close(); err != nil {
		t.Fatal("failed to close internal gz reader")
	}

	anotherTempDir := t.TempDir()
	// test with another file store instance to mock push gz
	anotherS, err := New(anotherTempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer anotherS.Close()

	// test push
	if err := anotherS.Push(ctx, desc, bytes.NewReader(gz)); err != nil {
		t.Fatal("Store.Push() error =", err)

	}

	// test exists
	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, gz) {
		t.Errorf("Store.Fetch() = %v, want %v", got, gz)
	}

	// test file content
	path := filepath.Join(s.workingDir, dirName, fileName)
	fp, err := os.Open(path)
	if err != nil {
		t.Fatalf("failed to open file %s:%v", path, err)
	}
	fc, err := io.ReadAll(fp)
	if err != nil {
		t.Fatalf("failed to read file %s:%v", path, err)
	}
	if err := fp.Close(); err != nil {
		t.Fatalf("failed to close file %s:%v", path, err)
	}

	anotherFilePath := filepath.Join(anotherS.workingDir, dirName, fileName)
	anotherFp, err := os.Open(anotherFilePath)
	if err != nil {
		t.Fatalf("failed to open file %s:%v", anotherFilePath, err)
	}
	anotherFc, err := io.ReadAll(anotherFp)
	if err != nil {
		t.Fatalf("failed to read file %s:%v", anotherFilePath, err)
	}
	if err := anotherFp.Close(); err != nil {
		t.Fatalf("failed to close file %s:%v", anotherFilePath, err)
	}

	if !bytes.Equal(fc, anotherFc) {
		t.Errorf("file content mismatch")
	}
}

// Related issue: https://github.com/oras-project/oras-go/issues/1499
func TestStore_Dir_Push_HardLinkAcrossDirectories(t *testing.T) {
	const title = "data"
	raw := createTar(t, []tarEntry{
		{name: "data/", mode: os.ModeDir | 0755},
		{name: "data/a/", mode: os.ModeDir | 0755},
		{name: "data/b/", mode: os.ModeDir | 0755},
		{name: "data/a/file", content: "same content\n", mode: 0644},
		{name: "data/b/file", linkname: "data/a/file", mode: 0644, isHardLink: true},
	})
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	blob := gz.Bytes()
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: title,
			AnnotationUnpack:        "true",
			AnnotationDigest:        digest.FromBytes(raw).String(),
		},
	}

	workDir := t.TempDir()
	s, err := New(workDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	if err := s.Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	a, err := os.Lstat(filepath.Join(workDir, title, "a", "file"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Lstat(filepath.Join(workDir, title, "b", "file"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a, b) {
		t.Error("data/b/file is not a hard link to data/a/file")
	}
}

func TestStore_Dir_Push_SkipUnpack(t *testing.T) {
	// add a file to file store, and obtain its directory as gz
	tempDir := t.TempDir()
	dirName := "testdir"
	dirPath := filepath.Join(tempDir, dirName)
	if err := os.MkdirAll(dirPath, 0777); err != nil {
		t.Fatal("error calling Mkdir(), error =", err)
	}
	content := []byte("hello world")
	fileName := "test.txt"
	if err := os.WriteFile(filepath.Join(dirPath, fileName), content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()
	desc, err := s.Add(ctx, dirName, "", dirPath)
	if err != nil {
		t.Fatal("Store.Add() error=", err)
	}
	val, ok := s.digestToPath.Load(desc.Digest)
	if !ok {
		t.Fatal("failed to find internal gz")
	}
	tmpPath := val.(string)
	zrc, err := os.Open(tmpPath)
	if err != nil {
		t.Fatal("failed to open internal gz")
	}
	gz, err := io.ReadAll(zrc)
	if err != nil {
		t.Fatal("failed to read internal gz")
	}
	if err := zrc.Close(); err != nil {
		t.Fatal("failed to close internal gz reader")
	}

	// push the gz to another store
	anotherTempDir := t.TempDir()
	anotherS, err := New(anotherTempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer anotherS.Close()
	anotherS.SkipUnpack = true
	gzPath := filepath.Join(anotherTempDir, dirName)

	// push the gz to the store
	if err := anotherS.Push(ctx, desc, bytes.NewReader(gz)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	pushedFile, err := os.Open(gzPath)
	if err != nil {
		t.Fatal("failed to open internal gz")
	}
	defer pushedFile.Close()
	pushedContent, err := io.ReadAll(pushedFile)
	if err != nil {
		t.Fatal(err)
	}

	// check that the pushedContent is equal to the original gz, i.e. it is
	// not unpacked
	if !bytes.Equal(gz, pushedContent) {
		t.Errorf("file content mismatch")
	}
}

func TestStore_Push_NoName(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}
}

func TestStore_Push_NoName_ExceedLimit(t *testing.T) {
	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	tempDir := t.TempDir()
	s, err := NewWithOptions(tempDir, StoreOptions{FallbackLimit: 1})
	if err != nil {
		t.Fatal("NewWithOptions() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	err = s.Push(ctx, desc, bytes.NewReader(blob))
	if !errors.Is(err, errdef.ErrSizeExceedsLimit) {
		t.Errorf("Store.Push() error = %v, want %v", err, errdef.ErrSizeExceedsLimit)
	}
}

func TestStore_Push_NoName_SizeNotMatch(t *testing.T) {
	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(blob),
		Size:      1,
	}

	tempDir := t.TempDir()
	s, err := NewWithOptions(tempDir, StoreOptions{FallbackLimit: 1})
	if err != nil {
		t.Fatal("NewWithOptions() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	err = s.Push(ctx, desc, bytes.NewReader(blob))
	if err == nil {
		t.Errorf("Store.Push() error = nil, want: error")
	}
}

func TestStore_Push_ManifestWithTitle(t *testing.T) {
	ctx := context.Background()
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "README.md")
	want := []byte("user content")
	if err := os.WriteFile(path, want, 0600); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()

	desc, err := oras.PackManifest(ctx, s, oras.PackManifestVersion1_1, "application/vnd.example", oras.PackManifestOptions{
		ManifestAnnotations: map[string]string{ocispec.AnnotationTitle: "README.md"},
	})
	if err != nil {
		t.Fatal("oras.PackManifest() error =", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("error calling ReadFile(), error =", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("file content = %q, want %q", got, want)
	}

	if err := s.Tag(ctx, desc, "latest"); err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
}

func TestStore_File_NotFound(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "test.txt",
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Error("Store.Exists() error =", err)
	}
	if exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, false)
	}

	_, err = s.Fetch(ctx, desc)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Fetch() error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestStore_File_ContentBadPush(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "test.txt",
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	err = s.Push(ctx, desc, strings.NewReader("foobar"))
	if err == nil {
		t.Errorf("Store.Push() error = %v, wantErr %v", err, true)
	}
}

func TestStore_File_Add(t *testing.T) {
	content := []byte("hello world")
	name := "test.txt"
	mediaType := "test"
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tempDir := t.TempDir()
	path := filepath.Join(tempDir, name)
	if err := os.WriteFile(path, content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add
	gotDesc, err := s.Add(ctx, name, mediaType, path)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	if descriptor.FromOCI(gotDesc) != descriptor.FromOCI(desc) {
		t.Fatal("got descriptor mismatch")
	}

	// test exists
	exists, err := s.Exists(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}
}

func TestStore_Dir_Add(t *testing.T) {
	tempDir := t.TempDir()
	dirName := "testdir"
	dirPath := filepath.Join(tempDir, dirName)
	if err := os.MkdirAll(dirPath, 0777); err != nil {
		t.Fatal("error calling Mkdir(), error =", err)
	}

	content := []byte("hello world")
	if err := os.WriteFile(filepath.Join(dirPath, "test.txt"), content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add
	gotDesc, err := s.Add(ctx, dirName, "", dirPath)
	if err != nil {
		t.Fatal("Store.Add() error=", err)
	}

	// test exists
	exists, err := s.Exists(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	val, ok := s.digestToPath.Load(gotDesc.Digest)
	if !ok {
		t.Fatal("failed to find internal gz")
	}
	tmpPath := val.(string)
	zrc, err := os.Open(tmpPath)
	if err != nil {
		t.Fatal("failed to open internal gz")
	}
	gotgz, err := io.ReadAll(zrc)
	if err != nil {
		t.Fatal("failed to read internal gz")
	}

	// test fetch
	rc, err := s.Fetch(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, gotgz) {
		t.Errorf("Store.Fetch() = %v, want %v", got, gotgz)
	}
}

func TestStore_Dir_Add_SymlinkedDir(t *testing.T) {
	tempDir := t.TempDir()
	targetPath := filepath.Join(tempDir, "target")
	if err := os.MkdirAll(targetPath, 0777); err != nil {
		t.Fatal("error calling Mkdir(), error =", err)
	}

	content := []byte("hello world")
	fileName := "test.txt"
	if err := os.WriteFile(filepath.Join(targetPath, fileName), content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	// the directory is added through a relative symlink to it
	linkName := "testdir"
	linkPath := filepath.Join(tempDir, linkName)
	if err := os.Symlink("target", linkPath); err != nil {
		t.Skip("symlinks not available:", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	desc, err := s.Add(ctx, linkName, "", linkPath)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	defer rc.Close()

	// test push with another file store instance
	anotherTempDir := t.TempDir()
	anotherS, err := New(anotherTempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer anotherS.Close()
	if err := anotherS.Push(ctx, desc, rc); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test file content
	got, err := os.ReadFile(filepath.Join(anotherTempDir, linkName, fileName))
	if err != nil {
		t.Fatal("failed to read the pushed file, error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("pushed file content = %v, want %v", got, content)
	}

	// test a symlink to a missing directory
	danglingPath := filepath.Join(tempDir, "dangling")
	if err := os.Symlink("missing", danglingPath); err != nil {
		t.Fatal("error calling Symlink(), error =", err)
	}
	if _, err := s.descriptorFromDir(ctx, "dangling", "", danglingPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Store.descriptorFromDir() error = %v, want %v", err, os.ErrNotExist)
	}
}

func TestStore_File_SameContent_DuplicateName(t *testing.T) {
	content := []byte("hello world")
	name := "test.txt"
	mediaType := "test"
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tempDir := t.TempDir()
	path := filepath.Join(tempDir, name)
	if err := os.WriteFile(path, content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add
	gotDesc, err := s.Add(ctx, name, mediaType, path)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	if descriptor.FromOCI(gotDesc) != descriptor.FromOCI(desc) {
		t.Fatal("got descriptor mismatch")
	}

	// test exists
	exists, err := s.Exists(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}

	// test duplicate name
	if _, err := s.Add(ctx, name, mediaType, path); !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Store.Add() = %v, want %v", err, ErrDuplicateName)
	}

	// test push of the added content
	if err := s.Push(ctx, gotDesc, bytes.NewReader(content)); !errors.Is(err, errdef.ErrAlreadyExists) {
		t.Errorf("Store.Push() = %v, want %v", err, errdef.ErrAlreadyExists)
	}
}

func TestStore_File_DifferentContent_DuplicateName(t *testing.T) {
	content_1 := []byte("hello world")
	content_2 := []byte("goodbye world")

	name_1 := "test_1.txt"
	name_2 := "test_2.txt"

	mediaType_1 := "test"
	mediaType_2 := "test_2"
	desc_1 := ocispec.Descriptor{
		MediaType: mediaType_1,
		Digest:    digest.FromBytes(content_1),
		Size:      int64(len(content_1)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_1,
		},
	}

	tempDir := t.TempDir()
	path_1 := filepath.Join(tempDir, name_1)
	if err := os.WriteFile(path_1, content_1, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add
	gotDesc, err := s.Add(ctx, name_1, mediaType_1, path_1)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	if descriptor.FromOCI(gotDesc) != descriptor.FromOCI(desc_1) {
		t.Fatal("got descriptor mismatch")
	}

	// test exists
	exists, err := s.Exists(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, gotDesc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content_1) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content_1)
	}

	// test add duplicate name
	path_2 := filepath.Join(tempDir, name_2)
	if err := os.WriteFile(path_2, content_2, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	if _, err := s.Add(ctx, name_1, mediaType_2, path_2); !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Store.Add() = %v, want %v", err, ErrDuplicateName)
	}
}

func TestStore_File_Add_MissingName(t *testing.T) {
	content := []byte("hello world")
	name := "test.txt"
	mediaType := "test"

	tempDir := t.TempDir()
	path := filepath.Join(tempDir, name)
	if err := os.WriteFile(path, content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add with empty name
	_, err = s.Add(ctx, "", mediaType, path)
	if !errors.Is(err, ErrMissingName) {
		t.Errorf("Store.Add() error = %v, want %v", err, ErrMissingName)
	}
}

func TestStore_File_Add_SameContent(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")

	name_1 := "test_1.txt"
	desc_1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_1,
		},
	}

	name_2 := "test_2.txt"
	desc_2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_2,
		},
	}

	tempDir := t.TempDir()
	path_1 := filepath.Join(tempDir, name_1)
	if err := os.WriteFile(path_1, content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}
	path_2 := filepath.Join(tempDir, name_2)
	if err := os.WriteFile(path_2, content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add
	gotDesc_1, err := s.Add(ctx, name_1, mediaType, path_1)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	if descriptor.FromOCI(gotDesc_1) != descriptor.FromOCI(desc_1) {
		t.Fatal("got descriptor mismatch")
	}

	gotDesc_2, err := s.Add(ctx, name_2, mediaType, path_2)
	if err != nil {
		t.Fatal("Store.Add() error =", err)
	}
	if descriptor.FromOCI(gotDesc_2) != descriptor.FromOCI(desc_2) {
		t.Fatal("got descriptor mismatch")
	}

	// test exists
	exists, err := s.Exists(ctx, gotDesc_1)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	exists, err = s.Exists(ctx, gotDesc_2)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc_1, err := s.Fetch(ctx, gotDesc_1)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got_1, err := io.ReadAll(rc_1)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc_1.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got_1, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got_1, content)
	}

	rc_2, err := s.Fetch(ctx, gotDesc_2)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got_2, err := io.ReadAll(rc_2)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc_2.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got_2, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got_2, content)
	}
}

func TestStore_File_Push_SameContent(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")

	name_1 := "test_1.txt"
	desc_1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_1,
		},
	}

	name_2 := "test_2.txt"
	desc_2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_2,
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	if err := s.Push(ctx, desc_1, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if err := s.Push(ctx, desc_2, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	exists, err = s.Exists(ctx, desc_2)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc_1, err := s.Fetch(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got_1, err := io.ReadAll(rc_1)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc_1.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got_1, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got_1, content)
	}

	rc_2, err := s.Fetch(ctx, desc_2)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got_2, err := io.ReadAll(rc_2)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc_2.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got_2, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got_2, content)
	}
}

func TestStore_File_Push_DuplicateName(t *testing.T) {
	mediaType := "test"
	name := "test.txt"
	content_1 := []byte("hello world")
	content_2 := []byte("goodbye world")
	desc_1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content_1),
		Size:      int64(len(content_1)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}
	desc_2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content_2),
		Size:      int64(len(content_2)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	err = s.Push(ctx, desc_1, bytes.NewReader(content_1))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content_1) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content_1)
	}

	// test push with duplicate name
	err = s.Push(ctx, desc_2, bytes.NewBuffer(content_2))
	if !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
	}
	if errors.Is(err, errdef.ErrAlreadyExists) {
		t.Errorf("Store.Push() error = %v, want not %v", err, errdef.ErrAlreadyExists)
	}

	// test push of the same content with the same name
	err = s.Push(ctx, desc_1, bytes.NewReader(content_1))
	if !errors.Is(err, ErrDuplicateName) || !errors.Is(err, errdef.ErrAlreadyExists) {
		t.Errorf("Store.Push() error = %v, want %v and %v", err, ErrDuplicateName, errdef.ErrAlreadyExists)
	}
}

func TestStore_File_Push_DuplicateName_AliasedTitle(t *testing.T) {
	// Each of these titles is written to the same file as "a.txt".
	for _, alias := range []string{"./a.txt", "x/../a.txt", "a.txt/"} {
		t.Run(alias, func(t *testing.T) {
			content_1 := []byte("hello world")
			content_2 := []byte("goodbye world")
			desc_1 := ocispec.Descriptor{
				MediaType:   "test",
				Digest:      digest.FromBytes(content_1),
				Size:        int64(len(content_1)),
				Annotations: map[string]string{ocispec.AnnotationTitle: "a.txt"},
			}
			desc_2 := ocispec.Descriptor{
				MediaType:   "test",
				Digest:      digest.FromBytes(content_2),
				Size:        int64(len(content_2)),
				Annotations: map[string]string{ocispec.AnnotationTitle: alias},
			}

			tempDir := t.TempDir()
			s, err := New(tempDir)
			if err != nil {
				t.Fatal("Store.New() error =", err)
			}
			defer s.Close()
			ctx := context.Background()

			if err := s.Push(ctx, desc_1, bytes.NewReader(content_1)); err != nil {
				t.Fatal("Store.Push() error =", err)
			}
			err = s.Push(ctx, desc_2, bytes.NewReader(content_2))
			if !errors.Is(err, ErrDuplicateName) {
				t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
			}

			// the first file must not be overwritten
			got, err := os.ReadFile(filepath.Join(tempDir, "a.txt"))
			if err != nil {
				t.Fatal("ReadFile() error =", err)
			}
			if !bytes.Equal(got, content_1) {
				t.Errorf("a.txt = %q, want %q", got, content_1)
			}

			// the same content under the aliased title already exists
			desc_3 := desc_1
			desc_3.Annotations = map[string]string{ocispec.AnnotationTitle: alias}
			err = s.Push(ctx, desc_3, bytes.NewReader(content_1))
			if !errors.Is(err, ErrDuplicateName) || !errors.Is(err, errdef.ErrAlreadyExists) {
				t.Errorf("Store.Push() error = %v, want %v and %v", err, ErrDuplicateName, errdef.ErrAlreadyExists)
			}
		})
	}
}

func TestStore_File_Push_DuplicateName_NestedTitle(t *testing.T) {
	raw := createTar(t, []tarEntry{
		{name: "data/", mode: os.ModeDir | 0755},
		{name: "data/a.txt", content: "from layer", mode: 0644},
	})
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	layer := gz.Bytes()
	layerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(layer),
		Size:      int64(len(layer)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "data",
			AnnotationUnpack:        "true",
			AnnotationDigest:        digest.FromBytes(raw).String(),
		},
	}
	fileContent := []byte("from file")
	fileDesc := func(title string) ocispec.Descriptor {
		return ocispec.Descriptor{
			MediaType:   "test",
			Digest:      digest.FromBytes(fileContent),
			Size:        int64(len(fileContent)),
			Annotations: map[string]string{ocispec.AnnotationTitle: title},
		}
	}

	t.Run("file title under an unpacked directory", func(t *testing.T) {
		workDir := t.TempDir()
		s, err := New(workDir)
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, layerDesc, bytes.NewReader(layer)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		err = s.Push(ctx, fileDesc("data/a.txt"), bytes.NewReader(fileContent))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
		}
		got, err := os.ReadFile(filepath.Join(workDir, "data", "a.txt"))
		if err != nil {
			t.Fatal("ReadFile() error =", err)
		}
		if string(got) != "from layer" {
			t.Errorf("data/a.txt = %q, want %q", got, "from layer")
		}

		// a name that only shares a prefix with the directory is not nested
		if err := s.Push(ctx, fileDesc("database.txt"), bytes.NewReader(fileContent)); err != nil {
			t.Errorf("Store.Push() error = %v, want nil", err)
		}
	})

	t.Run("unpacked directory over a pushed file", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, fileDesc("data/b.txt"), bytes.NewReader(fileContent)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		err = s.Push(ctx, layerDesc, bytes.NewReader(layer))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
		}
	})

	t.Run("file title under an unpacked directory that does not clash", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, layerDesc, bytes.NewReader(layer)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		err = s.Push(ctx, fileDesc("data/extra.txt"), bytes.NewReader(fileContent))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
		}
	})

	t.Run("file title under a pushed file", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, fileDesc("data"), bytes.NewReader(fileContent)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		err = s.Push(ctx, fileDesc("data/a.txt"), bytes.NewReader(fileContent))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
		}
	})

	t.Run("file title deep under an unpacked directory", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, layerDesc, bytes.NewReader(layer)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		err = s.Push(ctx, fileDesc("data/x/y/b.txt"), bytes.NewReader(fileContent))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
		}
	})

	t.Run("unpacked directory over a deeply nested file", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, fileDesc("data/x/y/b.txt"), bytes.NewReader(fileContent)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		// a failed push next to it must not hide it
		corrupted := bytes.Repeat([]byte("x"), len(fileContent))
		if err := s.Push(ctx, fileDesc("data/x/y/c.txt"), bytes.NewReader(corrupted)); err == nil {
			t.Fatal("Store.Push() error = nil, want error")
		}
		err = s.Push(ctx, layerDesc, bytes.NewReader(layer))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
		}
	})

	subRaw := createTar(t, []tarEntry{
		{name: "data/sub/", mode: os.ModeDir | 0755},
		{name: "data/sub/a.txt", content: "from sub layer", mode: 0644},
	})
	var subGz bytes.Buffer
	subZw := gzip.NewWriter(&subGz)
	if _, err := subZw.Write(subRaw); err != nil {
		t.Fatal(err)
	}
	if err := subZw.Close(); err != nil {
		t.Fatal(err)
	}
	subLayer := subGz.Bytes()
	subLayerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(subLayer),
		Size:      int64(len(subLayer)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "data/sub",
			AnnotationUnpack:        "true",
			AnnotationDigest:        digest.FromBytes(subRaw).String(),
		},
	}
	nestedRaw := createTar(t, []tarEntry{
		{name: "data/", mode: os.ModeDir | 0755},
		{name: "data/sub/", mode: os.ModeDir | 0755},
		{name: "data/sub/a.txt", content: "from layer", mode: 0644},
	})
	var nestedGz bytes.Buffer
	nestedZw := gzip.NewWriter(&nestedGz)
	if _, err := nestedZw.Write(nestedRaw); err != nil {
		t.Fatal(err)
	}
	if err := nestedZw.Close(); err != nil {
		t.Fatal(err)
	}
	nestedLayer := nestedGz.Bytes()
	nestedLayerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(nestedLayer),
		Size:      int64(len(nestedLayer)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "data",
			AnnotationUnpack:        "true",
			AnnotationDigest:        digest.FromBytes(nestedRaw).String(),
		},
	}

	// Directories unpacked into one another overlay each other: the later
	// layer wins.
	t.Run("unpacked directory under an unpacked directory", func(t *testing.T) {
		workDir := t.TempDir()
		s, err := New(workDir)
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, nestedLayerDesc, bytes.NewReader(nestedLayer)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		if err := s.Push(ctx, subLayerDesc, bytes.NewReader(subLayer)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		got, err := os.ReadFile(filepath.Join(workDir, "data", "sub", "a.txt"))
		if err != nil {
			t.Fatal("ReadFile() error =", err)
		}
		if string(got) != "from sub layer" {
			t.Errorf("data/sub/a.txt = %q, want %q", got, "from sub layer")
		}

		// a file under the overlaid directories is still rejected
		err = s.Push(ctx, fileDesc("data/sub/b.txt"), bytes.NewReader(fileContent))
		if !errors.Is(err, ErrDuplicateName) {
			t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
		}
	})

	t.Run("unpacked directory over an unpacked directory", func(t *testing.T) {
		workDir := t.TempDir()
		s, err := New(workDir)
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		defer s.Close()
		ctx := context.Background()

		if err := s.Push(ctx, subLayerDesc, bytes.NewReader(subLayer)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		if err := s.Push(ctx, nestedLayerDesc, bytes.NewReader(nestedLayer)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		got, err := os.ReadFile(filepath.Join(workDir, "data", "sub", "a.txt"))
		if err != nil {
			t.Fatal("ReadFile() error =", err)
		}
		if string(got) != "from layer" {
			t.Errorf("data/sub/a.txt = %q, want %q", got, "from layer")
		}
	})
}

func TestStore_File_Push_DuplicateName_NestedTitle_InFlight(t *testing.T) {
	raw := createTar(t, []tarEntry{
		{name: "data/", mode: os.ModeDir | 0755},
		{name: "data/a.txt", content: "from layer", mode: 0644},
	})
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	layer := gz.Bytes()
	layerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(layer),
		Size:      int64(len(layer)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "data",
			AnnotationUnpack:        "true",
			AnnotationDigest:        digest.FromBytes(raw).String(),
		},
	}
	fileContent := []byte("from file")
	fileDesc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(fileContent),
		Size:        int64(len(fileContent)),
		Annotations: map[string]string{ocispec.AnnotationTitle: "data/b.txt"},
	}

	tests := []struct {
		name          string
		first         ocispec.Descriptor
		firstContent  []byte
		second        ocispec.Descriptor
		secondContent []byte
	}{
		{
			name:          "file title under a directory being unpacked",
			first:         layerDesc,
			firstContent:  layer,
			second:        fileDesc,
			secondContent: fileContent,
		},
		{
			name:          "unpacked directory over a file being pushed",
			first:         fileDesc,
			firstContent:  fileContent,
			second:        layerDesc,
			secondContent: layer,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal("Store.New() error =", err)
			}
			defer s.Close()
			ctx := context.Background()

			reading := make(chan struct{})
			resume := make(chan struct{})
			firstErr := make(chan error, 1)
			go func() {
				firstErr <- s.Push(ctx, tt.first, &blockingReader{
					reader:  bytes.NewReader(tt.firstContent),
					reading: reading,
					resume:  resume,
				})
			}()
			<-reading

			err = s.Push(ctx, tt.second, bytes.NewReader(tt.secondContent))
			close(resume)
			if !errors.Is(err, ErrDuplicateName) {
				t.Errorf("Store.Push() error = %v, want %v", err, ErrDuplicateName)
			}
			if err := <-firstErr; err != nil {
				t.Error("Store.Push() error =", err)
			}
		})

		t.Run(tt.name+" that fails", func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal("Store.New() error =", err)
			}
			defer s.Close()
			ctx := context.Background()

			corrupted := bytes.Repeat([]byte("x"), len(tt.firstContent))
			if err := s.Push(ctx, tt.first, bytes.NewReader(corrupted)); err == nil {
				t.Fatal("Store.Push() error = nil, want error")
			}
			if err := s.Push(ctx, tt.second, bytes.NewReader(tt.secondContent)); err != nil {
				t.Error("Store.Push() error =", err)
			}
		})
	}
}

func BenchmarkStore_Push_ManyFiles(b *testing.B) {
	fileContent := []byte("hello world")
	desc := content.NewDescriptorFromBytes("test", fileContent)
	ctx := context.Background()
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("files=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s, err := New(b.TempDir())
				if err != nil {
					b.Fatal("Store.New() error =", err)
				}
				for i := range n {
					desc.Annotations = map[string]string{
						ocispec.AnnotationTitle: fmt.Sprintf("data/%d/%d.txt", i%100, i),
					}
					if err := s.Push(ctx, desc, bytes.NewReader(fileContent)); err != nil {
						b.Fatal("Store.Push() error =", err)
					}
				}
				if err := s.Close(); err != nil {
					b.Fatal("Store.Close() error =", err)
				}
			}
		})
	}
}

type blockingReader struct {
	reader  io.Reader
	reading chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (r *blockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		close(r.reading)
		<-r.resume
	})
	return r.reader.Read(p)
}

func TestStore_File_Fetch_ReplacedFile(t *testing.T) {
	content_1 := []byte("hello world")
	replacement := []byte("goodbye world")

	tests := []struct {
		name string
		// store saves content_1 as a.txt and returns its descriptor
		store func(ctx context.Context, s *Store, path string) (ocispec.Descriptor, error)
	}{
		{
			name: "pushed file",
			store: func(ctx context.Context, s *Store, _ string) (ocispec.Descriptor, error) {
				desc := ocispec.Descriptor{
					MediaType:   "test",
					Digest:      digest.FromBytes(content_1),
					Size:        int64(len(content_1)),
					Annotations: map[string]string{ocispec.AnnotationTitle: "a.txt"},
				}
				return desc, s.Push(ctx, desc, bytes.NewReader(content_1))
			},
		},
		{
			name: "added file",
			store: func(ctx context.Context, s *Store, path string) (ocispec.Descriptor, error) {
				if err := os.WriteFile(path, content_1, 0644); err != nil {
					return ocispec.Descriptor{}, err
				}
				return s.Add(ctx, "a.txt", "test", path)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			s, err := New(tempDir)
			if err != nil {
				t.Fatal("Store.New() error =", err)
			}
			defer s.Close()
			ctx := context.Background()
			path := filepath.Join(tempDir, "a.txt")

			desc, err := tt.store(ctx, s, path)
			if err != nil {
				t.Fatal("failed to store a.txt:", err)
			}
			got, err := content.FetchAll(ctx, s, desc)
			if err != nil {
				t.Fatal("FetchAll() error =", err)
			}
			if !bytes.Equal(got, content_1) {
				t.Errorf("FetchAll() = %q, want %q", got, content_1)
			}

			if err := os.WriteFile(path, replacement, 0644); err != nil {
				t.Fatal("WriteFile() error =", err)
			}
			rc, err := s.Fetch(ctx, desc)
			if err == nil {
				rc.Close()
			}
			if !errors.Is(err, content.ErrMismatchedDigest) {
				t.Errorf("Store.Fetch() error = %v, want %v", err, content.ErrMismatchedDigest)
			}
		})
	}
}

func TestCopy_File_SkipExistsCheckBelowSize_SharedFile(t *testing.T) {
	src := memory.New()
	ctx := context.Background()
	pushFile := func(name, content string) ocispec.Descriptor {
		desc, err := oras.PushBytes(ctx, src, "test", []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		desc.Annotations = map[string]string{ocispec.AnnotationTitle: name}
		return desc
	}
	shared := pushFile("shared.txt", "shared")
	other := pushFile("other.txt", "other")
	for ref, layers := range map[string][]ocispec.Descriptor{
		"a": {shared},
		"b": {shared, other},
	} {
		if _, err := oras.PackManifestN(ctx, src, oras.PackManifestVersion1_1, "application/vnd.test", []string{ref}, oras.PackManifestOptions{
			Layers: layers,
		}); err != nil {
			t.Fatal(err)
		}
	}

	dst, err := New(t.TempDir())
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer dst.Close()
	opts := oras.CopyOptions{}
	opts.SkipExistsCheckBelowSize = 1024
	// the second copy pushes shared.txt again, without checking whether it
	// exists
	for _, ref := range []string{"a", "b"} {
		if _, err := oras.Copy(ctx, src, ref, dst, "", opts); err != nil {
			t.Fatalf("Copy(%s) error = %v", ref, err)
		}
	}
	if exists, err := dst.Exists(ctx, other); err != nil || !exists {
		t.Errorf("Store.Exists(other.txt) = %v, %v, want true", exists, err)
	}
}

func TestStore_File_Push_ForceCAS(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")
	desc1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob1",
		},
	}
	desc2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob2",
		},
	}
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{desc1, desc2},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	s.ForceCAS = true
	defer s.Close()
	ctx := context.Background()

	// push blob1
	if err := s.Push(ctx, desc1, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	// push manifest
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// verify blob2 not exists
	exists, err := s.Exists(ctx, desc2)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if exists {
		t.Error("Blob2 is restored")
	}
}

func TestStore_File_Push_RestoreDuplicates(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")
	desc1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob1",
		},
	}
	desc2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob2",
		},
	}
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{desc1, desc2},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// push blob1
	if err := s.Push(ctx, desc1, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	// push manifest
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// verify blob2 is restored
	exists, err := s.Exists(ctx, desc2)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Error("Blob2 is not restored")
	}
	rc, err := s.Fetch(ctx, desc2)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}
}

func TestStore_File_Push_RestoreDuplicates_IgnoreNoName(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")
	desc1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob1",
		},
	}
	desc2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob2",
		},
	}
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{desc1, desc2},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}

	for _, forceCAS := range []bool{false, true} {
		t.Run(fmt.Sprintf("ForceCAS=%v", forceCAS), func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal("Store.New() error =", err)
			}
			defer s.Close()
			s.IgnoreNoName = true
			s.ForceCAS = forceCAS
			ctx := context.Background()

			// push blob1
			if err := s.Push(ctx, desc1, bytes.NewReader(content)); err != nil {
				t.Fatal("Store.Push() error =", err)
			}
			// push the unnamed manifest, which is discarded
			if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
				t.Fatal("Store.Push() error =", err)
			}

			// verify blob2 is restored unless ForceCAS is set
			exists, err := s.Exists(ctx, desc2)
			if err != nil {
				t.Fatal("Store.Exists() error =", err)
			}
			if want := !forceCAS; exists != want {
				t.Errorf("Store.Exists(blob2) = %v, want %v", exists, want)
			}
			// verify the manifest is still not saved
			exists, err = s.Exists(ctx, manifestDesc)
			if err != nil {
				t.Fatal("Store.Exists() error =", err)
			}
			if exists {
				t.Error("Unnamed manifest is saved in file store")
			}
		})
	}
}

func TestStore_File_Push_RestoreDuplicates_NotFound(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob1",
		},
	}
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{desc},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// push manifest before blob is fine
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Error("Store.Push(): error = ", err)
	}
}

func TestStore_File_Push_RestoreDuplicates_DuplicateName(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")
	blobDesc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob",
		},
	}
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{blobDesc},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	tempDir := t.TempDir()
	fallbackMock := &storageMock{
		Storage: cas.NewMemory(),
	}
	s, err := NewWithOptions(tempDir, StoreOptions{FallbackStorage: fallbackMock})
	if err != nil {
		t.Fatal("NewWithOptions() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// push blob as unnamed
	if err := fallbackMock.Push(ctx, blobDesc, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	// push manifest
	fallbackMock.OnFetch = func(ctx context.Context, desc ocispec.Descriptor) error {
		if desc.Digest == blobDesc.Digest {
			// push blob before being restored by manifest put to simulate
			// concurrent pushing for race condition
			if err := s.Push(ctx, blobDesc, bytes.NewReader(content)); err != nil {
				t.Fatal("Store.Push() error =", err)
			}
		}
		return nil
	}
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// verify blob is restored
	got, err := os.ReadFile(filepath.Join(tempDir, "blob"))
	if err != nil {
		t.Fatal("os.ReadFile() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("os.ReadFile() = %v, want %v", got, content)
	}
}

func TestStore_File_Push_RestoreDuplicates_Failure(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")
	blobDesc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "blob",
		},
	}
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{blobDesc},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	tempDir := t.TempDir()
	fallbackMock := &storageMock{
		Storage: cas.NewMemory(),
	}
	s, err := NewWithOptions(tempDir, StoreOptions{FallbackStorage: fallbackMock})
	if err != nil {
		t.Fatal("NewWithOptions() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// push manifest
	wantErr := errors.New("restoreDuplicates: fetch error")
	fallbackMock.OnFetch = func(ctx context.Context, desc ocispec.Descriptor) error {
		if desc.Digest == blobDesc.Digest {
			return wantErr
		}
		return nil
	}
	// the manifest is discarded with IgnoreNoName, and the error is still returned
	s.IgnoreNoName = true
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); !errors.Is(err, wantErr) {
		t.Fatalf("Store.Push() error = %v, wantErr %v", err, wantErr)
	}
	s.IgnoreNoName = false
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); !errors.Is(err, wantErr) {
		t.Fatalf("Store.Push() error = %v, wantErr %v", err, wantErr)
	}
}

func TestStore_File_Fetch_SameDigest_NoName(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")

	name_1 := "test_1.txt"
	desc_1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_1,
		},
	}

	desc_2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	if err := s.Push(ctx, desc_1, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if err := s.Push(ctx, desc_2, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	exists, err = s.Exists(ctx, desc_2)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc_1, err := s.Fetch(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got_1, err := io.ReadAll(rc_1)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc_1.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got_1, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got_1, content)
	}

	rc_2, err := s.Fetch(ctx, desc_2)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got_2, err := io.ReadAll(rc_2)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc_2.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got_2, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got_2, content)
	}
}

func TestStore_File_Fetch_SameDigest_DifferentName(t *testing.T) {
	mediaType := "test"
	content := []byte("hello world")

	name_1 := "test_1.txt"
	desc_1 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_1,
		},
	}

	name_2 := "test_2.txt"
	desc_2 := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name_2,
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test desc_1
	if err := s.Push(ctx, desc_1, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	exists, err := s.Exists(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	rc_1, err := s.Fetch(ctx, desc_1)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got_1, err := io.ReadAll(rc_1)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc_1.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got_1, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got_1, content)
	}

	// test desc_2
	exists, err = s.Exists(ctx, desc_2)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, false)
	}

	_, err = s.Fetch(ctx, desc_2)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Fetch() error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestStore_File_Push_Overwrite(t *testing.T) {
	mediaType := "test"
	name := "test.txt"
	old_content := []byte("hello world")
	new_content := []byte("goodbye world")
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(new_content),
		Size:      int64(len(new_content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tempDir := t.TempDir()
	path := filepath.Join(tempDir, name)
	if err := os.WriteFile(path, old_content, 0666); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test push
	err = s.Push(ctx, desc, bytes.NewReader(new_content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, new_content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, new_content)
	}

}

func TestStore_File_Push_ReplacesExistingFile(t *testing.T) {
	const name, old = "test.txt", "my own copy"
	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(blob),
		Size:        int64(len(blob)),
		Annotations: map[string]string{ocispec.AnnotationTitle: name},
	}

	tests := []struct {
		name    string
		content string
		cancel  bool
		wantErr error
		want    string
	}{
		{name: "verified content", content: "hello world", want: "hello world"},
		{name: "mismatched digest", content: "hello wOrld", wantErr: content.ErrMismatchedDigest, want: old},
		{name: "truncated content", content: "hello", wantErr: io.ErrUnexpectedEOF, want: old},
		{name: "trailing data", content: "hello world!", wantErr: content.ErrTrailingData, want: old},
		{name: "canceled", content: "hello world", cancel: true, wantErr: context.Canceled, want: old},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path, link := filepath.Join(dir, name), filepath.Join(t.TempDir(), "link")
			if err := os.WriteFile(path, []byte(old), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(path, link); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			s, err := New(dir)
			if err != nil {
				t.Fatal("Store.New() error =", err)
			}
			defer s.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				cancel()
			}

			if err := s.Push(ctx, desc, strings.NewReader(tt.content)); !errors.Is(err, tt.wantErr) {
				t.Fatalf("Store.Push() error = %v, want %v", err, tt.wantErr)
			}

			// the hard link shows that the same file was written
			for _, p := range []string{path, link} {
				got, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tt.want {
					t.Errorf("%s = %q, want %q", p, got, tt.want)
				}
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode() != before.Mode() {
				t.Errorf("mode = %v, want %v", after.Mode(), before.Mode())
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Errorf("working directory = %v, want only %s", entries, name)
			}
			if tt.wantErr == nil {
				rc, err := s.Fetch(ctx, desc)
				if err != nil {
					t.Fatal("Store.Fetch() error =", err)
				}
				rc.Close()
				return
			}

			// the name is still free, so the right content can be pushed
			if err := s.Push(t.Context(), desc, bytes.NewReader(blob)); err != nil {
				t.Fatal("Store.Push() of the right content error =", err)
			}
		})
	}
}

func TestStore_File_Push_ReplacesFileInReadOnlyDir(t *testing.T) {
	const name = "test.txt"
	blob := []byte("hello world")
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("my own copy"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0755)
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
	if err := s.Push(t.Context(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, blob) {
		t.Errorf("content = %q, want %q", got, blob)
	}
}

func TestStore_File_Push_VerificationFailure_RemovesFile(t *testing.T) {
	name := "test.txt"
	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tests := []struct {
		name    string
		content []byte
		wantErr error
	}{
		{
			name:    "mismatched digest",
			content: []byte("hello wOrld"),
			wantErr: content.ErrMismatchedDigest,
		},
		{
			name:    "truncated content",
			content: []byte("hello"),
			wantErr: io.ErrUnexpectedEOF,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			s, err := New(tempDir)
			if err != nil {
				t.Fatal("Store.New() error =", err)
			}
			defer s.Close()
			ctx := context.Background()

			err = s.Push(ctx, desc, bytes.NewReader(tt.content))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Store.Push() error = %v, want %v", err, tt.wantErr)
			}

			path := filepath.Join(tempDir, name)
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				got, _ := os.ReadFile(path)
				t.Fatalf("%s left behind after a failed push (stat error %v), content %q", path, err, got)
			}

			exists, err := s.Exists(ctx, desc)
			if err != nil {
				t.Fatal("Store.Exists() error =", err)
			}
			if exists {
				t.Errorf("Store.Exists() = %v, want %v", exists, false)
			}

			// the name is still free, so the right content can be pushed
			if err := s.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
				t.Fatal("Store.Push() of the right content error =", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("ReadFile() error =", err)
			}
			if !bytes.Equal(got, blob) {
				t.Errorf("file content = %q, want %q", got, blob)
			}
		})
	}
}

func TestStore_File_Push_DisableOverwrite(t *testing.T) {
	content := []byte("hello world")
	name := "test.txt"
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tempDir := t.TempDir()
	path := filepath.Join(tempDir, name)
	if err := os.WriteFile(path, content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	s.DisableOverwrite = true

	ctx := context.Background()
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if !errors.Is(err, ErrOverwriteDisallowed) {
		t.Fatalf("Store.Push() error = %v, want %v", err, ErrOverwriteDisallowed)
	}
	if !strings.Contains(err.Error(), name) {
		t.Errorf("Store.Push() error = %v, want it to name %q", err, name)
	}
}

func TestStore_File_Push_IgnoreNoName(t *testing.T) {
	config := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: "config",
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "manifest.json",
		},
	}
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	s.IgnoreNoName = true

	// push an OCI manifest
	ctx := context.Background()
	err = s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON))
	if err != nil {
		t.Fatal("Store.Push() error = ", err)
	}

	// verify the manifest is not saved
	exists, err := s.Exists(ctx, manifestDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if exists {
		t.Errorf("Unnamed manifest is saved in file store")
	}
	// verify the manifest is not indexed
	predecessors, err := s.Predecessors(ctx, configDesc)
	if err != nil {
		t.Fatal("Store.Predecessors() error = ", err)
	}
	if len(predecessors) != 0 {
		t.Errorf("Unnamed manifest is indexed in file store")
	}
}

func TestStore_File_Push_DisallowPathTraversal(t *testing.T) {
	content := []byte("hello world")
	name := "../test.txt"
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()

	ctx := context.Background()
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Fatalf("Store.Push() error = %v, want %v", err, ErrPathTraversalDisallowed)
	}
	if !strings.Contains(err.Error(), name) {
		t.Errorf("Store.Push() error = %v, want it to name %q", err, name)
	}
}

func TestStore_Dir_Push_DisallowPathTraversal(t *testing.T) {
	tempDir := t.TempDir()
	dirName := "../testdir"
	dirPath := filepath.Join(tempDir, dirName)
	if err := os.MkdirAll(dirPath, 0777); err != nil {
		t.Fatal("error calling Mkdir(), error =", err)
	}

	content := []byte("hello world")
	fileName := "test.txt"
	if err := os.WriteFile(filepath.Join(dirPath, fileName), content, 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// test add
	desc, err := s.Add(ctx, dirName, "", dirPath)
	if err != nil {
		t.Fatal("Store.Add() error=", err)
	}

	val, ok := s.digestToPath.Load(desc.Digest)
	if !ok {
		t.Fatal("failed to find internal gz")
	}
	tmpPath := val.(string)
	zrc, err := os.Open(tmpPath)
	if err != nil {
		t.Fatal("failed to open internal gz")
	}
	gz, err := io.ReadAll(zrc)
	if err != nil {
		t.Fatal("failed to read internal gz")
	}
	if err := zrc.Close(); err != nil {
		t.Fatal("failed to close internal gz reader")
	}

	anotherTempDir := t.TempDir()
	// test with another file store instance to mock push gz
	anotherS, err := New(anotherTempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer anotherS.Close()

	// test push
	err = anotherS.Push(ctx, desc, bytes.NewReader(gz))
	if !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Errorf("Store.Push() error = %v, want %v", err, ErrPathTraversalDisallowed)
	}
}

func TestStore_File_Push_PathTraversal(t *testing.T) {
	content := []byte("hello world")
	name := "../test.txt"
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: name,
		},
	}

	tempDir := t.TempDir()
	subTempDir, err := os.MkdirTemp(tempDir, "oras_filestore_*")
	if err != nil {
		t.Fatal("error creating temp dir, error =", err)
	}

	s, err := New(subTempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	s.AllowPathTraversalOnWrite = true

	ctx := context.Background()
	// test push
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	// test exists
	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetch
	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}
}

func TestStore_File_Push_Concurrent(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "test.txt",
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	concurrency := 64
	eg, egCtx := errgroup.WithContext(ctx)
	for i := range concurrency {
		eg.Go(func(i int) func() error {
			return func() error {
				if err := s.Push(egCtx, desc, bytes.NewReader(content)); err != nil {
					if errors.Is(err, ErrDuplicateName) {
						return nil
					}
					return fmt.Errorf("failed to push content: %v", err)
				}
				return nil
			}
		}(i))
	}

	if err := eg.Wait(); err != nil {
		t.Fatal(err)
	}

	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("Store.Fetch().Read() error =", err)
	}
	err = rc.Close()
	if err != nil {
		t.Error("Store.Fetch().Close() error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", got, content)
	}
}

func TestStore_File_Fetch_Concurrent(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "test.txt",
		},
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	if err := s.Push(ctx, desc, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	concurrency := 64
	eg, egCtx := errgroup.WithContext(ctx)

	for i := range concurrency {
		eg.Go(func(i int) func() error {
			return func() error {
				rc, err := s.Fetch(egCtx, desc)
				if err != nil {
					return fmt.Errorf("failed to fetch content: %v", err)
				}
				got, err := io.ReadAll(rc)
				if err != nil {
					t.Fatal("Store.Fetch().Read() error =", err)
				}
				err = rc.Close()
				if err != nil {
					t.Error("Store.Fetch().Close() error =", err)
				}
				if !bytes.Equal(got, content) {
					t.Errorf("Store.Fetch() = %v, want %v", got, content)
				}
				return nil
			}
		}(i))
	}

	if err := eg.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestStore_TagNotFound(t *testing.T) {
	ref := "foobar"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	_, err = s.Resolve(ctx, ref)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Resolve() error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestStore_TagUnknownContent(t *testing.T) {
	content := []byte(`{"layers":[]}`)
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	ref := "foobar"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	err = s.Tag(ctx, desc, ref)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Resolve() error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestStore_RepeatTag(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	generate := func(content []byte) ocispec.Descriptor {
		dgst := digest.FromBytes(content)
		desc := ocispec.Descriptor{
			MediaType: "test",
			Digest:    dgst,
			Size:      int64(len(content)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		}
		return desc
	}
	ref := "foobar"

	// initial tag
	content := []byte("hello world")
	desc := generate(content)
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	gotDesc, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	// repeat tag
	content = []byte("foo")
	desc = generate(content)
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	// repeat tag
	content = []byte("bar")
	desc = generate(content)
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}
}

func TestStore_Predecessors(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer s.Close()
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		dgst := digest.FromBytes(blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	generateIndex := func(manifests ...ocispec.Descriptor) {
		index := ocispec.Index{
			Manifests: manifests,
		}
		indexJSON, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageIndex, indexJSON)
	}
	generateArtifactManifest := func(subject ocispec.Descriptor, blobs ...ocispec.Descriptor) {
		var manifest spec.Artifact
		manifest.Subject = &subject
		manifest.Blobs = append(manifest.Blobs, blobs...)
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(spec.MediaTypeArtifactManifest, manifestJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))   // Blob 3
	generateManifest(descs[0], descs[1:3]...)                  // Blob 4
	generateManifest(descs[0], descs[3])                       // Blob 5
	generateManifest(descs[0], descs[1:4]...)                  // Blob 6
	generateIndex(descs[4:6]...)                               // Blob 7
	generateIndex(descs[6])                                    // Blob 8
	generateIndex()                                            // Blob 9
	generateIndex(descs[7:10]...)                              // Blob 10
	appendBlob(ocispec.MediaTypeImageLayer, []byte("sig_1"))   // Blob 11
	generateArtifactManifest(descs[6], descs[11])              // Blob 12
	appendBlob(ocispec.MediaTypeImageLayer, []byte("sig_2"))   // Blob 13
	generateArtifactManifest(descs[10], descs[13])             // Blob 14

	eg, egCtx := errgroup.WithContext(ctx)
	for i := range blobs {
		eg.Go(func(i int) func() error {
			return func() error {
				err := s.Push(egCtx, descs[i], bytes.NewReader(blobs[i]))
				if err != nil {
					return fmt.Errorf("failed to push test content to src: %d: %v", i, err)
				}
				return nil
			}
		}(i))
	}
	if err := eg.Wait(); err != nil {
		t.Fatal(err)
	}

	// verify predecessors
	wants := [][]ocispec.Descriptor{
		descs[4:7],            // Blob 0
		{descs[4], descs[6]},  // Blob 1
		{descs[4], descs[6]},  // Blob 2
		{descs[5], descs[6]},  // Blob 3
		{descs[7]},            // Blob 4
		{descs[7]},            // Blob 5
		{descs[8], descs[12]}, // Blob 6
		{descs[10]},           // Blob 7
		{descs[10]},           // Blob 8
		{descs[10]},           // Blob 9
		{descs[14]},           // Blob 10
		{descs[12]},           // Blob 11
		nil,                   // Blob 12
		{descs[14]},           // Blob 13
		nil,                   // Blob 14
	}
	for i, want := range wants {
		predecessors, err := s.Predecessors(ctx, descs[i])
		if err != nil {
			t.Errorf("Store.Predecessors(%d) error = %v", i, err)
		}
		if !equalDescriptorSet(predecessors, want) {
			t.Errorf("Store.Predecessors(%d) = %v, want %v", i, predecessors, want)
		}
	}
}

func TestCopy_File_MemoryToFile_FullCopy(t *testing.T) {
	src := memory.New()

	tempDir := t.TempDir()
	dst, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer dst.Close()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		dgst := digest.FromBytes(blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	generateManifest(descs[0], descs[1:3]...)                  // Blob 3

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[3]
	ref := "foobar"
	err = src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	// test copy
	gotDesc, err := oras.Copy(ctx, src, ref, dst, "", oras.CopyOptions{})
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("Copy() = %v, want %v", gotDesc, root)
	}

	// verify contents
	for i, desc := range descs {
		exists, err := dst.Exists(ctx, desc)
		if err != nil {
			t.Fatalf("dst.Exists(%d) error = %v", i, err)
		}
		if !exists {
			t.Errorf("dst.Exists(%d) = %v, want %v", i, exists, true)
		}
	}

	// verify tag
	gotDesc, err = dst.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("dst.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, root)
	}
}

func TestCopyGraph_MemoryToFile_FullCopy(t *testing.T) {
	src := memory.New()

	tempDir := t.TempDir()
	dst, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer dst.Close()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		dgst := digest.FromBytes(blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	generateIndex := func(manifests ...ocispec.Descriptor) {
		index := ocispec.Index{
			Manifests: manifests,
		}
		indexJSON, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageIndex, indexJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))   // Blob 3
	generateManifest(descs[0], descs[1:3]...)                  // Blob 4
	generateManifest(descs[0], descs[3])                       // Blob 5
	generateManifest(descs[0], descs[1:4]...)                  // Blob 6
	generateIndex(descs[4:6]...)                               // Blob 7
	generateIndex(descs[6])                                    // Blob 8
	generateIndex()                                            // Blob 9
	generateIndex(descs[7:10]...)                              // Blob 10

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// test copy
	srcTracker := &storageTracker{Storage: src}
	dstTracker := &storageTracker{Storage: dst}
	root := descs[len(descs)-1]
	if err := oras.CopyGraph(ctx, srcTracker, dstTracker, root, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// verify contents
	for i := range blobs {
		got, err := content.FetchAll(ctx, dst, descs[i])
		if err != nil {
			t.Errorf("content[%d] error = %v, wantErr %v", i, err, false)
			continue
		}
		if want := blobs[i]; !bytes.Equal(got, want) {
			t.Errorf("content[%d] = %v, want %v", i, got, want)
		}
	}

	// verify API counts
	if got, want := srcTracker.fetch, int64(len(blobs)); got != want {
		t.Errorf("count(src.Fetch()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.push, int64(0); got != want {
		t.Errorf("count(src.Push()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.exists, int64(0); got != want {
		t.Errorf("count(src.Exists()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.fetch, int64(0); got != want {
		t.Errorf("count(dst.Fetch()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.push, int64(len(blobs)); got != want {
		t.Errorf("count(dst.Push()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.exists, int64(len(blobs)); got != want {
		t.Errorf("count(dst.Exists()) = %v, want %v", got, want)
	}
}

func TestCopyGraph_MemoryToFile_TitledManifest(t *testing.T) {
	ctx := context.Background()
	src := memory.New()

	push := func(mediaType, title string, blob []byte) ocispec.Descriptor {
		desc := ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: title,
			},
		}
		if err := src.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
			t.Fatal("src.Push() error =", err)
		}
		return desc
	}

	config := []byte("config")
	configDesc := push(ocispec.MediaTypeImageConfig, "config.json", config)
	layer := []byte("layer")
	layerDesc := push(ocispec.MediaTypeImageLayer, "layer.tar", layer)
	manifestJSON, err := json.Marshal(ocispec.Manifest{Config: configDesc, Layers: []ocispec.Descriptor{layerDesc}})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := push(ocispec.MediaTypeImageManifest, "manifest.json", manifestJSON)
	indexJSON, err := json.Marshal(ocispec.Index{Manifests: []ocispec.Descriptor{manifestDesc}})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	indexDesc := push(ocispec.MediaTypeImageIndex, "index.json", indexJSON)

	dir := t.TempDir()
	want := []byte("user content")
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), want, 0600); err != nil {
		t.Fatal("os.WriteFile() error =", err)
	}
	dst, err := New(dir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer dst.Close()

	if err := oras.CopyGraph(ctx, src, dst, indexDesc, oras.DefaultCopyGraphOptions); err != nil {
		t.Fatal("oras.CopyGraph() error =", err)
	}
	for name, content := range map[string][]byte{
		"config.json":   config,
		"layer.tar":     layer,
		"manifest.json": want,
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("os.ReadFile(%q) error = %v", name, err)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("os.ReadFile(%q) = %q, want %q", name, got, content)
		}
	}
	for _, desc := range []ocispec.Descriptor{manifestDesc, indexDesc} {
		exists, err := dst.Exists(ctx, desc)
		if err != nil {
			t.Fatal("dst.Exists() error =", err)
		}
		if !exists {
			t.Errorf("dst.Exists(%s) = false, want true", desc.MediaType)
		}
	}
}

func TestCopyGraph_MemoryToFile_PartialCopy(t *testing.T) {
	src := memory.New()

	tempDir := t.TempDir()
	dst, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer dst.Close()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		dgst := digest.FromBytes(blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	generateIndex := func(manifests ...ocispec.Descriptor) {
		index := ocispec.Index{
			Manifests: manifests,
		}
		indexJSON, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageIndex, indexJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	generateManifest(descs[0], descs[1:3]...)                  // Blob 3
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))   // Blob 4
	generateManifest(descs[0], descs[4])                       // Blob 5
	generateIndex(descs[3], descs[5])                          // Blob 6

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// initial copy
	root := descs[3]
	if err := oras.CopyGraph(ctx, src, dst, root, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}
	// verify contents
	for i := range blobs[:4] {
		got, err := content.FetchAll(ctx, dst, descs[i])
		if err != nil {
			t.Fatalf("content[%d] error = %v, wantErr %v", i, err, false)
		}
		if want := blobs[i]; !bytes.Equal(got, want) {
			t.Fatalf("content[%d] = %v, want %v", i, got, want)
		}
	}

	// test copy
	srcTracker := &storageTracker{Storage: src}
	dstTracker := &storageTracker{Storage: dst}
	root = descs[len(descs)-1]
	if err := oras.CopyGraph(ctx, srcTracker, dstTracker, root, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// verify contents
	for i := range blobs {
		got, err := content.FetchAll(ctx, dst, descs[i])
		if err != nil {
			t.Errorf("content[%d] error = %v, wantErr %v", i, err, false)
			continue
		}
		if want := blobs[i]; !bytes.Equal(got, want) {
			t.Errorf("content[%d] = %v, want %v", i, got, want)
		}
	}

	// verify API counts
	if got, want := srcTracker.fetch, int64(3); got != want {
		t.Errorf("count(src.Fetch()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.push, int64(0); got != want {
		t.Errorf("count(src.Push()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.exists, int64(0); got != want {
		t.Errorf("count(src.Exists()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.fetch, int64(0); got != want {
		t.Errorf("count(dst.Fetch()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.push, int64(3); got != want {
		t.Errorf("count(dst.Push()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.exists, int64(5); got != want {
		t.Errorf("count(dst.Exists()) = %v, want %v", got, want)
	}
}

func TestCopy_File_FileToMemory_FullCopy(t *testing.T) {
	tempDir := t.TempDir()
	src, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer src.Close()

	dst := memory.New()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		dgst := digest.FromBytes(blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	generateManifest(descs[0], descs[1:3]...)                  // Blob 3

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[3]
	ref := "foobar"
	err = src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	// test copy
	gotDesc, err := oras.Copy(ctx, src, ref, dst, "", oras.CopyOptions{})
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("Copy() = %v, want %v", gotDesc, root)
	}

	// verify contents
	for i, desc := range descs {
		exists, err := dst.Exists(ctx, desc)
		if err != nil {
			t.Fatalf("dst.Exists(%d) error = %v", i, err)
		}
		if !exists {
			t.Errorf("dst.Exists(%d) = %v, want %v", i, exists, true)
		}
	}

	// verify tag
	gotDesc, err = dst.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("dst.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, root)
	}
}

func TestCopyGraph_FileToMemory_FullCopy(t *testing.T) {
	tempDir := t.TempDir()
	src, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer src.Close()

	dst := memory.New()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		dgst := digest.FromBytes(blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	generateIndex := func(manifests ...ocispec.Descriptor) {
		index := ocispec.Index{
			Manifests: manifests,
		}
		indexJSON, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageIndex, indexJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))   // Blob 3
	generateManifest(descs[0], descs[1:3]...)                  // Blob 4
	generateManifest(descs[0], descs[3])                       // Blob 5
	generateManifest(descs[0], descs[1:4]...)                  // Blob 6
	generateIndex(descs[4:6]...)                               // Blob 7
	generateIndex(descs[6])                                    // Blob 8
	generateIndex()                                            // Blob 9
	generateIndex(descs[7:10]...)                              // Blob 10

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// test copy
	srcTracker := &storageTracker{Storage: src}
	dstTracker := &storageTracker{Storage: dst}
	root := descs[len(descs)-1]
	if err := oras.CopyGraph(ctx, srcTracker, dstTracker, root, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// verify contents
	for i := range blobs {
		got, err := content.FetchAll(ctx, dst, descs[i])
		if err != nil {
			t.Errorf("content[%d] error = %v, wantErr %v", i, err, false)
			continue
		}
		if want := blobs[i]; !bytes.Equal(got, want) {
			t.Errorf("content[%d] = %v, want %v", i, got, want)
		}
	}

	// verify API counts
	if got, want := srcTracker.fetch, int64(len(blobs)); got != want {
		t.Errorf("count(src.Fetch()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.push, int64(0); got != want {
		t.Errorf("count(src.Push()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.exists, int64(0); got != want {
		t.Errorf("count(src.Exists()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.fetch, int64(0); got != want {
		t.Errorf("count(dst.Fetch()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.push, int64(len(blobs)); got != want {
		t.Errorf("count(dst.Push()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.exists, int64(len(blobs)); got != want {
		t.Errorf("count(dst.Exists()) = %v, want %v", got, want)
	}
}

func TestCopyGraph_FileToMemory_PartialCopy(t *testing.T) {
	tempDir := t.TempDir()
	src, err := New(tempDir)
	if err != nil {
		t.Fatal("Store.New() error =", err)
	}
	defer src.Close()

	dst := memory.New()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		dgst := digest.FromBytes(blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(blob)),
			Annotations: map[string]string{
				ocispec.AnnotationTitle: dgst.Encoded() + ".blob",
			},
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	generateIndex := func(manifests ...ocispec.Descriptor) {
		index := ocispec.Index{
			Manifests: manifests,
		}
		indexJSON, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageIndex, indexJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	generateManifest(descs[0], descs[1:3]...)                  // Blob 3
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))   // Blob 4
	generateManifest(descs[0], descs[4])                       // Blob 5
	generateIndex(descs[3], descs[5])                          // Blob 6

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// initial copy
	root := descs[3]
	if err := oras.CopyGraph(ctx, src, dst, root, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}
	// verify contents
	for i := range blobs[:4] {
		got, err := content.FetchAll(ctx, dst, descs[i])
		if err != nil {
			t.Fatalf("content[%d] error = %v, wantErr %v", i, err, false)
		}
		if want := blobs[i]; !bytes.Equal(got, want) {
			t.Fatalf("content[%d] = %v, want %v", i, got, want)
		}
	}

	// test copy
	srcTracker := &storageTracker{Storage: src}
	dstTracker := &storageTracker{Storage: dst}
	root = descs[len(descs)-1]
	if err := oras.CopyGraph(ctx, srcTracker, dstTracker, root, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// verify contents
	for i := range blobs {
		got, err := content.FetchAll(ctx, dst, descs[i])
		if err != nil {
			t.Errorf("content[%d] error = %v, wantErr %v", i, err, false)
			continue
		}
		if want := blobs[i]; !bytes.Equal(got, want) {
			t.Errorf("content[%d] = %v, want %v", i, got, want)
		}
	}

	// verify API counts
	if got, want := srcTracker.fetch, int64(3); got != want {
		t.Errorf("count(src.Fetch()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.push, int64(0); got != want {
		t.Errorf("count(src.Push()) = %v, want %v", got, want)
	}
	if got, want := srcTracker.exists, int64(0); got != want {
		t.Errorf("count(src.Exists()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.fetch, int64(0); got != want {
		t.Errorf("count(dst.Fetch()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.push, int64(3); got != want {
		t.Errorf("count(dst.Push()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.exists, int64(5); got != want {
		t.Errorf("count(dst.Exists()) = %v, want %v", got, want)
	}
}

func TestStore_resolveWritePath_PathTraversal(t *testing.T) {
	tempDir := t.TempDir()

	tests := []struct {
		name               string
		workingDir         string
		allowPathTraversal bool
		input              string
		want               string
		wantErr            error
	}{
		{
			name:               "good relative path with path traversal disallowed",
			workingDir:         tempDir,
			allowPathTraversal: false,
			input:              "test.txt",
			want:               filepath.Join(tempDir, "test.txt"),
			wantErr:            nil,
		},
		{
			name:               "good absolute path with path traversal disallowed",
			workingDir:         tempDir,
			allowPathTraversal: false,
			input:              filepath.Join(tempDir, "test.txt"),
			want:               filepath.Join(tempDir, "test.txt"),
			wantErr:            nil,
		},
		{
			name:               "bad absolute path with path traversal disallowed",
			workingDir:         tempDir,
			allowPathTraversal: false,
			input:              filepath.Clean(filepath.Join(tempDir, "../test.txt")),
			want:               "",
			wantErr:            ErrPathTraversalDisallowed,
		},
		{
			name:               "bad absolute path with path traversal allowed",
			workingDir:         tempDir,
			allowPathTraversal: true,
			input:              filepath.Clean(filepath.Join(tempDir, "../test.txt")),
			want:               filepath.Clean(filepath.Join(tempDir, "../test.txt")),
			wantErr:            nil,
		},
		{
			name:               "bad relative path with path traversal disallowed",
			workingDir:         tempDir,
			allowPathTraversal: false,
			input:              "../test.txt",
			want:               "",
			wantErr:            ErrPathTraversalDisallowed,
		},
		{
			name:               "bad relative path with path traversal allowed",
			workingDir:         tempDir,
			allowPathTraversal: true,
			input:              "../test.txt",
			want:               filepath.Clean(filepath.Join(tempDir, "../test.txt")),
			wantErr:            nil,
		},
		{
			name:               "bad relative directory path with path traversal disallowed",
			workingDir:         tempDir,
			allowPathTraversal: false,
			input:              "..",
			want:               "",
			wantErr:            ErrPathTraversalDisallowed,
		},
		{
			name:               "bad relative directory path with path traversal allowed",
			workingDir:         tempDir,
			allowPathTraversal: true,
			input:              "..",
			want:               filepath.Clean(filepath.Join(tempDir, "..")),
			wantErr:            nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(tt.workingDir)
			if err != nil {
				t.Fatalf("failed to create store: %v", err)
			}
			defer s.Close()

			s.AllowPathTraversalOnWrite = tt.allowPathTraversal
			got, err := s.resolveWritePath(tt.input)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("resolveWritePath() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("resolveWritePath() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStore_resolveWritePath_SymlinkTraversal(t *testing.T) {
	// GHSA-8xwf-rjm4-xvhv: resolveWritePath used a lexical filepath.Rel check
	// that passed for names like "out/secret.txt" even when "out" is a symlink
	// pointing outside workingDir.
	t.Run("symlink component in workingDir escaping write boundary is blocked", func(t *testing.T) {
		tempDir := t.TempDir()
		outside := filepath.Join(tempDir, "outside")
		if err := os.MkdirAll(outside, 0755); err != nil {
			t.Fatal(err)
		}
		workingDir := filepath.Join(tempDir, "store")
		if err := os.MkdirAll(workingDir, 0755); err != nil {
			t.Fatal(err)
		}
		// "store/out" is a symlink to a directory outside workingDir.
		if err := os.Symlink(outside, filepath.Join(workingDir, "out")); err != nil {
			t.Skip("symlinks not available:", err)
		}

		s, err := New(workingDir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		// "out/secret.txt" passes the lexical check but follows the symlink
		// to outside/secret.txt, escaping workingDir.
		_, err = s.resolveWritePath("out/secret.txt")
		if !errors.Is(err, ErrPathTraversalDisallowed) {
			t.Errorf("resolveWritePath() error = %v, want %v", err, ErrPathTraversalDisallowed)
		}
	})

	t.Run("regular subdirectory write within workingDir still works", func(t *testing.T) {
		tempDir := t.TempDir()
		workingDir := filepath.Join(tempDir, "store")
		subDir := filepath.Join(workingDir, "sub")
		if err := os.MkdirAll(subDir, 0755); err != nil {
			t.Fatal(err)
		}

		s, err := New(workingDir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		got, err := s.resolveWritePath("sub/file.txt")
		if err != nil {
			t.Fatalf("resolveWritePath() unexpected error: %v", err)
		}
		if want := filepath.Join(workingDir, "sub/file.txt"); got != want {
			t.Errorf("resolveWritePath() = %v, want %v", got, want)
		}
	})
}

func TestStore_resolveWritePath_Overwrite(t *testing.T) {
	t.Run("Target file already exists", func(t *testing.T) {
		tempDir := t.TempDir()

		s, err := New(tempDir)
		if err != nil {
			t.Fatalf("failed to create store: %v", err)
		}
		defer s.Close()
		s.DisableOverwrite = true

		existingFile := filepath.Join(tempDir, "test.txt")
		if err := os.WriteFile(existingFile, []byte("content"), 0444); err != nil {
			t.Fatalf("failed to create existing file: %v", err)
		}
		if _, err := s.resolveWritePath("test.txt"); !errors.Is(err, ErrOverwriteDisallowed) {
			t.Errorf("resolveWritePath() error = %v, wantErr %v", err, ErrOverwriteDisallowed)
		}
	})

	t.Run("Target file does not exist", func(t *testing.T) {
		tempDir := t.TempDir()

		s, err := New(tempDir)
		if err != nil {
			t.Fatalf("failed to create store: %v", err)
		}
		defer s.Close()
		s.DisableOverwrite = true

		got, err := s.resolveWritePath("test.txt")
		if err != nil {
			t.Fatalf("resolveWritePath() error = %v", err)
		}
		if want := filepath.Join(tempDir, "test.txt"); got != want {
			t.Errorf("resolveWritePath() = %v, want %v", got, want)
		}
	})

	t.Run("Invalid path", func(t *testing.T) {
		tempDir := t.TempDir()

		s, err := New(tempDir)
		if err != nil {
			t.Fatalf("failed to create store: %v", err)
		}
		defer s.Close()
		s.AllowPathTraversalOnWrite = true
		s.DisableOverwrite = true

		if _, err := s.resolveWritePath("\x00invalid:path/test.txt"); err == nil {
			t.Error("resolveWritePath() error = nil, wantErr = true")
		}
	})
}

func TestStore_BadDigest(t *testing.T) {
	data := []byte("hello world")
	ref := "foobar"

	t.Run("invalid digest", func(t *testing.T) {
		desc := ocispec.Descriptor{
			MediaType: "application/test",
			Size:      int64(len(data)),
			Digest:    "invalid-digest",
		}

		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		ctx := context.Background()
		if err := s.Push(ctx, desc, bytes.NewReader(data)); !errors.Is(err, digest.ErrDigestInvalidFormat) {
			t.Errorf("Store.Push() error = %v, wantErr %v", err, digest.ErrDigestInvalidFormat)

		}

		if err := s.Tag(ctx, desc, ref); !errors.Is(err, errdef.ErrNotFound) {
			t.Errorf("Store.Tag() error = %v, wantErr %v", err, errdef.ErrNotFound)
		}

		if _, err := s.Exists(ctx, desc); err != nil {
			t.Errorf("Store.Exists() error = %v, wantErr %v", err, nil)
		}

		if _, err := s.Fetch(ctx, desc); !errors.Is(err, errdef.ErrNotFound) {
			t.Errorf("Store.Fetch() error = %v, wantErr %v", err, errdef.ErrNotFound)
		}

		if _, err := s.Predecessors(ctx, desc); err != nil {
			t.Errorf("Store.Predecessors() error = %v, wantErr %v", err, nil)
		}
	})

	t.Run("unsupported digest (sha1)", func(t *testing.T) {
		h := sha1.New()
		h.Write(data)
		desc := ocispec.Descriptor{
			MediaType: "application/test",
			Size:      int64(len(data)),
			Digest:    digest.NewDigestFromBytes("sha1", h.Sum(nil)),
		}

		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("Store.New() error =", err)
		}
		ctx := context.Background()
		if err := s.Push(ctx, desc, bytes.NewReader(data)); !errors.Is(err, digest.ErrDigestUnsupported) {
			t.Errorf("Store.Push() error = %v, wantErr %v", err, digest.ErrDigestUnsupported)

		}

		if err := s.Tag(ctx, desc, ref); !errors.Is(err, errdef.ErrNotFound) {
			t.Errorf("Store.Tag() error = %v, wantErr %v", err, errdef.ErrNotFound)
		}

		if _, err := s.Exists(ctx, desc); err != nil {
			t.Errorf("Store.Exists() error = %v, wantErr %v", err, nil)
		}

		if _, err := s.Fetch(ctx, desc); !errors.Is(err, errdef.ErrNotFound) {
			t.Errorf("Store.Fetch() error = %v, wantErr %v", err, errdef.ErrNotFound)
		}

		if _, err := s.Predecessors(ctx, desc); err != nil {
			t.Errorf("Store.Predecessors() error = %v, wantErr %v", err, nil)
		}
	})
}

func equalDescriptorSet(actual []ocispec.Descriptor, expected []ocispec.Descriptor) bool {
	if len(actual) != len(expected) {
		return false
	}
	contains := func(node ocispec.Descriptor) bool {
		for _, candidate := range actual {
			if reflect.DeepEqual(candidate, node) {
				return true
			}
		}
		return false
	}
	for _, node := range expected {
		if !contains(node) {
			return false
		}
	}
	return true
}

func TestStore_tarModTime(t *testing.T) {
	clamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	zero := time.Time{}

	tests := []struct {
		name            string
		tarReproducible bool
		tarModTime      *time.Time
		want            *time.Time
	}{
		{"neither set keeps the times on disk", false, nil, nil},
		{"TarReproducible clamps to the zero time", true, nil, &zero},
		{"TarModTime clamps to the given time", false, &clamp, &clamp},
		{"TarModTime takes precedence over TarReproducible", true, &clamp, &clamp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Store{
				TarReproducible: tt.tarReproducible,
				TarModTime:      tt.tarModTime,
			}
			got := s.tarModTime()
			if (got == nil) != (tt.want == nil) {
				t.Fatalf("tarModTime() = %v, want %v", got, tt.want)
			}
			if got != nil && !got.Equal(*tt.want) {
				t.Errorf("tarModTime() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Creating the entries of a directory changes its modification time, so the
// time from the archive must be set after them.
func TestStore_Dir_RestoreModTime(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	modTimes := map[string]time.Time{
		"dir":              time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		"dir/sub":          time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
		"dir/sub/file.txt": time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
		"dir/empty":        time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC),
		"dir/file.txt":     time.Date(2024, 1, 5, 0, 0, 0, 0, time.UTC),
	}
	for _, name := range []string{"dir/sub", "dir/empty"} {
		if err := os.MkdirAll(filepath.Join(srcDir, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"dir/sub/file.txt", "dir/file.txt"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"dir/sub/file.txt", "dir/file.txt", "dir/sub", "dir/empty", "dir"} {
		if err := os.Chtimes(filepath.Join(srcDir, name), modTimes[name], modTimes[name]); err != nil {
			t.Fatal(err)
		}
	}

	src, err := New(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	desc, err := src.Add(ctx, "dir", "", "")
	if err != nil {
		t.Fatalf("Store.Add() error = %v", err)
	}
	rc, err := src.Fetch(ctx, desc)
	if err != nil {
		t.Fatalf("Store.Fetch() error = %v", err)
	}
	defer rc.Close()

	dstDir := t.TempDir()
	dst, err := New(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := dst.Push(ctx, desc, rc); err != nil {
		t.Fatalf("Store.Push() error = %v", err)
	}

	for name, want := range modTimes {
		fi, err := os.Stat(filepath.Join(dstDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.ModTime(); !got.Equal(want) {
			t.Errorf("modification time of %s = %v, want %v", name, got.UTC(), want)
		}
	}
}
