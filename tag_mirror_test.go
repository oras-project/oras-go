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
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// tagRegistry serves the manifests of a single repository by tag and digest.
type tagRegistry struct {
	host string

	mu        sync.Mutex
	manifests map[string][]byte
}

func newTagRegistry(t *testing.T) *tagRegistry {
	t.Helper()
	r := &tagRegistry{manifests: map[string][]byte{}}
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)
	r.host = strings.TrimPrefix(server.URL, "http://")
	return r
}

func (r *tagRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()

	reference := strings.TrimPrefix(req.URL.Path, "/v2/app/manifests/")
	switch req.Method {
	case http.MethodHead, http.MethodGet:
		data, ok := r.manifests[reference]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(data).String())
		if req.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case http.MethodPut:
		data, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.manifests[reference] = data
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(data).String())
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// put stores a manifest with the given annotation under its digest and tag.
func (r *tagRegistry) put(tag, version string) ocispec.Descriptor {
	r.mu.Lock()
	defer r.mu.Unlock()
	data := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"annotations":{"version":%q}}`, ocispec.MediaTypeImageManifest, version)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	r.manifests[tag] = data
	r.manifests[desc.Digest.String()] = data
	return desc
}

func (r *tagRegistry) digestOf(tag string) digest.Digest {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, ok := r.manifests[tag]
	if !ok {
		return ""
	}
	return digest.FromBytes(data)
}

// TestTag_staleMirror covers a mirror whose copy of the source tag is older
// than the one on the primary. The new tags are written to the primary, so they
// must match what the source tag is there.
func TestTag_staleMirror(t *testing.T) {
	tests := []struct {
		name string
		dst  []string
		tag  func(repo *remote.Repository, dst []string) (ocispec.Descriptor, error)
	}{
		{
			name: "Tag",
			dst:  []string{"stable"},
			tag: func(repo *remote.Repository, dst []string) (ocispec.Descriptor, error) {
				return oras.Tag(t.Context(), repo, "latest", dst[0])
			},
		},
		{
			name: "TagN",
			dst:  []string{"stable", "v2"},
			tag: func(repo *remote.Repository, dst []string) (ocispec.Descriptor, error) {
				return oras.TagN(t.Context(), repo, "latest", dst, oras.DefaultTagNOptions)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			primary, mirror := newTagRegistry(t), newTagRegistry(t)
			mirror.put("latest", "old")
			want := primary.put("latest", "new")

			plainHTTP := properties.Transport{PlainHTTP: true}
			repo, err := remote.NewClientBuilder().NewRepository(&properties.Registry{
				Reference: properties.Reference{Registry: primary.host, Repository: "app"},
				Transport: plainHTTP,
				Mirrors:   []properties.Mirror{{Location: mirror.host, Transport: plainHTTP}},
			})
			if err != nil {
				t.Fatalf("NewRepository() error = %v", err)
			}

			got, err := tt.tag(repo, tt.dst)
			if err != nil {
				t.Fatalf("%s() error = %v", tt.name, err)
			}
			if got.Digest != want.Digest {
				t.Errorf("%s() = %s, want the primary's latest %s", tt.name, got.Digest, want.Digest)
			}
			for _, tag := range tt.dst {
				if got := primary.digestOf(tag); got != want.Digest {
					t.Errorf("%s on the primary = %s, want %s", tag, got, want.Digest)
				}
			}
		})
	}
}
