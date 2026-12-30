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
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
)

func TestCacheReadCloser_TrailingData(t *testing.T) {
	data := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(data),
		Size:      int64(len(data)),
	}
	served := append(bytes.Clone(data), '\n')

	tests := []struct {
		name       string
		cache      content.Storage
		wantCached bool
	}{
		// The limited cache stops reading at the size of the descriptor.
		{name: "limited cache", cache: content.LimitStorage(NewMemory(), 1024), wantCached: true},
		{name: "unlimited cache", cache: NewMemory(), wantCached: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			rc := CacheReadCloser(ctx, io.NopCloser(bytes.NewReader(served)), desc, tt.cache)
			if _, err := content.ReadAll(rc, desc); !errors.Is(err, content.ErrTrailingData) {
				t.Errorf("ReadAll() error = %v, want %v", err, content.ErrTrailingData)
			}
			if err := rc.Close(); (err == nil) != tt.wantCached {
				t.Errorf("Close() error = %v, want cached %v", err, tt.wantCached)
			}
			exists, err := tt.cache.Exists(ctx, desc)
			if err != nil {
				t.Fatal("Exists() error =", err)
			}
			if exists != tt.wantCached {
				t.Errorf("Exists() = %v, want %v", exists, tt.wantCached)
			}
		})
	}
}

func TestCacheReadCloser_CloseWithoutReading(t *testing.T) {
	data := []byte("hello world")
	desc := ocispec.Descriptor{
		MediaType: "test",
		Digest:    digest.FromBytes(data),
		Size:      int64(len(data)),
	}
	cache := content.LimitStorage(NewMemory(), 1024)

	rc := CacheReadCloser(t.Context(), io.NopCloser(bytes.NewReader(data)), desc, cache)
	if err := rc.Close(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Close() error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if _, err := cache.Fetch(context.Background(), desc); !errors.Is(err, errdef.ErrNotFound) {
		t.Errorf("Fetch() error = %v, want %v", err, errdef.ErrNotFound)
	}
}
