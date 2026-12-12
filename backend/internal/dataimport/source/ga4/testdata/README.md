Synthetic Google Analytics Admin API v1beta and Data API v1beta responses for the GA4 adapter's tests
(PULSE-140, M5-l). Hand-written to the documented response shapes; no customer data exists here (ruling
29-09-2026: no customer property). The live contract test (live_test.go) runs against the staging
property instead and skips without GA4_LIVE_CREDENTIAL_FILE.

- account_summaries_page{1,2}.json: accountSummaries.list across two pages (nextPageToken).
- data_streams_*.json: properties.dataStreams.list per property (web, app-only, web elsewhere).
- property_556606761.json: properties.get (timeZone, createTime, serviceLevel).
- compat_*.json: properties:checkCompatibility with compatibilityFilter=INCOMPATIBLE. Google lists every
  field of the schema that could NOT be added to the request, so even a compatible request answers with
  a long list. compat_ok.json carries the 123 names our own property 556606761 returned on 30-09-2026
  (the staging E2E's detail; names only, no data). compat_incompatible.json adds landingPage (a report
  dimension) and compat_filter_incompatible.json adds hostName (a filter field) to that list.
- report_*.json: properties:runReport answers. The fake server pages their `rows` itself by the
  request's limit/offset and sets rowCount to the fixture's full length.
- error_*.json: Google API error envelopes (429 quota per hour / per day, 403 user metrics, 403
  permission, 401 unauthenticated).
