# Matomo Reporting-API captures (M10's fixtures)

Real JSON answers, byte for byte, from two Matomo instances (PULSE-117). No credential is in any file.

- `self-hosted/` — a throwaway Matomo **5.14.0** (the M10 gate instance, site `idsite=1`, "M10 Demo
  Shop", `Europe/Brussels`), synthetic Tracking-API traffic over **2026-09-19 → 2026-09-27**, captured
  27-09-2026 with a view-only token: one file per method, `period=day` over the whole window,
  `filter_limit=-1`, `flat=1` on the hierarchical reports. Copied from
  `an internal note`, whose README
  has the full provenance.
  - `DevicesDetection_getOsVersions.json` was captured later the same day from the same instance
    (the original capture read `getOsFamilies`, which folds OSes into families). Its 2026-09-27
    carries one visit tracked after the original capture; the other files do not.
- `inapp/` — the same 5.14.0 instance's gate-5 site (`idsite=3`, "M10 UA Gate", one synthetic visit
  per user agent on 2026-09-26), `DevicesDetection.getBrowsers` for that day with `language=en`,
  captured 28-09-2026 with a superuser token: `DevicesDetection_getBrowsers.json` as archived (the ten
  in-app browsers carry NO `segment`), and `DevicesDetection_getBrowsers_capped.json` re-archived with
  `datatable_archiving_maximum_rows_standard = 5` (four browsers and the "Others" summary row, also
  without a segment). The cap was restored and the day re-archived afterwards.
- `demo/` — `demo.matomo.org` (**5.13.0**, a large real site), captured with `token_auth=anonymous`,
  `filter_limit=5`.

The fake Matomo in `fake_test.go` serves `self-hosted/` as the live instance would: cut to the days a
call asks for, `[]` for a day with no data, and a bulk call answered in the order its `urls[…]` arrive.
