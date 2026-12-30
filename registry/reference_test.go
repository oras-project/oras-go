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

package registry

import (
	_ "crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/oras-project/oras-go/v3/errdef"
)

const ValidDigest = "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"
const InvalidDigest = "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde"

// For a definition of what a "valid form [ABCD]" means, see reference.go.
func TestParseReferenceGoodies(t *testing.T) {
	tests := []struct {
		name         string
		image        string
		wantTemplate Reference
	}{
		{
			name:  "digest reference (valid form A)",
			image: fmt.Sprintf("hello-world@%s", ValidDigest),
			wantTemplate: Reference{
				Repository: "hello-world",
				Reference:  ValidDigest,
				Digest:     ValidDigest,
			},
		},
		{
			name:  "tag with digest (valid form B)",
			image: fmt.Sprintf("hello-world:v2@%s", ValidDigest),
			wantTemplate: Reference{
				Repository: "hello-world",
				Reference:  ValidDigest,
				Tag:        "v2",
				Digest:     ValidDigest,
			},
		},
		{
			name:  "empty tag with digest (valid form B)",
			image: fmt.Sprintf("hello-world:@%s", ValidDigest),
			wantTemplate: Reference{
				Repository: "hello-world",
				Reference:  ValidDigest,
				Digest:     ValidDigest,
			},
		},
		{
			name:  "tag reference (valid form C)",
			image: "hello-world:v1",
			wantTemplate: Reference{
				Repository: "hello-world",
				Reference:  "v1",
				Tag:        "v1",
			},
		},
		{
			name:  "basic reference (valid form D)",
			image: "hello-world",
			wantTemplate: Reference{
				Repository: "hello-world",
			},
		},
	}

	registries := []string{
		"localhost",
		"registry.example.com",
		"localhost:5000",
		"127.0.0.1:5000",
		"[::1]:5000",
	}

	for _, tt := range tests {
		want := tt.wantTemplate
		for _, registry := range registries {
			want.Registry = registry
			t.Run(tt.name, func(t *testing.T) {
				got, err := ParseReference(fmt.Sprintf("%s/%s", registry, tt.image))
				if err != nil {
					t.Errorf("ParseReference() encountered unexpected error: %v", err)
					return
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("ParseReference() = %v, want %v", got, tt.wantTemplate)
				}
			})
		}
	}
}

func TestParseReferenceUglies(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want Reference
	}{
		{
			name: "no repo name",
			raw:  "localhost",
		},
		{
			name: "missing registry",
			raw:  "hello-world:linux",
		},
		{
			name: "missing registry (issue #698)",
			raw:  "/hello-world:linux",
		},
		{
			name: "invalid repo name",
			raw:  "localhost/UPPERCASE/test",
		},
		{
			name: "invalid port",
			raw:  "localhost:v1/hello-world",
		},
		{
			name: "port-only registry",
			raw:  ":5000/minikube/iso:v1",
		},
		{
			name: "port-only registry with digest",
			raw:  fmt.Sprintf(":5000/repo@%s", ValidDigest),
		},
		{
			name: "empty host with colon",
			raw:  ":/repo:v1",
		},
		{
			name: "invalid digest",
			raw:  fmt.Sprintf("registry.example.com/foobar@%s", InvalidDigest),
		},
		{
			name: "invalid digest prefix: colon instead of the at sign",
			raw:  fmt.Sprintf("registry.example.com/hello-world:foobar:%s", ValidDigest),
		},
		{
			name: "invalid digest prefix: double at sign",
			raw:  fmt.Sprintf("registry.example.com/hello-world@@%s", ValidDigest),
		},
		{
			name: "invalid digest prefix: space",
			raw:  fmt.Sprintf("registry.example.com/hello-world @%s", ValidDigest),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseReference(tt.raw); err == nil {
				t.Errorf("ParseReference() expected an error, but got none")
				return
			}
		})
	}
}

func TestReference_Validate(t *testing.T) {
	tests := []struct {
		name      string
		reference Reference
		wantErr   bool
	}{
		{
			name: "valid reference with tag",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "v1.0.0",
			},
			wantErr: false,
		},
		{
			name: "valid reference with digest",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  ValidDigest,
			},
			wantErr: false,
		},
		{
			name: "valid reference without tag or digest",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
			},
			wantErr: false,
		},
		{
			name: "invalid registry",
			reference: Reference{
				Registry:   "invalid registry",
				Repository: "hello-world",
				Reference:  "v1.0.0",
			},
			wantErr: true,
		},
		{
			name: "invalid repository",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "INVALID_REPO",
				Reference:  "v1.0.0",
			},
			wantErr: true,
		},
		{
			name: "invalid tag",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "INVALID_TAG!",
			},
			wantErr: true,
		},
		{
			name: "invalid digest",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  InvalidDigest,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.reference.Validate(); (err != nil) != tt.wantErr {
				t.Errorf("Reference.Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestReference_Host(t *testing.T) {
	tests := []struct {
		name     string
		registry string
		want     string
	}{
		{
			name:     "docker.io",
			registry: "docker.io",
			want:     "registry-1.docker.io",
		},
		{
			name:     "other registry",
			registry: "registry.example.com",
			want:     "registry.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := Reference{
				Registry: tt.registry,
			}
			if got := ref.Host(); got != tt.want {
				t.Errorf("Reference.Host() = %v, want %v", got, tt.want)
			}
		})
	}
}
func TestReference_ReferenceOrDefault(t *testing.T) {
	tests := []struct {
		name      string
		reference Reference
		want      string
	}{
		{
			name: "empty reference",
			reference: Reference{
				Reference: "",
			},
			want: "latest",
		},
		{
			name: "non-empty reference",
			reference: Reference{
				Reference: "v1.0.0",
			},
			want: "v1.0.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.reference.ReferenceOrDefault(); got != tt.want {
				t.Errorf("Reference.ReferenceOrDefault() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReference_String(t *testing.T) {
	tests := []struct {
		name      string
		reference Reference
		want      string
	}{
		{
			name: "only registry",
			reference: Reference{
				Registry: "registry.example.com",
			},
			want: "registry.example.com",
		},
		{
			name: "registry and repository",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
			},
			want: "registry.example.com/hello-world",
		},
		{
			name: "registry, repository and tag",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "v1.0.0",
			},
			want: "registry.example.com/hello-world:v1.0.0",
		},
		{
			name: "registry, repository and digest",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  ValidDigest,
			},
			want: fmt.Sprintf("registry.example.com/hello-world@%s", ValidDigest),
		},
		{
			name: "registry, repository and invalid digest",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  InvalidDigest,
			},
			want: fmt.Sprintf("registry.example.com/hello-world:%s", InvalidDigest),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.reference.String(); got != tt.want {
				t.Errorf("Reference.String() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseReference_FormB_TagAndDigest(t *testing.T) {
	// Test Form B: repository:tag@digest
	// Validates that both tag and digest are captured correctly
	tests := []struct {
		name         string
		artifact     string
		wantRegistry string
		wantRepo     string
		wantTag      string
		wantDigest   string
		wantRef      string
	}{
		{
			name:         "tag with digest",
			artifact:     fmt.Sprintf("localhost/hello-world:v2@%s", ValidDigest),
			wantRegistry: "localhost",
			wantRepo:     "hello-world",
			wantTag:      "v2",
			wantDigest:   ValidDigest,
			wantRef:      ValidDigest,
		},
		{
			name:         "tag with digest - different tag",
			artifact:     fmt.Sprintf("registry.example.com/myapp:1.0.0@%s", ValidDigest),
			wantRegistry: "registry.example.com",
			wantRepo:     "myapp",
			wantTag:      "1.0.0",
			wantDigest:   ValidDigest,
			wantRef:      ValidDigest,
		},
		{
			name:         "tag with digest - complex tag",
			artifact:     fmt.Sprintf("localhost:5000/org/repo:v1.2.3-alpha@%s", ValidDigest),
			wantRegistry: "localhost:5000",
			wantRepo:     "org/repo",
			wantTag:      "v1.2.3-alpha",
			wantDigest:   ValidDigest,
			wantRef:      ValidDigest,
		},
		{
			name:         "empty tag with digest",
			artifact:     fmt.Sprintf("localhost/hello-world:@%s", ValidDigest),
			wantRegistry: "localhost",
			wantRepo:     "hello-world",
			wantTag:      "",
			wantDigest:   ValidDigest,
			wantRef:      ValidDigest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseReference(tt.artifact)
			if err != nil {
				t.Fatalf("ParseReference() unexpected error: %v", err)
			}

			// Validate Registry
			if got.Registry != tt.wantRegistry {
				t.Errorf("Registry = %q, want %q", got.Registry, tt.wantRegistry)
			}

			// Validate Repository
			if got.Repository != tt.wantRepo {
				t.Errorf("Repository = %q, want %q", got.Repository, tt.wantRepo)
			}

			// Validate Tag field
			if got.Tag != tt.wantTag {
				t.Errorf("Tag = %q, want %q", got.Tag, tt.wantTag)
			}

			// Validate Digest field
			if got.Digest != tt.wantDigest {
				t.Errorf("Digest = %q, want %q", got.Digest, tt.wantDigest)
			}

			// Validate Reference field (should be digest for Form B)
			if got.Reference != tt.wantRef {
				t.Errorf("Reference = %q, want %q", got.Reference, tt.wantRef)
			}

			// Validate GetReference() method
			if got.GetReference() != tt.wantRef {
				t.Errorf("GetReference() = %q, want %q", got.GetReference(), tt.wantRef)
			}
		})
	}
}

func TestReference_GetReference(t *testing.T) {
	tests := []struct {
		name      string
		reference Reference
		want      string
	}{
		{
			name: "Form A: digest only",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  ValidDigest,
				Digest:     ValidDigest,
			},
			want: ValidDigest,
		},
		{
			name: "Form B: tag with digest",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  ValidDigest,
				Tag:        "v1",
				Digest:     ValidDigest,
			},
			want: ValidDigest,
		},
		{
			name: "Form C: tag only",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "v1.0.0",
				Tag:        "v1.0.0",
			},
			want: "v1.0.0",
		},
		{
			name: "Form D: no reference",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
			},
			want: "",
		},
		{
			name: "empty Digest returns Reference field",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "latest",
				Digest:     "",
			},
			want: "latest",
		},
		{
			name: "Digest takes precedence over Reference",
			reference: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "some-tag",
				Digest:     ValidDigest,
			},
			want: ValidDigest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.reference.GetReference(); got != tt.want {
				t.Errorf("Reference.GetReference() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReference_GetReference_ParsedReferences(t *testing.T) {
	// Test GetReference with references created via ParseReference
	tests := []struct {
		name     string
		artifact string
		want     string
	}{
		{
			name:     "Form A: digest reference",
			artifact: fmt.Sprintf("localhost/hello-world@%s", ValidDigest),
			want:     ValidDigest,
		},
		{
			name:     "Form B: tag with digest",
			artifact: fmt.Sprintf("localhost/hello-world:v2@%s", ValidDigest),
			want:     ValidDigest,
		},
		{
			name:     "Form C: tag reference",
			artifact: "localhost/hello-world:v1",
			want:     "v1",
		},
		{
			name:     "Form D: no reference",
			artifact: "localhost/hello-world",
			want:     "",
		},
		{
			name:     "complex tag",
			artifact: "registry.example.com/org/repo:v1.2.3-alpha.1_build.123",
			want:     "v1.2.3-alpha.1_build.123",
		},
		{
			name:     "nested repository with digest",
			artifact: fmt.Sprintf("localhost:5000/org/team/project@%s", ValidDigest),
			want:     ValidDigest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := ParseReference(tt.artifact)
			if err != nil {
				t.Fatalf("ParseReference() unexpected error: %v", err)
			}
			if got := ref.GetReference(); got != tt.want {
				t.Errorf("Reference.GetReference() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseReferenceWithSchemes(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    Reference
		wantErr bool
	}{
		// oci:// scheme tests
		{
			name:  "oci scheme with digest (valid form A)",
			input: fmt.Sprintf("oci://localhost/hello-world@%s", ValidDigest),
			want: Reference{
				Registry:   "localhost",
				Repository: "hello-world",
				Reference:  ValidDigest,
				Digest:     ValidDigest,
			},
			wantErr: false,
		},
		{
			name:  "oci scheme with tag (valid form C)",
			input: "oci://registry.example.com/hello-world:v1",
			want: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "v1",
				Tag:        "v1",
			},
			wantErr: false,
		},
		{
			name:  "oci scheme with tag and digest (valid form B)",
			input: fmt.Sprintf("oci://registry.example.com/hello-world:v2@%s", ValidDigest),
			want: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  ValidDigest,
				Tag:        "v2",
				Digest:     ValidDigest,
			},
			wantErr: false,
		},
		{
			name:  "oci scheme basic reference (valid form D)",
			input: "oci://127.0.0.1:5000/hello-world",
			want: Reference{
				Registry:   "127.0.0.1:5000",
				Repository: "hello-world",
			},
			wantErr: false,
		},
		{
			name:  "oci scheme with IPv6 registry",
			input: "oci://[::1]:5000/hello-world:latest",
			want: Reference{
				Registry:   "[::1]:5000",
				Repository: "hello-world",
				Reference:  "latest",
				Tag:        "latest",
			},
			wantErr: false,
		},
		{
			name:  "oci scheme with multi-level repository",
			input: "oci://ghcr.io/oras-project/oras-go:v3.0.0",
			want: Reference{
				Registry:   "ghcr.io",
				Repository: "oras-project/oras-go",
				Reference:  "v3.0.0",
				Tag:        "v3.0.0",
			},
			wantErr: false,
		},

		// http:// scheme tests
		{
			name:  "http scheme with digest",
			input: fmt.Sprintf("http://localhost/hello-world@%s", ValidDigest),
			want: Reference{
				Registry:   "localhost",
				Repository: "hello-world",
				Reference:  ValidDigest,
				Digest:     ValidDigest,
			},
			wantErr: false,
		},
		{
			name:  "http scheme with tag",
			input: "http://registry.example.com:8080/hello-world:v1",
			want: Reference{
				Registry:   "registry.example.com:8080",
				Repository: "hello-world",
				Reference:  "v1",
				Tag:        "v1",
			},
			wantErr: false,
		},

		// https:// scheme tests
		{
			name:  "https scheme with digest",
			input: fmt.Sprintf("https://localhost/hello-world@%s", ValidDigest),
			want: Reference{
				Registry:   "localhost",
				Repository: "hello-world",
				Reference:  ValidDigest,
				Digest:     ValidDigest,
			},
			wantErr: false,
		},
		{
			name:  "https scheme with tag",
			input: "https://registry.example.com/hello-world:v1",
			want: Reference{
				Registry:   "registry.example.com",
				Repository: "hello-world",
				Reference:  "v1",
				Tag:        "v1",
			},
			wantErr: false,
		},

		// Backward compatibility - no scheme
		{
			name:  "no scheme (backward compatibility)",
			input: "localhost/hello-world:v1",
			want: Reference{
				Registry:   "localhost",
				Repository: "hello-world",
				Reference:  "v1",
				Tag:        "v1",
			},
			wantErr: false,
		},

		// Edge cases - invalid inputs should still fail validation
		{
			name:    "oci scheme but missing repository",
			input:   "oci://localhost",
			wantErr: true,
		},
		{
			name:    "oci scheme but invalid registry",
			input:   "oci://invalid registry/repo",
			wantErr: true,
		},
		{
			name:    "oci scheme but invalid repository name",
			input:   "oci://localhost/UPPERCASE",
			wantErr: true,
		},
		{
			name:    "scheme in wrong position (middle)",
			input:   "localhost/oci://hello-world",
			wantErr: true,
		},

		// URL schemes are case-insensitive per RFC 3986 §3.1.
		{
			name:  "uppercase OCI scheme parsed successfully",
			input: "OCI://localhost/hello-world",
			want: Reference{
				Registry:   "localhost",
				Repository: "hello-world",
			},
			wantErr: false,
		},
		{
			name:  "mixed case scheme parsed successfully",
			input: "Oci://localhost/hello-world",
			want: Reference{
				Registry:   "localhost",
				Repository: "hello-world",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseReference(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseReference() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseReference() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseReferenceRejectsMultipleURLSchemes(t *testing.T) {
	for _, input := range []string{
		"http://https://localhost:5000/hello-world:v1",
		"oci://http://https://localhost:5000/hello-world:v1",
		"HTTPS://HTTPS://localhost:5000/hello-world",
	} {
		t.Run(input, func(t *testing.T) {
			_, err := ParseReference(input)
			if err == nil {
				t.Fatal("ParseReference() error = nil, want multiple URL schemes")
			}
			if !errors.Is(err, errdef.ErrInvalidReference) {
				t.Errorf("ParseReference() error = %v, want ErrInvalidReference", err)
			}
			if !strings.Contains(err.Error(), "multiple URL schemes are not supported") {
				t.Errorf("ParseReference() error = %q, want it to name multiple URL schemes", err)
			}
		})
	}
}

// TestReference_ValidateErrors pins the exact error text of each validator on
// hand-built references. The tag and digest validators read the legacy
// Reference field, never Tag or Digest.
func TestReference_ValidateErrors(t *testing.T) {
	const (
		reg  = "registry.example.com"
		repo = "hello-world"
	)
	formB, err := ParseReference(fmt.Sprintf("%s/%s:v2@%s", reg, repo, ValidDigest))
	if err != nil {
		t.Fatalf("ParseReference() unexpected error: %v", err)
	}
	tests := []struct {
		name     string
		validate func() error
		want     string // "" means no error
	}{
		{"registry valid", Reference{Registry: reg}.ValidateRegistry, ""},
		{"registry with port", Reference{Registry: "localhost:5000"}.ValidateRegistry, ""},
		{"registry invalid", Reference{Registry: "invalid registry"}.ValidateRegistry, `invalid reference: invalid registry "invalid registry"`},
		{"registry empty", Reference{}.ValidateRegistry, `invalid reference: invalid registry ""`},
		{"registry port without host", Reference{Registry: ":5000"}.ValidateRegistry, `invalid reference: invalid registry ":5000"`},
		{"registry colon only", Reference{Registry: ":"}.ValidateRegistry, `invalid reference: invalid registry ":"`},
		{"registry unbracketed IPv6", Reference{Registry: "::1"}.ValidateRegistry, `invalid reference: invalid registry "::1"`},
		{"registry unbracketed IPv6 with port", Reference{Registry: "::1:5000"}.ValidateRegistry, `invalid reference: invalid registry "::1:5000"`},
		{"registry unbracketed IPv6 literal", Reference{Registry: "2001:db8::1"}.ValidateRegistry, `invalid reference: invalid registry "2001:db8::1"`},
		{"registry bracketed IPv6 with port", Reference{Registry: "[::1]:5000"}.ValidateRegistry, ""},
		{"repository valid", Reference{Repository: "org/hello-world"}.ValidateRepository, ""},
		{"repository invalid", Reference{Repository: "INVALID_REPO"}.ValidateRepository, `invalid reference: invalid repository "INVALID_REPO"`},
		{"repository empty", Reference{}.ValidateRepository, `invalid reference: invalid repository ""`},
		{"tag valid", Reference{Reference: "v1.0.0"}.ValidateReferenceAsTag, ""},
		{"tag invalid", Reference{Reference: "INVALID_TAG!"}.ValidateReferenceAsTag, `invalid reference: invalid tag "INVALID_TAG!"`},
		{"tag empty", Reference{}.ValidateReferenceAsTag, `invalid reference: invalid tag ""`},
		{"tag empty, Tag field set", Reference{Tag: "v1"}.ValidateReferenceAsTag, `invalid reference: invalid tag ""`},
		{"tag valid, Tag field invalid", Reference{Reference: "v1", Tag: "bad tag!"}.ValidateReferenceAsTag, ""},
		{"tag on form B reads the digest", formB.ValidateReferenceAsTag, fmt.Sprintf(`invalid reference: invalid tag %q`, ValidDigest)},
		{"digest valid", Reference{Reference: ValidDigest}.ValidateReferenceAsDigest, ""},
		{"digest valid on form B", formB.ValidateReferenceAsDigest, ""},
		{"digest invalid length", Reference{Reference: InvalidDigest}.ValidateReferenceAsDigest, fmt.Sprintf(`invalid reference: invalid digest %q: invalid checksum digest length`, InvalidDigest)},
		{"digest empty", Reference{}.ValidateReferenceAsDigest, `invalid reference: invalid digest "": invalid checksum digest format`},
		{"digest empty, Digest field set", Reference{Digest: ValidDigest}.ValidateReferenceAsDigest, `invalid reference: invalid digest "": invalid checksum digest format`},
		{"digest is a tag", Reference{Reference: "v1"}.ValidateReferenceAsDigest, `invalid reference: invalid digest "v1": invalid checksum digest format`},
		{"reference empty", Reference{Tag: "bad tag!", Digest: InvalidDigest}.ValidateReference, ""},
		{"reference colon is a digest", Reference{Reference: "v1:x"}.ValidateReference, `invalid reference: invalid digest "v1:x": unsupported digest algorithm`},
		{"reference no colon is a tag", Reference{Reference: "bad tag"}.ValidateReference, `invalid reference: invalid tag "bad tag"`},
		{"reference ignores Tag field", Reference{Reference: "v1", Tag: "bad tag!"}.ValidateReference, ""},
		{"reference ignores Digest field", Reference{Reference: "v1", Digest: InvalidDigest}.ValidateReference, ""},
		{"validate stops at registry", Reference{Registry: "a b", Repository: "A", Reference: "!"}.Validate, `invalid reference: invalid registry "a b"`},
		{"validate stops at repository", Reference{Registry: reg, Repository: "A", Reference: "!"}.Validate, `invalid reference: invalid repository "A"`},
		{"validate checks reference", Reference{Registry: reg, Repository: repo, Reference: "!"}.Validate, `invalid reference: invalid tag "!"`},
		{"validate form B", formB.Validate, ""},
		{"validate ignores Tag and Digest", Reference{Registry: reg, Repository: repo, Tag: "!", Digest: "x"}.Validate, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("error = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Fatalf("error = %v, want %s", err, tt.want)
			}
			if !errors.Is(err, errdef.ErrInvalidReference) {
				t.Errorf("errors.Is(%v, ErrInvalidReference) = false, want true", err)
			}
		})
	}
}

// TestReference_GetDigest_Empty pins the error of GetDigest on an empty
// reference: go-digest's format error, not ErrInvalidReference, even when the
// Digest field is set.
func TestReference_GetDigest_Empty(t *testing.T) {
	for _, r := range []Reference{{}, {Digest: ValidDigest}} {
		d, err := r.GetDigest()
		if d != "" {
			t.Errorf("GetDigest() = %q, want empty", d)
		}
		if !errors.Is(err, digest.ErrDigestInvalidFormat) {
			t.Errorf("GetDigest() error = %v, want %v", err, digest.ErrDigestInvalidFormat)
		}
		if errors.Is(err, errdef.ErrInvalidReference) {
			t.Errorf("GetDigest() error %v is ErrInvalidReference, want it not to be", err)
		}
	}
}

// TestReference_String_FormB pins that String drops the tag of a form B
// reference and prints only repo@digest.
func TestReference_String_FormB(t *testing.T) {
	want := "localhost:5000/org/repo@" + ValidDigest
	formB, err := ParseReference("localhost:5000/org/repo:v2@" + ValidDigest)
	if err != nil {
		t.Fatalf("ParseReference() unexpected error: %v", err)
	}
	handBuilt := Reference{Registry: "localhost:5000", Repository: "org/repo", Reference: ValidDigest, Tag: "v2", Digest: ValidDigest}
	for _, r := range []Reference{formB, handBuilt} {
		if got := r.String(); got != want {
			t.Errorf("String() = %q, want %q", got, want)
		}
	}
	// The Tag and Digest fields are ignored when Reference is empty.
	r := Reference{Registry: "localhost", Repository: "repo", Tag: "v1", Digest: ValidDigest}
	if got, want := r.String(), "localhost/repo"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}

func TestReference_Host_Forms(t *testing.T) {
	for registry, want := range map[string]string{
		"docker.io":       "registry-1.docker.io",
		"docker.io:443":   "docker.io:443",
		"DOCKER.IO":       "DOCKER.IO",
		"index.docker.io": "index.docker.io",
		"localhost:5000":  "localhost:5000",
		"[::1]:5000":      "[::1]:5000",
		"":                "",
	} {
		if got := (Reference{Registry: registry}).Host(); got != want {
			t.Errorf("Reference{Registry: %q}.Host() = %q, want %q", registry, got, want)
		}
	}
}
