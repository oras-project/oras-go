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
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/internal/ioutil"
)

// errSourceRead is returned by the source reader after it has served its
// content, imitating a connection dropped partway through a blob.
var errSourceRead = errors.New("source read failed")

// failAfterReader serves at most remain bytes of r and then fails with err,
// imitating a source connection dropped partway through a blob.
type failAfterReader struct {
	r      io.Reader
	remain int64
	err    error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.remain <= 0 {
		return 0, r.err
	}
	if int64(len(p)) > r.remain {
		p = p[:r.remain]
	}
	n, err := r.r.Read(p)
	r.remain -= int64(n)
	if err == io.EOF && r.remain > 0 {
		return n, r.err
	}
	return n, err
}

func (r *failAfterReader) Close() error { return nil }

// failingFetchStore is a memory store whose Fetch fails on a chosen call for
// one node, imitating a source that drops the connection mid-blob.
type failingFetchStore struct {
	*memory.Store
	mu       sync.Mutex
	failDesc digest.Digest
	failOn   int
	fetches  int
	err      error
}

func (s *failingFetchStore) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	if target.Digest == s.failDesc {
		s.mu.Lock()
		s.fetches++
		fail := s.fetches == s.failOn
		s.mu.Unlock()
		if fail {
			rc, err := s.Store.Fetch(ctx, target)
			if err != nil {
				return nil, err
			}
			return &failAfterReader{r: rc, remain: target.Size - 1, err: s.err}, nil
		}
	}
	return s.Store.Fetch(ctx, target)
}

// pushErrorStore reads all the content and then fails, so the source read
// error is not confused with a destination error.
type pushErrorStore struct {
	*memory.Store
}

func (s *pushErrorStore) Push(ctx context.Context, expected ocispec.Descriptor, r io.Reader) error {
	_, _ = io.Copy(io.Discard, r)
	return errPush
}

// copyingMounter declines a mount and then pushes the content returned by
// getContent, like a registry falling back from mount to upload.
type copyingMounter struct {
	*memory.Store
}

func (m *copyingMounter) Mount(ctx context.Context, desc ocispec.Descriptor, _ string, getContent func() (io.ReadCloser, error)) error {
	rc, err := getContent()
	if err != nil {
		return err
	}
	defer rc.Close()
	return m.Store.Push(ctx, desc, rc)
}

// readingReferencePusher reads the pushed content and returns any read error,
// so that a source read error surfaces as the PushReference error.
type readingReferencePusher struct {
	*memory.Store
}

func (p *readingReferencePusher) PushReference(ctx context.Context, expected ocispec.Descriptor, r io.Reader, reference string) error {
	if _, err := io.ReadAll(r); err != nil {
		return err
	}
	return errPush
}

// recordingPusher records the reader capabilities observed by Push.
type recordingPusher struct {
	*memory.Store
	seekable atomic.Bool
	readerAt atomic.Bool
	inMemory atomic.Bool
}

func (p *recordingPusher) Push(ctx context.Context, expected ocispec.Descriptor, r io.Reader) error {
	if _, ok := r.(io.Seeker); ok {
		p.seekable.Store(true)
	}
	if _, ok := r.(io.ReaderAt); ok {
		p.readerAt.Store(true)
	}
	if _, ok := ioutil.UnwrapNopCloser(r).(*bytes.Reader); ok {
		p.inMemory.Store(true)
	}
	return p.Store.Push(ctx, expected, r)
}

// seekableReaderAtReadCloser is a non-built-in seekable reader, standing in
// for a file or tar layout source.
type seekableReaderAtReadCloser struct {
	*bytes.Reader
}

func (seekableReaderAtReadCloser) Close() error { return nil }

// rewrappingFetchStore replaces the fetched reader with the one returned by
// wrap.
type rewrappingFetchStore struct {
	*memory.Store
	wrap func(io.ReadCloser) io.ReadCloser
}

func (s *rewrappingFetchStore) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	rc, err := s.Store.Fetch(ctx, target)
	if err != nil {
		return nil, err
	}
	return s.wrap(rc), nil
}

// newSourceWithLayer creates a memory store holding a manifest with one layer,
// tagged "v1", whose descriptor is returned alongside the layer descriptor.
func newSourceWithLayer(t *testing.T) (*memory.Store, ocispec.Descriptor, ocispec.Descriptor) {
	t.Helper()
	ctx := context.Background()
	store := memory.New()
	layer := []byte("layer content")
	layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layer)
	if err := store.Push(ctx, layerDesc, bytes.NewReader(layer)); err != nil {
		t.Fatalf("Push(layer) error = %v", err)
	}
	manifestDesc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, "application/test", oras.PackManifestOptions{
		Layers: []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		t.Fatalf("PackManifest() error = %v", err)
	}
	if err := store.Tag(ctx, manifestDesc, "v1"); err != nil {
		t.Fatalf("Tag() error = %v", err)
	}
	return store, manifestDesc, layerDesc
}

func newFailingSource(t *testing.T, failDesc digest.Digest, failOn int) (*failingFetchStore, *memory.Store) {
	t.Helper()
	store, _, _ := newSourceWithLayer(t)
	return &failingFetchStore{
		Store:    store,
		failDesc: failDesc,
		failOn:   failOn,
		err:      errSourceRead,
	}, store
}

func TestCopy_SourceReadErrorOrigin(t *testing.T) {
	ctx := context.Background()

	t.Run("CopyGraph attributes a source read error during Push to the source", func(t *testing.T) {
		_, _, layerDesc := newSourceWithLayer(t)
		src, _ := newFailingSource(t, layerDesc.Digest, 1)
		dst := memory.New()

		err := oras.CopyGraph(ctx, src, dst, mustResolve(t, src, "v1"), oras.DefaultCopyGraphOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("CopyGraph() error = %v, want *CopyError", err)
		}
		if copyErr.Op != "Push" || copyErr.Origin != oras.CopyErrorOriginSource {
			t.Errorf("CopyError = {Op:%q Origin:%v}, want {Op:\"Push\" Origin:source}", copyErr.Op, copyErr.Origin)
		}
		if copyErr.Descriptor.Digest != layerDesc.Digest {
			t.Errorf("CopyError descriptor = %v, want %v", copyErr.Descriptor, layerDesc)
		}
		if !errors.Is(err, errSourceRead) {
			t.Errorf("CopyGraph() error = %v, want %v", err, errSourceRead)
		}
	})

	t.Run("Copy attributes a source read error during PushReference to the source", func(t *testing.T) {
		store, _, _ := newSourceWithLayer(t)
		blob := []byte("blob root")
		blobDesc := content.NewDescriptorFromBytes("application/octet-stream", blob)
		if err := store.Push(ctx, blobDesc, bytes.NewReader(blob)); err != nil {
			t.Fatalf("Push(blob) error = %v", err)
		}
		if err := store.Tag(ctx, blobDesc, "blobref"); err != nil {
			t.Fatalf("Tag(blob) error = %v", err)
		}
		src := &failingFetchStore{Store: store, failDesc: blobDesc.Digest, failOn: 1, err: errSourceRead}
		dst := &referencePusherStore{memory.New()}

		_, err := oras.Copy(ctx, src, "blobref", dst, "blobref", oras.DefaultCopyOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("Copy() error = %v, want *CopyError", err)
		}
		if copyErr.Op != "PushReference" || copyErr.Origin != oras.CopyErrorOriginSource {
			t.Errorf("CopyError = {Op:%q Origin:%v}, want {Op:\"PushReference\" Origin:source}", copyErr.Op, copyErr.Origin)
		}
		if !errors.Is(err, errSourceRead) {
			t.Errorf("Copy() error = %v, want %v", err, errSourceRead)
		}
	})

	t.Run("Copy attributes a source read error during mount fallback to the source", func(t *testing.T) {
		_, _, layerDesc := newSourceWithLayer(t)
		src, _ := newFailingSource(t, layerDesc.Digest, 1)
		dst := &copyingMounter{memory.New()}

		err := oras.CopyGraph(ctx, src, dst, mustResolve(t, src, "v1"), oras.CopyGraphOptions{
			MountFrom: func(context.Context, ocispec.Descriptor) ([]string, error) {
				return []string{"source"}, nil
			},
		})
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("CopyGraph() error = %v, want *CopyError", err)
		}
		if copyErr.Op != "Push" || copyErr.Origin != oras.CopyErrorOriginSource {
			t.Errorf("CopyError = {Op:%q Origin:%v}, want {Op:\"Push\" Origin:source}", copyErr.Op, copyErr.Origin)
		}
		if !errors.Is(err, errSourceRead) {
			t.Errorf("CopyGraph() error = %v, want %v", err, errSourceRead)
		}
	})

	t.Run("ExtendedCopy attributes a source read error during PushReference to the source", func(t *testing.T) {
		store, _, _ := newSourceWithLayer(t)
		blob := []byte("blob root")
		blobDesc := content.NewDescriptorFromBytes("application/octet-stream", blob)
		if err := store.Push(ctx, blobDesc, bytes.NewReader(blob)); err != nil {
			t.Fatalf("Push(blob) error = %v", err)
		}
		if err := store.Tag(ctx, blobDesc, "blobref"); err != nil {
			t.Fatalf("Tag(blob) error = %v", err)
		}
		// The first fetch copies the node; the second is pushNodeWithReference.
		src := &failingFetchStore{Store: store, failDesc: blobDesc.Digest, failOn: 2, err: errSourceRead}
		dst := &readingReferencePusher{Store: memory.New()}

		_, err := oras.ExtendedCopy(ctx, src, "blobref", dst, "blobref", oras.DefaultExtendedCopyOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("ExtendedCopy() error = %v, want *CopyError", err)
		}
		if copyErr.Op != "PushReference" || copyErr.Origin != oras.CopyErrorOriginSource {
			t.Errorf("CopyError = {Op:%q Origin:%v}, want {Op:\"PushReference\" Origin:source}", copyErr.Op, copyErr.Origin)
		}
		if !errors.Is(err, errSourceRead) {
			t.Errorf("ExtendedCopy() error = %v, want %v", err, errSourceRead)
		}
	})

	t.Run("destination push error stays a destination error", func(t *testing.T) {
		src, _ := newFailingSource(t, "", 0)
		dst := &pushErrorStore{memory.New()}

		err := oras.CopyGraph(ctx, src, dst, mustResolve(t, src, "v1"), oras.DefaultCopyGraphOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("CopyGraph() error = %v, want *CopyError", err)
		}
		if copyErr.Op != "Push" || copyErr.Origin != oras.CopyErrorOriginDestination {
			t.Errorf("CopyError = {Op:%q Origin:%v}, want {Op:\"Push\" Origin:destination}", copyErr.Op, copyErr.Origin)
		}
		if !errors.Is(err, errPush) {
			t.Errorf("CopyGraph() error = %v, want %v", err, errPush)
		}
	})

	t.Run("unrelated destination error stays destination after a source read error", func(t *testing.T) {
		_, _, layerDesc := newSourceWithLayer(t)
		src, _ := newFailingSource(t, layerDesc.Digest, 1)
		// The destination drains the body (recording the source read error)
		// but fails with its own error, as when HTTP/2 closes the body after
		// the destination rejects the request early.
		dst := &pushErrorStore{memory.New()}

		err := oras.CopyGraph(ctx, src, dst, mustResolve(t, src, "v1"), oras.DefaultCopyGraphOptions)
		var copyErr *oras.CopyError
		if !errors.As(err, &copyErr) {
			t.Fatalf("CopyGraph() error = %v, want *CopyError", err)
		}
		if copyErr.Op != "Push" || copyErr.Origin != oras.CopyErrorOriginDestination {
			t.Errorf("CopyError = {Op:%q Origin:%v}, want {Op:\"Push\" Origin:destination}", copyErr.Op, copyErr.Origin)
		}
		if !errors.Is(err, errPush) {
			t.Errorf("CopyGraph() error = %v, want %v", err, errPush)
		}
	})

	t.Run("non-built-in seekable source reader keeps Seeker and ReaderAt", func(t *testing.T) {
		store, _, _ := newSourceWithLayer(t)
		src := &rewrappingFetchStore{
			Store: store,
			wrap: func(rc io.ReadCloser) io.ReadCloser {
				b, err := io.ReadAll(rc)
				rc.Close()
				if err != nil {
					return rc
				}
				return seekableReaderAtReadCloser{bytes.NewReader(b)}
			},
		}
		dst := &recordingPusher{Store: memory.New()}

		if err := oras.CopyGraph(ctx, src, dst, mustResolve(t, src, "v1"), oras.DefaultCopyGraphOptions); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}
		if !dst.seekable.Load() || !dst.readerAt.Load() {
			t.Errorf("reader capabilities = {Seeker:%v ReaderAt:%v}, want both preserved", dst.seekable.Load(), dst.readerAt.Load())
		}
	})

	t.Run("in-memory source reader is passed through unwrapped", func(t *testing.T) {
		src, _ := newFailingSource(t, "", 0)
		dst := &recordingPusher{Store: memory.New()}

		if err := oras.CopyGraph(ctx, src, dst, mustResolve(t, src, "v1"), oras.DefaultCopyGraphOptions); err != nil {
			t.Fatalf("CopyGraph() error = %v", err)
		}
		if !dst.inMemory.Load() {
			t.Error("in-memory source reader was wrapped, losing the built-in type")
		}
	})
}

func mustResolve(t *testing.T, target interface {
	Resolve(context.Context, string) (ocispec.Descriptor, error)
}, ref string) ocispec.Descriptor {
	t.Helper()
	desc, err := target.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("Resolve(%q) error = %v", ref, err)
	}
	return desc
}
