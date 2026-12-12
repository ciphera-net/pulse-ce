package api

import "github.com/ciphera/pulse-backend/internal/ingestnorm"

// * formatReferrer and androidAppPackageToDomain live in internal/ingestnorm since PULSE-107, where
// * the analytics-import upload pipeline shares them; these names keep ingest's call sites and their
// * tests reading as they always have.

// formatReferrer normalizes a utm_source-style token to a display label (ingestnorm.FormatReferrer).
func formatReferrer(source string) string { return ingestnorm.FormatReferrer(source) }

// androidAppPackageToDomain converts an android-app:// package to its web domain
// (ingestnorm.AndroidAppPackageToDomain).
func androidAppPackageToDomain(host string) string { return ingestnorm.AndroidAppPackageToDomain(host) }
