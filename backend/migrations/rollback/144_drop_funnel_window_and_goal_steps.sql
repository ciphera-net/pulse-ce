-- Rollback for 144 — restores the columns' SHAPE and defaults, not their
-- contents. The window values were config nothing honoured (every funnel
-- effectively ran on the same one-visit semantics regardless), and
-- goals.funnel_steps was write-only, so no behaviour depends on the lost
-- values. Rows come back as the defaults new rows always got.

ALTER TABLE funnels ADD COLUMN IF NOT EXISTS conversion_window_value INTEGER NOT NULL DEFAULT 7;
ALTER TABLE funnels ADD COLUMN IF NOT EXISTS conversion_window_unit TEXT NOT NULL DEFAULT 'days';
ALTER TABLE funnels DROP CONSTRAINT IF EXISTS funnels_conversion_window_unit_check;
ALTER TABLE funnels ADD CONSTRAINT funnels_conversion_window_unit_check CHECK (conversion_window_unit IN ('hours', 'days'));
ALTER TABLE goals ADD COLUMN IF NOT EXISTS funnel_steps JSONB DEFAULT '[]'::jsonb;
