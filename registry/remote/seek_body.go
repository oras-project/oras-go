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
	"io"
)

// errBodyReplaced is returned when a request body is read after a replay has
// taken over its source.
var errBodyReplaced = errors.New("request body has been replaced by a replay")

// seekBody is a request body over a source that is seekable but not safe for
// concurrent use. All replays of a body share the source.
//
// A transport can still be reading the body of an attempt after returning its
// response, for example when a registry answers with an error before it has read
// the whole blob. A replay therefore waits for a read in progress before it
// seeks the source, and the bodies before it can no longer read from the source.
type seekBody struct {
	source *seekSource
}

// seekSource is the source shared by a seekBody and its replays.
type seekSource struct {
	reader io.ReadSeeker
	start  int64
	// lock is held to use reader or current. It is a channel so that waiting for
	// it can be canceled.
	lock    chan struct{}
	current *seekBody
}

// newSeekBody returns a body that reads from reader, which is positioned at
// start. Closing the body does not close reader.
func newSeekBody(reader io.ReadSeeker, start int64) *seekBody {
	source := &seekSource{
		reader: reader,
		start:  start,
		lock:   make(chan struct{}, 1),
	}
	source.current = &seekBody{source: source}
	return source.current
}

// Read implements io.Reader.
func (b *seekBody) Read(p []byte) (int, error) {
	b.source.lock <- struct{}{}
	defer func() { <-b.source.lock }()
	if b.source.current != b {
		return 0, errBodyReplaced
	}
	return b.source.reader.Read(p)
}

// Close implements io.Closer. The source is left open for a replay, and closing
// it is up to the caller of the push.
func (b *seekBody) Close() error {
	return nil
}

// replay returns a body that reads the source from the start again.
func (b *seekBody) replay(ctx context.Context) (io.ReadCloser, error) {
	select {
	case b.source.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-b.source.lock }()
	if _, err := b.source.reader.Seek(b.source.start, io.SeekStart); err != nil {
		return nil, err
	}
	b.source.current = &seekBody{source: b.source}
	return b.source.current, nil
}
