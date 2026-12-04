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

package config_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/config"
)

// A registries.conf mirror must be asked for the reference with the matched
// prefix replaced by the mirror location, not for the repository of the
// rewritten primary location.
func TestClientBuilder_MirrorReplacesPrefix(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2}`)
	const wantPath = "/v2/cache/library/alpine/manifests/latest"
	var gotPaths []string
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		if r.URL.Path != wantPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(manifest).String())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(manifest)
	}))
	defer mirror.Close()
	primary := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer primary.Close()
	mirrorHost := mustHost(t, mirror.URL)
	primaryHost := mustHost(t, primary.URL)

	regConf := &config.RegistriesConfig{
		Registries: []config.Registry{{
			Prefix:   "docker.io",
			Location: primaryHost + "/dockerhub",
			Insecure: true,
			Mirrors:  []config.Mirror{{Location: mirrorHost + "/cache", Insecure: true}},
		}},
	}
	props, err := config.NewRegistryProperties("docker.io/library/alpine:latest", regConf)
	if err != nil {
		t.Fatalf("NewRegistryProperties() error = %v", err)
	}
	repo, err := remote.NewClientBuilder().NewRepository(props)
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	if _, err := repo.Resolve(context.Background(), "latest"); err != nil {
		t.Fatalf("Resolve() error = %v; mirror request paths = %v, want %q", err, gotPaths, wantPath)
	}
}

func mustHost(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}
