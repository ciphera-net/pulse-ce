package main

import (
	"errors"

	"github.com/ciphera/pulse-backend/internal/config"
)

// funnelRollupBootError is the boot rule for CH_READ_FUNNEL_ROLLUP (the saved-funnel readers'
// stored days), given whether the funnel_daily writer (CLICKHOUSE_WRITER_*) is installed:
//
//   - not off with no writer: pulse.funnel_daily is written only by that writer, so the reader would
//     serve a table frozen at whatever it last held;
//   - not on with the writer: funnel_daily is a ClickHouse table only since the Postgres table was
//     retired, and the reader's Postgres leaf is database.ErrFunnelDailyNotOnPostgres, so "off" (or
//     shadow) is not a rollback but an outage of every saved-funnel view with a confirmed closed day.
//
// So the surface is on exactly when the writer is installed (production), and off otherwise
// (staging and local development, which run no ClickHouse).
func funnelRollupBootError(mode config.CHReadMode, writerInstalled bool) error {
	switch {
	case mode != config.CHReadOff && !writerInstalled:
		return errors.New("CH_READ_FUNNEL_ROLLUP is not off but CLICKHOUSE_WRITER_USERNAME is unset: pulse.funnel_daily would not be written")
	case mode != config.CHReadOn && writerInstalled:
		return errors.New("CH_READ_FUNNEL_ROLLUP must be on while the funnel_daily writer is installed: funnel_daily is a ClickHouse table only, so the saved-funnel readers have no other implementation")
	}
	return nil
}
