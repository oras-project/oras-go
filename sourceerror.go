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

package oras

import (
	"bytes"
	"io"
	"strings"
	"sync/atomic"

	"github.com/oras-project/oras-go/v3/internal/ioutil"
)

// sourceErrorReader remembers the first read error from the source other than
// io.EOF, so a push that fails while reading the source can be attributed to
// the source instead of the destination.
type sourceErrorReader struct {
	io.ReadCloser
	err atomic.Pointer[error]
}

// Read implements io.Reader.
func (r *sourceErrorReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.record(err)
	return n, err
}

func (r *sourceErrorReader) record(err error) {
	if err != nil && err != io.EOF {
		r.err.CompareAndSwap(nil, &err)
	}
}

// lastError returns the first read error recorded from the source, if any.
func (r *sourceErrorReader) lastError() error {
	if p := r.err.Load(); p != nil {
		return *p
	}
	return nil
}

// seekableSourceErrorReader adds io.Seeker to sourceErrorReader so that a
// destination can still detect a replayable body (e.g. to set
// http.Request.GetBody).
type seekableSourceErrorReader struct {
	*sourceErrorReader
	seeker io.Seeker
}

// Seek implements io.Seeker.
func (r *seekableSourceErrorReader) Seek(offset int64, whence int) (int64, error) {
	return r.seeker.Seek(offset, whence)
}

// readerAtSourceErrorReader adds io.ReaderAt to sourceErrorReader.
type readerAtSourceErrorReader struct {
	*sourceErrorReader
	readerAt io.ReaderAt
}

// ReadAt implements io.ReaderAt.
func (r *readerAtSourceErrorReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.readerAt.ReadAt(p, off)
	r.record(err)
	return n, err
}

// seekableReaderAtSourceErrorReader adds io.Seeker and io.ReaderAt to
// sourceErrorReader.
type seekableReaderAtSourceErrorReader struct {
	*seekableSourceErrorReader
	readerAt io.ReaderAt
}

// ReadAt implements io.ReaderAt.
func (r *seekableReaderAtSourceErrorReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.readerAt.ReadAt(p, off)
	r.record(err)
	return n, err
}

// wrapSourceReader wraps rc in a reader that records source read errors while
// preserving any io.Seeker or io.ReaderAt capability of rc (including the
// reader wrapped by io.NopCloser) so that destination optimizations for
// replayable or seekable content keep working.
func wrapSourceReader(rc io.ReadCloser) (io.ReadCloser, *sourceErrorReader) {
	base := &sourceErrorReader{ReadCloser: rc}
	unwrapped := ioutil.UnwrapNopCloser(rc)
	switch unwrapped.(type) {
	case *bytes.Reader, *bytes.Buffer, *strings.Reader:
		// In-memory readers cannot fail with I/O errors, and net/http only
		// auto-detects these built-in types to set Request.GetBody and
		// ContentLength. Leave them unwrapped so manifest retries and empty
		// blob uploads keep working.
		return rc, base
	}
	seeker, isSeeker := unwrapped.(io.Seeker)
	readerAt, isReaderAt := unwrapped.(io.ReaderAt)
	switch {
	case isSeeker && isReaderAt:
		return &seekableReaderAtSourceErrorReader{
			seekableSourceErrorReader: &seekableSourceErrorReader{
				sourceErrorReader: base,
				seeker:            seeker,
			},
			readerAt: readerAt,
		}, base
	case isSeeker:
		return &seekableSourceErrorReader{
			sourceErrorReader: base,
			seeker:            seeker,
		}, base
	case isReaderAt:
		return &readerAtSourceErrorReader{
			sourceErrorReader: base,
			readerAt:          readerAt,
		}, base
	default:
		return base, base
	}
}
