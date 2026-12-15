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

package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// ErrRegistryBlocked is returned when a registry is blocked by the
// registries configuration.
var ErrRegistryBlocked = errors.New("registry is blocked")

// RegistryProperties creates a [properties.Registry] for the given reference
// string using transport settings from the registries configuration.
//
// It performs the following steps:
//  1. Resolves aliases (short names to fully qualified references).
//  2. Checks if the registry is blocked (returns [ErrRegistryBlocked]).
//  3. Rewrites the reference using Location rules.
//  4. Applies transport settings (Insecure, UploadHTTPVersion) from the
//     matching registry entry.
func (rc *RegistriesConfig) RegistryProperties(ref string) (*properties.Registry, error) {
	return NewRegistryProperties(ref, rc)
}

// NewRegistryProperties creates a [properties.Registry] from a reference
// string with optional [RegistriesConfig] for transport settings.
// If regConf is nil, only reference parsing is performed.
// A reference with more than one URL scheme is rejected.
func NewRegistryProperties(ref string, regConf *RegistriesConfig) (*properties.Registry, error) {
	var origReg *Registry
	var sourceRef, matchedRef string
	if regConf != nil {
		trimmed, err := trimURIScheme(ref)
		if err != nil {
			return nil, err
		}
		ref = trimmed

		// Step 1: Resolve aliases. A tag or digest is not part of a short
		// name's alias; it is kept and appended to the resolved reference.
		name, suffix := ref, ""
		slash := strings.LastIndex(ref, "/")
		if i := strings.IndexAny(ref[slash+1:], ":@"); i != -1 {
			name, suffix = ref[:slash+1+i], ref[slash+1+i:]
		}
		if resolved, ok := regConf.ResolveAlias(name); ok {
			ref = resolved + suffix
		}

		// Step 2: Check if the registry is blocked.
		if regConf.IsBlocked(ref) {
			return nil, fmt.Errorf("%w: %s", ErrRegistryBlocked, ref)
		}

		// Find the matching registry entry before rewriting, since mirrors
		// and transport settings are associated with the original prefix.
		origReg = regConf.FindRegistry(ref)
		matchedRef = ref

		// Step 3: Rewrite reference using Location rules.
		rewrittenRef := regConf.RewriteReference(ref)
		if rewrittenRef != ref {
			sourceRef = ref
		}
		ref = rewrittenRef
	}

	// Step 4: Parse the reference into properties.
	props, err := properties.NewRegistry(ref)
	if err != nil {
		return nil, err
	}
	if sourceRef != "" {
		source, err := properties.NewReference(sourceRef)
		if err != nil {
			return nil, err
		}
		// Guard against rewrites that only normalize the string without changing the base.
		if source.Registry != props.Reference.Registry || source.Repository != props.Reference.Repository {
			props.Source = properties.Reference{
				Registry:   source.Registry,
				Repository: source.Repository,
			}
		}
	}

	// Step 5: Apply transport settings, attributes, and mirrors from the
	// original (pre-rewrite) registry entry.
	if origReg != nil {
		if origReg.Insecure {
			props.Transport.Insecure = true
		}

		switch origReg.ReferrersAPI {
		case "supported":
			props.Attributes.ReferrersAPI = properties.ReferrersAPISupported
		case "unsupported":
			props.Attributes.ReferrersAPI = properties.ReferrersAPIUnsupported
		}

		// Unlike referrers-api, an unrecognized value is rejected rather than
		// ignored: silently falling back to the default would leave a user who
		// typo'd the flow authenticating a way they did not ask for, and the
		// resulting failure looks like bad credentials.
		switch origReg.TokenFlow {
		case "":
			// leave as TokenFlowDefault
		case "oauth2":
			props.Attributes.TokenFlow = properties.TokenFlowOAuth2
		case "distribution":
			props.Attributes.TokenFlow = properties.TokenFlowDistribution
		default:
			return nil, fmt.Errorf("invalid token-flow %q for registry %q: must be %q or %q",
				origReg.TokenFlow, origReg.Prefix, "oauth2", "distribution")
		}

		// Rejected like token-flow: a typo must not silently pick a protocol
		// the operator did not ask for.
		switch origReg.UploadHTTPVersion {
		case "", "1.1":
			props.Transport.UploadHTTPVersion = "1.1"
		case "2":
			props.Transport.UploadHTTPVersion = "2"
		default:
			return nil, fmt.Errorf("invalid upload-http-version %q for registry %q: must be %q or %q",
				origReg.UploadHTTPVersion, origReg.Prefix, "1.1", "2")
		}

		if origReg.BlockedRealmPrefixes != nil {
			prefixes, err := resolveBlockedRealmPrefixes(origReg.BlockedRealmPrefixes)
			if err != nil {
				return nil, fmt.Errorf("registry %q: %w", origReg.Prefix, err)
			}
			props.Attributes.BlockedRealmPrefixes = prefixes
		}

		// Step 6: Populate mirrors.
		if len(origReg.Mirrors) > 0 {
			props.Mirrors = make([]properties.Mirror, len(origReg.Mirrors))
			for i, m := range origReg.Mirrors {
				pullFrom := m.PullFromMirror
				// Rejected like token-flow: an unrecognized value would
				// otherwise be treated as "all", so a typo in "digest-only"
				// would silently let tag pulls go to the mirror.
				switch pullFrom {
				case "", "all", "digest-only", "tag-only":
				default:
					return nil, fmt.Errorf("invalid pull-from-mirror %q for mirror %q of registry %q: must be %q, %q or %q",
						pullFrom, m.Location, origReg.Prefix, "all", "digest-only", "tag-only")
				}
				if pullFrom == "" && origReg.MirrorByDigestOnly {
					pullFrom = "digest-only"
				}
				// A mirror location replaces the matched prefix of the
				// reference as it was before the registry location rewrite,
				// so it may carry a namespace of its own.
				location, repository := m.Location, ""
				if mirrorRef, ok := replacePrefix(matchedRef, origReg.Prefix, m.Location); ok {
					// A bare-host mirror under a repository-level prefix yields no
					// repository; keep pairing it with the primary's, as before.
					if mirror, err := properties.NewReference(mirrorRef); err == nil {
						location, repository = mirror.Registry, mirror.Repository
					}
				}
				props.Mirrors[i] = properties.Mirror{
					Location:       location,
					Repository:     repository,
					PullFromMirror: pullFrom,
					Transport: properties.Transport{
						Insecure:    m.Insecure,
						HeaderFlags: make(map[string]string),
					},
				}
			}
		}
	}

	return props, nil
}

// SearchRegistryProperties returns properties for each unqualified search
// registry combined with the given image name. This supports the
// UnqualifiedSearchRegistries feature from registries.conf.
//
// For example, if UnqualifiedSearchRegistries contains ["docker.io", "quay.io"]
// and imageName is "library/alpine:latest", this returns properties for
// "docker.io/library/alpine:latest" and "quay.io/library/alpine:latest".
func (rc *RegistriesConfig) SearchRegistryProperties(imageName string) ([]*properties.Registry, error) {
	if rc == nil || len(rc.UnqualifiedSearchRegistries) == 0 {
		return nil, nil
	}

	result := make([]*properties.Registry, 0, len(rc.UnqualifiedSearchRegistries))
	for _, registry := range rc.UnqualifiedSearchRegistries {
		ref := registry + "/" + imageName
		props, err := rc.RegistryProperties(ref)
		if err != nil {
			// Skip blocked registries in search results.
			if errors.Is(err, ErrRegistryBlocked) {
				continue
			}
			return nil, fmt.Errorf("failed to create properties for %s: %w", ref, err)
		}
		result = append(result, props)
	}

	return result, nil
}
