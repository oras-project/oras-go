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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
)

// chunkedUploadRegistry is a minimal in-memory registry that implements the OCI
// chunked blob upload protocol (POST session, PATCH chunks, PUT close) as well
// as the monolithic POST/PUT path. It records the method sequence and the
// Content-Range of every PATCH so tests can assert the exact wire behavior.
type chunkedUploadRegistry struct {
	t *testing.T

	mu            sync.Mutex
	methods       []string
	contentRanges []string
	auths         []string // Authorization header seen on each request
	uploaded      []byte   // blob bytes assembled across PATCH and/or PUT
	digestQuery   string   // digest query parameter seen on the closing PUT
	cancelled     bool     // whether a DELETE (cancel) was received

	// minChunkLength, when > 0, is advertised via OCI-Chunk-Min-Length on the
	// session POST response.
	minChunkLength int64
	// rejectPOSTStatus, when non-zero, is returned to the session POST to force
	// a pre-consumption fallback to monolithic upload.
	rejectPOSTStatus int
	// rejectPATCHStatus, when non-zero, is returned to the first PATCH.
	rejectPATCHStatus int
	// rejectPUTStatus, when non-zero, is returned to the closing PUT.
	rejectPUTStatus int
	// patchLocationOverride, when non-empty, overrides the Location header on PATCH responses.
	patchLocationOverride string
	// putDigestOverride, when non-empty, is returned as the PUT response
	// Docker-Content-Digest header instead of the real digest.
	putDigestOverride string
	// patchRangeOverride, when non-empty, is returned as the Range header on
	// every PATCH 202 response instead of no Range header.
	patchRangeOverride string
	// echoRange, when true, emits a truthful cumulative "Range: 0-<end>" header
	// on each PATCH 202 reflecting all bytes stored so far.
	echoRange bool
}

func (reg *chunkedUploadRegistry) handler() http.HandlerFunc {
	const sessionPath = "/v2/test/blobs/uploads/session"
	return func(w http.ResponseWriter, r *http.Request) {
		reg.mu.Lock()
		reg.methods = append(reg.methods, r.Method)
		reg.auths = append(reg.auths, r.Header.Get("Authorization"))
		reg.mu.Unlock()

		switch {
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/v2/test/blobs/"):
			// Every HEAD on a blob returns 404.
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/test/blobs/uploads/":
			if reg.rejectPOSTStatus != 0 {
				w.WriteHeader(reg.rejectPOSTStatus)
				return
			}
			if d := r.URL.Query().Get("digest"); d != "" {
				body := bytes.NewBuffer(nil)
				if _, err := body.ReadFrom(r.Body); err != nil {
					reg.t.Errorf("failed to read single-request POST body: %v", err)
				}
				reg.mu.Lock()
				reg.uploaded = append(reg.uploaded, body.Bytes()...)
				reg.digestQuery = d
				reg.mu.Unlock()
				w.Header().Set("Docker-Content-Digest", d)
				w.WriteHeader(http.StatusCreated)
				return
			}
			if reg.minChunkLength > 0 {
				w.Header().Set("OCI-Chunk-Min-Length", fmt.Sprintf("%d", reg.minChunkLength))
			}
			w.Header().Set("Location", sessionPath)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPatch && r.URL.Path == sessionPath:
			if reg.rejectPATCHStatus != 0 {
				w.WriteHeader(reg.rejectPATCHStatus)
				return
			}
			body := bytes.NewBuffer(nil)
			if _, err := body.ReadFrom(r.Body); err != nil {
				reg.t.Errorf("failed to read PATCH body: %v", err)
			}
			reg.mu.Lock()
			reg.contentRanges = append(reg.contentRanges, r.Header.Get("Content-Range"))
			reg.uploaded = append(reg.uploaded, body.Bytes()...)
			storedEnd := int64(len(reg.uploaded)) - 1
			reg.mu.Unlock()
			loc := sessionPath
			if reg.patchLocationOverride != "" {
				loc = reg.patchLocationOverride
			}
			w.Header().Set("Location", loc)
			if reg.echoRange {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", storedEnd))
			} else if reg.patchRangeOverride != "" {
				w.Header().Set("Range", reg.patchRangeOverride)
			}
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && r.URL.Path == sessionPath:
			if reg.rejectPUTStatus != 0 {
				w.WriteHeader(reg.rejectPUTStatus)
				return
			}
			body := bytes.NewBuffer(nil)
			if _, err := body.ReadFrom(r.Body); err != nil {
				reg.t.Errorf("failed to read PUT body: %v", err)
			}
			reg.mu.Lock()
			reg.uploaded = append(reg.uploaded, body.Bytes()...)
			reg.digestQuery = r.URL.Query().Get("digest")
			returnedDigest := reg.digestQuery
			if reg.putDigestOverride != "" {
				returnedDigest = reg.putDigestOverride
			}
			reg.mu.Unlock()
			w.Header().Set("Docker-Content-Digest", returnedDigest)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/test/blobs/uploads/"):
			// monolithic PUT (fallback path uses a different session location)
			body := bytes.NewBuffer(nil)
			if _, err := body.ReadFrom(r.Body); err != nil {
				reg.t.Errorf("failed to read monolithic PUT body: %v", err)
			}
			reg.mu.Lock()
			reg.uploaded = append(reg.uploaded, body.Bytes()...)
			reg.digestQuery = r.URL.Query().Get("digest")
			reg.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath:
			reg.mu.Lock()
			reg.cancelled = true
			reg.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusForbidden)
			reg.t.Errorf("unexpected access: %s %s", r.Method, r.URL)
		}
	}
}

func (reg *chunkedUploadRegistry) methodSequence() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	out := make([]string, len(reg.methods))
	copy(out, reg.methods)
	return out
}

func (reg *chunkedUploadRegistry) authHeaders() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	out := make([]string, len(reg.auths))
	copy(out, reg.auths)
	return out
}

func (reg *chunkedUploadRegistry) patchCount() int {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	n := 0
	for _, m := range reg.methods {
		if m == http.MethodPatch {
			n++
		}
	}
	return n
}

// newChunkedTestRepo builds a Repository targeting srv with chunking configured.
func newChunkedTestRepo(t *testing.T, srv *httptest.Server, maxChunkSize int64) *Repository {
	t.Helper()
	uri, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	repo, err := NewRepository(uri.Host + "/test")
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	repo.Registry.PlainHTTP = true
	// Use a non-retrying client so error responses fail fast instead of
	// exercising the default retry backoff.
	repo.Registry.Client = &auth.Client{Client: &http.Client{}}
	repo.MaxChunkSize = maxChunkSize
	return repo
}

func TestRepository_Push_Chunked(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello") // 5 bytes
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2 /* MaxChunkSize */)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	// Exact protocol: POST, three PATCH (2+2+1), PUT.
	wantMethods := []string{
		http.MethodPost,
		http.MethodPatch, http.MethodPatch, http.MethodPatch,
		http.MethodPut,
	}
	if got := reg.methodSequence(); !equalStrings(got, wantMethods) {
		t.Fatalf("method sequence = %v, want %v", got, wantMethods)
	}
	wantRanges := []string{"0-1", "2-3", "4-4"}
	if got := reg.contentRanges; !equalStrings(got, wantRanges) {
		t.Errorf("content ranges = %v, want %v", got, wantRanges)
	}
	if reg.digestQuery != desc.Digest.String() {
		t.Errorf("PUT digest = %q, want %q", reg.digestQuery, desc.Digest.String())
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_Push_BelowSingleChunkIsMonolithic(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hi") // 2 bytes, <= chunk size
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 8 /* MaxChunkSize > blob size */)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if n := reg.patchCount(); n != 0 {
		t.Errorf("expected monolithic push (0 PATCH), got %d PATCH", n)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_Push_DefaultIsMonolithic(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world, this is a larger blob")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 0 /* chunking disabled */)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if n := reg.patchCount(); n != 0 {
		t.Errorf("expected monolithic push (0 PATCH), got %d PATCH", n)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_Push_ChunkFallbackWhenSessionRejected(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t, rejectPOSTStatus: http.StatusNotFound}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world, chunk me")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	// The session POST returns 404. Push must fall back to monolithic. Since the
	// same uploads endpoint is used, model the fallback: first POST 404s, then
	// the monolithic POST (a second POST) succeeds. Reconfigure the registry so
	// the first POST 404s and subsequent POSTs succeed.
	var postCount int
	var mu sync.Mutex
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v2/test/blobs/uploads/" {
			mu.Lock()
			postCount++
			n := postCount
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusNotFound) // reject chunked session
				return
			}
			w.Header().Set("Location", "/v2/test/blobs/uploads/mono")
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == "/v2/test/blobs/uploads/mono" {
			body := bytes.NewBuffer(nil)
			_, _ = body.ReadFrom(r.Body)
			mu.Lock()
			reg.uploaded = append(reg.uploaded[:0], body.Bytes()...)
			reg.digestQuery = r.URL.Query().Get("digest")
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method == http.MethodPatch {
			t.Errorf("fallback must not issue PATCH")
		}
		w.WriteHeader(http.StatusForbidden)
	})

	repo := newChunkedTestRepo(t, srv, 4 /* chunking enabled but session 404s */)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
	if reg.digestQuery != desc.Digest.String() {
		t.Errorf("PUT digest = %q, want %q", reg.digestQuery, desc.Digest.String())
	}
}

func TestRepository_Push_ChunkMinLengthRaisesChunkSize(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t, minChunkLength: 4}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("abcdefgh") // 8 bytes
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	// MaxChunkSize=2 but the registry advertises a 4-byte minimum, so chunks are
	// 4 bytes: ranges 0-3 and 4-7.
	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	wantRanges := []string{"0-3", "4-7"}
	if got := reg.contentRanges; !equalStrings(got, wantRanges) {
		t.Errorf("content ranges = %v, want %v", got, wantRanges)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_Push_ChunkDigestMismatch(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	// Deliberately wrong digest.
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes([]byte("not the blob")),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected digest mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "does not match expected digest") {
		t.Errorf("error = %v, want digest mismatch", err)
	}
	if !reg.cancelled {
		t.Error("expected upload session to be cancelled on digest mismatch")
	}
}

func TestRepository_Push_ChunkPATCHRejectedAfterConsuming(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t, rejectPATCHStatus: http.StatusInternalServerError}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected PATCH error, got nil")
	}
	// No monolithic fallback once bytes are consumed.
	if !strings.Contains(err.Error(), "PATCH") {
		t.Errorf("error = %v, want PATCH failure", err)
	}
	if !reg.cancelled {
		t.Error("expected upload session to be cancelled after PATCH rejection")
	}
}

func TestRepository_Push_ChunkedExactBoundary(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("abcd") // 4 bytes, an exact multiple of the 2-byte chunk
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	// Two full chunks, no trailing empty PATCH: ranges 0-1 and 2-3.
	wantRanges := []string{"0-1", "2-3"}
	if got := reg.contentRanges; !equalStrings(got, wantRanges) {
		t.Errorf("content ranges = %v, want %v", got, wantRanges)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_Push_ChunkedRegistryDigestMismatch(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t, putDigestOverride: digest.FromBytes([]byte("wrong")).String()}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected error when registry returns a mismatching digest, got nil")
	}
	if !strings.Contains(err.Error(), "digest mismatch in Docker-Content-Digest") {
		t.Errorf("error = %v, want registry digest mismatch", err)
	}
}

func TestRepository_Push_ChunkedViaRepositoryPush(t *testing.T) {
	// Exercise the top-level Repository.Push entrypoint (not repo.Blobs()) that
	// real callers use, ensuring MaxChunkSize flows through to the blob store.
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if reg.patchCount() == 0 {
		t.Error("expected chunked push via Repository.Push, got no PATCH")
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRegistry_Repository_Push_ChunkedDefault(t *testing.T) {
	for _, tt := range []struct {
		name       string
		defaultMax int64
		override   int64
		wantPatch  int
	}{
		{name: "registry default", defaultMax: 2, wantPatch: 3},
		{name: "repository override", defaultMax: 2, override: 3, wantPatch: 2},
		{name: "monolithic default", wantPatch: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := &chunkedUploadRegistry{t: t}
			srv := httptest.NewServer(reg.handler())
			defer srv.Close()

			uri, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("invalid test server URL: %v", err)
			}
			registry, err := NewRegistry(uri.Host)
			if err != nil {
				t.Fatalf("NewRegistry() error = %v", err)
			}
			registry.PlainHTTP = true
			registry.Client = &auth.Client{Client: &http.Client{}}
			registry.MaxChunkSize = tt.defaultMax
			target, err := registry.Repository(context.Background(), "test")
			if err != nil {
				t.Fatalf("Registry.Repository() error = %v", err)
			}
			repo, ok := target.(*Repository)
			if !ok {
				t.Fatalf("repository type = %T, want *Repository", target)
			}
			repo.MaxChunkSize = tt.override

			blob := []byte("hello")
			desc := ocispec.Descriptor{
				MediaType: "application/octet-stream",
				Digest:    digest.FromBytes(blob),
				Size:      int64(len(blob)),
			}
			if err := repo.Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
				t.Fatalf("Push() error = %v", err)
			}
			if got := reg.patchCount(); got != tt.wantPatch {
				t.Errorf("PATCH count = %d, want %d", got, tt.wantPatch)
			}
			if !bytes.Equal(reg.uploaded, blob) {
				t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
			}
		})
	}
}

func TestRepository_MaxChunkSize(t *testing.T) {
	tests := []struct {
		name   string
		child  int64
		parent int64
		want   int64
	}{
		{
			name:   "child overrides parent",
			child:  4,
			parent: 8,
			want:   4,
		},
		{
			name:   "falls back to parent",
			child:  0,
			parent: 8,
			want:   8,
		},
		{
			name:   "zero when both are zero",
			child:  0,
			parent: 0,
			want:   0,
		},
		{
			name:   "negative child falls back to parent",
			child:  -1,
			parent: 8,
			want:   8,
		},
		{
			name:   "negative child and zero parent",
			child:  -1,
			parent: 0,
			want:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &Repository{
				MaxChunkSize: tt.child,
				Registry: &Registry{
					MaxChunkSize: tt.parent,
				},
			}

			if got := repo.maxChunkSize(); got != tt.want {
				t.Errorf("maxChunkSize() = %d, want %d", got, tt.want)
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type chunkedRoundTripFunc func(*http.Request) (*http.Response, error)

func (f chunkedRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRepository_Push_ChunkedNonSHA256(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world, sha512 chunked push test")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.SHA512.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 4)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if reg.patchCount() == 0 {
		t.Errorf("expected chunked upload (multiple PATCHes), got 0")
	}
	if reg.digestQuery != desc.Digest.String() {
		t.Errorf("PUT digest = %q, want %q", reg.digestQuery, desc.Digest.String())
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_Push_ChunkedUnsupportedDigestAlgorithm(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.Digest("unsupported:abcdef1234567890"),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	ctx := context.Background()

	// Push rejects the descriptor before opening an upload session.
	err := repo.Blobs().Push(ctx, desc, bytes.NewReader(blob))
	if !errors.Is(err, errdef.ErrUnsupported) {
		t.Fatalf("Push() error = %v, want errdef.ErrUnsupported", err)
	}
	reg.mu.Lock()
	methods := reg.methods
	reg.mu.Unlock()
	if len(methods) != 0 {
		t.Fatalf("Push() sent %v, want no request", methods)
	}

	// pushChunked keeps its own check for any other caller, and cancels the
	// session it already opened.
	err = repo.Blobs().(*blobStore).pushChunked(ctx, desc, bytes.NewReader(blob), 2)
	if !strings.Contains(err.Error(), "unsupported digest algorithm") {
		t.Errorf("pushChunked() error = %v, want unsupported digest algorithm", err)
	}
	if !errors.Is(err, errdef.ErrUnsupported) {
		t.Errorf("pushChunked() error = %v, want errdef.ErrUnsupported", err)
	}
	if !reg.cancelled {
		t.Error("expected session to be cancelled on unsupported algorithm")
	}
}

func TestRepository_Push_ChunkedMinLengthHuge(t *testing.T) {
	// A registry response with OCI-Chunk-Min-Length larger than the blob itself
	// (or even 1<<62) must not panic with 'makeslice: len out of range'. Because
	// the effective chunk size then reaches the whole blob, the push releases
	// the session and falls back to a monolithic upload instead of issuing one
	// unbounded PATCH.
	reg := &chunkedUploadRegistry{t: t, minChunkLength: 1 << 62}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello chunked")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
	if got := reg.patchCount(); got != 0 {
		t.Errorf("PATCH count = %d, want 0 (must fall back, not send one huge PATCH)", got)
	}
	if !reg.cancelled {
		t.Error("expected the opened chunked session to be released before fallback")
	}
}

// zeroReader yields n zero bytes without materializing them.
type zeroReader struct {
	n int64
}

func (r *zeroReader) Read(p []byte) (int, error) {
	if r.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.n {
		p = p[:r.n]
	}
	clear(p)
	r.n -= int64(len(p))
	return len(p), nil
}

func TestRepository_Push_ChunkedMinLengthAboveCeiling(t *testing.T) {
	// A registry advertising an OCI-Chunk-Min-Length above maxChunkMinLength but
	// below the blob size must not raise the chunk size to it, since each chunk
	// is buffered in memory. The push releases the session and falls back to a
	// monolithic upload, which streams the content without buffering.
	const sessionPath = "/v2/test/blobs/uploads/session"
	minLen := maxChunkMinLength + 1
	size := maxChunkMinLength + 2

	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/test/blobs/uploads/":
			w.Header().Set(headerOCIChunkMinLength, fmt.Sprintf("%d", minLen))
			w.Header().Set("Location", sessionPath)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPatch && r.URL.Path == sessionPath:
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("failed to read PATCH body: %v", err)
			}
			w.Header().Set("Location", sessionPath)
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut && r.URL.Path == sessionPath:
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("failed to read PUT body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath:
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := digest.Canonical.Digester()
	if _, err := io.Copy(d.Hash(), &zeroReader{n: size}); err != nil {
		t.Fatalf("failed to digest content: %v", err)
	}
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    d.Digest(),
		Size:      size,
	}

	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Blobs().Push(context.Background(), desc, &zeroReader{n: size}); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	// The chunked session POST is released by DELETE before the monolithic POST/PUT.
	want := []string{http.MethodPost, http.MethodDelete, http.MethodPost, http.MethodPut}
	if !equalStrings(methods, want) {
		t.Errorf("methods = %v, want %v (must release the session and fall back, not raise the chunk size)", methods, want)
	}
}

func TestRepository_Push_ChunkedOverlongReader(t *testing.T) {
	// A reader that produces more bytes than declared in expected.Size must be
	// bounded at expected.Size and not upload extra trailing bytes.
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello") // 5 bytes
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	overlongData := append(blob, []byte("extra data that should not be uploaded")...)
	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(overlongData)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
	if len(reg.uploaded) != len(blob) {
		t.Errorf("uploaded len = %d, want %d", len(reg.uploaded), len(blob))
	}
}

func TestRepository_Push_ChunkedCarriesAuthorization(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	// Transport only injects Authorization on POST; PATCH and PUT must carry
	// it forward from the session POST response.
	repo.Registry.Client = &auth.Client{
		Client: &http.Client{
			Transport: chunkedRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					req.Header.Set("Authorization", "Bearer session-token")
				}
				return http.DefaultTransport.RoundTrip(req)
			}),
		},
	}

	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	seq := reg.methodSequence()
	for i, authHeader := range reg.authHeaders() {
		if authHeader != "Bearer session-token" {
			t.Errorf("request %d (%s) authorization = %q, want %q", i, seq[i], authHeader, "Bearer session-token")
		}
	}
}

func TestRepository_Push_ChunkedCrossHostLocation(t *testing.T) {
	uploads := &chunkedUploadRegistry{t: t}
	uploadSrv := httptest.NewServer(uploads.handler())
	defer uploadSrv.Close()
	reg := &chunkedUploadRegistry{t: t, patchLocationOverride: uploadSrv.URL + "/v2/test/blobs/uploads/session"}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	repo.Registry.Client = &auth.Client{
		Client: &http.Client{
			Transport: chunkedRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					req.Header.Set("Authorization", "Bearer session-token")
				}
				return http.DefaultTransport.RoundTrip(req)
			}),
		},
	}

	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	if got := append(reg.uploaded, uploads.uploaded...); !bytes.Equal(got, blob) {
		t.Errorf("uploaded = %q, want %q", got, blob)
	}
	if uploads.digestQuery != desc.Digest.String() {
		t.Errorf("digest query = %q, want %q", uploads.digestQuery, desc.Digest)
	}
	regSeq := reg.methodSequence()
	for i, authHeader := range reg.authHeaders() {
		if authHeader != "Bearer session-token" {
			t.Errorf("registry request %d (%s) authorization = %q, want %q", i, regSeq[i], authHeader, "Bearer session-token")
		}
	}
	uploadSeq := uploads.methodSequence()
	if len(uploadSeq) == 0 {
		t.Fatal("upload host received no requests")
	}
	for i, authHeader := range uploads.authHeaders() {
		if authHeader != "" {
			t.Errorf("upload host request %d (%s) authorization = %q, want none", i, uploadSeq[i], authHeader)
		}
	}
}

func TestRepository_Push_ChunkedUploadHostAuthorizationNotReused(t *testing.T) {
	uploads := &chunkedUploadRegistry{t: t}
	uploadSrv := httptest.NewServer(uploads.handler())
	defer uploadSrv.Close()
	reg := &chunkedUploadRegistry{t: t, patchLocationOverride: uploadSrv.URL + "/v2/test/blobs/uploads/session"}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()
	uploads.patchLocationOverride = srv.URL + "/v2/test/blobs/uploads/session"

	uploadURL, err := url.Parse(uploadSrv.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}

	blob := []byte("hello!")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	repo.Registry.Client = &auth.Client{
		Client: &http.Client{
			Transport: chunkedRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodPost:
					req.Header.Set("Authorization", "Bearer registry-token")
				case req.URL.Host == uploadURL.Host && req.Header.Get("Authorization") == "":
					req.Header.Set("Authorization", "Bearer upload-token")
				}
				return http.DefaultTransport.RoundTrip(req)
			}),
		},
	}

	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	regSeq := reg.methodSequence()
	if want := []string{http.MethodPost, http.MethodPatch, http.MethodPatch}; !slices.Equal(regSeq, want) {
		t.Fatalf("registry methods = %v, want %v", regSeq, want)
	}
	for i, authHeader := range reg.authHeaders() {
		if authHeader != "Bearer registry-token" {
			t.Errorf("registry request %d (%s) authorization = %q, want %q", i, regSeq[i], authHeader, "Bearer registry-token")
		}
	}
	uploadSeq := uploads.methodSequence()
	if want := []string{http.MethodPatch, http.MethodPut}; !slices.Equal(uploadSeq, want) {
		t.Fatalf("upload host methods = %v, want %v", uploadSeq, want)
	}
	for i, authHeader := range uploads.authHeaders() {
		if authHeader != "Bearer upload-token" {
			t.Errorf("upload host request %d (%s) authorization = %q, want %q", i, uploadSeq[i], authHeader, "Bearer upload-token")
		}
	}
}

func TestRepository_Push_ChunkedPATCHTransportErrorCancelsSession(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	// Transport that succeeds on POST and DELETE, but fails on PATCH
	repo.Registry.Client = &auth.Client{
		Client: &http.Client{
			Transport: chunkedRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPatch {
					return nil, errors.New("simulated network failure")
				}
				return http.DefaultTransport.RoundTrip(req)
			}),
		},
	}

	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected error on PATCH transport failure, got nil")
	}
	if !strings.Contains(err.Error(), "simulated network failure") {
		t.Errorf("error = %v, want simulated network failure", err)
	}
	if !reg.cancelled {
		t.Error("expected session to be cancelled on PATCH transport error")
	}
}

func TestBlobStore_cancelUpload_ContextCancelled(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	repo := newChunkedTestRepo(t, srv, 2)
	sessionURL, err := url.Parse(srv.URL + "/v2/test/blobs/uploads/session")
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // deliberately cancel context before calling cancelUpload

	repo.Blobs().(*blobStore).cancelUpload(ctx, sessionURL)
	if !reg.cancelled {
		t.Error("expected cancelUpload to issue DELETE even with cancelled context")
	}
}

type errReader struct {
	err error
}

func (r *errReader) Read(p []byte) (n int, err error) {
	return 0, r.err
}

func TestRepository_Push_ChunkedReaderError(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes([]byte("hello world")),
		Size:      11,
	}

	repo := newChunkedTestRepo(t, srv, 2)
	r := io.MultiReader(bytes.NewReader([]byte("he")), &errReader{err: errors.New("simulated read error")})
	err := repo.Blobs().Push(context.Background(), desc, r)
	if err == nil {
		t.Fatal("expected reader error, got nil")
	}
	if !strings.Contains(err.Error(), "simulated read error") {
		t.Errorf("error = %v, want simulated read error", err)
	}
	if !reg.cancelled {
		t.Error("expected session to be cancelled on read error after consumption")
	}
}

func TestRepository_Push_ChunkedTruncatedSource(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	r := io.MultiReader(bytes.NewReader(blob[:5]), &errReader{err: io.ErrUnexpectedEOF})
	if err := repo.Blobs().Push(context.Background(), desc, r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if !reg.cancelled {
		t.Error("expected session to be cancelled on a truncated source")
	}
}

func TestRepository_Push_ChunkedReaderErrorOnFirstRead(t *testing.T) {
	// The session is already open when uploadChunks runs, so a reader that
	// errors on its very first Read (before any PATCH) must still release the
	// session. This is the case the removed `consumed` guard used to leak.
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes([]byte("hello world")),
		Size:      11,
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, &errReader{err: errors.New("first read boom")})
	if err == nil {
		t.Fatal("expected reader error, got nil")
	}
	if !strings.Contains(err.Error(), "first read boom") {
		t.Errorf("error = %v, want first read boom", err)
	}
	if got := reg.patchCount(); got != 0 {
		t.Errorf("PATCH count = %d, want 0 (reader errored before any PATCH)", got)
	}
	if !reg.cancelled {
		t.Error("expected the open session to be cancelled on a first-read error")
	}
}

func TestRepository_Push_ChunkedSizeMismatchUnderflow(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("short")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      100, // claims 100 bytes, only provides 5
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected size mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "uploaded 5 bytes, expected 100") {
		t.Errorf("error = %v, want uploaded 5 bytes, expected 100", err)
	}
	if !reg.cancelled {
		t.Error("expected session to be cancelled on size mismatch")
	}
}

func TestRepository_Push_ChunkPostConsumptionFailureDoesNotFallback(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t, rejectPATCHStatus: http.StatusInternalServerError}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected PATCH failure via repo.Push, got nil")
	}
	if !strings.Contains(err.Error(), "PATCH") {
		t.Errorf("error = %v, want PATCH failure", err)
	}
}

func TestParseChunkMinLength(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   int64
	}{
		{"absent", "", 0},
		{"valid", "1024", 1024},
		{"negative", "-50", 0},
		{"invalid", "not-a-number", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				Header: make(http.Header),
			}
			if tt.header != "" {
				resp.Header.Set(headerOCIChunkMinLength, tt.header)
			}
			if got := parseChunkMinLength(resp); got != tt.want {
				t.Errorf("parseChunkMinLength() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestParseRangeEnd(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		wantEnd int64
		wantOK  bool
	}{
		{"absent", "", 0, false},
		{"spec form", "0-1023", 1023, true},
		{"bytes prefix", "bytes=0-1023", 1023, true},
		{"whitespace", " 0-1023 ", 1023, true},
		{"no dash", "1023", 0, false},
		{"empty end", "0-", 0, false},
		{"non-numeric end", "0-abc", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			end, ok := parseRangeEnd(tt.header)
			if ok != tt.wantOK || end != tt.wantEnd {
				t.Errorf("parseRangeEnd(%q) = (%d, %t), want (%d, %t)", tt.header, end, ok, tt.wantEnd, tt.wantOK)
			}
		})
	}
}

func TestRepository_Push_ChunkedRangeEchoAccepted(t *testing.T) {
	// A registry that truthfully echoes the cumulative stored range on each
	// PATCH (in the HTTP "bytes=" form, to prove tolerance) must not disturb
	// the upload.
	reg := &chunkedUploadRegistry{t: t, echoRange: true}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	// Chunk size 2 => ranges 0-1, 2-3, 4-4; the registry echoes 0-1, 0-3, 0-4.
	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if reg.cancelled {
		t.Error("session was cancelled despite a matching Range echo")
	}
}

func TestRepository_Push_ChunkedRangeDriftFailsFast(t *testing.T) {
	// A registry that reports storing fewer bytes than were sent must abort the
	// upload immediately with an offset-drift error and cancel the session,
	// rather than streaming the whole blob and failing at the closing PUT.
	reg := &chunkedUploadRegistry{t: t, patchRangeOverride: "0-0"}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	// Chunk size 2 => first PATCH sends 0-1, but the registry reports 0-0.
	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected offset-drift error, got nil")
	}
	if !strings.Contains(err.Error(), "registry stored up to byte 0, expected 1") {
		t.Errorf("error = %v, want offset-drift error", err)
	}
	if got := reg.patchCount(); got != 1 {
		t.Errorf("PATCH count = %d, want 1 (upload must stop at first drift)", got)
	}
	if !reg.cancelled {
		t.Error("expected session to be cancelled on offset drift")
	}
}

func TestResolveUploadLocation(t *testing.T) {
	reqURL, err := url.Parse("https://registry.example.com/v2/test/blobs/uploads/")
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, reqURL.String(), nil)
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}

	t.Run("missing location", func(t *testing.T) {
		resp := &http.Response{Header: make(http.Header), Request: req}
		if _, err := resolveUploadLocation(resp, req); err == nil {
			t.Error("expected error for missing Location header")
		}
	})

	t.Run("port 443 preserved", func(t *testing.T) {
		req443URL, err := url.Parse("https://registry.example.com:443/v2/test/blobs/uploads/")
		if err != nil {
			t.Fatalf("url.Parse() error = %v", err)
		}
		req443, err := http.NewRequest(http.MethodPost, req443URL.String(), nil)
		if err != nil {
			t.Fatalf("http.NewRequest() error = %v", err)
		}
		resp := &http.Response{
			Header:  http.Header{"Location": []string{"https://registry.example.com/v2/test/blobs/uploads/session"}},
			Request: req443,
		}
		loc, err := resolveUploadLocation(resp, req443)
		if err != nil {
			t.Fatalf("resolveUploadLocation() error = %v", err)
		}
		if loc.Host != "registry.example.com:443" {
			t.Errorf("loc.Host = %q, want %q", loc.Host, "registry.example.com:443")
		}
	})

	t.Run("IPv6 upload locations", func(t *testing.T) {
		tests := []struct {
			name     string
			request  string
			location string
			want     string
		}{
			{
				name:     "port 443 restored",
				request:  "https://[::1]:443/v2/test/blobs/uploads/",
				location: "https://[::1]/v2/test/blobs/uploads/x",
				want:     "https://[::1]:443/v2/test/blobs/uploads/x",
			},
			{
				name:     "zone preserved",
				request:  "https://[fe80::1%25eth0]:443/v2/test/blobs/uploads/",
				location: "https://[fe80::1%25eth0]/v2/test/blobs/uploads/x",
				want:     "https://[fe80::1%25eth0]:443/v2/test/blobs/uploads/x",
			},
			{
				name:     "explicit location port preserved",
				request:  "https://[::1]:443/v2/test/blobs/uploads/",
				location: "https://[::1]:5000/v2/test/blobs/uploads/x",
				want:     "https://[::1]:5000/v2/test/blobs/uploads/x",
			},
			{
				name:     "custom request port does not restore 443",
				request:  "https://[::1]:5000/v2/test/blobs/uploads/",
				location: "https://[::1]/v2/test/blobs/uploads/x",
				want:     "https://[::1]/v2/test/blobs/uploads/x",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				req, err := http.NewRequest(http.MethodPost, tt.request, nil)
				if err != nil {
					t.Fatalf("http.NewRequest() error = %v", err)
				}
				resp := &http.Response{
					Header:  http.Header{"Location": []string{tt.location}},
					Request: req,
				}
				loc, err := resolveUploadLocation(resp, req)
				if err != nil {
					t.Fatalf("resolveUploadLocation() error = %v", err)
				}
				if loc.String() != tt.want {
					t.Errorf("loc = %q, want %q", loc.String(), tt.want)
				}
			})
		}
	})

	t.Run("port 443 preserved for mixed case host", func(t *testing.T) {
		req443URL, err := url.Parse("https://registry.example.com:443/v2/test/blobs/uploads/")
		if err != nil {
			t.Fatalf("url.Parse() error = %v", err)
		}
		req443, err := http.NewRequest(http.MethodPost, req443URL.String(), nil)
		if err != nil {
			t.Fatalf("http.NewRequest() error = %v", err)
		}
		resp := &http.Response{
			Header:  http.Header{"Location": []string{"https://Registry.Example.com/v2/test/blobs/uploads/session"}},
			Request: req443,
		}
		loc, err := resolveUploadLocation(resp, req443)
		if err != nil {
			t.Fatalf("resolveUploadLocation() error = %v", err)
		}
		if loc.Host != "Registry.Example.com:443" {
			t.Errorf("loc.Host = %q, want %q", loc.Host, "Registry.Example.com:443")
		}
	})

	t.Run("cross host allowed", func(t *testing.T) {
		resp := &http.Response{
			Header:  http.Header{"Location": []string{"https://uploads.example.com/v2/test/blobs/uploads/session"}},
			Request: req,
		}
		loc, err := resolveUploadLocation(resp, req)
		if err != nil {
			t.Fatalf("resolveUploadLocation() error = %v", err)
		}
		if loc.String() != "https://uploads.example.com/v2/test/blobs/uploads/session" {
			t.Errorf("loc = %q, want %q", loc.String(), "https://uploads.example.com/v2/test/blobs/uploads/session")
		}
	})

	t.Run("mixed case location host accepted", func(t *testing.T) {
		resp := &http.Response{
			Header:  http.Header{"Location": []string{"https://Registry.Example.com/v2/test/blobs/uploads/session"}},
			Request: req,
		}
		loc, err := resolveUploadLocation(resp, req)
		if err != nil {
			t.Fatalf("resolveUploadLocation() error = %v", err)
		}
		if loc.Host != "Registry.Example.com" {
			t.Errorf("loc.Host = %q, want %q", loc.Host, "Registry.Example.com")
		}
	})

	t.Run("mixed case request host accepted", func(t *testing.T) {
		reqMixedURL, err := url.Parse("https://Registry.Example.com/v2/test/blobs/uploads/")
		if err != nil {
			t.Fatalf("url.Parse() error = %v", err)
		}
		reqMixed, err := http.NewRequest(http.MethodPost, reqMixedURL.String(), nil)
		if err != nil {
			t.Fatalf("http.NewRequest() error = %v", err)
		}
		resp := &http.Response{
			Header:  http.Header{"Location": []string{"https://registry.example.com/v2/test/blobs/uploads/session"}},
			Request: reqMixed,
		}
		loc, err := resolveUploadLocation(resp, reqMixed)
		if err != nil {
			t.Fatalf("resolveUploadLocation() error = %v", err)
		}
		if loc.Host != "registry.example.com" {
			t.Errorf("loc.Host = %q, want %q", loc.Host, "registry.example.com")
		}
	})

	t.Run("scheme downgrade rejected", func(t *testing.T) {
		reqCustomPortURL, err := url.Parse("https://registry.example.com:5000/v2/test/blobs/uploads/")
		if err != nil {
			t.Fatalf("url.Parse() error = %v", err)
		}
		reqCustom, err := http.NewRequest(http.MethodPost, reqCustomPortURL.String(), nil)
		if err != nil {
			t.Fatalf("http.NewRequest() error = %v", err)
		}
		resp := &http.Response{
			Header:  http.Header{"Location": []string{"http://registry.example.com:5000/v2/test/blobs/uploads/session"}},
			Request: reqCustom,
		}
		if _, err := resolveUploadLocation(resp, reqCustom); err == nil || !strings.Contains(err.Error(), "downgrades scheme") {
			t.Errorf("expected scheme downgrade error, got %v", err)
		}
	})

	t.Run("valid relative location", func(t *testing.T) {
		resp := &http.Response{
			Header:  http.Header{"Location": []string{"/v2/test/blobs/uploads/session"}},
			Request: req,
		}
		loc, err := resolveUploadLocation(resp, req)
		if err != nil {
			t.Fatalf("resolveUploadLocation() error = %v", err)
		}
		if loc.String() != "https://registry.example.com/v2/test/blobs/uploads/session" {
			t.Errorf("loc = %q, want %q", loc.String(), "https://registry.example.com/v2/test/blobs/uploads/session")
		}
	})
}

func TestRepository_Push_ChunkedPUTStatusError(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t, rejectPUTStatus: http.StatusInternalServerError}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected PUT status error, got nil")
	}
	if !strings.Contains(err.Error(), "unexpected PUT status 500") {
		t.Errorf("error = %v, want unexpected PUT status 500", err)
	}
	if !reg.cancelled {
		t.Error("expected upload session to be cancelled after PUT status error")
	}
}

func TestRepository_Push_ChunkedPUTTransportError(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	repo.Registry.Client = &auth.Client{
		Client: &http.Client{
			Transport: chunkedRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPut {
					return nil, errors.New("simulated PUT failure")
				}
				return http.DefaultTransport.RoundTrip(req)
			}),
		},
	}

	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected PUT transport error, got nil")
	}
	if !strings.Contains(err.Error(), "simulated PUT failure") {
		t.Errorf("error = %v, want simulated PUT failure", err)
	}
	if !reg.cancelled {
		t.Error("expected upload session to be cancelled after PUT transport error")
	}
}

func TestRepository_Push_ChunkedInvalidPATCHLocation(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t, patchLocationOverride: "http://[::1"}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected invalid PATCH location error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid PATCH location") {
		t.Errorf("error = %v, want invalid PATCH location error", err)
	}
}

func TestRepository_Push_ChunkedSessionPOSTTransportErrorFallsBack(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	var postCount int
	repo.Registry.Client = &auth.Client{
		Client: &http.Client{
			Transport: chunkedRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					postCount++
					if postCount == 1 {
						return nil, errors.New("simulated session POST network failure")
					}
				}
				return http.DefaultTransport.RoundTrip(req)
			}),
		},
	}

	// First POST (chunked) fails with transport error, falls back to monolithic POST/PUT
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
	if reg.patchCount() != 0 {
		t.Errorf("expected monolithic push (0 PATCH), got %d", reg.patchCount())
	}
}

// TestRepository_Push_ChunkedReauthenticatesOnTokenRotation reproduces a
// registry whose bearer token expires mid-upload. The session POST authenticates
// with the first token, which the chunked path caches on up.auth. Before the
// first PATCH the registry rotates its token, so the cached credential is
// rejected with 401. The push must drop the stale token, let auth.Client
// re-authenticate against the token endpoint, retry the chunk, and finish under
// the refreshed token. Without the 401 retry the PATCH would fail outright,
// because a set Authorization header makes auth.Client.Do skip token refresh.
func TestRepository_Push_ChunkedReauthenticatesOnTokenRotation(t *testing.T) {
	const service = "test-service"

	var mu sync.Mutex
	issued := 0
	validToken := ""
	rotateOnNextPatch := true

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		issued++
		validToken = fmt.Sprintf("session-%d", issued)
		token := validToken
		mu.Unlock()
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, token); err != nil {
			t.Errorf("failed to write token response: %v", err)
		}
	}))
	defer authSrv.Close()

	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		challenge := func() {
			c := fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", authSrv.URL, service, "repository:test:push,pull")
			w.Header().Set("Www-Authenticate", c)
			w.WriteHeader(http.StatusUnauthorized)
		}
		got := r.Header.Get("Authorization")
		mu.Lock()
		want := "Bearer " + validToken
		// Rotate the token exactly once, just before the first PATCH is served,
		// so the credential cached from the POST is stale on that PATCH.
		if r.Method == http.MethodPatch && rotateOnNextPatch {
			rotateOnNextPatch = false
			validToken = ""
			want = ""
		}
		mu.Unlock()
		if validToken == "" || got != want {
			challenge()
			return
		}
		reg.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	blob := []byte("hello") // 5 bytes -> chunks 2+2+1
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	if err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
	wantRanges := []string{"0-1", "2-3", "4-4"}
	if got := reg.contentRanges; !equalStrings(got, wantRanges) {
		t.Errorf("content ranges = %v, want %v", got, wantRanges)
	}
	if reg.digestQuery != desc.Digest.String() {
		t.Errorf("PUT digest = %q, want %q", reg.digestQuery, desc.Digest.String())
	}
	if reg.cancelled {
		t.Error("session was cancelled; re-auth retry should have recovered the upload")
	}
}

func TestRepository_Push_ChunkDigestMismatchWrapsErrMismatchedDigest(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes([]byte("other")),
		Size:      int64(len(blob)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(blob))
	if !errors.Is(err, content.ErrMismatchedDigest) {
		t.Fatalf("Push() error = %v, want errors.Is(_, content.ErrMismatchedDigest)", err)
	}
	if !reg.cancelled {
		t.Error("expected upload session to be cancelled on digest mismatch")
	}
}

func TestRepository_Push_ChunkedShortReadReportsSizeMismatch(t *testing.T) {
	reg := &chunkedUploadRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	full := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(full),
		Size:      int64(len(full)),
	}

	repo := newChunkedTestRepo(t, srv, 2)
	err := repo.Blobs().Push(context.Background(), desc, bytes.NewReader(full[:5]))
	if err == nil {
		t.Fatal("expected size mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "uploaded 5 bytes, expected 11") {
		t.Fatalf("Push() error = %v, want uploaded 5 bytes, expected 11", err)
	}
	if errors.Is(err, content.ErrMismatchedDigest) {
		t.Errorf("Push() error = %v, should not report ErrMismatchedDigest for a short read", err)
	}
	if !reg.cancelled {
		t.Error("expected upload session to be cancelled on short read")
	}
}
