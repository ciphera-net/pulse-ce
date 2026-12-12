package api

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
)

// matomoGateObservations is the M10-g gate, replayed (PULSE-117; design §3.12m10 M10-g): one
// Tracking-API visit per real user agent sent to a live Matomo 5.14.0 on 27-09-2026, archived, and the
// labels DevicesDetection gave each — browser name, OS name (getOsVersions' label without its
// version) and device-type key — beside the user agent itself. Measured, not assumed: the draft's
// browser table guessed several of these ("Puffin", "Amazon Silk") and they are not what Matomo says.
var matomoGateObservations = []struct{ name, ua, browser, os, device string }{
	{"Facebook iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/456.0.0.35.110;FBBV/599834364;FBDV/iPhone15,2;FBMD/iPhone;FBSN/iOS;FBSV/17.4;FBSS/3;FBID/phone;FBLC/en_US;FBOP/5;FBRV/602023215]", "Facebook", "iOS", "phablet"},
	{"Facebook Android", "Mozilla/5.0 (Linux; Android 14; Pixel 8 Build/UQ1A.240205.004; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/122.0.6261.105 Mobile Safari/537.36 [FB_IAB/FB4A;FBAV/454.0.0.44.109;]", "Facebook", "Android", "smartphone"},
	{"Instagram iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 323.0.3.24.112 (iPhone15,2; iOS 17_4; en_US; en; scale=3.00; 1179x2556; 574453283)", "Instagram", "iOS", "phablet"},
	{"Instagram Android", "Mozilla/5.0 (Linux; Android 14; SM-S918B Build/UP1A.231005.007; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/122.0.6261.105 Mobile Safari/537.36 Instagram 322.0.0.40.96 Android (34/14; 480dpi; 1080x2340; samsung; SM-S918B; dm3q; qcom; en_US; 580117093)", "Instagram", "Android", "smartphone"},
	{"Threads iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Barcelona 321.0.0.16.107 (iPhone15,2; iOS 17_4; en_US; en; scale=3.00; 1179x2556; 572849233)", "Threads", "iOS", "phablet"},
	{"TikTok iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 musical_ly_33.8.0 JsSdk/2.0 NetType/WIFI Channel/App Store ByteLocale/en Region/US ByteFullLocale/en RevealType/Dialog isDarkMode/0 WKWebView/1 BytedanceWebview/d8a21c6", "TikTok", "iOS", "smartphone"},
	{"TikTok Android", "Mozilla/5.0 (Linux; Android 14; Pixel 8 Build/UQ1A.240205.004; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/122.0.6261.105 Mobile Safari/537.36 trill_330804 JsSdk/1.0 NetType/WIFI Channel/googleplay AppName/musical_ly app_version/33.8.4 ByteLocale/en ByteFullLocale/en Region/US AppId/1233 Spark/1.4.9.3-bugfix AppVersion/33.8.4 BytedanceWebview/d8a21c6", "TikTok", "Android", "smartphone"},
	{"Snapchat iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Snapchat/12.80.0.40 (like Safari/8617.2.4.10.8, panda)", "Snapchat", "iOS", "smartphone"},
	{"Twitter iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Twitter for iPhone/10.34", "Twitter", "iOS", "smartphone"},
	{"LinkedIn iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [LinkedInApp]/9.29.8962", "LinkedIn", "iOS", "smartphone"},
	{"Pinterest iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [Pinterest/iOS]", "Pinterest", "iOS", "smartphone"},
	{"WeChat iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 MicroMessenger/8.0.47(0x18002f2c) NetType/WIFI Language/en", "WeChat", "iOS", "smartphone"},
	{"Line iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Safari Line/14.3.0", "Line", "iOS", "smartphone"},
	{"Samsung Internet", "Mozilla/5.0 (Linux; Android 13; SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/23.0 Chrome/115.0.0.0 Mobile Safari/537.36", "Samsung Browser", "Android", "smartphone"},
	{"Edge", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Edg/120.0.2210.91", "Microsoft Edge", "Windows", "desktop"},
	{"Opera", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 OPR/106.0.0.0", "Opera", "Windows", "desktop"},
	{"Yandex", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/118.0.0.0 YaBrowser/23.11.0.0 Safari/537.36", "Yandex Browser", "Windows", "desktop"},
	{"UC Browser", "Mozilla/5.0 (Linux; U; Android 10; en-US; SM-A105F) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/78.0.3904.108 UCBrowser/13.4.0.1306 Mobile Safari/537.36", "UC Browser", "Android", "smartphone"},
	{"Vivaldi", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Vivaldi/6.5.3206.48", "Vivaldi", "Windows", "desktop"},
	{"Brave", "Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 Brave/120", "Brave", "Android", "smartphone"},
	{"DuckDuckGo", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.2 Mobile/15E148 DuckDuckGo/7 Safari/605.1.15", "DuckDuckGo Privacy Browser", "iOS", "smartphone"},
	{"Maxthon", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Maxthon/7.1.8.9000", "Maxthon", "Windows", "desktop"},
	{"Pale Moon", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:102.0) Gecko/20100101 Goanna/6.4 Firefox/102.0 PaleMoon/33.0.1", "Pale Moon", "Windows", "desktop"},
	{"Waterfox", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:115.0) Gecko/20100101 Firefox/115.0 Waterfox/G6.0.5", "Waterfox", "Windows", "desktop"},
	{"Silk", "Mozilla/5.0 (Linux; Android 9; KFMAWI) AppleWebKit/537.36 (KHTML, like Gecko) Silk/121.3.1 like Chrome/121.0.6167.143 Safari/537.36", "Mobile Silk", "Fire OS", "tablet"},
	{"Puffin", "Mozilla/5.0 (X11; U; Linux x86_64; en-US) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/88.0.4324.188 Safari/537.36 Puffin/9.7.2.51367AP", "Puffin Web Browser", "GNU/Linux", "smartphone"},
	{"Headless Chrome", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/120.0.0.0 Safari/537.36", "Headless Chrome", "GNU/Linux", "desktop"},
	{"Chrome iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/122.0.6261.89 Mobile/15E148 Safari/604.1", "Chrome Mobile iOS", "iOS", "smartphone"},
	{"Firefox iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) FxiOS/124.0 Mobile/15E148 Safari/605.1.15", "Firefox Mobile iOS", "iOS", "smartphone"},
	{"Firefox Android", "Mozilla/5.0 (Android 14; Mobile; rv:124.0) Gecko/124.0 Firefox/124.0", "Firefox Mobile", "Android", "smartphone"},
	{"Edge Android", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Mobile Safari/537.36 EdgA/122.0.2365.86", "Microsoft Edge", "Android", "smartphone"},
	{"Opera GX", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 OPR/106.0.0.0 (Edition std-2)", "Opera", "Windows", "desktop"},
	{"Android WebView", "Mozilla/5.0 (Linux; Android 14; Pixel 8 Build/UQ1A.240205.004; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/122.0.6261.105 Mobile Safari/537.36", "Chrome Webview", "Android", "smartphone"},
	{"Arc", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Arc/1.21.1", "Chrome", "Mac", "desktop"},
	{"FreeBSD", "Mozilla/5.0 (X11; FreeBSD amd64; rv:121.0) Gecko/20100101 Firefox/121.0", "Firefox", "FreeBSD", "desktop"},
	{"OpenBSD", "Mozilla/5.0 (X11; OpenBSD amd64; rv:121.0) Gecko/20100101 Firefox/121.0", "Firefox", "OpenBSD", "desktop"},
	{"NetBSD", "Mozilla/5.0 (X11; NetBSD amd64; rv:121.0) Gecko/20100101 Firefox/121.0", "Firefox", "NetBSD", "desktop"},
	{"ChromeOS", "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "Chrome", "Chrome OS", "desktop"},
	{"Tizen", "Mozilla/5.0 (SMART-TV; Linux; Tizen 6.0) AppleWebKit/538.1 (KHTML, like Gecko) Version/6.0 TV Safari/538.1", "Tizen Browser", "Tizen", "tv"},
	{"KaiOS", "Mozilla/5.0 (Mobile; LYF/F300B/LYF-F300B-001-01-15-130718-i;Android; rv:48.0) Gecko/48.0 Firefox/48.0 KAIOS/2.5", "Firefox Mobile", "KaiOS", "feature phone"},
	{"HarmonyOS", "Mozilla/5.0 (Linux; Android 10; HarmonyOS; NOH-AN00) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/99.0 Mobile Safari/537.36", "Chrome Mobile", "HarmonyOS", "smartphone"},
	{"PlayStation", "Mozilla/5.0 (PlayStation; PlayStation 5/3.11) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/15.4 Safari/605.1.15", "NetFront", "PlayStation", "console"},
	{"Xbox", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; Xbox; Xbox Series X) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Edge/20.02", "Microsoft Edge", "Windows", "console"},
	{"Nintendo", "Mozilla/5.0 (Nintendo Switch; WifiWebAuthApplet) AppleWebKit/606.4 (KHTML, like Gecko) NF/6.0.1.15.4 NintendoBrowser/5.1.0.20393", "Nintendo Browser", "Nintendo", "console"},
	{"webOS", "Mozilla/5.0 (Web0S; Linux/SmartTV) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/94.0.4606.128 Safari/537.36 WebAppManager", "Chrome", "webOS", "tv"},
	{"Windows Phone", "Mozilla/5.0 (Windows Phone 10.0; Android 6.0.1; Microsoft; Lumia 950) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/52.0.2743.116 Mobile Safari/537.36 Edge/15.14977", "Microsoft Edge", "Windows Phone", "smartphone"},
}

// Where Matomo and native ingest LEGITIMATELY file one user agent differently, named so the difference
// is a decision, not an accident. Everything else must agree exactly.
var (
	// matomoBrowserCollapses: DeviceDetector does not tell the browser apart. Imported Arc visits land in
	// Chrome — a named, disclosed collapse (the confirm screen and M14's docs).
	matomoBrowserCollapses = map[string]string{"Arc": "Chrome"}
	// matomoBrowserVerbatim: a Matomo label whose native bucket depends on the device, not the label;
	// stored as Matomo wrote it, never guessed.
	matomoBrowserVerbatim = map[string]bool{"Tizen Browser": true, "NetFront": true, "Nintendo Browser": true}
	// matomoOSDifferences: DeviceDetector names the Xbox's OS Windows (native reads "xbox" first), and a
	// Windows Phone user agent is Android or Windows natively depending on its other tokens, so it is
	// kept verbatim.
	matomoOSDifferences = map[string]string{"Xbox": "Windows", "Windows Phone": "Windows Phone"}
	// matomoDeviceDifferences: native files an Android tablet (a Kindle) as mobile, since its user agent
	// says "Android", where Matomo says tablet; and it files Puffin's desktop-shaped user agent as
	// desktop where DeviceDetector knows Puffin's AP suffix is a phone. Matomo's class is kept: it is the
	// device's, and native's is its user agent's accident.
	matomoDeviceDifferences = map[string]string{"Silk": "tablet", "Puffin": "mobile"}
)

// Every live observation maps to exactly what native ingest stores for the same user agent, except the
// differences named above — and each of THOSE is asserted too, so a change to either side is seen.
//
// MUTATION CHECK: map "chrome mobile ios" to "Chrome" (the draft's `Chrome Mobile*`) and the Chrome
// iOS row fails: native stores Safari for CriOS.
func TestMatomoVocabularyAgreesWithNativeIngestOnTheLiveGate(t *testing.T) {
	v := vocab.For(sourceid.Matomo)
	if v == nil {
		t.Fatal("Matomo has no vocabulary")
	}
	for _, o := range matomoGateObservations {
		native := parseBrowser(o.ua)
		got := v.Browser(o.browser)
		switch {
		case matomoBrowserCollapses[o.name] != "":
			if got != matomoBrowserCollapses[o.name] || native == got {
				t.Errorf("%s: the named collapse changed: Matomo %q is stored %q, native %q", o.name, o.browser, got, native)
			}
		case matomoBrowserVerbatim[o.browser]:
			if got != o.browser {
				t.Errorf("%s: %q must be kept verbatim, got %q", o.name, o.browser, got)
			}
		case got != native:
			t.Errorf("%s: Matomo's browser %q is stored %q; native stores %q for the same user agent", o.name, o.browser, got, native)
		}

		nativeOS := parseOS(o.ua)
		gotOS := v.OS(o.os)
		if want, ok := matomoOSDifferences[o.name]; ok {
			if gotOS != want || gotOS == nativeOS {
				t.Errorf("%s: the named OS difference changed: Matomo %q is stored %q, native %q", o.name, o.os, gotOS, nativeOS)
			}
		} else if gotOS != nativeOS {
			t.Errorf("%s: Matomo's OS %q is stored %q; native stores %q", o.name, o.os, gotOS, nativeOS)
		}

		nativeDevice := parseDeviceType(o.ua, 0, 0)
		gotDevice := v.Device(o.device)
		if want, ok := matomoDeviceDifferences[o.name]; ok {
			if gotDevice != want || gotDevice == nativeDevice {
				t.Errorf("%s: the named device difference changed: Matomo %q is stored %q, native %q", o.name, o.device, gotDevice, nativeDevice)
			}
		} else if gotDevice != nativeDevice {
			t.Errorf("%s: Matomo's device %q is stored %q; native stores %q", o.name, o.device, gotDevice, nativeDevice)
		}
	}
}

// 🔴 M10-g's gate: each of native's ten in-app browser buckets has a Matomo label routed to it, measured
// on the live instance — none is a collapse into the WebView's engine the way GA4's are.
func TestMatomoVocabularyReachesEveryNativeInAppBrowser(t *testing.T) {
	v := vocab.For(sourceid.Matomo)
	reached := map[string]bool{}
	for _, o := range matomoGateObservations {
		reached[v.Browser(o.browser)] = true
	}
	for _, bucket := range []string{"Facebook Browser", "Instagram Browser", "Threads Browser", "TikTok Browser", "Snapchat Browser",
		"Twitter Browser", "LinkedIn Browser", "Pinterest Browser", "WeChat Browser", "Line Browser"} {
		if !reached[bucket] {
			t.Errorf("no live Matomo label reaches native's %q: route it, or name it as a disclosed collapse", bucket)
		}
	}
}
