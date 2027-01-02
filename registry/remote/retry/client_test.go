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

package retry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func Test_Client(t *testing.T) {
	testCases := []struct {
		name        string
		attempts    int
		retryAfter  bool
		StatusCode  int
		expectedErr bool
	}{
		{
			name:     "successful request with 0 retry",
			attempts: 1, retryAfter: false, StatusCode: http.StatusOK, expectedErr: false,
		},
		{
			name: "successful request with 1 retry caused by rate limit",
			// 1 request + 1 retry = 2 attempts
			attempts: 2, retryAfter: true, StatusCode: http.StatusTooManyRequests, expectedErr: false,
		},
		{
			name: "successful request with 1 retry caused by 408",
			// 1 request + 1 retry = 2 attempts
			attempts: 2, retryAfter: false, StatusCode: http.StatusRequestTimeout, expectedErr: false,
		},
		{
			name: "successful request with 2 retries caused by 429",
			// 1 request + 2 retries = 3 attempts
			attempts: 3, retryAfter: false, StatusCode: http.StatusTooManyRequests, expectedErr: false,
		},
		{
			name: "unsuccessful request with 6 retries caused by too many retries",
			// 1 request + 6 retries = 7 attempts
			attempts: 7, retryAfter: false, StatusCode: http.StatusServiceUnavailable, expectedErr: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count++
				if count < tc.attempts {
					if tc.retryAfter {
						w.Header().Set("Retry-After", "1")
					}
					http.Error(w, "error", tc.StatusCode)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			req, err := http.NewRequest(http.MethodPost, ts.URL, bytes.NewReader([]byte("test")))
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}

			resp, err := DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("failed to do test request: %v", err)
			}
			if tc.expectedErr {
				if count != (tc.attempts - 1) {
					t.Errorf("expected attempts %d, got %d", tc.attempts, count)
				}
				if resp.StatusCode != http.StatusServiceUnavailable {
					t.Errorf("expected status code %d, got %d", http.StatusServiceUnavailable, resp.StatusCode)
				}
				return
			}
			if tc.attempts != count {
				t.Errorf("expected attempts %d, got %d", tc.attempts, count)
			}
		})
	}
}

func Test_Client_RetryAfterHonored(t *testing.T) {
	count := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if count == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "error", http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	// MaxWait is well below the asked Retry-After of 1s, which must be
	// honored up to MaxRetryAfter
	policy := &GenericPolicy{
		Retryable:     DefaultPredicate,
		Backoff:       DefaultBackoff,
		MinWait:       200 * time.Millisecond,
		MaxWait:       250 * time.Millisecond,
		MaxRetryAfter: 1200 * time.Millisecond,
		MaxRetry:      5,
	}
	client := &http.Client{
		Transport: &Transport{
			Policy: func() Policy { return policy },
		},
	}

	req, err := http.NewRequest(http.MethodPost, ts.URL, bytes.NewReader([]byte("test")))
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("failed to do test request: %v", err)
	}
	resp.Body.Close()
	if count != 2 {
		t.Errorf("expected attempts 2, got %d", count)
	}
	// the retry must wait for the Retry-After of 1s, not for MaxWait
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("expected the retry to honor the Retry-After of 1s, took %s", elapsed)
	}
}

func Test_Client_RetryOnConnectionReset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a reset surfaces as WSAECONNRESET on windows, which is not retried")
	}
	// the two attempts are served on different connections, hence the atomic
	var count atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) > 1 {
			w.WriteHeader(http.StatusOK)
			return
		}
		// reset the fresh connection instead of answering, which net/http
		// does not retry on its own
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("failed to hijack the connection: %v", err)
			return
		}
		// a zero linger makes Close send a RST instead of a FIN
		if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
			t.Errorf("failed to set linger: %v", err)
		}
		conn.Close()
	}))
	defer ts.Close()

	resp, err := DefaultClient.Get(ts.URL)
	if err != nil {
		t.Fatalf("failed to do test request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status code %d, got %d", http.StatusOK, resp.StatusCode)
	}
	if n := count.Load(); n != 2 {
		t.Errorf("expected attempts 2, got %d", n)
	}
}

func Test_Client_RetryNoBody(t *testing.T) {
	count := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count++
		if count == 1 {
			http.Error(w, "error", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer ts.Close()

	// a request made with http.NoBody has no GetBody
	req, err := http.NewRequest(http.MethodPost, ts.URL, http.NoBody)
	if err != nil {
		t.Fatalf("failed to create test request: %v", err)
	}
	resp, err := DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed to do test request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("expected status code %d, got %d", http.StatusAccepted, resp.StatusCode)
	}
	if count != 2 {
		t.Errorf("expected attempts 2, got %d", count)
	}
}

// Test_Client_RewindError checks that a request canceled while its body is
// rewound fails as canceled, and that any other rewind error keeps the response.
func Test_Client_RewindError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	errRewind := errors.New("rewind error")

	for _, tt := range []struct {
		name    string
		cancel  bool
		wantErr error
	}{
		{name: "canceled", cancel: true, wantErr: context.Canceled},
		{name: "not canceled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL, bytes.NewReader([]byte("test")))
			if err != nil {
				t.Fatalf("failed to create test request: %v", err)
			}
			req.GetBody = func() (io.ReadCloser, error) {
				if tt.cancel {
					cancel()
				}
				return nil, errRewind
			}
			resp, err := NewTransport(nil).RoundTrip(req)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RoundTrip() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusInternalServerError {
				t.Errorf("status code = %d, want %d", resp.StatusCode, http.StatusInternalServerError)
			}
		})
	}
}
