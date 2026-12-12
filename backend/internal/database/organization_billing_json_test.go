package database

import (
	"encoding/json"
	"testing"
)

// The internal admin org detail returns the billing row as JSON. The billing email is removed (R138, R144,
// 07-12-2026): the row has no field for it any more, so neither key can reach the wire.
func TestOrganizationBillingJSONHasNoEmailKeys(t *testing.T) {
	raw, err := json.Marshal(OrganizationBilling{OrganizationID: "org-1", BusinessName: "Example BV"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := m["business_name"]; !ok {
		t.Fatalf("the billing row's JSON has no business_name: the check below would pass on any object")
	}
	for _, k := range []string{"billing_email", "owner_email"} {
		if _, ok := m[k]; ok {
			t.Errorf("the billing row's JSON carries %q", k)
		}
	}
}
