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

package oras

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/cas"
	"github.com/oras-project/oras-go/v3/internal/container/set"
	"github.com/oras-project/oras-go/v3/internal/descriptor"
	"github.com/oras-project/oras-go/v3/internal/docker"
	"github.com/oras-project/oras-go/v3/internal/spec"
	"github.com/oras-project/oras-go/v3/internal/status"
	"github.com/oras-project/oras-go/v3/internal/syncutil"
	"golang.org/x/sync/semaphore"
)

// ErrManifestShape is the error recorded for a manifest whose body does not
// agree with the descriptor that points to it. It is only reported when
// [VerifyGraphOptions.ValidateManifestShape] is set, and it wraps
// [errdef.ErrInvalidMediaType].
var ErrManifestShape = fmt.Errorf("manifest shape mismatch: %w", errdef.ErrInvalidMediaType)

// DefaultVerifyOptions provides the default VerifyOptions.
// It is the zero value, provided for convenience. Do not modify it: the
// change would apply to every caller in the process that passes it.
var DefaultVerifyOptions VerifyOptions = VerifyOptions{
	VerifyGraphOptions: DefaultVerifyGraphOptions,
}

// VerifyOptions contains parameters for [oras.Verify].
type VerifyOptions struct {
	VerifyGraphOptions
}

// DefaultVerifyGraphOptions provides the default VerifyGraphOptions.
// It is the zero value, provided for convenience. Do not modify it: the
// change would apply to every caller in the process that passes it.
var DefaultVerifyGraphOptions VerifyGraphOptions

// VerifyGraphOptions contains parameters for [oras.VerifyGraph].
type VerifyGraphOptions struct {
	// Concurrency limits the maximum number of concurrent verify tasks.
	// If less than or equal to 0, a default (currently 8) is used.
	Concurrency int
	// MaxMetadataBytes limits the maximum size of the metadata (i.e.
	// manifests) that can be cached in memory while walking the graph.
	// If less than or equal to 0, a default (currently 4 MiB) is used.
	MaxMetadataBytes int64
	// PreVerify handles the current descriptor before it is verified.
	// PreVerify can return SkipNode to signal that desc, and the sub-DAG
	// rooted at desc, should be recorded as skipped instead of verified.
	PreVerify func(ctx context.Context, desc ocispec.Descriptor) error
	// PostVerify handles the current descriptor after an attempt to verify
	// it. verifyErr is the error encountered while verifying desc, if any;
	// it is nil when desc passed verification. Returning a non-nil error
	// from PostVerify aborts the walk, unlike a verification failure
	// itself, which does not.
	PostVerify func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error
	// OnVerifySkipped will be called when desc is skipped because its
	// digest was already present in KnownVerified.
	OnVerifySkipped func(ctx context.Context, desc ocispec.Descriptor) error
	// FindSuccessors finds the successors of the current node.
	// A node for which FindSuccessors returns successors is not itself read
	// in full by the verifier, so a custom FindSuccessors must read and
	// verify such nodes itself. Foreign (non-distributable) layers are
	// dropped from the successors and appear in neither Skipped nor Failed.
	// fetcher provides cached access to the source storage, and is suitable
	// for fetching non-leaf nodes like manifests. Since anything fetched from
	// fetcher will be cached in the memory, it is recommended to use the
	// original source storage to fetch large blobs.
	// If FindSuccessors is nil, content.Successors will be used.
	FindSuccessors func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error)
	// KnownVerified is an optional, caller-provided record of digests that are
	// already known to be intact. Leaf blobs whose digest is present in
	// KnownVerified are not re-fetched; they are recorded as skipped in the
	// report instead. Manifests are always re-read, since that is the only
	// way to discover their successors. On success, VerifyGraph adds every
	// digest it verifies to KnownVerified, so passing the same VerifiedSet
	// across multiple Verify/VerifyGraph calls avoids re-verifying blobs
	// shared between them. KnownVerified is nil by default, so every node is
	// freshly verified.
	KnownVerified *VerifiedSet
	// ValidateManifestShape additionally checks that the body of each
	// manifest agrees with the descriptor that points to it. It is off by
	// default. When set, a manifest is recorded as failed with an error
	// matching ErrManifestShape if:
	//   - the body has a mediaType that differs from the descriptor's;
	//   - the descriptor identifies an index (or a Docker manifest list) but
	//     the body has no manifests field, or has a config, layers or blobs
	//     field;
	//   - the descriptor identifies an image manifest (or a Docker manifest,
	//     or an artifact manifest) but the body has a manifests field, or has
	//     no mediaType and none of the config, layers and blobs fields.
	// The check runs after FindSuccessors succeeds, including a custom
	// FindSuccessors, and reads the manifest through the same cached
	// fetcher. Copy does not perform this check, so content that Copy
	// accepts can fail verification when this option is set.
	ValidateManifestShape bool
}

// VerifiedSet records digests that have already passed content integrity
// verification. It is safe for concurrent use, and a single VerifiedSet may
// be shared and reused across multiple Verify/VerifyGraph calls that read
// from the same underlying storage. Do not share a VerifiedSet between
// different storages; see VerifyGraphOptions.KnownVerified.
//
// Digests added to a VerifiedSet are trusted without being re-read, so only
// add digests that were actually verified.
type VerifiedSet struct {
	lock  sync.RWMutex
	sizes map[digest.Digest]int64
}

// NewVerifiedSet returns an empty VerifiedSet ready for use.
func NewVerifiedSet() *VerifiedSet {
	return &VerifiedSet{sizes: make(map[digest.Digest]int64)}
}

// Contains reports whether desc has already been recorded as verified with
// the same digest and size.
func (s *VerifiedSet) Contains(desc ocispec.Descriptor) bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	size, ok := s.sizes[desc.Digest]
	return ok && size == desc.Size
}

// Add records desc as verified.
func (s *VerifiedSet) Add(desc ocispec.Descriptor) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.sizes == nil {
		s.sizes = make(map[digest.Digest]int64)
	}
	s.sizes[desc.Digest] = desc.Size
}

// Len returns the number of digests currently recorded.
func (s *VerifiedSet) Len() int {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return len(s.sizes)
}

// FailureClass describes why a node failed content integrity verification.
type FailureClass int

const (
	// FailureUnknown indicates that the failure has not been classified.
	FailureUnknown FailureClass = iota
	// FailureMissing indicates that the content was not found.
	FailureMissing
	// FailureCorrupt indicates a digest mismatch or trailing data.
	FailureCorrupt
	// FailureInvalid indicates a malformed manifest, index, or descriptor.
	FailureInvalid
	// FailureUnreadable indicates that the content could not be read or
	// checked, such as on network or authentication errors. This includes
	// metadata size limits and short reads, which may be due to an
	// interrupted transfer.
	FailureUnreadable
)

// String returns the string representation of the FailureClass.
func (c FailureClass) String() string {
	switch c {
	case FailureMissing:
		return "missing"
	case FailureCorrupt:
		return "corrupt"
	case FailureInvalid:
		return "invalid"
	case FailureUnreadable:
		return "unreadable"
	default:
		return "unknown"
	}
}

// classifyFailure classifies an error encountered while reading a node.
func classifyFailure(err error) FailureClass {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, errdef.ErrNotFound):
		return FailureMissing
	case errors.Is(err, content.ErrMismatchedDigest), errors.Is(err, content.ErrTrailingData):
		return FailureCorrupt
	case errors.Is(err, errdef.ErrInvalidDigest), errors.Is(err, ErrManifestShape),
		errors.As(err, &syntaxErr), errors.As(err, &typeErr):
		return FailureInvalid
	default:
		return FailureUnreadable
	}
}

// FailedNode describes a descriptor that failed content integrity
// verification. Class categorizes the failure and Err provides the details.
//
// ViaSubjectOnly reports that the walk reached the node only through the
// subject field of referrers, and never through another edge such as a
// config, a layer or an entry of an index. A subject that its referrer also
// refers to through another edge is reached normally, even if FindSuccessors
// drops the subject. It says how the node was reached, not what went wrong.
// A referrer can outlive its subject, so a node with ViaSubjectOnly set and
// Class [FailureMissing] is most likely the subject of a stale referrer rather
// than lost content, and a caller may present it as a warning. A subject that
// is present but corrupt is still a real failure. ViaSubjectOnly is false for
// the roots and the start nodes of the walk, and in every report returned
// with an error, since an edge the walk did not reach can be a normal one.
// Only the edges the walk followed count: an edge from a manifest that was
// skipped or could not be read is unknown.
type FailedNode struct {
	Descriptor     ocispec.Descriptor
	Err            error
	Class          FailureClass
	ViaSubjectOnly bool
}

// VerifyGraphReport summarizes the outcome of a VerifyGraph call.
//
// VerifyGraph runs in "on error resume next" mode: a node that fails
// verification does not abort the walk of the rest of the graph, so a report
// can describe a graph that is partially intact. When a manifest cannot be
// read, its successors cannot be discovered either, so the sub-DAG rooted at
// that manifest is reachable only up to that point; Failed reports the
// manifest itself, and nodes beneath it that happen to be reachable by some
// other path in the graph are still verified independently.
type VerifyGraphReport struct {
	// Verified lists the descriptors that were fetched in full and passed
	// content integrity verification during this call.
	Verified []ocispec.Descriptor
	// Skipped lists the descriptors that were not re-verified.
	Skipped []ocispec.Descriptor
	// Failed lists the descriptors that failed content integrity
	// verification, together with the error and its [FailureClass] for each.
	Failed []FailedNode
}

// OK reports whether verification recorded any failures.
// Skipped descriptors do not make the report unsuccessful.
func (r *VerifyGraphReport) OK() bool {
	return r != nil && len(r.Failed) == 0
}

// verifyGraphReport is the mutable, concurrency-safe accumulator used during
// graph verification. report returns a snapshot as the public report type.
type verifyGraphReport struct {
	mu       sync.Mutex
	verified []ocispec.Descriptor
	skipped  []ocispec.Descriptor
	failed   []FailedNode
	edges    *edgeTracker
}

func newVerifyGraphReport(edges *edgeTracker) *verifyGraphReport {
	return &verifyGraphReport{edges: edges}
}

// report returns a snapshot of the accumulated results. If the walk is
// complete, ViaSubjectOnly is set from the recorded edges, since an edge to a
// failed node can be followed after the node failed. Otherwise it is left
// false, since an edge the walk did not reach can be a normal one.
func (r *verifyGraphReport) report(complete bool) *VerifyGraphReport {
	r.mu.Lock()
	defer r.mu.Unlock()

	failed := append([]FailedNode(nil), r.failed...)
	for i := range failed {
		failed[i].ViaSubjectOnly = complete && r.edges.viaSubjectOnly(failed[i].Descriptor.Digest)
	}
	return &VerifyGraphReport{
		Verified: append([]ocispec.Descriptor(nil), r.verified...),
		Skipped:  append([]ocispec.Descriptor(nil), r.skipped...),
		Failed:   failed,
	}
}

func (r *verifyGraphReport) addVerified(desc ocispec.Descriptor) {
	r.mu.Lock()
	r.verified = append(r.verified, desc)
	r.mu.Unlock()
}

func (r *verifyGraphReport) addSkipped(desc ocispec.Descriptor) {
	r.mu.Lock()
	r.skipped = append(r.skipped, desc)
	r.mu.Unlock()
}

func (r *verifyGraphReport) addFailed(desc ocispec.Descriptor, err error, class FailureClass) {
	r.mu.Lock()
	r.failed = append(r.failed, FailedNode{Descriptor: desc, Err: err, Class: class})
	r.mu.Unlock()
}

// merge adds the results from a completed verification into this accumulator.
func (r *verifyGraphReport) merge(other *VerifyGraphReport) {
	if other == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.verified = append(r.verified, other.Verified...)
	r.skipped = append(r.skipped, other.Skipped...)
	r.failed = append(r.failed, other.Failed...)
}

// edgeTracker records how the nodes of a graph are reached while it is
// verified: through the subject field of a referrer, through any other edge,
// or both. It is safe for concurrent use, and is shared by all the walks
// whose results are merged into one report.
type edgeTracker struct {
	mu        sync.Mutex
	bySubject set.Set[digest.Digest]
	byOther   set.Set[digest.Digest]
}

func newEdgeTracker() *edgeTracker {
	return &edgeTracker{
		bySubject: set.New[digest.Digest](),
		byOther:   set.New[digest.Digest](),
	}
}

// add records an edge to each of nodes. The first node whose digest is
// subject is reached through the subject link, and every other node, a
// second one with that digest included, through a normal edge. With an
// empty subject, as for the root, every node is reached normally.
func (t *edgeTracker) add(subject digest.Digest, nodes ...ocispec.Descriptor) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, node := range nodes {
		if subject != "" && node.Digest == subject {
			t.bySubject.Add(node.Digest)
			subject = ""
		} else {
			t.byOther.Add(node.Digest)
		}
	}
}

// viaSubjectOnly reports whether every edge recorded to dgst is a subject link.
func (t *edgeTracker) viaSubjectOnly(dgst digest.Digest) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bySubject.Contains(dgst) && !t.byOther.Contains(dgst)
}

// VerifyReport is the result of Verify. It embeds the VerifyGraphReport for
// the DAG rooted at Node.
type VerifyReport struct {
	// Node is the descriptor that ref resolved to.
	Node ocispec.Descriptor
	*VerifyGraphReport
}

// OK reports whether verification recorded any failures.
// It returns false for a nil report.
func (r *VerifyReport) OK() bool {
	return r != nil && r.VerifyGraphReport.OK()
}

// Verify resolves ref against src and verifies the content integrity of the
// rooted directed acyclic graph (DAG) identified by the resolved descriptor,
// such as an artifact and everything it references.
//
// Verify walks the whole graph and discards the content it reads rather than
// writing it anywhere; unlike Copy, a failure to verify one node does not stop
// the walk of the rest of the graph ("on error resume next"), so a caller can
// learn about every corrupt or missing node in one call.
//
// Inspect the returned VerifyReport, or call its OK method, to find out
// whether verification fully succeeded. If src implements [registry.ReferenceFetcher],
// the root manifest is read while resolving ref, so a corrupt or unreadable root
// is returned as an error with a nil report rather than recorded as a failed node.
//
// Returns the descriptor of the root node, plus a report, on completion. A
// non-nil error is only returned for failures that stop the walk itself, such
// as failing to resolve ref or a context cancellation; per-node verification
// failures are recorded in the report, not returned as an error. If the walk
// stops after ref was resolved, the report is still returned and describes
// the nodes processed up to that point; if ref cannot be resolved, the report
// is nil.
func Verify(ctx context.Context, src ReadOnlyTarget, ref string, opts VerifyOptions) (ocispec.Descriptor, *VerifyReport, error) {
	if src == nil {
		return ocispec.Descriptor{}, nil, newCopyError("Verify", CopyErrorOriginSource, ocispec.Descriptor{}, errors.New("nil source target"))
	}

	// use caching proxy on non-leaf nodes
	if opts.MaxMetadataBytes <= 0 {
		opts.MaxMetadataBytes = defaultCopyMaxMetadataBytes
	}
	proxy := cas.NewProxyWithLimit(src, cas.NewMemory(), opts.MaxMetadataBytes)
	root, err := resolveRoot(ctx, src, ref, proxy)
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}

	graphReport, err := verifyGraph(ctx, src, root, proxy, nil, nil, nil, opts.VerifyGraphOptions)

	// report holds whatever was verified before the walk stopped, so it
	// is returned along with the error.
	return root, &VerifyReport{Node: root, VerifyGraphReport: graphReport}, err
}

// VerifyGraph verifies the content integrity of a rooted directed acyclic
// graph (DAG), such as an artifact, in the source CAS. The root node (e.g. a
// manifest of the artifact) is identified by a descriptor.
//
// See the Verify documentation for the "on error resume next" behavior and
// how to interpret the returned report.
func VerifyGraph(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor, opts VerifyGraphOptions) (*VerifyGraphReport, error) {
	if src == nil {
		return nil, newCopyError("VerifyGraph", CopyErrorOriginSource, ocispec.Descriptor{}, errors.New("nil source target"))
	}

	return verifyGraph(ctx, src, root, nil, nil, nil, nil, opts)
}

// verifyGraph does the actual work of VerifyGraph, with specified caching,
// concurrency limiter, tracker and edge tracker, mirroring copyGraph's
// structure. proxy, limiter, tracker and edges may each be nil, in which case
// a fresh one is created; callers that already have a proxy warmed up by
// resolveRoot (i.e. Verify) pass it through so the root node it cached is not
// re-fetched.
func verifyGraph(ctx context.Context, src content.ReadOnlyStorage, root ocispec.Descriptor,
	proxy *cas.Proxy, limiter *semaphore.Weighted, tracker *status.Tracker, edges *edgeTracker, opts VerifyGraphOptions) (*VerifyGraphReport, error) {
	if proxy == nil {
		// use a caching proxy on non-leaf nodes, exactly as copyGraph does,
		// so that a manifest fetched to discover its successors is not
		// fetched a second time.
		if opts.MaxMetadataBytes <= 0 {
			opts.MaxMetadataBytes = defaultCopyMaxMetadataBytes
		}
		proxy = cas.NewProxyWithLimit(src, cas.NewMemory(), opts.MaxMetadataBytes)
	}
	if limiter == nil {
		if opts.Concurrency <= 0 {
			opts.Concurrency = defaultConcurrency
		}
		limiter = semaphore.NewWeighted(int64(opts.Concurrency))
	}
	if tracker == nil {
		tracker = status.NewTracker()
	}
	if edges == nil {
		edges = newEdgeTracker()
	}
	edges.add("", root)
	report := newVerifyGraphReport(edges)

	if opts.FindSuccessors == nil {
		opts.FindSuccessors = content.Successors
	}

	var fn syncutil.GoFunc[ocispec.Descriptor]
	fn = func(ctx context.Context, region *syncutil.LimitedRegion, desc ocispec.Descriptor) (err error) {
		// skip the descriptor if another goroutine is working on it
		done, committed := tracker.TryCommit(desc)
		if !committed {
			return nil
		}
		defer func() {
			if err == nil {
				close(done)
			}
		}()

		// Skip content already verified by a previous call sharing this
		// VerifiedSet. This only applies to leaf nodes (blobs): a manifest
		// must still be fetched and parsed on every call regardless of
		// whether its own bytes were verified before, since that is the
		// only way to discover which children to verify this time, and a
		// manifest is metadata-sized (bounded by MaxMetadataBytes) so
		// re-reading it is cheap.
		isManifest := descriptor.IsManifest(desc)
		if !isManifest && opts.KnownVerified != nil && opts.KnownVerified.Contains(desc) {
			if opts.OnVerifySkipped != nil {
				if err := opts.OnVerifySkipped(ctx, desc); err != nil {
					return err
				}
			}
			report.addSkipped(desc)
			return nil
		}

		if opts.PreVerify != nil {
			if err := opts.PreVerify(ctx, desc); err != nil {
				if errors.Is(err, SkipNode) {
					report.addSkipped(desc)
					return nil
				}
				return err
			}
		}

		successors, verifyErr := opts.FindSuccessors(ctx, proxy, desc)
		if verifyErr != nil {
			verifyErr = fmt.Errorf("failed to read %s: %w", desc.Digest, verifyErr)
		} else if len(successors) == 0 {
			// An empty index may already be cached by FindSuccessors.
			// FetchCached streams uncached leaves without adding them to the cache.
			if err := content.Verify(ctx, content.FetcherFunc(proxy.FetchCached), desc); err != nil {
				verifyErr = fmt.Errorf("failed to read %s: %w", desc.Digest, err)
			}
		}

		if verifyErr == nil && isManifest && opts.ValidateManifestShape {
			if err := validateManifestShape(ctx, proxy, desc); err != nil {
				verifyErr = fmt.Errorf("failed to validate %s: %w", desc.Digest, err)
			}
		}

		var class FailureClass
		if verifyErr != nil {
			if desc.Digest.Validate() != nil || desc.Size < 0 {
				class = FailureInvalid
			} else {
				class = classifyFailure(verifyErr)
			}
		} else {
			successors = removeForeignLayers(successors)
			for _, successor := range successors {
				if err := validateSuccessor(successor); err != nil {
					class = FailureInvalid
					verifyErr = fmt.Errorf("invalid successor descriptor: successor media type: %s; successor size: %d; successor digest: %s: %w",
						successor.MediaType, successor.Size, successor.Digest, err)
					break
				}
			}
		}

		// A cancelled or expired context is not a verification result:
		// stop the walk immediately.
		if verifyErr != nil && ctx.Err() != nil {
			return ctx.Err()
		}

		// record the outcome before PostVerify, so that a PostVerify error
		// aborting the walk does not lose the node from the report.
		if verifyErr != nil {
			report.addFailed(desc, verifyErr, class)
		} else {
			report.addVerified(desc)
			if opts.KnownVerified != nil {
				opts.KnownVerified.Add(desc)
			}
		}

		if opts.PostVerify != nil {
			if err := opts.PostVerify(ctx, desc, verifyErr); err != nil {
				return err
			}
		}

		if verifyErr != nil {
			// on error resume next: this sub-DAG cannot be reliably
			// discovered further, since desc itself failed to read or
			// verify, but the walk continues for the rest of the graph.
			return nil
		}

		if len(successors) == 0 {
			return nil
		}

		// record the edges before dispatching, so that an edge to a node that
		// another edge reached first still counts.
		edges.add(subjectOf(ctx, proxy, desc), successors...)

		// process successors and wait for them to complete
		region.End()
		if err := syncutil.Go(ctx, limiter, fn, successors...); err != nil {
			return err
		}
		for _, node := range successors {
			done, committed := tracker.TryCommit(node)
			if committed {
				return fmt.Errorf("%s: %s: successor not committed", desc.Digest, node.Digest)
			}
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return region.Start()
	}

	if err := syncutil.Go(ctx, limiter, fn, root); err != nil {
		return report.report(false), newCopyError("VerifyGraph", CopyErrorOriginSource, root, err)
	}
	return report.report(true), nil
}

// subjectOf returns the digest of the subject of the manifest identified by
// desc, or an empty digest if it has none or also refers to it as its config,
// a layer, a manifest or a blob. Only the manifest types whose subject
// [content.Successors] follows are read. The subject only refines the report,
// so if the manifest cannot be read, every edge counts as a normal one.
func subjectOf(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) digest.Digest {
	switch desc.MediaType {
	case ocispec.MediaTypeImageManifest, ocispec.MediaTypeImageIndex, spec.MediaTypeArtifactManifest:
		var manifest struct {
			Subject   *ocispec.Descriptor  `json:"subject"`
			Config    *ocispec.Descriptor  `json:"config"`
			Layers    []ocispec.Descriptor `json:"layers"`
			Manifests []ocispec.Descriptor `json:"manifests"`
			Blobs     []ocispec.Descriptor `json:"blobs"`
		}
		body, err := content.FetchAll(ctx, fetcher, desc)
		if err != nil || json.Unmarshal(body, &manifest) != nil || manifest.Subject == nil {
			return ""
		}
		// a subject that is also a normal reference of the manifest is reached
		// normally, whether or not FindSuccessors returns the subject edge.
		refs := append(append(manifest.Layers, manifest.Manifests...), manifest.Blobs...)
		if manifest.Config != nil {
			refs = append(refs, *manifest.Config)
		}
		for _, ref := range refs {
			if ref.Digest == manifest.Subject.Digest {
				return ""
			}
		}
		return manifest.Subject.Digest
	}
	return ""
}

// manifestShape holds the fields that tell an image manifest from an index.
// The fields are kept raw since only their presence matters.
type manifestShape struct {
	MediaType string          `json:"mediaType"`
	Manifests json.RawMessage `json:"manifests"`
	Config    json.RawMessage `json:"config"`
	Layers    json.RawMessage `json:"layers"`
	Blobs     json.RawMessage `json:"blobs"`
}

// validateManifestShape checks that the body of the manifest identified by
// desc agrees with desc. The mediaType field of a manifest is optional, so
// when it is absent the shape of the body decides: an index has manifests,
// while an image manifest has a config, layers or blobs.
func validateManifestShape(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) error {
	body, err := content.FetchAll(ctx, fetcher, desc)
	if err != nil {
		return err
	}
	var shape manifestShape
	if err := json.Unmarshal(body, &shape); err != nil {
		return fmt.Errorf("%w: %w", ErrManifestShape, err)
	}
	if shape.MediaType != "" && shape.MediaType != desc.MediaType {
		return fmt.Errorf("%w: body media type is %s, but it is described as %s", ErrManifestShape, shape.MediaType, desc.MediaType)
	}

	hasIndexShape := shape.Manifests != nil
	hasImageShape := shape.Config != nil || shape.Layers != nil || shape.Blobs != nil
	switch desc.MediaType {
	case ocispec.MediaTypeImageIndex, docker.MediaTypeManifestList:
		if !hasIndexShape || hasImageShape {
			return fmt.Errorf("%w: described as %s, but the body is not an index", ErrManifestShape, desc.MediaType)
		}
	default:
		if hasIndexShape || (!hasImageShape && shape.MediaType == "") {
			return fmt.Errorf("%w: described as %s, but the body is not a manifest", ErrManifestShape, desc.MediaType)
		}
	}
	return nil
}
