//go:build community && !paid

package config

// The free Community Edition sends no email (ruled 10-12-2026; the paid edition keeps it,
// community_mail_paid.go). Its Config has no mail settings, and applyCommunity has already refused every email
// setting with the paid edition's other features (paidOnlySettings) before applyCommunityMail is reached.

// mailSettings is empty: nothing in the free edition's build can name a mail setting.
type mailSettings struct{}

// applyCommunityMail does nothing: there is no email to read.
func applyCommunityMail(*Config) error { return nil }
