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
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/retry"
)

// slowReadSeeker is a source whose first Read returns only when it is released.
type slowReadSeeker struct {
	io.ReadSeeker
	reading chan struct{} // closed when the first Read starts
	release chan struct{}
	seeked  chan struct{} // receives a value on every Seek to the start
}

func newSlowReadSeeker(content []byte) *slowReadSeeker {
	return &slowReadSeeker{
		ReadSeeker: bytes.NewReader(content),
		reading:    make(chan struct{}),
		release:    make(chan struct{}),
		seeked:     make(chan struct{}, 10),
	}
}

func (s *slowReadSeeker) Read(p []byte) (int, error) {
	select {
	case <-s.reading:
	default:
		close(s.reading)
		<-s.release
	}
	return s.ReadSeeker.Read(p)
}

func (s *slowReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekStart {
		s.seeked <- struct{}{}
	}
	return s.ReadSeeker.Seek(offset, whence)
}

// Test_BlobStore_Push_retryWhileReading checks that a retry sends the whole blob
// when the registry answers the first attempt with an error while its body is
// still being read.
func Test_BlobStore_Push_retryWhileReading(t *testing.T) {
	blob := bytes.Repeat([]byte("0123456789"), 10)
	desc := ocispec.Descriptor{MediaType: "test", Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	content := newSlowReadSeeker(blob)

	var got []byte
	attempts := 0
	base := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{Request: req, Header: http.Header{}, Body: http.NoBody, StatusCode: http.StatusCreated}
		switch {
		case req.Method == http.MethodPost:
			resp.StatusCode = http.StatusAccepted
			resp.Header.Set("Location", "/v2/test/blobs/uploads/session")
		case attempts == 0:
			attempts++
			// like net/http, keep reading the body after returning the response
			go func(body io.Reader) { _, _ = io.Copy(io.Discard, body) }(req.Body)
			<-content.reading
			resp.StatusCode = http.StatusInternalServerError
			go func() {
				select {
				case <-content.seeked:
					t.Error("the source was moved while it was being read")
				case <-time.After(50 * time.Millisecond):
				}
				close(content.release)
			}()
		default:
			attempts++
			var err error
			if got, err = io.ReadAll(req.Body); err != nil {
				return nil, err
			}
		}
		return resp, nil
	})
	repo, err := NewRepository("registry.example.com/test")
	if err != nil {
		t.Fatal(err)
	}
	repo.Registry.Client = &auth.Client{Client: &http.Client{Transport: &retry.Transport{
		Base: base,
		Policy: func() retry.Policy {
			return &retry.GenericPolicy{
				Retryable: retry.DefaultPredicate,
				Backoff:   func(int, *http.Response) time.Duration { return 0 },
				MaxRetry:  1,
			}
		},
	}}}

	if err := repo.Blobs().Push(t.Context(), desc, content); err != nil {
		t.Fatalf("Blobs.Push() error = %v", err)
	}
	if attempts != 2 {
		t.Errorf("PUT attempts = %d, want 2", attempts)
	}
	if !bytes.Equal(got, blob) {
		t.Errorf("second attempt read %q, want %q", got, blob)
	}
}

func Test_seekBody_replay(t *testing.T) {
	t.Run("from the start position", func(t *testing.T) {
		source := bytes.NewReader([]byte("skip,content"))
		if _, err := source.Seek(5, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		body := newSeekBody(source, 5)
		for range 3 {
			if got, err := io.ReadAll(body); err != nil || string(got) != "content" {
				t.Errorf("ReadAll() = %q, %v, want %q", got, err, "content")
			}
			if err := body.Close(); err != nil {
				t.Errorf("Close() error = %v", err)
			}
			replay, err := body.replay(t.Context())
			if err != nil {
				t.Fatalf("replay() error = %v", err)
			}
			body = replay.(*seekBody)
		}
	})

	t.Run("replaced body does not read", func(t *testing.T) {
		body := newSeekBody(bytes.NewReader([]byte("content")), 0)
		replay, err := body.replay(t.Context())
		if err != nil {
			t.Fatalf("replay() error = %v", err)
		}
		if n, err := body.Read(make([]byte, 3)); n != 0 || !errors.Is(err, errBodyReplaced) {
			t.Errorf("Read() = %d, %v, want 0, %v", n, err, errBodyReplaced)
		}
		if got, err := io.ReadAll(replay); err != nil || string(got) != "content" {
			t.Errorf("ReadAll() = %q, %v, want %q", got, err, "content")
		}
	})

	t.Run("canceled while the source is read", func(t *testing.T) {
		source := newSlowReadSeeker([]byte("content"))
		body := newSeekBody(source, 0)
		done := make(chan error, 1)
		go func() {
			_, err := io.ReadAll(body)
			done <- err
		}()
		<-source.reading
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := body.replay(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("replay() error = %v, want %v", err, context.Canceled)
		}
		close(source.release)
		if err := <-done; err != nil {
			t.Errorf("ReadAll() error = %v", err)
		}
	})

	t.Run("seek error", func(t *testing.T) {
		body := newSeekBody(bytes.NewReader(nil), -1)
		if _, err := body.replay(t.Context()); err == nil {
			t.Error("replay() error = nil, want an error")
		}
	})
}
