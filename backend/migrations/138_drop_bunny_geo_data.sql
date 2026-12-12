-- Step 2 of the #264 expand/contract cleanup (step 1 = the code removal in
-- #268, deployed to production first).
--
-- bunny_geo_data has been dead since migration 137: the new syncer never
-- writes it (regions are served live by GET /sites/:id/bunny/regions), its
-- data was wrong three independent ways (POPs mislabeled as countries,
-- requests hardcoded 0, overlapping range aggregates multiply-counted), and
-- as of #268 no code references it. 137 deliberately deferred this DROP:
-- migrations run in the NEW pod's initContainer while the OLD pod still
-- serves (RollingUpdate, maxUnavailable 0), so the DROP had to wait for the
-- release AFTER the last reader shipped out of production.

SET lock_timeout = '5s';

DROP TABLE IF EXISTS bunny_geo_data;
