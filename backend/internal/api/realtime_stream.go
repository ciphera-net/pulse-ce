package api

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/realtimehub"
)

// * The realtime WebSocket. It carries ONE kind of message — "something changed, refetch"
// * — and never any data: the browser reads the same HTTP endpoints every other period
// * reads, so there is one source of truth for numbers and a lost message costs freshness
// * rather than correctness.
// *
// * 🔴 WHY A TICKET AND NOT THE ORDINARY CREDENTIAL. Since per-app sessions, the dashboard
// * authenticates with an in-memory BEARER token against a different host, not a cookie.
// * A browser cannot set a header on a WebSocket handshake — `new WebSocket(url)` takes a
// * URL and nothing else — so the usual credential simply cannot travel. The client
// * therefore spends its Bearer token on an ordinary authenticated POST to mint a
// * short-lived, single-use, site-scoped ticket, and presents that in the query string.
// *
// * The query string is a weak place for a secret, so the ticket is built to survive being
// * there: it is valid for 60 seconds, it is burned on first use, and it authorises exactly
// * one site's change signal — a stream that already carries no data.

const (
	// * realtimeTicketTTL is long enough to cover a slow connect and a retry, short enough
	// * that a ticket leaked through a proxy log or a Referer header is already dead.
	realtimeTicketTTL = 60 * time.Second

	// * realtimePingInterval keeps intermediaries from reaping an idle connection. A quiet
	// * site is the NORMAL case for this feature — most sites have nobody on them most of
	// * the time — so "no traffic" must not look like "no connection".
	realtimePingInterval = 20 * time.Second

	realtimeTicketNoncePrefix = "pulse:rtticket:"
)

// * realtimeTicketSecret is HMAC_KEY, set at startup by SetRealtimeTicketSecret.
var (
	realtimeTicketSecret     []byte
	localTicketSecret        []byte
	localTicketSecretMinting sync.Once
)

// * SetRealtimeTicketSecret sets the secret stream tickets are signed from (HMAC_KEY).
func SetRealtimeTicketSecret(secret string) {
	realtimeTicketSecret = []byte(secret)
}

// * realtimeTicketKey derives a dedicated signing key rather than using the estate's shared
// * secret directly. Domain separation, so the key that signs a stream ticket cannot be
// * confused with the key that signs anything else even if one construction changes.
// * PUL-37: derived from HMAC_KEY, no longer from the identity masters, which retire once
// * identities hash under random daily keys (SEC-10 had moved it off JWT_SECRET onto
// * IDENTITY_HASH_SECRET). Through HKDF with HMAC_KEY as input material, like the identity
// * day keys' wrap key, never as HMAC(HMAC_KEY, label): HMAC_KEY also keys
// * privacy.HashIdentifier (HMAC(HMAC_KEY, input)), so a label-as-input derivation is one
// * caller-chosen input away from being printed by some future code path. Tickets live 60 s,
// * so the switch costs at most one reconnect for a stream whose ticket was minted by a pod
// * on the other key. Without a secret (development; config.Load refuses to boot without
// * HMAC_KEY anywhere else) a random per-process one signs, so tickets verify only on the
// * process that minted them.
func realtimeTicketKey() []byte {
	master := realtimeTicketSecret
	if len(master) == 0 {
		localTicketSecretMinting.Do(func() {
			localTicketSecret = make([]byte, 32)
			if _, err := rand.Read(localTicketSecret); err != nil {
				panic("realtime tickets: no randomness: " + err.Error())
			}
		})
		master = localTicketSecret
	}
	key, err := hkdf.Key(sha256.New, master, []byte("pulse/realtime-ticket/v2"), "hmac-sha256", 32)
	if err != nil {
		panic("realtime tickets: " + err.Error()) // unreachable: 32 bytes is far inside HKDF's limit
	}
	return key
}

// * mintRealtimeTicket returns "siteID.expiry.nonce.signature".
func mintRealtimeTicket(siteID string, now time.Time) (string, string, error) {
	nonceRaw := make([]byte, 16)
	if _, err := rand.Read(nonceRaw); err != nil {
		return "", "", err
	}
	nonce := hex.EncodeToString(nonceRaw)
	exp := now.Add(realtimeTicketTTL).Unix()
	payload := siteID + "." + strconv.FormatInt(exp, 10) + "." + nonce

	mac := hmac.New(sha256.New, realtimeTicketKey())
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig, nonce, nil
}

// * parseRealtimeTicket verifies shape, signature and expiry. It does NOT burn the nonce —
// * that is a separate Redis round-trip the caller makes, so the signature check (cheap,
// * local) rejects garbage before anything touches Redis.
func parseRealtimeTicket(ticket string, now time.Time) (siteID, nonce string, ok bool) {
	parts := strings.Split(ticket, ".")
	if len(parts) != 4 {
		return "", "", false
	}
	siteID, expStr, nonce, sig := parts[0], parts[1], parts[2], parts[3]
	if siteID == "" || nonce == "" || sig == "" {
		return "", "", false
	}

	mac := hmac.New(sha256.New, realtimeTicketKey())
	mac.Write([]byte(siteID + "." + expStr + "." + nonce))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	// * Constant time: the comparison is against a value an attacker supplies and can
	// * iterate on freely.
	if subtle.ConstantTimeCompare([]byte(want), []byte(sig)) != 1 {
		return "", "", false
	}

	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || now.Unix() > exp {
		return "", "", false
	}
	return siteID, nonce, true
}

// RealtimeTicketHandler mints a ticket for the realtime stream.
//
// * Uses verifySiteOwnership (member-only), not verifySiteAccess: a public/shared dashboard
// * must not be able to mint one. Realtime on the share surface is a deliberate step behind
// * the privacy pass, and this is one of the two places that would otherwise open it
// * quietly (the other is parseLiveWindow).
func RealtimeTicketHandler(db SiteAccessStore, rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if site := verifySiteOwnership(c, db, siteID); site == nil {
			return
		}
		ticket, nonce, err := mintRealtimeTicket(siteID, time.Now())
		if err != nil {
			slog.Error("failed to mint realtime ticket", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to mint ticket"})
			return
		}
		// * Pre-register the nonce as UNUSED so the stream can burn it atomically. Without
		// * a record here, a forged-but-unseen nonce would be indistinguishable from a real
		// * one on first use.
		if rdb != nil {
			if err := rdb.Set(c.Request.Context(), realtimeTicketNoncePrefix+nonce, "1", realtimeTicketTTL).Err(); err != nil {
				slog.Error("failed to record realtime ticket nonce", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to mint ticket"})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"ticket":     ticket,
			"expires_in": int(realtimeTicketTTL.Seconds()),
		})
	}
}

// * burnRealtimeTicket consumes a nonce exactly once. GetDel is atomic, so two connections
// * racing the same ticket cannot both win.
func burnRealtimeTicket(ctx context.Context, rdb *redis.Client, nonce string) bool {
	if rdb == nil {
		return true // * no Redis in a test rig: signature + expiry still gate the stream
	}
	res, err := rdb.GetDel(ctx, realtimeTicketNoncePrefix+nonce).Result()
	if err != nil || res == "" {
		return false
	}
	return true
}

// RealtimeStreamHandler upgrades to a WebSocket and forwards this site's change signal.
func RealtimeStreamHandler(hub *realtimehub.Hub, rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		ticket := strings.TrimSpace(c.Query("ticket"))
		if ticket == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "ticket required"})
			return
		}
		siteID, nonce, ok := parseRealtimeTicket(ticket, time.Now())
		if !ok {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired ticket"})
			return
		}
		// * The ticket names the site, and the path must agree with it — otherwise a valid
		// * ticket for one site would open a stream for any other.
		if pathID := c.Param("id"); pathID != "" && pathID != siteID {
			c.JSON(http.StatusForbidden, gin.H{"error": "ticket does not match site"})
			return
		}
		if !burnRealtimeTicket(c.Request.Context(), rdb, nonce) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "ticket already used or expired"})
			return
		}

		// * 🔴 CLEAR THE SERVER'S WRITE DEADLINE BEFORE UPGRADING.
		// *
		// * cmd/server's http.Server sets WriteTimeout: 30s, which the runtime applies to the
		// * connection BEFORE this handler runs. websocket.Accept hijacks that same connection
		// * and does NOT clear the deadline, so without this the stream is severed roughly 30
		// * seconds after it opens — with no error logged and nothing to see in a short local
		// * test, presenting as "realtime randomly disconnects" in production.
		// *
		// * Scoped to this route on purpose. Raising the server-wide WriteTimeout would drop
		// * slow-loris protection for every other endpoint to fix one.
		rc := http.NewResponseController(c.Writer)
		if err := rc.SetWriteDeadline(time.Time{}); err != nil {
			slog.Error("realtime stream: cannot clear write deadline", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "streaming unsupported"})
			return
		}
		if err := rc.SetReadDeadline(time.Time{}); err != nil {
			slog.Error("realtime stream: cannot clear read deadline", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "streaming unsupported"})
			return
		}

		ws, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{
			// * The browser connects from the app origin to a DIFFERENT host (the direct-A
			// * ws-pulse name that bypasses the CDN), so the handshake is cross-origin by
			// * construction and the library's same-origin default would refuse it.
			OriginPatterns: realtimeAllowedOrigins(),
		})
		if err != nil {
			slog.Warn("realtime stream: upgrade failed", "error", err, "siteID", siteID)
			return
		}
		defer ws.CloseNow()

		ctx, cancel := context.WithCancel(c.Request.Context())
		defer cancel()

		// * The client never sends anything. CloseRead drains and discards incoming frames
		// * so a close from the browser cancels ctx promptly instead of being noticed only
		// * at the next write.
		ctx = ws.CloseRead(ctx)

		signals, unsubscribe := hub.Subscribe(siteID)
		defer unsubscribe()

		ping := time.NewTicker(realtimePingInterval)
		defer ping.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case _, open := <-signals:
				if !open {
					return
				}
				wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Write(wctx, websocket.MessageText, []byte(`{"t":"changed"}`))
				wcancel()
				if err != nil {
					return
				}
			case <-ping.C:
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Ping(pctx)
				pcancel()
				if err != nil {
					return
				}
			}
		}
	}
}

// * realtimeAllowedOrigins lists the app origins allowed to open a stream. Kept beside the
// * handler rather than read from CORS config because the stream lives on its own hostname
// * and its allowlist should not silently inherit a change made for the REST API.
func realtimeAllowedOrigins() []string {
	if v := strings.TrimSpace(allowedStreamOrigins); v != "" {
		out := []string{}
		for _, o := range strings.Split(v, ",") {
			if o = strings.TrimSpace(o); o != "" {
				out = append(out, o)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{"pulse.ciphera.net", "pulse-staging.ciphera.net", "localhost:3000"}
}

var allowedStreamOrigins string

// SetRealtimeStreamOrigins installs the origin allowlist for the realtime WebSocket.
// Call once at startup with the configured value (comma-separated hostnames).
func SetRealtimeStreamOrigins(v string) { allowedStreamOrigins = v }
