-- Add billing email, Odoo partner ID, and cached owner email to organization_billing
ALTER TABLE organization_billing
    ADD COLUMN IF NOT EXISTS billing_email TEXT,
    ADD COLUMN IF NOT EXISTS odoo_partner_id INT,
    ADD COLUMN IF NOT EXISTS owner_email TEXT;

-- Invoices table for tracking Odoo invoices locally
CREATE TABLE IF NOT EXISTS invoices (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id UUID NOT NULL,
    mollie_payment_id TEXT NOT NULL UNIQUE,
    odoo_invoice_id INT,
    invoice_number TEXT,
    amount_cents INT NOT NULL,
    vat_cents INT NOT NULL,
    total_cents INT NOT NULL,
    currency TEXT NOT NULL DEFAULT 'EUR',
    description TEXT NOT NULL,
    billing_email TEXT NOT NULL,
    pdf_data BYTEA,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'processing', 'created', 'sent', 'failed')),
    retry_count INT NOT NULL DEFAULT 0,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_invoices_org_id ON invoices(org_id);
CREATE INDEX IF NOT EXISTS idx_invoices_status ON invoices(status) WHERE status = 'pending';
