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

package signature

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/oras-project/oras-go/v3/errdef"
)

func TestLookasideStore_FileBackend_GetSignatures(t *testing.T) {
	tmpDir := t.TempDir()

	ref := "registry.example.com/namespace/repo"
	dgst := digest.FromString("test content")

	// Write some test signatures where containers/image stores them: under
	// the repository path, without the registry host.
	sigDir := filepath.Join(tmpDir, "namespace", "repo@"+string(dgst.Algorithm())+"="+dgst.Hex())
	if err := os.MkdirAll(sigDir, 0755); err != nil {
		t.Fatal(err)
	}
	sig1 := []byte("signature-1-data")
	sig2 := []byte("signature-2-data")
	if err := os.WriteFile(filepath.Join(sigDir, "signature-1"), sig1, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sigDir, "signature-2"), sig2, 0644); err != nil {
		t.Fatal(err)
	}

	store := NewLookasideStore(fileURL(tmpDir), fileURL(tmpDir))
	ctx := context.Background()

	sigs, err := store.GetSignatures(ctx, ref, dgst)
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 2 {
		t.Fatalf("GetSignatures() returned %d signatures, want 2", len(sigs))
	}
	if !bytes.Equal(sigs[0], sig1) {
		t.Errorf("signature[0] = %s, want %s", sigs[0], sig1)
	}
	if !bytes.Equal(sigs[1], sig2) {
		t.Errorf("signature[1] = %s, want %s", sigs[1], sig2)
	}
}

func TestLookasideStore_FileBackend_GetSignatures_NotFound(t *testing.T) {
	tmpDir := t.TempDir()

	store := NewLookasideStore(fileURL(tmpDir), fileURL(tmpDir))
	ctx := context.Background()

	sigs, err := store.GetSignatures(ctx, "nonexistent/repo", digest.FromString("none"))
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 0 {
		t.Errorf("GetSignatures() returned %d signatures, want 0", len(sigs))
	}
}

func TestLookasideStore_FileBackend_PutSignature(t *testing.T) {
	tmpDir := t.TempDir()

	store := NewLookasideStore(fileURL(tmpDir), fileURL(tmpDir))
	ctx := context.Background()

	ref := "registry.example.com/namespace/repo"
	dgst := digest.FromString("test content")
	sig := []byte("my-signature-data")

	if err := store.PutSignature(ctx, ref, dgst, sig); err != nil {
		t.Fatalf("PutSignature() error: %v", err)
	}

	// Verify it was written.
	sigs, err := store.GetSignatures(ctx, ref, dgst)
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 1 {
		t.Fatalf("GetSignatures() returned %d signatures, want 1", len(sigs))
	}
	if !bytes.Equal(sigs[0], sig) {
		t.Errorf("signature = %s, want %s", sigs[0], sig)
	}

	// Write another signature.
	sig2 := []byte("another-signature")
	if err := store.PutSignature(ctx, ref, dgst, sig2); err != nil {
		t.Fatalf("PutSignature() second error: %v", err)
	}

	sigs, err = store.GetSignatures(ctx, ref, dgst)
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 2 {
		t.Fatalf("GetSignatures() returned %d signatures, want 2", len(sigs))
	}
}

func TestLookasideStore_FileBackend_EmptyReadURL(t *testing.T) {
	store := NewLookasideStore("", "file:///tmp/test")
	ctx := context.Background()

	sigs, err := store.GetSignatures(ctx, "test", digest.FromString("test"))
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if sigs != nil {
		t.Errorf("GetSignatures() with empty readURL = %v, want nil", sigs)
	}
}

func TestLookasideStore_FileBackend_EmptyWriteURL(t *testing.T) {
	store := NewLookasideStore("file:///tmp/test", "")
	ctx := context.Background()

	err := store.PutSignature(ctx, "test", digest.FromString("test"), []byte("sig"))
	if err == nil {
		t.Fatal("PutSignature() with empty writeURL should return error")
	}
}

func TestLookasideStore_HTTPBackend_GetSignatures(t *testing.T) {
	var mu sync.Mutex
	signatures := map[string][]byte{
		"/repo@sha256=abcdef/signature-1": []byte("http-sig-1"),
		"/repo@sha256=abcdef/signature-2": []byte("http-sig-2"),
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.Method {
		case http.MethodGet:
			if data, ok := signatures[r.URL.Path]; ok {
				w.Write(data)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			data, _ := os.ReadFile(r.URL.Path)
			if data == nil {
				body := make([]byte, r.ContentLength)
				r.Body.Read(body)
				signatures[r.URL.Path] = body
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	store := NewLookasideStore(ts.URL, ts.URL)
	ctx := context.Background()

	dgst := digest.NewDigestFromHex("sha256", "abcdef")

	sigs, err := store.GetSignatures(ctx, "repo", dgst)
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 2 {
		t.Fatalf("GetSignatures() returned %d signatures, want 2", len(sigs))
	}
	if !bytes.Equal(sigs[0], []byte("http-sig-1")) {
		t.Errorf("signature[0] = %s, want http-sig-1", sigs[0])
	}
}

func TestLookasideStore_HTTPBackend_PutSignature(t *testing.T) {
	var mu sync.Mutex
	signatures := map[string][]byte{}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.Method {
		case http.MethodGet:
			if data, ok := signatures[r.URL.Path]; ok {
				w.Write(data)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			body, _ := readBody(r)
			signatures[r.URL.Path] = body
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	store := NewLookasideStore(ts.URL, ts.URL)
	ctx := context.Background()

	dgst := digest.NewDigestFromHex("sha256", "abcdef")
	sig := []byte("new-http-signature")

	if err := store.PutSignature(ctx, "repo", dgst, sig); err != nil {
		t.Fatalf("PutSignature() error: %v", err)
	}

	// Verify through GET.
	sigs, err := store.GetSignatures(ctx, "repo", dgst)
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 1 {
		t.Fatalf("GetSignatures() returned %d signatures, want 1", len(sigs))
	}
	if !bytes.Equal(sigs[0], sig) {
		t.Errorf("signature = %s, want %s", sigs[0], sig)
	}
}

func TestLookasideStore_HTTPBackend_ServerError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	store := NewLookasideStore(ts.URL, ts.URL)
	ctx := context.Background()

	dgst := digest.FromString("test")

	_, err := store.GetSignatures(ctx, "repo", dgst)
	if err == nil {
		t.Fatal("GetSignatures() should return error for server error")
	}
}

func TestNewLookasideStoreFromConfig(t *testing.T) {
	dgst := digest.FromString("test")
	sigSuffix := "@" + dgst.Algorithm().String() + "=" + dgst.Hex() + "/signature-1"

	// Only the read bases hold a signature, each with distinct content, so a
	// GET resolved against the wrong scope returns the wrong bytes or a 404.
	readSigs := map[string]string{
		"/sigs1/repo" + sigSuffix:   "sig-scope1",
		"/sigs2/repo" + sigSuffix:   "sig-scope2",
		"/default/repo" + sigSuffix: "sig-default",
	}
	var mu sync.Mutex
	var puts []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if data, ok := readSigs[r.URL.Path]; ok {
				w.Write([]byte(data))
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			mu.Lock()
			puts = append(puts, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	cfg := &RegistriesDConfig{
		Docker: map[string]RegistriesDDockerConfig{
			"registry.example.com": {
				Lookaside:        ts.URL + "/sigs1",
				LookasideStaging: ts.URL + "/sigs1-staging",
			},
			"other.example.com": {
				Lookaside:        ts.URL + "/sigs2",
				LookasideStaging: ts.URL + "/sigs2-staging",
			},
		},
		DefaultDocker: &RegistriesDDockerConfig{
			Lookaside:        ts.URL + "/default",
			LookasideStaging: ts.URL + "/default-staging",
		},
	}

	store := NewLookasideStoreFromConfig(cfg)
	if store == nil {
		t.Fatal("NewLookasideStoreFromConfig() returned nil")
	}

	ctx := context.Background()
	tests := []struct {
		name      string
		ref       string
		wantSig   string
		wantWrite string
	}{
		{
			name:      "scope 1",
			ref:       "registry.example.com/repo",
			wantSig:   "sig-scope1",
			wantWrite: "/sigs1-staging/repo" + sigSuffix,
		},
		{
			name:      "scope 2",
			ref:       "other.example.com/repo",
			wantSig:   "sig-scope2",
			wantWrite: "/sigs2-staging/repo" + sigSuffix,
		},
		{
			name:      "default-docker fallback",
			ref:       "unconfigured.example.com/repo",
			wantSig:   "sig-default",
			wantWrite: "/default-staging/repo" + sigSuffix,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sigs, err := store.GetSignatures(ctx, tt.ref, dgst)
			if err != nil {
				t.Fatalf("GetSignatures() error: %v", err)
			}
			if len(sigs) != 1 || string(sigs[0]) != tt.wantSig {
				t.Fatalf("GetSignatures() = %q, want [%q]", sigs, tt.wantSig)
			}

			mu.Lock()
			puts = nil
			mu.Unlock()
			if err := store.PutSignature(ctx, tt.ref, dgst, []byte("sig")); err != nil {
				t.Fatalf("PutSignature() error: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(puts) != 1 || puts[0] != tt.wantWrite {
				t.Errorf("PutSignature() wrote to %q, want [%q]", puts, tt.wantWrite)
			}
		})
	}
}

func TestNewLookasideStoreFromConfig_NoMatch(t *testing.T) {
	cfg := &RegistriesDConfig{
		Docker: map[string]RegistriesDDockerConfig{},
	}

	store := NewLookasideStoreFromConfig(cfg)
	if store == nil {
		t.Fatal("NewLookasideStoreFromConfig() should never return nil")
	}

	ctx := context.Background()
	dgst := digest.FromString("test")

	// GetSignatures on unconfigured scope fails with errdef.ErrUnsupported
	_, err := store.GetSignatures(ctx, "unknown.example.com", dgst)
	if err == nil {
		t.Fatal("GetSignatures() should return error for unconfigured scope")
	}
	if !errors.Is(err, errdef.ErrUnsupported) {
		t.Errorf("GetSignatures() error = %v, want wrapping errdef.ErrUnsupported", err)
	}

	// PutSignature on unconfigured scope fails with errdef.ErrUnsupported
	err = store.PutSignature(ctx, "unknown.example.com", dgst, []byte("sig"))
	if err == nil {
		t.Fatal("PutSignature() should return error for unconfigured scope")
	}
	if !errors.Is(err, errdef.ErrUnsupported) {
		t.Errorf("PutSignature() error = %v, want wrapping errdef.ErrUnsupported", err)
	}
}

func TestNewLookasideStoreFromConfig_NilConfig(t *testing.T) {
	store := NewLookasideStoreFromConfig(nil)
	if store == nil {
		t.Fatal("NewLookasideStoreFromConfig(nil) should never return nil")
	}

	ctx := context.Background()
	dgst := digest.FromString("test")

	_, err := store.GetSignatures(ctx, "any.example.com/repo", dgst)
	if !errors.Is(err, errdef.ErrUnsupported) {
		t.Errorf("GetSignatures() error = %v, want wrapping errdef.ErrUnsupported", err)
	}

	err = store.PutSignature(ctx, "any.example.com/repo", dgst, []byte("sig"))
	if !errors.Is(err, errdef.ErrUnsupported) {
		t.Errorf("PutSignature() error = %v, want wrapping errdef.ErrUnsupported", err)
	}
}

func TestSignaturePath(t *testing.T) {
	// The registry host is not part of the path, as in containers/image:
	// https://github.com/containers/image/blob/main/docs/signature-protocols.md#path-structure
	dgst := digest.NewDigestFromHex("sha256", "abc123")
	tests := []struct {
		ref  string
		want string
	}{
		{"docker.io/library/busybox", "https://example.com/lookaside/library/busybox@sha256=abc123"},
		{"example.com/ns1/ns2/ns3/repo", "https://example.com/lookaside/ns1/ns2/ns3/repo@sha256=abc123"},
		{"localhost:5000/repo", "https://example.com/lookaside/repo@sha256=abc123"},
		{"[::1]:5000/repo", "https://example.com/lookaside/repo@sha256=abc123"},
	}
	for _, tt := range tests {
		if got := signaturePath("https://example.com/lookaside", tt.ref, dgst); got != tt.want {
			t.Errorf("signaturePath(%q) = %v, want %v", tt.ref, got, tt.want)
		}
	}
}

func TestLookasideStore_SetHTTPClient(t *testing.T) {
	var used bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used = true
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	store := NewLookasideStore(ts.URL, ts.URL)
	client := &http.Client{}
	store.SetHTTPClient(client)
	if store.client != client {
		t.Fatal("SetHTTPClient() did not set the client")
	}

	if _, err := store.GetSignatures(context.Background(), "repo", digest.FromString("test")); err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if !used {
		t.Error("custom client was not used")
	}
}

func TestLookasideStore_GetSignatures_EmptySignatureFile(t *testing.T) {
	tmpDir := t.TempDir()

	ref := "registry.example.com/namespace/repo"
	dgst := digest.FromString("test content")

	// signaturePath drops the registry host, so the signature lives under the
	// repository path alone. Writing it under the full reference put it where
	// the store never looks, and the test passed whatever the file held.
	sigDir := filepath.Join(tmpDir, "namespace", "repo@"+string(dgst.Algorithm())+"="+dgst.Hex())
	if err := os.MkdirAll(sigDir, 0755); err != nil {
		t.Fatal(err)
	}
	// An empty signature file terminates enumeration.
	if err := os.WriteFile(filepath.Join(sigDir, "signature-1"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	store := NewLookasideStore(fileURL(tmpDir), fileURL(tmpDir))
	sigs, err := store.GetSignatures(context.Background(), ref, dgst)
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 0 {
		t.Errorf("GetSignatures() returned %d signatures, want 0", len(sigs))
	}
}

func TestLookasideStore_GetSignatures_UnsupportedScheme(t *testing.T) {
	store := NewLookasideStore("ftp://example.com/sigs", "")
	_, err := store.GetSignatures(context.Background(), "repo", digest.FromString("test"))
	if err == nil {
		t.Fatal("GetSignatures() should return error for unsupported scheme")
	}
}

func TestLookasideStore_PutSignature_ProbeError(t *testing.T) {
	store := NewLookasideStore("", "ftp://example.com/sigs")
	err := store.PutSignature(context.Background(), "repo", digest.FromString("test"), []byte("sig"))
	if err == nil {
		t.Fatal("PutSignature() should return error when probing fails")
	}
}

func TestLookasideStore_FetchAndStore_InvalidURL(t *testing.T) {
	store := NewLookasideStore("", "")
	ctx := context.Background()
	badURL := "http://example.com/\x7f"

	if _, err := store.fetch(ctx, badURL); err == nil {
		t.Error("fetch() should return error for invalid URL")
	}
	if err := store.store(ctx, badURL, []byte("sig")); err == nil {
		t.Error("store() should return error for invalid URL")
	}
}

func TestLookasideStore_Store_UnsupportedScheme(t *testing.T) {
	store := NewLookasideStore("", "")
	if err := store.store(context.Background(), "ftp://example.com/sig", []byte("sig")); err == nil {
		t.Fatal("store() should return error for unsupported scheme")
	}
}

func TestLookasideStore_FetchFile_ReadError(t *testing.T) {
	store := NewLookasideStore("", "")
	// Reading a directory is an error that is not "not found".
	_, err := store.fetchFile(t.TempDir())
	if err == nil {
		t.Fatal("fetchFile() should return error when path is a directory")
	}
	if isNotFound(err) {
		t.Error("fetchFile() error should not be a not-found error")
	}
}

func TestLookasideStore_StoreFile_MkdirError(t *testing.T) {
	tmpDir := t.TempDir()
	// A regular file cannot be a parent directory.
	blocker := filepath.Join(tmpDir, "blocker")
	if err := os.WriteFile(blocker, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}

	store := NewLookasideStore("", "")
	if err := store.storeFile(filepath.Join(blocker, "sub", "signature-1"), []byte("sig")); err == nil {
		t.Fatal("storeFile() should return error when parent cannot be created")
	}
}

func TestLookasideStore_HTTPBackend_RequestError(t *testing.T) {
	store := NewLookasideStore("http://example.com", "http://example.com")

	// A nil context makes request construction fail.
	//nolint:staticcheck // deliberately passing a nil context to exercise the error path
	if _, err := store.fetchHTTP(nil, "http://example.com/signature-1"); err == nil {
		t.Error("fetchHTTP() should return error for nil context")
	}
	//nolint:staticcheck // deliberately passing a nil context to exercise the error path
	if err := store.storeHTTP(nil, "http://example.com/signature-1", []byte("sig")); err == nil {
		t.Error("storeHTTP() should return error for nil context")
	}
}

func TestLookasideStore_HTTPBackend_ConnectionError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := ts.URL
	ts.Close() // no listener from here on

	store := NewLookasideStore(url, url)
	ctx := context.Background()

	if _, err := store.fetchHTTP(ctx, url+"/signature-1"); err == nil {
		t.Error("fetchHTTP() should return error when the server is unreachable")
	}
	if err := store.storeHTTP(ctx, url+"/signature-1", []byte("sig")); err == nil {
		t.Error("storeHTTP() should return error when the server is unreachable")
	}
}

func TestLookasideStore_HTTPBackend_PutSignature_ServerError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	store := NewLookasideStore(ts.URL, ts.URL)
	err := store.PutSignature(context.Background(), "repo", digest.FromString("test"), []byte("sig"))
	if err == nil {
		t.Fatal("PutSignature() should return error for a failed PUT")
	}
}

func TestErrNotFound_Error(t *testing.T) {
	err := &errNotFound{err: fmt.Errorf("missing signature")}
	if err.Error() != "missing signature" {
		t.Errorf("Error() = %v, want missing signature", err.Error())
	}
	if !isNotFound(err) {
		t.Error("isNotFound() = false, want true")
	}
	if isNotFound(fmt.Errorf("other")) {
		t.Error("isNotFound() = true for unrelated error, want false")
	}
}

// readBody reads the full request body.
func readBody(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	data, err := os.ReadFile(r.URL.Path)
	if err != nil {
		// This is an HTTP request, read from body instead.
		body := make([]byte, 0)
		buf := make([]byte, 4096)
		for {
			n, readErr := r.Body.Read(buf)
			if n > 0 {
				body = append(body, buf[:n]...)
			}
			if readErr != nil {
				break
			}
		}
		return body, nil
	}
	return data, nil
}

func TestLookasideStore_NilReceiver(t *testing.T) {
	var s *LookasideStore
	s.SetHTTPClient(nil)

	sigs, err := s.GetSignatures(context.Background(), "registry.example.com/repo", digest.FromString("test"))
	if err != nil {
		t.Errorf("GetSignatures() error = %v, want nil", err)
	}
	if sigs != nil {
		t.Errorf("GetSignatures() = %v, want nil", sigs)
	}

	err = s.PutSignature(context.Background(), "registry.example.com/repo", digest.FromString("test"), []byte("sig"))
	if err == nil {
		t.Error("PutSignature() error = nil, want error")
	}
}

func TestLookasideStore_PutSignature_EmptySignatureRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()

	ref := "registry.example.com/namespace/repo"
	dgst := digest.FromString("test content")

	sigDir := filepath.Join(tmpDir, "namespace", "repo@"+string(dgst.Algorithm())+"="+dgst.Hex())
	if err := os.MkdirAll(sigDir, 0755); err != nil {
		t.Fatal(err)
	}
	// An interrupted write, or a store that answers 200 with an empty body,
	// leaves a signature slot that GetSignatures treats as the end of the list.
	if err := os.WriteFile(filepath.Join(sigDir, "signature-1"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	store := NewLookasideStore(fileURL(tmpDir), fileURL(tmpDir))
	ctx := context.Background()

	sig := []byte("signature-data")
	if err := store.PutSignature(ctx, ref, dgst, sig); err != nil {
		t.Fatalf("PutSignature() error: %v", err)
	}

	sigs, err := store.GetSignatures(ctx, ref, dgst)
	if err != nil {
		t.Fatalf("GetSignatures() error: %v", err)
	}
	if len(sigs) != 1 {
		t.Fatalf("GetSignatures() returned %d signatures, want 1", len(sigs))
	}
	if !bytes.Equal(sigs[0], sig) {
		t.Errorf("GetSignatures() returned %q, want %q", sigs[0], sig)
	}
}

// fileURL returns the file URL for the local directory dir: file:///tmp/dir,
// or file:///C:/dir on Windows.
func fileURL(dir string) string {
	p := filepath.ToSlash(dir)
	if filepath.VolumeName(dir) != "" {
		p = "/" + p
	}
	return "file://" + p
}

func TestParseURL_LocalPaths(t *testing.T) {
	tests := []struct {
		rawURL     string
		wantScheme string
		wantPath   string
	}{
		{"file:///var/lib/sigstore", "file", "/var/lib/sigstore"},
		{"file:///var/lib/my%20sigstore", "file", "/var/lib/my sigstore"},
		{"/var/lib/sigstore", "", "/var/lib/sigstore"},
		{"https://example.com/sigstore", "https", "/sigstore"},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests, []struct {
			rawURL     string
			wantScheme string
			wantPath   string
		}{
			{"file:///C:/sigstore", "file", "C:/sigstore"},
			{"file:///c:/my%20sigstore", "file", "c:/my sigstore"},
			{`C:\sigstore`, "", `C:\sigstore`},
			{"C:/sigstore", "", "C:/sigstore"},
			{`\\server\share\sigstore`, "", `\\server\share\sigstore`},
		}...)
	} else {
		// Only Windows paths start at a drive letter.
		tests = append(tests, struct {
			rawURL     string
			wantScheme string
			wantPath   string
		}{"file:///C:/sigstore", "file", "/C:/sigstore"})
	}
	for _, tt := range tests {
		scheme, path, err := parseURL(tt.rawURL)
		if err != nil {
			t.Errorf("parseURL(%q) error: %v", tt.rawURL, err)
			continue
		}
		if scheme != tt.wantScheme || path != tt.wantPath {
			t.Errorf("parseURL(%q) = (%q, %q), want (%q, %q)", tt.rawURL, scheme, path, tt.wantScheme, tt.wantPath)
		}
	}
}

func TestGetSignatures_ExactMaxSignatures(t *testing.T) {
	tmpDir := t.TempDir()
	store := NewLookasideStore(fileURL(tmpDir), fileURL(tmpDir))
	ctx := context.Background()
	ref := "registry.example.com/repo"
	dgst := digest.FromString("exact-max")

	for i := 1; i <= maxSignatures; i++ {
		if err := store.PutSignature(ctx, ref, dgst, []byte(fmt.Sprintf("sig-%d", i))); err != nil {
			t.Fatalf("PutSignature(%d) error: %v", i, err)
		}
	}

	sigs, err := store.GetSignatures(ctx, ref, dgst)
	if err != nil {
		t.Fatalf("GetSignatures() with %d signatures failed: %v", maxSignatures, err)
	}
	if len(sigs) != maxSignatures {
		t.Fatalf("GetSignatures() returned %d signatures, want %d", len(sigs), maxSignatures)
	}
}

func TestGetSignatures_OverMaxSignatures(t *testing.T) {
	tmpDir := t.TempDir()
	ref := "registry.example.com/repo"
	dgst := digest.FromString("over-max")

	sigDir := filepath.Join(tmpDir, "repo@"+string(dgst.Algorithm())+"="+dgst.Hex())
	if err := os.MkdirAll(sigDir, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= maxSignatures+1; i++ {
		if err := os.WriteFile(filepath.Join(sigDir, fmt.Sprintf("signature-%d", i)), []byte(fmt.Sprintf("sig-%d", i)), 0644); err != nil {
			t.Fatal(err)
		}
	}

	store := NewLookasideStore(fileURL(tmpDir), fileURL(tmpDir))
	_, err := store.GetSignatures(context.Background(), ref, dgst)
	if !errors.Is(err, ErrTooManySignatures) {
		t.Fatalf("GetSignatures() with %d signatures error = %v, want ErrTooManySignatures", maxSignatures+1, err)
	}
}
