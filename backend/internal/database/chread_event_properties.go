package database

import (
	"context"
	"time"
)

// ─── PULSE-236 Track C — event properties through the ClickHouse read router ───────────────────
//
// Plan: an internal note §3 Track C (issue #970).
// GetEventPropertyKeysRouted/GetEventPropertyValuesRouted are the "leaf" chread_dispatch.go's own
// header comment describes: each wraps its UNCHANGED Postgres method (GetEventPropertyKeys/
// GetEventPropertyValues, stats.go:2188/2219) as routeRead's pgLeaf and calls routeRead with the
// chArm its own caller supplies — chArm is built in internal/api (the one layer that can import
// both chdash/chread and this package without cycling; see chread_dispatch.go's own header for
// why internal/database cannot build it itself). The caller tags ctx with
// analytics.WithSurface(ctx, "event_properties") BEFORE calling in; an untagged ctx (a caller
// that decided this request is ineligible, e.g. an imported-history span in range) falls
// straight through routeRead to pgLeaf with no router involvement at all, identically to any
// other untagged leaf today.
//
// filters are the page's filters (any event_name filter already stripped by the caller): the
// Postgres leaf gets them here, and chArm was built over the same list, so both arms answer the
// same question.
func (c *Client) GetEventPropertyKeysRouted(ctx context.Context, siteID, eventName string, startDate, endDate time.Time, filters []DimensionFilter, chArm func(context.Context) ([]*EventPropertyKey, error)) ([]*EventPropertyKey, error) {
	pgLeaf := func(ctx context.Context) ([]*EventPropertyKey, error) {
		return c.GetEventPropertyKeys(ctx, siteID, eventName, startDate, endDate, filters)
	}
	return routeRead(ctx, pgLeaf, chArm)
}

// GetEventPropertyValuesRouted is GetEventPropertyKeysRouted's twin for GetEventPropertyValues.
func (c *Client) GetEventPropertyValuesRouted(ctx context.Context, siteID, eventName, propKey string, startDate, endDate time.Time, limit int, filters []DimensionFilter, chArm func(context.Context) ([]*EventPropertyValue, error)) ([]*EventPropertyValue, error) {
	pgLeaf := func(ctx context.Context) ([]*EventPropertyValue, error) {
		return c.GetEventPropertyValues(ctx, siteID, eventName, propKey, startDate, endDate, limit, filters)
	}
	return routeRead(ctx, pgLeaf, chArm)
}
