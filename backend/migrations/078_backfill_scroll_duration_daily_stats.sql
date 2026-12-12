-- * Backfill avg_scroll_depth and avg_visible_duration from raw events
-- * Only updates rows where both values are still 0 (never populated)
UPDATE daily_stats ds SET
  avg_scroll_depth = sub.avg_scroll_depth,
  avg_visible_duration = sub.avg_visible_duration
FROM (
  SELECT site_id, timestamp::date as date,
    COALESCE(AVG(scroll_depth), 0) as avg_scroll_depth,
    COALESCE(AVG(visible_duration), 0) as avg_visible_duration
  FROM events
  WHERE event_name = 'pageview' AND NOT bot_filtered
    AND scroll_depth IS NOT NULL
  GROUP BY site_id, timestamp::date
) sub
WHERE ds.site_id = sub.site_id
  AND ds.date = sub.date
  AND ds.avg_scroll_depth = 0
  AND ds.avg_visible_duration = 0;
