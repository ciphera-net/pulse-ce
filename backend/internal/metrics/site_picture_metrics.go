package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The picture of a looked-up address (internal/sitepicture, 05-12-2026;
// an internal note). No host label and no person, ever: the
// addresses are the choices of people deciding whether to add a site.

// SitePictureTotal counts what became of each ask for a picture and of each draw, by door (app: a signed-in person
// adding a site; public: the sign-up page) and outcome.
//
// Asks: asked (a new picture was queued), reused (one existed), shared (one was being drawn), limited (the asker's
// hour or the day's 500, R82), full (this replica's queue of 10), paused (site-picture-disabled or
// site-lookup-disabled), busy (the store did not answer).
// Draws: made, not_a_page (the main document did not answer 2xx), refused (the runner's address checks),
// runner_busy, late (the job waited past a minute), failed.
var SitePictureTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_site_picture_total",
	Help: "Pictures of looked-up addresses: asks and draws, by door (app|public) and outcome",
}, []string{"door", "outcome"})

// SitePictureFetchTotal counts the answers to a page asking with its ticket, by door and answer (ready|drawing|none).
var SitePictureFetchTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "pulse_site_picture_fetch_total",
	Help: "Answers to a page asking for its picture, by door (app|public) and answer (ready|drawing|none)",
}, []string{"door", "answer"})

// SitePictureDrawSeconds is how long each draw took, the runner's queue included.
var SitePictureDrawSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "pulse_site_picture_draw_seconds",
	Help:    "Duration of drawing one picture of a looked-up address",
	Buckets: []float64{1, 2, 3, 4, 5, 7, 10, 15, 20, 30, 45},
})

func init() {
	// Warmed at zero, so increase() sees the first of each.
	for _, door := range []string{"app", "public"} {
		for _, o := range []string{"asked", "reused", "shared", "limited", "full", "paused", "busy",
			"made", "not_a_page", "refused", "runner_busy", "late", "failed"} {
			SitePictureTotal.WithLabelValues(door, o).Add(0)
		}
		for _, a := range []string{"ready", "drawing", "none"} {
			SitePictureFetchTotal.WithLabelValues(door, a).Add(0)
		}
	}
}
