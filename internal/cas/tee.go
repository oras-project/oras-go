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

package cas

import (
	"context"
	"errors"
	"io"
	"sync"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/ioutil"
)

// CacheReadCloser returns a reader of rc that pushes the content described by
// target to cache while it is read. Closing it closes rc and waits for the push
// to finish. If the push fails, its error is returned by Read or Close.
func CacheReadCloser(ctx context.Context, rc io.ReadCloser, target ocispec.Descriptor, cache content.Pusher) io.ReadCloser {
	pr, pw := io.Pipe()
	var wg sync.WaitGroup
	wg.Add(1)
	var pushErr error
	go func() {
		defer wg.Done()
		pushErr = cache.Push(ctx, target, pr)
		if errors.Is(pushErr, errdef.ErrAlreadyExists) {
			// A concurrent fetch of the same content has already cached it.
			pushErr = nil
		}
		if pushErr != nil {
			pr.CloseWithError(pushErr)
			return
		}
		// Push may succeed without reading everything, as [content.LimitedStorage]
		// does. Drain the rest, or the caller would block on it forever.
		_, _ = io.Copy(io.Discard, pr)
	}()
	closer := ioutil.CloserFunc(func() error {
		rcErr := rc.Close()
		if err := pw.Close(); err != nil {
			return err
		}
		wg.Wait()
		if pushErr != nil {
			return pushErr
		}
		return rcErr
	})

	return struct {
		io.Reader
		io.Closer
	}{
		Reader: io.TeeReader(rc, pw),
		Closer: closer,
	}
}
