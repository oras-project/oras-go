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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/errdef"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/urlutil"
)

// defaultMaxMetadataBytes specifies the default limit on how many response
// bytes are allowed in the server's response to the metadata APIs.
// See also: Repository.MaxMetadataBytes
var defaultMaxMetadataBytes int64 = 4 * 1024 * 1024 // 4 MiB

// errNoLink is returned by parseLink() when no Link header is present.
var errNoLink = errors.New("no Link header in response")

// parseLink returns the same-origin target URL of the first RFC 8288 "next"
// link from the response's "Link" header fields, or errNoLink if none is
// present. Malformed Link header syntax or a cross-origin "next" target returns
// an error.
//
// References:
//   - https://www.rfc-editor.org/rfc/rfc8288#section-3
//   - https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#listing-tags
func parseLink(resp *http.Response) (string, error) {
	headers := resp.Header.Values("Link")
	if len(headers) == 0 {
		return "", errNoLink
	}
	for _, header := range headers {
		target, found, err := parseNextLinkValue(header)
		if err != nil {
			return "", err
		}
		if !found {
			continue
		}
		linkURL, err := resp.Request.URL.Parse(target)
		if err != nil {
			return "", err
		}
		// The Link header value is controlled by the (potentially malicious)
		// registry. Restrict pagination to the same origin as the originating
		// request so that a registry cannot redirect pagination to an arbitrary
		// host and turn a listing call into a server-side request forgery.
		if !urlutil.SameOrigin(resp.Request.URL, linkURL) {
			return "", fmt.Errorf("invalid next link %q: not the same origin as %q", target, resp.Request.URL)
		}
		return linkURL.String(), nil
	}
	return "", errNoLink
}

// parseNextLinkValue scans an RFC 8288 Link header field value and returns the
// target URI-Reference of the first link-value whose "rel" parameter includes
// the "next" relation type.
func parseNextLinkValue(header string) (target string, found bool, err error) {
	rest := trimLinkOWS(header)
	for rest != "" {
		if rest[0] == ',' {
			rest = trimLinkOWS(rest[1:])
			continue
		}
		if rest[0] != '<' {
			return "", false, fmt.Errorf("invalid next link %q: missing '<'", header)
		}
		closeIdx := strings.IndexByte(rest, '>')
		if closeIdx == -1 {
			return "", false, fmt.Errorf("invalid next link %q: missing '>'", header)
		}
		linkTarget := rest[1:closeIdx]
		rest = trimLinkOWS(rest[closeIdx+1:])

		var relSeen, isNext bool
		for rest != "" && rest[0] == ';' {
			rest = trimLinkOWS(rest[1:])
			if rest == "" || rest[0] == ';' || rest[0] == ',' {
				continue
			}
			nameEnd := strings.IndexAny(rest, " \t=;,")
			var name string
			if nameEnd == -1 {
				name, rest = rest, ""
			} else {
				name, rest = rest[:nameEnd], trimLinkOWS(rest[nameEnd:])
			}
			var val string
			var quoted bool
			if rest != "" && rest[0] == '=' {
				rest = trimLinkOWS(rest[1:])
				if rest != "" && rest[0] == '"' {
					quoted = true
					val, rest, err = parseLinkQuotedString(rest)
					if err != nil {
						return "", false, fmt.Errorf("invalid next link %q: %w", header, err)
					}
					rest = trimLinkOWS(rest)
				} else {
					valEnd := strings.IndexAny(rest, " \t;,")
					if valEnd == -1 {
						val, rest = rest, ""
					} else {
						val, rest = rest[:valEnd], trimLinkOWS(rest[valEnd:])
					}
					if val == "" {
						return "", false, fmt.Errorf("invalid next link %q: empty parameter value", header)
					}
				}
			}
			if rest != "" && rest[0] != ';' && rest[0] != ',' {
				return "", false, fmt.Errorf("invalid next link %q: unexpected character %q", header, rest[0])
			}
			// RFC 8288 section 3.3: occurrences of "rel" after the first in a
			// link-value must be ignored; multiple space-separated relation types
			// are only permitted inside a quoted-string.
			if !relSeen && strings.EqualFold(name, "rel") {
				relSeen = true
				if quoted {
					isNext = hasNextRelation(val)
				} else {
					isNext = strings.EqualFold(val, "next")
				}
			}
		}
		if rest != "" {
			if rest[0] != ',' {
				return "", false, fmt.Errorf("invalid next link %q: unexpected character %q", header, rest[0])
			}
			rest = trimLinkOWS(rest[1:])
		}
		if isNext {
			return linkTarget, true, nil
		}
	}
	return "", false, nil
}

// trimLinkOWS trims leading RFC 9110 OWS (SP / HTAB).
func trimLinkOWS(s string) string {
	return strings.TrimLeft(s, " \t")
}

// parseLinkQuotedString parses an RFC 9110 section 5.6.4 quoted-string
// starting at s[0] == '"', returning the unquoted value and remaining input.
func parseLinkQuotedString(s string) (string, string, error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			return b.String(), s[i+1:], nil
		case '\\':
			i++
			if i >= len(s) {
				return "", "", errors.New("unterminated quoted string")
			}
			esc := s[i]
			if (esc < 0x20 && esc != '\t') || esc == 0x7f {
				return "", "", errors.New("invalid control character in quoted string")
			}
			b.WriteByte(esc)
		default:
			if (c < 0x20 && c != '\t') || c == 0x7f {
				return "", "", errors.New("invalid control character in quoted string")
			}
			b.WriteByte(c)
		}
	}
	return "", "", errors.New("unterminated quoted string")
}

// hasNextRelation reports whether rel contains the RFC 8288 section 3.3
// registered "next" link relation type (SP-separated, case-insensitive).
func hasNextRelation(rel string) bool {
	for rel != "" {
		var token string
		token, rel, _ = strings.Cut(rel, " ")
		if strings.EqualFold(token, "next") {
			return true
		}
	}
	return false
}

// limitReader returns a Reader that reads from r but stops with EOF after n
// bytes. If n is less than or equal to zero, defaultMaxMetadataBytes is used.
func limitReader(r io.Reader, n int64) io.Reader {
	if n <= 0 {
		n = defaultMaxMetadataBytes
	}
	return io.LimitReader(r, n)
}

// limitSize returns ErrSizeExceedsLimit if the size of desc exceeds the limit n.
// If n is less than or equal to zero, defaultMaxMetadataBytes is used.
func limitSize(desc ocispec.Descriptor, n int64) error {
	if n <= 0 {
		n = defaultMaxMetadataBytes
	}
	if desc.Size > n {
		return fmt.Errorf(
			"content size %v exceeds MaxMetadataBytes %v: %w",
			desc.Size,
			n,
			errdef.ErrSizeExceedsLimit)
	}
	return nil
}

// decodeJSON safely reads the JSON content described by desc, and
// decodes it into v.
func decodeJSON(r io.Reader, desc ocispec.Descriptor, v any) error {
	jsonBytes, err := content.ReadAll(r, desc)
	if err != nil {
		return err
	}
	return json.Unmarshal(jsonBytes, v)
}
