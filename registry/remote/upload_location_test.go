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
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
)

type uploadRoundTripper func(*http.Request) (*http.Response, error)

func (f uploadRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestBlobStore_Push_UploadLocationBlocked checks that a registry cannot point
// a blob upload at a blocked address range: the upload request is never sent.
func TestBlobStore_Push_UploadLocationBlocked(t *testing.T) {
	blob := bytes.Repeat([]byte("a"), 64)
	desc := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	tests := []struct {
		name         string
		maxChunkSize int64
	}{
		{name: "monolithic"},
		{name: "chunked", maxChunkSize: 16},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var probed []string
			transport := uploadRoundTripper(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				if req.URL.Hostname() != "203.0.113.10" {
					probed = append(probed, req.Method+" "+req.URL.String())
					return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Request: req, Body: http.NoBody}, nil
				}
				if req.Method == http.MethodPost {
					header := http.Header{}
					header.Set("Location", "http://127.0.0.1:24501/internal/probe")
					return &http.Response{StatusCode: http.StatusAccepted, Header: header, Request: req, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Request: req, Body: http.NoBody}, nil
			})
			repo, err := NewRepository("203.0.113.10/test")
			if err != nil {
				t.Fatal(err)
			}
			repo.Registry.PlainHTTP = true
			repo.MaxChunkSize = tt.maxChunkSize
			repo.Registry.Client = &auth.Client{Client: &http.Client{Transport: transport}}

			err = repo.Push(context.Background(), desc, bytes.NewReader(blob))
			if err == nil || !strings.Contains(err.Error(), "in blocked prefix 127.0.0.0/8") {
				t.Errorf("Repository.Push() error = %v, want blocked upload location", err)
			}
			if len(probed) != 0 {
				t.Errorf("requests sent to the blocked upload location: %v", probed)
			}
		})
	}
}

// TestBlobUpload_UploadLocationBlocked checks that the resumable upload API
// holds a registry-chosen upload location to the same denylist as
// Repository.Push: no request is sent to it.
func TestBlobUpload_UploadLocationBlocked(t *testing.T) {
	const blocked = "http://127.0.0.1:24501/internal/probe"
	newRepo := func(t *testing.T) (*Repository, func() []string) {
		var mu sync.Mutex
		var probed []string
		transport := uploadRoundTripper(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			if req.URL.Hostname() != "203.0.113.10" {
				probed = append(probed, req.Method+" "+req.URL.String())
				header := http.Header{}
				header.Set("Location", req.URL.String())
				return &http.Response{StatusCode: http.StatusAccepted, Header: header, Request: req, Body: http.NoBody}, nil
			}
			if req.Method == http.MethodPost {
				header := http.Header{}
				header.Set("Location", blocked)
				return &http.Response{StatusCode: http.StatusAccepted, Header: header, Request: req, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Request: req, Body: http.NoBody}, nil
		})
		repo, err := NewRepository("203.0.113.10/test")
		if err != nil {
			t.Fatal(err)
		}
		repo.Registry.PlainHTTP = true
		repo.Registry.Client = &auth.Client{Client: &http.Client{Transport: transport}}
		return repo, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), probed...)
		}
	}
	wantBlocked := func(t *testing.T, op string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "in blocked prefix 127.0.0.0/8") {
			t.Errorf("%s error = %v, want blocked upload location", op, err)
		}
	}
	ctx := context.Background()
	blob := bytes.Repeat([]byte("a"), 64)

	t.Run("NewBlobUpload", func(t *testing.T) {
		repo, probed := newRepo(t)
		u, err := repo.NewBlobUpload(ctx)
		if err != nil {
			t.Fatalf("NewBlobUpload() error = %v", err)
		}
		wantBlocked(t, "Upload()", u.Upload(ctx, bytes.NewReader(blob)))
		wantBlocked(t, "UploadFrom()", u.UploadFrom(ctx, bytes.NewReader(blob)))
		// Nothing was uploaded, so commit an empty blob: Commit must still
		// not send its PUT to the blocked location.
		empty := ocispec.Descriptor{
			MediaType: "application/octet-stream",
			Digest:    digest.FromBytes(nil),
		}
		wantBlocked(t, "Commit()", u.Commit(ctx, empty))
		wantBlocked(t, "Cancel()", u.Cancel(ctx))
		if got := probed(); len(got) != 0 {
			t.Errorf("requests sent to the blocked upload location: %v", got)
		}
	})

	t.Run("ResumeBlobUpload", func(t *testing.T) {
		repo, probed := newRepo(t)
		_, err := repo.ResumeBlobUpload(ctx, blocked)
		wantBlocked(t, "ResumeBlobUpload()", err)
		if got := probed(); len(got) != 0 {
			t.Errorf("requests sent to the blocked upload location: %v", got)
		}
	})
}

// TestBlobStore_UnsafePush_UploadLocationBlocked checks that a chunked
// UnsafePush holds a registry-chosen upload location to the same denylist as
// Repository.Push: no request is sent to it.
func TestBlobStore_UnsafePush_UploadLocationBlocked(t *testing.T) {
	blob := bytes.Repeat([]byte("a"), 64)
	tests := []struct {
		name     string
		expected ocispec.Descriptor
	}{
		{
			name: "known digest and size",
			expected: ocispec.Descriptor{
				MediaType: "application/octet-stream",
				Digest:    digest.FromBytes(blob),
				Size:      int64(len(blob)),
			},
		},
		{
			name: "unknown digest and size",
			expected: ocispec.Descriptor{
				MediaType: "application/octet-stream",
				Size:      -1,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var probed []string
			transport := uploadRoundTripper(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				if req.URL.Hostname() != "203.0.113.10" {
					probed = append(probed, req.Method+" "+req.URL.String())
					header := http.Header{}
					header.Set("Location", req.URL.String())
					return &http.Response{StatusCode: http.StatusAccepted, Header: header, Request: req, Body: http.NoBody}, nil
				}
				if req.Method == http.MethodPost {
					header := http.Header{}
					header.Set("Location", "http://127.0.0.1:24501/internal/probe")
					return &http.Response{StatusCode: http.StatusAccepted, Header: header, Request: req, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Request: req, Body: http.NoBody}, nil
			})
			repo, err := NewRepository("203.0.113.10/test")
			if err != nil {
				t.Fatal(err)
			}
			repo.Registry.PlainHTTP = true
			// Smaller than the blob, so UnsafePush opens an upload session.
			repo.MaxChunkSize = 16
			repo.Registry.Client = &auth.Client{Client: &http.Client{Transport: transport}}

			_, err = repo.UnsafePush(context.Background(), tt.expected, bytes.NewReader(blob))
			if err == nil || !strings.Contains(err.Error(), "in blocked prefix 127.0.0.0/8") {
				t.Errorf("Repository.UnsafePush() error = %v, want blocked upload location", err)
			}
			if len(probed) != 0 {
				t.Errorf("requests sent to the blocked upload location: %v", probed)
			}
		})
	}
}
