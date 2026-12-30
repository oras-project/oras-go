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

package oci

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	_ "crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/cas"
	"github.com/oras-project/oras-go/v3/internal/descriptor"
	"github.com/oras-project/oras-go/v3/internal/docker"
	"github.com/oras-project/oras-go/v3/internal/spec"
	"github.com/oras-project/oras-go/v3/registry"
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

func TestStoreInterface(t *testing.T) {
	var store any = &Store{}
	if _, ok := store.(oras.GraphTarget); !ok {
		t.Error("&Store{} does not conform oras.Target")
	}
	if _, ok := store.(registry.TagLister); !ok {
		t.Error("&Store{} does not conform registry.TagLister")
	}
}

func TestStore_Success(t *testing.T) {
	blob := []byte("test")
	blobDesc := content.NewDescriptorFromBytes("test", blob)
	manifest := []byte(`{"layers":[]}`)
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)
	ref := "foobar"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// validate layout
	layoutFilePath := filepath.Join(tempDir, ocispec.ImageLayoutFile)
	layoutFile, err := os.Open(layoutFilePath)
	if err != nil {
		t.Errorf("error opening layout file, error = %v", err)
	}
	defer layoutFile.Close()

	var layout *ocispec.ImageLayout
	err = json.NewDecoder(layoutFile).Decode(&layout)
	if err != nil {
		t.Fatal("error decoding layout, error =", err)
	}
	if want := ocispec.ImageLayoutVersion; layout.Version != want {
		t.Errorf("layout.Version = %s, want %s", layout.Version, want)
	}

	// validate index.json
	indexFilePath := filepath.Join(tempDir, "index.json")
	indexFile, err := os.Open(indexFilePath)
	if err != nil {
		t.Errorf("error opening layout file, error = %v", err)
	}
	defer indexFile.Close()

	var index *ocispec.Index
	err = json.NewDecoder(indexFile).Decode(&index)
	if err != nil {
		t.Fatal("error decoding index.json, error =", err)
	}
	if want := 2; index.SchemaVersion != want {
		t.Errorf("index.SchemaVersion = %v, want %v", index.SchemaVersion, want)
	}
	if want := "application/vnd.oci.image.index.v1+json"; index.MediaType != want {
		t.Errorf("index.MediaType = %s, want %s", index.MediaType, want)
	}

	// test push blob
	err = s.Push(ctx, blobDesc, bytes.NewReader(blob))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	internalResolver := s.tagResolver
	if got, want := len(internalResolver.Map()), 0; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test push manifest
	err = s.Push(ctx, manifestDesc, bytes.NewReader(manifest))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 1; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test resolving blob by digest
	gotDesc, err := s.Resolve(ctx, blobDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if want := blobDesc; gotDesc.Size != want.Size || gotDesc.Digest != want.Digest {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, blobDesc)
	}

	// test resolving manifest by digest
	gotDesc, err = s.Resolve(ctx, manifestDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, manifestDesc)
	}

	// test tag
	err = s.Tag(ctx, manifestDesc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 2; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test resolving manifest by tag
	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, manifestDesc)
	}

	// test fetch
	exists, err := s.Exists(ctx, manifestDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	rc, err := s.Fetch(ctx, manifestDesc)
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
	if !bytes.Equal(got, manifest) {
		t.Errorf("Store.Fetch() = %v, want %v", got, manifest)
	}
}

func TestStore_RelativeRoot_Success(t *testing.T) {
	blob := []byte("test")
	blobDesc := content.NewDescriptorFromBytes("test", blob)
	manifest := []byte(`{"layers":[]}`)
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)
	ref := "foobar"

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
		t.Fatal("New() error =", err)
	}
	if want := tempDir; s.root != want {
		t.Errorf("Store.root = %s, want %s", s.root, want)
	}
	// cd back to allow the temp directory to be removed
	t.Chdir(currDir)
	ctx := context.Background()

	// validate layout
	layoutFilePath := filepath.Join(tempDir, ocispec.ImageLayoutFile)
	layoutFile, err := os.Open(layoutFilePath)
	if err != nil {
		t.Errorf("error opening layout file, error = %v", err)
	}
	defer layoutFile.Close()

	var layout *ocispec.ImageLayout
	err = json.NewDecoder(layoutFile).Decode(&layout)
	if err != nil {
		t.Fatal("error decoding layout, error =", err)
	}
	if want := ocispec.ImageLayoutVersion; layout.Version != want {
		t.Errorf("layout.Version = %s, want %s", layout.Version, want)
	}

	// test push blob
	err = s.Push(ctx, blobDesc, bytes.NewReader(blob))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	internalResolver := s.tagResolver
	if got, want := len(internalResolver.Map()), 0; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test push manifest
	err = s.Push(ctx, manifestDesc, bytes.NewReader(manifest))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 1; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test resolving blob by digest
	gotDesc, err := s.Resolve(ctx, blobDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if want := blobDesc; gotDesc.Size != want.Size || gotDesc.Digest != want.Digest {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, blobDesc)
	}

	// test resolving manifest by digest
	gotDesc, err = s.Resolve(ctx, manifestDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, manifestDesc)
	}

	// test tag
	err = s.Tag(ctx, manifestDesc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 2; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test resolving manifest by tag
	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, manifestDesc)
	}

	// test fetch
	exists, err := s.Exists(ctx, manifestDesc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	rc, err := s.Fetch(ctx, manifestDesc)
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
	if !bytes.Equal(got, manifest) {
		t.Errorf("Store.Fetch() = %v, want %v", got, manifest)
	}
}

func TestStore_NotExistingRoot(t *testing.T) {
	tempDir := t.TempDir()
	root := filepath.Join(tempDir, "rootDir")
	_, err := New(root)
	if err != nil {
		t.Fatal("New() error =", err)
	}

	// validate layout
	layoutFilePath := filepath.Join(root, ocispec.ImageLayoutFile)
	layoutFile, err := os.Open(layoutFilePath)
	if err != nil {
		t.Errorf("error opening layout file, error = %v", err)
	}
	defer layoutFile.Close()

	var layout *ocispec.ImageLayout
	err = json.NewDecoder(layoutFile).Decode(&layout)
	if err != nil {
		t.Fatal("error decoding layout, error =", err)
	}
	if want := ocispec.ImageLayoutVersion; layout.Version != want {
		t.Errorf("layout.Version = %s, want %s", layout.Version, want)
	}

	// validate index.json
	indexFilePath := filepath.Join(root, "index.json")
	indexFile, err := os.Open(indexFilePath)
	if err != nil {
		t.Errorf("error opening layout file, error = %v", err)
	}
	defer indexFile.Close()

	var index *ocispec.Index
	err = json.NewDecoder(indexFile).Decode(&index)
	if err != nil {
		t.Fatal("error decoding index.json, error =", err)
	}
	if want := 2; index.SchemaVersion != want {
		t.Errorf("index.SchemaVersion = %v, want %v", index.SchemaVersion, want)
	}
}

func TestStore_ContentNotFound(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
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

func TestStore_ContentAlreadyExists(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	err = s.Push(ctx, desc, bytes.NewReader(content))
	if !errors.Is(err, errdef.ErrAlreadyExists) {
		t.Errorf("Store.Push() error = %v, want %v", err, errdef.ErrAlreadyExists)
	}
}

func TestStore_ContentBadPush(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	err = s.Push(ctx, desc, strings.NewReader("foobar"))
	if err == nil {
		t.Errorf("Store.Push() error = %v, wantErr %v", err, true)
	}
}

func TestStore_ResolveByTagReturnsFullDescriptor(t *testing.T) {
	content := []byte("hello world")
	ref := "hello-world:0.0.1"
	annotations := map[string]string{"name": "Hello"}
	desc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(content),
		Size:        int64(len(content)),
		Annotations: annotations,
	}

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Errorf("Store.Push() error = %v, wantErr %v", err, false)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Errorf("error tagging descriptor error = %v, wantErr %v", err, false)
	}

	resolvedDescr, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Errorf("error resolving descriptor error = %v, wantErr %v", err, false)
	}

	if !reflect.DeepEqual(resolvedDescr, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", resolvedDescr, desc)
	}
}

func TestStore_ResolveByDigestReturnsPlainDescriptor(t *testing.T) {
	content := []byte("hello world")
	ref := "hello-world:0.0.1"
	desc := ocispec.Descriptor{
		MediaType:   "test",
		Digest:      digest.FromBytes(content),
		Size:        int64(len(content)),
		Annotations: map[string]string{"name": "Hello"},
	}
	plainDescriptor := descriptor.Plain(desc)

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Errorf("Store.Push() error = %v, wantErr %v", err, false)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Errorf("error tagging descriptor error = %v, wantErr %v", err, false)
	}

	resolvedDescr, err := s.Resolve(ctx, string(desc.Digest))
	if err != nil {
		t.Errorf("error resolving descriptor error = %v, wantErr %v", err, false)
	}

	if !reflect.DeepEqual(resolvedDescr, plainDescriptor) {
		t.Errorf("Store.Resolve() = %v, want %v", resolvedDescr, plainDescriptor)
	}
}

func TestStore_TagNotFound(t *testing.T) {
	ref := "foobar"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	_, err = s.Resolve(ctx, ref)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Resolve() error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestStore_TagUnknownContent(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	ref := "foobar"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	err = s.Tag(ctx, desc, ref)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Resolve() error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestStore_DisableAutoSaveIndex(t *testing.T) {
	content := []byte(`{"layers":[]}`)
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	ref0 := "foobar"
	ref1 := "barfoo"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	// disable auto save
	s.AutoSaveIndex = false
	ctx := context.Background()

	// validate layout
	layoutFilePath := filepath.Join(tempDir, ocispec.ImageLayoutFile)
	layoutFile, err := os.Open(layoutFilePath)
	if err != nil {
		t.Errorf("error opening layout file, error = %v", err)
	}
	defer layoutFile.Close()

	var layout *ocispec.ImageLayout
	err = json.NewDecoder(layoutFile).Decode(&layout)
	if err != nil {
		t.Fatal("error decoding layout, error =", err)
	}
	if want := ocispec.ImageLayoutVersion; layout.Version != want {
		t.Errorf("layout.Version = %s, want %s", layout.Version, want)
	}

	// test push
	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	internalResolver := s.tagResolver
	if got, want := len(internalResolver.Map()), 1; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test resolving by digest
	gotDesc, err := s.Resolve(ctx, desc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	// test tag
	err = s.Tag(ctx, desc, ref0)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	err = s.Tag(ctx, desc, ref1)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 3; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}

	// test resolving by digest
	gotDesc, err = s.Resolve(ctx, ref0)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	// test index file
	if got, want := len(s.index.Manifests), 0; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
	if err := s.saveIndex(); err != nil {
		t.Fatal("Store.SaveIndex() error =", err)
	}
	// test index file again
	if got, want := len(s.index.Manifests), 2; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
	if _, err := os.Stat(s.indexPath); err != nil {
		t.Errorf("error: %s does not exist", s.indexPath)
	}

	// test untag
	err = s.Untag(ctx, ref0)
	if err != nil {
		t.Fatal("Store.Untag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 2; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 2; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
	if err := s.saveIndex(); err != nil {
		t.Fatal("Store.SaveIndex() error =", err)
	}
	// test index file again
	if got, want := len(s.index.Manifests), 1; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
}

func TestStore_RepeatTag(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()
	ref := "foobar"

	// get internal resolver
	internalResolver := s.tagResolver

	// first tag a manifest
	manifest := []byte(`{"layers":[]}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)
	err = s.Push(ctx, desc, bytes.NewReader(manifest))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 1; got != want {
		t.Errorf("len(resolver.Map()) = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 1; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 2; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 1; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	gotDesc, err := s.Resolve(ctx, desc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	// tag another manifest
	manifest = []byte(`{"layers":[], "annotations":{}}`)
	desc = content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)
	err = s.Push(ctx, desc, bytes.NewReader(manifest))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 3; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 2; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 3; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 2; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	gotDesc, err = s.Resolve(ctx, desc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	// tag a blob
	blob := []byte("foobar")
	desc = content.NewDescriptorFromBytes("test", blob)
	err = s.Push(ctx, desc, bytes.NewReader(blob))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 3; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 2; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 4; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 3; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	gotDesc, err = s.Resolve(ctx, desc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	// tag another blob
	blob = []byte("barfoo")
	desc = content.NewDescriptorFromBytes("test", blob)
	err = s.Push(ctx, desc, bytes.NewReader(blob))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 4; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 3; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 5; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 4; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	gotDesc, err = s.Resolve(ctx, desc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}

	gotDesc, err = s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, desc)
	}
}

// Related bug: https://github.com/oras-project/oras-go/issues/461
func TestStore_TagByDigest(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// get internal resolver
	internalResolver := s.tagResolver

	manifest := []byte(`{"layers":[]}`)
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)

	// push a manifest
	err = s.Push(ctx, manifestDesc, bytes.NewReader(manifest))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 1; got != want {
		t.Errorf("len(resolver.Map()) = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 1; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
	gotDesc, err := s.Resolve(ctx, manifestDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, manifestDesc)
	}

	// tag manifest by digest
	err = s.Tag(ctx, manifestDesc, manifestDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 1; got != want {
		t.Errorf("len(resolver.Map()) = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 1; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
	gotDesc, err = s.Resolve(ctx, manifestDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, manifestDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, manifestDesc)
	}

	// push a blob
	blob := []byte("foobar")
	blobDesc := content.NewDescriptorFromBytes("test", blob)
	err = s.Push(ctx, blobDesc, bytes.NewReader(blob))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if got, want := len(internalResolver.Map()), 1; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 1; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
	gotDesc, err = s.Resolve(ctx, blobDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if gotDesc.Digest != blobDesc.Digest || gotDesc.Size != blobDesc.Size {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, blobDesc)
	}

	// tag blob by digest
	err = s.Tag(ctx, blobDesc, blobDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	if got, want := len(internalResolver.Map()), 2; got != want {
		t.Errorf("resolver.Map() = %v, want %v", got, want)
	}
	if got, want := len(s.index.Manifests), 2; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
	gotDesc, err = s.Resolve(ctx, blobDesc.Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, blobDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, blobDesc)
	}
}

func TestStore_BadIndex(t *testing.T) {
	tempDir := t.TempDir()
	content := []byte("whatever")
	path := filepath.Join(tempDir, "index.json")
	os.WriteFile(path, content, 0666)

	_, err := New(tempDir)
	if err == nil {
		t.Errorf("New() error = nil, want: error")
	}
}

func TestStore_BadLayout(t *testing.T) {
	tempDir := t.TempDir()
	content := []byte("whatever")
	path := filepath.Join(tempDir, ocispec.ImageLayoutFile)
	os.WriteFile(path, content, 0666)

	_, err := New(tempDir)
	if err == nil {
		t.Errorf("New() error = nil, want: error")
	}
}

func TestStore_Predecessors(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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

func TestStore_ExistingStore(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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

	ctx := context.Background()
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

	// tag index root
	indexRoot := descs[10]
	tag := "latest"
	if err := s.Tag(ctx, indexRoot, tag); err != nil {
		t.Fatal("Tag() error =", err)
	}
	// tag index root by digest
	// related bug: https://github.com/oras-project/oras-go/issues/461
	if err := s.Tag(ctx, indexRoot, indexRoot.Digest.String()); err != nil {
		t.Fatal("Tag() error =", err)
	}

	// test with another OCI store instance to mock loading from an existing store
	anotherS, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}

	// test resolving index root by tag
	gotDesc, err := anotherS.Resolve(ctx, tag)
	if err != nil {
		t.Fatal("Store: Resolve() error =", err)
	}
	if !content.Equal(gotDesc, indexRoot) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, indexRoot)
	}

	// test resolving index root by digest
	gotDesc, err = anotherS.Resolve(ctx, indexRoot.Digest.String())
	if err != nil {
		t.Fatal("Store: Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, indexRoot) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, indexRoot)
	}

	// test resolving artifact manifest by digest
	artifactRootDesc := descs[12]
	gotDesc, err = anotherS.Resolve(ctx, artifactRootDesc.Digest.String())
	if err != nil {
		t.Fatal("Store: Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, artifactRootDesc) {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, artifactRootDesc)
	}

	// test resolving blob by digest
	gotDesc, err = anotherS.Resolve(ctx, descs[0].Digest.String())
	if err != nil {
		t.Fatal("Store.Resolve() error =", err)
	}
	if want := descs[0]; gotDesc.Size != want.Size || gotDesc.Digest != want.Digest {
		t.Errorf("Store.Resolve() = %v, want %v", gotDesc, want)
	}

	// test fetching OCI root index
	exists, err := anotherS.Exists(ctx, indexRoot)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	// test fetching blobs
	for i := range blobs {
		eg.Go(func(i int) func() error {
			return func() error {
				rc, err := s.Fetch(egCtx, descs[i])
				if err != nil {
					return fmt.Errorf("Store.Fetch(%d) error = %v", i, err)
				}
				got, err := io.ReadAll(rc)
				if err != nil {
					return fmt.Errorf("Store.Fetch(%d).Read() error = %v", i, err)
				}
				err = rc.Close()
				if err != nil {
					return fmt.Errorf("Store.Fetch(%d).Close() error = %v", i, err)
				}
				if !bytes.Equal(got, blobs[i]) {
					return fmt.Errorf("Store.Fetch(%d) = %v, want %v", i, got, blobs[i])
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
		nil,                   // Blob 12, no predecessors
		{descs[14]},           // Blob 13
		nil,                   // Blob 14, no predecessors
	}
	for i, want := range wants {
		predecessors, err := anotherS.Predecessors(ctx, descs[i])
		if err != nil {
			t.Errorf("Store.Predecessors(%d) error = %v", i, err)
		}
		if !equalDescriptorSet(predecessors, want) {
			t.Errorf("Store.Predecessors(%d) = %v, want %v", i, predecessors, want)
		}
	}
}

func Test_ExistingStore_Retag(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	manifest_1 := []byte(`{"layers":[]}`)
	manifestDesc_1 := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest_1)
	manifestDesc_1.Annotations = map[string]string{"key1": "val1"}

	// push a manifest
	err = s.Push(ctx, manifestDesc_1, bytes.NewReader(manifest_1))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	// tag manifest by digest
	err = s.Tag(ctx, manifestDesc_1, manifestDesc_1.Digest.String())
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	// tag manifest by tag
	ref := "foobar"
	err = s.Tag(ctx, manifestDesc_1, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	// verify index
	want := []ocispec.Descriptor{
		{
			MediaType: manifestDesc_1.MediaType,
			Digest:    manifestDesc_1.Digest,
			Size:      manifestDesc_1.Size,
			Annotations: map[string]string{
				"key1":                    "val1",
				ocispec.AnnotationRefName: ref,
			},
		},
	}
	if got := s.index.Manifests; !equalDescriptorSet(got, want) {
		t.Errorf("index.Manifests = %v, want %v", got, want)
	}

	// test with another OCI store instance to mock loading from an existing store
	anotherS, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	manifest_2 := []byte(`{"layers":[], "annotations":{}}`)
	manifestDesc_2 := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest_2)
	manifestDesc_2.Annotations = map[string]string{"key2": "val2"}

	err = anotherS.Push(ctx, manifestDesc_2, bytes.NewReader(manifest_2))
	if err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	err = anotherS.Tag(ctx, manifestDesc_2, ref)
	if err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	// verify index
	want = []ocispec.Descriptor{
		{
			MediaType: manifestDesc_1.MediaType,
			Digest:    manifestDesc_1.Digest,
			Size:      manifestDesc_1.Size,
			Annotations: map[string]string{
				"key1": "val1",
			},
		},
		{
			MediaType: manifestDesc_2.MediaType,
			Digest:    manifestDesc_2.Digest,
			Size:      manifestDesc_2.Size,
			Annotations: map[string]string{
				"key2":                    "val2",
				ocispec.AnnotationRefName: ref,
			},
		},
	}
	if got := anotherS.index.Manifests; !equalDescriptorSet(got, want) {
		t.Errorf("index.Manifests = %v, want %v", got, want)
	}
}

func TestCopy_MemoryToOCI_FullCopy(t *testing.T) {
	src := memory.New()

	tempDir := t.TempDir()
	dst, err := New(tempDir)
	if err != nil {
		t.Fatal("OCI.New() error =", err)
	}

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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

func TestCopyGraph_MemoryToOCI_FullCopy(t *testing.T) {
	src := cas.NewMemory()

	tempDir := t.TempDir()
	dst, err := New(tempDir)
	if err != nil {
		t.Fatal("OCI.New() error =", err)
	}

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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

func TestCopyGraph_MemoryToOCI_PartialCopy(t *testing.T) {
	src := cas.NewMemory()

	tempDir := t.TempDir()
	dst, err := New(tempDir)
	if err != nil {
		t.Fatal("OCI.New() error =", err)
	}

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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

func TestCopyGraph_OCIToMemory_FullCopy(t *testing.T) {
	tempDir := t.TempDir()
	src, err := New(tempDir)
	if err != nil {
		t.Fatal("OCI.New() error =", err)
	}

	dst := cas.NewMemory()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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

func TestCopyGraph_OCIToMemory_PartialCopy(t *testing.T) {
	tempDir := t.TempDir()
	src, err := New(tempDir)
	if err != nil {
		t.Fatal("OCI.New() error =", err)
	}

	dst := cas.NewMemory()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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

func TestStore_Tags(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	generateManifest := func(config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		// add annotation to make each manifest unique
		manifest.Annotations = map[string]string{
			"blob_index": strconv.Itoa(len(blobs)),
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	tagManifest := func(desc ocispec.Descriptor, ref string) {
		if err := s.Tag(ctx, desc, ref); err != nil {
			t.Fatal("Store.Tag() error =", err)
		}
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foobar"))  // Blob 1
	generateManifest(descs[0], descs[1])                       // Blob 2
	generateManifest(descs[0], descs[1])                       // Blob 3
	generateManifest(descs[0], descs[1])                       // Blob 4
	generateManifest(descs[0], descs[1])                       // Blob 5
	generateManifest(descs[0], descs[1])                       // Blob 6

	for i := range blobs {
		err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content: %d: %v", i, err)
		}
	}

	tagManifest(descs[3], "v2")
	tagManifest(descs[4], "v3")
	tagManifest(descs[5], "v1")
	tagManifest(descs[6], "v4")

	// test tags
	tests := []struct {
		name string
		last string
		want []string
	}{
		{
			name: "list all tags",
			want: []string{"v1", "v2", "v3", "v4"},
		},
		{
			name: "list from middle",
			last: "v2",
			want: []string{"v3", "v4"},
		},
		{
			name: "list from end",
			last: "v4",
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := s.Tags(ctx, tt.last, func(got []string) error {
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("Store.Tags() = %v, want %v", got, tt.want)
				}
				return nil
			}); err != nil {
				t.Errorf("Store.Tags() error = %v", err)
			}
		})
	}

	wantErr := errors.New("expected error")
	if err := s.Tags(ctx, "", func(got []string) error {
		return wantErr
	}); err != wantErr {
		t.Errorf("Store.Tags() error = %v, wantErr %v", err, wantErr)
	}
}

func TestStore_Tags_callbackCanDelete(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// Push a minimal manifest with a tag.
	config := []byte("config")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	layer := []byte("layer")
	layerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes(layer),
		Size:      int64(len(layer)),
	}
	manifestJSON, err := json.Marshal(ocispec.Manifest{
		Config: configDesc,
		Layers: []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	for _, blob := range []struct {
		desc ocispec.Descriptor
		data []byte
	}{
		{configDesc, config},
		{layerDesc, layer},
		{manifestDesc, manifestJSON},
	} {
		if err := s.Push(ctx, blob.desc, bytes.NewReader(blob.data)); err != nil {
			t.Fatalf("Store.Push() error = %v", err)
		}
	}
	if err := s.Tag(ctx, manifestDesc, "v1"); err != nil {
		t.Fatalf("Store.Tag() error = %v", err)
	}

	// Delete and GC both take the store write lock. They must not deadlock when
	// called from the Tags callback.
	done := make(chan error, 1)
	go func() {
		done <- s.Tags(ctx, "", func(tags []string) error {
			if !reflect.DeepEqual(tags, []string{"v1"}) {
				return fmt.Errorf("Store.Tags() callback got %v, want [v1]", tags)
			}
			if err := s.Delete(ctx, manifestDesc); err != nil {
				return fmt.Errorf("Store.Delete() in Tags callback: %w", err)
			}
			if err := s.GC(ctx); err != nil {
				return fmt.Errorf("Store.GC() in Tags callback: %w", err)
			}
			return nil
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Store.Tags() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Store.Tags() deadlocked while its callback called Delete and GC")
	}

	var got []string
	if err := s.Tags(ctx, "", func(tags []string) error {
		got = tags
		return nil
	}); err != nil {
		t.Fatalf("Store.Tags() error = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Store.Tags() after Delete = %v, want no tags", got)
	}
}

func TestStore_BasicDelete(t *testing.T) {
	content := []byte("test delete")
	desc := ocispec.Descriptor{
		MediaType: "test-delete",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	ref := "latest"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("NewDeletableStore() error =", err)
	}
	ctx := context.Background()

	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Errorf("Store.Push() error = %v, wantErr %v", err, false)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Errorf("error tagging descriptor error = %v, wantErr %v", err, false)
	}

	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	resolvedDescr, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Errorf("error resolving descriptor error = %v, wantErr %v", err, false)
	}

	if !reflect.DeepEqual(resolvedDescr, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", resolvedDescr, desc)
	}

	err = s.Delete(ctx, desc)
	if err != nil {
		t.Errorf("Store.Delete() = %v, wantErr %v", err, nil)
	}

	exists, err = s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, false)
	}
}

func TestStore_FetchAndDelete(t *testing.T) {
	// create a store
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("error =", err)
	}

	// push a content
	content := []byte("test delete")
	desc := ocispec.Descriptor{
		MediaType: "test-delete",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	err = s.Push(context.Background(), desc, bytes.NewReader(content))
	if err != nil {
		t.Fatal("error =", err)
	}

	// fetch a content
	rc, err := s.Fetch(context.Background(), desc)
	if err != nil {
		t.Fatal("error =", err)
	}

	// read and verify the content
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal("error =", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Store.Fetch() = %v, want %v", string(got), string(content))
	}
	rc.Close()

	// delete. If rc is not closed, Delete would fail on some systems.
	err = s.Delete(context.Background(), desc)
	if err != nil {
		t.Fatal("error =", err)
	}
}

func TestStore_PredecessorsAndDelete(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	s.AutoGC = false
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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
		descs[4:7],           // Blob 0
		{descs[4], descs[6]}, // Blob 1
		{descs[4], descs[6]}, // Blob 2
		{descs[5], descs[6]}, // Blob 3
		{descs[7]},           // Blob 4
		{descs[7]},           // Blob 5
		{descs[8]},           // Blob 6
		nil,                  // Blob 7
		nil,                  // Blob 8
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

	// delete a node and verify the result
	s.Delete(egCtx, descs[6])
	// verify predecessors
	wants = [][]ocispec.Descriptor{
		descs[4:6], // Blob 0
		{descs[4]}, // Blob 1
		{descs[4]}, // Blob 2
		{descs[5]}, // Blob 3
		{descs[7]}, // Blob 4
		{descs[7]}, // Blob 5
		{descs[8]}, // Blob 6
		nil,        // Blob 7
		nil,        // Blob 8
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

	// delete a node and verify the result
	s.Delete(egCtx, descs[8])
	// verify predecessors
	wants = [][]ocispec.Descriptor{
		descs[4:6], // Blob 0
		{descs[4]}, // Blob 1
		{descs[4]}, // Blob 2
		{descs[5]}, // Blob 3
		{descs[7]}, // Blob 4
		{descs[7]}, // Blob 5
		nil,        // Blob 6
		nil,        // Blob 7
		nil,        // Blob 8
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

	// delete a node and verify the result
	s.Delete(egCtx, descs[5])
	// verify predecessors
	wants = [][]ocispec.Descriptor{
		{descs[4]}, // Blob 0
		{descs[4]}, // Blob 1
		{descs[4]}, // Blob 2
		nil,        // Blob 3
		{descs[7]}, // Blob 4
		{descs[7]}, // Blob 5
		nil,        // Blob 6
		nil,        // Blob 7
		nil,        // Blob 8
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

func TestStore_DeleteWithAutoGC(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	generateManifest := func(config ocispec.Descriptor, subject *ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config:  config,
			Subject: subject,
			Layers:  layers,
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
	generateManifest(descs[0], nil, descs[1])                  // Blob 4
	generateManifest(descs[0], nil, descs[2])                  // Blob 5
	generateManifest(descs[0], nil, descs[3])                  // Blob 6
	generateIndex(descs[4:6]...)                               // Blob 7
	generateIndex(descs[6])                                    // Blob 8
	appendBlob(ocispec.MediaTypeImageLayer, []byte("world"))   // Blob 9
	generateManifest(descs[0], &descs[6], descs[9])            // Blob 10
	generateManifest(descs[0], &descs[10], descs[2])           // Blob 11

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

	// delete blob 4 and verify the result
	if err := s.Delete(egCtx, descs[4]); err != nil {
		t.Fatal(err)
	}

	// blob 1 and 4 are now deleted, and other blobs are still present
	notPresent := []ocispec.Descriptor{descs[1], descs[4]}
	for _, node := range notPresent {
		if exists, _ := s.Exists(egCtx, node); exists {
			t.Errorf("%v should not exist in store", node)
		}
	}
	stillPresent := []ocispec.Descriptor{descs[0], descs[2], descs[3], descs[5], descs[6], descs[7], descs[8], descs[9], descs[10], descs[11]}
	for _, node := range stillPresent {
		if exists, _ := s.Exists(egCtx, node); !exists {
			t.Errorf("%v should exist in store", node)
		}
	}

	// delete blob 8 and verify the result
	if err := s.Delete(egCtx, descs[8]); err != nil {
		t.Fatal(err)
	}

	// blob 1, 4 and 8 are now deleted, and other blobs are still present
	notPresent = []ocispec.Descriptor{descs[1], descs[4], descs[8]}
	for _, node := range notPresent {
		if exists, _ := s.Exists(egCtx, node); exists {
			t.Errorf("%v should not exist in store", node)
		}
	}
	stillPresent = []ocispec.Descriptor{descs[0], descs[2], descs[3], descs[5], descs[6], descs[7], descs[9], descs[10], descs[11]}
	for _, node := range stillPresent {
		if exists, _ := s.Exists(egCtx, node); !exists {
			t.Errorf("%v should exist in store", node)
		}
	}

	// delete blob 6 and verify the result
	if err := s.Delete(egCtx, descs[6]); err != nil {
		t.Fatal(err)
	}

	// blob 1, 3, 4, 6, 8, 9, 10, 11 are now deleted, and other blobs are still present
	notPresent = []ocispec.Descriptor{descs[1], descs[3], descs[4], descs[6], descs[8], descs[9], descs[10], descs[11]}
	for _, node := range notPresent {
		if exists, _ := s.Exists(egCtx, node); exists {
			t.Errorf("%v should not exist in store", node)
		}
	}
	stillPresent = []ocispec.Descriptor{descs[0], descs[2], descs[5], descs[7]}
	for _, node := range stillPresent {
		if exists, _ := s.Exists(egCtx, node); !exists {
			t.Errorf("%v should exist in store", node)
		}
	}

	// verify predecessors information
	wants := [][]ocispec.Descriptor{
		{descs[5]}, // Blob 0
		nil,        // Blob 1
		{descs[5]}, // Blob 2
		nil,        // Blob 3
		{descs[7]}, // Blob 4's predecessor is descs[7], even though blob 4 no longer exist
		{descs[7]}, // Blob 5
		nil,        // Blob 6
		nil,        // Blob 7
		nil,        // Blob 8
		nil,        // Blob 9
		nil,        // Blob 10
		nil,        // Blob 11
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

func TestStore_Delete_MissingDanglingBlob(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	config := []byte("config")
	configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, config)
	layer1 := []byte("layer one")
	layer1Desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layer1)
	layer2 := []byte("layer two")
	layer2Desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layer2)
	manifest := ocispec.Manifest{
		Config: configDesc,
		Layers: []ocispec.Descriptor{layer1Desc, layer2Desc},
	}
	manifest.SchemaVersion = 2
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)

	for _, blob := range []struct {
		desc ocispec.Descriptor
		data []byte
	}{
		{configDesc, config},
		{layer1Desc, layer1},
		{layer2Desc, layer2},
		{manifestDesc, manifestJSON},
	} {
		if err := s.Push(ctx, blob.desc, bytes.NewReader(blob.data)); err != nil {
			t.Fatalf("Store.Push() error = %v", err)
		}
	}
	if err := s.Tag(ctx, manifestDesc, "v1"); err != nil {
		t.Fatalf("Store.Tag() error = %v", err)
	}

	// Remove a dangling layer from disk before deleting the manifest.
	missingPath := filepath.Join(tempDir, ocispec.ImageBlobsDir, layer1Desc.Digest.Algorithm().String(), layer1Desc.Digest.Encoded())
	if err := os.Remove(missingPath); err != nil {
		t.Fatalf("os.Remove() error = %v", err)
	}
	// Reopen the store, as a caller would after the blob went missing.
	s, err = New(tempDir)
	if err != nil {
		t.Fatal("New() after removing blob error =", err)
	}

	if err := s.Delete(ctx, manifestDesc); err != nil {
		t.Fatalf("Store.Delete() error = %v, want nil for an already-missing dangling blob", err)
	}
	for _, desc := range []ocispec.Descriptor{configDesc, layer1Desc, layer2Desc, manifestDesc} {
		exists, err := s.Exists(ctx, desc)
		if err != nil {
			t.Fatalf("Store.Exists() error = %v", err)
		}
		if exists {
			t.Errorf("Store.Exists(%s) = true after Delete, want false", desc.Digest)
		}
	}
	var tags []string
	if err := s.Tags(ctx, "", func(got []string) error {
		tags = got
		return nil
	}); err != nil {
		t.Fatalf("Store.Tags() error = %v", err)
	}
	if len(tags) != 0 {
		t.Errorf("Store.Tags() = %v after Delete, want none", tags)
	}

	// A missing requested target is still ErrNotFound.
	if err := s.Delete(ctx, manifestDesc); !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Delete() of a missing target error = %v, want %v", err, errdef.ErrNotFound)
	}
}

// A manifest whose tag has moved to another manifest is no longer tagged, so
// deleting its parent with AutoGC must delete it as a dangling node.
func TestStore_DeleteWithAutoGCAfterRetag(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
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
	generateManifest(descs[0], descs[1])                       // Blob 3
	generateManifest(descs[0], descs[2])                       // Blob 4
	generateIndex(descs[3])                                    // Blob 5

	for i := range blobs {
		if err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content: %d: %v", i, err)
		}
	}

	// tag blob 3, then move the tag to blob 4
	ref := "latest"
	if err := s.Tag(ctx, descs[3], ref); err != nil {
		t.Fatal(err)
	}
	if err := s.Tag(ctx, descs[4], ref); err != nil {
		t.Fatal(err)
	}

	// delete blob 5 and verify the result
	if err := s.Delete(ctx, descs[5]); err != nil {
		t.Fatal(err)
	}

	// blob 3 is no longer tagged, so blob 1, 3 and 5 are now deleted
	notPresent := []ocispec.Descriptor{descs[1], descs[3], descs[5]}
	for _, node := range notPresent {
		if exists, _ := s.Exists(ctx, node); exists {
			t.Errorf("%v should not exist in store", node)
		}
	}
	stillPresent := []ocispec.Descriptor{descs[0], descs[2], descs[4]}
	for _, node := range stillPresent {
		if exists, _ := s.Exists(ctx, node); !exists {
			t.Errorf("%v should exist in store", node)
		}
	}
	got, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if !content.Equal(got, descs[4]) {
		t.Errorf("Store.Resolve(%q) = %v, want %v", ref, got, descs[4])
	}
}

// A referrer of the deleted manifest that is also left dangling by another
// deleted referrer is queued twice. Delete with AutoGC must delete it once and
// not fail with ErrNotFound on the second attempt.
func TestStore_DeleteWithAutoGCReferrerQueuedTwice(t *testing.T) {
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	appendJSON := func(mediaType string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(mediaType, b)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	appendJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Config: descs[0],
		Layers: []ocispec.Descriptor{descs[1]},
	}) // Blob 3: the subject
	appendJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Config:  descs[0],
		Subject: &descs[3],
		Layers:  []ocispec.Descriptor{descs[2]},
	}) // Blob 4: a referrer of blob 3
	appendJSON(ocispec.MediaTypeImageIndex, ocispec.Index{
		Subject:   &descs[3],
		Manifests: []ocispec.Descriptor{descs[4]},
	}) // Blob 5: a referrer of blob 3 that holds blob 4

	// The referrers of blob 3 are listed in map order, so repeat to cover the
	// order in which blob 5 is deleted before blob 4.
	for range 20 {
		ctx := t.Context()
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("New() error =", err)
		}
		for i := range blobs {
			if err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
				t.Fatalf("failed to push test content: %d: %v", i, err)
			}
		}

		if err := s.Delete(ctx, descs[3]); err != nil {
			t.Fatalf("Store.Delete() error = %v", err)
		}
		for i, node := range descs {
			if exists, _ := s.Exists(ctx, node); exists {
				t.Errorf("blob %d should not exist in store", i)
			}
		}
	}
}

// Deleting a manifest with AutoGC deletes its referrers, but not one that is
// tagged or that content left in the store still references.
func TestStore_DeleteWithAutoGCReferrerInUse(t *testing.T) {
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	appendJSON := func(mediaType string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(mediaType, b)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("image"))   // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("sbom"))    // Blob 2
	appendBlob(ocispec.MediaTypeImageLayer, []byte("sig"))     // Blob 3
	appendJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Config: descs[0],
		Layers: []ocispec.Descriptor{descs[1]},
	}) // Blob 4: the image, which is deleted
	appendJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Config:  descs[0],
		Subject: &descs[4],
		Layers:  []ocispec.Descriptor{descs[2]},
	}) // Blob 5: a referrer of blob 4
	appendJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Config:  descs[0],
		Subject: &descs[5],
		Layers:  []ocispec.Descriptor{descs[3]},
	}) // Blob 6: a referrer of blob 5
	appendJSON(ocispec.MediaTypeImageIndex, ocispec.Index{
		Manifests: []ocispec.Descriptor{descs[5]},
	}) // Blob 7: an index that lists blob 5
	appendJSON(ocispec.MediaTypeImageIndex, ocispec.Index{
		Subject:   &descs[4],
		Manifests: []ocispec.Descriptor{descs[5]},
	}) // Blob 8: a referrer of blob 4 that lists blob 5

	tests := []struct {
		name   string
		push   []int
		tagged int // index of the tagged blob, or -1
		want   []int
	}{
		{"no referrer is in use", []int{0, 1, 2, 3, 4, 5, 6}, -1, nil},
		{"referrer is tagged", []int{0, 1, 2, 3, 4, 5, 6}, 5, []int{0, 2, 3, 5, 6}},
		{"referrer of the referrer is tagged", []int{0, 1, 2, 3, 4, 5, 6}, 6, []int{0, 2, 3, 5, 6}},
		{"tagged index lists the referrer", []int{0, 1, 2, 3, 4, 5, 6, 7}, 7, []int{0, 2, 3, 5, 6, 7}},
		{"deleted index lists the referrer", []int{0, 1, 2, 3, 4, 5, 6, 8}, -1, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// referrers are listed in map order, so repeat to cover each order
			for range 20 {
				ctx := t.Context()
				tempDir := t.TempDir()
				s, err := New(tempDir)
				if err != nil {
					t.Fatal("New() error =", err)
				}
				for _, i := range tt.push {
					if err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
						t.Fatalf("failed to push test content: %d: %v", i, err)
					}
				}
				if tt.tagged >= 0 {
					if err := s.Tag(ctx, descs[tt.tagged], "keep"); err != nil {
						t.Fatal("Store.Tag() error =", err)
					}
				}

				if err := s.Delete(ctx, descs[4]); err != nil {
					t.Fatal("Store.Delete() error =", err)
				}
				for _, i := range tt.push {
					exists, err := s.Exists(ctx, descs[i])
					if err != nil {
						t.Fatal("Store.Exists() error =", err)
					}
					if want := slices.Contains(tt.want, i); exists != want {
						t.Errorf("blob %d exists = %v, want %v", i, exists, want)
					}
				}

				// the tag is still there after reopening the store
				if s, err = New(tempDir); err != nil {
					t.Fatal("New() error =", err)
				}
				if tt.tagged >= 0 {
					got, err := s.Resolve(ctx, "keep")
					if err != nil {
						t.Fatal("Store.Resolve() error =", err)
					}
					if got.Digest != descs[tt.tagged].Digest {
						t.Errorf("Store.Resolve() = %v, want %v", got.Digest, descs[tt.tagged].Digest)
					}
				}
			}
		})
	}
}

func TestStore_DeleteWithMismatchedMediaType(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal("New() error =", err)
	}

	ctx := context.Background()
	descs, blobs := newImage(t, "test", 1)
	manifest := descs[len(descs)-1]
	for i, blob := range blobs {
		if err := s.Push(ctx, descs[i], bytes.NewReader(blob)); err != nil {
			t.Fatalf("failed to push test content: %d: %v", i, err)
		}
	}
	if err := s.Tag(ctx, manifest, "latest"); err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	// Delete removes the blob by digest, so it must drop every reference to
	// that digest, even when called with another media type.
	target := manifest
	target.MediaType = docker.MediaTypeManifest
	if err := s.Delete(ctx, target); err != nil {
		t.Fatal("Store.Delete() error =", err)
	}

	for _, ref := range []string{"latest", manifest.Digest.String()} {
		if _, err := s.Resolve(ctx, ref); !errors.Is(err, errdef.ErrNotFound) {
			t.Errorf("Store.Resolve(%q) error = %v, want %v", ref, err, errdef.ErrNotFound)
		}
	}
}

func TestStore_DeleteAfterTaggingWithOtherMediaType(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal("New() error =", err)
	}

	ctx := context.Background()
	descs, blobs := newImage(t, "test", 1)
	manifest := descs[len(descs)-1]
	for i, blob := range blobs {
		if err := s.Push(ctx, descs[i], bytes.NewReader(blob)); err != nil {
			t.Fatalf("failed to push test content: %d: %v", i, err)
		}
	}
	if err := s.Tag(ctx, manifest, "oci"); err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	// Tag only checks that the digest exists, so it accepts the same content
	// under another media type.
	other := manifest
	other.MediaType = docker.MediaTypeManifest
	if err := s.Tag(ctx, other, "docker"); err != nil {
		t.Fatal("Store.Tag() error =", err)
	}

	if err := s.Delete(ctx, manifest); err != nil {
		t.Fatal("Store.Delete() error =", err)
	}

	for _, ref := range []string{"oci", "docker", manifest.Digest.String()} {
		if _, err := s.Resolve(ctx, ref); !errors.Is(err, errdef.ErrNotFound) {
			t.Errorf("Store.Resolve(%q) error = %v, want %v", ref, err, errdef.ErrNotFound)
		}
	}
}

func TestStore_Untag(t *testing.T) {
	content := []byte("test delete")
	desc := ocispec.Descriptor{
		MediaType: "test-delete",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	ref := "latest"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("NewDeletableStore() error =", err)
	}
	ctx := context.Background()

	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Errorf("Store.Push() error = %v, wantErr %v", err, false)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Errorf("error tagging descriptor error = %v, wantErr %v", err, false)
	}

	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	resolvedDescr, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Errorf("error resolving descriptor error = %v, wantErr %v", err, false)
	}

	if !reflect.DeepEqual(resolvedDescr, desc) {
		t.Errorf("Store.Resolve() = %v, want %v", resolvedDescr, desc)
	}

	err = s.Untag(ctx, ref)
	if err != nil {
		t.Errorf("Store.Untag() = %v, wantErr %v", err, nil)
	}

	_, err = s.Resolve(ctx, ref)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("error resolving descriptor error = %v, wantErr %v", err, errdef.ErrNotFound)
	}

	exists, err = s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}
}

func TestStore_UntagErrorPath(t *testing.T) {
	content := []byte("test delete")
	desc := ocispec.Descriptor{
		MediaType: "test-delete",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}
	ref := "latest"

	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("NewDeletableStore() error =", err)
	}
	ctx := context.Background()

	err = s.Untag(ctx, "")
	if !errors.Is(err, errdef.ErrMissingReference) {
		t.Errorf("Store.Untag() error = %v, wantErr %v", err, errdef.ErrMissingReference)
	}

	err = s.Untag(ctx, "foobar")
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Store.Untag() error = %v, wantErr %v", err, errdef.ErrNotFound)
	}

	err = s.Push(ctx, desc, bytes.NewReader(content))
	if err != nil {
		t.Errorf("Store.Push() error = %v, wantErr %v", err, false)
	}

	err = s.Tag(ctx, desc, ref)
	if err != nil {
		t.Errorf("error tagging descriptor error = %v, wantErr %v", err, false)
	}

	exists, err := s.Exists(ctx, desc)
	if err != nil {
		t.Fatal("Store.Exists() error =", err)
	}
	if !exists {
		t.Errorf("Store.Exists() = %v, want %v", exists, true)
	}

	resolvedDescr, err := s.Resolve(ctx, ref)
	if err != nil {
		t.Errorf("error resolving descriptor error = %v, wantErr %v", err, false)
	}

	err = s.Untag(ctx, resolvedDescr.Digest.String())
	if !errors.Is(err, errdef.ErrInvalidReference) {
		t.Errorf("Store.Untag() error = %v, wantErr %v", err, errdef.ErrInvalidReference)
	}
}

func TestStore_GC(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	generateManifest := func(config ocispec.Descriptor, subject *ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config:  config,
			Subject: subject,
			Layers:  layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	generateImageIndex := func(manifests ...ocispec.Descriptor) {
		index := ocispec.Index{
			Manifests: manifests,
		}
		indexJSON, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageIndex, indexJSON)
	}
	generateArtifactManifest := func(blobs ...ocispec.Descriptor) {
		var manifest spec.Artifact
		manifest.Blobs = append(manifest.Blobs, blobs...)
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(spec.MediaTypeArtifactManifest, manifestJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config"))          // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("blob"))             // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("dangling layer"))   // Blob 2, dangling layer
	generateManifest(descs[0], nil, descs[1])                           // Blob 3, valid manifest
	generateManifest(descs[0], &descs[3], descs[1])                     // Blob 4, referrer of a valid manifest
	appendBlob(ocispec.MediaTypeImageLayer, []byte("dangling layer 2")) // Blob 5, dangling layer
	generateArtifactManifest(descs[4])                                  // blob 6, dangling artifact
	generateManifest(descs[0], &descs[5], descs[1])                     // Blob 7, referrer of a dangling manifest
	appendBlob(ocispec.MediaTypeImageLayer, []byte("dangling layer 3")) // Blob 8, dangling layer
	generateArtifactManifest(descs[6])                                  // blob 9, dangling artifact
	generateImageIndex(descs[7], descs[5])                              // blob 10, dangling image index
	appendBlob(ocispec.MediaTypeImageLayer, []byte("garbage layer 1"))  // Blob 11, garbage layer 1
	generateManifest(descs[0], nil, descs[4])                           // Blob 12, garbage manifest 1
	appendBlob(ocispec.MediaTypeImageConfig, []byte("garbage config"))  // Blob 13, garbage config
	appendBlob(ocispec.MediaTypeImageLayer, []byte("garbage layer 2"))  // Blob 14, garbage layer 2
	generateManifest(descs[6], nil, descs[7])                           // Blob 15, garbage manifest 2
	generateManifest(descs[0], &descs[13], descs[1])                    // Blob 16, referrer of a garbage manifest
	appendBlob(ocispec.MediaTypeImageLayer, []byte("another layer"))    // Blob 17, untagged manifest
	generateManifest(descs[0], nil, descs[17])                          // Blob 18, valid untagged manifest

	// push blobs 0 - blobs 10 into s
	for i := 0; i <= 10; i++ {
		err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Errorf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// push blobs 17 - blobs 18 into s
	for i := 17; i <= 18; i++ {
		err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Errorf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// remove blobs 5 - blobs 10 from index.json
	for i := 5; i <= 10; i++ {
		s.tagResolver.Untag(string(descs[i].Digest))
	}
	s.SaveIndex()

	// push blobs 11 - blobs 16 into s.storage, making them garbage as their metadata
	// doesn't exist in s
	for i := 11; i < 17; i++ {
		err := s.storage.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Errorf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// confirm that all the blobs are in the storage
	for i := 0; i < len(blobs); i++ {
		exists, err := s.Exists(ctx, descs[i])
		if err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Fatalf("descs[%d] should exist", i)
		}
	}

	// tag manifest blob 3
	s.Tag(ctx, descs[3], "latest")
	backdateBlobs(t, tempDir)

	// perform double GC
	if err = s.GC(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.GC(ctx); err != nil {
		t.Fatal(err)
	}

	// verify existence
	wantExistence := []bool{true, true, false, true, true, false, false, false,
		false, false, false, false, false, false, false, false, false, false, false}
	for i, wantValue := range wantExistence {
		exists, err := s.Exists(ctx, descs[i])
		if err != nil {
			t.Fatal(err)
		}
		if exists != wantValue {
			t.Fatalf("want existence %d to be %v, got %v", i, wantValue, exists)
		}
	}
}

func TestStore_GCPersistsIndex(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}

	garbage := []byte(`{"layers":[]}`)
	garbageDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, garbage)
	if err := s.Push(ctx, garbageDesc, bytes.NewReader(garbage)); err != nil {
		t.Fatal(err)
	}
	kept := []byte(`{"layers":[],"annotations":{"keep":"yes"}}`)
	keptDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, kept)
	if err := s.Push(ctx, keptDesc, bytes.NewReader(kept)); err != nil {
		t.Fatal(err)
	}
	if err := s.Tag(ctx, keptDesc, "kept"); err != nil {
		t.Fatal(err)
	}
	backdateBlobs(t, root)
	if err := s.GC(ctx); err != nil {
		t.Fatal(err)
	}

	reopened, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Resolve(ctx, garbageDesc.Digest.String()); !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Resolve(garbage digest) error = %v, want %v", err, errdef.ErrNotFound)
	}
	if got, err := reopened.Resolve(ctx, "kept"); err != nil || got.Digest != keptDesc.Digest {
		t.Errorf("Resolve(kept) = %v, %v, want digest %s", got, err, keptDesc.Digest)
	}
	rc, err := reopened.Fetch(ctx, keptDesc)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, kept) {
		t.Errorf("Fetch(kept) = %q, want %q", got, kept)
	}
}

func TestStore_GCKeepsReachableManifestDescriptors(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}

	descs, blobs := newImage(t, "child", 2)
	for i, blob := range blobs {
		if err := s.Push(ctx, descs[i], bytes.NewReader(blob)); err != nil {
			t.Fatal(err)
		}
	}
	child := descs[len(descs)-1]
	index, err := json.Marshal(ocispec.Index{Manifests: []ocispec.Descriptor{child}})
	if err != nil {
		t.Fatal(err)
	}
	rootDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, index)
	if err := s.Push(ctx, rootDesc, bytes.NewReader(index)); err != nil {
		t.Fatal(err)
	}
	if err := s.Tag(ctx, rootDesc, "root"); err != nil {
		t.Fatal(err)
	}
	if err := s.GC(ctx); err != nil {
		t.Fatal(err)
	}

	reopened, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Resolve(ctx, child.Digest.String())
	if err != nil {
		t.Fatal(err)
	}
	if got.MediaType != child.MediaType || got.Size != child.Size {
		t.Errorf("Resolve(child digest) = %v, want media type %q and size %d", got, child.MediaType, child.Size)
	}
	for _, desc := range descs {
		if exists, err := reopened.Exists(ctx, desc); err != nil || !exists {
			t.Errorf("Exists(reachable %s) = %v, %v, want true", desc.Digest, exists, err)
		}
	}
}

func TestStore_GCManualSaveIndex(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	s.AutoSaveIndex = false

	blob := []byte(`{"layers":[]}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, blob)
	if err := s.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveIndex(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	backdateBlobs(t, root)
	if err := s.GC(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(s.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Error("GC saved index despite AutoSaveIndex=false")
	}
	if err := s.SaveIndex(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Resolve(ctx, desc.Digest.String()); !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Resolve(collected digest) after manual SaveIndex error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestStore_GCIndexSaveFailureLeavesBlobs(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	blob := []byte(`{"layers":[]}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, blob)
	if err := s.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
		t.Fatal(err)
	}
	s.indexPath = filepath.Join(t.TempDir(), "missing", "index.json")
	if err := s.GC(ctx); err == nil {
		t.Fatal("GC() succeeded despite index save failure")
	}
	if exists, err := s.Exists(ctx, desc); err != nil || !exists {
		t.Errorf("Exists(manifest) after failed GC = %v, %v, want true", exists, err)
	}
	// the rebuilt resolver and graph must not replace the current ones
	if _, err := s.tagResolver.Resolve(ctx, desc.Digest.String()); err != nil {
		t.Errorf("tagResolver.Resolve(manifest) after failed GC = %v, want nil", err)
	}
	if !s.graph.Exists(desc) {
		t.Error("graph.Exists(manifest) after failed GC = false, want true")
	}
	// the in-memory index must not keep the manifest list the failed save built
	if len(s.index.Manifests) != 1 {
		t.Errorf("len(s.index.Manifests) after failed GC = %d, want 1", len(s.index.Manifests))
	}
}

// TestStore_GCWithUnreachableReferrer covers an untagged referrer that stays in
// the index while its subject is no longer reachable from any tag, which is
// what a store looks like after a tag is removed from a manifest that has
// referrers. Walking the subject chain must terminate, and a referrer that
// reaches a tagged manifest after more than one hop must be kept.
func TestStore_GCWithUnreachableReferrer(t *testing.T) {
	ctx := context.Background()

	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	generateManifest := func(config ocispec.Descriptor, subject *ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config:  config,
			Subject: subject,
			Layers:  layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("blob"))    // Blob 1
	generateManifest(descs[0], nil, descs[1])                  // Blob 2, subject, left untagged
	generateManifest(descs[0], &descs[2], descs[1])            // Blob 3, referrer of blob 2
	generateManifest(descs[0], &descs[3], descs[1])            // Blob 4, referrer of blob 3

	t.Run("subject unreachable from any tag", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("New() error =", err)
		}
		for i := 0; i <= 3; i++ {
			if err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
				t.Fatalf("failed to push test content: %d: %v", i, err)
			}
		}

		done := make(chan error, 1)
		go func() { done <- s.GC(ctx) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal("GC() error =", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("GC() did not return: the subject walk does not terminate")
		}
	})

	t.Run("referrer two hops from a tagged manifest is kept", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("New() error =", err)
		}
		for i := 0; i <= 4; i++ {
			if err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
				t.Fatalf("failed to push test content: %d: %v", i, err)
			}
		}
		if err := s.Tag(ctx, descs[2], "latest"); err != nil {
			t.Fatal("Tag() error =", err)
		}

		done := make(chan error, 1)
		go func() { done <- s.GC(ctx) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal("GC() error =", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("GC() did not return: the subject walk does not terminate")
		}

		// Blob 4 reaches the tagged blob 2 through blob 3, so both referrers
		// are reachable and must survive.
		for i := 0; i <= 4; i++ {
			exists, err := s.Exists(ctx, descs[i])
			if err != nil {
				t.Fatal(err)
			}
			if !exists {
				t.Errorf("descs[%d] should exist after GC", i)
			}
		}
	})
}

// A kept referrer can bring in the subject of another referrer, for example
// when it is an index that lists the subject. Which of the two is checked first
// follows the iteration order of a map, and must not change what GC keeps.
func TestStore_GCReferrerOfContentHeldByReferrer(t *testing.T) {
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) ocispec.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, blob)
		blobs = append(blobs, blob)
		descs = append(descs, desc)
		return desc
	}
	appendJSON := func(mediaType string, v any) ocispec.Descriptor {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return appendBlob(mediaType, b)
	}
	config := appendBlob(ocispec.MediaTypeImageConfig, []byte("{}"))
	appendManifest := func(layer string, subject *ocispec.Descriptor) ocispec.Descriptor {
		return appendJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
			Config:  config,
			Subject: subject,
			Layers:  []ocispec.Descriptor{appendBlob(ocispec.MediaTypeImageLayer, []byte(layer))},
		})
	}
	appendIndex := func(subject, manifest ocispec.Descriptor) {
		appendJSON(ocispec.MediaTypeImageIndex, ocispec.Index{
			Subject:   &subject,
			Manifests: []ocispec.Descriptor{manifest},
		})
	}

	image := appendManifest("image", nil)
	sbom := appendManifest("sbom", nil)
	appendIndex(image, sbom) // a referrer of image that holds sbom
	report := appendManifest("report", nil)
	appendIndex(sbom, report)             // a referrer of sbom that holds report
	appendManifest("signature", &report)  // a referrer of report
	kept := len(descs)                    // everything above is reachable from image
	other := appendManifest("other", nil) // untagged, and not a referrer
	appendManifest("other-sig", &other)   // a referrer of other

	// The references are checked in map order, so repeat to cover the orders in
	// which a referrer is checked before the one that holds its subject.
	for range 20 {
		ctx := t.Context()
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}
		for i := range blobs {
			if err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
				t.Fatalf("failed to push test content: %d: %v", i, err)
			}
		}
		if err := s.Tag(ctx, image, "latest"); err != nil {
			t.Fatal("Tag() error =", err)
		}
		backdateBlobs(t, root)

		verified, err := Verify(ctx, os.DirFS(root), VerifyOptions{})
		if err != nil {
			t.Fatal("Verify() error =", err)
		}
		if got, want := len(verified.Unreferenced), len(descs)-kept; got != want {
			t.Errorf("Verify() reported %d unreferenced blobs, want %d", got, want)
		}

		if err := s.GC(ctx); err != nil {
			t.Fatal("GC() error =", err)
		}
		for i, desc := range descs {
			exists, err := s.Exists(ctx, desc)
			if err != nil {
				t.Fatal(err)
			}
			if want := i < kept; exists != want {
				t.Errorf("after GC, blob %d exists = %v, want %v", i, exists, want)
			}
		}
		if t.Failed() {
			return
		}
	}
}

func TestStore_GCAndDeleteOnIndex(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	generateManifest := func(config ocispec.Descriptor, subject *ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config:  config,
			Subject: subject,
			Layers:  layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	}
	generateImageIndex := func(manifests ...ocispec.Descriptor) {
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
	appendBlob(ocispec.MediaTypeImageLayer, []byte("blob1"))   // Blob 1
	generateManifest(descs[0], nil, descs[1])                  // Blob 2, manifest
	appendBlob(ocispec.MediaTypeImageLayer, []byte("blob2"))   // Blob 3
	generateManifest(descs[0], nil, descs[3])                  // Blob 4, manifest
	appendBlob(ocispec.MediaTypeImageLayer, []byte("blob3"))   // Blob 5
	generateManifest(descs[0], nil, descs[5])                  // Blob 6, manifest
	appendBlob(ocispec.MediaTypeImageLayer, []byte("blob4"))   // Blob 7
	generateManifest(descs[0], nil, descs[7])                  // Blob 8, manifest
	generateImageIndex(descs[2], descs[4], descs[6], descs[8]) // blob 9, image index

	// push all blobs into the store
	for i := 0; i < len(blobs); i++ {
		err := s.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Errorf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// confirm that all the blobs are in the storage
	for i := 0; i < len(blobs); i++ {
		exists, err := s.Exists(ctx, descs[i])
		if err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Fatalf("descs[%d] should exist", i)
		}
	}

	// tag manifest blob 8
	s.Tag(ctx, descs[8], "latest")

	// delete the image index
	if err := s.Delete(ctx, descs[9]); err != nil {
		t.Fatal(err)
	}

	// verify existence
	wantExistence := []bool{true, false, false, false, false, false, false, true, true, false}
	for i, wantValue := range wantExistence {
		exists, err := s.Exists(ctx, descs[i])
		if err != nil {
			t.Fatal(err)
		}
		if exists != wantValue {
			t.Fatalf("want existence %d to be %v, got %v", i, wantValue, exists)
		}
	}
}

func TestStore_GCErrorPath(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		})
	}
	appendBlob(ocispec.MediaTypeImageLayer, []byte("valid blob")) // Blob 0

	// push the valid blob
	err = s.Push(ctx, descs[0], bytes.NewReader(blobs[0]))
	if err != nil {
		t.Error("failed to push test content to src")
	}

	// write random contents
	algPath := path.Join(tempDir, "blobs")
	dgstPath := path.Join(algPath, "sha256")
	if err := os.WriteFile(path.Join(algPath, "other"), []byte("random"), 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}
	if err := os.WriteFile(path.Join(dgstPath, "other2"), []byte("random2"), 0444); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	// perform GC
	if err = s.GC(ctx); err != nil {
		t.Fatal(err)
	}

	appendBlob(ocispec.MediaTypeImageLayer, []byte("valid blob 2")) // Blob 1

	// push the valid blob
	err = s.Push(ctx, descs[1], bytes.NewReader(blobs[1]))
	if err != nil {
		t.Error("failed to push test content to src")
	}

	// unknown algorithm
	if err := os.Mkdir(path.Join(algPath, "sha666"), 0777); err != nil {
		t.Fatal(err)
	}
	if err = s.GC(ctx); err != nil {
		t.Fatal("this error should be silently ignored")
	}
}

func TestStore_GCSkipsNonEmptyDigestNamedDirectory(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	kept := []byte(`{"layers":[]}`)
	keptDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, kept)
	if err := s.Push(ctx, keptDesc, bytes.NewReader(kept)); err != nil {
		t.Fatal(err)
	}
	if err := s.Tag(ctx, keptDesc, "kept"); err != nil {
		t.Fatal(err)
	}

	garbage := []byte("garbage blob")
	garbageDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, garbage)
	if err := s.storage.Push(ctx, garbageDesc, bytes.NewReader(garbage)); err != nil {
		t.Fatal(err)
	}

	dirDigest := digest.FromBytes([]byte("directory named like a digest"))
	dirPath := path.Join(tempDir, ocispec.ImageBlobsDir, dirDigest.Algorithm().String(), dirDigest.Encoded())
	if err := os.Mkdir(dirPath, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path.Join(dirPath, "whatever"), []byte("extra content"), 0444); err != nil {
		t.Fatal(err)
	}

	backdateBlobs(t, tempDir)
	if err := s.GC(ctx); err != nil {
		t.Fatal("GC() error =", err)
	}

	if _, err := os.Stat(dirPath); err != nil {
		t.Fatalf("digest-named directory should remain: %v", err)
	}

	exists, err := s.Exists(ctx, garbageDesc)
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("unreachable blob should have been collected")
	}

	exists, err = s.Exists(ctx, keptDesc)
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("reachable blob should remain")
	}
}

func TestStore_GCSkipsEmptyDigestNamedDirectory(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	dirDigest := digest.FromBytes([]byte("empty directory named like a digest"))
	dirPath := path.Join(tempDir, ocispec.ImageBlobsDir, dirDigest.Algorithm().String(), dirDigest.Encoded())
	if err := os.MkdirAll(dirPath, 0777); err != nil {
		t.Fatal(err)
	}

	if err := s.GC(ctx); err != nil {
		t.Fatal("GC() error =", err)
	}

	if _, err := os.Stat(dirPath); err != nil {
		t.Fatalf("empty digest-named directory should remain: %v", err)
	}
}

func TestStore_GCRemoveError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	garbage := []byte("garbage blob")
	garbageDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, garbage)
	if err := s.storage.Push(ctx, garbageDesc, bytes.NewReader(garbage)); err != nil {
		t.Fatal(err)
	}
	backdateBlobs(t, tempDir)

	algPath := path.Join(tempDir, ocispec.ImageBlobsDir, garbageDesc.Digest.Algorithm().String())
	if err := os.Chmod(algPath, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(algPath, 0777) })

	blobPath := path.Join(algPath, garbageDesc.Digest.Encoded())
	err = s.GC(ctx)
	if err == nil {
		t.Fatal("GC() error = nil, want error")
	}
	if !strings.Contains(err.Error(), blobPath) {
		t.Fatalf("GC() error = %v, want it to mention %s", err, blobPath)
	}
}

// backdateBlobs sets the modification time of every file under blobs/ in root
// past leftoverExpiry so that GC treats them as eligible for removal.
func backdateBlobs(tb testing.TB, root string) {
	tb.Helper()
	old := time.Now().Add(-2 * leftoverExpiry)
	blobsRoot := filepath.Join(root, ocispec.ImageBlobsDir)
	err := filepath.WalkDir(blobsRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, old, old)
	})
	if err != nil {
		tb.Fatal("backdateBlobs:", err)
	}
}

func TestStore_GC_GracePeriod(t *testing.T) {
	ctx := context.Background()

	t.Run("layer pushed before GC survives until manifest is pushed and tagged", func(t *testing.T) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}

		configBlob := []byte(`{"architecture":"amd64","os":"linux"}`)
		configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configBlob)
		layerBlob := []byte("layer content in flight")
		layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layerBlob)

		if err := s.Push(ctx, configDesc, bytes.NewReader(configBlob)); err != nil {
			t.Fatal("Push(config) error =", err)
		}
		if err := s.Push(ctx, layerDesc, bytes.NewReader(layerBlob)); err != nil {
			t.Fatal("Push(layer) error =", err)
		}

		// GC runs mid-copy before the manifest referencing the layer is pushed.
		if err := s.GC(ctx); err != nil {
			t.Fatal("GC() error =", err)
		}

		for _, desc := range []ocispec.Descriptor{configDesc, layerDesc} {
			exists, err := s.Exists(ctx, desc)
			if err != nil {
				t.Fatal("Exists() error =", err)
			}
			if !exists {
				t.Fatalf("recent blob %s was deleted by GC during a copy in progress", desc.Digest)
			}
		}

		manifestJSON, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    configDesc,
			Layers:    []ocispec.Descriptor{layerDesc},
		})
		if err != nil {
			t.Fatal(err)
		}
		manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
		if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
			t.Fatal("Push(manifest) error =", err)
		}
		if err := s.Tag(ctx, manifestDesc, "v1"); err != nil {
			t.Fatal("Tag() error =", err)
		}

		// Once tagged, even after the grace period expires, a subsequent GC keeps everything.
		backdateBlobs(t, root)
		if err := s.GC(ctx); err != nil {
			t.Fatal("second GC() error =", err)
		}

		rc, err := s.Fetch(ctx, layerDesc)
		if err != nil {
			t.Fatal("Fetch(layer) error =", err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, layerBlob) {
			t.Errorf("Fetch(layer) = %q, want %q", got, layerBlob)
		}
	})

	t.Run("unreachable blob older than leftoverExpiry is removed while recent one is kept", func(t *testing.T) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}

		recentBlob := []byte("recent unreachable blob")
		recentDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, recentBlob)
		if err := s.Push(ctx, recentDesc, bytes.NewReader(recentBlob)); err != nil {
			t.Fatal("Push(recent) error =", err)
		}

		staleBlob := []byte("stale unreachable blob")
		staleDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, staleBlob)
		if err := s.Push(ctx, staleDesc, bytes.NewReader(staleBlob)); err != nil {
			t.Fatal("Push(stale) error =", err)
		}
		stalePath := filepath.Join(root, ocispec.ImageBlobsDir, staleDesc.Digest.Algorithm().String(), staleDesc.Digest.Encoded())
		old := time.Now().Add(-2 * leftoverExpiry)
		if err := os.Chtimes(stalePath, old, old); err != nil {
			t.Fatal("Chtimes() error =", err)
		}

		if err := s.GC(ctx); err != nil {
			t.Fatal("GC() error =", err)
		}

		if exists, err := s.Exists(ctx, recentDesc); err != nil || !exists {
			t.Errorf("Exists(recent) = %v, %v, want true", exists, err)
		}
		if exists, err := s.Exists(ctx, staleDesc); err != nil || exists {
			t.Errorf("Exists(stale) = %v, %v, want false", exists, err)
		}
	})

	t.Run("stale blob referenced by a spared manifest is kept", func(t *testing.T) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}

		configBlob := []byte(`{"architecture":"amd64","os":"linux"}`)
		configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configBlob)
		layerBlob := []byte("layer left behind by an earlier copy")
		layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layerBlob)
		if err := s.Push(ctx, configDesc, bytes.NewReader(configBlob)); err != nil {
			t.Fatal("Push(config) error =", err)
		}
		if err := s.Push(ctx, layerDesc, bytes.NewReader(layerBlob)); err != nil {
			t.Fatal("Push(layer) error =", err)
		}
		// A copy that finds these blobs already on disk skips pushing them, so
		// their modification time is not refreshed and they age out.
		backdateBlobs(t, root)

		manifestJSON, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    configDesc,
			Layers:    []ocispec.Descriptor{layerDesc},
		})
		if err != nil {
			t.Fatal(err)
		}
		manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
		if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
			t.Fatal("Push(manifest) error =", err)
		}

		// GC runs after the manifest is pushed but before it is tagged.
		if err := s.GC(ctx); err != nil {
			t.Fatal("GC() error =", err)
		}
		for _, desc := range []ocispec.Descriptor{configDesc, layerDesc, manifestDesc} {
			exists, err := s.Exists(ctx, desc)
			if err != nil {
				t.Fatal("Exists() error =", err)
			}
			if !exists {
				t.Fatalf("content %s of a spared manifest was deleted by GC", desc.Digest)
			}
		}

		if err := s.Tag(ctx, manifestDesc, "v1"); err != nil {
			t.Fatal("Tag() error =", err)
		}
		rc, err := s.Fetch(ctx, layerDesc)
		if err != nil {
			t.Fatal("Fetch(layer) error =", err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, layerBlob) {
			t.Errorf("Fetch(layer) = %q, want %q", got, layerBlob)
		}
	})

	t.Run("spared index keeps the stale manifest it references", func(t *testing.T) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}

		configBlob := []byte(`{"architecture":"arm64","os":"linux"}`)
		configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configBlob)
		layerBlob := []byte("layer of a manifest reached through an index")
		layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layerBlob)
		manifestJSON, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    configDesc,
			Layers:    []ocispec.Descriptor{layerDesc},
		})
		if err != nil {
			t.Fatal(err)
		}
		manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
		for _, item := range []struct {
			desc ocispec.Descriptor
			blob []byte
		}{{configDesc, configBlob}, {layerDesc, layerBlob}, {manifestDesc, manifestJSON}} {
			if err := s.Push(ctx, item.desc, bytes.NewReader(item.blob)); err != nil {
				t.Fatal("Push() error =", err)
			}
		}
		backdateBlobs(t, root)

		// The index also names a platform manifest that is not on disk, as an
		// index copied without all of its platforms would.
		missingJSON := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[]}`)
		missingDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, missingJSON)
		indexJSON, err := json.Marshal(ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{manifestDesc, missingDesc},
		})
		if err != nil {
			t.Fatal(err)
		}
		indexDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, indexJSON)
		if err := s.Push(ctx, indexDesc, bytes.NewReader(indexJSON)); err != nil {
			t.Fatal("Push(index) error =", err)
		}

		if err := s.GC(ctx); err != nil {
			t.Fatal("GC() error =", err)
		}
		for _, desc := range []ocispec.Descriptor{configDesc, layerDesc, manifestDesc, indexDesc} {
			exists, err := s.Exists(ctx, desc)
			if err != nil {
				t.Fatal("Exists() error =", err)
			}
			if !exists {
				t.Fatalf("content %s of a spared index was deleted by GC", desc.Digest)
			}
		}

		if err := s.Tag(ctx, indexDesc, "v1"); err != nil {
			t.Fatal("Tag() error =", err)
		}
		rc, err := s.Fetch(ctx, layerDesc)
		if err != nil {
			t.Fatal("Fetch(layer) error =", err)
		}
		if err := rc.Close(); err != nil {
			t.Fatal("Close() error =", err)
		}
	})

	t.Run("spared manifest remains in graph for Predecessors across GC, re-push, and Tag", func(t *testing.T) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}

		configBlob := []byte(`{"architecture":"amd64","os":"linux"}`)
		configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configBlob)
		layerBlob := []byte("layer for spared manifest")
		layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layerBlob)
		manifestJSON, err := json.Marshal(ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    configDesc,
			Layers:    []ocispec.Descriptor{layerDesc},
		})
		if err != nil {
			t.Fatal(err)
		}
		manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)

		if err := s.Push(ctx, configDesc, bytes.NewReader(configBlob)); err != nil {
			t.Fatal("Push(config) error =", err)
		}
		if err := s.Push(ctx, layerDesc, bytes.NewReader(layerBlob)); err != nil {
			t.Fatal("Push(layer) error =", err)
		}
		if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
			t.Fatal("Push(manifest) error =", err)
		}

		// GC runs after the manifest is pushed but before it is tagged.
		if err := s.GC(ctx); err != nil {
			t.Fatal("GC() error =", err)
		}

		preds, err := s.Predecessors(ctx, layerDesc)
		if err != nil {
			t.Fatal("Predecessors(layer) after GC error =", err)
		}
		if !equalDescriptorSet(preds, []ocispec.Descriptor{manifestDesc}) {
			t.Fatalf("Predecessors(layer) after GC = %v, want [%v]", preds, manifestDesc)
		}
		if got, err := s.Resolve(ctx, manifestDesc.Digest.String()); err != nil || got.MediaType != manifestDesc.MediaType {
			t.Fatalf("Resolve(digest) after GC = %+v, %v, want media type %s", got, err, manifestDesc.MediaType)
		}

		// Re-pushing returns ErrAlreadyExists while keeping the manifest indexed
		// and restoring its digest entry in tagResolver, and tagging the spared
		// manifest preserves Predecessors.
		if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); !errors.Is(err, errdef.ErrAlreadyExists) {
			t.Fatalf("re-Push(manifest) error = %v, want %v", err, errdef.ErrAlreadyExists)
		}
		if got, err := s.Resolve(ctx, manifestDesc.Digest.String()); err != nil || got.Digest != manifestDesc.Digest {
			t.Fatalf("Resolve(digest) after re-Push = %+v, %v, want %s", got, err, manifestDesc.Digest)
		}
		if got, err := s.UnsafePush(ctx, manifestDesc, bytes.NewReader(manifestJSON)); !errors.Is(err, errdef.ErrAlreadyExists) || !reflect.DeepEqual(got, manifestDesc) {
			t.Fatalf("UnsafePush(manifest) = %+v, %v, want %+v, %v", got, err, manifestDesc, errdef.ErrAlreadyExists)
		}
		if err := s.Tag(ctx, manifestDesc, "v1"); err != nil {
			t.Fatal("Tag() error =", err)
		}
		preds, err = s.Predecessors(ctx, layerDesc)
		if err != nil {
			t.Fatal("Predecessors(layer) after Tag error =", err)
		}
		if !equalDescriptorSet(preds, []ocispec.Descriptor{manifestDesc}) {
			t.Fatalf("Predecessors(layer) after Tag = %v, want [%v]", preds, manifestDesc)
		}

		// Also verify a manifest written directly to s.storage before GC (as by
		// another Store on the same directory) is indexed when tagged after GC.
		otherRoot := t.TempDir()
		otherStore, err := New(otherRoot)
		if err != nil {
			t.Fatal("New() error =", err)
		}
		for _, item := range []struct {
			desc ocispec.Descriptor
			blob []byte
		}{
			{configDesc, configBlob},
			{layerDesc, layerBlob},
			{manifestDesc, manifestJSON},
		} {
			if err := otherStore.storage.Push(ctx, item.desc, bytes.NewReader(item.blob)); err != nil {
				t.Fatal("storage.Push() error =", err)
			}
		}
		if err := otherStore.GC(ctx); err != nil {
			t.Fatal("GC() error =", err)
		}
		if err := otherStore.Tag(ctx, manifestDesc, "v1"); err != nil {
			t.Fatal("Tag() error =", err)
		}
		preds, err = otherStore.Predecessors(ctx, layerDesc)
		if err != nil || !equalDescriptorSet(preds, []ocispec.Descriptor{manifestDesc}) {
			t.Fatalf("Predecessors(layer) on storage-pushed manifest after Tag = %v, %v, want [%v]", preds, err, manifestDesc)
		}
	})

	t.Run("re-push of manifest written directly to storage records its digest", func(t *testing.T) {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal("New() error =", err)
		}
		manifestJSON := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[]}`)
		manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
		if err := s.storage.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
			t.Fatal("storage.Push() error =", err)
		}
		if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); !errors.Is(err, errdef.ErrAlreadyExists) {
			t.Fatalf("Push(manifest) error = %v, want %v", err, errdef.ErrAlreadyExists)
		}
		if got, err := s.Resolve(ctx, manifestDesc.Digest.String()); err != nil || got.MediaType != manifestDesc.MediaType {
			t.Fatalf("Resolve(digest) after re-Push = %+v, %v, want media type %s", got, err, manifestDesc.MediaType)
		}
	})
}

func TestStore_CorruptManifestIndexError(t *testing.T) {
	ctx := context.Background()
	manifestJSON := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[]}`)
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
	corrupt := func(t *testing.T, root string) {
		t.Helper()
		blobPath := filepath.Join(root, ocispec.ImageBlobsDir, manifestDesc.Digest.Algorithm().String(), manifestDesc.Digest.Encoded())
		if err := os.MkdirAll(filepath.Dir(blobPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(blobPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if err := os.WriteFile(blobPath, []byte("corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("Push, UnsafePush and Tag fail to index an existing corrupt manifest", func(t *testing.T) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}
		corrupt(t, root)

		if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err == nil || errors.Is(err, errdef.ErrAlreadyExists) {
			t.Errorf("Push() error = %v, want index error", err)
		}
		if _, err := s.UnsafePush(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err == nil || errors.Is(err, errdef.ErrAlreadyExists) {
			t.Errorf("UnsafePush() error = %v, want index error", err)
		}
		if err := s.Tag(ctx, manifestDesc, "v1"); err == nil {
			t.Error("Tag() error = nil, want index error")
		}
	})

	t.Run("GC fails to re-index a spared manifest corrupted on disk", func(t *testing.T) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal("New() error =", err)
		}
		if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
			t.Fatal("Push() error =", err)
		}
		// drop the digest reference so only the spare path in GC reads the
		// manifest, not gcReachable
		s.tagResolver.Untag(manifestDesc.Digest.String())
		corrupt(t, root)

		if err := s.GC(ctx); err == nil {
			t.Error("GC() error = nil, want index error")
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

func Test_isContextDone(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	if err := isContextDone(ctx); err != nil {
		t.Errorf("expect error = %v, got %v", nil, err)
	}
	cancel()
	if err := isContextDone(ctx); err != context.Canceled {
		t.Errorf("expect error = %v, got %v", context.Canceled, err)
	}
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
		if err := s.Push(ctx, desc, bytes.NewReader(data)); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Push() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)

		}

		if err := s.Tag(ctx, desc, ref); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Tag() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)
		}

		if _, err := s.Exists(ctx, desc); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Exists() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)
		}

		if _, err := s.Fetch(ctx, desc); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Fetch() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)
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
		if err := s.Push(ctx, desc, bytes.NewReader(data)); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Push() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)

		}

		if err := s.Tag(ctx, desc, ref); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Tag() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)
		}

		if _, err := s.Exists(ctx, desc); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Exists() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)
		}

		if _, err := s.Fetch(ctx, desc); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("Store.Fetch() error = %v, wantErr %v", err, errdef.ErrInvalidDigest)
		}

		if _, err := s.Predecessors(ctx, desc); err != nil {
			t.Errorf("Store.Predecessors() error = %v, wantErr %v", err, nil)
		}
	})
}

// newImage returns a manifest and its successors in push order, manifest last.
// Every blob embeds name, so images built with different names share nothing.
func newImage(tb testing.TB, name string, successors int) ([]ocispec.Descriptor, [][]byte) {
	tb.Helper()

	var descs []ocispec.Descriptor
	var blobs [][]byte
	appendBlob := func(mediaType string, blob []byte) {
		descs = append(descs, content.NewDescriptorFromBytes(mediaType, blob))
		blobs = append(blobs, blob)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte(name+"-config"))
	for i := range successors - 1 {
		appendBlob(ocispec.MediaTypeImageLayer, []byte(name+"-layer"+strconv.Itoa(i)))
	}
	manifest := ocispec.Manifest{
		Config: descs[0],
		Layers: descs[1:],
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		tb.Fatal(err)
	}
	appendBlob(ocispec.MediaTypeImageManifest, manifestJSON)
	return descs, blobs
}

func BenchmarkStore_Delete(b *testing.B) {
	for _, tags := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("tags=%d", tags), func(b *testing.B) {
			ctx := context.Background()
			s, err := New(b.TempDir())
			if err != nil {
				b.Fatal("New() error =", err)
			}
			s.AutoSaveIndex = false
			push := func(descs []ocispec.Descriptor, blobs [][]byte) {
				for i, blob := range blobs {
					if err := s.Push(ctx, descs[i], bytes.NewReader(blob)); err != nil {
						b.Fatal("Store.Push() error =", err)
					}
				}
			}

			bgDescs, bgBlobs := newImage(b, "bg", 1)
			bg := bgDescs[len(bgDescs)-1]
			push(bgDescs, bgBlobs)
			for i := range tags {
				if err := s.Tag(ctx, bg, "tag"+strconv.Itoa(i)); err != nil {
					b.Fatal("Store.Tag() error =", err)
				}
			}

			targetDescs, targetBlobs := newImage(b, "target", 10)
			target := targetDescs[len(targetDescs)-1]

			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				s.AutoSaveIndex = false
				push(targetDescs, targetBlobs)
				// Only the measured Delete saves the index, as AutoSaveIndex does by default.
				s.AutoSaveIndex = true
				b.StartTimer()
				if err := s.Delete(ctx, target); err != nil {
					b.Fatal("Store.Delete() error =", err)
				}
			}
		})
	}
}

// benchmarkStoreOpenLayout builds a store layout of the given number of images,
// each a manifest with a config and a layer, and returns its root. Every other
// image is tagged, so that both tagged and untagged index entries are loaded.
func benchmarkStoreOpenLayout(b *testing.B, manifests int) string {
	b.Helper()
	ctx := context.Background()
	dir := b.TempDir()
	s, err := New(dir)
	if err != nil {
		b.Fatal(err)
	}
	s.AutoSaveIndex = false
	for i := range manifests {
		descs, blobs := newImage(b, "m"+strconv.Itoa(i), 2)
		for j, blob := range blobs {
			if err := s.Push(ctx, descs[j], bytes.NewReader(blob)); err != nil {
				b.Fatal(err)
			}
		}
		if i%2 != 0 {
			continue
		}
		if err := s.Tag(ctx, descs[len(descs)-1], "tag"+strconv.Itoa(i)); err != nil {
			b.Fatal(err)
		}
	}
	if err := s.SaveIndex(); err != nil {
		b.Fatal(err)
	}
	return dir
}

// checkStoreOpened fails b unless s, opened from a layout built by
// benchmarkStoreOpenLayout, loaded every manifest: every tag is listed and
// every config and layer has its manifest as a predecessor.
func checkStoreOpened(b *testing.B, s interface {
	content.PredecessorFinder
	registry.TagLister
}, manifests int) {
	b.Helper()
	ctx := context.Background()
	var tags int
	if err := s.Tags(ctx, "", func(t []string) error {
		tags += len(t)
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	if want := (manifests + 1) / 2; tags != want {
		b.Fatalf("opened store lists %d tags, want %d", tags, want)
	}
	for i := range manifests {
		descs, _ := newImage(b, "m"+strconv.Itoa(i), 2)
		manifest := descs[len(descs)-1]
		for _, desc := range descs[:len(descs)-1] {
			predecessors, err := s.Predecessors(ctx, desc)
			if err != nil {
				b.Fatal(err)
			}
			if len(predecessors) != 1 || predecessors[0].Digest != manifest.Digest {
				b.Fatalf("predecessors of %s in image %d = %v, want its manifest", desc.MediaType, i, predecessors)
			}
		}
	}
}

func BenchmarkStore_Open(b *testing.B) {
	for _, manifests := range []int{1, 10, 100, 1000} {
		b.Run("manifests="+strconv.Itoa(manifests), func(b *testing.B) {
			ctx := context.Background()
			dir := benchmarkStoreOpenLayout(b, manifests)
			s, err := NewWithContext(ctx, dir)
			if err != nil {
				b.Fatal(err)
			}
			checkStoreOpened(b, s, manifests)

			b.ReportAllocs()
			for b.Loop() {
				if _, err := NewWithContext(ctx, dir); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkReadOnlyStore_Open opens the same layout from disk and from memory,
// so that the cost of loadIndex can be told apart from the cost of the file
// system.
func BenchmarkReadOnlyStore_Open(b *testing.B) {
	for _, manifests := range []int{1, 10, 100, 1000} {
		b.Run("manifests="+strconv.Itoa(manifests), func(b *testing.B) {
			dir := benchmarkStoreOpenLayout(b, manifests)
			dirFS := os.DirFS(dir)
			mapFS := fstest.MapFS{}
			if err := fs.WalkDir(dirFS, ".", func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := fs.ReadFile(dirFS, path)
				mapFS[path] = &fstest.MapFile{Data: data}
				return err
			}); err != nil {
				b.Fatal(err)
			}

			for _, fsys := range []struct {
				name string
				fsys fs.FS
			}{{"os", dirFS}, {"map", mapFS}} {
				b.Run("fs="+fsys.name, func(b *testing.B) {
					ctx := context.Background()
					s, err := NewFromFS(ctx, fsys.fsys)
					if err != nil {
						b.Fatal(err)
					}
					checkStoreOpened(b, s, manifests)

					b.ReportAllocs()
					for b.Loop() {
						if _, err := NewFromFS(ctx, fsys.fsys); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// storeWithTaggedManifest pushes a manifest and its config to a new store in
// dir and tags it, so that the index of the store has content to lose.
func storeWithTaggedManifest(t testing.TB, dir string) *Store {
	t.Helper()

	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	config := []byte("config")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	manifestJSON, err := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{},
	})
	if err != nil {
		t.Fatal("error calling Marshal(), error =", err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}

	if err := s.Push(ctx, configDesc, bytes.NewReader(config)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if err := s.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}
	if err := s.Tag(ctx, manifestDesc, "latest"); err != nil {
		t.Fatal("Store.Tag() error =", err)
	}
	return s
}

// assertNoTempFiles fails if a temporary file of a metadata write is left in
// dir, which is the store root.
func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal("error calling ReadDir(), error =", err)
	}
	for _, entry := range entries {
		if name := entry.Name(); isTempFileOf(name, ocispec.ImageIndexFile) || isTempFileOf(name, ocispec.ImageLayoutFile) {
			t.Errorf("temporary file %s was left behind", name)
		}
	}
}

// TestStore_SaveIndex_WriteFailure reproduces the failure that a full file
// system causes: the write of the index file fails part-way. The index file
// that is already on disk must be left exactly as it was, since it is the only
// record of the tags of the store and nothing rebuilds it.
func TestStore_SaveIndex_WriteFailure(t *testing.T) {
	tempDir := t.TempDir()
	s := storeWithTaggedManifest(t, tempDir)
	ctx := context.Background()

	indexPath := filepath.Join(tempDir, ocispec.ImageIndexFile)
	want, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal("error calling ReadFile(), error =", err)
	}
	if len(want) == 0 {
		t.Fatal("len(index file) = 0, want > 0")
	}
	// the successful writes above must not have left anything behind either
	assertNoTempFiles(t, tempDir)

	// fail the write in the same way that a full file system does
	wantErr := errors.New("no space left on device")
	original := fileWrite
	fileWrite = func(*os.File, []byte) (int, error) {
		return 0, wantErr
	}
	defer func() {
		fileWrite = original
	}()

	if err := s.Tag(ctx, ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("whatever"),
		Size:      1,
	}, "another"); err == nil {
		t.Fatal("Store.Tag() error = nil, wantErr = true")
	}
	if err := s.SaveIndex(); !errors.Is(err, wantErr) {
		t.Fatalf("Store.SaveIndex() error = %v, wantErr %v", err, wantErr)
	}

	got, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal("error calling ReadFile(), error =", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("index file was changed by a failed write: got %d bytes, want the original %d bytes", len(got), len(want))
	}
	assertNoTempFiles(t, tempDir)
}

func Test_writeFileAtomic_CreateTempFileError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", ocispec.ImageIndexFile)
	if err := writeFileAtomic(path, []byte("{}"), false); err == nil {
		t.Error("writeFileAtomic() error = nil, wantErr = true")
	}
}

func Test_writeFileAtomic_RenameError(t *testing.T) {
	tempDir := t.TempDir()
	// a directory cannot be replaced by a rename, which makes the rename fail
	// after the temporary file has been written
	path := filepath.Join(tempDir, ocispec.ImageIndexFile)
	if err := os.Mkdir(path, 0777); err != nil {
		t.Fatal("error calling Mkdir(), error =", err)
	}

	if err := writeFileAtomic(path, []byte("{}"), false); err == nil {
		t.Error("writeFileAtomic() error = nil, wantErr = true")
	}
	assertNoTempFiles(t, tempDir)
}

func TestStore_SyncIndex(t *testing.T) {
	wantErr := errors.New("sync error")
	original := fileSync
	calls := 0
	fileSync = func(*os.File) error {
		calls++
		return wantErr
	}
	t.Cleanup(func() {
		fileSync = original
	})

	dir := t.TempDir()
	s := storeWithTaggedManifest(t, dir)
	if s.SyncIndex {
		t.Fatal("SyncIndex = true, want false")
	}
	if err := s.SaveIndex(); err != nil {
		t.Fatal("Store.SaveIndex() error =", err)
	}
	if calls != 0 {
		t.Fatalf("default synchronization calls = %d, want 0", calls)
	}
	want, err := os.ReadFile(s.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := s.Resolve(context.Background(), "latest")
	if err != nil {
		t.Fatal(err)
	}

	s.SyncIndex = true
	if err := s.Tag(context.Background(), desc, "another"); !errors.Is(err, wantErr) {
		t.Fatalf("Store.Tag() error = %v, want %v", err, wantErr)
	}
	if err := s.SaveIndex(); !errors.Is(err, wantErr) {
		t.Fatalf("Store.SaveIndex() error = %v, wantErr %v", err, wantErr)
	}
	if calls != 2 {
		t.Fatalf("synchronization calls = %d, want 2", calls)
	}
	got, err := os.ReadFile(s.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("failed synchronization changed the previous index")
	}
	assertNoTempFiles(t, dir)

	fileSync = original
	if err := s.SaveIndex(); err != nil {
		t.Fatal("Store.SaveIndex() error =", err)
	}
	reopened, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Resolve(context.Background(), "another"); err != nil {
		t.Fatal("saved tag cannot be resolved:", err)
	}
	assertNoTempFiles(t, dir)
}

func BenchmarkStore_IndexWrites(b *testing.B) {
	for _, sync := range []bool{false, true} {
		for _, operation := range []string{"Tag", "SaveIndex"} {
			for _, tags := range []int{10, 100, 1000} {
				b.Run("SyncIndex="+strconv.FormatBool(sync)+"/"+operation+"/tags="+strconv.Itoa(tags), func(b *testing.B) {
					ctx := context.Background()
					s := storeWithTaggedManifest(b, b.TempDir())
					desc, err := s.Resolve(ctx, "latest")
					if err != nil {
						b.Fatal(err)
					}
					s.AutoSaveIndex = false
					for i := range tags - 1 {
						if err := s.Tag(ctx, desc, strconv.Itoa(i)); err != nil {
							b.Fatal(err)
						}
					}
					if err := s.SaveIndex(); err != nil {
						b.Fatal(err)
					}
					s.AutoSaveIndex = true
					s.SyncIndex = sync
					write := s.SaveIndex
					if operation == "Tag" {
						write = func() error { return s.Tag(ctx, desc, "latest") }
					}
					b.ReportAllocs()
					for b.Loop() {
						if err := write(); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

func Test_writeFileAtomic_PartialWrite(t *testing.T) {
	for _, sync := range []bool{false, true} {
		t.Run(strconv.FormatBool(sync), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ocispec.ImageIndexFile)
			want := []byte(`{"original":true}`)
			if err := os.WriteFile(path, want, 0600); err != nil {
				t.Fatal(err)
			}
			wantErr := errors.New("no space left on device")
			original := fileWrite
			fileWrite = func(f *os.File, data []byte) (int, error) {
				n, err := f.Write(data[:len(data)/2])
				if err != nil {
					t.Fatal(err)
				}
				return n, wantErr
			}
			t.Cleanup(func() { fileWrite = original })
			if err := writeFileAtomic(path, []byte(`{"replacement":true}`), sync); !errors.Is(err, wantErr) {
				t.Fatalf("writeFileAtomic() error = %v, want %v", err, wantErr)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatal("partial write changed the previous index")
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestStore_PartialIndexFile(t *testing.T) {
	dir := t.TempDir()
	s := storeWithTaggedManifest(t, dir)
	data, err := os.ReadFile(s.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	want := data[:len(data)/2]
	if err := os.WriteFile(s.indexPath, want, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("New() error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	got, err := os.ReadFile(s.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("partially written index was not preserved for inspection")
	}
}

func TestStore_IndexFileMatchesMarshal(t *testing.T) {
	ctx := context.Background()
	s := storeWithTaggedManifest(t, t.TempDir())
	desc, err := s.Resolve(ctx, "latest")
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		want, err := json.Marshal(s.index)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(s.indexPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("index.json = %s, want %s", got, want)
		}
	}

	// grow the index and then shrink it, so that a later save writes less than
	// an earlier one
	tags := []string{"a", "b", "c"}
	for _, tag := range tags {
		if err := s.Tag(ctx, desc, tag); err != nil {
			t.Fatal(err)
		}
		check()
	}
	for _, tag := range append(tags, "latest") {
		if err := s.Untag(ctx, tag); err != nil {
			t.Fatal(err)
		}
		check()
	}
}

func TestStore_IndexKeepsEachTagWithItsManifest(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	config := []byte("config")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
	if err := s.Push(ctx, configDesc, bytes.NewReader(config)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	want := make(map[string]digest.Digest)
	for i := range 5 {
		tag := "v" + strconv.Itoa(i)
		manifestJSON, err := json.Marshal(ocispec.Manifest{
			MediaType:   ocispec.MediaTypeImageManifest,
			Config:      configDesc,
			Layers:      []ocispec.Descriptor{},
			Annotations: map[string]string{"tag": tag},
		})
		if err != nil {
			t.Fatal(err)
		}
		desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
		if err := s.Push(ctx, desc, bytes.NewReader(manifestJSON)); err != nil {
			t.Fatal("Store.Push() error =", err)
		}
		if err := s.Tag(ctx, desc, tag); err != nil {
			t.Fatal("Store.Tag() error =", err)
		}
		want[tag] = desc.Digest
	}

	reopened, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	for tag, dgst := range want {
		got, err := reopened.Resolve(ctx, tag)
		if err != nil {
			t.Fatalf("Store.Resolve(%q) error = %v", tag, err)
		}
		if got.Digest != dgst {
			t.Errorf("Store.Resolve(%q) = %v, want %v", tag, got.Digest, dgst)
		}
	}
}

func Test_removeFiles_ContinuesAfterRemoveError(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	last := filepath.Join(dir, "last")
	for _, path := range []string{first, last} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	removeFiles(dir, func(entry fs.DirEntry) bool {
		if entry.Name() == "first" {
			// Replace the listed file with a non-empty directory to force a
			// removal failure on every platform, without permission assumptions.
			if err := os.Remove(first); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(first, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(first, "keep"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return true
	})
	if _, err := os.Stat(filepath.Join(first, "keep")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(last); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("later leftover was not removed: %v", err)
	}
}

func Test_validateReference(t *testing.T) {
	digestTag := "sha256:" + strings.Repeat("0", 64)
	tests := []struct {
		ref     string
		wantErr error
	}{
		{ref: "latest"},
		{ref: "localhost:5000/hello:v1"},
		{ref: "MyRepo:v1"},
		{ref: "1.0.0+build"},
		{ref: "a--b"},
		{ref: digestTag},
		{ref: "_foo"},
		{ref: "foo-"},
		{ref: "-foo"},
		{ref: "foo//bar"},
		{ref: "foo/"},
		{ref: "", wantErr: errdef.ErrMissingReference},
		{ref: "EVIL TAG", wantErr: errdef.ErrInvalidReference},
		{ref: "foo!bar", wantErr: errdef.ErrInvalidReference},
		{ref: "foo\n", wantErr: errdef.ErrInvalidReference},
		{ref: "foo\t", wantErr: errdef.ErrInvalidReference},
	}
	for _, tt := range tests {
		err := validateReference(tt.ref)
		if tt.wantErr == nil {
			if err != nil {
				t.Errorf("validateReference(%q) error = %v, want nil", tt.ref, err)
			}
			continue
		}
		if !errors.Is(err, tt.wantErr) {
			t.Errorf("validateReference(%q) error = %v, want %v", tt.ref, err, tt.wantErr)
		}
	}
}

func Test_isTempFileOf(t *testing.T) {
	base := ocispec.ImageIndexFile
	tests := []struct {
		name string
		want bool
	}{
		{name: base + "_" + rand.Text(), want: true},
		{name: base, want: false},
		{name: base + "_", want: false},
		{name: base + "_backup", want: false},
		{name: base + "_" + strings.ToLower(rand.Text()), want: false},
		{name: base + "_" + rand.Text() + "ABC", want: true}, // a longer rand.Text stays recognizable
		{name: base + "_" + rand.Text()[1:], want: false},    // too short to be one of ours
		{name: base + "_" + strings.Repeat("1", tempFileSuffixMinLen), want: false},
		{name: ocispec.ImageLayoutFile + "_" + rand.Text(), want: false},
	}
	for _, tt := range tests {
		if got := isTempFileOf(tt.name, base); got != tt.want {
			t.Errorf("isTempFileOf(%q, %q) = %v, want %v", tt.name, base, got, tt.want)
		}
	}
}

// TestStore_EmptyIndexFile ensures that a store whose index file has been
// truncated to zero bytes, which is what an interrupted write leaves behind,
// is usable again instead of failing for as long as the file exists.
func TestStore_EmptyIndexFile(t *testing.T) {
	tempDir := t.TempDir()
	layout := []byte(`{"imageLayoutVersion":"1.0.0"}`)
	if err := os.WriteFile(filepath.Join(tempDir, ocispec.ImageLayoutFile), layout, 0666); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}
	indexPath := filepath.Join(tempDir, ocispec.ImageIndexFile)
	if err := os.WriteFile(indexPath, nil, 0666); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	if got, want := len(s.index.Manifests), 0; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}

	// the recovered index must have been written back to the file system
	indexJSON, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal("error calling ReadFile(), error =", err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(indexJSON, &index); err != nil {
		t.Fatal("error calling Unmarshal(), error =", err)
	}
	if got, want := index.SchemaVersion, 2; got != want {
		t.Errorf("index.SchemaVersion = %v, want %v", got, want)
	}
	if got, want := index.MediaType, ocispec.MediaTypeImageIndex; got != want {
		t.Errorf("index.MediaType = %v, want %v", got, want)
	}
	if got, want := len(index.Manifests), 0; got != want {
		t.Errorf("len(index.Manifests) = %v, want %v", got, want)
	}
}

// TestStore_EmptyLayoutFile ensures that a zero-length OCI layout file is
// recovered in the same way as a zero-length index file.
func TestStore_EmptyLayoutFile(t *testing.T) {
	tempDir := t.TempDir()
	layoutPath := filepath.Join(tempDir, ocispec.ImageLayoutFile)
	if err := os.WriteFile(layoutPath, nil, 0666); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}

	if _, err := New(tempDir); err != nil {
		t.Fatal("New() error =", err)
	}

	layoutJSON, err := os.ReadFile(layoutPath)
	if err != nil {
		t.Fatal("error calling ReadFile(), error =", err)
	}
	var layout ocispec.ImageLayout
	if err := json.Unmarshal(layoutJSON, &layout); err != nil {
		t.Fatal("error calling Unmarshal(), error =", err)
	}
	if got, want := layout.Version, ocispec.ImageLayoutVersion; got != want {
		t.Errorf("layout.Version = %v, want %v", got, want)
	}
}

// TestStore_TrailingBytesInMetadataFile ensures that a metadata file holding
// valid JSON followed by anything else is still accepted, as it was before the
// files were read for their length.
func TestStore_TrailingBytesInMetadataFile(t *testing.T) {
	tempDir := t.TempDir()
	files := map[string][]byte{
		ocispec.ImageLayoutFile: []byte(`{"imageLayoutVersion":"1.0.0"}` + "trailing"),
		ocispec.ImageIndexFile:  []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}` + "trailing"),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(tempDir, name), content, 0666); err != nil {
			t.Fatal("error calling WriteFile(), error =", err)
		}
	}

	if _, err := New(tempDir); err != nil {
		t.Fatal("New() error =", err)
	}
}

// TestStore_GC_Leftovers ensures that the temporary files of writes that were
// interrupted are reclaimed by GC, since nothing else removes them, and that
// the files GC does not own -- including the temporary files of a write that
// may still be in progress -- are left alone.
func TestStore_GC_Leftovers(t *testing.T) {
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()

	ingestRoot := s.storage.ingestRoot
	if err := os.MkdirAll(ingestRoot, 0777); err != nil {
		t.Fatal("error calling MkdirAll(), error =", err)
	}
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("whatever"), 0666); err != nil {
			t.Fatal("error calling WriteFile(), error =", err)
		}
	}
	// residue of writes interrupted long enough ago that no process can still
	// be working on them
	stale := []string{
		filepath.Join(ingestRoot, digest.FromString("whatever").Encoded()+"_1525580788"),
		filepath.Join(ingestRoot, "not-an-ingest-file"),
		filepath.Join(tempDir, ocispec.ImageIndexFile+"_"+rand.Text()),
		filepath.Join(tempDir, ocispec.ImageLayoutFile+"_"+rand.Text()),
	}
	for _, path := range stale {
		write(path)
		old := time.Now().Add(-2 * leftoverExpiry)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal("error calling Chtimes(), error =", err)
		}
	}
	// files that must survive: temporary files recent enough to belong to a
	// write in progress, and files that only share the prefix of one
	keep := []string{
		filepath.Join(ingestRoot, digest.FromString("in progress").Encoded()+"_1525580789"),
		filepath.Join(tempDir, ocispec.ImageIndexFile+"_"+rand.Text()),
		filepath.Join(tempDir, ocispec.ImageIndexFile+"_backup"),
		filepath.Join(tempDir, ocispec.ImageIndexFile+"_"+strings.ToLower(rand.Text())),
	}
	for _, path := range keep {
		write(path)
	}
	keep = append(keep,
		filepath.Join(tempDir, ocispec.ImageIndexFile),
		filepath.Join(tempDir, ocispec.ImageLayoutFile))

	if err := s.GC(ctx); err != nil {
		t.Fatal("Store.GC() error =", err)
	}

	for _, path := range stale {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists after GC(), error = %v", path, err)
		}
	}
	for _, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("error calling Stat() on %s, error = %v", path, err)
		}
	}
}

func Test_olderThan(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "file")
	if err := os.WriteFile(path, []byte("whatever"), 0666); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}
	entry := func() fs.DirEntry {
		t.Helper()
		entries, err := os.ReadDir(tempDir)
		if err != nil {
			t.Fatal("error calling ReadDir(), error =", err)
		}
		return entries[0]
	}

	// a file just written belongs to a write that may still be in progress
	if olderThan(time.Hour)(entry()) {
		t.Error("olderThan() = true for a file just written, want false")
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal("error calling Chtimes(), error =", err)
	}
	if !olderThan(time.Hour)(entry()) {
		t.Error("olderThan() = false for an untouched file, want true")
	}
}

func Test_removeFiles(t *testing.T) {
	tempDir := t.TempDir()
	notADir := filepath.Join(tempDir, "file")
	if err := os.WriteFile(notADir, []byte("whatever"), 0666); err != nil {
		t.Fatal("error calling WriteFile(), error =", err)
	}
	subDir := filepath.Join(tempDir, "dir")
	if err := os.Mkdir(subDir, 0777); err != nil {
		t.Fatal("error calling Mkdir(), error =", err)
	}

	all := func(fs.DirEntry) bool { return true }
	named := func(want string) func(fs.DirEntry) bool {
		return func(entry fs.DirEntry) bool { return entry.Name() == want }
	}

	// paths that cannot be listed are ignored
	removeFiles(filepath.Join(tempDir, "missing"), all)
	removeFiles(notADir, all)
	// directories and unmatched files are left alone
	removeFiles(tempDir, named("dir"))
	for _, path := range []string{notADir, subDir} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("error calling Stat() on %s, error = %v", path, err)
		}
	}
	// matched files are removed
	removeFiles(tempDir, named("file"))
	if _, err := os.Stat(notADir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat() error = %v, want %v", err, os.ErrNotExist)
	}
}

// corruptBlob overwrites the blob file for dgst with content that no longer
// matches it, so any fetch of dgst fails digest verification.
func corruptBlob(tb testing.TB, root string, dgst digest.Digest) {
	tb.Helper()
	path := filepath.Join(root, ocispec.ImageBlobsDir, dgst.Algorithm().String(), dgst.Encoded())
	// blobs are written read-only, so replace the file rather than rewrite it
	if err := os.Remove(path); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"corrupted":true}`), 0444); err != nil {
		tb.Fatal(err)
	}
}

func TestStore_GCIndexTaggedIndexAllFailure(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	blob := []byte(`{"layers":[]}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, blob)
	if err := s.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
		t.Fatal(err)
	}
	if err := s.Tag(ctx, desc, "tagged"); err != nil {
		t.Fatal(err)
	}
	corruptBlob(t, root, desc.Digest)
	if err := s.GC(ctx); err == nil {
		t.Fatal("GC() = nil, want an error from re-indexing a tagged manifest")
	}
}

func TestStore_GCIndexSubjectFailure(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	blob := []byte(`{"layers":[]}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, blob)
	if err := s.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
		t.Fatal(err)
	}
	corruptBlob(t, root, desc.Digest)
	if err := s.GC(ctx); err == nil {
		t.Fatal("GC() = nil, want an error from resolving an untagged manifest's subject")
	}
}

func TestStore_GCIndexReferrerIndexAllFailure(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	subject := []byte(`{"layers":[]}`)
	subjectDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, subject)
	if err := s.Push(ctx, subjectDesc, bytes.NewReader(subject)); err != nil {
		t.Fatal(err)
	}
	if err := s.Tag(ctx, subjectDesc, "subject"); err != nil {
		t.Fatal(err)
	}

	// A nested manifest written straight to storage, so it stays out of the
	// tag resolver and is only reached by walking the referrer's successors.
	nested := []byte(`{"layers":[],"annotations":{"nested":"yes"}}`)
	nestedDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, nested)
	if err := s.storage.Push(ctx, nestedDesc, bytes.NewReader(nested)); err != nil {
		t.Fatal(err)
	}

	referrer, err := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.DescriptorEmptyJSON,
		Layers:    []ocispec.Descriptor{nestedDesc},
		Subject:   &subjectDesc,
	})
	if err != nil {
		t.Fatal(err)
	}
	referrerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, referrer)
	if err := s.Push(ctx, referrerDesc, bytes.NewReader(referrer)); err != nil {
		t.Fatal(err)
	}
	corruptBlob(t, root, nestedDesc.Digest)

	if err := s.GC(ctx); err == nil {
		t.Fatal("GC() = nil, want an error from re-indexing a referrer's successors")
	}
}

// countIndexWrites replaces fileWrite so that the writes of `index.json` are
// counted, optionally failing them with err. The returned function reads the
// count. It restores fileWrite when the test ends.
func countIndexWrites(t *testing.T, failWith error) func() int64 {
	t.Helper()

	var n atomic.Int64
	original := fileWrite
	fileWrite = func(f *os.File, data []byte) (int, error) {
		if isTempFileOf(filepath.Base(f.Name()), ocispec.ImageIndexFile) {
			n.Add(1)
			if failWith != nil {
				return 0, failWith
			}
		}
		return original(f, data)
	}
	t.Cleanup(func() { fileWrite = original })
	return n.Load
}

// pushImage pushes the blobs of an image made by newImage to target and
// returns the manifest descriptor, which is the last one.
func pushImage(t *testing.T, ctx context.Context, target oras.Target, name string) ocispec.Descriptor {
	t.Helper()

	descs, blobs := newImage(t, name, 2)
	for i, desc := range descs {
		if err := target.Push(ctx, desc, bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("Push(%s) error = %v", name, err)
		}
	}
	return descs[len(descs)-1]
}

// reloadedTags returns the references recorded in a fresh Store on dir, and
// so the references that survive a restart.
func reloadedTags(t *testing.T, dir string) map[string]bool {
	t.Helper()

	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	tags := map[string]bool{}
	for ref := range s.tagResolver.Map() {
		tags[ref] = true
	}
	return tags
}

func TestStore_WithDeferredIndex_SavesOnce(t *testing.T) {
	const manifests = 20
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	writes := countIndexWrites(t, nil)
	ctx := context.Background()

	var mfs []ocispec.Descriptor
	err = s.WithDeferredIndex(ctx, func(ctx context.Context) error {
		for i := range manifests {
			mfs = append(mfs, pushImage(t, ctx, s, "image"+strconv.Itoa(i)))
		}
		if err := s.Tag(ctx, mfs[0], "latest"); err != nil {
			return err
		}
		if got := writes(); got != 0 {
			t.Errorf("index writes inside the scope = %d, want 0", got)
		}
		// the in-memory state is visible straight away
		if _, err := s.Resolve(ctx, "latest"); err != nil {
			t.Errorf("Resolve(latest) inside the scope error = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal("WithDeferredIndex() error =", err)
	}
	if got := writes(); got != 1 {
		t.Errorf("index writes = %d, want 1", got)
	}

	tags := reloadedTags(t, dir)
	for _, m := range mfs {
		if !tags[m.Digest.String()] {
			t.Errorf("manifest %s is missing from the saved index", m.Digest)
		}
	}
	if !tags["latest"] {
		t.Error(`tag "latest" is missing from the saved index`)
	}
}

func TestStore_WithDeferredIndex_NothingDeferredNoWrite(t *testing.T) {
	for _, autoSave := range []bool{true, false} {
		t.Run("AutoSaveIndex="+strconv.FormatBool(autoSave), func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal("New() error =", err)
			}
			s.AutoSaveIndex = autoSave
			writes := countIndexWrites(t, nil)

			err = s.WithDeferredIndex(context.Background(), func(ctx context.Context) error {
				if !autoSave {
					pushImage(t, ctx, s, "image")
				}
				return nil
			})
			if err != nil {
				t.Fatal("WithDeferredIndex() error =", err)
			}
			// an empty scope writes nothing, and with AutoSaveIndex off the
			// caller owns saving the index
			if got := writes(); got != 0 {
				t.Errorf("index writes = %d, want 0", got)
			}
		})
	}
}

func TestStore_WithDeferredIndex_FlushesOnError(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	fnErr := errors.New("copy failed")

	var m ocispec.Descriptor
	err = s.WithDeferredIndex(context.Background(), func(ctx context.Context) error {
		m = pushImage(t, ctx, s, "image")
		return fnErr
	})
	if !errors.Is(err, fnErr) {
		t.Fatalf("WithDeferredIndex() error = %v, want %v", err, fnErr)
	}
	// the blobs are on disk, so the index must reference them, otherwise GC
	// would remove content that was pushed successfully
	if !reloadedTags(t, dir)[m.Digest.String()] {
		t.Error("manifest pushed before the error is missing from the saved index")
	}
}

func TestStore_WithDeferredIndex_JoinsFlushError(t *testing.T) {
	flushErr := errors.New("no space left on device")
	fnErr := errors.New("copy failed")

	for _, tt := range []struct {
		name  string
		fnErr error
	}{
		{"fn error and flush error", fnErr},
		{"flush error only", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal("New() error =", err)
			}

			err = s.WithDeferredIndex(context.Background(), func(ctx context.Context) error {
				pushImage(t, ctx, s, "image")
				// fail only the flush: nothing was written by the deferred pushes
				countIndexWrites(t, flushErr)
				return tt.fnErr
			})
			if !errors.Is(err, flushErr) {
				t.Errorf("WithDeferredIndex() error = %v, want it to wrap %v", err, flushErr)
			}
			if tt.fnErr != nil && !errors.Is(err, tt.fnErr) {
				t.Errorf("WithDeferredIndex() error = %v, want it to wrap %v", err, tt.fnErr)
			}
		})
	}
}

func TestStore_WithDeferredIndex_FlushesOnPanic(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}

	var m ocispec.Descriptor
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("recover() = %v, want the original panic", r)
			}
		}()
		_ = s.WithDeferredIndex(context.Background(), func(ctx context.Context) error {
			m = pushImage(t, ctx, s, "image")
			panic("boom")
		})
	}()
	if !reloadedTags(t, dir)[m.Digest.String()] {
		t.Error("manifest pushed before the panic is missing from the saved index")
	}
}

// A save made with another context is not deferred, and because it rebuilds
// the index from every tag, it also publishes the work of the scope.
func TestStore_WithDeferredIndex_ConcurrentTagSavesImmediately(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	writes := countIndexWrites(t, nil)
	ctx := context.Background()

	other := pushImage(t, ctx, s, "other") // saved immediately: one write
	base := writes()

	err = s.WithDeferredIndex(ctx, func(sctx context.Context) error {
		scoped := pushImage(t, sctx, s, "scoped")
		if got := writes(); got != base {
			t.Errorf("index writes after a deferred push = %d, want %d", got, base)
		}

		// another goroutine tags with its own context
		done := make(chan error)
		go func() { done <- s.Tag(ctx, other, "from-outside") }()
		if err := <-done; err != nil {
			return err
		}
		if got := writes(); got != base+1 {
			t.Errorf("index writes after the outside Tag = %d, want %d", got, base+1)
		}

		// the immediate save published the deferred manifest as well
		tags := reloadedTags(t, dir)
		if !tags["from-outside"] || !tags[scoped.Digest.String()] {
			t.Errorf("saved index tags = %v, want from-outside and the deferred manifest", tags)
		}
		return nil
	})
	if err != nil {
		t.Fatal("WithDeferredIndex() error =", err)
	}
}

// A scope belongs to one Store: its context must not defer the saves of
// another Store.
func TestStore_WithDeferredIndex_OtherStoreNotDeferred(t *testing.T) {
	s1, err := New(t.TempDir())
	if err != nil {
		t.Fatal("New() error =", err)
	}
	dir2 := t.TempDir()
	s2, err := New(dir2)
	if err != nil {
		t.Fatal("New() error =", err)
	}

	err = s1.WithDeferredIndex(context.Background(), func(ctx context.Context) error {
		m := pushImage(t, ctx, s2, "image")
		if !reloadedTags(t, dir2)[m.Digest.String()] {
			t.Error("a push to another Store with the scope's context was deferred")
		}
		return nil
	})
	if err != nil {
		t.Fatal("WithDeferredIndex() error =", err)
	}
}

func TestStore_WithDeferredIndex_Untag(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()
	m := pushImage(t, ctx, s, "image")
	if err := s.Tag(ctx, m, "v1"); err != nil {
		t.Fatal("Tag() error =", err)
	}
	writes := countIndexWrites(t, nil)

	err = s.WithDeferredIndex(ctx, func(ctx context.Context) error {
		if err := s.Untag(ctx, "v1"); err != nil {
			return err
		}
		if got := writes(); got != 0 {
			t.Errorf("index writes after a deferred Untag = %d, want 0", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal("WithDeferredIndex() error =", err)
	}
	if got := writes(); got != 1 {
		t.Errorf("index writes = %d, want 1", got)
	}
	if reloadedTags(t, dir)["v1"] {
		t.Error(`tag "v1" is still in the saved index`)
	}
}

// A context that outlives its scope must not keep deferring, or the saves made
// with it would never be written.
func TestStore_WithDeferredIndex_ContextAfterScope(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	writes := countIndexWrites(t, nil)
	var escaped context.Context
	if err := s.WithDeferredIndex(context.Background(), func(ctx context.Context) error {
		escaped = ctx
		return nil
	}); err != nil {
		t.Fatal("WithDeferredIndex() error =", err)
	}

	m := pushImage(t, escaped, s, "image")
	if got := writes(); got == 0 {
		t.Error("push with an expired scope context did not save the index immediately")
	}
	if !reloadedTags(t, dir)[m.Digest.String()] {
		t.Error("a push with the context of an ended scope was not saved")
	}
}

// oras.Copy writes from several goroutines; every manifest it pushes with the
// scope's context must be in the index afterwards, with a single write.
func TestStore_WithDeferredIndex_ConcurrentCopy(t *testing.T) {
	const manifests = 30
	ctx := context.Background()
	src := memory.New()
	var children []ocispec.Descriptor
	for i := range manifests {
		descs, blobs := newImage(t, "image"+strconv.Itoa(i), 2)
		for j, desc := range descs {
			if err := src.Push(ctx, desc, bytes.NewReader(blobs[j])); err != nil {
				t.Fatal("Push() error =", err)
			}
		}
		children = append(children, descs[len(descs)-1])
	}
	idx := ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: children}
	idxJSON, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	idxDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, idxJSON)
	if err := src.Push(ctx, idxDesc, bytes.NewReader(idxJSON)); err != nil {
		t.Fatal("Push() error =", err)
	}
	if err := src.Tag(ctx, idxDesc, "multi"); err != nil {
		t.Fatal("Tag() error =", err)
	}

	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal("New() error =", err)
	}
	writes := countIndexWrites(t, nil)

	err = s.WithDeferredIndex(ctx, func(ctx context.Context) error {
		_, err := oras.Copy(ctx, src, "multi", s, "multi", oras.DefaultCopyOptions)
		return err
	})
	if err != nil {
		t.Fatal("oras.Copy() error =", err)
	}
	if got := writes(); got != 1 {
		t.Errorf("index writes = %d, want 1", got)
	}
	tags := reloadedTags(t, dir)
	if !tags["multi"] {
		t.Error(`tag "multi" is missing from the saved index`)
	}
	for _, c := range children {
		if !tags[c.Digest.String()] {
			t.Errorf("manifest %s is missing from the saved index", c.Digest)
		}
	}
}

// TestStore_Fetch_Seekable guards the contract that a directory-backed Store
// returns a seekable blob reader. The remote blob push relies on this to set a
// replayable Request.GetBody, so the body can be resent (on a redirect, an
// HTTP/2 connection recycle, or a retry) without buffering. If Fetch ever
// wraps the content in a non-seekable type, retryable blob push silently
// breaks.
func TestStore_Fetch_Seekable(t *testing.T) {
	content := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal("New() error =", err)
	}
	ctx := context.Background()
	if err := s.Push(ctx, desc, bytes.NewReader(content)); err != nil {
		t.Fatal("Store.Push() error =", err)
	}

	rc, err := s.Fetch(ctx, desc)
	if err != nil {
		t.Fatal("Store.Fetch() error =", err)
	}
	defer rc.Close()
	if _, ok := rc.(io.Seeker); !ok {
		t.Errorf("Store.Fetch() returned %T, which is not io.Seeker", rc)
	}
}

func TestGCReachable_MissingUntaggedEntry(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Push a valid tagged manifest.
	manifest := []byte(`{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":1},"layers":[]}`)
	taggedDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)
	if err := s.Push(ctx, taggedDesc, bytes.NewReader(manifest)); err != nil {
		t.Fatal(err)
	}

	// Push an unrelated blob that should remain unreachable.
	orphan := []byte("orphan")
	orphanDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, orphan)
	if err := s.Push(ctx, orphanDesc, bytes.NewReader(orphan)); err != nil {
		t.Fatal(err)
	}

	// Include a missing manifest as a digest-only entry.
	missingDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("missing manifest"),
		Size:      1,
	}

	refMap := map[string]ocispec.Descriptor{
		"kept":                      taggedDesc,
		missingDesc.Digest.String(): missingDesc,
	}

	_, reachable, err := gcReachable(ctx, s, refMap)
	if err != nil {
		t.Fatalf("gcReachable() error = %v, want nil", err)
	}

	if reachable.Exists(orphanDesc) {
		t.Errorf("orphan %s unexpectedly reachable", orphanDesc.Digest)
	}
	if reachable.Exists(missingDesc) {
		t.Errorf("missing manifest %s unexpectedly reachable", missingDesc.Digest)
	}
}

func TestStore_GC_MissingUntaggedEntry(t *testing.T) {
	ctx := context.Background()
	tempDir := t.TempDir()
	s, err := New(tempDir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Set up a valid tagged manifest with config and layer.
	configBlob := []byte(`{"architecture":"amd64","os":"linux"}`)
	configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, configBlob)
	if err := s.Push(ctx, configDesc, bytes.NewReader(configBlob)); err != nil {
		t.Fatal(err)
	}

	layerBlob := []byte("tagged layer content")
	layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layerBlob)
	if err := s.Push(ctx, layerDesc, bytes.NewReader(layerBlob)); err != nil {
		t.Fatal(err)
	}

	manifest := ocispec.Manifest{
		Config: configDesc,
		Layers: []ocispec.Descriptor{layerDesc},
	}
	manifest.SchemaVersion = 2
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	taggedDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)
	if err := s.Push(ctx, taggedDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal(err)
	}
	if err := s.Tag(ctx, taggedDesc, "v1"); err != nil {
		t.Fatal(err)
	}

	// 2. Unrelated orphan blob that should remain unreferenced and removed by GC.
	orphan := []byte("orphan blob")
	orphanDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, orphan)
	if err := s.Push(ctx, orphanDesc, bytes.NewReader(orphan)); err != nil {
		t.Fatal(err)
	}

	// 3. Untagged referrer whose subject is missing.
	missingSubject := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("missing subject"),
		Size:      123,
	}
	refConfig := []byte(`{"type":"referrer-config"}`)
	refConfigDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, refConfig)
	if err := s.Push(ctx, refConfigDesc, bytes.NewReader(refConfig)); err != nil {
		t.Fatal(err)
	}
	referrerManifest := ocispec.Manifest{
		Config:  refConfigDesc,
		Subject: &missingSubject,
	}
	referrerManifest.SchemaVersion = 2
	referrerJSON, err := json.Marshal(referrerManifest)
	if err != nil {
		t.Fatal(err)
	}
	referrerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, referrerJSON)
	if err := s.Push(ctx, referrerDesc, bytes.NewReader(referrerJSON)); err != nil {
		t.Fatal(err)
	}

	// 4. Untagged entry for a missing manifest in index.json.
	// Push a manifest so s.tag records it in index.json, then remove its blob from disk.
	missingManifestBlob := []byte(`{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","size":1},"layers":[]}`)
	missingDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, missingManifestBlob)
	if err := s.Push(ctx, missingDesc, bytes.NewReader(missingManifestBlob)); err != nil {
		t.Fatal(err)
	}
	missingBlobPath := filepath.Join(tempDir, ocispec.ImageBlobsDir, missingDesc.Digest.Algorithm().String(), missingDesc.Digest.Encoded())
	if err := os.Remove(missingBlobPath); err != nil {
		t.Fatal(err)
	}

	// Verify missingDesc blob is absent prior to GC.
	exists, err := s.Exists(ctx, missingDesc)
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("missingDesc blob should not exist before GC")
	}

	// Run Store.GC and verify that it succeeds.
	backdateBlobs(t, tempDir)
	if err := s.GC(ctx); err != nil {
		t.Fatalf("Store.GC() error = %v, want nil", err)
	}

	// Verify rewritten index.json: tagged manifest is kept, dangling entries are dropped.
	indexPath := filepath.Join(tempDir, ocispec.ImageIndexFile)
	indexFile, err := os.Open(indexPath)
	if err != nil {
		t.Fatal("failed to open rewritten index.json:", err)
	}
	defer indexFile.Close()

	var index ocispec.Index
	if err := json.NewDecoder(indexFile).Decode(&index); err != nil {
		t.Fatal("failed to decode rewritten index.json:", err)
	}

	if len(index.Manifests) != 1 {
		t.Fatalf("len(index.Manifests) = %d, want 1; got: %+v", len(index.Manifests), index.Manifests)
	}
	kept := index.Manifests[0]
	if kept.Digest != taggedDesc.Digest {
		t.Errorf("kept manifest digest = %s, want %s", kept.Digest, taggedDesc.Digest)
	}
	if kept.Annotations[ocispec.AnnotationRefName] != "v1" {
		t.Errorf("kept manifest tag = %q, want %q", kept.Annotations[ocispec.AnnotationRefName], "v1")
	}

	// Verify blobs: tagged manifest, config, and layer must be kept.
	for _, desc := range []ocispec.Descriptor{taggedDesc, configDesc, layerDesc} {
		exists, err := s.Exists(ctx, desc)
		if err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("expected blob %s to exist after GC", desc.Digest)
		}
	}

	// Verify removed blobs: orphan, referrer manifest, and referrer config must be removed.
	for _, desc := range []ocispec.Descriptor{orphanDesc, referrerDesc, refConfigDesc} {
		exists, err := s.Exists(ctx, desc)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Errorf("expected blob %s to be removed by GC", desc.Digest)
		}
	}
}

var _ content.UnsafePusher = (*Store)(nil)

func TestStore_UnsafePush(t *testing.T) {
	t.Run("manifest indexed", func(t *testing.T) {
		ctx := context.Background()
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		config := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, []byte("{}"))
		if err := s.Push(ctx, config, strings.NewReader("{}")); err != nil {
			t.Fatal(err)
		}
		blob, err := json.Marshal(ocispec.Manifest{Config: config})
		if err != nil {
			t.Fatal(err)
		}
		expected := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, blob)
		got, err := s.UnsafePush(ctx, ocispec.Descriptor{MediaType: expected.MediaType, Size: -1}, bytes.NewReader(blob))
		if err != nil || !reflect.DeepEqual(got, expected) {
			t.Fatalf("UnsafePush() = %+v, %v, want %+v", got, err, expected)
		}
		predecessors, err := s.Predecessors(ctx, config)
		if err != nil || !reflect.DeepEqual(predecessors, []ocispec.Descriptor{expected}) {
			t.Errorf("Predecessors() = %+v, %v", predecessors, err)
		}
		resolved, err := s.Resolve(ctx, got.Digest.String())
		if err != nil || !reflect.DeepEqual(resolved, expected) {
			t.Errorf("Resolve() = %+v, %v", resolved, err)
		}
		reopened, err := New(s.root)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err = reopened.Resolve(ctx, got.Digest.String())
		if err != nil || !reflect.DeepEqual(resolved, expected) {
			t.Errorf("reopened Resolve() = %+v, %v", resolved, err)
		}
	})
	for _, size := range []int64{-1, 9} {
		t.Run(fmt.Sprintf("store limit size %d", size), func(t *testing.T) {
			ctx := context.Background()
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s.MaxUnsafePushBytes = 8
			reader := &unsafePushReadCounter{r: strings.NewReader("123456789")}
			got, err := s.UnsafePush(ctx, ocispec.Descriptor{MediaType: "test", Size: size}, reader)
			if !errors.Is(err, errdef.ErrSizeExceedsLimit) || !reflect.DeepEqual(got, ocispec.Descriptor{}) {
				t.Fatalf("UnsafePush() = %+v, %v", got, err)
			}
			if size >= 0 && reader.calls != 0 {
				t.Errorf("reader called %d times", reader.calls)
			}
			exists, err := s.Exists(ctx, content.NewDescriptorFromBytes("test", []byte("123456789")))
			if err != nil || exists {
				t.Errorf("Exists() = %v, %v after failure", exists, err)
			}
			assertUnsafeIngestEmpty(t, s.storage)
		})
	}
	t.Run("mismatch leaves no content", func(t *testing.T) {
		ctx := context.Background()
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		expected := content.NewDescriptorFromBytes("test", []byte("foobar"))
		expected.Size = -1
		got, err := s.UnsafePush(ctx, expected, strings.NewReader("wrong!"))
		if !errors.Is(err, content.ErrMismatchedDigest) || !reflect.DeepEqual(got, ocispec.Descriptor{}) {
			t.Fatalf("UnsafePush() = %+v, %v", got, err)
		}
		for _, data := range []string{"foobar", "wrong!"} {
			exists, err := s.Exists(ctx, content.NewDescriptorFromBytes("test", []byte(data)))
			if err != nil || exists {
				t.Errorf("Exists(%q) = %v, %v", data, exists, err)
			}
		}
		assertUnsafeIngestEmpty(t, s.storage)
	})
	t.Run("index failure returns empty descriptor", func(t *testing.T) {
		ctx := context.Background()
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.UnsafePush(ctx, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Size: -1}, strings.NewReader("invalid manifest"))
		if err == nil || !reflect.DeepEqual(got, ocispec.Descriptor{}) {
			t.Fatalf("UnsafePush() = %+v, %v", got, err)
		}
		assertUnsafeIngestEmpty(t, s.storage)
	})
}

func TestStore_UnsafePush_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	reader := &unsafePushReadCounter{r: strings.NewReader("foobar")}
	got, err := s.UnsafePush(ctx, ocispec.Descriptor{Size: -1}, reader)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(got, ocispec.Descriptor{}) {
		t.Fatalf("UnsafePush() = %+v, %v", got, err)
	}
	if reader.calls != 0 {
		t.Errorf("reader called %d times", reader.calls)
	}
	assertUnsafeIngestEmpty(t, s.storage)
}

func TestStore_UnsafePush_TagError(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.indexPath = t.TempDir() // A file cannot replace this directory.
	got, err := s.UnsafePush(ctx, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageIndex, Size: -1}, strings.NewReader(`{"schemaVersion":2,"manifests":[]}`))
	if err == nil || !reflect.DeepEqual(got, ocispec.Descriptor{}) {
		t.Fatalf("UnsafePush() = %+v, %v", got, err)
	}
	assertUnsafeIngestEmpty(t, s.storage)
}
