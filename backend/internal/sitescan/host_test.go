package sitescan

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	ok := map[string]string{
		"example.com":                          "example.com",
		"  Example.COM  ":                      "example.com",
		"https://www.example.com/page?x=1#top": "www.example.com",
		"http://example.com:8080/":             "example.com",
		"https://user:pw@example.com/":         "example.com",
		"example.com.":                         "example.com",
		"www.exämple.de":                       "www.xn--exmple-cua.de",
		"sub-domain.example.co.uk":             "sub-domain.example.co.uk",
	}
	for in, want := range ok {
		got, err := NormalizeHost(in)
		if err != nil || got != want {
			t.Errorf("NormalizeHost(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	notAHost := []string{
		"", "   ", "localhost.", "10.0.0.1", "https://10.0.0.1/", "[::1]", "https://[::1]/", "127.1", "0x7f.1",
		"example", "ftp://example.com", "exa mple.com", "example..com", "-", "a_b.example.com",
		"https://" + string(make([]byte, 400)), "example.com/" + string(make([]rune, 400)),
	}
	for _, in := range notAHost {
		if _, err := NormalizeHost(in); !errors.Is(err, ErrNotAHost) && !errors.Is(err, ErrNotPublic) {
			t.Errorf("NormalizeHost(%q) err = %v, want a refusal", in, err)
		}
	}
	internal := []string{"localhost", "printer.local", "db.internal", "x.svc", "kubernetes.default.svc.cluster.local", "router.home.arpa", "a.test", "secret.onion"}
	for _, in := range internal {
		if _, err := NormalizeHost(in); !errors.Is(err, ErrNotPublic) && !errors.Is(err, ErrNotAHost) {
			t.Errorf("NormalizeHost(%q) err = %v, want ErrNotPublic", in, err)
		}
	}
}

type stubResolver struct {
	addrs []string
	err   error
}

func (s stubResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := make([]netip.Addr, 0, len(s.addrs))
	for _, a := range s.addrs {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, nil
}

func TestCheckPublic(t *testing.T) {
	ctx := context.Background()
	if err := CheckPublic(ctx, stubResolver{addrs: []string{"93.184.215.14", "2606:2800:21f:cb07:6820:80da:af6b:8b2c"}}, "example.com"); err != nil {
		t.Fatalf("public answers refused: %v", err)
	}
	for _, private := range [][]string{
		{"10.0.0.1"}, {"127.0.0.1"}, {"169.254.169.254"}, {"172.20.2.193"}, {"100.64.0.1"}, {"192.168.1.1"},
		{"10.96.0.1"}, {"::1"}, {"fd00::1"}, {"::ffff:10.0.0.1"}, {"198.18.0.1"}, {"0.0.0.0"},
		// One private answer in a public set is enough for Chrome to reach it.
		{"93.184.215.14", "10.5.3.9"},
	} {
		if err := CheckPublic(ctx, stubResolver{addrs: private}, "x.example.com"); !errors.Is(err, ErrNotPublic) {
			t.Errorf("CheckPublic(%v) = %v, want ErrNotPublic", private, err)
		}
	}
	if err := CheckPublic(ctx, stubResolver{err: &net.DNSError{Err: "no such host", IsNotFound: true}}, "nope.example.com"); !errors.Is(err, ErrNoSuchSite) {
		t.Errorf("NXDOMAIN = %v, want ErrNoSuchSite", err)
	}
	if err := CheckPublic(ctx, stubResolver{}, "empty.example.com"); !errors.Is(err, ErrNoSuchSite) {
		t.Errorf("no answers = %v, want ErrNoSuchSite", err)
	}
	if err := CheckPublic(ctx, stubResolver{err: errors.New("timeout")}, "slow.example.com"); err == nil || errors.Is(err, ErrNotPublic) {
		t.Errorf("resolver failure = %v, want a plain error", err)
	}
}

func TestTargetURL(t *testing.T) {
	if got := TargetURL("www.example.com"); got != "https://www.example.com/" {
		t.Fatalf("TargetURL = %q", got)
	}
}

// A site's address, by the one definition every door shares (the sign-up page's look-up, the app's look-up, site
// registration). The cases are the look-up's own and those the registration's two validators held until 03-12-2026.
func TestSiteHost(t *testing.T) {
	ok := map[string]string{
		"example.com":                      "example.com",
		"EXAMPLE.com":                      "example.com",
		"  Example.COM  ":                  "example.com",
		"www.example.com":                  "example.com",
		"https://www.Example.com/shop?x=1": "example.com",
		"http://example.com:8080/":         "example.com",
		"example.com/path":                 "example.com",
		"example.com:8080":                 "example.com",
		"https://user:pw@example.com/":     "example.com",
		"example.com.":                     "example.com",
		"sub.example.co.uk":                "sub.example.co.uk",
		"my-site.example.com":              "my-site.example.com",
		"123.example.com":                  "123.example.com",
		"a.io":                             "a.io",
		// Only one "www." is dropped, and only when a name with a dot is left.
		"www.www.example.com": "www.example.com",
		"www.com":             "www.com",
		// An internationalised name is stored in its punycode form: what a browser sends as location.hostname,
		// so what ingest resolves against.
		"müller.de":      "xn--mller-kva.de",
		"café.fr":        "xn--caf-dma.fr",
		"www.exämple.de": "xn--exmple-cua.de",
		"пример.рф":      "xn--e1afmkfd.xn--p1ai",
	}
	for in, want := range ok {
		got, err := SiteHost(in)
		if err != nil || got != want {
			t.Errorf("SiteHost(%q) = %q, %v; want %q", in, got, err, want)
		}
		// The address is written into the install snippet's attribute: nothing but these may ever come out.
		for _, r := range got {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
				t.Errorf("SiteHost(%q) = %q holds %q", in, got, r)
			}
		}
	}

	// 25 labels of nine letters and their dots: 250 characters. With "com" a name of 253, the longest a name can be.
	long := ""
	for len(long) < 250 {
		long += "abcdefghi."
	}
	if got, err := SiteHost(long + "com"); err != nil || len(got) != 253 {
		t.Errorf("a name of 253 characters: %d characters, %v; want it taken", len(got), err)
	}
	notAHost := []string{
		"", "   ", "nodot", "localhost", "exa mple.com", "example..com", "exam_ple.com", "-example.com", "example-.com",
		"<script>.com", `x" src="https://evil.example/e.js" data-x="`, "ftp://example.com", "javascript:alert(1)",
		"10.0.0.1", "203.0.113.7", "https://[::1]/", "[2001:db8::1]", "127.1", "0x7f.1", "example.123",
		long + "comm", // 254 characters
	}
	for _, in := range notAHost {
		if got, err := SiteHost(in); !errors.Is(err, ErrNotAHost) {
			t.Errorf("SiteHost(%q) = %q, %v; want ErrNotAHost", in, got, err)
		}
	}
	notPublic := []string{
		"app.localhost", "printer.local", "db.internal", "intra.corp", "nas.lan", "box.home", "wiki.intranet",
		"a.test", "site.example", "x.invalid", "router.home.arpa", "x.svc", "kubernetes.default.svc.cluster.local",
		"secret.onion", "www.printer.local",
	}
	for _, in := range notPublic {
		if got, err := SiteHost(in); !errors.Is(err, ErrNotPublic) {
			t.Errorf("SiteHost(%q) = %q, %v; want ErrNotPublic", in, got, err)
		}
	}
}

func TestWithoutWWW(t *testing.T) {
	for in, want := range map[string]string{
		"www.example.com":     "example.com",
		"example.com":         "example.com",
		"www.com":             "www.com", // nothing with a dot would be left
		"wwwexample.com":      "wwwexample.com",
		"www.www.example.com": "www.example.com",
		"":                    "",
	} {
		if got := WithoutWWW(in); got != want {
			t.Errorf("WithoutWWW(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestTwinIsTheOtherSpelling: "www." taken off an address that has it, put in front of one that does not; "www.com"
// keeps its name (WithoutWWW leaves a label with no dot after it).
func TestTwinIsTheOtherSpelling(t *testing.T) {
	for in, want := range map[string]string{
		"example.com": "www.example.com", "www.example.com": "example.com", "shop.example.com": "www.shop.example.com",
		"www.shop.example.com": "shop.example.com", "www.com": "www.www.com",
	} {
		if got := Twin(in); got != want {
			t.Errorf("Twin(%q) = %q, want %q", in, got, want)
		}
	}
}
