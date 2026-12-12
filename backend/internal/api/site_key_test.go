package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * The pieces of site_key.go by themselves. What the handler does with them: events_site_key_test.go.

// * siteKeyOf reads only a string of a key's shape, in either case, and says whether the field held anything.
// *
// * MUTATION CHECK: accept any 16 characters and "zzzzzzzzzzzzzzzz" goes red; report an empty string as sent and
// * that row goes red.
func TestSiteKeyOfReadsOnlyAKey(t *testing.T) {
	for _, tc := range []struct {
		label string
		v     any
		key   string
		sent  bool
	}{
		{"a key", "0123456789abcdef", "0123456789abcdef", true},
		{"a key in upper case", "0123456789ABCDEF", "0123456789abcdef", true},
		{"a key with spaces around it", "  0123456789abcdef ", "0123456789abcdef", true},
		{"15 characters", "0123456789abcde", "", true},
		{"17 characters", "0123456789abcdef0", "", true},
		{"16 characters outside 0-9a-f", "zzzzzzzzzzzzzzzz", "", true},
		{"a domain", "example.com", "", true},
		{"an empty string", "", "", false},
		{"only spaces", "   ", "", false},
		{"absent", nil, "", false},
		{"a number", float64(42), "", true},
		{"a boolean", true, "", true},
		{"an object", map[string]any{"a": 1}, "", true},
		{"a list", []any{"0123456789abcdef"}, "", true},
	} {
		key, sent := siteKeyOf(tc.v)
		if key != tc.key || sent != tc.sent {
			t.Errorf("%s: siteKeyOf(%#v) = (%q, %v), want (%q, %v)", tc.label, tc.v, key, sent, tc.key, tc.sent)
		}
	}
}

// oldAddressCheck is the handler's Origin/Referer check as it stood until 03-12-2026, copied word for word from
// CreateEventHandler at 3de9ed7c: the reference admitByAddress and requestSourceHost are held to below.
func oldAddressCheck(origin, referer, domain, siteDomain string, allowLoopback bool) (valid, loopback bool) {
	inTree := func(host, d string) bool {
		return d != "" && (host == d || strings.HasSuffix(host, "."+d))
	}
	validateHost := func(urlString string) bool {
		u, err := url.Parse(urlString)
		if err != nil {
			return false
		}
		host := strings.ToLower(u.Hostname())
		if inTree(host, domain) || inTree(host, siteDomain) {
			return true
		}
		if host == "localhost" || host == "127.0.0.1" {
			loopback = true
			return allowLoopback
		}
		return false
	}
	if origin != "" {
		valid = validateHost(origin)
	} else if referer != "" {
		valid = validateHost(referer)
	}
	return valid, loopback
}

// * The address check moved from the middle of the handler to where the site is resolved. It must give the verdict
// * it always gave, for every request: this holds the two new functions to the old code over every combination of
// * the headers, claims and registered domains below, on a production server and on a development one.
// *
// * MUTATION CHECK: read Referer before Origin in requestSourceHost, drop the loopback rule from admitByAddress, or
// * compare with only one of the two trees, and combinations go red.
func TestTheAddressCheckGivesTheVerdictItAlwaysGave(t *testing.T) {
	gin.SetMode(gin.TestMode)
	headers := []string{
		"", "null", "https://example.com", "https://www.example.com", "https://shop.example.com:8443",
		"https://EXAMPLE.com", "https://example.com.evil.net", "https://evilexample.com", "https://example.org/pricing",
		"http://localhost:3000", "http://127.0.0.1", "http://[::1]:3000", "https://localhost.example.com",
		"not a url", "https://", "://broken", "https://" + strings.Repeat("a", 300) + ".example.com",
		"https://" + strings.Repeat("a", 300) + ".example.org", "android-app://com.example", "file:///index.html",
	}
	claims := []string{"example.com", "www.example.com", "shop.example.com", "other.net", "localhost", ""}
	registered := []string{"example.com", "www.example.com", "other.net"}

	checked := 0
	for _, origin := range headers {
		for _, referer := range headers {
			for _, claim := range claims {
				for _, reg := range registered {
					for _, allow := range []bool{false, true} {
						wantValid, wantLoopback := oldAddressCheck(origin, referer, claim, reg, allow)

						c, _ := gin.CreateTestContext(httptest.NewRecorder())
						c.Request = httptest.NewRequest(http.MethodPost, "/events", nil)
						if origin != "" {
							c.Request.Header.Set("Origin", origin)
						}
						if referer != "" {
							c.Request.Header.Set("Referer", referer)
						}
						got := admitByAddress(requestSourceHost(c), allow, claim, reg)

						// * The old code set its loopback mark only on the way to a verdict; it is read only when the
						// * request is refused (the loopback counter), so that is where the two must agree.
						if got.admitted != wantValid || (!wantValid && got.loopback != wantLoopback) {
							t.Fatalf("Origin %q Referer %q claim %q registered %q allowLoopback %v: admitted %v loopback %v, the old check said valid %v loopback %v",
								origin, referer, claim, reg, allow, got.admitted, got.loopback, wantValid, wantLoopback)
						}
						checked++
					}
				}
			}
		}
	}
	if checked != len(headers)*len(headers)*len(claims)*len(registered)*2 {
		t.Fatalf("checked %d combinations", checked)
	}
}

// * The key admits pages from the registered domain without one leading "www.", and its subdomains: the pages that
// * could always reach the site by naming that domain.
// *
// * MUTATION CHECK: return the registered domain unchanged and the www rows go red.
func TestKeyTreeIsTheRegisteredDomainWithoutWWW(t *testing.T) {
	for registered, want := range map[string]string{
		"example.com":          "example.com",
		"www.example.com":      "example.com",
		"shop.example.com":     "shop.example.com",
		"www.shop.example.com": "shop.example.com",
		"www.com":              "www.com",
	} {
		if got := keyTree(registered); got != want {
			t.Errorf("keyTree(%q) = %q, want %q", registered, got, want)
		}
	}
	for _, tc := range []struct {
		host, registered string
		in               bool
	}{
		{"example.com", "www.example.com", true},
		{"blog.example.com", "www.example.com", true},
		{"www.example.com", "www.example.com", true},
		{"example.com", "shop.example.com", false},
		{"notexample.com", "example.com", false},
		{"example.com.evil.net", "example.com", false},
		{"", "example.com", false},
	} {
		if got := inAddressTree(tc.host, keyTree(tc.registered)); got != tc.in {
			t.Errorf("host %q in the key tree of %q = %v, want %v", tc.host, tc.registered, got, tc.in)
		}
	}
}

// countingKeyStore answers from a map and counts what it was asked.
type countingKeyStore struct {
	sites map[string]*database.Site
	err   error
	asked int
}

func (s *countingKeyStore) GetSiteForIngestKey(_ context.Context, key string) (*database.Site, error) {
	s.asked++
	if s.err != nil {
		return nil, s.err
	}
	site := s.sites[key]
	if site == nil {
		return nil, nil
	}
	cp := *site
	return &cp, nil
}

// * The key's cache holds WithSiteDomainCache's rules: a found site costs one look-up per ttl, "not found" is never
// * kept, a failed refresh serves the last good copy while it is younger than maxStale and fails after, every caller
// * gets its own copy, and a string that is not a key reaches neither the map nor the store.
// *
// * MUTATION CHECK: keep "not found" and the second ask of an unknown key costs nothing (red); serve a stale copy
// * past maxStale and the last case goes red; hand out the cached struct itself and the copy check goes red; let a
// * string that is not a key through and the store's count goes red.
func TestSiteKeyCacheFollowsTheDomainCachesRules(t *testing.T) {
	const key = "0123456789abcdef"
	store := &countingKeyStore{sites: map[string]*database.Site{key: {ID: "site-1", Domain: "example.com", SiteKey: key, FirstEventAt: visitedAt}}}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	cache := WithSiteKeyCache(store, 30*time.Second, 5*time.Minute).(*siteKeyCachingStore)
	cache.now = func() time.Time { return now }
	ctx := context.Background()

	first, err := cache.GetSiteForIngestKey(ctx, key)
	if err != nil || first == nil || first.ID != "site-1" || store.asked != 1 {
		t.Fatalf("first ask: site %+v, err %v, store asked %d", first, err, store.asked)
	}
	first.Domain = "tampered.example"
	second, _ := cache.GetSiteForIngestKey(ctx, key)
	if store.asked != 1 {
		t.Errorf("a second ask within ttl reached the store (asked %d)", store.asked)
	}
	if second == first || second.Domain != "example.com" {
		t.Errorf("the cache handed out the struct a caller had changed: %+v", second)
	}

	// * Past ttl the store is asked again.
	now = now.Add(31 * time.Second)
	if _, _ = cache.GetSiteForIngestKey(ctx, key); store.asked != 2 {
		t.Errorf("past ttl the store was asked %d time(s) in all, want 2", store.asked)
	}

	// * A failed refresh serves the last good copy while it is younger than maxStale.
	store.err = errors.New("connection refused")
	now = now.Add(4 * time.Minute)
	if site, err := cache.GetSiteForIngestKey(ctx, key); err != nil || site == nil {
		t.Errorf("a failed refresh 4 minutes after the last good copy: site %+v, err %v; want the copy", site, err)
	}
	now = now.Add(2 * time.Minute)
	if site, err := cache.GetSiteForIngestKey(ctx, key); err == nil || site != nil {
		t.Errorf("a failed refresh 6 minutes after the last good copy: site %+v, err %v; want the error", site, err)
	}
	store.err = nil

	// * "Not found" is never kept: a key no site has reaches the store every time.
	asked := store.asked
	for i := 0; i < 3; i++ {
		if site, err := cache.GetSiteForIngestKey(ctx, "ffffffffffffffff"); site != nil || err != nil {
			t.Fatalf("an unknown key: site %+v, err %v", site, err)
		}
	}
	if store.asked-asked != 3 {
		t.Errorf("three asks of an unknown key reached the store %d time(s), want 3", store.asked-asked)
	}

	// * A site that is gone stops being served from memory.
	now = now.Add(31 * time.Second)
	delete(store.sites, key)
	if site, _ := cache.GetSiteForIngestKey(ctx, key); site != nil {
		t.Errorf("a deleted site was still served: %+v", site)
	}
	if len(cache.entries) != 0 {
		t.Errorf("the cache still holds %d entry(ies) after its only site was deleted", len(cache.entries))
	}

	// * A string that is not a key: no map entry, no store call, no site.
	asked = store.asked
	for _, notAKey := range []string{"", "example.com", "0123456789ABCDEF", "0123456789abcde", strings.Repeat("a", 4096)} {
		if site, err := cache.GetSiteForIngestKey(ctx, notAKey); site != nil || err != nil {
			t.Errorf("%q: site %+v, err %v", notAKey, site, err)
		}
	}
	if store.asked != asked || len(cache.entries) != 0 {
		t.Errorf("strings that are not keys reached the store (%d) or the map (%d)", store.asked-asked, len(cache.entries))
	}
}

// * A site's recorded hosts are shown without those inside its address tree today: once the address is changed to a
// * host (or to a parent of it), that host's visits count and its row is history. A local page is always shown.
// *
// * MUTATION CHECK: return the rows unfiltered and the in-tree hosts come back; filter by exact match and the
// * subdomain comes back.
func TestSightingsElsewhereLeavesOutHostsInsideTheSitesTree(t *testing.T) {
	site := &database.Site{ID: "site-1", Domain: "www.example.com"}
	rows := []database.ScriptSighting{
		{Host: "example.com", Kind: database.SightingKindOther},
		{Host: "blog.example.com", Kind: database.SightingKindOther},
		{Host: "example.org", Kind: database.SightingKindOther},
		{Host: "localhost", Kind: database.SightingKindLocal},
	}
	got := sightingsElsewhere(site, rows)
	if len(got) != 2 || got[0].Host != "example.org" || got[1].Host != "localhost" {
		t.Errorf("sightingsElsewhere = %+v, want example.org and localhost", got)
	}
	if none := sightingsElsewhere(site, nil); none == nil || len(none) != 0 {
		t.Errorf("no rows must give an empty list, never nil (it serialises as [] and not null): %#v", none)
	}
}

// * The key goes out with the site to the site's own team and is in no public view of a site: the share page's view
// * and the public endpoint's answer are built field by field, and neither names it.
// *
// * MUTATION CHECK: add the key to PublicSiteView or to PublicSiteResponse and its half goes red.
func TestTheSiteKeyIsInNoPublicViewOfASite(t *testing.T) {
	const key = "0123456789abcdef"
	site := &database.Site{ID: "site-1", Domain: "example.com", Name: "Example", SiteKey: key, SharePages: []string{"dashboard"}}

	team, err := json.Marshal(site)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(team), `"site_key":"`+key+`"`) {
		t.Errorf("the site as its own team gets it carries no site_key: %s", team)
	}
	for label, v := range map[string]any{"the share page's view": NewPublicSiteView(site), "the public endpoint's answer": NewPublicSiteResponse(site)} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), key) || strings.Contains(string(raw), "site_key") {
			t.Errorf("%s carries the site's key: %s", label, raw)
		}
	}
}
