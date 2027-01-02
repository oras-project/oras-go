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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
)

type resumableTestRegistry struct {
	t           *testing.T
	sessionPath string

	mu            sync.Mutex
	methods       []string
	contentRanges []string
	auths         []string
	uploaded      []byte
	digestQuery   string
	cancelled     bool

	// Per-request hooks/overrides for testing resume scenarios.
	getRangeHeader       string // overrides Range header on GET when non-empty
	omitGetRange         bool   // omits Range header on GET even when uploaded is non-empty
	omitGetLocation      bool   // omits Location header on GET
	getLocationOverride  string // overrides Location header on GET
	getStatusOverride    int    // forces non-204 status on GET
	minChunkLength       int64
	failPATCHAfterChunks int // 1-based PATCH count to fail (0 disables)
	patchStatus          int // defaults to 503 when failPATCHAfterChunks triggers
	patchLocationPrefix  string
	failPOSTStatus       int
	failPUTStatus        int
	failDELETEStatus     int
	putDigestOverride    string
}

func (reg *resumableTestRegistry) handler() http.HandlerFunc {
	sessionPath := reg.sessionPath
	if sessionPath == "" {
		sessionPath = "/v2/test/blobs/uploads/session"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		reg.mu.Lock()
		reg.methods = append(reg.methods, r.Method)
		reg.auths = append(reg.auths, r.Header.Get("Authorization"))
		reg.mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/test/blobs/uploads/":
			if reg.failPOSTStatus != 0 {
				w.WriteHeader(reg.failPOSTStatus)
				return
			}
			if reg.minChunkLength > 0 {
				w.Header().Set(headerOCIChunkMinLength, fmt.Sprintf("%d", reg.minChunkLength))
			}
			w.Header().Set("Location", sessionPath)
			w.WriteHeader(http.StatusAccepted)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, sessionPath):
			if reg.getStatusOverride != 0 {
				w.WriteHeader(reg.getStatusOverride)
				return
			}
			reg.mu.Lock()
			uploadedLen := len(reg.uploaded)
			reg.mu.Unlock()
			if !reg.omitGetLocation {
				loc := sessionPath
				if reg.getLocationOverride != "" {
					loc = reg.getLocationOverride
				}
				w.Header().Set("Location", loc)
			}
			switch {
			case reg.omitGetRange:
			case reg.getRangeHeader != "":
				w.Header().Set("Range", reg.getRangeHeader)
			case uploadedLen == 0:
				w.Header().Set("Range", "0-0")
			default:
				w.Header().Set("Range", fmt.Sprintf("0-%d", uploadedLen-1))
			}
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, sessionPath):
			body := bytes.NewBuffer(nil)
			if _, err := body.ReadFrom(r.Body); err != nil {
				reg.t.Errorf("failed to read PATCH body: %v", err)
			}
			reg.mu.Lock()
			patchNum := 0
			for _, m := range reg.methods {
				if m == http.MethodPatch {
					patchNum++
				}
			}
			failAfter := reg.failPATCHAfterChunks
			failStatus := reg.patchStatus
			if failStatus == 0 {
				failStatus = http.StatusServiceUnavailable
			}
			if failAfter > 0 && patchNum == failAfter {
				reg.mu.Unlock()
				w.WriteHeader(failStatus)
				return
			}
			reg.contentRanges = append(reg.contentRanges, r.Header.Get("Content-Range"))
			reg.uploaded = append(reg.uploaded, body.Bytes()...)
			storedLen := len(reg.uploaded)
			loc := fmt.Sprintf("%s?seq=%d", sessionPath, patchNum)
			if reg.patchLocationPrefix != "" {
				loc = fmt.Sprintf("%s?seq=%d", reg.patchLocationPrefix, patchNum)
			}
			reg.mu.Unlock()
			w.Header().Set("Location", loc)
			w.Header().Set("Range", fmt.Sprintf("0-%d", storedLen-1))
			w.WriteHeader(http.StatusAccepted)

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, sessionPath):
			if reg.failPUTStatus != 0 {
				w.WriteHeader(reg.failPUTStatus)
				return
			}
			reg.mu.Lock()
			reg.digestQuery = r.URL.Query().Get("digest")
			retDigest := reg.digestQuery
			if reg.putDigestOverride != "" {
				retDigest = reg.putDigestOverride
			}
			reg.mu.Unlock()
			w.Header().Set("Docker-Content-Digest", retDigest)
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, sessionPath):
			if reg.failDELETEStatus != 0 {
				w.WriteHeader(reg.failDELETEStatus)
				return
			}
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

func (reg *resumableTestRegistry) methodList() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return slices.Clone(reg.methods)
}

func (reg *resumableTestRegistry) rangeList() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return slices.Clone(reg.contentRanges)
}

func (reg *resumableTestRegistry) authList() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return slices.Clone(reg.auths)
}

func TestRepository_ResumeBlobUpload_Acceptance(t *testing.T) {
	// Proves: a fresh Repository given the latest saved Location from a failed run
	// finishes the upload from the registry-reported offset with no new POST and
	// without resending bytes already accepted by the registry.
	reg := &resumableTestRegistry{
		t:                    t,
		failPATCHAfterChunks: 2, // first 4 bytes succeed, 2nd PATCH returns 503
		getLocationOverride:  "/v2/test/blobs/uploads/session?seq=1",
	}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world!") // 12 bytes -> 3 chunks of 4 bytes
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	ctx := context.Background()
	repo1 := newChunkedTestRepo(t, srv, 4)
	up1, err := repo1.NewBlobUpload(ctx)
	if err != nil {
		t.Fatalf("NewBlobUpload() error = %v", err)
	}
	if got := up1.Offset(); got != 0 {
		t.Fatalf("initial Offset() = %d, want 0", got)
	}

	err = up1.Upload(ctx, bytes.NewReader(blob))
	if err == nil {
		t.Fatal("expected PATCH error on second chunk, got nil")
	}
	if reg.cancelled {
		t.Fatal("session was cancelled on Upload failure; resumable upload must preserve session")
	}
	savedLoc := up1.Location()
	if !strings.HasSuffix(savedLoc, "/v2/test/blobs/uploads/session?seq=1") {
		t.Fatalf("saved Location() = %q, want suffix %q", savedLoc, "/v2/test/blobs/uploads/session?seq=1")
	}
	if got := up1.Offset(); got != 4 {
		t.Fatalf("Offset() after first chunk = %d, want 4", got)
	}

	// Fresh client instance with only savedLoc and blob source.
	repo2 := newChunkedTestRepo(t, srv, 4)
	up2, err := repo2.ResumeBlobUpload(ctx, savedLoc)
	if err != nil {
		t.Fatalf("ResumeBlobUpload() error = %v", err)
	}
	if got := up2.Offset(); got != 4 {
		t.Fatalf("resumed Offset() = %d, want 4", got)
	}

	if err := up2.UploadFrom(ctx, bytes.NewReader(blob)); err != nil {
		t.Fatalf("UploadFrom() error = %v", err)
	}
	if err := up2.Commit(ctx, desc); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
	if reg.digestQuery != desc.Digest.String() {
		t.Errorf("PUT digest = %q, want %q", reg.digestQuery, desc.Digest.String())
	}
	wantMethods := []string{
		http.MethodPost,
		http.MethodPatch, // chunk 1 (0-3)
		http.MethodPatch, // failed chunk 2
		http.MethodGet,   // resync after the failed PATCH
		http.MethodGet,   // ResumeBlobUpload status check (no second POST)
		http.MethodPatch, // chunk 2 (4-7)
		http.MethodPatch, // chunk 3 (8-11)
		http.MethodPut,   // Commit
	}
	if got := reg.methodList(); !slices.Equal(got, wantMethods) {
		t.Errorf("methods = %v, want %v", got, wantMethods)
	}
	wantRanges := []string{"0-3", "4-7", "8-11"}
	if got := reg.rangeList(); !slices.Equal(got, wantRanges) {
		t.Errorf("Content-Range sequence = %v, want %v (must not resend accepted bytes)", got, wantRanges)
	}
}

func TestRepository_NewBlobUpload_IncrementalAndCommit(t *testing.T) {
	ctx := context.Background()

	t.Run("incremental Upload and Commit SHA-512 with concurrent readers", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		part1 := []byte("hello ")
		part2 := []byte("world!")
		full := append(slices.Clone(part1), part2...)
		desc := ocispec.Descriptor{
			MediaType: "application/octet-stream",
			Digest:    digest.SHA512.FromBytes(full),
			Size:      int64(len(full)),
		}

		repo := newChunkedTestRepo(t, srv, 4)
		up, err := repo.NewBlobUpload(ctx)
		if err != nil {
			t.Fatalf("NewBlobUpload() error = %v", err)
		}

		done := make(chan struct{})
		go func() {
			for {
				select {
				case <-done:
					return
				default:
					_ = up.Location()
					_ = up.Offset()
				}
			}
		}()

		if err := up.Upload(ctx, bytes.NewReader(nil)); err != nil {
			close(done)
			t.Fatalf("empty Upload() error = %v", err)
		}
		if err := up.Upload(ctx, bytes.NewReader(part1)); err != nil {
			close(done)
			t.Fatalf("first Upload() error = %v", err)
		}
		if err := up.Upload(ctx, bytes.NewReader(part2)); err != nil {
			close(done)
			t.Fatalf("second Upload() error = %v", err)
		}
		close(done)

		if got := up.Offset(); got != int64(len(full)) {
			t.Fatalf("Offset() = %d, want %d", got, len(full))
		}
		if err := up.Commit(ctx, desc); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}
		if !bytes.Equal(reg.uploaded, full) {
			t.Errorf("uploaded = %q, want %q", reg.uploaded, full)
		}
	})

	t.Run("empty blob and default chunk size", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 0)
		up, err := repo.NewBlobUpload(ctx)
		if err != nil {
			t.Fatalf("NewBlobUpload() error = %v", err)
		}
		if up.up.chunk != defaultUnsafePushChunkSize {
			t.Errorf("chunk size = %d, want %d", up.up.chunk, defaultUnsafePushChunkSize)
		}
		emptyDesc := ocispec.Descriptor{
			MediaType: "application/octet-stream",
			Digest:    digest.FromBytes(nil),
			Size:      0,
		}
		if err := up.Commit(ctx, emptyDesc); err != nil {
			t.Fatalf("Commit(empty) error = %v", err)
		}
	})

	t.Run("resumed UploadFrom retry after partial failure seeks to committed offset", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t, failPATCHAfterChunks: 2}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		blob := []byte("0123456789abcdef")
		desc := ocispec.Descriptor{
			MediaType: "application/octet-stream",
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		repo := newChunkedTestRepo(t, srv, 4)
		up, err := repo.NewBlobUpload(ctx)
		if err != nil {
			t.Fatalf("NewBlobUpload() error = %v", err)
		}
		src := bytes.NewReader(blob)
		if err := up.UploadFrom(ctx, src); err == nil {
			t.Fatal("expected PATCH error on 2nd chunk")
		}
		if got := up.Offset(); got != 4 {
			t.Fatalf("Offset() = %d, want 4", got)
		}

		// Retry UploadFrom with hashValid already true.
		reg.failPATCHAfterChunks = 0
		if err := up.UploadFrom(ctx, src); err != nil {
			t.Fatalf("retry UploadFrom() error = %v", err)
		}
		if err := up.Commit(ctx, desc); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}
		if !bytes.Equal(reg.uploaded, blob) {
			t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
		}
	})

	t.Run("resumed session with manual Seek + Upload + Commit", func(t *testing.T) {
		blob := []byte("hello world!")
		reg := &resumableTestRegistry{
			t:        t,
			uploaded: slices.Clone(blob[:5]),
		}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		desc := ocispec.Descriptor{
			MediaType: "application/octet-stream",
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		repo := newChunkedTestRepo(t, srv, 3)
		up, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session")
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		src := bytes.NewReader(blob)
		if _, err := src.Seek(up.Offset(), io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if err := up.Upload(ctx, src); err != nil {
			t.Fatalf("Upload() error = %v", err)
		}
		if err := up.Commit(ctx, desc); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}
		if !bytes.Equal(reg.uploaded, blob) {
			t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
		}
	})
}

func TestRepository_ResumeBlobUpload_RangeAndStatusCases(t *testing.T) {
	ctx := context.Background()

	t.Run("absent Range starts at 0 and preserves query state when Location omitted", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t, omitGetRange: true, omitGetLocation: true}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 4)
		saved := srv.URL + "/v2/test/blobs/uploads/session?_state=secret-token"
		up, err := repo.ResumeBlobUpload(ctx, saved)
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		if up.Offset() != 0 {
			t.Errorf("Offset() = %d, want 0", up.Offset())
		}
		if up.Location() != saved {
			t.Errorf("Location() = %q, want %q", up.Location(), saved)
		}
	})

	t.Run("Range 0-0 resolves conservatively to offset 0", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t, getRangeHeader: "bytes=0-0"}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 4)
		up, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session")
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		if up.Offset() != 0 {
			t.Errorf("Offset() = %d, want 0", up.Offset())
		}
	})

	t.Run("bytes prefix non-zero Range resumes at end+1 and updates Location", func(t *testing.T) {
		reg := &resumableTestRegistry{
			t:                   t,
			uploaded:            []byte("hello"),
			getRangeHeader:      "bytes=0-4",
			getLocationOverride: "/v2/test/blobs/uploads/session?next=1",
		}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 4)
		up, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session")
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		if up.Offset() != 5 {
			t.Errorf("Offset() = %d, want 5", up.Offset())
		}
		if want := srv.URL + "/v2/test/blobs/uploads/session?next=1"; up.Location() != want {
			t.Errorf("Location() = %q, want %q", up.Location(), want)
		}
	})

	t.Run("invalid Location header in 204 returns error", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t, getLocationOverride: "http://[::1"}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 4)
		if _, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session"); err == nil {
			t.Fatal("expected invalid Location header error")
		}
	})

	t.Run("expired session 404 wraps ErrNotFound", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t, getStatusOverride: http.StatusNotFound}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 4)
		_, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session")
		if !errors.Is(err, errdef.ErrNotFound) {
			t.Errorf("ResumeBlobUpload() error = %v, want errdef.ErrNotFound", err)
		}
	})

	t.Run("unexpected 500 on GET returns error", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t, getStatusOverride: http.StatusInternalServerError}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 4)
		if _, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session"); err == nil {
			t.Fatal("expected 500 error, got nil")
		}
	})
}

func TestRepository_ResumeBlobUpload_LocationValidation(t *testing.T) {
	ctx := context.Background()
	repo, err := NewRepository("registry.example/test")
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	repo.Registry.Client = &auth.Client{
		Client: &http.Client{
			Transport: chunkedRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("unexpected HTTP request %s %s", req.Method, req.URL)
			}),
		},
	}

	invalid := []struct {
		name string
		loc  string
	}{
		{"empty", ""},
		{"relative path", "/v2/test/blobs/uploads/session"},
		{"invalid URL", "http://[::1"},
		{"ftp scheme", "ftp://registry.example/v2/test/blobs/uploads/session"},
		{"https downgrade to http", "http://registry.example/v2/test/blobs/uploads/session"},
		{"userinfo present", "https://user:pass@registry.example/v2/test/blobs/uploads/session"},
		{"path traversal", "https://registry.example/v2/test/blobs/uploads/../../other"},
		{"encoded path traversal", "https://registry.example/v2/test/blobs/uploads/%2e%2e/other"},
		{"wrong repo on same host", "https://registry.example/v2/other/blobs/uploads/session"},
		{"manifest endpoint on same host", "https://registry.example/v2/test/manifests/latest"},
		{"wrong repo behind double slash", "https://registry.example//v2/other/blobs/uploads/session"},
		{"wrong repo behind dot segment", "https://registry.example/./v2/other/blobs/uploads/session"},
		{"root path on same host", "https://registry.example/"},
		{"wrong repo with singular upload path", "https://registry.example/v2/other/blobs/upload/session"},
		{"unknown blobs endpoint", "https://registry.example/v2/test/blobs/uploadx/session"},
		{"empty session id with singular upload path", "https://registry.example/v2/test/blobs/upload/"},
		{"foreign host empty session id", "https://uploads.example/v2/test/blobs/upload/"},
		{"empty session id", "https://registry.example/v2/test/blobs/uploads/"},
		{"foreign host root path", "https://uploads.example/"},
		{"foreign host /v2 non-upload path", "https://uploads.example/v2/test/manifests/latest"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := repo.ResumeBlobUpload(ctx, tt.loc); err == nil {
				t.Errorf("ResumeBlobUpload(%q) succeeded, expected rejection", tt.loc)
			}
		})
	}
}

func TestRepository_ResumeBlobUpload_ForeignHostAndRedirect(t *testing.T) {
	ctx := context.Background()
	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	t.Run("foreign host gets no cached registry token and authenticates independently", func(t *testing.T) {
		uploadAuthHits := 0
		uploadAuthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			uploadAuthHits++
			if _, err := fmt.Fprint(w, `{"access_token":"upload-host-token"}`); err != nil {
				t.Errorf("upload token write failed: %v", err)
			}
		}))
		defer uploadAuthSrv.Close()

		uploads := &resumableTestRegistry{
			t:               t,
			uploaded:        slices.Clone(blob[:5]),
			omitGetLocation: true,
		}
		uploadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer upload-host-token" {
				if got != "" {
					t.Errorf("upload host received unexpected Authorization %q (leaked registry token?)", got)
				}
				w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", uploadAuthSrv.URL, "uploads", "repository:test:pull"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			uploads.handler().ServeHTTP(w, r)
		}))
		defer uploadSrv.Close()

		regAuthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := fmt.Fprint(w, `{"access_token":"registry-secret-token"}`); err != nil {
				t.Errorf("registry token write failed: %v", err)
			}
		}))
		defer regAuthSrv.Close()

		regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer registry-secret-token" {
				w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", regAuthSrv.URL, "registry", "repository:test:pull,push"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/v2/test/blobs/uploads/" {
				w.Header().Set("Location", "/v2/test/blobs/uploads/reg-session")
				w.WriteHeader(http.StatusAccepted)
				return
			}
			t.Errorf("unexpected registry request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer regSrv.Close()

		repo := newChunkedTestRepo(t, regSrv, 3)
		// Populate auth.Cache with the registry's bearer token first.
		cache := auth.NewCache()
		repo.Registry.Client = &auth.Client{
			Client: &http.Client{},
			Cache:  cache,
		}
		if upReg, err := repo.NewBlobUpload(ctx); err != nil {
			t.Fatalf("priming NewBlobUpload() error = %v", err)
		} else if upReg.up.auth != "Bearer registry-secret-token" {
			t.Fatalf("expected registry token to be cached, got %q", upReg.up.auth)
		}

		// Reopen foreign upload host location on the same auth-cached repo.
		up, err := repo.ResumeBlobUpload(ctx, uploadSrv.URL+"/v2/test/blobs/uploads/session")
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		if err := up.UploadFrom(ctx, bytes.NewReader(blob)); err != nil {
			t.Fatalf("UploadFrom() error = %v", err)
		}
		if err := up.Commit(ctx, desc); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}
		if uploadAuthHits != 1 {
			t.Errorf("upload host token hits = %d, want 1", uploadAuthHits)
		}
		for i, a := range uploads.authList() {
			if a == "Bearer registry-secret-token" {
				t.Errorf("upload host request %d leaked registry token", i)
			}
		}
		if !bytes.Equal(uploads.uploaded, blob) {
			t.Errorf("uploaded = %q, want %q", uploads.uploaded, blob)
		}
	})

	t.Run("GET redirect from registry to upload host updates session and pre-authorizes", func(t *testing.T) {
		uploads := &resumableTestRegistry{
			t:               t,
			uploaded:        slices.Clone(blob[:5]),
			omitGetLocation: true,
		}
		uploadSrv := httptest.NewServer(uploads.handler())
		defer uploadSrv.Close()

		regHits := 0
		regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			regHits++
			if r.Method == http.MethodGet && r.URL.Path == "/v2/test/blobs/uploads/session" {
				http.Redirect(w, r, uploadSrv.URL+"/v2/test/blobs/uploads/session", http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(http.StatusForbidden)
			t.Errorf("unexpected registry request after redirect: %s %s", r.Method, r.URL)
		}))
		defer regSrv.Close()

		repo := newChunkedTestRepo(t, regSrv, 3)
		up, err := repo.ResumeBlobUpload(ctx, regSrv.URL+"/v2/test/blobs/uploads/session")
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		if !strings.HasPrefix(up.Location(), uploadSrv.URL) {
			t.Fatalf("Location() after redirect = %q, want uploadSrv host %q", up.Location(), uploadSrv.URL)
		}
		if err := up.UploadFrom(ctx, bytes.NewReader(blob)); err != nil {
			t.Fatalf("UploadFrom() error = %v", err)
		}
		if err := up.Commit(ctx, desc); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}
		if regHits != 1 {
			t.Errorf("registry request count = %d, want 1", regHits)
		}
		if !bytes.Equal(uploads.uploaded, blob) {
			t.Errorf("uploaded = %q, want %q", uploads.uploaded, blob)
		}
	})

	t.Run("NewBlobUpload cross-host POST pre-authorizes upload host", func(t *testing.T) {
		uploads := &resumableTestRegistry{t: t}
		uploadSrv := httptest.NewServer(uploads.handler())
		defer uploadSrv.Close()

		regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/v2/test/blobs/uploads/" {
				w.Header().Set("Location", uploadSrv.URL+"/v2/test/blobs/uploads/session")
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		}))
		defer regSrv.Close()

		repo := newChunkedTestRepo(t, regSrv, 3)
		up, err := repo.NewBlobUpload(ctx)
		if err != nil {
			t.Fatalf("NewBlobUpload() error = %v", err)
		}
		if err := up.Upload(ctx, bytes.NewReader(blob)); err != nil {
			t.Fatalf("Upload() error = %v", err)
		}
		if err := up.Commit(ctx, desc); err != nil {
			t.Fatalf("Commit() error = %v", err)
		}
		if !bytes.Equal(uploads.uploaded, blob) {
			t.Errorf("uploaded = %q, want %q", uploads.uploaded, blob)
		}
	})
}

func TestRepository_ResumeBlobUpload_TokenRefreshOn401(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	tokenNum := 0
	validToken := ""

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokenNum++
		validToken = fmt.Sprintf("resumed-token-%d", tokenNum)
		tok := validToken
		mu.Unlock()
		if _, err := fmt.Fprintf(w, `{"access_token":%q}`, tok); err != nil {
			t.Errorf("token write failed: %v", err)
		}
	}))
	defer authSrv.Close()

	blob := []byte("hello world")
	reg := &resumableTestRegistry{
		t:        t,
		uploaded: slices.Clone(blob[:5]),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		want := ""
		if validToken != "" {
			want = "Bearer " + validToken
		}
		mu.Unlock()
		if want == "" || r.Header.Get("Authorization") != want {
			w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", authSrv.URL, "reg", "repository:test:pull,push"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reg.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	repo := newChunkedTestRepo(t, srv, 3)
	up, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session")
	if err != nil {
		t.Fatalf("ResumeBlobUpload() error = %v", err)
	}
	if err := up.UploadFrom(ctx, bytes.NewReader(blob)); err != nil {
		t.Fatalf("UploadFrom() error = %v", err)
	}
	if err := up.Commit(ctx, desc); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if tokenNum == 0 {
		t.Error("expected bearer token endpoint to be called on 401")
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_BlobUpload_SourceError(t *testing.T) {
	// io.ErrUnexpectedEOF is what a truncated HTTP response body or gzip stream
	// returns. It must not be taken for the end of the content.
	readErr := errors.New("read failed")
	for _, tt := range []struct {
		name       string
		source     io.Reader
		wantErr    error
		wantOffset int64
	}{
		{"truncated within a chunk", io.MultiReader(strings.NewReader("hello"), &errReader{err: io.ErrUnexpectedEOF}), io.ErrUnexpectedEOF, 4},
		{"truncated on a chunk boundary", io.MultiReader(strings.NewReader("hell"), &errReader{err: io.ErrUnexpectedEOF}), io.ErrUnexpectedEOF, 4},
		{"truncated before the first byte", &errReader{err: io.ErrUnexpectedEOF}, io.ErrUnexpectedEOF, 0},
		{"error with the last bytes of a chunk", &unsafeFinalErrorReader{data: []byte("hell"), err: readErr}, readErr, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			reg := &resumableTestRegistry{t: t}
			srv := httptest.NewServer(reg.handler())
			defer srv.Close()

			up, err := newChunkedTestRepo(t, srv, 4).NewBlobUpload(ctx)
			if err != nil {
				t.Fatalf("NewBlobUpload() error = %v", err)
			}
			if err := up.Upload(ctx, tt.source); !errors.Is(err, tt.wantErr) {
				t.Fatalf("Upload() error = %v, want %v", err, tt.wantErr)
			}
			if got := up.Offset(); got != tt.wantOffset {
				t.Errorf("Offset() = %d, want %d", got, tt.wantOffset)
			}
			if reg.cancelled {
				t.Error("session was cancelled on a source error")
			}

			// The session can still be completed from Offset.
			blob := []byte("hello world")
			if err := up.UploadFrom(ctx, bytes.NewReader(blob)); err != nil {
				t.Fatalf("UploadFrom() error = %v", err)
			}
			desc := ocispec.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}
			if err := up.Commit(ctx, desc); err != nil {
				t.Fatalf("Commit() error = %v", err)
			}
			if !bytes.Equal(reg.uploaded, blob) {
				t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
			}
		})
	}
}

func TestRepository_ResumeBlobUpload_DigestAndSizeMismatches(t *testing.T) {
	ctx := context.Background()

	t.Run("prefix mismatch caught locally by Commit before PUT", func(t *testing.T) {
		reg := &resumableTestRegistry{
			t:        t,
			uploaded: []byte("hello"),
		}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		original := []byte("hello world")
		corruptedLocal := []byte("Xello world")
		desc := ocispec.Descriptor{
			MediaType: "application/octet-stream",
			Digest:    digest.FromBytes(original),
			Size:      int64(len(original)),
		}

		repo := newChunkedTestRepo(t, srv, 3)
		up, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session")
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		if err := up.UploadFrom(ctx, bytes.NewReader(corruptedLocal)); err != nil {
			t.Fatalf("UploadFrom() error = %v", err)
		}
		err = up.Commit(ctx, desc)
		if !errors.Is(err, content.ErrMismatchedDigest) {
			t.Fatalf("Commit() error = %v, want content.ErrMismatchedDigest", err)
		}
		if slices.Contains(reg.methodList(), http.MethodPut) {
			t.Error("Commit() sent PUT despite local digest mismatch")
		}
	})

	t.Run("short source smaller than registry offset rejected before PATCH", func(t *testing.T) {
		reg := &resumableTestRegistry{
			t:        t,
			uploaded: []byte("hello world"),
		}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 3)
		up, err := repo.ResumeBlobUpload(ctx, srv.URL+"/v2/test/blobs/uploads/session")
		if err != nil {
			t.Fatalf("ResumeBlobUpload() error = %v", err)
		}
		err = up.UploadFrom(ctx, bytes.NewReader([]byte("hi")))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("UploadFrom() error = %v, want io.ErrUnexpectedEOF", err)
		}
		if slices.Contains(reg.methodList(), http.MethodPatch) {
			t.Error("UploadFrom() sent PATCH despite short source")
		}
	})

	t.Run("Commit validates digest format, algorithm, and size", func(t *testing.T) {
		reg := &resumableTestRegistry{t: t}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		repo := newChunkedTestRepo(t, srv, 2)
		up, err := repo.NewBlobUpload(ctx)
		if err != nil {
			t.Fatalf("NewBlobUpload() error = %v", err)
		}
		if err := up.Upload(ctx, bytes.NewReader([]byte("hello"))); err != nil {
			t.Fatalf("Upload() error = %v", err)
		}
		if err := up.Commit(ctx, ocispec.Descriptor{Digest: "unsupported:abc", Size: 5}); !errors.Is(err, errdef.ErrUnsupported) {
			t.Errorf("unsupported digest error = %v, want errdef.ErrUnsupported", err)
		}
		if err := up.Commit(ctx, ocispec.Descriptor{Digest: "not-a-digest", Size: 5}); !errors.Is(err, errdef.ErrInvalidDigest) {
			t.Errorf("invalid digest error = %v, want errdef.ErrInvalidDigest", err)
		}
		if err := up.Commit(ctx, ocispec.Descriptor{Digest: digest.FromBytes([]byte("hello")), Size: 99}); err == nil {
			t.Error("expected size mismatch error")
		}
	})

	t.Run("Commit failure keeps session alive and preserves clean Location", func(t *testing.T) {
		reg := &resumableTestRegistry{
			t:             t,
			failPUTStatus: http.StatusServiceUnavailable,
		}
		srv := httptest.NewServer(reg.handler())
		defer srv.Close()

		blob := []byte("hello")
		desc := ocispec.Descriptor{
			MediaType: "application/octet-stream",
			Digest:    digest.FromBytes(blob),
			Size:      int64(len(blob)),
		}
		repo := newChunkedTestRepo(t, srv, 2)
		up, err := repo.NewBlobUpload(ctx)
		if err != nil {
			t.Fatalf("NewBlobUpload() error = %v", err)
		}
		if err := up.Upload(ctx, bytes.NewReader(blob)); err != nil {
			t.Fatalf("Upload() error = %v", err)
		}
		if err := up.Commit(ctx, desc); err == nil {
			t.Fatal("expected Commit() error on 503 PUT, got nil")
		}
		if reg.cancelled {
			t.Error("Commit() failure must not cancel resumable upload session")
		}
		if strings.Contains(up.Location(), "digest=") {
			t.Errorf("Location() after failed Commit mutated with digest query: %q", up.Location())
		}

		// Recovery works after registry issue clears; second Commit after success fails cleanly.
		reg.failPUTStatus = 0
		if err := up.Commit(ctx, desc); err != nil {
			t.Fatalf("retry Commit() error = %v", err)
		}
		if err := up.Commit(ctx, desc); !errors.Is(err, errBlobUploadCommitted) {
			t.Errorf("second Commit() error = %v, want %v", err, errBlobUploadCommitted)
		}
		if err := up.Cancel(ctx); !errors.Is(err, errBlobUploadCommitted) {
			t.Errorf("Cancel() after Commit error = %v, want %v", err, errBlobUploadCommitted)
		}
	})
}

func TestRepository_BlobUpload_CancelAndStateGuards(t *testing.T) {
	ctx := context.Background()
	reg := &resumableTestRegistry{t: t}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	// Nil guards never panic.
	var nilUp *BlobUpload
	if nilUp.Location() != "" || nilUp.Offset() != 0 {
		t.Error("nil BlobUpload should return empty Location and 0 Offset")
	}
	if err := nilUp.Upload(ctx, bytes.NewReader(nil)); !errors.Is(err, errBlobUploadNil) {
		t.Errorf("nil Upload error = %v, want %v", err, errBlobUploadNil)
	}
	if err := nilUp.UploadFrom(ctx, bytes.NewReader(nil)); !errors.Is(err, errBlobUploadNil) {
		t.Errorf("nil UploadFrom error = %v, want %v", err, errBlobUploadNil)
	}
	if err := nilUp.Commit(ctx, ocispec.Descriptor{}); !errors.Is(err, errBlobUploadNil) {
		t.Errorf("nil Commit error = %v, want %v", err, errBlobUploadNil)
	}
	if err := nilUp.Cancel(ctx); !errors.Is(err, errBlobUploadNil) {
		t.Errorf("nil Cancel error = %v, want %v", err, errBlobUploadNil)
	}

	repo := newChunkedTestRepo(t, srv, 2)
	up, err := repo.NewBlobUpload(ctx)
	if err != nil {
		t.Fatalf("NewBlobUpload() error = %v", err)
	}
	if err := up.Upload(ctx, nil); err == nil {
		t.Error("expected error for nil reader")
	}
	if err := up.UploadFrom(ctx, nil); err == nil {
		t.Error("expected error for nil read seeker")
	}
	if err := up.Upload(ctx, bytes.NewReader([]byte("he"))); err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	if err := up.Cancel(ctx); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	if !reg.cancelled {
		t.Error("expected DELETE to cancel upload session")
	}
	if err := up.Cancel(ctx); err != nil {
		t.Errorf("second Cancel() error = %v, want nil", err)
	}
	if err := up.Upload(ctx, bytes.NewReader([]byte("x"))); !errors.Is(err, errBlobUploadCancelled) {
		t.Errorf("Upload() after Cancel error = %v, want %v", err, errBlobUploadCancelled)
	}
	if err := up.UploadFrom(ctx, bytes.NewReader([]byte("x"))); !errors.Is(err, errBlobUploadCancelled) {
		t.Errorf("UploadFrom() after Cancel error = %v, want %v", err, errBlobUploadCancelled)
	}
	if err := up.Commit(ctx, ocispec.Descriptor{Digest: digest.FromBytes([]byte("he")), Size: 2}); !errors.Is(err, errBlobUploadCancelled) {
		t.Errorf("Commit() after Cancel error = %v, want %v", err, errBlobUploadCancelled)
	}

	// Cancel returning 404 surfaces errdef.ErrNotFound.
	reg2 := &resumableTestRegistry{t: t, failDELETEStatus: http.StatusNotFound}
	srv2 := httptest.NewServer(reg2.handler())
	defer srv2.Close()
	repo2 := newChunkedTestRepo(t, srv2, 2)
	up2, err := repo2.NewBlobUpload(ctx)
	if err != nil {
		t.Fatalf("NewBlobUpload() error = %v", err)
	}
	if err := up2.Cancel(ctx); !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Cancel() 404 error = %v, want errdef.ErrNotFound", err)
	}

	// Cancel returning 500 keeps session non-cancelled so caller can inspect/retry.
	reg3 := &resumableTestRegistry{t: t, failDELETEStatus: http.StatusInternalServerError}
	srv3 := httptest.NewServer(reg3.handler())
	defer srv3.Close()
	repo3 := newChunkedTestRepo(t, srv3, 2)
	up3, err := repo3.NewBlobUpload(ctx)
	if err != nil {
		t.Fatalf("NewBlobUpload() error = %v", err)
	}
	if err := up3.Cancel(ctx); err == nil {
		t.Fatal("expected Cancel() 500 error")
	}
	if up3.cancelled {
		t.Error("500 DELETE should not mark session cancelled")
	}
}

func TestRepository_BlobUpload_PolicyAndValidation(t *testing.T) {
	ctx := context.Background()
	repo := newRejectPolicyRepo(t)
	_, err := repo.NewBlobUpload(ctx)
	assertPolicyDenied(t, err, "NewBlobUpload()")

	_, err = repo.ResumeBlobUpload(ctx, "https://localhost:5000/v2/test/repo/blobs/uploads/s")
	assertPolicyDenied(t, err, "ResumeBlobUpload()")

	// Canceled context rejected before HTTP calls.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	regCanceled, _ := NewRepository("registry.example/test")
	if _, err := regCanceled.NewBlobUpload(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Errorf("NewBlobUpload(canceled) = %v, want context.Canceled", err)
	}
	if _, err := regCanceled.ResumeBlobUpload(canceledCtx, "https://registry.example/v2/test/blobs/uploads/s"); !errors.Is(err, context.Canceled) {
		t.Errorf("ResumeBlobUpload(canceled) = %v, want context.Canceled", err)
	}

	// OCI-Chunk-Min-Length > maxChunkMinLength cancels and errors.
	reg := &resumableTestRegistry{t: t, minChunkLength: maxChunkMinLength + 1}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()
	repo2 := newChunkedTestRepo(t, srv, 4)
	_, err = repo2.NewBlobUpload(ctx)
	if err == nil {
		t.Fatal("expected error for oversized OCI-Chunk-Min-Length")
	}
	if want := fmt.Sprintf("set MaxChunkSize to at least %d", maxChunkMinLength+1); !strings.Contains(err.Error(), want) {
		t.Errorf("NewBlobUpload() error = %q, want it to contain %q", err, want)
	}
	assertChunkMinLengthError(t, err, maxChunkMinLength+1, maxChunkMinLength)

	// A MaxChunkSize above maxChunkMinLength raises the limit.
	repo2.MaxChunkSize = maxChunkMinLength + 1
	reg.minChunkLength = maxChunkMinLength + 2
	_, err = repo2.NewBlobUpload(ctx)
	assertChunkMinLengthError(t, err, maxChunkMinLength+2, maxChunkMinLength+1)
	if !reg.cancelled {
		t.Error("expected session cancel when advertised minimum chunk size exceeds ceiling")
	}

	// POST failure surfaces error cleanly.
	reg4 := &resumableTestRegistry{t: t, failPOSTStatus: http.StatusForbidden}
	srv4 := httptest.NewServer(reg4.handler())
	defer srv4.Close()
	repo4 := newChunkedTestRepo(t, srv4, 4)
	if _, err := repo4.NewBlobUpload(ctx); err == nil {
		t.Fatal("expected POST 403 error")
	}
}

func TestParseResumeOffset(t *testing.T) {
	if got := parseResumeOffset("0-9223372036854775807"); got != 0 {
		t.Errorf("parseResumeOffset(max int64) = %d, want 0", got)
	}
	tests := []struct {
		header string
		want   int64
	}{
		{"", 0},
		{"0-0", 0},
		{"bytes=0-0", 0},
		{"0-1", 2},
		{"bytes=0-1023", 1024},
		{" 0-4 ", 5},
		{"5-10", 0},
		{"0-abc", 0},
		{"0-", 0},
		{"invalid", 0},
	}
	for _, tt := range tests {
		if got := parseResumeOffset(tt.header); got != tt.want {
			t.Errorf("parseResumeOffset(%q) = %d, want %d", tt.header, got, tt.want)
		}
	}
}

func TestRepository_BlobUpload_CommitDigestHeaderMismatch(t *testing.T) {
	ctx := context.Background()
	blob := []byte("hello")
	reg := &resumableTestRegistry{
		t:                 t,
		putDigestOverride: digest.FromString("other").String(),
	}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	up, err := newChunkedTestRepo(t, srv, 4).NewBlobUpload(ctx)
	if err != nil {
		t.Fatalf("NewBlobUpload() error = %v", err)
	}
	if err := up.Upload(ctx, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	desc := ocispec.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	if err := up.Commit(ctx, desc); err == nil || errors.Is(err, errBlobUploadCommitted) {
		t.Fatalf("Commit() error = %v, want digest header mismatch", err)
	}

	// The 201 ended the session, so nothing more may be sent to it.
	before := len(reg.methodList())
	if err := up.Commit(ctx, desc); !errors.Is(err, errBlobUploadCommitted) {
		t.Errorf("second Commit() error = %v, want %v", err, errBlobUploadCommitted)
	}
	if err := up.Upload(ctx, bytes.NewReader(blob)); !errors.Is(err, errBlobUploadCommitted) {
		t.Errorf("Upload() error = %v, want %v", err, errBlobUploadCommitted)
	}
	if err := up.Cancel(ctx); !errors.Is(err, errBlobUploadCommitted) {
		t.Errorf("Cancel() error = %v, want %v", err, errBlobUploadCommitted)
	}
	if got := len(reg.methodList()); got != before {
		t.Errorf("requests after commit = %d, want 0", got-before)
	}
}

func TestRepository_BlobUpload_ResyncAfterFailedPATCH(t *testing.T) {
	const sessionPath = "/v2/test/blobs/uploads/session"
	blob := []byte("hello world!") // 3 chunks of 4 bytes; the second PATCH fails
	desc := ocispec.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}

	dropConn := func(http.ResponseWriter) { panic(http.ErrAbortHandler) }
	tests := []struct {
		name       string
		stored     int                       // bytes of the failing chunk the registry keeps
		respond    func(http.ResponseWriter) // response to the failing PATCH
		cancelCtx  bool                      // cancel the upload's context during the PATCH
		getStatus  int                       // status GET override
		getRange   string                    // status GET Range override
		getLoc     string                    // status GET Location override
		wantOffset int64
		wantQuery  string
	}{
		{name: "response lost, chunk stored", stored: 4, respond: dropConn, wantOffset: 8, wantQuery: "seq=2"},
		{name: "response lost, chunk partly stored", stored: 2, respond: dropConn, wantOffset: 6, wantQuery: "seq=2"},
		{name: "response lost, chunk not stored", stored: 0, respond: dropConn, wantOffset: 4, wantQuery: "seq=2"},
		{name: "context canceled, chunk stored", stored: 4, respond: dropConn, cancelCtx: true, wantOffset: 8, wantQuery: "seq=2"},
		{name: "gateway error, chunk stored", stored: 4, respond: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
		}, wantOffset: 8, wantQuery: "seq=2"},
		{name: "accepted without Location", stored: 4, respond: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusAccepted)
		}, wantOffset: 8, wantQuery: "seq=2"},
		{name: "accepted with short Range", stored: 2, respond: func(w http.ResponseWriter) {
			w.Header().Set("Location", sessionPath+"?seq=2")
			w.Header().Set("Range", "0-5")
			w.WriteHeader(http.StatusAccepted)
		}, wantOffset: 6, wantQuery: "seq=2"},
		{name: "status request fails", stored: 4, respond: dropConn, getStatus: http.StatusInternalServerError, wantOffset: 4, wantQuery: "seq=1"},
		{name: "ambiguous status Range", stored: 4, respond: dropConn, getRange: "0-0", wantOffset: 4, wantQuery: "seq=1"},
		{name: "status Range beyond sent bytes", stored: 4, respond: dropConn, getRange: "0-99", wantOffset: 4, wantQuery: "seq=1"},
		{name: "invalid status Location", stored: 4, respond: dropConn, getLoc: "http://%zz", wantOffset: 4, wantQuery: "seq=1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reg := &resumableTestRegistry{
				t:                   t,
				getStatusOverride:   tt.getStatus,
				getRangeHeader:      tt.getRange,
				getLocationOverride: sessionPath + "?seq=2",
			}
			if tt.getLoc != "" {
				reg.getLocationOverride = tt.getLoc
			}
			next := reg.handler()
			var patches atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || patches.Add(1) != 2 {
					next.ServeHTTP(w, r)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("failed to read PATCH body: %v", err)
				}
				reg.mu.Lock()
				reg.uploaded = append(reg.uploaded, body[:tt.stored]...)
				reg.mu.Unlock()
				if tt.cancelCtx {
					cancel()
				}
				tt.respond(w)
			}))
			defer srv.Close()

			up, err := newChunkedTestRepo(t, srv, 4).NewBlobUpload(ctx)
			if err != nil {
				t.Fatalf("NewBlobUpload() error = %v", err)
			}
			src := bytes.NewReader(blob)
			if err := up.UploadFrom(ctx, src); err == nil {
				t.Fatal("UploadFrom() error = nil, want PATCH failure")
			}
			if got := up.Offset(); got != tt.wantOffset {
				t.Errorf("Offset() = %d, want %d", got, tt.wantOffset)
			}
			if want := srv.URL + sessionPath + "?" + tt.wantQuery; up.Location() != want {
				t.Errorf("Location() = %q, want %q", up.Location(), want)
			}
			if slices.Contains(reg.methodList(), http.MethodDelete) {
				t.Error("failed upload cancelled the session")
			}
			if tt.wantQuery == "seq=1" {
				return // not resynced; the state is the last confirmed one
			}

			// Retrying on the same session neither resends nor skips bytes, and
			// the local digest covers the bytes confirmed by the resync.
			if err := up.UploadFrom(context.Background(), src); err != nil {
				t.Fatalf("retry UploadFrom() error = %v", err)
			}
			if err := up.Commit(context.Background(), desc); err != nil {
				t.Fatalf("Commit() error = %v", err)
			}
			if !bytes.Equal(reg.uploaded, blob) {
				t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
			}
		})
	}
}

func TestRepository_ResumeBlobUpload_OpaqueSameHostLocation(t *testing.T) {
	// A registry may issue session URLs outside /v2/ on its own host. The
	// Location of such a session must be accepted when resuming it.
	ctx := context.Background()
	reg := &resumableTestRegistry{t: t, sessionPath: "/artifacts-uploads/namespaces/p/uploads/session"}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()

	blob := []byte("hello world!")
	repo := newChunkedTestRepo(t, srv, 4)
	up, err := repo.NewBlobUpload(ctx)
	if err != nil {
		t.Fatalf("NewBlobUpload() error = %v", err)
	}
	if err := up.Upload(ctx, bytes.NewReader(blob[:8])); err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	resumed, err := repo.ResumeBlobUpload(ctx, up.Location())
	if err != nil {
		t.Fatalf("ResumeBlobUpload() error = %v", err)
	}
	if err := resumed.UploadFrom(ctx, bytes.NewReader(blob)); err != nil {
		t.Fatalf("UploadFrom() error = %v", err)
	}
	if err := resumed.Commit(ctx, ocispec.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if !bytes.Equal(reg.uploaded, blob) {
		t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
	}
}

func TestRepository_ResumeBlobUpload_InvalidLocationNotInError(t *testing.T) {
	repo, err := NewRepository("registry.example/test")
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	for _, loc := range []string{
		"/v2/test/blobs/uploads/session?_state=secret",
		"https://registry.example/%zz?_state=secret",
		"https://uploads.example/?_state=secret",
	} {
		_, err := repo.ResumeBlobUpload(context.Background(), loc)
		if err == nil {
			t.Errorf("ResumeBlobUpload(%q) error = nil, want rejection", loc)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("ResumeBlobUpload(%q) error exposes session state: %v", loc, err)
		}
	}
}

func TestBlobUpload_ChunkSize(t *testing.T) {
	var nilUp *BlobUpload
	if got := nilUp.ChunkSize(); got != 0 {
		t.Errorf("nil ChunkSize() = %d, want 0", got)
	}

	ctx := context.Background()
	reg := &resumableTestRegistry{t: t, minChunkLength: 8}
	srv := httptest.NewServer(reg.handler())
	defer srv.Close()
	up, err := newChunkedTestRepo(t, srv, 4).NewBlobUpload(ctx)
	if err != nil {
		t.Fatalf("NewBlobUpload() error = %v", err)
	}
	if got := up.ChunkSize(); got != 8 {
		t.Fatalf("ChunkSize() = %d, want the advertised minimum 8", got)
	}

	// Parts sized by ChunkSize leave only the last chunk short.
	blob := []byte("0123456789abcdefghij")
	for part := range slices.Chunk(blob, int(up.ChunkSize())) {
		if err := up.Upload(ctx, bytes.NewReader(part)); err != nil {
			t.Fatalf("Upload() error = %v", err)
		}
	}
	if got, want := reg.rangeList(), []string{"0-7", "8-15", "16-19"}; !slices.Equal(got, want) {
		t.Errorf("Content-Range sequence = %v, want %v", got, want)
	}
	if err := up.Commit(ctx, ocispec.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
}

func TestRepository_ResumeBlobUpload_SingularUploadPath(t *testing.T) {
	// GHCR issues session URLs under "/blobs/upload/".
	ctx := context.Background()
	blob := []byte("hello world!")
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign host %v", foreign), func(t *testing.T) {
			reg := &resumableTestRegistry{t: t, sessionPath: "/v2/test/blobs/upload/session"}
			srv := httptest.NewServer(reg.handler())
			defer srv.Close()
			up, err := newChunkedTestRepo(t, srv, 4).NewBlobUpload(ctx)
			if err != nil {
				t.Fatalf("NewBlobUpload() error = %v", err)
			}
			if err := up.Upload(ctx, bytes.NewReader(blob[:8])); err != nil {
				t.Fatalf("Upload() error = %v", err)
			}

			repo := newChunkedTestRepo(t, srv, 4)
			if foreign {
				other := httptest.NewServer(http.NotFoundHandler())
				defer other.Close()
				repo = newChunkedTestRepo(t, other, 4)
			}
			resumed, err := repo.ResumeBlobUpload(ctx, up.Location())
			if err != nil {
				t.Fatalf("ResumeBlobUpload() error = %v", err)
			}
			if err := resumed.UploadFrom(ctx, bytes.NewReader(blob)); err != nil {
				t.Fatalf("UploadFrom() error = %v", err)
			}
			if err := resumed.Commit(ctx, ocispec.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}); err != nil {
				t.Fatalf("Commit() error = %v", err)
			}
			if !bytes.Equal(reg.uploaded, blob) {
				t.Errorf("uploaded = %q, want %q", reg.uploaded, blob)
			}
		})
	}
}

func TestRepository_BlobUpload_RefreshedTokenKeepsPush(t *testing.T) {
	// The token expires after the session is opened, and the registry's
	// challenge names only pull. The refreshed token must still allow push.
	ctx := context.Background()
	blob := []byte("abc")
	ops := map[string]func(*BlobUpload) error{
		"Upload":     func(up *BlobUpload) error { return up.Upload(ctx, bytes.NewReader(blob)) },
		"UploadFrom": func(up *BlobUpload) error { return up.UploadFrom(ctx, bytes.NewReader(blob)) },
		"Commit": func(up *BlobUpload) error {
			return up.Commit(ctx, ocispec.Descriptor{Digest: digest.FromBytes(nil)})
		},
		"Cancel": func(up *BlobUpload) error { return up.Cancel(ctx) },
	}
	for name, op := range ops {
		for _, foreign := range []bool{false, true} {
			for _, sessionPath := range []string{"/v2/test/blobs/uploads/session", "/v2/test/blobs/upload/session"} {
				t.Run(fmt.Sprintf("%s foreign=%v %s", name, foreign, sessionPath), func(t *testing.T) {
					var mu sync.Mutex
					issued, expired := 0, 0
					tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						issued++
						access := "pull"
						if slices.Contains(r.URL.Query()["scope"], "repository:test:pull,push") {
							access = "push"
						}
						if _, err := fmt.Fprintf(w, `{"access_token":"%s-%d"}`, access, issued); err != nil {
							t.Errorf("token write failed: %v", err)
						}
					}))
					defer tokenSrv.Close()

					reg := &resumableTestRegistry{t: t, sessionPath: sessionPath}
					next := reg.handler()
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var access string
						var n int
						_, _ = fmt.Sscanf(strings.Replace(r.Header.Get("Authorization"), "-", " ", 1), "Bearer %s %d", &access, &n)
						mu.Lock()
						valid := n > expired
						mu.Unlock()
						switch {
						case !valid:
							w.Header().Set("Www-Authenticate", fmt.Sprintf("Bearer realm=%q,service=%q,scope=%q", tokenSrv.URL, "reg", "repository:test:pull"))
							w.WriteHeader(http.StatusUnauthorized)
						case access != "push" && r.Method != http.MethodGet:
							w.WriteHeader(http.StatusForbidden)
						default:
							next(w, r)
						}
					}))
					defer srv.Close()

					repo := newChunkedTestRepo(t, srv, 4)
					if foreign {
						front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							w.Header().Set("Location", srv.URL+sessionPath)
							w.WriteHeader(http.StatusAccepted)
						}))
						defer front.Close()
						repo = newChunkedTestRepo(t, front, 4)
					}
					up, err := repo.NewBlobUpload(ctx)
					if err != nil {
						t.Fatalf("NewBlobUpload() error = %v", err)
					}
					mu.Lock()
					before := issued
					expired = issued
					mu.Unlock()
					if err := op(up); err != nil {
						t.Errorf("%s() after token expiry error = %v", name, err)
					}
					mu.Lock()
					defer mu.Unlock()
					if issued == before {
						t.Error("token was not refreshed")
					}
				})
			}
		}
	}
}
