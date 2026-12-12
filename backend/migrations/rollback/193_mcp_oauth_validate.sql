-- Rollback 193: nothing to undo. Validation only records that existing rows
-- satisfy the constraints; an unvalidated constraint still binds every new row,
-- and rollback/192 drops both constraints.
SELECT 1;
