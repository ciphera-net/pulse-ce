-- Cerberus: require a POSITIVE bot signal before a fingerprint can be auto-quarantined.
--
-- Why: the 07-08 promotion rule was "engaged_sessions = 0 AND total_sessions >= 8". Zero
-- engagement is not evidence of a bot — it is also what a real visitor produces when they read
-- above the fold and leave before the engagement heartbeat fires. Replaying the rule over 4.5
-- months of production traffic promoted two REAL iPhone cohorts (stock iPhone Pro Max viewports,
-- Pakistani mobile — the dominant genuine audience of one customer site, spanning two cities, so
-- at least two distinct physical devices share the coarse hash) while EXEMPTING the one true
-- crawler in the data, because a single one of its sessions happened to report a duration.
--
-- This column records how many of a fingerprint's sessions carried an independent bot signal at
-- ingest — a datacenter IP or a heuristic score at/above the corroboration floor (the same
-- signals migration 116 persists and the delayed evaluator already gates on). Promotion now
-- additionally requires bot_signal_sessions > 0, so "quiet" is never sufficient on its own.
--
-- Fingerprints whose sessions all predate migration 116 have NULL signals, hence 0 here, hence
-- they can no longer be promoted. That is the intended fail-safe direction: not quarantining a
-- bot costs a dirty row, wrongly quarantining a real visitor silently deletes a customer's data.

ALTER TABLE fingerprint_reputation ADD COLUMN IF NOT EXISTS bot_signal_sessions INT NOT NULL DEFAULT 0;
