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
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/oras-project/oras-go/v3/errdef"
)

func Test_tarDirectory(t *testing.T) {
	setup := func(t *testing.T) (tmpdir string, gz *os.File, gw *gzip.Writer) {
		tmpdir = t.TempDir()

		paths := []string{
			filepath.Join(tmpdir, "file1.txt"),
			filepath.Join(tmpdir, "file2.txt"),
		}

		for _, p := range paths {
			err := os.WriteFile(p, []byte("test content"), 0644)
			if err != nil {
				t.Fatal(err)
			}
		}

		gz, err := os.CreateTemp(tmpdir, "tarDirectory-*")
		if err != nil {
			t.Fatal(err)
		}

		return tmpdir, gz, gzip.NewWriter(gz)
	}

	t.Run("success", func(t *testing.T) {
		tmpdir, gz, gw := setup(t)
		defer func() {
			if err := gw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
		}()

		err := tarDirectory(context.Background(), tmpdir, "prefix", gw, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		_, err = gz.Stat()
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		tmpdir, gz, gw := setup(t)
		defer func() {
			if err := gw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := tarDirectory(ctx, tmpdir, "prefix", gw, nil, nil)
		if err == nil {
			t.Fatal("expected context cancellation error, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled error, got %v", err)
		}

		_, err = gz.Stat()
		if err != nil {
			t.Fatal(err)
		}
	})
}

func Test_ensureBasePath(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "hello world", "foo", "bar"), 0700); err != nil {
		t.Fatal("failed to create temp folders:", err)
	}
	baseRel := "hello world/foo"
	baseAbs := filepath.Join(root, baseRel)

	tests := []struct {
		name    string
		target  string
		want    string
		wantErr bool
	}{
		{
			name:   "valid case (depth 0)",
			target: "hello world/foo",
			want:   ".",
		},
		{
			name:   "valid case (depth 1)",
			target: "hello world/foo/bar",
			want:   "bar",
		},
		{
			name:   "valid case (depth 2)",
			target: "hello world/foo/bar/fun",
			want:   filepath.Join("bar", "fun"),
		},
		{
			name:    "invalid prefix",
			target:  "hello world/fun",
			wantErr: true,
		},
		{
			name:    "invalid prefix",
			target:  "hello/foo",
			wantErr: true,
		},
		{
			name:    "bad traversal",
			target:  "hello world/foo/..",
			wantErr: true,
		},
		{
			name:   "valid traversal",
			target: "hello world/foo/../foo/bar/../bar",
			want:   "bar",
		},
		{
			name:    "complex traversal",
			target:  "hello world/foo/../foo/bar/../..",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveRelToBase(baseAbs, baseRel, tt.target)
			if (err != nil) != tt.wantErr {
				t.Errorf("ensureBasePath() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("ensureBasePath() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_ensureLinkPath(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "hello world", "foo", "bar"), 0700); err != nil {
		t.Fatal("failed to create temp folders:", err)
	}
	baseRel := "hello world/foo"
	baseAbs := filepath.Join(root, baseRel)

	tests := []struct {
		name    string
		link    string
		target  string
		want    string
		wantErr bool
	}{
		{
			name:   "valid case (depth 1)",
			link:   "hello world/foo/bar",
			target: "fun",
			want:   "fun",
		},
		{
			name:   "valid case (depth 2)",
			link:   "hello world/foo/bar/fun",
			target: "../fun",
			want:   "../fun",
		},
		{
			name:    "invalid prefix",
			link:    "hello world/foo",
			target:  "fun",
			wantErr: true,
		},
		{
			name:    "bad traversal",
			link:    "hello world/foo/bar",
			target:  "../fun",
			wantErr: true,
		},
		{
			name:   "valid traversal",
			link:   "hello world/foo/../foo/bar/../bar", // hello world/foo/bar
			target: "../foo/../foo/fun",
			want:   "../foo/../foo/fun",
		},
		{
			name:    "complex traversal",
			link:    "hello world/foo/bar",
			target:  "../foo/../../fun",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ensureLinkPath(baseAbs, baseRel, tt.link, tt.target)
			if (err != nil) != tt.wantErr {
				t.Errorf("ensureLinkPath() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("ensureLinkPath() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_extractTarGzip_Error(t *testing.T) {
	t.Run("Non-existing file", func(t *testing.T) {
		err := extractTarGzip("", "", "non-existing-file", "", "", nil, false)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})
}

func Test_extractTarGzip_Checksum(t *testing.T) {
	tarData := createTar(t, []tarEntry{
		{name: "base/", mode: os.ModeDir | 0777},
		{name: "base/test.txt", content: "hello world", mode: 0666},
	})
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(tarData); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	gzPath := filepath.Join(t.TempDir(), "base.tar.gz")
	if err := os.WriteFile(gzPath, gzBuf.Bytes(), 0666); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		checksum    string
		wantErr     error // nil means success
		wantErrText string
		wantFile    bool
	}{
		{
			name:     "no checksum skips verification",
			checksum: "",
			wantFile: true,
		},
		{
			name:     "matching checksum",
			checksum: digest.FromBytes(tarData).String(),
			wantFile: true,
		},
		{
			name:        "mismatched checksum",
			checksum:    digest.FromString("something else").String(),
			wantErrText: "content digest mismatch",
			wantFile:    true,
		},
		{
			name:     "malformed encoded value",
			checksum: "sha256:not-hex",
			wantErr:  errdef.ErrInvalidDigest,
		},
		{
			name:     "missing algorithm",
			checksum: "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9",
			wantErr:  errdef.ErrInvalidDigest,
		},
		{
			name:     "unavailable algorithm",
			checksum: "unknown:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9",
			wantErr:  errdef.ErrUnsupported,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dirPath := filepath.Join(t.TempDir(), "base")
			buf := make([]byte, 32*1024)
			err := extractTarGzip(dirPath, "base", gzPath, AnnotationDigest, tt.checksum, buf, false)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("extractTarGzip() error = %v, want %v", err, tt.wantErr)
				}
			case tt.wantErrText != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErrText) {
					t.Fatalf("extractTarGzip() error = %v, want %q", err, tt.wantErrText)
				}
			default:
				if err != nil {
					t.Fatalf("extractTarGzip() error = %v", err)
				}
			}
			_, statErr := os.Stat(filepath.Join(dirPath, "test.txt"))
			if gotFile := statErr == nil; gotFile != tt.wantFile {
				t.Fatalf("extracted file exists = %v, want %v (stat error: %v)", gotFile, tt.wantFile, statErr)
			}
		})
	}
}

func Test_extractTarGzip_ChecksumPaddedRecord(t *testing.T) {
	// GNU tar and Python's tarfile pad an archive with zero blocks after its
	// end marker, up to a 10240-byte record.
	tarData := createTar(t, []tarEntry{
		{name: "base/", mode: os.ModeDir | 0777},
		{name: "base/test.txt", content: "hello world", mode: 0666},
	})
	const recordSize = 10240
	tarData = append(tarData, make([]byte, recordSize-len(tarData)%recordSize)...)

	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(tarData); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	gzPath := filepath.Join(t.TempDir(), "base.tar.gz")
	if err := os.WriteFile(gzPath, gzBuf.Bytes(), 0666); err != nil {
		t.Fatal(err)
	}

	dirPath := filepath.Join(t.TempDir(), "base")
	buf := make([]byte, 32*1024)
	checksum := digest.FromBytes(tarData).String()
	if err := extractTarGzip(dirPath, "base", gzPath, AnnotationDigest, checksum, buf, false); err != nil {
		t.Fatalf("extractTarGzip() error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dirPath, "test.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "hello world"; string(got) != want {
		t.Errorf("extracted content = %q, want %q", got, want)
	}
}

func Test_parseTarDigest_UsesAnnotationKey(t *testing.T) {
	_, err := parseTarDigest(AnnotationDigestLegacy, "not-a-digest")
	if err == nil {
		t.Fatal("parseTarDigest() error = nil, want invalid digest error")
	}
	if !strings.Contains(err.Error(), AnnotationDigestLegacy) {
		t.Errorf("parseTarDigest() error = %q, want annotation key %q",
			err, AnnotationDigestLegacy)
	}
}

func Test_extractTarDirectory(t *testing.T) {
	tests := []struct {
		name      string
		tarData   []byte
		wantFiles map[string]string // map of file paths to their expected contents
		wantErr   bool
	}{
		{
			name: "valid files should be exracted",
			tarData: createTar(t, []tarEntry{
				{name: "base/", mode: os.ModeDir | 0777},
				{name: "base/test.txt", content: "hello world", mode: 0666},
				{name: "base/file_symlink", linkname: "test.txt", mode: os.ModeSymlink | 0666},
			}),
			wantFiles: map[string]string{
				"base/test.txt":     "hello world",
				"base/file_symlink": "hello world",
			},
			wantErr: false,
		},
		{
			name: "non-regular files",
			tarData: createTar(t, []tarEntry{
				{name: "base/something", isNonRegular: true},
			}),
			wantErr: false,
		},
		{
			name: "filepath outside of working dir should fail",
			tarData: createTar(t, []tarEntry{
				{name: "test.txt", content: "hello world", mode: 0666},
			}),
			wantErr: true,
		},
		{
			name: "symlink to a bad target should fail",
			tarData: createTar(t, []tarEntry{
				{name: "base/file_symlink", linkname: "base/test.txt", mode: os.ModeSymlink | 0666},
			}),
			wantErr: true,
		},
		{
			name:    "invalid tar header",
			tarData: []byte("random data"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			dirName := "base"
			dirPath := filepath.Join(tempDir, dirName)
			buf := make([]byte, 1024)

			if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tt.tarData), buf, false); (err != nil) != tt.wantErr {
				t.Fatalf("extractTarDirectory() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				for path, wantContent := range tt.wantFiles {
					filePath := filepath.Join(tempDir, path)
					fi, err := os.Lstat(filePath)
					if err != nil {
						t.Fatalf("failed to stat file %s: %v", filePath, err)
					}

					if fi.Mode()&os.ModeSymlink != 0 {
						filePath, err = os.Readlink(filePath)
						if err != nil {
							t.Fatalf("failed to read link %s: %v", filePath, err)
						}
						if !filepath.IsAbs(filePath) {
							filePath = filepath.Join(dirPath, filePath)
						}
					}
					gotContent, err := os.ReadFile(filePath)
					if err != nil {
						t.Fatalf("failed to read file %s: %v", filePath, err)
					}
					if string(gotContent) != wantContent {
						t.Errorf("file content = %s, want %s", gotContent, wantContent)
					}
				}
			}
		})
	}
}

// Test_recheckSymlinks checks that a link is accepted or refused in the same
// way for every spelling of the root, the root of the file system included.
func Test_recheckSymlinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirPath := filepath.Join(dir, "a")
	for _, d := range []string{dirPath, filepath.Join(dir, "ab")} {
		if err := os.Mkdir(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "file.txt"), []byte("test"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	sep := string(filepath.Separator)
	roots := []struct {
		name string
		path string
	}{
		{"file system root", filepath.VolumeName(dir) + sep},
		{"directory", dir},
		{"directory with trailing separator", dir + sep},
	}
	links := []struct {
		name    string
		target  string
		wantErr error
	}{
		{"inside", "file.txt", nil},
		{"dangling", "missing.txt", nil},
		{"parent", "..", ErrPathTraversalDisallowed},
		{"sibling with the same prefix", filepath.Join("..", "ab", "file.txt"), ErrPathTraversalDisallowed},
	}
	for _, r := range roots {
		for _, l := range links {
			t.Run(r.name+"/"+l.name, func(t *testing.T) {
				root, err := os.OpenRoot(r.path)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				link := filepath.Join(dirPath, "link")
				if err := os.Symlink(l.target, link); err != nil {
					t.Skip("symlinks not available:", err)
				}
				defer os.Remove(link)
				name, err := filepath.Rel(r.path, link)
				if err != nil {
					t.Fatal(err)
				}

				err = recheckSymlinks(root, dirPath, []extractedSymlink{{name: name, target: l.target}})
				if !errors.Is(err, l.wantErr) {
					t.Errorf("recheckSymlinks() error = %v, want %v", err, l.wantErr)
				}
				_, err = os.Lstat(link)
				if removed := os.IsNotExist(err); removed != (l.wantErr != nil) {
					t.Errorf("link removed = %v, want %v", removed, l.wantErr != nil)
				}
			})
		}

		t.Run(r.name+"/name outside the root", func(t *testing.T) {
			root, err := os.OpenRoot(r.path)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			for _, name := range []string{"..", filepath.Join("..", "ab", "link"), filepath.Join(dir, "ab", "link")} {
				if err := recheckSymlinks(root, dirPath, []extractedSymlink{{name: name}}); !errors.Is(err, ErrPathTraversalDisallowed) {
					t.Errorf("recheckSymlinks(%q) error = %v, want %v", name, err, ErrPathTraversalDisallowed)
				}
			}
		})
	}
}

func Test_extractTarDirectory_HardLink(t *testing.T) {
	t.Run("hard link with a good path should be extracted", func(t *testing.T) {
		tempDir := t.TempDir()
		dirName := "base"
		dirPath := filepath.Join(tempDir, dirName)
		linkPath := filepath.Join(dirPath, "test.txt")
		fileContent := "hello world"
		buf := make([]byte, 1024)

		tarData := createTar(t, []tarEntry{
			{name: "base/", mode: os.ModeDir | 0777},
			{name: "base/test.txt", content: fileContent, mode: 0666},
			{name: "base/test_hardlink", linkname: linkPath, mode: 0666, isHardLink: true},
		})

		if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), buf, false); err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}

		// verify extracted hard link file
		gotContent, err := os.ReadFile(linkPath)
		if err != nil {
			t.Fatalf("failed to read file %s: %v", linkPath, err)
		}
		if string(gotContent) != fileContent {
			t.Errorf("file content = %s, want %s", gotContent, fileContent)
		}
	})

	t.Run("hard link with a bad path should fail", func(t *testing.T) {
		tempDir := t.TempDir()
		dirName := "base"
		dirPath := filepath.Join(tempDir, dirName)
		buf := make([]byte, 1024)

		tarData := createTar(t, []tarEntry{
			{name: "base/test_hardlink", linkname: "whatever", mode: 0666, isHardLink: true},
		})

		if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), buf, false); err == nil {
			t.Error("extractTarDirectory() error = nil, wantErr = true")
		}
	})

	t.Run("hard link with relative linkname must not escape extract dir via process CWD", func(t *testing.T) {
		// GHSA-fxhp-mv3v-67qp: a tarball TypeLink entry with a relative Linkname
		// was passed verbatim to os.Link, which resolves relative paths against the
		// process CWD rather than the link file's directory. An attacker-controlled
		// registry could use this to hardlink a CWD file into the extract tree.
		cwdDir := t.TempDir()
		sentinelPath := filepath.Join(cwdDir, "sentinel.txt")
		if err := os.WriteFile(sentinelPath, []byte("secret"), 0600); err != nil {
			t.Fatal(err)
		}

		origDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(cwdDir); err != nil {
			t.Fatal(err)
		}
		defer os.Chdir(origDir) //nolint:errcheck

		extractDir := t.TempDir()
		dirName := "base"
		dirPath := filepath.Join(extractDir, dirName)
		buf := make([]byte, 1024)

		// The relative Linkname "sentinel.txt" would resolve against the process
		// CWD (cwdDir) via link(2) if not explicitly resolved first.
		tarData := createTar(t, []tarEntry{
			{name: "base/", mode: os.ModeDir | 0777},
			{name: "base/evil_link", linkname: "sentinel.txt", mode: 0666, isHardLink: true},
		})

		err = extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), buf, false)
		if err != nil {
			// Expected: target resolves to <extractDir>/base/sentinel.txt which
			// doesn't exist, so os.Link returns an error. No escape occurred.
			return
		}

		// If extraction succeeded, verify the hardlink does not share an inode
		// with the CWD sentinel file (i.e., it did not escape the extract dir).
		evilLinkPath := filepath.Join(dirPath, "evil_link")
		evilInfo, statErr := os.Lstat(evilLinkPath)
		if statErr != nil {
			return // link was not created; no escape
		}
		sentinelInfo, statErr := os.Lstat(sentinelPath)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if os.SameFile(evilInfo, sentinelInfo) {
			t.Error("hardlink escaped extract dir: evil_link shares inode with CWD sentinel file")
		}
	})
}

func Test_extractTarDirectory_HardLink_ArchiveRoot(t *testing.T) {
	const dirName = "base"

	extract := func(t *testing.T, entries []tarEntry) (dirPath string, err error) {
		t.Helper()
		dirPath = filepath.Join(t.TempDir(), dirName)
		tarData := createTar(t, entries)
		err = extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), false)
		return dirPath, err
	}

	assertSameFile := func(t *testing.T, a, b string) {
		t.Helper()
		infoA, err := os.Lstat(a)
		if err != nil {
			t.Fatalf("failed to stat %s: %v", a, err)
		}
		infoB, err := os.Lstat(b)
		if err != nil {
			t.Fatalf("failed to stat %s: %v", b, err)
		}
		if !os.SameFile(infoA, infoB) {
			t.Errorf("%s and %s are not hard links of the same file", a, b)
		}
	}

	t.Run("linkname is an archive root path across directories", func(t *testing.T) {
		dirPath, err := extract(t, []tarEntry{
			{name: "base/", mode: os.ModeDir | 0755},
			{name: "base/a/", mode: os.ModeDir | 0755},
			{name: "base/b/", mode: os.ModeDir | 0755},
			{name: "base/a/file", content: "same content\n", mode: 0644},
			{name: "base/b/file", linkname: "base/a/file", mode: 0644, isHardLink: true},
		})
		if err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}
		assertSameFile(t, filepath.Join(dirPath, "a", "file"), filepath.Join(dirPath, "b", "file"))
		got, err := os.ReadFile(filepath.Join(dirPath, "b", "file"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "same content\n" {
			t.Errorf("content = %q, want %q", got, "same content\n")
		}
	})

	t.Run("linkname in the same directory is an archive root path", func(t *testing.T) {
		dirPath, err := extract(t, []tarEntry{
			{name: "base/a/", mode: os.ModeDir | 0755},
			{name: "base/a/file", content: "x", mode: 0644},
			{name: "base/a/copy", linkname: "base/a/file", mode: 0644, isHardLink: true},
		})
		if err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}
		assertSameFile(t, filepath.Join(dirPath, "a", "file"), filepath.Join(dirPath, "a", "copy"))
	})

	t.Run("nested directories in both directions", func(t *testing.T) {
		dirPath, err := extract(t, []tarEntry{
			{name: "base/x/y/z/", mode: os.ModeDir | 0755},
			{name: "base/p/q/", mode: os.ModeDir | 0755},
			{name: "base/x/y/z/deep", content: "deep", mode: 0644},
			{name: "base/top", linkname: "base/x/y/z/deep", mode: 0644, isHardLink: true},
			{name: "base/p/q/up", linkname: "base/top", mode: 0644, isHardLink: true},
			{name: "base/x/y/z/again", linkname: "base/p/q/up", mode: 0644, isHardLink: true},
		})
		if err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}
		deep := filepath.Join(dirPath, "x", "y", "z", "deep")
		assertSameFile(t, deep, filepath.Join(dirPath, "top"))
		assertSameFile(t, deep, filepath.Join(dirPath, "p", "q", "up"))
		assertSameFile(t, deep, filepath.Join(dirPath, "x", "y", "z", "again"))
	})

	t.Run("linkname with dot-dot components that stay inside the root", func(t *testing.T) {
		dirPath, err := extract(t, []tarEntry{
			{name: "base/a/", mode: os.ModeDir | 0755},
			{name: "base/b/", mode: os.ModeDir | 0755},
			{name: "base/a/file", content: "x", mode: 0644},
			{name: "base/b/file", linkname: "base/b/../a/file", mode: 0644, isHardLink: true},
		})
		if err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}
		assertSameFile(t, filepath.Join(dirPath, "a", "file"), filepath.Join(dirPath, "b", "file"))
	})

	t.Run("absolute linkname inside the root is accepted", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), dirName)
		tarData := createTar(t, []tarEntry{
			{name: "base/a/", mode: os.ModeDir | 0755},
			{name: "base/b/", mode: os.ModeDir | 0755},
			{name: "base/a/file", content: "x", mode: 0644},
			{name: "base/b/file", linkname: filepath.Join(dirPath, "a", "file"), mode: 0644, isHardLink: true},
		})
		if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), false); err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}
		assertSameFile(t, filepath.Join(dirPath, "a", "file"), filepath.Join(dirPath, "b", "file"))
	})

	t.Run("missing target fails", func(t *testing.T) {
		dirPath, err := extract(t, []tarEntry{
			{name: "base/b/", mode: os.ModeDir | 0755},
			{name: "base/b/file", linkname: "base/a/file", mode: 0644, isHardLink: true},
		})
		if err == nil {
			t.Fatal("extractTarDirectory() error = nil, wantErr = true")
		}
		if _, statErr := os.Lstat(filepath.Join(dirPath, "b", "file")); statErr == nil {
			t.Error("link was created for a missing target")
		}
	})

	// None of these may create a hard link to a file outside of the
	// extraction root. Symlinks are planted in the extraction directory
	// beforehand, as the same directory may hold content from an earlier
	// extraction, because a symlink entry pointing outside is itself rejected.
	escapes := []struct {
		name     string
		linkname func(outside string) string
		symlinks map[string]string // path relative to the root -> symlink target
	}{
		{
			name:     "dot-dot out of the root",
			linkname: func(string) string { return "base/../outside.txt" },
		},
		{
			name:     "dot-dot out of the root from a nested directory",
			linkname: func(string) string { return "base/b/../../outside.txt" },
		},
		{
			name:     "relative to the parent of the root",
			linkname: func(string) string { return "../outside.txt" },
		},
		{
			name:     "absolute path outside the root",
			linkname: func(outside string) string { return outside },
		},
		{
			name:     "through a symlinked directory",
			linkname: func(string) string { return "base/dirlink/outside.txt" },
			symlinks: map[string]string{"dirlink": ".."},
		},
		{
			name:     "through a symlinked directory with an absolute target",
			linkname: func(string) string { return "base/b/dirlink/outside.txt" },
			symlinks: map[string]string{"b/dirlink": "{outsideDir}"},
		},
		{
			name:     "final component is a symlink to a file outside the root",
			linkname: func(string) string { return "base/filelink" },
			symlinks: map[string]string{"filelink": "{outside}"},
		},
		{
			name:     "final component is a relative symlink to a file outside the root",
			linkname: func(string) string { return "base/filelink" },
			symlinks: map[string]string{"filelink": "../outside.txt"},
		},
	}
	for _, tt := range escapes {
		t.Run("escape rejected: "+tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			outside := filepath.Join(tempDir, "outside.txt")
			if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
				t.Fatal(err)
			}
			dirPath := filepath.Join(tempDir, dirName)
			if err := os.MkdirAll(filepath.Join(dirPath, "b"), 0755); err != nil {
				t.Fatal(err)
			}
			for rel, target := range tt.symlinks {
				target = strings.NewReplacer("{outside}", outside, "{outsideDir}", tempDir).Replace(target)
				if err := os.Symlink(target, filepath.Join(dirPath, filepath.FromSlash(rel))); err != nil {
					t.Fatal(err)
				}
			}

			tarData := createTar(t, []tarEntry{
				{name: "base/b/evil", linkname: tt.linkname(outside), mode: 0644, isHardLink: true},
			})
			if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), false); err == nil {
				t.Fatal("extractTarDirectory() error = nil, wantErr = true")
			}

			if _, err := os.Lstat(filepath.Join(dirPath, "b", "evil")); err == nil {
				t.Error("hard link was created")
			}
		})
	}
}

type tarEntry struct {
	name         string
	content      string
	linkname     string
	mode         os.FileMode
	isNonRegular bool
	isHardLink   bool
}

func createTar(t *testing.T, entries []tarEntry) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	for _, entry := range entries {
		hdr := &tar.Header{
			Name: entry.name,
			Mode: int64(entry.mode.Perm()),
			Size: int64(len(entry.content)),
		}
		if entry.isNonRegular {
			hdr.Typeflag = tar.TypeBlock
		} else if entry.isHardLink {
			hdr.Typeflag = tar.TypeLink
			hdr.Linkname = entry.linkname
		} else if entry.mode&os.ModeSymlink != 0 {
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = entry.linkname
		}

		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("failed to write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(entry.content)); err != nil {
			t.Fatalf("failed to write tar content: %v", err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatalf("failed to close tar writer: %v", err)
	}
	return buf.Bytes()
}

func modTimeTestDir(t *testing.T, fileModTime time.Time) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("test content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fileModTime, fileModTime); err != nil {
		t.Fatal(err)
	}
	return dir
}

// modTimeHeaders tars root and returns the headers of the resulting tarball.
func modTimeHeaders(t *testing.T, root string, modTime *time.Time) []*tar.Header {
	t.Helper()
	var buf bytes.Buffer
	if err := tarDirectory(context.Background(), root, "prefix", &buf, modTime, nil); err != nil {
		t.Fatalf("tarDirectory() error = %v", err)
	}
	var headers []*tar.Header
	tr := tar.NewReader(&buf)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("failed to read tar: %v", err)
		}
		headers = append(headers, header)
	}
	return headers
}

// modTimeFind returns the header with the given name.
func modTimeFind(t *testing.T, headers []*tar.Header, name string) *tar.Header {
	t.Helper()
	for _, header := range headers {
		if header.Name == name {
			return header
		}
	}
	t.Fatalf("header %q not found", name)
	return nil
}

func Test_tarDirectory_modTime(t *testing.T) {
	clamp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	older := time.Date(2019, 6, 15, 12, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	t.Run("nil modTime keeps the original time", func(t *testing.T) {
		headers := modTimeHeaders(t, modTimeTestDir(t, newer), nil)
		header := modTimeFind(t, headers, "prefix/file.txt")
		if !header.ModTime.Equal(newer) {
			t.Errorf("ModTime = %v, want %v", header.ModTime, newer)
		}
	})

	t.Run("entry newer than modTime is clamped down", func(t *testing.T) {
		headers := modTimeHeaders(t, modTimeTestDir(t, newer), &clamp)
		for _, header := range headers {
			if !header.ModTime.Equal(clamp) {
				t.Errorf("%s: ModTime = %v, want %v", header.Name, header.ModTime, clamp)
			}
		}
	})

	t.Run("entry older than modTime is left unchanged", func(t *testing.T) {
		headers := modTimeHeaders(t, modTimeTestDir(t, older), &clamp)
		header := modTimeFind(t, headers, "prefix/file.txt")
		if !header.ModTime.Equal(older) {
			t.Errorf("ModTime = %v, want %v", header.ModTime, older)
		}
	})

	// The zero time is how TarReproducible is expressed, and tar stores
	// timestamps as seconds since the Unix epoch, so every entry is written
	// out as 0.
	t.Run("zero modTime clamps every entry to the epoch", func(t *testing.T) {
		zero := time.Time{}
		headers := modTimeHeaders(t, modTimeTestDir(t, newer), &zero)
		if len(headers) == 0 {
			t.Fatal("no headers produced")
		}
		for _, header := range headers {
			if header.ModTime.Unix() != 0 {
				t.Errorf("%s: ModTime = %v, want the Unix epoch", header.Name, header.ModTime)
			}
		}
	})
}

// Test_tarDirectory_modTime_reproducible verifies that identical content whose
// timestamps differ produces byte-identical tarballs once clamped.
func Test_tarDirectory_modTime_reproducible(t *testing.T) {
	clamp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	dir1 := modTimeTestDir(t, time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC))
	dir2 := modTimeTestDir(t, time.Date(2026, 9, 1, 8, 30, 0, 0, time.UTC))

	tarDir := func(root string) []byte {
		var buf bytes.Buffer
		if err := tarDirectory(context.Background(), root, "prefix", &buf, &clamp, nil); err != nil {
			t.Fatalf("tarDirectory() error = %v", err)
		}
		return buf.Bytes()
	}

	if !bytes.Equal(tarDir(dir1), tarDir(dir2)) {
		t.Error("tarballs of identical content with different timestamps are not byte-identical")
	}
}

func Test_overwriteFile_CopyFails(t *testing.T) {
	const name, tmpName, old = "test.txt", ".tmp", "my own copy"
	tests := []struct {
		name     string
		blob     string
		tmpName  string
		wantErr  bool
		wantKept bool
	}{
		{name: "moves the temporary file", blob: "hello", tmpName: tmpName},
		{name: "moves the larger temporary file", blob: "hello big world", tmpName: tmpName},
		{name: "temporary file is elsewhere", blob: "hello", wantErr: true},
		{name: "temporary file cannot be moved", blob: "hello", tmpName: "missing", wantErr: true},
		{name: "larger temporary file is elsewhere", blob: "hello big world", wantErr: true, wantKept: true},
		{name: "larger temporary file cannot be moved", blob: "hello big world", tmpName: "missing", wantErr: true, wantKept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(old), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0755|os.ModeSetuid); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			fp, err := openNoFollowIn(root, name, 0666)
			if err != nil {
				t.Fatal(err)
			}
			defer fp.Close()
			// the copy fails because tmp is not readable
			tmp, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer tmp.Close()
			if _, err := tmp.WriteString(tt.blob); err != nil {
				t.Fatal(err)
			}

			err = overwriteFile(root, name, fi, fp, tmp, tt.tmpName, int64(len(tt.blob)), make([]byte, 1024))
			if tt.wantErr {
				if err == nil {
					t.Error("overwriteFile() error = nil, want an error")
				}
				got, err := os.ReadFile(path)
				if tt.wantKept {
					if string(got) != old {
						t.Errorf("content = %q, %v, want %q", got, err, old)
					}
				} else if !os.IsNotExist(err) {
					t.Errorf("ReadFile() error = %v, want the file to be removed", err)
				}
				return
			}
			if err != nil {
				t.Fatal("overwriteFile() error =", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.blob {
				t.Errorf("content = %q, want %q", got, tt.blob)
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode() != fi.Mode().Perm() {
				t.Errorf("mode = %v, want %v", after.Mode(), fi.Mode().Perm())
			}
		})
	}
}

func Test_overwriteFile_Sizes(t *testing.T) {
	const name = "test.txt"
	for _, tt := range []struct{ old, blob string }{
		{"old", "much longer than before"},
		{"much longer than before", "new"},
		{"same", "size"},
		{"", "new"},
		{"old", ""},
	} {
		t.Run(fmt.Sprintf("%d to %d bytes", len(tt.old), len(tt.blob)), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(tt.old), 0644); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			fp, err := openNoFollowIn(root, name, 0666)
			if err != nil {
				t.Fatal(err)
			}
			defer fp.Close()
			tmp, tmpName, err := createTempIn(root)
			if err != nil {
				t.Fatal(err)
			}
			defer tmp.Close()
			if _, err := tmp.WriteString(tt.blob); err != nil {
				t.Fatal(err)
			}

			if err := overwriteFile(root, name, fi, fp, tmp, tmpName, int64(len(tt.blob)), make([]byte, 2)); err != nil {
				t.Fatal("overwriteFile() error =", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.blob {
				t.Errorf("content = %q, want %q", got, tt.blob)
			}
		})
	}
}
