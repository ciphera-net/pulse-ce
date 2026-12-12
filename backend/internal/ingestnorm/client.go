package ingestnorm

import "strings"

// The client triple: the device type, browser and operating system native ingest stores for a request.
//
// MOVED, NOT REWRITTEN. The five parsers below ParseClient were unexported in internal/api (events.go)
// and are moved here byte for byte, so that the one definition of the stored triple can be called by
// everything that has to produce what ingest produces (the demo site's generator) without importing the
// handler package. internal/api keeps one-line unexported aliases of the five, so events.go and its
// tests read as before. Changing a rule below changes every future native event, exactly as for the
// other helpers in this package; the golden tests here and in internal/api are what hold it.

// ParseClient is the (device type, browser, operating system) triple native ingest stores for a request:
// the User-Agent header, the viewport the tracker reported (w x h, 0 when it sent none) and its
// client_os_hint ("iPadOS", or empty). It is what CreateEventHandler computes, in this same combination,
// for a site that collects device info.
//
// The three come back as ingest derives them, before it decides what to write. A browser or an
// operating system no rule recognises is "", which ingest stores as NULL, and none of the three is
// stored for a site with collect_device_info off. Ingest passes "Unknown" for a request without a
// User-Agent header, and that parses exactly as "" does.
func ParseClient(ua string, w, h int, hint string) (device, browser, os string) {
	return ParseDeviceTypeWithHint(ua, w, h, hint), ParseBrowser(ua), ParseOSWithHint(ua, hint)
}

// ParseDeviceType determines device type from user agent and screen size.
func ParseDeviceType(userAgent string, width, height int) string {
	ua := strings.ToLower(userAgent)

	// * Check for mobile devices
	if strings.Contains(ua, "mobile") || strings.Contains(ua, "android") || strings.Contains(ua, "iphone") || strings.Contains(ua, "ipod") {
		return "mobile"
	}

	// * Check for tablets
	if strings.Contains(ua, "tablet") || strings.Contains(ua, "ipad") {
		return "tablet"
	}

	// * Use screen size as fallback
	if width > 0 && height > 0 {
		if width < 768 {
			return "mobile"
		} else if width < 1024 {
			return "tablet"
		}
	}

	return "desktop"
}

// ParseBrowser extracts browser name from user agent.
// Order matters: specific browsers must be checked before generic fallbacks
// because many browsers include "Chrome" or "Safari" in their UA strings.
func ParseBrowser(userAgent string) string {
	ua := strings.ToLower(userAgent)

	// * Specific Chromium-based browsers (all contain "chrome" in their UA)
	if strings.Contains(ua, "samsungbrowser") {
		return "Samsung Internet"
	}
	if strings.Contains(ua, "ucbrowser") {
		return "UC Browser"
	}
	if strings.Contains(ua, "yabrowser") {
		return "Yandex Browser"
	}
	if strings.Contains(ua, "vivaldi") {
		return "Vivaldi"
	}
	if strings.Contains(ua, "brave") {
		return "Brave"
	}
	if strings.Contains(ua, "arc/") {
		return "Arc"
	}
	if strings.Contains(ua, "opr/") || strings.Contains(ua, "opera") {
		return "Opera"
	}
	if strings.Contains(ua, "silk/") {
		return "Silk"
	}
	if strings.Contains(ua, "puffin") {
		return "Puffin"
	}
	if strings.Contains(ua, "duckduckgo") {
		return "DuckDuckGo"
	}
	if strings.Contains(ua, "maxthon") {
		return "Maxthon"
	}
	// * Edge before Safari: Edge iOS (EdgiOS) contains "safari" but not "chrome"
	if strings.Contains(ua, "edg") {
		return "Edge"
	}

	// * In-app browsers: WebViews that embed Chrome/Safari but append app-specific tokens.
	// * Must be checked BEFORE generic Chrome/Safari/Firefox fallbacks.
	// * Facebook: "FBAN/FBIOS" (iOS), "FB_IAB/FB4A" (Android), "[FBAN/" prefix
	if strings.Contains(ua, "fban") || strings.Contains(ua, "fbav") || strings.Contains(ua, "fb_iab") {
		return "Facebook Browser"
	}
	// * Instagram: "Instagram" token in UA
	if strings.Contains(ua, "instagram") {
		return "Instagram Browser"
	}
	// * Threads (Meta): internal codename "Barcelona"
	if strings.Contains(ua, "barcelona") {
		return "Threads Browser"
	}
	// * TikTok: "BytedanceWebview", "musical_ly", or "TikTok" in UA
	if strings.Contains(ua, "bytedancewebview") || strings.Contains(ua, "musical_ly") || strings.Contains(ua, "tiktok") {
		return "TikTok Browser"
	}
	// * Snapchat: "Snapchat" in UA
	if strings.Contains(ua, "snapchat") {
		return "Snapchat Browser"
	}
	// * Twitter/X: "Twitter" in UA
	if strings.Contains(ua, "twitter") {
		return "Twitter Browser"
	}
	// * LinkedIn: "LinkedInApp" in UA
	if strings.Contains(ua, "linkedinapp") {
		return "LinkedIn Browser"
	}
	// * Pinterest: "Pinterest" in UA
	if strings.Contains(ua, "pinterest") {
		return "Pinterest Browser"
	}
	// * WeChat: "MicroMessenger" in UA
	if strings.Contains(ua, "micromessenger") {
		return "WeChat Browser"
	}
	// * Line: "Line/" in UA
	if strings.Contains(ua, "line/") {
		return "Line Browser"
	}

	// * Specific Gecko-based browsers (contain "firefox" in their UA)
	if strings.Contains(ua, "waterfox") {
		return "Waterfox"
	}
	if strings.Contains(ua, "palemoon") {
		return "Pale Moon"
	}

	// * Generic fallbacks (specific variants already matched above)
	if strings.Contains(ua, "chrome") {
		return "Chrome"
	}
	if strings.Contains(ua, "firefox") {
		return "Firefox"
	}
	if strings.Contains(ua, "safari") {
		return "Safari"
	}

	return ""
}

// ParseOSWithHint resolves the OS, honoring a trusted client-side hint
// before falling back to UA parsing. The only hint currently honored is
// "iPadOS" → "iOS", because iPadOS 13+ reports a user agent that is
// byte-identical to macOS desktop Safari, making server-side UA parsing
// unable to distinguish them. The client sets this hint from
// navigator.maxTouchPoints > 1 + navigator.platform === "MacIntel".
func ParseOSWithHint(userAgent, clientOSHint string) string {
	if clientOSHint == "iPadOS" {
		return "iOS"
	}
	return ParseOS(userAgent)
}

// ParseDeviceTypeWithHint resolves device type, forcing "tablet" when the
// client-side hint indicates iPadOS. Without this, an iPad Pro 12.9" (1024px
// screen width) would fall through to "desktop" in the width-based fallback.
func ParseDeviceTypeWithHint(userAgent string, width, height int, clientOSHint string) string {
	if clientOSHint == "iPadOS" {
		return "tablet"
	}
	return ParseDeviceType(userAgent, width, height)
}

// ParseOS extracts OS name from user agent.
// Order matters: specific OS must be checked before generic fallbacks
// because many UAs contain misleading platform strings.
func ParseOS(userAgent string) string {
	ua := strings.ToLower(userAgent)

	// * Gaming consoles (checked first — Xbox contains "windows", PlayStation/Nintendo are unique)
	if strings.Contains(ua, "playstation") {
		return "PlayStation"
	}
	if strings.Contains(ua, "xbox") {
		return "Xbox"
	}
	if strings.Contains(ua, "nintendo") {
		return "Nintendo"
	}

	// * Smart TV / embedded OS (before Linux — Tizen/webOS UAs contain "linux")
	if strings.Contains(ua, "tizen") {
		return "Tizen"
	}
	if strings.Contains(ua, "webos") || strings.Contains(ua, "web0s") {
		return "webOS"
	}

	// * HarmonyOS before Android (Huawei UAs contain "android" for compat)
	if strings.Contains(ua, "harmonyos") {
		return "HarmonyOS"
	}

	// * KaiOS before iOS ("kaios" contains the substring "ios")
	if strings.Contains(ua, "kaios") {
		return "KaiOS"
	}

	// * Android before Linux (Android UAs contain "Linux")
	if strings.Contains(ua, "android") {
		return "Android"
	}
	// * iOS before macOS (iOS UAs contain "Mac OS")
	if strings.Contains(ua, "iphone") || strings.Contains(ua, "ipad") || strings.Contains(ua, "ipod") {
		return "iOS"
	}

	// * ChromeOS before Linux (CrOS UAs use "X11" platform, no "linux" but check before)
	if strings.Contains(ua, "cros") {
		return "ChromeOS"
	}

	// * BSD variants before generic Linux
	if strings.Contains(ua, "freebsd") {
		return "FreeBSD"
	}
	if strings.Contains(ua, "openbsd") {
		return "OpenBSD"
	}
	if strings.Contains(ua, "netbsd") {
		return "NetBSD"
	}

	// * Generic fallbacks
	if strings.Contains(ua, "windows") {
		return "Windows"
	}
	if strings.Contains(ua, "mac os") || strings.Contains(ua, "macos") {
		return "macOS"
	}
	if strings.Contains(ua, "linux") {
		return "Linux"
	}

	return ""
}
