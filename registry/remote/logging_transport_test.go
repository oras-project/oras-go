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
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
)

// roundTripFunc is an http.RoundTripper backed by a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNewLoggingTransport_Defaults(t *testing.T) {
	lt := NewLoggingTransport(nil, nil)
	if lt.inner == nil {
		t.Error("inner should default to http.DefaultTransport")
	}
	if lt.logger == nil {
		t.Error("logger should default to slog.Default()")
	}
}

func TestLoggingTransport_RoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("token"); got != "query-secret" {
			t.Errorf("query token = %q, want query-secret", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	lt := NewLoggingTransport(http.DefaultTransport, logger)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"?token=query-secret", nil)
	req.Header.Set("Cookie", "session=cookie-secret")
	req.Header.Set("Proxy-Authorization", "Bearer proxy-secret")
	resp, err := lt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() error = %v", err)
	}
	defer resp.Body.Close()

	// Body must still be readable after LoggingTransport consumed it for logging.
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(body) != `{"status":"ok"}` {
		t.Errorf("body = %q, want %q", body, `{"status":"ok"}`)
	}
	for _, secret := range []string{"query-secret", "cookie-secret", "proxy-secret"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("logs contain sensitive value %q", secret)
		}
	}
}

func TestLoggingTransport_RoundTrip_AdditionalSensitiveHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Response-Secret", "response-secret")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// The names are matched case-insensitively.
	lt := NewLoggingTransport(http.DefaultTransport, logger)
	lt.SensitiveHeaders = []string{"x-api-key", "X-RESPONSE-SECRET"}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("X-Api-Key", "api-key-secret")
	req.Header.Set("Authorization", "Bearer auth-secret")
	req.Header.Set("X-Trace-Id", "trace-visible")
	resp, err := lt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() error = %v", err)
	}
	defer resp.Body.Close()

	out := logs.String()
	for _, secret := range []string{"api-key-secret", "response-secret", "auth-secret"} {
		if strings.Contains(out, secret) {
			t.Errorf("logs contain sensitive value %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "trace-visible") {
		t.Errorf("logs should keep the value of a header that is not sensitive:\n%s", out)
	}
}

func TestFormatHeaders_ExtraScrubbing(t *testing.T) {
	h := http.Header{
		"Authorization": {"Bearer secret"},
		"X-Api-Key":     {"api-key-secret"},
		"Content-Type":  {"application/json"},
	}
	out := formatHeaders(h, []string{"x-api-key"})
	if strings.Contains(out, "api-key-secret") {
		t.Error("X-Api-Key value should be scrubbed")
	}
	if strings.Contains(out, "Bearer secret") {
		t.Error("Authorization value should still be scrubbed")
	}
	if !strings.Contains(out, "application/json") {
		t.Error("Content-Type value should be present")
	}
}

func TestLoggingTransport_RoundTrip_CredentialBodyRedacted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"refresh_token":"rt-abc123","token_type":"bearer"}`))
	}))
	defer srv.Close()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	lt := NewLoggingTransport(http.DefaultTransport, logger)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := lt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() error = %v", err)
	}
	defer resp.Body.Close()

	if strings.Contains(logs.String(), "rt-abc123") {
		t.Errorf("logs should not contain refresh_token value, got:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "redacted") {
		t.Errorf("logs should mention redacted body, got:\n%s", logs.String())
	}
}

func TestLoggingTransport_RoundTrip_Error(t *testing.T) {
	wantErr := io.ErrUnexpectedEOF
	inner := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, wantErr
	})
	lt := NewLoggingTransport(inner, slog.Default())
	req, _ := http.NewRequest(http.MethodGet, "http://example.com", nil)
	_, err := lt.RoundTrip(req)
	if err != wantErr {
		t.Errorf("RoundTrip() error = %v, want %v", err, wantErr)
	}
}

func TestLoggingTransport_RoundTrip_DebugDisabledDoesNotReadBody(t *testing.T) {
	payload := `{"status":"ok"}`
	body := &trackingReadCloser{Reader: strings.NewReader(payload)}
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       body,
			Request:    req,
		}, nil
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo}))
	lt := NewLoggingTransport(inner, logger)
	req, _ := http.NewRequest(http.MethodGet, "http://example.com", nil)

	resp, err := lt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() error = %v", err)
	}
	defer resp.Body.Close()
	if body.reads != 0 {
		t.Fatalf("response body read %d times with debug logging disabled, want 0", body.reads)
	}

	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(got) != payload {
		t.Errorf("body = %q, want %q", got, payload)
	}
}

type trackingReadCloser struct {
	io.Reader
	reads int
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	r.reads++
	return r.Reader.Read(p)
}

func (*trackingReadCloser) Close() error {
	return nil
}

func TestLoggingTransport_RoundTrip_RedirectRedactsLocationAndSkipsBody(t *testing.T) {
	const redirectBody = `<a href="https://bucket.s3.amazonaws.com/blob?X-Amz-Signature=body-secret">Redirect body payload</a>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://bucket.s3.amazonaws.com/blob?X-Amz-Credential=cred&X-Amz-Signature=secret-sig#frag")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = w.Write([]byte(redirectBody))
	}))
	defer srv.Close()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	lt := NewLoggingTransport(http.DefaultTransport, logger)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Referer", "https://user:refpass@example.com/origin?token=ref-secret")
	resp, err := lt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() error = %v", err)
	}
	defer resp.Body.Close()

	// Redirect body must still be readable by the caller.
	gotBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if string(gotBody) != redirectBody {
		t.Errorf("body = %q, want %q", gotBody, redirectBody)
	}

	out := logs.String()
	for _, forbidden := range []string{"secret-sig", "X-Amz-Signature", "X-Amz-Credential", "#frag", "body-secret", "Redirect body payload", "refpass", "ref-secret"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("logs should not contain %q:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "https://bucket.s3.amazonaws.com/blob") {
		t.Errorf("logs should contain redacted Location URL:\n%s", out)
	}
	if !strings.Contains(out, "https://user:xxxxx@example.com/origin") {
		t.Errorf("logs should contain redacted Referer URL:\n%s", out)
	}
	if !strings.Contains(out, "Response body not printed for redirect") {
		t.Errorf("logs should note redirect body was not printed:\n%s", out)
	}
}

func TestFormatHeaders_URLHeaders(t *testing.T) {
	tests := []struct {
		name      string
		header    http.Header
		extra     []string
		want      string
		forbidden []string
	}{
		{
			name:      "Location strips query and fragment",
			header:    http.Header{"Location": {"https://bucket.s3.amazonaws.com/v2/blob?X-Amz-Signature=secret#section"}},
			want:      `"Location": "https://bucket.s3.amazonaws.com/v2/blob"`,
			forbidden: []string{"secret", "X-Amz-Signature", "?", "#section"},
		},
		{
			name:      "Location redacts userinfo password",
			header:    http.Header{"Location": {"https://user:pass@host.example/v2/repo/blobs/sha256:abc?token=secret"}},
			want:      `"Location": "https://user:xxxxx@host.example/v2/repo/blobs/sha256:abc"`,
			forbidden: []string{"pass", "secret", "?"},
		},
		{
			name:      "relative Location keeps path and drops query",
			header:    http.Header{"Location": {"/v2/foo/blobs/uploads/uuid-1234?_state=secret&digest=sha256:abc"}},
			want:      `"Location": "/v2/foo/blobs/uploads/uuid-1234"`,
			forbidden: []string{"secret", "_state", "?"},
		},
		{
			name:      "unparseable Location becomes stars",
			header:    http.Header{"Location": {"://not-a-valid-url?secret=val"}},
			want:      `"Location": "*****"`,
			forbidden: []string{"not-a-valid-url", "secret"},
		},
		{
			name:      "Content-Location redacts query and password",
			header:    http.Header{"Content-Location": {"https://user:pass@example.com/resource?sig=secret"}},
			want:      `"Content-Location": "https://user:xxxxx@example.com/resource"`,
			forbidden: []string{"pass", "secret", "?"},
		},
		{
			name:      "Referer redacts query and password",
			header:    http.Header{"Referer": {"https://user:pass@example.com/page?code=secret"}},
			want:      `"Referer": "https://user:xxxxx@example.com/page"`,
			forbidden: []string{"pass", "secret", "?"},
		},
		{
			name:      "sensitive list overrides URL redaction",
			header:    http.Header{"Location": {"https://example.com/private/path?sig=secret"}},
			extra:     []string{"location"},
			want:      `"Location": "*****"`,
			forbidden: []string{"example.com", "private", "secret"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := formatHeaders(tt.header, tt.extra)
			if !strings.Contains(out, tt.want) {
				t.Errorf("formatHeaders() = %q, want substring %q", out, tt.want)
			}
			for _, f := range tt.forbidden {
				if strings.Contains(out, f) {
					t.Errorf("formatHeaders() = %q, should not contain %q", out, f)
				}
			}
		})
	}
}

func TestFormatResponseBody_RedirectSkipped(t *testing.T) {
	for _, code := range []int{
		http.StatusMultipleChoices,
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	} {
		payload := "https://bucket.s3.amazonaws.com/blob?X-Amz-Signature=secret"
		body := &trackingReadCloser{Reader: strings.NewReader(payload)}
		resp := &http.Response{
			StatusCode: code,
			Header:     http.Header{"Content-Type": {"text/plain"}},
			Body:       body,
		}
		out := formatResponseBody(resp)
		if !strings.Contains(out, "Response body not printed for redirect") {
			t.Errorf("status %d: got %q, want redirect notice", code, out)
		}
		if strings.Contains(out, "secret") {
			t.Errorf("status %d: output leaked redirect body: %q", code, out)
		}
		if body.reads != 0 {
			t.Errorf("status %d: redirect body was read %d times, want 0", code, body.reads)
		}
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("status %d: ReadAll() error = %v", code, err)
		}
		if string(got) != payload {
			t.Errorf("status %d: body = %q, want %q", code, got, payload)
		}
	}
}

func TestFormatHeaders_Scrubbing(t *testing.T) {
	h := http.Header{
		"Authorization": {"Bearer secret"},
		"Content-Type":  {"application/json"},
		"Set-Cookie":    {"session=abc"},
	}
	out := formatHeaders(h, nil)
	if strings.Contains(out, "secret") {
		t.Error("Authorization value should be scrubbed")
	}
	if strings.Contains(out, "session=abc") {
		t.Error("Set-Cookie value should be scrubbed")
	}
	if !strings.Contains(out, "Content-Type") {
		t.Error("Content-Type should be present")
	}
}

func TestFormatHeaders_Empty(t *testing.T) {
	out := formatHeaders(http.Header{}, nil)
	if !strings.Contains(out, "Empty") {
		t.Errorf("expected empty header message, got %q", out)
	}
}

func TestFormatResponseBody_NoBody(t *testing.T) {
	resp := &http.Response{Body: http.NoBody}
	out := formatResponseBody(resp)
	if !strings.Contains(out, "No response body") {
		t.Errorf("got %q", out)
	}
}

func TestFormatResponseBody_NonPrintable(t *testing.T) {
	resp := &http.Response{
		Header: http.Header{"Content-Type": {"application/octet-stream"}},
		Body:   io.NopCloser(strings.NewReader("binary")),
	}
	out := formatResponseBody(resp)
	if !strings.Contains(out, "not printed") {
		t.Errorf("got %q", out)
	}
}

func TestFormatResponseBody_CredentialRedaction(t *testing.T) {
	resp := &http.Response{
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(`{"token":"secret"}`)),
	}
	out := formatResponseBody(resp)
	if !strings.Contains(out, "redacted") {
		t.Errorf("got %q", out)
	}
}

func TestFormatResponseBody_UnicodeEscapedCredentialKey(t *testing.T) {
	const secret = "escaped-key-secret"
	resp := &http.Response{
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(`{"access\u005ftoken":"` + secret + `"}`)),
	}
	out := formatResponseBody(resp)
	if !strings.Contains(out, "redacted") || strings.Contains(out, secret) {
		t.Errorf("got %q", out)
	}
}

func TestFormatResponseBody_BodyRestored(t *testing.T) {
	payload := `{"foo":"bar"}`
	resp := &http.Response{
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(payload)),
	}
	formatResponseBody(resp)

	// Body must be intact after formatResponseBody reads it.
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll after formatResponseBody: %v", err)
	}
	if string(got) != payload {
		t.Errorf("body after logging = %q, want %q", got, payload)
	}
}

func TestFormatResponseBody_BodyRestoredOnReadError(t *testing.T) {
	payload := `{"foo":"bar"}`
	resp := &http.Response{
		Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(io.MultiReader(
			strings.NewReader(payload),
			iotest.ErrReader(io.ErrUnexpectedEOF),
		)),
	}
	if out := formatResponseBody(resp); !strings.Contains(out, "Error reading response body") {
		t.Errorf("formatResponseBody() = %q, want a read error", out)
	}

	// The caller must see the same bytes and error as without logging.
	got, err := io.ReadAll(resp.Body)
	if err != io.ErrUnexpectedEOF {
		t.Errorf("ReadAll() error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if string(got) != payload {
		t.Errorf("body after logging = %q, want %q", got, payload)
	}
}

func TestFormatResponseBody_Truncated(t *testing.T) {
	large := strings.Repeat("a", int(loggingPayloadSizeLimit)+100)
	resp := &http.Response{
		Header: http.Header{"Content-Type": {"text/plain"}},
		Body:   io.NopCloser(strings.NewReader(large)),
	}
	out := formatResponseBody(resp)
	if !strings.Contains(out, "truncated") {
		t.Errorf("expected truncation notice, got %q", out[:50])
	}
}

func TestIsLoggableContentType(t *testing.T) {
	tests := []struct {
		ct   string
		want bool
	}{
		{"application/json", true},
		{"application/json; charset=utf-8", true},
		{"application/vnd.oci.image.manifest.v1+json", true},
		{"text/plain", true},
		{"text/html", true},
		{"application/octet-stream", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isLoggableContentType(tt.ct); got != tt.want {
			t.Errorf("isLoggableContentType(%q) = %v, want %v", tt.ct, got, tt.want)
		}
	}
}

func TestContainsCredentialFields(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "token", body: `{"token":"x"}`, want: true},
		{name: "access_token", body: `{"access_token":"x"}`, want: true},
		{name: "refresh_token", body: `{"refresh_token":"x"}`, want: true},
		{name: "id_token", body: `{"id_token":"x"}`, want: true},
		{name: "client_secret", body: `{"client_secret":"x"}`, want: true},
		{name: "password", body: `{"password":"x"}`, want: true},
		{name: "secret", body: `{"secret":"x"}`, want: true},
		{name: "mixed case key", body: `{"Refresh_Token" : "x"}`, want: true},
		{name: "whitespace before colon", body: `{"token"  : "x"}`, want: true},
		{name: "nested object", body: `{"outer":{"password":"x"}}`, want: true},
		{name: "non-credential body", body: `{"status":"ok"}`, want: false},
		{name: "refresh_token with token_type", body: `{"refresh_token":"x","token_type":"bearer"}`, want: true},
		{name: "token_type without credential keys", body: `{"token_type":"bearer"}`, want: false},
		{name: "truncated after key without colon", body: `{"refresh_token"`, want: true},
		{name: "unicode escaped underscore in access_token", body: `{"access\u005ftoken":"x"}`, want: true},
		{name: "uppercase unicode escape", body: `{"access\u005Ftoken":"x"}`, want: true},
		{name: "mixed case key with unicode escape", body: `{"Access\u005fToken":"x"}`, want: true},
		{name: "fully unicode escaped access_token key", body: `{"\u0061\u0063\u0063\u0065\u0073\u0073\u005f\u0074\u006f\u006b\u0065\u006e":"x"}`, want: true},
		{name: "unicode escaped quotes around token", body: `{\u0022token\u0022:"x"}`, want: true},
		{name: "benign unicode escape", body: `{"status":"ok\u0021"}`, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsCredentialFields(tt.body); got != tt.want {
				t.Errorf("containsCredentialFields(%q) = %v, want %v", tt.body, got, tt.want)
			}
		})
	}
}
