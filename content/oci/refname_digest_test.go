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

package oci

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/errdef"
)

// refNameLayout is an OCI layout on disk built for the digest-shaped ref.name
// tests.
type refNameLayout struct {
	t     *testing.T
	root  string
	blobs map[string][]byte
}

func newRefNameLayout(t *testing.T) *refNameLayout {
	t.Helper()
	return &refNameLayout{t: t, root: t.TempDir(), blobs: map[string][]byte{}}
}

func (l *refNameLayout) blob(mediaType string, data []byte) ocispec.Descriptor {
	l.t.Helper()
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
	name := filepath.Join(ocispec.ImageBlobsDir, desc.Digest.Algorithm().String(), desc.Digest.Encoded())
	p := filepath.Join(l.root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		l.t.Fatal(err)
	}
	l.blobs[filepath.ToSlash(name)] = data
	return desc
}

func (l *refNameLayout) manifest(payload string) ocispec.Descriptor {
	l.t.Helper()
	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    l.blob(ocispec.MediaTypeEmptyJSON, []byte("{}")),
		Layers:    []ocispec.Descriptor{l.blob(ocispec.MediaTypeImageLayer, []byte(payload))},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		l.t.Fatal(err)
	}
	return l.blob(ocispec.MediaTypeImageManifest, data)
}

func (l *refNameLayout) writeIndex(manifests ...ocispec.Descriptor) {
	l.t.Helper()
	layout, err := json.Marshal(ocispec.ImageLayout{Version: ocispec.ImageLayoutVersion})
	if err != nil {
		l.t.Fatal(err)
	}
	index, err := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: manifests,
	})
	if err != nil {
		l.t.Fatal(err)
	}
	for name, data := range map[string][]byte{ocispec.ImageLayoutFile: layout, ocispec.ImageIndexFile: index} {
		if err := os.WriteFile(filepath.Join(l.root, name), data, 0o644); err != nil {
			l.t.Fatal(err)
		}
		l.blobs[name] = data
	}
}

// tarball writes the layout as a tar archive and returns its path.
func (l *refNameLayout) tarball() string {
	l.t.Helper()
	p := filepath.Join(l.t.TempDir(), "layout.tar")
	f, err := os.Create(p)
	if err != nil {
		l.t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for name, data := range l.blobs {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			l.t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			l.t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		l.t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		l.t.Fatal(err)
	}
	return p
}

func withRefName(desc ocispec.Descriptor, ref string) ocispec.Descriptor {
	desc.Annotations = map[string]string{ocispec.AnnotationRefName: ref}
	return desc
}

type resolverStore interface {
	Resolve(ctx context.Context, reference string) (ocispec.Descriptor, error)
}

func openRefNameStores(t *testing.T, l *refNameLayout) map[string]resolverStore {
	t.Helper()
	ctx := context.Background()
	rw, err := New(l.root)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ro, err := NewFromFS(ctx, os.DirFS(l.root))
	if err != nil {
		t.Fatalf("NewFromFS() error = %v", err)
	}
	fromTar, err := NewFromTar(ctx, l.tarball())
	if err != nil {
		t.Fatalf("NewFromTar() error = %v", err)
	}
	return map[string]resolverStore{"Store": rw, "ReadOnlyStore": ro, "ReadOnlyStore(tar)": fromTar}
}

// A ref.name that is a digest other than the manifest's own must not let
// Resolve return that manifest for the digest.
func TestResolve_DigestRefNameDoesNotShadowAbsentDigest(t *testing.T) {
	ctx := context.Background()
	pinned := digest.FromString("pinned content")
	l := newRefNameLayout(t)
	other := l.manifest("other layer")
	l.writeIndex(withRefName(other, pinned.String()))

	for name, s := range openRefNameStores(t, l) {
		t.Run(name, func(t *testing.T) {
			if got, err := s.Resolve(ctx, pinned.String()); !errors.Is(err, errdef.ErrNotFound) {
				t.Fatalf("Resolve(%s) = %v, %v; want ErrNotFound", pinned, got.Digest, err)
			}
			got, err := s.Resolve(ctx, other.Digest.String())
			if err != nil {
				t.Fatalf("Resolve(%s) error = %v", other.Digest, err)
			}
			if got.Digest != other.Digest || len(got.Annotations) != 0 {
				t.Fatalf("Resolve(%s) = %+v, want plain descriptor of %s", other.Digest, got, other.Digest)
			}
		})
	}
}

// A poisoned entry listed after the genuine manifest must not override it.
func TestResolve_DigestRefNameDoesNotShadowPresentDigest(t *testing.T) {
	ctx := context.Background()
	l := newRefNameLayout(t)
	pinned := l.manifest("pinned layer")
	other := l.manifest("other layer")
	l.writeIndex(withRefName(pinned, "v1"), withRefName(other, pinned.Digest.String()))

	for name, s := range openRefNameStores(t, l) {
		t.Run(name, func(t *testing.T) {
			got, err := s.Resolve(ctx, pinned.Digest.String())
			if err != nil {
				t.Fatalf("Resolve(%s) error = %v", pinned.Digest, err)
			}
			if got.Digest != pinned.Digest {
				t.Fatalf("Resolve(%s) digest = %s, want %s", pinned.Digest, got.Digest, pinned.Digest)
			}
			if got, err := s.Resolve(ctx, "v1"); err != nil || got.Digest != pinned.Digest {
				t.Fatalf("Resolve(v1) = %v, %v; want %s", got.Digest, err, pinned.Digest)
			}
		})
	}
}

func TestStore_Tag_RejectsMismatchedDigestReference(t *testing.T) {
	ctx := context.Background()
	l := newRefNameLayout(t)
	pinned := l.manifest("pinned layer")
	other := l.manifest("other layer")
	l.writeIndex()
	s, err := New(l.root)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if err := s.Tag(ctx, other, pinned.Digest.String()); !errors.Is(err, errdef.ErrInvalidReference) {
		t.Fatalf("Tag(other, %s) error = %v, want ErrInvalidReference", pinned.Digest, err)
	}
	// tagging a manifest by its own digest is still allowed
	if err := s.Tag(ctx, other, other.Digest.String()); err != nil {
		t.Fatalf("Tag(other, own digest) error = %v", err)
	}
	if err := s.Tag(ctx, other, "latest"); err != nil {
		t.Fatalf("Tag(other, latest) error = %v", err)
	}
	if got, err := s.Resolve(ctx, pinned.Digest.String()); err != nil || got.Digest != pinned.Digest {
		t.Fatalf("Resolve(%s) = %v, %v; want %s", pinned.Digest, got.Digest, err, pinned.Digest)
	}
}

// A layout already holding a poisoned alias still opens, and the alias is
// dropped the next time the index is saved.
func TestStore_DropsPersistedDigestRefName(t *testing.T) {
	ctx := context.Background()
	pinned := digest.FromString("pinned content")
	l := newRefNameLayout(t)
	other := l.manifest("other layer")
	l.writeIndex(withRefName(other, pinned.String()))

	s, err := New(l.root)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := s.Tag(ctx, other, "latest"); err != nil {
		t.Fatalf("Tag() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(l.root, ocispec.ImageIndexFile))
	if err != nil {
		t.Fatal(err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	for _, m := range index.Manifests {
		if m.Annotations[ocispec.AnnotationRefName] == pinned.String() {
			t.Fatalf("index.json still names %s as %s", m.Digest, pinned)
		}
	}
}

// Copying a pinned digest from a poisoned layout must fail instead of copying
// the substituted manifest and persisting the alias.
func TestCopy_DigestRefNameDoesNotSubstitute(t *testing.T) {
	ctx := context.Background()
	pinned := digest.FromString("pinned content")
	l := newRefNameLayout(t)
	other := l.manifest("other layer")
	l.writeIndex(withRefName(other, pinned.String()))
	src, err := NewFromFS(ctx, os.DirFS(l.root))
	if err != nil {
		t.Fatalf("NewFromFS() error = %v", err)
	}

	for _, dstRef := range []string{"", "prod"} {
		dst, err := New(t.TempDir())
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if root, err := oras.Copy(ctx, src, pinned.String(), dst, dstRef, oras.DefaultCopyOptions); err == nil {
			t.Fatalf("Copy(%s, dstRef=%q) = %s, want error", pinned, dstRef, root.Digest)
		}
		if exists, err := dst.Exists(ctx, other); err != nil || exists {
			t.Fatalf("Copy(dstRef=%q) wrote %s to destination (exists=%v, err=%v)", dstRef, other.Digest, exists, err)
		}
	}
}

// Verify reports a digest-shaped ref.name that does not match its manifest,
// and still treats that manifest as untagged, as GC does.
func TestVerify_ReportsMismatchedDigestRefName(t *testing.T) {
	ctx := context.Background()
	l := newRefNameLayout(t)
	pinned := l.manifest("pinned layer")
	other := l.manifest("other layer")
	l.writeIndex(withRefName(pinned, "v1"), withRefName(other, pinned.Digest.String()), withRefName(pinned, pinned.Digest.String()))

	report, err := Verify(ctx, os.DirFS(l.root), VerifyOptions{})
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if len(report.Layout) != 1 {
		t.Fatalf("Layout = %v, want one finding", report.Layout)
	}
	finding := report.Layout[0]
	if finding.Path != ocispec.ImageIndexFile || !errors.Is(finding.Reason, errdef.ErrInvalidReference) {
		t.Fatalf("Layout[0] = %+v, want index.json with ErrInvalidReference", finding)
	}
	if len(report.Failed) != 0 || len(report.Missing) != 0 {
		t.Fatalf("Failed = %v, Missing = %v; want none", report.Failed, report.Missing)
	}
	if got := entryPaths(report.Unreferenced); !slices.Contains(got, filePathOf(other)) {
		t.Fatalf("Unreferenced = %v, want it to contain %s", got, filePathOf(other))
	}

	// A well-formed layout has no such finding.
	clean := newRefNameLayout(t)
	clean.writeIndex(withRefName(clean.manifest("layer"), "v1"))
	report, err = Verify(ctx, os.DirFS(clean.root), VerifyOptions{})
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if len(report.Layout) != 0 {
		t.Fatalf("Layout = %v, want none", report.Layout)
	}
}

// A manifest that is only listed by an index is not in index.json, but must
// still be resolved as a manifest, or a copy leaves out the content it
// references.
func TestResolve_UnlistedManifestDigest(t *testing.T) {
	ctx := context.Background()
	l := newRefNameLayout(t)
	manifest := l.manifest("layer")
	child := manifest
	child.Platform = &ocispec.Platform{Architecture: "arm64", OS: "linux"}
	index, err := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{child},
	})
	if err != nil {
		t.Fatal(err)
	}
	l.writeIndex(withRefName(l.blob(ocispec.MediaTypeImageIndex, index), "v1"))
	layer := digest.FromString("layer")

	for name, s := range openRefNameStores(t, l) {
		t.Run(name, func(t *testing.T) {
			got, err := s.Resolve(ctx, manifest.Digest.String())
			if err != nil {
				t.Fatalf("Resolve(%s) error = %v", manifest.Digest, err)
			}
			if !reflect.DeepEqual(got, manifest) {
				t.Errorf("Resolve(%s) = %v, want %v", manifest.Digest, got, manifest)
			}
			got, err = s.Resolve(ctx, layer.String())
			if err != nil {
				t.Fatalf("Resolve(%s) error = %v", layer, err)
			}
			if want := "application/octet-stream"; got.MediaType != want {
				t.Errorf("Resolve(%s) media type = %s, want %s", layer, got.MediaType, want)
			}

			dst := memory.New()
			if _, err := oras.Copy(ctx, s.(oras.ReadOnlyTarget), manifest.Digest.String(), dst, "arm64", oras.DefaultCopyOptions); err != nil {
				t.Fatalf("Copy() error = %v", err)
			}
			if ok, err := dst.Exists(ctx, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: layer, Size: int64(len("layer"))}); err != nil || !ok {
				t.Errorf("layer exists after Copy() = %v, %v; want true", ok, err)
			}
		})
	}
}
