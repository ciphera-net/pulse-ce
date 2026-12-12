//go:build !community

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
)

// The preferences half of the §7.3 proxy, in its 21-09-2026 shape.
//
// 🔑 ONE BOOLEAN PER CATEGORY. A person's whole expression for a category is
// `email`. In-app is always on (the receipt IS the in-app delivery); digest,
// quiet hours, the digest time, the timezone, mute and the retention override
// were retired by ruling on 21-09-2026, and Billing and Security are
// locked on by a database trigger in Iris. Plan:
// an internal note §5.2 and §6.
//
// 🔑 THIS HANDLER OWNS NO MODEL. The GET passes Iris's document through
// verbatim and the PUT forwards exactly what it was given, one boolean per
// category. The four-value `delivery_modes` enum, its translation in both
// directions, the `quiet_hours_*`/`digest_time`/`timezone` block and the
// downward-only retention clamp are gone — every one of them was a second copy
// of a rule Iris already holds, and a second copy is how they drift.
//
// 🔴 IT SENDS ONLY `email`, AND THAT IS DELIBERATELY NARROWER THAN RELEASE A
// REQUIRES. Iris release A still ACCEPTS `in_app`, `digest`, `muted`,
// `retention_override_seconds` and the whole `recipient_preferences` block —
// it ignores them — and Iris release B REJECTS them (400, unknown field,
// because that decoder disallows unknown fields). Sending the narrow body now
// is therefore correct against both, and this file needs no second change when
// release B lands. The n−1 to remember: the wire could not have gone the other
// way round, which is why release A ships first.
//
// 🔴 THE ONE REFUSAL IS DATA, NOT COPY. Switching email off for Billing or
// Security is refused by Iris's `trg_pref_modes_guard`, and the 422 carries the
// trigger's own words. This layer does not re-implement the rule.

// irisPrefDoc mirrors only what the PROXY READS out of Iris's preferences
// document: the per-category effective `email`, for the re-subscribe
// transition below. Everything else in that document rides through to the
// browser untouched and is never decoded here — so release B removing a field
// cannot break this struct.
type irisPrefDoc struct {
	Categories []struct {
		CategoryID string `json:"category_id"`
		Email      bool   `json:"email"`
	} `json:"categories"`
}

// GetPrefsHandler GET /notifications/preferences
//
// Raw passthrough: Iris's document is the document. The only check is that it
// decodes as a JSON object at all — a body that does not is an Iris that is
// not answering with preferences, and 503 is the honest answer (§7.4: an
// outage is never a 200 carrying a plausible-looking default).
func GetPrefsHandler(irisClient *iris.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		raw, err := irisClient.GetPreferencesRaw(c.Request.Context(), userID)
		if proxyFail(c, "get_prefs", err) {
			return
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			slog.Error("prefs proxy: iris document does not decode as object", "error", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": errNotificationsUnavailable})
			return
		}
		c.JSON(http.StatusOK, doc)
	}
}

// prefCategoryWrite is one category's stored expression, whole.
//
// 🔴 `email` IS A POINTER AND IT IS REQUIRED — the same argument Iris's
// CategoryModeWrite makes. An absent Go bool is `false`, so a caller that
// forgot the field would silently switch a category's email OFF and get a 200
// saying it worked. The missing field is as dangerous as the extra one.
type prefCategoryWrite struct {
	Email *bool `json:"email"`
}

// prefsPutRequest is the whole write shape: categories, and nothing else.
// Values stay raw so each one can be decoded STRICTLY on its own below and the
// resulting error can name the category it came from.
type prefsPutRequest struct {
	Categories map[string]json.RawMessage `json:"categories"`
}

// UpdatePrefsHandler PUT /notifications/preferences
//
// relayClient may be nil (relay unconfigured, e.g. local development); the
// re-subscribe call is skipped in that case — behaviour preserved verbatim
// through the port. The client is used ONLY for ClearSuppression, and only
// when a save moves a category from no-email to email.
func UpdatePrefsHandler(irisClient *iris.Client, relayClient *relay.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		// 🔑 STRICT, MIRRORING IRIS. Iris's decoder disallows unknown fields, so
		// a field this layer quietly dropped would be a save the person watched
		// succeed and the database never saw. Rejecting here gets them the same
		// answer one hop earlier, naming the field.
		dec := json.NewDecoder(c.Request.Body)
		dec.DisallowUnknownFields()
		var req prefsPutRequest
		if err := dec.Decode(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid body: " + err.Error()})
			return
		}
		if len(req.Categories) == 0 {
			// An empty write is a caller bug, not a no-op to absorb quietly —
			// and Iris 400s it anyway.
			c.JSON(http.StatusBadRequest, gin.H{"error": "Send at least one category — an empty write changes nothing"})
			return
		}
		cats := make(map[string]prefCategoryWrite, len(req.Categories))
		for id, rawCat := range req.Categories {
			catDec := json.NewDecoder(bytes.NewReader(rawCat))
			catDec.DisallowUnknownFields()
			var w prefCategoryWrite
			if err := catDec.Decode(&w); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{
					"error": "category " + strconv.Quote(id) + ": " + err.Error()})
				return
			}
			if w.Email == nil {
				c.JSON(http.StatusBadRequest, gin.H{
					"error": "category " + strconv.Quote(id) +
						" is missing email — one boolean is the whole expression, so it is required"})
				return
			}
			cats[id] = w
		}

		// The transition read. Its semantics are unchanged and are the whole
		// point: the decision is about the MOVE, never the saved state.
		var prevDoc *irisPrefDoc
		if rawPrev, err := irisClient.GetPreferencesRaw(c.Request.Context(), userID); err == nil {
			var d irisPrefDoc
			if json.Unmarshal(rawPrev, &d) == nil {
				prevDoc = &d
			}
		} else {
			slog.Warn("prefs: could not read previous preferences; a re-subscribe may be missed",
				"user_id", userID, "error", err)
		}

		putBody, err := json.Marshal(map[string]any{"categories": cats})
		if err != nil {
			_ = proxyFail(c, "put_prefs", err)
			return
		}
		putResp, err := irisClient.PutPreferencesRaw(c.Request.Context(), userID, putBody)
		if err != nil {
			var apiErr *messaging.APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnprocessableEntity {
				// The trigger's refusal (silencing a locked category), surfaced
				// with its own words (§7.2).
				c.JSON(http.StatusUnprocessableEntity, gin.H{"error": apiErr.Message()})
				return
			}
			_ = proxyFail(c, "put_prefs", err)
			return
		}

		// Transition from the STORED TRUTH: Iris's PUT answers with the
		// document re-read after triggers and defaults, so comparing prev
		// against the response is immune to partial writes and refusals — a
		// category regains email only if the server says so.
		var newDoc irisPrefDoc
		if prevDoc != nil && json.Unmarshal(putResp, &newDoc) == nil &&
			reEnablesEmailBooleans(prevDoc, &newDoc) {
			clearRelaySuppression(c, relayClient, userID)
		}

		// The caller gets the stored truth back in the same round trip, with
		// ok beside it (additive over the legacy {"ok":true}). RawMessage keeps
		// every value byte-identical to what Iris sent.
		merged := map[string]json.RawMessage{}
		if json.Unmarshal(putResp, &merged) != nil {
			merged = map[string]json.RawMessage{}
		}
		merged["ok"] = json.RawMessage(`true`)
		c.JSON(http.StatusOK, merged)
	}
}

// reEnablesEmailBooleans is the re-subscribe test: did this save move at least
// one category from email OFF to email ON?
//
// 🔑 THE SAFETY ARGUMENT IS THE WHOLE FUNCTION. Clearing whenever the SAVED
// state merely contains an email-on category would resurrect mail a person
// deliberately stopped, on any unrelated save, from a screen that never
// mentions the unsubscribe. Only a MOVE is an affirmative "I want this again".
// A category absent from the previous document counts as not-emailed, so the
// first time it is switched on is a move.
func reEnablesEmailBooleans(prev, next *irisPrefDoc) bool {
	prevEmail := map[string]bool{}
	for _, cat := range prev.Categories {
		prevEmail[cat.CategoryID] = cat.Email
	}
	for _, cat := range next.Categories {
		if cat.Email && !prevEmail[cat.CategoryID] {
			return true
		}
	}
	return false
}

// clearRelaySuppression asks relay (which IS Iris's mail surface since the
// absorption — same URL, same contract) to drop this user's unsubscribe for
// the notification mail class. FAILS OPEN, LOUDLY — unchanged.
func clearRelaySuppression(c *gin.Context, relayClient *relay.Client, userID string) {
	if relayClient == nil || !relayClient.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 15*time.Second)
	defer cancel()

	err := relayClient.ClearSuppression(ctx, userID, relay.TemplateNotification)
	switch {
	case err == nil:
		return
	case errors.Is(err, relay.ErrRecipientUnknown):
		slog.Info("prefs: no relay address on file; nothing to re-subscribe", "user_id", userID)
	default:
		metrics.RelaySuppressionClearFailures.Inc()
		slog.Error("prefs: email re-enabled in pulse but relay suppression not cleared; this user stays unreachable",
			"user_id", userID, "category", relay.TemplateNotification, "error", err)
	}
}
