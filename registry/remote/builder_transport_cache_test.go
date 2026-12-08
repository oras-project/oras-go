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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/oras-project/oras-go/v3/registry/remote/retry"
)

func TestClientBuilder_reusesConnection(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	builder := NewClientBuilder()
	props := &properties.Registry{
		Reference: properties.Reference{Registry: u.Host, Repository: "test/repo"},
		Transport: properties.Transport{Insecure: true},
	}

	var pool *http.Transport
	for i := 0; i < 2; i++ {
		repo, err := builder.NewRepository(props)
		if err != nil {
			t.Fatal(err)
		}
		client := repo.Registry.Client.(*auth.Client)
		reused := false
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v2/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		}))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		got := connectionPool(client.Client.Transport)
		if got == nil {
			t.Fatal("connection pool not found")
		}
		if i == 0 {
			if reused {
				t.Fatal("first request reused a connection")
			}
			pool = got
			continue
		}
		if !reused {
			t.Fatal("second request did not reuse the connection")
		}
		if got != pool {
			t.Fatal("second repository built a new connection pool")
		}
	}
}

func TestClientBuilder_noTLSSettingsUsesBaseTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	builder := NewClientBuilder()
	builder.BaseTransport = base
	props := &properties.Registry{
		Reference: properties.Reference{Registry: u.Host, Repository: "test/repo"},
		Transport: properties.Transport{PlainHTTP: true},
	}

	var uploads *http.Transport
	for i := 0; i < 2; i++ {
		repo, err := builder.NewRepository(props)
		if err != nil {
			t.Fatal(err)
		}
		client := repo.Registry.Client.(*auth.Client)
		if got := connectionPool(client.Client.Transport); got != base {
			t.Fatalf("connection pool = %p, want the base transport", got)
		}
		upload := uploadConnectionPool(client.Client.Transport)
		if upload == nil || upload == base {
			t.Fatal("HTTP/1.1 upload transport was not split from the base transport")
		}
		reused := false
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v2/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		}))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if i == 0 {
			uploads = upload
			if reused {
				t.Fatal("first request reused a connection")
			}
			continue
		}
		if upload != uploads {
			t.Fatal("HTTP/1.1 upload transport was cloned again")
		}
		if !reused {
			t.Fatal("second request did not reuse the connection")
		}
	}
}

func TestClientBuilder_replacingBaseTransportDropsCache(t *testing.T) {
	props := &properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
		Transport: properties.Transport{Insecure: true},
	}
	builder := NewClientBuilder()
	base1 := http.DefaultTransport.(*http.Transport).Clone()
	base2 := http.DefaultTransport.(*http.Transport).Clone()
	builder.BaseTransport = base1

	first, err := builder.Build(props)
	if err != nil {
		t.Fatal(err)
	}
	builder.BaseTransport = base2
	second, err := builder.Build(props)
	if err != nil {
		t.Fatal(err)
	}
	if connectionPool(first.Client.Transport) == connectionPool(second.Client.Transport) {
		t.Fatal("replacing BaseTransport reused the previous connection pool")
	}
	third, err := builder.Build(props)
	if err != nil {
		t.Fatal(err)
	}
	if connectionPool(third.Client.Transport) != connectionPool(second.Client.Transport) {
		t.Fatal("builds with the same BaseTransport did not share a connection pool")
	}
}

func TestClientBuilder_cachedTransportConcurrent(t *testing.T) {
	props := &properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
		Transport: properties.Transport{Insecure: true},
	}
	builder := NewClientBuilder()
	var wg sync.WaitGroup
	pools := make([]*http.Transport, 8)
	errCh := make(chan error, len(pools))
	for i := range pools {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client, err := builder.Build(props)
			if err != nil {
				errCh <- err
				return
			}
			pools[i] = connectionPool(client.Client.Transport)
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if pools[0] == nil {
		t.Fatal("connection pool not found")
	}
	for i, pool := range pools[1:] {
		if pool != pools[0] {
			t.Fatalf("client %d built a new connection pool", i+1)
		}
	}
}

func TestClientBuilder_replacingFuncBaseTransportUsesTheNewOne(t *testing.T) {
	props := &properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
	}
	newTransport := func(hits *int) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			*hits++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})
	}
	var firstHits, secondHits int
	builder := NewClientBuilder()
	builder.BaseTransport = newTransport(&firstHits)
	first, err := builder.Build(props)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := first.Do(mustRequest(t, "https://example.com/v2/"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	builder.BaseTransport = newTransport(&secondHits)
	second, err := builder.Build(props)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = second.Do(mustRequest(t, "https://example.com/v2/"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if firstHits != 1 || secondHits != 1 {
		t.Fatalf("transport hits = %d then %d, want 1 then 1", firstHits, secondHits)
	}
}

func TestClientBuilder_reusedClientCertStaysOnRegistry(t *testing.T) {
	var gotCerts int
	other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			gotCerts = len(r.TLS.PeerCertificates)
		}
		w.WriteHeader(http.StatusOK)
	}))
	other.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	other.StartTLS()
	t.Cleanup(other.Close)

	var registryCerts int
	registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			registryCerts = len(r.TLS.PeerCertificates)
		}
		http.Redirect(w, r, other.URL+"/blob", http.StatusTemporaryRedirect)
	}))
	registry.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	registry.StartTLS()
	t.Cleanup(registry.Close)

	certPath, keyPath := writeTestClientCert(t)
	props := &properties.Registry{
		Reference: properties.Reference{
			Registry:   registry.Listener.Addr().String(),
			Repository: "test",
		},
		Transport: properties.Transport{
			Insecure: true,
			Cert:     certPath,
			Key:      keyPath,
		},
	}
	builder := NewClientBuilder()
	var registryPool *http.Transport
	for i := 0; i < 2; i++ {
		repo, err := builder.NewRepository(props)
		if err != nil {
			t.Fatal(err)
		}
		client := repo.Registry.Client.(*auth.Client)
		scoped, ok := client.Client.Transport.(*originScopedTransport)
		if !ok {
			t.Fatalf("transport is %T, want *originScopedTransport", client.Client.Transport)
		}
		if connectionPool(scoped.registry) == connectionPool(scoped.other) {
			t.Fatal("redirect transport shares the registry client-certificate pool")
		}
		resp, err := client.Do(mustRequest(t, registry.URL+"/v2/test/blobs/sha256:0"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		pool := connectionPool(scoped.registry)
		if i == 0 {
			registryPool = pool
			continue
		}
		if pool != registryPool {
			t.Fatal("second repository did not share the registry connection pool")
		}
	}
	if registryCerts != 1 {
		t.Errorf("registry received %d client certificate(s), want 1", registryCerts)
	}
	if gotCerts != 0 {
		t.Errorf("cross-origin redirect target received %d client certificate(s), want none", gotCerts)
	}
}

func TestClientBuilder_fallbackClearsBaseClientCertificate(t *testing.T) {
	var gotCerts int
	other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			gotCerts = len(r.TLS.PeerCertificates)
		}
		w.WriteHeader(http.StatusOK)
	}))
	other.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	other.StartTLS()
	t.Cleanup(other.Close)

	var registryCerts int
	registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			registryCerts = len(r.TLS.PeerCertificates)
		}
		http.Redirect(w, r, other.URL+"/blob", http.StatusTemporaryRedirect)
	}))
	registry.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	registry.StartTLS()
	t.Cleanup(registry.Close)

	roots := x509.NewCertPool()
	roots.AddCert(registry.Certificate())
	roots.AddCert(other.Certificate())
	callbackPath, callbackKeyPath := writeTestClientCert(t)
	callbackCert, err := tls.LoadX509KeyPair(callbackPath, callbackKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = &tls.Config{
		RootCAs: roots,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &callbackCert, nil
		},
	}
	certPath, keyPath := writeTestClientCert(t)
	builder := NewClientBuilder()
	builder.BaseTransport = base
	props := &properties.Registry{
		Reference: properties.Reference{
			Registry:   registry.Listener.Addr().String(),
			Repository: "test",
		},
		Transport: properties.Transport{
			Cert: certPath,
			Key:  keyPath,
		},
	}
	repo, err := builder.NewRepository(props)
	if err != nil {
		t.Fatal(err)
	}
	client := repo.Registry.Client.(*auth.Client)
	scoped, ok := client.Client.Transport.(*originScopedTransport)
	if !ok {
		t.Fatalf("transport is %T, want *originScopedTransport", client.Client.Transport)
	}
	fallback := connectionPool(scoped.other)
	if fallback == nil || fallback == base {
		t.Fatal("fallback reused BaseTransport instead of overlaying TLS")
	}
	if fallback.TLSClientConfig == nil || fallback.TLSClientConfig.GetClientCertificate != nil {
		t.Fatal("fallback did not clear GetClientCertificate")
	}
	resp, err := client.Do(mustRequest(t, registry.URL+"/v2/test/blobs/sha256:0"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if registryCerts == 0 {
		t.Error("registry received no client certificate")
	}
	if gotCerts != 0 {
		t.Errorf("cross-origin redirect target received %d client certificate(s), want none", gotCerts)
	}
}

func TestClientBuilder_reusesUploadConnection(t *testing.T) {
	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/") && r.URL.Query().Has("digest") {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	builder := NewClientBuilder()
	builder.BaseTransport = http.DefaultTransport.(*http.Transport).Clone()
	props := &properties.Registry{
		Reference: properties.Reference{Registry: u.Host, Repository: "test"},
		Transport: properties.Transport{PlainHTTP: true},
	}
	for i := 0; i < 2; i++ {
		repo, err := builder.NewRepository(props)
		if err != nil {
			t.Fatal(err)
		}
		repo.SingleRequestPushThreshold = desc.Size
		reused := false
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		})
		if err := repo.Blobs().Push(ctx, desc, bytes.NewReader(blob)); err != nil {
			t.Fatal(err)
		}
		if i == 0 && reused {
			t.Fatal("first push reused a connection")
		}
		if i == 1 && !reused {
			t.Fatal("second push did not reuse the connection")
		}
	}
}

func TestClientBuilder_differentTLSSettingsDoNotShareTransport(t *testing.T) {
	builder := NewClientBuilder()
	builder.BaseTransport = http.DefaultTransport.(*http.Transport).Clone()
	insecure, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
		Transport: properties.Transport{Insecure: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	verified, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if connectionPool(insecure.Client.Transport) == connectionPool(verified.Client.Transport) {
		t.Fatal("Insecure and verified builds shared a connection pool")
	}

	ca1, _ := writeTestClientCert(t)
	ca2, _ := writeTestClientCert(t)
	firstCA, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
		Transport: properties.Transport{CACert: ca1},
	})
	if err != nil {
		t.Fatal(err)
	}
	secondCA, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
		Transport: properties.Transport{CACert: ca2},
	})
	if err != nil {
		t.Fatal(err)
	}
	again, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: "example.com", Repository: "test/repo"},
		Transport: properties.Transport{CACert: ca1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if connectionPool(firstCA.Client.Transport) == connectionPool(secondCA.Client.Transport) {
		t.Fatal("different CA certificates shared a connection pool")
	}
	if connectionPool(firstCA.Client.Transport) != connectionPool(again.Client.Transport) {
		t.Fatal("the same CA certificate did not share a connection pool")
	}
}

func mustRequest(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func Test_newTransportCacheKey(t *testing.T) {
	plain := newTransportCacheKey(properties.Transport{}, "")
	if got := newTransportCacheKey(properties.Transport{UploadHTTPVersion: "1.1"}, ""); got != plain {
		t.Fatalf("empty and 1.1 upload versions = %#v and %#v, want the same key", got, plain)
	}
	if got := newTransportCacheKey(properties.Transport{UploadHTTPVersion: "2"}, ""); got == plain {
		t.Fatal("HTTP/2 uploads shared a cache key with HTTP/1.1 uploads")
	}
	if got := newTransportCacheKey(properties.Transport{Insecure: true}, ""); got == plain {
		t.Fatal("Insecure shared a cache key with verified TLS")
	}
	withCert := newTransportCacheKey(properties.Transport{Cert: "cert.pem", Key: "key.pem"}, "example.com")
	if got := newTransportCacheKey(properties.Transport{Cert: "cert.pem"}, "example.com"); got == withCert {
		t.Fatal("a cert path without a key shared a cache key with a client certificate")
	}
	if got := newTransportCacheKey(properties.Transport{Cert: "cert.pem"}, "example.com"); got != newTransportCacheKey(properties.Transport{Cert: "cert.pem"}, "other.example") {
		t.Fatal("a cert path without a key changed the cache key for a different registry")
	}
	if got := newTransportCacheKey(properties.Transport{
		CACerts: []string{"a.pem", "b.pem"},
	}, ""); got == newTransportCacheKey(properties.Transport{CACerts: []string{"b.pem", "a.pem"}}, "") {
		t.Fatal("different CA path orders shared a cache key")
	}
	if got := newTransportCacheKey(properties.Transport{Cert: "cert.pem", Key: "key.pem"}, "example.com:443"); got != withCert {
		t.Fatal("example.com and example.com:443 did not share a client-certificate cache key")
	}
	if got := newTransportCacheKey(properties.Transport{Cert: "cert.pem", Key: "key.pem"}, "other.example"); got == withCert {
		t.Fatal("different registries shared a client-certificate cache key")
	}
	plainHTTP := newTransportCacheKey(properties.Transport{Cert: "cert.pem", Key: "key.pem", PlainHTTP: true}, "example.com")
	if plainHTTP == withCert {
		t.Fatal("a plain-HTTP registry shared a client-certificate cache key with HTTPS")
	}
	if plainHTTP.registry != "http://example.com:80" {
		t.Fatalf("plain-HTTP registry key = %q, want http://example.com:80", plainHTTP.registry)
	}
	docker := newTransportCacheKey(properties.Transport{Cert: "cert.pem", Key: "key.pem"}, properties.Reference{Registry: "docker.io"}.Host())
	canonical := newTransportCacheKey(properties.Transport{Cert: "cert.pem", Key: "key.pem"}, "registry-1.docker.io")
	if docker != canonical {
		t.Fatalf("docker.io key = %#v, want registry-1.docker.io key %#v", docker, canonical)
	}
}

func connectionPool(rt http.RoundTripper) *http.Transport {
	seen := map[http.RoundTripper]struct{}{}
	for rt != nil {
		if _, ok := seen[rt]; ok {
			return nil
		}
		seen[rt] = struct{}{}
		switch t := rt.(type) {
		case *retry.Transport:
			rt = t.Base
		case *LoggingTransport:
			rt = t.inner
		case *originScopedTransport:
			rt = t.registry
		case *uploadHTTPRouter:
			rt = t.other
		case *http.Transport:
			return t
		default:
			return nil
		}
	}
	return nil
}

func uploadConnectionPool(rt http.RoundTripper) *http.Transport {
	seen := map[http.RoundTripper]struct{}{}
	for rt != nil {
		if _, ok := seen[rt]; ok {
			return nil
		}
		seen[rt] = struct{}{}
		switch t := rt.(type) {
		case *retry.Transport:
			rt = t.Base
		case *LoggingTransport:
			rt = t.inner
		case *originScopedTransport:
			rt = t.registry
		case *uploadHTTPRouter:
			if ht, ok := t.http11.(*http.Transport); ok {
				return ht
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}
