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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/cas"
	"github.com/oras-project/oras-go/v3/internal/docker"
	"github.com/oras-project/oras-go/v3/internal/spec"
)

type storage struct {
	content.Storage
	digest digest.Digest
}

func (c *storage) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	if target.Digest == c.digest {
		return io.NopCloser(bytes.NewReader([]byte("digest no longer matches the descriptor"))), nil
	}
	return c.Storage.Fetch(ctx, target)
}

type cancelFetch struct {
	content.ReadOnlyStorage
	cancel context.CancelFunc
}

func (c *cancelFetch) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	if target.MediaType == ocispec.MediaTypeImageLayer {
		c.cancel()
		return nil, ctx.Err()
	}
	return c.ReadOnlyStorage.Fetch(ctx, target)
}

type mockReferenceFetcher struct {
	oras.ReadOnlyTarget
	fetchReference int64
	fetch          int64
}

func (f *mockReferenceFetcher) FetchReference(ctx context.Context, reference string) (ocispec.Descriptor, io.ReadCloser, error) {
	atomic.AddInt64(&f.fetchReference, 1)
	desc, err := f.ReadOnlyTarget.Resolve(ctx, reference)
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}
	rc, err := f.ReadOnlyTarget.Fetch(ctx, desc)
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}
	return desc, rc, nil
}

func (f *mockReferenceFetcher) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	atomic.AddInt64(&f.fetch, 1)
	return f.ReadOnlyTarget.Fetch(ctx, target)
}

type resolver struct {
	oras.ReadOnlyTarget
}

func (b *resolver) Resolve(_ context.Context, _ string) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{}, errResolve
}

var errResolve = errors.New("resolve error")

func TestVerifyGraph_FullVerify(t *testing.T) {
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
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[3]
	report, err := oras.VerifyGraph(ctx, src, root, oras.DefaultVerifyGraphOptions)
	if err != nil {
		t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
	}
	if !report.OK() {
		t.Fatalf("VerifyGraph() report.OK() = false, want true; Failed = %v", report.Failed)
	}
	if got, want := len(report.Verified), len(descs); got != want {
		t.Errorf("len(report.Verified) = %v, want %v", got, want)
	}
	for i, desc := range descs {
		found := false
		for _, v := range report.Verified {
			if reflect.DeepEqual(v, desc) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("report.Verified missing descs[%d] = %v", i, desc)
		}
	}
	if got := len(report.Failed); got != 0 {
		t.Errorf("len(report.Failed) = %v, want 0", got)
	}
	if got := len(report.Skipped); got != 0 {
		t.Errorf("len(report.Skipped) = %v, want 0", got)
	}
}

func TestVerifyGraph_ResumeAfterCorruption(t *testing.T) {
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
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1 - will be corrupted
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))     // Blob 2
	generateManifest(descs[0], descs[1:3]...)                  // Blob 3

	ctx := context.Background()
	for i := range blobs {
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	corrupt := &storage{Storage: src, digest: descs[1].Digest}
	root := descs[3]
	report, err := oras.VerifyGraph(ctx, corrupt, root, oras.DefaultVerifyGraphOptions)
	if err != nil {
		t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
	}
	if report.OK() {
		t.Fatal("VerifyGraph() report.OK() = true, want false")
	}
	if got, want := len(report.Failed), 1; got != want {
		t.Fatalf("len(report.Failed) = %v, want %v", got, want)
	}
	if got, want := report.Failed[0].Descriptor.Digest, descs[1].Digest; got != want {
		t.Errorf("report.Failed[0].Descriptor.Digest = %v, want %v", got, want)
	}
	// on error resume next: the manifest, config and sibling layer must
	// still be reported verified despite the corrupt layer.
	if got, want := len(report.Verified), len(descs)-1; got != want {
		t.Errorf("len(report.Verified) = %v, want %v", got, want)
	}
	for _, d := range []ocispec.Descriptor{descs[0], descs[2], descs[3]} {
		found := false
		for _, v := range report.Verified {
			if reflect.DeepEqual(v, d) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("report.Verified missing %v", d)
		}
	}
}

// blobStorage serves the given bytes regardless of the requested descriptor.
type blobStorage struct {
	content.ReadOnlyStorage
	data string
}

func (s *blobStorage) Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(s.data)), nil
}

func TestVerifyGraph_FailureClass(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	blob := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, []byte("foo"))
	badDigest := blob
	badDigest.Digest = "not-a-digest"
	negativeSize := blob
	negativeSize.Size = -1
	manifest := func(data string) ocispec.Descriptor {
		desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, []byte(data))
		if err := src.Push(ctx, desc, strings.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		return desc
	}

	tests := []struct {
		name      string
		src       content.ReadOnlyStorage
		root      ocispec.Descriptor
		wantClass oras.FailureClass
		wantErr   error
	}{
		{
			name:      "missing blob",
			src:       src,
			root:      blob,
			wantClass: oras.FailureMissing,
			wantErr:   errdef.ErrNotFound,
		},
		{
			name:      "digest mismatch",
			src:       &blobStorage{data: "bar"},
			root:      blob,
			wantClass: oras.FailureCorrupt,
			wantErr:   content.ErrMismatchedDigest,
		},
		{
			name:      "trailing data",
			src:       &blobStorage{data: "food"},
			root:      blob,
			wantClass: oras.FailureCorrupt,
			wantErr:   content.ErrTrailingData,
		},
		{
			name:      "short read",
			src:       &blobStorage{data: "fo"},
			root:      blob,
			wantClass: oras.FailureUnreadable,
			wantErr:   io.ErrUnexpectedEOF,
		},
		{
			name:      "malformed manifest",
			src:       src,
			root:      manifest("{"),
			wantClass: oras.FailureInvalid,
		},
		{
			name:      "invalid manifest field type",
			src:       src,
			root:      manifest(`{"config":1}`),
			wantClass: oras.FailureInvalid,
		},
		{
			name:      "invalid root digest",
			src:       &blobStorage{data: "foo"},
			root:      badDigest,
			wantClass: oras.FailureInvalid,
			wantErr:   digest.ErrDigestInvalidFormat,
		},
		{
			name:      "negative root size",
			src:       &blobStorage{data: "foo"},
			root:      negativeSize,
			wantClass: oras.FailureInvalid,
			wantErr:   content.ErrInvalidDescriptorSize,
		},
		{
			name:      "invalid successor digest",
			src:       src,
			root:      manifest(`{"config":{"digest":"not-a-digest","size":1}}`),
			wantClass: oras.FailureInvalid,
			wantErr:   errdef.ErrInvalidDigest,
		},
		{
			name:      "negative successor size",
			src:       src,
			root:      manifest(fmt.Sprintf(`{"config":{"digest":%q,"size":-1}}`, blob.Digest)),
			wantClass: oras.FailureInvalid,
		},
		{
			name:      "fetch error",
			src:       &badFetcher{},
			root:      blob,
			wantClass: oras.FailureUnreadable,
			wantErr:   errFetch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report, err := oras.VerifyGraph(ctx, tt.src, tt.root, oras.DefaultVerifyGraphOptions)
			if err != nil {
				t.Fatalf("VerifyGraph() error = %v", err)
			}
			if got, want := len(report.Failed), 1; got != want {
				t.Fatalf("len(report.Failed) = %v, want %v", got, want)
			}
			if got := report.Failed[0].Class; got != tt.wantClass {
				t.Errorf("report.Failed[0].Class = %v, want %v", got, tt.wantClass)
			}
			if got := report.Failed[0].Err; tt.wantErr != nil && !errors.Is(got, tt.wantErr) {
				t.Errorf("report.Failed[0].Err = %v, want it to wrap %v", got, tt.wantErr)
			}
		})
	}
}

func TestFailureClass_String(t *testing.T) {
	var node oras.FailedNode
	if got, want := node.Class, oras.FailureUnknown; got != want {
		t.Errorf("zero value of FailedNode.Class = %v, want %v", got, want)
	}

	tests := []struct {
		class oras.FailureClass
		want  string
	}{
		{oras.FailureUnknown, "unknown"},
		{oras.FailureMissing, "missing"},
		{oras.FailureCorrupt, "corrupt"},
		{oras.FailureInvalid, "invalid"},
		{oras.FailureUnreadable, "unreadable"},
	}
	for _, tt := range tests {
		if got := tt.class.String(); got != tt.want {
			t.Errorf("FailureClass(%d).String() = %q, want %q", tt.class, got, tt.want)
		}
	}
}

// verifyAfter returns options under which blocked is not verified before node
// has been, so the edge from blocked to node arrives after the outcome of node
// is recorded.
func verifyAfter(blocked, node ocispec.Descriptor) oras.VerifyGraphOptions {
	verified := make(chan struct{})
	markVerified := sync.OnceFunc(func() { close(verified) })
	return oras.VerifyGraphOptions{
		PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
			if desc.Digest != blocked.Digest {
				return nil
			}
			select {
			case <-verified:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		PostVerify: func(_ context.Context, desc ocispec.Descriptor, _ error) error {
			if desc.Digest == node.Digest {
				markVerified()
			}
			return nil
		},
	}
}

func TestVerifyGraph_ViaSubjectOnly(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	push := func(mediaType, data string) ocispec.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, []byte(data))
		if err := src.Push(ctx, desc, strings.NewReader(data)); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
			t.Fatal(err)
		}
		return desc
	}
	config := push(ocispec.MediaTypeImageConfig, "config")
	layer := push(ocispec.MediaTypeImageLayer, "layer")
	manifest := func(subject *ocispec.Descriptor, layers ...ocispec.Descriptor) ocispec.Descriptor {
		return push(ocispec.MediaTypeImageManifest, mustJSON(t, ocispec.Manifest{Config: config, Layers: layers, Subject: subject}))
	}
	missing := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, []byte("missing manifest"))
	missingBlob := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, []byte("missing blob"))
	child := manifest(nil)
	// shorter than the body that storage serves for it, so it reads as corrupt
	corrupt := push(ocispec.MediaTypeImageManifest, "{}")
	chained := manifest(&missing, layer)
	referrer := manifest(&missingBlob, layer)
	layerOwner := manifest(nil, missingBlob)
	both := push(ocispec.MediaTypeImageIndex, mustJSON(t, ocispec.Index{Manifests: []ocispec.Descriptor{referrer, layerOwner}}))
	selfReferrer := manifest(&missingBlob, missingBlob)

	tests := []struct {
		name       string
		src        content.ReadOnlyStorage
		root       ocispec.Descriptor
		opts       oras.VerifyGraphOptions
		wantFailed ocispec.Descriptor
		wantClass  oras.FailureClass
		want       bool
	}{
		{
			name:       "missing subject of an image manifest",
			root:       manifest(&missing, layer),
			wantFailed: missing,
			wantClass:  oras.FailureMissing,
			want:       true,
		},
		{
			name:       "missing subject of an index",
			root:       push(ocispec.MediaTypeImageIndex, mustJSON(t, ocispec.Index{Manifests: []ocispec.Descriptor{child}, Subject: &missing})),
			wantFailed: missing,
			wantClass:  oras.FailureMissing,
			want:       true,
		},
		{
			name: "missing subject of an artifact manifest",
			root: push(spec.MediaTypeArtifactManifest, mustJSON(t, spec.Artifact{
				MediaType: spec.MediaTypeArtifactManifest,
				Blobs:     []ocispec.Descriptor{layer},
				Subject:   &missing,
			})),
			wantFailed: missing,
			wantClass:  oras.FailureMissing,
			want:       true,
		},
		{
			name:       "missing subject at the end of a referrer chain",
			root:       manifest(&chained, layer),
			wantFailed: missing,
			wantClass:  oras.FailureMissing,
			want:       true,
		},
		{
			name:       "corrupt subject",
			src:        &storage{Storage: src, digest: corrupt.Digest},
			root:       manifest(&corrupt, layer),
			wantFailed: corrupt,
			wantClass:  oras.FailureCorrupt,
			want:       true,
		},
		{
			name: "FindSuccessors that puts the subject last",
			root: manifest(&missing, layer),
			opts: oras.VerifyGraphOptions{
				FindSuccessors: func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					successors, err := content.Successors(ctx, fetcher, desc)
					slices.Reverse(successors)
					return successors, err
				},
			},
			wantFailed: missing,
			wantClass:  oras.FailureMissing,
			want:       true,
		},
		{
			name:       "missing subject that is also a layer, subject edge first",
			root:       both,
			opts:       verifyAfter(layerOwner, missingBlob),
			wantFailed: missingBlob,
			wantClass:  oras.FailureMissing,
		},
		{
			name:       "missing subject that is also a layer, layer edge first",
			root:       both,
			opts:       verifyAfter(referrer, missingBlob),
			wantFailed: missingBlob,
			wantClass:  oras.FailureMissing,
		},
		{
			name:       "missing subject that is also a layer of the same manifest",
			root:       selfReferrer,
			wantFailed: missingBlob,
			wantClass:  oras.FailureMissing,
		},
		{
			name: "missing subject that is also a layer of the same manifest, FindSuccessors that drops the subject",
			root: selfReferrer,
			opts: oras.VerifyGraphOptions{
				FindSuccessors: func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					successors, err := content.Successors(ctx, fetcher, desc)
					if err == nil && desc.Digest == selfReferrer.Digest {
						// content.Successors puts the subject first
						successors = successors[1:]
					}
					return successors, err
				},
			},
			wantFailed: missingBlob,
			wantClass:  oras.FailureMissing,
		},
		{
			name:       "missing layer",
			root:       layerOwner,
			wantFailed: missingBlob,
			wantClass:  oras.FailureMissing,
		},
		{
			name:       "missing root",
			root:       missing,
			wantFailed: missing,
			wantClass:  oras.FailureMissing,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var store content.ReadOnlyStorage = src
			if tt.src != nil {
				store = tt.src
			}
			report, err := oras.VerifyGraph(ctx, store, tt.root, tt.opts)
			if err != nil {
				t.Fatalf("VerifyGraph() error = %v", err)
			}
			if report.OK() {
				t.Error("report.OK() = true, want false")
			}
			if got, want := len(report.Failed), 1; got != want {
				t.Fatalf("len(report.Failed) = %v, want %v; Failed = %v", got, want, report.Failed)
			}
			failed := report.Failed[0]
			if got, want := failed.Descriptor.Digest, tt.wantFailed.Digest; got != want {
				t.Errorf("report.Failed[0].Descriptor.Digest = %v, want %v", got, want)
			}
			if got := failed.Class; got != tt.wantClass {
				t.Errorf("report.Failed[0].Class = %v, want %v", got, tt.wantClass)
			}
			if got := failed.ViaSubjectOnly; got != tt.want {
				t.Errorf("report.Failed[0].ViaSubjectOnly = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("partial report", func(t *testing.T) {
		errAbort := errors.New("abort")
		opts := oras.VerifyGraphOptions{
			PostVerify: func(_ context.Context, desc ocispec.Descriptor, _ error) error {
				if desc.Digest == missing.Digest {
					return errAbort
				}
				return nil
			},
		}
		report, err := oras.VerifyGraph(ctx, src, manifest(&missing, layer), opts)
		if !errors.Is(err, errAbort) {
			t.Fatalf("VerifyGraph() error = %v, want %v", err, errAbort)
		}
		if len(report.Failed) != 1 || report.Failed[0].ViaSubjectOnly {
			t.Errorf("report.Failed = %v, want only the missing subject, with ViaSubjectOnly unset", report.Failed)
		}
	})
}

func TestVerifyGraph_WithOptions(t *testing.T) {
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
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}
	root := descs[3]

	t.Run("FindSuccessors override", func(t *testing.T) {
		opts := oras.DefaultVerifyGraphOptions
		opts.FindSuccessors = func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			successors, err := content.Successors(ctx, fetcher, desc)
			if err != nil {
				return nil, err
			}
			// filter out the config, like the CopyGraph equivalent test does
			var filtered []ocispec.Descriptor
			for _, s := range successors {
				if s.MediaType != ocispec.MediaTypeImageConfig {
					filtered = append(filtered, s)
				}
			}
			return filtered, nil
		}
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		// config is filtered out of successors, so only the manifest and the
		// two layers are verified.
		if got, want := len(report.Verified), 3; got != want {
			t.Errorf("len(report.Verified) = %v, want %v", got, want)
		}
	})

	t.Run("FindSuccessors returns a wrapped error", func(t *testing.T) {
		opts := oras.DefaultVerifyGraphOptions
		findErr := fmt.Errorf("find successors: %w", errdef.ErrInvalidDigest)
		opts.FindSuccessors = func(context.Context, content.Fetcher, ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			return nil, findErr
		}
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v", err)
		}
		if got, want := len(report.Failed), 1; got != want {
			t.Fatalf("len(report.Failed) = %v, want %v", got, want)
		}
		if got, want := report.Failed[0].Class, oras.FailureInvalid; got != want {
			t.Errorf("report.Failed[0].Class = %v, want %v", got, want)
		}
		if got := report.Failed[0].Err; !errors.Is(got, findErr) {
			t.Errorf("report.Failed[0].Err = %v, want it to wrap %v", got, findErr)
		}
	})

	t.Run("PreVerify PostVerify counts", func(t *testing.T) {
		var preVerifyCount, postVerifyCount int64
		opts := oras.VerifyGraphOptions{
			PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
				atomic.AddInt64(&preVerifyCount, 1)
				return nil
			},
			PostVerify: func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error {
				atomic.AddInt64(&postVerifyCount, 1)
				if verifyErr != nil {
					t.Errorf("PostVerify() verifyErr = %v, want nil", verifyErr)
				}
				return nil
			},
		}
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		if got, want := preVerifyCount, int64(len(descs)); got != want {
			t.Errorf("count(PreVerify()) = %v, want %v", got, want)
		}
		if got, want := postVerifyCount, int64(len(descs)); got != want {
			t.Errorf("count(PostVerify()) = %v, want %v", got, want)
		}
	})

	t.Run("PreVerify SkipNode", func(t *testing.T) {
		// PreVerify-returned SkipNode records
		// the node as skipped directly. OnVerifySkipped, like OnCopySkipped,
		// only fires for the "already verified" (Verified-set) skip path
		// below, not for this one.
		opts := oras.VerifyGraphOptions{
			PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
				if desc.Digest == descs[1].Digest {
					return oras.SkipNode
				}
				return nil
			},
		}
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
		}
		if got, want := len(report.Skipped), 1; got != want {
			t.Fatalf("len(report.Skipped) = %v, want %v", got, want)
		}
		if got, want := report.Skipped[0].Digest, descs[1].Digest; got != want {
			t.Errorf("report.Skipped[0].Digest = %v, want %v", got, want)
		}
		// the rest of the graph is unaffected by the one skipped node.
		if got, want := len(report.Verified), len(descs)-1; got != want {
			t.Errorf("len(report.Verified) = %v, want %v", got, want)
		}
	})

	t.Run("PreVerify wrapped SkipNode", func(t *testing.T) {
		// a wrapped SkipNode returned by PreVerify is honoured too
		opts := oras.VerifyGraphOptions{
			PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
				if desc.Digest == descs[1].Digest {
					return fmt.Errorf("verified elsewhere: %w", oras.SkipNode)
				}
				return nil
			},
		}
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
		}
		if got, want := len(report.Skipped), 1; got != want {
			t.Fatalf("len(report.Skipped) = %v, want %v", got, want)
		}
		if got, want := report.Skipped[0].Digest, descs[1].Digest; got != want {
			t.Errorf("report.Skipped[0].Digest = %v, want %v", got, want)
		}
	})

	t.Run("OnVerifySkipped fires for Verified-set skips", func(t *testing.T) {
		shared := oras.NewVerifiedSet()
		shared.Add(descs[1]) // pre-mark one leaf as already verified
		var skippedCount int64
		opts := oras.VerifyGraphOptions{
			KnownVerified: shared,
			OnVerifySkipped: func(ctx context.Context, desc ocispec.Descriptor) error {
				atomic.AddInt64(&skippedCount, 1)
				return nil
			},
		}
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
		}
		if got, want := len(report.Skipped), 1; got != want {
			t.Fatalf("len(report.Skipped) = %v, want %v", got, want)
		}
		if got, want := report.Skipped[0].Digest, descs[1].Digest; got != want {
			t.Errorf("report.Skipped[0].Digest = %v, want %v", got, want)
		}
		if got, want := skippedCount, int64(1); got != want {
			t.Errorf("count(OnVerifySkipped()) = %v, want %v", got, want)
		}
	})

	t.Run("MaxMetadataBytes exceeded", func(t *testing.T) {
		// on error resume next: exceeding the metadata limit while reading
		// the manifest is recorded as a failure, not returned as an error.
		opts := oras.VerifyGraphOptions{MaxMetadataBytes: 1}
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
		}
		if report.OK() {
			t.Fatal("report.OK() = true, want false")
		}
		if got, want := len(report.Failed), 1; got != want {
			t.Fatalf("len(report.Failed) = %v, want %v", got, want)
		}
		if got, want := report.Failed[0].Descriptor.Digest, root.Digest; got != want {
			t.Errorf("report.Failed[0].Descriptor.Digest = %v, want %v", got, want)
		}
		if !errors.Is(report.Failed[0].Err, errdef.ErrSizeExceedsLimit) {
			t.Errorf("report.Failed[0].Err = %v, want it to wrap %v", report.Failed[0].Err, errdef.ErrSizeExceedsLimit)
		}
		if got, want := report.Failed[0].Class, oras.FailureUnreadable; got != want {
			t.Errorf("report.Failed[0].Class = %v, want %v", got, want)
		}
	})

	t.Run("PreVerify error aborts the walk", func(t *testing.T) {
		wantErr := errors.New("PreVerify error")
		opts := oras.VerifyGraphOptions{
			PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
				return wantErr
			},
		}
		_, err := oras.VerifyGraph(ctx, src, root, opts)
		if !errors.Is(err, wantErr) {
			t.Errorf("VerifyGraph() error = %v, want it to wrap %v", err, wantErr)
		}
	})

	t.Run("PostVerify error aborts the walk", func(t *testing.T) {
		wantErr := errors.New("PostVerify error")
		opts := oras.VerifyGraphOptions{
			PostVerify: func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error {
				return wantErr
			},
		}
		_, err := oras.VerifyGraph(ctx, src, root, opts)
		if !errors.Is(err, wantErr) {
			t.Errorf("VerifyGraph() error = %v, want it to wrap %v", err, wantErr)
		}
	})
}

func TestVerifyGraph_InvalidSuccessorDescriptor(t *testing.T) {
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
			opts := oras.VerifyGraphOptions{
				FindSuccessors: func(context.Context, content.Fetcher, ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					return []ocispec.Descriptor{tt.successor}, nil
				},
			}

			// invalid successor descriptors are content problems, not walk
			// failures: VerifyGraph itself does not error, but the report
			// records root as failed with the reason in its error.
			report, err := oras.VerifyGraph(ctx, src, root, opts)
			if err != nil {
				t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
			}
			if got, want := len(report.Failed), 1; got != want {
				t.Fatalf("len(report.Failed) = %v, want %v", got, want)
			}
			want := fmt.Sprintf("invalid successor descriptor: successor media type: %s; successor size: %d; successor digest: %s",
				tt.successor.MediaType, tt.successor.Size, tt.successor.Digest)
			got := report.Failed[0].Err.Error()
			if !strings.Contains(got, want) || !strings.Contains(got, tt.reason) {
				t.Errorf("report.Failed[0].Err = %q, want it to contain %q and %q", got, want, tt.reason)
			}
		})
	}
}

func TestVerifyGraph_ZeroSizeBlobSuccessor(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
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
	opts := oras.VerifyGraphOptions{
		FindSuccessors: func(_ context.Context, _ content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			if content.Equal(desc, root) {
				return []ocispec.Descriptor{emptyBlob}, nil
			}
			return nil, nil
		},
	}

	report, err := oras.VerifyGraph(ctx, src, root, opts)
	if err != nil {
		t.Fatalf("VerifyGraph() error = %v", err)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	found := false
	for _, v := range report.Verified {
		if reflect.DeepEqual(v, emptyBlob) {
			found = true
		}
	}
	if !found {
		t.Errorf("report.Verified missing the empty blob = %v", emptyBlob)
	}
}

func TestVerifyGraph_ForeignLayers(t *testing.T) {
	src := cas.NewMemory()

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
	appendBlob(ocispec.MediaTypeImageLayerNonDistributable, []byte("hello")) // Blob 1 (foreign, not pushed)
	appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))                   // Blob 2
	appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))                   // Blob 3
	generateManifest(descs[0], descs[1:4]...)                                // Blob 4

	ctx := context.Background()
	for i := range blobs {
		if blobs[i] == nil {
			continue // the foreign layer is never pushed to src
		}
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[len(descs)-1]
	report, err := oras.VerifyGraph(ctx, src, root, oras.DefaultVerifyGraphOptions)
	if err != nil {
		t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	// the foreign layer (never pushed to src) is excluded before it would be
	// fetched, so it must not appear anywhere in the report.
	if got, want := len(report.Verified), len(blobs)-1; got != want {
		t.Errorf("len(report.Verified) = %v, want %v", got, want)
	}
	for _, v := range report.Verified {
		if v.Digest == descs[1].Digest {
			t.Errorf("report.Verified unexpectedly contains the foreign layer %v", descs[1])
		}
	}
}

func TestVerifyGraph_WithConcurrencyLimit(t *testing.T) {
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
	appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))   // Blob 4
	generateManifest(descs[0], descs[4])                       // Blob 5
	generateIndex(descs[3], descs[5])                          // Blob 6

	ctx := context.Background()
	for i := range blobs {
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[len(descs)-1]
	directSuccessorsNum := 2
	opts := oras.DefaultVerifyGraphOptions
	for i := 1; i <= directSuccessorsNum; i++ {
		opts.Concurrency = i
		report, err := oras.VerifyGraph(ctx, src, root, opts)
		if err != nil {
			t.Fatalf("VerifyGraph(concurrency: %d) error = %v, wantErr %v", i, err, false)
		}
		if !report.OK() {
			t.Fatalf("VerifyGraph(concurrency: %d) report.OK() = false, want true; Failed = %v", i, report.Failed)
		}
		if got, want := len(report.Verified), len(blobs); got != want {
			t.Errorf("VerifyGraph(concurrency: %d): len(report.Verified) = %v, want %v", i, got, want)
		}
	}
}

func TestVerify_FullVerify(t *testing.T) {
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
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}

	root := descs[3]
	ref := "foobar"
	if err := src.Tag(ctx, root, ref); err != nil {
		t.Fatal("fail to tag root node", err)
	}

	gotDesc, report, err := oras.Verify(ctx, src, ref, oras.DefaultVerifyOptions)
	if err != nil {
		t.Fatalf("Verify() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("Verify() root = %v, want %v", gotDesc, root)
	}
	if !reflect.DeepEqual(report.Node, root) {
		t.Errorf("Verify() report.Node = %v, want %v", report.Node, root)
	}
	if !report.OK() {
		t.Fatalf("Verify() report.OK() = false, want true; Failed = %v", report.Failed)
	}
	if got, want := len(report.Verified), len(descs); got != want {
		t.Errorf("len(report.Verified) = %v, want %v", got, want)
	}
}

func TestVerifyGraph_EmptyIndex(t *testing.T) {
	ctx := context.Background()
	src := memory.New()
	root, err := oras.PushBytes(ctx, src, ocispec.MediaTypeImageIndex, []byte(`{"schemaVersion":2,"manifests":[]}`))
	if err != nil {
		t.Fatal(err)
	}

	fetcher := &mockReferenceFetcher{ReadOnlyTarget: src}
	report, err := oras.VerifyGraph(ctx, fetcher, root, oras.DefaultVerifyGraphOptions)
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() || len(report.Verified) != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if got, want := fetcher.fetch, int64(1); got != want {
		t.Errorf("count(Fetch()) = %v, want %v", got, want)
	}
}

// TestVerify_ReusesResolveRootFetch proves Verify shares resolveRoot's proxy
// with the graph walk: for a source implementing registry.ReferenceFetcher,
// the root manifest must be read exactly once, via FetchReference, and not
// fetched a second time by the walk that discovers its successors.
func TestVerify_ReusesResolveRootFetch(t *testing.T) {
	src := memory.New()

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
	generateManifest(descs[0], descs[1])                       // Blob 2

	ctx := context.Background()
	for i := range blobs {
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}
	root := descs[2]
	ref := "quickstart"
	if err := src.Tag(ctx, root, ref); err != nil {
		t.Fatal("fail to tag root node", err)
	}

	fetcher := &mockReferenceFetcher{ReadOnlyTarget: src}
	gotDesc, report, err := oras.Verify(ctx, fetcher, ref, oras.DefaultVerifyOptions)
	if err != nil {
		t.Fatalf("Verify() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("Verify() root = %v, want %v", gotDesc, root)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}

	if got, want := fetcher.fetchReference, int64(1); got != want {
		t.Errorf("count(FetchReference()) = %v, want %v", got, want)
	}
	// the root manifest must have been read only through FetchReference: a
	// fresh proxy inside the graph walk would fetch it again here.
	if got, want := fetcher.fetch, int64(len(blobs)-1); got != want {
		t.Errorf("count(Fetch()) = %v, want %v (the leaf nodes, not the root)", got, want)
	}
}

func TestVerify_VerifiedSetReuse(t *testing.T) {
	src := memory.New()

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
	generateManifest(descs[0], descs[1])                       // Blob 2

	ctx := context.Background()
	for i := range blobs {
		if err := src.Push(ctx, descs[i], bytes.NewReader(blobs[i])); err != nil {
			t.Fatalf("failed to push test content to src: %d: %v", i, err)
		}
	}
	root := descs[2]
	ref := "quickstart"
	if err := src.Tag(ctx, root, ref); err != nil {
		t.Fatal("fail to tag root node", err)
	}

	shared := oras.NewVerifiedSet()
	if _, _, err := oras.Verify(ctx, src, ref, oras.VerifyOptions{
		VerifyGraphOptions: oras.VerifyGraphOptions{KnownVerified: shared},
	}); err != nil {
		t.Fatalf("Verify() [populate] error = %v", err)
	}
	if got, want := shared.Len(), len(descs); got != want {
		t.Fatalf("shared.Len() = %v, want %v", got, want)
	}

	_, report, err := oras.Verify(ctx, src, ref, oras.VerifyOptions{
		VerifyGraphOptions: oras.VerifyGraphOptions{KnownVerified: shared},
	})
	if err != nil {
		t.Fatalf("Verify() [reuse] error = %v", err)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	// the manifest must always be freshly re-read (it is the only way to
	// discover its children again); the leaf blobs it references, already
	// in the shared set, must be skipped instead.
	if got, want := len(report.Verified), 1; got != want {
		t.Errorf("len(report.Verified) = %v, want %v", got, want)
	}
	if got, want := len(report.Skipped), len(descs)-1; got != want {
		t.Errorf("len(report.Skipped) = %v, want %v", got, want)
	}
}

func TestVerifyGraph_VerifiedSetSizeMismatch(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	blob := []byte("foo")
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, blob)
	if err := src.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("failed to push test content to src: %v", err)
	}

	// record the blob as verified with its correct size
	shared := oras.NewVerifiedSet()
	opts := oras.VerifyGraphOptions{KnownVerified: shared}
	report, err := oras.VerifyGraph(ctx, src, desc, opts)
	if err != nil {
		t.Fatalf("VerifyGraph() [populate] error = %v", err)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	if got, want := shared.Len(), 1; got != want {
		t.Fatalf("shared.Len() = %v, want %v", got, want)
	}

	// Same digest, different declared size. This must not match a previously
	// verified descriptor.
	wrongSize := desc
	wrongSize.Size++

	if shared.Contains(wrongSize) {
		t.Fatal("shared.Contains(wrongSize) = true, want false")
	}

	t.Run("matching descriptor is still skipped", func(t *testing.T) {
		report, err := oras.VerifyGraph(ctx, src, desc, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		if got, want := len(report.Skipped), 1; got != want {
			t.Errorf("len(report.Skipped) = %v, want %v", got, want)
		}
		if got := len(report.Verified); got != 0 {
			t.Errorf("len(report.Verified) = %v, want 0", got)
		}
	})

	t.Run("same digest with different size is failed, not skipped", func(t *testing.T) {
		report, err := oras.VerifyGraph(ctx, src, wrongSize, opts)
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v", err)
		}
		if report.OK() {
			t.Fatal("report.OK() = true, want false")
		}
		if got := len(report.Skipped); got != 0 {
			t.Errorf("len(report.Skipped) = %v, want 0", got)
		}
		if got, want := len(report.Failed), 1; got != want {
			t.Fatalf("len(report.Failed) = %v, want %v", got, want)
		}
		if got, want := report.Failed[0].Descriptor, wrongSize; !reflect.DeepEqual(got, want) {
			t.Errorf("report.Failed[0].Descriptor = %v, want %v", got, want)
		}
		// a failed node must not be recorded as verified
		if shared.Contains(wrongSize) {
			t.Error("shared.Contains(wrongSize) = true, want false")
		}
	})
}

func TestVerify_Errors(t *testing.T) {
	ctx := context.Background()

	t.Run("nil source", func(t *testing.T) {
		_, _, err := oras.Verify(ctx, nil, "latest", oras.DefaultVerifyOptions)
		if err == nil {
			t.Fatal("Verify() error = nil, wantErr true")
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("Verify() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
	})

	t.Run("resolve error", func(t *testing.T) {
		src := &resolver{ReadOnlyTarget: memory.New()}
		_, _, err := oras.Verify(ctx, src, "latest", oras.DefaultVerifyOptions)
		if err == nil {
			t.Fatal("Verify() error = nil, wantErr true")
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("Verify() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if !errors.Is(copyErr.Err, errResolve) {
			t.Errorf("Verify() error = %v, wantErr %v", copyErr.Err, errResolve)
		}
	})

	t.Run("nil source in VerifyGraph", func(t *testing.T) {
		_, err := oras.VerifyGraph(ctx, nil, ocispec.Descriptor{}, oras.DefaultVerifyGraphOptions)
		if err == nil {
			t.Fatal("VerifyGraph() error = nil, wantErr true")
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("VerifyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
	})
}

func TestVerifyGraph_CorruptManifest(t *testing.T) {
	src := cas.NewMemory()
	ctx := context.Background()

	config := []byte("config")
	layer := []byte("foo")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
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
		t.Fatal(err)
	}
	root := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	pushes := []struct {
		desc ocispec.Descriptor
		blob []byte
	}{
		{configDesc, config},
		{layerDesc, layer},
		{root, manifestJSON},
	}
	for _, p := range pushes {
		if err := src.Push(ctx, p.desc, bytes.NewReader(p.blob)); err != nil {
			t.Fatalf("failed to push test content to src: %v", err)
		}
	}

	// the manifest is served with bytes that do not match its descriptor
	corrupt := &storage{Storage: src, digest: root.Digest}
	report, err := oras.VerifyGraph(ctx, corrupt, root, oras.DefaultVerifyGraphOptions)
	if err != nil {
		t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
	}
	if report.OK() {
		t.Fatal("VerifyGraph() report.OK() = true, want false")
	}
	if got, want := len(report.Failed), 1; got != want {
		t.Fatalf("len(report.Failed) = %v, want %v", got, want)
	}
	if got, want := report.Failed[0].Descriptor.Digest, root.Digest; got != want {
		t.Errorf("report.Failed[0].Descriptor.Digest = %v, want %v", got, want)
	}
	// the manifest could not be read, so its successors are not discovered
	if got := len(report.Verified); got != 0 {
		t.Errorf("len(report.Verified) = %v, want 0", got)
	}
}

func TestVerifyGraph_ValidateManifestShape(t *testing.T) {
	ctx := context.Background()
	src := cas.NewMemory()
	push := func(mediaType string, blob []byte) ocispec.Descriptor {
		t.Helper()
		desc := ocispec.Descriptor{
			MediaType: mediaType,
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		if err := src.Push(ctx, desc, bytes.NewReader(blob)); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
			t.Fatalf("failed to push test content to src: %v", err)
		}
		return desc
	}
	config := push(ocispec.MediaTypeImageConfig, []byte("config"))
	layer := push(ocispec.MediaTypeImageLayer, []byte("foo"))
	layers := []ocispec.Descriptor{layer}
	child := push(ocispec.MediaTypeImageManifest, []byte(`{"config":`+mustJSON(t, config)+`,"layers":`+mustJSON(t, layers)+`}`))
	children := []ocispec.Descriptor{child}

	tests := []struct {
		name      string
		mediaType string
		body      map[string]any
		// wantDefaultOK is the outcome with the option off, which is the
		// behavior before the option existed.
		wantDefaultOK bool
		// wantShapeErr is whether the root fails with ErrManifestShape when
		// the option is on.
		wantShapeErr bool
	}{
		{
			name:          "image manifest without body media type",
			mediaType:     ocispec.MediaTypeImageManifest,
			body:          map[string]any{"config": config, "layers": layers},
			wantDefaultOK: true,
		},
		{
			name:          "image manifest with matching body media type",
			mediaType:     ocispec.MediaTypeImageManifest,
			body:          map[string]any{"mediaType": ocispec.MediaTypeImageManifest, "config": config, "layers": layers},
			wantDefaultOK: true,
		},
		{
			name:          "docker manifest without body media type",
			mediaType:     docker.MediaTypeManifest,
			body:          map[string]any{"config": config, "layers": layers},
			wantDefaultOK: true,
		},
		{
			name:          "index",
			mediaType:     ocispec.MediaTypeImageIndex,
			body:          map[string]any{"mediaType": ocispec.MediaTypeImageIndex, "manifests": children},
			wantDefaultOK: true,
		},
		{
			name:          "empty index",
			mediaType:     ocispec.MediaTypeImageIndex,
			body:          map[string]any{"manifests": []ocispec.Descriptor{}},
			wantDefaultOK: true,
		},
		{
			name:          "index with null manifests",
			mediaType:     ocispec.MediaTypeImageIndex,
			body:          map[string]any{"manifests": nil},
			wantDefaultOK: true,
		},
		{
			name:          "docker manifest list",
			mediaType:     docker.MediaTypeManifestList,
			body:          map[string]any{"mediaType": docker.MediaTypeManifestList, "manifests": children},
			wantDefaultOK: true,
		},
		{
			name:          "artifact manifest",
			mediaType:     spec.MediaTypeArtifactManifest,
			body:          map[string]any{"mediaType": spec.MediaTypeArtifactManifest, "blobs": layers},
			wantDefaultOK: true,
		},
		{
			name:          "artifact manifest without blobs",
			mediaType:     spec.MediaTypeArtifactManifest,
			body:          map[string]any{"mediaType": spec.MediaTypeArtifactManifest, "artifactType": "application/vnd.test"},
			wantDefaultOK: true,
		},
		{
			name:          "image manifest behind index descriptor",
			mediaType:     ocispec.MediaTypeImageIndex,
			body:          map[string]any{"config": config, "layers": layers},
			wantDefaultOK: true, // verified with nothing beneath it
			wantShapeErr:  true,
		},
		{
			name:          "image manifest behind docker manifest list descriptor",
			mediaType:     docker.MediaTypeManifestList,
			body:          map[string]any{"config": config, "layers": layers},
			wantDefaultOK: true,
			wantShapeErr:  true,
		},
		{
			name:          "index with image manifest fields",
			mediaType:     ocispec.MediaTypeImageIndex,
			body:          map[string]any{"manifests": children, "layers": layers},
			wantDefaultOK: true,
			wantShapeErr:  true,
		},
		{
			name:          "index behind image manifest descriptor",
			mediaType:     ocispec.MediaTypeImageManifest,
			body:          map[string]any{"manifests": children},
			wantDefaultOK: false, // fails on the zero-value config descriptor
			wantShapeErr:  true,
		},
		{
			name:          "image manifest with index fields",
			mediaType:     ocispec.MediaTypeImageManifest,
			body:          map[string]any{"config": config, "layers": layers, "manifests": children},
			wantDefaultOK: true,
			wantShapeErr:  true,
		},
		{
			name:          "body without media type and manifest fields",
			mediaType:     spec.MediaTypeArtifactManifest,
			body:          map[string]any{"artifactType": "application/vnd.test"},
			wantDefaultOK: true,
			wantShapeErr:  true,
		},
		{
			name:          "docker body media type behind OCI descriptor",
			mediaType:     ocispec.MediaTypeImageManifest,
			body:          map[string]any{"mediaType": docker.MediaTypeManifest, "config": config, "layers": layers},
			wantDefaultOK: true,
			wantShapeErr:  true,
		},
		{
			name:          "OCI body media type behind docker descriptor",
			mediaType:     docker.MediaTypeManifestList,
			body:          map[string]any{"mediaType": ocispec.MediaTypeImageIndex, "manifests": children},
			wantDefaultOK: true,
			wantShapeErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := push(tt.mediaType, []byte(mustJSON(t, tt.body)))

			// the default is unchanged
			report, err := oras.VerifyGraph(ctx, src, root, oras.DefaultVerifyGraphOptions)
			if err != nil {
				t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
			}
			if got := report.OK(); got != tt.wantDefaultOK {
				t.Errorf("default: report.OK() = %v, want %v; Failed = %v", got, tt.wantDefaultOK, report.Failed)
			}
			for _, failed := range report.Failed {
				if errors.Is(failed.Err, oras.ErrManifestShape) {
					t.Errorf("default: unexpected ErrManifestShape: %v", failed.Err)
				}
			}

			// opt in
			known := oras.NewVerifiedSet()
			var postVerifyErr error
			opts := oras.VerifyGraphOptions{
				ValidateManifestShape: true,
				KnownVerified:         known,
				PostVerify: func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error {
					if desc.Digest == root.Digest {
						postVerifyErr = verifyErr
					}
					return nil
				},
			}
			report, err = oras.VerifyGraph(ctx, src, root, opts)
			if err != nil {
				t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
			}
			if !tt.wantShapeErr {
				if got := report.OK(); got != tt.wantDefaultOK {
					t.Errorf("report.OK() = %v, want %v; Failed = %v", got, tt.wantDefaultOK, report.Failed)
				}
				return
			}
			if got, want := len(report.Failed), 1; got != want {
				t.Fatalf("len(report.Failed) = %v, want %v; Failed = %v", got, want, report.Failed)
			}
			failed := report.Failed[0]
			if !reflect.DeepEqual(failed.Descriptor, root) {
				t.Errorf("report.Failed[0].Descriptor = %v, want %v", failed.Descriptor, root)
			}
			if !errors.Is(failed.Err, oras.ErrManifestShape) {
				t.Errorf("report.Failed[0].Err = %v, want %v", failed.Err, oras.ErrManifestShape)
			}
			if got, want := failed.Class, oras.FailureInvalid; got != want {
				t.Errorf("report.Failed[0].Class = %v, want %v", got, want)
			}
			if !errors.Is(failed.Err, errdef.ErrInvalidMediaType) {
				t.Errorf("report.Failed[0].Err = %v, want %v", failed.Err, errdef.ErrInvalidMediaType)
			}
			if !errors.Is(postVerifyErr, oras.ErrManifestShape) {
				t.Errorf("PostVerify verifyErr = %v, want %v", postVerifyErr, oras.ErrManifestShape)
			}
			// a rejected manifest is neither verified nor walked further
			if got := len(report.Verified); got != 0 {
				t.Errorf("len(report.Verified) = %v, want 0", got)
			}
			if known.Contains(root) {
				t.Error("KnownVerified contains the rejected manifest")
			}
		})
	}

	t.Run("custom FindSuccessors", func(t *testing.T) {
		// not JSON, so only a custom FindSuccessors gets past reading it
		invalid := push(ocispec.MediaTypeImageIndex, []byte("not a manifest"))
		mislabeled := push(ocispec.MediaTypeImageIndex, []byte(mustJSON(t, map[string]any{"config": config, "layers": layers})))
		for _, root := range []ocispec.Descriptor{invalid, mislabeled} {
			opts := oras.VerifyGraphOptions{
				ValidateManifestShape: true,
				FindSuccessors: func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					return nil, nil
				},
			}
			report, err := oras.VerifyGraph(ctx, src, root, opts)
			if err != nil {
				t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
			}
			if got, want := len(report.Failed), 1; got != want {
				t.Fatalf("len(report.Failed) = %v, want %v", got, want)
			}
			if err := report.Failed[0].Err; !errors.Is(err, oras.ErrManifestShape) {
				t.Errorf("report.Failed[0].Err = %v, want %v", err, oras.ErrManifestShape)
			}
		}
	})

	t.Run("non-manifest is not checked", func(t *testing.T) {
		// a blob is opaque, even when it looks like a mislabeled manifest
		root := push(ocispec.MediaTypeImageLayer, []byte(mustJSON(t, map[string]any{
			"mediaType": ocispec.MediaTypeImageIndex,
			"manifests": children,
		})))
		report, err := oras.VerifyGraph(ctx, src, root, oras.VerifyGraphOptions{ValidateManifestShape: true})
		if err != nil {
			t.Fatalf("VerifyGraph() error = %v, wantErr %v", err, false)
		}
		if !report.OK() {
			t.Errorf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
	})
}

// mustJSON returns the JSON encoding of v.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestVerify_PartialReportOnAbort(t *testing.T) {
	src := memory.New()
	ctx := context.Background()

	config := []byte("config")
	layer := []byte("foo")
	configDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    digest.FromBytes(config),
		Size:      int64(len(config)),
	}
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
		t.Fatal(err)
	}
	root := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifestJSON),
		Size:      int64(len(manifestJSON)),
	}
	if err := src.Push(ctx, configDesc, bytes.NewReader(config)); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx, layerDesc, bytes.NewReader(layer)); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx, root, bytes.NewReader(manifestJSON)); err != nil {
		t.Fatal(err)
	}
	ref := "abort"
	if err := src.Tag(ctx, root, ref); err != nil {
		t.Fatal(err)
	}

	// abort the walk once the root manifest has been verified
	wantErr := errors.New("abort")
	opts := oras.VerifyOptions{
		VerifyGraphOptions: oras.VerifyGraphOptions{
			PostVerify: func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error {
				if desc.Digest != root.Digest {
					return wantErr
				}
				return nil
			},
		},
	}
	gotDesc, report, err := oras.Verify(ctx, src, ref, opts)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Verify() error = %v, want it to wrap %v", err, wantErr)
	}
	if !reflect.DeepEqual(gotDesc, root) {
		t.Errorf("Verify() root = %v, want %v", gotDesc, root)
	}
	if report == nil {
		t.Fatal("Verify() report = nil, want the partial report")
	}
	if !reflect.DeepEqual(report.Node, root) {
		t.Errorf("report.Node = %v, want %v", report.Node, root)
	}
	// the root passed verification before the walk aborted; children whose
	// PostVerify aborted the walk are recorded too, so only require the root.
	found := false
	for _, d := range report.Verified {
		if d.Digest == root.Digest {
			found = true
		}
	}
	if !found {
		t.Errorf("report.Verified = %v, want it to contain the root %v", report.Verified, root)
	}
}

func TestVerifyGraph_ContextCanceledMidWalk(t *testing.T) {
	g := newReferrerGraph(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &cancelFetch{ReadOnlyStorage: g.push(), cancel: cancel}

	report, err := oras.VerifyGraph(ctx, src, g.descs[3], oras.DefaultVerifyGraphOptions)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyGraph() error = %v, want %v", err, context.Canceled)
	}
	if report == nil {
		t.Fatal("VerifyGraph() report = nil, want the partial report")
	}
	for _, f := range report.Failed {
		if errors.Is(f.Err, context.Canceled) {
			t.Errorf("cancelled node %v recorded as Failed: %v", f.Descriptor.Digest, f.Err)
		}
	}
}

func TestVerifyGraphReport_OK_Nil(t *testing.T) {
	var report *oras.VerifyGraphReport

	if report.OK() {
		t.Fatal("VerifyGraphReport.OK() = true, want false")
	}
}

func TestVerifyReport_OK_Nil(t *testing.T) {
	var report *oras.VerifyReport

	if report.OK() {
		t.Fatal("VerifyReport.OK() = true, want false")
	}
}
