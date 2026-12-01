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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/errdef"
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
		if !errors.Is(err, errdef.ErrSizeExceedsLimit) {
			t.Fatalf("Push() error = %v, want %v", err, errdef.ErrSizeExceedsLimit)
		}
	})

	t.Run("exactly at the limit", func(t *testing.T) {
		blob := gzipBytes(t, small)
		dir, err := pushUnpack(t, blob, small, int64(len(small))+entrySizes(t, small))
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

		dir, err := pushUnpack(t, blob, padded, int64(len(padded))+entrySizes(t, small))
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

		dir, err = pushUnpack(t, blob, padded, int64(len(small))+entrySizes(t, small))
		if !errors.Is(err, errdef.ErrSizeExceedsLimit) {
			t.Fatalf("Push() before the padding error = %v, want %v", err, errdef.ErrSizeExceedsLimit)
		}
		got, err = os.ReadFile(filepath.Join(dir, "data", "file"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello world" {
			t.Errorf("partial extract content = %q, want %q", got, "hello world")
		}
	})

	t.Run("sparse hole counts as entry size", func(t *testing.T) {
		const logical = 1 << 20
		raw := sparseHoleTar(t, logical)
		if int64(len(raw)) >= logical {
			t.Fatalf("sparse tar is %d bytes, want it smaller than the %d byte hole", len(raw), logical)
		}
		if got := entrySizes(t, raw); got != logical {
			t.Fatalf("entry size = %d, want logical size %d", got, logical)
		}
		blob := gzipBytes(t, raw)
		// The decompressed stream fits in this limit. The hole does not.
		dir, err := pushUnpack(t, blob, raw, int64(len(raw)))
		if !errors.Is(err, errdef.ErrSizeExceedsLimit) {
			t.Fatalf("Push() error = %v, want %v", err, errdef.ErrSizeExceedsLimit)
		}
		if info, statErr := os.Stat(filepath.Join(dir, "data", "hole")); statErr == nil && info.Size() == logical {
			t.Fatalf("sparse hole was fully written (%d bytes)", info.Size())
		}

		dir, err = pushUnpack(t, blob, raw, int64(len(raw))+logical)
		if err != nil {
			t.Fatalf("Push() at stream plus logical size error = %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, "data", "hole"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != logical {
			t.Errorf("sparse file size = %d, want %d", info.Size(), logical)
		}
	})
}

// entrySizes is the sum of tar header sizes. Sparse holes are included via
// the logical size Go reports, and are not present in the tar bytes.
func entrySizes(t *testing.T, raw []byte) int64 {
	t.Helper()
	var n int64
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n += hdr.Size
	}
}

// sparseHoleTar builds a PAX sparse file whose logical size is almost entirely
// a hole, so the tar stream stays far smaller than that size.
// archive/tar.Writer refuses to emit GNU.sparse records, so the headers are
// written directly.
func sparseHoleTar(t *testing.T, logical int64) []byte {
	t.Helper()
	records := paxRecord("GNU.sparse.major", "0") +
		paxRecord("GNU.sparse.minor", "1") +
		paxRecord("GNU.sparse.name", "data/hole") +
		paxRecord("GNU.sparse.size", strconv.FormatInt(logical, 10)) +
		paxRecord("GNU.sparse.numblocks", "0") +
		paxRecord("GNU.sparse.map", "")
	var buf bytes.Buffer
	buf.Write(ustarBlock("data/", 0, tar.TypeDir))
	buf.Write(ustarBlock("data/PaxHeaders.0/hole", int64(len(records)), tar.TypeXHeader))
	buf.WriteString(records)
	if pad := (512 - len(records)%512) % 512; pad > 0 {
		buf.Write(make([]byte, pad))
	}
	buf.Write(ustarBlock("data/hole", 0, tar.TypeReg))
	buf.Write(make([]byte, 1024))
	return buf.Bytes()
}

func ustarBlock(name string, size int64, typeflag byte) []byte {
	blk := make([]byte, 512)
	copy(blk[0:], name)
	copy(blk[100:], fmt.Sprintf("%07o\x00", 0o644))
	copy(blk[108:], fmt.Sprintf("%07o\x00", 0))
	copy(blk[116:], fmt.Sprintf("%07o\x00", 0))
	copy(blk[124:], fmt.Sprintf("%011o\x00", size))
	copy(blk[136:], fmt.Sprintf("%011o\x00", 0))
	for i := 148; i < 156; i++ {
		blk[i] = ' '
	}
	blk[156] = typeflag
	copy(blk[257:], "ustar\x00")
	copy(blk[263:], "00")
	var sum int64
	for _, c := range blk {
		sum += int64(c)
	}
	oct := strconv.FormatInt(sum, 8)
	for len(oct) < 6 {
		oct = "0" + oct
	}
	copy(blk[148:], oct)
	blk[154] = 0
	blk[155] = ' '
	return blk
}

func paxRecord(key, value string) string {
	size := len(key) + len(value) + 3
	for {
		rec := fmt.Sprintf("%d %s=%s\n", size, key, value)
		if len(rec) == size {
			return rec
		}
		size = len(rec)
	}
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
