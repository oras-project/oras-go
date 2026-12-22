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
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
