package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/features"
)

// * GET /sites/:id/data-imports/sources (PULSE-118; design
// * an internal note §3.10b M11-b). This is the route the
// * frontend's `useImportSources` hook reads to decide whether the site-settings Import tab, and
// * every link to it, render at all: production stays dark until a source is actually available,
// * with no frontend flag (M11-b's whole point).

// importSourceOut is one entry of the sources list. A source that is not available is ABSENT, never
// `enabled: false` — the response only ever names what a customer can use today.
type importSourceOut struct {
	Source  string `json:"source"`
	Kind    string `json:"kind"`
	Enabled bool   `json:"enabled"`
}

// pullSourceBetaOpen reports whether source has its OWN gate beyond adapter registration, and, if so,
// whether it is open for this request's team. **Only GA4 has one** (Google's one-way 100-user lifetime
// cap on an unverified scope: GA4 reaches only the organisations enrolled in it), so it is the one case
// in this switch: the ga4-import beta (PULSE-140, M5-i; OPS-27), which also closes GA4's own routes
// (mountPullRoutes, MountGA4Callback). ga4Open is that beta for the request (dataImportRoutes.ga4Open).
// Every other pull source has no gate of its own and reports true here, so pullSourceAvailable's
// single "registered AND open" shape holds for it without a per-source branch (§3.12c amendment 3:
// Matomo's adapter registers, and its routes mount, with the import surface alone, like every
// non-Google source; M10 adds nothing here).
func pullSourceBetaOpen(source string, ga4Open bool) bool {
	switch source {
	case sourceid.GA4:
		return ga4Open
	default:
		return true
	}
}

// pullSourceAvailable reports whether a pull-kind source may be listed: its adapter must be
// registered in the pull-adapter Registry (so the worker can actually step it — an adapter that
// exists in code but hasn't registered yet is not available), and, for GA4 only, its beta must be
// open for the request. Registry.Get is nil-safe, so a nil registry (defensive: what
// MountDataImportSurface would get if a caller ever passed none) answers "not registered" for every
// source and never panics.
func pullSourceAvailable(source string, ga4Open bool, registry *dataimport.Registry) bool {
	if _, registered := registry.Get(source); !registered {
		return false
	}
	return pullSourceBetaOpen(source, ga4Open)
}

// ga4Open reports whether GA4 is available to this request's team: its Google client is configured
// (always in production and staging) and the team is in the ga4-import beta, evaluated as
// RequireFeature evaluates it on GA4's own routes, so the list and the routes never disagree.
func (h *dataImportRoutes) ga4Open(c *gin.Context) bool {
	return h.cfg.GA4ClientConfigured() && h.flags != nil && h.flags.Enabled(features.GA4Import, requestSubject(c))
}

// sourceAvailable reports whether id is available at all to this request, upload or pull (M11-b).
func (h *dataImportRoutes) sourceAvailable(c *gin.Context, id, kind string) bool {
	if sourceid.IsUploadKind(kind) {
		return sourceid.UploadEnabled(id)
	}
	return pullSourceAvailable(id, h.ga4Open(c), h.registry)
}

// listSources is GET /sites/:id/data-imports/sources. Any site member may read it (§3.9): it names
// nothing a customer couldn't already infer is possible in principle, and the tab it gates is
// itself member-readable. Sources are listed in sourceid.All()'s order (D6), which is also the
// order M11-c's panel renders its rows in.
func (h *dataImportRoutes) listSources(c *gin.Context) {
	site := h.importSite(c)
	if site == nil {
		return
	}
	sources := []importSourceOut{}
	for _, id := range sourceid.All() {
		kind, ok := sourceid.KindOf(id)
		if !ok || !h.sourceAvailable(c, id, kind) {
			continue
		}
		sources = append(sources, importSourceOut{Source: id, Kind: kind, Enabled: true})
	}
	c.JSON(http.StatusOK, gin.H{"sources": sources})
}
