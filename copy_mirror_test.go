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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

const mirrorTestRepo = "app"

// strictRegistry is a one-repository registry that, like the distribution
// registry, refuses a manifest whose config or layers it does not have.
type strictRegistry struct {
	host string

	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string][]byte
}

func newStrictRegistry(t *testing.T) *strictRegistry {
	t.Helper()
	r := &strictRegistry{blobs: map[string][]byte{}, manifests: map[string][]byte{}}
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)
	r.host = strings.TrimPrefix(server.URL, "http://")
	return r
}

func (r *strictRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()

	kind, ref, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/v2/"+mirrorTestRepo+"/"), "/")
	store := r.blobs
	if kind == "manifests" {
		store = r.manifests
	}
	switch req.Method {
	case http.MethodHead, http.MethodGet:
		data, ok := store[ref]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mediaType := "application/octet-stream"
		if kind == "manifests" {
			mediaType = ocispec.MediaTypeImageManifest
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(data).String())
		if req.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case http.MethodPost:
		w.Header().Set("Location", "/v2/"+mirrorTestRepo+"/blobs/uploads/1")
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		data, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		dgst := digest.FromBytes(data).String()
		if kind == "manifests" {
			var manifest ocispec.Manifest
			if err := json.Unmarshal(data, &manifest); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, blob := range append(manifest.Layers, manifest.Config) {
				if _, ok := r.blobs[blob.Digest.String()]; !ok {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(w, `{"errors":[{"code":"MANIFEST_BLOB_UNKNOWN","message":"blob unknown to registry","detail":%q}]}`, blob.Digest)
					return
				}
			}
			store[ref] = data
		}
		store[dgst] = data
		w.Header().Set("Docker-Content-Digest", dgst)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// has reports whether the registry stores a blob or manifest.
func (r *strictRegistry) has(dgst digest.Digest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, blob := r.blobs[dgst.String()]
	_, manifest := r.manifests[dgst.String()]
	return blob || manifest
}

// repository returns a client for r with the given mirrors.
func (r *strictRegistry) repository(t *testing.T, mirrors ...*strictRegistry) *remote.Repository {
	t.Helper()
	props := &properties.Registry{
		Reference: properties.Reference{Registry: r.host, Repository: mirrorTestRepo},
		Transport: properties.Transport{PlainHTTP: true},
	}
	for _, m := range mirrors {
		props.Mirrors = append(props.Mirrors, properties.Mirror{
			Location:  m.host,
			Transport: properties.Transport{PlainHTTP: true},
		})
	}
	repo, err := remote.NewClientBuilder().NewRepository(props)
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	return repo
}

// packForMirrorTest stores the layers and a manifest listing them in dst.
func packForMirrorTest(t *testing.T, dst content.Pusher, layers ...string) (ocispec.Descriptor, []ocispec.Descriptor) {
	t.Helper()
	var descs []ocispec.Descriptor
	for _, layer := range layers {
		desc, err := oras.PushBytes(t.Context(), dst, ocispec.MediaTypeImageLayer, []byte(layer))
		if err != nil {
			t.Fatalf("PushBytes(%q) error = %v", layer, err)
		}
		descs = append(descs, desc)
	}
	root, err := oras.PackManifest(t.Context(), dst, oras.PackManifestVersion1_1, "application/vnd.test", oras.PackManifestOptions{Layers: descs})
	if err != nil {
		t.Fatalf("PackManifest() error = %v", err)
	}
	return root, descs
}

func TestCopy_destinationMirrorHasLayer(t *testing.T) {
	primary, mirror := newStrictRegistry(t), newStrictRegistry(t)
	// The mirror has the base layer, the primary does not.
	packForMirrorTest(t, mirror.repository(t), "base")

	src := memory.New()
	root, layers := packForMirrorTest(t, src, "base", "app")
	if err := src.Tag(t.Context(), root, "v1"); err != nil {
		t.Fatalf("Tag() error = %v", err)
	}

	if _, err := oras.Copy(t.Context(), src, "v1", primary.repository(t, mirror), "v1", oras.DefaultCopyOptions); err != nil {
		t.Fatalf("Copy() error = %v", err)
	}
	for _, desc := range append(layers, root) {
		if !primary.has(desc.Digest) {
			t.Errorf("%s was not pushed to the primary", desc.Digest)
		}
	}
	if mirror.has(root.Digest) {
		t.Error("the manifest was pushed to the mirror")
	}
}

func TestCopyGraph_destinationMirrorHasEverything(t *testing.T) {
	primary, mirror := newStrictRegistry(t), newStrictRegistry(t)
	src := memory.New()
	root, layers := packForMirrorTest(t, src, "base")
	if err := oras.CopyGraph(t.Context(), src, mirror.repository(t), root, oras.DefaultCopyGraphOptions); err != nil {
		t.Fatalf("CopyGraph() to the mirror error = %v", err)
	}

	if err := oras.CopyGraph(t.Context(), src, primary.repository(t, mirror), root, oras.DefaultCopyGraphOptions); err != nil {
		t.Fatalf("CopyGraph() error = %v", err)
	}
	for _, desc := range append(layers, root) {
		if !primary.has(desc.Digest) {
			t.Errorf("CopyGraph() succeeded but %s is not on the primary", desc.Digest)
		}
	}
}

func TestCopyGraph_destinationPrimaryHasEverything(t *testing.T) {
	primary, mirror := newStrictRegistry(t), newStrictRegistry(t)
	src := memory.New()
	root, _ := packForMirrorTest(t, src, "base")
	if err := oras.CopyGraph(t.Context(), src, primary.repository(t), root, oras.DefaultCopyGraphOptions); err != nil {
		t.Fatalf("first CopyGraph() error = %v", err)
	}

	opts := oras.DefaultCopyGraphOptions
	opts.PreCopy = func(_ context.Context, desc ocispec.Descriptor) error {
		t.Errorf("%s was copied again", desc.Digest)
		return nil
	}
	if err := oras.CopyGraph(t.Context(), src, primary.repository(t, mirror), root, opts); err != nil {
		t.Fatalf("second CopyGraph() error = %v", err)
	}
}

func TestPackManifest_mirrorHasConfig(t *testing.T) {
	primary, mirror := newStrictRegistry(t), newStrictRegistry(t)
	// Every artifact without a config shares the same empty JSON config blob.
	packForMirrorTest(t, mirror.repository(t), "other")

	root, _ := packForMirrorTest(t, primary.repository(t, mirror), "mine")
	if !primary.has(ocispec.DescriptorEmptyJSON.Digest) {
		t.Error("the config was not pushed to the primary")
	}
	if !primary.has(root.Digest) {
		t.Error("the manifest was not pushed to the primary")
	}
}
