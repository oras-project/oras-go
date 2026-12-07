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
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

func Test_dialMatchesRegistry(t *testing.T) {
	docker := properties.Reference{Registry: "docker.io"}.Host()
	tests := []struct {
		name    string
		address string
		host    string
		plain   bool
		want    bool
	}{
		{name: "docker hub canonical port", address: "registry-1.docker.io:443", host: docker, want: true},
		{name: "default https port", address: "example.com:443", host: "example.com", want: true},
		{name: "explicit https port", address: "example.com:443", host: "example.com:443", want: true},
		{name: "non-default port", address: "example.com:5000", host: "example.com:5000", want: true},
		{name: "port mismatch", address: "example.com:443", host: "example.com:5000", want: false},
		{name: "ipv6", address: "[::1]:443", host: "[::1]", want: true},
		{name: "ipv6 equivalent spelling", address: "[::1]:443", host: "[0:0:0:0:0:0:0:1]", want: true},
		{name: "ipv4", address: "127.0.0.1:443", host: "127.0.0.1", want: true},
		{name: "proxy is a different host", address: "proxy.example:443", host: "registry.example", want: false},
		{name: "plain HTTP registry", address: "registry.example:443", host: "registry.example", plain: true, want: false},
		{name: "empty registry", address: "example.com:443", host: "", want: false},
		{name: "host case", address: "Example.COM:443", host: "example.com", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := dialMatchesRegistry(tt.address, tt.host, tt.plain); got != tt.want {
				t.Fatalf("dialMatchesRegistry(%q, %q, %v) = %v, want %v", tt.address, tt.host, tt.plain, got, tt.want)
			}
		})
	}
}

// TestClientBuilder_clientCertNotSentToHTTPSProxy checks that a registry
// client certificate is presented to the registry and not to an HTTPS proxy,
// including when the registry is plain HTTP and when the proxy offers HTTP/2.
func TestClientBuilder_clientCertNotSentToHTTPSProxy(t *testing.T) {
	var hops proxyHops
	proxy := newRecordingHTTPSProxy(t, &hops)

	registryCerts := make(chan int, 1)
	registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := 0
		if r.TLS != nil {
			n = len(r.TLS.PeerCertificates)
		}
		registryCerts <- n
		w.WriteHeader(http.StatusNoContent)
	}))
	registry.EnableHTTP2 = true
	registry.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	registry.StartTLS()
	t.Cleanup(registry.Close)

	caPath := writeCACerts(t, proxy.Certificate(), registry.Certificate())
	certPath, keyPath := writeTestClientCert(t)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		registry  string
		plainHTTP bool
		rawURL    string
		wantHTTP2 bool
	}{
		{
			name:      "HTTPS registry",
			registry:  registry.Listener.Addr().String(),
			rawURL:    registry.URL + "/v2/",
			wantHTTP2: true,
		},
		{
			name:      "plain HTTP registry",
			registry:  "registry.example",
			plainHTTP: true,
			rawURL:    "http://registry.example/v2/",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hops.reset()
			// TestMain replaces http.DefaultTransport with one that does not
			// attempt HTTP/2. Opt in here so the tunneled registry can negotiate it.
			base := http.DefaultTransport.(*http.Transport).Clone()
			base.ForceAttemptHTTP2 = true
			base.Proxy = http.ProxyURL(proxyURL)
			builder := NewClientBuilder()
			builder.BaseTransport = base
			client, err := builder.Build(&properties.Registry{
				Reference: properties.Reference{Registry: tt.registry, Repository: "test"},
				Transport: properties.Transport{
					CACert:    caPath,
					Cert:      certPath,
					Key:       keyPath,
					PlainHTTP: tt.plainHTTP,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if pool := connectionPool(client.Client.Transport); pool != nil {
					pool.CloseIdleConnections()
				}
			})

			resp, err := client.Do(mustRequest(t, tt.rawURL))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("status = %s, want 204", resp.Status)
			}
			seen := hops.snapshot()
			if len(seen) == 0 {
				t.Fatal("HTTPS proxy received no request")
			}
			for _, hop := range seen {
				if hop.certs != 0 {
					t.Fatalf("registry client certificate was sent to the HTTPS proxy (%s %s, %d certificate(s))", hop.method, hop.proto, hop.certs)
				}
				if hop.proto != "HTTP/1.1" {
					t.Fatalf("proxy hop protocol = %s, want HTTP/1.1", hop.proto)
				}
			}
			if tt.plainHTTP {
				return
			}
			select {
			case got := <-registryCerts:
				if got != 1 {
					t.Fatalf("registry received %d client certificate(s), want 1", got)
				}
			default:
				t.Fatal("registry did not receive its client certificate through the HTTPS proxy")
			}
			if tt.wantHTTP2 && resp.Proto != "HTTP/2.0" {
				t.Fatalf("registry protocol = %s, want HTTP/2.0", resp.Proto)
			}
		})
	}
}

func TestClientBuilder_clientCertPoolIsPerRegistry(t *testing.T) {
	newRegistry := func() *httptest.Server {
		t.Helper()
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
				http.Error(w, "missing client certificate", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	first := newRegistry()
	second := newRegistry()
	certPath, keyPath := writeTestClientCert(t)
	builder := NewClientBuilder()
	build := func(registry string) *auth.Client {
		t.Helper()
		client, err := builder.Build(&properties.Registry{
			Reference: properties.Reference{Registry: registry, Repository: "test"},
			Transport: properties.Transport{
				Insecure: true,
				Cert:     certPath,
				Key:      keyPath,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	primary := build(first.Listener.Addr().String())
	again := build(first.Listener.Addr().String())
	other := build(second.Listener.Addr().String())
	if connectionPool(primary.Client.Transport) != connectionPool(again.Client.Transport) {
		t.Fatal("the same registry did not share a client-certificate pool")
	}
	if connectionPool(primary.Client.Transport) == connectionPool(other.Client.Transport) {
		t.Fatal("different registries shared a client-certificate pool")
	}
	for _, tc := range []struct {
		name   string
		client *auth.Client
		rawURL string
	}{
		{name: "first", client: primary, rawURL: first.URL + "/v2/"},
		{name: "second", client: other, rawURL: second.URL + "/v2/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := tc.client.Do(mustRequest(t, tc.rawURL))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("status = %s, want 204", resp.Status)
			}
		})
	}
}

func TestClientBuilder_preservesCallerDialTLSContext(t *testing.T) {
	registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	registry.StartTLS()
	t.Cleanup(registry.Close)

	var dials int
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dials++
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		tlsConn := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	certPath, keyPath := writeTestClientCert(t)
	builder := NewClientBuilder()
	builder.BaseTransport = base
	client, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: registry.Listener.Addr().String(), Repository: "test"},
		Transport: properties.Transport{
			Insecure: true,
			Cert:     certPath,
			Key:      keyPath,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(mustRequest(t, registry.URL+"/v2/"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if dials == 0 {
		t.Fatal("ClientBuilder replaced BaseTransport.DialTLSContext")
	}
}

type proxyHop struct {
	certs  int
	proto  string
	method string
}

type proxyHops struct {
	mu   sync.Mutex
	hops []proxyHop
}

func (h *proxyHops) add(r *http.Request) {
	certs := 0
	if r.TLS != nil {
		certs = len(r.TLS.PeerCertificates)
	}
	h.mu.Lock()
	h.hops = append(h.hops, proxyHop{certs: certs, proto: r.Proto, method: r.Method})
	h.mu.Unlock()
}

func (h *proxyHops) reset() {
	h.mu.Lock()
	h.hops = nil
	h.mu.Unlock()
}

func (h *proxyHops) snapshot() []proxyHop {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]proxyHop, len(h.hops))
	copy(out, h.hops)
	return out
}

// newRecordingHTTPSProxy is an HTTPS CONNECT proxy that offers HTTP/2 and
// requests a client certificate. It records each hop's protocol and whether
// a certificate was presented.
func newRecordingHTTPSProxy(t *testing.T, hops *proxyHops) *httptest.Server {
	t.Helper()
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops.add(r)
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			upstream.Close()
			http.Error(w, "proxy does not support hijacking", http.StatusInternalServerError)
			return
		}
		downstream, rw, err := hijacker.Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			downstream.Close()
			upstream.Close()
			return
		}
		if err := rw.Flush(); err != nil {
			downstream.Close()
			upstream.Close()
			return
		}
		go func() {
			defer downstream.Close()
			defer upstream.Close()
			_, _ = io.Copy(downstream, upstream)
		}()
		go func() {
			defer downstream.Close()
			defer upstream.Close()
			_, _ = io.Copy(upstream, downstream)
		}()
	}))
	// Advertise both protocols. The proxy hop must stay HTTP/1.1 so CONNECT
	// is a proxy request; selecting h2 here would fail the tunnel.
	proxy.EnableHTTP2 = true
	proxy.TLS = &tls.Config{
		ClientAuth: tls.RequestClientCert,
		NextProtos: []string{"h2", "http/1.1"},
	}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)
	return proxy
}

func writeCACerts(t *testing.T, certs ...*x509.Certificate) string {
	t.Helper()
	var buf []byte
	for _, cert := range certs {
		if cert == nil {
			t.Fatal("nil CA certificate")
		}
		buf = append(buf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
