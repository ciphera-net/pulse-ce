package database

// Phase 2 R1 deleted the receipts read/write layer (spec §6.3 items 3–5);
// R2 (migration 171) dropped the legacy tables themselves, taking the two
// GDPR survivors that bridged the gap — PurgeAllReceiptsForUser and
// DeleteCategorySettingsByOrganizationID. Iris owns every notification
// erasure path now (§10 — the hop FAILS THE CALL on failure). This file
// remains as the tombstone note so the next reader finds the history, not
// a vacancy.
