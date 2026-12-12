//go:build !community

package main

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/ciphera/captcha/pkg/client"

	"github.com/ciphera/pulse-backend/internal/config"
)

// resetOTelGlobals gives a test fresh otel globals, and fresh ones again when it ends (restoring
// the old values is not a reset: otel's defaults delegate, once and for good, to whatever is
// installed first).
func resetOTelGlobals(t *testing.T) {
	t.Helper()
	fresh := func() {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { log.Print(err) }))
	}
	fresh()
	t.Cleanup(fresh)
}

// A server whose tracing cannot work refuses to start: bootTracing's error is main's os.Exit(1).
func TestBootTracingRefusesWithoutAnEndpoint(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_SDK_DISABLED", "")
	for _, endpoint := range []string{"", "localhost:4318", "tempo.internal.invalid:4318"} {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
		stop, err := bootTracing(&config.Config{Env: "production"})
		if err == nil {
			stop()
			t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT=%q: tracing booted, and the server would run untraced", endpoint)
		} else if stop != nil {
			t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT=%q: a refusal returned a stop as well", endpoint)
		}
	}
}

// Every span names its environment, taken from cfg.Env: staging's spans must never merge into
// production's.
func TestBootTracingLabelsTheEnvironment(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
	stop, err := bootTracing(&config.Config{Env: "staging"})
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("test").Start(context.Background(), "aggregator.Cycle")
	stop() // before the span ends, so nothing is exported to a collector that is not there
	span.End()

	ro, ok := span.(sdktrace.ReadOnlySpan)
	if !ok {
		t.Fatalf("the span is a %T, not one the SDK recorded: tracing was not installed", span)
	}
	got := map[string]string{}
	for _, kv := range ro.Resource().Attributes() {
		got[string(kv.Key)] = kv.Value.Emit()
	}
	if got["deployment.environment.name"] != "staging" || got["service.name"] != "pulse-backend" {
		t.Fatalf("span resource %v, want service.name=pulse-backend and deployment.environment.name=staging", got)
	}
}

// OTEL_SDK_DISABLED=true boots without a collector, and the stop main defers is still callable.
func TestBootTracingDisabledStillReturnsAStop(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	stop, err := bootTracing(&config.Config{Env: "development"})
	if err != nil || stop == nil {
		t.Fatalf("disabled tracing: stop nil=%v, err=%v", stop == nil, err)
	}
	stop()
}

// stopWithin gives the tracer's shutdown a deadline within its budget, and logs a shutdown that
// does not finish.
func TestStopWithinBoundsTheShutdown(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	var left time.Duration
	stopWithin(func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("the shutdown was given no deadline: against a dead collector it would outlast the pod's grace period")
		}
		left = time.Until(deadline)
		return errors.New("context deadline exceeded")
	}, tracerStopBudget)
	if left <= 0 || left > tracerStopBudget {
		t.Errorf("the shutdown had %s left, want at most tracerStopBudget (%s)", left, tracerStopBudget)
	}
	if tracerStopBudget > 3*time.Second {
		t.Errorf("tracerStopBudget is %s: more than 3 s of the 25 s left after SIGTERM", tracerStopBudget)
	}
	if !strings.Contains(logs.String(), "tracer shutdown did not complete cleanly") {
		t.Errorf("an incomplete shutdown was not logged:\n%s", logs.String())
	}
}

// The stop bootTracing returns is the bounded one main needs: against a collector that takes the
// export and never answers, it returns within tracerStopBudget (plus scheduling slack), not after the
// exporter's own timeout. TestStopWithinBoundsTheShutdown pins stopWithin; this pins the line that
// joins bootTracing to it.
func TestBootTracingStopIsBounded(t *testing.T) {
	resetOTelGlobals(t)
	release := make(chan struct{})
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); collector.CloseClientConnections(); collector.Close() })
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
	stop, err := bootTracing(&config.Config{Env: "staging"})
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("test").Start(context.Background(), "aggregator.Cycle") // sampled: a job root
	span.End()
	start := time.Now()
	stop()
	if took := time.Since(start); took > tracerStopBudget+2*time.Second {
		t.Fatalf("bootTracing's stop took %s against a collector that never answers, want at most tracerStopBudget (%s)", took, tracerStopBudget)
	}
}

// TestMainBootsTracingFirstAndStopsItLast pins main's wiring of tracing (INFRA-96), the way
// TestMainRunsTheDemoSiteBootRuleBeforeAnythingStarts pins the demo-site rule's: main calls
// bootTracing(cfg) exactly once and tracing.Init never directly; the very next statement refuses to
// start on an error (`if err != nil { …; os.Exit(1) }`); the one after defers the returned stop;
// that defer is the FIRST in main, so the stop runs LAST (defers run last-in first-out), after the
// event and engagement buffers' final flushes; and all of it happens before anything starts.
//
// Mutation checks: drop the os.Exit, pass another config, stop the tracer at the end of main
// instead of deferring it, or move the boot below `defer geoip.Close()` or below the first worker
// start: each fails here.
func TestMainBootsTracingFirstAndStopsItLast(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var mainFn *ast.FuncDecl
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "main" && fn.Recv == nil {
			mainFn = fn
		}
	}
	if mainFn == nil {
		t.Fatal("no func main in main.go")
	}

	boots, inits := 0, 0
	firstStart, firstStartWhat := token.NoPos, ""
	ast.Inspect(mainFn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GoStmt:
			if firstStart == token.NoPos || x.Pos() < firstStart {
				firstStart, firstStartWhat = x.Pos(), "go "+exprString(x.Call.Fun)
			}
		case *ast.CallExpr:
			switch exprString(x.Fun) {
			case "bootTracing":
				boots++
			case "tracing.Init":
				inits++
			}
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && workerStart.MatchString(sel.Sel.Name) {
				if firstStart == token.NoPos || x.Pos() < firstStart {
					firstStart, firstStartWhat = x.Pos(), exprString(x.Fun)
				}
			}
		}
		return true
	})
	if boots != 1 || inits != 0 {
		t.Fatalf("main calls bootTracing %d time(s) and tracing.Init %d time(s); want 1 and 0", boots, inits)
	}
	// main's own defers, not a closure's: those run when the closure returns.
	var firstDefer *ast.DeferStmt
	ast.Inspect(mainFn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			if firstDefer == nil || x.Pos() < firstDefer.Pos() {
				firstDefer = x
			}
		}
		return true
	})

	stmts := mainFn.Body.List
	i := -1
	for j, s := range stmts {
		if as, ok := s.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
			if call, ok := as.Rhs[0].(*ast.CallExpr); ok && exprString(call.Fun) == "bootTracing" {
				i = j
			}
		}
	}
	if i < 0 || i+2 >= len(stmts) {
		t.Fatal("bootTracing is not called in a top-level `stop, err := bootTracing(...)` statement of main")
	}
	boot := stmts[i].(*ast.AssignStmt)
	call := boot.Rhs[0].(*ast.CallExpr)
	if len(call.Args) != 1 || exprString(call.Args[0]) != "cfg" || len(boot.Lhs) != 2 || exprString(boot.Lhs[1]) != "err" {
		t.Errorf("tracing boots as `%s, %s := bootTracing(%s)`; want `stop, err := bootTracing(cfg)`: the environment label is cfg.Env",
			exprString(boot.Lhs[0]), exprString(boot.Lhs[len(boot.Lhs)-1]), argStrings(call.Args))
	}

	refusal, ok := stmts[i+1].(*ast.IfStmt)
	exits := false
	if ok {
		if cond, ok := refusal.Cond.(*ast.BinaryExpr); !ok || cond.Op != token.NEQ || exprString(cond.X) != "err" || exprString(cond.Y) != "nil" {
			t.Error("the statement after bootTracing is not guarded by `err != nil`")
		}
		ast.Inspect(refusal.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && exprString(c.Fun) == "os.Exit" && len(c.Args) == 1 {
				if lit, ok := c.Args[0].(*ast.BasicLit); ok && lit.Value == "1" {
					exits = true
				}
			}
			return true
		})
	}
	if !exits {
		t.Error("a bootTracing error does not os.Exit(1) at once: the server would go on to run untraced")
	}

	stop, ok := stmts[i+2].(*ast.DeferStmt)
	if !ok || len(stop.Call.Args) != 0 || exprString(stop.Call.Fun) != exprString(boot.Lhs[0]) {
		t.Fatalf("the statement after the refusal (line %d) does not defer %s(): the tracer would not be stopped last, or not at all",
			fset.Position(stmts[i+2].Pos()).Line, exprString(boot.Lhs[0]))
	}
	if firstDefer != stop {
		t.Errorf("main's first defer is at line %d, not the tracer's stop (line %d): what that defer stops runs after the tracer's last flush, untraced",
			fset.Position(firstDefer.Pos()).Line, fset.Position(stop.Pos()).Line)
	}
	if firstStart == token.NoPos {
		t.Fatal("found no goroutine or worker start in main: the matcher is broken")
	}
	if boot.Pos() > firstStart {
		t.Errorf("tracing boots (line %d) after %s (line %d) has started", fset.Position(boot.Pos()).Line, firstStartWhat, fset.Position(firstStart).Line)
	}
}

// The captcha client main builds carries a traceparent header on its calls, wrapped once however
// often traceCaptchaCalls runs: two wraps would make two client spans per call.
func TestCaptchaCallsCarryATraceparent(t *testing.T) {
	resetOTelGlobals(t)
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec), sdktrace.WithSampler(sdktrace.AlwaysSample())))
	otel.SetTextMapPropagator(propagation.TraceContext{})

	var (
		mu  sync.Mutex
		got http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":true,"token":"t"}`))
	}))
	defer srv.Close()

	clientSpans := func() (n int) {
		for _, s := range rec.Ended() {
			if s.SpanKind() == oteltrace.SpanKindClient {
				n++
			}
		}
		return n
	}

	c := newCaptchaClient(srv.URL) // as main builds it
	if _, err := c.Verify("id", "solution", ""); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	mu.Lock()
	sc := oteltrace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), propagation.HeaderCarrier(got)))
	mu.Unlock()
	if !sc.IsValid() {
		t.Fatalf("the captcha call carried no valid traceparent (headers %v)", got)
	}
	if n := clientSpans(); n != 1 {
		t.Fatalf("one captcha call made %d client spans, want 1", n)
	}

	traceCaptchaCalls(c) // again, as a re-synced client that wraps itself would
	if _, err := c.Verify("id", "solution", ""); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if n := clientSpans(); n != 2 {
		t.Fatalf("the second captcha call made %d client spans, want 1: the transport is wrapped twice", n-1)
	}
}

// TestMainInstrumentsRedisThroughTracing: main instruments its shared Redis client with
// tracing.InstrumentRedis(rdb) — the function both Redis tests run, so they pin what production
// installs — and never with redisotel directly, whose default records every command's arguments.
func TestMainInstrumentsRedisThroughTracing(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	viaTracing, direct := 0, 0
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			switch exprString(call.Fun) {
			case "tracing.InstrumentRedis":
				if len(call.Args) == 1 && exprString(call.Args[0]) == "rdb" {
					viaTracing++
				}
			case "redisotel.InstrumentTracing":
				direct++
			}
		}
		return true
	})
	if viaTracing != 1 || direct != 0 {
		t.Fatalf("main calls tracing.InstrumentRedis(rdb) %d time(s) and redisotel.InstrumentTracing %d time(s); want 1 and 0", viaTracing, direct)
	}
}

// TestMainInstallsTheServerMiddleware: main's router takes tracing's server middleware whole, as
// `router.Use(tracing.ServerMiddleware("pulse-backend")...)`, and builds no otelgin of its own — a
// bare otelgin.Middleware adopts every caller's trace context, the lever ServerMiddleware closes.
func TestMainInstallsTheServerMiddleware(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	installs, otelgins := 0, 0
	var serverAt, metricsAt token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch exprString(call.Fun) {
		case "otelgin.Middleware":
			otelgins++
		case "router.Use":
			if len(call.Args) != 1 {
				break
			}
			mw, ok := call.Args[0].(*ast.CallExpr)
			if !ok {
				break
			}
			switch exprString(mw.Fun) {
			case "tracing.ServerMiddleware":
				if len(mw.Args) != 1 || !call.Ellipsis.IsValid() {
					break
				}
				if lit, ok := mw.Args[0].(*ast.BasicLit); ok && lit.Value == `"pulse-backend"` {
					installs++
					serverAt = call.Pos()
				}
			case "metrics.Middleware":
				metricsAt = call.Pos()
			}
		}
		return true
	})
	if installs != 1 || otelgins != 0 {
		t.Fatalf("main installs tracing.ServerMiddleware(\"pulse-backend\")... %d time(s) and calls otelgin.Middleware %d time(s); want 1 and 0",
			installs, otelgins)
	}
	// metrics.Middleware reads the request's span after c.Next() for the request log's trace_id and
	// the histogram's exemplar: installed first, it would run outside the span and read none.
	if !metricsAt.IsValid() {
		t.Fatal("main no longer installs metrics.Middleware(): update this order check")
	}
	if serverAt > metricsAt {
		t.Fatal("main installs tracing.ServerMiddleware after metrics.Middleware: its logs and exemplars would carry no trace id")
	}
}

// traceCaptchaCalls wraps the client's OWN transport and leaves the rest of the client as the
// captcha package built it: a wrap that replaced the transport, or the client, would silently drop
// whatever was configured there, its timeout among them.
func TestCaptchaWrapKeepsTheClientsTransport(t *testing.T) {
	resetOTelGlobals(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"valid":true,"token":"t"}`))
	}))
	defer srv.Close()

	c := client.New(srv.URL)
	var calls atomic.Int32
	c.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return http.DefaultTransport.RoundTrip(r)
	})
	httpClient, timeout := c.HTTPClient, c.HTTPClient.Timeout
	traceCaptchaCalls(c)
	if c.HTTPClient != httpClient || c.HTTPClient.Timeout != timeout {
		t.Fatalf("traceCaptchaCalls replaced the client or its timeout (%s, want %s)", c.HTTPClient.Timeout, timeout)
	}
	if _, err := c.Verify("id", "solution", ""); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the client's own transport ran %d time(s), want 1: the wrap replaced it", n)
	}
}

// roundTripFunc is an http.RoundTripper made of a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
