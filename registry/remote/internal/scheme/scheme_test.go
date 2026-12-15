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

package scheme

import (
	"errors"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/errdef"
)

func TestTrim(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "no scheme", input: "localhost:5000/repo:tag", want: "localhost:5000/repo:tag"},
		{name: "oci", input: "oci://ghcr.io/repo:tag", want: "ghcr.io/repo:tag"},
		{name: "http", input: "http://localhost:5000/repo", want: "localhost:5000/repo"},
		{name: "https", input: "https://registry.example.com/repo", want: "registry.example.com/repo"},
		{name: "uppercase https", input: "HTTPS://localhost:5000/repo", want: "localhost:5000/repo"},
		{name: "mixed-case oci", input: "OcI://ghcr.io/repo", want: "ghcr.io/repo"},
		{name: "mixed-case http", input: "HtTp://localhost:5000/repo", want: "localhost:5000/repo"},
		{name: "bare oci", input: "oci://", want: "oci://"},
		{name: "bare http", input: "http://", want: "http://"},
		{name: "bare https", input: "https://", want: "https://"},
		{name: "scheme not at start", input: "localhost/oci://repo", want: "localhost/oci://repo"},
		{name: "host starts with http", input: "https://http.example.com/repo", want: "http.example.com/repo"},
		{name: "host starts with https", input: "http://https.example.com/repo", want: "https.example.com/repo"},
		{name: "chained http then https", input: "http://https://localhost:5000", wantErr: true},
		{name: "chained oci http https", input: "oci://http://https://localhost:5000", wantErr: true},
		{name: "repeated https", input: "https://https://localhost:5000", wantErr: true},
		{name: "repeated http", input: "http://http://localhost:5000", wantErr: true},
		{name: "mixed-case chained", input: "OCI://HTTPS://localhost:5000", wantErr: true},
		{name: "second scheme has no remainder", input: "oci://http://", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Trim(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Trim(%q) error = nil, want multiple URL schemes", tt.input)
				}
				if !errors.Is(err, errdef.ErrInvalidReference) {
					t.Errorf("Trim(%q) error = %v, want ErrInvalidReference", tt.input, err)
				}
				if !strings.Contains(err.Error(), "multiple URL schemes are not supported") {
					t.Errorf("Trim(%q) error = %q, want it to name multiple URL schemes", tt.input, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Trim(%q) error = %v", tt.input, err)
			}
			if got != tt.want {
				t.Errorf("Trim(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}
