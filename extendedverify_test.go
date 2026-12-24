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

package oras_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/internal/spec"
)

func TestExtendedVerify_FullVerify(t *testing.T) {
	g := newReferrerGraph(t)
	src := g.push()

	manifest := g.descs[3]
	ref := "foobar"
	ctx := context.Background()
	if err := src.Tag(ctx, manifest, ref); err != nil {
		t.Fatal("fail to tag root node", err)
	}

	// test extended verify with the zero options
	gotDesc, report, err := oras.ExtendedVerify(ctx, src, ref, oras.ExtendedVerifyOptions{})
	if err != nil {
		t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, manifest) {
		t.Errorf("ExtendedVerify() = %v, want %v", gotDesc, manifest)
	}
	if report == nil {
		t.Fatal("ExtendedVerify() report = nil, want non-nil")
	}
	if !reflect.DeepEqual(report.Node, manifest) {
		t.Errorf("report.Node = %v, want %v", report.Node, manifest)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	// the referrers of the tagged node are verified too
	checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 9))
	checkDescriptors(t, "report.Skipped", report.Skipped, g.descs, nil)
	checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, nil)

	// test extended verify with the default options
	gotDesc, report, err = oras.ExtendedVerify(ctx, src, ref, oras.DefaultExtendedVerifyOptions)
	if err != nil {
		t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, manifest) {
		t.Errorf("ExtendedVerify() = %v, want %v", gotDesc, manifest)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 9))
}

// failedDescriptors extracts the descriptors of the failed nodes.
func failedDescriptors(failed []oras.FailedNode) []ocispec.Descriptor {
	var descs []ocispec.Descriptor
	for _, f := range failed {
		descs = append(descs, f.Descriptor)
	}
	return descs
}

func TestExtendedVerify_NotFound(t *testing.T) {
	src := memory.New()

	ref := "foobar"
	ctx := context.Background()
	_, report, err := oras.ExtendedVerify(ctx, src, ref, oras.ExtendedVerifyOptions{})
	if !errors.Is(err, errdef.ErrNotFound) {
		t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, errdef.ErrNotFound)
	}
	if report != nil {
		t.Errorf("ExtendedVerify() report = %v, want nil", report)
	}
}

func TestExtendedVerify_ResumeAfterCorruption(t *testing.T) {
	g := newReferrerGraph(t)
	src := g.push()

	manifest := g.descs[3]
	ref := "foobar"
	ctx := context.Background()
	if err := src.Tag(ctx, manifest, ref); err != nil {
		t.Fatal("fail to tag root node", err)
	}

	corruptTarget := &graphTarget{ReadOnlyGraphTarget: src, digest: g.descs[8].Digest}
	gotDesc, report, err := oras.ExtendedVerify(ctx, corruptTarget, ref, oras.DefaultExtendedVerifyOptions)
	if err != nil {
		t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, false)
	}
	if !reflect.DeepEqual(gotDesc, manifest) {
		t.Errorf("ExtendedVerify() = %v, want %v", gotDesc, manifest)
	}
	if report.OK() {
		t.Fatal("report.OK() = true, want false")
	}
	checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, []int{8})
	if len(report.Failed) == 1 && report.Failed[0].Class != oras.FailureCorrupt {
		t.Errorf("report.Failed[0].Class = %v, want %v", report.Failed[0].Class, oras.FailureCorrupt)
	}
	// on error resume next: everything else is still verified
	checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2, 3, 4, 5, 6, 7, 9})
}

func TestExtendedVerify_CopyError(t *testing.T) {
	ctx := context.Background()

	t.Run("src target is nil", func(t *testing.T) {
		_, report, err := oras.ExtendedVerify(ctx, nil, "", oras.DefaultExtendedVerifyOptions)
		if err == nil {
			t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, true)
		}
		if report != nil {
			t.Errorf("ExtendedVerify() report = %v, want nil", report)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("ExtendedVerify() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if want := "ExtendedVerify"; copyErr.Op != want {
			t.Errorf("CopyError op = %v, want %v", copyErr.Op, want)
		}
	})

	t.Run("resolve error", func(t *testing.T) {
		src := &unresolvableGraphTarget{ReadOnlyGraphTarget: memory.New()}
		_, report, err := oras.ExtendedVerify(ctx, src, "latest", oras.DefaultExtendedVerifyOptions)
		if err == nil {
			t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, true)
		}
		if report != nil {
			t.Errorf("ExtendedVerify() report = %v, want nil", report)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("ExtendedVerify() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if want := "Resolve"; copyErr.Op != want {
			t.Errorf("CopyError op = %v, want %v", copyErr.Op, want)
		}
		if !errors.Is(copyErr.Err, errExtendedVerifyResolve) {
			t.Errorf("ExtendedVerify() error = %v, wantErr %v", copyErr.Err, errExtendedVerifyResolve)
		}
	})

	t.Run("find predecessors error", func(t *testing.T) {
		g := newReferrerGraph(t)
		src := g.push()
		ref := "foobar"
		if err := src.Tag(ctx, g.descs[3], ref); err != nil {
			t.Fatal("fail to tag root node", err)
		}

		wantErr := errors.New("find predecessors error")
		opts := oras.ExtendedVerifyOptions{
			ExtendedVerifyGraphOptions: oras.ExtendedVerifyGraphOptions{
				FindPredecessors: func(context.Context, content.ReadOnlyGraphStorage, ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					return nil, wantErr
				},
			},
		}
		gotDesc, report, err := oras.ExtendedVerify(ctx, src, ref, opts)
		if !errors.Is(err, wantErr) {
			t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, wantErr)
		}
		// the resolved node is still returned, but there is no report
		if !reflect.DeepEqual(gotDesc, g.descs[3]) {
			t.Errorf("ExtendedVerify() = %v, want %v", gotDesc, g.descs[3])
		}
		if report != nil {
			t.Errorf("ExtendedVerify() report = %v, want nil", report)
		}
	})

	t.Run("max nodes exceeded", func(t *testing.T) {
		g := newReferrerGraph(t)
		src := g.push()
		ref := "foobar"
		if err := src.Tag(ctx, g.descs[3], ref); err != nil {
			t.Fatal("fail to tag root node", err)
		}

		opts := oras.ExtendedVerifyOptions{
			ExtendedVerifyGraphOptions: oras.ExtendedVerifyGraphOptions{MaxNodes: 1},
		}
		gotDesc, report, err := oras.ExtendedVerify(ctx, src, ref, opts)
		if report == nil {
			t.Fatalf("ExtendedVerify() report = nil, want the partial report; error = %v", err)
		}
		// the error is raised by the ExtendedVerifyGraph call inside
		checkMaxNodesExceeded(t, "ExtendedVerifyGraph", report.VerifyGraphReport, err)
		if !reflect.DeepEqual(gotDesc, g.descs[3]) {
			t.Errorf("ExtendedVerify() = %v, want %v", gotDesc, g.descs[3])
		}
		if !reflect.DeepEqual(report.Node, g.descs[3]) {
			t.Errorf("report.Node = %v, want %v", report.Node, g.descs[3])
		}
		// the referrers descs[5] and descs[9] are not discovered
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 3))
	})

	t.Run("walk aborted by PostVerify", func(t *testing.T) {
		g := newReferrerGraph(t)
		src := g.push()
		ref := "foobar"
		if err := src.Tag(ctx, g.descs[3], ref); err != nil {
			t.Fatal("fail to tag root node", err)
		}

		wantErr := errors.New("PostVerify error")
		opts := oras.ExtendedVerifyOptions{
			ExtendedVerifyGraphOptions: oras.ExtendedVerifyGraphOptions{
				VerifyGraphOptions: oras.VerifyGraphOptions{
					PostVerify: func(context.Context, ocispec.Descriptor, error) error {
						return wantErr
					},
				},
			},
		}
		gotDesc, report, err := oras.ExtendedVerify(ctx, src, ref, opts)
		if !errors.Is(err, wantErr) {
			t.Fatalf("ExtendedVerify() error = %v, wantErr %v", err, wantErr)
		}
		if !reflect.DeepEqual(gotDesc, g.descs[3]) {
			t.Errorf("ExtendedVerify() = %v, want %v", gotDesc, g.descs[3])
		}
		if report == nil {
			t.Fatal("ExtendedVerify() report = nil, want the partial report")
		}
		if !reflect.DeepEqual(report.Node, g.descs[3]) {
			t.Errorf("report.Node = %v, want %v", report.Node, g.descs[3])
		}
	})
}

func TestExtendedVerifyGraph_FullVerify(t *testing.T) {
	g := newReferrerGraph(t)
	src := g.push()

	ctx := context.Background()

	// test extended verify by descs[3], a node in the middle of the DAG
	report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[3], oras.ExtendedVerifyGraphOptions{})
	if err != nil {
		t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	// graphs rooted by descs[7] and descs[9] should be verified
	checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 9))
	checkDescriptors(t, "report.Skipped", report.Skipped, g.descs, nil)
	checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, nil)

	// test extended verify by descs[7], which is already a root and thus
	// verifies its own sub-DAG (subjects included) only
	report, err = oras.ExtendedVerifyGraph(ctx, src, g.descs[7], oras.DefaultExtendedVerifyGraphOptions)
	if err != nil {
		t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 7))
}

func TestExtendedVerifyGraph_WithDepthOption(t *testing.T) {
	g := newDepthGraph(t)
	src := g.push()
	ctx := context.Background()

	tests := []struct {
		name         string
		depth        int
		wantVerified []int
	}{
		{
			name:         "default depth 0",
			depth:        0,
			wantVerified: makeRange(0, 11), // graphs rooted by descs[5] and descs[11]
		},
		{
			name:         "depth 1",
			depth:        1,
			wantVerified: makeRange(0, 5), // graphs rooted by descs[3] and descs[5]
		},
		{
			name:         "depth 2",
			depth:        2,
			wantVerified: makeRange(0, 11), // graphs rooted by descs[5] and descs[11]
		},
		{
			name:         "negative depth",
			depth:        -1,
			wantVerified: makeRange(0, 11),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := oras.ExtendedVerifyGraphOptions{Depth: tt.depth}
			report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[0], opts)
			if err != nil {
				t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
			}
			if !report.OK() {
				t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
			}
			checkDescriptors(t, "report.Verified", report.Verified, g.descs, tt.wantVerified)
		})
	}
}

// checkMaxNodesExceeded checks that err is a CopyError of op wrapping
// ErrMaxNodesExceeded, returned along with the partial report.
func checkMaxNodesExceeded(t *testing.T, op string, report *oras.VerifyGraphReport, err error) {
	t.Helper()
	if !errors.Is(err, oras.ErrMaxNodesExceeded) {
		t.Fatalf("%s() error = %v, wantErr %v", op, err, oras.ErrMaxNodesExceeded)
	}
	var copyErr *oras.CopyError
	if !errors.As(err, &copyErr) {
		t.Fatalf("%s() error is not a CopyError: %v", op, err)
	}
	if copyErr.Op != op {
		t.Errorf("CopyError op = %v, want %v", copyErr.Op, op)
	}
	if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
		t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
	}
	if report == nil {
		t.Fatalf("%s() report = nil, want the partial report", op)
	}
}

// countingFindPredecessors returns a FindPredecessors that counts its calls
// in calls.
func countingFindPredecessors(calls *int64) func(context.Context, content.ReadOnlyGraphStorage, ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	return func(ctx context.Context, src content.ReadOnlyGraphStorage, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		atomic.AddInt64(calls, 1)
		return src.Predecessors(ctx, desc)
	}
}

func TestExtendedVerifyGraph_WithMaxNodesOption(t *testing.T) {
	ctx := context.Background()
	// subject has 5 referrers, so 6 nodes are discovered without a limit.
	g := newMultiStartGraph(t)
	subject := g.manifest("subject", nil)
	referrers := make([]ocispec.Descriptor, 5)
	for i := range referrers {
		referrers[i] = g.manifest(fmt.Sprintf("referrer-%d", i), &subject)
	}

	tests := []struct {
		name     string
		maxNodes int
		wantErr  bool
		// the store lists the referrers in no fixed order, so only the
		// number of verified referrers is checked
		wantReferrers int
		wantCalls     int64
	}{
		{name: "default 0 is unlimited", maxNodes: 0, wantReferrers: 5, wantCalls: 6},
		{name: "negative is unlimited", maxNodes: -1, wantReferrers: 5, wantCalls: 6},
		{name: "above the limit", maxNodes: 7, wantReferrers: 5, wantCalls: 6},
		{name: "exactly at the limit", maxNodes: 6, wantReferrers: 5, wantCalls: 6},
		{name: "one over the limit", maxNodes: 5, wantErr: true, wantReferrers: 4, wantCalls: 1},
		{name: "start node only", maxNodes: 1, wantErr: true, wantReferrers: 0, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int64
			opts := oras.ExtendedVerifyGraphOptions{
				MaxNodes:         tt.maxNodes,
				FindPredecessors: countingFindPredecessors(&calls),
			}
			report, err := oras.ExtendedVerifyGraph(ctx, g.store, subject, opts)
			if tt.wantErr {
				checkMaxNodesExceeded(t, "ExtendedVerifyGraph", report, err)
			} else if err != nil {
				t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
			}
			checkVerifiedNodes(t, report, []ocispec.Descriptor{subject}, nil)
			verified := make(map[digest.Digest]bool, len(report.Verified))
			for _, desc := range report.Verified {
				verified[desc.Digest] = true
			}
			var gotReferrers int
			for _, r := range referrers {
				if verified[r.Digest] {
					gotReferrers++
				}
			}
			if gotReferrers != tt.wantReferrers {
				t.Errorf("verified %d referrers, want %d", gotReferrers, tt.wantReferrers)
			}
			// discovery stops once the limit is reached
			if got := atomic.LoadInt64(&calls); got != tt.wantCalls {
				t.Errorf("count(FindPredecessors()) = %v, want %v", got, tt.wantCalls)
			}
		})
	}

	t.Run("walk error takes precedence", func(t *testing.T) {
		wantErr := errors.New("PostVerify error")
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				PostVerify: func(context.Context, ocispec.Descriptor, error) error {
					return wantErr
				},
			},
			MaxNodes: 1,
		}
		report, err := oras.ExtendedVerifyGraph(ctx, g.store, subject, opts)
		if !errors.Is(err, wantErr) {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, wantErr)
		}
		if errors.Is(err, oras.ErrMaxNodesExceeded) {
			t.Errorf("ExtendedVerifyGraph() error = %v, want it not to wrap %v", err, oras.ErrMaxNodesExceeded)
		}
		if report == nil {
			t.Error("ExtendedVerifyGraph() report = nil, want the partial report")
		}
	})
}

func TestExtendedVerifyGraph_WithMaxNodesAndDepthOptions(t *testing.T) {
	ctx := context.Background()
	g := newMultiStartGraph(t)
	// c[i+1] is a referrer of c[i]
	c := g.chain("c", 6)

	tests := []struct {
		name     string
		depth    int
		maxNodes int
		wantErr  bool
		// c[:wantVerified] are verified, the rest are not
		wantVerified int
	}{
		{name: "depth reached at the node limit", depth: 2, maxNodes: 3, wantVerified: 3},
		{name: "depth reached below the node limit", depth: 3, maxNodes: 10, wantVerified: 4},
		{name: "node limit reached first", depth: 3, maxNodes: 2, wantErr: true, wantVerified: 2},
		{name: "node limit without depth", depth: 0, maxNodes: 4, wantErr: true, wantVerified: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := oras.ExtendedVerifyGraphOptions{Depth: tt.depth, MaxNodes: tt.maxNodes}
			report, err := oras.ExtendedVerifyGraph(ctx, g.store, c[0], opts)
			if tt.wantErr {
				checkMaxNodesExceeded(t, "ExtendedVerifyGraph", report, err)
			} else if err != nil {
				t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
			}
			checkVerifiedNodes(t, report, c[:tt.wantVerified], c[tt.wantVerified:])
		})
	}
}

func TestExtendedVerifyGraphNodes_WithMaxNodesOption(t *testing.T) {
	ctx := context.Background()
	g := newMultiStartGraph(t)
	a := g.manifest("a", nil)
	referrerOfA := g.manifest("referrer-of-a", &a)
	b := g.manifest("b", nil)
	referrerOfB := g.manifest("referrer-of-b", &b)
	c := g.manifest("c", nil)
	d := g.manifest("d", nil)
	e := g.manifest("e", nil)
	f := g.manifest("f", nil)
	shared := g.index("shared", e, f)

	tests := []struct {
		name      string
		nodes     []ocispec.Descriptor
		maxNodes  int
		wantErr   bool
		want      []ocispec.Descriptor
		unwanted  []ocispec.Descriptor
		wantCalls int64
	}{
		{
			name:      "within the limit",
			nodes:     []ocispec.Descriptor{a, b},
			maxNodes:  4,
			want:      []ocispec.Descriptor{a, referrerOfA, b, referrerOfB},
			wantCalls: 4,
		},
		{
			name:      "duplicate start nodes are counted once",
			nodes:     []ocispec.Descriptor{a, a, b},
			maxNodes:  4,
			want:      []ocispec.Descriptor{a, referrerOfA, b, referrerOfB},
			wantCalls: 4,
		},
		{
			// shared is found from e first, then skipped as visited from f
			name:      "shared predecessor is counted once",
			nodes:     []ocispec.Descriptor{e, f},
			maxNodes:  3,
			want:      []ocispec.Descriptor{e, f, shared},
			wantCalls: 3,
		},
		{
			// the predecessors are merged in the order of the start nodes,
			// so the referrer of a is found first
			name:      "limit reached between start nodes",
			nodes:     []ocispec.Descriptor{a, b},
			maxNodes:  3,
			wantErr:   true,
			want:      []ocispec.Descriptor{a, referrerOfA, b},
			unwanted:  []ocispec.Descriptor{referrerOfB},
			wantCalls: 2,
		},
		{
			name:      "start nodes alone over the limit",
			nodes:     []ocispec.Descriptor{a, b, c},
			maxNodes:  2,
			wantErr:   true,
			want:      []ocispec.Descriptor{a, b, c},
			unwanted:  []ocispec.Descriptor{referrerOfA, referrerOfB},
			wantCalls: 0,
		},
		{
			name:      "start nodes without predecessors over the limit",
			nodes:     []ocispec.Descriptor{c, d},
			maxNodes:  1,
			wantErr:   true,
			want:      []ocispec.Descriptor{c, d},
			wantCalls: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int64
			opts := oras.ExtendedVerifyGraphOptions{
				MaxNodes:         tt.maxNodes,
				FindPredecessors: countingFindPredecessors(&calls),
			}
			report, err := oras.ExtendedVerifyGraphNodes(ctx, g.store, tt.nodes, opts)
			if tt.wantErr {
				checkMaxNodesExceeded(t, "ExtendedVerifyGraphNodes", report, err)
			} else if err != nil {
				t.Fatalf("ExtendedVerifyGraphNodes() error = %v, wantErr %v", err, false)
			}
			checkVerifiedNodes(t, report, tt.want, tt.unwanted)
			if got := atomic.LoadInt64(&calls); got != tt.wantCalls {
				t.Errorf("count(FindPredecessors()) = %v, want %v", got, tt.wantCalls)
			}
		})
	}
}

func TestExtendedVerifyGraph_WithFindPredecessorsOption(t *testing.T) {
	// generate test content
	g := &extendedVerifyGraph{t: t}
	g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config_1")) // Blob 0
	g.appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))       // Blob 1
	g.appendBlob(ocispec.MediaTypeImageLayer, []byte("bar"))       // Blob 2
	g.generateManifest(nil, g.descs[0], g.descs[1:3]...)           // Blob 3
	g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig_1"))     // Blob 4
	g.generateArtifactManifest(g.descs[3], g.descs[4])             // Blob 5 (root)
	g.appendBlob(ocispec.MediaTypeImageLayer, []byte("baz"))       // Blob 6
	g.generateArtifactManifest(g.descs[3], g.descs[6])             // Blob 7 (root)
	g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config_2")) // Blob 8
	g.appendBlob(ocispec.MediaTypeImageLayer, []byte("hello"))     // Blob 9
	g.generateManifest(nil, g.descs[8], g.descs[9])                // Blob 10
	g.generateIndex(g.descs[3], g.descs[10])                       // Blob 11 (root)
	src := g.push()
	ctx := context.Background()

	// test extended verify by descs[3] with media type filter
	var findPredecessorsCalls int64
	opts := oras.ExtendedVerifyGraphOptions{
		FindPredecessors: func(ctx context.Context, src content.ReadOnlyGraphStorage, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			atomic.AddInt64(&findPredecessorsCalls, 1)
			predecessors, err := src.Predecessors(ctx, desc)
			if err != nil {
				return nil, err
			}
			var filtered []ocispec.Descriptor
			for _, p := range predecessors {
				// filter media type
				switch p.MediaType {
				case spec.MediaTypeArtifactManifest:
					filtered = append(filtered, p)
				}
			}
			return filtered, nil
		},
	}
	report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[3], opts)
	if err != nil {
		t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	if got := atomic.LoadInt64(&findPredecessorsCalls); got == 0 {
		t.Error("count(FindPredecessors()) = 0, want it to be called")
	}
	// graphs rooted by descs[5] and descs[7] should be verified, but not the
	// index descs[11] and what is only reachable from it
	checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 7))
}

func TestExtendedVerifyGraph_FindPredecessorsError(t *testing.T) {
	g := newReferrerGraph(t)
	src := g.push()
	ctx := context.Background()

	wantErr := errors.New("find predecessors error")
	opts := oras.ExtendedVerifyGraphOptions{
		FindPredecessors: func(context.Context, content.ReadOnlyGraphStorage, ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			return nil, wantErr
		},
	}
	report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[3], opts)
	if !errors.Is(err, wantErr) {
		t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, wantErr)
	}
	if report != nil {
		t.Errorf("ExtendedVerifyGraph() report = %v, want nil", report)
	}
	var copyErr *oras.CopyError
	if !errors.As(err, &copyErr) {
		t.Fatalf("ExtendedVerifyGraph() error is not a CopyError: %v", err)
	}
	if want := "FindPredecessors"; copyErr.Op != want {
		t.Errorf("CopyError op = %v, want %v", copyErr.Op, want)
	}
	if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
		t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
	}
	if !reflect.DeepEqual(copyErr.Descriptor, g.descs[3]) {
		t.Errorf("CopyError descriptor = %v, want %v", copyErr.Descriptor, g.descs[3])
	}
}

func TestExtendedVerifyGraph_ResumeAfterCorruption(t *testing.T) {
	ctx := context.Background()

	t.Run("corrupt leaf", func(t *testing.T) {
		g := newReferrerGraph(t)
		// the layer "foo" is shared by all the sub-DAGs
		corruptTarget := &graphTarget{ReadOnlyGraphTarget: g.push(), digest: g.descs[1].Digest}

		report, err := oras.ExtendedVerifyGraph(ctx, corruptTarget, g.descs[3], oras.DefaultExtendedVerifyGraphOptions)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
		}
		if report.OK() {
			t.Fatal("report.OK() = true, want false")
		}
		// the shared layer is reported exactly once
		checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, []int{1})
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 2, 3, 4, 5, 6, 7, 8, 9})
	})

	t.Run("corrupt manifest", func(t *testing.T) {
		g := newReferrerGraph(t)
		// descs[5] is reachable from the root descs[7] only, and its
		// successor descs[4] can only be discovered through it.
		corruptTarget := &graphTarget{ReadOnlyGraphTarget: g.push(), digest: g.descs[5].Digest}

		report, err := oras.ExtendedVerifyGraph(ctx, corruptTarget, g.descs[3], oras.DefaultExtendedVerifyGraphOptions)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
		}
		if report.OK() {
			t.Fatal("report.OK() = true, want false")
		}
		checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, []int{5})
		// descs[4] is undiscoverable, while descs[3] and its successors are
		// still verified through the other root descs[9]
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2, 3, 6, 7, 8, 9})
	})
}

func TestExtendedVerifyGraph_ViaSubjectOnly(t *testing.T) {
	ctx := context.Background()
	missing := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, []byte("missing"))
	newGraph := func(t *testing.T, layerOwner bool) *extendedVerifyGraph {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
		g.generateManifest(&missing, g.descs[0], g.descs[1])         // Blob 2 (root)
		if layerOwner {
			g.generateManifest(nil, g.descs[0], g.descs[1], missing) // Blob 3 (root)
		}
		return g
	}

	tests := []struct {
		name        string
		layerOwner  bool
		fromMissing bool
		// blocked is the index of a root that is not verified before the
		// missing node is, or 0 for none.
		blocked int
		want    bool
	}{
		{name: "missing subject of a root", want: true},
		{name: "missing subject that is a layer of another root, subject edge first", layerOwner: true, blocked: 3},
		{name: "missing subject that is a layer of another root, layer edge first", layerOwner: true, blocked: 2},
		{name: "missing subject that is the start node", fromMissing: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGraph(t, tt.layerOwner)
			src := g.push()
			node := g.descs[1]
			if tt.fromMissing {
				node = missing
			}
			var opts oras.ExtendedVerifyGraphOptions
			if tt.blocked != 0 {
				opts.VerifyGraphOptions = verifyAfter(g.descs[tt.blocked], missing)
			}
			report, err := oras.ExtendedVerifyGraph(ctx, src, node, opts)
			if err != nil {
				t.Fatalf("ExtendedVerifyGraph() error = %v", err)
			}
			if report.OK() {
				t.Error("report.OK() = true, want false")
			}
			checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, len(g.descs)-1))
			if got, want := len(report.Failed), 1; got != want {
				t.Fatalf("len(report.Failed) = %v, want %v; Failed = %v", got, want, report.Failed)
			}
			failed := report.Failed[0]
			if got, want := failed.Descriptor.Digest, missing.Digest; got != want {
				t.Errorf("report.Failed[0].Descriptor.Digest = %v, want %v", got, want)
			}
			if got, want := failed.Class, oras.FailureMissing; got != want {
				t.Errorf("report.Failed[0].Class = %v, want %v", got, want)
			}
			if got := failed.ViaSubjectOnly; got != tt.want {
				t.Errorf("report.Failed[0].ViaSubjectOnly = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("root that another root refers to as its subject", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // Blob 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("foo"))     // Blob 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // Blob 2 (root)
		g.generateManifest(&g.descs[2], g.descs[0], g.descs[1])      // Blob 3 (root)
		src := &graphTarget{ReadOnlyGraphTarget: g.push(), digest: g.descs[2].Digest}
		// at depth 1 both predecessors of Blob 1 are roots, although Blob 3
		// also reaches Blob 2 through its subject
		opts := oras.ExtendedVerifyGraphOptions{Depth: 1}
		report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[1], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v", err)
		}
		checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, []int{2})
		if len(report.Failed) == 1 && report.Failed[0].ViaSubjectOnly {
			t.Error("report.Failed[0].ViaSubjectOnly = true, want false")
		}
	})

	t.Run("partial report", func(t *testing.T) {
		g := newGraph(t, false)
		errAbort := errors.New("abort")
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				PostVerify: func(_ context.Context, desc ocispec.Descriptor, _ error) error {
					if desc.Digest == missing.Digest {
						return errAbort
					}
					return nil
				},
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, g.push(), g.descs[1], opts)
		if !errors.Is(err, errAbort) {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want %v", err, errAbort)
		}
		if len(report.Failed) != 1 || report.Failed[0].ViaSubjectOnly {
			t.Errorf("report.Failed = %v, want only the missing subject, with ViaSubjectOnly unset", report.Failed)
		}
	})

	t.Run("partial report after MaxNodes", func(t *testing.T) {
		g := newGraph(t, false)
		g.generateManifest(&g.descs[2], g.descs[0]) // Blob 3, a referrer of Blob 2
		// discovery stops before Blob 3, so Blob 2 is verified as a root
		opts := oras.ExtendedVerifyGraphOptions{MaxNodes: 2}
		report, err := oras.ExtendedVerifyGraph(ctx, g.push(), g.descs[1], opts)
		checkMaxNodesExceeded(t, "ExtendedVerifyGraph", report, err)
		if len(report.Failed) != 1 || report.Failed[0].ViaSubjectOnly {
			t.Errorf("report.Failed = %v, want only the missing subject, with ViaSubjectOnly unset", report.Failed)
		}
	})
}

func TestExtendedVerifyGraph_WithOptions(t *testing.T) {
	g := newReferrerGraph(t)
	src := g.push()
	ctx := context.Background()
	node := g.descs[3]

	t.Run("PreVerify PostVerify counts", func(t *testing.T) {
		var preVerifyCount, postVerifyCount int64
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
					atomic.AddInt64(&preVerifyCount, 1)
					return nil
				},
				PostVerify: func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error {
					atomic.AddInt64(&postVerifyCount, 1)
					if verifyErr != nil {
						t.Errorf("PostVerify() verifyErr = %v, want nil", verifyErr)
					}
					return nil
				},
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, src, node, opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		// each node is handled once, even the ones shared by several roots
		if got, want := atomic.LoadInt64(&preVerifyCount), int64(len(g.descs)); got != want {
			t.Errorf("count(PreVerify()) = %v, want %v", got, want)
		}
		if got, want := atomic.LoadInt64(&postVerifyCount), int64(len(g.descs)); got != want {
			t.Errorf("count(PostVerify()) = %v, want %v", got, want)
		}
	})

	t.Run("PostVerify receives the verify error", func(t *testing.T) {
		corruptTarget := &graphTarget{ReadOnlyGraphTarget: src, digest: g.descs[8].Digest}
		var gotErrs int64
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				PostVerify: func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error {
					if verifyErr != nil {
						atomic.AddInt64(&gotErrs, 1)
						if desc.Digest != g.descs[8].Digest {
							t.Errorf("PostVerify() verifyErr = %v for descs %v, want nil", verifyErr, desc)
						}
					}
					return nil
				},
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, corruptTarget, node, opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
		}
		if report.OK() {
			t.Fatal("report.OK() = true, want false")
		}
		if got, want := atomic.LoadInt64(&gotErrs), int64(1); got != want {
			t.Errorf("count(PostVerify() with error) = %v, want %v", got, want)
		}
	})

	t.Run("PreVerify SkipNode", func(t *testing.T) {
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
					if desc.Digest == g.descs[1].Digest {
						return oras.SkipNode
					}
					return nil
				},
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, src, node, opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		checkDescriptors(t, "report.Skipped", report.Skipped, g.descs, []int{1})
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 2, 3, 4, 5, 6, 7, 8, 9})
	})

	t.Run("PreVerify error aborts the walk", func(t *testing.T) {
		wantErr := errors.New("PreVerify error")
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				PreVerify: func(ctx context.Context, desc ocispec.Descriptor) error {
					return wantErr
				},
			},
		}
		if _, err := oras.ExtendedVerifyGraph(ctx, src, node, opts); !errors.Is(err, wantErr) {
			t.Errorf("ExtendedVerifyGraph() error = %v, wantErr %v", err, wantErr)
		}
	})

	t.Run("PostVerify error aborts the walk", func(t *testing.T) {
		wantErr := errors.New("PostVerify error")
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				PostVerify: func(ctx context.Context, desc ocispec.Descriptor, verifyErr error) error {
					return wantErr
				},
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, src, node, opts)
		if !errors.Is(err, wantErr) {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, wantErr)
		}
		// unlike the other errors, the report of the processed nodes is
		// returned together with the error
		if report == nil {
			t.Error("ExtendedVerifyGraph() report = nil, want the partial report")
		}
	})

	t.Run("FindSuccessors override", func(t *testing.T) {
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				FindSuccessors: func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					successors, err := content.Successors(ctx, fetcher, desc)
					if err != nil {
						return nil, err
					}
					// filter out the config
					var filtered []ocispec.Descriptor
					for _, s := range successors {
						if s.MediaType != ocispec.MediaTypeImageConfig {
							filtered = append(filtered, s)
						}
					}
					return filtered, nil
				},
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, src, node, opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		// the config descs[0] is never discovered
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(1, 9))
	})

	t.Run("MaxMetadataBytes exceeded", func(t *testing.T) {
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{MaxMetadataBytes: 1},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, src, node, opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, false)
		}
		if report.OK() {
			t.Fatal("report.OK() = true, want false")
		}
		// none of the manifests of the roots descs[7] and descs[9], nor of the
		// start node descs[3] (always verified as a root), can be read
		checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, []int{3, 7, 9})
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, nil)
		for _, f := range report.Failed {
			if !errors.Is(f.Err, errdef.ErrSizeExceedsLimit) {
				t.Errorf("report.Failed err = %v, want it to wrap %v", f.Err, errdef.ErrSizeExceedsLimit)
			}
		}
	})
}

func TestExtendedVerifyGraph_VerifiedSetReuse(t *testing.T) {
	g := newReferrerGraph(t)
	src := g.push()
	ctx := context.Background()

	shared := oras.NewVerifiedSet()
	opts := oras.ExtendedVerifyGraphOptions{
		VerifyGraphOptions: oras.VerifyGraphOptions{KnownVerified: shared},
	}
	report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[3], opts)
	if err != nil {
		t.Fatalf("ExtendedVerifyGraph() [populate] error = %v, wantErr %v", err, false)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	if got, want := shared.Len(), len(g.descs); got != want {
		t.Fatalf("shared.Len() = %v, want %v", got, want)
	}

	var skippedCount int64
	opts.OnVerifySkipped = func(ctx context.Context, desc ocispec.Descriptor) error {
		atomic.AddInt64(&skippedCount, 1)
		return nil
	}
	report, err = oras.ExtendedVerifyGraph(ctx, src, g.descs[3], opts)
	if err != nil {
		t.Fatalf("ExtendedVerifyGraph() [reuse] error = %v, wantErr %v", err, false)
	}
	if !report.OK() {
		t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
	}
	// manifests are always re-read to discover their successors, while the
	// blobs that were already verified are skipped
	checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{3, 5, 7, 9})
	checkDescriptors(t, "report.Skipped", report.Skipped, g.descs, []int{0, 1, 2, 4, 6, 8})
	if got, want := atomic.LoadInt64(&skippedCount), int64(6); got != want {
		t.Errorf("count(OnVerifySkipped()) = %v, want %v", got, want)
	}
}

func TestExtendedVerifyGraph_WithConcurrencyLimit(t *testing.T) {
	g := newDepthGraph(t)
	src := g.push()
	ctx := context.Background()

	// non-positive concurrency falls back to the default
	for _, concurrency := range []int{-1, 0, 1, 2, 3, 10} {
		opts := oras.DefaultExtendedVerifyGraphOptions
		opts.Concurrency = concurrency
		report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[0], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph(concurrency: %d) error = %v, wantErr %v", concurrency, err, false)
		}
		if !report.OK() {
			t.Fatalf("ExtendedVerifyGraph(concurrency: %d) report.OK() = false, want true; Failed = %v", concurrency, report.Failed)
		}
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 11))
	}
}

func TestExtendedVerifyGraph_ContextCanceled(t *testing.T) {
	g := newReferrerGraph(t)
	src := g.push()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[3], oras.DefaultExtendedVerifyGraphOptions)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, context.Canceled)
	}
}

func TestExtendedVerifyGraph_CopyError(t *testing.T) {
	t.Run("src target is nil", func(t *testing.T) {
		ctx := context.Background()
		report, err := oras.ExtendedVerifyGraph(ctx, nil, ocispec.Descriptor{}, oras.DefaultExtendedVerifyGraphOptions)
		if err == nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, wantErr %v", err, true)
		}
		if report != nil {
			t.Errorf("ExtendedVerifyGraph() report = %v, want nil", report)
		}
		copyErr, ok := err.(*oras.CopyError)
		if !ok {
			t.Fatalf("ExtendedVerifyGraph() error is not a CopyError: %v", err)
		}
		if want := oras.CopyErrorOriginSource; copyErr.Origin != want {
			t.Errorf("CopyError origin = %v, want %v", copyErr.Origin, want)
		}
		if want := "ExtendedVerifyGraph"; copyErr.Op != want {
			t.Errorf("CopyError op = %v, want %v", copyErr.Op, want)
		}
	})
}

type phantomPredecessorsTarget struct {
	oras.ReadOnlyGraphTarget
	extra map[string][]ocispec.Descriptor
}

func (t *phantomPredecessorsTarget) Predecessors(ctx context.Context, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	preds, err := t.ReadOnlyGraphTarget.Predecessors(ctx, node)
	if err != nil {
		return nil, err
	}
	return append(preds, t.extra[node.Digest.String()]...), nil
}

type hookFetchTarget struct {
	oras.ReadOnlyGraphTarget
	onFetch func(ctx context.Context, target ocispec.Descriptor) error
}

func (t *hookFetchTarget) Fetch(ctx context.Context, target ocispec.Descriptor) (io.ReadCloser, error) {
	if t.onFetch != nil {
		if err := t.onFetch(ctx, target); err != nil {
			return nil, err
		}
	}
	return t.ReadOnlyGraphTarget.Fetch(ctx, target)
}

func TestExtendedVerifyGraph_DropsUnrelatedPredecessors(t *testing.T) {
	ctx := context.Background()

	t.Run("drops referrers whose subject does not match or is absent", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config"))        // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))          // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])                     // 2: target manifest
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("other"))          // 3: unrelated subject target
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("phantom-broken")) // 4: missing/broken leaf on phantom
		g.generateArtifactManifest(g.descs[3], g.descs[4])                  // 5: phantom referrer (wrong subject)
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("no-subj-leaf"))   // 6
		g.generateManifest(nil, g.descs[0], g.descs[6])                     // 7: phantom manifest (no subject, doesn't ref 2)

		src := g.push()
		// Corrupt/remove the broken phantom leaf blob so verifying it would fail if followed.
		target := &phantomPredecessorsTarget{
			ReadOnlyGraphTarget: &graphTarget{ReadOnlyGraphTarget: src, digest: g.descs[4].Digest},
			extra: map[string][]ocispec.Descriptor{
				g.descs[2].Digest.String(): {g.descs[5], g.descs[7]},
			},
		}

		report, err := oras.ExtendedVerifyGraph(ctx, target, g.descs[2], oras.DefaultExtendedVerifyGraphOptions)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2})
	})

	t.Run("drops index child listed as referrer of the index", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: child manifest
		g.generateIndex(g.descs[2])                                  // 3: index
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig"))     // 4
		g.generateArtifactManifest(g.descs[3], g.descs[4])           // 5: real referrer of index

		src := g.push()
		// Lying registry reports child descs[2] as a referrer/predecessor of index descs[3].
		target := &phantomPredecessorsTarget{
			ReadOnlyGraphTarget: src,
			extra: map[string][]ocispec.Descriptor{
				g.descs[3].Digest.String(): {g.descs[2]},
			},
		}

		var predecessorCalls atomic.Int64
		opts := oras.ExtendedVerifyGraphOptions{
			FindPredecessors: func(ctx context.Context, src content.ReadOnlyGraphStorage, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
				if desc.Digest == g.descs[2].Digest {
					predecessorCalls.Add(1)
				}
				return src.Predecessors(ctx, desc)
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, target, g.descs[3], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		if predecessorCalls.Load() != 0 {
			t.Errorf("FindPredecessors called on dropped phantom child %d times, want 0", predecessorCalls.Load())
		}
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2, 3, 4, 5})
	})

	t.Run("keeps local store parent index referencing target via manifests", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: child manifest
		g.generateIndex(g.descs[2])                                  // 3: parent index (no subject)
		src := g.push()

		var rejectedCount atomic.Int64
		opts := oras.ExtendedVerifyGraphOptions{
			OnPredecessorRejected: func(context.Context, ocispec.Descriptor, ocispec.Descriptor, error) error {
				rejectedCount.Add(1)
				return nil
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[2], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		if rejectedCount.Load() != 0 {
			t.Errorf("OnPredecessorRejected called %d times, want 0", rejectedCount.Load())
		}
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2, 3})
	})

	t.Run("calls OnPredecessorRejected for each dropped predecessor", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: target
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("other"))   // 3
		g.generateArtifactManifest(g.descs[3], g.descs[1])           // 4: phantom referrer
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("no-subj")) // 5
		g.generateManifest(nil, g.descs[0], g.descs[5])              // 6: phantom manifest
		src := g.push()

		target := &phantomPredecessorsTarget{
			ReadOnlyGraphTarget: src,
			extra: map[string][]ocispec.Descriptor{
				g.descs[2].Digest.String(): {g.descs[4], g.descs[6]},
			},
		}
		var rejectedCount atomic.Int64
		opts := oras.ExtendedVerifyGraphOptions{
			OnPredecessorRejected: func(_ context.Context, node, pred ocispec.Descriptor, reason error) error {
				rejectedCount.Add(1)
				if node.Digest != g.descs[2].Digest {
					t.Errorf("OnPredecessorRejected node = %s, want %s", node.Digest, g.descs[2].Digest)
				}
				if pred.Digest != g.descs[4].Digest && pred.Digest != g.descs[6].Digest {
					t.Errorf("OnPredecessorRejected unexpected predecessor = %s", pred.Digest)
				}
				if reason == nil {
					t.Error("OnPredecessorRejected reason = nil, want non-nil")
				}
				return nil
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, target, g.descs[2], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		if got := rejectedCount.Load(); got != 2 {
			t.Errorf("OnPredecessorRejected called %d times, want 2", got)
		}
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2})
	})

	t.Run("keeps unfetchable predecessor and reports it in Failed", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: target
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig"))     // 3
		g.generateArtifactManifest(g.descs[2], g.descs[3])           // 4: missing manifest

		// Push everything except descs[4].
		src := memory.New()
		for i := 0; i < 4; i++ {
			if err := src.Push(ctx, g.descs[i], bytes.NewReader(g.blobs[i])); err != nil {
				t.Fatalf("failed to push %d: %v", i, err)
			}
		}
		target := &phantomPredecessorsTarget{
			ReadOnlyGraphTarget: src,
			extra: map[string][]ocispec.Descriptor{
				g.descs[2].Digest.String(): {g.descs[4]},
			},
		}

		var rejectedCount atomic.Int64
		opts := oras.ExtendedVerifyGraphOptions{
			OnPredecessorRejected: func(context.Context, ocispec.Descriptor, ocispec.Descriptor, error) error {
				rejectedCount.Add(1)
				return nil
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, target, g.descs[2], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if report.OK() {
			t.Fatal("report.OK() = true, want false")
		}
		if rejectedCount.Load() != 0 {
			t.Errorf("OnPredecessorRejected called %d times for unfetchable predecessor, want 0", rejectedCount.Load())
		}
		checkDescriptors(t, "report.Failed", failedDescriptors(report.Failed), g.descs, []int{4})
	})

	t.Run("OnPredecessorRejected error aborts ExtendedVerifyGraph and ExtendedVerify", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: target
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("other"))   // 3
		g.generateArtifactManifest(g.descs[3], g.descs[1])           // 4: phantom referrer
		src := g.push()
		if err := src.Tag(ctx, g.descs[2], "v1"); err != nil {
			t.Fatal(err)
		}
		target := &phantomPredecessorsTarget{
			ReadOnlyGraphTarget: src,
			extra: map[string][]ocispec.Descriptor{
				g.descs[2].Digest.String(): {g.descs[4]},
			},
		}

		wantErr := errors.New("rejected predecessor")
		opts := oras.ExtendedVerifyGraphOptions{
			OnPredecessorRejected: func(context.Context, ocispec.Descriptor, ocispec.Descriptor, error) error {
				return wantErr
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, target, g.descs[2], opts)
		if !errors.Is(err, wantErr) {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want %v", err, wantErr)
		}
		if report == nil {
			t.Fatal("ExtendedVerifyGraph() report = nil, want non-nil")
		}

		gotDesc, verifyReport, err := oras.ExtendedVerify(ctx, target, "v1", oras.ExtendedVerifyOptions{ExtendedVerifyGraphOptions: opts})
		if !errors.Is(err, wantErr) {
			t.Fatalf("ExtendedVerify() error = %v, want %v", err, wantErr)
		}
		if gotDesc.Digest != g.descs[2].Digest {
			t.Errorf("ExtendedVerify() desc = %v, want %v", gotDesc, g.descs[2])
		}
		if verifyReport == nil {
			t.Fatal("ExtendedVerify() report = nil, want non-nil")
		}
	})

	t.Run("accepts valid referrer when FindSuccessors prunes subject", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: target
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig"))     // 3
		g.generateArtifactManifest(g.descs[2], g.descs[3])           // 4: valid referrer
		src := g.push()

		var rejectedCount atomic.Int64
		var findSuccessorsCalls atomic.Int64
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				FindSuccessors: func(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
					findSuccessorsCalls.Add(1)
					successors, err := content.Successors(ctx, fetcher, desc)
					if err != nil {
						return nil, err
					}
					var filtered []ocispec.Descriptor
					for _, s := range successors {
						if s.Digest != g.descs[2].Digest {
							filtered = append(filtered, s)
						}
					}
					return filtered, nil
				},
			},
			OnPredecessorRejected: func(context.Context, ocispec.Descriptor, ocispec.Descriptor, error) error {
				rejectedCount.Add(1)
				return nil
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, src, g.descs[2], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		if got := rejectedCount.Load(); got != 0 {
			t.Errorf("OnPredecessorRejected called %d times, want 0", got)
		}
		if got := findSuccessorsCalls.Load(); got == 0 {
			t.Error("FindSuccessors called 0 times during verification, want > 0")
		}
		// descs[4] was accepted as a valid root referrer, and opts.FindSuccessors
		// pruned the subject edge during verifyGraph. The target is still
		// verified because a start node is always a root, so a pruned edge
		// cannot leave it unverified.
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2, 3, 4})
	})

	t.Run("confirms predecessors with concurrency 1 without deadlock", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: target
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig1"))    // 3
		g.generateArtifactManifest(g.descs[2], g.descs[3])           // 4: valid referrer 1
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig2"))    // 5
		g.generateArtifactManifest(g.descs[2], g.descs[5])           // 6: valid referrer 2
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("other"))   // 7
		g.generateArtifactManifest(g.descs[7], g.descs[1])           // 8: phantom referrer
		src := g.push()

		target := &phantomPredecessorsTarget{
			ReadOnlyGraphTarget: src,
			extra: map[string][]ocispec.Descriptor{
				g.descs[2].Digest.String(): {g.descs[8]},
			},
		}
		var rejectedCount atomic.Int64
		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				Concurrency: 1,
			},
			OnPredecessorRejected: func(context.Context, ocispec.Descriptor, ocispec.Descriptor, error) error {
				rejectedCount.Add(1)
				return nil
			},
		}
		report, err := oras.ExtendedVerifyGraph(ctx, target, g.descs[2], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		if got := rejectedCount.Load(); got != 1 {
			t.Errorf("OnPredecessorRejected called %d times, want 1", got)
		}
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, []int{0, 1, 2, 3, 4, 5, 6})
	})

	t.Run("preserves predecessor order when confirmations finish out of order", func(t *testing.T) {
		g := &extendedVerifyGraph{t: t}
		g.appendBlob(ocispec.MediaTypeImageConfig, []byte("config")) // 0
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("layer"))   // 1
		g.generateManifest(nil, g.descs[0], g.descs[1])              // 2: target
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig0"))    // 3
		g.generateArtifactManifest(g.descs[2], g.descs[3])           // 4: p0 (slow confirm)
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig1"))    // 5
		g.generateArtifactManifest(g.descs[2], g.descs[5])           // 6: p1 (fast confirm)
		g.appendBlob(ocispec.MediaTypeImageLayer, []byte("sig2"))    // 7
		g.generateArtifactManifest(g.descs[2], g.descs[7])           // 8: p2 (fast confirm)
		src := g.push()

		p0, p1, p2 := g.descs[4], g.descs[6], g.descs[8]

		// Force phase 2 confirmation completion order to be p1, p2, p0 under
		// Concurrency: 2.
		p2Fetched := make(chan struct{})
		var p2Once sync.Once
		target := &hookFetchTarget{
			ReadOnlyGraphTarget: src,
			onFetch: func(ctx context.Context, desc ocispec.Descriptor) error {
				switch desc.Digest {
				case p0.Digest:
					select {
					case <-p2Fetched:
					case <-ctx.Done():
						return ctx.Err()
					}
				case p2.Digest:
					p2Once.Do(func() { close(p2Fetched) })
				}
				return nil
			},
		}

		// At depth 1, syncutil.Go with Concurrency: 2 acquires slots for the
		// first two entries of `next` before launching the third. Hold both
		// slots until both have recorded themselves to observe the exact first
		// two entries deterministically.
		var mu sync.Mutex
		var firstTwo []ocispec.Descriptor
		var firstTwoWG sync.WaitGroup
		firstTwoWG.Add(2)

		opts := oras.ExtendedVerifyGraphOptions{
			VerifyGraphOptions: oras.VerifyGraphOptions{
				Concurrency: 2,
			},
			FindPredecessors: func(_ context.Context, _ content.ReadOnlyGraphStorage, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
				if desc.Digest == g.descs[2].Digest {
					return []ocispec.Descriptor{p0, p1, p2}, nil
				}
				mu.Lock()
				idx := len(firstTwo)
				if idx < 2 {
					firstTwo = append(firstTwo, desc)
					firstTwoWG.Done()
				}
				mu.Unlock()
				if idx < 2 {
					firstTwoWG.Wait()
				}
				return nil, nil
			},
		}

		report, err := oras.ExtendedVerifyGraph(ctx, target, g.descs[2], opts)
		if err != nil {
			t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
		}
		if !report.OK() {
			t.Fatalf("report.OK() = false, want true; Failed = %v", report.Failed)
		}
		checkDescriptors(t, "first two predecessors at depth 1", firstTwo, g.descs, []int{4, 6})
		checkDescriptors(t, "report.Verified", report.Verified, g.descs, makeRange(0, 8))
	})
}

func TestExtendedVerifyGraph_RejectedPredecessorsDoNotCountTowardMaxNodes(t *testing.T) {
	ctx := context.Background()
	g := newMultiStartGraph(t)
	subject := g.manifest("subject", nil)
	phantom := g.manifest("phantom", nil)
	validRef := g.manifest("valid-ref", &subject)

	var rejected []ocispec.Descriptor
	opts := oras.ExtendedVerifyGraphOptions{
		MaxNodes: 2,
		FindPredecessors: func(_ context.Context, _ content.ReadOnlyGraphStorage, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
			if desc.Digest == subject.Digest {
				return []ocispec.Descriptor{phantom, validRef}, nil
			}
			return nil, nil
		},
		OnPredecessorRejected: func(_ context.Context, _, pred ocispec.Descriptor, _ error) error {
			rejected = append(rejected, pred)
			return nil
		},
	}

	report, err := oras.ExtendedVerifyGraph(ctx, g.store, subject, opts)
	if err != nil {
		t.Fatalf("ExtendedVerifyGraph() error = %v, want nil", err)
	}
	checkVerifiedNodes(t, report, []ocispec.Descriptor{subject, validRef}, []ocispec.Descriptor{phantom})
	if len(rejected) != 1 || rejected[0].Digest != phantom.Digest {
		t.Fatalf("rejected = %v, want [%v]", rejected, phantom)
	}
}
