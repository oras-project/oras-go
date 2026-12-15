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

package scheme

import (
	"fmt"
	"strings"

	"github.com/oras-project/oras-go/v3/errdef"
)

// schemes are the URI prefixes accepted by reference and resource parsing.
// https:// comes before http://. Comparison uses the whole prefix, so
// http:// does not match the start of https://.
var schemes = []string{"https://", "oci://", "http://"}

// Trim strips at most one leading oci://, http://, or https:// scheme.
// Schemes are matched case-insensitively, per RFC 3986 §3.1, and only at the
// start of s. A second scheme is rejected with [errdef.ErrInvalidReference].
// A scheme with nothing after it is left unchanged so callers report their
// usual invalid-reference error.
//
// Credential-store key normalization must not use Trim. It follows Docker's
// ConvertToHostname so config.json keys match what Docker writes.
func Trim(s string) (string, error) {
	n := schemeLen(s)
	if n == 0 || n == len(s) {
		return s, nil
	}
	rest := s[n:]
	if schemeLen(rest) > 0 {
		return "", fmt.Errorf("%w: multiple URL schemes are not supported: %q", errdef.ErrInvalidReference, s)
	}
	return rest, nil
}

// schemeLen reports the length of a leading scheme, or zero when s does not
// start with one.
func schemeLen(s string) int {
	for _, prefix := range schemes {
		if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
			return len(prefix)
		}
	}
	return 0
}
