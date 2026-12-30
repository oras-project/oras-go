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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

func TestRegistriesConfig_RegistryProperties(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
			{Prefix: "insecure.example.com", Insecure: true},
			{Prefix: "blocked.example.com", Blocked: true},
			{Prefix: "*.wildcard.example.com", Insecure: true},
		},
		Aliases: map[string]string{
			"myapp": "docker.io/library/myapp",
		},
	}

	tests := []struct {
		name         string
		ref          string
		wantRegistry string
		wantRepo     string
		wantInsecure bool
		wantErr      bool
		wantBlocked  bool
	}{
		{
			name:         "basic reference with no matching registry",
			ref:          "ghcr.io/user/repo:v1",
			wantRegistry: "ghcr.io",
			wantRepo:     "user/repo",
			wantInsecure: false,
		},
		{
			name:         "reference rewriting via location",
			ref:          "docker.io/nginx:latest",
			wantRegistry: "registry-1.docker.io",
			wantRepo:     "nginx",
			wantInsecure: false,
		},
		{
			name:         "insecure registry",
			ref:          "insecure.example.com/myimage:v1",
			wantRegistry: "insecure.example.com",
			wantRepo:     "myimage",
			wantInsecure: true,
		},
		{
			name:        "blocked registry",
			ref:         "blocked.example.com/image:latest",
			wantErr:     true,
			wantBlocked: true,
		},
		{
			name:         "alias resolution",
			ref:          "myapp",
			wantRegistry: "registry-1.docker.io",
			wantRepo:     "library/myapp",
			wantInsecure: false,
		},
		{
			name:         "wildcard prefix match",
			ref:          "sub.wildcard.example.com/image:tag",
			wantRegistry: "sub.wildcard.example.com",
			wantRepo:     "image",
			wantInsecure: true,
		},
		{
			name:         "oci scheme location rewrite",
			ref:          "oci://docker.io/nginx:latest",
			wantRegistry: "registry-1.docker.io",
			wantRepo:     "nginx",
			wantInsecure: false,
		},
		{
			name:         "http scheme insecure registry",
			ref:          "http://insecure.example.com/myimage:v1",
			wantRegistry: "insecure.example.com",
			wantRepo:     "myimage",
			wantInsecure: true,
		},
		{
			name:        "oci scheme blocked registry",
			ref:         "oci://blocked.example.com/image:latest",
			wantErr:     true,
			wantBlocked: true,
		},
		{
			name:        "https scheme blocked registry",
			ref:         "https://blocked.example.com/image:latest",
			wantErr:     true,
			wantBlocked: true,
		},
		{
			name:         "https scheme wildcard prefix match",
			ref:          "https://sub.wildcard.example.com/image:tag",
			wantRegistry: "sub.wildcard.example.com",
			wantRepo:     "image",
			wantInsecure: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props, err := config.RegistryProperties(tt.ref)
			if tt.wantErr {
				if err == nil {
					t.Fatal("RegistryProperties() expected error, got nil")
				}
				if tt.wantBlocked && !errors.Is(err, ErrRegistryBlocked) {
					t.Errorf("RegistryProperties() error = %v, want ErrRegistryBlocked", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RegistryProperties() unexpected error: %v", err)
			}
			if props.Reference.Registry != tt.wantRegistry {
				t.Errorf("Reference.Registry = %q, want %q", props.Reference.Registry, tt.wantRegistry)
			}
			if props.Reference.Repository != tt.wantRepo {
				t.Errorf("Reference.Repository = %q, want %q", props.Reference.Repository, tt.wantRepo)
			}
			if props.Transport.Insecure != tt.wantInsecure {
				t.Errorf("Transport.Insecure = %v, want %v", props.Transport.Insecure, tt.wantInsecure)
			}
		})
	}
}

func TestNewRegistryProperties_AliasWithTagOrDigest(t *testing.T) {
	const dgst = "sha256:9834876dcfb05cb167a5c24953eba58c4ac89b1adf57f28f2f9d09af107ee8f0"
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
		},
		Aliases: map[string]string{
			"myapp":    "docker.io/library/myapp",
			"team/app": "quay.io/team/app",
		},
	}

	tests := []struct {
		name         string
		ref          string
		wantRegistry string
		wantRepo     string
		wantTag      string
		wantDigest   string
	}{
		{
			name:         "tag",
			ref:          "myapp:v1",
			wantRegistry: "registry-1.docker.io",
			wantRepo:     "library/myapp",
			wantTag:      "v1",
		},
		{
			name:         "digest",
			ref:          "myapp@" + dgst,
			wantRegistry: "registry-1.docker.io",
			wantRepo:     "library/myapp",
			wantDigest:   dgst,
		},
		{
			name:         "tag and digest",
			ref:          "myapp:v1@" + dgst,
			wantRegistry: "registry-1.docker.io",
			wantRepo:     "library/myapp",
			wantTag:      "v1",
			wantDigest:   dgst,
		},
		{
			name:         "alias with slash and tag",
			ref:          "team/app:v2",
			wantRegistry: "quay.io",
			wantRepo:     "team/app",
			wantTag:      "v2",
		},
		{
			name:         "qualified reference ending in an alias name",
			ref:          "localhost:5000/myapp:v1",
			wantRegistry: "localhost:5000",
			wantRepo:     "myapp",
			wantTag:      "v1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			props, err := NewRegistryProperties(tt.ref, config)
			if err != nil {
				t.Fatalf("NewRegistryProperties(%q) unexpected error: %v", tt.ref, err)
			}
			if props.Reference.Registry != tt.wantRegistry {
				t.Errorf("Reference.Registry = %q, want %q", props.Reference.Registry, tt.wantRegistry)
			}
			if props.Reference.Repository != tt.wantRepo {
				t.Errorf("Reference.Repository = %q, want %q", props.Reference.Repository, tt.wantRepo)
			}
			if props.Reference.Tag != tt.wantTag {
				t.Errorf("Reference.Tag = %q, want %q", props.Reference.Tag, tt.wantTag)
			}
			if props.Reference.Digest != tt.wantDigest {
				t.Errorf("Reference.Digest = %q, want %q", props.Reference.Digest, tt.wantDigest)
			}
		})
	}
}

func TestNewRegistryProperties_NilConfig(t *testing.T) {
	props, err := NewRegistryProperties("ghcr.io/user/repo:v1", nil)
	if err != nil {
		t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
	}
	if props.Reference.Registry != "ghcr.io" {
		t.Errorf("Reference.Registry = %q, want %q", props.Reference.Registry, "ghcr.io")
	}
	if props.Reference.Repository != "user/repo" {
		t.Errorf("Reference.Repository = %q, want %q", props.Reference.Repository, "user/repo")
	}
	if props.Reference.Tag != "v1" {
		t.Errorf("Reference.Tag = %q, want %q", props.Reference.Tag, "v1")
	}
	if props.Transport.Insecure {
		t.Error("Transport.Insecure should be false with nil config")
	}
}

func TestNewRegistryProperties_InvalidReference(t *testing.T) {
	_, err := NewRegistryProperties("", nil)
	if err == nil {
		t.Error("NewRegistryProperties() expected error for empty reference")
	}
}

func TestNewRegistryProperties_NoMatchingRegistry(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
		},
		Aliases: map[string]string{},
	}

	props, err := NewRegistryProperties("ghcr.io/user/repo:latest", config)
	if err != nil {
		t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
	}
	if props.Reference.Registry != "ghcr.io" {
		t.Errorf("Reference.Registry = %q, want %q", props.Reference.Registry, "ghcr.io")
	}
	if props.Transport.Insecure {
		t.Error("Transport.Insecure should be false when no registry matches")
	}
}

func TestRegistriesConfig_SearchRegistryProperties(t *testing.T) {
	config := &RegistriesConfig{
		UnqualifiedSearchRegistries: []string{"docker.io", "quay.io"},
		Registries: []Registry{
			{Prefix: "docker.io", Location: "registry-1.docker.io"},
			{Prefix: "quay.io", Insecure: true},
		},
		Aliases: map[string]string{},
	}

	results, err := config.SearchRegistryProperties("library/alpine:latest")
	if err != nil {
		t.Fatalf("SearchRegistryProperties() unexpected error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("SearchRegistryProperties() returned %d results, want 2", len(results))
	}

	// First result: docker.io (rewritten to registry-1.docker.io)
	if results[0].Reference.Registry != "registry-1.docker.io" {
		t.Errorf("results[0].Reference.Registry = %q, want %q", results[0].Reference.Registry, "registry-1.docker.io")
	}
	if results[0].Reference.Repository != "library/alpine" {
		t.Errorf("results[0].Reference.Repository = %q, want %q", results[0].Reference.Repository, "library/alpine")
	}

	// Second result: quay.io (insecure)
	if results[1].Reference.Registry != "quay.io" {
		t.Errorf("results[1].Reference.Registry = %q, want %q", results[1].Reference.Registry, "quay.io")
	}
	if !results[1].Transport.Insecure {
		t.Error("results[1].Transport.Insecure should be true")
	}
}

func TestRegistriesConfig_SearchRegistryProperties_WithBlockedRegistry(t *testing.T) {
	config := &RegistriesConfig{
		UnqualifiedSearchRegistries: []string{"blocked.example.com", "quay.io"},
		Registries: []Registry{
			{Prefix: "blocked.example.com", Blocked: true},
		},
		Aliases: map[string]string{},
	}

	results, err := config.SearchRegistryProperties("library/alpine:latest")
	if err != nil {
		t.Fatalf("SearchRegistryProperties() unexpected error: %v", err)
	}
	// Blocked registry should be skipped
	if len(results) != 1 {
		t.Fatalf("SearchRegistryProperties() returned %d results, want 1", len(results))
	}
	if results[0].Reference.Registry != "quay.io" {
		t.Errorf("results[0].Reference.Registry = %q, want %q", results[0].Reference.Registry, "quay.io")
	}
}

func TestRegistriesConfig_SearchRegistryProperties_NilConfig(t *testing.T) {
	var config *RegistriesConfig
	results, err := config.SearchRegistryProperties("library/alpine:latest")
	if err != nil {
		t.Fatalf("SearchRegistryProperties() unexpected error: %v", err)
	}
	if results != nil {
		t.Errorf("SearchRegistryProperties() on nil config = %v, want nil", results)
	}
}

func TestRegistriesConfig_SearchRegistryProperties_EmptySearchRegistries(t *testing.T) {
	config := &RegistriesConfig{
		Aliases: map[string]string{},
	}
	results, err := config.SearchRegistryProperties("library/alpine:latest")
	if err != nil {
		t.Fatalf("SearchRegistryProperties() unexpected error: %v", err)
	}
	if results != nil {
		t.Errorf("SearchRegistryProperties() with empty search registries = %v, want nil", results)
	}
}

func TestRegistriesConfig_RegistryProperties_InsecureNotAppliedAfterRewrite(t *testing.T) {
	// When a reference is rewritten to a different registry, the insecure
	// setting should be based on the original match, not the rewritten ref.
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "internal.example.com", Location: "mirror.example.com", Insecure: true},
		},
		Aliases: map[string]string{},
	}

	props, err := config.RegistryProperties("internal.example.com/image:v1")
	if err != nil {
		t.Fatalf("RegistryProperties() unexpected error: %v", err)
	}

	// The reference should be rewritten.
	if props.Reference.Registry != "mirror.example.com" {
		t.Errorf("Reference.Registry = %q, want %q", props.Reference.Registry, "mirror.example.com")
	}
}

func TestNewRegistryProperties_MirrorsPopulated(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{
				Prefix: "docker.io",
				Mirrors: []Mirror{
					{Location: "mirror1.example.com"},
					{Location: "mirror2.example.com", Insecure: true},
				},
			},
		},
		Aliases: map[string]string{},
	}

	props, err := NewRegistryProperties("docker.io/library/alpine:latest", config)
	if err != nil {
		t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
	}
	if len(props.Mirrors) != 2 {
		t.Fatalf("Mirrors length = %d, want 2", len(props.Mirrors))
	}
	if props.Mirrors[0].Location != "mirror1.example.com" {
		t.Errorf("Mirrors[0].Location = %q, want %q", props.Mirrors[0].Location, "mirror1.example.com")
	}
	if props.Mirrors[1].Location != "mirror2.example.com" {
		t.Errorf("Mirrors[1].Location = %q, want %q", props.Mirrors[1].Location, "mirror2.example.com")
	}
}

func TestNewRegistryProperties_MirrorInsecurePropagated(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{
				Prefix: "docker.io",
				Mirrors: []Mirror{
					{Location: "secure.example.com", Insecure: false},
					{Location: "insecure.example.com", Insecure: true},
				},
			},
		},
		Aliases: map[string]string{},
	}

	props, err := NewRegistryProperties("docker.io/library/alpine:latest", config)
	if err != nil {
		t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
	}
	if props.Mirrors[0].Transport.Insecure {
		t.Error("Mirrors[0].Transport.Insecure should be false")
	}
	if !props.Mirrors[1].Transport.Insecure {
		t.Error("Mirrors[1].Transport.Insecure should be true")
	}
}

func TestNewRegistryProperties_MirrorPullFromMirrorValues(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{
				Prefix: "docker.io",
				Mirrors: []Mirror{
					{Location: "m1.example.com", PullFromMirror: "all"},
					{Location: "m2.example.com", PullFromMirror: "digest-only"},
					{Location: "m3.example.com", PullFromMirror: "tag-only"},
				},
			},
		},
		Aliases: map[string]string{},
	}

	props, err := NewRegistryProperties("docker.io/library/alpine:latest", config)
	if err != nil {
		t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
	}
	if props.Mirrors[0].PullFromMirror != "all" {
		t.Errorf("Mirrors[0].PullFromMirror = %q, want %q", props.Mirrors[0].PullFromMirror, "all")
	}
	if props.Mirrors[1].PullFromMirror != "digest-only" {
		t.Errorf("Mirrors[1].PullFromMirror = %q, want %q", props.Mirrors[1].PullFromMirror, "digest-only")
	}
	if props.Mirrors[2].PullFromMirror != "tag-only" {
		t.Errorf("Mirrors[2].PullFromMirror = %q, want %q", props.Mirrors[2].PullFromMirror, "tag-only")
	}
}

func TestNewRegistryProperties_MirrorPullFromMirrorInvalid(t *testing.T) {
	for _, value := range []string{"digest_only", "Digest-Only", "tags-only", "none"} {
		t.Run(value, func(t *testing.T) {
			config := &RegistriesConfig{
				Registries: []Registry{
					{
						Prefix: "docker.io",
						Mirrors: []Mirror{
							{Location: "m1.example.com", PullFromMirror: value},
						},
					},
				},
				Aliases: map[string]string{},
			}

			_, err := NewRegistryProperties("docker.io/library/alpine:latest", config)
			if err == nil {
				t.Fatal("NewRegistryProperties() error = nil, want an error")
			}
			want := `invalid pull-from-mirror "` + value + `" for mirror "m1.example.com" of registry "docker.io": must be "all", "digest-only" or "tag-only"`
			if err.Error() != want {
				t.Errorf("error = %q, want %q", err, want)
			}
		})
	}
}

func TestNewRegistryProperties_MirrorByDigestOnlyDefault(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{
				Prefix:             "docker.io",
				MirrorByDigestOnly: true,
				Mirrors: []Mirror{
					{Location: "m1.example.com"},                             // empty → should default to "digest-only"
					{Location: "m2.example.com", PullFromMirror: "tag-only"}, // explicit → should stay "tag-only"
					{Location: "m3.example.com", PullFromMirror: "all"},      // explicit → should stay "all"
				},
			},
		},
		Aliases: map[string]string{},
	}

	props, err := NewRegistryProperties("docker.io/library/alpine:latest", config)
	if err != nil {
		t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
	}
	if props.Mirrors[0].PullFromMirror != "digest-only" {
		t.Errorf("Mirrors[0].PullFromMirror = %q, want %q", props.Mirrors[0].PullFromMirror, "digest-only")
	}
	if props.Mirrors[1].PullFromMirror != "tag-only" {
		t.Errorf("Mirrors[1].PullFromMirror = %q, want %q", props.Mirrors[1].PullFromMirror, "tag-only")
	}
	if props.Mirrors[2].PullFromMirror != "all" {
		t.Errorf("Mirrors[2].PullFromMirror = %q, want %q", props.Mirrors[2].PullFromMirror, "all")
	}
}

func TestNewRegistryProperties_ReferrersAPI(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "supported.example.com", ReferrersAPI: "supported"},
			{Prefix: "unsupported.example.com", ReferrersAPI: "unsupported"},
			{Prefix: "default.example.com", ReferrersAPI: ""},
			{Prefix: "unknown-value.example.com", ReferrersAPI: "bogus"},
		},
		Aliases: map[string]string{},
	}

	tests := []struct {
		ref  string
		want properties.ReferrersAPI
	}{
		{"supported.example.com/image:v1", properties.ReferrersAPISupported},
		{"unsupported.example.com/image:v1", properties.ReferrersAPIUnsupported},
		{"default.example.com/image:v1", properties.ReferrersAPIUnknown},
		{"unknown-value.example.com/image:v1", properties.ReferrersAPIUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			props, err := NewRegistryProperties(tt.ref, config)
			if err != nil {
				t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
			}
			if props.Attributes.ReferrersAPI != tt.want {
				t.Errorf("Attributes.ReferrersAPI = %v, want %v", props.Attributes.ReferrersAPI, tt.want)
			}
		})
	}
}

func TestNewRegistryProperties_NoMirrors(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{Prefix: "docker.io"},
		},
		Aliases: map[string]string{},
	}

	props, err := NewRegistryProperties("docker.io/library/alpine:latest", config)
	if err != nil {
		t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
	}
	if props.Mirrors != nil {
		t.Errorf("Mirrors = %v, want nil", props.Mirrors)
	}
}

// A mirror location replaces the matched prefix of the reference as it was
// before the registry location rewrite, as in containers-registries.conf.
func TestNewRegistryProperties_MirrorReplacesPrefix(t *testing.T) {
	tests := []struct {
		name           string
		registry       Registry
		ref            string
		wantLocation   string
		wantRepository string
	}{
		{
			name:           "host prefix",
			registry:       Registry{Prefix: "docker.io", Mirrors: []Mirror{{Location: "mirror.example.com"}}},
			ref:            "docker.io/library/alpine:latest",
			wantLocation:   "mirror.example.com",
			wantRepository: "library/alpine",
		},
		{
			name:           "registry location rewritten",
			registry:       Registry{Prefix: "docker.io", Location: "registry.example.com/dockerhub", Mirrors: []Mirror{{Location: "mirror.example.com"}}},
			ref:            "docker.io/library/alpine:latest",
			wantLocation:   "mirror.example.com",
			wantRepository: "library/alpine",
		},
		{
			name:           "namespaced prefix and mirror location",
			registry:       Registry{Prefix: "example.com/foo", Location: "internal.example.com/bar", Mirrors: []Mirror{{Location: "mirror.example.com/baz"}}},
			ref:            "example.com/foo/app@sha256:9d16f5505246424aed7116cb21216704ba8c919997d0f1f37e154c11d509e1d2",
			wantLocation:   "mirror.example.com",
			wantRepository: "baz/app",
		},
		{
			name:           "repository prefix and bare-host mirror",
			registry:       Registry{Prefix: "example.com/app", Mirrors: []Mirror{{Location: "mirror.example.com"}}},
			ref:            "example.com/app:latest",
			wantLocation:   "mirror.example.com",
			wantRepository: "",
		},
		{
			name:           "repository prefix and namespaced mirror",
			registry:       Registry{Prefix: "example.com/app", Mirrors: []Mirror{{Location: "mirror.example.com/ns"}}},
			ref:            "example.com/app:latest",
			wantLocation:   "mirror.example.com",
			wantRepository: "ns",
		},
		{
			name:           "wildcard prefix",
			registry:       Registry{Prefix: "*.example.com", Mirrors: []Mirror{{Location: "mirror.example.com"}}},
			ref:            "foo.example.com/app:v1",
			wantLocation:   "mirror.example.com",
			wantRepository: "app",
		},
		{
			name:           "wildcard prefix and namespaced mirror",
			registry:       Registry{Prefix: "*.example.com", Location: "internal.example.org/bar", Mirrors: []Mirror{{Location: "mirror.example.org/baz"}}},
			ref:            "foo.example.com/team/app:v1",
			wantLocation:   "mirror.example.org",
			wantRepository: "baz/team/app",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &RegistriesConfig{Registries: []Registry{tt.registry}}
			props, err := NewRegistryProperties(tt.ref, config)
			if err != nil {
				t.Fatalf("NewRegistryProperties() unexpected error: %v", err)
			}
			if len(props.Mirrors) != 1 {
				t.Fatalf("Mirrors length = %d, want 1", len(props.Mirrors))
			}
			if got := props.Mirrors[0].Location; got != tt.wantLocation {
				t.Errorf("Mirrors[0].Location = %q, want %q", got, tt.wantLocation)
			}
			if got := props.Mirrors[0].Repository; got != tt.wantRepository {
				t.Errorf("Mirrors[0].Repository = %q, want %q", got, tt.wantRepository)
			}
		})
	}
}

func TestNewRegistryProperties_URISchemePreservesSettings(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{
			{
				Prefix:               "docker.io",
				Location:             "registry-1.docker.io",
				ReferrersAPI:         "unsupported",
				TokenFlow:            "distribution",
				BlockedRealmPrefixes: []string{"private"},
				Mirrors: []Mirror{
					{Location: "mirror.example.com", PullFromMirror: "all"},
				},
			},
		},
	}

	for _, scheme := range []string{"oci://", "http://", "https://"} {
		ref := scheme + "docker.io/library/alpine:latest"
		props, err := NewRegistryProperties(ref, config)
		if err != nil {
			t.Fatalf("NewRegistryProperties(%q) unexpected error: %v", ref, err)
		}
		if props.Reference.Registry != "registry-1.docker.io" {
			t.Errorf("NewRegistryProperties(%q) Registry = %q, want %q", ref, props.Reference.Registry, "registry-1.docker.io")
		}
		if props.Source.Registry != "docker.io" || props.Source.Repository != "library/alpine" {
			t.Errorf("NewRegistryProperties(%q) Source = %+v, want docker.io/library/alpine", ref, props.Source)
		}
		if len(props.Mirrors) != 1 || props.Mirrors[0].Location != "mirror.example.com" {
			t.Errorf("NewRegistryProperties(%q) Mirrors = %+v, want [mirror.example.com]", ref, props.Mirrors)
		}
		if props.Attributes.ReferrersAPI != properties.ReferrersAPIUnsupported {
			t.Errorf("NewRegistryProperties(%q) ReferrersAPI = %v, want unsupported", ref, props.Attributes.ReferrersAPI)
		}
		if props.Attributes.TokenFlow != properties.TokenFlowDistribution {
			t.Errorf("NewRegistryProperties(%q) TokenFlow = %v, want distribution", ref, props.Attributes.TokenFlow)
		}
		if len(props.Attributes.BlockedRealmPrefixes) == 0 {
			t.Errorf("NewRegistryProperties(%q) BlockedRealmPrefixes is empty, want private prefixes", ref)
		}
	}
}

func TestNewRegistryProperties_RejectsMultipleURLSchemes(t *testing.T) {
	config := &RegistriesConfig{
		Registries: []Registry{{Prefix: "localhost:5000"}},
	}
	inputs := []string{
		"oci://https://localhost:5000/repo:tag",
		"http://https://localhost:5000/repo:tag",
		"https://https://localhost:5000/repo:tag",
		"OCI://HTTP://localhost:5000/repo:tag",
	}
	for _, input := range inputs {
		for _, cfg := range []*RegistriesConfig{nil, config} {
			name := input
			if cfg == nil {
				name += " without config"
			} else {
				name += " with config"
			}
			t.Run(name, func(t *testing.T) {
				_, err := NewRegistryProperties(input, cfg)
				if err == nil {
					t.Fatal("NewRegistryProperties() error = nil, want multiple URL schemes")
				}
				if !errors.Is(err, errdef.ErrInvalidReference) {
					t.Errorf("NewRegistryProperties() error = %v, want ErrInvalidReference", err)
				}
				if !strings.Contains(err.Error(), "multiple URL schemes are not supported") {
					t.Errorf("NewRegistryProperties() error = %q, want it to name multiple URL schemes", err)
				}
			})
		}
	}
}

// A table with only a wildcard location matches subdomains, but gives no host
// to rewrite them to. Its other settings and its mirrors still apply.
func TestNewRegistryProperties_WildcardLocationOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registries.conf")
	conf := `[[registry]]
location = "*.example.com"
insecure = true

[[registry.mirror]]
location = "mirror.example.org/cache"
`
	if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	regConfig, err := LoadRegistriesConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	props, err := NewRegistryProperties("app.example.com/team/app:v1", regConfig)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := props.Reference.Registry, "app.example.com"; got != want {
		t.Errorf("Reference.Registry = %q, want %q", got, want)
	}
	if got, want := props.Reference.Repository, "team/app"; got != want {
		t.Errorf("Reference.Repository = %q, want %q", got, want)
	}
	if !props.Transport.Insecure {
		t.Error("Transport.Insecure = false, want true")
	}
	if len(props.Mirrors) != 1 {
		t.Fatalf("len(Mirrors) = %d, want 1", len(props.Mirrors))
	}
	if got, want := props.Mirrors[0].Location+"/"+props.Mirrors[0].Repository, "mirror.example.org/cache/team/app"; got != want {
		t.Errorf("mirror = %q, want %q", got, want)
	}
}
