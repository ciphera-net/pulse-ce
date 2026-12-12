package main

import (
	"database/sql"
	"log/slog"
	"os"
	"strings"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/lib/pq"
)

// ownerRoleSQL derives the stable owner role from the database the DSN names, with no
// special cases (the convention Iris's migrator uses):
//
//	pulse          -> pulse_owner          production
//	pulse_staging  -> pulse_staging_owner  staging: NEVER pulse_owner. A hard-coded
//	                                       pulse_owner made the staging login a member of
//	                                       the production owner role.
//	pulse_test     -> pulse_test_owner     CI: absent, so migrations run as the connection role
//
// The role only exists where the out-of-band ownership bootstrap has run; elsewhere
// migrations run as the connection role.
const ownerRoleSQL = `SELECT current_database() || '_owner',
       EXISTS (SELECT 1 FROM pg_roles WHERE rolname = current_database() || '_owner')`

// setRoleStmt is the statement that makes DDL land owned by the stable role.
func setRoleStmt(role string) string { return "SET ROLE " + pq.QuoteIdentifier(role) }

func main() {
	// * Load configuration
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	// * Configure structured logging
	logLevel := slog.LevelInfo
	if cfg.Env == "development" {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})))

	// * Connect to database using the migration DSN (falls back to DATABASE_URL)
	db, err := sql.Open("postgres", cfg.MigrateDatabaseURL)
	if err != nil {
		slog.Error("failed to connect to database", "error", err)
		os.Exit(1)
	}
	defer db.Close()

	// * Pin to a single connection: SET ROLE is connection-scoped, so all
	// * migration statements must reuse the one connection that assumed the role.
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		slog.Error("failed to ping database", "error", err)
		os.Exit(1)
	}

	// * Assume <database>_owner so all DDL objects are owned by the stable role,
	// * but only where that role exists. Fresh/CI/dev databases migrate as the
	// * connection role; we surface that with a WARN rather than failing.
	var ownerRole string
	var ownerExists bool
	if err := db.QueryRow(ownerRoleSQL).Scan(&ownerRole, &ownerExists); err != nil {
		slog.Error("failed to resolve the owner role", "error", err)
		os.Exit(1)
	}
	if ownerExists {
		if _, err := db.Exec(setRoleStmt(ownerRole)); err != nil {
			slog.Error("failed to set role for migrations", "role", ownerRole, "error", err)
			os.Exit(1)
		}
		slog.Info("running migrations as the owner role", "role", ownerRole)
	} else {
		slog.Warn("owner role not found; running migrations as the connection role (expected in fresh/CI/dev databases)", "role", ownerRole)
	}

	// * Create migrations tracking table if it doesn't exist
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			filename VARCHAR(255) PRIMARY KEY,
			applied_at TIMESTAMPTZ DEFAULT NOW()
		)
	`); err != nil {
		slog.Error("failed to create migrations table", "error", err)
		os.Exit(1)
	}

	// * Get list of already applied migrations
	appliedMigrations := make(map[string]bool)
	rows, err := db.Query("SELECT filename FROM schema_migrations")
	if err != nil {
		slog.Error("failed to query applied migrations", "error", err)
		os.Exit(1)
	}
	defer rows.Close()

	for rows.Next() {
		var filename string
		if err := rows.Scan(&filename); err != nil {
			slog.Error("failed to scan migration row", "error", err)
			os.Exit(1)
		}
		appliedMigrations[filename] = true
	}

	// * The migrations this edition runs, in order (files.go): the shared ones, then the edition's own.
	files, err := migrationFiles("migrations")
	if err != nil {
		slog.Error("failed to list migrations", "error", err)
		os.Exit(1)
	}

	// * Apply only unapplied migrations
	for _, file := range files {
		filename := file.name

		// * Skip if already applied
		if appliedMigrations[filename] {
			slog.Debug("skipping already applied migration", "migration", filename)
			continue
		}

		slog.Info("applying migration", "migration", filename)
		content, err := os.ReadFile(file.path)
		if err != nil {
			slog.Error("failed to read migration file", "file", file.path, "error", err)
			os.Exit(1)
		}

		// * Execute migration within a transaction
		tx, err := db.Begin()
		if err != nil {
			slog.Error("failed to begin transaction", "migration", filename, "error", err)
			os.Exit(1)
		}

		// * Execute the migration
		if _, err := tx.Exec(string(content)); err != nil {
			tx.Rollback()
			slog.Error("failed to apply migration", "migration", filename, "error", err)
			os.Exit(1)
		}

		// * Record migration as applied (use ON CONFLICT in case it was already recorded)
		if _, err := tx.Exec("INSERT INTO schema_migrations (filename) VALUES ($1) ON CONFLICT (filename) DO NOTHING", filename); err != nil {
			tx.Rollback()
			slog.Error("failed to record migration", "migration", filename, "error", err)
			os.Exit(1)
		}

		if err := tx.Commit(); err != nil {
			// * If commit fails due to duplicate key, the migration was already applied
			if strings.Contains(err.Error(), "duplicate key") {
				slog.Info("migration was already applied", "migration", filename)
				continue
			}
			slog.Error("failed to commit migration", "migration", filename, "error", err)
			os.Exit(1)
		}
	}

	slog.Info("migrations applied successfully")
}
