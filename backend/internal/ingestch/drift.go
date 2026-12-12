package ingestch

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The drift check (design §4A.3, §4A.7, §4A.9): for each closed UTC day, the events Postgres counted as
// accepted (ingest_accepted_daily, accepted.go) against the rows the ingest target table holds for that
// day (FINAL; convicted and excluded rows included — both are decided after acceptance and neither
// removes a row). "ClickHouse has fewer" is a loss somewhere between the accepted request and
// ClickHouse, and alerts (PulseIngestDriftLoss); "ClickHouse has more" is a pod that died before
// flushing its last counts, and is only reported.
//
// It runs in every pod running the lane (each computes the same numbers; the alerts take max), hourly.
// It reads, and writes only its own verdicts (ingest_drift_days, migration 237):
//
//   - Each run compares the last Window closed days, every older day (from Since) whose last
//     comparison found rows missing, and up to CatchUp older days never compared yet (oldest first).
//     So a loss, once found, stays reported (pulse_ingest_drift_missing_rows) until a comparison finds
//     the day whole — through runs that cannot compare it and after it has left the window — and a
//     day that left the window uncompared is compared once it can be.
//   - A day is compared once it has ended + Settle and no spooled batch can carry its rows: a batch
//     whose rows span the day (ingest_spool's oldest_created_at before the day's end, its version —
//     the instant it was formed, after every row in it was accepted — not before the day's start).
//     A batch of another day never holds a day back.
//   - A day still held back by the spool at its end + Settle + Grace is UNVERIFIABLE: counted in
//     pulse_ingest_drift_days_unverifiable (PulseIngestDriftDayUnverifiable), never silently skipped.
//     A batch ClickHouse keeps refusing stays spooled until it is fixed (§4A.8); its days stay
//     unverifiable, and any loss recorded for them stays reported, for as long.

// RowCounter counts a table's rows per site over a time range (chdash.Client.CountRowsPerSite, as the
// dashboard's read-only identity).
type RowCounter interface {
	CountRowsPerSite(ctx context.Context, table string, from, to time.Time) (map[string]uint64, error)
}

// DriftStore is the check's Postgres side (pgDriftStore in production).
type DriftStore interface {
	// Accepted is the accepted count per site for the UTC day [day, end), sites deleted since left out.
	Accepted(ctx context.Context, day, end time.Time) (map[string]uint64, error)
	// Spooled reports whether target's spool holds a batch that may carry rows of [day, end).
	Spooled(ctx context.Context, target string, day, end time.Time) (bool, error)
	// Verdicts is the recorded verdict of every compared day of target in [from, to), keyed by the
	// day's date (DayKey).
	Verdicts(ctx context.Context, target string, from, to time.Time) (map[string]DriftVerdict, error)
	// Record stores a comparison of target's day; an older comparison never replaces a newer one.
	Record(ctx context.Context, target string, v DriftVerdict) error
}

// DayKey is a UTC day's key in Verdicts: its date.
func DayKey(day time.Time) string { return day.UTC().Format("2006-01-02") }

// DriftVerdict is one day's last comparison.
type DriftVerdict struct {
	Day                               time.Time // UTC midnight
	Accepted, Stored, Missing, Excess uint64
	ComparedAt                        time.Time
}

// DriftConfig configures the check. Zero values take the defaults.
type DriftConfig struct {
	// Target is the ClickHouse table compared: the lane's target (events_shadow; events after the cut).
	Target string
	// Since is the first UTC day compared (INGEST_DRIFT_SINCE): the first full day the target was
	// written for. A day before it, or a day the lane was off for part of, would read as a loss.
	Since time.Time
	// Window is how many recent closed days every run compares (default 3).
	Window int
	// Settle is how long after its end a day is first compared (default 1 h): the last counts flush
	// within 10 s and the last batches drain within seconds; an hour leaves room for a short outage.
	Settle time.Duration
	// Grace is how long after Settle a day may wait for the spool before it is reported unverifiable
	// (default 6 h): a ClickHouse outage the spool rides out drains within minutes of its end, while a
	// batch ClickHouse refuses stays until someone fixes it.
	Grace time.Duration
	// CatchUp is how many never-compared days older than the window each run compares (default 7).
	CatchUp int
	// Interval is the time between runs (default 1 h); FirstDelay the wait after boot (default 2 min).
	Interval, FirstDelay time.Duration
	// Timeout bounds one run (default 2 min).
	Timeout time.Duration
}

func (c DriftConfig) withDefaults() DriftConfig {
	if c.Window <= 0 {
		c.Window = 3
	}
	if c.Settle <= 0 {
		c.Settle = time.Hour
	}
	if c.Grace <= 0 {
		c.Grace = 6 * time.Hour
	}
	if c.CatchUp <= 0 {
		c.CatchUp = 7
	}
	if c.Interval <= 0 {
		c.Interval = time.Hour
	}
	if c.FirstDelay <= 0 {
		c.FirstDelay = 2 * time.Minute
	}
	if c.Timeout <= 0 {
		c.Timeout = 2 * time.Minute
	}
	c.Since = c.Since.UTC().Truncate(24 * time.Hour)
	return c
}

// DriftChecker compares accepted counts with the target table.
type DriftChecker struct {
	store DriftStore
	ch    RowCounter
	cfg   DriftConfig
	now   func() time.Time
}

// NewDriftChecker builds the check on the primary Postgres pool (resolved per call) and a ClickHouse
// row counter.
func NewDriftChecker(pg Pool, ch RowCounter, cfg DriftConfig) *DriftChecker {
	return &DriftChecker{store: pgDriftStore{pool: pg}, ch: ch, cfg: cfg.withDefaults(), now: time.Now}
}

// DriftSite is one site of one day where the two sides differ.
type DriftSite struct {
	SiteID           string
	Accepted, Stored uint64
}

// The reasons a day in a run was not compared (DriftDay.Skipped).
const (
	DriftSettling     = "settling"     // ended less than Settle ago
	DriftSpooled      = "spooled"      // a spooled batch may carry its rows; within Grace
	DriftUnverifiable = "unverifiable" // the same, past Grace: alerts
)

// DriftDay is one day of a run: compared, or skipped with the reason.
type DriftDay struct {
	Day              time.Time
	Accepted, Stored uint64
	// Missing is the loss: summed per site, max(accepted−stored, 0). For a skipped day it is the loss
	// its last comparison recorded (Carried), still reported until a comparison finds the day whole.
	Missing uint64
	// Excess is summed per site, max(stored−accepted, 0); compared days only.
	Excess uint64
	Short  []DriftSite
	// Skipped says why the day was not compared ("" when it was).
	Skipped string
	// Carried is set when Missing comes from the day's recorded verdict, not from this run.
	Carried bool
}

// DriftResult is one run.
type DriftResult struct {
	Days []DriftDay
	// Checked counts the days compared; Unverifiable the days skipped past Grace.
	Checked, Unverifiable int
	// Missing sums every reported loss (compared and carried); Excess the compared days' excess.
	Missing, Excess uint64
}

// Check runs one comparison over every day due (see the package comment above).
func (d *DriftChecker) Check(ctx context.Context) (DriftResult, error) {
	now := d.now().UTC()
	today := now.Truncate(24 * time.Hour)
	var res DriftResult
	if !d.cfg.Since.Before(today) {
		return res, nil
	}
	recorded, err := d.store.Verdicts(ctx, d.cfg.Target, d.cfg.Since, today)
	if err != nil {
		return DriftResult{}, err
	}
	for _, day := range d.dueDays(today, recorded) {
		end := day.AddDate(0, 0, 1)
		if now.Before(end.Add(d.cfg.Settle)) {
			res.Days = append(res.Days, DriftDay{Day: day, Skipped: DriftSettling})
			continue
		}
		spooled, err := d.store.Spooled(ctx, d.cfg.Target, day, end)
		if err != nil {
			return DriftResult{}, err
		}
		if spooled {
			dd := DriftDay{Day: day, Skipped: DriftSpooled}
			if !now.Before(end.Add(d.cfg.Settle + d.cfg.Grace)) {
				dd.Skipped = DriftUnverifiable
				res.Unverifiable++
			}
			if v, ok := recorded[DayKey(day)]; ok && v.Missing > 0 {
				dd.Missing, dd.Carried = v.Missing, true
				res.Missing += v.Missing
			}
			res.Days = append(res.Days, dd)
			continue
		}
		dd, err := d.compareDay(ctx, day, end)
		if err != nil {
			return DriftResult{}, err
		}
		if err := d.store.Record(ctx, d.cfg.Target, DriftVerdict{Day: day, Accepted: dd.Accepted, Stored: dd.Stored,
			Missing: dd.Missing, Excess: dd.Excess, ComparedAt: now}); err != nil {
			return DriftResult{}, err
		}
		res.Days = append(res.Days, dd)
		res.Checked++
		res.Missing += dd.Missing
		res.Excess += dd.Excess
	}
	return res, nil
}

// dueDays is this run's days, oldest first: the last Window closed days, every older day whose
// recorded verdict is a loss, and the oldest CatchUp older days with no verdict. All from Since.
func (d *DriftChecker) dueDays(today time.Time, recorded map[string]DriftVerdict) []time.Time {
	windowStart := today.AddDate(0, 0, -d.cfg.Window)
	var days []time.Time
	catchUp := 0
	for day := d.cfg.Since; day.Before(today); day = day.AddDate(0, 0, 1) {
		if !day.Before(windowStart) {
			days = append(days, day)
			continue
		}
		v, ok := recorded[DayKey(day)]
		switch {
		case ok && v.Missing > 0:
			days = append(days, day)
		case !ok && catchUp < d.cfg.CatchUp:
			days = append(days, day)
			catchUp++
		}
	}
	return days
}

func (d *DriftChecker) compareDay(ctx context.Context, day, end time.Time) (DriftDay, error) {
	dd := DriftDay{Day: day}
	accepted, err := d.store.Accepted(ctx, day, end)
	if err != nil {
		return DriftDay{}, err
	}
	stored, err := d.ch.CountRowsPerSite(ctx, d.cfg.Target, day, end)
	if err != nil {
		return DriftDay{}, fmt.Errorf("ingest drift: count %s: %w", d.cfg.Target, err)
	}
	for site, a := range accepted {
		s := stored[site]
		dd.Accepted += a
		dd.Stored += s
		if a > s {
			dd.Missing += a - s
			dd.Short = append(dd.Short, DriftSite{SiteID: site, Accepted: a, Stored: s})
		} else {
			dd.Excess += s - a
		}
	}
	for site, s := range stored {
		if _, ok := accepted[site]; !ok {
			dd.Stored += s
			dd.Excess += s
		}
	}
	sort.Slice(dd.Short, func(i, j int) bool { return dd.Short[i].SiteID < dd.Short[j].SiteID })
	return dd, nil
}

// RunOnce checks, publishes the gauges and logs every short site and every unverifiable day. A failed
// run leaves the gauges as they were (PulseIngestDriftCheckStale watches the last-success gauge, which
// says the check ran to completion; what it could not verify is pulse_ingest_drift_days_unverifiable).
func (d *DriftChecker) RunOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Timeout)
	defer cancel()
	res, err := d.Check(ctx)
	if err != nil {
		slog.Error("ingest drift check failed", "target", d.cfg.Target, "error", err)
		return
	}
	for _, day := range res.Days {
		date := day.Day.Format("2006-01-02")
		for _, s := range day.Short {
			slog.Error("ingest drift: the target holds fewer rows than were accepted",
				"target", d.cfg.Target, "day", date, "site_id", s.SiteID, "accepted", s.Accepted, "stored", s.Stored)
		}
		switch {
		case day.Skipped == DriftUnverifiable:
			slog.Error("ingest drift: a closed day cannot be verified: a batch that may carry its rows is still in ingest_spool",
				"target", d.cfg.Target, "day", date, "grace", d.cfg.Grace, "recorded_missing", day.Missing)
		case day.Carried:
			slog.Warn("ingest drift: a day found short is not compared this run; its loss stays reported",
				"target", d.cfg.Target, "day", date, "skipped", day.Skipped, "recorded_missing", day.Missing)
		case day.Skipped == "" && day.Excess > 0:
			slog.Info("ingest drift: the target holds more rows than were counted (a pod stopped before flushing its counts)",
				"target", d.cfg.Target, "day", date, "excess", day.Excess)
		}
	}
	metrics.IngestDriftMissingRows.WithLabelValues(d.cfg.Target).Set(float64(res.Missing))
	metrics.IngestDriftExcessRows.WithLabelValues(d.cfg.Target).Set(float64(res.Excess))
	metrics.IngestDriftDaysChecked.WithLabelValues(d.cfg.Target).Set(float64(res.Checked))
	metrics.IngestDriftDaysUnverifiable.WithLabelValues(d.cfg.Target).Set(float64(res.Unverifiable))
	metrics.IngestDriftLastSuccess.WithLabelValues(d.cfg.Target).Set(float64(d.now().Unix()))
}

// Run checks after FirstDelay and then every Interval until ctx ends.
func (d *DriftChecker) Run(ctx context.Context) {
	metrics.WarmIngestDrift(d.cfg.Target, float64(d.now().Unix()))
	slog.Info("ingest drift check started", "target", d.cfg.Target, "since", d.cfg.Since.Format("2006-01-02"),
		"window_days", d.cfg.Window, "grace", d.cfg.Grace, "interval", d.cfg.Interval)
	wait := time.NewTimer(d.cfg.FirstDelay)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wait.C:
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("ingest drift check: panic recovered", "panic", fmt.Sprint(r))
				}
			}()
			d.RunOnce(ctx)
		}()
		wait.Reset(d.cfg.Interval)
	}
}

// --- Postgres -----------------------------------------------------------------------------------------

// spoolVersionSlack widens the version bound of Spooled: a batch's version is the wall-clock instant it
// was formed, after every row in it was accepted (stamped by the same pod's clock), so it is never
// below its newest row's timestamp unless that clock stepped back. The slack covers such a step; being
// generous only makes a day wait for a batch that cannot carry it.
const spoolVersionSlack = 5 * time.Minute

type pgDriftStore struct{ pool Pool }

func (s pgDriftStore) Accepted(ctx context.Context, day, _ time.Time) (map[string]uint64, error) {
	// A site deleted since is left out: its rows may be gone from ClickHouse for a reason that is not
	// a loss (the deletion).
	rows, err := s.pool().QueryContext(ctx, `
		SELECT a.site_id::text, a.accepted
		  FROM ingest_accepted_daily a
		 WHERE a.day = $1::date
		   AND EXISTS (SELECT 1 FROM sites s WHERE s.id = a.site_id)`, day.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("ingest drift: read accepted: %w", err)
	}
	defer rows.Close()
	accepted := map[string]uint64{}
	for rows.Next() {
		var site string
		var n int64
		if err := rows.Scan(&site, &n); err != nil {
			return nil, fmt.Errorf("ingest drift: scan accepted: %w", err)
		}
		accepted[site] = uint64(n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ingest drift: accepted rows: %w", err)
	}
	return accepted, nil
}

// Spooled: a batch's rows lie between its oldest_created_at and the instant it was formed (its
// version), so it may carry rows of [day, end) only if the first is before end and the second is not
// before day (less the slack).
func (s pgDriftStore) Spooled(ctx context.Context, target string, day, end time.Time) (bool, error) {
	var spooled bool
	if err := s.pool().QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM ingest_spool
		                WHERE target = $1 AND oldest_created_at < $2 AND batch_version >= $3)`,
		target, end, day.Add(-spoolVersionSlack).UnixNano()).Scan(&spooled); err != nil {
		return false, fmt.Errorf("ingest drift: read ingest_spool: %w", err)
	}
	return spooled, nil
}

func (s pgDriftStore) Verdicts(ctx context.Context, target string, from, to time.Time) (map[string]DriftVerdict, error) {
	rows, err := s.pool().QueryContext(ctx, `
		SELECT day::text, accepted, stored, missing, excess, compared_at
		  FROM ingest_drift_days
		 WHERE target = $1 AND day >= $2::date AND day < $3::date`,
		target, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("ingest drift: read verdicts: %w", err)
	}
	defer rows.Close()
	out := map[string]DriftVerdict{}
	for rows.Next() {
		var day string
		var a, st, m, e int64
		var v DriftVerdict
		if err := rows.Scan(&day, &a, &st, &m, &e, &v.ComparedAt); err != nil {
			return nil, fmt.Errorf("ingest drift: scan verdict: %w", err)
		}
		if v.Day, err = time.Parse("2006-01-02", day); err != nil {
			return nil, fmt.Errorf("ingest drift: verdict day %q: %w", day, err)
		}
		v.Accepted, v.Stored, v.Missing, v.Excess = uint64(a), uint64(st), uint64(m), uint64(e)
		out[DayKey(v.Day)] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ingest drift: verdict rows: %w", err)
	}
	return out, nil
}

func (s pgDriftStore) Record(ctx context.Context, target string, v DriftVerdict) error {
	if _, err := s.pool().ExecContext(ctx, `
		INSERT INTO ingest_drift_days AS d (target, day, accepted, stored, missing, excess, compared_at)
		VALUES ($1, $2::date, $3, $4, $5, $6, $7)
		ON CONFLICT (target, day) DO UPDATE
		   SET accepted = EXCLUDED.accepted, stored = EXCLUDED.stored, missing = EXCLUDED.missing,
		       excess = EXCLUDED.excess, compared_at = EXCLUDED.compared_at
		 WHERE d.compared_at <= EXCLUDED.compared_at`,
		target, v.Day.Format("2006-01-02"), int64(v.Accepted), int64(v.Stored), int64(v.Missing), int64(v.Excess),
		v.ComparedAt); err != nil {
		return fmt.Errorf("ingest drift: record %s: %w", v.Day.Format("2006-01-02"), err)
	}
	return nil
}
