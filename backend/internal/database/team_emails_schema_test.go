package database_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// What migration 264 guarantees on its own, whatever code writes the rows (design §16.3): a row names the
// CURRENT key of both its people, its recipient is a member, it joins two different people; a role change that
// leaves the recipient neither owner nor admin deletes the rows sealed for them in that team and nothing else;
// 260's membership triggers now stamp and clear both tables; deleting a key row takes every row naming it in
// both directions. The routes' own checks are tested in internal/api; these hold even past them (a path added
// later, a hand-run UPDATE, a bad restore). DB-backed; selected by
// ci/selectors/test/integration/internal/database/team-emails.txt.

func insertTeamEmailRow(c *database.Client, org, sender, recipient string, senderKey, recipientKey []byte) error {
	_, err := c.DB().Exec(`INSERT INTO team_sealed_emails
		(organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, email_tag, sealed)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		org, sender, recipient, senderKey, recipientKey, make([]byte, 16), append([]byte{0x01}, make([]byte, 593)...))
	return err
}

// teamEmailsSchemaTeam is a team with the three built-in roles and one person per given role, each with a key.
type teamEmailsSchemaTeam struct {
	org  string
	ids  map[string]string // name -> user id
	keys map[string][]byte // name -> key id
}

func newTeamEmailsSchemaTeam(t *testing.T, c *database.Client, roles map[string]string) *teamEmailsSchemaTeam {
	t.Helper()
	tm := &teamEmailsSchemaTeam{org: dbtesting.SeedOrg(t, c), ids: map[string]string{}, keys: map[string][]byte{}}
	dbtesting.SeedBuiltinRoles(t, c, tm.org)
	for name, role := range roles {
		id, key := teamNamesSchemaKey(t, c)
		dbtesting.SeedOrgMemberAs(t, c, tm.org, id, role)
		tm.ids[name], tm.keys[name] = id, key
	}
	return tm
}

func (tm *teamEmailsSchemaTeam) seal(t *testing.T, c *database.Client, sender, recipient string) {
	t.Helper()
	if err := insertTeamEmailRow(c, tm.org, tm.ids[sender], tm.ids[recipient], tm.keys[sender], tm.keys[recipient]); err != nil {
		t.Fatalf("seal %s -> %s: %v", sender, recipient, err)
	}
}

func (tm *teamEmailsSchemaTeam) setRole(t *testing.T, c *database.Client, name, slug string) {
	t.Helper()
	if _, err := c.DB().Exec(`UPDATE organization_members m SET role_id = r.id FROM organization_roles r
		WHERE r.organization_id = m.organization_id AND r.slug = $3 AND m.organization_id = $1 AND m.user_id = $2`,
		tm.org, tm.ids[name], slug); err != nil {
		t.Fatalf("make %s %s: %v", name, slug, err)
	}
}

// emailState is absent, current or kept.
func (tm *teamEmailsSchemaTeam) emailState(t *testing.T, c *database.Client, sender, recipient string) string {
	t.Helper()
	var left sql.NullTime
	err := c.DB().QueryRow(`SELECT sender_left_at FROM team_sealed_emails WHERE organization_id = $1 AND sender_id = $2 AND recipient_id = $3`,
		tm.org, tm.ids[sender], tm.ids[recipient]).Scan(&left)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "absent"
	case err != nil:
		t.Fatalf("email state: %v", err)
	case left.Valid:
		return "kept"
	}
	return "current"
}

func TestTeamEmailsSchemaRefusesRowsItsKeysAndMembershipsDoNotBack(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	a, aKey := teamNamesSchemaKey(t, c)
	b, bKey := teamNamesSchemaKey(t, c)
	outsider, outsiderKey := teamNamesSchemaKey(t, c)
	dbtesting.SeedOrgMemberAs(t, c, org, a, "member")
	dbtesting.SeedOrgMemberAs(t, c, org, b, "admin")
	stale := make([]byte, 32)

	for what, c2 := range map[string]struct {
		sender, recipient       string
		senderKey, recipientKey []byte
		code                    string
	}{
		"a sender key id that is not the sender's key":       {a, b, stale, bKey, "23503"},
		"a recipient key id that is not the recipient's key": {a, b, aKey, stale, "23503"},
		"another person's key id as the sender's":            {a, b, bKey, bKey, "23503"},
		"a recipient who is not a member":                    {a, outsider, aKey, outsiderKey, "23503"},
		"a row to oneself":                                   {b, b, bKey, bKey, "23514"},
	} {
		if err := insertTeamEmailRow(c, org, c2.sender, c2.recipient, c2.senderKey, c2.recipientKey); pqCode(err) != c2.code {
			t.Errorf("%s: %v, want SQLSTATE %s", what, err, c2.code)
		}
	}
	for what, shape := range map[string]struct{ tag, sealed []byte }{
		"a 15-byte tag":  {make([]byte, 15), append([]byte{0x01}, make([]byte, 593)...)},
		"a 593-byte row": {make([]byte, 16), make([]byte, 593)},
	} {
		if _, err := c.DB().Exec(`INSERT INTO team_sealed_emails (organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, email_tag, sealed)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, org, a, b, aKey, bKey, shape.tag, shape.sealed); pqCode(err) != "23514" {
			t.Errorf("%s: %v, want SQLSTATE 23514", what, err)
		}
	}
	if err := insertTeamEmailRow(c, org, a, b, aKey, bKey); err != nil {
		t.Fatalf("a row both keys and the membership back: %v", err)
	}
}

// A role change that leaves the recipient neither owner nor admin deletes the rows sealed for them in that team,
// and nothing else: not the rows they sent, not the rows sealed for them where they are still an admin, not the
// rows of anyone else. A change to another admin role (owner to admin) and a promotion delete nothing; a
// promotion writes nothing either.
func TestTeamEmailsSchemaRoleTriggerDeletesOnlyTheRowsOfARecipientWhoStopsBeingAnAdmin(t *testing.T) {
	c := dbtesting.OpenDB(t)
	tm := newTeamEmailsSchemaTeam(t, c, map[string]string{"owner": "owner", "a": "admin", "b": "admin", "m": "member"})
	other := &teamEmailsSchemaTeam{org: dbtesting.SeedOrg(t, c), ids: tm.ids, keys: tm.keys}
	dbtesting.SeedBuiltinRoles(t, c, other.org)
	for name, role := range map[string]string{"owner": "owner", "a": "admin", "m": "member"} {
		dbtesting.SeedOrgMemberAs(t, c, other.org, tm.ids[name], role)
	}
	for _, r := range [][2]string{{"m", "a"}, {"owner", "a"}, {"b", "a"}, {"a", "owner"}, {"a", "b"}, {"m", "owner"}, {"owner", "b"}} {
		tm.seal(t, c, r[0], r[1])
	}
	other.seal(t, c, "m", "a")

	tm.setRole(t, c, "a", "member")
	for _, w := range []struct {
		team              *teamEmailsSchemaTeam
		sender, recipient string
		want              string
	}{
		{tm, "m", "a", "absent"}, {tm, "owner", "a", "absent"}, {tm, "b", "a", "absent"},
		{tm, "a", "owner", "current"}, {tm, "a", "b", "current"},
		{tm, "m", "owner", "current"}, {tm, "owner", "b", "current"},
		{other, "m", "a", "current"},
	} {
		if got := w.team.emailState(t, c, w.sender, w.recipient); got != w.want {
			t.Errorf("after a's demotion: %s -> %s: %s, want %s", w.sender, w.recipient, got, w.want)
		}
	}

	var before int
	if err := c.DB().QueryRow(`SELECT count(*) FROM team_sealed_emails WHERE organization_id = $1`, tm.org).Scan(&before); err != nil {
		t.Fatal(err)
	}
	tm.setRole(t, c, "owner", "admin") // still a recipient
	tm.setRole(t, c, "m", "admin")     // a promotion
	var after, forM int
	if err := c.DB().QueryRow(`SELECT count(*), count(*) FILTER (WHERE recipient_id = $2) FROM team_sealed_emails WHERE organization_id = $1`,
		tm.org, tm.ids["m"]).Scan(&after, &forM); err != nil {
		t.Fatal(err)
	}
	if after != before || forM != 0 || tm.emailState(t, c, "m", "owner") != "current" {
		t.Errorf("owner to admin and member to admin: %d rows (was %d), %d sealed for the new admin; want no change", after, before, forM)
	}
}

// 264 replaced 260's two membership trigger functions: a departure still stamps the leaver's sent name rows, now
// their sent email rows too, and the rows sealed for them in either table go with the membership; a rejoin
// clears both stamps.
func TestTeamEmailsSchemaMembershipTriggersStampAndClearBothTables(t *testing.T) {
	c := dbtesting.OpenDB(t)
	tm := newTeamEmailsSchemaTeam(t, c, map[string]string{"owner": "owner", "a": "admin"})
	tm.seal(t, c, "a", "owner")
	tm.seal(t, c, "owner", "a")
	if err := insertTeamNamesRow(c, tm.org, tm.ids["a"], tm.ids["owner"], tm.keys["a"], tm.keys["owner"]); err != nil {
		t.Fatal(err)
	}
	if err := insertTeamNamesRow(c, tm.org, tm.ids["owner"], tm.ids["a"], tm.keys["owner"], tm.keys["a"]); err != nil {
		t.Fatal(err)
	}
	names := func(sender, recipient string) string {
		var left sql.NullTime
		err := c.DB().QueryRow(`SELECT sender_left_at FROM team_sealed_names WHERE organization_id = $1 AND sender_id = $2 AND recipient_id = $3`,
			tm.org, tm.ids[sender], tm.ids[recipient]).Scan(&left)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return "absent"
		case err != nil:
			t.Fatalf("name state: %v", err)
		case left.Valid:
			return "kept"
		}
		return "current"
	}

	var adminRole string
	if err := c.DB().QueryRow(`SELECT role_id FROM organization_members WHERE organization_id = $1 AND user_id = $2`, tm.org, tm.ids["a"]).Scan(&adminRole); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, tm.org, tm.ids["a"]); err != nil {
		t.Fatal(err)
	}
	if got := [4]string{tm.emailState(t, c, "a", "owner"), names("a", "owner"), tm.emailState(t, c, "owner", "a"), names("owner", "a")}; got != [4]string{"kept", "kept", "absent", "absent"} {
		t.Errorf("after a left: email a -> owner %s, name a -> owner %s, email owner -> a %s, name owner -> a %s; want kept, kept, absent, absent",
			got[0], got[1], got[2], got[3])
	}
	if _, err := c.DB().Exec(`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at) VALUES ($1, $2, $3, now())`,
		tm.ids["a"], tm.org, adminRole); err != nil {
		t.Fatal(err)
	}
	if tm.emailState(t, c, "a", "owner") != "current" || names("a", "owner") != "current" {
		t.Errorf("after a rejoined: email %s, name %s; want both current", tm.emailState(t, c, "a", "owner"), names("a", "owner"))
	}
}

// Deleting a key row (a reset, an erasure) takes every email row naming that key, sent and received, in every
// team, a row kept after its sender left included.
func TestTeamEmailsSchemaKeyRowDeleteCascadesBothDirectionsInEveryTeam(t *testing.T) {
	c := dbtesting.OpenDB(t)
	tm := newTeamEmailsSchemaTeam(t, c, map[string]string{"a": "admin", "b": "admin", "x": "admin"})
	other := &teamEmailsSchemaTeam{org: dbtesting.SeedOrg(t, c), ids: tm.ids, keys: tm.keys}
	for _, name := range []string{"a", "b", "x"} {
		dbtesting.SeedOrgMemberAs(t, c, other.org, tm.ids[name], "admin")
	}
	tm.seal(t, c, "a", "b")
	tm.seal(t, c, "b", "a")
	other.seal(t, c, "a", "x")
	other.seal(t, c, "x", "a")
	other.seal(t, c, "b", "x")
	if _, err := c.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, other.org, tm.ids["a"]); err != nil {
		t.Fatal(err)
	}
	if other.emailState(t, c, "a", "x") != "kept" {
		t.Fatal("setup: a's row in the team a left is not kept")
	}

	if _, err := c.DB().Exec(`DELETE FROM team_identity_keys WHERE user_id = $1`, tm.ids["a"]); err != nil {
		t.Fatalf("delete a's key row: %v", err)
	}
	var naming, others int
	if err := c.DB().QueryRow(`SELECT count(*) FILTER (WHERE sender_id = $1 OR recipient_id = $1), count(*) FILTER (WHERE sender_id <> $1 AND recipient_id <> $1)
		FROM team_sealed_emails WHERE organization_id IN ($2, $3)`, tm.ids["a"], tm.org, other.org).Scan(&naming, &others); err != nil {
		t.Fatal(err)
	}
	if naming != 0 || others != 1 {
		t.Errorf("after a's key row went: %d rows naming a (want 0), %d others (want b -> x only)", naming, others)
	}
}
