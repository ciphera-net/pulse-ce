-- One row per stored visit (site, session) over the last {days:UInt32} days, with the facts the bot
-- filter's rules read. Run read-only; the output is the input of botfilter-replay:
--
--   clickhouse-client --readonly 1 --param_days=30 --queries-file visits.sql > visits.tsv
--
-- `held` is 1 when the session is held today (pulse.conviction_holds), so the replay can show what
-- changes, and `held_verdict` is the hold's verdict id (a bot filter rule's, or the previous system's).
-- `input_seen` and `input_reported` are rule 8's facts; an export without them never triggers it. Engagement lives in pulse.event_engagement since the ingest cut; reading the events
-- columns alone makes every visit look unengaged. `channel` is how the visit arrived, the channel the dashboard files
-- its first page under: the CASE below is database.ChannelCaseExprCH("ev.referrer", "ev.utm_medium") word for word
-- (TestVisitsSQLChannelIsTheDashboards); an export without it never triggers the one-page wait. `has_city` and
-- `several_languages` (human-signal bit 32) are the wait's second signal; without them a visit counts as having a city
-- and several languages, so the wait never fires on them either.
WITH
  held AS (SELECT site_id, session_id FROM pulse.conviction_holds FINAL WHERE _deleted = 0),
  ev AS (
    SELECT id, site_id, session_id, event_name, country, device_type, screen_resolution, browser, os,
           timestamp, language, timezone, is_datacenter, human_signals, referrer, utm_medium, city
    FROM pulse.events FINAL
    WHERE timestamp >= now() - toIntervalDay({days:UInt32}) AND _deleted = 0
  ),
  -- human_signals: the engagement reports' input bits (tracker 1.11.0), NULL when none carried them.
  eng AS (
    SELECT event_id, max(engaged_duration) AS eng, max(scroll_depth) AS scr, groupBitOr(human_signals) AS ehs
    FROM pulse.event_engagement
    WHERE event_ts >= now() - toIntervalDay({days:UInt32})
    GROUP BY event_id
  )
SELECT
  ev.site_id AS site,
  ev.session_id AS sid,
  (ev.site_id, ev.session_id) IN held AS held,
  min(ev.timestamp) AS first_ts,
  countIf(ev.event_name = 'pageview') AS pvs,
  countIf(ev.event_name != 'pageview') AS other_ev,
  round(sum(ifNull(eng.eng, 0)), 1) AS eng_s,
  max(ifNull(eng.scr, 0)) AS max_scroll,
  any(ev.country) AS cc, any(ev.browser) AS br, any(ev.os) AS os, any(ev.device_type) AS dev,
  any(ev.screen_resolution) AS scr_res, any(ev.language) AS lang, any(ev.timezone) AS tz,
  any(ev.is_datacenter) AS dc,
  toUInt8(bitAnd(groupBitOr(ifNull(ev.human_signals, 0)), 1) != 0 OR bitAnd(groupBitOr(ifNull(eng.ehs, 0)), 1) != 0) AS input_seen,
  toUInt8(countIf(eng.ehs IS NOT NULL) > 0) AS input_reported,
  toUInt8(countIf(ifNull(ev.city, '') != '') > 0) AS has_city,
  toUInt8(bitAnd(groupBitOr(ifNull(ev.human_signals, 0)), 32) != 0 OR bitAnd(groupBitOr(ifNull(eng.ehs, 0)), 32) != 0) AS several_languages,
  ifNull(any(h.verdict_id), '') AS held_verdict,
  argMinIf(
  CASE
    WHEN LOWER(coalesce(ev.utm_medium, '')) LIKE '%%email%%' THEN 'Email'
    WHEN LOWER(coalesce(ev.utm_medium, '')) IN ('cpc', 'ppc', 'paid', 'paidsearch') THEN 'Paid Search'
    WHEN LOWER(coalesce(ev.utm_medium, '')) IN ('paid_social', 'paidsocial', 'paid-social') THEN 'Paid Social'
    WHEN LOWER(coalesce(ev.utm_medium, '')) IN ('display', 'banner', 'cpm') THEN 'Display'
    WHEN LOWER(coalesce(ev.utm_medium, '')) = 'affiliate' THEN 'Affiliate'
    WHEN LOWER(coalesce(ev.utm_medium, '')) = 'sms' THEN 'SMS'
    WHEN lower(ev.referrer) IN ('google', 'bing', 'duckduckgo', 'yahoo', 'baidu', 'yandex', 'ecosia', 'brave', 'startpage')
         OR lower(ev.referrer) LIKE '%%google.%%' OR lower(ev.referrer) LIKE '%%bing.%%' OR lower(ev.referrer) LIKE '%%duckduckgo.%%'
         OR lower(ev.referrer) LIKE '%%yahoo.%%' OR lower(ev.referrer) LIKE '%%baidu.%%' OR lower(ev.referrer) LIKE '%%yandex.%%'
         OR lower(ev.referrer) LIKE '%%ecosia.%%' OR lower(ev.referrer) LIKE '%%brave.%%' OR lower(ev.referrer) LIKE '%%startpage.%%'
         THEN 'Organic Search'
    WHEN lower(ev.referrer) IN ('facebook', 'instagram', 'twitter', 'linkedin', 'reddit', 'tiktok', 'pinterest', 'snapchat', 'threads', 'whatsapp', 'telegram', 'mastodon')
         OR lower(ev.referrer) LIKE '%%facebook.%%' OR lower(ev.referrer) LIKE '%%instagram.%%' OR lower(ev.referrer) LIKE '%%twitter.%%'
         OR lower(ev.referrer) LIKE '%%linkedin.%%' OR lower(ev.referrer) LIKE '%%reddit.%%' OR lower(ev.referrer) LIKE '%%tiktok.%%'
         OR lower(ev.referrer) LIKE '%%pinterest.%%' OR lower(ev.referrer) LIKE '%%snapchat.%%' OR lower(ev.referrer) LIKE '%%t.co'
         THEN 'Organic Social'
    WHEN lower(ev.referrer) IN ('chatgpt', 'perplexity', 'claude', 'gemini', 'copilot', 'deepseek', 'grok', 'you.com', 'phind', 'meta ai')
         OR lower(ev.referrer) LIKE '%%chatgpt.%%' OR lower(ev.referrer) LIKE '%%perplexity.%%' OR lower(ev.referrer) LIKE '%%claude.%%'
         OR lower(ev.referrer) LIKE '%%gemini.%%' OR lower(ev.referrer) LIKE '%%deepseek.%%' OR lower(ev.referrer) LIKE '%%openai.%%'
         THEN 'AI'
    WHEN lower(ev.referrer) IN ('youtube', 'vimeo') OR lower(ev.referrer) LIKE '%%youtube.%%' OR lower(ev.referrer) LIKE '%%vimeo.%%'
         THEN 'Organic Video'
    WHEN lower(ev.referrer) IN ('direct', 'shared link') THEN 'Direct'
    WHEN ev.referrer IS NOT NULL AND ev.referrer != '' THEN 'Referral'
    ELSE 'Unknown'
  END,
  ev.timestamp, ev.event_name = 'pageview') AS channel
FROM ev LEFT JOIN eng ON eng.event_id = ev.id
LEFT JOIN (SELECT site_id, session_id, toString(verdict_id) AS verdict_id FROM pulse.conviction_holds FINAL WHERE _deleted = 0) AS h
  ON h.site_id = ev.site_id AND h.session_id = ev.session_id
GROUP BY ev.site_id, ev.session_id
FORMAT TSVWithNames
