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

package errcode

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func mustParseURL(t *testing.T, rawURL string) *url.URL {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("url.Parse(%q) error = %v", rawURL, err)
	}
	return u
}

func TestRequestError_Error(t *testing.T) {
	inner := errors.New("basic credential not found")
	u := mustParseURL(t, "https://registry.example/v2/repo/manifests/v1")
	tests := []struct {
		name string
		err  *RequestError
		want string
	}{
		{
			name: "same text as the request line it replaces",
			err:  &RequestError{Method: "GET", URL: u, Err: inner},
			want: fmt.Errorf("%s %q: %w", "GET", u, inner).Error(),
		},
		{
			name: "user info is redacted",
			err: &RequestError{
				Method: "GET",
				URL:    mustParseURL(t, "https://user:secret@registry.example/v2/"),
				Err:    inner,
			},
			want: `GET "https://user:xxxxx@registry.example/v2/": basic credential not found`,
		},
		{
			name: "nil URL",
			err:  &RequestError{Method: "GET", Err: inner},
			want: `GET "": basic credential not found`,
		},
		{
			name: "nil Err",
			err:  &RequestError{Method: "GET", URL: u},
			want: `GET "https://registry.example/v2/repo/manifests/v1"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("RequestError.Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRequestError_Error_doesNotLeakPassword(t *testing.T) {
	err := &RequestError{
		Method: "POST",
		URL:    mustParseURL(t, "https://user:secret@registry.example/token"),
		Err:    errors.New("empty token returned"),
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("RequestError.Error() = %q, leaks the password", err.Error())
	}
}

func TestRequestError_Unwrap(t *testing.T) {
	sentinel := errors.New("sentinel")
	u := mustParseURL(t, "https://registry.example/v2/")
	reqErr := &RequestError{Method: "GET", URL: u, Err: fmt.Errorf("detail: %w", sentinel)}

	tests := []struct {
		name string
		err  error
	}{
		{name: "direct", err: reqErr},
		{name: "wrapped", err: fmt.Errorf("outer: %w", reqErr)},
		{name: "joined", err: errors.Join(errors.New("other"), reqErr)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !errors.Is(tt.err, sentinel) {
				t.Errorf("errors.Is(%v, sentinel) = false, want true", tt.err)
			}
			var got *RequestError
			if !errors.As(tt.err, &got) {
				t.Fatalf("errors.As(%v, *RequestError) = false, want true", tt.err)
			}
			if got.Method != "GET" || got.URL != u {
				t.Errorf("errors.As got Method %q URL %v, want GET %v", got.Method, got.URL, u)
			}
		})
	}
}

func TestRequestError_Unwrap_twoWrappedErrors(t *testing.T) {
	first := errors.New("first")
	second := errors.New("second")
	err := &RequestError{
		Method: "GET",
		URL:    mustParseURL(t, "https://registry.example/v2/"),
		Err:    fmt.Errorf("%w: %w", first, second),
	}
	if !errors.Is(err, first) || !errors.Is(err, second) {
		t.Errorf("errors.Is did not reach both wrapped errors of %v", err)
	}
}

func TestRequestError_Unwrap_errorResponse(t *testing.T) {
	resp := &ErrorResponse{
		Method:     "GET",
		URL:        mustParseURL(t, "https://auth.example/token"),
		StatusCode: 401,
		Errors:     Errors{{Code: ErrorCodeUnauthorized, Message: "authentication required"}},
	}
	err := &RequestError{
		Method: "GET",
		URL:    mustParseURL(t, "https://registry.example/v2/"),
		Err:    resp,
	}
	var gotResp *ErrorResponse
	if !errors.As(err, &gotResp) || gotResp != resp {
		t.Errorf("errors.As(%v, *ErrorResponse) did not return the wrapped response", err)
	}
	var gotCode Error
	if !errors.As(err, &gotCode) || gotCode.Code != ErrorCodeUnauthorized {
		t.Errorf("errors.As(%v, Error) did not reach the error code", err)
	}
}

func TestErrorResponse_Error_redactsPasswordAndHandlesNilURL(t *testing.T) {
	err := &ErrorResponse{
		Method:     "GET",
		URL:        mustParseURL(t, "https://user:secret@registry.example/v2/"),
		StatusCode: 401,
	}
	if got := err.Error(); strings.Contains(got, "secret") || !strings.Contains(got, "user:xxxxx@registry.example") {
		t.Errorf("ErrorResponse.Error() = %q, want password redacted", got)
	}
	nilURL := &ErrorResponse{Method: "GET", StatusCode: 500}
	if got, want := nilURL.Error(), `GET "": response status code 500: Internal Server Error`; got != want {
		t.Errorf("ErrorResponse.Error() with nil URL = %q, want %q", got, want)
	}
}
