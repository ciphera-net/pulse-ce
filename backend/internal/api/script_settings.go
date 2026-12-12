package api

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * The tracking script's settings come from the site, not from the tag (14-11-2026).
// *
// * Until then every option was a data-* flag on the pasted tag (data-no-scroll, data-ignore-dnt, …), built from the
// * site's saved choices and read by the script from its own tag. A saved choice did nothing until somebody re-pasted
// * the tag, and on 14-11-2026 five of the seven sites whose live tag could be read ran a tag that disagreed with their
// * settings. Every site now pastes the same tag; the script learns the site's settings from the server, and ingest
// * enforces them, so the dashboard is the only place a setting lives.
// * Design: an internal note
// *
// * The settings reach the browser two ways, both carrying ScriptSettings:
// *   - as `c` on every accepted event (acceptEvent), so a browser that sends a pageview anyway learns them with no
// *     extra request;
// *   - from GET PathScriptSettings, asked ONLY by a browser that sends Do Not Track or Global Privacy Control. That
// *     browser must not send a pageview to find out whether the site counts it, so it asks first, with the domain
// *     alone, and sends nothing more unless the site counts it.

// * The events the tracker records on its own, each switched by one of the site's settings.
const (
	eventOutboundLink    = "outbound_link"
	eventFileDownload    = "file_download"
	eventPulseClick      = "pulse_click"
	eventPulseCopy       = "pulse_copy"
	eventPulseFormSubmit = "pulse_form_submit"
)

// ScriptSettings is a site's tracking-script settings as the tracker applies them. The JSON keys are the
// script_features keys the settings page saves (lib/tracking-script.ts) plus the two privacy-signal columns, so the
// database, this API and the script share one vocabulary.
//
// 🔴 Public by design: every value here used to be readable in the site's own page source as a tag attribute, and
// GET PathScriptSettings answers it to anyone. Never add a field that was not public that way.
type ScriptSettings struct {
	Scroll       bool `json:"scroll"`
	Outbound     bool `json:"outbound"`
	Downloads    bool `json:"downloads"`
	Interactions bool `json:"interactions"`
	Clicks       bool `json:"clicks"`
	Copy         bool `json:"copy"`
	Forms        bool `json:"forms"`
	// RespectDNT and RespectGPC are the same for every site since 05-12-2026, and no switch changes them: a browser
	// that sends Do Not Track is never counted (RespectDNT true, and ingest drops what it sends, settingDrop), and one
	// that sends Global Privacy Control is counted like any other (RespectGPC false). Tracker 1.13.0 reads neither key.
	// 🔴 Both stay in the answer: a tracker before 1.13.0 sends nothing from a browser with either signal unless the
	// key for that signal reads exactly false (`s.respect_gpc !== false`), and copies of it live on in caches and on
	// sites that serve the script themselves. Without respect_gpc every one of those would skip GPC browsers again.
	RespectDNT bool `json:"respect_dnt"`
	RespectGPC bool `json:"respect_gpc"`
}

// DefaultScriptSettings is what a site gets for every choice it never saved, and what an unknown domain gets: the
// three features and the three interaction kinds on, interactions themselves off (the same defaults as choicesFrom in
// pulse-frontend's lib/tracking-script.ts), Do Not Track left out and Global Privacy Control counted, which no site
// can change (see ScriptSettings).
func DefaultScriptSettings() ScriptSettings {
	return ScriptSettings{
		Scroll: true, Outbound: true, Downloads: true,
		Interactions: false, Clicks: true, Copy: true, Forms: true,
		RespectDNT: true, RespectGPC: false,
	}
}

// ScriptSettingsFor resolves a site's settings: a stored JSON boolean wins, anything else (absent, null, a legacy
// key such as sri) leaves the default.
func ScriptSettingsFor(site *database.Site) ScriptSettings {
	s := DefaultScriptSettings()
	if site == nil {
		return s
	}
	applyScriptFeatures(&s, site.ScriptFeatures)
	return s
}

// applyScriptFeatures overlays the stored script_features booleans on s.
func applyScriptFeatures(s *ScriptSettings, f map[string]interface{}) {
	for key, dst := range map[string]*bool{
		"scroll": &s.Scroll, "outbound": &s.Outbound, "downloads": &s.Downloads,
		"interactions": &s.Interactions, "clicks": &s.Clicks, "copy": &s.Copy, "forms": &s.Forms,
	} {
		if v, ok := f[key].(bool); ok {
			*dst = v
		}
	}
}

// scriptFeatureChanges lists, flat, every switch whose value differs between two settings: `outbound: false,
// previous_outbound: true`. Flat for the same reason as site_privacy_signals_changed: the dashboard's audit tab
// renders one row per payload key and dumps a nested object as raw JSON. The privacy signals are left out; they have
// their own audit action.
func scriptFeatureChanges(before, after ScriptSettings) map[string]interface{} {
	out := map[string]interface{}{}
	for _, f := range []struct {
		key  string
		b, a bool
	}{
		{"scroll", before.Scroll, after.Scroll},
		{"outbound", before.Outbound, after.Outbound},
		{"downloads", before.Downloads, after.Downloads},
		{"interactions", before.Interactions, after.Interactions},
		{"clicks", before.Clicks, after.Clicks},
		{"copy", before.Copy, after.Copy},
		{"forms", before.Forms, after.Forms},
	} {
		if f.b != f.a {
			out[f.key] = f.a
			out["previous_"+f.key] = f.b
		}
	}
	return out
}

// sendsDoNotTrack reports whether the request carries `DNT: 1`. Browsers attach it to every request, the tracker's own
// included, so ingest sees exactly what navigator.doNotTrack tells the script. Sec-GPC is not read: since 05-12-2026 a
// browser that sends Global Privacy Control is counted like any other.
func sendsDoNotTrack(c *gin.Context) bool {
	return strings.TrimSpace(c.GetHeader("DNT")) == "1"
}

// settingDrop names the setting that turns this event off for this site, or "" when none does. The name is the
// label of pulse_ingest_setting_drops_total.
//
// 🔑 The server is the source of truth for the site's settings: the tracker applies them too, so that nothing is
// sent, but a script cached before 14-11-2026, a copy of it a site serves from its own server, or a hard-coded
// interactions tag still reads the old flags or none. This check is what makes the dashboard win over all of them.
// One switch is not enforced here: scroll depth arrives on the engagement beacon, whose handler never learns the
// site (only the tracker withholds it).
//
// `dnt` is the one drop no setting decides: since 05-12-2026 a browser that sends Do Not Track is left out on every
// site, whatever it sends (a tracker of 1.13.0 or later sends nothing from it; an older or self-served copy may). A
// browser that sends Global Privacy Control is counted like any other, so the `gpc` kind of the metric stays at zero.
func settingDrop(eventName string, s ScriptSettings, dnt bool) string {
	if dnt {
		return "dnt"
	}
	switch eventName {
	case eventOutboundLink:
		if !s.Outbound {
			return "outbound"
		}
	case eventFileDownload:
		if !s.Downloads {
			return "downloads"
		}
	case eventPulseClick, eventPulseCopy, eventPulseFormSubmit:
		if !s.Interactions {
			return "interactions"
		}
		switch {
		case eventName == eventPulseClick && !s.Clicks:
			return "clicks"
		case eventName == eventPulseCopy && !s.Copy:
			return "copy"
		case eventName == eventPulseFormSubmit && !s.Forms:
			return "forms"
		}
	}
	return ""
}

// acceptEvent writes ingest's one answer for an accepted event, stored or not: 202 with the event id and the site's
// settings. EVERY 202 in CreateEventHandler goes through here, and must: the answer is identical whatever ingest then
// decides (TestIngestResponseIsVerdictInvariant), and a `c` present on some paths but not others would tell a caller
// which path served it. `c` depends on the site alone, never on the verdict.
func acceptEvent(c *gin.Context, id string, s ScriptSettings) {
	c.JSON(http.StatusAccepted, gin.H{"status": "queued", "id": id, "c": s})
}

// ScriptSettingsHandler answers GET PathScriptSettings: the settings of the site registered under the domain (or its
// www twin, as ingest resolves it), for a browser that sends a privacy signal and must not send a pageview to find
// out whether the site counts it.
//
// 🔴 An unknown domain gets the defaults, byte for byte what a site on defaults gets, so the endpoint cannot tell
// anyone which domains use Pulse. 🔴 Nothing is stored and nothing identifying is logged: the request logger records
// no address and redacts this path's domain (requestid.go).
//
// Cached at the edge for five minutes by the pulse-api zone's rule for this path, so the origin sees almost none of
// these requests and a settings change reaches a browser that sends a signal within five minutes. CORS answers "*"
// without credentials on this path (CORSMiddleware): an edge-cached answer that echoed one page's origin would be
// refused on every other page of the same site.
func ScriptSettingsHandler(db EventIngestionStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		domain := strings.ToLower(strings.TrimSpace(c.Param("domain")))
		s := DefaultScriptSettings()
		if domain != "" && len(domain) <= MaxDomainLen {
			site, err := db.GetSiteForIngestDomain(c.Request.Context(), domain)
			if err != nil {
				// * Never answered with the defaults: the edge would cache them for five minutes, and a site that
				// * counts these browsers would stop counting them. An error is not cached (the zone caches no error
				// * responses), and the tracker treats any failure as "respect the signal".
				slog.Error("script settings lookup failed", "error", err)
				c.Header("Cache-Control", "no-store")
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Settings unavailable"})
				return
			}
			if site != nil {
				s = ScriptSettingsFor(site)
			}
		}
		c.Header("Cache-Control", "public, max-age=300")
		c.JSON(http.StatusOK, s)
	}
}

// redactScriptSettingsPath keeps the domain out of the request log line for PathScriptSettings. Only a browser that
// sends Do Not Track or Global Privacy Control asks this path, so a line naming the site and the minute would be a
// record of a visit by somebody who asked not to be tracked.
func redactScriptSettingsPath(path string) string {
	if strings.HasPrefix(path, PathScriptSettingsPrefix) {
		return PathScriptSettingsPrefix + "[REDACTED]"
	}
	return path
}

func init() {
	// * Scrapeable at 0 from process start, one series per setting that can turn an event off.
	for _, kind := range []string{"dnt", "gpc", "outbound", "downloads", "interactions", "clicks", "copy", "forms"} {
		metrics.IngestSettingDrops.WithLabelValues(kind).Add(0)
	}
}
