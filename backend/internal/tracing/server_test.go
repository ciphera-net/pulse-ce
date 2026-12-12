package tracing

// ServerMiddleware end to end: real requests through gin and the real otelgin, into pulse's sampler
// and Redact, exactly as cmd/server/main.go installs them.

import (
	"context"
	"encoding/binary"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// newTracedRouter is a gin router with the server middleware cmd/server/main.go installs. Build it
// AFTER the test's tracer provider is global: otelgin takes the provider when it is built.
func newTracedRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(ServerMiddleware("pulse-backend")...)
	return r
}

// evenTraceIDs hands out trace ids whose bytes [8:16] — the only bytes TraceIDRatioBased reads —
// step evenly across their whole range, n per lap, so a ratio r samples exactly r×n of every n
// roots in a row: a deterministic stand-in for the SDK's random ids. Bytes [0:8] count the ids
// handed out, so each is distinct and none is the all-zero (invalid) id.
type evenTraceIDs struct {
	mu   sync.Mutex
	n    uint64
	next uint64
	span uint64
}

func (g *evenTraceIDs) NewIDs(ctx context.Context) (oteltrace.TraceID, oteltrace.SpanID) {
	g.mu.Lock()
	step := math.MaxUint64 / g.n
	var id oteltrace.TraceID
	binary.BigEndian.PutUint64(id[:8], 0x5e00000000000000|g.next)
	// The middle of each step, so no id sits on a ratio's boundary.
	binary.BigEndian.PutUint64(id[8:], (g.next%g.n)*step+step/2)
	g.next++
	g.mu.Unlock()
	return id, g.NewSpanID(ctx, id)
}

func (g *evenTraceIDs) NewSpanID(context.Context, oteltrace.TraceID) oteltrace.SpanID {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.span++
	var id oteltrace.SpanID
	binary.BigEndian.PutUint64(id[:], g.span)
	return id
}

func TestJoinsCallerTrace(t *testing.T) {
	for path, want := range map[string]bool{
		"/internal/admin/orgs/o-1/members": true,
		"/internal/users/u-1/erase":        true,
		"/internal/":                       true,
		"/internal":                        false,
		"/internals/admin":                 false,
		"/INTERNAL/admin/orgs/o-1/members": false,
		"/api/v1/internal/x":               false,
		"/api/v1/events":                   false,
		"/api/v1/sites/s-1/stats":          false,
		"/":                                false,
	} {
		if got := joinsCallerTrace(path); got != want {
			t.Errorf("joinsCallerTrace(%s) = %v, want %v", path, got, want)
		}
	}
}

// TestServerMiddlewareJoinsByTheMatchedRoute: the join decision reads the route gin matched, not the
// raw path. With RemoveExtraSlash on, gin looks /internal/../api/v1/events up as /api/v1/events, and a
// raw-path check would have let the beacon route adopt the caller's traceparent; an unmatched request
// has no route and never joins; a request that does reach an internal route still does.
func TestServerMiddlewareJoinsByTheMatchedRoute(t *testing.T) {
	resetOTelGlobals(t)
	r := gin.New()
	r.RemoveExtraSlash = true
	r.Use(ServerMiddleware("pulse-backend")...)
	kept := map[string]bool{}
	record := func(c *gin.Context) {
		kept[c.Request.URL.Path] = c.GetHeader("traceparent") != ""
		c.Status(http.StatusNoContent)
	}
	r.POST("/api/v1/events", record)
	r.POST("/internal/admin/x", record)
	r.NoRoute(record)
	for path, want := range map[string]bool{
		"/internal/../api/v1/events": false, // the beacon route, reached through a cleaned path
		"/internal/admin/x":          true,
		"//internal/admin/x":         true,  // cleaned to the internal route: an estate caller's typo still joins
		"/internal/nope":             false, // no route
	} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
		r.ServeHTTP(httptest.NewRecorder(), req)
		if got, ran := kept[path]; !ran || got != want {
			t.Errorf("%s: handler ran=%v and saw the caller's traceparent=%v, want %v", path, ran, got, want)
		}
	}
}

// TestServerMiddlewareDropsAPublicCallersTraceContext replays the lever the 27-10-2026 review found:
// a traceparent whose trace id ends in eight zero bytes, which TraceIDRatioBased samples at any
// rate, sent with every beacon. A public request's server span starts its own trace with an id this
// service chose, so the beacon ratio holds (exactly 1% of this service's own ids) and none of the
// caller's ids, tracestate or baggage gets in; an estate service's call to /internal/... still
// joins its caller's trace.
func TestServerMiddlewareDropsAPublicCallersTraceContext(t *testing.T) {
	resetOTelGlobals(t)
	mem := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(Redact(mem)),
		// A draw that always says no: were a caller's context to reach a beacon, nothing would be
		// sampled at all, and this test would see 0, not 10.
		sdktrace.WithSampler(newTraceSampler(1.0, 0.01, fixedDraw(0.5))),
		sdktrace.WithIDGenerator(&evenTraceIDs{n: 1000}),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{}) // as Init does

	var (
		mu   sync.Mutex
		seen = map[string][]string{} // route → the trace headers its handler saw
	)
	record := func(c *gin.Context) {
		mu.Lock()
		seen[c.FullPath()] = []string{c.GetHeader("traceparent"), c.GetHeader("tracestate"), c.GetHeader("baggage")}
		mu.Unlock()
		c.Status(http.StatusNoContent)
	}
	r := newTracedRouter()
	r.POST("/api/v1/events", record)
	r.GET("/api/v1/sites/:id/stats", record)
	r.GET("/internal/admin/orgs/:id/members", record)

	caller := callerChosenTraceID()
	const callerSpan = "b7ad6b7169203331"
	send := func(method, path, flags string) {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("traceparent", "00-"+caller.String()+"-"+callerSpan+"-"+flags)
		req.Header.Set("tracestate", "caller=chosen")
		req.Header.Set("baggage", "user=jane")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	exported := func(name string) []tracetest.SpanStub {
		var out []tracetest.SpanStub
		for _, s := range mem.GetSpans() {
			if s.Name == name {
				out = append(out, s)
			}
		}
		return out
	}
	ownTrace := func(what string, s tracetest.SpanStub) {
		t.Helper()
		if s.SpanContext.TraceID() == caller || s.Parent.IsValid() || s.SpanContext.TraceState().Len() != 0 {
			t.Errorf("%s: trace %s, parent %s, tracestate %q: it joined the caller's trace, want a trace of its own",
				what, s.SpanContext.TraceID(), s.Parent.SpanID(), s.SpanContext.TraceState())
		}
	}

	// 1. A thousand beacons, each claiming a SAMPLED parent with the caller's id.
	for i := 0; i < 1000; i++ {
		send(http.MethodPost, "/api/v1/events", "01")
	}
	beacons := exported("POST /api/v1/events")
	if len(beacons) != 10 {
		t.Fatalf("exported %d of 1,000 beacons, want 10: the beacon ratio over this service's own ids", len(beacons))
	}
	for _, s := range beacons {
		ownTrace("beacon", s)
	}
	// 2. A dashboard read claiming an UNSAMPLED parent: traced all the same, in a trace of its own.
	send(http.MethodGet, "/api/v1/sites/s-1/stats", "00")
	if reads := exported("GET /api/v1/sites/:id/stats"); len(reads) != 1 {
		t.Errorf("exported %d dashboard reads, want 1", len(reads))
	} else {
		ownTrace("dashboard read", reads[0])
	}
	// 3. An estate service's call to the internal surface joins its trace.
	send(http.MethodGet, "/internal/admin/orgs/o-1/members", "01")
	if calls := exported("GET /internal/admin/orgs/:id/members"); len(calls) != 1 {
		t.Errorf("exported %d internal calls, want 1", len(calls))
	} else if s := calls[0]; s.SpanContext.TraceID() != caller || s.Parent.SpanID().String() != callerSpan || !s.Parent.IsRemote() {
		t.Errorf("internal call: trace %s, parent %s (remote %v): it did not join the caller's trace %s/%s",
			s.SpanContext.TraceID(), s.Parent.SpanID(), s.Parent.IsRemote(), caller, callerSpan)
	}

	// The handlers saw the same: nothing of the caller's on public routes, all of it on /internal/.
	none := []string{"", "", ""}
	for route, want := range map[string][]string{
		"/api/v1/events":                   none,
		"/api/v1/sites/:id/stats":          none,
		"/internal/admin/orgs/:id/members": {"00-" + caller.String() + "-" + callerSpan + "-01", "caller=chosen", "user=jane"},
	} {
		if got := seen[route]; strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s's handler saw traceparent, tracestate, baggage = %q, want %q", route, got, want)
		}
	}
}

func TestTraced(t *testing.T) {
	for path, want := range map[string]bool{
		"/health":                               false,
		"/health/ready":                         false,
		"/metrics":                              false,
		"/api/v1/public/reports/REPORT-TOKEN":   false,
		"/api/v1/public/reports/REPORT-TOKEN/x": false,
		"/api/v1/connect/wordpress/requests/REQUEST-ID/preview": false,
		"/api/v1/events":                   true,
		"/api/v1/sites/s-1/stats":          true,
		"/internal/admin/orgs/o-1/members": true,
		"/healthz":                         true,
	} {
		if got := traced(httptest.NewRequest(http.MethodGet, path, nil)); got != want {
			t.Errorf("traced(%s) = %v, want %v", path, got, want)
		}
	}
}

// Probes, the metrics scrape and the anonymous routes whose path carries a token (a report link's,
// PULSE-133, and an install link's) get no span through the middleware main installs; a beacon and
// an ordinary route do.
func TestServerMiddlewareTracesNoProbeScrapeOrReport(t *testing.T) {
	resetOTelGlobals(t)
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec), sdktrace.WithSampler(sdktrace.AlwaysSample())))
	r := newTracedRouter()
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	r.GET("/health", ok)
	r.GET("/health/ready", ok)
	r.GET("/metrics", ok)
	r.GET("/api/v1/public/reports/:token", ok)
	r.GET("/api/v1/public/install/:token", ok)
	r.POST("/api/v1/public/install/:token/check", ok)
	r.POST("/api/v1/events", ok)
	r.GET("/api/v1/sites/:id/stats", ok)

	for _, path := range []string{"/health", "/health/ready", "/metrics", "/api/v1/public/reports/REPORT-TOKEN", "/api/v1/public/install/INSTALL-TOKEN"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		if n := len(rec.Ended()); n != 0 {
			t.Fatalf("%s made %d span(s), want none", path, n)
		}
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/public/install/INSTALL-TOKEN/check", nil))
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("the install page's check made %d span(s), want none", n)
	}
	// A path that holds a token root after something else matches no route and is still left out: the request
	// log redacts it by the same rule (api.IsTokenPublicPath).
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x/api/v1/public/install/INSTALL-TOKEN", nil))
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("a path with a token root inside it made %d span(s), want none", n)
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/events", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/sites/s-1/stats", nil))
	var names []string
	for _, s := range rec.Ended() {
		names = append(names, s.Name())
	}
	if strings.Join(names, ",") != "POST /api/v1/events,GET /api/v1/sites/:id/stats" {
		t.Fatalf("spans %q, want one for the beacon and one for the dashboard read", names)
	}
}

// A request that matches no route — an unknown path, or a method its path does not take — is
// sampled at the beacon rate: exactly 10 of 1,000 under this service's own ids, against all 1,000
// at the general rate before. A matched route keeps the general rate.
func TestUnmatchedRequestsAreSampledAtTheBeaconRate(t *testing.T) {
	resetOTelGlobals(t)
	mem := tracetest.NewInMemoryExporter()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(mem),
		sdktrace.WithSampler(newTraceSampler(1.0, 0.01, noDraw(t))),
		sdktrace.WithIDGenerator(&evenTraceIDs{n: 1000}),
	))
	r := newTracedRouter()
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	r.POST("/api/v1/events", ok)
	r.GET("/api/v1/sites/:id/stats", ok)

	for i := 0; i < 500; i++ {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)) // only POST is routed
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/no/such/route/"+strconv.Itoa(i), nil))
	}
	spans := mem.GetSpans()
	if len(spans) != 10 {
		t.Fatalf("exported %d of 1,000 unmatched requests, want 10 (the beacon rate)", len(spans))
	}
	for _, s := range spans {
		if route, ok := routeAttr(s.Attributes); !ok || route != "" {
			t.Errorf("span %q has http.route %q (present %v), want the empty route of an unmatched request", s.Name, route, ok)
		}
	}

	mem.Reset()
	for i := 0; i < 20; i++ {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/sites/s-1/stats", nil))
	}
	if n := len(mem.GetSpans()); n != 20 {
		t.Fatalf("exported %d of 20 dashboard reads, want all 20 at the general rate", n)
	}
}

// allowedSpanKeys are the attribute keys a server or client span may leave the process with. An
// instrumentation upgrade that adds or renames one fails here until it is read and either allowed
// or added to RedactedKeys.
var allowedSpanKeys = map[attribute.Key]string{
	"http.request.method":          "GET, POST, …",
	"http.request.method_original": "a non-standard method, verbatim; bounded by spanLimits",
	"http.response.status_code":    "the status",
	"http.response.body.size":      "bytes written",
	"http.route":                   "the route TEMPLATE, never the path",
	"network.protocol.name":        "set only when not http",
	"network.protocol.version":     "1.1, 2",
	"server.address":               "the server span: the service's own name; a client span: the host called",
	"server.port":                  "the port of that server",
	"url.scheme":                   "http or https",
	semconv.ErrorTypeKey:           "a failed call's error TYPE, e.g. *net.OpError",
}

// allowedEventKeys are the attribute keys an event may leave with: an exception's type, and its
// message with its URLs' secrets stripped (Redact).
var allowedEventKeys = map[attribute.Key]bool{semconv.ExceptionTypeKey: true, semconv.ExceptionMessageKey: true}

// TestExportedAttributeKeysAreAllowListed sends real requests carrying a caller's identity through
// the server middleware, with handlers that call out through otelhttp as pulse's clients do, into
// the provider Init builds (newProvider, Redact, spanLimits, the sampler at its defaults). Every
// exported attribute key must be on the allow-list, and no secret may appear anywhere.
func TestExportedAttributeKeysAreAllowListed(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
	t.Setenv("OTEL_TRACE_BEACON_SAMPLE_RATE", "")
	mem := tracetest.NewInMemoryExporter()
	tp := newProvider(mem, Resource("pulse-backend", "test"), traceSampler())
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer upstream.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close() // nothing listens there any more: the call fails
	withSecrets := func(base string) string {
		return strings.Replace(base, "http://", "http://USER-SECRET:PASSWORD-SECRET@", 1) +
			"/users/USER-ID-SECRET?email=EMAIL-SECRET#FRAGMENT-SECRET"
	}
	client := &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
	call := func(c *gin.Context, target string) {
		req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Error(err)
			return
		}
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}

	r := newTracedRouter()
	r.GET("/api/v1/invite-links/:code", func(c *gin.Context) {
		call(c, withSecrets(upstream.URL))
		call(c, withSecrets(closedURL))
		c.String(http.StatusOK, "ok")
	})
	r.POST("/internal/admin/orgs/:id/members", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	// A method no standard names: otelgin records it verbatim as http.request.method_original.
	r.Handle("PURGE", "/api/v1/cache", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	// A handler's error: otelgin puts its text in the status and its type in error.type (since
	// otelgin v0.72.0 it records no exception event, contrib#8441). Its URL is
	// shaped like an uptime monitor's; Redact keeps a URL's scheme, host and path, so the secrets
	// are where an error's URL carries them: the userinfo, the query and the fragment.
	r.GET("/api/v1/sites/:id/uptime", func(c *gin.Context) {
		_ = c.Error(realURLError(t, "https://USER-SECRET:PASSWORD-SECRET@shop.example/health?api_key=KEY-SECRET#FRAGMENT-SECRET"))
		c.Status(http.StatusBadGateway)
	})
	srv := httptest.NewServer(r)
	defer srv.Close()

	identity := map[string]string{
		"X-Forwarded-For": "203.0.113.7",
		"User-Agent":      "AGENT-SECRET/1.0",
		"Referer":         "https://referrer.example/REFERER-SECRET",
		"Cookie":          "session=COOKIE-SECRET",
		"Authorization":   "Bearer TOKEN-SECRET",
	}
	for _, rq := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/invite-links/INVITE-SECRET?token=QUERY-SECRET"},
		{http.MethodPost, "/internal/admin/orgs/o-1/members?x=QUERY-SECRET"},
		{"PURGE", "/api/v1/cache?x=QUERY-SECRET"},
		{http.MethodGet, "/api/v1/sites/s-1/uptime?x=QUERY-SECRET"},
	} {
		req, err := http.NewRequest(rq.method, srv.URL+rq.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range identity {
			req.Header.Set(k, v)
		}
		req.Header.Set("traceparent", "00-"+callerChosenTraceID().String()+"-b7ad6b7169203331-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if err := tp.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}

	kinds, events, errorTypes := map[oteltrace.SpanKind]int{}, 0, 0
	// USER-ID-SECRET is in the PATH of the client calls' URL: url.full is dropped whole.
	secrets := []string{
		"INVITE-SECRET", "QUERY-SECRET", "USER-SECRET", "PASSWORD-SECRET", "USER-ID-SECRET", "EMAIL-SECRET", "KEY-SECRET",
		"FRAGMENT-SECRET", "203.0.113.7", "AGENT-SECRET", "REFERER-SECRET", "COOKIE-SECRET", "TOKEN-SECRET",
	}
	leaks := func(where, v string) {
		for _, s := range secrets {
			if strings.Contains(v, s) {
				t.Errorf("%s carries %s: %q", where, s, v)
			}
		}
	}
	for _, s := range mem.GetSpans() {
		kinds[s.SpanKind]++
		leaks("span name "+s.Name, s.Name)
		leaks(s.Name+" status", s.Status.Description)
		for _, kv := range s.Attributes {
			// The handler's error by its TYPE: a 5xx status alone also sets error.type (to the code).
			if kv.Key == semconv.ErrorTypeKey && kv.Value.AsString() == "*url.Error" {
				errorTypes++
			}
			if _, ok := allowedSpanKeys[kv.Key]; !ok {
				t.Errorf("%s exported attribute %s=%q, which is not on the allow-list", s.Name, kv.Key, kv.Value.Emit())
			}
			leaks(s.Name+" "+string(kv.Key), kv.Value.Emit())
		}
		for _, ev := range s.Events {
			events++
			for _, kv := range ev.Attributes {
				if !allowedEventKeys[kv.Key] {
					t.Errorf("%s event %q exported %s, which is not on the allow-list", s.Name, ev.Name, kv.Key)
				}
				leaks(s.Name+" event "+string(kv.Key), kv.Value.Emit())
			}
		}
	}
	// The handler's error reaches the export as error.type=*url.Error (and the status checked above),
	// not as an exception event: 0 events and that attribute, or the checks above saw too little.
	if kinds[oteltrace.SpanKindServer] != 4 || kinds[oteltrace.SpanKindClient] != 2 || events != 0 || errorTypes < 1 {
		t.Fatalf("exported %d server spans, %d client spans, %d events and %d error.type=*url.Error, want 4, 2, 0 and >= 1: the checks above saw too little",
			kinds[oteltrace.SpanKindServer], kinds[oteltrace.SpanKindClient], events, errorTypes)
	}
}
