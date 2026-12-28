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
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
)

func Test_BlobStore_FetchAt(t *testing.T) {
	blob := []byte("hello world")
	blobDesc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}

	var requests atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("unexpected access: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/v2/test/blobs/"+blobDesc.Digest.String() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", blobDesc.Digest.String())
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "" {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(blob); err != nil {
				t.Errorf("failed to write %q: %v", r.URL, err)
			}
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
			t.Errorf("invalid range header: %s", rangeHeader)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if want := fmt.Sprintf("bytes=%d-%d", start, blobDesc.Size-1); rangeHeader != want {
			t.Errorf("Range = %q, want %q", rangeHeader, want)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, blobDesc.Size))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(blob[start : end+1]); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer ts.Close()

	repo := newFetchAtRepository(t, ts)
	store := repo.Blobs().(registry.BlobFetchAt)
	ctx := context.Background()

	t.Run("offset 0", func(t *testing.T) {
		before := requests.Load()
		rc, err := store.FetchAt(ctx, blobDesc, 0)
		if err != nil {
			t.Fatalf("FetchAt() error = %v", err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if !bytes.Equal(got, blob) {
			t.Errorf("FetchAt() = %q, want %q", got, blob)
		}
		if requests.Load() != before+1 {
			t.Errorf("FetchAt() sent %d requests, want 1", requests.Load()-before)
		}
	})

	t.Run("nonzero offset", func(t *testing.T) {
		rc, err := repo.FetchAt(ctx, blobDesc, 6)
		if err != nil {
			t.Fatalf("Repository.FetchAt() error = %v", err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if !bytes.Equal(got, blob[6:]) {
			t.Errorf("FetchAt() = %q, want %q", got, blob[6:])
		}

		rc, err = repo.FetchAt(ctx, blobDesc, 6)
		if err != nil {
			t.Fatalf("Repository.FetchAt() error = %v", err)
		}
		seeker, ok := rc.(io.Seeker)
		if !ok {
			rc.Close()
			t.Fatal("FetchAt() did not return io.Seeker")
		}
		if _, err := seeker.Seek(8, io.SeekStart); err != nil {
			rc.Close()
			t.Fatalf("Seek() error = %v", err)
		}
		got, err = io.ReadAll(rc)
		if err != nil {
			rc.Close()
			t.Fatalf("ReadAll() after Seek error = %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if !bytes.Equal(got, blob[8:]) {
			t.Errorf("FetchAt() after Seek = %q, want %q", got, blob[8:])
		}
	})

	t.Run("unknown complete length", func(t *testing.T) {
		star := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "bytes=6-10" {
				t.Errorf("Range = %q, want %q", r.Header.Get("Range"), "bytes=6-10")
			}
			w.Header().Set("Docker-Content-Digest", blobDesc.Digest.String())
			w.Header().Set("Content-Range", "bytes 6-10/*")
			w.WriteHeader(http.StatusPartialContent)
			if _, err := w.Write(blob[6:]); err != nil {
				t.Errorf("failed to write %q: %v", r.URL, err)
			}
		}))
		defer star.Close()
		starRepo := newFetchAtRepository(t, star)
		rc, err := starRepo.FetchAt(ctx, blobDesc, 6)
		if err != nil {
			t.Fatalf("FetchAt() error = %v", err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if !bytes.Equal(got, blob[6:]) {
			t.Errorf("FetchAt() = %q, want %q", got, blob[6:])
		}
	})

	t.Run("offset equals size", func(t *testing.T) {
		before := requests.Load()
		rc, err := store.FetchAt(ctx, blobDesc, blobDesc.Size)
		if err != nil {
			t.Fatalf("FetchAt() error = %v", err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if len(got) != 0 {
			t.Errorf("FetchAt() = %q, want empty", got)
		}
		if requests.Load() != before {
			t.Errorf("FetchAt() sent %d requests, want 0", requests.Load()-before)
		}
	})

	t.Run("zero-length blob at offset 0", func(t *testing.T) {
		emptyDesc := ocispec.Descriptor{
			MediaType: "test",
			Digest:    digest.FromBytes(nil),
			Size:      0,
		}
		before := requests.Load()
		rc, err := store.FetchAt(ctx, emptyDesc, 0)
		if err != nil {
			t.Fatalf("FetchAt() error = %v", err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if len(got) != 0 {
			t.Errorf("FetchAt() = %q, want empty", got)
		}
		if requests.Load() != before {
			t.Errorf("FetchAt() sent %d requests, want 0", requests.Load()-before)
		}
	})

	for _, offset := range []int64{-1, blobDesc.Size + 1} {
		t.Run(fmt.Sprintf("invalid offset %d", offset), func(t *testing.T) {
			before := requests.Load()
			if _, err := store.FetchAt(ctx, blobDesc, offset); err == nil {
				t.Fatal("FetchAt() error = nil, want error")
			}
			if requests.Load() != before {
				t.Errorf("FetchAt() sent %d requests, want 0", requests.Load()-before)
			}
		})
	}
}

func Test_BlobStore_FetchAt_BadResponse(t *testing.T) {
	blob := []byte("hello world")
	blobDesc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	const offset int64 = 6

	tests := []struct {
		name         string
		status       int
		contentRange string
		body         []byte
		digestHeader string
		wantErr      error
	}{
		{
			name:         "wrong start",
			status:       http.StatusPartialContent,
			contentRange: "bytes 0-10/11",
			body:         blob[offset:],
			wantErr:      errdef.ErrRangeNotSupported,
		},
		{
			name:         "wrong end",
			status:       http.StatusPartialContent,
			contentRange: "bytes 6-9/11",
			body:         blob[offset:],
			wantErr:      errdef.ErrRangeNotSupported,
		},
		{
			name:         "wrong total",
			status:       http.StatusPartialContent,
			contentRange: "bytes 6-10/12",
			body:         blob[offset:],
			wantErr:      errdef.ErrRangeNotSupported,
		},
		{
			name:         "missing Content-Range",
			status:       http.StatusPartialContent,
			contentRange: "",
			body:         blob[offset:],
			wantErr:      errdef.ErrRangeNotSupported,
		},
		{
			name:    "range ignored",
			status:  http.StatusOK,
			body:    blob,
			wantErr: errdef.ErrRangeNotSupported,
		},
		{
			name:    "range not satisfiable",
			status:  http.StatusRequestedRangeNotSatisfiable,
			wantErr: errdef.ErrRangeNotSupported,
		},
		{
			name:    "not found",
			status:  http.StatusNotFound,
			wantErr: errdef.ErrNotFound,
		},
		{
			name:         "short body",
			status:       http.StatusPartialContent,
			contentRange: "bytes 6-10/11",
			body:         blob[offset : len(blob)-1],
			wantErr:      io.ErrUnexpectedEOF,
		},
		{
			name:         "digest header mismatch",
			status:       http.StatusPartialContent,
			contentRange: "bytes 6-10/11",
			body:         blob[offset:],
			digestHeader: digest.FromBytes([]byte("other")).String(),
			wantErr:      content.ErrMismatchedDigest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/test/blobs/"+blobDesc.Digest.String() {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if tt.digestHeader != "" {
					w.Header().Set("Docker-Content-Digest", tt.digestHeader)
				} else if tt.status != http.StatusNotFound {
					w.Header().Set("Docker-Content-Digest", blobDesc.Digest.String())
				}
				if tt.contentRange != "" {
					w.Header().Set("Content-Range", tt.contentRange)
				}
				w.WriteHeader(tt.status)
				if len(tt.body) > 0 {
					if _, err := w.Write(tt.body); err != nil {
						t.Errorf("failed to write %q: %v", r.URL, err)
					}
				}
			}))
			defer ts.Close()

			repo := newFetchAtRepository(t, ts)
			rc, err := repo.Blobs().(registry.BlobFetchAt).FetchAt(context.Background(), blobDesc, offset)
			if errors.Is(tt.wantErr, io.ErrUnexpectedEOF) {
				if err != nil {
					t.Fatalf("FetchAt() error = %v", err)
				}
				_, readErr := io.ReadAll(rc)
				rc.Close()
				if !errors.Is(readErr, io.ErrUnexpectedEOF) {
					t.Fatalf("ReadAll() error = %v, want %v", readErr, io.ErrUnexpectedEOF)
				}
				return
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("FetchAt() error = %v, want %v", err, tt.wantErr)
				}
				if got, want := errors.Is(err, errdef.ErrRangeNotSupported), tt.wantErr == errdef.ErrRangeNotSupported; got != want {
					t.Fatalf("FetchAt() error = %v, wraps ErrRangeNotSupported = %v, want %v", err, got, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("FetchAt() error = %v", err)
			}
			rc.Close()
		})
	}
}

// Test_BlobStore_FetchAt_ErrorResponse checks that the error response of the
// registry stays available, and that only a 416 is reported as an unsupported
// range.
func Test_BlobStore_FetchAt_ErrorResponse(t *testing.T) {
	blobDesc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromString("hello world"),
		Size:      11,
	}
	tests := []struct {
		status    int
		wantRange bool
	}{
		{status: http.StatusRequestedRangeNotSatisfiable, wantRange: true},
		{status: http.StatusBadRequest},
		{status: http.StatusUnauthorized},
		{status: http.StatusForbidden},
		{status: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errors":[{"code":"TEST","message":"test message"}]}`))
			}))
			defer ts.Close()

			repo := newFetchAtRepository(t, ts)
			repo.Registry.Client = http.DefaultClient // no retries
			_, err := repo.FetchAt(t.Context(), blobDesc, 6)
			var respErr *errcode.ErrorResponse
			if !errors.As(err, &respErr) || respErr.StatusCode != tt.status || len(respErr.Errors) != 1 {
				t.Fatalf("FetchAt() error = %v, want an ErrorResponse of status %d with its error", err, tt.status)
			}
			if got := errors.Is(err, errdef.ErrRangeNotSupported); got != tt.wantRange {
				t.Errorf("FetchAt() error = %v, wraps ErrRangeNotSupported = %v, want %v", err, got, tt.wantRange)
			}
		})
	}
}

// Test_BlobStore_FetchAt_NotRangeError checks that failures other than an
// unsupported range are not reported as one.
func Test_BlobStore_FetchAt_NotRangeError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer ts.Close()
	repo := newFetchAtRepository(t, ts)
	repo.Registry.Client = http.DefaultClient // no retries
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	dgst := digest.FromString("hello world")

	tests := []struct {
		name    string
		ctx     context.Context
		digest  digest.Digest
		offset  int64
		wantErr error
	}{
		{name: "connection dropped", ctx: t.Context(), digest: dgst, offset: 6},
		{name: "canceled", ctx: canceled, digest: dgst, offset: 6, wantErr: context.Canceled},
		{name: "invalid offset", ctx: t.Context(), digest: dgst, offset: 12},
		{name: "unsupported digest algorithm", ctx: t.Context(), digest: "sha999:abcd", offset: 6, wantErr: errdef.ErrUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := repo.FetchAt(tt.ctx, ocispec.Descriptor{Digest: tt.digest, Size: 11}, tt.offset)
			if err == nil || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) {
				t.Fatalf("FetchAt() error = %v, want %v", err, tt.wantErr)
			}
			if errors.Is(err, errdef.ErrRangeNotSupported) {
				t.Errorf("FetchAt() error = %v, should not wrap ErrRangeNotSupported", err)
			}
		})
	}
}

func TestRepository_FetchAt_MirrorIgnoresRange(t *testing.T) {
	blob := []byte("hello world")
	blobDesc := ocispec.Descriptor{Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	const offset int64 = 6
	ignoresRange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(blob)
	}))
	defer ignoresRange.Close()
	servesRange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes 6-10/11")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(blob[offset:])
	}))
	defer servesRange.Close()

	newMirrored := func(primary *httptest.Server) *Repository {
		repo := newFetchAtRepository(t, primary)
		repo.mirrors = []mirrorRepository{{Repository: newFetchAtRepository(t, ignoresRange), pullFromMirror: PullFromMirrorAll}}
		return repo
	}

	t.Run("primary serves the range", func(t *testing.T) {
		rc, err := newMirrored(servesRange).FetchAt(t.Context(), blobDesc, offset)
		if err != nil {
			t.Fatalf("FetchAt() error = %v", err)
		}
		defer rc.Close()
		if got, err := io.ReadAll(rc); err != nil || !bytes.Equal(got, blob[offset:]) {
			t.Errorf("FetchAt() = %q, %v, want %q", got, err, blob[offset:])
		}
	})
	t.Run("primary ignores the range", func(t *testing.T) {
		if _, err := newMirrored(ignoresRange).FetchAt(t.Context(), blobDesc, offset); !errors.Is(err, errdef.ErrRangeNotSupported) {
			t.Errorf("FetchAt() error = %v, want %v", err, errdef.ErrRangeNotSupported)
		}
	})
}

func newFetchAtRepository(t *testing.T, ts *httptest.Server) *Repository {
	t.Helper()
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	repo, err := NewRepository(uri.Host + "/test")
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	repo.Registry.PlainHTTP = true
	return repo
}
