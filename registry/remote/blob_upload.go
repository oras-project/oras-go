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
	"context"
	_ "crypto/sha256" // Ensure default digest algorithm is available.
	_ "crypto/sha512" // Ensure SHA-384 and SHA-512 algorithms are available.
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/ioutil"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/errutil"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/urlutil"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

var (
	errBlobUploadNil       = errors.New("chunked blob upload: nil session")
	errBlobUploadCommitted = errors.New("chunked blob upload: session already committed")
	errBlobUploadCancelled = errors.New("chunked blob upload: session already cancelled")
)

var supportedUploadAlgorithms = []digest.Algorithm{
	digest.SHA256,
	digest.SHA384,
	digest.SHA512,
}

// BlobUpload represents an OCI Distribution chunked blob upload session.
//
// Callers may persist [BlobUpload.Location] across errors or process restarts
// and reopen the session with [Repository.ResumeBlobUpload]. Because upload
// URLs can carry signed registry state (such as "_state"), callers should treat
// saved locations as secrets. Errors returned by the methods of BlobUpload and
// by [Repository.ResumeBlobUpload] can contain the upload URL, so treat them the
// same way when logging.
//
// Upload failures preserve the session rather than cancelling it so callers can
// inspect [BlobUpload.Location] and [BlobUpload.Offset] or resume later. Call
// [BlobUpload.Cancel] to explicitly release an abandoned session.
//
// [BlobUpload.Location] and [BlobUpload.Offset] are safe for concurrent reads;
// [BlobUpload.Upload], [BlobUpload.UploadFrom], [BlobUpload.Commit], and
// [BlobUpload.Cancel] must not be called concurrently.
type BlobUpload struct {
	store        *blobStore
	up           *chunkedUpload
	digesters    map[digest.Algorithm]digest.Digester
	hashedWriter io.Writer
	hashValid    bool
	cancelled    bool
}

// NewBlobUpload opens a new chunked blob upload session in the repository.
//
// It uses [Repository.MaxChunkSize] (or [Registry.MaxChunkSize]), defaulting to
// 8 MiB when non-positive, raised to any registry-advertised OCI-Chunk-Min-Length
// up to 32 MiB. If the advertised minimum is above both 32 MiB and the effective
// MaxChunkSize, NewBlobUpload fails; set MaxChunkSize to at least that minimum.
//
// Reference: https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#pushing-a-blob-in-chunks
func (r *Repository) NewBlobUpload(ctx context.Context) (*BlobUpload, error) {
	if err := r.checkPolicy(ctx, ""); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s := r.blobs()
	ctx = auth.AppendRepositoryScope(ctx, r.reference(), auth.ActionPull, auth.ActionPush)

	chunkSize := effectiveUploadChunkSize(r)
	up, err := s.openUploadSession(ctx, chunkSize)
	if err != nil {
		return nil, err
	}
	// The upload location is chosen by the registry; have the auth client
	// reject one that points into a blocked address range.
	ctx = urlutil.WithRegistryOrigin(ctx, up.origin)
	if up.chunk > chunkSize && up.chunk > maxChunkMinLength {
		s.cancelUpload(ctx, up.location)
		return nil, fmt.Errorf("chunked blob upload: advertised minimum chunk size %d exceeds limit %d: set MaxChunkSize to at least %d to push in chunks", up.chunk, maxChunkMinLength, up.chunk)
	}
	if !sameUploadHost(up.location, up.origin) {
		up.uploadAuth, up.uploadHost = s.uploadHostAuthorization(ctx, up.location), up.location
	}

	bu := &BlobUpload{
		store:     s,
		up:        up,
		hashValid: true,
	}
	bu.resetDigesters()
	return bu, nil
}

// ResumeBlobUpload reopens an existing blob upload session at location by
// querying the registry for the current upload offset and next session URL.
//
// Resumed sessions use the repository's configured [Repository.MaxChunkSize]
// (defaulting to 8 MiB when non-positive) and cannot observe a previous
// OCI-Chunk-Min-Length header. If the status response omits Range or reports
// "0-0" (which registries return when zero bytes or one byte is stored), the
// session offset is treated as 0 so the first byte is never skipped.
//
// If the registry reports that the upload session has expired or does not exist
// (HTTP 404), the returned error wraps [errdef.ErrNotFound].
//
// location is treated as chosen by the registry: like an upload location in
// [Repository.Push], it is rejected if it is on another host that is, or
// resolves to, an address in the auth client's BlockedRealmPrefixes.
//
// Reference: https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#resuming-a-failed-upload
func (r *Repository) ResumeBlobUpload(ctx context.Context, location string) (*BlobUpload, error) {
	if err := r.checkPolicy(ctx, ""); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	locURL, originURL, sameHost, err := validateResumeLocation(location, r)
	if err != nil {
		return nil, err
	}
	// The location was handed out by the registry, as is any Location the
	// status response returns; have the auth client reject one that points
	// into a blocked address range.
	ctx = urlutil.WithRegistryOrigin(ctx, originURL)

	var reqCtx context.Context
	if sameHost {
		reqCtx = auth.AppendRepositoryScope(ctx, r.reference(), auth.ActionPull, auth.ActionPush)
	} else {
		reqCtx = appendUploadHostScope(ctx, locURL)
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, locURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("resumable blob upload: invalid session request: %w", err)
	}
	s := r.blobs()
	resp, err := s.repo.do(req)
	if err != nil {
		return nil, fmt.Errorf("resumable blob upload: status GET failed: %w", err)
	}
	if resp.StatusCode != http.StatusNoContent {
		respErr := errutil.ParseErrorResponse(resp)
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("resumable blob upload: session not found: %w: %w", respErr, errdef.ErrNotFound)
		}
		return nil, fmt.Errorf("resumable blob upload: unexpected GET status %d: %w", resp.StatusCode, respErr)
	}

	finalReq := req
	if resp.Request != nil {
		finalReq = resp.Request
	}
	if (!r.plainHTTP() || strings.EqualFold(locURL.Scheme, "https")) && !strings.EqualFold(finalReq.URL.Scheme, "https") {
		resp.Body.Close()
		return nil, fmt.Errorf("blob upload Location %q downgrades scheme from https", finalReq.URL.Host)
	}

	var nextLoc *url.URL
	if resp.Header.Get("Location") != "" {
		nextLoc, err = resolveUploadLocation(resp, finalReq)
		if err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("resumable blob upload: invalid Location header: %w", err)
		}
	} else {
		nextLoc = cloneURL(finalReq.URL)
	}
	offset := parseResumeOffset(resp.Header.Get("Range"))
	resp.Body.Close()

	up := &chunkedUpload{
		location: nextLoc,
		chunk:    effectiveUploadChunkSize(r),
		offset:   offset,
		origin:   originURL,
	}
	if resp.Request != nil && sameUploadHost(nextLoc, resp.Request.URL) {
		if authHeader := resp.Request.Header.Get("Authorization"); authHeader != "" {
			if sameUploadHost(resp.Request.URL, originURL) {
				up.auth = authHeader
			} else {
				up.uploadAuth, up.uploadHost = authHeader, cloneURL(resp.Request.URL)
			}
		}
	}
	if !sameUploadHost(up.location, up.origin) && up.uploadHost == nil {
		up.uploadAuth, up.uploadHost = s.uploadHostAuthorization(ctx, up.location), up.location
	}

	bu := &BlobUpload{
		store:     s,
		up:        up,
		hashValid: offset == 0,
	}
	bu.resetDigesters()
	return bu, nil
}

// Location returns the latest upload session URL issued by the registry.
func (u *BlobUpload) Location() string {
	if u == nil || u.up == nil {
		return ""
	}
	loc := u.up.currentLocation()
	if loc == nil {
		return ""
	}
	return loc.String()
}

// Offset returns the number of bytes accepted by the registry so far.
func (u *BlobUpload) Offset() int64 {
	if u == nil || u.up == nil {
		return 0
	}
	return u.up.currentOffset()
}

// ChunkSize returns the maximum number of bytes sent in one request: the
// configured [Repository.MaxChunkSize] or its default, raised to the minimum
// the registry advertised when the session was opened.
func (u *BlobUpload) ChunkSize() int64 {
	if u == nil || u.up == nil {
		return 0
	}
	return u.up.chunk
}

// Upload streams bytes from content to the upload session starting at the
// current [BlobUpload.Offset].
//
// Upload may be called repeatedly to send a blob in parts. Each call sends all
// of content, so its last chunk may be shorter than [BlobUpload.ChunkSize].
// Registries can reject a short chunk that is not the last one of the blob, so
// the length of every part but the last should be a multiple of ChunkSize.
//
// Callers resuming an interrupted upload from a non-zero offset with Upload
// must position content at [BlobUpload.Offset]; for random-access sources,
// [BlobUpload.UploadFrom] seeks automatically and rehashes the uploaded prefix
// for local digest verification at [BlobUpload.Commit].
//
// On error, the session is preserved on the registry so callers may retry or
// reopen it from [BlobUpload.Location]. If a PATCH fails, Upload queries the
// registry, even when ctx is done, and advances [BlobUpload.Offset] past any
// bytes that were stored although the response was lost. Callers must therefore
// reposition content at [BlobUpload.Offset] before retrying. If that query also
// fails, Location and Offset keep their last confirmed values; use
// [Repository.ResumeBlobUpload] to query the registry again.
func (u *BlobUpload) Upload(ctx context.Context, content io.Reader) error {
	if err := u.ensureActive(); err != nil {
		return err
	}
	if content == nil {
		return errors.New("chunked blob upload: nil reader")
	}
	return u.store.uploadChunks(u.withPushScope(ctx), u.up, content, false)
}

// UploadFrom resumes or continues a chunked upload from a full blob source
// starting at byte 0.
//
// When the session was reopened at a non-zero [BlobUpload.Offset] whose prefix
// has not yet been hashed in memory, UploadFrom seeks content to 0, hashes the
// first [BlobUpload.Offset] bytes locally without re-uploading them, and then
// streams the remainder via PATCH requests. Subsequent retries after a partial
// PATCH failure seek directly to the latest committed offset.
func (u *BlobUpload) UploadFrom(ctx context.Context, content io.ReadSeeker) error {
	if err := u.ensureActive(); err != nil {
		return err
	}
	if content == nil {
		return errors.New("chunked blob upload: nil read seeker")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	offset := u.Offset()
	if !u.hashValid {
		if _, err := content.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("resumable blob upload: failed to seek source to start: %w", err)
		}
		u.resetDigesters()
		n, err := io.CopyN(u.hashedWriter, ioutil.NewContextReader(ctx, content), offset)
		if err != nil {
			u.resetDigesters()
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("resumable blob upload: source shorter (%d bytes) than registry offset %d: %w", n, offset, io.ErrUnexpectedEOF)
			}
			return fmt.Errorf("resumable blob upload: failed to hash uploaded prefix: %w", err)
		}
		u.hashValid = true
	} else {
		if _, err := content.Seek(offset, io.SeekStart); err != nil {
			return fmt.Errorf("resumable blob upload: failed to seek source to offset %d: %w", offset, err)
		}
	}

	return u.store.uploadChunks(u.withPushScope(ctx), u.up, content, false)
}

// Commit finalizes the upload session with a PUT carrying expected.Digest and
// verifies any Docker-Content-Digest returned by the registry.
//
// When all bytes from offset 0 were observed via [BlobUpload.Upload] or
// [BlobUpload.UploadFrom], Commit verifies expected.Digest locally before
// sending the PUT. Failures do not cancel the upload session.
//
// Once the registry answers the PUT with 201 Created the session is finished,
// even if Commit then returns an error because the reported
// Docker-Content-Digest does not match; the session cannot be used again.
//
// If the response to the PUT is lost, the registry may have stored the blob and
// a retried Commit fails because the session no longer exists. Callers can check
// for the blob with the Exists method of [Repository.Blobs].
func (u *BlobUpload) Commit(ctx context.Context, expected ocispec.Descriptor) error {
	if err := u.ensureActive(); err != nil {
		return err
	}
	if err := checkDigestAlgorithm(digestSourceDescriptor, expected.Digest); err != nil {
		return err
	}
	if err := expected.Digest.Validate(); err != nil {
		return fmt.Errorf("%w: %w", errdef.ErrInvalidDigest, err)
	}

	offset := u.Offset()
	if expected.Size != offset {
		return fmt.Errorf("chunked blob upload: uploaded %d bytes, expected %d", offset, expected.Size)
	}

	if u.hashValid {
		alg := expected.Digest.Algorithm()
		d, ok := u.digesters[alg]
		if !ok {
			return fmt.Errorf("%s: unsupported digest algorithm %q: %w", digestSourceDescriptor, alg, errdef.ErrUnsupported)
		}
		computed := d.Digest()
		if computed != expected.Digest {
			return fmt.Errorf("chunked blob upload: content digest %s does not match expected digest %s: %w", computed, expected.Digest, content.ErrMismatchedDigest)
		}
	}

	return u.store.closeUploadSession(u.withPushScope(ctx), u.up, expected.Digest, false)
}

// Cancel sends a DELETE request to release the upload session on the registry.
func (u *BlobUpload) Cancel(ctx context.Context) error {
	if err := u.ensureActive(); errors.Is(err, errBlobUploadCancelled) {
		return nil
	} else if err != nil {
		return err
	}

	loc := u.up.currentLocation()
	if loc == nil {
		return errors.New("chunked blob upload: missing session location")
	}
	ctx = u.withPushScope(ctx)
	target := loc.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, http.NoBody)
	if err != nil {
		return fmt.Errorf("chunked blob upload: failed to build DELETE request: %w", err)
	}
	resp, err := u.store.sendChunkRequest(u.up, req, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodDelete, target, http.NoBody)
	})
	if err != nil {
		return fmt.Errorf("chunked blob upload: DELETE failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		u.cancelled = true
		return nil
	case http.StatusNotFound:
		u.cancelled = true
		return fmt.Errorf("chunked blob upload: session not found: %w: %w", errutil.ParseErrorResponse(resp), errdef.ErrNotFound)
	default:
		return fmt.Errorf("chunked blob upload: unexpected DELETE status %d: %w", resp.StatusCode, errutil.ParseErrorResponse(resp))
	}
}

// withPushScope hints the scope the session needs. A challenge may name only
// pull, so without the hint a token fetched mid-session could not push.
func (u *BlobUpload) withPushScope(ctx context.Context) context.Context {
	// The upload location is chosen by the registry; have the auth client
	// reject one that points into a blocked address range.
	ctx = urlutil.WithRegistryOrigin(ctx, u.up.origin)
	ctx = auth.AppendRepositoryScope(ctx, u.store.repo.reference(), auth.ActionPull, auth.ActionPush)
	if loc := u.up.currentLocation(); !sameUploadHost(loc, u.up.origin) {
		ctx = appendUploadHostScope(ctx, loc)
	}
	return ctx
}

func (u *BlobUpload) ensureActive() error {
	if u == nil || u.store == nil || u.up == nil {
		return errBlobUploadNil
	}
	if u.up.committed {
		return errBlobUploadCommitted
	}
	if u.cancelled {
		return errBlobUploadCancelled
	}
	return nil
}

func (u *BlobUpload) resetDigesters() {
	u.digesters = make(map[digest.Algorithm]digest.Digester, len(supportedUploadAlgorithms))
	writers := make([]io.Writer, 0, len(supportedUploadAlgorithms))
	for _, alg := range supportedUploadAlgorithms {
		if !isSupportedAlgorithm(alg) || !alg.Available() {
			continue
		}
		d := alg.Digester()
		u.digesters[alg] = d
		writers = append(writers, d.Hash())
	}
	u.hashedWriter = io.MultiWriter(writers...)
	if u.up != nil {
		u.up.hashWriter = u.hashedWriter
	}
}

func effectiveUploadChunkSize(r *Repository) int64 {
	if chunkSize := r.maxChunkSize(); chunkSize > 0 {
		return chunkSize
	}
	return defaultUnsafePushChunkSize
}

func validateResumeLocation(location string, r *Repository) (locURL, originURL *url.URL, sameHost bool, err error) {
	if location == "" {
		return nil, nil, false, errors.New("resumable blob upload: location must not be empty")
	}
	locURL, err = url.Parse(location)
	if err != nil {
		// url.Error repeats the location, which may hold a secret.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, nil, false, fmt.Errorf("resumable blob upload: invalid location: %w", err)
	}
	if !locURL.IsAbs() || locURL.Host == "" {
		return nil, nil, false, errors.New("resumable blob upload: location must be an absolute URL")
	}
	if locURL.User != nil {
		return nil, nil, false, errors.New("resumable blob upload: location must not contain userinfo")
	}
	switch {
	case strings.EqualFold(locURL.Scheme, "https"):
		locURL.Scheme = "https"
	case strings.EqualFold(locURL.Scheme, "http"):
		if !r.plainHTTP() {
			return nil, nil, false, fmt.Errorf("blob upload Location %q downgrades scheme from https", locURL.Host)
		}
		locURL.Scheme = "http"
	default:
		return nil, nil, false, fmt.Errorf("resumable blob upload: unsupported location scheme %q", locURL.Scheme)
	}

	if hasDotDotSegment(locURL.RawPath) || hasDotDotSegment(locURL.Path) {
		return nil, nil, false, fmt.Errorf("resumable blob upload: invalid path in location %q", locURL.Path)
	}

	repoRef := r.reference()
	originURL, err = url.Parse(buildRepositoryBlobUploadURL(r.plainHTTP(), repoRef))
	if err != nil {
		return nil, nil, false, err
	}
	sameHost = sameUploadHost(locURL, originURL)

	if locURL.Path == "" || locURL.Path == "/" {
		return nil, nil, false, fmt.Errorf("resumable blob upload: location on host %q is missing the upload path", locURL.Host)
	}
	if sameHost {
		// The session URL is opaque and some registries issue one outside the
		// distribution API, so only paths under /v2/ are held to this repository.
		if !strings.HasPrefix(path.Clean(locURL.Path)+"/", "/v2/") {
			return locURL, originURL, sameHost, nil
		}
		session, ok := strings.CutPrefix(locURL.Path, "/v2/"+repoRef.Repository+"/blobs/")
		kind, id, _ := strings.Cut(session, "/")
		if !ok || id == "" || (kind != "uploads" && kind != "upload") {
			return nil, nil, false, fmt.Errorf("resumable blob upload: path %q is not a blob upload session of repository %q", locURL.Path, repoRef.Repository)
		}
	} else {
		if strings.Contains(locURL.Path, "/v2/") {
			if _, id, ok := cutUploadPath(locURL.Path); !ok || id == "" {
				return nil, nil, false, fmt.Errorf("resumable blob upload: path %q is not an OCI blob upload session", locURL.Path)
			}
		}
	}
	return locURL, originURL, sameHost, nil
}

func hasDotDotSegment(p string) bool {
	if p == "" {
		return false
	}
	if unescaped, err := url.PathUnescape(p); err == nil {
		for seg := range strings.SplitSeq(unescaped, "/") {
			if seg == ".." {
				return true
			}
		}
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// cutUploadPath splits an upload session path into its repository and session
// ID. The path may sit under a proxy's path prefix. Besides the "/blobs/uploads/"
// of the distribution spec it accepts "/blobs/upload/", which GHCR issues.
func cutUploadPath(p string) (repository, id string, ok bool) {
	_, p, ok = strings.Cut(p, "/v2/")
	if !ok {
		return "", "", false
	}
	for _, sep := range []string{"/blobs/uploads/", "/blobs/upload/"} {
		if i := strings.LastIndex(p, sep); i > 0 {
			return p[:i], p[i+len(sep):], true
		}
	}
	return "", "", false
}

// appendUploadHostScope hints the pull and push scope for an upload session on
// another host than the registry. The hint is for the whole upload host, so it
// applies whatever repository the auth client reads from the path.
func appendUploadHostScope(ctx context.Context, location *url.URL) context.Context {
	repository, _, ok := cutUploadPath(location.Path)
	if !ok {
		return ctx
	}
	scope := auth.ScopeRepository(repository, auth.ActionPull, auth.ActionPush)
	return auth.AppendScopesForResource(ctx, properties.Resource{Registry: location.Host}, scope)
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	copied := *u
	return &copied
}
