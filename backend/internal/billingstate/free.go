package billingstate

// FreeEventLimit is the monthly event allowance of the free (Personal) plan: every event counts, not only pageviews
// (ruling D20, 06-11-2026; 5,000 pageviews before 07-11-2026). Collection stops at billing.HardCeilingMultiplier
// times it.
//
// It lives here, beside the status vocabulary, so the database layer writes into a free billing row the same number
// billing.ResolveEntitlement meters against: internal/database cannot import internal/billing (package comment).
// billing.FreeEventLimit is this constant. Until 28-11-2026 the database layer wrote its own 5000 in three places (the
// two inserts that create a free row, and the admin list's default for a team with no row), so Warden read 5,000 on
// every free team while Pulse metered 10,000.
const FreeEventLimit int64 = 10000
