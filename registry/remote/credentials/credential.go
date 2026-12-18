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

package credentials

import (
	"context"
	"fmt"

	"github.com/oras-project/oras-go/v3/registry/remote/internal/urlutil"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// Credential aliases the canonical credential type used by registry properties.
type Credential = properties.Credential

// EmptyCredential represents an empty credential.
var EmptyCredential Credential

// CredentialFunc represents a function that resolves the credential for the
// given resource.
//
// resource.Registry is normalized: the host is lowercased, a default port for
// the request scheme (":443" for https, ":80" for http) is removed, other ports
// are kept, and "registry-1.docker.io" is reported as "docker.io". Callers comparing
// against their own configuration keys should compare case-insensitively (for
// example with [strings.EqualFold]) or normalize those keys the same way.
//
// [EmptyCredential] is a valid return value and should not be considered as
// an error.
type CredentialFunc func(ctx context.Context, resource properties.Resource) (Credential, error)

// StaticCredentialFunc specifies static credentials for the given host.
//
// A default port (443 or 80) on registry is ignored, so "example.com:443" and
// "example.com" name the same registry; the resource host already has the
// default port of its scheme removed. A non-default port must match exactly.
func StaticCredentialFunc(registry string, cred Credential) CredentialFunc {
	// Normalize the configured registry the same way the request resource is
	// normalized: lower-cased (registry host names are case-insensitive, so
	// "DOCKER.IO" and "Example.COM" match) with the Docker Hub endpoint
	// mapped to "docker.io".
	registry = urlutil.CanonicalRegistry(urlutil.StripDefaultPorts(registry))
	return func(_ context.Context, resource properties.Resource) (Credential, error) {
		if urlutil.CanonicalRegistry(resource.Registry) == registry {
			return cred, nil
		}
		return EmptyCredential, nil
	}
}

// NewCredential creates a Credential from an AuthConfig.
func NewCredential(ac AuthConfig) (Credential, error) {
	cred := Credential{
		Username:     ac.Username,
		Password:     ac.Password,
		RefreshToken: ac.IdentityToken,
		AccessToken:  ac.RegistryToken,
	}
	if ac.Auth != "" {
		var err error
		// override username and password
		cred.Username, cred.Password, err = ac.DecodeAuth()
		if err != nil {
			return EmptyCredential, fmt.Errorf("failed to decode auth field: %w: %v", ErrInvalidAuthConfig, err)
		}
	}
	return cred, nil
}
