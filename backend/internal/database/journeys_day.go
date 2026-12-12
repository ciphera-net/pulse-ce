package database

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// ─── Journeys: one site-local day of flows, from either engine (PULSE-305) ─────────────────────
//
// ComputeJourneyDay is the Journeys producer's only read of raw events (internal/journeys'
// processDay and RebuildRange both call it), so the two can never disagree on what a day's
// Journeys are. It reads the day's visible pageviews from a ROW SOURCE and groups them with
// groupJourneyDay; the row source is Postgres, or ClickHouse through the read router under surface
// CHJourneysSurface (CH_READ_JOURNEYS). The grouping is shared, so the engines can differ only in
// the rows they return — which the equivalence test holds identical, order included.

// CHJourneysSurface is the CH_READ_<SURFACE> name the Journeys producer registers — CH_READ_JOURNEYS.
const CHJourneysSurface = "journeys"

// JourneyMaxPageSequence caps the stored page sequence (and so the transitions derived from it).
const JourneyMaxPageSequence = 10

// JourneyEventRow is one visible pageview as the grouping reads it. DeviceType is nil when the
// event has none (both engines store "" in a non-nullable column; the grouping has always treated
// an empty device type as none).
type JourneyEventRow struct {
	SessionID  string
	Path       string
	Referrer   *string
	Country    *string
	DeviceType *string
	Timestamp  time.Time
	Duration   *float64 // time-on-page from the tracking script's unload ping
}

// JourneyRowSource streams one day's rows to fn in (session_id, timestamp, id) order and returns
// the first error from the read or from fn.
type JourneyRowSource func(fn func(JourneyEventRow) error) error

// JourneyCHArm is the ClickHouse row source: the same rows, in the same order, as
// streamJourneyDayRowsPG. Installed at boot (SetJourneyCHArm) because this package cannot import
// the ClickHouse client.
type JourneyCHArm func(ctx context.Context, siteID string, dayStart, dayEnd time.Time, fn func(JourneyEventRow) error) error

var (
	journeyCHArmMu sync.RWMutex
	journeyCHArm   JourneyCHArm
)

// SetJourneyCHArm installs the ClickHouse row source (cmd/server at boot). nil uninstalls.
func SetJourneyCHArm(a JourneyCHArm) {
	journeyCHArmMu.Lock()
	journeyCHArm = a
	journeyCHArmMu.Unlock()
}

func currentJourneyCHArm() JourneyCHArm {
	journeyCHArmMu.RLock()
	defer journeyCHArmMu.RUnlock()
	return journeyCHArm
}

var errJourneyCHUnconfigured = errors.New("journeys: no ClickHouse arm installed")

// journeyDay is one computed day: what the producer writes to the Journeys store.
type journeyDay struct {
	flows       []SessionFlowRecord
	transitions map[TransitionKey]int
}

// ComputeJourneyDay reads one site-local day [dayStart, dayEnd) of visible pageviews and returns
// the session flows and path transitions they produce, writing nothing. With ctx tagged
// CHJourneysSurface and the surface on, the rows come from ClickHouse; any ClickHouse error, stale
// watermark or timeout recomputes the whole day from Postgres (a fresh grouping, never a partly
// fed one).
func (c *Client) ComputeJourneyDay(ctx context.Context, siteID string, dayStart, dayEnd time.Time) ([]SessionFlowRecord, map[TransitionKey]int, error) {
	d, err := routeRead(ctx,
		func(ctx context.Context) (journeyDay, error) {
			return groupJourneyDay(siteID, dayStart, func(fn func(JourneyEventRow) error) error {
				return c.streamJourneyDayRowsPG(ctx, siteID, dayStart, dayEnd, fn)
			})
		},
		func(ctx context.Context) (journeyDay, error) {
			arm := currentJourneyCHArm()
			if arm == nil {
				return journeyDay{}, errJourneyCHUnconfigured
			}
			return groupJourneyDay(siteID, dayStart, func(fn func(JourneyEventRow) error) error {
				return arm(ctx, siteID, dayStart, dayEnd, fn)
			})
		})
	if err != nil {
		return nil, nil, err
	}
	return d.flows, d.transitions, nil
}

// JourneyDayRowsSQL is the Postgres row source. `excluded = false AND cerberus_verdict_id IS NULL`
// matches every read path in stats.go; Journeys are worse off than daily_stats without it, since
// a day is processed once and excluded traffic would shape its entry/exit paths and the
// transition Sankey for good. `id` breaks ties between two pageviews of one session at the same
// microsecond: without it their order — and so the reload dedup and the last-seen country and
// duration — was whatever the plan returned. `uuid` orders by its bytes, which is the order of its
// canonical text, so ClickHouse reproduces it with toString(id) (JourneyDayCHSQL).
func JourneyDayRowsSQL() string {
	return `
		SELECT session_id, path, referrer, country, device_type, timestamp, duration
		FROM events
		WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + ` AND event_name = 'pageview'
		  AND timestamp >= $2 AND timestamp < $3
		ORDER BY session_id, timestamp ASC, id ASC
	`
}

func (c *Client) streamJourneyDayRowsPG(ctx context.Context, siteID string, dayStart, dayEnd time.Time, fn func(JourneyEventRow) error) error {
	// * The primary, as the producer always read: a day is processed once, so a replica's lag
	// * would lose rows for good.
	rows, err := c.GetDB().QueryContext(ctx, JourneyDayRowsSQL(), siteID, dayStart, dayEnd)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r          JourneyEventRow
			deviceType sql.NullString
		)
		if err := rows.Scan(&r.SessionID, &r.Path, &r.Referrer, &r.Country, &deviceType, &r.Timestamp, &r.Duration); err != nil {
			return err
		}
		if deviceType.Valid && deviceType.String != "" {
			dt := deviceType.String
			r.DeviceType = &dt
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// groupJourneyDay groups one day's rows (session_id, then timestamp order) into session flows and
// path transitions. It is the body of the producer's former computeDay, unchanged in meaning.
func groupJourneyDay(siteID string, flowDate time.Time, source JourneyRowSource) (journeyDay, error) {
	var flows []SessionFlowRecord
	transitions := make(map[TransitionKey]int)

	var (
		currentSessionID string
		paths            []string
		allPathCount     int
		firstTimestamp   time.Time
		lastTimestamp    time.Time
		firstReferrer    *string
		lastCountry      *string
		lastDeviceType   *string
		lastDuration     *float64
	)

	flushSession := func() {
		if currentSessionID == "" || len(paths) == 0 {
			return
		}

		// * Cap page sequence at JourneyMaxPageSequence for storage
		pageSeq := paths
		if len(pageSeq) > JourneyMaxPageSequence {
			pageSeq = pageSeq[:JourneyMaxPageSequence]
		}

		// * For single-page sessions, use the stored duration from the unload ping
		// * instead of timestamp delta (which would be 0)
		var duration float64
		if allPathCount == 1 && lastDuration != nil {
			duration = *lastDuration
		} else {
			duration = lastTimestamp.Sub(firstTimestamp).Seconds()
		}

		flows = append(flows, SessionFlowRecord{
			SiteID:          siteID,
			FlowDate:        flowDate,
			SessionID:       currentSessionID,
			PageSequence:    pageSeq,
			EntryPath:       paths[0],
			ExitPath:        paths[len(paths)-1],
			Pageviews:       allPathCount,
			DurationSeconds: duration,
			Referrer:        firstReferrer,
			Country:         lastCountry,
			DeviceType:      lastDeviceType,
		})

		// * Derive transitions from the capped page sequence
		for i := 0; i < len(pageSeq)-1; i++ {
			transitions[TransitionKey{FromPath: pageSeq[i], ToPath: pageSeq[i+1], StepIndex: i}]++
		}
	}

	err := source(func(r JourneyEventRow) error {
		// * Session boundary — flush previous session
		if r.SessionID != currentSessionID {
			flushSession()

			currentSessionID = r.SessionID
			paths = nil
			allPathCount = 0
			firstTimestamp = r.Timestamp
			firstReferrer = r.Referrer
			lastCountry = nil
			lastDeviceType = nil
			lastDuration = nil
		}

		// Deduplicate consecutive same-page visits (reloads)
		if len(paths) == 0 || paths[len(paths)-1] != r.Path {
			paths = append(paths, r.Path)
		}
		allPathCount++
		lastTimestamp = r.Timestamp
		if r.Duration != nil {
			lastDuration = r.Duration
		}
		if r.Country != nil {
			lastCountry = r.Country
		}
		if r.DeviceType != nil {
			lastDeviceType = r.DeviceType
		}
		return nil
	})
	if err != nil {
		return journeyDay{}, err
	}

	// * Flush last session
	flushSession()

	return journeyDay{flows: flows, transitions: transitions}, nil
}
