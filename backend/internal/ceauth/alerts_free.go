//go:build community && !paid

package ceauth

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"
)

// The free Community Edition sends no email (ruled 10-12-2026): none of the account emails alerts.go lists, so
// each sender here does nothing, and no browser is recorded for the first-sign-in email (no cookie, no user_devices
// row). The paid self-hosted edition sends them (alerts_paid.go).

// MailOptions is empty: the free edition has no mailer to hand the accounts.
type MailOptions struct{}

func (*Service) sendAccountEmail(context.Context, *User, string, bool, map[string]any) {}

func (*Service) afterSignIn(*gin.Context, *User, signInHow, string) {}

func (*Service) tellSignInUsedTwice(context.Context, refreshed, time.Time) {}

func (*Service) tellAccountDeleted(context.Context, *User, time.Time) {}
