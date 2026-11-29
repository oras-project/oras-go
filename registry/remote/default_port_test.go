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

package remote

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

func testResponse(req *http.Request, status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

// basicAuthServer is a fake registry transport, so tests can address hosts
// such as example.com:443 without a listener on that port. It challenges every request without the expected basic
// credential.
func basicAuthServer(username, password string) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		if u, p, ok := req.BasicAuth(); ok && u == username && p == password {
			return testResponse(req, http.StatusOK, nil, ""), nil
		}
		header := http.Header{"Www-Authenticate": []string{`Basic realm="test"`}}
		return testResponse(req, http.StatusUnauthorized, header, ""), nil
	}
}

// TestNewCredentialFunc_DefaultPort checks the credential store lookup for a
// request whose host carries an explicit port, as an upload Location may.
func TestNewCredentialFunc_DefaultPort(t *testing.T) {
	cred := credentials.Credential{Username: testUsername, Password: testPassword}
	tests := []struct {
		name     string
		storeKey string
		url      string
		wantOK   bool
	}{
		{
			name:     "https default port finds bare host",
			storeKey: "example.com",
			url:      "https://example.com:443/v2/repo/manifests/latest",
			wantOK:   true,
		},
		{
			name:     "non-default port does not find bare host",
			storeKey: "example.com",
			url:      "https://example.com:5000/v2/repo/manifests/latest",
			wantOK:   false,
		},
		{
			name:     "docker hub default port finds index key",
			storeKey: "https://index.docker.io/v1/",
			url:      "https://registry-1.docker.io:443/v2/library/alpine/manifests/latest",
			wantOK:   true,
		},
		{
			name:     "namespaced credential found through default port",
			storeKey: "example.com/team",
			url:      "https://example.com:443/v2/team/app/manifests/latest",
			wantOK:   true,
		},
		{
			name:     "http default port finds bare host",
			storeKey: "reg",
			url:      "http://reg:80/v2/repo/manifests/latest",
			wantOK:   true,
		},
		{
			name:     "http request to port 443 does not find bare host",
			storeKey: "reg",
			url:      "http://reg:443/v2/repo/manifests/latest",
			wantOK:   false,
		},
		{
			name:     "http request to port 443 finds port-qualified key",
			storeKey: "reg:443",
			url:      "http://reg:443/v2/repo/manifests/latest",
			wantOK:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &auth.Client{
				Client:         &http.Client{Transport: basicAuthServer(testUsername, testPassword)},
				Cache:          auth.NewCache(),
				CredentialFunc: NewCredentialFunc(&testStore{storage: map[string]credentials.Credential{tt.storeKey: cred}}),
			}
			req, err := http.NewRequest(http.MethodGet, tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if !tt.wantOK {
				// No credential is found, so the client gives up on the challenge.
				if err == nil {
					resp.Body.Close()
					t.Fatalf("Client.Do() status = %d, want a credential-not-found error", resp.StatusCode)
				}
				if !strings.Contains(err.Error(), "credential not found") {
					t.Errorf("Client.Do() error = %v, want a credential-not-found error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("Client.Do() status = %d, want %d", resp.StatusCode, http.StatusOK)
			}
		})
	}
}

// TestClient_UploadLocationDefaultPort follows a blob upload whose Location
// names the registry with an explicit :443. The follow-up PATCH must reuse the
// token cached for the POST and the credential stored for the bare host.
func TestClient_UploadLocationDefaultPort(t *testing.T) {
	const token = "upload-token"
	var tokenFetches, unauthorized atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/token" {
			if u, p, ok := req.BasicAuth(); !ok || u != testUsername || p != testPassword {
				return testResponse(req, http.StatusUnauthorized, nil, ""), nil
			}
			tokenFetches.Add(1)
			return testResponse(req, http.StatusOK, nil, `{"token":"`+token+`"}`), nil
		}
		if req.Header.Get("Authorization") != "Bearer "+token {
			unauthorized.Add(1)
			header := http.Header{"Www-Authenticate": []string{
				`Bearer realm="https://example.com/token",service="example.com",scope="repository:repo:pull,push"`,
			}}
			return testResponse(req, http.StatusUnauthorized, header, ""), nil
		}
		switch req.Method {
		case http.MethodPost:
			header := http.Header{"Location": []string{"https://example.com:443/v2/repo/blobs/uploads/123"}}
			return testResponse(req, http.StatusAccepted, header, ""), nil
		case http.MethodPatch:
			return testResponse(req, http.StatusAccepted, nil, ""), nil
		}
		return testResponse(req, http.StatusMethodNotAllowed, nil, ""), nil
	})
	client := &auth.Client{
		Client: &http.Client{Transport: transport},
		Cache:  auth.NewCache(),
		CredentialFunc: NewCredentialFunc(&testStore{storage: map[string]credentials.Credential{
			"example.com": {Username: testUsername, Password: testPassword},
		}}),
	}
	ctx := auth.AppendRepositoryScope(context.Background(),
		properties.Reference{Registry: "example.com", Repository: "repo"}, auth.ActionPull, auth.ActionPush)

	post, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/v2/repo/blobs/uploads/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(post)
	if err != nil {
		t.Fatalf("POST error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST status = %d, want %d", resp.StatusCode, http.StatusAccepted)
	}

	patch, err := http.NewRequestWithContext(ctx, http.MethodPatch, resp.Header.Get("Location"), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = client.Do(patch)
	if err != nil {
		t.Fatalf("PATCH error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("PATCH status = %d, want %d", resp.StatusCode, http.StatusAccepted)
	}
	if got := tokenFetches.Load(); got != 1 {
		t.Errorf("token fetches = %d, want 1 (cached token reused across the default port)", got)
	}
	if got := unauthorized.Load(); got != 1 {
		t.Errorf("unauthorized responses = %d, want 1 (only the first POST is challenged)", got)
	}
}

// TestClientBuilder_Build_WithCredential_DefaultPort checks that the static
// credential of a ClientBuilder matches the request resource of its registry
// when the reference spells out the default port of its scheme, and never
// matches another port. The resource host is canonical, as requestResource
// derives it: without the default port of the request scheme.
func TestClientBuilder_Build_WithCredential_DefaultPort(t *testing.T) {
	cred := credentials.Credential{Username: testUsername, Password: testPassword}
	tests := []struct {
		name      string
		registry  string
		plainHTTP bool
		resource  string
		want      credentials.Credential
	}{
		{"https reference with :443", "example.com:443", false, "example.com", cred},
		{"http reference with :80", "reg:80", true, "reg", cred},
		{"http reference with :443", "reg:443", true, "reg:443", cred},
		{"https reference with :80", "reg:80", false, "reg", credentials.EmptyCredential},
		{"http reference with :443, bare resource", "reg:443", true, "reg", credentials.EmptyCredential},
		{"bare reference, resource with :5000", "example.com", false, "example.com:5000", credentials.EmptyCredential},
		{"reference with :5000, bare resource", "example.com:5000", false, "example.com", credentials.EmptyCredential},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewClientBuilder().Build(&properties.Registry{
				Reference:  properties.Reference{Registry: tt.registry, Repository: "repo"},
				Transport:  properties.Transport{PlainHTTP: tt.plainHTTP},
				Credential: cred,
			})
			if err != nil {
				t.Fatalf("Build() error = %v", err)
			}
			got, err := client.CredentialFunc(context.Background(), testRegistryResource(tt.resource))
			if err != nil {
				t.Fatalf("CredentialFunc() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("CredentialFunc(%q) = %v, want %v", tt.resource, got, tt.want)
			}
		})
	}
}
