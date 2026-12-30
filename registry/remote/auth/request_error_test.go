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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

func emptyCredential(context.Context, properties.Resource) (credentials.Credential, error) {
	return credentials.EmptyCredential, nil
}

// basicChallengeServer answers every request with a Basic challenge.
func basicChallengeServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Www-Authenticate", `Basic realm="Test Server"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// bearerChallengeServer answers every request with a Bearer challenge whose
// realm is served by tokenHandler.
func bearerChallengeServer(t *testing.T, tokenHandler http.HandlerFunc) (registry, realm *httptest.Server) {
	t.Helper()
	realm = httptest.NewServer(tokenHandler)
	t.Cleanup(realm.Close)
	registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", realm.URL, "test", "repository:repo:pull")
		w.Header().Set("Www-Authenticate", challenge)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(registry.Close)
	return registry, realm
}

func TestClient_Do_RequestError_basicCredentialNotFound(t *testing.T) {
	ts := basicChallengeServer(t)
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/v2/repo/manifests/v1", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client := &Client{CredentialFunc: emptyCredential}

	_, err = client.Do(req)

	var reqErr *errcode.RequestError
	if !errors.As(err, &reqErr) {
		t.Fatalf("errors.As(%v, *errcode.RequestError) = false, want true", err)
	}
	if reqErr.Method != http.MethodGet || reqErr.URL.String() != req.URL.String() {
		t.Errorf("RequestError = %s %v, want %s %v", reqErr.Method, reqErr.URL, http.MethodGet, req.URL)
	}
	if !errors.Is(err, ErrBasicCredentialNotFound) {
		t.Errorf("errors.Is(%v, ErrBasicCredentialNotFound) = false, want true", err)
	}
	if want := fmt.Sprintf("%s %q: %v", http.MethodGet, req.URL, ErrBasicCredentialNotFound); err.Error() != want {
		t.Errorf("error text = %q, want %q", err.Error(), want)
	}
}

func TestClient_Do_RequestError_redactsUserInfo(t *testing.T) {
	ts := basicChallengeServer(t)
	u, err := url.Parse(ts.URL + "/v2/")
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	u.User = url.UserPassword("user", "secret")
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client := &Client{CredentialFunc: emptyCredential}

	_, err = client.Do(req)
	if err == nil {
		t.Fatal("Client.Do() error = nil, want an error")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("error text = %q, leaks the password in the request URL", err.Error())
	}
	if !strings.Contains(err.Error(), "user:xxxxx@") {
		t.Errorf("error text = %q, want the redacted user info", err.Error())
	}
}

func TestClient_Do_RequestError_emptyToken(t *testing.T) {
	registry, realm := bearerChallengeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	})
	req, err := http.NewRequest(http.MethodGet, registry.URL+"/v2/repo/manifests/v1", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client := &Client{CredentialFunc: emptyCredential}

	_, err = client.Do(req)

	// The outer request line names the registry request, the inner one the
	// token request, as the text did before.
	var outer *errcode.RequestError
	if !errors.As(err, &outer) {
		t.Fatalf("errors.As(%v, *errcode.RequestError) = false, want true", err)
	}
	if outer.URL.String() != req.URL.String() {
		t.Errorf("outer RequestError URL = %v, want %v", outer.URL, req.URL)
	}
	var inner *errcode.RequestError
	if !errors.As(outer.Err, &inner) {
		t.Fatalf("errors.As(%v, *errcode.RequestError) = false, want the token request", outer.Err)
	}
	if !strings.HasPrefix(inner.URL.String(), realm.URL) {
		t.Errorf("inner RequestError URL = %v, want the realm %s", inner.URL, realm.URL)
	}
	want := fmt.Sprintf("%s %q: %s %q: empty token returned", http.MethodGet, req.URL, inner.Method, inner.URL)
	if err.Error() != want {
		t.Errorf("error text = %q, want %q", err.Error(), want)
	}
}

func TestClient_Do_RequestError_tokenErrorResponse(t *testing.T) {
	registry, _ := bearerChallengeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`)
	})
	req, err := http.NewRequest(http.MethodGet, registry.URL+"/v2/repo/manifests/v1", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client := &Client{CredentialFunc: emptyCredential}

	_, err = client.Do(req)

	var reqErr *errcode.RequestError
	if !errors.As(err, &reqErr) || reqErr.URL.String() != req.URL.String() {
		t.Fatalf("errors.As(%v, *errcode.RequestError) did not return the registry request", err)
	}
	var errResp *errcode.ErrorResponse
	if !errors.As(err, &errResp) || errResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("errors.As(%v, *errcode.ErrorResponse) did not reach the token response", err)
	}
}

func TestRewindRequestBody_RequestError(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://registry.example/v2/repo/blobs/uploads/", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	req.Body = io.NopCloser(bytes.NewReader([]byte("data")))
	req.GetBody = nil

	err = rewindRequestBody(req)

	var reqErr *errcode.RequestError
	if !errors.As(err, &reqErr) {
		t.Fatalf("errors.As(%v, *errcode.RequestError) = false, want true", err)
	}
	if reqErr.Method != http.MethodPost || reqErr.URL != req.URL {
		t.Errorf("RequestError = %s %v, want %s %v", reqErr.Method, reqErr.URL, http.MethodPost, req.URL)
	}
	if want := fmt.Sprintf("%s %q: request body is not rewindable", http.MethodPost, req.URL); err.Error() != want {
		t.Errorf("error text = %q, want %q", err.Error(), want)
	}

	sentinel := errors.New("get body failed")
	req.GetBody = func() (io.ReadCloser, error) { return nil, sentinel }
	err = rewindRequestBody(req)
	if !errors.As(err, &reqErr) || !errors.Is(err, sentinel) {
		t.Errorf("rewindRequestBody() error = %v, want a RequestError wrapping the GetBody error", err)
	}
}
