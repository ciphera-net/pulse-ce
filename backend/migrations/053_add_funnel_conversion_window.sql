ALTER TABLE funnels
  ADD COLUMN conversion_window_value INTEGER NOT NULL DEFAULT 7,
  ADD COLUMN conversion_window_unit TEXT NOT NULL DEFAULT 'days'
    CHECK (conversion_window_unit IN ('hours', 'days'));
