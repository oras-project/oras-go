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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/urlutil"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// mustParseScopes parses scopes given in their wire form, panicking on one that
// does not parse. The test fixtures are all well-formed, so a failure here is a
// broken test rather than a case under test.
func mustParseScopes(scopes ...string) []Scope {
	parsed := make([]Scope, 0, len(scopes))
	for _, s := range scopes {
		scope, err := ParseScope(s)
		if err != nil {
			panic(err)
		}
		parsed = append(parsed, scope)
	}
	return parsed
}

// withScopesForHost registers scopes, given in their wire form, against the
// registry at host as a whole. Hints registered this way apply to every request
// to that registry, which is the shape they had before they were keyed per
// resource.
func withScopesForHost(ctx context.Context, host string, scopes ...string) context.Context {
	return WithScopesForResource(ctx, properties.Resource{Registry: host}, mustParseScopes(scopes...)...)
}

// joinScopeStrings cleans and joins scopes given in their wire form, the way the
// client does when it builds a token request.
func joinScopeStrings(scopes ...string) string {
	return joinScopes(CleanScopes(mustParseScopes(scopes...)))
}

func TestClient_SetUserAgent(t *testing.T) {
	wantUserAgent := "test agent"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if userAgent := r.UserAgent(); userAgent != wantUserAgent {
			t.Errorf("unexpected User-Agent: %v, want %v", userAgent, wantUserAgent)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()

	var client Client
	client.SetUserAgent(wantUserAgent)

	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount++; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
}

func TestClient_Do_Basic_Auth(t *testing.T) {
	username := "test_user"
	password := "test_password"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if auth := r.Header.Get("Authorization"); auth != header {
			w.Header().Set("Www-Authenticate", `Basic realm="Test Server"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
	}

	// first request
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}

	// credential change
	username = "test_user2"
	password = "test_password2"
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
}

func TestClient_Do_MultipleChallenges(t *testing.T) {
	username := "test_user"
	password := "test_password"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != username || p != password {
			w.Header().Add("Www-Authenticate", "Negotiate")
			w.Header().Add("Www-Authenticate", `Basic realm="Test Server"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer ts.Close()

	client := &Client{
		CredentialFunc: func(context.Context, properties.Resource) (credentials.Credential, error) {
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
	}
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
}

func TestClient_Do_Basic_Auth_Cached(t *testing.T) {
	username := "test_user"
	password := "test_password"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if auth := r.Header.Get("Authorization"); auth != header {
			w.Header().Set("Www-Authenticate", `Basic realm="Test Server"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}

	// repeated request
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount++; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}

	// credential change
	username = "test_user2"
	password = "test_password2"
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
}

func TestClient_Do_Bearer_AccessToken(t *testing.T) {
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexecuted attempt of authorization service")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer as.Close()
	var service string
	scope := "repository:test:pull,push"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, scope)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				AccessToken: accessToken,
			}, nil
		},
	}

	// first request
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}

	// credential change
	accessToken = "test/access/token/2"
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
}

func TestClient_Do_Bearer_AccessToken_Cached(t *testing.T) {
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexecuted attempt of authorization service")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer as.Close()
	var service string
	scope := "repository:test:pull,push"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, scope)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				AccessToken: accessToken,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := withScopesForHost(context.Background(), uri.Host, scope)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}

	// repeated request
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount++; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}

	// credential change
	accessToken = "test/access/token/2"
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
}

func TestClient_Do_Bearer_AccessToken_Cached_PerHost(t *testing.T) {
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexecuted attempt of authorization service")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer as.Close()
	// set up server 1
	var requestCount1, wantRequestCount1 int64
	var successCount1, wantSuccessCount1 int64
	var service1 string
	scope1 := "repository:test:pull"
	accessToken1 := "test/access/token/1"
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount1, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken1
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service1, scope1)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount1, 1)
	}))
	defer ts1.Close()
	uri1, err := url.Parse(ts1.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service1 = uri1.Host
	client1 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
			AccessToken: accessToken1,
		}),
		Cache: NewCache(),
	}

	// set up server 2
	var requestCount2, wantRequestCount2 int64
	var successCount2, wantSuccessCount2 int64
	var service2 string
	scope2 := "repository:test:pull,push"
	accessToken2 := "test/access/token/2"
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount2, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken2
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service2, scope2)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount2, 1)
	}))
	defer ts2.Close()
	uri2, err := url.Parse(ts2.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service2 = uri2.Host
	client2 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
			AccessToken: accessToken2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = withScopesForHost(ctx, uri1.Host, scope1)
	ctx = withScopesForHost(ctx, uri2.Host, scope2)
	// first request to server 1
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err := client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	// first request to server 2
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err := client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount1 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}

	// repeated request to server 1
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1++; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	// repeated request to server 2
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2++; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}

	// credential change for server 1
	accessToken1 = "test/access/token/1/new"
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client1.CredentialFunc = credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
		AccessToken: accessToken1,
	})
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	// credential change for server 2
	accessToken2 = "test/access/token/2/new"
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client2.CredentialFunc = credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
		AccessToken: accessToken2,
	})
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
}

func TestClient_Do_Bearer_Auth(t *testing.T) {
	username := "test_user"
	password := "test_password"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if auth := r.Header.Get("Authorization"); auth != header {
			t.Errorf("unexpected auth: got %s, want %s", auth, header)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("service"); got != service {
			t.Errorf("unexpected service: got %s, want %s", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query()["scope"]; !reflect.DeepEqual(got, scopes) {
			t.Errorf("unexpected scope: got %s, want %s", got, scopes)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
	}
	client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)

	// first request
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// credential change
	username = "test_user2"
	password = "test_password2"
	accessToken = "test/access/token/2"
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Bearer_Auth_Cached(t *testing.T) {
	username := "test_user"
	password := "test_password"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if auth := r.Header.Get("Authorization"); auth != header {
			t.Errorf("unexpected auth: got %s, want %s", auth, header)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("service"); got != service {
			t.Errorf("unexpected service: got %s, want %s", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query()["scope"]; !reflect.DeepEqual(got, scopes) {
			t.Errorf("unexpected scope: got %s, want %s", got, scopes)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
		Cache: NewCache(),
	}
	client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)

	// first request
	ctx := withScopesForHost(context.Background(), uri.Host, scopes...)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// repeated request
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount++; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// credential change
	username = "test_user2"
	password = "test_password2"
	accessToken = "test/access/token/2"
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Bearer_Auth_Cached_PerHost(t *testing.T) {
	// set up server 1
	username1 := "test_user1"
	password1 := "test_password1"
	accessToken1 := "test/access/token/1"
	var requestCount1, wantRequestCount1 int64
	var successCount1, wantSuccessCount1 int64
	var authCount1, wantAuthCount1 int64
	var service1 string
	scopes1 := []string{
		"repository:src:pull",
	}
	as1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username1+":"+password1))
		if auth := r.Header.Get("Authorization"); auth != header {
			t.Errorf("unexpected auth: got %s, want %s", auth, header)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("service"); got != service1 {
			t.Errorf("unexpected service: got %s, want %s", got, service1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query()["scope"]; !reflect.DeepEqual(got, scopes1) {
			t.Errorf("unexpected scope: got %s, want %s", got, scopes1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount1, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken1); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as1.Close()
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount1, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken1
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as1.URL, service1, strings.Join(scopes1, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount1, 1)
	}))
	defer ts1.Close()
	uri1, err := url.Parse(ts1.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service1 = uri1.Host
	client1 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
			Username: username1,
			Password: password1,
		}),
		Cache: NewCache(),
	}
	client1.TokenFetcher = NewCompositeTokenFetcher(client1.Client, client1.Header, client1.ClientID, true)

	// set up server 2
	username2 := "test_user2"
	password2 := "test_password2"
	accessToken2 := "test/access/token/1"
	var requestCount2, wantRequestCount2 int64
	var successCount2, wantSuccessCount2 int64
	var authCount2, wantAuthCount2 int64
	var service2 string
	scopes2 := []string{
		"repository:dst:pull,push",
	}
	as2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username2+":"+password2))
		if auth := r.Header.Get("Authorization"); auth != header {
			t.Errorf("unexpected auth: got %s, want %s", auth, header)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("service"); got != service2 {
			t.Errorf("unexpected service: got %s, want %s", got, service2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query()["scope"]; !reflect.DeepEqual(got, scopes2) {
			t.Errorf("unexpected scope: got %s, want %s", got, scopes2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount2, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken2); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as1.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount2, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken2
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as2.URL, service2, strings.Join(scopes2, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount2, 1)
	}))
	defer ts2.Close()
	uri2, err := url.Parse(ts2.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service2 = uri2.Host
	client2 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
			Username: username2,
			Password: password2,
		}),
		Cache: NewCache(),
	}
	client2.TokenFetcher = NewCompositeTokenFetcher(client2.Client, client2.Header, client2.ClientID, true)

	ctx := context.Background()
	ctx = withScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = withScopesForHost(ctx, uri2.Host, scopes2...)
	// first request to server 1
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err := client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}

	// first request to server 2
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err := client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// repeated request to server 1
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1++; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}

	// repeated request to server 2
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2++; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// credential change for server 1
	username1 = "test_user1_new"
	password1 = "test_password1_new"
	accessToken1 = "test/access/token/1/new"
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client1.CredentialFunc = credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
		Username: username1,
		Password: password1,
	})
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}

	// credential change for server 2
	username2 = "test_user2_new"
	password2 = "test_password2_new"
	accessToken2 = "test/access/token/2/new"
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client2.CredentialFunc = credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
		Username: username2,
		Password: password2,
	})
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}
}

func TestClient_Do_Bearer_OAuth2_Password(t *testing.T) {
	username := "test_user"
	password := "test_password"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "password" {
			t.Errorf("unexpected grant type: %v, want %v", got, "password")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service {
			t.Errorf("unexpected service: %v, want %v", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("username"); got != username {
			t.Errorf("unexpected username: %v, want %v", got, username)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("password"); got != password {
			t.Errorf("unexpected password: %v, want %v", got, password)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
	}

	// first request
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// credential change
	username = "test_user2"
	password = "test_password2"
	accessToken = "test/access/token/2"
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Bearer_OAuth2_Password_Cached(t *testing.T) {
	username := "test_user"
	password := "test_password"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "password" {
			t.Errorf("unexpected grant type: %v, want %v", got, "password")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service {
			t.Errorf("unexpected service: %v, want %v", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("username"); got != username {
			t.Errorf("unexpected username: %v, want %v", got, username)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("password"); got != password {
			t.Errorf("unexpected password: %v, want %v", got, password)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := withScopesForHost(context.Background(), uri.Host, scopes...)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// repeated request
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount++; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// credential change
	username = "test_user2"
	password = "test_password2"
	accessToken = "test/access/token/2"
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Bearer_OAuth2_Password_Cached_PerHost(t *testing.T) {
	// set up server 1
	username1 := "test_user1"
	password1 := "test_password1"
	accessToken1 := "test/access/token/1"
	var requestCount1, wantRequestCount1 int64
	var successCount1, wantSuccessCount1 int64
	var authCount1, wantAuthCount1 int64
	var service1 string
	scopes1 := []string{
		"repository:src:pull",
	}
	as1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "password" {
			t.Errorf("unexpected grant type: %v, want %v", got, "password")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service1 {
			t.Errorf("unexpected service: %v, want %v", got, service1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes1, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("username"); got != username1 {
			t.Errorf("unexpected username: %v, want %v", got, username1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("password"); got != password1 {
			t.Errorf("unexpected password: %v, want %v", got, password1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount1, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken1); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as1.Close()
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount1, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken1
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as1.URL, service1, strings.Join(scopes1, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount1, 1)
	}))
	defer ts1.Close()
	uri1, err := url.Parse(ts1.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service1 = uri1.Host
	client1 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
			Username: username1,
			Password: password1,
		}),
		Cache: NewCache(),
	}
	// set up server 2
	username2 := "test_user2"
	password2 := "test_password2"
	accessToken2 := "test/access/token/2"
	var requestCount2, wantRequestCount2 int64
	var successCount2, wantSuccessCount2 int64
	var authCount2, wantAuthCount2 int64
	var service2 string
	scopes2 := []string{
		"repository:dst:pull,push",
	}
	as2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "password" {
			t.Errorf("unexpected grant type: %v, want %v", got, "password")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service2 {
			t.Errorf("unexpected service: %v, want %v", got, service2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes2, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("username"); got != username2 {
			t.Errorf("unexpected username: %v, want %v", got, username2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("password"); got != password2 {
			t.Errorf("unexpected password: %v, want %v", got, password2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount2, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken2); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as2.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount2, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken2
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as2.URL, service2, strings.Join(scopes2, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount2, 1)
	}))
	defer ts2.Close()
	uri2, err := url.Parse(ts2.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service2 = uri2.Host
	client2 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
			Username: username2,
			Password: password2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = withScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = withScopesForHost(ctx, uri2.Host, scopes2...)
	// first request to server 1
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err := client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}
	// first request to server 2
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err := client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// repeated request to server 1
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1++; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}
	// repeated request to server 2
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2++; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// credential change for server 1
	username1 = "test_user1_new"
	password1 = "test_password1_new"
	accessToken1 = "test/access/token/1/new"
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client1.CredentialFunc = credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
		Username: username1,
		Password: password1,
	})
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}
	// credential change for server 2
	username2 = "test_user2_new"
	password2 = "test_password2_new"
	accessToken2 = "test/access/token/2/new"
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client2.CredentialFunc = credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
		Username: username2,
		Password: password2,
	})
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}
}

func TestClient_Do_Bearer_OAuth2_RefreshToken(t *testing.T) {
	refreshToken := "test/refresh/token"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			t.Errorf("unexpected grant type: %v, want %v", got, "refresh_token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service {
			t.Errorf("unexpected service: %v, want %v", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("refresh_token"); got != refreshToken {
			t.Errorf("unexpected refresh token: %v, want %v", got, refreshToken)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				RefreshToken: refreshToken,
			}, nil
		},
	}

	// first request
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// credential change
	refreshToken = "test/refresh/token/2"
	accessToken = "test/access/token/2"
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Bearer_OAuth2_RefreshToken_Cached(t *testing.T) {
	refreshToken := "test/refresh/token"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			t.Errorf("unexpected grant type: %v, want %v", got, "refresh_token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service {
			t.Errorf("unexpected service: %v, want %v", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("refresh_token"); got != refreshToken {
			t.Errorf("unexpected refresh token: %v, want %v", got, refreshToken)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				RefreshToken: refreshToken,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := withScopesForHost(context.Background(), uri.Host, scopes...)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// repeated request
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount++; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// credential change
	refreshToken = "test/refresh/token/2"
	accessToken = "test/access/token/2"
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Bearer_OAuth2_RefreshToken_Cached_PerHost(t *testing.T) {
	// set up server 1
	refreshToken1 := "test/refresh/token/1"
	accessToken1 := "test/access/token/1"
	var requestCount1, wantRequestCount1 int64
	var successCount1, wantSuccessCount1 int64
	var authCount1, wantAuthCount1 int64
	var service1 string
	scopes1 := []string{
		"repository:src:pull",
	}
	as1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			t.Errorf("unexpected grant type: %v, want %v", got, "refresh_token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service1 {
			t.Errorf("unexpected service: %v, want %v", got, service1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes1, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("refresh_token"); got != refreshToken1 {
			t.Errorf("unexpected refresh token: %v, want %v", got, refreshToken1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount1, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken1); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as1.Close()
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount1, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken1
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as1.URL, service1, strings.Join(scopes1, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount1, 1)
	}))
	defer ts1.Close()
	uri1, err := url.Parse(ts1.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service1 = uri1.Host
	client1 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
			RefreshToken: refreshToken1,
		}),
		Cache: NewCache(),
	}

	// set up server 2
	refreshToken2 := "test/refresh/token/1"
	accessToken2 := "test/access/token/1"
	var requestCount2, wantRequestCount2 int64
	var successCount2, wantSuccessCount2 int64
	var authCount2, wantAuthCount2 int64
	var service2 string
	scopes2 := []string{
		"repository:dst:pull,push",
	}
	as2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			t.Errorf("unexpected grant type: %v, want %v", got, "refresh_token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service2 {
			t.Errorf("unexpected service: %v, want %v", got, service2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes2, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("refresh_token"); got != refreshToken2 {
			t.Errorf("unexpected refresh token: %v, want %v", got, refreshToken2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount2, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken2); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as2.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount2, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken2
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as2.URL, service2, strings.Join(scopes2, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount2, 1)
	}))
	defer ts2.Close()
	uri2, err := url.Parse(ts2.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service2 = uri2.Host
	client2 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
			RefreshToken: refreshToken2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = withScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = withScopesForHost(ctx, uri2.Host, scopes2...)
	// first request to server 1
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err := client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}

	// first request to server 2
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err := client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// repeated request to server 1
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1++; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}
	// repeated request to server 2
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2++; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// credential change to server 1
	refreshToken1 = "test/refresh/token/1/new"
	accessToken1 = "test/access/token/1/new"
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client1.CredentialFunc = credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
		RefreshToken: refreshToken1,
	})
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}
	// credential change to server 2
	refreshToken2 = "test/refresh/token/2/new"
	accessToken2 = "test/access/token/2/new"
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	client2.CredentialFunc = credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
		RefreshToken: refreshToken2,
	})
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}
}

func TestClient_Do_Token_Expire(t *testing.T) {
	refreshToken := "test/refresh/token"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			t.Errorf("unexpected grant type: %v, want %v", got, "refresh_token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service {
			t.Errorf("unexpected service: %v, want %v", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("refresh_token"); got != refreshToken {
			t.Errorf("unexpected refresh token: %v, want %v", got, refreshToken)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				RefreshToken: refreshToken,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := withScopesForHost(context.Background(), uri.Host, scopes...)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// invalidate the access token and request again
	accessToken = "test/access/token/2"
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Token_Expire_PerHost(t *testing.T) {
	// set up server 1
	refreshToken1 := "test/refresh/token/1"
	accessToken1 := "test/access/token/1"
	var requestCount1, wantRequestCount1 int64
	var successCount1, wantSuccessCount1 int64
	var authCount1, wantAuthCount1 int64
	var service1 string
	scopes1 := []string{
		"repository:src:pull",
	}
	as1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			t.Errorf("unexpected grant type: %v, want %v", got, "refresh_token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service1 {
			t.Errorf("unexpected service: %v, want %v", got, service1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes1, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("refresh_token"); got != refreshToken1 {
			t.Errorf("unexpected refresh token: %v, want %v", got, refreshToken1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount1, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken1); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as1.Close()
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount1, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken1
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as1.URL, service1, strings.Join(scopes1, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount1, 1)
	}))
	defer ts1.Close()
	uri1, err := url.Parse(ts1.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service1 = uri1.Host
	client1 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
			RefreshToken: refreshToken1,
		}),
		Cache: NewCache(),
	}
	// set up server 2
	refreshToken2 := "test/refresh/token/2"
	accessToken2 := "test/access/token/2"
	var requestCount2, wantRequestCount2 int64
	var successCount2, wantSuccessCount2 int64
	var authCount2, wantAuthCount2 int64
	var service2 string
	scopes2 := []string{
		"repository:dst:pull,push",
	}
	as2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			t.Errorf("unexpected grant type: %v, want %v", got, "refresh_token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service2 {
			t.Errorf("unexpected service: %v, want %v", got, service2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := strings.Join(scopes2, " ")
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("refresh_token"); got != refreshToken2 {
			t.Errorf("unexpected refresh token: %v, want %v", got, refreshToken2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount2, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken2); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as2.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount2, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken2
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as2.URL, service2, strings.Join(scopes2, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount2, 1)
	}))
	defer ts2.Close()
	uri2, err := url.Parse(ts2.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service2 = uri2.Host
	client2 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
			RefreshToken: refreshToken2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = withScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = withScopesForHost(ctx, uri2.Host, scopes2...)
	// first request to server 1
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err := client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}

	// first request to server 2
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err := client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// invalidate the access token and request again to server 1
	accessToken1 = "test/access/token/1/new"
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}
	// invalidate the access token and request again to server 2
	accessToken2 = "test/access/token/2/new"
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}
}

func TestClient_Do_Scope_Hint_Mismatch(t *testing.T) {
	username := "test_user"
	password := "test_password"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	scope := "repository:test:delete"
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "password" {
			t.Errorf("unexpected grant type: %v, want %v", got, "password")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service {
			t.Errorf("unexpected service: %v, want %v", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := joinScopeStrings(append([]string{scope}, scopes...)...)
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("username"); got != username {
			t.Errorf("unexpected username: %v, want %v", got, username)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("password"); got != password {
			t.Errorf("unexpected password: %v, want %v", got, password)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, scope)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := withScopesForHost(context.Background(), uri.Host, scopes...)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// repeated request
	// although the actual scope does not match the hinted scopes, the client
	// with cache cannot avoid a request to obtain a challenge but can prevent
	// a repeated call to the authorization server.
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Scope_Hint_Mismatch_PerHost(t *testing.T) {
	// set up server 1
	username1 := "test_user1"
	password1 := "test_password1"
	accessToken1 := "test/access/token/1"
	var requestCount1, wantRequestCount1 int64
	var successCount1, wantSuccessCount1 int64
	var authCount1, wantAuthCount1 int64
	var service1 string
	scopes1 := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	scope1 := "repository:test1:delete"
	as1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "password" {
			t.Errorf("unexpected grant type: %v, want %v", got, "password")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service1 {
			t.Errorf("unexpected service: %v, want %v", got, service1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := joinScopeStrings(append([]string{scope1}, scopes1...)...)
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("username"); got != username1 {
			t.Errorf("unexpected username: %v, want %v", got, username1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("password"); got != password1 {
			t.Errorf("unexpected password: %v, want %v", got, password1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount1, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken1); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as1.Close()
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount1, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken1
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as1.URL, service1, scope1)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount1, 1)
	}))
	defer ts1.Close()
	uri1, err := url.Parse(ts1.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service1 = uri1.Host
	client1 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri1.Host, credentials.Credential{
			Username: username1,
			Password: password1,
		}),
		Cache: NewCache(),
	}

	// set up server 1
	username2 := "test_user2"
	password2 := "test_password2"
	accessToken2 := "test/access/token/2"
	var requestCount2, wantRequestCount2 int64
	var successCount2, wantSuccessCount2 int64
	var authCount2, wantAuthCount2 int64
	var service2 string
	scopes2 := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	scope2 := "repository:test2:delete"
	as2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("failed to parse form: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("grant_type"); got != "password" {
			t.Errorf("unexpected grant type: %v, want %v", got, "password")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("service"); got != service2 {
			t.Errorf("unexpected service: %v, want %v", got, service2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("client_id"); got != defaultClientID {
			t.Errorf("unexpected client id: %v, want %v", got, defaultClientID)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scope := joinScopeStrings(append([]string{scope2}, scopes2...)...)
		if got := r.PostForm.Get("scope"); got != scope {
			t.Errorf("unexpected scope: %v, want %v", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("username"); got != username2 {
			t.Errorf("unexpected username: %v, want %v", got, username2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.PostForm.Get("password"); got != password2 {
			t.Errorf("unexpected password: %v, want %v", got, password2)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount2, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken2); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as2.Close()
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount2, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken2
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as2.URL, service2, scope2)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount2, 1)
	}))
	defer ts1.Close()
	uri2, err := url.Parse(ts2.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service2 = uri2.Host
	client2 := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri2.Host, credentials.Credential{
			Username: username2,
			Password: password2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = withScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = withScopesForHost(ctx, uri2.Host, scopes2...)
	// first request to server 1
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err := client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if wantAuthCount1++; authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}

	// first request to server 1
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err := client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if wantAuthCount2++; authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}

	// repeated request to server 1
	// although the actual scope does not match the hinted scopes, the client
	// with cache cannot avoid a request to obtain a challenge but can prevent
	// a repeated call to the authorization server.
	req1, err = http.NewRequestWithContext(ctx, http.MethodGet, ts1.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp1, err = client1.Do(req1)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp1.StatusCode, http.StatusOK)
	}
	if wantRequestCount1 += 2; requestCount1 != wantRequestCount1 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount1, wantRequestCount1)
	}
	if wantSuccessCount1++; successCount1 != wantSuccessCount1 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount1, wantSuccessCount1)
	}
	if authCount1 != wantAuthCount1 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount1, wantAuthCount1)
	}

	// repeated request to server 2
	// although the actual scope does not match the hinted scopes, the client
	// with cache cannot avoid a request to obtain a challenge but can prevent
	// a repeated call to the authorization server.
	req2, err = http.NewRequestWithContext(ctx, http.MethodGet, ts2.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp2, err = client2.Do(req2)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp2.StatusCode, http.StatusOK)
	}
	if wantRequestCount2 += 2; requestCount2 != wantRequestCount2 {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount2, wantRequestCount2)
	}
	if wantSuccessCount2++; successCount2 != wantSuccessCount2 {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount2, wantSuccessCount2)
	}
	if authCount2 != wantAuthCount2 {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount2, wantAuthCount2)
	}
}

func TestClient_Do_Invalid_Credential_Basic(t *testing.T) {
	username := "test_user"
	password := "test_password"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if auth := r.Header.Get("Authorization"); auth != header {
			w.Header().Set("Www-Authenticate", `Basic realm="Test Server"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
		t.Error("authentication should fail but succeeded")
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: "bad credential",
			}, nil
		},
	}
	client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)

	// request should fail
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusUnauthorized)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
}

func TestClient_Do_Invalid_Credential_Bearer(t *testing.T) {
	username := "test_user"
	password := "test_password"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scopes := []string{
		"repository:dst:pull,push",
		"repository:src:pull",
	}
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if auth := r.Header.Get("Authorization"); auth != header {
			atomic.AddInt64(&authCount, 1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		t.Error("authentication should fail but succeeded")
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, strings.Join(scopes, " "))
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
		t.Error("authentication should fail but succeeded")
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: "bad credential",
			}, nil
		},
	}
	client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)

	// request should fail
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	_, err = client.Do(req)
	if err == nil {
		t.Fatalf("Client.Do() error = %v, wantErr %v", err, true)
	}
	if wantRequestCount++; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Anonymous_Pull(t *testing.T) {
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scope := "repository:test:pull"
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if auth := r.Header.Get("Authorization"); auth != "" {
			t.Errorf("unexpected auth: got %s, want %s", auth, "")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("service"); got != service {
			t.Errorf("unexpected service: got %s, want %s", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("scope"); got != scope {
			t.Errorf("unexpected scope: got %s, want %s", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + accessToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, scope)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	// request with the default client
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestClient_Do_Scheme_Change(t *testing.T) {
	username := "test_user"
	password := "test_password"
	accessToken := "test/access/token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var authCount, wantAuthCount int64
	var service string
	scope := "repository:test:pull"
	challengeBearerAuth := true
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Error("unexecuted attempt of authorization service")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		header := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if auth := r.Header.Get("Authorization"); auth != header {
			t.Errorf("unexpected auth: got %s, want %s", auth, header)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("service"); got != service {
			t.Errorf("unexpected service: got %s, want %s", got, service)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.URL.Query().Get("scope"); got != scope {
			t.Errorf("unexpected scope: got %s, want %s", got, scope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		atomic.AddInt64(&authCount, 1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer as.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		bearerHeader := "Bearer " + accessToken
		basicHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		header := r.Header.Get("Authorization")
		if (challengeBearerAuth && header != bearerHeader) || (!challengeBearerAuth && header != basicHeader) {
			var challenge string
			if challengeBearerAuth {
				challenge = fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, scope)
			} else {
				challenge = `Basic realm="Test Server"`
			}
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return credentials.EmptyCredential, err
			}
			return credentials.Credential{
				Username: username,
				Password: password,
			}, nil
		},
		Cache: NewCache(),
	}
	client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)

	// request with bearer auth
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if wantAuthCount++; authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}

	// change to basic auth
	challengeBearerAuth = false
	req, err = http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}
	if authCount != wantAuthCount {
		t.Errorf("unexpected number of auth requests: %d, want %d", authCount, wantAuthCount)
	}
}

func TestStaticCredential(t *testing.T) {
	tests := []struct {
		name     string
		registry string
		target   string
		cred     credentials.Credential
		want     credentials.Credential
	}{
		{
			name:     "Matched credential for regular registry",
			registry: "registry.example.com",
			target:   "registry.example.com",
			cred: credentials.Credential{
				Username: "username",
				Password: "password",
			},
			want: credentials.Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Matched credential for docker.io",
			registry: "docker.io",
			target:   "registry-1.docker.io",
			cred: credentials.Credential{
				Username: "username",
				Password: "password",
			},
			want: credentials.Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Mismatched credential for regular registry",
			registry: "registry.example.com",
			target:   "whatever.example.com",
			cred: credentials.Credential{
				Username: "username",
				Password: "password",
			},
			want: credentials.EmptyCredential,
		},
		{
			name:     "Mismatched credential for docker.io",
			registry: "docker.io",
			target:   "whatever.docker.io",
			cred: credentials.Credential{
				Username: "username",
				Password: "password",
			},
			want: credentials.EmptyCredential,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &Client{
				CredentialFunc: credentials.StaticCredentialFunc(tt.registry, tt.cred),
			}
			ctx := context.Background()
			got, err := client.CredentialFunc(ctx, properties.Resource{Registry: tt.target})
			if err != nil {
				t.Fatal("Client.CredentialFunc() error =", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Client.CredentialFunc() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClient_StaticCredential_basicAuth(t *testing.T) {
	testUsername := "username"
	testPassword := "password"

	// create a test server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			t.Fatal("unexpected access")
		}
		switch path {
		case "/basicAuth":
			wantedAuthHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(testUsername+":"+testPassword))
			authHeader := r.Header.Get("Authorization")
			if authHeader != wantedAuthHeader {
				w.Header().Set("Www-Authenticate", `Basic realm="Test Server"`)
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotAcceptable)
		}
	}))
	defer ts.Close()
	host := ts.URL
	uri, _ := url.Parse(host)
	hostAddress := uri.Host
	basicAuthURL := fmt.Sprintf("%s/basicAuth", host)

	// create a test client with the correct credentials
	clientValid := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(hostAddress, credentials.Credential{
			Username: testUsername,
			Password: testPassword,
		}),
	}
	req, err := http.NewRequest(http.MethodGet, basicAuthURL, nil)
	if err != nil {
		t.Fatalf("could not create request, err = %v", err)
	}
	respValid, err := clientValid.Do(req)
	if err != nil {
		t.Fatalf("could not send request, err = %v", err)
	}
	if respValid.StatusCode != 200 {
		t.Errorf("incorrect status code: %d, expected 200", respValid.StatusCode)
	}

	// create a test client with incorrect credentials
	clientInvalid := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(hostAddress, credentials.Credential{
			Username: "foo",
			Password: "bar",
		}),
	}
	respInvalid, err := clientInvalid.Do(req)
	if err != nil {
		t.Fatalf("could not send request, err = %v", err)
	}
	if respInvalid.StatusCode != 401 {
		t.Errorf("incorrect status code: %d, expected 401", respInvalid.StatusCode)
	}
}

func TestClient_StaticCredential_withAccessToken(t *testing.T) {
	var host string
	testAccessToken := "test/access/token"
	scope := "repository:test:pull,push"

	// create an authorization server
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		t.Error("unexecuted attempt of authorization service")
	}))
	defer as.Close()

	// create a test server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			t.Fatal("unexpected access")
		}
		switch path {
		case "/accessToken":
			wantedAuthHeader := "Bearer " + testAccessToken
			if auth := r.Header.Get("Authorization"); auth != wantedAuthHeader {
				challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, host, scope)
				w.Header().Set("Www-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotAcceptable)
		}
	}))
	defer ts.Close()
	host = ts.URL
	uri, _ := url.Parse(host)
	hostAddress := uri.Host
	accessTokenURL := fmt.Sprintf("%s/accessToken", host)

	// create a test client with the correct credentials
	clientValid := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(hostAddress, credentials.Credential{
			AccessToken: testAccessToken,
		}),
	}
	req, err := http.NewRequest(http.MethodGet, accessTokenURL, nil)
	if err != nil {
		t.Fatalf("could not create request, err = %v", err)
	}
	respValid, err := clientValid.Do(req)
	if err != nil {
		t.Fatalf("could not send request, err = %v", err)
	}
	if respValid.StatusCode != 200 {
		t.Errorf("incorrect status code: %d, expected 200", respValid.StatusCode)
	}

	// create a test client with incorrect credentials
	clientInvalid := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(hostAddress, credentials.Credential{
			AccessToken: "foo",
		}),
	}
	respInvalid, err := clientInvalid.Do(req)
	if err != nil {
		t.Fatalf("could not send request, err = %v", err)
	}
	if respInvalid.StatusCode != 401 {
		t.Errorf("incorrect status code: %d, expected 401", respInvalid.StatusCode)
	}
}

func TestClient_StaticCredential_withRefreshToken(t *testing.T) {
	var host string
	testAccessToken := "test/access/token"
	testRefreshToken := "test/refresh/token"
	scope := "repository:test:pull,push"

	// create an authorization server
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.WriteHeader(http.StatusUnauthorized)
			t.Error("unexecuted attempt of authorization service")
		}
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			t.Error("failed to parse form")
		}
		if got := r.PostForm.Get("service"); got != host {
			w.WriteHeader(http.StatusUnauthorized)
		}
		// handles refresh token requests
		if got := r.PostForm.Get("grant_type"); got != "refresh_token" {
			w.WriteHeader(http.StatusUnauthorized)
		}
		if got := r.PostForm.Get("scope"); got != scope {
			w.WriteHeader(http.StatusUnauthorized)
		}
		if got := r.PostForm.Get("refresh_token"); got != testRefreshToken {
			w.WriteHeader(http.StatusUnauthorized)
		}
		// writes back access token
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, testAccessToken); err != nil {
			t.Fatalf("could not write back access token, error = %v", err)
		}
	}))
	defer as.Close()

	// create a test server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			panic("unexpected access")
		}
		switch path {
		case "/refreshToken":
			wantedAuthHeader := "Bearer " + testAccessToken
			if auth := r.Header.Get("Authorization"); auth != wantedAuthHeader {
				challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, host, scope)
				w.Header().Set("Www-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotAcceptable)
		}
	}))
	defer ts.Close()
	host = ts.URL
	uri, _ := url.Parse(host)
	hostAddress := uri.Host
	refreshTokenURL := fmt.Sprintf("%s/refreshToken", host)

	// create a test client with the correct credentials
	clientValid := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(hostAddress, credentials.Credential{
			RefreshToken: testRefreshToken,
		}),
	}
	req, err := http.NewRequest(http.MethodGet, refreshTokenURL, nil)
	if err != nil {
		t.Fatalf("could not create request, err = %v", err)
	}
	respValid, err := clientValid.Do(req)
	if err != nil {
		t.Fatalf("could not send request, err = %v", err)
	}
	if respValid.StatusCode != 200 {
		t.Errorf("incorrect status code: %d, expected 200", respValid.StatusCode)
	}

	// create a test client with incorrect credentials
	clientInvalid := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(hostAddress, credentials.Credential{
			RefreshToken: "bar",
		}),
	}
	_, err = clientInvalid.Do(req)

	var expectedError *errcode.ErrorResponse
	if !errors.As(err, &expectedError) || expectedError.StatusCode != http.StatusUnauthorized {
		t.Errorf("incorrect error: %v, expected %v", err, expectedError)
	}
}

func TestClient_fetchBasicAuth(t *testing.T) {
	c := &Client{
		CredentialFunc: func(ctx context.Context, registry properties.Resource) (credentials.Credential, error) {
			return credentials.EmptyCredential, nil
		},
	}
	_, err := c.fetchBasicAuth(context.Background(), properties.Resource{})
	if err != ErrBasicCredentialNotFound {
		t.Errorf("incorrect error: %v, expected %v", err, ErrBasicCredentialNotFound)
	}
}

func TestClient_Do_Bearer_CustomTokenFetcher(t *testing.T) {
	wantToken := "custom_fetcher_token"
	var requestCount, wantRequestCount int64
	var successCount, wantSuccessCount int64
	var service string
	scope := "repository:test:pull"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&requestCount, 1)
		if r.Method != http.MethodGet || r.URL.Path != "/" {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		header := "Bearer " + wantToken
		if auth := r.Header.Get("Authorization"); auth != header {
			challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", "https://auth.example.com/token", service, scope)
			w.Header().Set("Www-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt64(&successCount, 1)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	// Custom token fetcher that always returns a fixed token.
	customFetcher := &mockTokenFetcherForClient{token: wantToken}

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			return credentials.Credential{
				Username: "user",
				Password: "pass",
			}, nil
		},
		TokenFetcher: customFetcher,
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if wantRequestCount += 2; requestCount != wantRequestCount {
		t.Errorf("unexpected number of requests: %d, want %d", requestCount, wantRequestCount)
	}
	if wantSuccessCount++; successCount != wantSuccessCount {
		t.Errorf("unexpected number of successful requests: %d, want %d", successCount, wantSuccessCount)
	}

	// Verify the custom fetcher was actually called.
	if !customFetcher.called {
		t.Error("custom TokenFetcher was not called")
	}
}

func TestClient_Do_Bearer_CustomTokenFetcher_Error(t *testing.T) {
	var service string
	scope := "repository:test:pull"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", "https://auth.example.com/token", service, scope)
		w.Header().Set("Www-Authenticate", challenge)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	fetcherErr := errors.New("custom fetcher error")
	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			return credentials.Credential{
				Username: "user",
				Password: "pass",
			}, nil
		},
		TokenFetcher: &mockTokenFetcherForClient{err: fetcherErr},
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	_, err = client.Do(req)
	if err == nil {
		t.Fatal("Client.Do() expected error, got nil")
	}
	if !strings.Contains(err.Error(), "custom fetcher error") {
		t.Errorf("Client.Do() error = %v, want error containing %q", err, "custom fetcher error")
	}
}

// mockTokenFetcherForClient is a test helper that returns a fixed token and
// tracks whether it was called.
type mockTokenFetcherForClient struct {
	token  string
	err    error
	called bool
}

func (m *mockTokenFetcherForClient) FetchToken(ctx context.Context, params TokenParams, cred credentials.Credential) (string, error) {
	m.called = true
	if m.err != nil {
		return "", m.err
	}
	return m.token, nil
}

// TestClient_Do_Basic_Auth_RedirectAfterAuth verifies that the Authorization
// header is not forwarded when an authenticated request is redirected to a
// different HTTP origin (here, a different port on the same host).
// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-vh4v-2xq2-g5cg
func TestClient_Do_Basic_Auth_RedirectAfterAuth(t *testing.T) {
	username := "test_user"
	password := "test_password"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))

	var sinkGotAuth atomic.Bool
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sinkGotAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			w.Header().Set("Www-Authenticate", `Basic realm="origin"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// authenticated: redirect to a different origin (different port)
		http.Redirect(w, r, sink.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatalf("invalid origin server: %v", err)
	}

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != originURL.Host {
				return credentials.EmptyCredential, fmt.Errorf("registry mismatch: got %v, want %v", reg, originURL.Host)
			}
			return credentials.Credential{Username: username, Password: password}, nil
		},
	}

	req, err := http.NewRequest(http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if sinkGotAuth.Load() {
		t.Error("Authorization header was forwarded to a redirect target on a different origin")
	}
}

// TestClient_Do_Basic_Auth_RedirectBeforeAuth verifies that credentials are not
// resolved or sent when the 401 challenge originates from a different HTTP
// origin reached through a pre-authentication redirect.
// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-vh4v-2xq2-g5cg
func TestClient_Do_Basic_Auth_RedirectBeforeAuth(t *testing.T) {
	username := "test_user"
	password := "test_password"

	var sinkGotAuth atomic.Bool
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sinkGotAuth.Store(true)
		}
		w.Header().Set("Www-Authenticate", `Basic realm="sink"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer sink.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// redirect to a different origin before any authentication happens
		http.Redirect(w, r, sink.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatalf("invalid origin server: %v", err)
	}

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != originURL.Host {
				return credentials.EmptyCredential, fmt.Errorf("registry mismatch: got %v, want %v", reg, originURL.Host)
			}
			return credentials.Credential{Username: username, Password: password}, nil
		},
	}

	req, err := http.NewRequest(http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusUnauthorized)
	}
	if sinkGotAuth.Load() {
		t.Error("credential was forwarded to a sink reached through a pre-auth redirect")
	}
}

// TestClient_Do_Basic_Auth_SameOriginRedirect verifies that credentials are
// still forwarded across a same-origin redirect (e.g. a path-only redirect),
// guarding against an over-broad fix.
func TestClient_Do_Basic_Auth_SameOriginRedirect(t *testing.T) {
	username := "test_user"
	password := "test_password"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))

	var targetAuthOK atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
		case "/target":
			if r.Header.Get("Authorization") != wantAuth {
				w.Header().Set("Www-Authenticate", `Basic realm="target"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			targetAuthOK.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	tsURL, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test server: %v", err)
	}

	client := &Client{
		CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
			if reg.Host() != tsURL.Host {
				return credentials.EmptyCredential, fmt.Errorf("registry mismatch: got %v, want %v", reg, tsURL.Host)
			}
			return credentials.Credential{Username: username, Password: password}, nil
		},
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/redirect", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if !targetAuthOK.Load() {
		t.Error("credential was not forwarded across a same-origin redirect")
	}
}

func Test_redirectSafeClient_RepositoryBoundary(t *testing.T) {
	const authorization = "Basic dGVzdDp0ZXN0"
	tests := []struct {
		name     string
		from     string
		to       string
		wantAuth string
	}{
		{
			name:     "same repository preserves authorization",
			from:     "/v2/team-a/image/manifests/latest",
			to:       "/v2/team-a/image/manifests/redirected",
			wantAuth: authorization,
		},
		{
			name:     "different repository drops authorization",
			from:     "/v2/team-a/image/manifests/latest",
			to:       "/v2/team-b/image/manifests/latest",
			wantAuth: "",
		},
		{
			name:     "storage redirect preserves authorization",
			from:     "/v2/team-a/image/blobs/sha256:deadbeef",
			to:       "/storage/sha256:deadbeef",
			wantAuth: authorization,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotAuth atomic.Value
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tt.from {
					http.Redirect(w, r, tt.to, http.StatusTemporaryRedirect)
					return
				}
				gotAuth.Store(r.Header.Get(headerAuthorization))
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			req, err := http.NewRequest(http.MethodGet, ts.URL+tt.from, nil)
			if err != nil {
				t.Fatalf("http.NewRequest() error = %v", err)
			}
			req.Header.Set(headerAuthorization, authorization)
			resp, err := redirectSafeClient(http.DefaultClient).Do(req)
			if err != nil {
				t.Fatalf("http.Client.Do() error = %v", err)
			}
			resp.Body.Close()
			got, _ := gotAuth.Load().(string)
			if got != tt.wantAuth {
				t.Errorf("redirect target received Authorization %q, want %q", got, tt.wantAuth)
			}
		})
	}
}

func Test_redirectSafeClient_MultiHopRepositoryBoundary(t *testing.T) {
	const authorization = "Basic dGVzdDp0ZXN0"
	var gotAuth atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/team-a/image/manifests/latest":
			http.Redirect(w, r, "/storage/manifest", http.StatusTemporaryRedirect)
		case "/storage/manifest":
			http.Redirect(w, r, "/v2/team-b/image/manifests/latest", http.StatusTemporaryRedirect)
		default:
			gotAuth.Store(r.Header.Get(headerAuthorization))
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/v2/team-a/image/manifests/latest", nil)
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	req.Header.Set(headerAuthorization, authorization)
	resp, err := redirectSafeClient(http.DefaultClient).Do(req)
	if err != nil {
		t.Fatalf("http.Client.Do() error = %v", err)
	}
	resp.Body.Close()
	if got, _ := gotAuth.Load().(string); got != "" {
		t.Errorf("final redirect target received Authorization %q, want empty", got)
	}
}

func TestClient_Do_Basic_Auth_CrossRepositoryRedirectBeforeAuth(t *testing.T) {
	var credentialCalled atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/team-a/image/manifests/latest" {
			http.Redirect(w, r, "/v2/team-b/image/manifests/latest", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set(headerWWWAuthenticate, `Basic realm="team-b"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()

	client := &Client{
		CredentialFunc: func(ctx context.Context, resource properties.Resource) (credentials.Credential, error) {
			credentialCalled.Store(true)
			return credentials.Credential{Username: "team-a", Password: "secret"}, nil
		},
	}
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/v2/team-a/image/manifests/latest", nil)
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Client.Do() status = %v, want %v", resp.StatusCode, http.StatusUnauthorized)
	}
	if credentialCalled.Load() {
		t.Error("credential was resolved for a challenge reached through a cross-repository redirect")
	}
}

func TestClient_Do_RedirectToUnresolvableV2PathDropsAuthorization(t *testing.T) {
	const sourcePath = "/v2/team-a/image/manifests/latest"
	tests := []struct {
		name     string
		location string
	}{
		{
			name:     "uppercase repository name",
			location: "/v2/TEAM-B/image/manifests/latest",
		},
		{
			name:     "double slash after /v2",
			location: "/v2//team-b/image/manifests/latest",
		},
		{
			name:     "catalog endpoint",
			location: "/v2/_catalog",
		},
		{
			name:     "base /v2/ endpoint",
			location: "/v2/",
		},
		{
			name:     "base /v2 endpoint",
			location: "/v2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var targetReached atomic.Bool
			var gotAuth atomic.Value
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == sourcePath {
					if r.Header.Get(headerAuthorization) == "" {
						w.Header().Set(headerWWWAuthenticate, `Basic realm="team-a"`)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.Header().Set("Location", tt.location)
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				targetReached.Store(true)
				gotAuth.Store(r.Header.Get(headerAuthorization))
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			client := &Client{
				CredentialFunc: func(ctx context.Context, resource properties.Resource) (credentials.Credential, error) {
					return credentials.Credential{Username: "team-a", Password: "secret"}, nil
				},
			}
			req, err := http.NewRequest(http.MethodGet, ts.URL+sourcePath, nil)
			if err != nil {
				t.Fatalf("http.NewRequest() error = %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("Client.Do() status = %v, want %v", resp.StatusCode, http.StatusOK)
			}
			if !targetReached.Load() {
				t.Fatalf("redirect target %q was not reached", tt.location)
			}
			if got, _ := gotAuth.Load().(string); got != "" {
				t.Errorf("redirect target %q received Authorization %q, want empty", tt.location, got)
			}
		})
	}
}

// TestClient_send_PreservesCheckRedirect verifies that a caller-provided
// CheckRedirect callback on the underlying HTTP client is still invoked.
func TestClient_send_PreservesCheckRedirect(t *testing.T) {
	var called atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			http.Redirect(w, r, "/b", http.StatusTemporaryRedirect)
		case "/b":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client := &Client{
		Client: &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				called.Store(true)
				return nil
			},
		},
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/a", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
	if !called.Load() {
		t.Error("caller-provided CheckRedirect was not invoked")
	}
}

func TestClient_send_RedirectLimit(t *testing.T) {
	// Stop redirecting eventually so that a regression fails instead of hanging.
	const maxHits = 50
	tests := []struct {
		name          string
		checkRedirect func(req *http.Request, via []*http.Request) error
		wantHits      int64
		wantErr       string
	}{
		{
			name:     "default limit applies without caller CheckRedirect",
			wantHits: 10,
			wantErr:  "stopped after 10 redirects",
		},
		{
			name: "caller CheckRedirect may exceed the default limit",
			checkRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 20 {
					return errors.New("stopped after 20 redirects")
				}
				return nil
			},
			wantHits: 20,
			wantErr:  "stopped after 20 redirects",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) >= maxHits {
					w.WriteHeader(http.StatusOK)
					return
				}
				http.Redirect(w, r, "/loop", http.StatusFound)
			}))
			defer ts.Close()

			client := &Client{
				Client: &http.Client{CheckRedirect: tt.checkRedirect},
			}
			req, err := http.NewRequest(http.MethodGet, ts.URL+"/loop", nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
				t.Fatalf("Client.Do() error = nil, want %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Client.Do() error = %v, want %q", err, tt.wantErr)
			}
			if got := hits.Load(); got != tt.wantHits {
				t.Errorf("server hits = %d, want %d", got, tt.wantHits)
			}
		})
	}
}

// TestClient_Do_Basic_Auth_MultiHopRedirect verifies that the Authorization
// header stays dropped for the rest of a redirect chain once the chain has left
// the origin of the first request. net/http rebuilds every redirected request's
// headers from the first request, so a guard that only compares adjacent hops
// is bypassed by a second, same-origin hop on the redirect target.
// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-xc97-9f2f-9hrx
func TestClient_Do_Basic_Auth_MultiHopRedirect(t *testing.T) {
	username := "test_user"
	password := "test_password"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))

	tests := []struct {
		name string
		// tlsOrigin serves the origin over https while the sink stays on
		// plain http, so the chain also changes scheme.
		tlsOrigin bool
		// backToOrigin makes the sink send the second hop back to the origin
		// instead of to itself.
		backToOrigin bool
		// wantErr is set when the https to http downgrade is rejected.
		wantErr bool
	}{
		{name: "second hop on other port"},
		{name: "second hop after https to http downgrade", tlsOrigin: true, wantErr: true},
		{name: "second hop back to origin", backToOrigin: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotAuth atomic.Value
			gotAuth.Store("")

			var origin *httptest.Server
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/x" {
					target := "/y"
					if tt.backToOrigin {
						target = origin.URL + "/back"
					}
					http.Redirect(w, r, target, http.StatusTemporaryRedirect)
					return
				}
				gotAuth.Store(r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusOK)
			}))
			defer sink.Close()

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/back" {
					gotAuth.Store(r.Header.Get("Authorization"))
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Header.Get("Authorization") != wantAuth {
					w.Header().Set("Www-Authenticate", `Basic realm="origin"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				http.Redirect(w, r, sink.URL+"/x", http.StatusTemporaryRedirect)
			})
			if tt.tlsOrigin {
				origin = httptest.NewTLSServer(handler)
			} else {
				origin = httptest.NewServer(handler)
			}
			defer origin.Close()

			client := &Client{
				Client: origin.Client(),
				CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
					return credentials.Credential{Username: username, Password: password}, nil
				},
			}
			req, err := http.NewRequest(http.MethodGet, origin.URL+"/v2/test/manifests/latest", nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err := client.Do(req)
			if got := gotAuth.Load().(string); got != "" {
				t.Errorf("Authorization forwarded after the chain left the origin: %q", got)
			}
			if tt.wantErr {
				if err == nil {
					resp.Body.Close()
					t.Fatal("Client.Do() error = nil, want https to http downgrade rejected")
				}
				if !strings.Contains(err.Error(), "uses http but https was used before") {
					t.Errorf("Client.Do() error = %v, want downgrade rejection", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
			}
		})
	}
}

func Test_leftOrigin(t *testing.T) {
	requests := func(rawURLs ...string) []*http.Request {
		t.Helper()
		reqs := make([]*http.Request, 0, len(rawURLs))
		for _, raw := range rawURLs {
			req, err := http.NewRequest(http.MethodGet, raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			reqs = append(reqs, req)
		}
		return reqs
	}
	tests := []struct {
		name  string
		chain []string // via followed by the next request
		want  bool
	}{
		{"same origin", []string{"https://a.example/x", "https://a.example/y"}, false},
		{"same origin, several hops", []string{"https://a.example/x", "https://a.example/y", "https://a.example:443/z"}, false},
		{"other port", []string{"https://a.example/x", "https://a.example:8443/y"}, true},
		{"other scheme", []string{"https://a.example/x", "http://a.example/y"}, true},
		{"second hop on other origin", []string{"https://a.example/x", "https://a.example:8443/y", "https://a.example:8443/z"}, true},
		{"back to origin", []string{"https://a.example/x", "https://a.example:8443/y", "https://a.example/z"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqs := requests(tt.chain...)
			via, req := reqs[:len(reqs)-1], reqs[len(reqs)-1]
			if got := leftOrigin(via, req); got != tt.want {
				t.Errorf("leftOrigin() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_sameHTTPOrigin(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{"identical", "http://example.com:5000", "http://example.com:5000", true},
		{"different port", "http://example.com:5000", "http://example.com:6000", false},
		{"default https port normalized", "https://example.com", "https://example.com:443", true},
		{"default http port normalized", "http://example.com", "http://example.com:80", true},
		{"scheme mismatch", "http://example.com", "https://example.com", false},
		{"case-insensitive host", "https://Example.COM", "https://example.com", true},
		{"different host", "https://example.com", "https://evil.com", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := url.Parse(tt.a)
			if err != nil {
				t.Fatalf("failed to parse %q: %v", tt.a, err)
			}
			b, err := url.Parse(tt.b)
			if err != nil {
				t.Fatalf("failed to parse %q: %v", tt.b, err)
			}
			if got := urlutil.SameOrigin(a, b); got != tt.want {
				t.Errorf("sameHTTPOrigin(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// fakeLookupIPAddr returns a lookupIPAddr replacement that resolves names
// from hosts and fails for every other name.
func fakeLookupIPAddr(hosts map[string][]string) func(context.Context, string) ([]net.IPAddr, error) {
	return func(_ context.Context, host string) ([]net.IPAddr, error) {
		ips, ok := hosts[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		addrs := make([]net.IPAddr, 0, len(ips))
		for _, ip := range ips {
			addrs = append(addrs, net.IPAddr{IP: net.ParseIP(ip)})
		}
		return addrs, nil
	}
}

// setLookupIPAddr replaces lookupIPAddr for the duration of the test.
func setLookupIPAddr(t *testing.T, lookup func(context.Context, string) ([]net.IPAddr, error)) {
	t.Helper()
	orig := lookupIPAddr
	lookupIPAddr = lookup
	t.Cleanup(func() { lookupIPAddr = orig })
}

func Test_validateRealm(t *testing.T) {
	setLookupIPAddr(t, fakeLookupIPAddr(map[string][]string{
		"auth.example.com":           {"93.184.215.14"},
		"other.example.com":          {"93.184.215.15", "2606:2800:21f:cb07:6820:80da:af6b:8b2c"},
		"loopback.example.com":       {"127.0.0.1"},
		"loopback6.example.com":      {"::1"},
		"private.example.com":        {"10.1.2.3"},
		"imds.example.com":           {"169.254.169.254"},
		"cgnat.example.com":          {"100.64.0.1"},
		"unspecified.example.com":    {"0.0.0.0"},
		"mapped.example.com":         {"::ffff:169.254.169.254"},
		"nat64.example.com":          {"64:ff9b::a9fe:a9fe"},
		"sixto4.example.com":         {"2002:a9fe:a9fe::"},
		"mixed-imds.example.com":     {"93.184.215.14", "169.254.169.254"},
		"registry.internal":          {"10.0.0.5"},
		"ula.example.com":            {"fd00::1"},
		"aws-imds6.example.com":      {"fd00:ec2::254"},
		"linklocal6.example.com":     {"fe80::1"},
		"mcast.example.com":          {"224.0.0.1"},
		"mcast6.example.com":         {"ff02::1"},
		"custom-blocked.example.com": {"93.184.215.14"},
	}))

	registryHTTPS, _ := url.Parse("https://registry.example.com/v2/")
	registryHTTP, _ := url.Parse("http://registry.example.com/v2/")
	registryLoopback, _ := url.Parse("http://127.0.0.1:5000/v2/")
	registryInternal, _ := url.Parse("http://registry.internal:5000/v2/")

	empty := []netip.Prefix{}
	custom := []netip.Prefix{netip.MustParsePrefix("93.184.215.14/32")}
	strict := append(DefaultBlockedRealmPrefixes(), PrivateRealmPrefixes()...)

	tests := []struct {
		name     string
		realm    string
		registry *url.URL
		prefixes []netip.Prefix
		wantErr  bool
		wantSub  string
	}{
		{"empty realm is allowed", "", registryHTTPS, nil, false, ""},
		{"https realm is allowed", "https://auth.example.com/token", registryHTTPS, nil, false, ""},
		{"https cross-host realm is allowed", "https://other.example.com/token", registryHTTPS, nil, false, ""},
		{"http realm against plain-http registry is allowed", "http://auth.example.com/token", registryHTTP, nil, false, ""},
		{"http realm against https registry is rejected (TLS downgrade)", "http://auth.example.com/token", registryHTTPS, nil, true, ""},
		{"non-http scheme is rejected", "file:///etc/passwd", registryHTTPS, nil, true, ""},
		{"ftp scheme is rejected", "ftp://auth.example.com/token", registryHTTPS, nil, true, ""},
		{"nil prefixes use defaults: IMDS IPv4", "http://169.254.169.254/latest/meta-data/", registryHTTP, nil, true, "169.254.0.0/16"},
		{"nil prefixes use defaults: loopback IPv4", "http://127.0.0.1:9090/token", registryHTTP, nil, true, "127.0.0.0/8"},
		{"loopback IPv6 is rejected", "http://[::1]:9090/token", registryHTTP, nil, true, "::1/128"},
		{"zoned loopback IPv6 is rejected", "http://[::1%25lo0]/token", registryHTTP, nil, true, "::1/128"},
		{"link-local IPv6 is rejected", "http://[fe80::1]/token", registryHTTP, nil, true, "fe80::/10"},
		{"zoned link-local IPv6 is rejected", "http://[fe80::1%25eth0]/token", registryHTTP, nil, true, "fe80::/10"},
		{"zoned IPv4-mapped loopback is rejected", "http://[::ffff:127.0.0.1%25eth0]/token", registryHTTP, nil, true, "127.0.0.0/8"},
		{"link-local multicast IPv4 is rejected", "http://224.0.0.1/token", registryHTTP, nil, true, "224.0.0.0/24"},
		{"link-local multicast IPv6 is rejected", "http://[ff02::1]/token", registryHTTP, nil, true, "ff02::/16"},
		{"unspecified IPv4 0.0.0.0/8 is rejected", "http://0.0.0.0/token", registryHTTP, nil, true, "0.0.0.0/8"},
		{"0.0.0.0/8 also rejects 0.0.0.1", "http://0.0.0.1/token", registryHTTP, nil, true, "0.0.0.0/8"},
		{"unspecified IPv6 is rejected", "http://[::]/token", registryHTTP, nil, true, "::/128"},
		{"Alibaba metadata is rejected", "http://100.100.100.200/latest/meta-data/", registryHTTP, nil, true, "100.100.100.200/32"},
		{"Azure WireServer is rejected", "http://168.63.129.16/token", registryHTTP, nil, true, "168.63.129.16/32"},
		{"AWS IPv6 metadata is rejected", "http://[fd00:ec2::254]/token", registryHTTP, nil, true, "fd00:ec2::254/128"},
		{"AWS EKS Pod Identity IPv6 is rejected", "http://[fd00:ec2::23]/token", registryHTTP, nil, true, "fd00:ec2::23/128"},
		{"Google Cloud IPv6 metadata is rejected", "http://[fd20:ce::254]/token", registryHTTP, nil, true, "fd20:ce::254/128"},
		{"RFC1918 is allowed by default", "http://10.0.0.5/token", registryHTTP, nil, false, ""},
		{"#1631 GitLab RFC1918 realm is allowed by default", "http://192.168.110.193/token", registryHTTP, nil, false, ""},
		{"CGNAT is allowed by default", "http://100.64.0.1/token", registryHTTP, nil, false, ""},
		{"ULA is allowed by default", "http://[fd00::1]/token", registryHTTP, nil, false, ""},
		{"empty prefixes allow loopback", "http://127.0.0.1:9090/token", registryHTTP, empty, false, ""},
		{"empty prefixes allow IMDS", "http://169.254.169.254/latest/meta-data/", registryHTTP, empty, false, ""},
		{"custom list blocks only that prefix", "https://auth.example.com/token", registryHTTPS, custom, true, "93.184.215.14/32"},
		{"custom list allows loopback", "http://127.0.0.1:9090/token", registryHTTP, custom, false, ""},
		{"strict PrivateRealmPrefixes rejects RFC1918", "http://10.0.0.5/token", registryHTTP, strict, true, "10.0.0.0/8"},
		{"IPv4-mapped IMDS is rejected", "http://[::ffff:169.254.169.254]/token", registryHTTP, nil, true, "169.254.169.254"},
		{"NAT64 IMDS is rejected", "http://[64:ff9b::a9fe:a9fe]/token", registryHTTP, nil, true, "169.254.169.254"},
		{"6to4 IMDS is rejected", "http://[2002:a9fe:a9fe::]/token", registryHTTP, nil, true, "169.254.169.254"},
		{"loopback realm is allowed when registry shares the hostname", "http://127.0.0.1:9090/token", registryLoopback, nil, false, ""},
		{"unparseable realm is rejected", "://bad-url", registryHTTPS, nil, true, ""},
		{"hostname resolving to loopback is rejected", "https://loopback.example.com/token", registryHTTPS, nil, true, "127.0.0.1"},
		{"hostname resolving to IPv6 loopback is rejected", "https://loopback6.example.com/token", registryHTTPS, nil, true, "::1"},
		{"hostname resolving to RFC1918 is allowed by default", "https://private.example.com/token", registryHTTPS, nil, false, ""},
		{"hostname resolving to IMDS is rejected", "http://imds.example.com/latest/meta-data/", registryHTTP, nil, true, "169.254.169.254"},
		{"hostname resolving to NAT64 IMDS is rejected", "https://nat64.example.com/token", registryHTTPS, nil, true, "169.254.169.254"},
		{"hostname resolving to 6to4 IMDS is rejected", "https://sixto4.example.com/token", registryHTTPS, nil, true, "169.254.169.254"},
		{"hostname resolving to IPv4-mapped IMDS is rejected", "https://mapped.example.com/token", registryHTTPS, nil, true, "169.254.169.254"},
		{"hostname with any blocked address is rejected", "https://mixed-imds.example.com/token", registryHTTPS, nil, true, "169.254.169.254"},
		{"hostname resolving to unspecified is rejected", "https://unspecified.example.com/token", registryHTTPS, nil, true, "0.0.0.0"},
		{"hostname resolving to AWS IPv6 metadata is rejected", "https://aws-imds6.example.com/token", registryHTTPS, nil, true, "fd00:ec2::254"},
		{"hostname resolving to CGNAT is allowed by default", "https://cgnat.example.com/token", registryHTTPS, nil, false, ""},
		{"hostname whose lookup fails is allowed", "https://unresolvable.example.com/token", registryHTTPS, nil, false, ""},
		{"internal hostname is allowed when registry shares the hostname", "http://registry.internal:5001/token", registryInternal, nil, false, ""},
		{"internal hostname is allowed when registry shares the hostname in another case", "http://Registry.Internal:5001/token", registryInternal, nil, false, ""},
		{"empty prefixes skip DNS rejection", "https://loopback.example.com/token", registryHTTPS, empty, false, ""},
		{"downgrade is rejected even with an empty denylist", "http://auth.example.com/token", registryHTTPS, empty, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRealm(context.Background(), tt.realm, tt.registry, tt.prefixes)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateRealm(%q, %v) error = %v, wantErr %v", tt.realm, tt.registry, err, tt.wantErr)
			}
			if err != nil && tt.wantSub != "" && !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("validateRealm() error = %v, want substring %q", err, tt.wantSub)
			}
		})
	}
}

// TestClient_BlockedRealmPrefixes_PerClientIsolation verifies that a custom
// denylist on client A does not apply to client B, whose nil list still uses
// the defaults.
func TestClient_BlockedRealmPrefixes_PerClientIsolation(t *testing.T) {
	setLookupIPAddr(t, fakeLookupIPAddr(map[string][]string{
		"private.example.com":  {"192.168.110.193"},
		"loopback.example.com": {"127.0.0.1"},
	}))
	registryHTTP, _ := url.Parse("http://registry.example.com/v2/")
	registryHTTPS, _ := url.Parse("https://registry.example.com/v2/")

	clientA := &Client{
		BlockedRealmPrefixes: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")},
	}
	clientB := &Client{}

	tests := []struct {
		name     string
		client   *Client
		realm    string
		registry *url.URL
		wantErr  bool
		wantSub  string
	}{
		{"A rejects 192.168.x literal", clientA, "http://192.168.110.193/token", registryHTTP, true, "192.168.0.0/16"},
		{"B allows 192.168.x literal", clientB, "http://192.168.110.193/token", registryHTTP, false, ""},
		{"A rejects hostname resolving to 192.168.x", clientA, "https://private.example.com/token", registryHTTPS, true, "192.168.0.0/16"},
		{"B allows hostname resolving to 192.168.x", clientB, "https://private.example.com/token", registryHTTPS, false, ""},
		{"A allows loopback", clientA, "http://127.0.0.1:9090/token", registryHTTP, false, ""},
		{"B rejects loopback", clientB, "http://127.0.0.1:9090/token", registryHTTP, true, "127.0.0.0/8"},
		{"A allows hostname resolving to loopback", clientA, "https://loopback.example.com/token", registryHTTPS, false, ""},
		{"B rejects hostname resolving to loopback", clientB, "https://loopback.example.com/token", registryHTTPS, true, "127.0.0.0/8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRealm(context.Background(), tt.realm, tt.registry, tt.client.BlockedRealmPrefixes)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateRealm(%q, %v) error = %v, wantErr %v", tt.realm, tt.registry, err, tt.wantErr)
			}
			if err != nil && tt.wantSub != "" && !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("validateRealm() error = %v, want substring %q", err, tt.wantSub)
			}
		})
	}
}

func Test_validateRealm_UsesContext(t *testing.T) {
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "marker")
	var gotMarker any
	setLookupIPAddr(t, func(ctx context.Context, host string) ([]net.IPAddr, error) {
		gotMarker = ctx.Value(ctxKey{})
		return []net.IPAddr{{IP: net.ParseIP("93.184.215.14")}}, nil
	})
	registry, _ := url.Parse("https://registry.example.com/v2/")
	if err := validateRealm(ctx, "https://auth.example.com/token", registry, nil); err != nil {
		t.Fatalf("validateRealm() error = %v", err)
	}
	if gotMarker != "marker" {
		t.Errorf("lookupIPAddr did not receive the request context")
	}
}

// hostDialer returns a DialContext function that connects to the listener
// address mapped to the host of the dialed address. It lets a test use
// arbitrary host names for httptest servers.
func hostDialer(t *testing.T, hosts map[string]string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		target, ok := hosts[host]
		if !ok {
			// Dial IP literals as is.
			if net.ParseIP(host) == nil {
				t.Errorf("unexpected dial to %q", addr)
				return nil, fmt.Errorf("unexpected dial to %q", addr)
			}
			target = addr
		}
		var d net.Dialer
		return d.DialContext(ctx, network, target)
	}
}

// TestClient_Do_Bearer_RealmRedirect_Validated verifies that every redirect
// hop of a token request is validated like the realm itself, so a realm that
// passes validation cannot redirect the token request to an internal address.
// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-mm27-wq9c-mxxr
func TestClient_Do_Bearer_RealmRedirect_Validated(t *testing.T) {
	const wantToken = "test/access/token"
	writeToken := func(w http.ResponseWriter) {
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, wantToken); err != nil {
			t.Errorf("failed to write token response: %v", err)
		}
	}

	tests := []struct {
		name string
		// oauth2 selects the default OAuth2 POST flow instead of the legacy
		// distribution GET.
		oauth2 bool
		// target returns the redirect target given the URL of the internal
		// server.
		target func(internalURL string) string
		// wantErr is a substring of the expected error, or empty if the
		// request is expected to succeed.
		wantErr string
	}{
		{
			name:    "redirect to hostname resolving to IMDS is rejected",
			target:  func(string) string { return "http://metadata.test/latest/meta-data/" },
			wantErr: "redirect of token request rejected",
		},
		{
			name:    "redirect to loopback literal is rejected",
			target:  func(internalURL string) string { return internalURL + "/token" },
			wantErr: "redirect of token request rejected",
		},
		{
			// The OAuth2 POST carries the password in its body, so a 307 to
			// any other origin is refused before the realm is validated.
			// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-xc97-9f2f-9hrx
			name:    "OAuth2 redirect to hostname resolving to IMDS is rejected",
			oauth2:  true,
			target:  func(string) string { return "http://metadata.test/latest/meta-data/" },
			wantErr: "refusing to resend a token request body to another origin",
		},
		{
			name:   "redirect to public hostname is allowed",
			target: func(string) string { return "http://auth2.test/token" },
		},
		{
			name:    "OAuth2 redirect to public hostname is rejected",
			oauth2:  true,
			target:  func(string) string { return "http://auth2.test/token" },
			wantErr: "refusing to resend a token request body to another origin",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var internalHits atomic.Int64
			internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				internalHits.Add(1)
				writeToken(w)
			}))
			defer internal.Close()

			auth2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeToken(w)
			}))
			defer auth2.Close()

			realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// 307 preserves the method and body of the OAuth2 POST.
				http.Redirect(w, r, tt.target(internal.URL), http.StatusTemporaryRedirect)
			}))
			defer realm.Close()

			registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer "+wantToken {
					return
				}
				challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", "http://auth.test/token", "registry.test", "repository:test:pull")
				w.Header().Set("Www-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer registry.Close()

			setLookupIPAddr(t, fakeLookupIPAddr(map[string][]string{
				"auth.test":     {"93.184.215.14"},
				"auth2.test":    {"93.184.215.15"},
				"metadata.test": {"169.254.169.254"},
			}))
			hosts := map[string]string{
				"registry.test": registry.Listener.Addr().String(),
				"auth.test":     realm.Listener.Addr().String(),
				"auth2.test":    auth2.Listener.Addr().String(),
				"metadata.test": internal.Listener.Addr().String(),
			}
			client := &Client{
				Client: &http.Client{
					Transport: &http.Transport{DialContext: hostDialer(t, hosts)},
				},
				CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
					return credentials.Credential{Username: "test_user", Password: "test_password"}, nil
				},
			}
			if !tt.oauth2 {
				// Legacy mode sends the credential to the realm with GET.
				client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)
			}

			req, err := http.NewRequest(http.MethodGet, "http://registry.test/v2/test/manifests/latest", nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err := client.Do(req)
			if tt.wantErr != "" {
				if err == nil {
					resp.Body.Close()
					t.Fatal("Client.Do() error = nil, want error")
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Client.Do() error = %v, want error containing %q", err, tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("Client.Do() error = %v", err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
				}
			}
			if got := internalHits.Load(); got != 0 {
				t.Errorf("internal server received %d requests, want 0", got)
			}
		})
	}
}

// TestClient_Do_Bearer_RealmRedirect_Downgrade verifies that an https realm
// cannot redirect the token request to http when the registry was contacted
// over https.
// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-mm27-wq9c-mxxr
func TestClient_Do_Bearer_RealmRedirect_Downgrade(t *testing.T) {
	const wantToken = "test/access/token"
	var plainHits atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, wantToken); err != nil {
			t.Errorf("failed to write token response: %v", err)
		}
	}))
	defer plain.Close()

	realm := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://plain.test/token", http.StatusFound)
	}))
	defer realm.Close()

	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+wantToken {
			return
		}
		challenge := fmt.Sprintf("Bearer realm=%q,service=%q", "https://auth.test/token", "registry.test")
		w.Header().Set("Www-Authenticate", challenge)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer registry.Close()

	setLookupIPAddr(t, fakeLookupIPAddr(map[string][]string{
		"auth.test":  {"93.184.215.14"},
		"plain.test": {"93.184.215.15"},
	}))
	transport := registry.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = hostDialer(t, map[string]string{
		"registry.test": registry.Listener.Addr().String(),
		"auth.test":     realm.Listener.Addr().String(),
		"plain.test":    plain.Listener.Addr().String(),
	})
	transport.TLSClientConfig.InsecureSkipVerify = true
	client := &Client{
		Client: &http.Client{Transport: transport},
	}

	req, err := http.NewRequest(http.MethodGet, "https://registry.test/v2/", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("Client.Do() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "uses http but registry was contacted over https") {
		t.Errorf("Client.Do() error = %v, want TLS downgrade rejection", err)
	}
	if got := plainHits.Load(); got != 0 {
		t.Errorf("http redirect target received %d requests, want 0", got)
	}

	// The same hop must still be rejected with an empty denylist: scheme
	// and downgrade checks always apply.
	open := &Client{
		Client:               &http.Client{Transport: transport},
		BlockedRealmPrefixes: []netip.Prefix{},
	}
	req, err = http.NewRequest(http.MethodGet, "https://registry.test/v2/", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err = open.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("open Client.Do() error = nil, want TLS downgrade rejection")
	}
	if !strings.Contains(err.Error(), "uses http but registry was contacted over https") {
		t.Errorf("open Client.Do() error = %v, want TLS downgrade rejection", err)
	}
	if got := plainHits.Load(); got != 0 {
		t.Errorf("http redirect target received %d requests after empty-denylist retry, want 0", got)
	}
}

// TestClient_Do_Bearer_TokenFlowSelection pins down which token endpoint flow
// is used for a Bearer challenge, and asserts that both flows still
// authenticate to the registry itself with a bearer token. That is the only
// axis TokenFetcher controls: the scheme itself always follows the registry's
// WWW-Authenticate challenge and is not configurable.
func TestClient_Do_Bearer_TokenFlowSelection(t *testing.T) {
	tests := []struct {
		name            string
		legacyFetcher   bool
		wantTokenMethod string
	}{
		{"default uses OAuth2 password grant", false, http.MethodPost},
		{"legacy composite fetcher uses distribution spec", true, http.MethodGet},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const wantToken = "test/access/token"
			var gotTokenMethod, gotRegistryAuth string

			as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotTokenMethod = r.Method
				if err := json.NewEncoder(w).Encode(map[string]string{
					"token":        wantToken,
					"access_token": wantToken,
				}); err != nil {
					t.Errorf("failed to write token response: %v", err)
				}
			}))
			defer as.Close()

			var service string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if auth := r.Header.Get("Authorization"); auth != "" {
					gotRegistryAuth = auth
					return
				}
				challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, "repository:test:pull")
				w.Header().Set("Www-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer ts.Close()
			uri, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatalf("invalid test http server: %v", err)
			}
			service = uri.Host

			client := &Client{
				CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
					return credentials.Credential{
						Username: "test_user",
						Password: "test_password",
					}, nil
				},
			}
			if tt.legacyFetcher {
				client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)
			}

			req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
			}
			if gotTokenMethod != tt.wantTokenMethod {
				t.Errorf("token endpoint method = %v, want %v", gotTokenMethod, tt.wantTokenMethod)
			}
			if want := "Bearer " + wantToken; gotRegistryAuth != want {
				t.Errorf("registry received %q, want %q", gotRegistryAuth, want)
			}
		})
	}
}

// TestClient_fetchBearerToken_RealmRedirect verifies that a token endpoint
// redirect crossing an HTTP origin does not carry the credential along. The
// distribution spec flow sends the credential to the realm as HTTP Basic, so
// this path needs the same protection as a registry request.
// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-vh4v-2xq2-g5cg
func TestClient_fetchBearerToken_RealmRedirect(t *testing.T) {
	const (
		username  = "test_user"
		password  = "test_password"
		wantToken = "test/access/token"
	)
	wantRealmAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))

	writeToken := func(w http.ResponseWriter) {
		if err := json.NewEncoder(w).Encode(map[string]string{"token": wantToken}); err != nil {
			t.Errorf("failed to write token response: %v", err)
		}
	}

	tests := []struct {
		name string
		// crossOrigin redirects the realm to a second server on a different
		// port, rather than to another path on the same server.
		crossOrigin  bool
		wantSinkAuth string
	}{
		{"cross-origin redirect drops credential", true, ""},
		{"same-origin redirect keeps credential", false, wantRealmAuth},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sinkAuth atomic.Value
			sinkAuth.Store("")

			// sink is the redirect target when crossing origins.
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sinkAuth.Store(r.Header.Get("Authorization"))
				writeToken(w)
			}))
			defer sink.Close()

			var as *httptest.Server
			as = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/redirected":
					sinkAuth.Store(r.Header.Get("Authorization"))
					writeToken(w)
				case tt.crossOrigin:
					http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
				default:
					http.Redirect(w, r, as.URL+"/redirected", http.StatusTemporaryRedirect)
				}
			}))
			defer as.Close()

			var service string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer "+wantToken {
					return
				}
				challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, "repository:test:pull")
				w.Header().Set("Www-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer ts.Close()
			uri, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatalf("invalid test http server: %v", err)
			}
			service = uri.Host

			client := &Client{
				CredentialFunc: func(ctx context.Context, reg properties.Resource) (credentials.Credential, error) {
					return credentials.Credential{Username: username, Password: password}, nil
				},
			}
			// Legacy mode sends the credential to the realm as HTTP Basic.
			client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)

			req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
			}
			if got := sinkAuth.Load().(string); got != tt.wantSinkAuth {
				t.Errorf("redirect target received Authorization %q, want %q", got, tt.wantSinkAuth)
			}
		})
	}
}

// TestClient_send_ConcurrentFirstUse sends the first batch of requests
// through a single, freshly-constructed *Client from many goroutines at
// once, so the lazy construction of the cached redirect-safe client races
// across all of them. Run with -race, this catches a data race in the
// caching added to send/cachedRedirectSafeClient; without -race it still
// catches a wrong or nil client being handed to any goroutine.
func TestClient_send_ConcurrentFirstUse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	c := &Client{}
	const goroutines = 64

	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	wg.Add(goroutines)
	for i := range goroutines {
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
			if err != nil {
				errs[i] = fmt.Errorf("failed to create test request: %w", err)
				return
			}
			resp, err := c.send(req)
			if err != nil {
				errs[i] = fmt.Errorf("Client.send() error = %w", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs[i] = fmt.Errorf("Client.send() = %v, want %v", resp.StatusCode, http.StatusOK)
			}
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: %v", i, err)
		}
	}

	// Every goroutine must have observed the same cached wrapper: exactly one
	// should have been built.
	if c.redirectSafeClientValue == nil {
		t.Fatal("cachedRedirectSafeClient was never built")
	}
	if got := c.cachedRedirectSafeClient(); got != c.redirectSafeClientValue {
		t.Errorf("cachedRedirectSafeClient() built a second wrapper after concurrent first use")
	}
}

// TestClient_Clone verifies that Clone copies a Client's exported
// configuration but not its internal, once-only cache state, and that the
// clone is independent of the original: mutating the clone's fields must not
// affect the original, which is the property Login relies on.
func TestClient_Clone(t *testing.T) {
	original := &Client{
		Client:   &http.Client{},
		Header:   http.Header{"X-Test": {"v"}},
		Cache:    DefaultCache,
		ClientID: "original-id",
	}
	original.CredentialFunc = func(ctx context.Context, res properties.Resource) (credentials.Credential, error) {
		return credentials.Credential{Username: "original"}, nil
	}

	clone := original.Clone()
	if clone == original {
		t.Fatal("Clone() returned the same pointer as the original")
	}
	if clone.Client != original.Client {
		t.Error("Clone() did not copy Client")
	}
	if !reflect.DeepEqual(clone.Header, original.Header) {
		t.Error("Clone() did not copy Header")
	}
	if clone.Cache != original.Cache {
		t.Error("Clone() did not copy Cache")
	}
	if clone.ClientID != original.ClientID {
		t.Error("Clone() did not copy ClientID")
	}

	// Mutating the clone's CredentialFunc, exactly what Login does, must not
	// affect the original.
	clone.CredentialFunc = func(ctx context.Context, res properties.Resource) (credentials.Credential, error) {
		return credentials.Credential{Username: "clone"}, nil
	}
	cred, err := original.credential(context.Background(), properties.Resource{})
	if err != nil {
		t.Fatalf("original.credential() error = %v", err)
	}
	if cred.Username != "original" {
		t.Errorf("original.CredentialFunc was mutated by Clone(); got username %q, want %q", cred.Username, "original")
	}

	// The clone must build its own cached redirect-safe client rather than
	// inheriting the original's, even if the original already sent a
	// request.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	original.Client = ts.Client()
	req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	if _, err := original.send(req); err != nil {
		t.Fatalf("original.send() error = %v", err)
	}
	if original.redirectSafeClientValue == nil {
		t.Fatal("original did not build its cached redirect-safe client")
	}

	freshClone := original.Clone()
	if freshClone.redirectSafeClientValue != nil {
		t.Error("Clone() copied the original's cached redirect-safe client instead of leaving it unbuilt")
	}
}

func TestClient_Clone_BlockedRealmPrefixesIndependence(t *testing.T) {
	t.Run("non-nil", func(t *testing.T) {
		original := &Client{
			BlockedRealmPrefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/8"),
				netip.MustParsePrefix("192.168.0.0/16"),
			},
		}
		want := []netip.Prefix{
			netip.MustParsePrefix("10.0.0.0/8"),
			netip.MustParsePrefix("192.168.0.0/16"),
		}
		clone := original.Clone()
		clone.BlockedRealmPrefixes[0] = netip.MustParsePrefix("127.0.0.0/8")
		clone.BlockedRealmPrefixes = append(clone.BlockedRealmPrefixes, netip.MustParsePrefix("::1/128"))
		if !reflect.DeepEqual(original.BlockedRealmPrefixes, want) {
			t.Errorf("original.BlockedRealmPrefixes = %v, want %v", original.BlockedRealmPrefixes, want)
		}
	})
	t.Run("nil", func(t *testing.T) {
		original := &Client{}
		clone := original.Clone()
		if clone.BlockedRealmPrefixes != nil {
			t.Errorf("clone.BlockedRealmPrefixes = %v, want nil", clone.BlockedRealmPrefixes)
		}
	})
}

func TestDefaultBlockedRealmPrefixes_Independence(t *testing.T) {
	a := DefaultBlockedRealmPrefixes()
	b := DefaultBlockedRealmPrefixes()
	if len(a) == 0 {
		t.Fatal("DefaultBlockedRealmPrefixes() returned empty")
	}
	a[0] = netip.MustParsePrefix("8.8.8.8/32")
	if reflect.DeepEqual(a, b) {
		t.Error("DefaultBlockedRealmPrefixes() returned a shared slice")
	}
	p := PrivateRealmPrefixes()
	q := PrivateRealmPrefixes()
	p[0] = netip.MustParsePrefix("8.8.8.8/32")
	if reflect.DeepEqual(p, q) {
		t.Error("PrivateRealmPrefixes() returned a shared slice")
	}
}

// TestClient_Clone_copiesEveryExportedField fails when an exported field is
// added to Client but not to Clone, which would otherwise be a silent drop:
// Login would quietly stop carrying that field onto its local client. It sets
// every exported field to a non-zero value, clones, and asserts none came back
// zero.
func TestClient_Clone_copiesEveryExportedField(t *testing.T) {
	original := &Client{
		Client: &http.Client{},
		Header: http.Header{"X-Test": {"v"}},
		CredentialFunc: func(context.Context, properties.Resource) (credentials.Credential, error) {
			return credentials.EmptyCredential, nil
		},
		Cache:                DefaultCache,
		ClientID:             "original-id",
		TokenFetcher:         NewCompositeTokenFetcher(nil, nil, "", false),
		BlockedRealmPrefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}

	originalValue := reflect.ValueOf(original).Elem()
	cloneValue := reflect.ValueOf(original.Clone()).Elem()
	clientType := originalValue.Type()
	for i := range clientType.NumField() {
		field := clientType.Field(i)
		if !field.IsExported() {
			continue
		}
		if originalValue.Field(i).IsZero() {
			t.Fatalf("test needs updating: original.%s is zero, so Clone cannot be checked for it", field.Name)
		}
		if cloneValue.Field(i).IsZero() {
			t.Errorf("Clone() did not copy exported field %s", field.Name)
		}
	}
}

// noopRoundTripper returns a canned 200 response without touching the
// network, so benchmarks measure send()'s own overhead rather than transport
// or loopback cost.
type noopRoundTripper struct{}

func (noopRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(nil)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

// BenchmarkClient_send measures the per-call overhead of send, which wraps
// the underlying *http.Client with a redirect-safe CheckRedirect on every
// invocation. In real usage, a single *Client sends many requests over its
// lifetime (one Do call issues up to three sends, and a copy operation issues
// many Do calls), so the wrapper should only need to be built once.
func BenchmarkClient_send(b *testing.B) {
	c := &Client{Client: &http.Client{Transport: noopRoundTripper{}}}
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		b.Fatalf("failed to create test request: %v", err)
	}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		resp, err := c.send(req)
		if err != nil {
			b.Fatalf("Client.send() error = %v", err)
		}
		resp.Body.Close()
	}
}

// TestClient_Do_Bearer_InvalidChallengeScope covers decision 6 of #1451 as
// widened by the opaque fallback: a `scope` parameter the client cannot parse
// fails the request, naming the registry and quoting the offending scope. Only
// a scope that cannot round trip through the wire form is unparseable, so the
// challenge here carries a tab; a scope merely outside the documented grammar
// is forwarded opaquely instead — see
// TestClient_Do_Bearer_OpaqueChallengeScope and
// TestClient_Do_Bearer_TwoPartChallengeScope.
func TestClient_Do_Bearer_InvalidChallengeScope(t *testing.T) {
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected token request for an unparseable challenge scope")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer as.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the scope carries a literal tab, which a quoted-string allows
		w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=\"%s\"", as.URL, "test", "repository:foo\tbar:pull"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	client := &Client{
		CredentialFunc: credentials.StaticCredentialFunc(uri.Host, credentials.Credential{
			Username: username,
			Password: password,
		}),
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/v2/foo/manifests/latest", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("Client.Do() error = nil, want an invalid scope error")
	}
	if !errors.Is(err, errdef.ErrInvalidScope) {
		t.Errorf("Client.Do() error = %v, want it to wrap %v", err, errdef.ErrInvalidScope)
	}
	if got := err.Error(); !strings.Contains(got, uri.Host) || !strings.Contains(got, `"repository:foo\tbar:pull"`) {
		t.Errorf("Client.Do() error = %q, want it to name the host and quote the scope", got)
	}
}

// TestClient_Do_Bearer_TwoPartChallengeScope is the other half of the opaque
// fallback: a challenge scope outside the documented grammar — here the
// two-part `repository:foo`, which a registry may emit with no action list — is
// forwarded to the token server exactly as it arrived rather than failing the
// request.
func TestClient_Do_Bearer_TwoPartChallengeScope(t *testing.T) {
	const opaqueScope = "repository:foo"
	const wantToken = "two_part_scope_token"
	var service string

	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query()["scope"]; !reflect.DeepEqual(got, []string{opaqueScope}) {
			t.Errorf("unexpected scopes in token request: %v, want [%s]", got, opaqueScope)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if _, err := fmt.Fprintf(w, `{"token":%q}`, wantToken); err != nil {
			t.Error("failed to write token response:", err)
		}
	}))
	defer as.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
			w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, opaqueScope))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{Cache: NewCache()}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/v2/foo/manifests/latest", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
}

// TestClient_Do_Bearer_NamespacedScopeHints is the case #1376 is about: two
// namespaces of one registry threaded through a single context must each get a
// token request carrying only their own scopes, and must not share a cache key.
func TestClient_Do_Bearer_NamespacedScopeHints(t *testing.T) {
	var service string
	tokenForScope := map[string]string{
		"repository:namespace1/app:pull,push": "token_for_namespace1",
		"repository:namespace2/app:pull,push": "token_for_namespace2",
	}
	var tokenRequests atomic.Int64

	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenRequests.Add(1)
		scopes := r.URL.Query()["scope"]
		if len(scopes) != 1 {
			t.Errorf("unexpected scopes in token request: %v, want exactly one", scopes)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		token, ok := tokenForScope[scopes[0]]
		if !ok {
			t.Errorf("unexpected scope in token request: %q", scopes[0])
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, token); err != nil {
			t.Error("failed to write token response:", err)
		}
	}))
	defer as.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repository, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
		want := "Bearer " + tokenForScope["repository:"+repository+":pull,push"]
		if got := r.Header.Get("Authorization"); got != want {
			// no token yet, or a token minted for the other namespace
			w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q", as.URL, service))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{
		Cache: NewCache(),
		// anonymous, so the distribution flow puts the scopes in the query
		TokenFetcher: NewCompositeTokenFetcher(nil, nil, "", true),
	}

	// Thread both namespaces through one context, as a caller copying between
	// them would.
	ctx := context.Background()
	for _, namespace := range []string{"namespace1", "namespace2"} {
		ref, err := properties.NewReference(uri.Host + "/" + namespace + "/app")
		if err != nil {
			t.Fatalf("properties.NewReference() error = %v", err)
		}
		ctx = AppendRepositoryScope(ctx, ref, ActionPull, ActionPush)
	}

	// Each namespace is requested twice: the second request must hit the cache
	// rather than re-fetch a token, which is the cache-key churn #1376 reports.
	for _, path := range []string{"namespace1/app", "namespace2/app", "namespace1/app", "namespace2/app"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v2/"+path+"/manifests/latest", nil)
		if err != nil {
			t.Fatalf("failed to create test request: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Client.Do() for %s error = %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Client.Do() for %s = %v, want %v", path, resp.StatusCode, http.StatusOK)
		}
	}
	if got := tokenRequests.Load(); got != 2 {
		t.Errorf("token requests = %d, want 2 (one per namespace)", got)
	}
}

// TestClient_Do_Bearer_OpaqueChallengeScope pins the case the registry survey
// turned up: public.ecr.aws challenges with scope="aws", a single token with no
// resource name and no actions, which has to reach the token endpoint
// unchanged.
func TestClient_Do_Bearer_OpaqueChallengeScope(t *testing.T) {
	const wantToken = "opaque_scope_token"
	var service string

	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query()["scope"]; !reflect.DeepEqual(got, []string{"aws"}) {
			t.Errorf("unexpected scopes in token request: %v, want [aws]", got)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if _, err := fmt.Fprintf(w, `{"token":%q}`, wantToken); err != nil {
			t.Error("failed to write token response:", err)
		}
	}))
	defer as.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
			w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, "aws"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	service = uri.Host

	client := &Client{Cache: NewCache()}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		ts.URL+"/v2/docker/library/alpine/manifests/latest", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
	}
}

func TestClient_Do_Bearer_Auth_Cached_InvalidToken400Denied(t *testing.T) {
	const deniedBody = `{"errors":[{"code":"DENIED","message":"Your Authorization Token is invalid."}]}`

	for _, useScopeHints := range []bool{true, false} {
		name := "with scope hints"
		if !useScopeHints {
			name = "via scope-change cache retry"
		}
		t.Run(name, func(t *testing.T) {
			username := "test_user"
			password := "test_password"
			accessToken := "stale_token"
			var requestCount, authCount atomic.Int64
			var service string
			scope := "repository:test:pull"

			as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authCount.Add(1)
				token := accessToken
				if _, err := fmt.Fprintf(w, `{"access_token":%q}`, token); err != nil {
					t.Errorf("failed to write token: %v", err)
				}
			}))
			defer as.Close()

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount.Add(1)
				auth := r.Header.Get("Authorization")
				if auth == "" {
					challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, scope)
					w.Header().Set("Www-Authenticate", challenge)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if auth != "Bearer "+accessToken {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(deniedBody))
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			uri, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatalf("invalid test http server: %v", err)
			}
			service = uri.Host

			cache := NewCache()
			client := &Client{
				CredentialFunc: credentials.StaticCredentialFunc(uri.Host, credentials.Credential{
					Username: username,
					Password: password,
				}),
				Cache: cache,
			}
			client.TokenFetcher = NewCompositeTokenFetcher(client.Client, client.Header, client.ClientID, true)

			ctx := context.Background()
			if useScopeHints {
				ctx = withScopesForHost(ctx, uri.Host, scope)
			}

			// First request populates the cache with "stale_token".
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v2/test/manifests/latest", nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
			}
			if got := authCount.Load(); got != 1 {
				t.Fatalf("authCount = %d, want 1", got)
			}

			// Rotate token on the server so the cached token is rejected with 400 DENIED.
			accessToken = "fresh_token"
			requestCount.Store(0)

			req, err = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v2/test/manifests/latest", nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err = client.Do(req)
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
			}
			if got := authCount.Load(); got != 2 {
				t.Errorf("authCount = %d, want 2", got)
			}
			if got := requestCount.Load(); got != 3 {
				t.Errorf("requestCount = %d, want 3", got)
			}

			// Verify the cache now holds "fresh_token".
			res := requestResource(req)
			cachedTok, err := cache.GetToken(ctx, res.String(), SchemeBearer, scope)
			if err != nil {
				t.Fatalf("cache.GetToken() error = %v", err)
			}
			if cachedTok != "fresh_token" {
				t.Errorf("cached token = %q, want %q", cachedTok, "fresh_token")
			}
		})
	}
}

func TestClient_Do_Bearer_Auth_Cached_400WithoutDenied(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "other OCI error code",
			body: `{"errors":[{"code":"NAME_INVALID","message":"invalid repository name"}]}`,
		},
		{
			name: "plain text 400 body",
			body: "bad request payload",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requestCount atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer ts.Close()
			uri, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatalf("invalid test http server: %v", err)
			}

			cache := NewCache()
			ctx := withScopesForHost(context.Background(), uri.Host, "repository:test:pull")
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v2/test/manifests/latest", nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			res := requestResource(req)
			if _, err := cache.Set(ctx, res.String(), SchemeBearer, "repository:test:pull", func(context.Context) (string, error) {
				return "cached_token", nil
			}); err != nil {
				t.Fatalf("cache.Set() error = %v", err)
			}

			client := &Client{Cache: cache}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusBadRequest)
			}
			gotBody, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("io.ReadAll(resp.Body) error = %v", err)
			}
			if string(gotBody) != tt.body {
				t.Errorf("resp.Body = %q, want %q", string(gotBody), tt.body)
			}
			if got := requestCount.Load(); got != 1 {
				t.Errorf("requestCount = %d, want 1", got)
			}
		})
	}
}

func TestClient_Do_Bearer_Auth_400Denied_NoRetryWithoutCachedTokenOrWithCallerAuth(t *testing.T) {
	const deniedBody = `{"errors":[{"code":"DENIED","message":"Your Authorization Token is invalid."}]}`

	tests := []struct {
		name       string
		cache      Cache
		callerAuth string
	}{
		{
			name:  "nil cache",
			cache: nil,
		},
		{
			name:  "empty cache",
			cache: NewCache(),
		},
		{
			name:       "caller-supplied Authorization header",
			cache:      NewCache(),
			callerAuth: "Bearer caller_supplied_token",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requestCount atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(deniedBody))
			}))
			defer ts.Close()
			uri, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatalf("invalid test http server: %v", err)
			}

			ctx := withScopesForHost(context.Background(), uri.Host, "repository:test:pull")
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v2/test/manifests/latest", nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			if tt.callerAuth != "" {
				req.Header.Set("Authorization", tt.callerAuth)
				if tt.cache != nil {
					res := requestResource(req)
					_, _ = tt.cache.Set(ctx, res.String(), SchemeBearer, "repository:test:pull", func(context.Context) (string, error) {
						return "cached_token", nil
					})
				}
			}

			client := &Client{Cache: tt.cache}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Client.Do() error = %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusBadRequest)
			}
			gotBody, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("io.ReadAll(resp.Body) error = %v", err)
			}
			if string(gotBody) != deniedBody {
				t.Errorf("resp.Body = %q, want %q", string(gotBody), deniedBody)
			}
			if got := requestCount.Load(); got != 1 {
				t.Errorf("requestCount = %d, want 1", got)
			}
		})
	}
}

func TestClient_Do_Bearer_Auth_Cached_Second400AfterRetry(t *testing.T) {
	const deniedBody = `{"errors":[{"code":"DENIED","message":"Your Authorization Token is invalid."}]}`
	var requestCount atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(deniedBody))
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	cache := NewCache()
	ctx := withScopesForHost(context.Background(), uri.Host, "repository:test:pull")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v2/test/manifests/latest", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	res := requestResource(req)
	if _, err := cache.Set(ctx, res.String(), SchemeBearer, "repository:test:pull", func(context.Context) (string, error) {
		return "stale_token", nil
	}); err != nil {
		t.Fatalf("cache.Set() error = %v", err)
	}

	client := &Client{Cache: cache}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusBadRequest)
	}
	gotBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(resp.Body) error = %v", err)
	}
	if string(gotBody) != deniedBody {
		t.Errorf("resp.Body = %q, want %q", string(gotBody), deniedBody)
	}
	if got := requestCount.Load(); got != 2 {
		t.Errorf("requestCount = %d, want 2 (initial send + single retry)", got)
	}
}

func TestClient_Do_Bearer_Auth_Cached_400Denied_RequestBody(t *testing.T) {
	const deniedBody = `{"errors":[{"code":"DENIED","message":"Your Authorization Token is invalid."}]}`
	const payload = "manifest-payload-bytes"

	t.Run("rewindable PUT body succeeds", func(t *testing.T) {
		const freshToken = "fresh_token"
		var requestCount atomic.Int64
		var service string
		scope := "repository:test:pull,push"

		as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, `{"token":%q}`, freshToken)
		}))
		defer as.Close()

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCount.Add(1)
			bodyBytes, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("failed to read request body: %v", err)
			}
			if string(bodyBytes) != payload {
				t.Errorf("request body = %q, want %q", string(bodyBytes), payload)
			}
			auth := r.Header.Get("Authorization")
			if auth == "" {
				w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL, service, scope))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if auth != "Bearer "+freshToken {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(deniedBody))
				return
			}
			w.WriteHeader(http.StatusCreated)
		}))
		defer ts.Close()
		uri, err := url.Parse(ts.URL)
		if err != nil {
			t.Fatalf("invalid test http server: %v", err)
		}
		service = uri.Host

		cache := NewCache()
		ctx := withScopesForHost(context.Background(), uri.Host, scope)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL+"/v2/test/manifests/latest", strings.NewReader(payload))
		if err != nil {
			t.Fatalf("failed to create test request: %v", err)
		}
		res := requestResource(req)
		if _, err := cache.Set(ctx, res.String(), SchemeBearer, scope, func(context.Context) (string, error) {
			return "stale_token", nil
		}); err != nil {
			t.Fatalf("cache.Set() error = %v", err)
		}

		client := &Client{Cache: cache}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Client.Do() error = %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusCreated)
		}
		if got := requestCount.Load(); got != 3 {
			t.Errorf("requestCount = %d, want 3", got)
		}
	})

	t.Run("non-rewindable PUT body returns original 400", func(t *testing.T) {
		var requestCount atomic.Int64
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCount.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(deniedBody))
		}))
		defer ts.Close()
		uri, err := url.Parse(ts.URL)
		if err != nil {
			t.Fatalf("invalid test http server: %v", err)
		}

		cache := NewCache()
		scope := "repository:test:pull,push"
		ctx := withScopesForHost(context.Background(), uri.Host, scope)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL+"/v2/test/manifests/latest", io.NopCloser(strings.NewReader(payload)))
		if err != nil {
			t.Fatalf("failed to create test request: %v", err)
		}
		res := requestResource(req)
		if _, err := cache.Set(ctx, res.String(), SchemeBearer, scope, func(context.Context) (string, error) {
			return "stale_token", nil
		}); err != nil {
			t.Fatalf("cache.Set() error = %v", err)
		}

		client := &Client{Cache: cache}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Client.Do() error = %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusBadRequest)
		}
		gotBody, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll(resp.Body) error = %v", err)
		}
		if string(gotBody) != deniedBody {
			t.Errorf("resp.Body = %q, want %q", string(gotBody), deniedBody)
		}
		if got := requestCount.Load(); got != 1 {
			t.Errorf("requestCount = %d, want 1", got)
		}
	})
}

func TestClient_Do_Bearer_Auth_Cached_400Denied_CrossOriginRedirectGuard(t *testing.T) {
	const deniedBody = `{"errors":[{"code":"DENIED","message":"Your Authorization Token is invalid."}]}`
	var authCalls atomic.Int64

	evilAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCalls.Add(1)
		_, _ = fmt.Fprintf(w, `{"token":"evil_token"}`)
	}))
	defer evilAuth.Close()

	evilRegistry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", evilAuth.URL, "evil", "repository:test:pull"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer evilRegistry.Close()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(deniedBody))
			return
		}
		// Unauthenticated retry redirects to a different origin that challenges with 401.
		http.Redirect(w, r, evilRegistry.URL+"/v2/test/manifests/latest", http.StatusFound)
	}))
	defer ts.Close()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	cache := NewCache()
	scope := "repository:test:pull"
	ctx := withScopesForHost(context.Background(), uri.Host, scope)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v2/test/manifests/latest", nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	res := requestResource(req)
	if _, err := cache.Set(ctx, res.String(), SchemeBearer, scope, func(context.Context) (string, error) {
		return "stale_token", nil
	}); err != nil {
		t.Fatalf("cache.Set() error = %v", err)
	}

	client := &Client{
		Cache: cache,
		CredentialFunc: credentials.StaticCredentialFunc(uri.Host, credentials.Credential{
			Username: "user",
			Password: "password",
		}),
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Client.Do() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusUnauthorized)
	}
	if got := authCalls.Load(); got != 0 {
		t.Errorf("authCalls = %d, want 0 (cross-origin redirect challenge must not be answered)", got)
	}
}
