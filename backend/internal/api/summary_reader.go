package api

import "github.com/ciphera/pulse-backend/internal/database"

// SummaryReader reads the figures the summary emails and their sibling jobs tell: a site's day, week, month and year
// (DailySiteNumbers, WeeklySiteNumbers, MonthlySiteNumbers, YearlySiteNumbers), a goal's conversions
// (GoalConversions) and a site's traffic (SiteTraffic), each the way the dashboard reads it. These were methods of
// ReportService until 07-12-2026; they moved here because the growth reports are part of the paid editions
// (Community Edition plan, D12) and the summaries are not, so every build has this reader and only the paid ones have
// the report service.
type SummaryReader struct {
	db *database.Client
}

// NewSummaryReader wires the reader to the database.
func NewSummaryReader(db *database.Client) *SummaryReader { return &SummaryReader{db: db} }
