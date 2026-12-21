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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	oras "github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/registry/remote"
)

func TestRegistryRepositorySupportsExtendedCopyGraph(t *testing.T) {
	ctx := context.Background()

	reg, err := remote.NewRegistry("example.com")
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	repo, err := reg.Repository(ctx, "test")
	if err != nil {
		t.Fatalf("Repository() error = %v", err)
	}

	err = oras.ExtendedCopyGraph(
		ctx,
		repo,
		nil,
		ocispec.Descriptor{},
		oras.DefaultExtendedCopyGraphOptions,
	)
	if err == nil {
		t.Fatal("ExtendedCopyGraph() error = nil, want non-nil for nil destination")
	}
}

func TestExtendedCopy_TagsWithoutReadingBackManifest(t *testing.T) {
	ctx := context.Background()
	src := memory.New()

	config := []byte("config")
	layer := []byte("layer")
	configDesc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: digest.FromBytes(config), Size: int64(len(config))}
	layerDesc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.FromBytes(layer), Size: int64(len(layer))}
	manifest, err := json.Marshal(ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifestDesc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromBytes(manifest), Size: int64(len(manifest))}
	for _, blob := range []struct {
		desc ocispec.Descriptor
		data []byte
	}{{configDesc, config}, {layerDesc, layer}, {manifestDesc, manifest}} {
		if err := src.Push(ctx, blob.desc, bytes.NewReader(blob.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.Tag(ctx, manifestDesc, "1.0.0"); err != nil {
		t.Fatal(err)
	}

	// The registry answers 404 to every manifest read, as GHCR may do right
	// after accepting a manifest, so tagging must not depend on reading it back.
	var (
		mu           sync.Mutex
		manifestPuts = map[string][]byte{}
		manifestGets int
	)
	uuid := "4fd53bc9-565d-4527-ab80-3e051ac4880c"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			w.Header().Set("Location", r.URL.Path+uuid)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"+uuid):
			w.Header().Set("Docker-Content-Digest", r.URL.Query().Get("digest"))
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("failed to read pushed manifest: %v", err)
			}
			mu.Lock()
			manifestPuts[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] = body
			mu.Unlock()
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/"):
			mu.Lock()
			manifestGets++
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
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

	got, err := oras.ExtendedCopy(ctx, src, "1.0.0", dst, "", oras.DefaultExtendedCopyOptions)
	if err != nil {
		t.Fatalf("ExtendedCopy() error = %v", err)
	}
	if got.Digest != manifestDesc.Digest {
		t.Errorf("ExtendedCopy() = %v, want %v", got.Digest, manifestDesc.Digest)
	}
	if !bytes.Equal(manifestPuts["1.0.0"], manifest) {
		t.Errorf("manifest pushed with tag = %q, want %q", manifestPuts["1.0.0"], manifest)
	}
	if manifestGets != 0 {
		t.Errorf("manifest reads = %d, want 0", manifestGets)
	}
}
