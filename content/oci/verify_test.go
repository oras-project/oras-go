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
	"context"
	"crypto/sha1"
	_ "crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
)

func blobFilePath(blob []byte) string {
	dgst := digest.FromBytes(blob)
	return path.Join(ocispec.ImageBlobsDir, dgst.Algorithm().String(), dgst.Encoded())
}

func entryPaths(entries []VerifyEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Path
	}
	return out
}

func mustContainPath(t *testing.T, entries []VerifyEntry, p string) VerifyEntry {
	t.Helper()
	for _, e := range entries {
		if e.Path == p {
			return e
		}
	}
	t.Fatalf("path %q not found in %v", p, entryPaths(entries))
	return VerifyEntry{}
}

func TestVerify_ValidBlob_MapFS(t *testing.T) {
	blob := []byte("valid-blob")
	p := blobFilePath(blob)
	fsys := fstest.MapFS{
		p: &fstest.MapFile{Data: blob},
	}

	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	if len(report.Verified) != 1 {
		t.Fatalf("Verified = %v, want 1 entry", entryPaths(report.Verified))
	}
	got := mustContainPath(t, report.Verified, p)
	if got.Reason != nil {
		t.Errorf("Verified reason = %v, want nil", got.Reason)
	}
	if len(report.Failed) != 0 {
		t.Errorf("Failed = %v, want none", entryPaths(report.Failed))
	}
	if len(report.Unverifiable) != 0 {
		t.Errorf("Unverifiable = %v, want none", entryPaths(report.Unverifiable))
	}
}

func TestVerify_CorruptedBlob_MapFS(t *testing.T) {
	blob := []byte("expected-content")
	p := blobFilePath(blob)
	fsys := fstest.MapFS{
		p: &fstest.MapFile{Data: []byte("corrupted-content")},
	}

	report, err := Verify(context.Background(), fsys, VerifyOptions{Concurrency: 1})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	if len(report.Verified) != 0 {
		t.Errorf("Verified = %v, want none", entryPaths(report.Verified))
	}
	got := mustContainPath(t, report.Failed, p)
	if !errors.Is(got.Reason, content.ErrMismatchedDigest) {
		t.Errorf("Failed reason = %v, want %v", got.Reason, content.ErrMismatchedDigest)
	}
}

func TestVerify_TruncatedBlob_MapFS(t *testing.T) {
	blob := []byte("0123456789abcdef")
	p := blobFilePath(blob)
	fsys := fstest.MapFS{
		p: &fstest.MapFile{Data: blob[:4]},
	}

	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	got := mustContainPath(t, report.Failed, p)
	if !errors.Is(got.Reason, content.ErrMismatchedDigest) {
		t.Errorf("Failed reason = %v, want %v", got.Reason, content.ErrMismatchedDigest)
	}
}

func TestVerify_UnsupportedAlgorithmDir_MapFS(t *testing.T) {
	blob := []byte("sha1-blob")
	h := sha1.Sum(blob)
	dgst := digest.NewDigestFromBytes("sha1", h[:])
	p := path.Join(ocispec.ImageBlobsDir, dgst.Algorithm().String(), dgst.Encoded())
	fsys := fstest.MapFS{
		p: &fstest.MapFile{Data: blob},
	}

	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	got := mustContainPath(t, report.Unverifiable, p)
	if !errors.Is(got.Reason, errdef.ErrUnsupported) {
		t.Errorf("Unverifiable reason = %v, want %v", got.Reason, errdef.ErrUnsupported)
	}
	if len(report.Verified) != 0 || len(report.Failed) != 0 {
		t.Errorf("unexpected Verified=%v Failed=%v", entryPaths(report.Verified), entryPaths(report.Failed))
	}
}

func TestVerify_NonDigestFilename_MapFS(t *testing.T) {
	p := path.Join(ocispec.ImageBlobsDir, "sha256", "not-a-digest")
	fsys := fstest.MapFS{
		p: &fstest.MapFile{Data: []byte("whatever")},
	}

	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	got := mustContainPath(t, report.Unverifiable, p)
	if got.Reason == nil {
		t.Error("Unverifiable reason = nil, want invalid digest")
	}
}

func TestVerify_StrayDirectoryUnderAlg_MapFS(t *testing.T) {
	p := path.Join(ocispec.ImageBlobsDir, "sha256", "straydir")
	fsys := fstest.MapFS{
		p: &fstest.MapFile{Mode: fs.ModeDir},
	}

	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	got := mustContainPath(t, report.Unverifiable, p)
	if got.Reason == nil {
		t.Error("Unverifiable reason = nil, want directory reason")
	}
}

func TestVerify_ResumeNextAndStrayFile(t *testing.T) {
	valid := []byte("keep-going")
	validPath := blobFilePath(valid)
	corrupt := []byte("original")
	corruptPath := blobFilePath(corrupt)
	stray := path.Join(ocispec.ImageBlobsDir, "not-an-algorithm")
	fsys := fstest.MapFS{
		validPath:   &fstest.MapFile{Data: valid},
		corruptPath: &fstest.MapFile{Data: []byte("changed")},
		stray:       &fstest.MapFile{Data: []byte("file-at-blobs-root")},
	}

	report, err := Verify(context.Background(), fsys, VerifyOptions{Concurrency: 2})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	mustContainPath(t, report.Verified, validPath)
	mustContainPath(t, report.Failed, corruptPath)
	mustContainPath(t, report.Unverifiable, stray)
}

func TestVerify_ContextCanceledBeforeStart(t *testing.T) {
	blob := []byte("valid-blob")
	fsys := fstest.MapFS{
		blobFilePath(blob): &fstest.MapFile{Data: blob},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	report, err := Verify(ctx, fsys, VerifyOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Verify() error = %v, want %v", err, context.Canceled)
	}
	if report != nil {
		t.Errorf("report = %#v, want nil", report)
	}
}

func TestVerify_ContextCanceledDuringHash(t *testing.T) {
	blob := []byte("valid-blob")
	p := blobFilePath(blob)
	inner := fstest.MapFS{
		p: &fstest.MapFile{Data: blob},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started := make(chan struct{})
	fsys := &stallOpenFS{
		FS:      inner,
		ctx:     ctx,
		started: started,
	}

	errCh := make(chan error, 1)
	var report *VerifyReport
	go func() {
		var err error
		report, err = Verify(ctx, fsys, VerifyOptions{Concurrency: 1})
		errCh <- err
	}()

	select {
	case <-started:
	case err := <-errCh:
		t.Fatal("Verify() returned before stalling:", err)
	}
	cancel()
	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Verify() error = %v, want %v", err, context.Canceled)
	}
	if report == nil {
		t.Fatal("report = nil, want partial report")
	}
}

func TestVerify_MissingBlobsDir(t *testing.T) {
	fsys := fstest.MapFS{}
	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err == nil {
		t.Fatal("Verify() error = nil, want unreadable blobs/")
	}
	if report != nil {
		t.Errorf("report = %#v, want nil", report)
	}
}

func TestVerify_UnreadableBlobFile(t *testing.T) {
	blob := []byte("cannot-read")
	p := blobFilePath(blob)
	inner := fstest.MapFS{
		p: &fstest.MapFile{Data: blob},
	}
	fsys := failOpenFS{FS: inner, fail: p}

	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	got := mustContainPath(t, report.Failed, p)
	if !errors.Is(got.Reason, os.ErrPermission) {
		t.Errorf("Failed reason = %v, want %v", got.Reason, os.ErrPermission)
	}
}

func TestVerify_UnreadableAlgorithmDir(t *testing.T) {
	blob := []byte("ok")
	validPath := blobFilePath(blob)
	algPath := path.Join(ocispec.ImageBlobsDir, "sha256")
	inner := fstest.MapFS{
		validPath: &fstest.MapFile{Data: blob},
	}
	fsys := failReadDirFS{FS: inner, fail: algPath}

	report, err := Verify(context.Background(), fsys, VerifyOptions{})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	got := mustContainPath(t, report.Failed, algPath)
	if got.Reason == nil {
		t.Error("Failed reason = nil, want read error")
	}
}

func TestVerify_EmptyBlobsDir(t *testing.T) {
	fsys := fstest.MapFS{
		ocispec.ImageBlobsDir: &fstest.MapFile{Mode: fs.ModeDir},
	}
	report, err := Verify(context.Background(), fsys, VerifyOptions{Concurrency: 0})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	if len(report.Verified) != 0 || len(report.Failed) != 0 || len(report.Unverifiable) != 0 {
		t.Errorf("report = %+v, want empty", report)
	}
}

func TestVerify_TempDir_ReadOnly(t *testing.T) {
	root := t.TempDir()
	valid := []byte("temp-valid")
	validDigest := digest.FromBytes(valid)
	validPath := filepath.Join(root, ocispec.ImageBlobsDir, validDigest.Algorithm().String(), validDigest.Encoded())
	if err := os.MkdirAll(filepath.Dir(validPath), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(validPath, valid, 0o444); err != nil {
		t.Fatal(err)
	}

	corrupt := []byte("temp-original")
	corruptDigest := digest.FromBytes(corrupt)
	corruptPath := filepath.Join(root, ocispec.ImageBlobsDir, corruptDigest.Algorithm().String(), corruptDigest.Encoded())
	if err := os.WriteFile(corruptPath, []byte("temp-changed"), 0o444); err != nil {
		t.Fatal(err)
	}

	truncated := []byte("0123456789")
	truncatedDigest := digest.FromBytes(truncated)
	truncatedPath := filepath.Join(root, ocispec.ImageBlobsDir, truncatedDigest.Algorithm().String(), truncatedDigest.Encoded())
	if err := os.WriteFile(truncatedPath, truncated[:3], 0o444); err != nil {
		t.Fatal(err)
	}

	unsupportedDir := filepath.Join(root, ocispec.ImageBlobsDir, "sha1")
	if err := os.MkdirAll(unsupportedDir, 0o777); err != nil {
		t.Fatal(err)
	}
	unsupportedName := "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	unsupportedPath := filepath.Join(unsupportedDir, unsupportedName)
	if err := os.WriteFile(unsupportedPath, []byte("sha1"), 0o444); err != nil {
		t.Fatal(err)
	}

	nondigestPath := filepath.Join(root, ocispec.ImageBlobsDir, "sha256", "not-a-digest")
	if err := os.WriteFile(nondigestPath, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}

	strayDir := filepath.Join(root, ocispec.ImageBlobsDir, "sha256", "straydir")
	if err := os.Mkdir(strayDir, 0o777); err != nil {
		t.Fatal(err)
	}

	before := snapshotDir(t, root)
	report, err := Verify(context.Background(), os.DirFS(root), VerifyOptions{Concurrency: -1})
	if err != nil {
		t.Fatal("Verify() error =", err)
	}
	after := snapshotDir(t, root)
	if len(before) != len(after) {
		t.Fatalf("layout mutated: before %d entries, after %d", len(before), len(after))
	}
	for p, meta := range before {
		got, ok := after[p]
		if !ok {
			t.Fatalf("path %s was removed", p)
		}
		if got != meta {
			t.Errorf("path %s mutated: before %#v after %#v", p, meta, got)
		}
	}

	slashValid := path.Join(ocispec.ImageBlobsDir, validDigest.Algorithm().String(), validDigest.Encoded())
	slashCorrupt := path.Join(ocispec.ImageBlobsDir, corruptDigest.Algorithm().String(), corruptDigest.Encoded())
	slashTruncated := path.Join(ocispec.ImageBlobsDir, truncatedDigest.Algorithm().String(), truncatedDigest.Encoded())
	slashUnsupported := path.Join(ocispec.ImageBlobsDir, "sha1", unsupportedName)
	slashNondigest := path.Join(ocispec.ImageBlobsDir, "sha256", "not-a-digest")
	slashStray := path.Join(ocispec.ImageBlobsDir, "sha256", "straydir")

	mustContainPath(t, report.Verified, slashValid)
	mustContainPath(t, report.Failed, slashCorrupt)
	mustContainPath(t, report.Failed, slashTruncated)
	mustContainPath(t, report.Unverifiable, slashUnsupported)
	mustContainPath(t, report.Unverifiable, slashNondigest)
	mustContainPath(t, report.Unverifiable, slashStray)
}

type fileMeta struct {
	size    int64
	mode    fs.FileMode
	modTime int64
	isDir   bool
}

func snapshotDir(t *testing.T, root string) map[string]fileMeta {
	t.Helper()
	out := make(map[string]fileMeta)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = fileMeta{
			size:    info.Size(),
			mode:    info.Mode(),
			modTime: info.ModTime().UnixNano(),
			isDir:   d.IsDir(),
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type failOpenFS struct {
	fs.FS
	fail string
}

func (f failOpenFS) Open(name string) (fs.File, error) {
	if name == f.fail {
		return nil, os.ErrPermission
	}
	return f.FS.Open(name)
}

type failReadDirFS struct {
	fs.FS
	fail string
}

func (f failReadDirFS) Open(name string) (fs.File, error) {
	return f.FS.Open(name)
}

func (f failReadDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == f.fail {
		return nil, os.ErrPermission
	}
	return fs.ReadDir(f.FS, name)
}

type stallOpenFS struct {
	fs.FS
	ctx     context.Context
	started chan struct{}
}

func (s *stallOpenFS) Open(name string) (fs.File, error) {
	f, err := s.FS.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.IsDir() {
		return f, nil
	}
	return &stallFile{File: f, ctx: s.ctx, started: s.started}, nil
}

type stallFile struct {
	fs.File
	ctx     context.Context
	started chan struct{}
	once    sync.Once
}

func (f *stallFile) Read(p []byte) (int, error) {
	f.once.Do(func() {
		close(f.started)
	})
	<-f.ctx.Done()
	return 0, f.ctx.Err()
}

func TestVerifyReport_OK(t *testing.T) {
	tests := []struct {
		name   string
		report *VerifyReport
		want   bool
	}{
		{
			name:   "nil report",
			report: nil,
			want:   false,
		},
		{
			name:   "zero value",
			report: &VerifyReport{},
			want:   false,
		},
		{
			name:   "clean complete",
			report: &VerifyReport{ReachabilityComplete: true},
			want:   true,
		},
		{
			name: "failed entry",
			report: &VerifyReport{
				ReachabilityComplete: true,
				Failed:               []VerifyEntry{{Path: "blobs/sha256/abc", Reason: content.ErrMismatchedDigest}},
			},
			want: false,
		},
		{
			name: "missing entry",
			report: &VerifyReport{
				ReachabilityComplete: true,
				Missing:              []VerifyEntry{{Path: "blobs/sha256/abc", Reason: errdef.ErrNotFound}},
			},
			want: false,
		},
		{
			name: "layout finding only",
			report: &VerifyReport{
				ReachabilityComplete: true,
				Layout:               []LayoutFinding{{Path: "ingest/partial", Reason: errInterruptedWrite}},
			},
			want: true,
		},
		{
			name: "unreferenced only",
			report: &VerifyReport{
				ReachabilityComplete: true,
				Unreferenced:         []VerifyEntry{{Path: "blobs/sha256/abc"}},
			},
			want: true,
		},
		{
			name: "unverifiable only",
			report: &VerifyReport{
				ReachabilityComplete: true,
				Unverifiable:         []VerifyEntry{{Path: "blobs/sha1/abc", Reason: errdef.ErrUnsupported}},
			},
			want: true,
		},
		{
			name: "incomplete with verified only",
			report: &VerifyReport{
				Verified: []VerifyEntry{{Path: "blobs/sha256/abc"}},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.report.OK(); got != tc.want {
				t.Errorf("OK() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVerify_OK(t *testing.T) {
	tests := []struct {
		name         string
		build        func(t *testing.T) fs.FS
		wantComplete bool
		wantOK       bool
		check        func(t *testing.T, report *VerifyReport)
	}{
		{
			name: "clean layout",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, _ := b.image("a", nil)
				b.tag(m, "v1")
				return b.fsys()
			},
			wantComplete: true,
			wantOK:       true,
		},
		{
			name: "failed only",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, layer := b.image("a", nil)
				b.tag(m, "v1")
				b.files[filePathOf(layer)] = &fstest.MapFile{Data: []byte("tampered")}
				return b.fsys()
			},
			wantComplete: true,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 1 || len(report.Missing) != 0 {
					t.Errorf("Failed=%v Missing=%v, want 1 failed and 0 missing", entryPaths(report.Failed), entryPaths(report.Missing))
				}
			},
		},
		{
			name: "missing only",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, layer := b.image("a", nil)
				b.tag(m, "v1")
				b.remove(layer)
				return b.fsys()
			},
			wantComplete: true,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 0 || len(report.Missing) != 1 {
					t.Errorf("Failed=%v Missing=%v, want 0 failed and 1 missing", entryPaths(report.Failed), entryPaths(report.Missing))
				}
			},
		},
		{
			name: "layout finding only",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, _ := b.image("a", nil)
				b.tag(m, "v1")
				b.files["ingest/partial"] = &fstest.MapFile{Data: []byte("leftover")}
				delete(b.files, ocispec.ImageLayoutFile)
				return b.fsys()
			},
			wantComplete: true,
			wantOK:       true,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Layout) == 0 {
					t.Error("Layout = empty, want layout findings")
				}
			},
		},
		{
			name: "unreferenced only",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, _ := b.image("a", nil)
				b.tag(m, "v1")
				b.blob(ocispec.MediaTypeImageLayer, []byte("orphan"))
				return b.fsys()
			},
			wantComplete: true,
			wantOK:       true,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Unreferenced) != 1 {
					t.Errorf("Unreferenced = %v, want 1 entry", entryPaths(report.Unreferenced))
				}
			},
		},
		{
			name: "index.json missing",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				b.blob(ocispec.MediaTypeImageLayer, []byte("intact"))
				fsys := b.fsys()
				delete(fsys, ocispec.ImageIndexFile)
				return fsys
			},
			wantComplete: false,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 0 || len(report.Missing) != 0 {
					t.Errorf("Failed=%v Missing=%v, want none", entryPaths(report.Failed), entryPaths(report.Missing))
				}
			},
		},
		{
			name: "index.json invalid",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				b.blob(ocispec.MediaTypeImageLayer, []byte("intact"))
				fsys := b.fsys()
				fsys[ocispec.ImageIndexFile] = &fstest.MapFile{Data: []byte("{not-json")}
				return fsys
			},
			wantComplete: false,
			wantOK:       false,
		},
		{
			name: "unparsable manifest blob",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				broken := b.blob(ocispec.MediaTypeImageManifest, []byte("{not-json"))
				b.tag(broken, "broken")
				return b.fsys()
			},
			wantComplete: false,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 0 || len(report.Missing) != 0 {
					t.Errorf("Failed=%v Missing=%v, want none", entryPaths(report.Failed), entryPaths(report.Missing))
				}
				if len(report.Unverifiable) != 1 {
					t.Errorf("Unverifiable = %v, want 1 entry", entryPaths(report.Unverifiable))
				}
			},
		},
		{
			name: "malformed digest in index.json",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				b.files[ocispec.ImageBlobsDir+"/sha256"] = &fstest.MapFile{Mode: fs.ModeDir}
				b.untagged(ocispec.Descriptor{
					MediaType: ocispec.MediaTypeImageManifest,
					Digest:    "not-a-digest",
					Size:      10,
				})
				return b.fsys()
			},
			wantComplete: false,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 0 || len(report.Missing) != 0 {
					t.Errorf("Failed=%v Missing=%v, want none", entryPaths(report.Failed), entryPaths(report.Missing))
				}
			},
		},
		{
			name: "unsupported algorithm blob only",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				blob := []byte("sha1-blob")
				h := sha1.Sum(blob)
				dgst := digest.NewDigestFromBytes("sha1", h[:])
				p := path.Join(ocispec.ImageBlobsDir, dgst.Algorithm().String(), dgst.Encoded())
				b.files[p] = &fstest.MapFile{Data: blob}
				return b.fsys()
			},
			wantComplete: true,
			wantOK:       true,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Unverifiable) != 1 || len(report.Failed) != 0 || len(report.Missing) != 0 {
					t.Errorf("Unverifiable=%v Failed=%v Missing=%v, want 1 unverifiable only",
						entryPaths(report.Unverifiable), entryPaths(report.Failed), entryPaths(report.Missing))
				}
			},
		},
		{
			name: "referenced blob is a directory",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, layer := b.image("a", nil)
				b.tag(m, "v1")
				b.files[filePathOf(layer)] = &fstest.MapFile{Mode: fs.ModeDir}
				return b.fsys()
			},
			wantComplete: false,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 0 || len(report.Missing) != 0 || len(report.Unreferenced) != 0 {
					t.Errorf("Failed=%v Missing=%v Unreferenced=%v, want none",
						entryPaths(report.Failed), entryPaths(report.Missing), entryPaths(report.Unreferenced))
				}
			},
		},
		{
			name: "referenced blob is a symlink",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, layer := b.image("a", nil)
				b.tag(m, "v1")
				b.files[filePathOf(layer)].Mode = fs.ModeSymlink
				return b.fsys()
			},
			wantComplete: false,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 0 || len(report.Missing) != 0 || len(report.Unreferenced) != 0 {
					t.Errorf("Failed=%v Missing=%v Unreferenced=%v, want none",
						entryPaths(report.Failed), entryPaths(report.Missing), entryPaths(report.Unreferenced))
				}
			},
		},
		{
			name: "referenced unsupported algorithm blob",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				blob := []byte("sha1-blob")
				h := sha1.Sum(blob)
				dgst := digest.NewDigestFromBytes("sha1", h[:])
				desc := ocispec.Descriptor{
					MediaType: ocispec.MediaTypeImageLayer,
					Digest:    dgst,
					Size:      int64(len(blob)),
				}
				b.files[filePathOf(desc)] = &fstest.MapFile{Data: blob}
				b.tag(desc, "v1")
				return b.fsys()
			},
			wantComplete: false,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Unverifiable) != 1 || len(report.Failed) != 0 || len(report.Missing) != 0 {
					t.Errorf("Unverifiable=%v Failed=%v Missing=%v, want 1 unverifiable only",
						entryPaths(report.Unverifiable), entryPaths(report.Failed), entryPaths(report.Missing))
				}
			},
		},
		{
			name: "gcReachable error",
			build: func(t *testing.T) fs.FS {
				b := newLayoutBuilder(t)
				m, _, _ := b.image("a", nil)
				b.tag(m, "v1")
				return &failAfterOpensFS{
					FS:        b.fsys(),
					target:    filePathOf(m),
					failAfter: 3, // verifyBlob, content.Successors, manifestutil.Subject; fails in gcReachable
				}
			},
			wantComplete: false,
			wantOK:       false,
			check: func(t *testing.T, report *VerifyReport) {
				if len(report.Failed) != 0 || len(report.Missing) != 0 {
					t.Errorf("Failed=%v Missing=%v, want none", entryPaths(report.Failed), entryPaths(report.Missing))
				}
				if len(report.Unverifiable) != 1 {
					t.Fatalf("Unverifiable = %v, want 1 entry", entryPaths(report.Unverifiable))
				}
				mustContainPath(t, report.Unverifiable, ocispec.ImageIndexFile)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			report, err := Verify(context.Background(), tc.build(t), VerifyOptions{})
			if err != nil {
				t.Fatalf("Verify() error = %v", err)
			}
			if report.ReachabilityComplete != tc.wantComplete {
				t.Errorf("ReachabilityComplete = %v, want %v", report.ReachabilityComplete, tc.wantComplete)
			}
			if got := report.OK(); got != tc.wantOK {
				t.Errorf("OK() = %v, want %v", got, tc.wantOK)
			}
			if tc.check != nil {
				tc.check(t, report)
			}
		})
	}
}

func TestVerify_OK_ContextCanceled(t *testing.T) {
	b := newLayoutBuilder(t)
	m, _, layer := b.image("a", nil)
	b.tag(m, "v1")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started := make(chan struct{})
	fsys := &stallTargetOpenFS{
		FS:      b.fsys(),
		target:  filePathOf(layer),
		ctx:     ctx,
		started: started,
	}

	errCh := make(chan error, 1)
	var report *VerifyReport
	go func() {
		var err error
		report, err = Verify(ctx, fsys, VerifyOptions{Concurrency: 1})
		errCh <- err
	}()

	select {
	case <-started:
	case err := <-errCh:
		t.Fatal("Verify() returned before stalling:", err)
	}
	cancel()
	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Verify() error = %v, want %v", err, context.Canceled)
	}
	if report == nil {
		t.Fatal("report = nil, want partial report")
	}
	if report.ReachabilityComplete {
		t.Error("ReachabilityComplete = true, want false on cancellation")
	}
	if report.OK() {
		t.Error("OK() = true, want false on cancellation")
	}
}

type failAfterOpensFS struct {
	fs.FS
	target    string
	failAfter int
	mu        sync.Mutex
	opens     int
}

func (f *failAfterOpensFS) Open(name string) (fs.File, error) {
	if name == f.target {
		f.mu.Lock()
		f.opens++
		shouldFail := f.opens > f.failAfter
		f.mu.Unlock()
		if shouldFail {
			return nil, os.ErrPermission
		}
	}
	return f.FS.Open(name)
}

type stallTargetOpenFS struct {
	fs.FS
	target  string
	ctx     context.Context
	started chan struct{}
}

func (s *stallTargetOpenFS) Open(name string) (fs.File, error) {
	f, err := s.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if name != s.target {
		return f, nil
	}
	return &stallFile{File: f, ctx: s.ctx, started: s.started}, nil
}
