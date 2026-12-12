package daystate

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestPhysicalTablesAreEveryTableTheSchemaCreates pins the registry (tableNames +
// untieredTableNames, enumerated by PhysicalTables) to the tables schema.sql actually creates, in
// both directions, and checks every one of them is keyed by site_id first.
//
// Why both: the orphan-site collector (daystatebuilder/orphans.go) removes a deleted site's rows
// from exactly PhysicalTables(), finding them by the site_id sorting-key prefix. A ds_* table added
// to schema.sql but not to the registry would keep a deleted site's rows forever with every test
// green (the ds_visit / ds_visitor_set tables of pulse-backend#1111 are the case this exists for:
// they hold per-visit rows and are covered the moment they join tableNames). A table whose ORDER BY
// does not start with site_id would make the collector's per-site scan and delete a full rewrite.
//
// Mutations: add a `CREATE TABLE IF NOT EXISTS ds_new (site_id UUID) ENGINE = MergeTree ORDER BY
// site_id` to schema.sql without registering it; drop "ds_dirty" from untieredTableNames; change
// a table's ORDER BY to start with `day`. Each fails here.
func TestPhysicalTablesAreEveryTableTheSchemaCreates(t *testing.T) {
	createRe := regexp.MustCompile(`(?is)^CREATE TABLE IF NOT EXISTS\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	orderRe := regexp.MustCompile(`(?is)\bORDER BY\s+\(?\s*([A-Za-z_][A-Za-z0-9_]*)`)

	created := map[string]bool{}
	for _, stmt := range splitSQLStatements(Schema()) {
		m := createRe.FindStringSubmatch(stmt)
		if m == nil {
			if strings.Contains(strings.ToUpper(stmt), "CREATE TABLE") {
				t.Fatalf("schema.sql statement %q creates a table this test cannot parse; extend the test", firstLine(stmt))
			}
			continue
		}
		name := m[1]
		created[name] = true
		o := orderRe.FindStringSubmatch(stmt)
		if o == nil || o[1] != "site_id" {
			t.Errorf("%s: ORDER BY must start with site_id (the orphan collector finds and deletes a site by that prefix), got %v", name, o)
		}
	}
	if len(created) == 0 {
		t.Fatal("parsed no CREATE TABLE from schema.sql")
	}

	registered := map[string]bool{}
	for _, n := range PhysicalTables() {
		if registered[n] {
			t.Errorf("PhysicalTables lists %s twice", n)
		}
		registered[n] = true
	}

	var missing, extra []string
	for n := range created {
		if !registered[n] {
			missing = append(missing, n)
		}
	}
	for n := range registered {
		if !created[n] {
			extra = append(extra, n)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("schema.sql creates %v, which PhysicalTables does not list: add it to tableNames (tiered) or untieredTableNames, or a deleted site's rows stay in it forever", missing)
	}
	if len(extra) > 0 {
		t.Errorf("PhysicalTables lists %v, which schema.sql does not create", extra)
	}
}
