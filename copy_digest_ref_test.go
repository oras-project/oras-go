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

package oras_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
)

// substitutingTarget resolves every reference to the same descriptor,
// regardless of the digest asked for.
type substitutingTarget struct {
	oras.ReadOnlyTarget
	desc ocispec.Descriptor
}

func (t substitutingTarget) Resolve(context.Context, string) (ocispec.Descriptor, error) {
	return t.desc, nil
}

func TestCopy_DigestReferenceMustMatchRoot(t *testing.T) {
	ctx := context.Background()
	src := memory.New()
	blob := []byte("substituted")
	desc := content.NewDescriptorFromBytes("application/octet-stream", blob)
	if err := src.Push(ctx, desc, bytes.NewReader(blob)); err != nil {
		t.Fatalf("Push() error = %v", err)
	}
	pinned := digest.FromString("pinned")

	dst := memory.New()
	_, err := oras.Copy(ctx, substitutingTarget{ReadOnlyTarget: src, desc: desc}, pinned.String(), dst, "", oras.DefaultCopyOptions)
	if !errors.Is(err, content.ErrMismatchedDigest) {
		t.Fatalf("Copy(%s) error = %v, want ErrMismatchedDigest", pinned, err)
	}
	if exists, err := dst.Exists(ctx, desc); err != nil || exists {
		t.Fatalf("Copy wrote the substituted root (exists=%v, err=%v)", exists, err)
	}

	// a matching digest reference still copies
	got, err := oras.Copy(ctx, substitutingTarget{ReadOnlyTarget: src, desc: desc}, desc.Digest.String(), dst, "", oras.DefaultCopyOptions)
	if err != nil {
		t.Fatalf("Copy(%s) error = %v", desc.Digest, err)
	}
	if got.Digest != desc.Digest {
		t.Fatalf("Copy(%s) = %s", desc.Digest, got.Digest)
	}
}
