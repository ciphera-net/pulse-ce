//go:build !community

package api

import (
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The durable Odoo-sync engine (Deps/Job/Run/Kick) lives in
// internal/odoosync so both the request handlers here and the background
// Odoo-sync worker in internal/jobs can drive the same pipeline without an
// import cycle. This file keeps only the request-path helpers that build an
// odoosync.Job's InvoiceData from an org billing row.

// invoiceDataFromBilling builds the Odoo InvoiceData from an org billing row and
// the computed money split. Used by every charge path so partner/address details
// stay consistent. periodStart/periodEnd carry the service period the invoice
// covers (deferred revenue, §4) — nil on paths with no period (refunds, credit
// notes). It carries no email address: Odoo gets none (R143, 07-12-2026), and
// the invoice email goes to the team's owner by user id (internal/odoosync).
func invoiceDataFromBilling(ob *database.OrganizationBilling, providerPaymentID string, baseCents, vatCents, totalCents int64, description string, scenario billing.VATScenario, invoiceDate time.Time, periodStart, periodEnd *time.Time) billing.InvoiceData {
	return billing.InvoiceData{
		ID:           providerPaymentID,
		CustomerName: ob.BusinessName,
		Country:      ob.BillingCountry,
		VatNumber:    ob.VatID,
		Street:       ob.BillingAddress,
		City:         ob.BillingCity,
		Zip:          ob.BillingPostalCode,
		SubTotal:     int(baseCents),
		Tax:          int(vatCents),
		Total:        int(totalCents),
		Currency:     "EUR",
		Description:  description,
		Date:         invoiceDate,
		VATScenario:  scenario,
		PeriodStart:  periodStart,
		PeriodEnd:    periodEnd,
	}
}
