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
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/errdef"
)

func Test_parseLink(t *testing.T) {
	tests := []struct {
		name           string
		url            string
		header         string
		want           string
		wantErr        bool
		wantErrContain string
	}{
		{
			name:   "catalog",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>; rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "list tag",
			url:    "https://localhost:5000/v2/hello-world/tags/list",
			header: `</v2/hello-world/tags/list?last=latest&n=1>; rel="next"`,
			want:   "https://localhost:5000/v2/hello-world/tags/list?last=latest&n=1",
		},
		{
			name:   "same origin, absolute URL",
			url:    "https://localhost:5000/v2/_catalog",
			header: `<https://localhost:5000/v2/_catalog?last=alpine&n=1>; rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:    "cross-origin, different host",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<https://localhost:5001/v2/_catalog?last=alpine&n=1>; rel="next"`,
			wantErr: true,
		},
		{
			name:    "cross-origin, metadata endpoint (SSRF)",
			url:     "https://registry.example.com/v2/_catalog",
			header:  `<http://169.254.169.254/latest/meta-data/>; rel="next"`,
			wantErr: true,
		},
		{
			name:    "cross-origin, scheme downgrade",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<http://localhost:5000/v2/_catalog?last=alpine&n=1>; rel="next"`,
			wantErr: true,
		},
		{
			name:    "cross-origin, different port",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<https://localhost:6000/v2/_catalog?last=alpine&n=1>; rel="next"`,
			wantErr: true,
		},
		{
			name:    "cross-origin, scheme-relative URL",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<//evil.example/v2/_catalog?last=alpine&n=1>; rel="next"`,
			wantErr: true,
		},
		{
			name:    "invalid header, missing <",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `/v2/_catalog>`,
			wantErr: true,
		},
		{
			name:    "invalid header, missing >",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `</v2/_catalog`,
			wantErr: true,
		},
		{
			name:    "invalid header, unterminated quoted parameter",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `</v2/_catalog?last=alpine&n=1>; rel="next`,
			wantErr: true,
		},
		{
			name:   "lenient header, missing semicolon before rel=next",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1> rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "lenient header, trailing token after quoted rel=next",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>; rel="next" extra`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "lenient header, missing semicolon and trailing token",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1> rel="next" extra`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "lenient header, unquoted rel=next with trailing token",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>; rel=next extra`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "lenient header, trailing quoted token after rel=next",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>; rel="next" "extra"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:    "cross-origin lenient next link is still rejected",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<https://evil.example/v2/_catalog?last=alpine&n=1> rel="next" extra`,
			wantErr: true,
		},
		{
			name:    "invalid header, empty unquoted parameter value",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `</v2/_catalog?last=alpine&n=1>; rel=`,
			wantErr: true,
		},
		{
			name:   "empty unrelated parameter before rel=next",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>; title=; rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "unterminated parameter after rel=next is still followed",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>; rel="next"; title="bad`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "single-quoted rel=next",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>; rel='next'`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "unlabeled link followed by garbage",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/_catalog?last=alpine&n=1>, garbage`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:    "invalid header, control character in quoted parameter",
			url:     "https://localhost:5000/v2/_catalog",
			header:  "</v2/_catalog?last=alpine&n=1>; rel=\"next\x00\"",
			wantErr: true,
		},
		{
			name:    "invalid header, escaped control character in quoted parameter",
			url:     "https://localhost:5000/v2/_catalog",
			header:  "</v2/_catalog?last=alpine&n=1>; rel=\"\\\x7f\"",
			wantErr: true,
		},
		{
			name:    "invalid header, trailing escape in quoted parameter",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `</v2/_catalog?last=alpine&n=1>; rel="next\`,
			wantErr: true,
		},
		{
			name:    "invalid header, malformed target URL",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<://bad-url>; rel="next"`,
			wantErr: true,
		},
		{
			name:   "malformed entry before valid next link is skipped",
			url:    "https://localhost:5000/v2/_catalog",
			header: `malformed, </v2/_catalog?last=alpine&n=1>; rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "malformed entry with quoted comma before valid next link is skipped",
			url:    "https://localhost:5000/v2/_catalog",
			header: `malformed "a\",b", </v2/_catalog?last=alpine&n=1>; rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "unclosed target before valid next link is skipped",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/broken, </v2/_catalog?last=alpine&n=1>; rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:           "invalid header, double '<' in target URI is rejected",
			url:            "https://localhost:5000/v2/_catalog",
			header:         `<</v2/_catalog?last=alpine&n=1>; rel="next"`,
			wantErr:        true,
			wantErrContain: "unexpected '<' in target",
		},
		{
			name:           "invalid header, stray '<' inside target URI is rejected",
			url:            "https://localhost:5000/v2/_catalog",
			header:         `</v2/_catalog<extra>; rel="next"`,
			wantErr:        true,
			wantErrContain: "unexpected '<' in target",
		},
		{
			name:   "trailing token on unrelated entry before valid next link is skipped",
			url:    "https://localhost:5000/v2/_catalog",
			header: `</v2/broken> garbage, </v2/_catalog?last=alpine&n=1>; rel="next"`,
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:   "malformed standalone quoted token on unrelated entry before valid next link is skipped",
			url:    "https://localhost:5000/v2/_catalog",
			header: "</v2/broken> \"bad\x00\", </v2/_catalog?last=alpine&n=1>; rel=\"next\"",
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:    "unterminated standalone quoted token does not split on comma to spoof next link",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `</v2/broken> "unterminated, </v2/_catalog?last=alpine&n=1>; rel=next`,
			wantErr: true,
		},
		{
			name:   "malformed quoted param on unrelated entry before valid next link is skipped",
			url:    "https://localhost:5000/v2/_catalog",
			header: "</v2/broken>; title=\"bad\x00\", </v2/_catalog?last=alpine&n=1>; rel=\"next\"",
			want:   "https://localhost:5000/v2/_catalog?last=alpine&n=1",
		},
		{
			name:    "unterminated quote does not split on comma to spoof next link",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `</v2/broken>; title="unterminated, </v2/_catalog?last=alpine&n=1>; rel=next`,
			wantErr: true,
		},
		{
			name:    "malformed entry followed only by prev returns error",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `malformed, </v2/_catalog?last=a&n=1>; rel="prev"`,
			wantErr: true,
		},
		{
			name:    "malformed entry alongside unlabeled link returns error",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `malformed, </v2/_catalog?last=a&n=1>`,
			wantErr: true,
		},
		{
			name:    "cross-origin lone link without rel is rejected",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<https://evil.example/v2/_catalog?last=a&n=1>`,
			wantErr: true,
		},
		{
			name:    "cross-origin first link among multiple links without rel is rejected",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `<https://evil.example/v2/_catalog?last=a&n=1>, </v2/_catalog?last=b&n=1>`,
			wantErr: true,
		},
		{
			name:    "cross-origin next link after same-origin prev link is rejected",
			url:     "https://localhost:5000/v2/_catalog",
			header:  `</v2/_catalog?last=a&n=1>; rel="prev", <https://evil.example/v2/_catalog?last=b&n=1>; rel="next"`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, err := url.Parse(tt.url)
			if err != nil {
				t.Errorf("fail to parse url in the test case: %v", err)
			}
			resp := &http.Response{
				Request: &http.Request{
					URL: url,
				},
				Header: http.Header{
					"Link": []string{tt.header},
				},
			}
			got, err := parseLink(resp)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseLink() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErrContain != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrContain)) {
				t.Errorf("parseLink() error = %v, want substring %q", err, tt.wantErrContain)
				return
			}
			if got != tt.want {
				t.Errorf("parseLink() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_parseLink_RFC8288(t *testing.T) {
	baseURL, err := url.Parse("https://localhost:5000/v2/hello-world/tags/list")
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	tests := []struct {
		name    string
		headers []string
		want    string
		wantErr error
	}{
		{
			name:    "no Link header",
			headers: nil,
			wantErr: errNoLink,
		},
		{
			name:    "empty and whitespace Link headers",
			headers: []string{"", " \t ", ", ,"},
			wantErr: errNoLink,
		},
		{
			name:    "only rel=prev returns errNoLink",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev"`},
			wantErr: errNoLink,
		},
		{
			name:    "lone link without rel follows legacy fallback",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=a&n=1",
		},
		{
			name:    "multiple links without rel follow first link",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>, </v2/hello-world/tags/list?last=b&n=1>`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=a&n=1",
		},
		{
			name: "multiple Link header fields without rel follow first link",
			headers: []string{
				`</v2/hello-world/tags/list?last=a&n=1>`,
				`</v2/hello-world/tags/list?last=b&n=1>`,
			},
			want: "https://localhost:5000/v2/hello-world/tags/list?last=a&n=1",
		},
		{
			name:    "prev plus unlabeled link returns errNoLink",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev", </v2/hello-world/tags/list?last=b&n=1>`},
			wantErr: errNoLink,
		},
		{
			name: "prev and unlabeled link in separate headers returns errNoLink",
			headers: []string{
				`</v2/hello-world/tags/list?last=a&n=1>; rel="prev"`,
				`</v2/hello-world/tags/list?last=b&n=1>`,
			},
			wantErr: errNoLink,
		},
		{
			name:    "unlabeled link followed by explicit rel=next picks next",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>`, `</v2/hello-world/tags/list?last=c&n=1>; rel="next"`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "malformed first Link header field is skipped when later field has rel=next",
			headers: []string{`malformed-header`, `</v2/hello-world/tags/list?last=c&n=1>; rel="next"`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name: "unterminated quote in first Link header field is skipped when later field has rel=next",
			headers: []string{
				`</v2/broken>; rel="unterminated`,
				`</v2/hello-world/tags/list?last=c&n=1>; rel="next"`,
			},
			want: "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "comma-separated prev then next picks next",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev", </v2/hello-world/tags/list?last=c&n=1>; rel="next"`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name: "multiple Link header fields prev then next picks next",
			headers: []string{
				`</v2/hello-world/tags/list?last=a&n=1>; rel="prev"`,
				`</v2/hello-world/tags/list?last=c&n=1>; rel="next"`,
			},
			want: "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "unquoted rel token",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel=prev, </v2/hello-world/tags/list?last=c&n=1>; rel=next`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "lone link with valueless non-rel parameter follows legacy fallback",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; crossorigin`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=a&n=1",
		},
		{
			name:    "valueless parameter on non-next link returns errNoLink",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev"; crossorigin`},
			wantErr: errNoLink,
		},
		{
			name:    "case-insensitive rel parameter name and relation type",
			headers: []string{`</v2/hello-world/tags/list?last=c&n=1>; REL="NEXT"`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "multiple space-separated relation types containing next",
			headers: []string{`</v2/hello-world/tags/list?last=c&n=1>; rel="prefetch next"`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "relation type substring and trailing space do not match next",
			headers: []string{`</v2/hello-world/tags/list?last=c&n=1>; rel="next-page "`},
			wantErr: errNoLink,
		},
		{
			name:    "duplicate rel parameter ignores occurrences after first per RFC 8288 §3.3",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev"; rel="next"`},
			wantErr: errNoLink,
		},
		{
			name:    "valueless rel parameter before rel=next is ignored as empty first rel per RFC 8288 §3.3",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel; rel="next"`},
			wantErr: errNoLink,
		},
		{
			name:    "leading OWS, empty list element, trailing semicolon, and valueless parameter",
			headers: []string{" \t, </v2/hello-world/tags/list?last=c&n=1>; crossorigin; ; rel = \"next\"; "},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "quoted parameter with comma, semicolon, and escaped quotes does not spoof next link",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev"; title="a, </v2/evil>; rel=\"next\""`},
			wantErr: errNoLink,
		},
		{
			name:    "quoted-pair in rel parameter value per RFC 9110 §5.6.4",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev", </v2/hello-world/tags/list?last=c&n=1>; rel="\n\e\x\t"`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "non-next cross-origin link is ignored while same-origin next link is returned",
			headers: []string{`<https://docs.example.org/api>; rel="describedby", </v2/hello-world/tags/list?last=c&n=1>; rel="next"`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name: "describedby and next on separate Link lines follows next",
			headers: []string{
				`<https://docs.example/api>; rel="describedby"`,
				`</v2/hello-world/tags/list?last=c&n=1>; rel="next"`,
			},
			want: "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "lenient rel=prev without semicolon returns errNoLink",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1> rel="prev"`},
			wantErr: errNoLink,
		},
		{
			name:    "lenient rel=prev with trailing token returns errNoLink",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev" extra`},
			wantErr: errNoLink,
		},
		{
			name:    "lenient comma-separated prev then next without semicolons picks next",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1> rel="prev", </v2/hello-world/tags/list?last=c&n=1> rel="next" extra`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name:    "unquoted multiple relation types ignores trailing next token per RFC 8288 §3.3",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel=prefetch next`},
			wantErr: errNoLink,
		},
		{
			name:    "lone link with trailing token and no rel follows legacy fallback",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1> extra`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=a&n=1",
		},
		{
			name:    "standalone quoted token with comma on prev link does not spoof next link",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; rel="prev" "a, </v2/evil>; rel=\"next\""`},
			wantErr: errNoLink,
		},
		{
			name:    "empty unrelated parameter before rel=prev returns errNoLink",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; title=; rel="prev"`},
			wantErr: errNoLink,
		},
		{
			name:    "lone link with empty unrelated parameter follows legacy fallback",
			headers: []string{`</v2/hello-world/tags/list?last=a&n=1>; title=`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=a&n=1",
		},
		{
			name:    "single-quoted rel=next is case-insensitive",
			headers: []string{`</v2/hello-world/tags/list?last=c&n=1>; rel='NEXT'`},
			want:    "https://localhost:5000/v2/hello-world/tags/list?last=c&n=1",
		},
		{
			name: "unlabeled link then malformed Link header follows the first link",
			headers: []string{
				`</v2/hello-world/tags/list?last=a&n=1>`,
				`garbage`,
			},
			want: "https://localhost:5000/v2/hello-world/tags/list?last=a&n=1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			for _, h := range tt.headers {
				header.Add("Link", h)
			}
			resp := &http.Response{
				Request: &http.Request{URL: baseURL},
				Header:  header,
			}
			got, err := parseLink(resp)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("parseLink() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("parseLink() = %q, want %q", got, tt.want)
			}
		})
	}
}

func Test_parseLink_ManyMalformedEntries(t *testing.T) {
	const entries = 64_000
	base, err := url.Parse("https://localhost:5000/v2/_catalog")
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	next := `</v2/_catalog?n=1>; rel="next"`
	want := "https://localhost:5000/v2/_catalog?n=1"
	tests := []struct {
		name   string
		once   string
		prefix string
	}{
		{name: "repeated unclosed targets", prefix: "<,"},
		{name: "repeated tokens missing angle brackets", prefix: "x,"},
		{name: "unlabeled link then repeated malformed entries", once: `</v2/_catalog?n=0>,`, prefix: "x,"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			b.Grow(len(tt.once) + entries*len(tt.prefix) + len(next))
			b.WriteString(tt.once)
			for i := 0; i < entries; i++ {
				b.WriteString(tt.prefix)
			}
			b.WriteString(next)
			resp := &http.Response{
				Request: &http.Request{URL: base},
				Header:  http.Header{"Link": []string{b.String()}},
			}
			start := time.Now()
			got, err := parseLink(resp)
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("parseLink() took %s", elapsed)
			}
			if err != nil {
				t.Fatalf("parseLink() error = %v", err)
			}
			if got != want {
				t.Errorf("parseLink() = %q, want %q", got, want)
			}
		})
	}
}

func TestRepository_Tags_MultiLinkPagination(t *testing.T) {
	var requests int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Add("Link", `</v2/test/tags/list?page=0>; rel="prev"`)
			w.Header().Add("Link", `</v2/test/tags/list?page=2>; rel="next"`)
			_, _ = w.Write([]byte(`{"name":"test","tags":["v1","v2"]}`))
		case "2":
			// Final page carries only rel="prev"; pagination must stop cleanly.
			w.Header().Set("Link", `</v2/test/tags/list>; rel="prev"`)
			_, _ = w.Write([]byte(`{"name":"test","tags":["v3"]}`))
		default:
			t.Errorf("unexpected pagination request: %s", r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	uri, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}
	repo, err := NewRepository(uri.Host + "/test")
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	repo.Registry.PlainHTTP = true
	repo.TagListMaxPages = 5

	var got []string
	if err := repo.Tags(context.Background(), "", func(tags []string) error {
		got = append(got, tags...)
		return nil
	}); err != nil {
		t.Fatalf("Repository.Tags() error = %v", err)
	}
	want := []string{"v1", "v2", "v3"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Repository.Tags() = %v, want %v", got, want)
	}
	if requests != 2 {
		t.Errorf("got %d HTTP requests, want 2", requests)
	}
}

func Test_limitSize(t *testing.T) {
	tests := []struct {
		name    string
		desc    ocispec.Descriptor
		n       int64
		wantErr error
	}{
		{
			name: "size within specified limit",
			desc: ocispec.Descriptor{
				Size: 1,
			},
			n:       2,
			wantErr: nil,
		},
		{
			name: "size equals specified limit",
			desc: ocispec.Descriptor{
				Size: 1,
			},
			n:       1,
			wantErr: nil,
		},
		{
			name: "size exceeds specified limit",
			desc: ocispec.Descriptor{
				Size: 2,
			},
			n:       1,
			wantErr: errdef.ErrSizeExceedsLimit,
		},
		{
			name: "size within default limit",
			desc: ocispec.Descriptor{
				Size: 4*1024*1024 - 1, // 4 MiB - 1
			},
			n:       0,
			wantErr: nil,
		},
		{
			name: "size equals default limit",
			desc: ocispec.Descriptor{
				Size: 4 * 1024 * 1024, // 4 MiB
			},
			n:       0,
			wantErr: nil,
		},
		{
			name: "size exceeds default limit",
			desc: ocispec.Descriptor{
				Size: 4*1024*1024 + 1, // 4 MiB + 1
			},
			n:       0,
			wantErr: errdef.ErrSizeExceedsLimit,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := limitSize(tt.desc, tt.n); !errors.Is(err, tt.wantErr) {
				t.Errorf("limitSize() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
