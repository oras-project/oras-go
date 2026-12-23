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
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"
)

// untrustedPredecessorsStore is a memory store whose Predecessors answer is
// controlled by the test, modelling a registry whose referrers response is
// not trustworthy.
type untrustedPredecessorsStore struct {
	*memory.Store
	predecessors func(ocispec.Descriptor) []ocispec.Descriptor
}

func (s *untrustedPredecessorsStore) Predecessors(_ context.Context, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	return s.predecessors(node), nil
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
	emptyConfig := pushUntrustedBlob(t, s, "application/vnd.oci.empty.v1+json", []byte("{}"))
	f.unlinked = pushUntrustedManifest(t, s, emptyConfig, nil)
	f.src = &untrustedPredecessorsStore{Store: s}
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

func TestExtendedCopyGraph_SelfReferrerWithDepth(t *testing.T) {
	ctx := context.Background()
	for _, depth := range []int{0, 1, 2} {
		f := newUntrustedFixture(t)
		f.src.predecessors = hostilePredecessors(f)["self referrer"]
		dst := memory.New()

		if err := oras.ExtendedCopyGraph(ctx, f.src, dst, f.manifest, oras.ExtendedCopyGraphOptions{Depth: depth}); err != nil {
			t.Fatalf("Depth=%d: ExtendedCopyGraph() error = %v", depth, err)
		}
		exists, err := dst.Exists(ctx, f.manifest)
		if err != nil {
			t.Fatalf("Depth=%d: dst.Exists() error = %v", depth, err)
		}
		if !exists {
			t.Errorf("Depth=%d: dst is missing the target manifest", depth)
		}
	}
}
