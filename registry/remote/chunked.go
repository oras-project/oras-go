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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/errutil"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/urlutil"
)

// headerOCIChunkMinLength is the response header a registry uses to advertise
// the minimum size, in bytes, of every chunk except the last.
// Reference: https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#pushing-a-blob-in-chunks
const headerOCIChunkMinLength = "OCI-Chunk-Min-Length"

// maxChunkMinLength is the largest registry-advertised OCI-Chunk-Min-Length
// honored when it raises the caller's chunk size. Each chunk is buffered in
// memory, so a larger advertised minimum makes the push fall back to a
// monolithic upload, which streams the content without buffering.
const maxChunkMinLength int64 = 32 * 1024 * 1024 // 32 MiB

// ChunkMinLengthError is returned by [Repository.UnsafePush] and
// [Repository.NewBlobUpload] when the registry advertises an
// OCI-Chunk-Min-Length above the largest chunk size allowed. To push to such a
// registry, set [Repository.MaxChunkSize] to at least MinLength:
//
//	var minLengthErr *remote.ChunkMinLengthError
//	if errors.As(err, &minLengthErr) {
//		fmt.Println("the registry needs chunks of at least", minLengthErr.MinLength, "bytes")
//	}
//
// [Repository.Push] does not return it, since it falls back to a monolithic
// upload.
type ChunkMinLengthError struct {
	// MinLength is the minimum chunk size in bytes advertised by the registry.
	MinLength int64
	// Limit is the largest chunk size in bytes that was allowed: the effective
	// MaxChunkSize or 32 MiB, whichever is larger.
	Limit int64
}

// Error returns the error message of ChunkMinLengthError.
func (e *ChunkMinLengthError) Error() string {
	return fmt.Sprintf("advertised minimum chunk size %d exceeds limit %d: set MaxChunkSize to at least %d to push in chunks", e.MinLength, e.Limit, e.MinLength)
}

// errChunkedUploadNotStarted signals that a chunked upload failed before any
// byte of the content was consumed. The caller may safely fall back to a
// monolithic upload with the original reader.
var errChunkedUploadNotStarted = errors.New("chunked blob upload not started")

// chunkedUpload holds the mutable state of a single chunked upload session.
type chunkedUpload struct {
	mu sync.RWMutex
	// location is the next URL to PATCH/PUT, updated after each request.
	location *url.URL
	// chunk is the effective chunk size, raised to any registry-advertised
	// OCI-Chunk-Min-Length.
	chunk int64
	// offset is the number of bytes uploaded so far (the next Content-Range
	// start).
	offset int64
	// digester computes the digest of the streamed content.
	digester digest.Digester
	// hashWriter receives committed bytes when hashing as chunks succeed.
	hashWriter io.Writer
	// auth is the Authorization header reused across requests in the session.
	auth string
	// origin is the registry URL the session was opened on; auth is reused only on its host.
	origin *url.URL
	// uploadAuth is the Authorization header reused on uploadHost, a host other
	// than origin that the session uploads to. It is taken only from requests
	// to that host, so the registry's credential is never reused there.
	uploadAuth string
	uploadHost *url.URL
	// committed is set once the closing PUT returns 201 Created. The session no
	// longer exists on the registry after that, whatever the response headers say.
	committed bool
	// buf is the chunk buffer kept between uploadChunks calls. It is dropped
	// when a call fails, as the transport may still be reading from it.
	buf []byte
}

func (up *chunkedUpload) currentLocation() *url.URL {
	up.mu.RLock()
	defer up.mu.RUnlock()
	return up.location
}

func (up *chunkedUpload) currentOffset() int64 {
	up.mu.RLock()
	defer up.mu.RUnlock()
	return up.offset
}

func (up *chunkedUpload) advance(next *url.URL, chunk []byte) {
	if up.hashWriter != nil && len(chunk) > 0 {
		_, _ = up.hashWriter.Write(chunk)
	}
	up.mu.Lock()
	up.location = next
	up.offset += int64(len(chunk))
	up.mu.Unlock()
}

// pushChunked uploads expected in chunks per the OCI Distribution Spec: it opens
// an upload session (POST), streams content in PATCH requests of the effective
// chunk size, and closes the session with a final PUT carrying the digest.
//
// If the session cannot be opened before any content is consumed, it returns an
// error wrapping [errChunkedUploadNotStarted] so the caller can fall back to a
// monolithic upload. Once the first PATCH is issued the reader is consumed and
// no fallback is possible; later failures return a wrapped error and
// best-effort cancel the session.
//
// Reference: https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#pushing-a-blob-in-chunks
func (s *blobStore) pushChunked(ctx context.Context, expected ocispec.Descriptor, r io.Reader, chunkSize int64) error {
	up, err := s.openUploadSession(ctx, chunkSize)
	if err != nil {
		// The session never opened; no bytes consumed, fallback is safe.
		return fmt.Errorf("%w: %w", errChunkedUploadNotStarted, err)
	}
	// The upload location is chosen by the registry; have the auth client
	// reject one that points into a blocked address range.
	ctx = urlutil.WithRegistryOrigin(ctx, up.origin)

	// Digest with the descriptor's own algorithm, not the canonical one. The
	// allowlist is checked before the digester is built, so an algorithm this
	// package does not act on cannot consume the upload session.
	if err := checkDigestAlgorithm("chunked blob push", expected.Digest); err != nil {
		s.cancelUpload(ctx, up.location)
		return err
	}
	algo := expected.Digest.Algorithm()
	up.digester = algo.Digester()
	up.hashWriter = up.digester.Hash()

	// A chunk at least as large as the blob means a lone PATCH plus the closing
	// PUT, which is strictly worse than a monolithic POST/PUT, and it would size
	// the read buffer at the whole blob however large the registry's advertised
	// minimum. Nothing is consumed yet, so release the session and fall back.
	if up.chunk >= expected.Size {
		s.cancelUpload(ctx, up.location)
		return fmt.Errorf("%w: effective chunk size %d is not smaller than blob size %d", errChunkedUploadNotStarted, up.chunk, expected.Size)
	}

	// Each chunk is buffered in memory, so a registry-advertised minimum must not
	// raise the caller's chunk size without bound and defeat the limit the caller
	// set MaxChunkSize to establish. Nothing is consumed yet, so release the
	// session and fall back to a monolithic upload, which does not buffer.
	if up.chunk > chunkSize && up.chunk > maxChunkMinLength {
		s.cancelUpload(ctx, up.location)
		return fmt.Errorf("%w: advertised minimum chunk size %d exceeds limit %d", errChunkedUploadNotStarted, up.chunk, maxChunkMinLength)
	}

	if !sameUploadHost(up.location, up.origin) {
		up.uploadAuth, up.uploadHost = s.uploadHostAuthorization(ctx, up.location), up.location
	}

	// Bound the read at the declared size so an over-long reader cannot push
	// more bytes than the descriptor claims.
	if err := s.uploadChunks(ctx, up, io.LimitReader(r, expected.Size), true); err != nil {
		return err
	}

	if up.offset != expected.Size {
		s.cancelUpload(ctx, up.location)
		return fmt.Errorf("chunked blob push: uploaded %d bytes, expected %d", up.offset, expected.Size)
	}
	if computed := up.digester.Digest(); computed != expected.Digest {
		s.cancelUpload(ctx, up.location)
		return fmt.Errorf("chunked blob push: content digest %s does not match expected digest %s: %w", computed, expected.Digest, content.ErrMismatchedDigest)
	}

	return s.closeUploadSession(ctx, up, expected.Digest, true)
}

// openUploadSession performs the POST that starts a blob upload and returns the
// initialised session state. The returned session has its chunk size raised to
// any registry-advertised OCI-Chunk-Min-Length.
func (s *blobStore) openUploadSession(ctx context.Context, chunkSize int64) (*chunkedUpload, error) {
	url := buildRepositoryBlobUploadURL(s.repo.plainHTTP(), s.repo.reference())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.ContentLength = 0

	resp, err := s.repo.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return nil, errutil.ParseErrorResponse(resp)
	}
	location, err := resolveUploadLocation(resp, req)
	if err != nil {
		return nil, err
	}
	if minLen := parseChunkMinLength(resp); minLen > chunkSize {
		chunkSize = minLen
	}
	var authHeader string
	if resp.Request != nil {
		authHeader = resp.Request.Header.Get("Authorization")
	}
	return &chunkedUpload{
		location: location,
		chunk:    chunkSize,
		auth:     authHeader,
		origin:   req.URL,
	}, nil
}

// uploadChunks streams content in PATCH requests of up.chunk bytes, updating
// the byte offset, push location, and hashWriter only as each chunk is
// accepted by the registry. When cancelOnError is true, failures issue a
// best-effort DELETE to release the upload session. Otherwise the session is
// kept, and a failed PATCH is followed by a best-effort status request that
// brings up in line with what the registry stored.
func (s *blobStore) uploadChunks(ctx context.Context, up *chunkedUpload, content io.Reader, cancelOnError bool) error {
	cancelAt := func(loc *url.URL) {
		if cancelOnError {
			s.cancelUpload(ctx, loc)
		}
	}
	// abandon handles a failure after a PATCH carrying sent was issued, when the
	// registry may have stored some or all of sent.
	abandon := func(loc *url.URL, sent []byte) {
		if cancelOnError {
			s.cancelUpload(ctx, loc)
			return
		}
		s.resyncUpload(ctx, up, loc, sent)
	}
	buf := up.buf
	up.buf = nil
	if buf == nil {
		buf = make([]byte, up.chunk)
	}
	for {
		if err := ctx.Err(); err != nil {
			cancelAt(up.location)
			return err
		}
		n, readErr := readChunk(content, buf)
		if readErr != nil && readErr != io.EOF {
			cancelAt(up.location)
			return fmt.Errorf("chunked blob push: failed to read content after %d bytes: %w", up.offset, readErr)
		}
		if n == 0 {
			// Clean end of stream on a chunk boundary.
			up.buf = buf
			return nil
		}

		req, err := http.NewRequestWithContext(withUploadBody(ctx), http.MethodPatch, up.location.String(), bytes.NewReader(buf[:n]))
		if err != nil {
			cancelAt(up.location)
			return fmt.Errorf("chunked blob push: failed to build PATCH request: %w", err)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", fmt.Sprintf("%d-%d", up.offset, up.offset+int64(n)-1))
		req.ContentLength = int64(n)
		resp, err := s.sendChunkRequest(up, req, func() (*http.Request, error) {
			retry, rerr := http.NewRequestWithContext(withUploadBody(ctx), http.MethodPatch, up.location.String(), bytes.NewReader(buf[:n]))
			if rerr != nil {
				return nil, rerr
			}
			retry.Header.Set("Content-Type", "application/octet-stream")
			retry.Header.Set("Content-Range", fmt.Sprintf("%d-%d", up.offset, up.offset+int64(n)-1))
			retry.ContentLength = int64(n)
			return retry, nil
		})
		start := up.offset
		if err != nil {
			abandon(up.location, buf[:n])
			return fmt.Errorf("chunked blob push: PATCH failed after %d bytes: %w", start, err)
		}
		if resp.StatusCode != http.StatusAccepted {
			respErr := errutil.ParseErrorResponse(resp)
			resp.Body.Close()
			abandon(up.location, buf[:n])
			return fmt.Errorf("chunked blob push: unexpected PATCH status %d after %d bytes: %w", resp.StatusCode, start, respErr)
		}
		next, err := resolveUploadLocation(resp, req)
		rangeHeader := resp.Header.Get("Range")
		resp.Body.Close()
		if err != nil {
			abandon(up.location, buf[:n])
			return fmt.Errorf("chunked blob push: invalid PATCH location after %d bytes: %w", start, err)
		}
		// The registry echoes the total range it has stored so far as
		// "Range: 0-<end>" (some registries emit the HTTP "bytes=0-<end>"
		// form). When present and parsable, its end must match the last byte
		// we just sent; a mismatch means the registry stored a different amount
		// than we streamed and every later Content-Range would drift. Fail fast
		// naming both offsets. An absent or unparsable header is tolerated,
		// leaving behavior as it was before this check.
		if end, ok := parseRangeEnd(rangeHeader); ok {
			if want := start + int64(n) - 1; end != want {
				abandon(next, buf[:n])
				return fmt.Errorf("chunked blob push: registry stored up to byte %d, expected %d after %d bytes", end, want, start)
			}
		}
		up.advance(next, buf[:n])
	}
}

// readChunk reads from r until buf is full or r returns an error, which is
// returned as is. io.ReadFull would report the end of r within a chunk as
// io.ErrUnexpectedEOF, which is also what a truncated source returns, such as
// an HTTP response body or a gzip stream that was cut short.
func readChunk(r io.Reader, buf []byte) (n int, err error) {
	for n < len(buf) && err == nil {
		var read int
		read, err = r.Read(buf[n:])
		n += read
	}
	return n, err
}

// resyncUpload asks the registry how much of the session at location it has
// stored, after a PATCH carrying sent failed or its response was lost, and
// advances up past the part of sent that was accepted.
//
// It is best effort: up is left unchanged if the request fails or if the
// reported offset is outside the range sent could have reached, which includes
// an absent or ambiguous "0-0" Range on a session that already holds data.
//
// Reference: https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#resuming-a-failed-upload
func (s *blobStore) resyncUpload(ctx context.Context, up *chunkedUpload, location *url.URL, sent []byte) {
	// Detach from ctx: cancellation or deadline expiry is a common reason for
	// the PATCH response to be lost.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	newRequest := func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
	}
	req, err := newRequest()
	if err != nil {
		return
	}
	resp, err := s.sendChunkRequest(up, req, newRequest)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return
	}
	accepted := parseResumeOffset(resp.Header.Get("Range")) - up.offset
	if accepted < 0 || accepted > int64(len(sent)) {
		return
	}
	next := location
	if resp.Header.Get("Location") != "" {
		if next, err = resolveUploadLocation(resp, req); err != nil {
			return
		}
	}
	up.advance(next, sent[:accepted])
}

// sendChunkRequest sends req, reusing the session Authorization header cached
// for its host when set: up.auth on the registry's host, up.uploadAuth on the
// upload host. A cached header lets auth.Client.Do skip its challenge round
// trip, but it also suppresses token refresh (auth/client.go returns early when
// Authorization is present). Registry tokens routinely expire mid-upload, so on
// a 401 the header is dropped and the request is rebuilt and retried once,
// letting the auth client re-authenticate. The upload host's header is also
// dropped on a 403, since a token from its status request may lack the scope
// for the upload. The refreshed token is captured back for the remaining
// requests. rebuild must return an equivalent request carrying no
// Authorization header (the body is re-supplied from the caller's buffer).
func (s *blobStore) sendChunkRequest(up *chunkedUpload, req *http.Request, rebuild func() (*http.Request, error)) (*http.Response, error) {
	cached := up.cachedAuth(req.URL)
	reuseAuth := cached != nil && *cached != ""
	if reuseAuth {
		req.Header.Set("Authorization", *cached)
	}
	resp, err := s.repo.do(req)
	if err != nil {
		return nil, err
	}
	if reuseAuth && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden && cached == &up.uploadAuth) {
		// The cached token was rejected; drop it and let the auth client
		// re-authenticate on a fresh request.
		resp.Body.Close()
		*cached = ""
		retry, rerr := rebuild()
		if rerr != nil {
			return nil, rerr
		}
		resp, err = s.repo.do(retry)
		if err != nil {
			return nil, err
		}
	}
	// Carry the (possibly refreshed) Authorization header forward for the host
	// it was sent to, unless the request was redirected to another host.
	if resp.Request != nil && sameUploadHost(resp.Request.URL, req.URL) {
		if auth := resp.Request.Header.Get("Authorization"); auth != "" {
			if sameUploadHost(req.URL, up.origin) {
				up.auth = auth
			} else {
				up.uploadAuth, up.uploadHost = auth, req.URL
			}
		}
	}
	return resp, nil
}

// cachedAuth returns the session's cached Authorization header for a request
// to u: up.auth on the registry's host, up.uploadAuth on the upload host, or
// nil on any other host.
func (up *chunkedUpload) cachedAuth(u *url.URL) *string {
	switch {
	case sameUploadHost(u, up.origin):
		return &up.auth
	case up.uploadHost != nil && sameUploadHost(u, up.uploadHost):
		return &up.uploadAuth
	}
	return nil
}

// closeUploadSession issues the final PUT that commits the blob under
// finalDigest and verifies the registry-reported digest when present.
func (s *blobStore) closeUploadSession(ctx context.Context, up *chunkedUpload, finalDigest digest.Digest, cancelOnError bool) error {
	// Keep the bare session URL intact on up.location so callers inspecting a
	// failed resumable upload never see the digest query baked into Location().
	sessionURL := *up.location
	commitURL := sessionURL
	q := commitURL.Query()
	q.Set("digest", finalDigest.String())
	commitURL.RawQuery = q.Encode()
	commitTarget := commitURL.String()

	cancel := func() {
		if cancelOnError {
			s.cancelUpload(ctx, &sessionURL)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, commitTarget, http.NoBody)
	if err != nil {
		cancel()
		return fmt.Errorf("chunked blob push: failed to build PUT request: %w", err)
	}
	req.ContentLength = 0
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := s.sendChunkRequest(up, req, func() (*http.Request, error) {
		retry, rerr := http.NewRequestWithContext(ctx, http.MethodPut, commitTarget, http.NoBody)
		if rerr != nil {
			return nil, rerr
		}
		retry.ContentLength = 0
		retry.Header.Set("Content-Type", "application/octet-stream")
		return retry, nil
	})
	if err != nil {
		cancel()
		return fmt.Errorf("chunked blob push: PUT failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		respErr := errutil.ParseErrorResponse(resp)
		cancel()
		return fmt.Errorf("chunked blob push: unexpected PUT status %d: %w", resp.StatusCode, respErr)
	}
	// The blob is committed once the PUT returns 201; the session is gone, so a
	// digest mismatch here needs no cancellation.
	up.committed = true
	return verifyPushContentDigest(resp, finalDigest, nil)
}

// cancelUpload issues a best-effort DELETE to release an in-progress upload
// session. Per the OCI spec, clients SHOULD ignore any failures.
// Reference: https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#canceling-a-blob-upload
func (s *blobStore) cancelUpload(ctx context.Context, location *url.URL) {
	// Detach from ctx: cancellation or deadline expiry is exactly when the
	// session most needs releasing.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, location.String(), http.NoBody)
	if err != nil {
		return
	}
	resp, err := s.repo.do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}

// parseChunkMinLength reads the registry-advertised OCI-Chunk-Min-Length header
// from a session response, returning 0 when absent, unparsable, or negative.
func parseChunkMinLength(resp *http.Response) int64 {
	v := resp.Header.Get(headerOCIChunkMinLength)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// parseRangeEnd reads the inclusive end byte from a registry's Range header on a
// chunked-upload 202 response. The OCI Distribution Spec uses "0-<end>"; some
// registries emit the HTTP-conventional "bytes=0-<end>". It returns ok=false
// when the header is absent or cannot be parsed, so callers treat an
// unparsable Range as absent rather than fatal.
func parseRangeEnd(v string) (int64, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	v = strings.TrimPrefix(v, "bytes=")
	dash := strings.LastIndex(v, "-")
	if dash < 0 {
		return 0, false
	}
	end, err := strconv.ParseInt(strings.TrimSpace(v[dash+1:]), 10, 64)
	if err != nil || end < 0 {
		return 0, false
	}
	return end, true
}

// parseResumeOffset derives the next byte offset from a blob upload status GET
// response's Range header ("0-<end>" or "bytes=0-<end>").
//
// Per the OCI Distribution Specification and CNCF Distribution, "0-0" is
// ambiguous: registries report "Range: 0-0" both when 0 bytes have been stored
// and when 1 byte has been stored. Both an absent Range header and "0-0" resolve
// to 0 so an empty session never skips its first byte. Non-zero start offsets
// or unparsable headers also resolve to 0.
func parseResumeOffset(v string) int64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	v = strings.TrimPrefix(v, "bytes=")
	dash := strings.IndexByte(v, '-')
	if dash < 0 || dash != strings.LastIndexByte(v, '-') {
		return 0
	}
	start, err := strconv.ParseInt(strings.TrimSpace(v[:dash]), 10, 64)
	if err != nil || start != 0 {
		return 0
	}
	end, err := strconv.ParseInt(strings.TrimSpace(v[dash+1:]), 10, 64)
	if err != nil || end <= 0 || end == math.MaxInt64 {
		return 0
	}
	return end + 1
}
