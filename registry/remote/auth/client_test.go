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
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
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
		Credential: func(context.Context, string) (Credential, error) {
			return Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				AccessToken: accessToken,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := WithScopes(context.Background(), scope)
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
		Credential: StaticCredential(uri1.Host, Credential{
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
		Credential: StaticCredential(uri2.Host, Credential{
			AccessToken: accessToken2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = WithScopesForHost(ctx, uri1.Host, scope1)
	ctx = WithScopesForHost(ctx, uri2.Host, scope2)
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
	client1.Credential = StaticCredential(uri1.Host, Credential{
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
	client2.Credential = StaticCredential(uri2.Host, Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				Username: username,
				Password: password,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := WithScopes(context.Background(), scopes...)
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
		Credential: StaticCredential(uri1.Host, Credential{
			Username: username1,
			Password: password1,
		}),
		Cache: NewCache(),
	}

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
		Credential: StaticCredential(uri2.Host, Credential{
			Username: username2,
			Password: password2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = WithScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = WithScopesForHost(ctx, uri2.Host, scopes2...)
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
	client1.Credential = StaticCredential(uri1.Host, Credential{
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
	client2.Credential = StaticCredential(uri2.Host, Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				Username: username,
				Password: password,
			}, nil
		},
		ForceAttemptOAuth2: true,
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				Username: username,
				Password: password,
			}, nil
		},
		ForceAttemptOAuth2: true,
		Cache:              NewCache(),
	}

	// first request
	ctx := WithScopes(context.Background(), scopes...)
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
		Credential: StaticCredential(uri1.Host, Credential{
			Username: username1,
			Password: password1,
		}),
		ForceAttemptOAuth2: true,
		Cache:              NewCache(),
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
		Credential: StaticCredential(uri2.Host, Credential{
			Username: username2,
			Password: password2,
		}),
		ForceAttemptOAuth2: true,
		Cache:              NewCache(),
	}

	ctx := context.Background()
	ctx = WithScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = WithScopesForHost(ctx, uri2.Host, scopes2...)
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
	client1.Credential = StaticCredential(uri1.Host, Credential{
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
	client2.Credential = StaticCredential(uri2.Host, Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				RefreshToken: refreshToken,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := WithScopes(context.Background(), scopes...)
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
		Credential: StaticCredential(uri1.Host, Credential{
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
		Credential: StaticCredential(uri2.Host, Credential{
			RefreshToken: refreshToken2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = WithScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = WithScopesForHost(ctx, uri2.Host, scopes2...)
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
	client1.Credential = StaticCredential(uri1.Host, Credential{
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
	client2.Credential = StaticCredential(uri2.Host, Credential{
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				RefreshToken: refreshToken,
			}, nil
		},
		Cache: NewCache(),
	}

	// first request
	ctx := WithScopes(context.Background(), scopes...)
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
		Credential: StaticCredential(uri1.Host, Credential{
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
		Credential: StaticCredential(uri2.Host, Credential{
			RefreshToken: refreshToken2,
		}),
		Cache: NewCache(),
	}

	ctx := context.Background()
	ctx = WithScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = WithScopesForHost(ctx, uri2.Host, scopes2...)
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
		scopes := CleanScopes(append([]string{scope}, scopes...))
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				Username: username,
				Password: password,
			}, nil
		},
		ForceAttemptOAuth2: true,
		Cache:              NewCache(),
	}

	// first request
	ctx := WithScopes(context.Background(), scopes...)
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
		scopes := CleanScopes(append([]string{scope1}, scopes1...))
		scope := strings.Join(scopes, " ")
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
		Credential: StaticCredential(uri1.Host, Credential{
			Username: username1,
			Password: password1,
		}),
		ForceAttemptOAuth2: true,
		Cache:              NewCache(),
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
		scopes := CleanScopes(append([]string{scope2}, scopes2...))
		scope := strings.Join(scopes, " ")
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
		Credential: StaticCredential(uri2.Host, Credential{
			Username: username2,
			Password: password2,
		}),
		ForceAttemptOAuth2: true,
		Cache:              NewCache(),
	}

	ctx := context.Background()
	ctx = WithScopesForHost(ctx, uri1.Host, scopes1...)
	ctx = WithScopesForHost(ctx, uri2.Host, scopes2...)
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				Username: username,
				Password: "bad credential",
			}, nil
		},
	}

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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				Username: username,
				Password: "bad credential",
			}, nil
		},
	}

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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != uri.Host {
				err := fmt.Errorf("registry mismatch: got %v, want %v", reg, uri.Host)
				t.Error(err)
				return EmptyCredential, err
			}
			return Credential{
				Username: username,
				Password: password,
			}, nil
		},
		Cache: NewCache(),
	}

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
		cred     Credential
		want     Credential
	}{
		{
			name:     "Matched credential for regular registry",
			registry: "registry.example.com",
			target:   "registry.example.com",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Matched credential for docker.io",
			registry: "docker.io",
			target:   "registry-1.docker.io",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Mismatched credential for regular registry",
			registry: "registry.example.com",
			target:   "whatever.example.com",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: EmptyCredential,
		},
		{
			name:     "Mismatched credential for docker.io",
			registry: "docker.io",
			target:   "whatever.docker.io",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: EmptyCredential,
		},
		{
			name:     "Matched credential for mixed-case regular registry",
			registry: "Registry.Example.COM",
			target:   "registry.example.com",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Matched credential for regular registry against uppercase target",
			registry: "registry.example.com",
			target:   "REGISTRY.EXAMPLE.COM",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Matched credential for docker.io against uppercase target",
			registry: "docker.io",
			target:   "REGISTRY-1.DOCKER.IO",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Matched credential for uppercase DOCKER.IO against Reference.Host()",
			registry: "DOCKER.IO",
			target:   registry.Reference{Registry: "DOCKER.IO"}.Host(),
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: Credential{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:     "Port-qualified docker.io:443 does not match docker.io alias",
			registry: "docker.io:443",
			target:   "registry-1.docker.io",
			cred: Credential{
				Username: "username",
				Password: "password",
			},
			want: EmptyCredential,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &Client{
				Credential: StaticCredential(tt.registry, tt.cred),
			}
			ctx := context.Background()
			got, err := client.Credential(ctx, tt.target)
			if err != nil {
				t.Fatal("Client.Credential() error =", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Client.Credential() = %v, want %v", got, tt.want)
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
		Credential: StaticCredential(hostAddress, Credential{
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
		Credential: StaticCredential(hostAddress, Credential{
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
		Credential: StaticCredential(hostAddress, Credential{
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
		Credential: StaticCredential(hostAddress, Credential{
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
		Credential: StaticCredential(hostAddress, Credential{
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
		Credential: StaticCredential(hostAddress, Credential{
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
		Credential: func(ctx context.Context, registry string) (Credential, error) {
			return EmptyCredential, nil
		},
	}
	_, err := c.fetchBasicAuth(context.Background(), "")
	if err != ErrBasicCredentialNotFound {
		t.Errorf("incorrect error: %v, expected %v", err, ErrBasicCredentialNotFound)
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
		// oauth2 selects the OAuth2 POST flow instead of the distribution GET.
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
			name:    "redirect to hostname resolving to CGNAT is rejected",
			target:  func(string) string { return "http://cgnat.test/latest/meta-data/" },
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
				"cgnat.test":    {"100.100.100.200"},
			}))
			hosts := map[string]string{
				"registry.test": registry.Listener.Addr().String(),
				"auth.test":     realm.Listener.Addr().String(),
				"auth2.test":    auth2.Listener.Addr().String(),
				"metadata.test": internal.Listener.Addr().String(),
				"cgnat.test":    internal.Listener.Addr().String(),
			}
			client := &Client{
				Client: &http.Client{
					Transport: &http.Transport{DialContext: hostDialer(t, hosts)},
				},
				Credential: StaticCredential("registry.test", Credential{
					Username: "test_user",
					Password: "test_password",
				}),
				ForceAttemptOAuth2: tt.oauth2,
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != originURL.Host {
				return EmptyCredential, fmt.Errorf("registry mismatch: got %v, want %v", reg, originURL.Host)
			}
			return Credential{Username: username, Password: password}, nil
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != originURL.Host {
				return EmptyCredential, fmt.Errorf("registry mismatch: got %v, want %v", reg, originURL.Host)
			}
			return Credential{Username: username, Password: password}, nil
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
		Credential: func(ctx context.Context, reg string) (Credential, error) {
			if reg != tsURL.Host {
				return EmptyCredential, fmt.Errorf("registry mismatch: got %v, want %v", reg, tsURL.Host)
			}
			return Credential{Username: username, Password: password}, nil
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
				Credential: func(ctx context.Context, reg string) (Credential, error) {
					return Credential{Username: username, Password: password}, nil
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

// TestClient_Do_Bearer_OAuth2_RealmRedirectBody verifies that a 307 or 308 from
// the token endpoint does not replay the credential-bearing OAuth2 form body to
// another origin, while a redirect within the same origin still succeeds.
// Reference: https://github.com/oras-project/oras-go/security/advisories/GHSA-xc97-9f2f-9hrx
func TestClient_Do_Bearer_OAuth2_RealmRedirectBody(t *testing.T) {
	const (
		username    = "test_user"
		password    = "test_password"
		accessToken = "test/access/token"
	)
	tests := []struct {
		name        string
		status      int
		crossOrigin bool
		wantErr     bool
	}{
		{"307 to other origin", http.StatusTemporaryRedirect, true, true},
		{"308 to other origin", http.StatusPermanentRedirect, true, true},
		{"307 within origin", http.StatusTemporaryRedirect, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPassword atomic.Value
			gotPassword.Store("")
			writeToken := func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Errorf("failed to parse form: %v", err)
				}
				gotPassword.Store(r.PostForm.Get("password"))
				if _, err := fmt.Fprintf(w, `{"access_token":%q}`, accessToken); err != nil {
					t.Errorf("failed to write response: %v", err)
				}
			}

			sink := httptest.NewServer(http.HandlerFunc(writeToken))
			defer sink.Close()

			var as *httptest.Server
			as = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					writeToken(w, r)
					return
				}
				target := as.URL + "/redirected"
				if tt.crossOrigin {
					target = sink.URL + "/redirected"
				}
				http.Redirect(w, r, target, tt.status)
			}))
			defer as.Close()

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer "+accessToken {
					w.WriteHeader(http.StatusOK)
					return
				}
				challenge := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", as.URL+"/token", "test_service", "repository:test:pull")
				w.Header().Set("Www-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer ts.Close()

			client := &Client{
				Credential: func(ctx context.Context, reg string) (Credential, error) {
					return Credential{Username: username, Password: password}, nil
				},
				ForceAttemptOAuth2: true,
			}
			req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			resp, err := client.Do(req)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Client.Do() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if got := gotPassword.Load().(string); got != "" {
					t.Errorf("token request body replayed to another origin: password %q", got)
				}
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("Client.Do() = %v, want %v", resp.StatusCode, http.StatusOK)
			}
			if got := gotPassword.Load().(string); got != password {
				t.Errorf("same-origin redirect target got password %q, want %q", got, password)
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
			if got := sameHTTPOrigin(a, b); got != tt.want {
				t.Errorf("sameHTTPOrigin(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}
