package checker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

const (
	dnsTimeout     = 5 * time.Second
	maxCNAMEHops   = 10
	defaultUDPSize = 4096
)

// defaultUpstreams are the DNS resolvers used when none are configured.
// Includes both IPv4 and IPv6 addresses for Google, Cloudflare, and Quad9.
var defaultUpstreams = []string{
	"8.8.8.8:53", "1.1.1.1:53", "9.9.9.9:53",
	"[2001:4860:4860::8888]:53", "[2606:4700:4700::1111]:53", "[2620:fe::fe]:53",
}

// Resolver performs DNS queries using miekg/dns with configurable upstreams.
// There is deliberately NO in-process cache: Unbound is the cache
// (01-engine.md §6.2 — do not add one back).
type Resolver struct {
	upstreams      []string
	attemptTimeout time.Duration // per-attempt cap; dnsTimeout when zero
	mu             sync.Mutex    // guards upstream rotation
	idx            int
}

// NewResolver creates a Resolver with the given upstream servers.
// If none are provided, defaults to Google, Cloudflare, and Quad9.
func NewResolver(upstreams []string) *Resolver {
	if len(upstreams) == 0 {
		upstreams = defaultUpstreams
	}
	return &Resolver{upstreams: upstreams}
}

// BulkQueryBudget is the worst case of one QueryWithRetry on a resolver
// with no per-attempt cap: one attempt plus one retry, dnsTimeout each.
// The AAAA checks size their budget from it (see AAAACheckTimeout).
const BulkQueryBudget = 2 * dnsTimeout

// SetAttemptTimeout caps each individual query attempt at d (default
// dnsTimeout). With a caller context spanning QueryWithRetry, this keeps a
// hanging first attempt from consuming the whole budget so the retry still
// has time to run. Call before first use — not safe concurrently.
func (r *Resolver) SetAttemptTimeout(d time.Duration) { r.attemptTimeout = d }

// nextUpstreams returns the next upstream in round-robin order and the one
// after it, for the retry. Both come from one turn: concurrent lookups share
// the counter, so taking a second turn could land on the same upstream again.
func (r *Resolver) nextUpstreams() (first, retry string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.upstreams)
	first, retry = r.upstreams[r.idx%n], r.upstreams[(r.idx+1)%n]
	r.idx++
	return first, retry
}

// query sends a DNS query to one upstream and returns the response.
// It tries UDP first, falling back to TCP on truncation.
func (r *Resolver) query(ctx context.Context, msg *dns.Msg, upstream string) (*dns.Msg, error) {
	timeout := dnsTimeout
	if r.attemptTimeout > 0 {
		timeout = r.attemptTimeout
	}
	deadline, ok := ctx.Deadline()
	if ok {
		remaining := time.Until(deadline)
		if remaining < timeout {
			timeout = remaining
		}
	}
	if timeout <= 0 {
		return nil, context.DeadlineExceeded
	}

	client := &dns.Client{
		Net:     "udp",
		Timeout: timeout,
		UDPSize: defaultUDPSize,
	}

	resp, _, err := client.ExchangeContext(ctx, msg, upstream)
	if err != nil {
		return nil, fmt.Errorf("dns query failed: %w", err)
	}

	// Retry with TCP if truncated.
	if resp.Truncated {
		client.Net = "tcp"
		resp, _, err = client.ExchangeContext(ctx, msg, upstream)
		if err != nil {
			return nil, fmt.Errorf("dns tcp fallback failed: %w", err)
		}
	}

	return resp, nil
}

// QueryWithRetry sends a DNS query, retrying once on transport error,
// SERVFAIL, or REFUSED. The retry goes to the next upstream.
func (r *Resolver) QueryWithRetry(ctx context.Context, msg *dns.Msg) (*dns.Msg, error) {
	first, retry := r.nextUpstreams()
	resp, err := r.query(ctx, msg, first)
	if err != nil || (resp != nil && (resp.Rcode == dns.RcodeServerFailure || resp.Rcode == dns.RcodeRefused)) {
		resp2, err2 := r.query(ctx, msg, retry)
		if err2 != nil {
			if err != nil {
				return nil, err // return original error
			}
			return resp, nil // return original rcode response
		}
		resp = resp2
	}
	return resp, nil
}

// setEDNS0 adds an EDNS0 OPT record to the query if not already present,
// advertising the default UDP buffer size. This avoids unnecessary TCP
// fallback on responses larger than the 512-byte legacy limit.
func setEDNS0(msg *dns.Msg) {
	if msg.IsEdns0() == nil {
		msg.SetEdns0(defaultUDPSize, false)
	}
}

// ask sends one recursive question. NOERROR and NXDOMAIN are answers; any
// other rcode is resolver trouble and comes back as an error, with the
// response beside it for callers that report the rcode.
func (r *Resolver) ask(ctx context.Context, name string, qtype uint16) (*dns.Msg, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(name), qtype) // also sets RD
	setEDNS0(msg)

	resp, err := r.QueryWithRetry(ctx, msg)
	if err != nil {
		return nil, fmt.Errorf("%s lookup for %s: %w", dns.TypeToString[qtype], name, err)
	}
	if resp.Rcode != dns.RcodeSuccess && resp.Rcode != dns.RcodeNameError {
		return resp, fmt.Errorf("%s lookup for %s returned %s",
			dns.TypeToString[qtype], name, dns.RcodeToString[resp.Rcode])
	}
	return resp, nil
}

// rcodeText is the rcode's name, "" when no response arrived.
func rcodeText(resp *dns.Msg) string {
	if resp == nil {
		return ""
	}
	return dns.RcodeToString[resp.Rcode]
}

// LookupAAAA resolves AAAA records for the given FQDN.
// It follows CNAME chains up to maxCNAMEHops. A failed lookup returns the
// rcode beside the error: the consensus layer reads both.
func (r *Resolver) LookupAAAA(ctx context.Context, name string) (retIPs []net.IP, retCNAMEs []string, retTTL int, retRcode string, retErr error) {
	var ttl uint32

	resp, err := r.ask(ctx, name, dns.TypeAAAA)
	rcode := rcodeText(resp)
	if err != nil {
		return nil, nil, 0, rcode, err
	}
	if resp.Rcode == dns.RcodeNameError {
		return nil, nil, 0, rcode, nil // NXDOMAIN
	}

	var ips []net.IP
	var cnameChain []string
	for _, rr := range resp.Answer {
		switch v := rr.(type) {
		case *dns.AAAA:
			ips = append(ips, v.AAAA)
			if ttl == 0 || v.Hdr.Ttl < ttl {
				ttl = v.Hdr.Ttl
			}
		case *dns.CNAME:
			cnameChain = append(cnameChain, v.Target)
		}
	}

	// If we only got CNAMEs but no AAAA, follow the chain.
	if len(ips) == 0 && len(cnameChain) > 0 {
		target := cnameChain[len(cnameChain)-1]
		seen := make(map[string]bool)
		for hop := 0; hop < maxCNAMEHops && len(ips) == 0; hop++ {
			if seen[target] {
				break // CNAME loop detected
			}
			seen[target] = true

			// A chase that fails is a failed lookup, not an empty answer:
			// returned as NOERROR-empty it would be a valid `empty` vote in
			// the consensus reduce (02 §2.3) and a definitive no-AAAA to the
			// bulk callers.
			resp2, err2 := r.ask(ctx, target, dns.TypeAAAA)
			if err2 != nil {
				return nil, cnameChain, 0, rcodeText(resp2), fmt.Errorf("cname of %s: %w", name, err2)
			}
			var nextTarget string
			for _, rr := range resp2.Answer {
				switch v := rr.(type) {
				case *dns.AAAA:
					ips = append(ips, v.AAAA)
					if ttl == 0 || v.Hdr.Ttl < ttl {
						ttl = v.Hdr.Ttl
					}
				case *dns.CNAME:
					nextTarget = v.Target
					cnameChain = append(cnameChain, v.Target)
				}
			}
			if nextTarget == "" {
				break
			}
			target = nextTarget
		}
	}

	return ips, cnameChain, int(ttl), rcode, nil
}

// LookupA resolves A records for the given name.
func (r *Resolver) LookupA(ctx context.Context, name string) ([]net.IP, error) {
	resp, err := r.ask(ctx, name, dns.TypeA)
	if err != nil {
		return nil, err
	}

	var ips []net.IP
	for _, rr := range resp.Answer {
		if a, ok := rr.(*dns.A); ok {
			ips = append(ips, a.A)
		}
	}
	return ips, nil
}

// errNXDomain marks an NXDOMAIN answer: a definitive "no such name", which
// the NS walk-up treats like an empty answer rather than resolver trouble.
var errNXDomain = errors.New("NXDOMAIN")

// LookupNS resolves NS records for the given name. NXDOMAIN wraps
// errNXDomain.
func (r *Resolver) LookupNS(ctx context.Context, name string) ([]string, error) {
	resp, err := r.ask(ctx, name, dns.TypeNS)
	if err != nil {
		return nil, err
	}

	if resp.Rcode == dns.RcodeNameError {
		return nil, fmt.Errorf("NS lookup for %s: %w", name, errNXDomain)
	}

	var nameservers []string
	for _, rr := range resp.Answer {
		if ns, ok := rr.(*dns.NS); ok {
			nameservers = append(nameservers, ns.Ns)
		}
	}
	return nameservers, nil
}

// LookupMX resolves MX records for the given name; the caller sorts them.
func (r *Resolver) LookupMX(ctx context.Context, name string) ([]*dns.MX, error) {
	resp, err := r.ask(ctx, name, dns.TypeMX)
	if err != nil {
		return nil, err
	}

	var records []*dns.MX
	for _, rr := range resp.Answer {
		if mx, ok := rr.(*dns.MX); ok {
			records = append(records, mx)
		}
	}
	return records, nil
}

// LookupTXT resolves TXT records for the given name.
func (r *Resolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	resp, err := r.ask(ctx, name, dns.TypeTXT)
	if err != nil {
		return nil, err
	}

	var records []string
	for _, rr := range resp.Answer {
		if txt, ok := rr.(*dns.TXT); ok {
			// Concatenate TXT strings per RFC 7208 section 3.3.
			var full strings.Builder
			for _, s := range txt.Txt {
				full.WriteString(sanitizeText(s))
			}
			records = append(records, full.String())
		}
	}
	return records, nil
}

// LookupPTR resolves PTR records for the given reverse DNS name.
func (r *Resolver) LookupPTR(ctx context.Context, name string) ([]string, error) {
	resp, err := r.ask(ctx, name, dns.TypePTR)
	if err != nil {
		return nil, err
	}

	var names []string
	for _, rr := range resp.Answer {
		if ptr, ok := rr.(*dns.PTR); ok {
			names = append(names, sanitizeText(ptr.Ptr))
		}
	}
	return names, nil
}
