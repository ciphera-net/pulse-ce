-- A per-site honeypot prefix: a path no client the tracker serves ever reports.
--
-- WHY PER-SITE AT ALL. The global prefix has 12 lifetime hits, zero false positives, and it is one
-- disclosure away from being worthless everywhere at once. A per-site prefix scopes that leak to a
-- single customer. It is buildable where the alternative was not: the rotating
-- /sys/<HMAC(site_id, daily_salt)> token that was proposed for this cannot exist, because there is
-- nothing to render a token INTO — the "hidden anchor" the old design assumed has never been in
-- script.js — and a customer who installs a JavaScript tag cannot compute an HMAC of a Pulse-held
-- salt server-side. A static prefix ships inside the tracker's existing site config, with no round
-- trip and no new bytes.
--
-- 🔴 NULLABLE, AND NULL MEANS "NO HONEYPOT FOR THIS SITE". IT MUST NEVER MEAN "MATCH EVERYTHING".
--
-- The rule is a prefix check, and a prefix check against the empty string is true for every path
-- any visitor ever reports. A honeypot hit scores +10, which is an instant, pre-storage,
-- irreversible conviction — so reading this absence as a value would convict a site's entire
-- audience in one pass, with no engagement check and no reconciliation. That is the largest blast
-- radius available anywhere in this system, and it would be reached by a default rather than by a
-- decision. There is no DEFAULT '' here for that reason, and honeypotPrefixesFor() guards it again
-- in Go, and TestHoneypotPrefixNeverMatchesEverything guards that. Three times, deliberately.

SET lock_timeout = '5s';

ALTER TABLE sites ADD COLUMN IF NOT EXISTS honeypot_prefix TEXT;
