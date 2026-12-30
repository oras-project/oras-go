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

func TestParseResource(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  Resource
	}{
		{name: "registry", input: "example.com", want: Resource{Registry: "example.com"}},
		{name: "namespace", input: "example.com/myspace", want: Resource{Registry: "example.com", Path: "myspace"}},
		{name: "repository", input: "example.com/myspace/app", want: Resource{Registry: "example.com", Path: "myspace/app"}},
		{name: "port", input: "localhost:5000/ns", want: Resource{Registry: "localhost:5000", Path: "ns"}},
		{name: "oci scheme", input: "oci://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "http scheme", input: "http://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "https scheme", input: "https://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "https scheme whose host starts with http", input: "https://http.example.com/ns", want: Resource{Registry: "http.example.com", Path: "ns"}},
		{name: "http scheme whose host starts with https", input: "http://https.example.com/ns", want: Resource{Registry: "https.example.com", Path: "ns"}},
		{name: "uppercase OCI scheme", input: "OCI://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "uppercase HTTP scheme", input: "HTTP://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "uppercase HTTPS scheme", input: "HTTPS://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "mixed-case OCI scheme", input: "OcI://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "mixed-case HTTP scheme", input: "HtTp://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "mixed-case HTTPS scheme", input: "HtTpS://example.com/ns", want: Resource{Registry: "example.com", Path: "ns"}},
		{name: "trailing slash", input: "https://example.com/", want: Resource{Registry: "example.com"}},
		{name: "trailing slash on path", input: "example.com/myspace/app/", want: Resource{Registry: "example.com", Path: "myspace/app"}},
		{name: "uppercase registry", input: "EXAMPLE.com/ns/app", want: Resource{Registry: "example.com", Path: "ns/app"}},
		{name: "uppercase registry with port", input: "LOCALHOST:5000/ns", want: Resource{Registry: "localhost:5000", Path: "ns"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseResource(tt.input)
			if err != nil {
				t.Fatalf("ParseResource() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("ParseResource() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseResourceRejectsReferencesAndInvalidPaths(t *testing.T) {
	tests := []string{
		"example.com/myspace:v1",
		"example.com/myspace@sha256:deadbeef",
		"/",
		"example.com//",
		"example.com/myspace//",
		"example.com/UPPER",
		"example.com/a//b",
		"example.com/a b",
		"invalid host/ns",
		"",
	}
	for _, input := range tests {
		t.Run(strings.ReplaceAll(input, "/", "_"), func(t *testing.T) {
			if _, err := ParseResource(input); err == nil {
				t.Fatalf("ParseResource(%q) expected an error", input)
			} else if !errors.Is(err, errdef.ErrInvalidReference) {
				t.Errorf("ParseResource(%q) error = %v, want errors.Is(err, ErrInvalidReference)", input, err)
			}
		})
	}
}

func TestParseResourceTagDigestError(t *testing.T) {
	for _, input := range []string{"example.com/myspace:v1", "example.com/myspace@sha256:deadbeef"} {
		t.Run(input, func(t *testing.T) {
			_, err := ParseResource(input)
			if err == nil || !strings.Contains(err.Error(), "must not include a tag or digest") {
				t.Fatalf("ParseResource(%q) error = %v, want tag/digest error", input, err)
			}
			if !errors.Is(err, errdef.ErrInvalidReference) {
				t.Errorf("ParseResource(%q) error = %v, want errors.Is(err, ErrInvalidReference)", input, err)
			}
		})
	}
}

func TestParseResourceRejectsMultipleURLSchemes(t *testing.T) {
	inputs := []string{
		"http://https://localhost:5000",
		"oci://http://https://localhost:5000",
		"https://https://localhost:5000",
		"OCI://HTTPS://localhost:5000",
		"oci://http://",
	}
	for _, input := range inputs {
		t.Run(input, func(t *testing.T) {
			_, err := ParseResource(input)
			if err == nil {
				t.Fatal("ParseResource() error = nil, want multiple URL schemes")
			}
			if !errors.Is(err, errdef.ErrInvalidReference) {
				t.Errorf("ParseResource() error = %v, want ErrInvalidReference", err)
			}
			if !strings.Contains(err.Error(), "multiple URL schemes are not supported") {
				t.Errorf("ParseResource() error = %q, want it to name multiple URL schemes", err)
			}
		})
	}
}

func TestResourceHost(t *testing.T) {
	tests := []struct {
		name     string
		resource Resource
		want     string
	}{
		{name: "docker hub", resource: Resource{Registry: "docker.io"}, want: "registry-1.docker.io"},
		{name: "other registry", resource: Resource{Registry: "ghcr.io"}, want: "ghcr.io"},
		{name: "registry port", resource: Resource{Registry: "localhost:5000"}, want: "localhost:5000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.resource.Host(); got != tt.want {
				t.Errorf("Resource.Host() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResourceString(t *testing.T) {
	tests := []struct {
		name     string
		resource Resource
		want     string
	}{
		{name: "registry", resource: Resource{Registry: "example.com"}, want: "example.com"},
		{name: "namespace", resource: Resource{Registry: "example.com", Path: "myspace"}, want: "example.com/myspace"},
		{name: "repository", resource: Resource{Registry: "example.com", Path: "myspace/app"}, want: "example.com/myspace/app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.resource.String(); got != tt.want {
				t.Errorf("Resource.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResource_Host_forms(t *testing.T) {
	for registry, want := range map[string]string{
		"docker.io":            "registry-1.docker.io",
		"registry-1.docker.io": "registry-1.docker.io",
		"DOCKER.IO":            "DOCKER.IO",
		"docker.io:443":        "docker.io:443",
		"index.docker.io":      "index.docker.io",
		"":                     "",
	} {
		if got := (Resource{Registry: registry}).Host(); got != want {
			t.Errorf("Resource{Registry: %q}.Host() = %q, want %q", registry, got, want)
		}
	}
}
