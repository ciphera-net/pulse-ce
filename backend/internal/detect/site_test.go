package detect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/safehttp"
)

func TestSiteName(t *testing.T) {
	cases := []struct {
		name, page, host, want string
	}{
		{"og:site_name wins over everything", `<html><head><title>Home | Other</title>
			<meta name="application-name" content="App"><meta property="og:site_name" content="Ciphera"></head>`, "ciphera.net", "Ciphera"},
		{"content before property, single quotes", `<head><meta content='Ciphera' property='og:site_name'></head>`, "ciphera.net", "Ciphera"},
		{"application-name when there is no og:site_name", `<head><meta name="application-name" content="Pulse Analytics"><title>x</title></head>`, "pulse.ciphera.net", "Pulse Analytics"},
		{"the title's part that holds the domain's own word", `<head><title>Privacy-first web analytics | Ciphera</title></head>`, "ciphera.net", "Ciphera"},
		{"own word found without spaces or case", `<head><title>Welcome - My Site Builder</title></head>`, "mysitebuilder.com", "My Site Builder"},
		{"a two-part suffix: the word is the registrable label", `<head><title>News · Example Shop</title></head>`, "shop.example.co.uk", "Example Shop"},
		{"no part holds the word: the first part", `<head><title>Fresh bread daily — Since 1950</title></head>`, "bakkerij-janssens.be", "Fresh bread daily"},
		{"a title without a separator is the name", `<head><title>Ciphera</title></head>`, "ciphera.net", "Ciphera"},
		{"a hyphen or colon inside a name is not a separator", `<head><title>Coca-Cola: Taste</title></head>`, "coca-cola.com", "Coca-Cola: Taste"},
		{"entities are decoded", `<head><meta property="og:site_name" content="Tom &amp; Jerry&#39;s"></head>`, "tj.example.org", "Tom & Jerry's"},
		{"whitespace is collapsed", "<head><title>\n   Ciphera \t  Home\n</title></head>", "ciphera.net", "Ciphera Home"},
		{"characters that reorder or hide text are dropped", "<head><meta property=\"og:site_name\" content=\"Ci‮phera​\"></head>", "ciphera.net", "Ciphera"},
		{"a name longer than a name is dropped, the title is used", `<head><meta property="og:site_name" content="` + strings.Repeat("long ", 20) + `"><title>Ciphera</title></head>`, "ciphera.net", "Ciphera"},
		{"only the document's title, never a picture's", `<head><title>Ciphera</title></head><body><svg><title>Logo of something else</title></svg></body>`, "ciphera.net", "Ciphera"},
		{"a title in the body is not the document's", `<head></head><body><title>Not this</title></body>`, "ciphera.net", ""},
		{"markup in a name stays text", `<head><meta property="og:site_name" content="&lt;b&gt;Bold&lt;/b&gt;"></head>`, "bold.example.org", "<b>Bold</b>"},
		{"nothing with a letter or digit", `<head><title> | — </title></head>`, "ciphera.net", ""},
		{"an empty page", ``, "ciphera.net", ""},
		{"an unknown suffix still gives the first part", `<head><title>Intranet | Home</title></head>`, "localhost", "Intranet"},
	}
	for _, c := range cases {
		if got := SiteName(c.page, c.host); got != c.want {
			t.Errorf("%s: SiteName = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestOwnWord(t *testing.T) {
	cases := map[string]string{
		"ciphera.net":         "ciphera",
		"www.ciphera.net":     "ciphera",
		"shop.example.co.uk":  "example",
		"my-site-builder.com": "mysitebuilder",
		"ab.com":              "", // too short to recognise in a title
		"localhost":           "",
		"co.uk":               "",
	}
	for host, want := range cases {
		if got := ownWord(host); got != want {
			t.Errorf("ownWord(%q) = %q, want %q", host, got, want)
		}
	}
}

func lookupOnServer(t *testing.T, handler http.HandlerFunc) (*Site, error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return lookupURL(context.Background(), newTestClient(), srv.URL)
}

func TestLookupReadsNameAndPlatformFromA2xxPage(t *testing.T) {
	site, err := lookupOnServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><meta property="og:site_name" content="Ciphera">
			<meta name="generator" content="WordPress 6.8"></head><body></body></html>`))
	})
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if site.Status != 200 || site.Name != "Ciphera" || site.Framework != "wordpress" || site.FinalHost != "127.0.0.1" {
		t.Errorf("site = %+v, want status 200, name Ciphera, framework wordpress, host 127.0.0.1", *site)
	}
}

// An error page or a bot wall answers, so the address is alive; what such a page says is not the
// site's own name, and it is not read.
func TestLookupTreatsAnErrorPageAsAliveAndReadsNothingFromIt(t *testing.T) {
	for _, status := range []int{403, 404, 500, 503} {
		site, err := lookupOnServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title><meta name="generator" content="WordPress"></head></html>`))
		})
		if err != nil {
			t.Fatalf("status %d: lookup: %v", status, err)
		}
		if site.Status != status || site.Name != "" || site.Framework != "" {
			t.Errorf("status %d: site = %+v, want that status and nothing read", status, *site)
		}
	}
}

func TestLookupReadsNothingFromABodyThatIsNotText(t *testing.T) {
	site, err := lookupOnServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html") // a lie: the bytes are a PNG
		_, _ = w.Write(append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), []byte(`<title>Ciphera</title>`)...))
	})
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if site.Status != 200 || site.Name != "" || site.Framework != "" {
		t.Errorf("site = %+v, want status 200 and nothing read", *site)
	}
}

func TestLookupFollowsARedirectAndNamesWhereItEnded(t *testing.T) {
	end := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html><head><title>Ciphera</title></head></html>`))
	}))
	t.Cleanup(end.Close)
	// * "localhost" and "127.0.0.1" are two hosts to the client, so the hop shows in FinalHost.
	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(end.URL, "127.0.0.1", "localhost", 1), http.StatusFound)
	}))
	t.Cleanup(start.Close)
	site, err := lookupURL(context.Background(), newTestClient(), start.URL)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if site.FinalHost != "localhost" || site.Name != "Ciphera" {
		t.Errorf("site = %+v, want final host localhost and name Ciphera", *site)
	}
}

// The control for every test above: the same server, read with the client production uses, is
// refused before a connection is made. The tests reach their servers only because their client
// allows loopback.
func TestLookupWithTheProductionClientRefusesALocalAddress(t *testing.T) {
	served := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served = true
		_, _ = w.Write([]byte(`<title>internal</title>`))
	}))
	t.Cleanup(srv.Close)
	if _, err := lookupURL(context.Background(), newTestClient(), srv.URL); err != nil || !served {
		t.Fatalf("the test client did not reach the server (err %v, served %v): the control proves nothing", err, served)
	}
	served = false
	site, err := lookupURL(context.Background(), safehttp.NewClient(3*time.Second), srv.URL)
	if err == nil || site != nil || served {
		t.Fatalf("the production client reached a loopback server: site %+v, err %v, served %v", site, err, served)
	}
}

func TestLookupSiteRefusesWhatIsNotABareHost(t *testing.T) {
	for _, in := range []string{"", "https://example.com", "example.com/path", "example.com:8443", "user@example.com", "exa mple.com"} {
		if site, err := LookupSite(context.Background(), in); err == nil || site != nil {
			t.Errorf("LookupSite(%q) = %+v, %v; want an error", in, site, err)
		}
	}
}

// Every platform id a rule can return has a display name, and no name is left for an id no rule returns.
func TestEveryFrameworkHasAName(t *testing.T) {
	src, err := os.ReadFile("detect.go")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, m := range regexp.MustCompile(`Framework:\s*"([a-z0-9]+)"`).FindAllStringSubmatch(string(src), -1) {
		ids[m[1]] = true
	}
	// * The generator table names its ids as the second string of each pair.
	for _, m := range regexp.MustCompile(`\{"[a-z0-9]+",\s*"([a-z0-9]+)"\}`).FindAllStringSubmatch(string(src), -1) {
		ids[m[1]] = true
	}
	if len(ids) < 15 {
		t.Fatalf("found only %d platform ids in detect.go: the patterns of this test no longer match the rules", len(ids))
	}
	var missing, stale []string
	for id := range ids {
		if FrameworkName(id) == "" {
			missing = append(missing, id)
		}
	}
	for id := range frameworkNames {
		if !ids[id] {
			stale = append(stale, id)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) > 0 {
		t.Errorf("platform ids without a display name: %v", missing)
	}
	if len(stale) > 0 {
		t.Errorf("display names for ids no rule returns: %v", stale)
	}
}
