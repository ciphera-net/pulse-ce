-- asn_class: datacenter | mobile_carrier | residential | unknown.
--
-- Derived from the client IP at the moment of the request, inside the window where it is still
-- available, and the IP itself is never stored — StoreClientIPMiddleware runs before
-- IPWiperMiddleware precisely so that a handler can look at it and then let it go.
--
-- THIS COLUMN CAN NEVER BE BACKFILLED, BY ANYONE, EVER. The IP is wiped and stored nowhere, so
-- five months of accepted traffic have no recoverable network class. It only ever accumulates
-- forward, which is why it ships now and is consumed later.
--
-- It is also the only signal that can ever settle the single-egress rule: city-less-but-
-- country-resolvable is the signature of carrier CGNAT, i.e. the same population as the real
-- Pakistani mobile audience, so without a network class that rule cannot be validated
-- retrospectively by anything.
--
-- Two contract rules travel with it, enforced in Go rather than here: `mobile_carrier` BEATS
-- `datacenter` when a prefix resolves to both (a mobile ASN with a hosting sub-allocation still
-- egresses real humans), and `unknown` is NOT `residential` — it may never contribute to a score
-- in either direction.

SET lock_timeout = '5s';

ALTER TABLE events ADD COLUMN IF NOT EXISTS asn_class TEXT;
