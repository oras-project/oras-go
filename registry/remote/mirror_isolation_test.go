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
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/internal/registryutil"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// Test_Repository_Exists_mirrorMissing_fallsToPrimary covers a mirror
// that answers authoritatively "not here". That is not an error, so the
// fallback loop has to distinguish it from a hit: content present on the
// primary but absent from the mirror must still be reported as existing.
func Test_Repository_Exists_mirrorMissing_fallsToPrimary(t *testing.T) {
	content := []byte("only on the primary")
	contentDigest := digest.FromBytes(content)

	// Mirror has nothing: HEAD 404 makes Exists return (false, nil).
	mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mirrorServer.Close()

	primaryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Docker-Content-Digest", contentDigest.String())
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer primaryServer.Close()

	primary := repoFromServer(t, primaryServer)
	primary.mirrors = []mirrorRepository{
		{Repository: repoFromServer(t, mirrorServer), pullFromMirror: PullFromMirrorAll},
	}

	target := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    contentDigest,
		Size:      int64(len(content)),
	}

	ok, err := primary.Exists(context.Background(), target)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !ok {
		t.Error("content exists on the primary but Exists reported false after the mirror missed")
	}
}

// Test_Repository_Exists_pushTarget covers the check before a push. The push
// goes to the primary, so content that only a mirror has must be reported as
// missing, while a plain Exists still finds it on the mirror.
func Test_Repository_Exists_pushTarget(t *testing.T) {
	content := []byte("only on the mirror")
	target := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes(content),
		Size:      int64(len(content)),
	}

	mirrorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", target.MediaType)
		w.Header().Set("Docker-Content-Digest", target.Digest.String())
		w.Header().Set("Content-Length", fmt.Sprint(target.Size))
	}))
	defer mirrorServer.Close()

	primaryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer primaryServer.Close()

	primary := repoFromServer(t, primaryServer)
	primary.mirrors = []mirrorRepository{
		{Repository: repoFromServer(t, mirrorServer), pullFromMirror: PullFromMirrorAll},
	}

	tests := []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{name: "read", ctx: t.Context(), want: true},
		{name: "push target", ctx: registryutil.WithPushTarget(t.Context()), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := primary.Exists(tt.ctx, target)
			if err != nil {
				t.Fatalf("Exists() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("Exists() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_Repository_Exists_allMiss reports false only once every mirror
// and the primary have been consulted.
func Test_Repository_Exists_allMiss(t *testing.T) {
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFound.Close()

	primaryHits := 0
	primaryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer primaryServer.Close()

	primary := repoFromServer(t, primaryServer)
	primary.mirrors = []mirrorRepository{
		{Repository: repoFromServer(t, notFound), pullFromMirror: PullFromMirrorAll},
	}

	target := ocispec.Descriptor{
		MediaType: "application/octet-stream",
		Digest:    digest.FromBytes([]byte("nowhere")),
		Size:      7,
	}

	ok, err := primary.Exists(context.Background(), target)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if ok {
		t.Error("expected exists to return false")
	}
	if primaryHits == 0 {
		t.Error("primary was never consulted after the mirror missed")
	}
}

func Test_isMirrorFallbackError_wrappedContextErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		// The transport wraps context errors before they reach us, so the
		// bare-sentinel cases are not representative on their own.
		{"wrapped canceled", fmt.Errorf("Get %q: %w", "http://x/v2/", context.Canceled), false},
		{"wrapped deadline", fmt.Errorf("Get %q: %w", "http://x/v2/", context.DeadlineExceeded), false},
		{"doubly wrapped canceled", fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", context.Canceled)), false},
		{"wrapped generic", fmt.Errorf("outer: %w", fmt.Errorf("connection refused")), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isMirrorFallbackError(tt.err); got != tt.want {
				t.Errorf("isMirrorFallbackError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// Test_buildCredentialFunc_scopedToItsOwnRegistry is the containment property:
// a credential configured for one registry must not be handed to any other
// host the client happens to talk to.
func Test_buildCredentialFunc_scopedToItsOwnRegistry(t *testing.T) {
	cred := credentials.Credential{Username: "user", Password: "secret"}
	builder := NewClientBuilder()
	props := &properties.Registry{
		Reference:  properties.Reference{Registry: "registry.example.com", Repository: "app"},
		Credential: cred,
	}

	credFunc := builder.buildCredentialFunc(props)

	got, err := credFunc(context.Background(), testRegistryResource("registry.example.com"))
	if err != nil {
		t.Fatalf("own registry: unexpected error %v", err)
	}
	if got != cred {
		t.Errorf("own registry: got %v, want the configured credential", got)
	}

	for _, other := range []string{"mirror.internal", "registry.example.com.evil.test", "evil.test"} {
		got, err := credFunc(context.Background(), testRegistryResource(other))
		if err != nil {
			t.Fatalf("%s: unexpected error %v", other, err)
		}
		if got != credentials.EmptyCredential {
			t.Errorf("%s: leaked credential %v", other, got)
		}
	}
}

// Test_buildCredentialFunc_dockerIOAlias guards the host normalization: the
// credential func is called with the host the transport dials, which for the
// "docker.io" alias is "registry-1.docker.io".
func Test_buildCredentialFunc_dockerIOAlias(t *testing.T) {
	cred := credentials.Credential{Username: "user", Password: "secret"}
	builder := NewClientBuilder()
	tests := []struct {
		registry string
		resource string
		want     credentials.Credential
	}{
		{"docker.io", "docker.io", cred},
		{"docker.io", "registry-1.docker.io", cred},
		{"DOCKER.IO", "docker.io", cred},
		{"Docker.io", "registry-1.docker.io", cred},
		{"Example.COM", "example.com", cred},
		{"DOCKER.IO", "ghcr.io", credentials.EmptyCredential},
		{"Example.COM", "example.com:5000", credentials.EmptyCredential},
		{"docker.io:443", "docker.io", credentials.EmptyCredential},
		{"DOCKER.IO:443", "registry-1.docker.io", credentials.EmptyCredential},
	}
	for _, tt := range tests {
		props := &properties.Registry{
			Reference:  properties.Reference{Registry: tt.registry, Repository: "library/alpine"},
			Credential: cred,
		}
		got, err := builder.buildCredentialFunc(props)(context.Background(), testRegistryResource(tt.resource))
		if err != nil {
			t.Fatalf("%s vs %s: unexpected error %v", tt.registry, tt.resource, err)
		}
		if got != tt.want {
			t.Errorf("%s vs %s: got %v, want %v", tt.registry, tt.resource, got, tt.want)
		}
	}
}

// Test_buildMirrorRepositories_doesNotShareCredential checks the same property
// end to end: the client built for a mirror must not carry the primary's
// credential.
func Test_buildMirrorRepositories_doesNotShareCredential(t *testing.T) {
	cred := credentials.Credential{Username: "user", Password: "secret"}
	props := &properties.Registry{
		Reference:  properties.Reference{Registry: "registry.example.com", Repository: "app"},
		Credential: cred,
		Mirrors: []properties.Mirror{
			{Location: "mirror.internal"},
		},
	}

	mirrors, err := buildMirrorRepositories(props, NewClientBuilder())
	if err != nil {
		t.Fatalf("buildMirrorRepositories: %v", err)
	}
	if len(mirrors) != 1 {
		t.Fatalf("got %d mirrors, want 1", len(mirrors))
	}

	authClient, ok := mirrors[0].Registry.Client.(*auth.Client)
	if !ok {
		t.Fatalf("mirror client is %T, want *auth.Client", mirrors[0].Registry.Client)
	}
	got, err := authClient.CredentialFunc(context.Background(), testRegistryResource("mirror.internal"))
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	if got != credentials.EmptyCredential {
		t.Errorf("mirror client resolved credential %v; the primary's credential must not reach a mirror", got)
	}
}

// Test_buildMirrorRepositories_inheritsBlockedRealmPrefixes checks that a
// mirror inherits the primary's realm denylist along with other attributes.
func Test_buildMirrorRepositories_inheritsBlockedRealmPrefixes(t *testing.T) {
	prefixes := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	props := &properties.Registry{
		Reference: properties.Reference{Registry: "registry.example.com", Repository: "app"},
		Attributes: properties.Attributes{
			BlockedRealmPrefixes: prefixes,
			TokenFlow:            properties.TokenFlowDistribution,
			ReferrersAPI:         properties.ReferrersAPISupported,
		},
		Mirrors: []properties.Mirror{
			{Location: "mirror.internal"},
		},
	}

	primaryAuth, err := NewClientBuilder().Build(props)
	if err != nil {
		t.Fatalf("Build(primary): %v", err)
	}
	if !reflect.DeepEqual(primaryAuth.BlockedRealmPrefixes, prefixes) {
		t.Errorf("primary BlockedRealmPrefixes = %v, want %v", primaryAuth.BlockedRealmPrefixes, prefixes)
	}

	mirrors, err := buildMirrorRepositories(props, NewClientBuilder())
	if err != nil {
		t.Fatalf("buildMirrorRepositories: %v", err)
	}
	if len(mirrors) != 1 {
		t.Fatalf("got %d mirrors, want 1", len(mirrors))
	}

	authClient, ok := mirrors[0].Registry.Client.(*auth.Client)
	if !ok {
		t.Fatalf("mirror client is %T, want *auth.Client", mirrors[0].Registry.Client)
	}
	if !reflect.DeepEqual(authClient.BlockedRealmPrefixes, prefixes) {
		t.Errorf("mirror BlockedRealmPrefixes = %v, want %v", authClient.BlockedRealmPrefixes, prefixes)
	}
	if authClient.TokenFetcher == nil {
		t.Error("mirror TokenFetcher = nil, want distribution flow inherited from primary")
	}
}
