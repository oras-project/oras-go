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

package file

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestStore_Dir_Push_MaxUnpackSize(t *testing.T) {
	small := createTar(t, []tarEntry{
		{name: "data/", mode: os.ModeDir | 0755},
		{name: "data/file", content: "hello world", mode: 0644},
	})

	t.Run("gzip bomb over the limit", func(t *testing.T) {
		const limit = 1024
		raw := createTar(t, []tarEntry{
			{name: "data/", mode: os.ModeDir | 0755},
			{name: "data/file", content: string(bytes.Repeat([]byte{0}, 64<<10)), mode: 0644},
		})
		blob := gzipBytes(t, raw)
		if int64(len(blob)) >= limit || int64(len(raw)) <= limit {
			t.Fatalf("fixture compressed %d, decompressed %d, want a bomb over %d", len(blob), len(raw), limit)
		}
		_, err := pushUnpack(t, blob, raw, limit)
		if !errors.Is(err, ErrSizeExceedsLimit) {
			t.Fatalf("Push() error = %v, want %v", err, ErrSizeExceedsLimit)
		}
	})

	t.Run("exactly at the limit", func(t *testing.T) {
		blob := gzipBytes(t, small)
		dir, err := pushUnpack(t, blob, small, int64(len(small)))
		if err != nil {
			t.Fatalf("Push() error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "data", "file"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello world" {
			t.Errorf("extracted content = %q, want %q", got, "hello world")
		}
	})

	t.Run("zero means unlimited", func(t *testing.T) {
		raw := createTar(t, []tarEntry{
			{name: "data/", mode: os.ModeDir | 0755},
			{name: "data/file", content: string(bytes.Repeat([]byte{0}, 64<<10)), mode: 0644},
		})
		blob := gzipBytes(t, raw)
		dir, err := pushUnpack(t, blob, raw, 0)
		if err != nil {
			t.Fatalf("Push() error = %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, "data", "file"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != 64<<10 {
			t.Errorf("extracted size = %d, want %d", info.Size(), 64<<10)
		}
	})

	t.Run("padding after the end marker counts", func(t *testing.T) {
		// Bytes after the tar end-of-archive marker are drained only while
		// verifying the content digest. They still count toward the limit.
		padded := append(append([]byte{}, small...), bytes.Repeat([]byte{0}, 2048)...)
		blob := gzipBytes(t, padded)

		dir, err := pushUnpack(t, blob, padded, int64(len(padded)))
		if err != nil {
			t.Fatalf("Push() at the padded size error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "data", "file"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello world" {
			t.Errorf("extracted content = %q, want %q", got, "hello world")
		}

		dir, err = pushUnpack(t, blob, padded, int64(len(small)))
		if !errors.Is(err, ErrSizeExceedsLimit) {
			t.Fatalf("Push() before the padding error = %v, want %v", err, ErrSizeExceedsLimit)
		}
		got, err = os.ReadFile(filepath.Join(dir, "data", "file"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello world" {
			t.Errorf("partial extract content = %q, want %q", got, "hello world")
		}
	})
}

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// pushUnpack pushes a directory layer and returns the store directory.
// raw is the decompressed tar, including any padding, and is recorded as the
// content digest so verification drains that padding.
func pushUnpack(t *testing.T, blob, raw []byte, limit int64) (string, error) {
	t.Helper()
	desc := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(blob),
		Size:      int64(len(blob)),
		Annotations: map[string]string{
			ocispec.AnnotationTitle: "data",
			AnnotationUnpack:        "true",
			AnnotationDigest:        digest.FromBytes(raw).String(),
		},
	}
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.MaxUnpackSize = limit
	err = s.Push(context.Background(), desc, bytes.NewReader(blob))
	return dir, err
}
