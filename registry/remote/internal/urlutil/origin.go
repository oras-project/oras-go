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

package urlutil

import (
	"context"
	"net/url"
)

// registryOriginKey is the context key for the registry request that supplied
// the URL of a request, such as a blob upload Location.
type registryOriginKey struct{}

// WithRegistryOrigin returns a copy of ctx marking requests made with it as
// going to a URL that the registry, contacted at origin, supplied. The auth
// client validates the destination of such requests before sending them.
func WithRegistryOrigin(ctx context.Context, origin *url.URL) context.Context {
	return context.WithValue(ctx, registryOriginKey{}, origin)
}

// RegistryOrigin returns the origin set by WithRegistryOrigin, or nil.
func RegistryOrigin(ctx context.Context) *url.URL {
	origin, _ := ctx.Value(registryOriginKey{}).(*url.URL)
	return origin
}
