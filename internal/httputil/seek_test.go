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

package httputil

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/oras-project/oras-go/v3/content"
)

func Test_readSeekCloser_Read(t *testing.T) {
	content := []byte("hello world")
	path := "/testpath"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if _, err := w.Write(content); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer ts.Close()

	client := ts.Client()
	resp, err := client.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("failed to do request: %v", err)
	}
	rsc := NewReadSeekCloser(client, resp.Request, resp.Body, int64(len(content)))
	buf := bytes.NewBuffer(nil)
	if _, err := buf.ReadFrom(rsc); err != nil {
		t.Errorf("fail to read: %v", err)
	}
	if got := buf.Bytes(); !bytes.Equal(got, content) {
		t.Errorf("readSeekCloser.Read() = %v, want %v", got, content)
	}
	if err := rsc.Close(); err != nil {
		t.Errorf("fail to close: %v", err)
	}
	if !rsc.(*readSeekCloser).closed {
		t.Errorf("readSeekCloser not closed")
	}
}

func Test_readSeekCloser_Seek(t *testing.T) {
	content := []byte("hello world")
	path := "/testpath"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "" {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(content); err != nil {
				t.Errorf("failed to write %q: %v", r.URL, err)
			}
			return
		}
		var start, end int
		_, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end)
		if err != nil {
			t.Errorf("invalid range header: %s", rangeHeader)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if start < 0 || start > end || start >= len(content) {
			t.Errorf("invalid range: %s", rangeHeader)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end++
		if end > len(content) {
			end = len(content)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(content[start:end]); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer ts.Close()

	client := ts.Client()
	resp, err := client.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("failed to do request: %v", err)
	}
	rsc := NewReadSeekCloser(client, resp.Request, resp.Body, int64(len(content)))

	tests := []struct {
		name       string
		offset     int64
		whence     int
		wantOffset int64
		n          int64
		want       []byte
		skipSeek   bool
	}{
		{
			name:     "read from initial response",
			n:        3,
			want:     []byte("hel"),
			skipSeek: true,
		},
		{
			name:       "seek to skip",
			offset:     2,
			whence:     io.SeekCurrent,
			wantOffset: 5,
			n:          4,
			want:       []byte(" wor"),
		},
		{
			name:       "seek to the beginning",
			offset:     0,
			whence:     io.SeekStart,
			wantOffset: 0,
			n:          5,
			want:       []byte("hello"),
		},
		{
			name:       "seek to middle",
			offset:     6,
			whence:     io.SeekStart,
			wantOffset: 6,
			n:          math.MaxInt64,
			want:       []byte("world"),
		},
		{
			name:       "seek from end",
			offset:     -4,
			whence:     io.SeekEnd,
			wantOffset: 7,
			n:          3,
			want:       []byte("orl"),
		},
		{
			name:       "seek to the end",
			offset:     0,
			whence:     io.SeekEnd,
			wantOffset: 11,
			n:          5,
			want:       nil,
		},
		{
			name:       "seek beyond the end",
			offset:     42,
			whence:     io.SeekStart,
			wantOffset: 42,
			n:          10,
			want:       nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.skipSeek {
				got, err := rsc.Seek(tt.offset, tt.whence)
				if err != nil {
					t.Errorf("readSeekCloser.Seek() error = %v", err)
				}
				if got != tt.wantOffset {
					t.Errorf("readSeekCloser.Read() = %v, want %v", got, tt.wantOffset)
				}
			}
			buf := bytes.NewBuffer(nil)
			if _, err := buf.ReadFrom(io.LimitReader(rsc, tt.n)); err != nil {
				t.Errorf("fail to read: %v", err)
			}
			if got := buf.Bytes(); !bytes.Equal(got, tt.want) {
				t.Errorf("readSeekCloser.Read() = %v, want %v", got, tt.want)
			}
		})
	}

	_, err = rsc.Seek(-1, io.SeekStart)
	if err == nil {
		t.Errorf("readSeekCloser.Seek() error = %v, wantErr %v", err, true)
	}

	if err := rsc.Close(); err != nil {
		t.Errorf("fail to close: %v", err)
	}
	if !rsc.(*readSeekCloser).closed {
		t.Errorf("readSeekCloser not closed")
	}

	_, err = rsc.Seek(0, io.SeekStart)
	if err == nil {
		t.Errorf("readSeekCloser.Seek() error = %v, wantErr %v", err, true)
	}
}

type countingClient struct {
	client   Client
	requests int
}

func (c *countingClient) Do(req *http.Request) (*http.Response, error) {
	c.requests++
	return c.client.Do(req)
}

func Test_readSeekCloser_Seek_RequestCount(t *testing.T) {
	content := []byte("hello world")
	path := "/testpath"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "" {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(content); err != nil {
				t.Errorf("failed to write %q: %v", r.URL, err)
			}
			return
		}
		var start, end int
		_, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end)
		if err != nil {
			t.Errorf("invalid range header: %s", rangeHeader)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if start < 0 || start > end || start >= len(content) {
			t.Errorf("invalid range: %s", rangeHeader)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end = min(end+1, len(content))
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(content[start:end]); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer ts.Close()

	// Seek reconnects lazily: seeks send no request, and the next Read sends
	// one Range request only if the offset differs from the body's position.
	tests := []struct {
		name         string
		seeks        []int64
		wantRequests int
		want         []byte
	}{
		{
			name:         "three distinct seeks",
			seeks:        []int64{3, 7, 2},
			wantRequests: 1,
			want:         content[2:],
		},
		{
			name:         "seek away and back",
			seeks:        []int64{7, 0},
			wantRequests: 0,
			want:         content,
		},
		{
			name:         "seek to current offset",
			seeks:        []int64{0},
			wantRequests: 0,
			want:         content,
		},
		{
			name:         "seek past end",
			seeks:        []int64{11},
			wantRequests: 0,
			want:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := ts.Client()
			resp, err := client.Get(ts.URL + path)
			if err != nil {
				t.Fatalf("failed to do request: %v", err)
			}
			counter := countingClient{
				client: client,
			}
			rsc := NewReadSeekCloser(&counter, resp.Request, resp.Body, int64(len(content)))
			defer rsc.Close()

			for _, offset := range tt.seeks {
				_, err := rsc.Seek(offset, io.SeekStart)
				if err != nil {
					t.Errorf("readSeekCloser.Seek() error = %v", err)
				}
			}

			buf := bytes.NewBuffer(nil)
			if _, err := buf.ReadFrom(rsc); err != nil {
				t.Errorf("fail to read: %v", err)
			}
			if got := buf.Bytes(); !bytes.Equal(got, tt.want) {
				t.Errorf("readSeekCloser.Read() = %v, want %v", got, tt.want)
			}
			if counter.requests != tt.wantRequests {
				t.Errorf("readSeekCloser sent %v requests, want %v", counter.requests, tt.wantRequests)
			}
		})
	}
}

func Test_readSeekCloser_Read_RangeError(t *testing.T) {
	content := []byte("hello world")
	path := "/testpath"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Ignore the Range header, as a server without range support does.
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(content); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer ts.Close()

	client := ts.Client()
	resp, err := client.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("failed to do request: %v", err)
	}
	rsc := NewReadSeekCloser(client, resp.Request, resp.Body, int64(len(content)))
	defer rsc.Close()

	// Seek sends no request, so it cannot see that the server ignores Range.
	if _, err := rsc.Seek(7, io.SeekStart); err != nil {
		t.Fatalf("readSeekCloser.Seek() error = %v", err)
	}

	// A failed Read must not let a later Read return content from the wrong
	// offset, so every Read fails while the server ignores Range.
	buf := make([]byte, len(content))
	for range 2 {
		n, err := rsc.Read(buf)
		if err == nil {
			t.Errorf("readSeekCloser.Read() error = %v, wantErr %v", err, true)
		}
		if n != 0 {
			t.Errorf("readSeekCloser.Read() n = %v, want %v", n, 0)
		}
	}
}

func Test_readSeekCloser_Read_ContentRange(t *testing.T) {
	content := []byte("abcdefghij")
	path := "/testpath"
	tests := []struct {
		name         string
		contentRange string
		body         []byte
		want         []byte
		wantErr      bool
	}{
		{name: "matching range", contentRange: "bytes 4-9/10", body: content[4:], want: content[4:]},
		{name: "unknown complete length", contentRange: "bytes 4-9/*", body: content[4:], want: content[4:]},
		{name: "no Content-Range", body: content[4:], wantErr: true},
		{name: "no Content-Range and another body", body: []byte("WRONG!!"), wantErr: true},
		{name: "range at another offset", contentRange: "bytes 0-5/10", body: content[:6], wantErr: true},
		{name: "complete length differs", contentRange: "bytes 4-9/11", body: content[4:], wantErr: true},
		{name: "range shorter than requested", contentRange: "bytes 4-6/10", body: content[4:7], wantErr: true},
		{name: "malformed Content-Range", contentRange: "items 4-9/10", body: content[4:], wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Header.Get("Range") == "" {
					w.WriteHeader(http.StatusOK)
					w.Write(content)
					return
				}
				if tt.contentRange != "" {
					w.Header().Set("Content-Range", tt.contentRange)
				}
				w.WriteHeader(http.StatusPartialContent)
				w.Write(tt.body)
			}))
			defer ts.Close()

			client := ts.Client()
			resp, err := client.Get(ts.URL + path)
			if err != nil {
				t.Fatalf("failed to do request: %v", err)
			}
			rsc := NewReadSeekCloser(client, resp.Request, resp.Body, int64(len(content)))
			defer rsc.Close()

			if _, err := rsc.Seek(4, io.SeekStart); err != nil {
				t.Fatalf("readSeekCloser.Seek() error = %v", err)
			}
			got, err := io.ReadAll(rsc)
			if (err != nil) != tt.wantErr {
				t.Fatalf("io.ReadAll() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if len(got) != 0 {
					t.Errorf("io.ReadAll() = %q, want no content from a mismatched range", got)
				}
				return
			}
			if !bytes.Equal(got, tt.want) {
				t.Errorf("io.ReadAll() = %q, want %q", got, tt.want)
			}
		})
	}
}

func Test_CheckPartialContentRange(t *testing.T) {
	if err := CheckPartialContentRange("bytes 4-9/10", 4, 10); err != nil {
		t.Errorf("CheckPartialContentRange() error = %v", err)
	}
	if err := CheckPartialContentRange("", 4, 10); err == nil {
		t.Error("CheckPartialContentRange() error = nil, want missing Content-Range")
	}
}

func Test_checkContentRange(t *testing.T) {
	tests := []struct {
		name         string
		contentRange string
		offset       int64
		wantErr      bool
	}{
		{name: "matching range", contentRange: "bytes 4-9/10", offset: 4},
		{name: "matching range from the start", contentRange: "bytes 0-9/10", offset: 0},
		{name: "unknown complete length", contentRange: "bytes 4-9/*", offset: 4},
		{name: "no Content-Range", offset: 4, wantErr: true},
		{name: "missing unit", contentRange: "4-9/10", offset: 4, wantErr: true},
		{name: "other unit", contentRange: "items 4-9/10", offset: 4, wantErr: true},
		{name: "missing complete length", contentRange: "bytes 4-9", offset: 4, wantErr: true},
		{name: "missing end", contentRange: "bytes 4/10", offset: 4, wantErr: true},
		{name: "unsatisfied range form", contentRange: "bytes */10", offset: 4, wantErr: true},
		{name: "start not a number", contentRange: "bytes x-9/10", offset: 0, wantErr: true},
		{name: "end not a number", contentRange: "bytes 0-x/10", offset: 0, wantErr: true},
		{name: "end before start", contentRange: "bytes 4-3/10", offset: 4, wantErr: true},
		{name: "range at another offset", contentRange: "bytes 0-5/10", offset: 4, wantErr: true},
		{name: "range shorter than requested", contentRange: "bytes 4-6/10", offset: 4, wantErr: true},
		{name: "range past the content", contentRange: "bytes 4-12/10", offset: 4, wantErr: true},
		{name: "complete length differs", contentRange: "bytes 4-9/11", offset: 4, wantErr: true},
		{name: "complete length not a number", contentRange: "bytes 4-9/ten", offset: 4, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkContentRange(tt.contentRange, tt.offset, 10)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkContentRange(%q, %d, 10) error = %v, wantErr %v", tt.contentRange, tt.offset, err, tt.wantErr)
			}
		})
	}
}

func Test_readSeekCloser_Read_ShortBody(t *testing.T) {
	content := []byte("abcdefghij")
	path := "/testpath"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Range") == "" {
			w.WriteHeader(http.StatusOK)
			w.Write(content)
			return
		}
		// A 206 whose body stops before the end of its Content-Range.
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 4-%d/%d", len(content)-1, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(content[4:7])
	}))
	defer ts.Close()

	client := ts.Client()
	resp, err := client.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("failed to do request: %v", err)
	}
	rsc := NewReadSeekCloser(client, resp.Request, resp.Body, int64(len(content)))
	defer rsc.Close()

	if _, err := rsc.Seek(4, io.SeekStart); err != nil {
		t.Fatalf("readSeekCloser.Seek() error = %v", err)
	}
	got, err := io.ReadAll(rsc)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("io.ReadAll() error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if want := content[4:7]; !bytes.Equal(got, want) {
		t.Errorf("io.ReadAll() = %q, want %q", got, want)
	}
}

func Test_readSeekCloser_Read_LimitedToSize(t *testing.T) {
	size := []byte("hello world")
	rsc := NewReadSeekCloser(nil, nil, io.NopCloser(bytes.NewReader(append(size, []byte("EXTRA")...))), int64(len(size)))
	got, err := io.ReadAll(rsc)
	if !errors.Is(err, content.ErrTrailingData) {
		t.Fatalf("ReadAll() error = %v, want %v", err, content.ErrTrailingData)
	}
	if !bytes.Equal(got, size) {
		t.Errorf("ReadAll() = %q, want %q", got, size)
	}
	rsc.Close()

	path := "/testpath"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Range") == "" {
			w.WriteHeader(http.StatusOK)
			w.Write(size)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", 6, len(size)-1, len(size)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(append(size[6:], []byte("EXTRA")...))
	}))
	defer ts.Close()

	client := ts.Client()
	resp, err := client.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("failed to do request: %v", err)
	}
	rsc = NewReadSeekCloser(client, resp.Request, resp.Body, int64(len(size)))
	defer rsc.Close()

	if _, err := rsc.Seek(6, io.SeekStart); err != nil {
		t.Fatalf("readSeekCloser.Seek() error = %v", err)
	}
	got, err = io.ReadAll(rsc)
	if !errors.Is(err, content.ErrTrailingData) {
		t.Fatalf("ReadAll() after Seek error = %v, want %v", err, content.ErrTrailingData)
	}
	if want := size[6:]; !bytes.Equal(got, want) {
		t.Errorf("ReadAll() after Seek = %q, want %q", got, want)
	}
}

func Test_NewReadSeekCloserAt(t *testing.T) {
	content := []byte("hello world")
	path := "/testpath"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "" {
			t.Errorf("missing Range header")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
			t.Errorf("invalid range header: %s", rangeHeader)
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(content[start : end+1]); err != nil {
			t.Errorf("failed to write %q: %v", r.URL, err)
		}
	}))
	defer ts.Close()

	client := ts.Client()
	req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	req.Header.Set("Range", "bytes=6-10")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("failed to do request: %v", err)
	}
	rsc := NewReadSeekCloserAt(client, resp.Request, resp.Body, int64(len(content)), 6)
	got, err := io.ReadAll(rsc)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if !bytes.Equal(got, content[6:]) {
		t.Errorf("ReadAll() = %q, want %q", got, content[6:])
	}
	if _, err := rsc.Seek(8, io.SeekStart); err != nil {
		t.Fatalf("Seek() error = %v", err)
	}
	got, err = io.ReadAll(rsc)
	if err != nil {
		t.Fatalf("ReadAll() after Seek error = %v", err)
	}
	if !bytes.Equal(got, content[8:]) {
		t.Errorf("ReadAll() after Seek = %q, want %q", got, content[8:])
	}
	if err := rsc.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}
