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
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// curveServer starts a TLS server that records the key exchanges offered in
// each ClientHello it receives.
func curveServer(t *testing.T) (*httptest.Server, func() [][]tls.CurveID) {
	t.Helper()
	var mu sync.Mutex
	var offers [][]tls.CurveID
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			defer mu.Unlock()
			offers = append(offers, slices.Clone(hello.SupportedCurves))
			return nil, nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, func() [][]tls.CurveID {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(offers)
	}
}

// getV2 sends one request through a client built for curves.
func getV2(t *testing.T, builder *ClientBuilder, srv *httptest.Server, curves []tls.CurveID) {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: u.Host, Repository: "test/repo"},
		Transport: properties.Transport{CurvePreferences: curves},
	})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/v2/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /v2/ error = %v", err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

// sameCurves compares key exchange lists as sets: crypto/tls ignores the
// order of CurvePreferences.
func sameCurves(a, b []tls.CurveID) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

func TestClientBuilder_CurvePreferences(t *testing.T) {
	srv, offers := curveServer(t)
	builder := NewClientBuilder()
	// Trusts the test server's certificate and sets no key exchanges.
	builder.BaseTransport = srv.Client().Transport

	p384 := []tls.CurveID{tls.CurveP384}
	getV2(t, builder, srv, p384)
	got := offers()
	if len(got) != 1 || !sameCurves(got[0], p384) {
		t.Fatalf("offered key exchanges = %v, want %v", got, p384)
	}

	// Different key exchanges need their own connection pool. Sharing one
	// would reuse the open connection, and its handshake, from above.
	x25519 := []tls.CurveID{tls.X25519, tls.CurveP256}
	getV2(t, builder, srv, x25519)
	got = offers()
	if len(got) != 2 || !sameCurves(got[1], x25519) {
		t.Fatalf("offered key exchanges = %v, want %v after %v", got, x25519, p384)
	}
}

func TestNewTransportCacheKey_curvePreferencesOrder(t *testing.T) {
	a := newTransportCacheKey(properties.Transport{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}}, "")
	b := newTransportCacheKey(properties.Transport{CurvePreferences: []tls.CurveID{tls.CurveP256, tls.X25519}}, "")
	if a != b {
		t.Errorf("the same key exchanges in another order give another cache key: %+v, %+v", a, b)
	}
}

func TestNewTransportCacheKey_curvePreferencesDuplicates(t *testing.T) {
	a := newTransportCacheKey(properties.Transport{CurvePreferences: []tls.CurveID{tls.X25519, tls.X25519, tls.CurveP256}}, "")
	b := newTransportCacheKey(properties.Transport{CurvePreferences: []tls.CurveID{tls.CurveP256, tls.X25519}}, "")
	if a != b {
		t.Errorf("a duplicate key exchange gives another cache key: %+v, %+v", a, b)
	}
}

func TestClientBuilder_Build_CurvePreferencesNeedATLSTransport(t *testing.T) {
	props := &properties.Registry{
		Reference: properties.Reference{Registry: "registry.example", Repository: "test/repo"},
		Transport: properties.Transport{CurvePreferences: []tls.CurveID{tls.CurveP384}},
	}
	dialTLS := http.DefaultTransport.(*http.Transport).Clone()
	dialTLS.DialTLSContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("unused") }
	legacyDialTLS := http.DefaultTransport.(*http.Transport).Clone()
	legacyDialTLS.DialTLS = func(string, string) (net.Conn, error) { return nil, errors.New("unused") }

	for name, base := range map[string]http.RoundTripper{
		"not an *http.Transport": roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unused") }),
		"DialTLSContext set":     dialTLS,
		"DialTLS set":            legacyDialTLS,
	} {
		t.Run(name, func(t *testing.T) {
			builder := NewClientBuilder()
			builder.BaseTransport = base
			if _, err := builder.Build(props); err == nil || !strings.Contains(err.Error(), "CurvePreferences") {
				t.Fatalf("Build() error = %v, want an error about CurvePreferences", err)
			}

			// Other TLS settings on the same base still build as before.
			plain := *props
			plain.Transport = properties.Transport{Insecure: true}
			if _, err := builder.Build(&plain); err != nil {
				t.Fatalf("Build() without CurvePreferences error = %v", err)
			}
		})
	}
}

func TestClientBuilder_buildTLSConfig_copiesCurvePreferences(t *testing.T) {
	curves := []tls.CurveID{tls.CurveP384}
	cfg, err := NewClientBuilder().buildTLSConfig(properties.Transport{CurvePreferences: curves})
	if err != nil {
		t.Fatalf("buildTLSConfig() error = %v", err)
	}
	curves[0] = tls.X25519
	if want := []tls.CurveID{tls.CurveP384}; !slices.Equal(cfg.CurvePreferences, want) {
		t.Errorf("CurvePreferences = %v, want %v", cfg.CurvePreferences, want)
	}
}

func TestOverlayTLSConfig_curvePreferences(t *testing.T) {
	baseCurves := []tls.CurveID{tls.CurveP384}
	base := &http.Transport{TLSClientConfig: &tls.Config{CurvePreferences: baseCurves}}

	if got := overlayTLSConfig(base, &tls.Config{}).CurvePreferences; !slices.Equal(got, baseCurves) {
		t.Errorf("without CurvePreferences: got %v, want the base transport's %v", got, baseCurves)
	}
	want := []tls.CurveID{tls.X25519}
	if got := overlayTLSConfig(base, &tls.Config{CurvePreferences: want}).CurvePreferences; !slices.Equal(got, want) {
		t.Errorf("with CurvePreferences: got %v, want %v", got, want)
	}
}
