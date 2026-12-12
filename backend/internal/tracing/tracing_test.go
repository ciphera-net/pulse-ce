package tracing

// The shared setup's tests (INFRA-91/INFRA-96) and pulse's own sampler's (INFRA-77). The
// package comment in tracing.go says why this copy is not byte-identical to the other services'.
// ServerMiddleware's tests, which run real requests through gin and otelgin, are in server_test.go.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// ---- The shared setup (INFRA-96) ----

func TestEndpointURL(t *testing.T) {
	const tempo = "http://tempo.internal.invalid:4318"
	const traces = tempo + "/v1/traces" // a base URL: spans go to /v1/traces under its path
	for _, tc := range []struct {
		raw  string
		want string // "" when the value must be refused
		// secret is part of a refused value that the error must not repeat.
		secret string
	}{
		{raw: ""},
		{raw: " \t\r\n"},
		{raw: "localhost:4318", secret: "localhost"}, // the old fallback: parses as scheme "localhost", no host
		{raw: "tempo:4318", secret: "tempo:4318"},
		{raw: "http://"},
		{raw: "ftp://reader:s3cr3t@tempo:4318", secret: "s3cr3t"},
		{raw: "collector:s3cr3t@tempo:4318", secret: "s3cr3t"}, // a credential and no scheme
		{raw: tempo, want: traces},
		{raw: tempo + "/", want: traces},
		{raw: "https://collector.example:4318/otlp", want: "https://collector.example:4318/otlp/v1/traces"},
		// A value written from a file ends in a newline, and spaces creep in by hand: trimmed, not
		// refused, because a refusal is the server not starting, on both environments at once.
		{raw: tempo + "\n", want: traces},
		{raw: tempo + " ", want: traces},
		{raw: " " + tempo, want: traces},
		{raw: "\t " + tempo + " \r\n", want: traces},
	} {
		got, err := EndpointURL(tc.raw)
		if tc.want == "" {
			if err == nil {
				t.Errorf("EndpointURL(%q) = %q, want a refusal", tc.raw, got)
			} else if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Errorf("EndpointURL(%q): the error repeats the value: %v", tc.raw, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("EndpointURL(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
}

func TestInitRefusesWithoutEndpoint(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	// * The Community Edition starts with tracing off here instead (TestCommunityTracingNeedsNoCollector).
	if _, err := Init(context.Background(), "svc", "production"); wantsCollector() && err == nil {
		t.Fatal("Init succeeded with no endpoint: tracing would be silently lost")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:4318")
	if _, err := Init(context.Background(), "svc", "production"); err == nil {
		t.Fatal("Init accepted a scheme-less endpoint")
	}
}

// The boot log names the collector by scheme://host[:port] only: whatever else the value holds —
// a credential, a path, a query — goes to the exporter and nowhere else.
func TestInitLogsOnlyTheCollectorOrigin(t *testing.T) {
	resetOTelGlobals(t)
	logs := captureSlog(t)
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT",
		" http://USER-SECRET:PASSWORD-SECRET@127.0.0.1:1/PATH-SECRET?token=QUERY-SECRET#FRAGMENT-SECRET\n")
	shutdown, err := Init(context.Background(), "svc", "production")
	if err != nil {
		t.Fatal(err)
	}
	stopNow(t, shutdown)

	if !strings.Contains(logs.String(), "endpoint=http://127.0.0.1:1\n") {
		t.Errorf("the boot log does not name the collector as http://127.0.0.1:1:\n%s", logs)
	}
	for _, leak := range []string{"USER-SECRET", "PASSWORD-SECRET", "PATH-SECRET", "QUERY-SECRET", "FRAGMENT-SECRET"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("the boot log repeats %s from the endpoint:\n%s", leak, logs)
		}
	}
}

// The shared copy refuses to start on a bad OTEL_TRACE_SAMPLE_RATE; pulse's sampler (INFRA-77)
// logs it and keeps the default, so a typo in an optional tuning knob never stops a rollout.
// This pins that choice where Init makes it.
func TestInitFallsBackOnABadSampleRate(t *testing.T) {
	resetOTelGlobals(t)
	logs := captureSlog(t)
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "1.5")

	shutdown, err := Init(context.Background(), "svc", "production")
	if err != nil {
		t.Fatalf("Init refused OTEL_TRACE_SAMPLE_RATE=1.5 (%v); pulse falls back to the default and logs", err)
	}
	stopNow(t, shutdown)
	if !strings.Contains(logs.String(), "invalid sample rate") || !strings.Contains(logs.String(), "OTEL_TRACE_SAMPLE_RATE") {
		t.Fatalf("the bad OTEL_TRACE_SAMPLE_RATE was not logged:\n%s", logs)
	}
}

func TestInitDisabledIsExplicitNoop(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	before := otel.GetTracerProvider()
	shutdown, err := Init(context.Background(), "svc", "production")
	if err != nil || shutdown == nil {
		t.Fatalf("disabled Init: shutdown nil=%v err=%v", shutdown == nil, err)
	}
	if otel.GetTracerProvider() != before {
		t.Fatal("disabled Init installed a tracer provider")
	}
}

func TestInitInstallsTraceContextOnly(t *testing.T) {
	resetOTelGlobals(t)
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
	shutdown, err := Init(context.Background(), "svc", "staging")
	if err != nil {
		t.Fatal(err)
	}
	defer stopNow(t, shutdown)

	fields := strings.Join(otel.GetTextMapPropagator().Fields(), ",")
	if !strings.Contains(fields, "traceparent") {
		t.Fatalf("propagator fields %q: no traceparent, so no trace would link across services", fields)
	}
	if strings.Contains(fields, "baggage") {
		t.Fatalf("propagator fields %q: baggage must not be propagated", fields)
	}
}

// Init installs pulse's sampler at the rates the environment sets: OTEL_TRACE_SAMPLE_RATE for
// ordinary roots and OTEL_TRACE_BEACON_SAMPLE_RATE for beacons, each read and each routed to its
// own routes. A sampled call from another service is followed at any rate; a caller's sampled
// flag on a beacon is not.
func TestInitReadsBothSampleRates(t *testing.T) {
	for _, tc := range []struct {
		rate, beaconRate       string
		beacons, ordinaryRoots int // of 20 each, sampled
	}{
		{rate: "0", beaconRate: "1", beacons: 20, ordinaryRoots: 0},
		{rate: "1", beaconRate: "0", beacons: 0, ordinaryRoots: 20},
	} {
		t.Run("rate="+tc.rate+",beacon="+tc.beaconRate, func(t *testing.T) {
			resetOTelGlobals(t)
			t.Setenv("OTEL_SDK_DISABLED", "")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
			t.Setenv("OTEL_TRACE_SAMPLE_RATE", tc.rate)
			t.Setenv("OTEL_TRACE_BEACON_SAMPLE_RATE", tc.beaconRate)
			shutdown, err := Init(context.Background(), "svc", "production")
			if err != nil {
				t.Fatal(err)
			}

			tr := otel.GetTracerProvider().Tracer("test")
			var spans []oteltrace.Span
			start := func(parent context.Context, route string) oteltrace.Span {
				_, span := tr.Start(parent, "POST "+route,
					oteltrace.WithSpanKind(oteltrace.SpanKindServer), oteltrace.WithAttributes(semconv.HTTPRoute(route)))
				spans = append(spans, span)
				return span
			}
			sampled := func(route string) (n int) {
				for i := 0; i < 20; i++ {
					if start(context.Background(), route).SpanContext().IsSampled() {
						n++
					}
				}
				return n
			}
			beacons, ordinary := sampled("/api/v1/events"), sampled("/api/v1/sites/:id/stats")
			parent := remoteParentContext(t, callerChosenTraceID(), true)
			call, beaconUnderParent := start(parent, "/internal/admin/orgs/:id/members"), start(parent, "/api/v1/events")

			// Stop the provider before ending the spans, so nothing is exported to the dead endpoint.
			stopNow(t, shutdown)
			for _, s := range spans {
				s.End()
			}

			if beacons != tc.beacons || ordinary != tc.ordinaryRoots {
				t.Errorf("sampled %d of 20 beacon roots and %d of 20 ordinary roots; want %d and %d",
					beacons, ordinary, tc.beacons, tc.ordinaryRoots)
			}
			if !call.SpanContext().IsSampled() {
				t.Error("a sampled call from another service was dropped: its trace breaks here")
			}
			if tc.beacons == 0 && beaconUnderParent.SpanContext().IsSampled() {
				t.Error("a caller's sampled traceparent lifted the beacon ratio (OTEL_TRACE_BEACON_SAMPLE_RATE=0)")
			}
		})
	}
}

// TestInitExportsLabelledRedactedSpansAndLogsFailures runs Init against a collector of its own:
// what Init installs is what reaches the wire. Every span names its environment; the caller's
// identity, the literal URL and an error's URL secrets stay behind; and when the collector
// refuses a batch, Init's handler logs it.
func TestInitExportsLabelledRedactedSpansAndLogsFailures(t *testing.T) {
	resetOTelGlobals(t)
	logs := captureSlog(t)
	var (
		mu     sync.Mutex
		bodies [][]byte
		paths  = map[string]int{}
		refuse atomic.Bool
	)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse.Load() {
			http.Error(w, "refused by the test", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		paths[r.URL.Path]++
		mu.Unlock()
	}))
	defer collector.Close()
	t.Setenv("OTEL_SDK_DISABLED", "")
	// With the newline a value written from a file carries, and a path: the exporter must get the
	// URL Init resolved from the trimmed value. Given the raw one, WithEndpointURL fails to parse
	// it and the exporter falls back to its own reading of the environment, where the per-signal
	// variable below takes precedence and names another path.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", " "+collector.URL+"/collector-path\n")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.URL+"/sdk-env-fallback")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "") // the bytes below are matched uncompressed
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "")
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
	shutdown, err := Init(context.Background(), "pulse-backend", "staging")
	if err != nil {
		t.Fatal(err)
	}
	if h, ok := otel.GetErrorHandler().(*LogHandler); !ok || h.every != time.Minute {
		t.Errorf("Init's error handler is %T, want a *LogHandler logging at most once a minute", otel.GetErrorHandler())
	}

	// A request with its caller's identity on it, through the server middleware main installs.
	r := newTracedRouter()
	r.GET("/api/v1/invite-links/:code", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/invite-links/INVITE-SECRET?token=QUERY-SECRET", nil)
	req.RemoteAddr = "198.51.100.9:51000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("User-Agent", "AGENT-SECRET/1.0")
	r.ServeHTTP(httptest.NewRecorder(), req)
	// A failed uptime check, recorded as internal/uptime records one.
	failed := realURLError(t, "https://USER-SECRET:PASSWORD-SECRET@shop.example/health?api_key=KEY-SECRET#FRAGMENT-SECRET")
	_, check := otel.Tracer("test").Start(context.Background(), "uptime.CheckMonitor")
	check.RecordError(failed, oteltrace.WithStackTrace(true))
	check.SetStatus(codes.Error, failed.Error())
	check.End()

	tp, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	if !ok {
		t.Fatalf("Init installed %T, not the SDK's tracer provider", otel.GetTracerProvider())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tp.ForceFlush(ctx); err != nil {
		t.Fatalf("export to the test collector failed: %v", err)
	}
	mu.Lock()
	wire := bytes.Join(bodies, nil)
	if len(paths) != 1 || paths["/collector-path/v1/traces"] == 0 {
		t.Errorf("exports went to %v, want all of them to /collector-path/v1/traces, under the endpoint's path", paths)
	}
	mu.Unlock()
	for _, want := range [][]byte{
		otlpStringAttr(string(EnvironmentKey), "staging"),
		otlpStringAttr("deployment.environment.name", "staging"), // the literal key Tempo's label is made from
		otlpStringAttr("service.name", "pulse-backend"),
		[]byte("/api/v1/invite-links/:code"), // the route template is kept
		[]byte(`"https://shop.example/…"`),   // scheme and host; the path elided
		[]byte("*url.Error"),                 // and so is the exception's type
	} {
		if !bytes.Contains(wire, want) {
			t.Errorf("the export lacks %q", want)
		}
	}
	for _, leak := range []string{
		"INVITE-SECRET", "QUERY-SECRET", "198.51.100.9", "203.0.113.7", "AGENT-SECRET",
		"USER-SECRET", "PASSWORD-SECRET", "KEY-SECRET", "FRAGMENT-SECRET", "exception.stacktrace",
	} {
		if bytes.Contains(wire, []byte(leak)) {
			t.Errorf("the export carries %s", leak)
		}
	}

	// The last batch goes out with the shutdown, and the collector refuses it.
	refuse.Store(true)
	_, last := otel.Tracer("test").Start(context.Background(), "aggregator.Cycle")
	last.End()
	_ = shutdown(ctx)
	if !strings.Contains(logs.String(), ErrorMessage) {
		t.Fatalf("a refused export was not logged as %q:\n%s", ErrorMessage, logs)
	}
	if strings.Contains(logs.String(), "/collector-path") {
		t.Errorf("the export failure logged the collector's path, which can carry a credential:\n%s", logs)
	}
}

// TestInitPostsSpansToTracesPath runs the real exporter against a stand-in collector for the
// shape production uses, a base URL with no path, because the path it posts to is the SDK's
// decision: otlptracehttp v1.47 moved such a URL from /v1/traces to "/" under an unchanged call,
// and Tempo answers "/" with 404.
func TestInitPostsSpansToTracesPath(t *testing.T) {
	for _, tc := range []struct{ name, base, want string }{
		{"no path", "", "/v1/traces"},
		{"trailing slash", "/", "/v1/traces"},
		{"prefix", "/otlp", "/otlp/v1/traces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetOTelGlobals(t)
			posted := make(chan string, 16)
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posted <- r.Method + " " + r.URL.Path
			}))
			defer collector.Close()
			t.Setenv("OTEL_SDK_DISABLED", "")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL+tc.base)
			t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
			shutdown, err := Init(context.Background(), "pulse-backend", "production")
			if err != nil {
				t.Fatal(err)
			}
			_, span := otel.Tracer("test").Start(context.Background(), "aggregator.Cycle")
			span.End()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := shutdown(ctx); err != nil {
				t.Fatalf("shutdown, which flushes the span: %v", err)
			}
			select {
			case got := <-posted:
				if got != "POST "+tc.want {
					t.Fatalf("the exporter sent %q, want %q", got, "POST "+tc.want)
				}
			default:
				t.Fatal("no export reached the collector")
			}
		})
	}
}

func TestResourceCarriesEnvironment(t *testing.T) {
	res := Resource("iris-api", "staging")
	got := map[string]string{}
	for _, kv := range res.Attributes() {
		got[string(kv.Key)] = kv.Value.Emit()
	}
	if got["service.name"] != "iris-api" || got["deployment.environment.name"] != "staging" {
		t.Fatalf("resource attributes %v", got)
	}
}

func TestLogHandlerRateLimits(t *testing.T) {
	logs := captureSlog(t)
	h := NewLogHandler(time.Hour)
	for i := 0; i < 5; i++ {
		h.Handle(errors.New("export failed"))
	}
	if n := strings.Count(logs.String(), ErrorMessage); n != 1 {
		t.Fatalf("logged %d times in one interval, want 1:\n%s", n, logs)
	}
	h.last = time.Now().Add(-2 * time.Hour)
	h.Handle(errors.New("export failed"))
	if !strings.Contains(logs.String(), "suppressed_since_last=4") {
		t.Fatalf("suppressed count not reported:\n%s", logs)
	}
}

// The fourteen keys, written out: a key deleted from RedactedKeys fails here, and
// TestExportedSpansCarryNoRedactedKey proves every key the map does hold is stripped.
func TestRedactedKeysAreTheFourteen(t *testing.T) {
	want := []string{
		"client.address", "http.client_ip", "http.target", "http.url", "http.user_agent",
		"net.peer.ip", "net.sock.peer.addr", "net.sock.peer.port", "network.peer.address",
		"network.peer.port", "url.full", "url.path", "url.query", "user_agent.original",
	}
	var got []string
	for k := range RedactedKeys {
		got = append(got, string(k))
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("RedactedKeys = %v\nwant           %v", got, want)
	}
}

func TestExportedSpansCarryNoRedactedKey(t *testing.T) {
	for key := range RedactedKeys {
		t.Run(string(key), func(t *testing.T) {
			mem := tracetest.NewInMemoryExporter()
			tp := newProvider(mem, Resource("svc", "production"), sdktrace.AlwaysSample())
			_, span := tp.Tracer("t").Start(context.Background(), "GET /invite-links/:code",
				oteltrace.WithAttributes(attribute.String(string(key), "IDENTITY-SECRET"), semconv.HTTPRoute("/invite-links/:code")))
			span.AddEvent("retry", oteltrace.WithAttributes(attribute.String(string(key), "IDENTITY-SECRET")))
			span.End()
			got := flushOne(t, tp, mem)
			for _, kv := range got.Attributes {
				if kv.Key == key {
					t.Errorf("exported %s on the span: caller identity left the process", key)
				}
			}
			for _, ev := range got.Events {
				for _, kv := range ev.Attributes {
					if kv.Key == key {
						t.Errorf("exported %s on event %q: caller identity left the process", key, ev.Name)
					}
				}
			}
			if !hasAttr(got.Attributes, semconv.HTTPRouteKey) {
				t.Error("redaction dropped http.route, the route template a trace needs")
			}
		})
	}
}

// TestRedactCleansStatusAndExceptions: the uptime checker records a failed check's error twice,
// as the span's status and as an exception event, and net/http's *url.Error names the whole URL
// it failed on. Only the scheme, host and path of it leave the process, the exception's type is
// kept, and its stack trace is not.
func TestRedactCleansStatusAndExceptions(t *testing.T) {
	failed := realURLError(t, "https://USER-SECRET:PASSWORD-SECRET@shop.example/health?api_key=KEY-SECRET#FRAGMENT-SECRET")
	for _, s := range []string{"USER-SECRET", "KEY-SECRET", "FRAGMENT-SECRET"} {
		if !strings.Contains(failed.Error(), s) {
			t.Fatalf("setup: the *url.Error text %q lacks %s, so this test would prove nothing", failed, s)
		}
	}

	mem := tracetest.NewInMemoryExporter()
	tp := newProvider(mem, Resource("svc", "production"), sdktrace.AlwaysSample())
	_, span := tp.Tracer("t").Start(context.Background(), "uptime.CheckMonitor")
	span.RecordError(failed, oteltrace.WithStackTrace(true))
	span.SetStatus(codes.Error, failed.Error())
	span.End()
	got := flushOne(t, tp, mem)

	const cleaned = `Get "https://shop.example/…": dial tcp 192.0.2.1:443: connect: connection refused`
	if got.Status.Code != codes.Error || got.Status.Description != cleaned {
		t.Errorf("status = %v %q\nwant  Error %q", got.Status.Code, got.Status.Description, cleaned)
	}
	if len(got.Events) != 1 {
		t.Fatalf("exported %d events, want the one exception", len(got.Events))
	}
	ev := got.Events[0]
	attrs := map[attribute.Key]string{}
	for _, kv := range ev.Attributes {
		attrs[kv.Key] = kv.Value.Emit()
	}
	if attrs[semconv.ExceptionMessageKey] != cleaned {
		t.Errorf("exception.message = %q\nwant              %q", attrs[semconv.ExceptionMessageKey], cleaned)
	}
	if attrs[semconv.ExceptionTypeKey] != "*url.Error" {
		t.Errorf("exception.type = %q, want *url.Error: the type says what failed and must be kept", attrs[semconv.ExceptionTypeKey])
	}
	if _, ok := attrs[semconv.ExceptionStacktraceKey]; ok {
		t.Error("exception.stacktrace was exported")
	}
}

func TestStripURLSecrets(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"dial tcp 192.0.2.1:443: connect: connection refused", "dial tcp 192.0.2.1:443: connect: connection refused"},
		// *url.Error, as net/http's client returns it: the password masked, everything else verbatim.
		{`Get "https://monitor:***@shop.example/health?api_key=k#frag": EOF`, `Get "https://shop.example/…": EOF`},
		// A bare URL; punctuation that ends the sentence stays.
		{"failed to send to https://u:p@collector:4318/v1/traces?token=t: 400 Bad Request",
			"failed to send to https://collector:4318/…: 400 Bad Request"},
		{"cannot connect to postgres://pulse:hunter2@db:5432/pulse?sslmode=require.", "cannot connect to postgres://db:5432/…."},
		{"redis://:pass@cache:6379/0", "redis://cache:6379/…"},
		{"from https://a.example/x?s=1 to https://b.example/y#f", "from https://a.example/… to https://b.example/…"},
		// An @ in the query is not userinfo: the host is kept, the query goes.
		{"https://shop.example?email=jane@example.com", "https://shop.example"},
		// A quoted URL is taken whole, spaces and all.
		{`parse "https://shop.example/a b?api_key=k": oops`, `parse "https://shop.example/…": oops`},
		// A URL that does not parse keeps only its scheme: where its secrets end cannot be told.
		{`parse "http://user:pa?ss@host:abc/": invalid port`, `parse "http://(unparsable URL removed)": invalid port`},
		// A bare URL ends at whitespace only: a quote or an angle bracket inside its query no longer ends it
		// early and leaves the rest of the query, secret included, as plain text. A closing one stays.
		{"redirect to https://x.example/?a='b'&token=SECRET then", "redirect to https://x.example then"},
		{"see <https://x.example/p?q=a<b&token=SECRET>", "see <https://x.example/…>"},
		{"url='https://x.example/p?k=SECRET'", "url='https://x.example/…'"},
		// A token in the PATH: a webhook or ping URL keeps its secret there, so no path leaves.
		{`Post "https://hooks.slack.example/services/T0/B0/TOKENSECRET": dial tcp: i/o timeout`,
			`Post "https://hooks.slack.example/…": dial tcp: i/o timeout`},
	} {
		if got := stripURLSecrets(tc.in); got != tc.want {
			t.Errorf("stripURLSecrets(%q)\n = %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

// otelgin records a non-standard request method verbatim, and the server bounds it only by its
// 1 MB header limit: no attribute value leaves longer than attributeValueLimit (4096) characters,
// long enough for the code's longest SQL statement. The other limits stay the SDK's.
func TestExportedAttributeValuesAreBounded(t *testing.T) {
	want := sdktrace.NewSpanLimits()
	want.AttributeValueLengthLimit = 4096
	if got := spanLimits(); got != want {
		t.Errorf("spanLimits() = %+v\nwant          %+v", got, want)
	}

	mem := tracetest.NewInMemoryExporter()
	tp := newProvider(mem, Resource("svc", "production"), sdktrace.AlwaysSample())
	_, span := tp.Tracer("t").Start(context.Background(), "HTTP",
		oteltrace.WithAttributes(attribute.String("http.request.method_original", strings.Repeat("M", 100_000))))
	span.End()
	got := flushOne(t, tp, mem)
	for _, kv := range got.Attributes {
		if kv.Key == "http.request.method_original" {
			if n := len(kv.Value.AsString()); n != 4096 {
				t.Fatalf("exported a %d-character attribute value, want it truncated to 4096", n)
			}
			return
		}
	}
	t.Fatal("the attribute was not exported at all")
}

// resetOTelGlobals gives a test fresh otel globals, and fresh ones again when it ends. Putting
// back the values a test found is not a reset: otel's first default propagator and tracer
// provider DELEGATE, once and for good, to whatever is installed first, so a restored default
// went on answering with an earlier test's propagator (TestInitInstallsTraceContextOnly passed
// with an Init that registered none, whenever another test had run first).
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

// syncBuffer is a bytes.Buffer safe to write from the SDK's export goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureSlog sends the default slog logger to a buffer for the rest of the test.
func captureSlog(t *testing.T) *syncBuffer {
	t.Helper()
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

// stopNow stops a provider Init installed, bounded, before any span is exported to a collector
// that is not there.
func stopNow(t *testing.T, shutdown func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = shutdown(ctx)
}

// flushOne returns the one span tp exported to mem.
func flushOne(t *testing.T, tp *sdktrace.TracerProvider, mem *tracetest.InMemoryExporter) tracetest.SpanStub {
	t.Helper()
	if err := tp.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	spans := mem.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported %d spans, want 1", len(spans))
	}
	return spans[0]
}

func hasAttr(attrs []attribute.KeyValue, key attribute.Key) bool {
	for _, kv := range attrs {
		if kv.Key == key {
			return true
		}
	}
	return false
}

// failingTransport fails every request the way a dial to a closed port fails.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("dial tcp 192.0.2.1:443: connect: connection refused")
}

// realURLError is the error net/http's client returns for a request to target that fails: a
// *url.Error naming the URL, as the uptime checker gets it.
func realURLError(t *testing.T, target string) error {
	t.Helper()
	_, err := (&http.Client{Transport: failingTransport{}}).Get(target)
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("setup: %T (%v) is not a *url.Error", err, err)
	}
	return err
}

// otlpStringAttr is the protobuf encoding OTLP gives the attribute key=value (a KeyValue whose
// AnyValue holds a string_value), so a test can find the pair in an export body as bytes.
func otlpStringAttr(key, value string) []byte {
	anyValue := append([]byte{0x0a}, binary.AppendUvarint(nil, uint64(len(value)))...) // string_value = 1
	anyValue = append(anyValue, value...)
	kv := append([]byte{0x0a}, binary.AppendUvarint(nil, uint64(len(key)))...) // key = 1
	kv = append(kv, key...)
	kv = append(kv, 0x12) // value = 2
	kv = binary.AppendUvarint(kv, uint64(len(anyValue)))
	return append(kv, anyValue...)
}

// ---- Pulse's sampler (INFRA-77) ----

// traceIDWithUpperBytes builds a 16-byte TraceID whose bytes [8:16] are all b. Those are the
// ONLY bytes TraceIDRatioBased reads (vendor/go.opentelemetry.io/otel/sdk/trace/sampling.go:
// binary.BigEndian.Uint64(p.TraceID[8:16])>>1), so a test can pin a sample/drop decision
// exactly instead of relying on chance across random IDs.
func traceIDWithUpperBytes(b byte) oteltrace.TraceID {
	var id oteltrace.TraceID
	for i := 8; i < 16; i++ {
		id[i] = b
	}
	return id
}

// callerChosenTraceID is a valid trace id whose bytes [8:16] are all zero: TraceIDRatioBased
// samples it at any positive rate, which is what a caller who writes its own traceparent picks.
func callerChosenTraceID() oteltrace.TraceID {
	return oteltrace.TraceID{0x0a, 0xf7, 0x65, 0x19, 0x16, 0xcd, 0x43, 0xdd}
}

// fixedDraw is a sampler's randomness that always returns v.
func fixedDraw(v float64) func() float64 { return func() float64 { return v } }

// noDraw is the randomness for a sampler that must not draw: every span it sees has a trace id
// this service chose, which decides. A call means the sampler drew where it should have hashed.
func noDraw(t *testing.T) func() float64 {
	return func() float64 {
		t.Helper()
		t.Fatal("the sampler drew for a span whose trace id is this service's own")
		return 0
	}
}

func routeAttrs(route string) []attribute.KeyValue {
	return []attribute.KeyValue{semconv.HTTPRoute(route)}
}

func localParentContext(sampled bool) context.Context {
	var flags oteltrace.TraceFlags
	if sampled {
		flags = oteltrace.FlagsSampled
	}
	sc := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    traceIDWithUpperBytes(0x01),
		SpanID:     oteltrace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		TraceFlags: flags,
		Remote:     false, // a Local*Sampled/NotSampled branch, not the Remote* one
	})
	return oteltrace.ContextWithSpanContext(context.Background(), sc)
}

// remoteParentContext is a parent as otelgin extracts it from a caller's traceparent header:
// remote, carrying whatever sampled flag the caller chose to send. It must be VALID: ParentBased
// treats an invalid parent (an all-zero TraceID, e.g. traceIDWithUpperBytes(0x00)) as no parent
// at all, and the test would then exercise the root sampler instead of the remote-parent rules.
func remoteParentContext(t *testing.T, traceID oteltrace.TraceID, sampled bool) context.Context {
	t.Helper()
	var flags oteltrace.TraceFlags
	if sampled {
		flags = oteltrace.FlagsSampled
	}
	sc := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     oteltrace.SpanID{8, 7, 6, 5, 4, 3, 2, 1},
		TraceFlags: flags,
		Remote:     true,
	})
	if !sc.IsValid() {
		t.Fatalf("setup: remote parent %s is not a valid span context", traceID)
	}
	return oteltrace.ContextWithRemoteSpanContext(context.Background(), sc)
}

// 1. A parentless CLIENT root (otelsql/redisotel with nothing above it) is always dropped,
// even at 100% — this is unconditional, not ratio-based.
func TestRootSampler_ParentlessClientSpanDropped(t *testing.T) {
	s := newRootSampler(1.0, 1.0, noDraw(t))
	p := sdktrace.SamplingParameters{
		ParentContext: context.Background(),
		TraceID:       traceIDWithUpperBytes(0x00),
		Kind:          oteltrace.SpanKindClient,
	}
	if got := s.ShouldSample(p); got.Decision != sdktrace.Drop {
		t.Fatalf("parentless CLIENT root: got %v, want Drop", got.Decision)
	}
}

// 2. A beacon-route root is sampled at OTEL_TRACE_BEACON_SAMPLE_RATE, deterministically by
// TraceID, independent of the general rate.
func TestRootSampler_BeaconRouteSampledAtItsOwnRatio(t *testing.T) {
	s := newRootSampler(1.0 /* rate */, 0.5 /* beaconRate */, noDraw(t))

	// x = traceID[8:16] (big-endian) >> 1; the 0.5 bound is 1<<62.
	lowID := sdktrace.SamplingParameters{ // x == 0: always below any positive bound
		ParentContext: context.Background(),
		TraceID:       traceIDWithUpperBytes(0x00),
		Kind:          oteltrace.SpanKindServer,
		Attributes:    routeAttrs("/api/v1/events"),
	}
	highID := sdktrace.SamplingParameters{ // x just under 1<<63: always above the 0.5 bound
		ParentContext: context.Background(),
		TraceID:       traceIDWithUpperBytes(0xFF),
		Kind:          oteltrace.SpanKindServer,
		Attributes:    routeAttrs("/api/v1/engagement"),
	}

	if got := s.ShouldSample(lowID); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("beacon root, low TraceID, beaconRate 0.5: got %v, want RecordAndSample", got.Decision)
	}
	if got := s.ShouldSample(highID); got.Decision != sdktrace.Drop {
		t.Errorf("beacon root, high TraceID, beaconRate 0.5: got %v, want Drop", got.Decision)
	}

	// Determinism: TraceIDRatioBased is a pure function of the TraceID bytes, never a coin
	// flip, so the SAME id must land on the SAME decision every time it is evaluated.
	if again := s.ShouldSample(lowID); again.Decision != sdktrace.RecordAndSample {
		t.Errorf("beacon sampling is not deterministic: repeat call got %v, want RecordAndSample", again.Decision)
	}

	// The SAME high TraceID on a NON-beacon route is sampled at the full `rate` (1.0),
	// proving the thin ratio applies only to beacon routes, never globally.
	nonBeacon := highID
	nonBeacon.Attributes = routeAttrs("/api/v1/sites/abc/stats")
	if got := s.ShouldSample(nonBeacon); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("non-beacon root, same high TraceID, rate 1.0: got %v, want RecordAndSample", got.Decision)
	}
}

// 3. Dashboard/API/job roots keep OTEL_TRACE_SAMPLE_RATE's unchanged, complete-by-default
// meaning — proven with a TraceID that WOULD be dropped if ever mistaken for a beacon root.
func TestRootSampler_DashboardAndJobRootsStayAtFullRate(t *testing.T) {
	s := newRootSampler(1.0, 0.0, noDraw(t)) // beaconRate 0 so this test fails loudly if misclassified

	for _, name := range []string{"aggregator.Cycle", "uptime.CheckMonitor", "cerberus.ScoreEvent"} {
		p := sdktrace.SamplingParameters{
			ParentContext: context.Background(),
			TraceID:       traceIDWithUpperBytes(0xFF),
			Kind:          oteltrace.SpanKindInternal,
			Name:          name,
		}
		if got := s.ShouldSample(p); got.Decision != sdktrace.RecordAndSample {
			t.Errorf("%s: got %v, want RecordAndSample at rate 1.0", name, got.Decision)
		}
	}

	dashboard := sdktrace.SamplingParameters{
		ParentContext: context.Background(),
		TraceID:       traceIDWithUpperBytes(0xFF),
		Kind:          oteltrace.SpanKindServer,
		Attributes:    routeAttrs("/api/v1/sites/:id/stats"),
	}
	if got := s.ShouldSample(dashboard); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("dashboard root: got %v, want RecordAndSample", got.Decision)
	}
}

// 3b. A request that matched no route — otelgin records http.route "" — is sampled at the
// beacon ratio, like a beacon: one span per request, made by anyone, before any rate limit. A
// span with no http.route at all (a job) is not that, and keeps the full rate.
func TestRootSampler_UnmatchedRouteSampledAtTheBeaconRatio(t *testing.T) {
	s := newRootSampler(1.0, 0.5, noDraw(t))
	unmatched := func(id byte) sdktrace.SamplingParameters {
		return sdktrace.SamplingParameters{
			ParentContext: context.Background(),
			TraceID:       traceIDWithUpperBytes(id),
			Kind:          oteltrace.SpanKindServer,
			Attributes:    routeAttrs(""),
		}
	}
	if got := s.ShouldSample(unmatched(0x00)); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("unmatched root, low TraceID, beaconRate 0.5: got %v, want RecordAndSample", got.Decision)
	}
	if got := s.ShouldSample(unmatched(0xFF)); got.Decision != sdktrace.Drop {
		t.Errorf("unmatched root, high TraceID, beaconRate 0.5: got %v, want Drop (the full rate traced it)", got.Decision)
	}
	job := sdktrace.SamplingParameters{
		ParentContext: context.Background(),
		TraceID:       traceIDWithUpperBytes(0xFF),
		Kind:          oteltrace.SpanKindInternal,
	}
	if got := s.ShouldSample(job); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("job root without http.route: got %v, want RecordAndSample at rate 1.0", got.Decision)
	}
}

// 4. A child of a sampled LOCAL parent is sampled — including a CLIENT-kind child, proving
// rule 1 is a ROOT-only rule: ParentBased must never reach rootSampler for a span whose parent
// is in this process.
func TestTraceSampler_ChildOfSampledParentIsSampled(t *testing.T) {
	sampler := newTraceSampler(0.0, 0.0, noDraw(t)) // root alone would drop everything
	p := sdktrace.SamplingParameters{
		ParentContext: localParentContext(true),
		TraceID:       traceIDWithUpperBytes(0xFF),
		Kind:          oteltrace.SpanKindClient,
	}
	if got := sampler.ShouldSample(p); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("child of sampled parent: got %v, want RecordAndSample", got.Decision)
	}
}

// 5. A child of an unsampled LOCAL parent is dropped, even though the root sampler alone would
// keep everything — proving ParentBased's own NeverSample default governs here, not rootSampler.
func TestTraceSampler_ChildOfUnsampledParentIsDropped(t *testing.T) {
	sampler := newTraceSampler(1.0, 1.0, noDraw(t))
	p := sdktrace.SamplingParameters{
		ParentContext: localParentContext(false),
		TraceID:       traceIDWithUpperBytes(0x00),
		Kind:          oteltrace.SpanKindClient,
	}
	if got := sampler.ShouldSample(p); got.Decision != sdktrace.Drop {
		t.Errorf("child of unsampled parent: got %v, want Drop", got.Decision)
	}
}

// thinRoutes are the routes sampled at the beacon rate: the three beacons, and "" (no route).
var thinRoutes = []string{"/api/v1/events", "/api/v1/metrics", "/api/v1/engagement", ""}

// 6. A parent that arrives from another process UNSAMPLED is decided afresh by the root sampler
// (INFRA-96): any client can send traceparent with sampled=0, and honouring it would let a caller
// switch tracing off for its own requests. On a thin route the caller's trace id — here one that
// TraceIDRatioBased samples at any rate — does not decide: a draw at the beacon rate does.
func TestTraceSampler_RemoteUnsampledParentIsDecidedAfresh(t *testing.T) {
	id := callerChosenTraceID()
	server := func(route string) sdktrace.SamplingParameters {
		return sdktrace.SamplingParameters{
			ParentContext: remoteParentContext(t, id, false),
			TraceID:       id,
			Kind:          oteltrace.SpanKindServer,
			Attributes:    routeAttrs(route),
		}
	}
	if got := newTraceSampler(1.0, 0.0, noDraw(t)).ShouldSample(server("/api/v1/sites/:id/stats")); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("remote sampled=0 parent, rate 1.0: got %v, want RecordAndSample (a caller switched tracing off)", got.Decision)
	}
	if got := newTraceSampler(0.0, 1.0, noDraw(t)).ShouldSample(server("/api/v1/sites/:id/stats")); got.Decision != sdktrace.Drop {
		t.Errorf("remote sampled=0 parent, rate 0: got %v, want Drop", got.Decision)
	}
	for _, route := range thinRoutes {
		if got := newTraceSampler(1.0, 0.01, fixedDraw(0.5)).ShouldSample(server(route)); got.Decision != sdktrace.Drop {
			t.Errorf("remote sampled=0 parent on thin route %q, beaconRate 0.01, draw 0.5: got %v, want Drop (the caller's trace id decided)", route, got.Decision)
		}
		if got := newTraceSampler(0.0, 0.01, fixedDraw(0.005)).ShouldSample(server(route)); got.Decision != sdktrace.RecordAndSample {
			t.Errorf("remote sampled=0 parent on thin route %q, beaconRate 0.01, draw 0.005: got %v, want RecordAndSample (the beacon rate must decide)", route, got.Decision)
		}
	}
}

// 7. A parent that arrives from another process SAMPLED is followed, so a call from another
// traced service joins that trace even where this service's own rate would drop the root;
// except on a thin route, where neither the caller's flag nor its trace id lifts the beacon
// ratio: a draw at the beacon rate decides.
func TestTraceSampler_RemoteSampledParentIsFollowedExceptOnThinRoutes(t *testing.T) {
	id := callerChosenTraceID()
	server := func(route string) sdktrace.SamplingParameters {
		return sdktrace.SamplingParameters{
			ParentContext: remoteParentContext(t, id, true),
			TraceID:       id,
			Kind:          oteltrace.SpanKindServer,
			Attributes:    routeAttrs(route),
		}
	}
	s := newTraceSampler(0.0, 0.01, fixedDraw(0.5)) // the root alone drops every ordinary span
	if got := s.ShouldSample(server("/internal/admin/orgs/:id/members")); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("remote sampled parent, rate 0: got %v, want RecordAndSample (the caller's trace breaks here)", got.Decision)
	}
	for _, route := range thinRoutes {
		if got := s.ShouldSample(server(route)); got.Decision != sdktrace.Drop {
			t.Errorf("remote sampled parent on thin route %q, beaconRate 0.01, draw 0.5: got %v, want Drop (a caller lifted the beacon ratio)", route, got.Decision)
		}
	}
	// The beacon rate still decides, rather than a blanket drop.
	if got := newTraceSampler(0.0, 0.01, fixedDraw(0.005)).ShouldSample(server("/api/v1/events")); got.Decision != sdktrace.RecordAndSample {
		t.Errorf("remote sampled parent on a beacon route, beaconRate 0.01, draw 0.005: got %v, want RecordAndSample", got.Decision)
	}
}

// 8. With neither variable set, the sampler is INFRA-77's: every ordinary root, one beacon in a
// hundred. A one-character change to either default fails here.
func TestTraceSamplerDefaults(t *testing.T) {
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
	t.Setenv("OTEL_TRACE_BEACON_SAMPLE_RATE", "")
	const root = "CipheraRootSampler{TraceIDRatioBased{1},thin routes:TraceIDRatioBased{0.01},thin routes under a remote parent:Draw{0.01}}"
	const want = "ParentBased{root:" + root + ",remoteParentSampled:FollowRemoteSampledParent{thin routes:" + root + "}," +
		"remoteParentNotSampled:" + root + ",localParentSampled:AlwaysOnSampler,localParentNotSampled:AlwaysOffSampler}"
	if got := traceSampler().Description(); got != want {
		t.Fatalf("traceSampler() with no rate set:\n got  %s\n want %s", got, want)
	}
}

// 8b. The draw that decides a thin span under a remote parent is a real one, at the beacon rate:
// 20,000 such spans through the sampler Init installs, at its default 1%, are expected to sample
// 200, with a standard deviation of 14. The bounds sit seven deviations away (a false failure
// about once in 10^11 runs), while a draw that always or never samples lands on 20,000 or 0.
func TestTraceSamplerDrawsAtTheBeaconRate(t *testing.T) {
	t.Setenv("OTEL_TRACE_SAMPLE_RATE", "")
	t.Setenv("OTEL_TRACE_BEACON_SAMPLE_RATE", "")
	s := traceSampler()
	p := sdktrace.SamplingParameters{
		ParentContext: remoteParentContext(t, callerChosenTraceID(), true),
		TraceID:       callerChosenTraceID(),
		Kind:          oteltrace.SpanKindServer,
		Attributes:    routeAttrs("/api/v1/events"),
	}
	sampled := 0
	for i := 0; i < 20_000; i++ {
		if s.ShouldSample(p).Decision == sdktrace.RecordAndSample {
			sampled++
		}
	}
	if sampled < 100 || sampled > 300 {
		t.Fatalf("sampled %d of 20,000 remote-parented beacons with the caller's chosen trace id, want about 200 (1%%)", sampled)
	}
}

// 9. An invalid env value falls back to the default AND logs the fallback; an unset one falls
// back silently (expected, documented behaviour, not an error).
func TestSampleRateFromEnv(t *testing.T) {
	const envName = "OTEL_TRACE_SAMPLE_RATE_TEST_XYZ"

	cases := []struct {
		name    string
		value   string
		unset   bool
		want    float64
		wantLog bool
	}{
		{name: "unset", unset: true, want: 0.42},
		{name: "valid mid", value: "0.25", want: 0.25},
		{name: "valid boundary zero", value: "0", want: 0},
		{name: "valid boundary one", value: "1", want: 1},
		{name: "unparsable", value: "oen", want: 0.42, wantLog: true},
		{name: "negative", value: "-0.5", want: 0.42, wantLog: true},
		{name: "above one", value: "1.5", want: 0.42, wantLog: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unset {
				if err := os.Unsetenv(envName); err != nil {
					t.Fatalf("os.Unsetenv(%q): %v", envName, err)
				}
			} else {
				t.Setenv(envName, tc.value)
			}

			logs := captureSlog(t)
			got := sampleRateFromEnv(envName, 0.42)
			if got != tc.want {
				t.Errorf("sampleRateFromEnv(%q=%q) = %v, want %v", envName, tc.value, got, tc.want)
			}

			loggedEnv := strings.Contains(logs.String(), envName)
			if loggedEnv != tc.wantLog {
				t.Errorf("sampleRateFromEnv(%q=%q): logged env name = %v, want %v\nlog: %s",
					envName, tc.value, loggedEnv, tc.wantLog, logs)
			}
			if tc.wantLog && !strings.Contains(logs.String(), "invalid sample rate") {
				t.Errorf("expected an 'invalid sample rate' warning for %q, got: %s", tc.value, logs)
			}
		})
	}
}

func TestRouteAttr(t *testing.T) {
	if _, ok := routeAttr(nil); ok {
		t.Error("routeAttr(nil) should not find a route")
	}
	if _, ok := routeAttr([]attribute.KeyValue{attribute.String("other.key", "x")}); ok {
		t.Error("routeAttr should not match an unrelated attribute key")
	}
	attrs := []attribute.KeyValue{attribute.String("other.key", "x"), semconv.HTTPRoute("/api/v1/events")}
	route, ok := routeAttr(attrs)
	if !ok || route != "/api/v1/events" {
		t.Errorf("routeAttr(...) = (%q, %v), want (\"/api/v1/events\", true)", route, ok)
	}
}

// Error text has no SDK limit: a status description or an exception message longer than the cap
// is cut to attributeValueLimit characters, whole characters only, after its URLs are cleaned.
// TestAnInvalidByteNeverCostsTheBatch exports, through the real OTLP/HTTP exporter, a clean span
// beside one whose status, exception and attributes carry invalid UTF-8. proto3 strings refuse
// invalid UTF-8 at marshal time, so before validUTF8/capTo that one span cost the whole batch, the
// clean span with it; now both arrive and the bad bytes are U+FFFD.
func TestAnInvalidByteNeverCostsTheBatch(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
	}))
	defer collector.Close()
	exp, err := otlptracehttp.New(context.Background(),
		otlptracehttp.WithEndpointURL(collector.URL+"/v1/traces"), otlptracehttp.WithCompression(otlptracehttp.NoCompression))
	if err != nil {
		t.Fatal(err)
	}
	tp := newProvider(exp, Resource("svc", "production"), sdktrace.AlwaysSample())
	_, clean := tp.Tracer("t").Start(context.Background(), "clean-span")
	clean.End()
	_, dirty := tp.Tracer("t").Start(context.Background(), "dirty-span", oteltrace.WithAttributes(
		attribute.String("dirty.attr", "a\xffb"), attribute.StringSlice("dirty.list", []string{"ok", "c\xfed"})))
	dirty.RecordError(errors.New("upstream said \xff\xfe"))
	dirty.SetStatus(codes.Error, "upstream said \xff")
	dirty.End()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tp.ForceFlush(ctx); err != nil {
		t.Errorf("flush: %v", err)
	}
	_ = tp.Shutdown(ctx)
	mu.Lock()
	defer mu.Unlock()
	wire := bytes.Join(bodies, nil)
	for _, want := range []string{"clean-span", "dirty-span", "a\uFFFDb", "c\uFFFDd", "upstream said \uFFFD"} {
		if !bytes.Contains(wire, []byte(want)) {
			t.Errorf("the collector never received %q (%d request(s), %d bytes)", want, len(bodies), len(wire))
		}
	}
}

// The text TraceExportFailing's Loki rule matches (Infra Kubernetes/workloads/loki/rules/ciphera-logs.yaml):
// changing the constant passes every other test and silences the alert.
func TestErrorMessageIsTheLokiRulesLiteral(t *testing.T) {
	if ErrorMessage != "opentelemetry error, traces may be lost" {
		t.Fatalf("ErrorMessage = %q; the Loki rule TraceExportFailing matches the old text: change both", ErrorMessage)
	}
}

func TestErrorTextIsBounded(t *testing.T) {
	long := "boom " + strings.Repeat("é", 10_000)
	if got := capText(long); utf8.RuneCountInString(got) != attributeValueLimit || !utf8.ValidString(got) {
		t.Fatalf("capText kept %d characters (valid UTF-8: %v), want %d", utf8.RuneCountInString(got), utf8.ValidString(got), attributeValueLimit)
	}
	if got := capText("short"); got != "short" {
		t.Fatalf("capText changed a short text: %q", got)
	}

	mem := tracetest.NewInMemoryExporter()
	tp := newProvider(mem, Resource("svc", "production"), sdktrace.AlwaysSample())
	_, span := tp.Tracer("t").Start(context.Background(), "op")
	span.RecordError(errors.New(long))
	span.SetStatus(codes.Error, long)
	span.End()
	got := flushOne(t, tp, mem)
	if n := utf8.RuneCountInString(got.Status.Description); n != attributeValueLimit {
		t.Errorf("status description kept %d characters, want %d", n, attributeValueLimit)
	}
	for _, ev := range got.Events {
		for _, kv := range ev.Attributes {
			if kv.Key == semconv.ExceptionMessageKey {
				if n := utf8.RuneCountInString(kv.Value.AsString()); n != attributeValueLimit {
					t.Errorf("exception.message kept %d characters, want %d", n, attributeValueLimit)
				}
			}
		}
	}
}
