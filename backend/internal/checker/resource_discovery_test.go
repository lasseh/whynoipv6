package checker

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestAddHostSchemes pins the scheme allowlist in hostSet.add. Only http and
// https can carry a resource; every other scheme (data:, javascript:,
// vbscript: and the rest) resolves to no host worth probing. Protocol-relative
// and root-relative refs inherit the base scheme, so they must still pass.
func TestAddHostSchemes(t *testing.T) {
	base, err := url.Parse("https://example.com/page")
	if err != nil {
		t.Fatalf("unparseable base: %v", err)
	}

	tests := []struct {
		name string
		raw  string
		want string // "" means the ref is discarded
	}{
		{"absolute_https", "https://cdn.example.net/app.js", "cdn.example.net"},
		{"absolute_http", "http://cdn.example.net/app.js", "cdn.example.net"},
		{"protocol_relative", "//cdn.example.net/app.js", "cdn.example.net"},
		{"uppercase_host_lowered", "https://CDN.Example.NET/app.js", "cdn.example.net"},
		{"leading_whitespace", "  https://cdn.example.net/app.js  ", "cdn.example.net"},

		{"data_uri_rejected", "data:text/css;base64,Zm9v", ""},
		{"javascript_uri_rejected", "javascript:alert(1)", ""},
		{"vbscript_uri_rejected", "vbscript:msgbox(1)", ""},
		{"mailto_rejected", "mailto:hi@example.net", ""},
		{"mixed_case_scheme_rejected", "JavaScript:alert(1)", ""},
		{"ftp_rejected", "ftp://cdn.example.net/app.js", ""},
		{"empty_rejected", "   ", ""},

		{"root_relative_is_same_domain", "/static/app.js", ""},
		{"subdomain_is_same_domain", "https://cdn.example.com/app.js", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			set := newHostSet()
			set.add(tc.raw, base, "example.com")
			hosts := set.hosts

			if tc.want == "" {
				if len(hosts) != 0 {
					t.Fatalf("add(%q) = %v, want no hosts", tc.raw, hosts)
				}
				return
			}
			if len(hosts) != 1 || hosts[0] != tc.want {
				t.Fatalf("add(%q) = %v, want [%s]", tc.raw, hosts, tc.want)
			}
		})
	}
}

// TestExtractHostsLongBase: only the base's scheme and host take part in
// resolving references, from <base> and from the page's own URL alike.
func TestExtractHostsLongBase(t *testing.T) {
	longPath := strings.Repeat("a/", 100_000)
	page := `<img src="https://cdn.example.net/a.png"><img srcset="` + strings.Repeat("x,", 100_000) + `">`

	for name, tc := range map[string]struct{ pageURL, body string }{
		"base_tag": {"https://example.com/", `<base href="https://assets.example.org/` + longPath + `">` + page},
		"page_url": {"https://example.com/" + longPath, page},
	} {
		t.Run(name, func(t *testing.T) {
			pageURL, err := url.Parse(tc.pageURL)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan []string, 1)
			go func() { done <- extractExternalHosts([]byte(tc.body), pageURL, "example.com") }()
			select {
			case hosts := <-done:
				if !slices.Contains(hosts, "cdn.example.net") {
					t.Errorf("hosts = %v, want cdn.example.net among them", hosts)
				}
				if name == "base_tag" && !slices.Contains(hosts, "assets.example.org") {
					t.Errorf("hosts = %v, want the base host among them", hosts)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("extraction did not finish in 10s")
			}
		})
	}
}

// TestExtractHostsSkipsOverlongHost: a name too long to canonicalize is never
// stored.
func TestExtractHostsSkipsOverlongHost(t *testing.T) {
	pageURL, _ := url.Parse("https://example.com/")
	page := `<img src="https://` + strings.Repeat("a", resourceMaxHostLen) + `.example.net/x.png">` +
		`<img src="https://cdn.example.net/a.png">`
	if hosts := extractExternalHosts([]byte(page), pageURL, "example.com"); !slices.Equal(hosts, []string{"cdn.example.net"}) {
		t.Errorf("got %d hosts, want only cdn.example.net", len(hosts))
	}
}
