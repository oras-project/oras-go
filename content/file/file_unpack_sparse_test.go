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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// GNU tar --sparse stores a file with holes under the type flag 'S', unless
// the PAX format is selected.
func TestStore_Dir_Push_GNUSparseFile(t *testing.T) {
	const holeSize = 1 << 20
	tail := []byte("tail")
	want := append(make([]byte, holeSize), tail...)
	raw := gnuSparseTar(t, holeSize, tail)
	blob := gzipBytes(t, raw)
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
	s.PreservePermissions = true
	if err := s.Push(context.Background(), desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}

	path := filepath.Join(dir, "data", "sparse")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("unpacked %d bytes that differ from the %d bytes archived", len(got), len(want))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := info.Mode(), os.FileMode(0666); got != want {
			t.Errorf("mode = %v, want %v", got, want)
		}
	}
}

// gnuSparseTar builds a tar of the file data/sparse, which is a hole of
// holeSize bytes followed by tail, in the old GNU sparse format.
// archive/tar.Writer does not write sparse files, so the header is written
// directly.
func gnuSparseTar(t *testing.T, holeSize int64, tail []byte) []byte {
	t.Helper()
	hdr := ustarBlock("data/sparse", int64(len(tail)), tar.TypeGNUSparse)
	copy(hdr[100:], fmt.Sprintf("%07o\x00", 0666))
	copy(hdr[257:], "ustar  \x00") // GNU magic and version
	copy(hdr[386:], fmt.Sprintf("%011o\x00%011o\x00", holeSize, len(tail)))
	copy(hdr[483:], fmt.Sprintf("%011o\x00", holeSize+int64(len(tail))))
	copy(hdr[148:], "        ")
	var sum int64
	for _, c := range hdr {
		sum += int64(c)
	}
	copy(hdr[148:], fmt.Sprintf("%06o\x00 ", sum))

	var buf bytes.Buffer
	buf.Write(hdr)
	buf.Write(tail)
	buf.Write(make([]byte, 512-len(tail)%512))
	buf.Write(make([]byte, 1024)) // end-of-archive marker
	return buf.Bytes()
}
