package analytics

import (
	"context"
	"testing"
)

func TestSurfaceFrom_Untagged(t *testing.T) {
	if surface, ok := SurfaceFrom(context.Background()); ok || surface != "" {
		t.Fatalf("untagged ctx: got (%q, %v), want (\"\", false)", surface, ok)
	}
}

func TestWithSurface_RoundTrip(t *testing.T) {
	ctx := WithSurface(context.Background(), "a4_stats")
	surface, ok := SurfaceFrom(ctx)
	if !ok || surface != "a4_stats" {
		t.Fatalf("got (%q, %v), want (\"a4_stats\", true)", surface, ok)
	}
}

func TestWithSurface_EmptyStringIsNotATag(t *testing.T) {
	// Tagging with the empty string must read identically to never having tagged at all — see
	// SurfaceFrom's own doc comment on why "" is never a valid surface name.
	ctx := WithSurface(context.Background(), "")
	if surface, ok := SurfaceFrom(ctx); ok || surface != "" {
		t.Fatalf("empty-string tag: got (%q, %v), want (\"\", false)", surface, ok)
	}
}

func TestWithSurface_DoesNotLeakAcrossSiblingContexts(t *testing.T) {
	base := context.Background()
	tagged := WithSurface(base, "a5_peak_hours")
	// base itself must remain untagged — WithSurface returns a NEW ctx, never mutates its
	// parent, exactly like every other context.WithValue-based tag in this codebase.
	if surface, ok := SurfaceFrom(base); ok || surface != "" {
		t.Fatalf("parent ctx was mutated: got (%q, %v)", surface, ok)
	}
	if surface, ok := SurfaceFrom(tagged); !ok || surface != "a5_peak_hours" {
		t.Fatalf("tagged ctx: got (%q, %v), want (\"a5_peak_hours\", true)", surface, ok)
	}
}

func TestIsFallback_UnmarkedIsFalse(t *testing.T) {
	if IsFallback(context.Background()) {
		t.Fatal("unmarked ctx reported IsFallback() == true")
	}
}

func TestMarkFallback_RoundTrip(t *testing.T) {
	ctx := MarkFallback(context.Background())
	if !IsFallback(ctx) {
		t.Fatal("marked ctx reported IsFallback() == false")
	}
}

func TestMarkFallback_SurvivesAlongsideSurfaceTag(t *testing.T) {
	// The real call shape: a surface-tagged ctx gets marked as a fallback once ClickHouse has
	// already failed once for it — both tags must read back correctly from the SAME ctx.
	ctx := WithSurface(context.Background(), "a4_stats")
	ctx = MarkFallback(ctx)
	if surface, ok := SurfaceFrom(ctx); !ok || surface != "a4_stats" {
		t.Fatalf("surface tag lost after MarkFallback: got (%q, %v)", surface, ok)
	}
	if !IsFallback(ctx) {
		t.Fatal("fallback tag lost")
	}
}

func TestMarkFallback_DoesNotLeakToParent(t *testing.T) {
	base := WithSurface(context.Background(), "a4_stats")
	_ = MarkFallback(base)
	if IsFallback(base) {
		t.Fatal("MarkFallback mutated its parent ctx")
	}
}
