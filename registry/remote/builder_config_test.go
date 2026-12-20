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

package remote_test

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry/remote"
	remoteconfig "github.com/oras-project/oras-go/v3/registry/remote/config"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

func TestClientBuilder_NewRepository_RewrittenSourceReference(t *testing.T) {
	registries := &remoteconfig.RegistriesConfig{
		Aliases: map[string]string{
			"app": "charts.example.test/foo/app",
		},
		Registries: []remoteconfig.Registry{{
			Prefix:   "charts.example.test",
			Location: "localhost:5000",
		}},
	}
	noRewriteProps, err := remoteconfig.NewRegistryProperties("charts.example.test/foo/app", &remoteconfig.RegistriesConfig{
		Registries: []remoteconfig.Registry{{Prefix: "charts.example.test"}},
	})
	if err != nil {
		t.Fatalf("NewRegistryProperties() without a location rewrite error = %v", err)
	}
	if noRewriteProps.Source != (properties.Reference{}) {
		t.Fatalf("RegistryProperties.Source without a location rewrite = %#v, want zero value", noRewriteProps.Source)
	}
	props, err := remoteconfig.NewRegistryProperties("app", registries)
	if err != nil {
		t.Fatalf("NewRegistryProperties() error = %v", err)
	}
	wantSource := properties.Reference{
		Registry:   "charts.example.test",
		Repository: "foo/app",
	}
	if props.Source != wantSource {
		t.Fatalf("RegistryProperties.Source = %#v, want %#v", props.Source, wantSource)
	}
	repo, err := remote.NewClientBuilder().NewRepository(props)
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}

	tests := []struct {
		name      string
		reference string
		want      properties.Reference
		wantErr   bool
	}{
		{
			name:      "source tag is re-rooted",
			reference: "charts.example.test/foo/app:1.2.3",
			want: properties.Reference{
				Registry:   "localhost:5000",
				Repository: "foo/app",
				Tag:        "1.2.3",
			},
		},
		{
			name:      "source digest is re-rooted",
			reference: "charts.example.test/foo/app@sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9",
			want: properties.Reference{
				Registry:   "localhost:5000",
				Repository: "foo/app",
				Digest:     "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9",
			},
		},
		{
			name:      "unrelated registry is rejected",
			reference: "other.example.test/foo/app:1.2.3",
			wantErr:   true,
		},
		{
			name:      "unrelated repository is rejected",
			reference: "charts.example.test/other/app:1.2.3",
			wantErr:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := repo.ParseReference(tt.reference)
			if tt.wantErr {
				if !errors.Is(err, errdef.ErrInvalidReference) {
					t.Fatalf("ParseReference() error = %v, want %v", err, errdef.ErrInvalidReference)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseReference() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("ParseReference() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestClientBuilder_NewRepository_MirrorCertsDir(t *testing.T) {
	manifestBytes := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[]}`)
	wantDigest := digest.FromBytes(manifestBytes)

	mirrorSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/foo/app/manifests/1.2.3":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Content-Length", strconv.Itoa(len(manifestBytes)))
			w.Header().Set("Docker-Content-Digest", wantDigest.String())
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(manifestBytes)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mirrorSrv.Close()

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer primarySrv.Close()

	mirrorURL, err := url.Parse(mirrorSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	primaryURL, err := url.Parse(primarySrv.URL)
	if err != nil {
		t.Fatal(err)
	}

	certsDir := t.TempDir()
	mirrorCertDir := filepath.Join(certsDir, mirrorURL.Host)
	if err := os.MkdirAll(mirrorCertDir, 0755); err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: mirrorSrv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(mirrorCertDir, "ca.crt"), certPEM, 0644); err != nil {
		t.Fatal(err)
	}

	configs := &remoteconfig.Configs{
		RegistriesConfig: &remoteconfig.RegistriesConfig{
			Registries: []remoteconfig.Registry{{
				Prefix:   "primary.example.test",
				Location: primaryURL.Host,
				Insecure: true,
				Mirrors: []remoteconfig.Mirror{{
					Location: mirrorURL.Host,
				}},
			}},
			Aliases: map[string]string{},
		},
		CertsDirPaths: []string{certsDir},
	}

	props, err := configs.RegistryProperties("primary.example.test/foo/app:1.2.3")
	if err != nil {
		t.Fatalf("RegistryProperties() error = %v", err)
	}
	props.Transport.PlainHTTP = true

	builder := remote.NewClientBuilder()
	base := &http.Transport{}
	defer base.CloseIdleConnections()
	builder.BaseTransport = base

	repo, err := builder.NewRepository(props)
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}

	desc, err := repo.Resolve(context.Background(), "1.2.3")
	if err != nil {
		t.Fatalf("Resolve() error = %v, want mirror TLS cert from certs.d to succeed", err)
	}
	if desc.Digest != wantDigest {
		t.Errorf("Resolve() digest = %s, want %s", desc.Digest, wantDigest)
	}
}
