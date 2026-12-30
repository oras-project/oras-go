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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
)

// requireRequestError checks that err carries a *errcode.RequestError for
// method and rawURL, and that its message is want.
func requireRequestError(t *testing.T, err error, method, rawURL, want string) *errcode.RequestError {
	t.Helper()
	var reqErr *errcode.RequestError
	if !errors.As(err, &reqErr) {
		t.Fatalf("errors.As(%v, *errcode.RequestError) = false, want true", err)
	}
	if reqErr.Method != method || reqErr.URL.String() != rawURL {
		t.Errorf("RequestError = %s %v, want %s %s", reqErr.Method, reqErr.URL, method, rawURL)
	}
	if got := err.Error(); got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	return reqErr
}

// getResponse returns a response to a GET request for rawURL.
func getResponse(t *testing.T, rawURL string, header http.Header, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	return testResponse(req, http.StatusOK, header, body)
}

func testRepository(t *testing.T, handler http.HandlerFunc) (*Repository, string) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	repo, err := NewRepository(uri.Host + "/test")
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	repo.Registry.PlainHTTP = true
	return repo, ts.URL
}

func TestRequestError_blobFetchContentLengthMismatch(t *testing.T) {
	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)) + 1,
	}
	repo, base := testRepository(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(blob)
	})

	_, err := repo.Blobs().Fetch(context.Background(), desc)

	rawURL := base + "/v2/test/blobs/" + desc.Digest.String()
	requireRequestError(t, err, http.MethodGet, rawURL,
		fmt.Sprintf("%s %q: mismatch Content-Length", http.MethodGet, rawURL))
}

func TestRequestError_blobFetchAtRangeNotSupported(t *testing.T) {
	blob := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
	}
	rawURLFor := func(base string) string { return base + "/v2/test/blobs/" + desc.Digest.String() }

	t.Run("registry ignored Range", func(t *testing.T) {
		repo, base := testRepository(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(blob)
		})
		s := &blobStore{repo: repo}

		_, err := s.fetchAt(context.Background(), desc, 1)

		rawURL := rawURLFor(base)
		requireRequestError(t, err, http.MethodGet, rawURL,
			fmt.Sprintf("%s %q: %v: registry ignored Range request", http.MethodGet, rawURL, errdef.ErrRangeNotSupported))
		if !errors.Is(err, errdef.ErrRangeNotSupported) {
			t.Errorf("errors.Is(%v, ErrRangeNotSupported) = false, want true", err)
		}
	})

	t.Run("invalid Content-Range keeps both errors", func(t *testing.T) {
		repo, base := testRepository(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(blob[1:])
		})
		s := &blobStore{repo: repo}

		_, err := s.fetchAt(context.Background(), desc, 1)

		rawURL := rawURLFor(base)
		reqErr := requireRequestError(t, err, http.MethodGet, rawURL,
			fmt.Sprintf("%s %q: %v: missing Content-Range header", http.MethodGet, rawURL, errdef.ErrRangeNotSupported))
		if !errors.Is(err, errdef.ErrRangeNotSupported) {
			t.Errorf("errors.Is(%v, ErrRangeNotSupported) = false, want true", err)
		}
		// Err wraps the sentinel and the cause, so each stays reachable.
		inner, ok := reqErr.Err.(interface{ Unwrap() []error })
		if !ok || len(inner.Unwrap()) != 2 {
			t.Fatalf("RequestError.Err = %#v, want an error wrapping two errors", reqErr.Err)
		}
	})
}

func TestRequestError_tagsDecode(t *testing.T) {
	repo, base := testRepository(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	})

	err := repo.Tags(context.Background(), "", func([]string) error { return nil })

	rawURL := base + "/v2/test/tags/list"
	reqErr := requireRequestError(t, err, http.MethodGet, rawURL, err.Error())
	if !strings.HasPrefix(err.Error(), fmt.Sprintf("%s %q: failed to decode response: ", http.MethodGet, rawURL)) {
		t.Errorf("error = %q, want the request line and the decode error", err)
	}
	if !strings.HasPrefix(reqErr.Err.Error(), "failed to decode response: ") {
		t.Errorf("RequestError.Err = %q, want the decode error without the request line", reqErr.Err)
	}
}

func TestRequestError_repositoriesDecode(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	t.Cleanup(ts.Close)
	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("invalid test http server: %v", err)
	}
	reg, err := NewRegistry(uri.Host)
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	reg.PlainHTTP = true

	err = reg.Repositories(context.Background(), "", func([]string) error { return nil })

	rawURL := ts.URL + "/v2/_catalog"
	requireRequestError(t, err, http.MethodGet, rawURL, err.Error())
	if !strings.HasPrefix(err.Error(), fmt.Sprintf("%s %q: failed to decode response: ", http.MethodGet, rawURL)) {
		t.Errorf("error = %q, want the request line and the decode error", err)
	}
}

func TestRequestError_sizeExceedsLimit(t *testing.T) {
	const rawURL = "https://registry.example/v2/test/manifests/v1"
	resp := getResponse(t, rawURL, nil, "too long")

	_, err := calculateDigestFromResponse(resp, 2, digest.SHA256)

	requireRequestError(t, err, http.MethodGet, rawURL,
		fmt.Sprintf("%s %q: %v", http.MethodGet, rawURL, errdef.ErrSizeExceedsLimit))
	if !errors.Is(err, errdef.ErrSizeExceedsLimit) {
		t.Errorf("errors.Is(%v, ErrSizeExceedsLimit) = false, want true", err)
	}

	// A caller that joins the error with others can still find both.
	joined := errors.Join(errors.New("other"), err)
	var reqErr *errcode.RequestError
	if !errors.As(joined, &reqErr) || !errors.Is(joined, errdef.ErrSizeExceedsLimit) {
		t.Errorf("errors.As/Is through errors.Join = false, want true")
	}
}

func TestRequestError_digestHeaderMismatch(t *testing.T) {
	const rawURL = "https://registry.example/v2/test/manifests/v1"
	expected := digest.FromString("expected")
	received := digest.FromString("received")
	header := http.Header{headerDockerContentDigest: []string{received.String()}}
	mismatchText := fmt.Sprintf("%s %q: invalid response; digest mismatch in %s: received %q when expecting %q",
		http.MethodGet, rawURL, headerDockerContentDigest, received, expected)

	t.Run("pull", func(t *testing.T) {
		err := verifyPullDigestHeader(getResponse(t, rawURL, header, ""), expected)

		requireRequestError(t, err, http.MethodGet, rawURL,
			fmt.Sprintf("%s; %v", mismatchText, content.ErrMismatchedDigest))
		if !errors.Is(err, content.ErrMismatchedDigest) {
			t.Errorf("errors.Is(%v, ErrMismatchedDigest) = false, want true", err)
		}
		var mismatch *digestHeaderMismatchError
		if !errors.As(err, &mismatch) || mismatch.received != received || mismatch.expected != expected {
			t.Errorf("errors.As(%v, *digestHeaderMismatchError) = %v, want received %s and expected %s", err, mismatch, received, expected)
		}
	})

	t.Run("push", func(t *testing.T) {
		err := verifyContentDigest(getResponse(t, rawURL, header, ""), expected)

		requireRequestError(t, err, http.MethodGet, rawURL, mismatchText)
		if errors.Is(err, content.ErrMismatchedDigest) {
			t.Errorf("errors.Is(%v, ErrMismatchedDigest) = true, want false", err)
		}
		var mismatch *digestHeaderMismatchError
		if !errors.As(err, &mismatch) {
			t.Errorf("errors.As(%v, *digestHeaderMismatchError) = false, want true", err)
		}
	})
}

func TestRequestError_verifyReadCloser(t *testing.T) {
	const rawURL = "https://registry.example/v2/test/manifests/v1"
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("failed to parse URL: %v", err)
	}
	expected := digest.FromString("expected")
	rc := newVerifyReadCloser(io.NopCloser(strings.NewReader("received")), expected, http.MethodGet, u)

	_, err = io.ReadAll(rc)

	requireRequestError(t, err, http.MethodGet, rawURL,
		fmt.Sprintf("%s %q: invalid response; content digest mismatch: expecting %q; %v",
			http.MethodGet, rawURL, expected, content.ErrMismatchedDigest))
	if !errors.Is(err, content.ErrMismatchedDigest) {
		t.Errorf("errors.Is(%v, ErrMismatchedDigest) = false, want true", err)
	}
}

func TestRequestError_redactsUserInfo(t *testing.T) {
	const rawURL = "https://user:secret@registry.example/v2/test/manifests/v1"
	resp := getResponse(t, rawURL, nil, "too long")

	_, err := calculateDigestFromResponse(resp, 2, digest.SHA256)

	if err == nil {
		t.Fatal("calculateDigestFromResponse() error = nil, want an error")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("error = %q, want the password redacted", err)
	}
	if !strings.Contains(err.Error(), "user:xxxxx@registry.example") {
		t.Errorf("error = %q, want the redacted URL", err)
	}
}
