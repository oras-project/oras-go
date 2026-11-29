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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/oras-project/oras-go/v3/registry/remote/retry"
)

type protoRec struct {
	Method string
	Proto  string
	Path   string
	Digest bool
	Length int64
	Certs  int
}

type protoLog struct {
	mu   sync.Mutex
	recs []protoRec
}

func (l *protoLog) record(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	certs := 0
	if r.TLS != nil {
		certs = len(r.TLS.PeerCertificates)
	}
	l.recs = append(l.recs, protoRec{
		Method: r.Method,
		Proto:  r.Proto,
		Path:   r.URL.Path,
		Digest: r.URL.Query().Has("digest") && r.Method == http.MethodPost,
		Length: r.ContentLength,
		Certs:  certs,
	})
}

func (l *protoLog) lastCerts(match func(protoRec) bool) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.recs) - 1; i >= 0; i-- {
		if match(l.recs[i]) {
			return l.recs[i].Certs
		}
	}
	return -1
}

func (l *protoLog) protos(match func(protoRec) bool) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, rec := range l.recs {
		if match(rec) {
			out = append(out, rec.Proto)
		}
	}
	return out
}

func requireProtos(t *testing.T, got []string, want string) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("no matching requests, want proto %s", want)
	}
	for _, p := range got {
		if p != want {
			t.Fatalf("proto = %v, want all %s", got, want)
		}
	}
}

func enableHTTP2Client(t *testing.T) {
	t.Helper()
	t.Setenv("GODEBUG", "http2client=1,http2server=1")
}

func startHTTP2Server(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	enableHTTP2Client(t)
	ts := httptest.NewUnstartedServer(h)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

// newHTTP2CapableTransport is an *http.Transport that will negotiate HTTP/2.
// Tests in this package cannot rely on http.DefaultTransport for that, because
// TestMain replaces it. The nil BaseTransport case is covered in
// registry/remote/config.
func newHTTP2CapableTransport() *http.Transport {
	return &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{NextProtos: []string{"h2", "http/1.1"}},
	}
}

func newUploadHTTPRepo(t *testing.T, ts *httptest.Server, version string, setup func(*ClientBuilder, *properties.Registry)) *Repository {
	t.Helper()
	host := strings.TrimPrefix(ts.URL, "https://")
	props := &properties.Registry{
		Reference: properties.Reference{Registry: host, Repository: "test"},
		Transport: properties.Transport{Insecure: true, UploadHTTPVersion: version},
	}
	builder := NewClientBuilder()
	builder.BaseTransport = newHTTP2CapableTransport()
	if setup != nil {
		setup(builder, props)
	}
	repo, err := builder.NewRepository(props)
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	return repo
}

const uploadSessionPath = "/v2/test/blobs/uploads/session"

func blobUploadHandler(log *protoLog, blob []byte, desc ocispec.Descriptor, patchFails *atomic.Int32, failPatches int) http.Handler {
	if patchFails == nil {
		patchFails = new(atomic.Int32)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		switch {
		case r.URL.Path == "/v2/" && r.Method == http.MethodGet:
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/v2/test/blobs/") && !strings.Contains(r.URL.Path, "/uploads/") && r.Method == http.MethodHead:
			w.Header().Set("Content-Length", strconv.FormatInt(desc.Size, 10))
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, "/v2/test/blobs/") && !strings.Contains(r.URL.Path, "/uploads/") && r.Method == http.MethodGet:
			w.Header().Set("Content-Length", strconv.FormatInt(desc.Size, 10))
			_, _ = w.Write(blob)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/") && r.URL.Query().Has("digest"):
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			w.Header().Set("Location", uploadSessionPath)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPatch && r.URL.Path == uploadSessionPath:
			_, _ = io.Copy(io.Discard, r.Body)
			if int(patchFails.Add(1)) <= failPatches {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Location", uploadSessionPath)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && r.URL.Path == uploadSessionPath:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/"):
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func exerciseUploadHTTPRequests(t *testing.T, repo *Repository, blob []byte, desc ocispec.Descriptor) {
	t.Helper()
	manifest := []byte(`{"schemaVersion":2}`)
	manifestDesc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}
	if err := repo.Registry.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if ok, err := repo.Blobs().Exists(context.Background(), desc); err != nil || !ok {
		t.Fatalf("Exists() = %v, %v, want true", ok, err)
	}
	rc, err := repo.Blobs().Fetch(context.Background(), desc)
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	_, _ = io.Copy(io.Discard, rc)
	rc.Close()

	repo.SingleRequestPushThreshold = desc.Size
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("single-request Push() error = %v", err)
	}

	repo.SingleRequestPushThreshold = 0
	repo.MaxChunkSize = 0
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("monolithic Push() error = %v", err)
	}

	repo.MaxChunkSize = 4
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("chunked Push() error = %v", err)
	}

	if err := repo.Manifests().Push(context.Background(), manifestDesc, bytes.NewReader(manifest)); err != nil {
		t.Fatalf("Manifests().Push() error = %v", err)
	}
}

func assertUploadHTTPProtos(t *testing.T, log *protoLog, bodyProto string) {
	t.Helper()
	requireProtos(t, log.protos(func(r protoRec) bool { return r.Digest }), bodyProto)
	requireProtos(t, log.protos(func(r protoRec) bool {
		return r.Method == http.MethodPut && r.Path == uploadSessionPath && r.Length > 0
	}), bodyProto)
	requireProtos(t, log.protos(func(r protoRec) bool { return r.Method == http.MethodPatch }), bodyProto)
	requireProtos(t, log.protos(func(r protoRec) bool {
		return r.Method == http.MethodPut && r.Path == uploadSessionPath && r.Length == 0
	}), "HTTP/2.0")
	requireProtos(t, log.protos(func(r protoRec) bool {
		return r.Method == http.MethodPost && r.Path != "" && !r.Digest
	}), "HTTP/2.0")
	requireProtos(t, log.protos(func(r protoRec) bool { return r.Method == http.MethodHead }), "HTTP/2.0")
	requireProtos(t, log.protos(func(r protoRec) bool {
		return r.Method == http.MethodGet && r.Path == "/v2/"
	}), "HTTP/2.0")
	requireProtos(t, log.protos(func(r protoRec) bool {
		return r.Method == http.MethodGet && strings.Contains(r.Path, "/blobs/")
	}), "HTTP/2.0")
	requireProtos(t, log.protos(func(r protoRec) bool {
		return r.Method == http.MethodPut && strings.Contains(r.Path, "/manifests/")
	}), "HTTP/2.0")
}

type immediateRetry struct {
	max int
}

func (p immediateRetry) Retry(attempt int, resp *http.Response, err error) (time.Duration, error) {
	if err != nil {
		return -1, err
	}
	if attempt < p.max && resp != nil && resp.StatusCode >= 500 {
		return 0, nil
	}
	return -1, nil
}

func Test_withUploadBody_cloneKeepsMarker(t *testing.T) {
	ctx := withUploadBody(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://example.com/upload", nil)
	if err != nil {
		t.Fatal(err)
	}
	retry := req.Clone(req.Context())
	if !isUploadBody(retry.Context()) {
		t.Fatal("Clone(req.Context()) dropped the upload-body marker")
	}
	dropped := req.Clone(context.Background())
	if isUploadBody(dropped.Context()) {
		t.Fatal("Clone(plain ctx) should not keep the upload-body marker")
	}
}

func Test_http11Transport_doesNotMutateBase(t *testing.T) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.TLSClientConfig = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	_ = http11Transport(base)
	if got := base.TLSClientConfig.NextProtos; len(got) != 2 || got[0] != "h2" {
		t.Fatalf("base NextProtos = %v, want [h2 http/1.1]", got)
	}
	if base.ForceAttemptHTTP2 != http.DefaultTransport.(*http.Transport).ForceAttemptHTTP2 {
		t.Fatal("http11Transport mutated ForceAttemptHTTP2 on the base transport")
	}
}

func TestClientBuilder_UploadHTTPVersion_requestProtos(t *testing.T) {
	blob := []byte("hello-blob")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	tests := []struct {
		name      string
		version   string
		bodyProto string
	}{
		{name: "default empty", version: "", bodyProto: "HTTP/1.1"},
		{name: "explicit 1.1", version: "1.1", bodyProto: "HTTP/1.1"},
		{name: "http2", version: "2", bodyProto: "HTTP/2.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log protoLog
			ts := startHTTP2Server(t, blobUploadHandler(&log, blob, desc, nil, 0))
			repo := newUploadHTTPRepo(t, ts, tt.version, nil)
			exerciseUploadHTTPRequests(t, repo, blob, desc)
			assertUploadHTTPProtos(t, &log, tt.bodyProto)
		})
	}
}

func TestClientBuilder_UploadHTTPVersion_retriedPATCH(t *testing.T) {
	blob := []byte("hello-blob")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	var log protoLog
	var patchFails atomic.Int32
	var logs bytes.Buffer
	ts := startHTTP2Server(t, blobUploadHandler(&log, blob, desc, &patchFails, 1))
	repo := newUploadHTTPRepo(t, ts, "", func(b *ClientBuilder, _ *properties.Registry) {
		b.RetryPolicy = func() retry.Policy { return immediateRetry{max: 1} }
		b.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	repo.MaxChunkSize = 4
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("chunked Push() error = %v", err)
	}
	got := log.protos(func(r protoRec) bool { return r.Method == http.MethodPatch })
	if len(got) < 2 {
		t.Fatalf("PATCH count = %d, want at least 2 (retry)", len(got))
	}
	requireProtos(t, got, "HTTP/1.1")
	if n := strings.Count(logs.String(), "msg="+http.MethodPatch); n < 2 {
		if n = strings.Count(logs.String(), http.MethodPatch); n < 2 {
			t.Fatalf("logged PATCH count = %d, want at least 2:\n%s", n, logs.String())
		}
	}
}

func TestClientBuilder_UploadHTTPVersion_crossHostLocation(t *testing.T) {
	blob := []byte("hello-blob")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	tests := []struct {
		name     string
		version  string
		putProto string
	}{
		{name: "default empty", version: "", putProto: "HTTP/1.1"},
		{name: "explicit 1.1", version: "1.1", putProto: "HTTP/1.1"},
		{name: "http2", version: "2", putProto: "HTTP/2.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var otherLog protoLog
			other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				otherLog.record(r)
				switch r.Method {
				case http.MethodGet:
					w.WriteHeader(http.StatusOK)
				case http.MethodPut:
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(http.StatusCreated)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			other.EnableHTTP2 = true
			other.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
			other.StartTLS()
			t.Cleanup(other.Close)

			var registryLog protoLog
			registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				registryLog.record(r)
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/") {
					w.Header().Set("Location", other.URL+uploadSessionPath)
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			registry.EnableHTTP2 = true
			registry.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
			registry.StartTLS()
			t.Cleanup(registry.Close)
			enableHTTP2Client(t)

			certPath, keyPath := writeTestClientCert(t)
			host := strings.TrimPrefix(registry.URL, "https://")
			props := &properties.Registry{
				Reference: properties.Reference{Registry: host, Repository: "test"},
				Transport: properties.Transport{
					Insecure:          true,
					Cert:              certPath,
					Key:               keyPath,
					UploadHTTPVersion: tt.version,
				},
			}
			builder := NewClientBuilder()
			builder.BaseTransport = newHTTP2CapableTransport()
			repo, err := builder.NewRepository(props)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
				t.Fatalf("Push() error = %v", err)
			}

			requireProtos(t, registryLog.protos(func(r protoRec) bool { return r.Method == http.MethodPost }), "HTTP/2.0")
			requireProtos(t, otherLog.protos(func(r protoRec) bool { return r.Method == http.MethodGet }), "HTTP/2.0")
			requireProtos(t, otherLog.protos(func(r protoRec) bool { return r.Method == http.MethodPut }), tt.putProto)
			if got := registryLog.lastCerts(func(r protoRec) bool { return r.Method == http.MethodPost }); got != 1 {
				t.Errorf("registry POST client certificates = %d, want 1", got)
			}
			if got := otherLog.lastCerts(func(r protoRec) bool { return r.Method == http.MethodGet }); got != 0 {
				t.Errorf("upload host GET client certificates = %d, want none", got)
			}
			if got := otherLog.lastCerts(func(r protoRec) bool { return r.Method == http.MethodPut }); got != 0 {
				t.Errorf("upload host PUT client certificates = %d, want none", got)
			}
		})
	}
}

func TestClientBuilder_UploadHTTPVersion_customBaseTransport(t *testing.T) {
	var used bool
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		used = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})
	builder := NewClientBuilder()
	builder.BaseTransport = base
	client, err := builder.Build(&properties.Registry{
		Reference: properties.Reference{Registry: "example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, ok := client.Client.Transport.(*retry.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *retry.Transport", client.Client.Transport)
	}
	if _, ok := rt.Base.(*uploadHTTPRouter); ok {
		t.Fatal("custom BaseTransport should not be wrapped in uploadHTTPRouter")
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com/v2/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !used {
		t.Fatal("custom BaseTransport was not used")
	}
}

func TestClientBuilder_UploadHTTPVersion_routerUnderRetry(t *testing.T) {
	for _, version := range []string{"", "1.1", "h2"} {
		rt, ok := NewClientBuilder().buildTransport(&tls.Config{}, version).(*retry.Transport)
		if !ok {
			t.Fatal("buildTransport() did not return *retry.Transport")
		}
		if _, ok := rt.Base.(*uploadHTTPRouter); !ok {
			t.Fatalf("retry base for %q is %T, want *uploadHTTPRouter", version, rt.Base)
		}
	}

	rt, ok := NewClientBuilder().buildTransport(&tls.Config{}, "2").(*retry.Transport)
	if !ok {
		t.Fatal("buildTransport() did not return *retry.Transport")
	}
	if _, ok := rt.Base.(*uploadHTTPRouter); ok {
		t.Fatal("upload-http-version 2 should not install the HTTP/1.1 router")
	}
}

func Test_overlayTLSConfig_clearsInheritedClientCertCallback(t *testing.T) {
	base := &http.Transport{
		TLSClientConfig: &tls.Config{
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &tls.Certificate{}, nil
			},
		},
	}
	cfg := overlayTLSConfig(base, &tls.Config{})
	if cfg.GetClientCertificate != nil {
		t.Fatal("GetClientCertificate should be cleared when properties do not set a client certificate")
	}
	if cfg.Certificates != nil {
		t.Fatal("Certificates should be nil")
	}
}

func TestClientBuilder_buildTransport_preservesForceAttemptHTTP2(t *testing.T) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ForceAttemptHTTP2 = false
	builder := NewClientBuilder()
	builder.BaseTransport = base
	rt, ok := builder.buildTransport(&tls.Config{}, "2").(*retry.Transport)
	if !ok {
		t.Fatal("buildTransport() did not return *retry.Transport")
	}
	ht, ok := rt.Base.(*http.Transport)
	if !ok {
		t.Fatalf("retry base is %T, want *http.Transport", rt.Base)
	}
	if ht.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = true, which would override the caller's opt-out")
	}
}

func TestClientBuilder_Build_doesNotChangeDefaultClient(t *testing.T) {
	if auth.DefaultClient.Client == nil {
		t.Fatal("auth.DefaultClient.Client is nil")
	}
	before := auth.DefaultClient.Client.Transport
	_, err := NewClientBuilder().Build(&properties.Registry{
		Reference: properties.Reference{Registry: "example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if auth.DefaultClient.Client.Transport != before {
		t.Fatal("ClientBuilder.Build mutated auth.DefaultClient")
	}
}

// A plain &http.Transport{} does not enable HTTP/2. Every request, including
// uploads, must still succeed over HTTP/1.1 against an HTTP/2-capable server.
func TestClientBuilder_UploadHTTPVersion_plainTransport(t *testing.T) {
	for _, version := range []string{"", "2"} {
		t.Run("version="+version, func(t *testing.T) {
			blob := []byte("hello world")
			desc := ocispec.Descriptor{
				MediaType: "test",
				Digest:    digest.FromBytes(blob),
				Size:      int64(len(blob)),
			}
			log := &protoLog{}
			ts := startHTTP2Server(t, blobUploadHandler(log, blob, desc, nil, 0))
			repo := newUploadHTTPRepo(t, ts, version, func(b *ClientBuilder, _ *properties.Registry) {
				b.BaseTransport = &http.Transport{}
			})
			exerciseUploadHTTPRequests(t, repo, blob, desc)
			requireProtos(t, log.protos(func(protoRec) bool { return true }), "HTTP/1.1")
		})
	}
}
