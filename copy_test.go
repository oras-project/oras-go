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

package oras_test

import (
	"bytes"
	"context"
	_ "crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/file"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/cas"
	"github.com/oras-project/oras-go/v3/internal/docker"
	"github.com/oras-project/oras-go/v3/internal/spec"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
	"github.com/oras-project/oras-go/v3/registry/remote/policy"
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

type mockReferencePusher struct {
	oras.Target
	pushReference int64
}

func (p *mockReferencePusher) PushReference(ctx context.Context, expected ocispec.Descriptor, content io.Reader, reference string) error {
	atomic.AddInt64(&p.pushReference, 1)
	if err := p.Target.Push(ctx, expected, content); err != nil {
		return err
	}
	return p.Target.Tag(ctx, expected, reference)
}

func TestCopy_FullCopy(t *testing.T) {
	src := memory.New()
	dst := memory.New()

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
	err := src.Tag(ctx, root, ref)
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

func TestCopy_ExistedRoot(t *testing.T) {
	src := memory.New()
	dst := memory.New()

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
	newTag := "newtag"
	err := src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	var skippedCount int64
	copyOpts := oras.CopyOptions{
		CopyGraphOptions: oras.CopyGraphOptions{
			OnCopySkipped: func(ctx context.Context, desc ocispec.Descriptor) error {
				atomic.AddInt64(&skippedCount, 1)
				return nil
			},
		},
	}

	// copy with src tag
	gotDesc, err := oras.Copy(ctx, src, ref, dst, "", copyOpts)
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("Copy() = %v, want %v", gotDesc, root)
	}
	// copy with new tag
	gotDesc, err = oras.Copy(ctx, src, ref, dst, newTag, copyOpts)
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

	// verify src tag
	gotDesc, err = dst.Resolve(ctx, ref)
	if err != nil {
		t.Fatal("dst.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, root)
	}
	// verify new tag
	gotDesc, err = dst.Resolve(ctx, newTag)
	if err != nil {
		t.Fatal("dst.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, root)
	}
	// verify invocation of onCopySkipped()
	if got, want := skippedCount, int64(1); got != want {
		t.Errorf("count(OnCopySkipped()) = %v, want %v", got, want)
	}
}

func TestCopy_PreCopySkipNode_TagsRoot(t *testing.T) {
	ctx := context.Background()
	src := memory.New()
	dst := memory.New()

	configBlob := []byte("{}")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(configBlob),
		Size:      int64(len(configBlob)),
	}
	if err := src.Push(ctx, configDesc, bytes.NewReader(configBlob)); err != nil {
		t.Fatal(err)
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{},
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	root := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	if err := src.Push(ctx, root, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal(err)
	}
	const srcRef, dstRef = "src", "dst"
	if err := src.Tag(ctx, root, srcRef); err != nil {
		t.Fatal(err)
	}

	store := memory.New()
	for _, tt := range []struct {
		name  string
		store *memory.Store
		dst   oras.Target
	}{
		{"tagger", dst, dst},
		{"reference pusher", store, &referencePusherStore{store}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := oras.DefaultCopyOptions
			opts.PreCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
				if desc.Digest != root.Digest {
					return nil
				}
				if err := tt.store.Push(ctx, desc, bytes.NewReader(manifestJSON)); err != nil {
					return err
				}
				return oras.SkipNode
			}
			opts.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
				if desc.Digest == root.Digest {
					t.Error("PostCopy() called for the skipped root")
				}
				return nil
			}
			if _, err := oras.Copy(ctx, src, srcRef, tt.dst, dstRef, opts); err != nil {
				t.Fatalf("Copy() error = %v", err)
			}
			got, err := tt.dst.Resolve(ctx, dstRef)
			if err != nil {
				t.Fatalf("dst.Resolve(%q) error = %v", dstRef, err)
			}
			if !reflect.DeepEqual(got, root) {
				t.Errorf("dst.Resolve(%q) = %v, want %v", dstRef, got, root)
			}
		})
	}
}

// referencePusherStore is a memory store that implements registry.ReferencePusher.
type referencePusherStore struct {
	*memory.Store
}

func (s *referencePusherStore) PushReference(ctx context.Context, expected ocispec.Descriptor, r io.Reader, reference string) error {
	if err := s.Push(ctx, expected, r); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
		return err
	}
	return s.Tag(ctx, expected, reference)
}

func TestCopyGraph_FullCopy(t *testing.T) {
	src := cas.NewMemory()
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

	// test copy graph
	srcTracker := &storageTracker{Storage: src}
	dstTracker := &storageTracker{Storage: dst}
	root := descs[len(descs)-1]
	if err := oras.CopyGraph(ctx, srcTracker, dstTracker, root, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// verify contents
	contents := dst.Map()
	if got, want := len(contents), len(blobs); got != want {
		t.Errorf("len(dst) = %v, wantErr %v", got, want)
	}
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

func TestCopyGraph_SkipExistsCheckBelowSize(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	dst := cas.NewMemory()

	smallContent := []byte("foo")
	largeContent := []byte("large")
	rootContent := []byte("root-data")
	small := ocispec.Descriptor{MediaType: "test/small", Digest: digest.FromBytes(smallContent), Size: int64(len(smallContent))}
	large := ocispec.Descriptor{MediaType: "test/large", Digest: digest.FromBytes(largeContent), Size: int64(len(largeContent))}
	root := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromBytes(rootContent), Size: int64(len(rootContent))}
	for _, item := range []struct {
		desc    ocispec.Descriptor
		content []byte
	}{
		{small, smallContent},
		{large, largeContent},
		{root, rootContent},
	} {
		if err := src.Push(ctx, item.desc, bytes.NewReader(item.content)); err != nil {
			t.Fatal(err)
		}
	}
	// Pre-populate the qualifying small blob. CopyGraph should still run the
	// copy callbacks for it instead of checking existence and calling
	// OnCopySkipped.
	if err := dst.Push(ctx, small, bytes.NewReader(smallContent)); err != nil {
		t.Fatal(err)
	}

	var preCopyCount, postCopyCount, skippedCount, findSuccessorsCount atomic.Int64
	dstTracker := &storageTracker{Storage: dst}
	opts := oras.CopyGraphOptions{
		SkipExistsCheckBelowSize: small.Size,
		PreCopy: func(context.Context, ocispec.Descriptor) error {
			preCopyCount.Add(1)
			return nil
		},
		PostCopy: func(context.Context, ocispec.Descriptor) error {
			postCopyCount.Add(1)
			return nil
		},
		OnCopySkipped: func(context.Context, ocispec.Descriptor) error {
			skippedCount.Add(1)
			return nil
		},
		FindSuccessors: func(_ context.Context, _ content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			findSuccessorsCount.Add(1)
			if content.Equal(desc, root) {
				return []ocispec.Descriptor{small, large}, nil
			}
			return nil, nil
		},
	}
	if err := oras.CopyGraph(ctx, src, dstTracker, root, opts); err != nil {
		t.Fatal(err)
	}
	if got, want := dstTracker.exists, int64(2); got != want {
		t.Errorf("count(Exists()) = %d, want %d", got, want)
	}
	if got, want := dstTracker.push, int64(3); got != want {
		t.Errorf("count(Push()) = %d, want %d", got, want)
	}
	if got, want := preCopyCount.Load(), int64(3); got != want {
		t.Errorf("count(PreCopy()) = %d, want %d", got, want)
	}
	if got, want := postCopyCount.Load(), int64(3); got != want {
		t.Errorf("count(PostCopy()) = %d, want %d", got, want)
	}
	if got := skippedCount.Load(); got != 0 {
		t.Errorf("count(OnCopySkipped()) = %d, want 0", got)
	}

	// Even when a manifest is within the threshold, it retains its existence
	// check and prunes the complete sub-DAG when already present.
	dstTracker = &storageTracker{Storage: dst}
	skippedCount.Store(0)
	findSuccessorsCount.Store(0)
	opts.SkipExistsCheckBelowSize = root.Size
	if err := oras.CopyGraph(ctx, src, dstTracker, root, opts); err != nil {
		t.Fatal(err)
	}
	if got, want := dstTracker.exists, int64(1); got != want {
		t.Errorf("count(Exists()) = %d, want %d", got, want)
	}
	if got := dstTracker.push; got != 0 {
		t.Errorf("count(Push()) = %d, want 0", got)
	}
	if got, want := skippedCount.Load(), int64(1); got != want {
		t.Errorf("count(OnCopySkipped()) = %d, want %d", got, want)
	}
	if got := findSuccessorsCount.Load(); got != 0 {
		t.Errorf("count(FindSuccessors()) = %d, want 0", got)
	}
}

// TestCopyGraph_TraverseExisting verifies that an existing manifest is not
// pushed again while missing content under it is copied, and that
// OnCopySkipped is invoked after its successors have been visited.
func TestCopyGraph_TraverseExisting(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	dst := cas.NewMemory()

	// graph: index -> manifest -> config + layer
	configContent := []byte("config")
	layerContent := []byte("layer")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(configContent),
		Size:      int64(len(configContent)),
	}
	layerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes(layerContent),
		Size:      int64(len(layerContent)),
	}
	manifestJSON, err := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	indexJSON, err := json.Marshal(ocispec.Index{
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{manifestDesc},
	})
	if err != nil {
		t.Fatal(err)
	}
	indexDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageIndex,
		Digest:    digest.FromBytes(indexJSON),
		Size:      int64(len(indexJSON)),
	}

	for _, item := range []struct {
		desc    ocispec.Descriptor
		content []byte
	}{
		{configDesc, configContent},
		{layerDesc, layerContent},
		{manifestDesc, manifestJSON},
		{indexDesc, indexJSON},
	} {
		if err := src.Push(ctx, item.desc, bytes.NewReader(item.content)); err != nil {
			t.Fatal(err)
		}
	}

	// The index, its child manifest and the layer blob exist in the
	// destination, but the manifest's config blob does not.
	for _, item := range []struct {
		desc    ocispec.Descriptor
		content []byte
	}{
		{layerDesc, layerContent},
		{manifestDesc, manifestJSON},
		{indexDesc, indexJSON},
	} {
		if err := dst.Push(ctx, item.desc, bytes.NewReader(item.content)); err != nil {
			t.Fatal(err)
		}
	}

	var skippedMu sync.Mutex
	var skipped []ocispec.Descriptor
	dstTracker := &storageTracker{Storage: dst}
	opts := oras.CopyGraphOptions{
		TraverseExisting: true,
		OnCopySkipped: func(_ context.Context, desc ocispec.Descriptor) error {
			skippedMu.Lock()
			defer skippedMu.Unlock()
			skipped = append(skipped, desc)
			return nil
		},
	}
	if err := oras.CopyGraph(ctx, src, dstTracker, indexDesc, opts); err != nil {
		t.Fatalf("CopyGraph() error = %v", err)
	}

	// Only the missing config blob is pushed; the existing index and manifest
	// are not pushed again.
	if got, want := dstTracker.push, int64(1); got != want {
		t.Errorf("count(dst.Push()) = %d, want %d", got, want)
	}
	if exists, err := dst.Exists(ctx, configDesc); err != nil || !exists {
		t.Errorf("dst.Exists(config) = %v, %v; want true, nil", exists, err)
	}
	// OnCopySkipped fires for the existing index, its child manifest and the
	// existing layer blob.
	skippedMu.Lock()
	gotSkipped := append([]ocispec.Descriptor(nil), skipped...)
	skippedMu.Unlock()
	if len(gotSkipped) != 3 {
		t.Fatalf("OnCopySkipped called %d times, want 3: %v", len(gotSkipped), gotSkipped)
	}
	skippedDigests := make(map[digest.Digest]bool, len(gotSkipped))
	for _, desc := range gotSkipped {
		skippedDigests[desc.Digest] = true
	}
	for _, want := range []ocispec.Descriptor{indexDesc, manifestDesc, layerDesc} {
		if !skippedDigests[want.Digest] {
			t.Errorf("OnCopySkipped was not called for %s", want.Digest)
		}
	}
	// The child manifest is visited before its parent index is reported
	// skipped, so the index comes last.
	if !content.Equal(gotSkipped[len(gotSkipped)-1], indexDesc) {
		t.Errorf("last OnCopySkipped = %v, want index %v", gotSkipped[len(gotSkipped)-1], indexDesc)
	}

	// Everything exists: nothing is pushed again.
	dstTracker = &storageTracker{Storage: dst}
	if err := oras.CopyGraph(ctx, src, dstTracker, indexDesc, opts); err != nil {
		t.Fatalf("CopyGraph() error = %v", err)
	}
	if got := dstTracker.push; got != 0 {
		t.Errorf("count(dst.Push()) = %d, want 0", got)
	}
}

// TestCopyGraph_TraverseExisting_DefaultUnchanged verifies that with
// TraverseExisting unset, an existing manifest still prunes its sub-DAG.
func TestCopyGraph_TraverseExisting_DefaultUnchanged(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	dst := cas.NewMemory()

	layerContent := []byte("layer")
	layerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes(layerContent),
		Size:      int64(len(layerContent)),
	}
	configContent := []byte("config")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(configContent),
		Size:      int64(len(configContent)),
	}
	manifestJSON, err := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	for _, item := range []struct {
		desc    ocispec.Descriptor
		content []byte
	}{
		{layerDesc, layerContent},
		{configDesc, configContent},
		{manifestDesc, manifestJSON},
	} {
		if err := src.Push(ctx, item.desc, bytes.NewReader(item.content)); err != nil {
			t.Fatal(err)
		}
	}
	// The manifest exists but its blobs do not.
	if err := dst.Push(ctx, manifestDesc, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal(err)
	}

	dstTracker := &storageTracker{Storage: dst}
	if err := oras.CopyGraph(ctx, src, dstTracker, manifestDesc, oras.CopyGraphOptions{}); err != nil {
		t.Fatalf("CopyGraph() error = %v", err)
	}
	if got := dstTracker.push; got != 0 {
		t.Errorf("count(dst.Push()) = %d, want 0", got)
	}
	if exists, err := dst.Exists(ctx, configDesc); err != nil || exists {
		t.Errorf("dst.Exists(config) = %v, %v; want false, nil", exists, err)
	}
}

// TestCopy_TraverseExisting_TagsRootAfterRepair verifies that Copy with an
// existing root tags it only after missing children have been copied.
func TestCopy_TraverseExisting_TagsRootAfterRepair(t *testing.T) {
	ctx := context.Background()
	src := memory.New()
	dst := memory.New()

	layerContent := []byte("layer")
	layerDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    digest.FromBytes(layerContent),
		Size:      int64(len(layerContent)),
	}
	configContent := []byte("config")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(configContent),
		Size:      int64(len(configContent)),
	}
	manifestJSON, err := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	for _, item := range []struct {
		desc    ocispec.Descriptor
		content []byte
	}{
		{layerDesc, layerContent},
		{configDesc, configContent},
		{root, manifestJSON},
	} {
		if err := src.Push(ctx, item.desc, bytes.NewReader(item.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.Tag(ctx, root, "src"); err != nil {
		t.Fatal(err)
	}
	// The root manifest exists in the destination without a tag, and its
	// blobs are missing.
	if err := dst.Push(ctx, root, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal(err)
	}

	// OnCopySkipped must observe the repaired sub-DAG, i.e. the blobs already
	// present in the destination, because the tag is derived from it.
	var sawRepaired bool
	var tagStatus int
	copyOpts := oras.CopyOptions{
		CopyGraphOptions: oras.CopyGraphOptions{
			TraverseExisting: true,
			OnCopySkipped: func(ctx context.Context, desc ocispec.Descriptor) error {
				if !content.Equal(desc, root) {
					return nil
				}
				for _, child := range []ocispec.Descriptor{configDesc, layerDesc} {
					exists, err := dst.Exists(ctx, child)
					if err != nil {
						return err
					}
					if !exists {
						return nil
					}
				}
				sawRepaired = true
				if _, err := dst.Resolve(ctx, "dst"); err == nil {
					tagStatus = 1
				}
				return nil
			},
		},
	}
	gotDesc, err := oras.Copy(ctx, src, "src", dst, "dst", copyOpts)
	if err != nil {
		t.Fatalf("Copy() error = %v", err)
	}
	if !content.Equal(gotDesc, root) {
		t.Errorf("Copy() = %v, want %v", gotDesc, root)
	}
	if !sawRepaired {
		t.Error("OnCopySkipped for root did not observe the repaired sub-DAG")
	}
	if tagStatus != 0 {
		t.Error("destination tag was applied before OnCopySkipped for the existing root")
	}
	gotTagged, err := dst.Resolve(ctx, "dst")
	if err != nil {
		t.Fatalf("dst.Resolve() error = %v", err)
	}
	if !content.Equal(gotTagged, root) {
		t.Errorf("dst.Resolve() = %v, want %v", gotTagged, root)
	}
	for _, child := range []ocispec.Descriptor{configDesc, layerDesc} {
		exists, err := dst.Exists(ctx, child)
		if err != nil || !exists {
			t.Errorf("dst.Exists(%v) = %v, %v; want true, nil", child.Digest, exists, err)
		}
	}
}

// TestCopyGraph_ColdPushRequestCount counts the requests a cold copy of a
// 52-node artifact (50 layers, a config and a manifest) sends to an empty
// registry, with and without the opt-in request savers. It copies one node at
// a time so the counts do not depend on scheduling.
func TestCopyGraph_ColdPushRequestCount(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	var layers []ocispec.Descriptor
	for i := range 50 {
		blob := fmt.Appendf(nil, "layer %d", i)
		desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.FromBytes(blob), Size: int64(len(blob))}
		if err := src.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
			t.Fatal(err)
		}
		layers = append(layers, desc)
	}
	configBlob := []byte("{}")
	config := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: digest.FromBytes(configBlob), Size: int64(len(configBlob))}
	if err := src.Push(ctx, config, bytes.NewReader(configBlob)); err != nil {
		t.Fatal(err)
	}
	manifestBlob, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    layers,
	})
	if err != nil {
		t.Fatal(err)
	}
	root := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromBytes(manifestBlob), Size: int64(len(manifestBlob))}
	if err := src.Push(ctx, root, bytes.NewReader(manifestBlob)); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name            string
		singleRequest   bool
		skipExistCheck  bool
		postStatus      int // answer to a POST carrying ?digest=, 201 if zero
		want            int64
		wantDigestPosts int64
	}{
		{name: "default", want: 155},
		{name: "single request push", singleRequest: true, want: 104, wantDigestPosts: 51},
		{name: "skip exists check", skipExistCheck: true, want: 104},
		{name: "both", singleRequest: true, skipExistCheck: true, want: 53, wantDigestPosts: 51},
		// a registry that ignores ?digest= turns the first POST into the
		// upload session, so only one blob body is sent twice
		{name: "registry ignores digest", singleRequest: true, postStatus: http.StatusAccepted, want: 155, wantDigestPosts: 1},
		// a registry that rejects ?digest= costs one extra request in total
		{name: "registry rejects digest", singleRequest: true, postStatus: http.StatusMethodNotAllowed, want: 156, wantDigestPosts: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests, digestPosts atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch {
				case r.Method == http.MethodHead:
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodPost && r.URL.Query().Has("digest"):
					digestPosts.Add(1)
					switch tt.postStatus {
					case 0:
						w.WriteHeader(http.StatusCreated)
					case http.StatusAccepted:
						w.Header().Set("Location", r.URL.Path+"session")
						w.WriteHeader(http.StatusAccepted)
					default:
						w.WriteHeader(tt.postStatus)
					}
				case r.Method == http.MethodPost:
					w.Header().Set("Location", r.URL.Path+"session")
					w.WriteHeader(http.StatusAccepted)
				case r.Method == http.MethodPut:
					w.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected access: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer ts.Close()
			uri, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := remote.NewRepository(uri.Host + "/test")
			if err != nil {
				t.Fatal(err)
			}
			repo.Registry.PlainHTTP = true
			repo.Registry.Client = &auth.Client{Client: ts.Client()}
			opts := oras.CopyGraphOptions{Concurrency: 1}
			if tt.singleRequest {
				repo.SingleRequestPushThreshold = 1 << 20
			}
			if tt.skipExistCheck {
				opts.SkipExistsCheckBelowSize = 1 << 20
			}

			if err := oras.CopyGraph(ctx, src, repo, root, opts); err != nil {
				t.Fatal(err)
			}
			if got := requests.Load(); got != tt.want {
				t.Errorf("requests = %d, want %d", got, tt.want)
			}
			if got := digestPosts.Load(); got != tt.wantDigestPosts {
				t.Errorf("POST ?digest= requests = %d, want %d", got, tt.wantDigestPosts)
			}
		})
	}
}

func TestCopyGraph_PartialCopy(t *testing.T) {
	src := cas.NewMemory()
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
	contents := dst.Map()
	if got, want := len(contents), len(blobs[:4]); got != want {
		t.Fatalf("len(dst) = %v, wantErr %v", got, want)
	}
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
	contents = dst.Map()
	if got, want := len(contents), len(blobs); got != want {
		t.Errorf("len(dst) = %v, wantErr %v", got, want)
	}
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

func TestCopy_WithOptions(t *testing.T) {
	src := memory.New()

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
	appendManifest := func(arc, os string, mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
			Platform: &ocispec.Platform{
				Architecture: arc,
				OS:           os,
			},
		})
	}
	generateManifest := func(arc, os string, config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendManifest(arc, os, ocispec.MediaTypeImageManifest, manifestJSON)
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

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config"))           // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))               // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))               // Blob 2
	generateManifest("test-arc-1", "test-os-1", descs[0], descs[1:3]...) // Blob 3
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))             // Blob 4
	generateManifest("test-arc-2", "test-os-2", descs[0], descs[4])      // Blob 5
	generateIndex(descs[3], descs[5])                                    // Blob 6

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[6]
	ref := "foobar"
	err := src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	// test copy with media type filter
	dst := memory.New()
	opts := oras.DefaultCopyOptions
	opts.MapRoot = func(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor) (ocispec.Descriptor, error) {
		if root.MediaType == ocispec.MediaTypeImageIndex {
			return root, nil
		} else {
			return ocispec.Descriptor{}, errdef.ErrNotFound
		}
	}
	gotDesc, err := oras.Copy(ctx, src, ref, dst, "", opts)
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

	// test copy with platform filter and hooks
	dst = memory.New()
	preCopyCount := int64(0)
	postCopyCount := int64(0)
	opts = oras.CopyOptions{
		MapRoot: func(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor) (ocispec.Descriptor, error) {
			manifests, err := content.Successors(ctx, src, root)
			if err != nil {
				return ocispec.Descriptor{}, errdef.ErrNotFound
			}

			// platform filter
			for _, m := range manifests {
				if m.Platform.Architecture == "test-arc-2" && m.Platform.OS == "test-os-2" {
					return m, nil
				}
			}
			return ocispec.Descriptor{}, errdef.ErrNotFound
		},
		CopyGraphOptions: oras.CopyGraphOptions{
			PreCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
				atomic.AddInt64(&preCopyCount, 1)
				return nil
			},
			PostCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
				atomic.AddInt64(&postCopyCount, 1)
				return nil
			},
		},
	}
	wantDesc := descs[5]
	gotDesc, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("Copy() = %v, want %v", gotDesc, wantDesc)
	}

	// verify contents
	for i, desc := range append([]ocispec.Descriptor{descs[0]}, descs[4:6]...) {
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
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, wantDesc)
	}

	// verify API counts
	if got, want := preCopyCount, int64(3); got != want {
		t.Errorf("count(PreCopy()) = %v, want %v", got, want)
	}
	if got, want := postCopyCount, int64(3); got != want {
		t.Errorf("count(PostCopy()) = %v, want %v", got, want)
	}

	// test copy with root filter, but no matching node can be found
	dst = memory.New()
	opts = oras.CopyOptions{
		MapRoot: func(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor) (ocispec.Descriptor, error) {
			if root.MediaType == "test" {
				return root, nil
			} else {
				return ocispec.Descriptor{}, errdef.ErrNotFound
			}
		},
		CopyGraphOptions: oras.DefaultCopyGraphOptions,
	}

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Fatalf("Copy() error = %v, wantErr %v", err, errdef.ErrNotFound)
	}

	// test copy with MaxMetadataBytes = 1
	dst = memory.New()
	opts = oras.CopyOptions{
		CopyGraphOptions: oras.CopyGraphOptions{
			MaxMetadataBytes: 1,
		},
	}
	if _, err := oras.Copy(ctx, src, ref, dst, "", opts); !errors.Is(err, errdef.ErrSizeExceedsLimit) {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, errdef.ErrSizeExceedsLimit)
	}
}

func TestCopy_WithTargetPlatformOptions(t *testing.T) {
	src := memory.New()
	arc_1 := "test-arc-1"
	os_1 := "test-os-1"
	variant_1 := "v1"
	arc_2 := "test-arc-2"
	os_2 := "test-os-2"
	variant_2 := "v2"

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
	appendManifest := func(arc, os, variant string, mediaType string, blob []byte) {
		blobs = append(blobs, blob)
		descs = append(descs, ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
			Platform: &ocispec.Platform{
				Architecture: arc,
				OS:           os,
				Variant:      variant,
			},
		})
	}
	generateManifest := func(arc, os, variant string, config ocispec.Descriptor, layers ...ocispec.Descriptor) {
		manifest := ocispec.Manifest{
			Config: config,
			Layers: layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendManifest(arc, os, variant, ocispec.MediaTypeImageManifest, manifestJSON)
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

	appendBlob(ocispec.MediaTypeImageConfig, []byte(`{"mediaType":"application/vnd.oci.image.config.v1+json",
"created":"2022-07-29T08:13:55Z",
"author":"test author",
"architecture":"test-arc-1",
"os":"test-os-1",
"variant":"v1"}`)) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))            // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))            // Blob 2
	generateManifest(arc_1, os_1, variant_1, descs[0], descs[1:3]...) // Blob 3
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello1"))         // Blob 4
	generateManifest(arc_2, os_2, variant_1, descs[0], descs[4])      // Blob 5
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello2"))         // Blob 6
	generateManifest(arc_1, os_1, variant_2, descs[0], descs[6])      // Blob 7
	generateIndex(descs[3], descs[5], descs[7])                       // Blob 8

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[8]
	ref := "foobar"
	err := src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	// test copy with platform filter for the image index
	dst := memory.New()
	opts := oras.CopyOptions{}
	targetPlatform := ocispec.Platform{
		Architecture: arc_2,
		OS:           os_2,
	}
	opts.WithTargetPlatform(&targetPlatform)
	wantDesc := descs[5]
	gotDesc, err := oras.Copy(ctx, src, ref, dst, "", opts)
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("Copy() = %v, want %v", gotDesc, wantDesc)
	}

	// verify contents
	for i, desc := range append([]ocispec.Descriptor{descs[0]}, descs[4:6]...) {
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
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, wantDesc)
	}

	// test copy with platform filter for the image index, and multiple
	// manifests match the required platform. Should return the first matching
	// entry.
	dst = memory.New()
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_1,
	}
	opts = oras.CopyOptions{}
	opts.WithTargetPlatform(&targetPlatform)
	wantDesc = descs[3]
	gotDesc, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("Copy() = %v, want %v", gotDesc, wantDesc)
	}

	// verify contents
	for i, desc := range append([]ocispec.Descriptor{descs[0]}, descs[1:3]...) {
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
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, wantDesc)
	}

	// test copy with platform filter and existing MapRoot func for the image
	// index, but there is no matching node. Should return not found error.
	dst = memory.New()
	opts = oras.CopyOptions{
		MapRoot: func(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor) (ocispec.Descriptor, error) {
			if root.MediaType == ocispec.MediaTypeImageIndex {
				return root, nil
			} else {
				return ocispec.Descriptor{}, errdef.ErrNotFound
			}
		},
	}
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_2,
	}
	opts.WithTargetPlatform(&targetPlatform)

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if wantErr := errdef.ErrNotFound; !errors.Is(err, wantErr) {
		t.Errorf("Copy() error = %v, wantErr %v", err, wantErr)
	}

	// test copy with platform filter for the manifest
	dst = memory.New()
	opts = oras.CopyOptions{}
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_1,
	}
	opts.WithTargetPlatform(&targetPlatform)

	root = descs[7]
	err = src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	wantDesc = descs[7]
	gotDesc, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("Copy() = %v, want %v", gotDesc, wantDesc)
	}

	// verify contents
	for i, desc := range append([]ocispec.Descriptor{descs[0]}, descs[6]) {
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
	if !reflect.DeepEqual(gotDesc, wantDesc) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, wantDesc)
	}

	// test copy with platform filter for the manifest, but there is no matching
	// node. Should return not found error.
	dst = memory.New()
	opts = oras.CopyOptions{}
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_1,
		Variant:      variant_2,
	}
	opts.WithTargetPlatform(&targetPlatform)

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if wantErr := errdef.ErrNotFound; !errors.Is(err, wantErr) {
		t.Errorf("Copy() error = %v, wantErr %v", err, wantErr)
	}

	// test copy with platform filter, but the node's media type is not
	// supported. Should return unsupported error
	dst = memory.New()
	opts = oras.CopyOptions{}
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_1,
	}
	opts.WithTargetPlatform(&targetPlatform)

	root = descs[1]
	err = src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if !errors.Is(err, errdef.ErrUnsupported) {
		t.Fatalf("Copy() error = %v, wantErr %v", err, errdef.ErrUnsupported)
	}

	// generate incorrect test content
	blobs = nil
	descs = nil
	appendBlob(docker.MediaTypeConfig, []byte(`{"mediaType":"application/vnd.oci.image.config.v1+json",
"created":"2022-07-29T08:13:55Z",
"author":"test author 1",
"architecture":"test-arc-1",
"os":"test-os-1",
"variant":"v1"}`)) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo1"))      // Blob 1
	generateManifest(arc_1, os_1, variant_1, descs[0], descs[1]) // Blob 2
	generateIndex(descs[2])                                      // Blob 3

	ctx = context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	dst = memory.New()
	opts = oras.CopyOptions{}
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_1,
	}
	opts.WithTargetPlatform(&targetPlatform)

	// test copy with platform filter for the manifest, but the manifest is
	// invalid by having docker mediaType config in the manifest and oci
	// mediaType in the image config. Should return error.
	root = descs[2]
	err = src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if wantErr := errdef.ErrUnsupported; !errors.Is(err, wantErr) {
		t.Errorf("Copy() error = %v, wantErr %v", err, wantErr)
	}

	// generate test content with null config blob
	blobs = nil
	descs = nil
	appendBlob(ocispec.MediaTypeImageConfig, []byte("null"))     // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo2"))      // Blob 1
	generateManifest(arc_1, os_1, variant_1, descs[0], descs[1]) // Blob 2
	generateIndex(descs[2])                                      // Blob 3

	ctx = context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	dst = memory.New()
	opts = oras.CopyOptions{}
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_1,
	}
	opts.WithTargetPlatform(&targetPlatform)

	// test copy with platform filter for the manifest with null config blob
	// should return not found error
	root = descs[2]
	err = src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if wantErr := errdef.ErrNotFound; !errors.Is(err, wantErr) {
		t.Errorf("Copy() error = %v, wantErr %v", err, wantErr)
	}

	// generate test content with empty config blob
	blobs = nil
	descs = nil
	appendBlob(ocispec.MediaTypeImageConfig, []byte(""))         // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo3"))      // Blob 1
	generateManifest(arc_1, os_1, variant_1, descs[0], descs[1]) // Blob 2
	generateIndex(descs[2])                                      // Blob 3

	ctx = context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	dst = memory.New()
	opts = oras.CopyOptions{}
	targetPlatform = ocispec.Platform{
		Architecture: arc_1,
		OS:           os_1,
	}
	opts.WithTargetPlatform(&targetPlatform)

	// test copy with platform filter for the manifest with empty config blob
	// should return not found error
	root = descs[2]
	err = src.Tag(ctx, root, ref)
	if err != nil {
		t.Fatal("fail to tag root node", err)
	}

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if wantErr := errdef.ErrNotFound; !errors.Is(err, wantErr) {
		t.Errorf("Copy() error = %v, wantErr %v", err, wantErr)
	}

	// test copy with no platform filter and nil opts.MapRoot
	// opts.MapRoot should be nil
	opts = oras.CopyOptions{}
	opts.WithTargetPlatform(nil)
	if opts.MapRoot != nil {
		t.Fatal("opts.MapRoot not equal to nil when platform is not provided")
	}

	// test copy with no platform filter and custom opts.MapRoot
	// should return ErrNotFound
	opts = oras.CopyOptions{
		MapRoot: func(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor) (ocispec.Descriptor, error) {
			if root.MediaType == "test" {
				return root, nil
			} else {
				return ocispec.Descriptor{}, errdef.ErrNotFound
			}
		},
		CopyGraphOptions: oras.DefaultCopyGraphOptions,
	}
	opts.WithTargetPlatform(nil)

	_, err = oras.Copy(ctx, src, ref, dst, "", opts)
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Fatalf("Copy() error = %v, wantErr %v", err, errdef.ErrNotFound)
	}
}

func TestCopy_RestoreDuplicates(t *testing.T) {
	src := memory.New()
	temp := t.TempDir()
	dst, err := file.New(temp)
	if err != nil {
		t.Fatal("file.New() error =", err)
	}
	defer dst.Close()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte, title string) {
		blobs = append(blobs, blob)
		desc := ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		if title != "" {
			desc.Annotations = map[string]string{
				ocispec.AnnotationTitle: title,
			}
		}
		descs = append(descs, desc)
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
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON, "")
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("{}"), "") // Blob 0
	// 2 blobs with same content
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"), "foo.txt") // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"), "bar.txt") // Blob 2
	generateManifest(descs[0], descs[1:3]...)                           // Blob 3

	ctx := context.Background()
	for i := range blobs {
		exists, err := src.Exists(ctx, descs[i])
		if err != nil {
			t.Fatalf("failed to check existence in src: %d: %v", i, err)
		}
		if exists {
			continue
		}
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[3]
	ref := "latest"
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

func TestCopy_DiscardDuplicates(t *testing.T) {
	src := memory.New()
	temp := t.TempDir()
	dst, err := file.New(temp)
	if err != nil {
		t.Fatal("file.New() error =", err)
	}
	dst.ForceCAS = true
	defer dst.Close()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte, title string) {
		blobs = append(blobs, blob)
		desc := ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		if title != "" {
			desc.Annotations = map[string]string{
				ocispec.AnnotationTitle: title,
			}
		}
		descs = append(descs, desc)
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
		appendBlob(ocispec.MediaTypeImageManifest, manifestJSON, "")
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("{}"), "") // Blob 0
	// 2 blobs with same content
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"), "foo.txt") // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"), "bar.txt") // Blob 2
	generateManifest(descs[0], descs[1:3]...)                           // Blob 3

	ctx := context.Background()
	for i := range blobs {
		exists, err := src.Exists(ctx, descs[i])
		if err != nil {
			t.Fatalf("failed to check existence in src: %d: %v", i, err)
		}
		if exists {
			continue
		}
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[3]
	ref := "latest"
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

	// verify only one of foo.txt and bar.txt exists
	fooExists, err := dst.Exists(ctx, descs[1])
	if err != nil {
		t.Fatalf("dst.Exists(foo) error = %v", err)
	}
	barExists, err := dst.Exists(ctx, descs[2])
	if err != nil {
		t.Fatalf("dst.Exists(bar) error = %v", err)
	}
	if fooExists == barExists {
		t.Error("Only one of foo.txt and bar.txt should exist")
	}
}

func TestCopyGraph_WithOptions(t *testing.T) {
	src := cas.NewMemory()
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
	opts := oras.DefaultCopyGraphOptions
	opts.FindSuccessors = func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		successors, err := content.Successors(ctx, fetcher, desc)
		if err != nil {
			return nil, err
		}
		// filter media type
		var filtered []ocispec.Descriptor
		for _, s := range successors {
			if s.MediaType != ocispec.MediaTypeImageConfig {
				filtered = append(filtered, s)
			}
		}
		return filtered, nil
	}
	if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}
	// verify contents
	contents := dst.Map()
	if got, want := len(contents), len(blobs[1:4]); got != want {
		t.Fatalf("len(dst) = %v, wantErr %v", got, want)
	}
	for i := 1; i < 4; i++ {
		got, err := content.FetchAll(ctx, dst, descs[i])
		if err != nil {
			t.Fatalf("content[%d] error = %v, wantErr %v", i, err, false)
		}
		if want := blobs[i]; !bytes.Equal(got, want) {
			t.Fatalf("content[%d] = %v, want %v", i, got, want)
		}
	}

	// test successor descriptors not obtained from src
	root = descs[3]
	opts = oras.DefaultCopyGraphOptions
	opts.FindSuccessors = func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if content.Equal(desc, root) {
			return descs[1:3], nil
		}
		return content.Successors(ctx, fetcher, desc)
	}
	if err := oras.CopyGraph(ctx, src, cas.NewMemory(), root, opts); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// test partial copy
	var preCopyCount int64
	var postCopyCount int64
	var skippedCount int64
	opts = oras.CopyGraphOptions{
		PreCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
			atomic.AddInt64(&preCopyCount, 1)
			return nil
		},
		PostCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
			atomic.AddInt64(&postCopyCount, 1)
			return nil
		},
		OnCopySkipped: func(ctx context.Context, desc ocispec.Descriptor) error {
			atomic.AddInt64(&skippedCount, 1)
			return nil
		},
	}
	root = descs[len(descs)-1]
	if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// verify contents
	contents = dst.Map()
	if got, want := len(contents), len(blobs); got != want {
		t.Errorf("len(dst) = %v, wantErr %v", got, want)
	}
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
	if got, want := preCopyCount, int64(4); got != want {
		t.Errorf("count(PreCopy()) = %v, want %v", got, want)
	}
	if got, want := postCopyCount, int64(4); got != want {
		t.Errorf("count(PostCopy()) = %v, want %v", got, want)
	}
	if got, want := skippedCount, int64(1); got != want {
		t.Errorf("count(OnCopySkipped()) = %v, want %v", got, want)
	}

	// test CopyGraph with MaxMetadataBytes = 1
	root = descs[6]
	dst = cas.NewMemory()
	opts = oras.CopyGraphOptions{
		MaxMetadataBytes: 1,
	}
	if err := oras.CopyGraph(ctx, src, dst, root, opts); !errors.Is(err, errdef.ErrSizeExceedsLimit) {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, errdef.ErrSizeExceedsLimit)
	}

	t.Run("SkipNode", func(t *testing.T) {
		// test CopyGraph with PreCopy = 1
		root = descs[6]
		dst := &countingStorage{storage: cas.NewMemory()}
		opts = oras.CopyGraphOptions{
			PreCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
				if descs[1].Digest == desc.Digest {
					// blob 1 is handled by us (really this would be a Mount but )
					rc, err := src.Fetch(ctx, desc)
					if err != nil {
						t.Fatalf("Failed to fetch: %v", err)
					}
					defer rc.Close()
					err = dst.storage.Push(ctx, desc, rc) // bypass the counters
					if err != nil {
						t.Fatalf("Failed to fetch: %v", err)
					}
					return oras.SkipNode
				}
				return nil
			},
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}

		if got, expected := dst.numExists.Load(), int64(7); got != expected {
			t.Errorf("count(Exists()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numFetch.Load(), int64(0); got != expected {
			t.Errorf("count(Fetch()) = %d, want %d", got, expected)
		}
		// 7 (exists) - 1 (skipped) = 6 pushes expected
		if got, expected := dst.numPush.Load(), int64(6); got != expected {
			// If we get >=7 then SkipNode did not short circuit the push like it is supposed to do.
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
	})

	t.Run("SkipNode wrapped", func(t *testing.T) {
		// a wrapped SkipNode returned by PreCopy is honoured too
		root = descs[6]
		dst := &countingStorage{storage: cas.NewMemory()}
		opts = oras.CopyGraphOptions{
			PreCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
				if descs[1].Digest == desc.Digest {
					rc, err := src.Fetch(ctx, desc)
					if err != nil {
						t.Fatalf("Failed to fetch: %v", err)
					}
					defer rc.Close()
					if err := dst.storage.Push(ctx, desc, rc); err != nil { // bypass the counters
						t.Fatalf("Failed to push: %v", err)
					}
					return fmt.Errorf("blob handled by caller: %w", oras.SkipNode)
				}
				return nil
			},
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}
		// 7 (exists) - 1 (skipped) = 6 pushes expected
		if got, expected := dst.numPush.Load(), int64(6); got != expected {
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
	})

	t.Run("MountFrom mounted", func(t *testing.T) {
		root = descs[6]
		dst := &countingStorage{storage: cas.NewMemory()}
		var numMount atomic.Int64
		dst.mount = func(ctx context.Context,
			desc ocispec.Descriptor,
			fromRepo string,
			getContent func() (io.ReadCloser, error),
		) error {
			numMount.Add(1)
			if expected := "source"; fromRepo != expected {
				t.Fatalf("fromRepo = %v, want %v", fromRepo, expected)
			}
			rc, err := src.Fetch(ctx, desc)
			if err != nil {
				t.Fatalf("Failed to fetch content: %v", err)
			}
			defer rc.Close()
			err = dst.storage.Push(ctx, desc, rc) // bypass the counters
			if err != nil {
				t.Fatalf("Failed to push content: %v", err)
			}
			return nil
		}
		opts = oras.CopyGraphOptions{}
		var numPreCopy, numPostCopy, numOnMounted, numMountFrom atomic.Int64
		opts.PreCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPreCopy.Add(1)
			return nil
		}
		opts.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPostCopy.Add(1)
			return nil
		}
		opts.OnMounted = func(ctx context.Context, d ocispec.Descriptor) error {
			numOnMounted.Add(1)
			return nil
		}
		opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
			numMountFrom.Add(1)
			return []string{"source"}, nil
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}

		if got, expected := dst.numExists.Load(), int64(7); got != expected {
			t.Errorf("count(Exists()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numFetch.Load(), int64(0); got != expected {
			t.Errorf("count(Fetch()) = %d, want %d", got, expected)
		}
		// 7 (exists) - 1 (skipped) = 6 pushes expected
		if got, expected := dst.numPush.Load(), int64(3); got != expected {
			// If we get >=7 then ErrSkipDesc did not short circuit the push like it is supposed to do.
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
		if got, expected := numMount.Load(), int64(4); got != expected {
			t.Errorf("count(Mount()) = %d, want %d", got, expected)
		}
		if got, expected := numOnMounted.Load(), int64(4); got != expected {
			t.Errorf("count(OnMounted()) = %d, want %d", got, expected)
		}
		if got, expected := numMountFrom.Load(), int64(4); got != expected {
			t.Errorf("count(MountFrom()) = %d, want %d", got, expected)
		}
		if got, expected := numPreCopy.Load(), int64(3); got != expected {
			t.Errorf("count(PreCopy()) = %d, want %d", got, expected)
		}
		if got, expected := numPostCopy.Load(), int64(3); got != expected {
			t.Errorf("count(PostCopy()) = %d, want %d", got, expected)
		}
	})

	t.Run("MountFrom copied", func(t *testing.T) {
		root = descs[6]
		dst := &countingStorage{storage: cas.NewMemory()}
		var numMount atomic.Int64
		dst.mount = func(ctx context.Context,
			desc ocispec.Descriptor,
			fromRepo string,
			getContent func() (io.ReadCloser, error),
		) error {
			numMount.Add(1)
			if expected := "source"; fromRepo != expected {
				t.Fatalf("fromRepo = %v, want %v", fromRepo, expected)
			}

			rc, err := getContent()
			if err != nil {
				t.Fatalf("Failed to fetch content: %v", err)
			}
			defer rc.Close()
			err = dst.storage.Push(ctx, desc, rc) // bypass the counters
			if err != nil {
				t.Fatalf("Failed to push content: %v", err)
			}
			return nil
		}
		opts = oras.CopyGraphOptions{}
		var numPreCopy, numPostCopy, numOnMounted, numMountFrom atomic.Int64
		opts.PreCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPreCopy.Add(1)
			return nil
		}
		opts.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPostCopy.Add(1)
			return nil
		}
		opts.OnMounted = func(ctx context.Context, d ocispec.Descriptor) error {
			numOnMounted.Add(1)
			return nil
		}
		opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
			numMountFrom.Add(1)
			return []string{"source"}, nil
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}

		if got, expected := dst.numExists.Load(), int64(7); got != expected {
			t.Errorf("count(Exists()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numFetch.Load(), int64(0); got != expected {
			t.Errorf("count(Fetch()) = %d, want %d", got, expected)
		}
		// 7 (exists) - 1 (skipped) = 6 pushes expected
		if got, expected := dst.numPush.Load(), int64(3); got != expected {
			// If we get >=7 then ErrSkipDesc did not short circuit the push like it is supposed to do.
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
		if got, expected := numMount.Load(), int64(4); got != expected {
			t.Errorf("count(Mount()) = %d, want %d", got, expected)
		}
		if got, expected := numOnMounted.Load(), int64(0); got != expected {
			t.Errorf("count(OnMounted()) = %d, want %d", got, expected)
		}
		if got, expected := numMountFrom.Load(), int64(4); got != expected {
			t.Errorf("count(MountFrom()) = %d, want %d", got, expected)
		}
		if got, expected := numPreCopy.Load(), int64(7); got != expected {
			t.Errorf("count(PreCopy()) = %d, want %d", got, expected)
		}
		if got, expected := numPostCopy.Load(), int64(7); got != expected {
			t.Errorf("count(PostCopy()) = %d, want %d", got, expected)
		}
	})

	t.Run("MountFrom copied PreCopy", func(t *testing.T) {
		errPreCopy := errors.New("pre-copy failed")
		tests := []struct {
			name    string
			preCopy error
			wantErr error
		}{
			{"SkipNode", oras.SkipNode, nil},
			{"error", errPreCopy, errPreCopy},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				root = descs[6]
				dst := &countingStorage{storage: cas.NewMemory()}
				// like a registry that declines the mount: the content is
				// pushed from getContent, whose error is wrapped
				dst.mount = func(ctx context.Context,
					desc ocispec.Descriptor,
					fromRepo string,
					getContent func() (io.ReadCloser, error),
				) error {
					rc, err := getContent()
					if err != nil {
						return fmt.Errorf("cannot read source blob: %w", err)
					}
					defer rc.Close()
					return dst.storage.Push(ctx, desc, rc) // bypass the counters
				}
				opts = oras.CopyGraphOptions{}
				var numPostCopy, numOnMounted atomic.Int64
				opts.PreCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
					if desc.Digest != descs[1].Digest {
						return nil
					}
					if tt.preCopy == oras.SkipNode {
						// blob 1 is made available in the target by other means
						if err := dst.storage.Push(ctx, desc, bytes.NewReader(blobs[1])); err != nil {
							t.Errorf("Failed to push: %v", err)
						}
					}
					return tt.preCopy
				}
				opts.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
					numPostCopy.Add(1)
					return nil
				}
				opts.OnMounted = func(ctx context.Context, d ocispec.Descriptor) error {
					numOnMounted.Add(1)
					return nil
				}
				opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
					return []string{"source"}, nil
				}
				err := oras.CopyGraph(ctx, src, dst, root, opts)
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("CopyGraph() error = %v, wantErr %v", err, tt.wantErr)
				}
				if tt.wantErr != nil {
					if err != tt.wantErr {
						t.Errorf("CopyGraph() error = %v, want the exact PreCopy error %v", err, tt.wantErr)
					}
					return
				}

				// 7 (nodes) - 1 (skipped) = 6 PostCopy calls expected
				if got, expected := numPostCopy.Load(), int64(6); got != expected {
					t.Errorf("count(PostCopy()) = %d, want %d", got, expected)
				}
				if got, expected := numOnMounted.Load(), int64(0); got != expected {
					t.Errorf("count(OnMounted()) = %d, want %d", got, expected)
				}
			})
		}
	})

	t.Run("MountFrom mounted second try", func(t *testing.T) {
		root = descs[6]
		dst := &countingStorage{storage: cas.NewMemory()}
		var numMount atomic.Int64
		dst.mount = func(ctx context.Context,
			desc ocispec.Descriptor,
			fromRepo string,
			getContent func() (io.ReadCloser, error),
		) error {
			numMount.Add(1)
			switch fromRepo {
			case "source":
				rc, err := src.Fetch(ctx, desc)
				if err != nil {
					t.Fatalf("Failed to fetch content: %v", err)
				}
				defer rc.Close()
				err = dst.storage.Push(ctx, desc, rc) // bypass the counters
				if err != nil {
					t.Fatalf("Failed to push content: %v", err)
				}
				return nil
			case "missing/the/data":
				// simulate a registry mount will fail, so it will request the content to start the copy.
				rc, err := getContent()
				if err != nil {
					return fmt.Errorf("getContent failed: %w", err)
				}
				defer rc.Close()
				err = dst.storage.Push(ctx, desc, rc) // bypass the counters
				if err != nil {
					t.Fatalf("Failed to push content: %v", err)
				}
				return nil
			default:
				t.Fatalf("fromRepo = %v, want either %v or %v", fromRepo, "missing/the/data", "source")
				return nil
			}
		}
		opts = oras.CopyGraphOptions{}
		var numPreCopy, numPostCopy, numOnMounted, numMountFrom atomic.Int64
		opts.PreCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPreCopy.Add(1)
			return nil
		}
		opts.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPostCopy.Add(1)
			return nil
		}
		opts.OnMounted = func(ctx context.Context, d ocispec.Descriptor) error {
			numOnMounted.Add(1)
			return nil
		}
		opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
			numMountFrom.Add(1)
			return []string{"missing/the/data", "source"}, nil
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}

		if got, expected := dst.numExists.Load(), int64(7); got != expected {
			t.Errorf("count(Exists()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numFetch.Load(), int64(0); got != expected {
			t.Errorf("count(Fetch()) = %d, want %d", got, expected)
		}
		// 7 (exists) - 1 (skipped) = 6 pushes expected
		if got, expected := dst.numPush.Load(), int64(3); got != expected {
			// If we get >=7 then ErrSkipDesc did not short circuit the push like it is supposed to do.
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
		if got, expected := numMount.Load(), int64(4*2); got != expected {
			t.Errorf("count(Mount()) = %d, want %d", got, expected)
		}
		if got, expected := numOnMounted.Load(), int64(4); got != expected {
			t.Errorf("count(OnMounted()) = %d, want %d", got, expected)
		}
		if got, expected := numMountFrom.Load(), int64(4); got != expected {
			t.Errorf("count(MountFrom()) = %d, want %d", got, expected)
		}
		if got, expected := numPreCopy.Load(), int64(3); got != expected {
			t.Errorf("count(PreCopy()) = %d, want %d", got, expected)
		}
		if got, expected := numPostCopy.Load(), int64(3); got != expected {
			t.Errorf("count(PostCopy()) = %d, want %d", got, expected)
		}
	})

	t.Run("MountFrom copied dst not a Mounter", func(t *testing.T) {
		root = descs[6]
		dst := cas.NewMemory()
		opts = oras.CopyGraphOptions{}
		var numPreCopy, numPostCopy, numOnMounted, numMountFrom atomic.Int64
		opts.PreCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPreCopy.Add(1)
			return nil
		}
		opts.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPostCopy.Add(1)
			return nil
		}
		opts.OnMounted = func(ctx context.Context, d ocispec.Descriptor) error {
			numOnMounted.Add(1)
			return nil
		}
		opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
			numMountFrom.Add(1)
			return []string{"source"}, nil
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}

		if got, expected := numOnMounted.Load(), int64(0); got != expected {
			t.Errorf("count(OnMounted()) = %d, want %d", got, expected)
		}
		if got, expected := numMountFrom.Load(), int64(0); got != expected {
			t.Errorf("count(MountFrom()) = %d, want %d", got, expected)
		}
		if got, expected := numPreCopy.Load(), int64(7); got != expected {
			t.Errorf("count(PreCopy()) = %d, want %d", got, expected)
		}
		if got, expected := numPostCopy.Load(), int64(7); got != expected {
			t.Errorf("count(PostCopy()) = %d, want %d", got, expected)
		}
	})

	t.Run("MountFrom empty sourceRepositories", func(t *testing.T) {
		root = descs[6]
		dst := &countingStorage{storage: cas.NewMemory()}
		opts = oras.CopyGraphOptions{}
		var numMountFrom atomic.Int64
		opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
			numMountFrom.Add(1)
			return nil, nil
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}

		if got, expected := dst.numExists.Load(), int64(7); got != expected {
			t.Errorf("count(Exists()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numFetch.Load(), int64(0); got != expected {
			t.Errorf("count(Fetch()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numPush.Load(), int64(7); got != expected {
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
		if got, expected := numMountFrom.Load(), int64(4); got != expected {
			t.Errorf("count(MountFrom()) = %d, want %d", got, expected)
		}
	})

	t.Run("MountFrom error", func(t *testing.T) {
		root = descs[3]
		dst := &countingStorage{storage: cas.NewMemory()}
		opts = oras.CopyGraphOptions{
			// to make the run result deterministic, we limit concurrency to 1
			Concurrency: 1,
		}
		var numMountFrom atomic.Int64
		e := errors.New("mountFrom error")
		opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
			numMountFrom.Add(1)
			return nil, e
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); !errors.Is(err, e) {
			t.Fatalf("CopyGraph() error = %v, wantErr %v", err, e)
		}

		if got, expected := dst.numExists.Load(), int64(2); got != expected {
			t.Errorf("count(Exists()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numFetch.Load(), int64(0); got != expected {
			t.Errorf("count(Fetch()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numPush.Load(), int64(0); got != expected {
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
		if got, expected := numMountFrom.Load(), int64(1); got != expected {
			t.Errorf("count(MountFrom()) = %d, want %d", got, expected)
		}
	})

	t.Run("MountFrom OnMounted error", func(t *testing.T) {
		root = descs[3]
		dst := &countingStorage{storage: cas.NewMemory()}
		var numMount atomic.Int64
		dst.mount = func(ctx context.Context,
			desc ocispec.Descriptor,
			fromRepo string,
			getContent func() (io.ReadCloser, error),
		) error {
			numMount.Add(1)
			if expected := "source"; fromRepo != expected {
				t.Fatalf("fromRepo = %v, want %v", fromRepo, expected)
			}
			rc, err := src.Fetch(ctx, desc)
			if err != nil {
				t.Fatalf("Failed to fetch content: %v", err)
			}
			defer rc.Close()
			err = dst.storage.Push(ctx, desc, rc) // bypass the counters
			if err != nil {
				t.Fatalf("Failed to push content: %v", err)
			}
			return nil
		}
		opts = oras.CopyGraphOptions{
			// to make the run result deterministic, we limit concurrency to 1
			Concurrency: 1,
		}
		var numPreCopy, numPostCopy, numOnMounted, numMountFrom atomic.Int64
		opts.PreCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPreCopy.Add(1)
			return nil
		}
		opts.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
			numPostCopy.Add(1)
			return nil
		}
		e := errors.New("onMounted error")
		opts.OnMounted = func(ctx context.Context, d ocispec.Descriptor) error {
			numOnMounted.Add(1)
			return e
		}
		opts.MountFrom = func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
			numMountFrom.Add(1)
			return []string{"source"}, nil
		}
		if err := oras.CopyGraph(ctx, src, dst, root, opts); !errors.Is(err, e) {
			t.Fatalf("CopyGraph() error = %v, wantErr %v", err, e)
		}

		if got, expected := dst.numExists.Load(), int64(2); got != expected {
			t.Errorf("count(Exists()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numFetch.Load(), int64(0); got != expected {
			t.Errorf("count(Fetch()) = %d, want %d", got, expected)
		}
		if got, expected := dst.numPush.Load(), int64(0); got != expected {
			t.Errorf("count(Push()) = %d, want %d", got, expected)
		}
		if got, expected := numMount.Load(), int64(1); got != expected {
			t.Errorf("count(Mount()) = %d, want %d", got, expected)
		}
		if got, expected := numOnMounted.Load(), int64(1); got != expected {
			t.Errorf("count(OnMounted()) = %d, want %d", got, expected)
		}
		if got, expected := numMountFrom.Load(), int64(1); got != expected {
			t.Errorf("count(MountFrom()) = %d, want %d", got, expected)
		}
		if got, expected := numPreCopy.Load(), int64(0); got != expected {
			t.Errorf("count(PreCopy()) = %d, want %d", got, expected)
		}
		if got, expected := numPostCopy.Load(), int64(0); got != expected {
			t.Errorf("count(PostCopy()) = %d, want %d", got, expected)
		}
	})
}

func TestCopyGraph_MountFromRejected(t *testing.T) {
	ctx := context.Background()
	blob := []byte("hello world")
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, blob)
	src := cas.NewMemory()
	if err := src.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("failed to push test content: %v", err)
	}

	tests := []struct {
		name          string
		mountFrom     []string
		uploadStatus  int
		putStatus     int
		wantEvents    []string
		wantErrOp     string
		wantErrOrigin oras.CopyErrorOrigin
		wantErrStatus int
	}{
		{
			name:         "falls back to copy",
			mountFrom:    []string{"denied"},
			uploadStatus: http.StatusAccepted,
			putStatus:    http.StatusCreated,
			wantEvents:   []string{"mount denied", "PreCopy", "upload", "PostCopy"},
		},
		{
			name:         "tries the next repository",
			mountFrom:    []string{"forbidden", "source"},
			uploadStatus: http.StatusAccepted,
			wantEvents:   []string{"mount forbidden", "mount source", "OnMounted"},
		},
		{
			name:          "reports the error of the copy",
			mountFrom:     []string{"denied"},
			uploadStatus:  http.StatusForbidden,
			wantEvents:    []string{"mount denied", "PreCopy"},
			wantErrOp:     "Push",
			wantErrOrigin: oras.CopyErrorOriginDestination,
			wantErrStatus: http.StatusForbidden,
		},
		{
			name:          "does not copy again if the upload of a declined mount is denied",
			mountFrom:     []string{"declined"},
			uploadStatus:  http.StatusAccepted,
			putStatus:     http.StatusForbidden,
			wantEvents:    []string{"mount declined", "PreCopy", "upload"},
			wantErrOp:     "Push",
			wantErrOrigin: oras.CopyErrorOriginDestination,
			wantErrStatus: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				from := r.URL.Query().Get("from")
				switch {
				case r.Method == http.MethodHead:
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodPost && from != "":
					events = append(events, "mount "+from)
					switch from {
					case "denied":
						w.WriteHeader(http.StatusUnauthorized)
					case "forbidden":
						w.WriteHeader(http.StatusForbidden)
					case "declined":
						w.Header().Set("Location", "/v2/test/blobs/uploads/1")
						w.WriteHeader(http.StatusAccepted)
					default:
						w.WriteHeader(http.StatusCreated)
					}
				case r.Method == http.MethodPost:
					w.Header().Set("Location", "/v2/test/blobs/uploads/1")
					w.WriteHeader(tt.uploadStatus)
				case r.Method == http.MethodPut:
					got, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(got, blob) {
						t.Errorf("uploaded content = %q, %v, want %q", got, err, blob)
					}
					events = append(events, "upload")
					w.WriteHeader(tt.putStatus)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer ts.Close()
			dst, err := remote.NewRepository(strings.TrimPrefix(ts.URL, "http://") + "/test")
			if err != nil {
				t.Fatalf("NewRepository() error = %v", err)
			}
			dst.Registry.PlainHTTP = true

			record := func(event string) func(context.Context, ocispec.Descriptor) error {
				return func(context.Context, ocispec.Descriptor) error {
					events = append(events, event)
					return nil
				}
			}
			err = oras.CopyGraph(ctx, src, dst, desc, oras.CopyGraphOptions{
				PreCopy:   record("PreCopy"),
				PostCopy:  record("PostCopy"),
				OnMounted: record("OnMounted"),
				MountFrom: func(context.Context, ocispec.Descriptor) ([]string, error) {
					return tt.mountFrom, nil
				},
			})
			if tt.wantErrStatus == 0 {
				if err != nil {
					t.Fatalf("CopyGraph() error = %v", err)
				}
			} else {
				var copyErr *oras.CopyError
				var errResp *errcode.ErrorResponse
				if !errors.As(err, &copyErr) || copyErr.Op != tt.wantErrOp ||
					copyErr.Origin != tt.wantErrOrigin ||
					!errors.As(err, &errResp) || errResp.StatusCode != tt.wantErrStatus {
					t.Fatalf("CopyGraph() error = %v, want %s error with status %d", err, tt.wantErrOp, tt.wantErrStatus)
				}
			}
			if !reflect.DeepEqual(events, tt.wantEvents) {
				t.Errorf("events = %v, want %v", events, tt.wantEvents)
			}
		})
	}
}

func TestCopyGraph_MountFromSourceFetchError(t *testing.T) {
	ctx := context.Background()
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, []byte("hello world"))
	src := cas.NewMemory() // the blob is absent from the source

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Query().Get("from") != "":
			w.Header().Set("Location", "/v2/test/blobs/uploads/1")
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer ts.Close()
	dst, err := remote.NewRepository(strings.TrimPrefix(ts.URL, "http://") + "/test")
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	dst.Registry.PlainHTTP = true

	err = oras.CopyGraph(ctx, src, dst, desc, oras.CopyGraphOptions{
		MountFrom: func(context.Context, ocispec.Descriptor) ([]string, error) {
			return []string{"declined"}, nil
		},
	})
	var copyErr *oras.CopyError
	if !errors.As(err, &copyErr) {
		t.Fatalf("CopyGraph() error = %v, want *CopyError", err)
	}
	if copyErr.Op != "Fetch" || copyErr.Origin != oras.CopyErrorOriginSource {
		t.Errorf("CopyError = {Op:%q Origin:%v}, want {Op:\"Fetch\" Origin:source}", copyErr.Op, copyErr.Origin)
	}
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("CopyGraph() error = %v, want %v", err, errdef.ErrNotFound)
	}
}

func TestCopyGraph_InvalidSuccessorDescriptor(t *testing.T) {
	ctx := context.Background()
	rootContent := []byte("root")
	root := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, rootContent)

	tests := []struct {
		name      string
		successor ocispec.Descriptor
		reason    string
	}{
		{
			name: "missing manifest size",
			successor: ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageManifest,
				Digest:    digest.FromString("successor"),
			},
			reason: "manifest size must be greater than zero",
		},
		{
			name: "negative size",
			successor: ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageLayer,
				Digest:    digest.FromString("successor"),
				Size:      -1,
			},
			reason: "invalid size -1",
		},
		{
			name: "invalid digest",
			successor: ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageLayer,
				Digest:    "not-a-digest",
				Size:      1,
			},
			reason: "invalid digest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := cas.NewMemory()
			if err := src.Push(ctx, root, bytes.NewReader(rootContent)); err != nil {
				t.Fatal(err)
			}
			opts := oras.CopyGraphOptions{
				FindSuccessors: func(context.Context, content.Fetcher, ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					return []ocispec.Descriptor{tt.successor}, nil
				},
			}

			err := oras.CopyGraph(ctx, src, cas.NewMemory(), root, opts)
			if err == nil {
				t.Fatal("CopyGraph() error = nil, want invalid successor descriptor error")
			}
			want := fmt.Sprintf("failed to perform \"FindSuccessors\" on source for %s: invalid successor descriptor: successor media type: %s; successor size: %d; successor digest: %s",
				root.Digest, tt.successor.MediaType, tt.successor.Size, tt.successor.Digest)
			if got := err.Error(); !strings.Contains(got, want) || !strings.Contains(got, tt.reason) {
				t.Errorf("CopyGraph() error = %q, want it to contain %q and %q", got, want, tt.reason)
			}
		})
	}
}

func TestCopyGraph_ZeroSizeBlobSuccessor(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	dst := cas.NewMemory()
	rootContent := []byte("root")
	root := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, rootContent)
	emptyBlob := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, nil)
	contents := []struct {
		desc ocispec.Descriptor
		blob []byte
	}{
		{root, rootContent},
		{emptyBlob, nil},
	}
	for _, item := range contents {
		if err := src.Push(ctx, item.desc, bytes.NewReader(item.blob)); err != nil {
			t.Fatal(err)
		}
	}
	opts := oras.CopyGraphOptions{
		FindSuccessors: func(_ context.Context, _ content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			if content.Equal(desc, root) {
				return []ocispec.Descriptor{emptyBlob}, nil
			}
			return nil, nil
		},
	}

	if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
		t.Fatalf("CopyGraph() error = %v", err)
	}
	if exists, err := dst.Exists(ctx, emptyBlob); err != nil || !exists {
		t.Errorf("empty blob copied = %v, error = %v; want true, nil", exists, err)
	}
}

// countingStorage counts the calls to its content.Storage methods
type countingStorage struct {
	storage content.Storage
	mount   mountFunc

	numExists, numFetch, numPush atomic.Int64
}

func (cs *countingStorage) Exists(ctx context.Context, target ocispec.Descriptor) (bool, error) {
	cs.numExists.Add(1)
	return cs.storage.Exists(ctx, target)
}

func (cs *countingStorage) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	cs.numFetch.Add(1)
	return cs.storage.Fetch(ctx, target)
}

func (cs *countingStorage) Push(ctx context.Context, target ocispec.Descriptor, r io.Reader) error {
	cs.numPush.Add(1)
	return cs.storage.Push(ctx, target, r)
}

type mountFunc func(context.Context, ocispec.Descriptor, string, func() (io.ReadCloser, error)) error

func (cs *countingStorage) Mount(ctx context.Context,
	desc ocispec.Descriptor,
	fromRepo string,
	getContent func() (io.ReadCloser, error),
) error {
	return cs.mount(ctx, desc, fromRepo, getContent)
}

func TestCopyGraph_WithConcurrencyLimit(t *testing.T) {
	src := cas.NewMemory()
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
			MediaType: ocispec.MediaTypeImageManifest,
			Config:    config,
			Layers:    layers,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(manifest.MediaType, manifestJSON)
	}
	generateArtifact := func(subject *ocispec.Descriptor, artifactType string, blobs ...ocispec.Descriptor) {
		manifest := spec.Artifact{
			MediaType:    spec.MediaTypeArtifactManifest,
			Subject:      subject,
			Blobs:        blobs,
			ArtifactType: artifactType,
		}
		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(manifest.MediaType, manifestJSON)
	}
	generateIndex := func(manifests ...ocispec.Descriptor) {
		index := ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: manifests,
		}
		indexJSON, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		appendBlob(index.MediaType, indexJSON)
	}

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	generateManifest(descs[0], descs[1:3]...)                  // Blob 3
	generateArtifact(&descs[3], "artifact.1")                  // Blob 4
	generateArtifact(&descs[3], "artifact.2")                  // Blob 5
	generateArtifact(&descs[3], "artifact.3")                  // Blob 6
	generateArtifact(&descs[3], "artifact.4")                  // Blob 7
	generateIndex(descs[3:8]...)                               // Blob 8

	ctx := context.Background()
	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// test different concurrency limit
	root := descs[len(descs)-1]
	directSuccessorsNum := 5
	opts := oras.DefaultCopyGraphOptions
	for i := 1; i <= directSuccessorsNum; i++ {
		dst := cas.NewMemory()
		opts.Concurrency = i
		if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
			t.Fatalf("CopyGraph(concurrency: %d) error = %v, wantErr %v", i, err, false)
		}

		// verify contents
		contents := dst.Map()
		if got, want := len(contents), len(blobs); got != want {
			t.Errorf("len(dst) = %v, wantErr %v", got, want)
		}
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
	}
}

func TestCopyGraph_ForeignLayers(t *testing.T) {
	src := cas.NewMemory()
	dst := cas.NewMemory()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		desc := ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		if mediaType == ocispec.MediaTypeImageLayerNonDistributable {
			desc.URLs = append(desc.URLs, "http://127.0.0.1/dummy")
			blob = nil
		}
		descs = append(descs, desc)
		blobs = append(blobs, blob)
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

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config"))               // Blob 0
	appendBlob(ocispec.MediaTypeImageLayerNonDistributable, []byte("hello")) // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))                   // Blob 2
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))                   // Blob 3
	generateManifest(descs[0], descs[1:4]...)                                // Blob 4

	ctx := context.Background()
	for i := range blobs {
		if blobs[i] == nil {
			continue
		}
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
	contents := dst.Map()
	if got, want := len(contents), len(blobs)-1; got != want {
		t.Errorf("len(dst) = %v, wantErr %v", got, want)
	}
	for i := range blobs {
		if blobs[i] == nil {
			continue
		}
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
	if got, want := srcTracker.fetch, int64(len(blobs)-1); got != want {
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
	if got, want := dstTracker.push, int64(len(blobs)-1); got != want {
		t.Errorf("count(dst.Push()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.exists, int64(len(blobs)-1); got != want {
		t.Errorf("count(dst.Exists()) = %v, want %v", got, want)
	}
}

func TestCopyGraph_ForeignLayers_Mixed(t *testing.T) {
	src := cas.NewMemory()
	dst := cas.NewMemory()

	// generate test content
	var blobs [][]byte
	var descs []ocispec.Descriptor
	appendBlob := func(mediaType string, blob []byte) {
		desc := ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		if mediaType == ocispec.MediaTypeImageLayerNonDistributable {
			desc.URLs = append(desc.URLs, "http://127.0.0.1/dummy")
			blob = nil
		}
		descs = append(descs, desc)
		blobs = append(blobs, blob)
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

	appendBlob(ocispec.MediaTypeImageConfig, []byte("config"))               // Blob 0
	appendBlob(ocispec.MediaTypeImageLayerNonDistributable, []byte("hello")) // Blob 1
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))                 // Blob 2
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))                   // Blob 3
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))                   // Blob 4
	generateManifest(descs[0], descs[1:5]...)                                // Blob 5

	ctx := context.Background()
	for i := range blobs {
		if blobs[i] == nil {
			continue
		}
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	// test copy
	srcTracker := &storageTracker{Storage: src}
	dstTracker := &storageTracker{Storage: dst}
	root := descs[len(descs)-1]
	if err := oras.CopyGraph(ctx, srcTracker, dstTracker, root, oras.CopyGraphOptions{
		Concurrency: 1,
	}); err != nil {
		t.Fatalf("CopyGraph() error = %v, wantErr %v", err, false)
	}

	// verify contents
	contents := dst.Map()
	if got, want := len(contents), len(blobs)-1; got != want {
		t.Errorf("len(dst) = %v, wantErr %v", got, want)
	}
	for i := range blobs {
		if blobs[i] == nil {
			continue
		}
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
	if got, want := srcTracker.fetch, int64(len(blobs)-1); got != want {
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
	if got, want := dstTracker.push, int64(len(blobs)-1); got != want {
		t.Errorf("count(dst.Push()) = %v, want %v", got, want)
	}
	if got, want := dstTracker.exists, int64(len(blobs)-1); got != want {
		t.Errorf("count(dst.Exists()) = %v, want %v", got, want)
	}
}

func TestCopy_ReferencePusher(t *testing.T) {
	ctx := context.Background()
	src := memory.New()
	dst := &mockReferencePusher{Target: memory.New()}

	// generate test content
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

	for i := range blobs {
		err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i]))
		if err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[len(descs)-1]
	tag := "latest"
	if err := src.Tag(ctx, root, tag); err != nil {
		t.Fatalf("failed to tag manifest: %v", err)
	}

	// test copying to a reference pusher
	var preCopyCount int64
	var postCopyCount int64
	opts := oras.CopyOptions{
		CopyGraphOptions: oras.CopyGraphOptions{
			PreCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
				atomic.AddInt64(&preCopyCount, 1)
				return nil
			},
			PostCopy: func(ctx context.Context, desc ocispec.Descriptor) error {
				atomic.AddInt64(&postCopyCount, 1)
				return nil
			},
		},
	}
	gotManifestDesc, err := oras.Copy(ctx, src, tag, dst, tag, opts)
	if err != nil {
		t.Fatalf("Copy() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotManifestDesc, root) {
		t.Errorf("Copy() = %v, want %v", gotManifestDesc, root)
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
	gotDesc, err := dst.Resolve(ctx, tag)
	if err != nil {
		t.Fatal("dst.Resolve() error =", err)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("dst.Resolve() = %v, want %v", gotDesc, root)
	}

	// verify API counts
	if got, want := preCopyCount, int64(4); got != want {
		t.Errorf("count(PreCopy()) = %v, want %v", got, want)
	}
	if got, want := postCopyCount, int64(4); got != want {
		t.Errorf("count(PostCopy()) = %v, want %v", got, want)
	}
}

func TestCopy_CopyError(t *testing.T) {
	t.Run("src target is nil", func(t *testing.T) {
		ctx := context.Background()
		dst := memory.New()
		_, err := oras.Copy(ctx, nil, "", dst, "", oras.DefaultCopyOptions)
		if err == nil {
			t.Fatalf("Copy() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("Copy() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Fatalf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
	})

	t.Run("dst target is nil", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		_, err := oras.Copy(ctx, src, "", nil, "", oras.DefaultCopyOptions)
		if err == nil {
			t.Errorf("Copy() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("Copy() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginDestination; copyErr.Origin != want {
			t.Fatalf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
	})

	t.Run("failed to resolve reference", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		dst := memory.New()
		_, err := oras.Copy(ctx, src, "whatever", dst, "", oras.DefaultCopyOptions)
		if err == nil {
			t.Errorf("Copy() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("Copy() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Fatalf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
	})

	t.Run("tag error", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		dst := &badTagger{
			Target: memory.New(),
		}
		srcRef := "test"

		// prepare test content
		manifestDesc, err := oras.PackManifest(ctx, src, oras.PackManifestVersion1_1, "application/test", oras.PackManifestOptions{})
		if err != nil {
			t.Fatalf("failed to pack test content: %v", err)
		}
		if err := src.Tag(ctx, manifestDesc, srcRef); err != nil {
			t.Fatalf("failed to tag test content on src: %v", err)
		}

		// test copy
		_, err = oras.Copy(ctx, src, srcRef, dst, "", oras.DefaultCopyOptions)
		if err == nil {
			t.Errorf("Copy() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("Copy() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginDestination; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if wantErr := errTag; !errors.Is(copyErr.Err, wantErr) {
			t.Errorf("CopyError error = %v, wantErr %v", copyErr.Err, wantErr)
		}
	})

}

// TestCopy_CopyError_Descriptor verifies that a CopyError identifies the
// content that the failing operation was acting on.
func TestCopy_CopyError_Descriptor(t *testing.T) {
	t.Run("exists error", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		manifestDesc, err := oras.PackManifest(ctx, src, oras.PackManifestVersion1_1, "application/test", oras.PackManifestOptions{})
		if err != nil {
			t.Fatalf("failed to pack test content: %v", err)
		}
		dst := &badExister{
			memory.New(),
		}

		err = oras.CopyGraph(ctx, src, dst, manifestDesc, oras.DefaultCopyGraphOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if !reflect.DeepEqual(copyErr.Descriptor, manifestDesc) {
			t.Errorf("CopyError descriptor = %v, want %v", copyErr.Descriptor, manifestDesc)
		}
		want := `failed to perform "Exists" on destination for ` + manifestDesc.Digest.String() + `: ` + errExists.Error()
		if got := copyErr.Error(); got != want {
			t.Errorf("CopyError message = %q, want %q", got, want)
		}
	})

	t.Run("tag error", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		dst := &badTagger{
			Target: memory.New(),
		}
		srcRef := "test"

		manifestDesc, err := oras.PackManifest(ctx, src, oras.PackManifestVersion1_1, "application/test", oras.PackManifestOptions{})
		if err != nil {
			t.Fatalf("failed to pack test content: %v", err)
		}
		if err := src.Tag(ctx, manifestDesc, srcRef); err != nil {
			t.Fatalf("failed to tag test content on src: %v", err)
		}

		_, err = oras.Copy(ctx, src, srcRef, dst, "", oras.DefaultCopyOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("Copy() error is not a CopyError: %v", err)
		}
		if !reflect.DeepEqual(copyErr.Descriptor, manifestDesc) {
			t.Errorf("CopyError descriptor = %v, want %v", copyErr.Descriptor, manifestDesc)
		}
		want := `failed to perform "Tag" on destination for ` + manifestDesc.Digest.String() + `: ` + errTag.Error()
		if got := copyErr.Error(); got != want {
			t.Errorf("CopyError message = %q, want %q", got, want)
		}
	})

	t.Run("nil source target has no descriptor", func(t *testing.T) {
		ctx := context.Background()
		dst := memory.New()

		_, err := oras.Copy(ctx, nil, "", dst, "", oras.DefaultCopyOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("Copy() error is not a CopyError: %v", err)
		}
		if !reflect.DeepEqual(copyErr.Descriptor, ocispec.Descriptor{}) {
			t.Errorf("CopyError descriptor = %v, want zero value", copyErr.Descriptor)
		}
		// the message must be unchanged when no descriptor is available
		want := `failed to perform "Copy" on source: nil source target`
		if got := copyErr.Error(); got != want {
			t.Errorf("CopyError message = %q, want %q", got, want)
		}
	})

	t.Run("map root error retains the pre-map descriptor", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		dst := memory.New()
		srcRef := "test"

		manifestDesc, err := oras.PackManifest(ctx, src, oras.PackManifestVersion1_1, "application/test", oras.PackManifestOptions{})
		if err != nil {
			t.Fatalf("failed to pack test content: %v", err)
		}
		if err := src.Tag(ctx, manifestDesc, srcRef); err != nil {
			t.Fatalf("failed to tag test content on src: %v", err)
		}

		opts := oras.DefaultCopyOptions
		opts.MapRoot = func(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor) (ocispec.Descriptor, error) {
			// MapRoot fails and returns a zero-value descriptor, as real
			// implementations (e.g. platform selection) commonly do.
			return ocispec.Descriptor{}, errdef.ErrNotFound
		}

		_, err = oras.Copy(ctx, src, srcRef, dst, "", opts)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("Copy() error is not a CopyError: %v", err)
		}
		// the CopyError must identify the original (pre-map) root, not the
		// zero-value descriptor MapRoot returned on failure.
		if !reflect.DeepEqual(copyErr.Descriptor, manifestDesc) {
			t.Errorf("CopyError descriptor = %v, want %v", copyErr.Descriptor, manifestDesc)
		}
		if reflect.DeepEqual(copyErr.Descriptor, ocispec.Descriptor{}) {
			t.Errorf("CopyError descriptor is zero value, want the pre-map root descriptor")
		}
	})
}

func TestCopy_TrailingData(t *testing.T) {
	config := []byte("{}")
	configDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeEmptyJSON, config)
	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{},
	})
	if err != nil {
		t.Fatal("failed to marshal manifest:", err)
	}
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest)
	const tag = "v1"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/test/manifests/" + tag, "/v2/test/manifests/" + manifestDesc.Digest.String():
			w.Header().Set("Content-Type", manifestDesc.MediaType)
			w.Header().Set("Docker-Content-Digest", manifestDesc.Digest.String())
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", strconv.FormatInt(manifestDesc.Size, 10))
				return
			}
			// Send one more byte than the manifest has, without a Content-Length
			// that would give it away.
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			if _, err := w.Write(append(bytes.Clone(manifest), '\n')); err != nil {
				t.Errorf("failed to write %q: %v", r.URL, err)
			}
		default:
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	for _, srcRef := range []string{tag, manifestDesc.Digest.String()} {
		t.Run(srcRef, func(t *testing.T) {
			src, err := remote.NewRepository(uri.Host + "/test")
			if err != nil {
				t.Fatalf("NewRepository() error = %v", err)
			}
			src.Registry.PlainHTTP = true
			dst := memory.New()

			_, err = oras.Copy(t.Context(), src, srcRef, dst, "", oras.DefaultCopyOptions)
			if !errors.Is(err, content.ErrTrailingData) {
				t.Errorf("Copy() error = %v, want %v", err, content.ErrTrailingData)
			}
			exists, err := dst.Exists(t.Context(), manifestDesc)
			if err != nil {
				t.Fatal("Exists() error =", err)
			}
			if exists {
				t.Error("Copy() stored a manifest with trailing data")
			}
		})
	}
}

func TestCopyGraph_CopyError(t *testing.T) {
	t.Run("src target is nil", func(t *testing.T) {
		ctx := context.Background()
		dst := memory.New()
		err := oras.CopyGraph(ctx, nil, dst, ocispec.Descriptor{}, oras.DefaultCopyGraphOptions)
		if err == nil {
			t.Fatalf("CopyGraph() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Fatalf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
	})

	t.Run("dst target is nil", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		err := oras.CopyGraph(ctx, src, nil, ocispec.Descriptor{}, oras.DefaultCopyGraphOptions)
		if err == nil {
			t.Fatalf("CopyGraph() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginDestination; copyErr.Origin != want {
			t.Fatalf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
	})

	t.Run("exists error", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		dst := &badExister{
			memory.New(),
		}
		err := oras.CopyGraph(ctx, src, dst, ocispec.Descriptor{}, oras.DefaultCopyGraphOptions)
		if err == nil {
			t.Errorf("CopyGraph() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginDestination; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if wantErr := errExists; !errors.Is(copyErr.Err, wantErr) {
			t.Errorf("CopyGraph() error = %v, wantErr %v", copyErr.Err, wantErr)
		}
	})

	t.Run("fetch error", func(t *testing.T) {
		ctx := context.Background()
		src := &badFetcher{
			memory.New(),
		}
		dst := memory.New()
		err := oras.CopyGraph(ctx, src, dst, ocispec.Descriptor{}, oras.DefaultCopyGraphOptions)
		if err == nil {
			t.Errorf("CopyGraph() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if wantErr := errFetch; !errors.Is(copyErr.Err, wantErr) {
			t.Errorf("CopyGraph() error = %v, wantErr %v", copyErr.Err, wantErr)
		}
	})

	t.Run("push error", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		dst := &badPusher{
			memory.New(),
		}

		// prepare test content
		manifestDesc, err := oras.PackManifest(ctx, src, oras.PackManifestVersion1_1, "application/test", oras.PackManifestOptions{})
		if err != nil {
			t.Fatalf("failed to pack test content: %v", err)
		}

		err = oras.CopyGraph(ctx, src, dst, manifestDesc, oras.DefaultCopyGraphOptions)
		if err == nil {
			t.Errorf("CopyGraph() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginDestination; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if wantErr := errPush; !errors.Is(copyErr.Err, wantErr) {
			t.Errorf("CopyGraph() error = %v, wantErr %v", copyErr.Err, wantErr)
		}
	})

	t.Run("mount fetch error", func(t *testing.T) {
		ctx := context.Background()
		src := &badFetcher{
			memory.New(),
		}
		dst := &testMounter{
			memory.New(),
		}

		opts := oras.CopyGraphOptions{
			MountFrom: func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
				return []string{"source"}, nil
			},
		}
		err := oras.CopyGraph(ctx, src, dst, ocispec.Descriptor{}, opts)
		if err == nil {
			t.Errorf("CopyGraph() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if want := "Fetch"; copyErr.Op != want {
			t.Errorf("CopyError op = %v, want %v", copyErr.Op, want)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if wantErr := errFetch; !errors.Is(copyErr.Err, wantErr) {
			t.Errorf("CopyGraph() error = %v, wantErr %v", copyErr.Err, wantErr)
		}
	})

	t.Run("mount error", func(t *testing.T) {
		ctx := context.Background()
		src := memory.New()
		dst := &badMounter{
			memory.New(),
		}

		// prepare test content
		manifestDesc, err := oras.PackManifest(ctx, src, oras.PackManifestVersion1_1, "application/test", oras.PackManifestOptions{})
		if err != nil {
			t.Fatalf("failed to pack test content: %v", err)
		}

		// test copy graph
		opts := oras.CopyGraphOptions{
			MountFrom: func(ctx context.Context, desc ocispec.Descriptor) ([]string, error) {
				return []string{"source"}, nil
			},
		}
		err = oras.CopyGraph(ctx, src, dst, manifestDesc, opts)
		if err == nil {
			t.Errorf("CopyGraph() error = %v, wantErr %v", err, true)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("CopyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginDestination; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if wantErr := errMount; !errors.Is(copyErr.Err, wantErr) {
			t.Errorf("CopyGraph() error = %v, wantErr %v", copyErr.Err, wantErr)
		}
	})
}

var (
	errExists = errors.New("exists error")
	errPush   = errors.New("push error")
	errFetch  = errors.New("fetch error")
	errTag    = errors.New("tag error")
	errMount  = errors.New("mount error")
)

type badExister struct {
	content.Storage
}

func (be *badExister) Exists(_ context.Context, _ ocispec.Descriptor) (bool, error) {
	return false, errExists
}

type badFetcher struct {
	content.Storage
}

func (bf *badFetcher) Fetch(_ context.Context, _ ocispec.Descriptor) (io.ReadCloser, error) {
	return nil, errFetch
}

type badPusher struct {
	content.Storage
}

func (bp *badPusher) Push(_ context.Context, _ ocispec.Descriptor, _ io.Reader) error {
	return errPush
}

type badTagger struct {
	oras.Target
}

func (bt *badTagger) Tag(_ context.Context, _ ocispec.Descriptor, _ string) error {
	return errTag
}

type testMounter struct {
	oras.Target
}

func (tm *testMounter) Mount(_ context.Context, _ ocispec.Descriptor, _ string, getContent func() (io.ReadCloser, error)) error {
	_, err := getContent()
	if err != nil {
		return err
	}
	return nil
}

type badMounter struct {
	oras.Target
}

func (bm *badMounter) Mount(_ context.Context, _ ocispec.Descriptor, _ string, _ func() (io.ReadCloser, error)) error {
	return errMount
}

// BenchmarkCopyGraph_Shapes copies graphs of the same node count but different
// shapes into an empty in-memory store: a wide one, an index of manifests that
// each have a config and two layers, and a deep one, a chain of indexes.
func BenchmarkCopyGraph_Shapes(b *testing.B) {
	ctx := context.Background()
	for _, manifests := range []int{16, 64} {
		nodes := 1 + manifests*4
		shapes := []struct {
			name string
			// a chain has no siblings to copy in parallel, so the deep shape
			// runs at a single concurrency
			concurrencies []int
			build         func(b *testing.B, store oras.Target) (ocispec.Descriptor, []ocispec.Descriptor)
		}{
			{"wide", []int{1, 3, 10}, func(b *testing.B, store oras.Target) (ocispec.Descriptor, []ocispec.Descriptor) {
				var all, roots []ocispec.Descriptor
				push := func(mediaType string, blob []byte) ocispec.Descriptor {
					desc, err := pushBlob(ctx, mediaType, blob, store)
					if err != nil {
						b.Fatal(err)
					}
					all = append(all, desc)
					return desc
				}
				for i := range manifests {
					name := strconv.Itoa(i)
					config := push(ocispec.MediaTypeImageConfig, []byte("config"+name))
					layer0 := push(ocispec.MediaTypeImageLayer, []byte("layer0-"+name))
					layer1 := push(ocispec.MediaTypeImageLayer, []byte("layer1-"+name))
					manifestJSON, err := generateManifestContent(config, layer0, layer1)
					if err != nil {
						b.Fatal(err)
					}
					roots = append(roots, push(ocispec.MediaTypeImageManifest, manifestJSON))
				}
				root := pushIndex(b, ctx, store, "root", roots...)
				return root, append(all, root)
			}},
			{"deep", []int{1}, func(b *testing.B, store oras.Target) (ocispec.Descriptor, []ocispec.Descriptor) {
				root := pushIndex(b, ctx, store, "0")
				all := []ocispec.Descriptor{root}
				for i := 1; i < nodes; i++ {
					root = pushIndex(b, ctx, store, strconv.Itoa(i), root)
					all = append(all, root)
				}
				return root, all
			}},
		}
		for _, shape := range shapes {
			b.Run(fmt.Sprintf("%s/nodes=%d", shape.name, nodes), func(b *testing.B) {
				src := memory.New()
				root, all := shape.build(b, src)
				for _, concurrency := range shape.concurrencies {
					b.Run("concurrency="+strconv.Itoa(concurrency), func(b *testing.B) {
						opts := oras.CopyGraphOptions{Concurrency: concurrency}
						// every node must reach the destination, or the benchmark
						// measures a partial copy
						dst := memory.New()
						if err := oras.CopyGraph(ctx, src, dst, root, opts); err != nil {
							b.Fatal(err)
						}
						for _, desc := range all {
							if exists, err := dst.Exists(ctx, desc); err != nil || !exists {
								b.Fatalf("node %s was not copied: exists = %v, error = %v", desc.Digest, exists, err)
							}
						}

						b.ReportAllocs()
						for b.Loop() {
							// a fresh destination, since an existing root would be
							// skipped without copying anything
							if err := oras.CopyGraph(ctx, src, memory.New(), root, opts); err != nil {
								b.Fatal(err)
							}
						}
					})
				}
			})
		}
	}
}

// recordingVerifier is a policy.SignedByVerifier that would deny every
// signature check and records the references it is asked to verify, used to
// prove that signature requirements do not gate write operations.
type recordingVerifier struct {
	seen []policy.ImageReference
}

func (v *recordingVerifier) Verify(ctx context.Context, req *policy.PRSignedBy, image policy.ImageReference) (bool, error) {
	v.seen = append(v.seen, image)
	return false, nil
}

func TestCopy_SignedByPolicyDestination(t *testing.T) {
	// A signedBy requirement on the destination scope must not block writes:
	// a manifest cannot be signed before it is stored, because a signature
	// binds to its digest. Reads on the destination still enforce the policy.
	src := memory.New()

	// generate test content: config, layer, manifest tagged "app", and a
	// referrer signature artifact for the manifest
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
	appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
	manifestJSON, err := json.Marshal(ocispec.Manifest{
		Config: descs[0],
		Layers: []ocispec.Descriptor{descs[1]},
	})
	if err != nil {
		t.Fatal(err)
	}
	appendBlob(ocispec.MediaTypeImageManifest, manifestJSON) // Blob 2
	subject := descs[2]
	signatureJSON, err := json.Marshal(ocispec.Manifest{
		Versioned:   specs.Versioned{SchemaVersion: 2},
		MediaType:   ocispec.MediaTypeImageManifest,
		Config:      ocispec.DescriptorEmptyJSON,
		Layers:      []ocispec.Descriptor{},
		Subject:     &subject,
		Annotations: map[string]string{"signature": "awesome-signature"},
	})
	if err != nil {
		t.Fatal(err)
	}
	appendBlob(ocispec.MediaTypeImageManifest, signatureJSON) // Blob 3
	signature := descs[3]
	appendBlob(ocispec.MediaTypeEmptyJSON, ocispec.DescriptorEmptyJSON.Data) // Blob 4 (referrer config)

	ctx := context.Background()
	for i := range blobs {
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}
	if err := src.Tag(ctx, subject, "app"); err != nil {
		t.Fatal("fail to tag subject:", err)
	}
	if err := src.Tag(ctx, signature, "app-signature"); err != nil {
		t.Fatal("fail to tag signature:", err)
	}

	// destination enforcing signedBy on every scope; the verifier would deny
	// any signature check, which must not be consulted for writes
	var manifestPuts []string
	uuid := "4fd53bc9-565d-4527-ab80-3e051ac4880c"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			w.Header().Set("Location", r.URL.Path+uuid)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"+uuid):
			w.Header().Set("Docker-Content-Digest", r.URL.Query().Get("digest"))
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/referrers/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/manifests/"+subject.Digest.Algorithm().String()+"-"+subject.Digest.Encoded()):
			// no referrers index exists yet for the subject
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("failed to read pushed manifest: %v", err)
			}
			manifestPuts = append(manifestPuts, r.URL.Path)
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := remote.NewRepository(uri.Host + "/test")
	if err != nil {
		t.Fatal(err)
	}
	dst.Registry.PlainHTTP = true
	verifier := &recordingVerifier{}
	evaluator, err := policy.NewEvaluator(&policy.Policy{
		Default: policy.PolicyRequirements{
			&policy.PRSignedBy{KeyType: "GPGKeys", KeyPath: "/path/to/key.gpg"},
		},
	}, policy.WithSignedByVerifier(verifier))
	if err != nil {
		t.Fatal(err)
	}
	dst.Registry.Policy = evaluator

	if _, err := oras.Copy(ctx, src, "app", dst, "", oras.CopyOptions{}); err != nil {
		t.Fatalf("Copy() error = %v", err)
	}
	if _, err := oras.Copy(ctx, src, "app-signature", dst, "", oras.CopyOptions{}); err != nil {
		t.Fatalf("Copy() error = %v", err)
	}
	if len(verifier.seen) != 0 {
		t.Errorf("signature checks = %d, want none on write operations", len(verifier.seen))
	}
	if len(manifestPuts) == 0 {
		t.Error("no manifests were pushed to the destination")
	}
}
