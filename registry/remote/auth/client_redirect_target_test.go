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

package auth

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/internal/urlutil"
)

func Test_validateRegistryTarget(t *testing.T) {
	setLookupIPAddr(t, fakeLookupIPAddr(map[string][]string{
		"registry.example.com": {"203.0.113.10"},
		"cdn.example.com":      {"198.51.100.20"},
		"internal.example.com": {"10.1.2.3"},
		"evil.example.com":     {"203.0.113.66", "127.0.0.1"},
		"localhost":            {"127.0.0.1", "::1"},
		"registry.local":       {"127.0.0.1"},
	}))
	tests := []struct {
		name      string
		origin    string
		target    string
		usedHTTPS bool
		prefixes  []netip.Prefix
		wantErr   string
	}{
		{name: "public host", origin: "https://registry.example.com/v2/", target: "https://cdn.example.com/blob", usedHTTPS: true},
		{name: "private address over VPN", origin: "https://registry.example.com/v2/", target: "https://10.0.0.5/blob", usedHTTPS: true},
		{name: "host resolving to private address", origin: "https://registry.example.com/v2/", target: "https://internal.example.com/blob", usedHTTPS: true},
		{name: "same hostname on loopback", origin: "http://127.0.0.1:5000/v2/", target: "http://127.0.0.1:5001/v2/"},
		{name: "loopback registry to loopback", origin: "http://registry.local:5000/v2/", target: "http://127.0.0.1:9000/blob"},
		{name: "localhost registry to loopback alias", origin: "http://localhost:5000/v2/", target: "http://127.0.0.2:9000/blob"},
		{name: "unresolvable host", origin: "https://registry.example.com/v2/", target: "https://unknown.example.com/blob", usedHTTPS: true},
		{name: "loopback literal", origin: "https://registry.example.com/v2/", target: "https://127.0.0.1:8080/probe", usedHTTPS: true, wantErr: `destination host "127.0.0.1" is 127.0.0.1, in blocked prefix 127.0.0.0/8`},
		{name: "loopback over http from http registry", origin: "http://registry.example.com/v2/", target: "http://127.0.0.1:8080/probe", wantErr: "in blocked prefix 127.0.0.0/8"},
		{name: "cloud metadata", origin: "http://registry.example.com/v2/", target: "http://169.254.169.254/latest/meta-data/", wantErr: "in blocked prefix 169.254.0.0/16"},
		{name: "IPv4-mapped loopback", origin: "http://registry.example.com/v2/", target: "http://[::ffff:127.0.0.1]/", wantErr: "in blocked prefix 127.0.0.0/8"},
		{name: "IPv6 loopback", origin: "http://registry.example.com/v2/", target: "http://[::1]/", wantErr: "in blocked prefix ::1/128"},
		{name: "unspecified", origin: "http://registry.example.com/v2/", target: "http://0.0.0.0:8080/", wantErr: "in blocked prefix 0.0.0.0/8"},
		{name: "host resolving to loopback", origin: "https://registry.example.com/v2/", target: "https://evil.example.com/", usedHTTPS: true, wantErr: `destination host "evil.example.com" resolves to 127.0.0.1`},
		{name: "localhost", origin: "https://registry.example.com/v2/", target: "https://localhost/", usedHTTPS: true, wantErr: "resolves to 127.0.0.1"},
		{name: "https to http downgrade", origin: "https://registry.example.com/v2/", target: "http://cdn.example.com/blob", usedHTTPS: true, wantErr: "uses http but https was used before"},
		{name: "downgrade on same host", origin: "https://registry.example.com/v2/", target: "http://registry.example.com/v2/", usedHTTPS: true, wantErr: "uses http but https was used before"},
		{name: "unsupported scheme", origin: "https://registry.example.com/v2/", target: "ftp://cdn.example.com/blob", usedHTTPS: true, wantErr: `unsupported scheme "ftp"`},
		{name: "empty denylist allows loopback", origin: "https://registry.example.com/v2/", target: "https://127.0.0.1/", usedHTTPS: true, prefixes: []netip.Prefix{}},
		{name: "empty denylist keeps downgrade check", origin: "https://registry.example.com/v2/", target: "http://127.0.0.1/", usedHTTPS: true, prefixes: []netip.Prefix{}, wantErr: "uses http but https was used before"},
		{name: "strict denylist blocks private", origin: "https://registry.example.com/v2/", target: "https://10.0.0.5/", usedHTTPS: true, prefixes: append(DefaultBlockedRealmPrefixes(), PrivateRealmPrefixes()...), wantErr: "in blocked prefix 10.0.0.0/8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin, err := url.Parse(tt.origin)
			if err != nil {
				t.Fatal(err)
			}
			target, err := url.Parse(tt.target)
			if err != nil {
				t.Fatal(err)
			}
			err = validateRegistryTarget(context.Background(), target, origin, tt.usedHTTPS, tt.prefixes)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("validateRegistryTarget() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("validateRegistryTarget() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// TestClient_Do_RedirectTarget checks that a registry cannot redirect a request
// into a blocked address range, and that the target is never contacted.
func TestClient_Do_RedirectTarget(t *testing.T) {
	setLookupIPAddr(t, fakeLookupIPAddr(map[string][]string{
		"registry.example.com": {"203.0.113.10"},
		"cdn.example.com":      {"198.51.100.20"},
	}))
	const manifest = "/v2/repo/manifests/tag"
	tests := []struct {
		name     string
		registry string
		location []string
		prefixes []netip.Prefix
		wantErr  string
	}{
		{name: "loopback", registry: "http://registry.example.com", location: []string{"http://127.0.0.1:24501/internal/probe"}, wantErr: "in blocked prefix 127.0.0.0/8"},
		{name: "cloud metadata", registry: "http://registry.example.com", location: []string{"http://169.254.169.254/latest/meta-data/"}, wantErr: "in blocked prefix 169.254.0.0/16"},
		{name: "second hop to loopback", registry: "https://registry.example.com", location: []string{"https://cdn.example.com/a", "https://127.0.0.1/b"}, wantErr: "in blocked prefix 127.0.0.0/8"},
		{name: "second hop downgrade", registry: "https://registry.example.com", location: []string{"https://cdn.example.com/a", "http://cdn.example.com/b"}, wantErr: "uses http but https was used before"},
		{name: "public object storage", registry: "https://registry.example.com", location: []string{"https://cdn.example.com/blob"}},
		{name: "private object storage", registry: "https://registry.example.com", location: []string{"https://10.0.0.5/blob"}},
		{name: "loopback registry", registry: "http://127.0.0.1:5000", location: []string{"http://127.0.0.2:9000/blob"}},
		{name: "opt out", registry: "http://registry.example.com", location: []string{"http://127.0.0.1:24501/internal/probe"}, prefixes: []netip.Prefix{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var visited []string
			transport := upgradeRoundTripper(func(req *http.Request) (*http.Response, error) {
				visited = append(visited, req.URL.String())
				header := http.Header{}
				status := http.StatusOK
				if hop := len(visited) - 1; hop < len(tt.location) {
					status = http.StatusTemporaryRedirect
					header.Set("Location", tt.location[hop])
				}
				return &http.Response{
					StatusCode: status, Header: header, Request: req,
					Body: io.NopCloser(strings.NewReader("{}")),
				}, nil
			})
			client := &Client{
				Client:               &http.Client{Transport: transport},
				BlockedRealmPrefixes: tt.prefixes,
			}
			req, err := http.NewRequest(http.MethodGet, tt.registry+manifest, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if tt.wantErr != "" {
				if err == nil {
					resp.Body.Close()
					t.Fatalf("Client.Do() error = nil, want %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Client.Do() error = %v, want %q", err, tt.wantErr)
				}
				if want := len(tt.location); len(visited) != want {
					t.Errorf("requests sent = %v, want only the %d before the rejected hop", visited, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			resp.Body.Close()
			if got, want := visited[len(visited)-1], tt.location[len(tt.location)-1]; got != want {
				t.Errorf("final request = %s, want %s", got, want)
			}
		})
	}
}

// TestClient_Do_RegistryOrigin checks that a request marked with the registry
// origin, such as a blob upload to a registry-supplied Location, is validated
// before it is sent.
func TestClient_Do_RegistryOrigin(t *testing.T) {
	origin, err := url.Parse("https://203.0.113.10/v2/repo/blobs/uploads/")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		target  string
		wantErr string
	}{
		{name: "same host", target: "https://203.0.113.10/v2/repo/blobs/uploads/123"},
		{name: "public upload host", target: "https://198.51.100.20/upload/123"},
		{name: "loopback upload host", target: "https://127.0.0.1:8080/upload", wantErr: "in blocked prefix 127.0.0.0/8"},
		{name: "downgrade", target: "http://198.51.100.20/upload/123", wantErr: "uses http but https was used before"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sent := false
			client := &Client{Client: &http.Client{Transport: upgradeRoundTripper(func(req *http.Request) (*http.Response, error) {
				sent = true
				return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Request: req, Body: http.NoBody}, nil
			})}}
			ctx := urlutil.WithRegistryOrigin(context.Background(), origin)
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, tt.target, strings.NewReader("blob"))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Client.Do() error = %v", err)
				}
				resp.Body.Close()
				return
			}
			if err == nil {
				resp.Body.Close()
				t.Fatalf("Client.Do() error = nil, want %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) || sent {
				t.Errorf("Client.Do() error = %v, sent = %v, want %q and not sent", err, sent, tt.wantErr)
			}
		})
	}
}
