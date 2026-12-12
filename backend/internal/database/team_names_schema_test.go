package database_test

import (
	"crypto/rand"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// What migration 260 guarantees on its own, whatever code writes the rows (design §6.1): a row names the
// CURRENT key of both its people, its recipient is a member, it joins two different people, a key id is
// the SHA-256 of its key, and deleting a key row takes every row naming it in both directions. The routes'
// own checks are tested in internal/api; these hold even past them (a reset racing a write, a bad restore).
// DB-backed; selected by ci/selectors/test/integration/internal/database/team-names.txt.

func teamNamesSchemaKey(t *testing.T, c *database.Client) (string, []byte) {
	t.Helper()
	id := uuid.NewString()
	pub := make([]byte, 65)
	if _, err := rand.Read(pub); err != nil {
		t.Fatal(err)
	}
	pub[0] = 0x04
	var keyID []byte
	if err := c.DB().QueryRow(`INSERT INTO team_identity_keys (user_id, public_key, key_id, sealed_private_key)
		VALUES ($1, $2, sha256($2), $3) RETURNING key_id`, id, pub, append([]byte{0x01}, make([]byte, 218)...)).Scan(&keyID); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM team_identity_keys WHERE user_id = $1`, id) })
	return id, keyID
}

func insertTeamNamesRow(c *database.Client, org, sender, recipient string, senderKey, recipientKey []byte) error {
	_, err := c.DB().Exec(`INSERT INTO team_sealed_names
		(organization_id, sender_id, recipient_id, sender_key_id, recipient_key_id, name_tag, sealed)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		org, sender, recipient, senderKey, recipientKey, make([]byte, 16), append([]byte{0x01}, make([]byte, 593)...))
	return err
}

func pqCode(err error) string {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return string(pqErr.Code)
	}
	return ""
}

func TestTeamNamesSchemaRefusesRowsItsKeysAndMembershipsDoNotBack(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	a, aKey := teamNamesSchemaKey(t, c)
	b, bKey := teamNamesSchemaKey(t, c)
	outsider, outsiderKey := teamNamesSchemaKey(t, c)
	dbtesting.SeedOrgMemberAs(t, c, org, a, "member")
	dbtesting.SeedOrgMemberAs(t, c, org, b, "member")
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
		"a row to oneself":                                   {a, a, aKey, aKey, "23514"},
	} {
		if err := insertTeamNamesRow(c, org, c2.sender, c2.recipient, c2.senderKey, c2.recipientKey); pqCode(err) != c2.code {
			t.Errorf("%s: %v, want SQLSTATE %s", what, err, c2.code)
		}
	}
	if err := insertTeamNamesRow(c, org, a, b, aKey, bKey); err != nil {
		t.Fatalf("a row both keys and the membership back: %v", err)
	}
	if _, err := c.DB().Exec(`INSERT INTO team_identity_keys (user_id, public_key, key_id, sealed_private_key) VALUES ($1, $2, $3, $4)`,
		uuid.NewString(), append([]byte{0x04}, make([]byte, 64)...), stale, append([]byte{0x01}, make([]byte, 218)...)); pqCode(err) != "23514" {
		t.Errorf("a key id that is not SHA-256 of its key: %v, want SQLSTATE 23514", err)
	}
}

// Deleting a key row (a reset, an erasure) takes every row naming that key, sent and received, in every
// team, a row kept after its sender left included.
func TestTeamNamesSchemaKeyRowDeleteCascadesBothDirectionsInEveryTeam(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org1, org2 := dbtesting.SeedOrg(t, c), dbtesting.SeedOrg(t, c)
	a, aKey := teamNamesSchemaKey(t, c)
	b, bKey := teamNamesSchemaKey(t, c)
	x, xKey := teamNamesSchemaKey(t, c)
	for _, org := range []string{org1, org2} {
		for _, id := range []string{a, b, x} {
			dbtesting.SeedOrgMemberAs(t, c, org, id, "member")
		}
	}
	for _, r := range []struct {
		org, sender, recipient string
		sk, rk                 []byte
	}{
		{org1, a, b, aKey, bKey}, {org1, b, a, bKey, aKey}, {org2, a, x, aKey, xKey}, {org2, x, a, xKey, aKey}, {org2, b, x, bKey, xKey},
	} {
		if err := insertTeamNamesRow(c, r.org, r.sender, r.recipient, r.sk, r.rk); err != nil {
			t.Fatalf("seed row: %v", err)
		}
	}
	if _, err := c.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1 AND user_id = $2`, org2, a); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := c.DB().QueryRow(`SELECT count(*) FROM team_sealed_names WHERE organization_id = $1 AND sender_id = $2 AND sender_left_at IS NOT NULL`, org2, a).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("setup: a's row in the team a left is not kept (%d, %v)", kept, err)
	}

	if _, err := c.DB().Exec(`DELETE FROM team_identity_keys WHERE user_id = $1`, a); err != nil {
		t.Fatalf("delete a's key row: %v", err)
	}
	var naming, others int
	if err := c.DB().QueryRow(`SELECT count(*) FILTER (WHERE sender_id = $1 OR recipient_id = $1), count(*) FILTER (WHERE sender_id <> $1 AND recipient_id <> $1)
		FROM team_sealed_names WHERE organization_id IN ($2, $3)`, a, org1, org2).Scan(&naming, &others); err != nil {
		t.Fatal(err)
	}
	if naming != 0 || others != 1 {
		t.Errorf("after a's key row went: %d rows naming a (want 0), %d others (want b -> x only)", naming, others)
	}
}
