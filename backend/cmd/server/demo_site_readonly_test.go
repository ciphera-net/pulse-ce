//go:build !community

package main

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/ga4"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/matomo"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// The demo site's write fence on the protected group (api.DemoSiteReadOnly; design
// an internal note §5b E8). main() cannot run without Postgres and ClickHouse,
// so these tests read main.go's source, the convention of routes_permission_guard_test.go:
//
//   - TestDemoSiteFenceIsInstalledBeforeAnyRouteOfTheProtectedGroup pins WHERE the fence is installed: gin gives a
//     group's middleware only to the routes registered after the Use call, so a fence installed late, or not at all,
//     protects nothing while every other test stays green;
//   - TestDemoSiteFenceCoversEveryWriteRouteOfTheProtectedGroup REPLAYS the real route set through the real
//     middleware: every write route main.go registers on `protected`, and every route MountDataImportSurface and
//     RegisterStatsRoutes register on it. A write route added later is covered by the replay or fails it.

const (
	demoReadOnlyDemoSite     = "5e2c1a3b-0d4f-4e6a-9b7c-8d1e2f3a4b50"
	demoReadOnlyOrdinarySite = "6f3d2b4c-1e5a-4f7b-8c9d-9e2f3a4b5c61"
	demoReadOnlyOtherParam   = "7a4e3c5d-2f6b-4a8c-9dae-af3a4b5c6d72"
	demoReadOnlyAPIPrefix    = "/api/v1"
	demoReadOnlySitePath     = demoReadOnlyAPIPrefix + "/sites/:id"
)

// demoReadOnlyOutOfScope are the write routes on `protected` that name no site, so nothing in them can be the demo
// site and the fence leaves them alone. A NEW write route outside /sites/:id fails the replay until it is listed here
// with the reason, because that is a decision someone must take on purpose.
var demoReadOnlyOutOfScope = map[string]string{
	"POST " + demoReadOnlyAPIPrefix + "/sites":        "creating a site names no site yet",
	"POST " + demoReadOnlyAPIPrefix + "/sites/lookup": "looks at a typed address before a site is added: it names no site, writes to none, and reads only who holds that address",
	"POST " + demoReadOnlyAPIPrefix + "/sites/lookup/picture": "reads the picture a look's ticket names (a POST to keep the ticket out of logs): it names no site, " +
		"writes nothing, and opens only what the asker's own look made",
	"POST " + demoReadOnlyAPIPrefix + "/whats-new/seen":  "writes the signed-in person's own What's new seen set (user_preferences), never a site",
	"DELETE " + demoReadOnlyAPIPrefix + "/barry/history": "deletes the signed-in person's own questions to Barry (barry_turns), never a site",
}

// demoReadOnlyWriteMethods are the methods the fence refuses on the demo site.
var demoReadOnlyWriteMethods = map[string]bool{
	http.MethodPost: true, http.MethodPut: true, http.MethodPatch: true, http.MethodDelete: true,
}

type demoReadOnlyCall struct {
	name  string // the method called on protected, or the function protected is handed to
	pos   token.Pos
	paths []string // the route paths a method call registers (a loop over the performance prefixes gives several)
	arg   ast.Expr // the first argument of a Use, to know which middleware it installs
}

// demoReadOnlyScan is what main.go does with the protected group.
type demoReadOnlyScan struct {
	fset       *token.FileSet
	uses       []demoReadOnlyCall // protected.Use(...)
	routes     []demoReadOnlyCall // protected.GET/POST/PUT/PATCH/DELETE(...)
	mounts     []demoReadOnlyCall // f(protected, ...): a function that registers routes on the group
	unreadable []string           // anything the replay cannot follow, each with its position
	statsPaths []string           // the paths of every api.StatsRoute(...) in main.go

	// registry is what main.go hands dataimport.NewRegistry, each adapter as exprString reads it, and registryCalls how
	// many such calls there are: the pull adapters decide which data-import routes MountDataImportSurface registers.
	registry      []string
	registryCalls int
}

var demoReadOnlyKnownMethods = map[string]bool{
	"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true,
}

// demoReadOnlyPaths reads the path argument of a route registration: a string literal, or `prefix+"/suffix"` inside the
// `for _, prefix := range api.PerformanceRoutePrefixes` loop, which it expands over the real prefixes.
func demoReadOnlyPaths(arg ast.Expr, stack []ast.Node) ([]string, bool) {
	switch a := arg.(type) {
	case *ast.BasicLit:
		p, err := strconv.Unquote(a.Value)
		return []string{p}, a.Kind == token.STRING && err == nil
	case *ast.BinaryExpr:
		id, okX := a.X.(*ast.Ident)
		lit, okY := a.Y.(*ast.BasicLit)
		if a.Op != token.ADD || !okX || !okY || lit.Kind != token.STRING {
			return nil, false
		}
		suffix, err := strconv.Unquote(lit.Value)
		if err != nil {
			return nil, false
		}
		for i := len(stack) - 1; i >= 0; i-- {
			rs, ok := stack[i].(*ast.RangeStmt)
			if !ok {
				continue
			}
			if v, ok := rs.Value.(*ast.Ident); ok && v.Name == id.Name && exprString(rs.X) == "api.PerformanceRoutePrefixes" {
				var out []string
				for _, prefix := range api.PerformanceRoutePrefixes {
					out = append(out, prefix+suffix)
				}
				return out, true
			}
		}
	}
	return nil, false
}

func demoReadOnlyScanMain(t *testing.T) *demoReadOnlyScan {
	t.Helper()
	fset := token.NewFileSet()
	scan := &demoReadOnlyScan{fset: fset}
	idents, understood := 0, 0
	// * main.go registers the group's routes, and hands it to paid.go's mount methods for the paid features (Community
	// * Edition plan, §15): both files are read, and a paid method's `protected` parameter counts as a declaration.
	for _, name := range []string{"main.go", "paid.go"} {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if name == "paid.go" {
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Type.Params != nil {
					for _, field := range fd.Type.Params.List {
						for _, n := range field.Names {
							if n.Name == "protected" {
								understood++
							}
						}
					}
				}
			}
		}
		demoReadOnlyScanFile(f, fset, scan, &idents, &understood)
	}
	// * `protected := v1.Group("")` is the one other mention. Anything beyond it (an alias, a slice of groups, a
	// * closure parameter) is a way to register routes the replay cannot see.
	if idents != understood+1 {
		scan.unreadable = append(scan.unreadable, "`protected` is used in a form other than a method call, a declaration, or an argument: "+
			strconv.Itoa(idents-understood-1)+" more mention(s) than the replay understands")
	}
	return scan
}

// demoReadOnlyScanFile reads one file's registrations on the protected group into scan (demoReadOnlyScanMain).
func demoReadOnlyScanFile(f *ast.File, fset *token.FileSet, scan *demoReadOnlyScan, idents, understood *int) {
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		switch x := n.(type) {
		case *ast.Ident:
			if x.Name == "protected" {
				*idents++
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "protected" {
					*understood++
					call := demoReadOnlyCall{name: sel.Sel.Name, pos: x.Pos()}
					switch {
					case sel.Sel.Name == "Use":
						if len(x.Args) > 0 {
							call.arg = x.Args[0]
						}
						scan.uses = append(scan.uses, call)
					case demoReadOnlyKnownMethods[sel.Sel.Name] && len(x.Args) > 0:
						paths, ok := demoReadOnlyPaths(x.Args[0], stack)
						if !ok {
							scan.unreadable = append(scan.unreadable, fset.Position(x.Pos()).String()+": the path of protected."+sel.Sel.Name+" is not a string literal or the performance prefix loop")
							break
						}
						call.paths = paths
						scan.routes = append(scan.routes, call)
					default:
						scan.unreadable = append(scan.unreadable, fset.Position(x.Pos()).String()+": protected."+sel.Sel.Name+" registers routes the replay does not know how to read")
					}
				}
			}
			for _, a := range x.Args {
				if id, ok := a.(*ast.Ident); ok && id.Name == "protected" {
					*understood++
					scan.mounts = append(scan.mounts, demoReadOnlyCall{name: exprString(x.Fun), pos: x.Pos()})
				}
			}
			if exprString(x.Fun) == "api.StatsRoute" && len(x.Args) > 0 {
				if lit, ok := x.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if p, err := strconv.Unquote(lit.Value); err == nil {
						scan.statsPaths = append(scan.statsPaths, p)
					}
				}
			}
			if exprString(x.Fun) == "dataimport.NewRegistry" {
				scan.registryCalls++
				scan.registry = nil
				for _, a := range x.Args {
					scan.registry = append(scan.registry, exprString(a))
				}
			}
		}
		return true
	})
}

// TestDemoSiteFenceIsInstalledBeforeAnyRouteOfTheProtectedGroup: protected.Use(api.DemoSiteReadOnly(db)) exists
// once, after the auth/CSRF/content-type chain (protected.Use(api.RequireJSONContentType()) is the last of it), before
// the first route or mount registered on the group (so before MountDataImportSurface(protected, ...) and
// RegisterStatsRoutes(protected, ...)), and the path the fence matches is where the group is mounted.
//
// Mutation checks: delete the Use line, or move it below the first protected route or MountDataImportSurface, and this
// fails naming it.
func TestDemoSiteFenceIsInstalledBeforeAnyRouteOfTheProtectedGroup(t *testing.T) {
	scan := demoReadOnlyScanMain(t)
	pos := func(p token.Pos) string { return scan.fset.Position(p).String() }

	var fence, jsonType []demoReadOnlyCall
	for _, u := range scan.uses {
		switch exprString(u.arg) {
		case "api.DemoSiteReadOnly()":
			fence = append(fence, u)
		case "api.RequireJSONContentType()":
			jsonType = append(jsonType, u)
		}
	}
	if len(fence) != 1 {
		t.Fatalf("protected.Use(api.DemoSiteReadOnly(db)) must appear exactly once in main.go, found %d: without it the demo site is writable by its own team", len(fence))
	}
	if len(jsonType) != 1 {
		t.Fatalf("protected.Use(api.RequireJSONContentType()) must appear exactly once in main.go, found %d", len(jsonType))
	}
	if c, ok := fence[0].arg.(*ast.CallExpr); !ok || len(c.Args) != 1 || exprString(c.Args[0]) != "db" {
		t.Errorf("the fence (%s) must be built from the database client, api.DemoSiteReadOnly(db): the handlers' own lookups use it", pos(fence[0].pos))
	}
	if fence[0].pos < jsonType[0].pos {
		t.Errorf("the fence (%s) is installed BEFORE protected.Use(api.RequireJSONContentType()) (%s): it must run after authentication, team resolution, CSRF and the content-type check",
			pos(fence[0].pos), pos(jsonType[0].pos))
	}

	first := token.NoPos
	firstName := ""
	for _, c := range append(append([]demoReadOnlyCall{}, scan.routes...), scan.mounts...) {
		if first == token.NoPos || c.pos < first {
			first, firstName = c.pos, c.name
		}
	}
	if first == token.NoPos {
		t.Fatal("found no route registered on the protected group: the scan is not looking where it thinks it is")
	}
	if fence[0].pos > first {
		t.Errorf("the fence (%s) is installed AFTER the first route registered on the protected group (%s, %s): gin gives a group's middleware only to the routes registered after the Use call",
			pos(fence[0].pos), firstName, pos(first))
	}
	for _, m := range scan.mounts {
		if fence[0].pos > m.pos {
			t.Errorf("the fence (%s) is installed AFTER %s(protected, ...) (%s), whose routes it would not cover", pos(fence[0].pos), m.name, pos(m.pos))
		}
	}
	seen := map[string]bool{}
	for _, m := range scan.mounts {
		seen[m.name] = true
	}
	for _, want := range []string{"api.MountDataImportSurface", "api.RegisterStatsRoutes", "api.MountSavedFiltersSurface", "api.MountDashboardLayoutSurface"} {
		if !seen[want] {
			t.Errorf("main.go no longer calls %s(protected, ...): the replay and this pin name it, update both", want)
		}
	}

	// * The fence matches the full path "/api/v1/sites/:id...". That is the prefix the group is mounted under, and the
	// * protected group adds nothing to it. A re-mount (a new version prefix, an extra group) would leave the fence
	// * matching nothing while every other test stayed green.
	src := demoReadOnlyParseMain(t)
	if !demoReadOnlyMainAssigns(src, "v1", "router.Group", `"/api/v1"`) {
		t.Errorf(`main.go no longer has v1 := router.Group("/api/v1"): the fence matches paths under %s`, demoReadOnlySitePath)
	}
	if !demoReadOnlyMainAssigns(src, "protected", "v1.Group", `""`) {
		t.Errorf(`main.go no longer has protected := v1.Group(""): the fence matches paths under %s`, demoReadOnlySitePath)
	}
}

func demoReadOnlyParseMain(t *testing.T) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	return f
}

// demoReadOnlyMainAssigns reports whether main.go has exactly one `<name> := <fn>(<arg>)` with arg's literal source text.
func demoReadOnlyMainAssigns(f *ast.File, name, fn, arg string) bool {
	found := 0
	ast.Inspect(f, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		id, ok := as.Lhs[0].(*ast.Ident)
		call, okCall := as.Rhs[0].(*ast.CallExpr)
		if !ok || !okCall || id.Name != name || exprString(call.Fun) != fn || len(call.Args) != 1 {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Value == arg {
			found++
		}
		return true
	})
	return found == 1
}

// demoReadOnlyRoute is one route of the replay: where it came from, and its method and full path.
type demoReadOnlyRoute struct {
	method, path, from string
}

// demoReadOnlyRealRoutes is every route the replay covers: main.go's routes on protected, and what the two mount
// functions register on a group. Mounting runs the real registration code (with no database, Redis or Matomo): the
// routes are read off the engine, and every handler is replaced by a stub when the replay engine is built.
func demoReadOnlyRealRoutes(t *testing.T, scan *demoReadOnlyScan) []demoReadOnlyRoute {
	t.Helper()
	var out []demoReadOnlyRoute
	for _, r := range scan.routes {
		for _, p := range r.paths {
			out = append(out, demoReadOnlyRoute{r.name, demoReadOnlyAPIPrefix + p, scan.fset.Position(r.pos).String()})
		}
	}

	if len(scan.statsPaths) < 25 {
		t.Fatalf("found %d api.StatsRoute paths in main.go; the source read is broken", len(scan.statsPaths))
	}
	var stats []api.StatsRouteEntry
	for _, p := range scan.statsPaths {
		stats = append(stats, api.StatsRoute(p, func(*gin.Context) {}))
	}
	// * Everything that decides what mounts is set (the import key, GA4's client), and both pull adapters
	// * are registered, so the whole surface mounts. The kill switches and the GA4 beta are runtime
	// * answers, not registration: the routes exist whatever they say.
	cfg := &config.Config{EncryptionKey: "0123456789abcdef0123456789abcdef", GA4GoogleClientID: "cid", GA4GoogleClientSecret: "secret"}
	registry := dataimport.NewRegistry(matomo.New(nil), ga4.New(nil, api.GA4OAuthClient(cfg)))

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	previous := slog.Default()
	slog.SetDefault(quiet) // * no Redis client: the tiered limiter warns once per route
	defer slog.SetDefault(previous)

	gin.SetMode(gin.TestMode)
	probe := gin.New()
	g := probe.Group(demoReadOnlyAPIPrefix)
	if !api.MountDataImportSurface(g, cfg, featurestest.New(), nil, nil, nil, registry) {
		t.Fatal("MountDataImportSurface registered nothing with a usable import key")
	}
	api.RegisterStatsRoutes(g, nil, cfg, nil, stats)
	// * Barry mounts once AI Services is configured; the beta and the kill switch are runtime answers, as above.
	barryCfg := &config.Config{InfomaniakAIToken: "t", InfomaniakAIProductID: "1", BarryModel: "m"}
	if !api.MountBarrySurface(g, barryCfg, featurestest.New(), nil, nil, nil, nil, nil) {
		t.Fatal("MountBarrySurface registered nothing with AI Services configured")
	}
	// * Saved filters: the permission middleware is irrelevant to registration.
	api.MountSavedFiltersSurface(g, nil, func(permissions.Permission) gin.HandlerFunc {
		return func(*gin.Context) {}
	})
	// * Dashboard layout: the permission middleware is irrelevant to registration.
	api.MountDashboardLayoutSurface(g, nil, func(permissions.Permission) gin.HandlerFunc {
		return func(*gin.Context) {}
	})
	// * The install check mounts once a runner and Redis exist.
	if !api.MountInstallCheck(g, nil, redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"}),
		demoNoopChecker{}, func(permissions.Permission) gin.HandlerFunc { return func(*gin.Context) {} }) {
		t.Fatal("MountInstallCheck registered nothing with a runner and Redis")
	}
	// * Monitoring on by default: one read, whatever the beta and the mode say (runtime answers, as above).
	api.MountMonitoringDefault(g, featurestest.New(), nil, config.MonitoringDefaultShadow)
	for _, ri := range probe.Routes() {
		out = append(out, demoReadOnlyRoute{ri.Method, ri.Path, "mounted by the api package"})
	}
	return out
}

var demoReadOnlyParam = regexp.MustCompile(`:[A-Za-z]+`)

// demoReadOnlyURL fills a route's :id with siteID and every other parameter with a fixed uuid.
func demoReadOnlyURL(path, siteID string) string {
	return demoReadOnlyParam.ReplaceAllStringFunc(path, func(p string) string {
		if p == ":id" {
			return siteID
		}
		return demoReadOnlyOtherParam
	})
}

// demoReadOnlyStore says the demo site is demoReadOnlyDemoSite and counts how many lookups it was asked for.
type demoReadOnlyStore struct{ lookups int }

func (s *demoReadOnlyStore) IsDemoSite(_ context.Context, siteID string) (bool, error) {
	s.lookups++
	return siteID == demoReadOnlyDemoSite, nil
}

// TestDemoSiteFenceCoversEveryWriteRouteOfTheProtectedGroup replays the real route set through api.DemoSiteReadOnly:
// on the demo site every write under /sites/:id is refused with 403 DEMO_SITE_READ_ONLY (the two read-only POSTs and
// every read pass), and on an ordinary site every route reaches its handler. A write route that names no site must be
// listed in demoReadOnlyOutOfScope; a route registered on the group in a form the replay cannot read fails the test.
//
// Mutation checks: widen the allowlist to every POST, or drop the demo check, and the first refusal assertion fails;
// add a write route outside /sites/:id, or register one through a new helper or an alias of `protected`, and the
// unreadable / out-of-scope assertions fail; hand `protected` to a new mount function, or add a pull adapter to the
// import registry, and the replay says it no longer mirrors main.go.
func TestDemoSiteFenceCoversEveryWriteRouteOfTheProtectedGroup(t *testing.T) {
	scan := demoReadOnlyScanMain(t)
	for _, u := range scan.unreadable {
		t.Errorf("the replay cannot read how main.go registers routes on the protected group: %s", u)
	}

	// * The replay mounts the two functions it knows, with the adapters it knows. Anything else main.go hands the
	// * group, or adds to the import registry, would be fenced (the fence is installed before all of it) but left out
	// * of the replay, so it fails here until the replay is taught it.
	for _, m := range scan.mounts {
		// * paid.go's mount methods are read with main.go (demoReadOnlyScanMain): their routes are in the replay.
		if strings.HasPrefix(m.name, "paid.mount") {
			continue
		}
		if m.name != "api.MountDataImportSurface" && m.name != "api.RegisterStatsRoutes" && m.name != "api.MountBarrySurface" && m.name != "api.MountSavedFiltersSurface" && m.name != "api.MountDashboardLayoutSurface" && m.name != "api.MountInstallCheck" && m.name != "api.MountMonitoringDefault" {
			t.Errorf("main.go hands the protected group to %s (%s), and the replay does not know which routes that registers: mount it in demoReadOnlyRealRoutes",
				m.name, scan.fset.Position(m.pos))
		}
	}
	if scan.registryCalls != 1 || strings.Join(scan.registry, ",") != "matomo.New(),ga4.New()" {
		t.Errorf("main.go builds the data-import registry with %d call(s) of dataimport.NewRegistry(%s), and the replay mounts the surface with exactly matomo.New() and ga4.New(): "+
			"a pull adapter's routes would be missing from the replay, so mount it in demoReadOnlyRealRoutes",
			scan.registryCalls, strings.Join(scan.registry, ", "))
	}

	seen := map[string]demoReadOnlyRoute{}
	var routes []demoReadOnlyRoute
	for _, r := range demoReadOnlyRealRoutes(t, scan) {
		key := r.method + " " + r.path
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = r
		routes = append(routes, r)
	}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].path != routes[j].path {
			return routes[i].path < routes[j].path
		}
		return routes[i].method < routes[j].method
	})

	// * The performance write routes are registered in a LOOP over api.PerformanceRoutePrefixes in main.go (PUT
	// * <prefix>/config, POST <prefix>/check), which a search for a literal "/sites/:id" path never sees. The replay
	// * expands the loop; these are the routes it must have found, so they are refused for the demo site below like
	// * every other write route.
	for _, prefix := range api.PerformanceRoutePrefixes {
		for _, want := range []string{
			http.MethodPut + " " + demoReadOnlyAPIPrefix + prefix + "/config",
			http.MethodPost + " " + demoReadOnlyAPIPrefix + prefix + "/check",
		} {
			if _, ok := seen[want]; !ok {
				t.Errorf("the replay did not find %s: main.go registers the performance write routes in a loop over api.PerformanceRoutePrefixes", want)
			}
		}
	}

	// * The replay engine carries the real middleware and a stub for every route, built from the same paths.
	store := &demoReadOnlyStore{}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	g := engine.Group(demoReadOnlyAPIPrefix)
	g.Use(api.DemoSiteReadOnly(store))
	for _, r := range routes {
		route := r.path
		g.Handle(r.method, strings.TrimPrefix(route, demoReadOnlyAPIPrefix), func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"reached": true, "route": c.FullPath()})
		})
	}

	do := func(method, path string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}

	var refused, allowlisted, reads, outOfScope int
	for _, r := range routes {
		inScope := r.path == demoReadOnlySitePath || strings.HasPrefix(r.path, demoReadOnlySitePath+"/")
		isWrite := demoReadOnlyWriteMethods[r.method]
		switch {
		case !inScope && isWrite:
			reason, listed := demoReadOnlyOutOfScope[r.method+" "+r.path]
			if !listed {
				t.Errorf("%s %s (%s) is a write route on the protected group outside /sites/:id: decide whether it can touch the demo site, "+
					"then list it in demoReadOnlyOutOfScope with the reason (or put it under /sites/:id)", r.method, r.path, r.from)
				continue
			}
			store.lookups = 0
			code, body := do(r.method, demoReadOnlyURL(r.path, demoReadOnlyDemoSite))
			if code != http.StatusOK || body["reached"] != true || store.lookups != 0 {
				t.Errorf("%s %s (out of scope: %s): %d %v with %d lookups, want its handler and no lookup", r.method, r.path, reason, code, body, store.lookups)
			}
			outOfScope++
			continue
		case !inScope:
			continue // a read that names no site: nothing to replay
		}

		t.Run(r.method+" "+r.path, func(t *testing.T) {
			// * An ordinary site reaches the route's handler, whatever the method.
			code, body := do(r.method, demoReadOnlyURL(r.path, demoReadOnlyOrdinarySite))
			if code != http.StatusOK || body["reached"] != true || body["route"] != r.path {
				t.Errorf("an ordinary site on %s %s: %d %v, want its handler (route %s)", r.method, r.path, code, body, r.path)
			}

			code, body = do(r.method, demoReadOnlyURL(r.path, demoReadOnlyDemoSite))
			allowedPost := r.method == http.MethodPost &&
				(r.path == demoReadOnlySitePath+"/realtime/ticket" || r.path == demoReadOnlySitePath+"/funnels/preview")
			if isWrite && !allowedPost {
				if code != http.StatusForbidden || body["error"] != "The demo site is read-only" || body["code"] != "DEMO_SITE_READ_ONLY" {
					t.Errorf("the demo site on %s %s: %d %v, want 403 \"The demo site is read-only\"", r.method, r.path, code, body)
				}
				if _, reached := body["reached"]; reached {
					t.Errorf("the demo site on %s %s reached its handler", r.method, r.path)
				}
				return
			}
			if code != http.StatusOK || body["reached"] != true {
				t.Errorf("the demo site on %s %s: %d %v, want its handler (a read, or one of the two read-only POSTs)", r.method, r.path, code, body)
			}
		})
		switch {
		case !isWrite:
			reads++
		case r.method == http.MethodPost && (r.path == demoReadOnlySitePath+"/realtime/ticket" || r.path == demoReadOnlySitePath+"/funnels/preview"):
			allowlisted++
		default:
			refused++
		}
	}

	// * Floors, not equalities: they fail when the source read stops seeing the routes, and say nothing about adding one.
	if refused < 26 {
		t.Errorf("the replay refused writes on only %d routes under /sites/:id; main.go registers at least 26 plus the data-import surface: the walk is not looking where it thinks it is", refused)
	}
	if allowlisted != 2 {
		t.Errorf("the replay found %d allowlisted POST routes in the real set, want the 2 the fence keeps (realtime/ticket, funnels/preview)", allowlisted)
	}
	if reads < 30 {
		t.Errorf("the replay passed only %d reads: RegisterStatsRoutes' routes are missing from the replay", reads)
	}
	if outOfScope != len(demoReadOnlyOutOfScope) {
		t.Errorf("the replay met %d of the %d listed out-of-scope write routes: update demoReadOnlyOutOfScope", outOfScope, len(demoReadOnlyOutOfScope))
	}
	t.Logf("replayed %d routes under %s: %d writes refused for the demo site, %d allowlisted POSTs, %d reads passed; %d write route(s) out of scope",
		refused+allowlisted+reads, demoReadOnlySitePath, refused, allowlisted, reads, outOfScope)
}

// demoNoopChecker stands in for the runner: the replay only needs the routes registered.
type demoNoopChecker struct{}

func (demoNoopChecker) Verify(context.Context, string) (json.RawMessage, error) { return nil, nil }
