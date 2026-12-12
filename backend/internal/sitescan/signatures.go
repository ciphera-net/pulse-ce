package sitescan

import (
	"path"
	"sort"
	"strings"
)

// Signature is one tool or company the classifier can name, and the observations that prove it.
//
// 🔴 The list is written from each vendor's OWN documentation (design §3.4): every entry names its
// sources, the date they were read, and a public site on which a scan proved the entry fires.
// Third-party tracker lists are not copied (their licences carry share-alike, copyleft or
// non-commercial terms). TestSignaturesAreSourced refuses an entry without all three.
type Signature struct {
	ID       string
	Name     string
	Company  string
	Category string

	// Hosts: a request to this host or any subdomain of it.
	Hosts []string
	// Paths: "host/path-prefix" for a host shared with other products (www.googletagmanager.com
	// serves both Google Tag Manager and gtag.js).
	Paths []string
	// Files: a request whose path ends in this file name, on any host: a script the site serves
	// itself (matomo.js, AppMeasurement.js).
	Files []string
	// AnyPaths: a request whose path starts with this, on any host (/cdn-cgi/rum).
	AnyPaths []string
	// Cookies: names, with * for any run of characters (_ga_*, ph_*_posthog).
	Cookies []string
	// Globals: window globals the vendor's snippet defines (the runner reports booleans only).
	Globals []string

	// Weak lists markers (cookie patterns or globals, as written above) that another tool shares,
	// such as Matomo's _paq and _pk_id cookie, which Piwik PRO also sets. An entry found by weak
	// markers alone is dropped when its YieldsTo entry is found.
	Weak     []string
	YieldsTo string

	Sources  []string
	Checked  string // DD-MM-YYYY, when the sources were read
	ProvenOn string // "<site> (DD-MM-YYYY)": a scan of a public site that showed the entry firing
}

func hostMatches(host, suffix string) bool {
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}

func (s *Signature) matchesRequest(host, p string) bool {
	for _, h := range s.Hosts {
		if hostMatches(host, h) {
			return true
		}
	}
	for _, hp := range s.Paths {
		i := strings.IndexByte(hp, '/')
		if i <= 0 {
			continue
		}
		if hostMatches(host, hp[:i]) && strings.HasPrefix(p, hp[i:]) {
			return true
		}
	}
	for _, f := range s.Files {
		if p == "/"+f || strings.HasSuffix(p, "/"+f) {
			return true
		}
	}
	for _, ap := range s.AnyPaths {
		if strings.HasPrefix(p, ap) {
			return true
		}
	}
	return false
}

// matchesCookie reports the pattern that matched, so the caller can tell a weak marker.
func (s *Signature) matchesCookie(name string) (string, bool) {
	for _, c := range s.Cookies {
		if ok, _ := path.Match(c, name); ok {
			return c, true
		}
	}
	return "", false
}

func (s *Signature) matchesGlobal(name string) bool {
	for _, g := range s.Globals {
		if g == name {
			return true
		}
	}
	return false
}

func (s *Signature) isWeak(marker string) bool {
	for _, w := range s.Weak {
		if w == marker {
			return true
		}
	}
	return false
}

// Globals is every window global the signatures name, sorted: the list the runner is asked to check
// with each scan, so the signatures here are the one list (runner/scan-page.mjs checkGlobals).
func Globals() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range signatures {
		for _, g := range s.Globals {
			if !seen[g] {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	sort.Strings(out)
	return out
}

// signatures is the list: 42 entries, each written from the vendor's own documentation (sources below, read
// 18-11-2026) and proven by a scan of a public site on 18-11-2026 with the runner's scan job (Chrome 158).
// Built by an internal note from the research and its corrections
// (false positives removed: generic globals, shared hosts, shared cookies; see that folder's README). Left out
// for want of a proof, to be added once a scan shows them: Pirsch, Swetrix, Criteo, Snap Pixel, TikTok Pixel,
// Pinterest Tag. An entry ships only with all three (TestSignaturesAreSourced).
var signatures = []Signature{
	{
		ID: "google-analytics", Name: "Google Analytics", Company: "Google", Category: CategoryAnalytics,
		Hosts:   []string{"google-analytics.com", "analytics.google.com"},
		Cookies: []string{"_ga", "_ga_*", "_gid", "_gat*", "__utma", "__utmb", "__utmc", "__utmt", "__utmz"},
		Sources: []string{"https://developers.google.com/tag-platform/tag-manager/web/csp", "https://support.google.com/analytics/answer/9304153", "https://business.safety.google/adscookies/"},
		Checked: "18-11-2026", ProvenOn: "marketingplatform.google.com (18-11-2026)",
	},
	{
		ID: "google-tag-manager", Name: "Google Tag Manager", Company: "Google", Category: CategoryTagManager,
		Paths:   []string{"www.googletagmanager.com/gtm.js"},
		Cookies: []string{"_dc_gtm_*"},
		Sources: []string{"https://developers.google.com/tag-platform/tag-manager/web/csp", "https://business.safety.google/adscookies/"},
		Checked: "18-11-2026", ProvenOn: "amplitude.com (18-11-2026)",
	},
	{
		ID: "google-ads-doubleclick", Name: "Google Ads", Company: "Google", Category: CategoryAdvertising,
		Hosts:   []string{"googleadservices.com", "doubleclick.net", "googlesyndication.com"},
		Cookies: []string{"_gcl_au", "_gcl_aw", "_gcl_dc", "_gcl_gb", "_gcl_ha", "_gcl_gf", "_gcl_gs", "_gcl_ag", "__gads", "__gpi", "IDE", "test_cookie", "DSID", "FLC"},
		Sources: []string{"https://developers.google.com/tag-platform/tag-manager/web/csp", "https://business.safety.google/adscookies/"},
		Checked: "18-11-2026", ProvenOn: "amplitude.com (18-11-2026)",
	},
	{
		ID: "adobe-analytics", Name: "Adobe Analytics", Company: "Adobe", Category: CategoryAnalytics,
		Hosts:   []string{"omtrdc.net", "2o7.net", "demdex.net", "adobedc.net"},
		Paths:   []string{"cdn1.adoberesources.net/alloy/"},
		Files:   []string{"AppMeasurement.js", "s_code.js"},
		Cookies: []string{"s_vi", "s_fid", "AMCV_*", "kndctr_*"},
		Globals: []string{"s_gi", "alloy"},
		Sources: []string{"https://raw.githubusercontent.com/AdobeDocs/analytics.en/main/help/technotes/cookies/cookies.md", "https://raw.githubusercontent.com/AdobeDocs/experience-platform.en/main/help/collection/js/commands/configure/edgedomain.md", "https://raw.githubusercontent.com/AdobeDocs/experience-platform.en/main/help/collection/js/install/base-code.md", "https://raw.githubusercontent.com/AdobeDocs/analytics.en/main/help/implement/js/overview.md", "https://raw.githubusercontent.com/AdobeDocs/analytics.en/main/help/implement/js/h-code/overview.md", "https://raw.githubusercontent.com/AdobeDocs/experience-platform.en/main/help/collection/identity/troubleshooting.md", "https://raw.githubusercontent.com/AdobeDocs/analytics.en/main/help/implement/vars/functions/s-gi.md"},
		Checked: "18-11-2026", ProvenOn: "edition.cnn.com (18-11-2026)",
	},
	{
		ID: "adobe-experience-platform-tags", Name: "Adobe Experience Platform Tags", Company: "Adobe", Category: CategoryTagManager,
		Hosts:   []string{"assets.adobedtm.com"},
		Globals: []string{"_satellite"},
		Sources: []string{"https://raw.githubusercontent.com/AdobeDocs/experience-platform.en/main/help/tags/ui/publishing/hosts/managed-by-adobe-host.md", "https://raw.githubusercontent.com/AdobeDocs/experience-platform.en/main/help/tags/extensions/client/core/overview.md"},
		Checked: "18-11-2026", ProvenOn: "ads.microsoft.com (18-11-2026)",
	},
	{
		ID: "tealium-iq", Name: "Tealium iQ", Company: "Tealium", Category: CategoryTagManager,
		Hosts:   []string{"tiqcdn.com", "tealiumiq.com"},
		Paths:   []string{"tags.tiqcdn.com/utag/"},
		Cookies: []string{"utag_main", "utag_main_*", "TAPID"},
		Globals: []string{"utag_data", "utag"},
		Sources: []string{"https://docs.tealium.com/platforms/javascript/install/index.md", "https://docs.tealium.com/server-side/settings/tealium-content-security-policies-reference-guide/index.md", "https://docs.tealium.com/platforms/javascript/api/cookie-functions/index.md", "https://docs.tealium.com/server-side/visitor-stitching/tapid/index.md"},
		Checked: "18-11-2026", ProvenOn: "business.linkedin.com (18-11-2026)",
	},
	{
		ID: "matomo", Name: "Matomo", Company: "InnoCraft", Category: CategoryAnalytics,
		Files:    []string{"matomo.js", "matomo.php", "piwik.js", "piwik.php"},
		Cookies:  []string{"_pk_id*", "_pk_ses*", "_pk_ref*", "_pk_cvar*", "_pk_hsr*", "mtm_consent_removed", "mtm_cookie_consent"},
		Globals:  []string{"_paq", "_mtm", "matomoAsyncInit"},
		Weak:     []string{"_pk_id*", "_pk_ses*", "_pk_ref*", "_pk_cvar*", "_pk_hsr*", "_paq"},
		YieldsTo: "piwik-pro",
		Sources:  []string{"https://developer.matomo.org/guides/tracking-javascript-guide", "https://raw.githubusercontent.com/matomo-org/matomo/5.x-dev/js/piwik.js", "https://raw.githubusercontent.com/matomo-org/matomo/5.x-dev/piwik.php", "https://developer.matomo.org/guides/tagmanager/embedding", "https://matomo.org/faq/general/faq_146/"},
		Checked:  "18-11-2026", ProvenOn: "www.bundestag.de (18-11-2026)",
	},
	{
		ID: "piwik-pro", Name: "Piwik PRO", Company: "Piwik PRO", Category: CategoryAnalytics,
		Hosts:   []string{"piwik.pro"},
		Files:   []string{"ppms.js", "ppms.php"},
		Cookies: []string{"ppms_privacy_*", "stg_*", "_stg_optout"},
		Globals: []string{"ppms"},
		Sources: []string{"https://help.piwik.pro/support/getting-started/no-piwik-pro-tag-manager-install-a-tracking-code/", "https://help.piwik.pro/support/privacy/cookies-created-for-visitors-by-piwik-pro/", "https://developers.piwik.pro/docs/overview-consent-manager-js-api.md", "https://developers.piwik.pro/docs/plain-javascript-browser-js-api.md"},
		Checked: "18-11-2026", ProvenOn: "commission.europa.eu (18-11-2026)",
	},
	{
		ID: "plausible", Name: "Plausible Analytics", Company: "Plausible Insights", Category: CategoryAnalytics,
		Hosts:   []string{"plausible.io"},
		Paths:   []string{"plausible.io/api/event", "plausible.io/js/pa-", "plausible.io/js/plausible.js"},
		Globals: []string{"plausible"},
		Sources: []string{"https://raw.githubusercontent.com/plausible/docs/master/docs/events-api.md", "https://raw.githubusercontent.com/plausible/docs/master/docs/consent-management-platforms.md", "https://raw.githubusercontent.com/plausible/docs/master/docs/change-domain-name.md", "https://raw.githubusercontent.com/plausible/docs/master/docs/npm-package.md"},
		Checked: "18-11-2026", ProvenOn: "plausible.io (18-11-2026)",
	},
	{
		ID: "fathom", Name: "Fathom Analytics", Company: "Conva Ventures", Category: CategoryAnalytics,
		Hosts:   []string{"cdn.usefathom.com", "cdn-eu.usefathom.com"},
		Paths:   []string{"cdn.usefathom.com/script.js", "cdn-eu.usefathom.com/script.js"},
		Globals: []string{"fathom"},
		Sources: []string{"https://usefathom.com/docs/script/embed", "https://usefathom.com/docs/script/eu-isolation"},
		Checked: "18-11-2026", ProvenOn: "usefathom.com (18-11-2026)",
	},
	{
		ID: "simple-analytics", Name: "Simple Analytics", Company: "Simple Analytics", Category: CategoryAnalytics,
		Hosts:   []string{"scripts.simpleanalyticscdn.com", "queue.simpleanalyticscdn.com"},
		Paths:   []string{"scripts.simpleanalyticscdn.com/latest.js", "queue.simpleanalyticscdn.com/noscript.gif"},
		Globals: []string{"sa_event", "sa_settings"},
		Sources: []string{"https://docs.simpleanalytics.com/csp", "https://docs.simpleanalytics.com/script", "https://docs.simpleanalytics.com/without-javascript", "https://docs.simpleanalytics.com/events"},
		Checked: "18-11-2026", ProvenOn: "www.simpleanalytics.com (18-11-2026)",
	},
	{
		ID: "umami", Name: "Umami", Company: "Umami Software", Category: CategoryAnalytics,
		Hosts:   []string{"cloud.umami.is", "gateway.umami.is"},
		Paths:   []string{"cloud.umami.is/script.js", "gateway.umami.is/api/send"},
		Globals: []string{"umami", "umamiConfig"},
		Sources: []string{"https://umami.is/llms.txt", "https://umami.is/docs/api/sending-stats", "https://docs.umami.is/docs/collect-data", "https://raw.githubusercontent.com/umami-software/umami/master/src/tracker/index.ts"},
		Checked: "18-11-2026", ProvenOn: "umami.is (18-11-2026)",
	},
	{
		ID: "cabin", Name: "Cabin", Company: "Cabin", Category: CategoryAnalytics,
		Hosts:   []string{"scripts.withcabin.com", "ping.withcabin.com"},
		Paths:   []string{"scripts.withcabin.com/hello.js", "ping.withcabin.com/hello", "ping.withcabin.com/duration", "ping.withcabin.com/event", "ping.withcabin.com/cache"},
		Globals: []string{"cabin"},
		Sources: []string{"https://docs.withcabin.com/install", "https://raw.githubusercontent.com/withcabin/hello.js/main/hello.ts"},
		Checked: "18-11-2026", ProvenOn: "withcabin.com (18-11-2026)",
	},
	{
		ID: "goatcounter", Name: "GoatCounter", Company: "GoatCounter", Category: CategoryAnalytics,
		Hosts:   []string{"gc.zgo.at", "goatcounter.com"},
		Paths:   []string{"gc.zgo.at/count.js", "goatcounter.com/count"},
		Globals: []string{"goatcounter"},
		Sources: []string{"https://www.goatcounter.com/help/js", "https://www.goatcounter.com/help/pixel"},
		Checked: "18-11-2026", ProvenOn: "www.goatcounter.com (18-11-2026)",
	},
	{
		ID: "rybbit", Name: "Rybbit", Company: "Rybbit", Category: CategoryAnalytics,
		Hosts:   []string{"app.rybbit.io"},
		Paths:   []string{"app.rybbit.io/api/script.js", "app.rybbit.io/api/track", "app.rybbit.io/api/identify", "app.rybbit.io/api/session-replay/record/", "app.rybbit.io/api/site/tracking-config/", "app.rybbit.io/api/replay.js"},
		Globals: []string{"rybbit"},
		Sources: []string{"https://rybbit.io/docs/script", "https://raw.githubusercontent.com/rybbit-io/rybbit/master/server/src/analytics-script/tracking.ts", "https://raw.githubusercontent.com/rybbit-io/rybbit/master/server/src/analytics-script/config.ts", "https://raw.githubusercontent.com/rybbit-io/rybbit/master/server/src/analytics-script/sessionReplay.ts"},
		Checked: "18-11-2026", ProvenOn: "rybbit.io (18-11-2026)",
	},
	{
		ID: "posthog", Name: "PostHog", Company: "PostHog", Category: CategoryAnalytics,
		Hosts:   []string{"us.i.posthog.com", "us-assets.i.posthog.com", "eu.i.posthog.com", "eu-assets.i.posthog.com"},
		Paths:   []string{"i.posthog.com/e/", "i.posthog.com/i/v0/e/", "i.posthog.com/i/v1/", "i.posthog.com/flags", "assets.i.posthog.com/static/", "assets.i.posthog.com/array/", "i.posthog.com/s/"},
		Cookies: []string{"ph_*_posthog", "__ph_opt_in_out_*"},
		Globals: []string{"posthog"},
		Sources: []string{"https://raw.githubusercontent.com/PostHog/posthog.com/master/contents/docs/advanced/content-security-policy.md", "https://raw.githubusercontent.com/PostHog/posthog-js/main/packages/browser/src/posthog-core.ts", "https://raw.githubusercontent.com/PostHog/posthog-js/main/packages/browser/src/request.ts", "https://raw.githubusercontent.com/PostHog/posthog.com/master/contents/docs/advanced/proxy/proxy-reference.mdx", "https://raw.githubusercontent.com/PostHog/posthog-js/main/packages/browser/src/utils/request-router.ts", "https://raw.githubusercontent.com/PostHog/posthog-js/main/packages/browser/src/posthog-persistence.ts", "https://raw.githubusercontent.com/PostHog/posthog-js/main/packages/browser/src/consent.ts"},
		Checked: "18-11-2026", ProvenOn: "posthog.com (18-11-2026)",
	},
	{
		ID: "mixpanel", Name: "Mixpanel", Company: "Mixpanel", Category: CategoryAnalytics,
		Hosts:   []string{"cdn.mxpnl.com", "api-eu.mixpanel.com", "api-in.mixpanel.com", "api-js.mixpanel.com"},
		Paths:   []string{"cdn.mxpnl.com/libs/mixpanel-2-latest.min.js", "api-js.mixpanel.com/track/", "api-js.mixpanel.com/engage/", "api-js.mixpanel.com/groups/", "api-js.mixpanel.com/record/", "api-js.mixpanel.com/flags/", "api-js.mixpanel.com/settings/", "api-eu.mixpanel.com/track/", "api-eu.mixpanel.com/engage/"},
		Cookies: []string{"mp_*_mixpanel"},
		Globals: []string{"mixpanel"},
		Sources: []string{"https://docs.mixpanel.com/docs/tracking-methods/sdks/javascript", "https://raw.githubusercontent.com/mixpanel/mixpanel-js/master/src/mixpanel-core.js", "https://raw.githubusercontent.com/mixpanel/mixpanel-js/master/src/mixpanel-persistence.js"},
		Checked: "18-11-2026", ProvenOn: "mixpanel.com (18-11-2026)",
	},
	{
		ID: "x-pixel", Name: "X Pixel", Company: "X", Category: CategoryAdvertising,
		Hosts:   []string{"static.ads-twitter.com", "ads-twitter.com", "ads-api.twitter.com", "analytics.twitter.com"},
		Paths:   []string{"static.ads-twitter.com/uwt.js"},
		Globals: []string{"twq"},
		Sources: []string{"https://business.x.com/en/help/campaign-measurement-and-analytics/conversion-tracking-for-websites"},
		Checked: "18-11-2026", ProvenOn: "umami.is (18-11-2026)",
	},
	{
		ID: "onetrust", Name: "OneTrust", Company: "OneTrust", Category: CategoryConsent,
		Hosts:   []string{"cdn.cookielaw.org", "geolocation.onetrust.com", "cookie-cdn.cookiepro.com"},
		Paths:   []string{"cdn.cookielaw.org/scripttemplates/"},
		Cookies: []string{"OptanonAlertBoxClosed", "OptanonConsent"},
		Globals: []string{"OneTrust", "OptanonWrapper", "OnetrustActiveGroups"},
		Sources: []string{"https://developer.onetrust.com/onetrust/docs/content-security-policy-cdn", "https://developer.onetrust.com/onetrust/docs/custom-geolocation-integration", "https://developer.onetrust.com/onetrust/docs/javascript-api", "https://developer.onetrust.com/onetrust/docs/javascript-events-guide"},
		Checked: "18-11-2026", ProvenOn: "edition.cnn.com (18-11-2026)",
	},
	{
		ID: "cookiebot", Name: "Cookiebot", Company: "Usercentrics", Category: CategoryConsent,
		Hosts:   []string{"consent.cookiebot.com", "consent.cookiebot.eu"},
		Paths:   []string{"consent.cookiebot.com/uc.js"},
		Cookies: []string{"CookieConsent"},
		Globals: []string{"Cookiebot"},
		Sources: []string{"https://www.cookiebot.com/en/developer/", "https://raw.githubusercontent.com/Usercentrics/gtm-templates-cookiebot-cmp/main/template.tpl", "https://raw.githubusercontent.com/Usercentrics/gtm-templates-cookiebot-variable/main/template.tpl"},
		Checked: "18-11-2026", ProvenOn: "www.cookiebot.com (18-11-2026)",
	},
	{
		ID: "sourcepoint", Name: "Sourcepoint", Company: "Sourcepoint", Category: CategoryConsent,
		Hosts:   []string{"cdn.privacy-mgmt.com"},
		Paths:   []string{"cdn.privacy-mgmt.com/unified/wrapperMessagingWithoutDetection.js"},
		Globals: []string{"_sp_", "_sp_queue"},
		Sources: []string{"https://raw.githubusercontent.com/SourcePointUSA/sdks-auth-consent-test-page/main/index.html", "https://raw.githubusercontent.com/SourcePointUSA/sdks-auth-consent-test-page/main/main.js"},
		Checked: "18-11-2026", ProvenOn: "www.bbc.com (18-11-2026)",
	},
	{
		ID: "usercentrics", Name: "Usercentrics", Company: "Usercentrics", Category: CategoryConsent,
		Hosts:   []string{"app.usercentrics.eu", "web.cmp.usercentrics.eu"},
		Paths:   []string{"app.usercentrics.eu/browser-ui/latest/loader.js", "web.cmp.usercentrics.eu/ui/loader.js", "web.cmp.usercentrics.eu/tcf/stub.js"},
		Sources: []string{"https://raw.githubusercontent.com/Usercentrics/gtm-templates-usercentrics-cmp/main/template.tpl"},
		Checked: "18-11-2026", ProvenOn: "matomo.org (18-11-2026)",
	},
	{
		ID: "cookieyes", Name: "CookieYes", Company: "CookieYes", Category: CategoryConsent,
		Hosts:   []string{"cdn-cookieyes.com", "cookieyes.com"},
		Cookies: []string{"cookieyes-consent"},
		Globals: []string{"CookieYesSDK"},
		Sources: []string{"https://raw.githubusercontent.com/cookieyes/cookieyes/main/sdk/devtools/src/scanner/vendors.ts", "https://raw.githubusercontent.com/cookieyes/cookieyes/main/sdk/core/README.md", "https://raw.githubusercontent.com/cookieyes/cookieyes/main/sdk/core/CHANGELOG.md"},
		Checked: "18-11-2026", ProvenOn: "www.cookieyes.com (18-11-2026)",
	},
	{
		ID: "iubenda", Name: "iubenda", Company: "iubenda", Category: CategoryConsent,
		Hosts:   []string{"cdn.iubenda.com"},
		Paths:   []string{"cdn.iubenda.com/cs/", "cdn.iubenda.com/cookie_solution/iubenda_cs.js", "cdn.iubenda.com/iubenda.js"},
		Cookies: []string{"_iub_cs-*"},
		Globals: []string{"_iub"},
		Sources: []string{"https://raw.githubusercontent.com/iubenda/cookie-law-solution-codesnippets/master/function_isConsentGiven.js", "https://www.iubenda.com/en/help/1205-how-to-manage-the-iubenda-consent-solution-cookie", "https://github.com/iubenda/cookie-law-solution-codesnippets", "https://github.com/iubenda/cookie-law-solution-codesnippets/blob/master/function_isConsentGiven.js"},
		Checked: "18-11-2026", ProvenOn: "www.iubenda.com (18-11-2026)",
	},
	{
		ID: "trustarc", Name: "TrustArc", Company: "TrustArc", Category: CategoryConsent,
		Hosts:   []string{"consent.trustarc.com"},
		Paths:   []string{"consent.trustarc.com/notice", "consent.trustarc.com/v2/notice/"},
		Cookies: []string{"cmapi_cookie_privacy", "notice_behavior"},
		Globals: []string{"truste"},
		Sources: []string{"https://raw.githubusercontent.com/trustarc/trustarc-gcm-template-v2/main/template.tpl", "https://raw.githubusercontent.com/trustarc/trustarc-cmp-gcm-template/main/template.tpl"},
		Checked: "18-11-2026", ProvenOn: "mixpanel.com (18-11-2026)",
	},
	{
		ID: "amplitude", Name: "Amplitude", Company: "Amplitude", Category: CategoryAnalytics,
		Hosts:   []string{"cdn.amplitude.com", "api2.amplitude.com", "api.eu.amplitude.com", "api-sr.amplitude.com", "api-sr.eu.amplitude.com"},
		Paths:   []string{"cdn.amplitude.com/libs/analytics-browser-", "api2.amplitude.com/2/httpapi", "api2.amplitude.com/batch", "api.eu.amplitude.com/2/httpapi", "api.eu.amplitude.com/batch", "api-sr.amplitude.com/sessions/v2/track", "api-sr.eu.amplitude.com/sessions/v2/track"},
		Cookies: []string{"AMP_MKTG_*"},
		Globals: []string{"amplitude"},
		Sources: []string{"https://amplitude.com/docs/sdks/analytics/browser/browser-sdk-2", "https://raw.githubusercontent.com/amplitude/Amplitude-TypeScript/main/packages/session-replay-browser/src/constants.ts", "https://raw.githubusercontent.com/amplitude/Amplitude-TypeScript/main/packages/analytics-core/src/types/constants.ts", "https://raw.githubusercontent.com/amplitude/Amplitude-TypeScript/main/packages/analytics-core/src/cookie-name.ts"},
		Checked: "18-11-2026", ProvenOn: "amplitude.com (18-11-2026)",
	},
	{
		ID: "segment", Name: "Segment", Company: "Twilio", Category: CategoryAnalytics,
		Hosts:   []string{"cdn.segment.com", "api.segment.io"},
		Paths:   []string{"cdn.segment.com/analytics.js/v1/", "cdn.segment.com/v1/projects/", "api.segment.io/v1/"},
		Cookies: []string{"ajs_anonymous_id", "ajs_user_id", "ajs_user_traits", "ajs_group_id", "ajs_group_properties"},
		Sources: []string{"https://github.com/segmentio/analytics-next/blob/master/packages/browser/src/lib/parse-cdn.ts", "https://github.com/segmentio/analytics-next/blob/master/packages/browser/src/core/constants/index.ts", "https://github.com/segmentio/analytics-next/blob/master/packages/browser/src/browser/index.ts", "https://github.com/segmentio/analytics-next/blob/master/packages/browser/src/core/user/index.ts", "https://github.com/segmentio/analytics-next/blob/master/packages/browser/src/lib/global-analytics-helper.ts"},
		Checked: "18-11-2026", ProvenOn: "segment.com (18-11-2026)",
	},
	{
		ID: "heap", Name: "Heap", Company: "Heap", Category: CategoryAnalytics,
		Hosts:   []string{"heapanalytics.com", "cdn.us.heap-api.com", "c.us.heap-api.com", "cdn.eu.heap-api.com", "c.eu.heap-api.com"},
		Paths:   []string{"cdn.heapanalytics.com/js/heap-", "cdn.us.heap-api.com/config/"},
		Globals: []string{"heapReadyCb"},
		Sources: []string{"https://developers.heap.io/docs/web", "https://developers.heap.io/docs/install-heapjs"},
		Checked: "18-11-2026", ProvenOn: "www.heap.io (18-11-2026)",
	},
	{
		ID: "hotjar", Name: "Hotjar", Company: "Hotjar", Category: CategorySessionReplay,
		Hosts:   []string{"hotjar.com"},
		Paths:   []string{"static.hotjar.com/c/hotjar-"},
		Globals: []string{"_hjSettings"},
		Sources: []string{"https://github.com/Hotjar/hotjar-js/blob/master/README.md", "https://github.com/Hotjar/hotjar-js/blob/master/src/utils.ts"},
		Checked: "18-11-2026", ProvenOn: "www.hotjar.com (18-11-2026)",
	},
	{
		ID: "microsoft-clarity", Name: "Microsoft Clarity", Company: "Microsoft", Category: CategorySessionReplay,
		Hosts:   []string{"clarity.ms"},
		Cookies: []string{"_clck", "_clsk", "CLID", "ANONCHK"},
		Globals: []string{"clarity"},
		Sources: []string{"https://learn.microsoft.com/en-us/clarity/setup-and-installation/clarity-setup", "https://github.com/microsoft/agent-academy/blob/main/docs/.vitepress/config.mts", "https://learn.microsoft.com/en-us/clarity/setup-and-installation/cookie-list", "https://learn.microsoft.com/en-us/clarity/setup-and-installation/clarity-api"},
		Checked: "18-11-2026", ProvenOn: "clarity.microsoft.com (18-11-2026)",
	},
	{
		ID: "cloudflare-web-analytics", Name: "Cloudflare Web Analytics", Company: "Cloudflare", Category: CategoryAnalytics,
		Hosts:    []string{"static.cloudflareinsights.com", "cloudflareinsights.com"},
		Paths:    []string{"static.cloudflareinsights.com/beacon.min.js"},
		AnyPaths: []string{"/cdn-cgi/rum"},
		Sources:  []string{"https://developers.cloudflare.com/web-analytics/faq/index.md"},
		Checked:  "18-11-2026", ProvenOn: "umami.is (18-11-2026)",
	},
	{
		ID: "vercel-web-analytics", Name: "Vercel Web Analytics", Company: "Vercel", Category: CategoryAnalytics,
		Hosts:    []string{"va.vercel-scripts.com"},
		AnyPaths: []string{"/_vercel/insights/"},
		Globals:  []string{"vaq"},
		Sources:  []string{"https://github.com/vercel/analytics/blob/main/packages/web/src/utils.ts", "https://vercel.com/docs/analytics/package.md", "https://vercel.com/docs/analytics/quickstart.md", "https://github.com/vercel/speed-insights/blob/main/packages/web/src/utils.ts", "https://vercel.com/docs/speed-insights/package.md", "https://github.com/vercel/analytics/blob/main/packages/web/src/queue.ts", "https://github.com/vercel/speed-insights/blob/main/packages/web/src/queue.ts"},
		Checked:  "18-11-2026", ProvenOn: "amplitude.com (18-11-2026)",
	},
	{
		ID: "jetpack-stats", Name: "Jetpack Stats", Company: "Automattic", Category: CategoryAnalytics,
		Hosts:   []string{"stats.wp.com"},
		Paths:   []string{"pixel.wp.com/g.gif", "pixel.wp.com/t.gif"},
		Globals: []string{"_stq"},
		Sources: []string{"https://github.com/Automattic/jetpack/blob/trunk/projects/packages/stats/README.md", "https://github.com/Automattic/jetpack/blob/trunk/projects/plugins/stats/readme.txt", "https://github.com/Automattic/jetpack/blob/trunk/projects/packages/stats/src/class-tracking-pixel.php"},
		Checked: "18-11-2026", ProvenOn: "jetpack.com (18-11-2026)",
	},
	{
		ID: "yandex-metrica", Name: "Yandex Metrica", Company: "Yandex", Category: CategoryAnalytics,
		Hosts:   []string{"mc.yandex.ru", "mc.yandex.com"},
		Paths:   []string{"mc.yandex.ru/metrika/tag.js", "mc.yandex.com/metrika/tag.js", "mc.yandex.ru/watch/", "mc.yandex.com/watch/"},
		Cookies: []string{"_ym_*"},
		Sources: []string{"https://yandex.com/support/metrica/en/code/counter-initialize.md", "https://yandex.com/support/metrica/en/general/alternative-domain.md", "https://yandex.com/support/metrica/en/general/cookie-usage.md", "https://yandex.com/support/metrica/en/code/counter-spa-setup.md"},
		Checked: "18-11-2026", ProvenOn: "metrica.yandex.com (18-11-2026)",
	},
	{
		ID: "pulse", Name: "Pulse", Company: "Ciphera", Category: CategoryAnalytics,
		Paths:   []string{"js.ciphera.net/script.js", "js.ciphera.net/v", "pulse-api.ciphera.net/api/v1/events"},
		Globals: []string{"pulseConfig"},
		Sources: []string{"https://docs.ciphera.net/pulse/script-installation"},
		Checked: "18-11-2026", ProvenOn: "pulse.ciphera.net (18-11-2026)",
	},
	{
		ID: "meta-pixel", Name: "Meta Pixel", Company: "Meta", Category: CategoryAdvertising,
		Paths:   []string{"www.facebook.com/tr"},
		Files:   []string{"fbevents.js"},
		Cookies: []string{"_fbp", "_fbc"},
		Globals: []string{"fbq", "_fbq"},
		Sources: []string{"https://developers.facebook.com/docs/meta-pixel/get-started", "https://developers.facebook.com/docs/marketing-api/conversions-api/parameters/fbp-and-fbc"},
		Checked: "18-11-2026", ProvenOn: "segment.com (18-11-2026)",
	},
	{
		ID: "microsoft-uet", Name: "Microsoft Advertising", Company: "Microsoft", Category: CategoryAdvertising,
		Hosts:   []string{"bat.bing.com", "bat.bing.net"},
		Paths:   []string{"bat.bing.com/bat.js", "bat.bing.com/action/0"},
		Cookies: []string{"_uetsid", "_uetvid"},
		Globals: []string{"uetq"},
		Sources: []string{"https://github.com/MicrosoftDocs/Advertising/blob/main/advertising/msa-help/hlp_BA_CONC_UETv2CSP.md", "https://github.com/MicrosoftDocs/Advertising/blob/main/advertising/msa-help/hlp_BA_CONC_UET_TagHelper.md", "https://github.com/MicrosoftDocs/Advertising/blob/main/advertising/msa-help/hlp_BA_CONC_UET_FAQ.md", "https://github.com/MicrosoftDocs/Advertising/blob/main/advertising/msa-help/hlp_BA_CONC_UETv2CustomEvent.md"},
		Checked: "18-11-2026", ProvenOn: "segment.com (18-11-2026)",
	},
	{
		ID: "linkedin-insight-tag", Name: "LinkedIn Insight Tag", Company: "LinkedIn", Category: CategoryAdvertising,
		Cookies: []string{"li_sugr"},
		Globals: []string{"lintrk"},
		Sources: []string{"https://www.linkedin.com/legal/l/cookie-table", "https://business.linkedin.com/marketing-solutions/insight-tag"},
		Checked: "18-11-2026", ProvenOn: "segment.com (18-11-2026)",
	},
	{
		ID: "hubspot-tracking", Name: "HubSpot", Company: "HubSpot", Category: CategoryAnalytics,
		Hosts:   []string{"hs-scripts.com", "hs-analytics.net", "hs-banner.com", "hsadspixel.net"},
		Paths:   []string{"js.hs-scripts.com/"},
		Cookies: []string{"__hstc", "hubspotutk", "__hssc", "__hssrc", "__hs_opt_out", "__hs_cookie_cat_pref"},
		Globals: []string{"_hsq"},
		Sources: []string{"https://knowledge.hubspot.com/domains-and-urls/ssl-and-domain-security-in-hubspot", "https://developers.hubspot.com/docs/api/events/tracking-code", "https://knowledge.hubspot.com/privacy-and-consent/what-cookies-does-hubspot-set-in-a-visitor-s-browser"},
		Checked: "18-11-2026", ProvenOn: "www.hubspot.com (18-11-2026)",
	},
	{
		ID: "didomi", Name: "Didomi", Company: "Didomi", Category: CategoryConsent,
		Hosts:   []string{"sdk.privacy-center.org", "api.privacy-center.org"},
		Cookies: []string{"didomi_token", "didomi_dcs"},
		Globals: []string{"Didomi", "didomiOnReady", "didomiConfig", "didomiEventListeners"},
		Sources: []string{"https://developers.didomi.io/cmp/web-sdk/getting-started.md", "https://developers.didomi.io/cmp/web-sdk/consent-notice/cookies.md", "https://developers.didomi.io/cmp/web-sdk/reference/api.md", "https://developers.didomi.io/cmp/web-sdk/reference/events.md", "https://developers.didomi.io/cmp/web-sdk/third-parties/iab-frameworks.md"},
		Checked: "18-11-2026", ProvenOn: "www.didomi.io (18-11-2026)",
	},
	{
		ID: "osano", Name: "Osano", Company: "Osano", Category: CategoryConsent,
		Hosts:   []string{"cmp.osano.com"},
		Cookies: []string{"osano_consentmanager"},
		Globals: []string{"Osano"},
		Sources: []string{"https://raw.githubusercontent.com/osano/gtm-template/main/template.tpl"},
		Checked: "18-11-2026", ProvenOn: "www.osano.com (18-11-2026)",
	},
	{
		ID: "iab-tcf", Name: "IAB consent framework", Company: "IAB Europe", Category: CategoryConsent,
		Cookies: []string{"euconsent-v2"},
		Globals: []string{"__tcfapi", "__tcfapiLocator"},
		Sources: []string{"https://raw.githubusercontent.com/InteractiveAdvertisingBureau/GDPR-Transparency-and-Consent-Framework/master/TCFv2/IAB%20Tech%20Lab%20-%20CMP%20API%20v2.md", "https://developers.didomi.io/cmp/web-sdk/consent-notice/cookies.md"},
		Checked: "18-11-2026", ProvenOn: "edition.cnn.com (18-11-2026)",
	},
}
