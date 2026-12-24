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
	"errors"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/policy"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// rewriteSource is the name a caller uses for a repository whose
// registries.conf entry rewrites it to the test server's location.
var rewriteSource = properties.Reference{
	Registry:   "registry.corp.test:5835",
	Repository: "prod/app",
}

// newScopedEvaluator accepts anything by default and applies reqs to scope.
func newScopedEvaluator(t *testing.T, scope string, reqs policy.PolicyRequirements, opts ...policy.EvaluatorOption) *policy.Evaluator {
	t.Helper()
	evaluator, err := policy.NewEvaluator(&policy.Policy{
		Default: policy.PolicyRequirements{&policy.InsecureAcceptAnything{}},
		Transports: map[policy.TransportName]policy.TransportScopes{
			policy.TransportNameDocker: {scope: reqs},
		},
	}, opts...)
	if err != nil {
		t.Fatalf("NewEvaluator() error = %v", err)
	}
	return evaluator
}

// newRewrittenRepo returns a repository served by a test server whose
// location was rewritten from rewriteSource, as the ClientBuilder sets it up.
func newRewrittenRepo(t *testing.T) *Repository {
	t.Helper()
	repo, _ := newSignedByTestServer(t, &recordingSignedByVerifier{allow: true})
	repo.sourceReference = rewriteSource
	return repo
}

func TestRepository_Policy_LocationRewrite_RejectSource(t *testing.T) {
	ctx := context.Background()
	repo := newRewrittenRepo(t)
	repo.Registry.Policy = newScopedEvaluator(t, rewriteSource.Registry, policy.PolicyRequirements{&policy.Reject{}})

	for _, reference := range []string{
		"signed",
		rewriteSource.Registry + "/" + rewriteSource.Repository + ":signed",
	} {
		t.Run(reference, func(t *testing.T) {
			_, err := repo.Resolve(ctx, reference)
			assertPolicyDenied(t, err, "Resolve()")
			if err != nil && !strings.Contains(err.Error(), rewriteSource.Registry+"/"+rewriteSource.Repository) {
				t.Errorf("Resolve() error = %q, want it to name the source reference", err)
			}
		})
	}

	t.Run("write", func(t *testing.T) {
		err := repo.checkWritePolicy(ctx, "v1")
		assertPolicyDenied(t, err, "checkWritePolicy()")
	})
}

func TestRepository_Policy_LocationRewrite_RuleForLocationOnly(t *testing.T) {
	// A rule written only for the rewritten location no longer decides:
	// the source name falls through to the default.
	repo := newRewrittenRepo(t)
	location := repo.Reference()
	repo.Registry.Policy = newScopedEvaluator(t, location.Registry, policy.PolicyRequirements{&policy.Reject{}})

	if _, err := repo.Resolve(context.Background(), "signed"); err != nil {
		t.Errorf("Resolve() error = %v, want the default to accept", err)
	}
}

func TestRepository_Policy_NoRewrite_RejectLocation(t *testing.T) {
	// Without a rewrite, the repository's own reference is evaluated.
	repo, _ := newSignedByTestServer(t, &recordingSignedByVerifier{allow: true})
	location := repo.Reference()
	repo.Registry.Policy = newScopedEvaluator(t, location.Registry, policy.PolicyRequirements{&policy.Reject{}})

	_, err := repo.Resolve(context.Background(), "signed")
	assertPolicyDenied(t, err, "Resolve()")
}

func TestRepository_Policy_LocationRewrite_SignedBySource(t *testing.T) {
	verifier := &recordingSignedByVerifier{allow: false}
	repo, desc := newSignedByTestServer(t, verifier)
	repo.sourceReference = rewriteSource
	repo.Registry.Policy = newScopedEvaluator(t, rewriteSource.Registry, policy.PolicyRequirements{
		&policy.PRSignedBy{KeyType: "GPGKeys", KeyPath: "/path/to/key.gpg"},
	}, policy.WithSignedByVerifier(verifier))

	_, err := repo.Resolve(context.Background(), "signed")
	if !errors.Is(err, policy.ErrDenied) {
		t.Fatalf("Resolve() error = %v, want an error wrapping policy.ErrDenied", err)
	}
	if len(verifier.seen) != 1 {
		t.Fatalf("verifier called %d times, want 1", len(verifier.seen))
	}
	source := rewriteSource.Registry + "/" + rewriteSource.Repository
	got := verifier.seen[0]
	if got.Scope != source || got.Reference != source+":signed" || got.Digest != desc.Digest {
		t.Errorf("verifier image = %+v, want scope %q, reference %q and digest %q", got, source, source+":signed", desc.Digest)
	}
}

func TestRepository_PolicyImageReference_LocationRewrite(t *testing.T) {
	repo := newRewrittenRepo(t)
	location := repo.Reference()
	source := rewriteSource.Registry + "/" + rewriteSource.Repository
	d := "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"

	tests := []struct {
		reference string
		want      string
	}{
		{"", source},
		{"v1", source + ":v1"},
		{"@" + d, source + "@" + d},
		{"v1@" + d, source + "@" + d},
		{source + ":v1", source + ":v1"},
		{location.Registry + "/" + location.Repository + ":v1", source + ":v1"},
	}
	for _, tt := range tests {
		t.Run(tt.reference, func(t *testing.T) {
			got := repo.policyImageReference(tt.reference)
			if got.Scope != source || got.Reference != tt.want {
				t.Errorf("policyImageReference(%q) = %+v, want scope %q and reference %q", tt.reference, got, source, tt.want)
			}
		})
	}
}
