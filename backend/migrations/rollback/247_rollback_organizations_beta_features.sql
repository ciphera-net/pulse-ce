-- Rollback of 247_organizations_beta_features.sql. Only with the binary reverted first: the current one reads
-- and writes the column (GetOrganizationByID, UpdateOrganization, SetBetaFeatures, BetaFeatureTeamIDs).
--
-- It forgets which teams switched beta features on. Their betas close at the next refresh of the opted-in set,
-- and each team has to switch them on again.
SET lock_timeout = '5s';
ALTER TABLE organizations DROP COLUMN IF EXISTS beta_features_enabled;
