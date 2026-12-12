//go:build community

package main

// editionMigrationDirs: the Community Edition also runs its own (migrations/community/: its accounts).
func editionMigrationDirs() []string { return []string{"community"} }
