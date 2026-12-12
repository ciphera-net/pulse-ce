CREATE TABLE IF NOT EXISTS filtered_referrers (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    domain TEXT NOT NULL,
    reason TEXT NOT NULL,
    date DATE NOT NULL DEFAULT CURRENT_DATE,
    count INT NOT NULL DEFAULT 1,
    UNIQUE (site_id, domain, reason, date)
);

CREATE INDEX IF NOT EXISTS idx_filtered_referrers_date ON filtered_referrers (date);
CREATE INDEX IF NOT EXISTS idx_filtered_referrers_domain ON filtered_referrers (domain);
