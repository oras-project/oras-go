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
	"errors"
	"fmt"
	"slices"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/internal/cas"
	"github.com/oras-project/oras-go/v3/internal/status"
	"github.com/oras-project/oras-go/v3/internal/syncutil"
	"golang.org/x/sync/semaphore"
)

// DefaultExtendedVerifyOptions provides the default ExtendedVerifyOptions.
// It is the zero value, provided for convenience. Do not modify it: the
// change would apply to every caller in the process that passes it.
var DefaultExtendedVerifyOptions ExtendedVerifyOptions = ExtendedVerifyOptions{
	ExtendedVerifyGraphOptions: DefaultExtendedVerifyGraphOptions,
}

// ExtendedVerifyOptions contains parameters for [oras.ExtendedVerify].
type ExtendedVerifyOptions struct {
	ExtendedVerifyGraphOptions
}

// DefaultExtendedVerifyGraphOptions provides the default ExtendedVerifyGraphOptions.
// It is the zero value, provided for convenience. Do not modify it: the
// change would apply to every caller in the process that passes it.
var DefaultExtendedVerifyGraphOptions ExtendedVerifyGraphOptions = ExtendedVerifyGraphOptions{
	VerifyGraphOptions: DefaultVerifyGraphOptions,
}

// ExtendedVerifyGraphOptions contains parameters for [oras.ExtendedVerifyGraph]
// and [oras.ExtendedVerifyGraphNodes].
type ExtendedVerifyGraphOptions struct {
	VerifyGraphOptions
	// Depth limits the maximum depth of the directed acyclic graph (DAG) that
	// will be extended-verified.
	// If Depth is not specified, or the specified value is less than or
	// equal to 0, the depth limit will be considered as infinity.
	// When several start nodes are given, the depth is measured from the
	// nearest start node.
	Depth int
	// MaxNodes limits the number of distinct nodes discovered while looking
	// for the roots: the start nodes plus every predecessor that
	// FindPredecessors returns. The nodes reached by walking down from a root
	// are not counted.
	// If MaxNodes is not specified, or the specified value is less than or
	// equal to 0, the number of nodes is not limited.
	// If discovering another node would exceed MaxNodes, discovery stops and
	// the nodes found so far are verified. The partial report is then
	// returned along with a [CopyError] wrapping [ErrMaxNodesExceeded], unless
	// verifying stops with an error of its own, which is returned instead.
	// A graph of exactly MaxNodes nodes is verified without error.
	// If the start nodes alone exceed MaxNodes, no predecessor is looked up:
	// only the start nodes are verified, and the error is returned the same
	// way.
	MaxNodes int
	// FindPredecessors finds the predecessors of the current node.
	// It may be called concurrently, so it must be safe for concurrent use.
	// If FindPredecessors is nil, src.Predecessors will be adapted and used.
	FindPredecessors func(ctx context.Context, src content.ReadOnlyGraphStorage, desc ocispec.Descriptor) ([]ocispec.Descriptor, error)
	// OnPredecessorRejected is called when a predecessor returned for node
	// does not reference node among its successors and is dropped from the
	// verification traversal. If nil, such predecessors are dropped silently.
	// It may be called concurrently, so it must be safe for concurrent use.
	// Returning a non-nil error aborts the walk.
	OnPredecessorRejected func(ctx context.Context, node, predecessor ocispec.Descriptor, reason error) error
}

// ExtendedVerify verifies the directed acyclic graph (DAG) that are reachable from
// the given tagged node from the source GraphTarget.
// In other words, it verifies a tagged artifact along with its referrers or
// other predecessor manifests referencing it.
//
// See [Verify] for the "on error resume next" behavior. If the walk stops
// after ref was resolved, the partial report is returned along with the error.
func ExtendedVerify(ctx context.Context, src ReadOnlyGraphTarget, ref string, opts ExtendedVerifyOptions) (ocispec.Descriptor, *VerifyReport, error) {
	if src == nil {
		return ocispec.Descriptor{}, nil, newCopyError("ExtendedVerify", CopyErrorOriginSource, ocispec.Descriptor{}, errors.New("nil source target"))
	}

	node, err := src.Resolve(ctx, ref)
	if err != nil {
		return ocispec.Descriptor{}, nil, newCopyError("Resolve", CopyErrorOriginSource, ocispec.Descriptor{}, err)
	}

	graphReport, err := ExtendedVerifyGraph(ctx, src, node, opts.ExtendedVerifyGraphOptions)
	if err != nil && graphReport == nil {
		return node, nil, err
	}

	return node, &VerifyReport{Node: node, VerifyGraphReport: graphReport}, err
}

// ExtendedVerifyGraph verifies the directed acyclic graph (DAG) that are reachable
// from the given node from the source GraphStorage.
// In other words, it verifies an artifact along with its referrers or other
// predecessor manifests referencing it.
// The node (e.g. a manifest of the artifact) is identified by a descriptor.
//
// To extended-verify from several nodes in one call, use
// [ExtendedVerifyGraphNodes].
func ExtendedVerifyGraph(ctx context.Context, src content.ReadOnlyGraphStorage, node ocispec.Descriptor, opts ExtendedVerifyGraphOptions) (*VerifyGraphReport, error) {
	return extendedVerifyGraph(ctx, "ExtendedVerifyGraph", src, []ocispec.Descriptor{node}, opts)
}

// ExtendedVerifyGraphNodes verifies the directed acyclic graph (DAG) that are
// reachable from any of the given nodes from the source GraphStorage. It
// behaves like [ExtendedVerifyGraph] started from several nodes at once: the
// nodes share one traversal, one concurrency limit, one metadata cache and
// one content status tracker, and the results are merged into a single
// report.
//
// Every start node is at depth 0. If opts.Depth is set, the depth of any other
// node is measured from the nearest start node.
// Duplicate start nodes are visited once, and a start node that is also a
// predecessor of another start node is visited once as well.
//
// It returns an error if nodes is empty.
func ExtendedVerifyGraphNodes(ctx context.Context, src content.ReadOnlyGraphStorage, nodes []ocispec.Descriptor, opts ExtendedVerifyGraphOptions) (*VerifyGraphReport, error) {
	return extendedVerifyGraph(ctx, "ExtendedVerifyGraphNodes", src, nodes, opts)
}

// extendedVerifyGraph implements [ExtendedVerifyGraph] and
// [ExtendedVerifyGraphNodes]. op names the public function in errors.
func extendedVerifyGraph(ctx context.Context, op string, src content.ReadOnlyGraphStorage, nodes []ocispec.Descriptor, opts ExtendedVerifyGraphOptions) (*VerifyGraphReport, error) {
	if src == nil {
		return nil, newCopyError(op, CopyErrorOriginSource, ocispec.Descriptor{}, errors.New("nil source target"))
	}

	// if Concurrency is not set or invalid, use the default concurrency
	if opts.Concurrency <= 0 {
		opts.Concurrency = defaultConcurrency
	}
	limiter := semaphore.NewWeighted(int64(opts.Concurrency))

	// use caching proxy on non-leaf nodes before finding roots so predecessor
	// manifests read to confirm edges are cached for verification.
	if opts.MaxMetadataBytes <= 0 {
		opts.MaxMetadataBytes = defaultCopyMaxMetadataBytes
	}
	proxy := cas.NewProxyWithLimit(src, cas.NewMemory(), opts.MaxMetadataBytes)

	confirmPredecessor := func(ctx context.Context, node, predecessor ocispec.Descriptor) (bool, error) {
		// Check every edge, not opts.FindSuccessors: callers use it to prune
		// the walk (e.g. drop subject) and it may have side effects.
		successors, err := content.Successors(ctx, proxy, predecessor)
		if err != nil {
			// Keep predecessors that cannot be fetched or parsed so verifyGraph
			// visits them and reports their failure in Failed.
			return true, nil
		}
		if slices.ContainsFunc(successors, func(s ocispec.Descriptor) bool { return s.Digest == node.Digest }) {
			return true, nil
		}
		if opts.OnPredecessorRejected != nil {
			reason := fmt.Errorf("predecessor %s does not reference %s", predecessor.Digest, node.Digest)
			if err := opts.OnPredecessorRejected(ctx, node, predecessor, reason); err != nil {
				return false, callbackError{err: err}
			}
		}
		return false, nil
	}

	roots, truncated, err := findRoots(ctx, op, src, nodes, findRootsOptions{
		Depth:              opts.Depth,
		MaxNodes:           opts.MaxNodes,
		FindPredecessors:   opts.FindPredecessors,
		ConfirmPredecessor: confirmPredecessor,
	}, limiter)
	if err != nil {
		var cbErr callbackError
		if errors.As(err, &cbErr) {
			return newVerifyGraphReport(nil).report(false), cbErr.err
		}
		return nil, err
	}

	// track content status
	tracker := status.NewTracker()

	// track how nodes are reached, across all the roots. The start nodes were
	// asked for, so they are never reached only through a subject.
	edges := newEdgeTracker()
	edges.add("", nodes...)

	// verify the sub-DAGs rooted by the root nodes
	report := newVerifyGraphReport(edges)

	err = syncutil.Go(ctx, limiter, func(
		ctx context.Context,
		region *syncutil.LimitedRegion,
		root ocispec.Descriptor,
	) error {
		// As a root can be a predecessor of other roots, release the limit
		// here for dispatching, to avoid deadlocks where predecessor roots
		// are handled first and are waiting for their successors to complete.
		region.End()

		subReport, err := verifyGraph(
			ctx,
			src,
			root,
			proxy,
			limiter,
			tracker,
			edges,
			opts.VerifyGraphOptions,
		)
		// merge before checking err: on a walk failure subReport still
		// holds the nodes processed so far.
		report.merge(subReport)

		if err != nil {
			return err
		}

		return region.Start()
	}, roots...)

	if err != nil {
		return report.report(false), err
	}
	if truncated {
		return report.report(false), newCopyError(op, CopyErrorOriginSource, ocispec.Descriptor{}, ErrMaxNodesExceeded)
	}

	return report.report(true), nil
}
