package plans

import "testing"

func TestMaxRetentionMonths(t *testing.T) {
	tests := []struct {
		plan string
		want int
	}{
		{"free", 6},
		{"solo", 12},
		{"team", 24},
		{"opensource", 24}, // mirrors team
		{"startups", 24},   // mirrors team
		{"nonprofit", 24},
		{"business", 24}, // inherits team (11-09-2026)
		{"", 6},
		{"unknown", 6},
	}
	for _, tt := range tests {
		t.Run(tt.plan, func(t *testing.T) {
			got := MaxRetentionMonths(tt.plan)
			if got != tt.want {
				t.Errorf("MaxRetentionMonths(%q) = %d, want %d", tt.plan, got, tt.want)
			}
		})
	}
}

func TestIsUpgrade(t *testing.T) {
	tests := []struct {
		old, new string
		want     bool
	}{
		{"free", "solo", true},
		{"free", "business", true},
		{"solo", "free", false},
		{"solo", "solo", false},
		{"team", "business", true},
		{"business", "team", false},
		// opensource sits at team's tier (planOrder 2), so neither direction is
		// an upgrade. It is grant-only and unreachable from ChangePlanHandler
		// anyway — pinned so a future planOrder edit cannot move it silently.
		{"opensource", "team", false},
		{"team", "opensource", false},
		{"free", "opensource", true},
		{"opensource", "business", true},
		{"startups", "team", false},
		{"team", "startups", false},
		{"startups", "opensource", false},
		{"free", "startups", true},
		{"startups", "business", true},
		{"nonprofit", "team", false},
		{"team", "nonprofit", false},
		{"nonprofit", "opensource", false},
		{"free", "nonprofit", true},
		{"nonprofit", "business", true},
	}
	for _, tt := range tests {
		t.Run(tt.old+"_to_"+tt.new, func(t *testing.T) {
			got := IsUpgrade(tt.old, tt.new)
			if got != tt.want {
				t.Errorf("IsUpgrade(%q, %q) = %v, want %v", tt.old, tt.new, got, tt.want)
			}
		})
	}
}

func TestSiteLimit(t *testing.T) {
	cases := []struct {
		plan string
		want int
	}{
		// Raised 02-12-2026: free 1 → 5, business 5 → 25, the granted and retired plans with them.
		{"free", 5},
		{"solo", 5},        // retired; follows free
		{"pioneer", 25},    // grant-only tier; 3 from 11-07-2026 until the raise
		{"team", 25},       // retired; follows business
		{"opensource", 25}, // grant-only tier, entitlements mirror team
		{"startups", 25},   // grant-only tier, entitlements mirror team
		{"nonprofit", 25},
		{"business", 25},  // inherits team (11-09-2026)
		{"price_1abc", 0}, // legacy Stripe Pro ids stay uncapped
		{"", 0},
		{"enterprise", 0},
	}
	for _, tc := range cases {
		if got := SiteLimit(tc.plan); got != tc.want {
			t.Errorf("SiteLimit(%q) = %d, want %d", tc.plan, got, tc.want)
		}
	}
}

// TestOpenSourceMirrorsTeam pins the whole entitlement row for the open-source
// tier against team's, across all five functions at once. The tier's entire
// definition is "team, granted rather than bought", so the invariant worth
// holding is the equality itself — a future change to team's numbers should
// either carry opensource with it or be a deliberate decision to diverge, and
// this test is where that decision has to be made explicit rather than
// discovered by a customer.
func TestOpenSourceMirrorsTeam(t *testing.T) {
	if got, want := SiteLimit("opensource"), SiteLimit("team"); got != want {
		t.Errorf("SiteLimit(opensource) = %d, want team's %d", got, want)
	}
	if got, want := MaxRetentionMonths("opensource"), MaxRetentionMonths("team"); got != want {
		t.Errorf("MaxRetentionMonths(opensource) = %d, want team's %d", got, want)
	}
	if got, want := APIUnitsPerMonth("opensource"), APIUnitsPerMonth("team"); got != want {
		t.Errorf("APIUnitsPerMonth(opensource) = %d, want team's %d", got, want)
	}
	if got, want := MaxAPIKeys("opensource"), MaxAPIKeys("team"); got != want {
		t.Errorf("MaxAPIKeys(opensource) = %d, want team's %d", got, want)
	}
	if got, want := planOrder["opensource"], planOrder["team"]; got != want {
		t.Errorf("planOrder[opensource] = %d, want team's %d", got, want)
	}

	// The absolute values, so a change that moved BOTH tiers together still has
	// to be looked at. These are the numbers in the 02-09-2026 design doc, with
	// the site limit as raised on 02-12-2026 (it was 5).
	if got := SiteLimit("opensource"); got != 25 {
		t.Errorf("SiteLimit(opensource) = %d, want 25", got)
	}
	if got := MaxRetentionMonths("opensource"); got != 24 {
		t.Errorf("MaxRetentionMonths(opensource) = %d, want 24", got)
	}
	if got := APIUnitsPerMonth("opensource"); got != 500_000 {
		t.Errorf("APIUnitsPerMonth(opensource) = %d, want 500000", got)
	}
	if got := MaxAPIKeys("opensource"); got != 5 {
		t.Errorf("MaxAPIKeys(opensource) = %d, want 5", got)
	}
	if got := planOrder["opensource"]; got != 2 {
		t.Errorf("planOrder[opensource] = %d, want 2", got)
	}
}

// TestStartupsMirrorsTeam pins the startups tier to team's entitlements exactly,
// the same way TestOpenSourceMirrorsTeam pins opensource. A change to team must
// either carry startups with it or be a deliberate decision to diverge.
func TestStartupsMirrorsTeam(t *testing.T) {
	if got, want := SiteLimit("startups"), SiteLimit("team"); got != want {
		t.Errorf("SiteLimit(startups) = %d, want team's %d", got, want)
	}
	if got, want := MaxRetentionMonths("startups"), MaxRetentionMonths("team"); got != want {
		t.Errorf("MaxRetentionMonths(startups) = %d, want team's %d", got, want)
	}
	if got, want := APIUnitsPerMonth("startups"), APIUnitsPerMonth("team"); got != want {
		t.Errorf("APIUnitsPerMonth(startups) = %d, want team's %d", got, want)
	}
	if got, want := MaxAPIKeys("startups"), MaxAPIKeys("team"); got != want {
		t.Errorf("MaxAPIKeys(startups) = %d, want team's %d", got, want)
	}
	if got, want := planOrder["startups"], planOrder["team"]; got != want {
		t.Errorf("planOrder[startups] = %d, want team's %d", got, want)
	}
}

// TestAPIUnitsPerMonth pins every plan's monthly API budget. Until 11-09-2026
// this function had no direct test at all — business's 2M→500k change would
// have shipped unmeasured.
func TestAPIUnitsPerMonth(t *testing.T) {
	cases := []struct {
		plan string
		want int64
	}{
		{"free", 10_000},
		{"solo", 100_000},
		{"pioneer", 250_000},
		{"team", 500_000},
		{"opensource", 500_000},
		{"startups", 500_000},
		{"nonprofit", 500_000},
		{"business", 500_000}, // inherits team (11-09-2026)
		{"", 10_000},
		{"price_1abc", 10_000}, // an unknown plan never inherits the largest budget
	}
	for _, tc := range cases {
		if got := APIUnitsPerMonth(tc.plan); got != tc.want {
			t.Errorf("APIUnitsPerMonth(%q) = %d, want %d", tc.plan, got, tc.want)
		}
	}
}

// TestMaxAPIKeys pins the live-key cap per plan (same gap as above).
func TestMaxAPIKeys(t *testing.T) {
	cases := []struct {
		plan string
		want int
	}{
		{"free", 1},
		{"solo", 2},
		{"pioneer", 3},
		{"team", 5},
		{"opensource", 5},
		{"startups", 5},
		{"nonprofit", 5},
		{"business", 5}, // inherits team (11-09-2026)
		{"", 1},
		{"enterprise", 1},
	}
	for _, tc := range cases {
		if got := MaxAPIKeys(tc.plan); got != tc.want {
			t.Errorf("MaxAPIKeys(%q) = %d, want %d", tc.plan, got, tc.want)
		}
	}
}

// TestBusinessInheritsTeam pins the 11-09-2026 decision that the one paid plan
// carries the former team plan's entitlements exactly (24 months, 500k units,
// 5 keys, and 25 sites since both were raised from 5 on 02-12-2026) — with the
// absolute values, so a change that moved both together still has to be looked at. planOrder is deliberately NOT part of
// the equality: business ranks above team as the only purchasable plan.
func TestBusinessInheritsTeam(t *testing.T) {
	if got, want := SiteLimit("business"), SiteLimit("team"); got != want {
		t.Errorf("SiteLimit(business) = %d, want team's %d", got, want)
	}
	if got, want := MaxRetentionMonths("business"), MaxRetentionMonths("team"); got != want {
		t.Errorf("MaxRetentionMonths(business) = %d, want team's %d", got, want)
	}
	if got, want := APIUnitsPerMonth("business"), APIUnitsPerMonth("team"); got != want {
		t.Errorf("APIUnitsPerMonth(business) = %d, want team's %d", got, want)
	}
	if got, want := MaxAPIKeys("business"), MaxAPIKeys("team"); got != want {
		t.Errorf("MaxAPIKeys(business) = %d, want team's %d", got, want)
	}
	if got := SiteLimit("business"); got != 25 {
		t.Errorf("SiteLimit(business) = %d, want 25", got)
	}
	if got := MaxRetentionMonths("business"); got != 24 {
		t.Errorf("MaxRetentionMonths(business) = %d, want 24", got)
	}
	if got := APIUnitsPerMonth("business"); got != 500_000 {
		t.Errorf("APIUnitsPerMonth(business) = %d, want 500000", got)
	}
	if got := MaxAPIKeys("business"); got != 5 {
		t.Errorf("MaxAPIKeys(business) = %d, want 5", got)
	}
	if !IsUpgrade("team", "business") {
		t.Errorf("IsUpgrade(team, business) = false, want true: business is the purchasable successor")
	}
}

// TestSiteRetentionMonths pins the retention every site keeps (ruling R26, 06-11-2026): its
// plan's maximum, the numbers the frontend's getMaxRetentionMonthsForPlan prints. The purge deletes by
// it, so a wrong value here is deleted customer data.
func TestSiteRetentionMonths(t *testing.T) {
	for _, tc := range []struct {
		plan string
		want int
	}{
		{"business", 24},
		{"team", 24},
		{"pioneer", 24},
		{"opensource", 24},
		{"startups", 24},
		{"nonprofit", 24},
		{"solo", 12},
		{"free", 6},
		{"", 6}, // * no billing row: the free tier
		{"price_1abc", 24},
		{"enterprise", 24},
	} {
		if got := SiteRetentionMonths(tc.plan); got != tc.want {
			t.Errorf("SiteRetentionMonths(%q) = %d, want %d", tc.plan, got, tc.want)
		}
	}
}

// TestSiteRetentionMonthsUnknownPlanNeverShortens: an id this package does not know keeps at least as
// long as every known plan, so a plan added to billing before it is added here, or a legacy id, is
// never purged as the free tier. The known ids keep exactly their own maximum, and nothing keeps
// everything (0) or less than a month.
func TestSiteRetentionMonthsUnknownPlanNeverShortens(t *testing.T) {
	unknown := SiteRetentionMonths("a-plan-nobody-added-here")
	for id := range planOrder {
		got := SiteRetentionMonths(id)
		if got != MaxRetentionMonths(id) {
			t.Errorf("SiteRetentionMonths(%q) = %d, want its own maximum %d", id, got, MaxRetentionMonths(id))
		}
		if got < 1 {
			t.Errorf("SiteRetentionMonths(%q) = %d: every plan keeps a finite period of at least a month", id, got)
		}
		if unknown < got {
			t.Errorf("an unknown plan keeps %d months, less than %q's %d", unknown, id, got)
		}
	}
	if free := SiteRetentionMonths("free"); SiteRetentionMonths("") != free {
		t.Errorf("no billing row keeps %d months, want the free tier's %d", SiteRetentionMonths(""), free)
	}
}

// TestBarryQuestionsPerMonth pins Barry's allowance (ruling 10-11-2026: Personal 50, Business 500).
func TestBarryQuestionsPerMonth(t *testing.T) {
	cases := []struct {
		plan string
		want int
	}{
		{"free", 50},
		{"business", 500},
		{"team", 500},
		{"opensource", 500},
		{"startups", 500},
		{"nonprofit", 500},
		{"pioneer", 500},
		{"solo", 500},
		{"", 50},
		{"price_1abc", 50}, // an unknown plan never inherits the larger allowance
	}
	for _, tc := range cases {
		if got := BarryQuestionsPerMonth(tc.plan); got != tc.want {
			t.Errorf("BarryQuestionsPerMonth(%q) = %d, want %d", tc.plan, got, tc.want)
		}
	}
}

// TestNonprofitMirrorsOpenSource pins the nonprofit tier to the open-source plan's entitlements exactly (ruled
// 30-11-2026: Business-sized, 24 months, 500,000 API units, 5 keys, 500 Barry questions; 25 sites since 02-12-2026,
// 5 before). Each plan id has
// its own arm in every switch, so a change to one never moves the other without this test saying so.
func TestNonprofitMirrorsOpenSource(t *testing.T) {
	if got, want := SiteLimit("nonprofit"), SiteLimit("opensource"); got != want {
		t.Errorf("SiteLimit(nonprofit) = %d, want opensource's %d", got, want)
	}
	if got, want := MaxRetentionMonths("nonprofit"), MaxRetentionMonths("opensource"); got != want {
		t.Errorf("MaxRetentionMonths(nonprofit) = %d, want opensource's %d", got, want)
	}
	if got, want := APIUnitsPerMonth("nonprofit"), APIUnitsPerMonth("opensource"); got != want {
		t.Errorf("APIUnitsPerMonth(nonprofit) = %d, want opensource's %d", got, want)
	}
	if got, want := MaxAPIKeys("nonprofit"), MaxAPIKeys("opensource"); got != want {
		t.Errorf("MaxAPIKeys(nonprofit) = %d, want opensource's %d", got, want)
	}
	if got, want := BarryQuestionsPerMonth("nonprofit"), BarryQuestionsPerMonth("opensource"); got != want {
		t.Errorf("BarryQuestionsPerMonth(nonprofit) = %d, want opensource's %d", got, want)
	}
	if got, want := planOrder["nonprofit"], planOrder["opensource"]; got != want {
		t.Errorf("planOrder[nonprofit] = %d, want opensource's %d", got, want)
	}
	// The absolute values, so a change that moved both tiers together still has to be looked at, and so a missing arm
	// (which would give FREE-sized limits) fails loudly.
	if SiteLimit("nonprofit") != 25 || MaxRetentionMonths("nonprofit") != 24 || APIUnitsPerMonth("nonprofit") != 500_000 ||
		MaxAPIKeys("nonprofit") != 5 || BarryQuestionsPerMonth("nonprofit") != 500 || planOrder["nonprofit"] != 2 {
		t.Error("nonprofit entitlements are not Business-sized (25 sites, 24 months, 500000 API units, 5 keys, 500 questions, order 2)")
	}
}

// TestSiteLimitOrder pins the 02-12-2026 raise as relations, so the reason for it survives the next change to a
// number: every granted plan and both plans that follow business allow more sites than free does (left at 5 and 3 when
// free went to 5, the granted plans would have sat at or below the plan anyone gets by signing up), business allows
// more than free, and the retired solo plan allows exactly what free allows.
func TestSiteLimitOrder(t *testing.T) {
	free := SiteLimit("free")
	if free <= 0 {
		t.Fatalf("SiteLimit(free) = %d: the free plan must be capped", free)
	}
	for _, plan := range []string{"business", "team", "pioneer", "opensource", "startups", "nonprofit"} {
		if got := SiteLimit(plan); got <= free {
			t.Errorf("SiteLimit(%q) = %d, which is not above free's %d", plan, got, free)
		}
	}
	for _, plan := range []string{"team", "pioneer", "opensource", "startups", "nonprofit"} {
		if got, want := SiteLimit(plan), SiteLimit("business"); got != want {
			t.Errorf("SiteLimit(%q) = %d, want business's %d", plan, got, want)
		}
	}
	if got := SiteLimit("solo"); got != free {
		t.Errorf("SiteLimit(solo) = %d, want free's %d", got, free)
	}
}
