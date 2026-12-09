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

package properties

import (
	"crypto/tls"
	"net/http"
)

// Transport contains transport configuration of a remote registry.
type Transport struct {
	// CACert is the path to the CA certificate file for verifying the registry's certificate.
	// When set, it replaces the system roots.
	CACert string

	// CACerts is a list of paths to CA certificate files. All certificates are
	// trusted in addition to the system roots, unless CACert is set. This is
	// used by containers-certs.d discovery.
	CACerts []string

	// Cert is the path to the client certificate file for mutual TLS authentication.
	Cert string

	// Key is the path to the client private key file for mutual TLS authentication.
	Key string

	// Insecure allows connections to registries with invalid or self-signed certificates.
	// When true, TLS certificate verification is skipped.
	Insecure bool

	// CurvePreferences lists the TLS key exchanges to offer, as in
	// [tls.Config.CurvePreferences]. For example, set it to offer the pure
	// ML-KEM-1024 key exchange that CNSA 2.0 specifies, which Go does not offer
	// by default, or to offer only post-quantum key exchanges. It applies to
	// every TLS handshake the client makes: with the registry, with hosts the
	// registry redirects to, and with an HTTPS proxy. If empty, the base
	// transport's TLS config, or Go's defaults, decide. A non-empty list
	// replaces Go's defaults, including the hybrid X25519MLKEM768, so list it
	// to keep it.
	//
	// The base transport must be an *http.Transport that has no DialTLSContext
	// or DialTLS of its own; otherwise building a client returns an error.
	CurvePreferences []tls.CurveID

	// PlainHTTP forces the use of HTTP instead of HTTPS when connecting to the registry.
	PlainHTTP bool

	// HeaderFlags contains custom HTTP headers to include in requests to the registry.
	// The key is the header name and the value is the header value.
	//
	// Deprecated: HeaderFlags holds only one value per header name. Use Header.
	HeaderFlags map[string]string

	// Header contains custom HTTP headers to include in requests to the registry.
	// A header name may carry multiple values. When both Header and HeaderFlags
	// are set, values from Header are added after those from HeaderFlags.
	Header http.Header

	// UploadHTTPVersion is the HTTP version used for requests that carry blob
	// content in a blob upload: "1.1" or "2". Other requests are not affected.
	// If empty, "1.1" is used.
	UploadHTTPVersion string
}
