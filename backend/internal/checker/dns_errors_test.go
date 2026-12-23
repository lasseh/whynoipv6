package checker

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"
)

// TestDNSChecksKeepResolverTroubleNonDefinitive (02 §4): a per-host AAAA
// lookup that errors is not evidence of "no AAAA". When no checked host
// answers at all, ns/mx report `error`, never `unsupported`; a zero lookup
// cap cannot read as "every checked host has AAAA".
func TestDNSChecksKeepResolverTroubleNonDefinitive(t *testing.T) {
	nsZone := []string{
		"example.org. 3600 IN NS ns1.example.org.",
		"example.org. 3600 IN NS ns2.example.org.",
		"ns1.example.org. 3600 IN AAAA 2001:db8::53",
	}
	mxZone := []string{
		"example.org. 3600 IN MX 10 mail1.example.org.",
		"example.org. 3600 IN MX 20 mail2.example.org.",
		"mail1.example.org. 3600 IN AAAA 2001:db8::11",
	}

	t.Run("ns all hosts servfail is error", func(t *testing.T) {
		z := newZone(t, nsZone...)
		z.servfail["ns1.example.org."] = true
		z.servfail["ns2.example.org."] = true
		res, _ := NewDNSNSIPv6(zoneDialer(t, z), 4).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusError {
			t.Fatalf("status = %s, want error", res.Status)
		}
		if d := res.Detail.(*NSDetail); !strings.Contains(d.Error, "SERVFAIL") {
			t.Errorf("error = %q, want the resolver failure text", d.Error)
		}
	})

	t.Run("ns one host servfail keeps the answered host's verdict", func(t *testing.T) {
		z := newZone(t, nsZone...)
		z.servfail["ns2.example.org."] = true // ns1 answers with AAAA
		res, _ := NewDNSNSIPv6(zoneDialer(t, z), 4).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusPartial {
			t.Errorf("status = %s, want partial (one AAAA of two checked)", res.Status)
		}
		z = newZone(t, nsZone...)
		z.servfail["ns1.example.org."] = true // ns2 answers empty
		res, _ = NewDNSNSIPv6(zoneDialer(t, z), 4).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusUnsupported {
			t.Errorf("status = %s, want unsupported (the answering host has no AAAA)", res.Status)
		}
	})

	t.Run("ns zero lookup cap is error not supported", func(t *testing.T) {
		res, _ := NewDNSNSIPv6(zoneDialer(t, newZone(t, nsZone...)), 0).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusError {
			t.Errorf("status = %s, want error", res.Status)
		}
	})

	t.Run("mx servfail answer is error not not_applicable", func(t *testing.T) {
		z := newZone(t, mxZone...)
		z.servfail["example.org."] = true
		res, _ := NewDNSMXIPv6(zoneDialer(t, z), 2).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusError {
			t.Fatalf("status = %s, want error", res.Status)
		}
		if d := res.Detail.(*MXDetail); !strings.Contains(d.Error, "SERVFAIL") {
			t.Errorf("error = %q, want the rcode", d.Error)
		}
	})

	t.Run("mx all hosts servfail is error", func(t *testing.T) {
		z := newZone(t, mxZone...)
		z.servfail["mail1.example.org."] = true
		z.servfail["mail2.example.org."] = true
		res, _ := NewDNSMXIPv6(zoneDialer(t, z), 2).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusError {
			t.Errorf("status = %s, want error", res.Status)
		}
	})

	t.Run("mx zero lookup cap is error not supported", func(t *testing.T) {
		res, _ := NewDNSMXIPv6(zoneDialer(t, newZone(t, mxZone...)), 0).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusError {
			t.Errorf("status = %s, want error", res.Status)
		}
	})

	t.Run("dnssec servfail on the DS query is error not unsigned", func(t *testing.T) {
		z := newZone(t, "example.org. 3600 IN AAAA 2001:db8::1")
		z.servfail["example.org."] = true
		res, _ := NewDNSSEC(zoneDialer(t, z)).Check(context.Background(), "example.org", KindApex)
		if res.Status != StatusError {
			t.Errorf("status = %s, want error (01 §11.5: DS lookup error → error)", res.Status)
		}
	})
}

// TestDNSNSWalkUpKeepsResolverErrors (03 §4): the boundary turns only empty
// answers (NODATA, NXDOMAIN) into the no-zone evidence; a SERVFAIL at every
// level stays an error so dead-detection branch (a) treats it as unknown.
func TestDNSNSWalkUpKeepsResolverErrors(t *testing.T) {
	z := newZone(t)
	z.servfail["deadsite.co.uk."] = true
	res, _ := NewDNSNSIPv6(zoneDialer(t, z), 4).Check(context.Background(), "deadsite.co.uk", KindApex)
	d := res.Detail.(*NSDetail)
	if res.Status != StatusError || d.Error == NoNSRecordsMessage || !strings.Contains(d.Error, "SERVFAIL") {
		t.Errorf("servfail walk: status=%s error=%q, want error carrying the SERVFAIL text", res.Status, d.Error)
	}

	z = newZone(t)
	z.nx["deadsite.co.uk."] = true
	res, _ = NewDNSNSIPv6(zoneDialer(t, z), 4).Check(context.Background(), "deadsite.co.uk", KindApex)
	d = res.Detail.(*NSDetail)
	if res.Status != StatusError || d.Error != NoNSRecordsMessage {
		t.Errorf("nxdomain walk: status=%s error=%q, want %q", res.Status, d.Error, NoNSRecordsMessage)
	}
}

// TestLookupAAAAChaseFailureIsAnError: a CNAME whose target lookup fails is
// a failed lookup, not a NOERROR-empty answer (which would be a valid
// `empty` vote in the consensus reduce).
func TestLookupAAAAChaseFailureIsAnError(t *testing.T) {
	// The scripted zone answers exact (name, type) matches only, so the
	// CNAME-then-chase shape needs its own handler: the alias answers with
	// the CNAME alone, the target SERVFAILs.
	cname, err := dns.NewRR("alias.example.org. 3600 IN CNAME target.example.org.")
	if err != nil {
		t.Fatal(err)
	}
	addr := startFakeDNS(t, func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		if strings.EqualFold(r.Question[0].Name, "alias.example.org.") {
			m.Answer = append(m.Answer, cname)
		} else {
			m.Rcode = dns.RcodeServerFailure
		}
		_ = w.WriteMsg(m)
	})
	_, chain, _, _, err := NewResolver([]string{addr}).LookupAAAA(context.Background(), "alias.example.org")
	if err == nil {
		t.Fatal("chase into a SERVFAIL target returned no error")
	}
	if len(chain) != 1 || chain[0] != "target.example.org." {
		t.Errorf("cname chain = %v", chain)
	}
}

// TestDNSNSWalkUpStopsAtICANNSuffixOnly (01 §11.3, 06 §3.4): a private-section
// PSL suffix (github.io) is a real zone whose NS answer is the delegated zone
// for the hosts under it; the registry boundary is the ICANN section.
func TestDNSNSWalkUpStopsAtICANNSuffixOnly(t *testing.T) {
	z := newZone(t,
		"github.io. 3600 IN NS ns1.github.io.",
		"ns1.github.io. 3600 IN AAAA 2001:db8::53",
	)
	res, _ := NewDNSNSIPv6(zoneDialer(t, z), 4).Check(context.Background(), "docs.example.github.io", KindSubdomain)
	if res.Status != StatusSupported {
		t.Fatalf("status = %s, want supported (walked up into github.io)", res.Status)
	}
	if d := res.Detail.(*NSDetail); d.Zone != "github.io" {
		t.Errorf("zone = %q, want github.io", d.Zone)
	}
}

// rcodeServer answers every query with one rcode and no records.
func rcodeServer(t *testing.T, rcode int) string {
	t.Helper()
	return startFakeDNS(t, func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetRcode(r, rcode)
		_ = w.WriteMsg(m)
	})
}

// TestRetryUsesTheOtherUpstream: with one of two upstreams broken, every
// lookup succeeds however many share the resolver.
func TestRetryUsesTheOtherUpstream(t *testing.T) {
	good := startFakeDNS(t, newZone(t, "example.org. 3600 IN A 192.0.2.1").handler)
	r := NewResolver([]string{rcodeServer(t, dns.RcodeServerFailure), good})

	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 20 {
				if ips, err := r.LookupA(context.Background(), "example.org"); err != nil || len(ips) != 1 {
					t.Errorf("lookup with one healthy upstream: ips=%v err=%v", ips, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestLookupsReportResolverTrouble: only NOERROR and NXDOMAIN are answers.
// Any other rcode is an error in every lookup, and AAAA keeps the rcode
// beside it for the consensus layer.
func TestLookupsReportResolverTrouble(t *testing.T) {
	ctx := context.Background()
	lookups := map[string]func(r *Resolver) error{
		"A":   func(r *Resolver) error { _, err := r.LookupA(ctx, "example.org"); return err },
		"MX":  func(r *Resolver) error { _, err := r.LookupMX(ctx, "example.org"); return err },
		"TXT": func(r *Resolver) error { _, err := r.LookupTXT(ctx, "example.org"); return err },
		"PTR": func(r *Resolver) error { _, err := r.LookupPTR(ctx, "example.org"); return err },
	}
	for _, rcode := range []int{dns.RcodeServerFailure, dns.RcodeRefused, dns.RcodeNameError} {
		text := dns.RcodeToString[rcode]
		r := NewResolver([]string{rcodeServer(t, rcode)})
		wantErr := rcode != dns.RcodeNameError
		for name, lookup := range lookups {
			if err := lookup(r); (err != nil) != wantErr {
				t.Errorf("%s with %s: err = %v, want an error: %t", name, text, err, wantErr)
			}
		}
		_, _, _, got, err := r.LookupAAAA(ctx, "example.org")
		if (err != nil) != wantErr || got != text {
			t.Errorf("AAAA with %s: rcode = %q err = %v, want the rcode and an error: %t", text, got, err, wantErr)
		}
	}
}

// TestChecksDeferOnResolverTrouble: a lookup that failed is not evidence of a
// missing record, so each check that needed it reports error.
func TestChecksDeferOnResolverTrouble(t *testing.T) {
	const addr = "example.org. 3600 IN AAAA 2001:db8::1"
	rev := reverseIPv6(net.ParseIP("2001:db8::1"))

	for name, tc := range map[string]struct {
		records  []string
		servfail string
		check    func(d *SafeDialer) Checker
		want     CheckStatus
	}{
		"ptr address lookup": {nil, "example.org.", func(d *SafeDialer) Checker { return NewDNSPTRIPv6(d) }, StatusError},
		"ptr lookup":         {[]string{addr}, rev, func(d *SafeDialer) Checker { return NewDNSPTRIPv6(d) }, StatusError},
		"smtp mx lookup":     {nil, "example.org.", func(d *SafeDialer) Checker { return NewSMTPIPv6(d) }, StatusError},
		"smtp mx host lookup": {
			[]string{"example.org. 3600 IN MX 10 mx.example.org."},
			"mx.example.org.", func(d *SafeDialer) Checker { return NewSMTPIPv6(d) }, StatusError,
		},
		"parity a lookup": {nil, "example.org.", func(d *SafeDialer) Checker { return NewResponseParity(d) }, StatusError},
		"spf include": {
			[]string{`example.org. 3600 IN TXT "v=spf1 include:spf.example.net -all"`},
			"spf.example.net.", func(d *SafeDialer) Checker { return NewSPFIPv6(d) }, StatusError,
		},
		"spf mx host": {
			[]string{`example.org. 3600 IN TXT "v=spf1 mx -all"`, "example.org. 3600 IN MX 10 mx.example.org."},
			"mx.example.org.", func(d *SafeDialer) Checker { return NewSPFIPv6(d) }, StatusError,
		},
		// A pass path that was found stands, whatever else failed.
		"spf include beside ip6": {
			[]string{`example.org. 3600 IN TXT "v=spf1 ip6:2001:db8::/32 include:spf.example.net -all"`},
			"spf.example.net.", func(d *SafeDialer) Checker { return NewSPFIPv6(d) }, StatusSupported,
		},
	} {
		t.Run(name, func(t *testing.T) {
			z := newZone(t, tc.records...)
			z.servfail[tc.servfail] = true
			res, err := tc.check(zoneDialer(t, z)).Check(context.Background(), "example.org", KindApex)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.want {
				t.Errorf("status = %s, want %s: %+v", res.Status, tc.want, res.Detail)
			}
			if tc.want == StatusError && !strings.Contains(res.Detail.common().Error, "SERVFAIL") {
				t.Errorf("error = %q, want it to name SERVFAIL", res.Detail.common().Error)
			}
		})
	}
}
