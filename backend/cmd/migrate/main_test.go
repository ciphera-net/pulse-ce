package main

import "testing"

// The owner role is derived from the database name; the statement quotes it, so a database
// name with a capital or a hyphen cannot change what is set.
func TestSetRoleStatement(t *testing.T) {
	for role, want := range map[string]string{
		"pulse_owner":         `SET ROLE "pulse_owner"`,
		"pulse_staging_owner": `SET ROLE "pulse_staging_owner"`,
		`odd"name_owner`:      `SET ROLE "odd""name_owner"`,
	} {
		if got := setRoleStmt(role); got != want {
			t.Fatalf("setRoleStmt(%q) = %q, want %q", role, got, want)
		}
	}
}
