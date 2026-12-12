//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The payment method email (a card change stored by the Mollie webhook) against a fake store: who is told, what they
// are told, and never the whole team. The webhook half is billing_payment_method_updated_test.go.

type fakePaymentMethodStore struct {
	managers   []string
	listErr    error
	produceErr error
	asked      []string // the permissions the audience was read for
	events     []fakeProducedEvent
}

func (f *fakePaymentMethodStore) ListOrgMembersWithPermission(_ context.Context, _, perm string) ([]string, error) {
	f.asked = append(f.asked, perm)
	return f.managers, f.listErr
}

func (f *fakePaymentMethodStore) CreateAndFanoutEvent(_ context.Context, orgID string, typ notifications.NotificationType, payload json.RawMessage,
	linkURL *string, linkLabelKey *string, opts iris.ProduceOpts) (string, int, error) {
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", 0, err
	}
	if f.produceErr != nil {
		return "", 0, f.produceErr
	}
	var p map[string]any
	_ = json.Unmarshal(payload, &p)
	e := fakeProducedEvent{orgID: orgID, typ: typ, payload: p, opts: opts}
	if linkURL != nil {
		e.link = *linkURL
	}
	if linkLabelKey != nil {
		e.label = *linkLabelKey
	}
	f.events = append(f.events, e)
	return "event", len(opts.Recipients), nil
}

func TestPaymentMethodChanged(t *testing.T) {
	for _, tc := range []struct {
		name, previous, next string
		want                 bool
	}{
		{"another card", "mdt_old", "mdt_new", true},
		{"the first method on a team that had none", "", "mdt_new", true},
		{"the same mandate again", "mdt_same", "mdt_same", false},
		{"no mandate from Mollie, a method on file", "mdt_old", "", false},
		{"no mandate from Mollie, none on file", "", "", false},
	} {
		if got := paymentMethodChanged(tc.previous, tc.next); got != tc.want {
			t.Errorf("%s: paymentMethodChanged(%q, %q) = %v, want %v", tc.name, tc.previous, tc.next, got, tc.want)
		}
	}
}

// TestAnnouncePaymentMethodUpdatedNamesEveryBillingManagerOneByOne: the audience is read for billing.manage and named
// one by one, with the payment's own key, the billing page's link and the UTC day of the change.
//
// MUST FAIL ON: the team fan-out (no recipients named), another permission read, no dedup key per payment.
func TestAnnouncePaymentMethodUpdatedNamesEveryBillingManagerOneByOne(t *testing.T) {
	org := "11111111-1111-4111-8111-111111111111"
	store := &fakePaymentMethodStore{managers: []string{"owner-1", "manager-1", "manager-2"}}
	// 11 November 01:30 at +02:00 is still 10 November in UTC: the day is UTC's.
	changedAt := time.Date(2026, 11, 11, 1, 30, 0, 0, time.FixedZone("CEST", 2*3600))
	announcePaymentMethodUpdated(context.Background(), store, org, "tr_1", changedAt)

	if !reflect.DeepEqual(store.asked, []string{"billing.manage"}) {
		t.Errorf("audience read for %v, want billing.manage only", store.asked)
	}
	if len(store.events) != 1 {
		t.Fatalf("events = %+v, want one", store.events)
	}
	e := store.events[0]
	want := []iris.Subject{{SubjectType: "ciphera_user", SubjectRef: "owner-1"}, {SubjectType: "ciphera_user", SubjectRef: "manager-1"},
		{SubjectType: "ciphera_user", SubjectRef: "manager-2"}}
	if !reflect.DeepEqual(e.opts.Recipients, want) {
		t.Errorf("recipients = %+v, want %+v", e.opts.Recipients, want)
	}
	if e.typ != notifications.BillingPaymentMethodUpdated || e.orgID != org || !reflect.DeepEqual(e.payload, map[string]any{"changed_on": "2026-11-10"}) {
		t.Errorf("event = %+v, want billing_payment_method_updated with changed_on 2026-11-10", e)
	}
	if e.link != "/settings/organization/billing" || e.label != "view_billing" || e.opts.SiteID != nil ||
		e.opts.DedupKey != "billing_payment_method_updated:"+org+":tr_1" {
		t.Errorf("link %q, label %q, site %v, key %q: want the billing page, no site, a key per Mollie payment",
			e.link, e.label, e.opts.SiteID, e.opts.DedupKey)
	}
}

// TestAnnouncePaymentMethodUpdatedNeverFansOut: an empty recipient list is the team fan-out at the chokepoint, so a
// team with nobody who manages billing and a failed audience read tell nobody, and a failed produce is only logged.
func TestAnnouncePaymentMethodUpdatedNeverFansOut(t *testing.T) {
	org := "11111111-1111-4111-8111-111111111111"
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	for name, store := range map[string]*fakePaymentMethodStore{
		"nobody can manage billing": {},
		"the read failed":           {listErr: errors.New("db down"), managers: []string{"owner-1"}},
	} {
		announcePaymentMethodUpdated(context.Background(), store, org, "tr_1", at)
		if len(store.events) != 0 {
			t.Errorf("%s: produced %+v, want nothing", name, store.events)
		}
	}
	// The produce itself failing is not the caller's problem: nothing returned, nothing panics.
	failing := &fakePaymentMethodStore{managers: []string{"owner-1"}, produceErr: errors.New("iris refused")}
	announcePaymentMethodUpdated(context.Background(), failing, org, "tr_1", at)
	if len(failing.events) != 0 {
		t.Errorf("a refused produce recorded %+v", failing.events)
	}
}
