-- Cerberus: Migrate existing data to quarantine table

-- Move bot_filtered events to quarantine
INSERT INTO quarantined_events (
    id, site_id, session_id, event_name, path, referrer,
    country, city, region, language, timezone, device_type, screen_resolution,
    browser, os, timestamp, created_at, duration, visible_duration, scroll_depth,
    utm_source, utm_medium, utm_campaign, utm_term, utm_content, properties,
    detection_reason, detection_method, confidence_score, detection_metadata, quarantined_at
)
SELECT
    id, site_id, session_id, event_name, path, referrer,
    country, city, region, language, timezone, device_type, screen_resolution,
    browser, os, timestamp, created_at, duration, visible_duration, scroll_depth,
    utm_source, utm_medium, utm_campaign, utm_term, utm_content, properties,
    'manual', 'manual', 1.0, '{}', NOW()
FROM events
WHERE bot_filtered = true
ON CONFLICT (id) DO NOTHING;

-- Delete moved events from events table
DELETE FROM events WHERE bot_filtered = true;

-- Move blocked_events to quarantine (partial data)
INSERT INTO quarantined_events (
    id, site_id, session_id, event_name, path, referrer,
    country, language, timezone, screen_resolution,
    timestamp, created_at,
    detection_reason, detection_method, confidence_score, detection_metadata, quarantined_at
)
SELECT
    gen_random_uuid(),
    site_id,
    COALESCE(ip_hash, 'unknown'),
    'pageview',
    COALESCE(path, '/'),
    referrer,
    country,
    language,
    timezone,
    CASE WHEN screen_width > 0 AND screen_height > 0
         THEN screen_width || 'x' || screen_height
         ELSE NULL END,
    timestamp,
    timestamp,
    CASE
        WHEN reason LIKE 'bot_useragent%' THEN 'bot_ua'
        WHEN reason LIKE 'referrer_spam%' THEN 'spam_keyword'
        WHEN reason LIKE 'bot_score%' THEN 'heuristic'
        ELSE 'heuristic'
    END,
    'instant',
    1.0,
    jsonb_build_object('legacy_reason', reason, 'legacy_score', COALESCE(score, 0)),
    timestamp
FROM blocked_events
ON CONFLICT (id) DO NOTHING;
