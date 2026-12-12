-- rollback/225_rollback_journey_day_state.sql — reverts 225_journey_day_state.sql.
-- Drop only together with reverting the binary: the forward aggregator, ReplaceFlowDay/RebuildRange
-- and run()'s resume and gap-detection logic all read and write journey_day_state on every pass.

DROP TABLE IF EXISTS journey_day_state;
