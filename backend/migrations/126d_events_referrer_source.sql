-- referrer_source: WHERE the referrer label came from.
--
-- Six values, not five, because reading the actual pipeline there are six distinct provenances and
-- collapsing one loses the thing the column exists for:
--
--   document_referrer            the host of a real document.referrer
--   document_referrer_corrected  a real referrer was observed and the label was then OVERWRITTEN
--                                from the User-Agent (l.facebook.com + an Instagram UA -> label
--                                "Instagram"). `Instagram` alone is 1,853 accepted events minted
--                                this way.
--   utm                          formatReferrer(utm_source), where the source came from
--                                utm_source OR `source` OR `ref` — all three attacker-supplied
--   ua_inference                 a label invented purely from the UA, 16 branches, no referrer
--                                anywhere in the request
--   sticky                       a label copied out of a 30-minute Redis cache
--   fallback                     Direct / Shared Link
--
-- THE CONTRACT FOR THE RULE LAYER IS ONE LINE: only `document_referrer` is OBSERVED provenance,
-- and no allowlist or known-good exemption may be granted on any other value. Today the same
-- column holds evidence we observed and evidence we invented, so an allowlist cannot tell them
-- apart — which is three of the four referrer bypasses, closed without touching the matching code.
--
-- Measured stake: on the only window where raw_referrer is trustworthy, 21.4% of accepted events
-- carry a non-fallback label with no observed document.referrer at all; corpus-wide, 6,050 of
-- 45,376 carry a dot-less label that cannot have come from a hostname.
--
-- And note even `document_referrer` is fed from a JSON body field, so it is attacker-ASSERTABLE.
-- Provenance downgrades trust; it never upgrades guilt.

SET lock_timeout = '5s';

ALTER TABLE events ADD COLUMN IF NOT EXISTS referrer_source TEXT;
