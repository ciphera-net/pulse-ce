-- events (ingest)
INSERT INTO events (
			id, site_id, session_id, visitor_id, event_name, path, raw_path, excluded, referrer, raw_referrer, country, city, region, language, timezone, device_type, screen_resolution, browser, os, timestamp, created_at, utm_source, utm_medium, utm_campaign, utm_term, utm_content, properties, revenue, is_datacenter, human_signals
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30)

-- quarantined_events (ingest + metrics + detection metadata)
INSERT INTO quarantined_events (
			id, site_id, session_id, visitor_id, event_name, path, raw_path, excluded, referrer, raw_referrer, country, city, region, language, timezone, device_type, screen_resolution, browser, os, timestamp, created_at, utm_source, utm_medium, utm_campaign, utm_term, utm_content, properties, revenue, is_datacenter, human_signals, duration, detection_reason, detection_method, confidence_score, detection_metadata, raw_ua, quarantined_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33, $34, $35, $36, $37)

-- shared names (INSERT…SELECT between the two tables)
id, site_id, session_id, visitor_id, event_name, path, raw_path, excluded, referrer, raw_referrer, country, city, region, language, timezone, device_type, screen_resolution, browser, os, timestamp, created_at, utm_source, utm_medium, utm_campaign, utm_term, utm_content, properties, revenue, is_datacenter, human_signals, duration, visible_duration, scroll_depth, engaged_duration
