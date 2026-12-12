//go:build !community

package main

// editionMigrationDirs: Cloud runs the shared migrations only.
func editionMigrationDirs() []string { return nil }
