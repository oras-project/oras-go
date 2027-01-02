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

package properties

import (
	"errors"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/errdef"
)

func TestNewReference(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantReg    string
		wantRepo   string
		wantTag    string
		wantDigest string
		wantErr    bool
	}{
		{
			name:     "registry and repository with tag",
			input:    "docker.io/library/alpine:latest",
			wantReg:  "docker.io",
			wantRepo: "library/alpine",
			wantTag:  "latest",
		},
		{
			name:       "registry and repository with digest",
			input:      "docker.io/library/alpine@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantReg:    "docker.io",
			wantRepo:   "library/alpine",
			wantDigest: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name:       "tag and digest (digest takes precedence)",
			input:      "docker.io/library/alpine:latest@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantReg:    "docker.io",
			wantRepo:   "library/alpine",
			wantTag:    "latest",
			wantDigest: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name:     "registry with port",
			input:    "localhost:5000/repo:v1",
			wantReg:  "localhost:5000",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:       "empty tag with digest",
			input:      "docker.io/library/alpine:@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantReg:    "docker.io",
			wantRepo:   "library/alpine",
			wantDigest: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name:     "oci scheme",
			input:    "oci://ghcr.io/myorg/myrepo:latest",
			wantReg:  "ghcr.io",
			wantRepo: "myorg/myrepo",
			wantTag:  "latest",
		},
		{
			name:     "https scheme",
			input:    "https://registry.example.com/repo:v1",
			wantReg:  "registry.example.com",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:     "http scheme",
			input:    "http://localhost:5000/repo:v1",
			wantReg:  "localhost:5000",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:     "https scheme whose host starts with http",
			input:    "https://http.example.com/repo:v1",
			wantReg:  "http.example.com",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:     "http scheme whose host starts with https",
			input:    "http://https.example.com/repo:v1",
			wantReg:  "https.example.com",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:     "uppercase OCI scheme",
			input:    "OCI://ghcr.io/myorg/myrepo:latest",
			wantReg:  "ghcr.io",
			wantRepo: "myorg/myrepo",
			wantTag:  "latest",
		},
		{
			name:     "uppercase HTTP scheme",
			input:    "HTTP://localhost:5000/repo:v1",
			wantReg:  "localhost:5000",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:     "uppercase HTTPS scheme",
			input:    "HTTPS://registry.example.com/repo:v1",
			wantReg:  "registry.example.com",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:     "mixed-case OCI scheme",
			input:    "OcI://ghcr.io/myorg/myrepo:latest",
			wantReg:  "ghcr.io",
			wantRepo: "myorg/myrepo",
			wantTag:  "latest",
		},
		{
			name:     "mixed-case HTTP scheme",
			input:    "HtTp://localhost:5000/repo:v1",
			wantReg:  "localhost:5000",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:     "mixed-case HTTPS scheme",
			input:    "HtTpS://registry.example.com/repo:v1",
			wantReg:  "registry.example.com",
			wantRepo: "repo",
			wantTag:  "v1",
		},
		{
			name:    "registry without repository",
			input:   "docker.io",
			wantErr: true,
		},
		{
			name:     "no reference (Form D)",
			input:    "docker.io/library/alpine",
			wantReg:  "docker.io",
			wantRepo: "library/alpine",
		},
		{
			name:     "mixed-case registry host is lower-cased, tag preserved",
			input:    "LocalHost:5000/repo:V1",
			wantReg:  "localhost:5000",
			wantRepo: "repo",
			wantTag:  "V1",
		},
		{
			name:    "invalid - missing repository",
			input:   "docker.io",
			wantErr: true,
		},
		{
			name:    "invalid - spaces in reference",
			input:   "docker.io/library/alpine with spaces",
			wantErr: true,
		},
		{
			name:    "invalid - tag with digest",
			input:   "docker.io/library/alpine:bad tag@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantErr: true,
		},
		{
			name:    "invalid - port-only registry",
			input:   ":5000/minikube/iso:v1",
			wantErr: true,
		},
		{
			name:    "invalid - port-only registry with digest",
			input:   ":5000/repo@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantErr: true,
		},
		{
			name:    "invalid - empty host with colon",
			input:   ":/repo:v1",
			wantErr: true,
		},
		{
			name:    "invalid - unbracketed IPv6 registry",
			input:   "::1/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - unbracketed IPv6 registry with port",
			input:   "::1:5000/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - unbracketed IPv6 literal registry",
			input:   "2001:db8::1/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - registry with an exclamation mark",
			input:   "reg!istry/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - registry with parentheses",
			input:   "a(b)/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - registry with a comma",
			input:   "a,b/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - registry with a dollar sign",
			input:   "a$b/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - registry with an ampersand and a port",
			input:   "a&b:5000/repo:tag",
			wantErr: true,
		},
		{
			name:    "invalid - registry with a tilde",
			input:   "a~b/repo:tag",
			wantErr: true,
		},
		{
			name:     "registry with an internationalized domain name",
			input:    "münchen.example/repo:tag",
			wantReg:  "münchen.example",
			wantRepo: "repo",
			wantTag:  "tag",
		},
		{
			name:     "registry with an underscore",
			input:    "my_registry:5000/repo:tag",
			wantReg:  "my_registry:5000",
			wantRepo: "repo",
			wantTag:  "tag",
		},
		{
			name:     "bracketed IPv6 registry",
			input:    "[::1]/repo:tag",
			wantReg:  "[::1]",
			wantRepo: "repo",
			wantTag:  "tag",
		},
		{
			name:     "bracketed IPv6 registry with port",
			input:    "[::1]:5000/repo:tag",
			wantReg:  "[::1]:5000",
			wantRepo: "repo",
			wantTag:  "tag",
		},
		{
			name:     "bracketed IPv6 literal registry with port",
			input:    "[2001:db8::1]:5000/repo:tag",
			wantReg:  "[2001:db8::1]:5000",
			wantRepo: "repo",
			wantTag:  "tag",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := NewReference(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewReference() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}
			if ref.Registry != tt.wantReg {
				t.Errorf("Registry = %q, want %q", ref.Registry, tt.wantReg)
			}
			if ref.Repository != tt.wantRepo {
				t.Errorf("Repository = %q, want %q", ref.Repository, tt.wantRepo)
			}
			if ref.Tag != tt.wantTag {
				t.Errorf("Tag = %q, want %q", ref.Tag, tt.wantTag)
			}
			if ref.Digest != tt.wantDigest {
				t.Errorf("Digest = %q, want %q", ref.Digest, tt.wantDigest)
			}
		})
	}
}

func TestNewReference_RegistryPortRange(t *testing.T) {
	for _, tt := range []struct {
		registry string
		wantErr  error
	}{
		{"localhost:0", errdef.ErrInvalidReference},
		{"localhost:1", nil},
		{"localhost:65535", nil},
		{"localhost:99999", errdef.ErrInvalidReference},
		{"[::1]:65536", errdef.ErrInvalidReference},
	} {
		t.Run(tt.registry, func(t *testing.T) {
			_, err := NewReference(tt.registry + "/repo:tag")
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("NewReference() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewReference_EmptyComponents(t *testing.T) {
	for _, input := range []string{
		"ghcr.io/repo:",
		"ghcr.io/repo@",
		"ghcr.io/repo:@",
		"ghcr.io/repo:tag@",
	} {
		t.Run(input, func(t *testing.T) {
			if _, err := NewReference(input); !errors.Is(err, errdef.ErrInvalidReference) {
				t.Errorf("NewReference(%q) error = %v, want ErrInvalidReference", input, err)
			}
			if _, err := NewReferenceList(input); !errors.Is(err, errdef.ErrInvalidReference) {
				t.Errorf("NewReferenceList(%q) error = %v, want ErrInvalidReference", input, err)
			}
		})
	}
}

func TestNewReferenceList(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantCount   int
		wantTags    []string
		wantDigests []string
		wantErr     bool
	}{
		{
			name:      "multiple tags",
			input:     "localhost:5000/repo:v1,v2,v3",
			wantCount: 3,
			wantTags:  []string{"v1", "v2", "v3"},
		},
		{
			name:      "single tag",
			input:     "localhost:5000/repo:latest",
			wantCount: 1,
			wantTags:  []string{"latest"},
		},
		{
			name:    "empty list",
			input:   "localhost:5000/repo:",
			wantErr: true,
		},
		{
			name:      "uppercase OCI scheme",
			input:     "OCI://localhost:5000/repo:v1,v2,v3",
			wantCount: 3,
			wantTags:  []string{"v1", "v2", "v3"},
		},
		{
			name:      "uppercase HTTP scheme",
			input:     "HTTP://localhost:5000/repo:v1,v2,v3",
			wantCount: 3,
			wantTags:  []string{"v1", "v2", "v3"},
		},
		{
			name:      "uppercase HTTPS scheme",
			input:     "HTTPS://registry.example.com/repo:v1,v2,v3",
			wantCount: 3,
			wantTags:  []string{"v1", "v2", "v3"},
		},
		{
			name:      "mixed-case OCI scheme",
			input:     "OcI://localhost:5000/repo:v1,v2,v3",
			wantCount: 3,
			wantTags:  []string{"v1", "v2", "v3"},
		},
		{
			name:      "mixed-case HTTP scheme",
			input:     "HtTp://localhost:5000/repo:v1,v2,v3",
			wantCount: 3,
			wantTags:  []string{"v1", "v2", "v3"},
		},
		{
			name:      "mixed-case HTTPS scheme",
			input:     "HtTpS://registry.example.com/repo:v1,v2,v3",
			wantCount: 3,
			wantTags:  []string{"v1", "v2", "v3"},
		},
		{
			name:    "empty item in list",
			input:   "localhost:5000/repo:v1,,v3",
			wantErr: true,
		},
		{
			name:        "multiple digests",
			input:       "localhost:5000/repo@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855,sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
			wantCount:   2,
			wantTags:    []string{"", ""},
			wantDigests: []string{"sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"},
		},
		{
			name:        "tag with digest",
			input:       "localhost:5000/repo:v1@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantCount:   1,
			wantTags:    []string{"v1"},
			wantDigests: []string{"sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		},
		{
			name:        "tag with spaces and digest",
			input:       "localhost:5000/repo: v1 @sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantCount:   1,
			wantTags:    []string{"v1"},
			wantDigests: []string{"sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		},
		{
			name:    "invalid tag with digest",
			input:   "localhost:5000/repo:bad tag@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantErr: true,
		},
		{
			name:    "tags with digest",
			input:   "localhost:5000/repo:v1,v2@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			wantErr: true,
		},
		{
			name:    "tag with digest list",
			input:   "localhost:5000/repo:v1@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855,sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs, err := NewReferenceList(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewReferenceList() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				if !errors.Is(err, errdef.ErrInvalidReference) {
					t.Errorf("NewReferenceList() error = %v, want ErrInvalidReference", err)
				}
				return
			}
			if len(refs) != tt.wantCount {
				t.Errorf("len(refs) = %d, want %d", len(refs), tt.wantCount)
			}
			for i, ref := range refs {
				if ref.Tag != tt.wantTags[i] {
					t.Errorf("refs[%d].Tag = %q, want %q", i, ref.Tag, tt.wantTags[i])
				}
				var wantDigest string
				if tt.wantDigests != nil {
					wantDigest = tt.wantDigests[i]
				}
				if ref.Digest != wantDigest {
					t.Errorf("refs[%d].Digest = %q, want %q", i, ref.Digest, wantDigest)
				}
			}
		})
	}
}

func TestReference_Validate(t *testing.T) {
	tests := []struct {
		name    string
		ref     Reference
		wantErr bool
	}{
		{
			name: "valid with tag",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/alpine",
				Tag:        "latest",
			},
			wantErr: false,
		},
		{
			name: "valid with digest",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/alpine",
				Digest:     "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			wantErr: false,
		},
		{
			name: "valid with tag and digest",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/alpine",
				Tag:        "latest",
				Digest:     "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			wantErr: false,
		},
		{
			name: "invalid registry",
			ref: Reference{
				Registry:   "invalid registry with spaces",
				Repository: "repo",
			},
			wantErr: true,
		},
		{
			name: "invalid repository",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "INVALID_UPPERCASE",
			},
			wantErr: true,
		},
		{
			name: "invalid tag",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "repo",
				Tag:        "invalid tag with spaces",
			},
			wantErr: true,
		},
		{
			name: "invalid tag with digest",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "repo",
				Tag:        "invalid tag with spaces",
				Digest:     "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			wantErr: true,
		},
		{
			name: "invalid digest",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "repo",
				Digest:     "not-a-valid-digest",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.ref.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestReference_GetReference(t *testing.T) {
	tests := []struct {
		name string
		ref  Reference
		want string
	}{
		{
			name: "digest takes precedence",
			ref: Reference{
				Tag:    "latest",
				Digest: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			want: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name: "tag only",
			ref: Reference{
				Tag: "latest",
			},
			want: "latest",
		},
		{
			name: "empty",
			ref:  Reference{},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ref.GetReference(); got != tt.want {
				t.Errorf("GetReference() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReference_ReferenceOrDefault(t *testing.T) {
	tests := []struct {
		name string
		ref  Reference
		want string
	}{
		{
			name: "with tag",
			ref: Reference{
				Tag: "v1",
			},
			want: "v1",
		},
		{
			name: "with digest",
			ref: Reference{
				Digest: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			want: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name: "empty returns latest",
			ref:  Reference{},
			want: "latest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ref.ReferenceOrDefault(); got != tt.want {
				t.Errorf("ReferenceOrDefault() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReference_Host(t *testing.T) {
	tests := []struct {
		name string
		ref  Reference
		want string
	}{
		{
			name: "docker.io returns registry-1.docker.io",
			ref: Reference{
				Registry: "docker.io",
			},
			want: "registry-1.docker.io",
		},
		{
			name: "other registry unchanged",
			ref: Reference{
				Registry: "ghcr.io",
			},
			want: "ghcr.io",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ref.Host(); got != tt.want {
				t.Errorf("Host() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReference_Resource(t *testing.T) {
	tests := []struct {
		name string
		ref  Reference
		want Resource
	}{
		{
			name: "registry only",
			ref: Reference{
				Registry: "registry.example.com",
			},
			want: Resource{Registry: "registry.example.com"},
		},
		{
			name: "repository",
			ref: Reference{
				Registry:   "registry.example.com",
				Repository: "namespace/app",
			},
			want: Resource{Registry: "registry.example.com", Path: "namespace/app"},
		},
		{
			name: "tag and digest are dropped",
			ref: Reference{
				Registry:   "registry.example.com",
				Repository: "app",
				Tag:        "latest",
				Digest:     "sha256:b5b2b2c507a0944348e0303114d8d93aaaa081732b86451d9bce1f432a537bc7",
			},
			want: Resource{Registry: "registry.example.com", Path: "app"},
		},
		{
			name: "registry is lower-cased",
			ref: Reference{
				Registry:   "Registry.Example.COM",
				Repository: "app",
			},
			want: Resource{Registry: "registry.example.com", Path: "app"},
		},
		{
			name: "docker.io keeps its canonical name",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/hello-world",
			},
			want: Resource{Registry: "docker.io", Path: "library/hello-world"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ref.Resource(); got != tt.want {
				t.Errorf("Resource() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReference_String(t *testing.T) {
	tests := []struct {
		name string
		ref  Reference
		want string
	}{
		{
			name: "registry only",
			ref: Reference{
				Registry: "docker.io",
			},
			want: "docker.io",
		},
		{
			name: "with repository",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/alpine",
			},
			want: "docker.io/library/alpine",
		},
		{
			name: "with tag",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/alpine",
				Tag:        "latest",
			},
			want: "docker.io/library/alpine:latest",
		},
		{
			name: "with digest",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/alpine",
				Digest:     "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			want: "docker.io/library/alpine@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name: "with tag and digest",
			ref: Reference{
				Registry:   "docker.io",
				Repository: "library/alpine",
				Tag:        "latest",
				Digest:     "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			want: "docker.io/library/alpine:latest@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ref.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReference_GetDigest(t *testing.T) {
	tests := []struct {
		name    string
		ref     Reference
		wantErr bool
	}{
		{
			name: "valid digest",
			ref: Reference{
				Digest: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			},
			wantErr: false,
		},
		{
			name:    "empty digest",
			ref:     Reference{},
			wantErr: true,
		},
		{
			name: "invalid digest",
			ref: Reference{
				Digest: "invalid",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.ref.GetDigest()
			if (err != nil) != tt.wantErr {
				t.Errorf("GetDigest() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestMultipleURLSchemesRejected(t *testing.T) {
	inputs := []string{
		"http://https://localhost:5000/repo:tag",
		"oci://http://https://localhost:5000/repo:tag",
		"https://https://localhost:5000/repo:tag",
		"oci://oci://ghcr.io/repo:tag",
		"http://http://localhost:5000/repo:tag",
		"OCI://HTTPS://localhost:5000/repo:tag",
		"HtTp://HtTpS://localhost:5000/repo:v1,v2",
		"oci://http://",
	}
	for _, input := range inputs {
		t.Run(input, func(t *testing.T) {
			_, err := NewReference(input)
			assertMultipleURLSchemes(t, err)
			_, err = NewReferenceList(input)
			assertMultipleURLSchemes(t, err)
		})
	}
}

func assertMultipleURLSchemes(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("error = nil, want multiple URL schemes")
	}
	if !errors.Is(err, errdef.ErrInvalidReference) {
		t.Errorf("error = %v, want ErrInvalidReference", err)
	}
	if !strings.Contains(err.Error(), "multiple URL schemes are not supported") {
		t.Errorf("error = %q, want it to name multiple URL schemes", err)
	}
}
