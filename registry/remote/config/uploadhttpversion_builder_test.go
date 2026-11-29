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
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/config"
)

// This test lives outside package remote because that package's TestMain
// replaces http.DefaultTransport, which a nil BaseTransport falls back to.
func TestClientBuilder_UploadHTTPVersion_nilBaseTransport(t *testing.T) {
	t.Setenv("GODEBUG", "http2client=1,http2server=1")

	tests := []struct {
		version    string
		uploadWant string
	}{
		{"", "HTTP/1.1"},
		{"1.1", "HTTP/1.1"},
		{"2", "HTTP/2.0"},
	}
	for _, tt := range tests {
		t.Run("version="+tt.version, func(t *testing.T) {
			blob := []byte("hello world")
			desc := ocispec.Descriptor{
				MediaType: "test",
				Digest:    digest.FromBytes(blob),
				Size:      int64(len(blob)),
			}

			var mu sync.Mutex
			protos := map[string]string{}
			record := func(key string, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				protos[key] = r.Proto
			}
			const sessionPath = "/v2/test/blobs/uploads/session"
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v2/":
					record("ping", r)
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
					record("session POST", r)
					w.Header().Set("Location", sessionPath)
					w.WriteHeader(http.StatusAccepted)
				case r.Method == http.MethodPut && r.URL.Path == sessionPath:
					record("upload PUT", r)
					w.WriteHeader(http.StatusCreated)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			ts.EnableHTTP2 = true
			ts.StartTLS()
			t.Cleanup(ts.Close)

			host := strings.TrimPrefix(ts.URL, "https://")
			props, err := config.NewRegistryProperties(host+"/test", &config.RegistriesConfig{
				Registries: []config.Registry{{
					Prefix:            host,
					Insecure:          true,
					UploadHTTPVersion: tt.version,
				}},
				Aliases: map[string]string{},
			})
			if err != nil {
				t.Fatalf("NewRegistryProperties() error = %v", err)
			}
			builder := remote.NewClientBuilder()
			builder.BaseTransport = nil // falls back to http.DefaultTransport
			repo, err := builder.NewRepository(props)
			if err != nil {
				t.Fatalf("NewRepository() error = %v", err)
			}

			ctx := context.Background()
			if err := repo.Registry.Ping(ctx); err != nil {
				t.Fatalf("Ping() error = %v", err)
			}
			if err := repo.Blobs().Push(ctx, desc, bytes.NewReader(blob)); err != nil {
				t.Fatalf("Push() error = %v", err)
			}

			want := map[string]string{
				"ping":         "HTTP/2.0",
				"session POST": "HTTP/2.0",
				"upload PUT":   tt.uploadWant,
			}
			mu.Lock()
			defer mu.Unlock()
			for key, w := range want {
				if got := protos[key]; got != w {
					t.Errorf("%s proto = %q, want %q", key, got, w)
				}
			}
		})
	}
}
