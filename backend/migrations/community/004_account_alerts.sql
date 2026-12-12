-- The three security-alert switches a person keeps in their account settings (the email about a new sign-in, a
-- password change and a two-step code change), for the Community Edition's accounts
-- (an internal note, §13). On unless the person turns one off.
ALTER TABLE users ADD COLUMN IF NOT EXISTS login_alerts BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE users ADD COLUMN IF NOT EXISTS password_alerts BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE users ADD COLUMN IF NOT EXISTS two_factor_alerts BOOLEAN NOT NULL DEFAULT TRUE;
