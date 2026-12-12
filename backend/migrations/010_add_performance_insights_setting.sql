-- Add performance insights setting to sites table
-- This allows site owners to enable/disable performance insights (Core Web Vitals) collection
-- Default is false (disabled) to make it an opt-in feature

ALTER TABLE sites
ADD COLUMN IF NOT EXISTS enable_performance_insights BOOLEAN DEFAULT FALSE;

-- Add comment explaining the setting
COMMENT ON COLUMN sites.enable_performance_insights IS 'Controls whether performance insights (Core Web Vitals: LCP, CLS, INP) are collected and displayed. Default is false (disabled).';
