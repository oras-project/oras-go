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
	"io"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content/memory"
)

// untrustedPredecessorsStore is a memory store whose Predecessors answer is
// controlled by the test, modelling a registry whose referrers response is
// not trustworthy. Fetch can be made to serve tampered bytes for a digest.
type untrustedPredecessorsStore struct {
	*memory.Store
	predecessors func(ocispec.Descriptor) []ocispec.Descriptor
	tampered     map[digest.Digest][]byte
}

func (s *untrustedPredecessorsStore) Predecessors(_ context.Context, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	return s.predecessors(node), nil
}

func (s *untrustedPredecessorsStore) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	if data, ok := s.tampered[target.Digest]; ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return s.Store.Fetch(ctx, target)
}

type untrustedFixture struct {
	src      *untrustedPredecessorsStore
	manifest ocispec.Descriptor
	config   ocispec.Descriptor
	layer    ocispec.Descriptor
	// unlinked is a valid stored manifest that does not reference manifest.
	unlinked ocispec.Descriptor
}

func pushUntrustedBlob(t *testing.T, s *memory.Store, mediaType string, data []byte) ocispec.Descriptor {
	t.Helper()
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(data),
		Size:      int64(len(data)),
	}
	if err := s.Push(context.Background(), desc, bytes.NewReader(data)); err != nil {
		t.Fatalf("Push(%s) error = %v", mediaType, err)
	}
	return desc
}

func pushUntrustedManifest(t *testing.T, s *memory.Store, config ocispec.Descriptor, layers []ocispec.Descriptor) ocispec.Descriptor {
	t.Helper()
	data, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    layers,
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return pushUntrustedBlob(t, s, ocispec.MediaTypeImageManifest, data)
}

func newUntrustedFixture(t *testing.T) *untrustedFixture {
	t.Helper()
	s := memory.New()
	f := &untrustedFixture{}
	f.config = pushUntrustedBlob(t, s, ocispec.MediaTypeImageConfig, []byte(`{"config":"untrusted-predecessors"}`))
	f.layer = pushUntrustedBlob(t, s, ocispec.MediaTypeImageLayer, []byte("layer"))
	f.manifest = pushUntrustedManifest(t, s, f.config, []ocispec.Descriptor{f.layer})
	f.unlinked = pushUntrustedManifest(t, s, ocispec.DescriptorEmptyJSON, nil)
	if err := s.Push(context.Background(), ocispec.DescriptorEmptyJSON, bytes.NewReader(ocispec.DescriptorEmptyJSON.Data)); err != nil {
		t.Fatalf("Push(empty config) error = %v", err)
	}
	if err := s.Tag(context.Background(), f.manifest, "v1"); err != nil {
		t.Fatalf("Tag() error = %v", err)
	}
	f.src = &untrustedPredecessorsStore{Store: s, tampered: map[digest.Digest][]byte{}}
	return f
}

// hostilePredecessors returns the predecessor answers that previously made
// findRoots drop the start node.
func hostilePredecessors(f *untrustedFixture) map[string]func(ocispec.Descriptor) []ocispec.Descriptor {
	forged := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromString("forged"),
		Size:      128,
	}
	return map[string]func(ocispec.Descriptor) []ocispec.Descriptor{
		"self referrer": func(node ocispec.Descriptor) []ocispec.Descriptor {
			return []ocispec.Descriptor{node}
		},
		"forged cycle": func(node ocispec.Descriptor) []ocispec.Descriptor {
			if node.Digest == forged.Digest {
				return []ocispec.Descriptor{f.manifest}
			}
			return []ocispec.Descriptor{forged}
		},
		"unlinked predecessor": func(node ocispec.Descriptor) []ocispec.Descriptor {
			if node.Digest == f.manifest.Digest {
				return []ocispec.Descriptor{f.unlinked}
			}
			return nil
		},
	}
}

func containsDigest(descs []ocispec.Descriptor, d digest.Digest) bool {
	for _, desc := range descs {
		if desc.Digest == d {
			return true
		}
	}
	return false
}

func TestExtendedVerify_UntrustedPredecessorsStillVerifyTarget(t *testing.T) {
	ctx := context.Background()
	for name := range hostilePredecessors(newUntrustedFixture(t)) {
		t.Run(name, func(t *testing.T) {
			f := newUntrustedFixture(t)
			f.src.predecessors = hostilePredecessors(f)[name]

			_, report, err := oras.ExtendedVerify(ctx, f.src, "v1", oras.ExtendedVerifyOptions{})
			if err != nil {
				t.Fatalf("ExtendedVerify() error = %v", err)
			}
			for _, want := range []ocispec.Descriptor{f.manifest, f.config, f.layer} {
				if !containsDigest(report.Verified, want.Digest) {
					t.Errorf("report.Verified missing %s (%s); Verified = %v, Failed = %v",
						want.MediaType, want.Digest, report.Verified, report.Failed)
				}
			}
		})
	}
}

func TestExtendedVerify_UntrustedPredecessorsDetectCorruption(t *testing.T) {
	ctx := context.Background()
	for name := range hostilePredecessors(newUntrustedFixture(t)) {
		t.Run(name, func(t *testing.T) {
			f := newUntrustedFixture(t)
			f.src.predecessors = hostilePredecessors(f)[name]
			f.src.tampered[f.layer.Digest] = []byte("tampered")

			_, report, err := oras.ExtendedVerify(ctx, f.src, "v1", oras.ExtendedVerifyOptions{})
			if err != nil {
				t.Fatalf("ExtendedVerify() error = %v", err)
			}
			if report.OK() {
				t.Fatalf("report.OK() = true, want false for a tampered layer; Verified = %v", report.Verified)
			}
			if !containsDigest(failedDescriptors(report.Failed), f.layer.Digest) {
				t.Errorf("report.Failed = %v, want the tampered layer %s", report.Failed, f.layer.Digest)
			}
		})
	}
}

func TestExtendedVerifyGraph_SelfReferrerWithDepth(t *testing.T) {
	ctx := context.Background()
	for _, depth := range []int{0, 1, 2} {
		f := newUntrustedFixture(t)
		f.src.predecessors = hostilePredecessors(f)["self referrer"]
		f.src.tampered[f.layer.Digest] = []byte("tampered")

		report, err := oras.ExtendedVerifyGraph(ctx, f.src, f.manifest, oras.ExtendedVerifyGraphOptions{Depth: depth})
		if err != nil {
			t.Fatalf("Depth=%d: ExtendedVerifyGraph() error = %v", depth, err)
		}
		if report.OK() {
			t.Errorf("Depth=%d: report.OK() = true, want false for a tampered layer", depth)
		}
	}
}

func TestExtendedCopyGraph_UntrustedPredecessorsStillCopyTarget(t *testing.T) {
	ctx := context.Background()
	for name := range hostilePredecessors(newUntrustedFixture(t)) {
		t.Run(name, func(t *testing.T) {
			f := newUntrustedFixture(t)
			f.src.predecessors = hostilePredecessors(f)[name]
			dst := memory.New()

			// A forged predecessor that cannot be fetched may fail the copy,
			// which is fine. What must never happen is a nil error with the
			// target left uncopied.
			if err := oras.ExtendedCopyGraph(ctx, f.src, dst, f.manifest, oras.ExtendedCopyGraphOptions{}); err != nil {
				if name == "forged cycle" {
					return
				}
				t.Fatalf("ExtendedCopyGraph() error = %v", err)
			}
			for _, want := range []ocispec.Descriptor{f.manifest, f.config, f.layer} {
				exists, err := dst.Exists(ctx, want)
				if err != nil {
					t.Fatalf("dst.Exists() error = %v", err)
				}
				if !exists {
					t.Errorf("dst is missing %s (%s)", want.MediaType, want.Digest)
				}
			}
		})
	}
}
