package sourceid

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The ids are stored in data_imports.source and served as `imported.source`: a rename would orphan
// every existing import of that source and change a served value.
func TestSourceIDsAreStable(t *testing.T) {
	want := []string{"ga4", "plausible", "umami", "fathom", "simple_analytics", "matomo"}
	got := All()
	if len(got) != len(want) {
		t.Fatalf("All() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("All()[%d] = %q, want %q", i, got[i], want[i])
		}
		if !Known(want[i]) {
			t.Errorf("Known(%q) = false", want[i])
		}
	}
	for _, bad := range []string{"", "GA4", "google", "simple-analytics"} {
		if Known(bad) {
			t.Errorf("Known(%q) = true, want false", bad)
		}
	}
	got[0] = "mutated"
	if All()[0] != GA4 {
		t.Errorf("All() returned a shared slice: an importer changed the list")
	}
}

// spellings is every way a source is written in prose: its id and its product name. One entry per
// id in All — TestTheVendoredPublicContractNamesNoSource fails on a source with none, so adding an
// adapter extends the guard.
var spellings = map[string][]string{
	GA4:             {"ga4", "google analytics"},
	Plausible:       {"plausible"},
	Umami:           {"umami"},
	Fathom:          {"fathom"},
	SimpleAnalytics: {"simple_analytics", "simple analytics", "simple-analytics", "simpleanalytics"},
	Matomo:          {"matomo"},
}

// sourceNamePattern matches any spelling, case-insensitively, as a whole word.
func sourceNamePattern(t *testing.T) *regexp.Regexp {
	t.Helper()
	var alts []string
	for _, id := range All() {
		words, ok := spellings[id]
		if !ok {
			t.Fatalf("source %q has no spellings: add it to spellings so the public-contract guard covers it", id)
		}
		for _, w := range words {
			alts = append(alts, regexp.QuoteMeta(w))
		}
	}
	return regexp.MustCompile(`(?i)\b(` + strings.Join(alts, "|") + `)\b`)
}

// TestTheVendoredPublicContractNamesNoSource is design §3.5a gate 6 (M4-j) as a test rather than a
// grep someone has to remember: the PUBLIC pulse-api-go module, as vendored here, names no source
// tool. Its type comments describe `source` as an opaque id, and the id list lives only in this
// private package. It runs here, not in pulse-api-go, because a guard there would have to spell
// the names out in the public repo it guards.
//
// It reads the vendored copy, so it catches a name the day a pulse-api-go bump is vendored — before
// the bump merges — though not in pulse-api-go's own PRs, commit messages or test files, which are
// not vendored. The English word "plausible" is caught too, on purpose: next to imported history
// it reads as the name, so reword it.
//
// MUTATION CHECK: add "// e.g. ga4" to vendor/.../publicv1/imported.go and this goes red.
func TestTheVendoredPublicContractNamesNoSource(t *testing.T) {
	re := sourceNamePattern(t)
	for _, probe := range []string{"a GA4 property", "from Plausible.", "SIMPLE_ANALYTICS", "Google Analytics 4"} {
		if !re.MatchString(probe) {
			t.Fatalf("the pattern misses %q: the guard below could not fail", probe)
		}
	}

	root := filepath.Join("..", "..", "..", "vendor", "github.com", "ciphera-net", "pulse-api-go")
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		for i, line := range strings.Split(string(b), "\n") {
			if m := re.FindString(line); m != "" {
				t.Errorf("%s:%d names a source tool (%q) in the public contract: %s", path, i+1, m, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if scanned == 0 {
		t.Fatalf("no files under %s: the vendored module moved, and this guard is checking nothing", root)
	}
}

// Every source has exactly one kind, and only an upload kind may be enabled for upload.
func TestEverySourceHasAKind(t *testing.T) {
	want := map[string]string{
		GA4: KindOAuth, Matomo: KindAPIKey, Plausible: KindUploadAggregate, Fathom: KindUploadAggregate,
		Umami: KindUploadRaw, SimpleAnalytics: KindUploadRaw,
	}
	for _, id := range All() {
		got, ok := KindOf(id)
		if !ok || got != want[id] {
			t.Errorf("KindOf(%q) = %q, %v; want %q", id, got, ok, want[id])
		}
		if UploadEnabled(id) && !IsUploadKind(got) {
			t.Errorf("%q is enabled for upload but its kind %q is not an upload kind", id, got)
		}
	}
	if _, ok := KindOf("fake"); ok {
		t.Error("an unknown source must have no kind")
	}
	if !UploadEnabled(Plausible) {
		t.Error("M2 enables Plausible, its reference consumer (M2-o)")
	}
	if !UploadEnabled(SimpleAnalytics) {
		t.Error("M9 enables Simple Analytics, once its vocabulary shipped (design §3.12m9)")
	}
	if !UploadEnabled(Umami) {
		t.Error("M8 enables Umami, once its parser and vocabulary shipped")
	}
	for _, id := range []string{GA4, Matomo, Fathom} {
		if UploadEnabled(id) {
			t.Errorf("%q is enabled for upload before its milestone shipped its parser and vocabulary", id)
		}
	}
	for _, k := range []string{KindOAuth, KindAPIKey} {
		if IsUploadKind(k) {
			t.Errorf("%q is a pull kind", k)
		}
	}
}

// Migration 197 backfills data_imports.kind with a CASE over the source ids. It must say exactly what
// KindOf says, or an import that existed before the migration would be stepped (or not) against its
// source's kind.
func TestTheMigrationBackfillsEveryKindLikeKindOf(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "197_data_imports_kind.sql"))
	if err != nil {
		t.Fatalf("read migration 197: %v", err)
	}
	pairs := regexp.MustCompile(`WHEN '([a-z0-9_]+)'\s+THEN '([a-z_]+)'`).FindAllStringSubmatch(string(b), -1)
	seen := map[string]bool{}
	for _, p := range pairs {
		want, ok := KindOf(p[1])
		if !ok || want != p[2] {
			t.Errorf("migration 197 maps %q to %q; KindOf says %q (known=%v)", p[1], p[2], want, ok)
		}
		seen[p[1]] = true
	}
	for _, id := range All() {
		if !seen[id] {
			t.Errorf("migration 197's backfill does not map %q", id)
		}
	}
	if !strings.Contains(string(b), "'oauth', 'api_key', 'upload_aggregate', 'upload_raw'") {
		t.Error("migration 197's CHECK no longer lists the four kinds")
	}
}
