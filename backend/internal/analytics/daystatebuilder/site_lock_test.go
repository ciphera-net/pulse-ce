package daystatebuilder_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestEveryLoopBuildRunsUnderTheSiteEventsLock reads the package's source: the only call of
// Builder.BuildChunk is inside Loop.buildChunk, and buildChunk takes the site's events lock in shared
// mode. A build that bypassed it could write pre-reset state after a site reset deleted the pointers
// (Phase 4 §4A.13).
//
// MUTATION CHECK (11-10-2026): calling l.Builder.BuildChunk directly in sweepOnce, or in the
// collector's re-home, fails this test.
func TestEveryLoopBuildRunsUnderTheSiteEventsLock(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	calls, locked := 0, false
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "BuildChunk":
					calls++
					if fn.Name.Name != "buildChunk" {
						t.Errorf("%s: %s calls BuildChunk directly; every build goes through Loop.buildChunk (the site's events lock)", f, fn.Name.Name)
					}
				case "WithSiteEventsLockShared":
					if fn.Name.Name == "buildChunk" {
						locked = true
					}
				}
				return true
			})
		}
	}
	if calls == 0 {
		t.Fatal("no BuildChunk call found: the scan is not looking where it thinks it is")
	}
	if !locked {
		t.Error("Loop.buildChunk does not take the site's events lock (database.WithSiteEventsLockShared)")
	}
}

// A build waits while the site's events lock is held exclusively (a site reset, a rewrite window, a
// delete), gives up past its bound without writing anything, and builds once the lock is free.
//
// MUTATION CHECK (11-10-2026): Loop.buildChunk calling BuildChunk without the lock writes the day's
// state while the lock is held and fails the first step.
func TestBuildWaitsForAnExclusiveHolderOfTheSiteEventsLock(t *testing.T) {
	pg := pgTestDB(t)
	ch := chIntegrationDB(t)
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := uuid.New().String()
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	seedPageviews(t, ch, site, today, 3)
	t.Cleanup(func() {
		for _, table := range daystate.PhysicalTables() {
			_, _ = ch.ExecContext(context.Background(), `ALTER TABLE `+table+` DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, chdriver.Named("s", site))
		}
	})
	loop := &daystatebuilder.Loop{CH: ch, PG: pg, Builder: daystate.NewBuilder(ch), Cfg: &daystatebuilder.Config{},
		PreCutWatermark: precut.Watermark}
	in := daystate.BuildChunkInput{SiteID: site, TZ: "UTC", Loc: time.UTC, Days: []time.Time{today}, Tier: daystate.Settling,
		BuiltLSN: 1, BuiltCommitTime: now}
	meta := func() uint64 {
		t.Helper()
		var n uint64
		if err := ch.QueryRowContext(ctx, `SELECT count() FROM ds_meta_settling WHERE site_id = {s:UUID}`, chdriver.Named("s", site)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	held, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- c.WithSiteEventsLock(ctx, site, 0, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	restore := daystatebuilder.SetSiteEventsLockWait(300 * time.Millisecond)
	_, err := loop.BuildChunkLocked(ctx, in)
	restore()
	if !errors.Is(err, database.ErrSiteEventsBusy) {
		t.Fatalf("a build while the lock is held exclusively = %v, want ErrSiteEventsBusy", err)
	}
	if n := meta(); n != 0 {
		t.Fatalf("the build wrote %d state pointer(s) while the lock was held", n)
	}
	close(release)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	if _, err := loop.BuildChunkLocked(ctx, in); err != nil {
		t.Fatalf("the build after the lock was released: %v", err)
	}
	if n := meta(); n != 1 {
		t.Errorf("%d state pointers after the build, want 1", n)
	}
	// Shared holders never wait for each other: a build inside another shared hold of the same site.
	if err := database.WithSiteEventsLockShared(ctx, pg, site, time.Second, func(ctx context.Context) error {
		_, err := loop.BuildChunkLocked(ctx, in)
		return err
	}); err != nil {
		t.Errorf("a build beside another shared holder: %v", err)
	}
}
