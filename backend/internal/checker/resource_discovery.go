package checker

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"
)

const (
	resourceMaxBodySize = 2 << 20 // 2MB
	// discoveryMaxRedirects preserves the previous `len(via) >= 3` policy:
	// at most two same-host hops.
	discoveryMaxRedirects = 2
	resourceMaxHosts      = 50
	// resourceMaxHostLen is domain.Canonicalize's input bound: a longer
	// name can never become a resource_host row.
	resourceMaxHostLen = 1024
)

// ResourceDiscovery finds which external hosts the page references.
// Discovery-only (01-engine.md §11.9): the hosts' AAAA status lives in the
// resource_host registry; the `resources` observation comes from the
// registry roll-up, never from this check's status.
type ResourceDiscovery struct {
	dialer  *SafeDialer
	port    string
	rootCAs *x509.CertPool
}

// NewResourceDiscovery creates a new resource_discovery checker.
func NewResourceDiscovery(dialer *SafeDialer) *ResourceDiscovery {
	return &ResourceDiscovery{dialer: dialer, port: "443"}
}

// probe is the pinned fetch; port and rootCAs are this check's test seams.
func (c *ResourceDiscovery) probe() probe {
	return probe{dialer: c.dialer, port: c.port, rootCAs: c.rootCAs}
}

func (c *ResourceDiscovery) Name() string { return NameResourceDiscovery }

func (c *ResourceDiscovery) Check(ctx context.Context, domain string, _ Kind) (Result, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Resolve AAAA records for the domain itself. Resolver trouble is
	// transient (error); only an empty answer is "no AAAA" (01 §11.9).
	ips, _, _, _, err := c.dialer.Resolver().LookupAAAA(ctx, domain)
	if err != nil {
		return Result{
			Status:  StatusError,
			Detail:  &ResourceDiscoveryDetail{CommonDetail: CommonDetail{Error: err.Error()}},
			Latency: time.Since(start),
		}, nil
	}
	if len(ips) == 0 {
		return Result{
			Status:  StatusNotApplicable,
			Detail:  &ResourceDiscoveryDetail{CommonDetail: CommonDetail{Reason: errNoAAAARecord}},
			Latency: time.Since(start),
		}, nil
	}

	ip := ips[0]
	if err := c.dialer.ValidateIP(ip); err != nil {
		return Result{
			Status:  StatusError,
			Detail:  &ResourceDiscoveryDetail{CommonDetail: CommonDetail{Error: errAddrBlocked}},
			Latency: time.Since(start),
		}, nil
	}

	// Fetch the page HTML over IPv6, following same-site redirects.
	body, resp, err := c.fetchHTML(ctx, domain, ip) //nolint:bodyclose // fetchHTML closes it
	if err != nil {
		return Result{
			Status:  StatusError,
			Detail:  &ResourceDiscoveryDetail{CommonDetail: CommonDetail{Error: fmt.Sprintf("fetch failed: %v", err)}},
			Latency: time.Since(start),
		}, nil
	}

	// Parse external hostnames from HTML. The FULL deduped list (≤50,
	// first-seen order) is the result; an empty list is a valid supported
	// outcome (discovery succeeded, no external dependencies). References
	// resolve against the URL the body actually came from — after an
	// apex→www hop that is the www URL, not the apex.
	hosts := offSiteTarget(resp, domain)
	if hosts == nil {
		hosts = extractExternalHosts(body, resp.Request.URL, domain)
	}
	if len(hosts) > resourceMaxHosts {
		hosts = hosts[:resourceMaxHosts]
	}
	if hosts == nil {
		hosts = []string{}
	}

	total := len(hosts)
	return Result{
		Status:  StatusSupported, // "discovery succeeded"; never maps to a public dimension
		Detail:  &ResourceDiscoveryDetail{Hosts: hosts, TotalHosts: &total},
		Latency: time.Since(start),
	}, nil
}

// fetchHTML fetches the page body over IPv6 and returns it with the response
// it finally came from, whose own Body is already read and closed.
//
// Redirects within a host are followed by the pinned client. A redirect to
// a *different* host cannot be: the transport dials one fixed IP with one
// fixed SNI, which is why cross-host following was removed. But an apex
// that 301s to www is the dominant apex configuration, and refusing it left
// discovery parsing the 3xx boilerplate, reporting zero hosts, and folding
// a vacuous not_applicable that unlocked saint (01 §11.9 erratum, review
// issue 01).
//
// So a redirect that stays *in scope* — the apex itself or a subdomain of
// it, over the same scheme and port — gets its own hop: its own AAAA from
// the bulk resolver, its own ValidateIP, its own pin and SNI. A redirect off
// the site stays unfollowed: that page is another domain's to be graded on,
// and only its host counts here (offSiteTarget).
//
// Every hop is over IPv6 or not at all. Phase 2 gates discovery on the apex
// having AAAA, and a hop target with no AAAA is not fetched over v4 to make
// up for it — the last response stands. A v4-only www is the www
// dimension's story to tell, and telling it here would let a v4-only page
// hide behind an apex with AAAA.
func (c *ResourceDiscovery) fetchHTML(ctx context.Context, apex string, ip net.IP) ([]byte, *http.Response, error) {
	host, addr := apex, ip
	remaining := discoveryMaxRedirects

	for {
		hops := 0
		sameHost := sameHostRedirect(host, remaining)
		resp, err := c.probe().get(ctx, addr, host, "https", probeOptions{
			TLS: true,
			Redirect: func(req *http.Request, via []*http.Request) error {
				if err := sameHost(req, via); err != nil {
					return err
				}
				hops = len(via)
				return nil
			},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("http request: %w", err)
		}
		if pageWithheld(resp.StatusCode) {
			_ = resp.Body.Close()
			return nil, nil, fmt.Errorf("status %d", resp.StatusCode)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, resourceMaxBodySize))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, nil, fmt.Errorf("reading body: %w", readErr)
		}
		remaining -= hops

		next := inScopeRedirect(resp, apex)
		if next == "" || remaining == 0 {
			return body, resp, nil
		}
		nextIP, ok := c.resolveHop(ctx, next)
		if !ok {
			return body, resp, nil // no usable AAAA on the target
		}
		remaining--
		host, addr = next, nextIP
	}
}

// pageWithheld reports a status that says the site has a page and did not
// give it to us: it refused the client, throttled it, or failed. That body
// lists none of the page's hosts, so reading it would claim the page has no
// external dependencies. A 404 is what visitors get too, and stays the page.
func pageWithheld(status int) bool {
	return status == http.StatusForbidden || status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError
}

// offSiteTarget returns the host of a redirect that leaves the site, as the
// page's whole host set: a visitor needs that host to see anything, and no
// browser renders the redirect's own body. It is nil for any other response.
func offSiteTarget(resp *http.Response, domain string) []string {
	if !isRedirect(resp) {
		return nil
	}
	set := newHostSet()
	set.add(resp.Header.Get("Location"), resp.Request.URL, domain)
	return set.hosts
}

func isRedirect(resp *http.Response) bool {
	return resp.StatusCode >= 300 && resp.StatusCode < 400
}

// inScopeRedirect reports the host of a redirect the pinned client could
// not follow but discovery should: a 3xx whose Location names a different
// host that is still the apex or a subdomain of it, over the same scheme
// and port. Everything else — another site, a scheme downgrade, a port
// change — returns "".
func inScopeRedirect(resp *http.Response, apex string) string {
	if !isRedirect(resp) {
		return ""
	}
	loc, err := resp.Location()
	if err != nil {
		return ""
	}
	host := strings.ToLower(loc.Hostname())
	current := strings.ToLower(resp.Request.URL.Hostname())
	if host == "" || host == current {
		return "" // same host: the pinned client already had its chance
	}
	if host != apex && !strings.HasSuffix(host, "."+apex) {
		return ""
	}
	if loc.Scheme != resp.Request.URL.Scheme || loc.Port() != resp.Request.URL.Port() {
		return ""
	}
	return host
}

// resolveHop resolves a redirect target's own AAAA and clears it with the
// SSRF blocklist. Failure is not an error: the caller keeps the last
// response, so a hop we cannot reach over IPv6 costs the redirect, not the
// scan.
func (c *ResourceDiscovery) resolveHop(ctx context.Context, host string) (net.IP, bool) {
	ips, _, _, _, err := c.dialer.Resolver().LookupAAAA(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, false
	}
	if err := c.dialer.ValidateIP(ips[0]); err != nil {
		return nil, false
	}
	return ips[0], true
}

// extractExternalHosts parses HTML to find external resource URLs and returns
// a deduplicated slice of hostnames that differ from the page domain.
func extractExternalHosts(body []byte, pageURL *url.URL, domain string) []string {
	tokenizer := html.NewTokenizer(strings.NewReader(string(body)))

	baseURL := originOf(pageURL)
	set := newHostSet()

	for {
		tt := tokenizer.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}

		tn, hasAttr := tokenizer.TagName()
		if !hasAttr {
			continue
		}
		tag := string(tn)

		switch tag {
		case "base":
			if href := tagAttrs(tokenizer)["href"]; href != "" {
				if parsed, err := url.Parse(href); err == nil && parsed.IsAbs() && len(parsed.Host) <= resourceMaxHostLen {
					baseURL = originOf(parsed)
				}
			}
		case "script", "img", "iframe", "source", "video", "audio", "object", "embed":
			attrs := tagAttrs(tokenizer)
			set.add(attrs["src"], baseURL, domain)
			for _, candidate := range srcsetURLs(attrs["srcset"]) {
				set.add(candidate, baseURL, domain)
			}
			set.add(attrs["poster"], baseURL, domain)
		case "link":
			attrs := tagAttrs(tokenizer)
			if isFetchRel(attrs["rel"]) {
				set.add(attrs["href"], baseURL, domain)
			}
		}
	}

	return set.hosts
}

// originOf keeps the parts of a base URL that decide a resolved reference's
// scheme and host, the only two hostSet reads.
func originOf(u *url.URL) *url.URL {
	return &url.URL{Scheme: u.Scheme, Host: u.Host}
}

// addHost resolves a URL reference against the base, extracts the hostname,
// and appends it to hosts if it is external and not yet seen.
// maxHostsPerSite caps how many distinct hosts one registrable domain may
// contribute to a page's required-host set (review issue 30). A page that
// shards its assets — img1..imgN.cdn.example, or a tracker minting a
// per-visit subdomain — otherwise fills the resourceMaxHosts budget with
// one operator's names, crowding out genuinely distinct dependencies and
// minting a registry row per sighting. Five is enough for real sharding.
const maxHostsPerSite = 5

// hostSet accumulates a page's external hosts under both caps: deduped
// overall, and at most maxHostsPerSite per registrable domain. The
// resourceMaxHosts ceiling is applied by the caller, on the finished list.
type hostSet struct {
	seen    map[string]struct{}
	perSite map[string]int
	hosts   []string
}

func newHostSet() *hostSet {
	return &hostSet{seen: map[string]struct{}{}, perSite: map[string]int{}}
}

func (h *hostSet) add(raw string, base *url.URL, domain string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}

	ref, err := url.Parse(raw)
	if err != nil {
		return
	}

	resolved := base.ResolveReference(ref)
	// Only what a browser would fetch over the network. This replaces the
	// data:/javascript: denylist: mailto:, tel:, blob:, ws:, chrome-
	// extension: and anything else a page can carry are not page resources
	// either, and an allowlist does not need extending for the next scheme
	// (review issue 30).
	if s := strings.ToLower(resolved.Scheme); s != "http" && s != "https" {
		return
	}
	host := strings.ToLower(resolved.Hostname())
	if host == "" || len(host) > resourceMaxHostLen {
		return
	}

	// Skip same-domain resources (including subdomains like cdn.example.com).
	if host == domain || strings.HasSuffix(host, "."+domain) {
		return
	}

	if _, ok := h.seen[host]; ok {
		return
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		site = host // an unrecognised suffix caps on the bare host
	}
	if h.perSite[site] >= maxHostsPerSite {
		return
	}
	h.seen[host] = struct{}{}
	h.perSite[site]++
	h.hosts = append(h.hosts, host)
}

// tagAttrs reads every attribute of the current token. TagAttr consumes as
// it walks, so a tag whose decision needs two attributes — <link>'s rel and
// href — has to take them in one pass.
func tagAttrs(z *html.Tokenizer) map[string]string {
	attrs := map[string]string{}
	for {
		key, val, more := z.TagAttr()
		attrs[string(key)] = string(val)
		if !more {
			return attrs
		}
	}
}

// fetchRels are the <link> relations whose target a browser fetches to
// render the page. Everything else — canonical, alternate (hreflang and
// RSS/Atom), dns-prefetch, preconnect, me, license, author — is metadata or
// a connection hint, so a v4-only sibling site or feed host behind one is
// not a resource the page depends on (01 §11.9 erratum).
var fetchRels = map[string]bool{
	"stylesheet":       true,
	"preload":          true,
	"modulepreload":    true,
	"icon":             true,
	"apple-touch-icon": true,
	"manifest":         true,
	"prefetch":         true,
}

// isFetchRel reports whether a rel attribute names a fetched relation. rel
// is a space-separated token list ("shortcut icon"), and a <link> with no
// rel at all fetches nothing.
func isFetchRel(rel string) bool {
	for _, token := range strings.Fields(strings.ToLower(rel)) {
		if fetchRels[token] {
			return true
		}
	}
	return false
}

// srcsetURLs pulls the URL out of each srcset candidate. The grammar is
// comma-separated "url [descriptor]"; the descriptor (2x, 640w) is dropped.
func srcsetURLs(srcset string) []string {
	if srcset == "" {
		return nil
	}
	var out []string
	for _, candidate := range strings.Split(srcset, ",") {
		if fields := strings.Fields(candidate); len(fields) > 0 {
			out = append(out, fields[0])
		}
	}
	return out
}
