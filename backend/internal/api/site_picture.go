package api

// * The picture of a looked-up address (05-12-2026; an internal note;
// * rulings R80 to R82): the first screen of a site's home page, shown on the add-site screen and the sign-up
// * page while the person decides, before the address is a site in Pulse. The look-up gives a ticket when the page
// * asks for a picture (site_lookup.go, site_lookup_app.go); these two routes answer the ticket: 202 while the picture
// * is being drawn, 200 with the WebP once it is there, 404 when none will come.
// *
// * 🔑 The ticket travels in the request's body, never in a path or a query, which the edge and the ingress keep in
// * their logs (an internal note). It is 128 random bits, kept
// * as its hash, and lives 30 minutes; on the signed-in door it is the person's alone.
// * 🔴 A picture is a stranger's page as drawn. It is served as an image only: its own type, nosniff, and a policy that
// * lets nothing in it run, so no page can be made of it.

import (
	"net/http"

	"github.com/ciphera/pulse-backend/internal/sitepicture"
	"github.com/gin-gonic/gin"
)

const sitePictureMaxBody = 256

type sitePictureRequest struct {
	Ticket string `json:"ticket"`
}

// SiteLookupPictureHandler is POST /api/tools/site-lookup/picture: the sign-up page asks with its ticket. The
// look's own rules hold (our Origin, a JSON body); the route's limiter is the look's.
func SiteLookupPictureHandler(pictures *sitepicture.Service, origins map[string]bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !siteLookupFromBrowser(c, origins) {
			return
		}
		ticket, ok := sitePictureTicket(c)
		if !ok {
			return
		}
		state, pic := pictures.Fetch(c.Request.Context(), sitepicture.DoorPublic, "", ticket)
		answerSitePicture(c, state, pic)
	}
}

// SiteLookupAppPictureHandler is POST /api/v1/sites/lookup/picture: the add-site screen asks with its ticket, for the
// person whose look made it (the look's permission is on the route).
func SiteLookupAppPictureHandler(pictures *sitepicture.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		userID, _ := c.Get("userID")
		userIDStr, _ := userID.(string)
		if userIDStr == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}
		ticket, ok := sitePictureTicket(c)
		if !ok {
			return
		}
		state, pic := pictures.Fetch(c.Request.Context(), sitepicture.DoorApp, userIDStr, ticket)
		answerSitePicture(c, state, pic)
	}
}

// sitePictureTicket reads the body's ticket and answers a bad body itself.
func sitePictureTicket(c *gin.Context) (string, bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, sitePictureMaxBody)
	var req sitePictureRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Ticket == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
		return "", false
	}
	return req.Ticket, true
}

func answerSitePicture(c *gin.Context, state sitepicture.State, pic []byte) {
	switch state {
	case sitepicture.Ready:
		h := c.Writer.Header()
		h.Set("Cache-Control", "private, no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'")
		h.Set("Cross-Origin-Resource-Policy", "same-site")
		c.Data(http.StatusOK, "image/webp", pic)
	case sitepicture.Drawing:
		c.JSON(http.StatusAccepted, gin.H{"status": "drawing"})
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "none"})
	}
}
