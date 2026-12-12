package permissions

type Permission string

// Seven permission strings that existed since the RBAC feature shipped were
// never checked by any server-side authorisation path (sites.view,
// analytics.view, quarantine.view, team.view, team.invite, team.manage,
// org.delete — reads authorise on org membership; org deletion and team
// mutation are enforced by ciphera-id, which drives them over the internal
// channel). They were deleted rather than enforced (pre-launch triage batch
// 4), and migration 156 strips the stored strings.
const (
	SitesCreate    Permission = "sites.create"
	SitesEdit      Permission = "sites.edit"
	SitesDelete    Permission = "sites.delete"
	SitesResetData Permission = "sites.reset_data"

	AnalyticsExport Permission = "analytics.export"

	GoalsManage   Permission = "goals.manage"
	FunnelsManage Permission = "funnels.manage"

	IntegrationsManage Permission = "integrations.manage"

	UptimeManage Permission = "uptime.manage"
	// * PerformanceManage's VALUE is still "pagespeed.manage", and that is
	// * deliberate rather than a missed rename.
	// *
	// * The string is a DURABLE IDENTIFIER: it is stored in
	// * organization_roles.permissions, which is a TEXT[], and 18 role rows carried
	// * it when the feature was renamed. Changing the value here would revoke the
	// * capability from every one of those roles the moment the new pod started —
	// * and the OLD pod, still serving through the rollout, authorises on the old
	// * string, so there is no single release in which both are correct.
	// *
	// * 🔴 THE FLIP IS NOT A ONE-LINE CHANGE. This comment used to say migration
	// * 140 had already ADDED "performance.manage" to every role holding this one,
	// * so the constant could be flipped with no data work. That was true of 140's
	// * output and is no longer true of the database: migration 140 appended a
	// * string that no catalogue ever contained, so validateRolePermissions
	// * (internal/api/roles.go) 400'd every edit of an affected role, and migration
	// * 152 removed it. No row carries "performance.manage" today.
	// *
	// * So flipping this value now would revoke the capability from every role that
	// * holds "pagespeed.manage" the instant the new pod started. Doing it means a
	// * fresh EXPAND/CONTRACT pair — add the new string to AllPermissions and to the
	// * data, ship, then move the constant — not an edit to this line.
	PerformanceManage Permission = "pagespeed.manage"

	QuarantineManage Permission = "quarantine.manage"

	BillingView   Permission = "billing.view"
	BillingManage Permission = "billing.manage"

	RolesManage Permission = "roles.manage"

	NotificationSettingsManage Permission = "notification_settings.manage"

	AuditView Permission = "audit.view"
)

var AllPermissions = []Permission{
	SitesCreate, SitesEdit, SitesDelete, SitesResetData,
	AnalyticsExport,
	GoalsManage, FunnelsManage,
	IntegrationsManage,
	UptimeManage, PerformanceManage,
	QuarantineManage,
	BillingView, BillingManage,
	RolesManage,
	NotificationSettingsManage,
	AuditView,
}

// OwnerOnlyPermissions cannot be granted to non-owner roles.
var OwnerOnlyPermissions = map[Permission]bool{
	RolesManage: true,
}

// DefaultAdminPermissions is the default permission set for the built-in admin role.
var DefaultAdminPermissions = []Permission{
	SitesCreate, SitesEdit, SitesDelete,
	AnalyticsExport,
	GoalsManage, FunnelsManage,
	IntegrationsManage,
	UptimeManage, PerformanceManage,
	QuarantineManage,
	BillingView,
	NotificationSettingsManage,
	AuditView,
}

// DefaultMemberPermissions is the default permission set for the built-in member role.
var DefaultMemberPermissions = []Permission{
	AnalyticsExport,
	BillingView,
}

// PermissionGroup describes a group of permissions for the UI editor.
type PermissionGroup struct {
	Key         string           `json:"key"`
	Label       string           `json:"label"`
	Permissions []PermissionInfo `json:"permissions"`
}

type PermissionInfo struct {
	Permission  Permission `json:"permission"`
	Label       string     `json:"label"`
	Description string     `json:"description"`
}

func AllPermissionGroups() []PermissionGroup {
	return []PermissionGroup{
		{
			Key:   "analytics",
			Label: "Dashboard & Analytics",
			Permissions: []PermissionInfo{
				{AnalyticsExport, "Export data", "Download CSV and JSON exports of analytics data"},
			},
		},
		{
			Key:   "sites",
			Label: "Site Management",
			Permissions: []PermissionInfo{
				{SitesCreate, "Create sites", "Add new sites to the team"},
				{SitesEdit, "Edit site settings", "Modify site configuration, domain, and visibility"},
				{SitesDelete, "Delete sites", "Soft-delete and permanently delete sites"},
				{SitesResetData, "Reset site data", "Permanently erase collected analytics data for a site"},
			},
		},
		{
			Key:   "content",
			Label: "Goals & Funnels",
			Permissions: []PermissionInfo{
				{GoalsManage, "Manage goals", "Create, edit, and delete conversion goals"},
				{FunnelsManage, "Manage funnels", "Create, edit, and delete funnel definitions"},
			},
		},
		{
			Key:   "monitoring",
			Label: "Integrations & Monitoring",
			Permissions: []PermissionInfo{
				{IntegrationsManage, "Manage integrations", "Connect and disconnect Google Search Console and BunnyCDN"},
				{UptimeManage, "Manage uptime monitoring", "Enable, disable, and configure uptime monitors"},
				{PerformanceManage, "Manage Performance", "Enable, disable, and run Performance checks"},
			},
		},
		{
			Key:   "quarantine",
			Label: "Bot & Spam",
			Permissions: []PermissionInfo{
				{QuarantineManage, "Manage bot filtering", "Turn bot filtering on or off for a site"},
			},
		},
		{
			Key:   "billing",
			Label: "Billing",
			Permissions: []PermissionInfo{
				{BillingView, "View billing", "See subscription status, invoices, and billing details"},
				{BillingManage, "Manage billing", "Change plan, cancel subscription, update payment method"},
			},
		},
		{
			Key:   "notifications",
			Label: "Notifications",
			Permissions: []PermissionInfo{
				{NotificationSettingsManage, "Manage notification settings", "Turn the team's notification categories on or off"},
			},
		},
		{
			Key:   "admin",
			Label: "Administration",
			Permissions: []PermissionInfo{
				{AuditView, "View audit log", "See the team's audit log"},
				{RolesManage, "Manage roles", "View role definitions and the permission matrix (owner only)"},
			},
		},
	}
}
