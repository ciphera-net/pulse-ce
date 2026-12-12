//go:build community && !paid

package main

import (
	"context"
	"log/slog"

	"github.com/ciphera/pulse-backend/internal/ceauth"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// The free Community Edition sends no email (ruled 10-12-2026; the paid edition keeps it,
// community_mail_paid.go). It has no mailer and no notification sender: config.Load has refused every email setting,
// the notification chokepoint drops what the shared code produces (internal/database, produceToIris) so nothing is
// spooled for a sender that will never exist, the jobs that send are not started (free.go), and the notification
// settings' routes are not mounted.

// ceMail is empty: there is no email to hold.
type ceMail struct{}

// startRelay: no Ciphera Relay, and no email to connect in its place.
func (*cloudServices) startRelay(*config.Config) {}

// startNotificationSender: no sender to start. It says so once at boot.
func (*cloudServices) startNotificationSender(context.Context, *database.Client, *config.Config, *distributed.Lock) {
	slog.Info("email: none in the free Community Edition; notifications are not sent or kept")
}

// accountMail: the account emails are not sent (internal/ceauth, alerts_free.go).
func (*cloudServices) accountMail() ceauth.MailOptions { return ceauth.MailOptions{} }

// registerNotificationPreferences: there are no notification emails to choose, so /api/v1/notifications is not
// mounted and answers the router's 404.
func (*cloudServices) registerNotificationPreferences(*gin.Engine, *config.Config, *redis.Client, redis.Cmdable) {
}
