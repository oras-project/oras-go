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

package registryutil

import "context"

// pushTargetKey is the context key set by WithPushTarget.
type pushTargetKey struct{}

// WithPushTarget returns a copy of ctx marking an existence check as one that
// decides whether to push content to the checked storage. A repository with
// mirrors answers it from the primary registry alone, because that is where the
// push goes: content found only on a mirror still has to be pushed.
func WithPushTarget(ctx context.Context) context.Context {
	return context.WithValue(ctx, pushTargetKey{}, true)
}

// IsPushTarget reports whether ctx was marked by WithPushTarget.
func IsPushTarget(ctx context.Context) bool {
	v, _ := ctx.Value(pushTargetKey{}).(bool)
	return v
}
