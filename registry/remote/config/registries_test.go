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

package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/internal/configpaths"
)

func TestLoadRegistriesConfig(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		want        *RegistriesConfig
		wantErr     bool
		errContains string
	}{
		{
			name: "valid basic config",
			content: `
unqualified-search-registries = ["docker.io", "quay.io"]
short-name-mode = "permissive"

[[registry]]
prefix = "docker.io"
location = "registry-1.docker.io"
insecure = false
blocked = false

[aliases]
"alpine" = "docker.io/library/alpine"
`,
			want: &RegistriesConfig{
				UnqualifiedSearchRegistries: []string{"docker.io", "quay.io"},
				ShortNameMode:               "permissive",
				Registries: []Registry{
					{
						Prefix:   "docker.io",
						Location: "registry-1.docker.io",
						Insecure: false,
						Blocked:  false,
					},
				},
				Aliases: map[string]string{
					"alpine": "docker.io/library/alpine",
				},
			},
			wantErr: false,
		},
		{
			name: "config with mirrors",
			content: `
[[registry]]
prefix = "docker.io"
location = "registry-1.docker.io"

[[registry.mirror]]
location = "mirror.gcr.io"
insecure = false
pull-from-mirror = "all"

[[registry.mirror]]
location = "mirror2.example.com"
insecure = true
pull-from-mirror = "digest-only"
`,
			want: &RegistriesConfig{
				Registries: []Registry{
					{
						Prefix:   "docker.io",
						Location: "registry-1.docker.io",
						Mirrors: []Mirror{
							{
								Location:       "mirror.gcr.io",
								Insecure:       false,
								PullFromMirror: "all",
							},
							{
								Location:       "mirror2.example.com",
								Insecure:       true,
								PullFromMirror: "digest-only",
							},
						},
					},
				},
				Aliases: map[string]string{},
			},
			wantErr: false,
		},
		{
			name: "config with blocked registry",
			content: `
[[registry]]
prefix = "malicious.registry.com"
blocked = true
`,
			want: &RegistriesConfig{
				Registries: []Registry{
					{
						Prefix:  "malicious.registry.com",
						Blocked: true,
					},
				},
				Aliases: map[string]string{},
			},
			wantErr: false,
		},
		{
			name: "config with wildcard prefix",
			content: `
[[registry]]
prefix = "*.example.com"
insecure = true
`,
			want: &RegistriesConfig{
				Registries: []Registry{
					{
						Prefix:   "*.example.com",
						Insecure: true,
					},
				},
				Aliases: map[string]string{},
			},
			wantErr: false,
		},
		{
			name: "registry without prefix uses location",
			content: `
[[registry]]
location = "localhost:5000"
insecure = true
`,
			want: &RegistriesConfig{
				Registries: []Registry{
					{
						Prefix:   "localhost:5000",
						Location: "localhost:5000",
						Insecure: true,
					},
				},
				Aliases: map[string]string{},
			},
			wantErr: false,
		},
		{
			name: "config with mirror-by-digest-only",
			content: `
[[registry]]
prefix = "docker.io"
mirror-by-digest-only = true

[[registry.mirror]]
location = "mirror.example.com"
`,
			want: &RegistriesConfig{
				Registries: []Registry{
					{
						Prefix:             "docker.io",
						MirrorByDigestOnly: true,
						Mirrors: []Mirror{
							{
								Location: "mirror.example.com",
							},
						},
					},
				},
				Aliases: map[string]string{},
			},
			wantErr: false,
		},
		{
			name: "config with oras-specific attributes",
			content: `
[[registry]]
prefix = "referrers-supported.example.com"
referrers-api = "supported"

[[registry]]
prefix = "referrers-unsupported.example.com"
referrers-api = "unsupported"
`,
			want: &RegistriesConfig{
				Registries: []Registry{
					{
						Prefix:       "referrers-supported.example.com",
						ReferrersAPI: "supported",
					},
					{
						Prefix:       "referrers-unsupported.example.com",
						ReferrersAPI: "unsupported",
					},
				},
				Aliases: map[string]string{},
			},
			wantErr: false,
		},
		{
			name:    "empty config",
			content: "",
			want: &RegistriesConfig{
				Aliases: map[string]string{},
			},
			wantErr: false,
		},
		{
			name:        "invalid TOML",
			content:     "this is not valid toml [[[",
			wantErr:     true,
			errContains: "failed to parse",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temp file
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "registries.conf")
			if err := os.WriteFile(configPath, []byte(tt.content), 0644); err != nil {
				t.Fatalf("failed to write test config: %v", err)
			}

			got, err := LoadRegistriesConfig(configPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("LoadRegistriesConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errContains != "" {
				if err == nil || !contains(err.Error(), tt.errContains) {
					t.Errorf("LoadRegistriesConfig() error = %v, want error containing %q", err, tt.errContains)
				}
				return
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("LoadRegistriesConfig() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestLoadRegistriesConfig_FileNotFound(t *testing.T) {
	_, err := LoadRegistriesConfig("/nonexistent/path/registries.conf")
	if err == nil {
		t.Error("LoadRegistriesConfig() expected error for nonexistent file")
	}
}

func TestLoadRegistriesConfig_TrailingSlash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registries.conf")
	content := `unqualified-search-registries = ["search.example.com/"]

[[registry]]
prefix = "blocked.example.com/"
blocked = true

[[registry]]
prefix = "docker.io"
location = "internal.example.com/"

[[registry]]
prefix = "example.com"
[[registry.mirror]]
location = "mirror.example.com/"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := LoadRegistriesConfig(path)
	if err != nil {
		t.Fatalf("LoadRegistriesConfig() error = %v", err)
	}
	if !config.IsBlocked("blocked.example.com/repo:v1") {
		t.Error("IsBlocked() = false for a prefix with a trailing slash, want true")
	}
	if got, want := config.RewriteReference("docker.io/nginx:latest"), "internal.example.com/nginx:latest"; got != want {
		t.Errorf("RewriteReference() = %q, want %q", got, want)
	}
	if mirrors := config.GetMirrors("example.com/app:v1"); len(mirrors) != 1 || mirrors[0].Location != "mirror.example.com" {
		t.Errorf("GetMirrors() = %+v, want one mirror at mirror.example.com", mirrors)
	}
	if got := config.UnqualifiedSearchRegistries; len(got) != 1 || got[0] != "search.example.com" {
		t.Errorf("UnqualifiedSearchRegistries = %v, want [search.example.com]", got)
	}
}

func TestRegistriesConfig_FindRegistry(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
			{Prefix: "docker.io/library", Location: "library-mirror.example.com"},
			{Prefix: "quay.io", Insecure: true},
			{Prefix: "*.internal.example.com", Insecure: true},
			{Prefix: "registry.example.com:5000", Location: "localhost:5000"},
		},
	}

	tests := []struct {
		name       string
		ref        string
		wantPrefix string
		wantNil    bool
	}{
		{
			name:       "exact match",
			ref:        "docker.io/nginx:latest",
			wantPrefix: "docker.io",
		},
		{
			name:       "longer prefix match",
			ref:        "docker.io/library/alpine:latest",
			wantPrefix: "docker.io/library",
		},
		{
			name:       "match with port",
			ref:        "registry.example.com:5000/myimage:v1",
			wantPrefix: "registry.example.com:5000",
		},
		{
			name:       "wildcard match",
			ref:        "sub.internal.example.com/image:tag",
			wantPrefix: "*.internal.example.com",
		},
		{
			name:       "wildcard match nested",
			ref:        "deep.sub.internal.example.com/image:tag",
			wantPrefix: "*.internal.example.com",
		},
		{
			name:    "no match",
			ref:     "gcr.io/myproject/myimage",
			wantNil: true,
		},
		{
			name:       "quay.io match",
			ref:        "quay.io/coreos/etcd:v3.4.0",
			wantPrefix: "quay.io",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := config.FindRegistry(tt.ref)
			if tt.wantNil {
				if got != nil {
					t.Errorf("FindRegistry(%q) = %+v, want nil", tt.ref, got)
				}
				return
			}
			if got == nil {
				t.Errorf("FindRegistry(%q) = nil, want prefix %q", tt.ref, tt.wantPrefix)
				return
			}
			if got.Prefix != tt.wantPrefix {
				t.Errorf("FindRegistry(%q).Prefix = %q, want %q", tt.ref, got.Prefix, tt.wantPrefix)
			}
		})
	}
}

func TestRegistriesConfig_FindRegistry_NilConfig(t *testing.T) {
	var config *RegistriesConfig
	got := config.FindRegistry("docker.io/nginx")
	if got != nil {
		t.Errorf("FindRegistry() on nil config = %+v, want nil", got)
	}
}

func TestRegistriesConfig_ResolveAlias(t *testing.T) {
	config := &RegistriesConfig{
		Aliases: map[string]string{
			"alpine":       "docker.io/library/alpine",
			"nginx":        "docker.io/library/nginx",
			"myapp":        "quay.io/myorg/myapp",
			"complex/name": "registry.example.com/path/to/image",
			"erased":       "",
		},
	}

	tests := []struct {
		name      string
		shortName string
		want      string
		wantOk    bool
	}{
		{
			name:      "empty value erases the alias",
			shortName: "erased",
			want:      "",
			wantOk:    false,
		},
		{
			name:      "existing alias",
			shortName: "alpine",
			want:      "docker.io/library/alpine",
			wantOk:    true,
		},
		{
			name:      "another alias",
			shortName: "myapp",
			want:      "quay.io/myorg/myapp",
			wantOk:    true,
		},
		{
			name:      "alias with slash",
			shortName: "complex/name",
			want:      "registry.example.com/path/to/image",
			wantOk:    true,
		},
		{
			name:      "nonexistent alias",
			shortName: "unknown",
			want:      "",
			wantOk:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := config.ResolveAlias(tt.shortName)
			if ok != tt.wantOk {
				t.Errorf("ResolveAlias(%q) ok = %v, want %v", tt.shortName, ok, tt.wantOk)
			}
			if got != tt.want {
				t.Errorf("ResolveAlias(%q) = %q, want %q", tt.shortName, got, tt.want)
			}
		})
	}
}

func TestRegistriesConfig_ResolveAlias_NilConfig(t *testing.T) {
	var config *RegistriesConfig
	_, ok := config.ResolveAlias("alpine")
	if ok {
		t.Error("ResolveAlias() on nil config should return false")
	}

	config = &RegistriesConfig{Aliases: nil}
	_, ok = config.ResolveAlias("alpine")
	if ok {
		t.Error("ResolveAlias() with nil aliases should return false")
	}
}

func TestRegistriesConfig_ResolveAlias_ErasedByDropIn(t *testing.T) {
	base := &RegistriesConfig{Aliases: map[string]string{"myapp": "docker.io/library/myapp"}}
	dropIn := &RegistriesConfig{Aliases: map[string]string{"myapp": ""}}

	merged := mergeRegistriesConfig(base, dropIn)
	if got, ok := merged.ResolveAlias("myapp"); ok {
		t.Errorf("ResolveAlias(%q) = %q, true; want the alias erased by the drop-in", "myapp", got)
	}
}

func TestRegistriesConfig_IsBlocked(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "blocked.registry.com", Blocked: true},
			{Prefix: "allowed.registry.com", Blocked: false},
			{Prefix: "*.blocked.example.com", Blocked: true},
		},
	}

	tests := []struct {
		name string
		ref  string
		want bool
	}{
		{
			name: "blocked registry",
			ref:  "blocked.registry.com/image:tag",
			want: true,
		},
		{
			name: "allowed registry",
			ref:  "allowed.registry.com/image:tag",
			want: false,
		},
		{
			name: "wildcard blocked",
			ref:  "sub.blocked.example.com/image:tag",
			want: true,
		},
		{
			name: "unknown registry",
			ref:  "unknown.registry.com/image:tag",
			want: false,
		},
		{
			name: "blocked registry mixed-case host",
			ref:  "Blocked.Registry.COM/image:tag",
			want: true,
		},
		{
			name: "wildcard blocked mixed-case host",
			ref:  "Sub.Blocked.Example.COM/image:tag",
			want: true,
		},
		{
			name: "blocked registry with oci scheme",
			ref:  "oci://blocked.registry.com/image:tag",
			want: true,
		},
		{
			name: "wildcard blocked with https scheme",
			ref:  "https://sub.blocked.example.com/image:tag",
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := config.IsBlocked(tt.ref)
			if got != tt.want {
				t.Errorf("IsBlocked(%q) = %v, want %v", tt.ref, got, tt.want)
			}
		})
	}
}

func TestRegistriesConfig_GetMirrors(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{
				Prefix: "docker.io",
				Mirrors: []Mirror{
					{Location: "mirror1.example.com", PullFromMirror: "all"},
					{Location: "mirror2.example.com", PullFromMirror: "digest-only"},
				},
			},
			{
				Prefix:  "quay.io",
				Mirrors: []Mirror{},
			},
		},
	}

	tests := []struct {
		name    string
		ref     string
		wantLen int
	}{
		{
			name:    "registry with mirrors",
			ref:     "docker.io/nginx:latest",
			wantLen: 2,
		},
		{
			name:    "registry with mirrors and oci scheme",
			ref:     "oci://docker.io/nginx:latest",
			wantLen: 2,
		},
		{
			name:    "registry without mirrors",
			ref:     "quay.io/coreos/etcd:v3.4.0",
			wantLen: 0,
		},
		{
			name:    "unknown registry",
			ref:     "gcr.io/myproject/image",
			wantLen: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := config.GetMirrors(tt.ref)
			if len(got) != tt.wantLen {
				t.Errorf("GetMirrors(%q) returned %d mirrors, want %d", tt.ref, len(got), tt.wantLen)
			}
		})
	}
}

func TestRegistriesConfig_RewriteReference(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
			{Prefix: "docker.io/library", Location: "library-mirror.example.com"},
			{Prefix: "quay.io", Location: ""}, // No location, should not rewrite
			{Prefix: "*.internal.example.com", Location: "internal-mirror.example.com"},
			{Prefix: "*.nolocation.example.com"},
			{Prefix: "*.proxied.example.com", Location: "mirror.example.com/proxy"},
			{Prefix: "example.com/team/app", Location: "mirror.example.com/team/app"},
		},
	}

	tests := []struct {
		name string
		ref  string
		want string
	}{
		{
			name: "rewrite with location",
			ref:  "docker.io/nginx:latest",
			want: "registry-1.docker.io/nginx:latest",
		},
		{
			name: "rewrite longer prefix",
			ref:  "docker.io/library/alpine:latest",
			want: "library-mirror.example.com/alpine:latest",
		},
		{
			name: "no location - no rewrite",
			ref:  "quay.io/coreos/etcd:v3.4.0",
			want: "quay.io/coreos/etcd:v3.4.0",
		},
		{
			name: "wildcard prefix",
			ref:  "sub.internal.example.com/image:tag",
			want: "internal-mirror.example.com/image:tag",
		},
		{
			name: "wildcard prefix - nested subdomain",
			ref:  "a.b.internal.example.com/org/image:tag",
			want: "internal-mirror.example.com/org/image:tag",
		},
		{
			name: "wildcard prefix - port is kept",
			ref:  "sub.internal.example.com:5000/image:tag",
			want: "internal-mirror.example.com:5000/image:tag",
		},
		{
			name: "wildcard prefix - mixed-case host and scheme",
			ref:  "oci://Sub.Internal.Example.com/image:Tag",
			want: "internal-mirror.example.com/image:Tag",
		},
		{
			name: "wildcard prefix - namespaced location and digest",
			ref:  "sub.proxied.example.com/org/image@sha256:abc123",
			want: "mirror.example.com/proxy/org/image@sha256:abc123",
		},
		{
			name: "wildcard prefix - no location - no rewrite",
			ref:  "sub.nolocation.example.com/image:tag",
			want: "sub.nolocation.example.com/image:tag",
		},
		{
			name: "unknown registry - no rewrite",
			ref:  "gcr.io/myproject/image:v1",
			want: "gcr.io/myproject/image:v1",
		},
		{
			name: "rewrite mixed-case host",
			ref:  "Docker.IO/library/alpine:Latest",
			want: "library-mirror.example.com/alpine:Latest",
		},
		{
			name: "rewrite digest under a repository prefix",
			ref:  "example.com/team/app@sha256:abc123",
			want: "mirror.example.com/team/app@sha256:abc123",
		},
		{
			name: "rewrite with oci scheme",
			ref:  "oci://docker.io/library/alpine:latest",
			want: "library-mirror.example.com/alpine:latest",
		},
		{
			name: "rewrite with https scheme",
			ref:  "https://example.com/team/app@sha256:abc123",
			want: "mirror.example.com/team/app@sha256:abc123",
		},
		{
			name: "rewrite with uppercase OCI scheme",
			ref:  "OCI://docker.io/library/alpine:latest",
			want: "library-mirror.example.com/alpine:latest",
		},
		{
			name: "rewrite with uppercase HTTP scheme",
			ref:  "HTTP://docker.io/library/alpine:Latest",
			want: "library-mirror.example.com/alpine:Latest",
		},
		{
			name: "rewrite with uppercase HTTPS scheme",
			ref:  "HTTPS://example.com/team/app@sha256:abc123",
			want: "mirror.example.com/team/app@sha256:abc123",
		},
		{
			name: "rewrite with mixed-case OCI scheme",
			ref:  "OcI://docker.io/library/alpine:latest",
			want: "library-mirror.example.com/alpine:latest",
		},
		{
			name: "rewrite with mixed-case HTTP scheme",
			ref:  "HtTp://docker.io/library/alpine:Latest",
			want: "library-mirror.example.com/alpine:Latest",
		},
		{
			name: "rewrite with mixed-case HTTPS scheme",
			ref:  "HtTpS://example.com/team/app@sha256:abc123",
			want: "mirror.example.com/team/app@sha256:abc123",
		},
		{
			name: "no location with uppercase scheme - unchanged",
			ref:  "OCI://quay.io/coreos/etcd:v3.4.0",
			want: "OCI://quay.io/coreos/etcd:v3.4.0",
		},
		{
			name: "no location with oci scheme - unchanged",
			ref:  "oci://quay.io/coreos/etcd:v3.4.0",
			want: "oci://quay.io/coreos/etcd:v3.4.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := config.RewriteReference(tt.ref)
			if got != tt.want {
				t.Errorf("RewriteReference(%q) = %q, want %q", tt.ref, got, tt.want)
			}
		})
	}
}

func TestRegistry_GetLocation(t *testing.T) {
	tests := []struct {
		name     string
		registry Registry
		want     string
	}{
		{
			name:     "with location",
			registry: Registry{Prefix: "docker.io", Location: "registry-1.docker.io"},
			want:     "registry-1.docker.io",
		},
		{
			name:     "without location",
			registry: Registry{Prefix: "quay.io"},
			want:     "quay.io",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.registry.GetLocation()
			if got != tt.want {
				t.Errorf("GetLocation() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMatchesPrefix(t *testing.T) {
	tests := []struct {
		name   string
		ref    string
		prefix string
		want   bool
	}{
		{
			name:   "exact match",
			ref:    "docker.io",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "prefix with path",
			ref:    "docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "prefix with tag",
			ref:    "docker.io:latest",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "wildcard match",
			ref:    "sub.example.com/image",
			prefix: "*.example.com",
			want:   true,
		},
		{
			name:   "wildcard nested",
			ref:    "deep.sub.example.com/image",
			prefix: "*.example.com",
			want:   true,
		},
		{
			name:   "wildcard host with port",
			ref:    "sub.example.com:5000/image:tag",
			prefix: "*.example.com",
			want:   true,
		},
		{
			name:   "wildcard no match",
			ref:    "other.domain.com/image",
			prefix: "*.example.com",
			want:   false,
		},
		{
			name:   "wildcard no match with port",
			ref:    "sub.example.com.evil.com:5000/image",
			prefix: "*.example.com",
			want:   false,
		},
		{
			name:   "no match different registry",
			ref:    "quay.io/image",
			prefix: "docker.io",
			want:   false,
		},
		{
			name:   "partial string no match",
			ref:    "docker.io.evil.com/image",
			prefix: "docker.io",
			want:   false,
		},
		{
			name:   "mixed-case ref host",
			ref:    "Docker.IO/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "mixed-case prefix host",
			ref:    "localhost:5000/nginx",
			prefix: "LocalHost:5000",
			want:   true,
		},
		{
			name:   "wildcard mixed-case host",
			ref:    "Sub.Example.COM/image",
			prefix: "*.example.com",
			want:   true,
		},
		{
			name:   "digest under a repository prefix",
			ref:    "example.com/team/app@sha256:abc123",
			prefix: "example.com/team/app",
			want:   true,
		},
		{
			name:   "digest under a longer repository name",
			ref:    "example.com/team/application@sha256:abc123",
			prefix: "example.com/team/app",
			want:   false,
		},
		{
			name:   "tag case is significant",
			ref:    "docker.io/nginx:Latest",
			prefix: "docker.io/nginx:latest",
			want:   false,
		},
		{
			name:   "uppercase OCI scheme",
			ref:    "OCI://docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "uppercase HTTP scheme",
			ref:    "HTTP://docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "uppercase HTTPS scheme",
			ref:    "HTTPS://docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "mixed-case OCI scheme",
			ref:    "OcI://docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "mixed-case HTTP scheme",
			ref:    "HtTp://docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "mixed-case HTTPS scheme",
			ref:    "HtTpS://docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "lowercase oci scheme",
			ref:    "oci://docker.io/nginx",
			prefix: "docker.io",
			want:   true,
		},
		{
			name:   "chained schemes do not match",
			ref:    "http://https://docker.io/nginx",
			prefix: "docker.io",
			want:   false,
		},
		{
			name:   "repeated scheme does not match",
			ref:    "https://https://docker.io/nginx",
			prefix: "docker.io",
			want:   false,
		},
		{
			name:   "chained schemes do not match a prefix of the second scheme",
			ref:    "oci://https://docker.io/nginx",
			prefix: "https://docker.io",
			want:   false,
		},
		{
			name:   "uppercase scheme with wrong registry - no match",
			ref:    "OCI://quay.io/image",
			prefix: "docker.io",
			want:   false,
		},
		{
			name:   "uppercase scheme with wildcard prefix",
			ref:    "HTTPS://sub.example.com/image",
			prefix: "*.example.com",
			want:   true,
		},
		{
			name:   "ipv6 ref mixed-case",
			ref:    "[FE80:AB::1]:5000/repo",
			prefix: "[fe80:ab::1]:5000",
			want:   true,
		},
		{
			name:   "ipv6 prefix mixed-case",
			ref:    "[fe80:ab::1]:5000/repo",
			prefix: "[FE80:AB::1]:5000",
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matchesPrefix(tt.ref, tt.prefix)
			if got != tt.want {
				t.Errorf("matchesPrefix(%q, %q) = %v, want %v", tt.ref, tt.prefix, got, tt.want)
			}
		})
	}
}

func TestReplacePrefix(t *testing.T) {
	tests := []struct {
		name     string
		ref      string
		prefix   string
		location string
		want     string
		wantOK   bool
	}{
		{
			name:     "lowercase oci scheme",
			ref:      "oci://docker.io/library/alpine:latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "registry-1.docker.io/library/alpine:latest",
			wantOK:   true,
		},
		{
			name:     "uppercase OCI scheme",
			ref:      "OCI://docker.io/library/alpine:latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "registry-1.docker.io/library/alpine:latest",
			wantOK:   true,
		},
		{
			name:     "uppercase HTTP scheme preserves tag case",
			ref:      "HTTP://docker.io/library/alpine:Latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "registry-1.docker.io/library/alpine:Latest",
			wantOK:   true,
		},
		{
			name:     "uppercase HTTPS scheme",
			ref:      "HTTPS://docker.io/library/alpine:latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "registry-1.docker.io/library/alpine:latest",
			wantOK:   true,
		},
		{
			name:     "mixed-case OCI scheme",
			ref:      "OcI://docker.io/library/alpine:latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "registry-1.docker.io/library/alpine:latest",
			wantOK:   true,
		},
		{
			name:     "mixed-case HTTP scheme preserves tag case",
			ref:      "HtTp://docker.io/library/alpine:Latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "registry-1.docker.io/library/alpine:Latest",
			wantOK:   true,
		},
		{
			name:     "mixed-case HTTPS scheme",
			ref:      "HtTpS://docker.io/library/alpine:latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "registry-1.docker.io/library/alpine:latest",
			wantOK:   true,
		},
		{
			name:     "uppercase scheme wrong registry - no replace",
			ref:      "OCI://quay.io/coreos/etcd:v3.4.0",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "OCI://quay.io/coreos/etcd:v3.4.0",
			wantOK:   false,
		},
		{
			name:     "chained schemes are not rewritten",
			ref:      "oci://https://docker.io/library/alpine:latest",
			prefix:   "docker.io",
			location: "registry-1.docker.io",
			want:     "oci://https://docker.io/library/alpine:latest",
			wantOK:   false,
		},
		{
			name:     "chained schemes are not rewritten onto the second scheme",
			ref:      "oci://https://docker.io/library/alpine:latest",
			prefix:   "https://docker.io",
			location: "mirror.example",
			want:     "oci://https://docker.io/library/alpine:latest",
			wantOK:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := replacePrefix(tt.ref, tt.prefix, tt.location)
			if ok != tt.wantOK {
				t.Errorf("replacePrefix(%q, %q, %q) ok = %v, want %v", tt.ref, tt.prefix, tt.location, ok, tt.wantOK)
			}
			if got != tt.want {
				t.Errorf("replacePrefix(%q, %q, %q) = %q, want %q", tt.ref, tt.prefix, tt.location, got, tt.want)
			}
		})
	}
}

func TestExtractHost(t *testing.T) {
	tests := []struct {
		name string
		ref  string
		want string
	}{
		{
			name: "simple host",
			ref:  "docker.io",
			want: "docker.io",
		},
		{
			name: "host with path",
			ref:  "docker.io/library/alpine",
			want: "docker.io",
		},
		{
			name: "host with port",
			ref:  "localhost:5000/image",
			want: "localhost:5000",
		},
		{
			name: "host with tag",
			ref:  "docker.io/nginx:latest",
			want: "docker.io",
		},
		{
			name: "host with digest",
			ref:  "docker.io/nginx@sha256:abc123",
			want: "docker.io",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractHost(tt.ref)
			if got != tt.want {
				t.Errorf("extractHost(%q) = %q, want %q", tt.ref, got, tt.want)
			}
		})
	}
}

func TestLowerHost(t *testing.T) {
	tests := []struct {
		name string
		ref  string
		want string
	}{
		{
			name: "ipv6 host uppercase with port and path",
			ref:  "[FE80:AB::1]:5000/repo",
			want: "[fe80:ab::1]:5000/repo",
		},
		{
			name: "ipv6 host uppercase with path without port",
			ref:  "[FE80:AB::1]/repo",
			want: "[fe80:ab::1]/repo",
		},
		{
			name: "ipv6 host bare",
			ref:  "[FE80:AB::1]",
			want: "[fe80:ab::1]",
		},
		{
			name: "ipv6 host with tag preserved",
			ref:  "[FE80:AB::1]:5000/repo:Tag",
			want: "[fe80:ab::1]:5000/repo:Tag",
		},
		{
			name: "standard hostname with port and repo",
			ref:  "localhost:5000/repo",
			want: "localhost:5000/repo",
		},
		{
			name: "standard mixed-case hostname with port and repo",
			ref:  "LocalHost:5000/Repo",
			want: "localhost:5000/Repo",
		},
		{
			name: "short-name with uppercase tag",
			ref:  "myimage:V1",
			want: "myimage:V1",
		},
		{
			name: "uppercase short-name with tag",
			ref:  "MyImage:V1",
			want: "myimage:V1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := lowerHost(tt.ref)
			if got != tt.want {
				t.Errorf("lowerHost(%q) = %q, want %q", tt.ref, got, tt.want)
			}
		})
	}
}

func TestMergeRegistriesConfig(t *testing.T) {
	base := &RegistriesConfig{
		UnqualifiedSearchRegistries: []string{"docker.io"},
		ShortNameMode:               "permissive",
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
			{Prefix: "quay.io", Insecure: false},
		},
		Aliases: map[string]string{
			"alpine": "docker.io/library/alpine",
			"nginx":  "docker.io/library/nginx",
		},
	}

	dropIn := &RegistriesConfig{
		UnqualifiedSearchRegistries: []string{"quay.io", "docker.io"},
		ShortNameMode:               "enforcing",
		Registries: []Registry{
			{Prefix: "quay.io", Insecure: true},           // Override
			{Prefix: "gcr.io", Location: "mirror.gcr.io"}, // Add new
		},
		Aliases: map[string]string{
			"nginx":  "quay.io/nginx/nginx",      // Override
			"ubuntu": "docker.io/library/ubuntu", // Add new
		},
	}

	result := mergeRegistriesConfig(base, dropIn)

	// Check search registries override
	if !reflect.DeepEqual(result.UnqualifiedSearchRegistries, []string{"quay.io", "docker.io"}) {
		t.Errorf("UnqualifiedSearchRegistries = %v, want [quay.io docker.io]", result.UnqualifiedSearchRegistries)
	}

	// Check short name mode override
	if result.ShortNameMode != "enforcing" {
		t.Errorf("ShortNameMode = %q, want %q", result.ShortNameMode, "enforcing")
	}

	// Check registries
	if len(result.Registries) != 3 {
		t.Errorf("len(Registries) = %d, want 3", len(result.Registries))
	}

	// Check quay.io was overridden
	var quayReg *Registry
	for i := range result.Registries {
		if result.Registries[i].Prefix == "quay.io" {
			quayReg = &result.Registries[i]
			break
		}
	}
	if quayReg == nil || !quayReg.Insecure {
		t.Error("quay.io registry should be insecure after merge")
	}

	// Check aliases
	if result.Aliases["nginx"] != "quay.io/nginx/nginx" {
		t.Errorf("Aliases[nginx] = %q, want %q", result.Aliases["nginx"], "quay.io/nginx/nginx")
	}
	if result.Aliases["alpine"] != "docker.io/library/alpine" {
		t.Errorf("Aliases[alpine] = %q, want %q", result.Aliases["alpine"], "docker.io/library/alpine")
	}
	if result.Aliases["ubuntu"] != "docker.io/library/ubuntu" {
		t.Errorf("Aliases[ubuntu] = %q, want %q", result.Aliases["ubuntu"], "docker.io/library/ubuntu")
	}
}

func TestMergeRegistriesConfig_CaseInsensitivePrefix(t *testing.T) {
	tests := []struct {
		name       string
		basePrefix string
		dropPrefix string
		wantMerged bool
	}{
		{
			name:       "host case differs",
			basePrefix: "registry.example.com",
			dropPrefix: "Registry.Example.COM",
			wantMerged: true,
		},
		{
			name:       "host and port case differs",
			basePrefix: "Registry.Example.com:5000",
			dropPrefix: "registry.example.com:5000",
			wantMerged: true,
		},
		{
			name:       "wildcard host case differs",
			basePrefix: "*.example.com",
			dropPrefix: "*.Example.COM",
			wantMerged: true,
		},
		{
			name:       "repository path case is significant",
			basePrefix: "registry.example.com/Team",
			dropPrefix: "registry.example.com/team",
			wantMerged: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &RegistriesConfig{
				Registries: []Registry{
					{Prefix: tt.basePrefix},
				},
			}
			dropIn := &RegistriesConfig{
				Registries: []Registry{
					{Prefix: tt.dropPrefix, Blocked: true},
				},
			}

			result := mergeRegistriesConfig(base, dropIn)
			if tt.wantMerged {
				if len(result.Registries) != 1 {
					t.Fatalf("len(Registries) = %d, want 1: %v", len(result.Registries), result.Registries)
				}
				if got := result.Registries[0]; !reflect.DeepEqual(got, dropIn.Registries[0]) {
					t.Errorf("Registries[0] = %+v, want drop-in entry %+v", got, dropIn.Registries[0])
				}
				// The drop-in's blocked=true must win over the base entry.
				if !result.IsBlocked(tt.basePrefix + "/foo:v1") {
					t.Errorf("IsBlocked(%q) = false, want true", tt.basePrefix+"/foo:v1")
				}
			} else {
				if len(result.Registries) != 2 {
					t.Fatalf("len(Registries) = %d, want 2: %v", len(result.Registries), result.Registries)
				}
			}
		})
	}
}

func TestLoadSystemRegistriesConfig_NotFound(t *testing.T) {
	// Save and restore system paths
	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()

	// Set to nonexistent paths
	systemRegistriesConfPath = "/nonexistent/registries.conf"
	systemRegistriesConfDirPath = "/nonexistent/registries.conf.d"

	// Also ensure user config doesn't exist by using a test that doesn't have HOME set properly
	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", "/nonexistent")
	defer os.Setenv("HOME", oldHome)

	_, err := LoadSystemRegistriesConfig()
	if err != ErrRegistriesConfigNotFound {
		t.Errorf("LoadSystemRegistriesConfig() error = %v, want %v", err, ErrRegistriesConfigNotFound)
	}
}

func TestLoadSystemRegistriesConfig_InvalidUserConfig(t *testing.T) {
	tmpDir := t.TempDir()

	// A valid system config, so that the user config is merged on top of it.
	sysConfigPath := filepath.Join(tmpDir, "registries.conf")
	sysConfig := `
[[registry]]
prefix = "docker.io"
location = "registry-1.docker.io"
`
	if err := os.WriteFile(sysConfigPath, []byte(sysConfig), 0644); err != nil {
		t.Fatal(err)
	}

	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()
	systemRegistriesConfPath = sysConfigPath
	systemRegistriesConfDirPath = filepath.Join(tmpDir, "nonexistent.d")

	homeDir := filepath.Join(tmpDir, "home")
	userConfigDir := filepath.Join(homeDir, ".config", "containers")
	if err := os.MkdirAll(userConfigDir, 0755); err != nil {
		t.Fatal(err)
	}
	userConfigPath := filepath.Join(userConfigDir, "registries.conf")
	if err := os.WriteFile(userConfigPath, []byte("[[registry]\nprefix = \"docker.io\"\nblocked = true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)

	_, err := LoadSystemRegistriesConfig()
	if err == nil {
		t.Fatal("LoadSystemRegistriesConfig() error = nil, want a parse error for the user registries.conf")
	}
	if !strings.Contains(err.Error(), userConfigPath) {
		t.Errorf("LoadSystemRegistriesConfig() error = %v, want it to name %s", err, userConfigPath)
	}
}

func TestLoadSystemRegistriesConfig_WithDropIns(t *testing.T) {
	// Create temp directories
	tmpDir := t.TempDir()
	confDir := filepath.Join(tmpDir, "registries.conf.d")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatalf("failed to create conf.d directory: %v", err)
	}

	// Create base config
	baseConfig := `
unqualified-search-registries = ["docker.io"]
short-name-mode = "permissive"

[[registry]]
prefix = "docker.io"
location = "registry-1.docker.io"
`
	baseConfigPath := filepath.Join(tmpDir, "registries.conf")
	if err := os.WriteFile(baseConfigPath, []byte(baseConfig), 0644); err != nil {
		t.Fatalf("failed to write base config: %v", err)
	}

	// Create drop-in config
	dropInConfig := `
[[registry]]
prefix = "quay.io"
insecure = true
`
	dropInPath := filepath.Join(confDir, "01-quay.conf")
	if err := os.WriteFile(dropInPath, []byte(dropInConfig), 0644); err != nil {
		t.Fatalf("failed to write drop-in config: %v", err)
	}

	// Save and restore system paths
	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()

	systemRegistriesConfPath = baseConfigPath
	systemRegistriesConfDirPath = confDir

	// Ensure user config doesn't exist
	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", "/nonexistent")
	defer os.Setenv("HOME", oldHome)

	config, err := LoadSystemRegistriesConfig()
	if err != nil {
		t.Fatalf("LoadSystemRegistriesConfig() error = %v", err)
	}

	// Check that both registries are present
	if len(config.Registries) != 2 {
		t.Errorf("len(Registries) = %d, want 2", len(config.Registries))
	}

	// Find quay.io registry
	var quayReg *Registry
	for i := range config.Registries {
		if config.Registries[i].Prefix == "quay.io" {
			quayReg = &config.Registries[i]
			break
		}
	}
	if quayReg == nil {
		t.Error("quay.io registry not found after merge")
	} else if !quayReg.Insecure {
		t.Error("quay.io should be insecure")
	}
}

func TestLoadSystemRegistriesConfigWithStrategy_UAPI_DropInOverride(t *testing.T) {
	tmpDir := t.TempDir()

	// Create two drop-in directories: "system" and "user".
	sysDirPath := filepath.Join(tmpDir, "sys.conf.d")
	userDirPath := filepath.Join(tmpDir, "user.conf.d")
	if err := os.MkdirAll(sysDirPath, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(userDirPath, 0755); err != nil {
		t.Fatal(err)
	}

	// Write a drop-in with the same filename in both dirs; user should override sys.
	sysDrop := `
[[registry]]
prefix = "docker.io"
insecure = false
`
	userDrop := `
[[registry]]
prefix = "docker.io"
insecure = true
`
	if err := os.WriteFile(filepath.Join(sysDirPath, "10-docker.conf"), []byte(sysDrop), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDirPath, "10-docker.conf"), []byte(userDrop), 0644); err != nil {
		t.Fatal(err)
	}

	// Use loadDropInConfigsUAPI indirectly via loadRegistriesConfigFromResolver with a
	// custom resolver. Since that function isn't exported, test it through
	// LoadSystemRegistriesConfigWithStrategy by manipulating system paths.
	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()
	systemRegistriesConfPath = "/nonexistent"
	systemRegistriesConfDirPath = sysDirPath

	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", oldHome)

	// Create user registries.conf.d at ~/.config/containers/registries.conf.d
	userConfD := filepath.Join(tmpDir, ".config", "containers", "registries.conf.d")
	if err := os.MkdirAll(userConfD, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userConfD, "10-docker.conf"), []byte(userDrop), 0644); err != nil {
		t.Fatal(err)
	}

	config, err := LoadSystemRegistriesConfig()
	if err != nil {
		t.Fatalf("LoadSystemRegistriesConfig() error = %v", err)
	}

	var dockerReg *Registry
	for i := range config.Registries {
		if config.Registries[i].Prefix == "docker.io" {
			dockerReg = &config.Registries[i]
			break
		}
	}
	if dockerReg == nil {
		t.Fatal("docker.io registry not found")
	}
	if !dockerReg.Insecure {
		t.Error("user drop-in should override system drop-in: Insecure should be true")
	}
}

func TestLoadSystemRegistriesConfigWithStrategy_ContainersImage(t *testing.T) {
	tmpDir := t.TempDir()

	// The ContainersImage resolver uses $HOME/.config/containers/registries.conf.
	// Create user config at that location.
	userConfigDir := filepath.Join(tmpDir, ".config", "containers")
	if err := os.MkdirAll(userConfigDir, 0755); err != nil {
		t.Fatal(err)
	}

	userConfig := `
unqualified-search-registries = ["docker.io"]
short-name-mode = "permissive"

[[registry]]
prefix = "docker.io"
location = "registry-1.docker.io"
`
	if err := os.WriteFile(filepath.Join(userConfigDir, "registries.conf"), []byte(userConfig), 0644); err != nil {
		t.Fatal(err)
	}

	// Create user drop-in directory.
	userDropInDir := filepath.Join(userConfigDir, "registries.conf.d")
	if err := os.MkdirAll(userDropInDir, 0755); err != nil {
		t.Fatal(err)
	}

	dropIn := `
[[registry]]
prefix = "quay.io"
insecure = true
`
	if err := os.WriteFile(filepath.Join(userDropInDir, "01-quay.conf"), []byte(dropIn), 0644); err != nil {
		t.Fatal(err)
	}

	// Override system paths to nonexistent.
	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()
	systemRegistriesConfPath = filepath.Join(tmpDir, "nonexistent")
	systemRegistriesConfDirPath = filepath.Join(tmpDir, "nonexistent.d")

	t.Setenv("HOME", tmpDir)

	config, err := LoadSystemRegistriesConfigWithStrategy(StrategyContainersImage)
	if err != nil {
		t.Fatalf("LoadSystemRegistriesConfigWithStrategy() error = %v", err)
	}

	if len(config.Registries) != 2 {
		t.Errorf("len(Registries) = %d, want 2", len(config.Registries))
	}

	var quayReg *Registry
	for i := range config.Registries {
		if config.Registries[i].Prefix == "quay.io" {
			quayReg = &config.Registries[i]
			break
		}
	}
	if quayReg == nil {
		t.Error("quay.io registry not found after merge")
	} else if !quayReg.Insecure {
		t.Error("quay.io should be insecure")
	}
}

func TestLoadSystemRegistriesConfigWithStrategy_UAPI(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a main config that the UAPI resolver should find.
	// We set up the user config at ~/.config/containers/registries.conf
	userConfigDir := filepath.Join(tmpDir, ".config", "containers")
	if err := os.MkdirAll(userConfigDir, 0755); err != nil {
		t.Fatal(err)
	}

	userConfig := `
unqualified-search-registries = ["quay.io"]

[[registry]]
prefix = "quay.io"
insecure = true
`
	if err := os.WriteFile(filepath.Join(userConfigDir, "registries.conf"), []byte(userConfig), 0644); err != nil {
		t.Fatal(err)
	}

	// Set up drop-in directory.
	userDropInDir := filepath.Join(userConfigDir, "registries.conf.d")
	if err := os.MkdirAll(userDropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	dropIn := `
[[registry]]
prefix = "gcr.io"
location = "mirror.gcr.io"
`
	if err := os.WriteFile(filepath.Join(userDropInDir, "10-gcr.conf"), []byte(dropIn), 0644); err != nil {
		t.Fatal(err)
	}

	// Override system paths to nonexistent so only user config is found.
	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()
	systemRegistriesConfPath = filepath.Join(tmpDir, "nonexistent")
	systemRegistriesConfDirPath = filepath.Join(tmpDir, "nonexistent.d")

	t.Setenv("HOME", tmpDir)

	config, err := LoadSystemRegistriesConfigWithStrategy(StrategyUAPI)
	if err != nil {
		t.Fatalf("LoadSystemRegistriesConfigWithStrategy(UAPI) error = %v", err)
	}

	if config == nil {
		t.Fatal("expected non-nil config")
	}
}

func TestLoadSystemRegistriesConfigWithStrategy_NotFound(t *testing.T) {
	// Skip if the system registries.conf exists; this test requires that no
	// system-level file is present so it can verify the not-found path.
	if _, err := os.Stat("/etc/containers/registries.conf"); err == nil {
		t.Skip("skipping: /etc/containers/registries.conf exists on this system")
	}

	tmpDir := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmpDir, "nonexistent-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, "nonexistent-xdg"))

	_, err := LoadSystemRegistriesConfigWithStrategy(StrategyContainersImage)
	if err != ErrRegistriesConfigNotFound {
		t.Errorf("error = %v, want %v", err, ErrRegistriesConfigNotFound)
	}
}

func TestLoadRegistriesConfigFromResolver_MergeAll_MultipleMainConfigs(t *testing.T) {
	tmpDir := t.TempDir()

	// Create two main config files.
	mainConf1 := `
unqualified-search-registries = ["docker.io"]

[[registry]]
prefix = "docker.io"
location = "registry-1.docker.io"
`
	mainConf2 := `
short-name-mode = "enforcing"

[[registry]]
prefix = "quay.io"
insecure = true
`
	path1 := filepath.Join(tmpDir, "main1.conf")
	path2 := filepath.Join(tmpDir, "main2.conf")
	if err := os.WriteFile(path1, []byte(mainConf1), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path2, []byte(mainConf2), 0644); err != nil {
		t.Fatal(err)
	}

	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()
	systemRegistriesConfPath = path1
	systemRegistriesConfDirPath = filepath.Join(tmpDir, "nonexistent.d")

	// Create user config at standard location.
	userDir := filepath.Join(tmpDir, "home")
	userConfigDir := filepath.Join(userDir, ".config", "containers")
	if err := os.MkdirAll(userConfigDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userConfigDir, "registries.conf"), []byte(mainConf2), 0644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", userDir)

	config, err := LoadSystemRegistriesConfig()
	if err != nil {
		t.Fatalf("LoadSystemRegistriesConfig() error = %v", err)
	}

	// Should have merged both registries.
	if config.ShortNameMode != "enforcing" {
		t.Errorf("ShortNameMode = %q, want %q", config.ShortNameMode, "enforcing")
	}
}

func TestLoadDropInConfigsUAPI_FilenameOverride(t *testing.T) {
	tmpDir := t.TempDir()

	// Create two directories with the same filename.
	dir1 := filepath.Join(tmpDir, "dir1")
	dir2 := filepath.Join(tmpDir, "dir2")
	if err := os.MkdirAll(dir1, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir2, 0755); err != nil {
		t.Fatal(err)
	}

	// dir1 has docker.io as insecure=false.
	conf1 := `
[[registry]]
prefix = "docker.io"
insecure = false
`
	// dir2 has docker.io as insecure=true (should override).
	conf2 := `
[[registry]]
prefix = "docker.io"
insecure = true
`
	if err := os.WriteFile(filepath.Join(dir1, "10-docker.conf"), []byte(conf1), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "10-docker.conf"), []byte(conf2), 0644); err != nil {
		t.Fatal(err)
	}

	// Also add a unique file in dir1.
	uniqueConf := `
[[registry]]
prefix = "quay.io"
insecure = true
`
	if err := os.WriteFile(filepath.Join(dir1, "20-quay.conf"), []byte(uniqueConf), 0644); err != nil {
		t.Fatal(err)
	}

	config, err := loadDropInConfigsUAPI(nil, []string{dir1, dir2})
	if err != nil {
		t.Fatalf("loadDropInConfigsUAPI() error = %v", err)
	}

	if config == nil {
		t.Fatal("expected non-nil config")
	}

	// Should have docker.io from dir2 (override) and quay.io from dir1.
	if len(config.Registries) != 2 {
		t.Fatalf("len(Registries) = %d, want 2", len(config.Registries))
	}

	var dockerReg *Registry
	for i := range config.Registries {
		if config.Registries[i].Prefix == "docker.io" {
			dockerReg = &config.Registries[i]
			break
		}
	}
	if dockerReg == nil {
		t.Fatal("docker.io registry not found")
	}
	if !dockerReg.Insecure {
		t.Error("docker.io should be insecure (overridden by dir2)")
	}
}

func TestLoadDropInConfigsUAPI_SkipsNonConfFiles(t *testing.T) {
	tmpDir := t.TempDir()

	dir := filepath.Join(tmpDir, "dropin")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	// Write a .conf file and a non-conf file and a directory.
	conf := `
[[registry]]
prefix = "docker.io"
`
	if err := os.WriteFile(filepath.Join(dir, "valid.conf"), []byte(conf), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("not a config"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "subdir.conf"), 0755); err != nil {
		t.Fatal(err)
	}

	config, err := loadDropInConfigsUAPI(nil, []string{dir})
	if err != nil {
		t.Fatalf("loadDropInConfigsUAPI() error = %v", err)
	}

	if config == nil {
		t.Fatal("expected non-nil config")
	}
	if len(config.Registries) != 1 {
		t.Errorf("len(Registries) = %d, want 1 (only valid.conf)", len(config.Registries))
	}
}

func TestLoadDropInConfigsUAPI_EmptyDirs(t *testing.T) {
	config, err := loadDropInConfigsUAPI(nil, []string{"/nonexistent/dir1", "/nonexistent/dir2"})
	if err != nil {
		t.Fatalf("loadDropInConfigsUAPI() error = %v", err)
	}
	if config != nil {
		t.Error("expected nil config when all dirs are nonexistent")
	}
}

func TestLoadDropInConfigsUAPI_NilBaseConfig(t *testing.T) {
	tmpDir := t.TempDir()

	dir := filepath.Join(tmpDir, "dropin")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	conf := `
[[registry]]
prefix = "docker.io"
location = "mirror.example.com"
`
	if err := os.WriteFile(filepath.Join(dir, "10-docker.conf"), []byte(conf), 0644); err != nil {
		t.Fatal(err)
	}

	config, err := loadDropInConfigsUAPI(nil, []string{dir})
	if err != nil {
		t.Fatalf("loadDropInConfigsUAPI() error = %v", err)
	}

	if config == nil {
		t.Fatal("expected non-nil config")
	}
	if len(config.Registries) != 1 {
		t.Errorf("len(Registries) = %d, want 1", len(config.Registries))
	}
	if config.Registries[0].Location != "mirror.example.com" {
		t.Errorf("Location = %q, want %q", config.Registries[0].Location, "mirror.example.com")
	}
}

func TestLoadDropInConfigsUAPI_MergesWithBaseConfig(t *testing.T) {
	tmpDir := t.TempDir()

	dir := filepath.Join(tmpDir, "dropin")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	conf := `
[[registry]]
prefix = "quay.io"
insecure = true
`
	if err := os.WriteFile(filepath.Join(dir, "10-quay.conf"), []byte(conf), 0644); err != nil {
		t.Fatal(err)
	}

	base := &RegistriesConfig{
		UnqualifiedSearchRegistries: []string{"docker.io"},
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
		},
		Aliases: map[string]string{},
	}

	config, err := loadDropInConfigsUAPI(base, []string{dir})
	if err != nil {
		t.Fatalf("loadDropInConfigsUAPI() error = %v", err)
	}

	if len(config.Registries) != 2 {
		t.Errorf("len(Registries) = %d, want 2", len(config.Registries))
	}
}

func TestMergeRegistriesConfig_EmptyDropIn(t *testing.T) {
	base := &RegistriesConfig{
		UnqualifiedSearchRegistries: []string{"docker.io"},
		ShortNameMode:               "permissive",
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
		},
		Aliases: map[string]string{
			"alpine": "docker.io/library/alpine",
		},
	}

	dropIn := &RegistriesConfig{
		Aliases: map[string]string{},
	}

	result := mergeRegistriesConfig(base, dropIn)

	// Should keep base values when drop-in is empty.
	if result.ShortNameMode != "permissive" {
		t.Errorf("ShortNameMode = %q, want %q", result.ShortNameMode, "permissive")
	}
	if len(result.UnqualifiedSearchRegistries) != 1 || result.UnqualifiedSearchRegistries[0] != "docker.io" {
		t.Errorf("UnqualifiedSearchRegistries = %v, want [docker.io]", result.UnqualifiedSearchRegistries)
	}
	if result.Aliases["alpine"] != "docker.io/library/alpine" {
		t.Errorf("Aliases[alpine] = %q, want %q", result.Aliases["alpine"], "docker.io/library/alpine")
	}
}

func TestLoadDropInConfigs_UnqualifiedSearchRegistries(t *testing.T) {
	tests := []struct {
		name   string
		dropIn string
		want   []string
	}{
		{
			name:   "omitted keeps the base list",
			dropIn: `short-name-mode = "permissive"`,
			want:   []string{"docker.io", "quay.io"},
		},
		{
			name:   "empty list clears the base list",
			dropIn: `unqualified-search-registries = []`,
			want:   []string{},
		},
		{
			name:   "list replaces the base list",
			dropIn: `unqualified-search-registries = ["registry.example.com"]`,
			want:   []string{"registry.example.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			basePath := filepath.Join(tmpDir, "registries.conf")
			if err := os.WriteFile(basePath, []byte(`unqualified-search-registries = ["docker.io", "quay.io"]`), 0644); err != nil {
				t.Fatal(err)
			}
			confDir := filepath.Join(tmpDir, "registries.conf.d")
			if err := os.MkdirAll(confDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(confDir, "10-search.conf"), []byte(tt.dropIn), 0644); err != nil {
				t.Fatal(err)
			}

			base, err := LoadRegistriesConfig(basePath)
			if err != nil {
				t.Fatalf("LoadRegistriesConfig() error = %v", err)
			}
			config, err := loadDropInConfigs(base, confDir)
			if err != nil {
				t.Fatalf("loadDropInConfigs() error = %v", err)
			}
			if !slices.Equal(config.UnqualifiedSearchRegistries, tt.want) {
				t.Errorf("UnqualifiedSearchRegistries = %q, want %q", config.UnqualifiedSearchRegistries, tt.want)
			}
			results, err := config.SearchRegistryProperties("library/alpine:latest")
			if err != nil {
				t.Fatalf("SearchRegistryProperties() error = %v", err)
			}
			if len(results) != len(tt.want) {
				t.Errorf("SearchRegistryProperties() returned %d registries, want %d", len(results), len(tt.want))
			}
		})
	}
}

func TestRegistriesConfig_FindRegistry_EmptyPrefix(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "", Location: "default.example.com"},
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
		},
	}

	got := config.FindRegistry("docker.io/nginx")
	if got == nil || got.Prefix != "docker.io" {
		t.Errorf("FindRegistry() should skip empty prefix, got %v", got)
	}
}

func TestLoadDropInConfigs_SkipsNonConfAndDirs(t *testing.T) {
	tmpDir := t.TempDir()
	confDir := filepath.Join(tmpDir, "registries.conf.d")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create a valid .conf file.
	validConf := `
[[registry]]
prefix = "docker.io"
`
	if err := os.WriteFile(filepath.Join(confDir, "10-docker.conf"), []byte(validConf), 0644); err != nil {
		t.Fatal(err)
	}

	// Create a non-.conf file (should be skipped).
	if err := os.WriteFile(filepath.Join(confDir, "readme.txt"), []byte("not a config"), 0644); err != nil {
		t.Fatal(err)
	}

	// Create a subdirectory ending in .conf (should be skipped).
	if err := os.MkdirAll(filepath.Join(confDir, "subdir.conf"), 0755); err != nil {
		t.Fatal(err)
	}

	config, err := loadDropInConfigs(nil, confDir)
	if err != nil {
		t.Fatalf("loadDropInConfigs() error = %v", err)
	}
	if config == nil {
		t.Fatal("expected non-nil config")
	}
	if len(config.Registries) != 1 {
		t.Errorf("len(Registries) = %d, want 1", len(config.Registries))
	}
}

func TestLoadDropInConfigs_NonexistentDir(t *testing.T) {
	config, err := loadDropInConfigs(nil, "/nonexistent/dir")
	if err != nil {
		t.Fatalf("loadDropInConfigs() error = %v", err)
	}
	if config != nil {
		t.Error("expected nil config for nonexistent directory")
	}
}

func TestLoadDropInConfigs_InvalidConfFile(t *testing.T) {
	tmpDir := t.TempDir()
	confDir := filepath.Join(tmpDir, "registries.conf.d")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Write invalid TOML.
	if err := os.WriteFile(filepath.Join(confDir, "bad.conf"), []byte("[[[invalid"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := loadDropInConfigs(nil, confDir)
	if err == nil {
		t.Error("loadDropInConfigs() expected error for invalid config")
	}
}

func TestLoadDropInConfigs_NilBaseWithDropIn(t *testing.T) {
	tmpDir := t.TempDir()
	confDir := filepath.Join(tmpDir, "registries.conf.d")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatal(err)
	}

	conf := `
[[registry]]
prefix = "quay.io"
insecure = true
`
	if err := os.WriteFile(filepath.Join(confDir, "10-quay.conf"), []byte(conf), 0644); err != nil {
		t.Fatal(err)
	}

	config, err := loadDropInConfigs(nil, confDir)
	if err != nil {
		t.Fatalf("loadDropInConfigs() error = %v", err)
	}
	if config == nil {
		t.Fatal("expected non-nil config")
	}
	if len(config.Registries) != 1 || config.Registries[0].Prefix != "quay.io" {
		t.Errorf("unexpected registries: %+v", config.Registries)
	}
}

func TestExtractHost_HostColonTag(t *testing.T) {
	// Test the specific branch: host:tag with no slashes.
	got := extractHost("myregistry:latest")
	if got != "myregistry:latest" {
		t.Errorf("extractHost(%q) = %q, want %q", "myregistry:latest", got, "myregistry:latest")
	}
}

func TestExtractHost_HostPortPath(t *testing.T) {
	// Test host:port/path branch.
	got := extractHost("localhost:5000/myimage")
	if got != "localhost:5000" {
		t.Errorf("extractHost(%q) = %q, want %q", "localhost:5000/myimage", got, "localhost:5000")
	}
}

func TestMatchesPrefix_PrefixWithHostPort(t *testing.T) {
	// Test the final branch in matchesPrefix: prefix matches registry host
	// with length check.
	got := matchesPrefix("docker.io", "docker.io")
	if !got {
		t.Error("matchesPrefix(docker.io, docker.io) should be true")
	}
}

func TestRewriteReference_NilConfig(t *testing.T) {
	var config *RegistriesConfig
	got := config.RewriteReference("docker.io/nginx:latest")
	if got != "docker.io/nginx:latest" {
		t.Errorf("RewriteReference() on nil config = %q, want unchanged ref", got)
	}
}

func TestRewriteReference_NilConfigViaFindRegistry(t *testing.T) {
	// Config with no matching registry should return ref unchanged.
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "quay.io", Location: "mirror.quay.io"},
		},
	}
	got := config.RewriteReference("gcr.io/myproject/image")
	if got != "gcr.io/myproject/image" {
		t.Errorf("RewriteReference() = %q, want unchanged ref", got)
	}
}

func TestLoadSystemRegistriesConfig_SystemDropInError(t *testing.T) {
	tmpDir := t.TempDir()

	// Create base config.
	baseConfig := `
unqualified-search-registries = ["docker.io"]
`
	baseConfigPath := filepath.Join(tmpDir, "registries.conf")
	if err := os.WriteFile(baseConfigPath, []byte(baseConfig), 0644); err != nil {
		t.Fatal(err)
	}

	// Create a drop-in dir with an invalid file.
	confDir := filepath.Join(tmpDir, "registries.conf.d")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "bad.conf"), []byte("[[[invalid"), 0644); err != nil {
		t.Fatal(err)
	}

	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()
	systemRegistriesConfPath = baseConfigPath
	systemRegistriesConfDirPath = confDir

	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", "/nonexistent")
	defer os.Setenv("HOME", oldHome)

	_, err := LoadSystemRegistriesConfig()
	if err == nil {
		t.Error("LoadSystemRegistriesConfig() expected error for invalid drop-in")
	}
}

func TestLoadSystemRegistriesConfig_InvalidSystemConfig(t *testing.T) {
	tmpDir := t.TempDir()

	// Create an invalid base config.
	baseConfigPath := filepath.Join(tmpDir, "registries.conf")
	if err := os.WriteFile(baseConfigPath, []byte("[[[invalid toml"), 0644); err != nil {
		t.Fatal(err)
	}

	origSysPath := systemRegistriesConfPath
	origSysDirPath := systemRegistriesConfDirPath
	defer func() {
		systemRegistriesConfPath = origSysPath
		systemRegistriesConfDirPath = origSysDirPath
	}()
	systemRegistriesConfPath = baseConfigPath
	systemRegistriesConfDirPath = filepath.Join(tmpDir, "nonexistent.d")

	oldHome := os.Getenv("HOME")
	os.Setenv("HOME", "/nonexistent")
	defer os.Setenv("HOME", oldHome)

	_, err := LoadSystemRegistriesConfig()
	if err == nil {
		t.Error("LoadSystemRegistriesConfig() expected error for invalid base config")
	}
}

// stubResolver is a test-only PathResolver that returns fixed paths,
// avoiding any dependency on the real OS environment.
type stubResolver struct {
	mainPaths      []string
	dropInDirs     []string
	strategy       configpaths.MergeStrategy
	authPrimary    string
	authPrimaryErr error
	authFallbacks  []string
	dockerPath     string
	gotPrefer      *bool
}

func (r *stubResolver) MainConfigPaths(_ string) []string        { return r.mainPaths }
func (r *stubResolver) DropInDirs(_ string) []string             { return r.dropInDirs }
func (r *stubResolver) MergeStrategy() configpaths.MergeStrategy { return r.strategy }
func (r *stubResolver) AuthPrimaryPath(prefer bool) (string, error) {
	if r.gotPrefer != nil {
		*r.gotPrefer = prefer
	}
	return r.authPrimary, r.authPrimaryErr
}
func (r *stubResolver) AuthFallbackPaths() []string       { return r.authFallbacks }
func (r *stubResolver) CertsDirPaths() []string           { return nil }
func (r *stubResolver) RegistriesDDirs() []string         { return nil }
func (r *stubResolver) PolicyPaths() []string             { return nil }
func (r *stubResolver) DockerConfigPath() (string, error) { return r.dockerPath, nil }

func TestLoadRegistriesConfigFromResolver_FirstFoundWins_ErrorInMainConfig(t *testing.T) {
	tmpDir := t.TempDir()

	// Create an invalid main config.
	mainPath := filepath.Join(tmpDir, "registries.conf")
	if err := os.WriteFile(mainPath, []byte("[[[bad"), 0644); err != nil {
		t.Fatal(err)
	}

	resolver := &stubResolver{
		mainPaths:  []string{mainPath},
		dropInDirs: []string{filepath.Join(tmpDir, "nonexistent.d")},
		strategy:   configpaths.FirstFoundWins,
	}
	_, err := loadRegistriesConfigFromResolver(resolver)
	if err == nil {
		t.Error("expected error when FirstFoundWins main config is invalid")
	}
}

func TestLoadRegistriesConfigFromResolver_MergeAll_ErrorInMainConfig(t *testing.T) {
	tmpDir := t.TempDir()

	// Create an invalid main config.
	mainPath := filepath.Join(tmpDir, "registries.conf")
	if err := os.WriteFile(mainPath, []byte("[[[bad"), 0644); err != nil {
		t.Fatal(err)
	}

	resolver := &stubResolver{
		mainPaths:  []string{mainPath},
		dropInDirs: []string{filepath.Join(tmpDir, "nonexistent.d")},
		strategy:   configpaths.MergeAll,
	}
	_, err := loadRegistriesConfigFromResolver(resolver)
	if err == nil {
		t.Error("expected error when MergeAll main config is invalid")
	}
}

func TestLoadRegistriesConfigFromResolver_MergeAll_DropInError(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a valid main config.
	mainPath := filepath.Join(tmpDir, "registries.conf")
	if err := os.WriteFile(mainPath, []byte(`unqualified-search-registries = ["docker.io"]`), 0644); err != nil {
		t.Fatal(err)
	}

	// Create drop-in dir with an invalid file.
	confDir := filepath.Join(tmpDir, "registries.conf.d")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "bad.conf"), []byte("[[[bad"), 0644); err != nil {
		t.Fatal(err)
	}

	resolver := &stubResolver{
		mainPaths:  []string{mainPath},
		dropInDirs: []string{confDir},
		strategy:   configpaths.MergeAll,
	}
	_, err := loadRegistriesConfigFromResolver(resolver)
	if err == nil {
		t.Error("expected error when MergeAll drop-in config is invalid")
	}
}

func TestLoadRegistriesConfigFromResolver_MergeAll_TierOrder(t *testing.T) {
	tmpDir := t.TempDir()

	// System tier: main config and a drop-in that overrides its location.
	systemDir := filepath.Join(tmpDir, "system")
	if err := os.MkdirAll(filepath.Join(systemDir, "registries.conf.d"), 0755); err != nil {
		t.Fatal(err)
	}
	systemMain := filepath.Join(systemDir, "registries.conf")
	if err := os.WriteFile(systemMain, []byte(`[[registry]]
prefix = "registry.example.com"
location = "system-main"`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(systemDir, "registries.conf.d", "50-system.conf"), []byte(`[[registry]]
prefix = "registry.example.com"
location = "system-drop-in"`), 0644); err != nil {
		t.Fatal(err)
	}

	// User tier: main config only. It must override the system drop-in.
	userDir := filepath.Join(tmpDir, "user")
	if err := os.MkdirAll(filepath.Join(userDir, "registries.conf.d"), 0755); err != nil {
		t.Fatal(err)
	}
	userMain := filepath.Join(userDir, "registries.conf")
	if err := os.WriteFile(userMain, []byte(`[[registry]]
prefix = "registry.example.com"
location = "user-main"`), 0644); err != nil {
		t.Fatal(err)
	}

	resolver := &stubResolver{
		mainPaths:  []string{systemMain, userMain},
		dropInDirs: []string{filepath.Join(systemDir, "registries.conf.d"), filepath.Join(userDir, "registries.conf.d")},
		strategy:   configpaths.MergeAll,
	}
	config, err := loadRegistriesConfigFromResolver(resolver)
	if err != nil {
		t.Fatalf("loadRegistriesConfigFromResolver() error = %v", err)
	}
	reg := config.FindRegistry("registry.example.com/foo")
	if reg == nil {
		t.Fatal("FindRegistry() = nil, want the merged registry")
	}
	if want := "user-main"; reg.Location != want {
		t.Errorf("FindRegistry().Location = %q, want %q (documented order: system main, system drop-ins, user main, user drop-ins)", reg.Location, want)
	}
}

func TestLoadRegistriesConfigFromResolver_FirstFoundWins_DropInError(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a valid main config.
	mainPath := filepath.Join(tmpDir, "registries.conf")
	if err := os.WriteFile(mainPath, []byte(`unqualified-search-registries = ["docker.io"]`), 0644); err != nil {
		t.Fatal(err)
	}

	// Create drop-in dir with an invalid file.
	dropInDir := filepath.Join(tmpDir, "registries.conf.d")
	if err := os.MkdirAll(dropInDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDir, "bad.conf"), []byte("[[[bad"), 0644); err != nil {
		t.Fatal(err)
	}

	resolver := &stubResolver{
		mainPaths:  []string{mainPath},
		dropInDirs: []string{dropInDir},
		strategy:   configpaths.FirstFoundWins,
	}
	_, err := loadRegistriesConfigFromResolver(resolver)
	if err == nil {
		t.Error("expected error when FirstFoundWins drop-in config is invalid")
	}
}

func TestIsBlocked_NilConfig(t *testing.T) {
	var config *RegistriesConfig
	got := config.IsBlocked("docker.io/nginx")
	if got {
		t.Error("IsBlocked() on nil config should return false")
	}
}

func TestGetMirrors_NilConfig(t *testing.T) {
	var config *RegistriesConfig
	got := config.GetMirrors("docker.io/nginx")
	if got != nil {
		t.Errorf("GetMirrors() on nil config = %v, want nil", got)
	}
}

// Helper function to check if a string contains another string.
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsHelper(s, substr))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
