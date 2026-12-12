//go:build !community

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/distributed"
)

// The Community Edition's daily check-in, received (an internal note, D7,
// D14 and Phase 6): POST /api/v1/ce/ping carries a self-hosted server's version and its random install id, and the
// answer names the newest release, which that server's dashboard shows its admins as an update notice. One row per
// install per day; no address is read or kept (the request log carries none, IPWiperMiddleware clears it, and the
// edge in front keeps no log); rows go after 400 days.

const (
	cePingMaxBody  = 512
	cePingKeepDays = 400
)

var cePingVersion = regexp.MustCompile(`^(v?\d{1,4}\.\d{1,4}\.\d{1,4}|dev)$`)

type cePingRequest struct {
	InstallID string `json:"install_id"`
	Version   string `json:"version"`
}

// cePingAnswer is ceping.Answer, field for field.
type cePingAnswer struct {
	LatestVersion string `json:"latest_version"`
	Security      bool   `json:"security"`
	ReleaseURL    string `json:"release_url"`
}

// CEPingRecorder stores one check-in: an install's version on today's date (RecordCEPing in production).
type CEPingRecorder func(ctx context.Context, installID, version string) error

// RecordCEPing is the recorder over the database: one row per install per day, the day's last version kept.
func RecordCEPing(db func() *sql.DB) CEPingRecorder {
	return func(ctx context.Context, installID, version string) error {
		_, err := db().ExecContext(ctx, `
			INSERT INTO ce_pings (day, install_id, version) VALUES ((now() AT TIME ZONE 'UTC')::date, $1, $2)
			ON CONFLICT (day, install_id) DO UPDATE SET version = EXCLUDED.version`, installID, version)
		return err
	}
}

// cePingAnswerFor is the answer every check-in gets: the newest release as configured, or none.
func cePingAnswerFor(cfg *config.Config) cePingAnswer {
	ans := cePingAnswer{}
	if cePingVersion.MatchString(cfg.CELatestVersion) && cfg.CELatestVersion != "dev" {
		ans.LatestVersion, ans.Security = cfg.CELatestVersion, cfg.CELatestSecurity
		if strings.HasPrefix(cfg.CEReleaseURL, "https://") {
			ans.ReleaseURL = cfg.CEReleaseURL
		}
	}
	return ans
}

// CEPingHandler records one check-in and answers the newest release (CE_LATEST_VERSION, CE_LATEST_SECURITY,
// CE_RELEASE_URL; unset, it names none).
func CEPingHandler(record CEPingRecorder, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, cePingMaxBody+1))
		if err != nil || len(raw) > cePingMaxBody {
			c.JSON(http.StatusBadRequest, gin.H{"error": "bad request"})
			return
		}
		var req cePingRequest
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || uuid.Validate(req.InstallID) != nil ||
			!cePingVersion.MatchString(req.Version) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "bad request"})
			return
		}
		if err := record(c.Request.Context(), req.InstallID, req.Version); err != nil {
			slog.Error("ce ping: record", "error", err)
			// * The answer is still worth giving: a server's update notice does not depend on the count.
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, cePingAnswerFor(cfg))
	}
}

// StartCEPingPurge deletes check-ins older than 400 days, once a day, on one replica.
func StartCEPingPurge(ctx context.Context, db func() *sql.DB, lock *distributed.Lock) {
	go func() {
		t := time.NewTimer(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if _, err := lock.RunLeased(ctx, "ce-ping-purge", 23*time.Hour, func(ctx context.Context) {
				res, err := db().ExecContext(ctx, `DELETE FROM ce_pings WHERE day < (now() AT TIME ZONE 'UTC')::date - $1::int`,
					cePingKeepDays)
				if err != nil {
					slog.Error("ce ping purge", "error", err)
					return
				}
				if n, _ := res.RowsAffected(); n > 0 {
					slog.Info("ce ping purge", "deleted", n)
				}
			}); err != nil {
				slog.Warn("ce ping purge: lock", "error", err)
			}
			t.Reset(24 * time.Hour)
		}
	}()
}
