//go:build !windows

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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func Test_extractTarDirectory_PreservePermissions(t *testing.T) {
	fileContent := "hello world"
	fileMode := os.FileMode(0771)
	tarData := createTar(t, []tarEntry{
		{name: "base/", mode: os.ModeDir | 0777},
		{name: "base/test.txt", content: fileContent, mode: fileMode},
	})

	tempDir := t.TempDir()
	dirName := "base"
	dirPath := filepath.Join(tempDir, dirName)
	buf := make([]byte, 1024)

	if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), buf, true); err != nil {
		t.Fatalf("extractTarDirectory() error = %v", err)
	}

	filePath := filepath.Join(dirPath, "test.txt")
	fi, err := os.Lstat(filePath)
	if err != nil {
		t.Fatalf("failed to stat file %s: %v", filePath, err)
	}

	gotContent, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("failed to read file %s: %v", filePath, err)
	}
	if string(gotContent) != fileContent {
		t.Errorf("file content = %s, want %s", gotContent, fileContent)
	}

	if fi.Mode() != fileMode {
		t.Errorf("file %q mode = %s, want %s", fi.Name(), fi.Mode(), fileMode)
	}
}

// Test_extractTarDirectory_SymlinkMetadata reproduces GHSA-jh75-xv39-vhvx
// variant A: a symlink entry whose target is lexically inside the extraction
// root but resolves, through a previously planted "up" -> ".." symlink, to a
// file outside it. Restoring the entry's times must not follow the symlink.
func Test_extractTarDirectory_SymlinkMetadata(t *testing.T) {
	tempDir := t.TempDir()
	dirName := "base"
	dirPath := filepath.Join(tempDir, dirName)

	outsideDir := filepath.Join(tempDir, "outside")
	if err := os.Mkdir(outsideDir, 0755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outsideDir, "victim")
	if err := os.WriteFile(victim, []byte("victim"), 0644); err != nil {
		t.Fatal(err)
	}
	victimTime := time.Date(2020, time.January, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(victim, victimTime, victimTime); err != nil {
		t.Fatal(err)
	}

	// The tar entries carry the zero modification time, which differs from
	// victimTime.
	tarData := createTar(t, []tarEntry{
		{name: "base/", mode: os.ModeDir | 0755},
		{name: "base/a/", mode: os.ModeDir | 0755},
		{name: "base/a/up", linkname: "..", mode: os.ModeSymlink | 0777},
		{name: "base/f", linkname: "a/up/../outside/victim", mode: os.ModeSymlink | 0777},
	})
	for _, preservePermissions := range []bool{false, true} {
		_ = extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), preservePermissions)

		fi, err := os.Stat(victim)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.ModTime(); !got.Equal(victimTime) {
			t.Fatalf("preservePermissions=%v: mtime of file outside the extraction root changed to %v, want %v", preservePermissions, got, victimTime)
		}
		if got := fi.Mode().Perm(); got != 0644 {
			t.Fatalf("preservePermissions=%v: mode of file outside the extraction root changed to %v, want %v", preservePermissions, got, os.FileMode(0644))
		}
	}
}

// Test_extractTarDirectory_DirOverSymlink reproduces GHSA-jh75-xv39-vhvx
// variant B: a symlink entry pointing at a directory outside the extraction
// root, followed by a directory entry with the same name. The directory entry
// must not reuse the symlink, and its mode and times must not be applied to
// the outside directory.
func Test_extractTarDirectory_DirOverSymlink(t *testing.T) {
	tempDir := t.TempDir()
	dirName := "base"
	dirPath := filepath.Join(tempDir, dirName)

	outsideDir := filepath.Join(tempDir, "outside")
	if err := os.Mkdir(outsideDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outsideDir, 0700); err != nil {
		t.Fatal(err)
	}
	outsideTime := time.Date(2020, time.January, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(outsideDir, outsideTime, outsideTime); err != nil {
		t.Fatal(err)
	}

	tarData := createTar(t, []tarEntry{
		{name: "base/", mode: os.ModeDir | 0755},
		{name: "base/a/", mode: os.ModeDir | 0755},
		{name: "base/a/up", linkname: "..", mode: os.ModeSymlink | 0777},
		{name: "base/d", linkname: "a/up/../outside", mode: os.ModeSymlink | 0777},
		{name: "base/d/", mode: os.ModeDir | 0777},
	})
	// the symlink resolves outside the extraction root, so it is refused and
	// removed before the directory entry is reached
	err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), true)
	if !errors.Is(err, ErrPathTraversalDisallowed) {
		t.Fatalf("extractTarDirectory() error = %v, want %v", err, ErrPathTraversalDisallowed)
	}

	fi, err := os.Stat(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0700 {
		t.Errorf("mode of directory outside the extraction root changed to %v, want %v", got, os.FileMode(0700))
	}
	if got := fi.ModTime(); !got.Equal(outsideTime) {
		t.Errorf("mtime of directory outside the extraction root changed to %v, want %v", got, outsideTime)
	}

	if _, err := os.Lstat(filepath.Join(dirPath, "d")); !os.IsNotExist(err) {
		t.Errorf("Lstat(%q) error = %v, want the refused symlink removed", "base/d", err)
	}
}

func Test_extractTarDirectory_ReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory modes do not restrict root")
	}
	tests := []struct {
		name string
		root os.FileMode
		dirs []tarEntry // directories below the root, outermost first
		file string
	}{
		{
			name: "subdirectory",
			root: 0755,
			dirs: []tarEntry{{name: "sub", mode: 0557}},
			file: "sub/test.txt",
		},
		{
			name: "root",
			root: 0557,
			file: "test.txt",
		},
		{
			name: "nested without search permission",
			root: 0755,
			dirs: []tarEntry{{name: "a", mode: 0444}, {name: "a/b", mode: 0555}},
			file: "a/b/test.txt",
		},
	}
	for _, tt := range tests {
		for _, preservePermissions := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/preservePermissions=%v", tt.name, preservePermissions), func(t *testing.T) {
				tempDir := t.TempDir()
				t.Cleanup(func() {
					// let t.TempDir remove what a failed extraction left read-only
					_ = filepath.WalkDir(tempDir, func(path string, d fs.DirEntry, err error) error {
						if d != nil && d.IsDir() {
							_ = os.Chmod(path, 0777)
						}
						return nil
					})
				})
				dirName := "base"
				dirPath := filepath.Join(tempDir, dirName)

				dirs := append([]tarEntry{{name: ".", mode: tt.root}}, tt.dirs...)
				entries := []tarEntry{{name: "base/", mode: os.ModeDir | tt.root}}
				for _, d := range tt.dirs {
					entries = append(entries, tarEntry{name: "base/" + d.name + "/", mode: os.ModeDir | d.mode})
				}
				entries = append(entries, tarEntry{name: "base/" + tt.file, content: "hello world", mode: 0644})

				tarData := createTar(t, entries)
				if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), preservePermissions); err != nil {
					t.Fatalf("extractTarDirectory() error = %v", err)
				}

				for _, d := range dirs {
					path := filepath.Join(dirPath, d.name)
					fi, err := os.Lstat(path)
					if err != nil {
						t.Fatal(err)
					}
					// without PreservePermissions the mode is what mkdir gives
					want := d.mode
					if !preservePermissions {
						ref := filepath.Join(tempDir, "ref")
						if err := os.Mkdir(ref, d.mode); err != nil {
							t.Fatal(err)
						}
						rfi, err := os.Lstat(ref)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.Remove(ref); err != nil {
							t.Fatal(err)
						}
						want = rfi.Mode().Perm()
					}
					if got := fi.Mode().Perm(); got != want {
						t.Errorf("directory %q mode = %v, want %v", d.name, got, want)
					}
					// open the directory to reach what is inside it
					if err := os.Chmod(path, 0755); err != nil {
						t.Fatal(err)
					}
				}

				gotContent, err := os.ReadFile(filepath.Join(dirPath, tt.file))
				if err != nil {
					t.Fatal(err)
				}
				if string(gotContent) != "hello world" {
					t.Errorf("file content = %s, want %s", gotContent, "hello world")
				}
			})
		}
	}
}

// Test_extractTarDirectory_ReadOnlyFileExists checks that a directory can be
// extracted again over an earlier extraction that left a read-only file, as
// pulling the same directory twice does.
func Test_extractTarDirectory_ReadOnlyFileExists(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file modes do not restrict root")
	}
	for _, preservePermissions := range []bool{false, true} {
		t.Run(fmt.Sprintf("preservePermissions=%v", preservePermissions), func(t *testing.T) {
			dirName := "base"
			dirPath := filepath.Join(t.TempDir(), dirName)
			for _, content := range []string{"hello world", "goodbye world"} {
				tarData := createTar(t, []tarEntry{
					{name: "base/", mode: os.ModeDir | 0755},
					{name: "base/test.txt", content: content, mode: 0444},
				})
				if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), preservePermissions); err != nil {
					t.Fatalf("extractTarDirectory() error = %v", err)
				}
				got, err := os.ReadFile(filepath.Join(dirPath, "test.txt"))
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != content {
					t.Errorf("file content = %s, want %s", got, content)
				}
			}
		})
	}
}

// Test_extractTarDirectory_ReadOnlyDirectorySymlink checks that a read-only
// directory entry replaced by a later symlink entry does not make the final
// mode change reach the link target, which is outside the extraction root.
func Test_extractTarDirectory_ReadOnlyDirectorySymlink(t *testing.T) {
	for _, preservePermissions := range []bool{false, true} {
		t.Run(fmt.Sprintf("preservePermissions=%v", preservePermissions), func(t *testing.T) {
			tempDir := t.TempDir()
			dirName := "base"
			dirPath := filepath.Join(tempDir, dirName)

			outsideDir := filepath.Join(tempDir, "outside")
			if err := os.Mkdir(outsideDir, 0700); err != nil {
				t.Fatal(err)
			}

			tarData := createTar(t, []tarEntry{
				{name: "base/", mode: os.ModeDir | 0755},
				{name: "base/a/", mode: os.ModeDir | 0755},
				{name: "base/a/up", linkname: "..", mode: os.ModeSymlink | 0777},
				{name: "base/d/", mode: os.ModeDir | 0555},
				{name: "base/d", linkname: "a/up/../outside", mode: os.ModeSymlink | 0777},
			})
			// a symlink never replaces a directory
			err := extractTarDirectory(dirPath, dirName, bytes.NewReader(tarData), make([]byte, 1024), preservePermissions)
			if !errors.Is(err, ErrPathTraversalDisallowed) {
				t.Fatalf("extractTarDirectory() error = %v, want %v", err, ErrPathTraversalDisallowed)
			}

			fi, err := os.Stat(outsideDir)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != 0700 {
				t.Errorf("mode of directory outside the extraction root changed to %v, want %v", got, os.FileMode(0700))
			}
		})
	}
}

func Test_restoreDirModes(t *testing.T) {
	tempDir := t.TempDir()
	dirPath := filepath.Join(tempDir, "base")
	outsideDir := filepath.Join(tempDir, "outside")
	for _, dir := range []string{filepath.Join(dirPath, "sub"), filepath.Join(outsideDir, "sub")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideDir, filepath.Join(dirPath, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, "file"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	tests := []struct {
		name    string
		path    string
		wantErr error
	}{
		{name: "missing path", path: "base/missing"},
		{name: "parent is a symlink", path: "base/link/sub", wantErr: ErrPathTraversalDisallowed},
		{name: "parent is a file", path: "base/file/sub", wantErr: syscall.ENOTDIR},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := restoreDirModes(root, dirPath, []dirMode{{path: tt.path, mode: 0500}})
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("restoreDirModes() error = %v, want %v", err, tt.wantErr)
			}
		})
	}

	fi, err := os.Stat(filepath.Join(outsideDir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0700 {
		t.Errorf("mode of directory outside the extraction root changed to %v, want %v", got, os.FileMode(0700))
	}
}

// Test_extractTarDirectory_PreservePermissions_SpecialBits checks the setuid
// and sticky bits of a tar entry. A tar header mode holds POSIX mode bits,
// where setuid is 0o4000, while that bit means nothing in an os.FileMode and
// os.ModeSetuid is 1<<23, so a plain cast between the two both drops bits that
// are set and sets bits that are not. Setgid goes through the same conversion
// but is left out here, because Darwin clears it when the caller is not a
// member of the file's group and the temporary directory's group often is not.
func Test_extractTarDirectory_PreservePermissions_SpecialBits(t *testing.T) {
	entries := []struct {
		name     string
		tarMode  int64
		isDir    bool
		wantMode os.FileMode
	}{
		// restored by the chmod that follows the switch
		{name: "setuid.txt", tarMode: 0o4755, wantMode: os.ModeSetuid | 0755},
		{name: "sticky-dir", tarMode: 0o1777, isDir: true, wantMode: os.ModeDir | os.ModeSticky | 0777},
		// a directory its owner cannot write is deferred to restoreDirModes
		{name: "setuid-dir", tarMode: 0o4555, isDir: true, wantMode: os.ModeDir | os.ModeSetuid | 0555},
		// 0o4000000 is os.ModeSticky in the os.FileMode layout and means
		// nothing as a POSIX mode, so it must not make the file sticky
		{name: "gomode.txt", tarMode: int64(os.ModeSticky) | 0o644, wantMode: 0644},
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "base/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		hdr := &tar.Header{Name: "base/" + e.name, Mode: e.tarMode, Typeflag: tar.TypeReg}
		if e.isDir {
			hdr.Name += "/"
			hdr.Typeflag = tar.TypeDir
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	tempDir := t.TempDir()
	t.Cleanup(func() {
		// let t.TempDir remove the directories left without a write bit
		_ = filepath.WalkDir(tempDir, func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0777)
			}
			return nil
		})
	})
	dirName := "base"
	dirPath := filepath.Join(tempDir, dirName)
	if err := extractTarDirectory(dirPath, dirName, bytes.NewReader(buf.Bytes()), make([]byte, 1024), true); err != nil {
		t.Fatalf("extractTarDirectory() error = %v", err)
	}

	for _, e := range entries {
		path := filepath.Join(dirPath, e.name)
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode(); got != e.wantMode {
			t.Errorf("%s mode = %v (%#o), want %v (%#o)", e.name, got, got, e.wantMode, e.wantMode)
		}
	}
}

// Test_extractTarDirectory_SymlinkRecheckEscape checks that symlinks which
// resolve inside the extraction root (or are dangling) when created, but
// resolve outside once later archive entries are extracted or retargeted, are
// all rejected and removed.
func Test_extractTarDirectory_SymlinkRecheckEscape(t *testing.T) {
	tests := []struct {
		name         string
		entries      []tarEntry
		removedLinks []string
	}{
		{
			name: "top-level dangling symlink made escaping by dot link",
			entries: []tarEntry{
				{name: "base/", mode: os.ModeDir | 0755},
				{name: "base/inner", linkname: "mid/..", mode: os.ModeSymlink | 0777},
				{name: "base/mid", linkname: ".", mode: os.ModeSymlink | 0777},
			},
			removedLinks: []string{"inner"},
		},
		{
			name: "nested dangling symlink made escaping by parent link",
			entries: []tarEntry{
				{name: "base/", mode: os.ModeDir | 0755},
				{name: "base/x/", mode: os.ModeDir | 0755},
				{name: "base/x/inner", linkname: "mid/..", mode: os.ModeSymlink | 0777},
				{name: "base/x/mid", linkname: "..", mode: os.ModeSymlink | 0777},
			},
			removedLinks: []string{"x/inner"},
		},
		{
			name: "non-dangling symlink made escaping when intermediate symlink is retargeted",
			entries: []tarEntry{
				{name: "base/", mode: os.ModeDir | 0755},
				{name: "base/sub/", mode: os.ModeDir | 0755},
				{name: "base/m", linkname: "sub", mode: os.ModeSymlink | 0777},
				{name: "base/inner", linkname: "m/..", mode: os.ModeSymlink | 0777},
				{name: "base/m", linkname: ".", mode: os.ModeSymlink | 0777},
			},
			removedLinks: []string{"inner"},
		},
		{
			name: "multiple escaping symlinks are all removed",
			entries: []tarEntry{
				{name: "base/", mode: os.ModeDir | 0755},
				{name: "base/first", linkname: "mid/..", mode: os.ModeSymlink | 0777},
				{name: "base/second", linkname: "mid/..", mode: os.ModeSymlink | 0777},
				{name: "base/mid", linkname: ".", mode: os.ModeSymlink | 0777},
			},
			removedLinks: []string{"first", "second"},
		},
		{
			name: "dangling symlink with .. after missing component is rejected",
			entries: []tarEntry{
				{name: "base/", mode: os.ModeDir | 0755},
				{name: "base/mid", linkname: ".", mode: os.ModeSymlink | 0777},
				{name: "base/inner", linkname: "mid/../q/..", mode: os.ModeSymlink | 0777},
			},
			removedLinks: []string{"inner"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dirPath := filepath.Join(t.TempDir(), "base")
			tarData := createTar(t, tt.entries)
			err := extractTarDirectory(dirPath, "base", bytes.NewReader(tarData), make([]byte, 1024), false)
			if !errors.Is(err, ErrPathTraversalDisallowed) {
				t.Fatalf("extractTarDirectory() error = %v, want %v", err, ErrPathTraversalDisallowed)
			}
			for _, link := range tt.removedLinks {
				if _, statErr := os.Lstat(filepath.Join(dirPath, link)); !os.IsNotExist(statErr) {
					t.Errorf("Lstat(%q) error = %v, want escaping symlink removed", link, statErr)
				}
			}
		})
	}

	t.Run("dangling symlink later replaced by regular file is allowed", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), "base")
		tarData := createTar(t, []tarEntry{
			{name: "base/", mode: os.ModeDir | 0755},
			{name: "base/x/", mode: os.ModeDir | 0755},
			{name: "base/x/inner", linkname: "mid/..", mode: os.ModeSymlink | 0777},
			{name: "base/x/inner", content: "ok", mode: 0644},
			{name: "base/x/mid", linkname: "..", mode: os.ModeSymlink | 0777},
		})
		if err := extractTarDirectory(dirPath, "base", bytes.NewReader(tarData), make([]byte, 1024), false); err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dirPath, "x", "inner"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "ok" {
			t.Errorf("content = %q, want %q", got, "ok")
		}
	})

	t.Run("escaping symlinks are removed when a later entry fails extraction", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), "base")
		tarData := createTar(t, []tarEntry{
			{name: "base/", mode: os.ModeDir | 0755},
			{name: "base/inner", linkname: "mid/..", mode: os.ModeSymlink | 0777},
			{name: "base/mid", linkname: ".", mode: os.ModeSymlink | 0777},
			{name: "../bad", content: "bad", mode: 0644},
		})
		if err := extractTarDirectory(dirPath, "base", bytes.NewReader(tarData), make([]byte, 1024), false); err == nil {
			t.Fatal("extractTarDirectory() error = nil, want error for ../bad")
		}
		if _, statErr := os.Lstat(filepath.Join(dirPath, "inner")); !os.IsNotExist(statErr) {
			t.Errorf("Lstat(%q) error = %v, want escaping symlink removed", "inner", statErr)
		}
	})

	t.Run("dangling symlink inside root without .. after missing component is allowed", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), "base")
		tarData := createTar(t, []tarEntry{
			{name: "base/", mode: os.ModeDir | 0755},
			{name: "base/dangling", linkname: "missing/file", mode: os.ModeSymlink | 0777},
		})
		if err := extractTarDirectory(dirPath, "base", bytes.NewReader(tarData), make([]byte, 1024), false); err != nil {
			t.Fatalf("extractTarDirectory() error = %v", err)
		}
	})

	t.Run("missing symlink entry during recheck is ignored", func(t *testing.T) {
		tempDir := t.TempDir()
		dirPath := filepath.Join(tempDir, "base")
		if err := os.MkdirAll(dirPath, 0755); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(tempDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := recheckSymlinks(root, dirPath, []extractedSymlink{{name: "base/missing", target: "mid/.."}}); err != nil {
			t.Fatalf("recheckSymlinks() error = %v", err)
		}
	})

	t.Run("sequential symlinks share total hop limit", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), "base")
		entries := []tarEntry{
			{name: "base/", mode: os.ModeDir | 0755},
			{name: "base/d/", mode: os.ModeDir | 0755},
			// Create final before d/a24 exists so ensureLinkPath accepts it as dangling.
			{name: "base/final", linkname: "d/a24/a24", mode: os.ModeSymlink | 0777},
		}
		for i := range 25 {
			name := fmt.Sprintf("base/d/a%02d", i)
			target := "."
			if i > 0 {
				target = fmt.Sprintf("a%02d", i-1)
			}
			entries = append(entries, tarEntry{name: name, linkname: target, mode: os.ModeSymlink | 0777})
		}
		tarData := createTar(t, entries)
		err := extractTarDirectory(dirPath, "base", bytes.NewReader(tarData), make([]byte, 1024), false)
		if !errors.Is(err, ErrPathTraversalDisallowed) {
			t.Fatalf("extractTarDirectory() error = %v, want %v", err, ErrPathTraversalDisallowed)
		}
	})
}

// Test_extractTarDirectory_RestoresDirTimes checks that the modification time
// of a directory entry survives the extraction of the entries inside it, which
// would otherwise leave the directory with the time of the extraction. This
// includes a directory whose mode is deferred because its owner cannot write
// it, and the last entry for a directory wins.
func Test_extractTarDirectory_RestoresDirTimes(t *testing.T) {
	entryTime := time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC)
	lastTime := time.Date(2023, 1, 2, 0, 0, 0, 0, time.UTC)
	entries := []struct {
		name string
		dir  bool
	}{
		{name: "base", dir: true},
		{name: "base/b"},
		{name: "base/sub", dir: true},
		{name: "base/sub/a"},
		{name: "base/ro", dir: true},
		{name: "base/ro/c"},
	}
	for _, preservePermissions := range []bool{false, true} {
		t.Run(fmt.Sprintf("preservePermissions=%v", preservePermissions), func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, e := range entries {
				hdr := &tar.Header{Name: e.name, Mode: 0o755, ModTime: entryTime, AccessTime: entryTime}
				if e.dir {
					if e.name == "base/ro" {
						hdr.Mode = 0o555
					}
					hdr.Name += "/"
					hdr.Typeflag = tar.TypeDir
				} else {
					hdr.Typeflag = tar.TypeReg
					hdr.Size = 1
				}
				if err := tw.WriteHeader(hdr); err != nil {
					t.Fatal(err)
				}
				if !e.dir {
					if _, err := tw.Write([]byte("x")); err != nil {
						t.Fatal(err)
					}
				}
			}
			// A later entry for base/ro/ sets the time of that directory.
			if err := tw.WriteHeader(&tar.Header{Name: "base/ro/", Mode: 0o555, Typeflag: tar.TypeDir, ModTime: lastTime, AccessTime: lastTime}); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}

			tempDir := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(tempDir, func(path string, d fs.DirEntry, err error) error {
					if d != nil && d.IsDir() {
						_ = os.Chmod(path, 0o777)
					}
					return nil
				})
			})
			dirPath := filepath.Join(tempDir, "base")
			if err := os.Mkdir(dirPath, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := extractTarDirectory(dirPath, "base", bytes.NewReader(buf.Bytes()), make([]byte, 1024), preservePermissions); err != nil {
				t.Fatalf("extractTarDirectory() error = %v", err)
			}

			for _, tc := range []struct {
				path string
				want time.Time
			}{
				{path: dirPath, want: entryTime},
				{path: filepath.Join(dirPath, "sub"), want: entryTime},
				{path: filepath.Join(dirPath, "sub", "a"), want: entryTime},
				{path: filepath.Join(dirPath, "b"), want: entryTime},
				{path: filepath.Join(dirPath, "ro"), want: lastTime},
				{path: filepath.Join(dirPath, "ro", "c"), want: entryTime},
			} {
				fi, err := os.Lstat(tc.path)
				if err != nil {
					t.Fatal(err)
				}
				if got := fi.ModTime(); !got.Equal(tc.want) {
					t.Errorf("ModTime of %s = %v, want %v", tc.path, got, tc.want)
				}
			}
		})
	}
}

// Test_restoreDirTimes checks that restoreDirTimes never follows a symlink
// (GHSA-jh75-xv39-vhvx) and skips paths that are no longer directories.
func Test_restoreDirTimes(t *testing.T) {
	tempDir := t.TempDir()
	dirPath := filepath.Join(tempDir, "base")
	outsideDir := filepath.Join(tempDir, "outside")
	for _, dir := range []string{filepath.Join(dirPath, "sub"), outsideDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideDir, filepath.Join(dirPath, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	outsideTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(outsideDir, outsideTime, outsideTime); err != nil {
		t.Fatal(err)
	}
	wantTime := time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC)

	root, err := os.OpenRoot(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for _, tc := range []struct {
		name    string
		path    string
		wantErr error
	}{
		{name: "missing path", path: "base/missing"},
		{name: "symlink", path: "base/link"},
		{name: "parent is a symlink", path: "base/link/sub", wantErr: ErrPathTraversalDisallowed},
		{name: "parent is a file", path: "base/file/sub", wantErr: syscall.ENOTDIR},
		{name: "directory", path: "base/sub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := restoreDirTimes(root, dirPath, []dirTime{{path: tc.path, atime: wantTime, mtime: wantTime}})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("restoreDirTimes() error = %v, want %v", err, tc.wantErr)
			}
		})
	}

	fi, err := os.Stat(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.ModTime(); !got.Equal(outsideTime) {
		t.Errorf("ModTime of the directory outside the extraction root = %v, want %v", got, outsideTime)
	}
	fi, err = os.Stat(filepath.Join(dirPath, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.ModTime(); !got.Equal(wantTime) {
		t.Errorf("ModTime of base/sub = %v, want %v", got, wantTime)
	}
}
