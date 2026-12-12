package main

import (
	"path/filepath"
	"sort"
)

// migrationFile is one migration to run: its path on disk and the name schema_migrations records it under.
type migrationFile struct{ path, name string }

// migrationFiles lists the migrations under root in the order they run: the shared ones (root/*.sql, recorded by
// their file name, as always), then the edition's own folders (editionMigrationDirs: the Community Edition's
// root/community/*.sql, recorded as "community/<file>"). Each group runs in name order. Subfolders other than the
// edition's (manual/, rollback/) are never read.
//
// 🔴 CLOUD NEVER READS migrations/community/. Its people live in Ciphera ID; the Community Edition's accounts tables
// would be empty tables in Cloud's database that nothing reads (an internal note
// plan.md, §13). The folder runs after the shared migrations because the Community Edition's tables may refer to
// shared ones, never the other way round.
func migrationFiles(root string) ([]migrationFile, error) {
	var out []migrationFile
	add := func(pattern, prefix string) error {
		paths, err := filepath.Glob(pattern)
		if err != nil {
			return err
		}
		sort.Strings(paths)
		for _, p := range paths {
			out = append(out, migrationFile{path: p, name: prefix + filepath.Base(p)})
		}
		return nil
	}
	if err := add(filepath.Join(root, "*.sql"), ""); err != nil {
		return nil, err
	}
	for _, dir := range editionMigrationDirs() {
		if err := add(filepath.Join(root, dir, "*.sql"), dir+"/"); err != nil {
			return nil, err
		}
	}
	return out, nil
}
