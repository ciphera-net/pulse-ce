ALTER TABLE sites ADD COLUMN IF NOT EXISTS allowed_query_params TEXT[] DEFAULT '{}';
