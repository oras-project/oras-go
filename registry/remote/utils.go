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
	"net/url"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
)

// defaultMaxMetadataBytes specifies the default limit on how many response
// bytes are allowed in the server's response to the metadata APIs.
// See also: Repository.MaxMetadataBytes
var defaultMaxMetadataBytes int64 = 4 * 1024 * 1024 // 4 MiB

// errNoLink is returned by parseLink() when the response has no link to
// follow. Paginated listings treat that as the end of the result.
var errNoLink = errors.New("no Link header in response")

// parseLink returns the same-origin target URL of the first RFC 8288 "next"
// link from the response's "Link" header fields, or errNoLink if none is
// present. For backwards compatibility, when no link-value carries a "rel"
// parameter, the first link-value is followed as the next link, including
// when a later entry is malformed. Malformed link-values are skipped when a
// valid "next" link appears later; otherwise the first parse error is
// returned. A cross-origin or unparseable selected target returns an error.
//
// References:
//   - https://www.rfc-editor.org/rfc/rfc8288#section-3
//   - https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#listing-tags
func parseLink(resp *http.Response) (string, error) {
	headers := resp.Header.Values("Link")
	if len(headers) == 0 {
		return "", errNoLink
	}
	var (
		firstErr        error
		sawRel          bool
		unlabeledTarget string
		hasUnlabeled    bool
	)
	for _, header := range headers {
		res := scanLinkHeader(header)
		if res.sawRel {
			sawRel = true
		}
		// A link with no rel already chosen must survive a malformed entry
		// in a later Link header. An error that comes first still stands.
		if res.firstErr != nil && firstErr == nil && !hasUnlabeled {
			firstErr = res.firstErr
		}
		if res.foundNext {
			return resolveLinkTarget(resp, res.nextTarget)
		}
		if res.hasUnlabeled && !hasUnlabeled {
			unlabeledTarget = res.unlabeledTarget
			hasUnlabeled = true
		}
	}
	if firstErr != nil {
		return "", firstErr
	}
	if !sawRel && hasUnlabeled {
		return resolveLinkTarget(resp, unlabeledTarget)
	}
	return "", errNoLink
}

func resolveLinkTarget(resp *http.Response, target string) (string, error) {
	linkURL, err := resp.Request.URL.Parse(target)
	if err != nil {
		return "", err
	}
	// The Link header value is controlled by the (potentially malicious)
	// registry. Restrict pagination to the same origin as the originating
	// request so that a registry cannot redirect pagination to an arbitrary
	// host and turn a listing call into a server-side request forgery.
	if !isSameOrigin(resp.Request.URL, linkURL) {
		return "", fmt.Errorf("invalid next link %q: not the same origin as %q", target, resp.Request.URL)
	}
	return linkURL.String(), nil
}

type linkScanResult struct {
	nextTarget      string
	foundNext       bool
	sawRel          bool
	unlabeledTarget string
	hasUnlabeled    bool
	firstErr        error
}

// scanLinkHeader scans an RFC 8288 Link header field value for the first
// link-value whose "rel" parameter includes the "next" relation type, skipping
// malformed link-values so a later valid "next" link can still be found.
func scanLinkHeader(header string) linkScanResult {
	var res linkScanResult
	recordErr := func(err error) {
		// Keep a valid link that has no rel when a later entry is malformed.
		if res.firstErr == nil && !res.hasUnlabeled {
			res.firstErr = err
		}
	}
	rest := trimLinkOWS(header)
	// Bound the header quoted in errors, as it is formatted per malformed entry.
	// Discarded errors still format it, including after an unlabeled link.
	if len(header) > 256 {
		header = header[:256] + "..."
	}
	for rest != "" {
		if rest[0] == ',' {
			rest = trimLinkOWS(rest[1:])
			continue
		}
		if rest[0] != '<' {
			recordErr(fmt.Errorf("invalid next link %q: missing '<'", header))
			rest = skipToNextLinkValue(rest)
			continue
		}
		// Stop at the next '<' or '>' so a run of "<,<,…" is not rescanned
		// to a final '>' for every entry.
		end := strings.IndexAny(rest[1:], "<>")
		if end == -1 {
			recordErr(fmt.Errorf("invalid next link %q: missing '>'", header))
			break
		}
		linkTarget, delim := rest[1:end+1], rest[end+1]
		if delim == '<' {
			recordErr(fmt.Errorf("invalid next link %q: unexpected '<' in target", header))
			rest = skipToNextLinkValue(rest[1:])
			continue
		}
		rest = trimLinkOWS(rest[end+2:])

		var relSeen, isNext bool
		var parseErr error
		// Parse link parameters leniently until the next link-value (','),
		// tolerating omitted ';' separators (e.g. `<url> rel="next"`) and
		// trailing tokens (e.g. `rel="next" extra`) for backwards
		// compatibility with non-strict registries.
		for rest != "" && rest[0] != ',' {
			if rest[0] == ';' {
				rest = trimLinkOWS(rest[1:])
				continue
			}
			if rest[0] == '"' {
				var nextRest string
				_, nextRest, parseErr = parseLinkQuotedString(rest)
				if parseErr != nil {
					parseErr = fmt.Errorf("invalid next link %q: %w", header, parseErr)
					break
				}
				rest = trimLinkOWS(nextRest)
				continue
			}
			nameEnd := strings.IndexAny(rest, " \t=;,\"")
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
					var nextRest string
					val, nextRest, parseErr = parseLinkQuotedString(rest)
					if parseErr != nil {
						parseErr = fmt.Errorf("invalid next link %q: %w", header, parseErr)
						break
					}
					rest = trimLinkOWS(nextRest)
				} else {
					valEnd := strings.IndexAny(rest, " \t;,\"")
					if valEnd == -1 {
						val, rest = rest, ""
					} else {
						val, rest = rest[:valEnd], trimLinkOWS(rest[valEnd:])
					}
					if val == "" && strings.EqualFold(name, "rel") {
						parseErr = fmt.Errorf("invalid next link %q: empty parameter value", header)
						break
					}
				}
			}
			// RFC 8288 section 3.3: occurrences of "rel" after the first in a
			// link-value must be ignored; multiple space-separated relation types
			// are only permitted inside a quoted-string.
			if !relSeen && strings.EqualFold(name, "rel") {
				relSeen = true
				if quoted {
					isNext = hasNextRelation(val)
				} else {
					isNext = strings.EqualFold(strings.Trim(val, "'"), "next")
				}
			}
		}
		// A parameter error after rel="next" must not reject a link that
		// listings already followed. Errors before that still skip the entry.
		if parseErr != nil && !isNext {
			recordErr(parseErr)
			rest = skipToNextLinkValue(rest)
			continue
		}
		if rest != "" {
			rest = trimLinkOWS(rest[1:])
		}
		if relSeen {
			res.sawRel = true
		}
		if isNext {
			res.nextTarget = linkTarget
			res.foundNext = true
			return res
		}
		if !relSeen && !res.hasUnlabeled {
			res.unlabeledTarget = linkTarget
			res.hasUnlabeled = true
		}
	}
	return res
}

// skipToNextLinkValue advances past a malformed link-value to the start of the
// next comma-separated element, ignoring commas inside quoted strings.
func skipToNextLinkValue(s string) string {
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inQuote && i+1 < len(s) {
				i++
			}
		case '"':
			inQuote = !inQuote
		case ',':
			if !inQuote {
				return trimLinkOWS(s[i+1:])
			}
		}
	}
	return ""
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

// isSameOrigin reports whether the two URLs share the same origin, that is the
// same scheme, host, and port (with the default port applied for http/https).
func isSameOrigin(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	return canonicalHostPort(a) == canonicalHostPort(b)
}

// canonicalHostPort returns the lower-cased "host:port" of u, filling in the
// default port for the http and https schemes when none is present.
func canonicalHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return strings.ToLower(u.Hostname()) + ":" + port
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
