//go:build !community

package jobs

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The emails about a whole workspace name its only site (ask 18, ruled 29-11-2026, A): their payloads carry
// only_site_domain when the workspace has exactly one live site, and leave it out when it has several or the read
// fails, so Iris keeps "your sites", which is true either way.

func checkOnlySite(t *testing.T, payload map[string]any, want string) {
	t.Helper()
	got, present := payload["only_site_domain"]
	switch {
	case want == "" && present:
		t.Errorf("only_site_domain = %v, want it left out", got)
	case want != "" && got != want:
		t.Errorf("only_site_domain = %v, want %q", got, want)
	}
}

func TestDeliverNamesTheOnlySite(t *testing.T) {
	for _, only := range []string{"example.com", ""} {
		t.Run("first data, only site "+only, func(t *testing.T) {
			s := &deliverStore{firstData: &database.OrgFirstData{OrganizationID: "org-1", SiteID: "site-1", Domain: "example.com",
				FirstEventAt: deliverNow.Add(-6 * time.Hour), OnlySiteDomain: only}}
			if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleFirstData}); !d.Produced {
				t.Fatalf("delivery %+v", d)
			}
			checkOnlySite(t, s.produced[0].payload, only)
			if err := notifications.ValidatePayload(s.produced[0].typ, mustJSON(t, s.produced[0].payload)); err != nil {
				t.Errorf("payload: %v", err)
			}
		})
		t.Run("dormant, only site "+only, func(t *testing.T) {
			s := &deliverStore{dormancy: &database.DormantOrg{OrganizationID: "org-1", LastEventAt: deliverNow.AddDate(0, 0, -31), OnlySiteDomain: only}}
			if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.LifecycleDormant}); !d.Produced {
				t.Fatalf("delivery %+v", d)
			}
			checkOnlySite(t, s.produced[0].payload, only)
			if err := notifications.ValidatePayload(s.produced[0].typ, mustJSON(t, s.produced[0].payload)); err != nil {
				t.Errorf("payload: %v", err)
			}
		})
		t.Run("plan ending, only site "+only, func(t *testing.T) {
			s := &deliverStore{ending: &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled},
				onlySite: only}
			if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPlanEnding}); !d.Produced {
				t.Fatalf("delivery %+v", d)
			}
			checkOnlySite(t, s.produced[0].payload, only)
			if err := notifications.ValidatePayload(s.produced[0].typ, mustJSON(t, s.produced[0].payload)); err != nil {
				t.Errorf("payload: %v", err)
			}
		})
	}

	t.Run("plan ending, the read fails: the email still goes, plural", func(t *testing.T) {
		s := &deliverStore{ending: &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled},
			onlySite: "example.com", onlySiteErr: errors.New("connection reset")}
		if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPlanEnding}); !d.Produced {
			t.Fatalf("a failed read must not stop the email: %+v", d)
		}
		checkOnlySite(t, s.produced[0].payload, "")
	})

	t.Run("plan ended carries it from the facts", func(t *testing.T) {
		for _, only := range []string{"example.com", ""} {
			payload, _, err := planEndedEvent("org-1", mustTime("2026-11-30T03:05:00+01:00"), notifications.PlanEndRetention{OnlySiteDomain: only})
			if err != nil {
				t.Fatal(err)
			}
			var p map[string]any
			if err := json.Unmarshal(payload, &p); err != nil {
				t.Fatal(err)
			}
			checkOnlySite(t, p, only)
		}
	})
}
