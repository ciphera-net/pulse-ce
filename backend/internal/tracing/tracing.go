// Package tracing configures OpenTelemetry tracing and the HTTP server middleware.
//
// SHARED SETUP, PULSE'S OWN SAMPLER AND SERVER MIDDLEWARE. Init, EndpointURL, Redact, Resource
// and LogHandler are the estate's shared tracing setup (INFRA-91, 29-09-2026), copied into iris,
// warden-backend, ciphera-link, website-backend, pulse-backend, id-backend and captcha-backend.
// Design and the measurements behind each choice: an internal note
// This copy is NOT byte-identical to the other six (re-landed on main 27-10-2026):
//   - it samples with pulse's own sampler (INFRA-77, traceSampler below), which the shared
//     ratio-only Sampler would undo, and a set but invalid sample rate is logged and replaced by
//     its default rather than refused;
//   - its HTTP server middleware is ServerMiddleware, not the shared Middleware: a public request
//     never joins its caller's trace, and the anonymous report routes get no span (PULSE-133);
//   - four hardenings of shared parts were made here first (27-10-2026) and are not yet in the
//     other six: Redact also cleans status descriptions and exception events, attribute values
//     are bounded (spanLimits), EndpointURL trims surrounding whitespace, and neither the boot log
//     nor a refusal repeats the endpoint beyond scheme://host[:port].
//
// A change to the shared parts belongs in all seven copies; the sampler and ServerMiddleware are
// pulse's alone.
//
// What it fixes, each measured on 29-09-2026:
//   - No silent fallback. The old code used "localhost:4318" when OTEL_EXPORTER_OTLP_ENDPOINT
//     was unset. That string has no scheme, so net/url reads "localhost" as the scheme, the
//     exporter gets an empty host, Init succeeds, and every export fails later on a background
//     goroutine ("http: no Host in request URL"). Now a missing or malformed endpoint is an
//     error the caller refuses to start on; OTEL_SDK_DISABLED=true is the only way to run
//     without tracing, and it says so.
//   - Traces link across services. Nothing registered a propagator, and the global default is
//     a no-op, so no traceparent header was ever sent or read: every call between two traced
//     services appeared as a disconnected "virtual node" in Tempo's service graph.
//   - Staging is labelled. Every span carries deployment.environment.name, so a staging
//     deployment's spans no longer merge into production's service.
//   - No client IPs, user agents or literal URLs leave the process. otelgin puts the first
//     X-Forwarded-For entry (the caller's real IP), the peer address and the User-Agent on every
//     server span, and the literal url.path — which carries whatever a route takes as a path
//     parameter. Measured in Tempo on 29-09: id-backend login spans carried public client IPs on
//     60 of 60; every span carried a User-Agent; and 16 pulse-backend spans carried live invite
//     codes (/invite-links/:code, a bearer capability), all kept 14 days. They are stripped
//     before export. The route TEMPLATE (http.route, and the span name) is kept. Error text is
//     cleaned too: a *url.Error names the whole URL it failed on, query string included.
//   - Export failures are visible, in the service's own log, at most once a minute.
package tracing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/edition"
)

// EnvironmentKey is the resource attribute that tells production spans from staging ones.
// Tempo's metrics generator carries it as the deployment_environment_name label.
const EnvironmentKey = attribute.Key("deployment.environment.name")

// ErrorMessage is logged, at most once a minute, whenever the SDK reports an error — almost
// always a failed export. The Loki rule TraceExportFailing matches this exact text.
const ErrorMessage = "opentelemetry error, traces may be lost"

// Init installs the global tracer provider, the W3C trace-context propagator and an error
// handler that logs. The returned function flushes and stops the provider; bound its context,
// because against an unreachable collector each batch export waits out its own timeout.
//
// It returns an error, and the caller must refuse to start, when tracing is wanted but cannot
// work: OTEL_EXPORTER_OTLP_ENDPOINT unset or not an http(s) URL with a host.
// OTEL_SDK_DISABLED=true turns tracing off explicitly (local development, tests) and returns a
// no-op. The sample rates are pulse's own (traceSampler): a set but invalid
// OTEL_TRACE_SAMPLE_RATE or OTEL_TRACE_BEACON_SAMPLE_RATE is logged and replaced by its
// default, never a refusal to start (INFRA-77).
func Init(ctx context.Context, service, environment string) (func(context.Context) error, error) {
	if disabled, _ := strconv.ParseBool(os.Getenv("OTEL_SDK_DISABLED")); disabled {
		slog.Info("tracing disabled by OTEL_SDK_DISABLED", "service", service)
		return func(context.Context) error { return nil }, nil
	}
	// * A Community Edition install traces only when its operator names a collector: tracing is Cloud's own
	// * operations, and a self-hosted server must not refuse to start for want of one.
	if edition.IsCommunity() && strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) == "" {
		slog.Info("tracing off: OTEL_EXPORTER_OTLP_ENDPOINT is not set", "service", service)
		return func(context.Context) error { return nil }, nil
	}
	if service == "" || environment == "" {
		return nil, errors.New("tracing: service and environment must both be named")
	}
	endpoint, err := EndpointURL(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if err != nil {
		return nil, err
	}
	// WithEndpointURL uses the URL's path as given, so endpoint already names /v1/traces.
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint))
	if err != nil {
		return nil, fmt.Errorf("tracing: exporter: %w", err)
	}
	tp := newProvider(exporter, Resource(service, environment), traceSampler())
	otel.SetTracerProvider(tp)
	// Trace context only. Baggage is deliberately not propagated: nothing here reads it, and a
	// public client's baggage header would otherwise be forwarded to internal services.
	otel.SetTextMapPropagator(propagation.TraceContext{})
	otel.SetErrorHandler(NewLogHandler(time.Minute))
	slog.Info("tracing enabled", "service", service, "environment", environment, "endpoint", collectorOrigin(endpoint))
	return tp.Shutdown, nil
}

// newProvider batches spans to the exporter through Redact, so no span leaves unredacted, and
// bounds every attribute value (spanLimits).
func newProvider(exporter sdktrace.SpanExporter, res *resource.Resource, sampler sdktrace.Sampler) *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(Redact(exporter)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler),
		sdktrace.WithRawSpanLimits(spanLimits()),
	)
}

// attributeValueLimit is the longest string a span keeps, in characters: attribute values (the
// SDK truncates them), status descriptions and exception messages (capText). 4096 because otelsql
// records the SQL text as db.statement, and a cap of 256 cut a large share of the code's statements
// (27-10-2026). Most fit whole at 4096; one built longer at run time (a long IN-list, generated
// filters) is cut at the cap (a review on 29-10-2026 found one). Measure before changing it.
const attributeValueLimit = 4096

// spanLimits are the SDK's defaults (NewSpanLimits, which the OTEL_SPAN_*_LIMIT variables can
// change) except the attribute value length, which is attributeValueLimit whatever the
// environment says. The SDK's own default is unlimited, and some values are the caller's own
// bytes: otelgin records a non-standard request method verbatim as http.request.method_original,
// bounded only by the HTTP server's 1 MB header limit. Nothing a trace is read for — a route
// template, a method, a status, a SQL statement — comes near the limit.
func spanLimits() sdktrace.SpanLimits {
	limits := sdktrace.NewSpanLimits()
	limits.AttributeValueLengthLimit = attributeValueLimit
	return limits
}

// RedactedKeys are removed from every span before export: who the caller is, and the literal
// URL, as opposed to the route they asked for. A path parameter is whatever a route takes —
// an invite code, a report token, a visitor key — and no instrumentation knows which are
// secret; http.route (the template, e.g. /invite-links/:code) says everything a trace needs.
// Current semconv names first, then the pre-1.20 names older instrumentation still emits.
var RedactedKeys = map[attribute.Key]struct{}{
	"client.address":       {},
	"network.peer.address": {},
	"network.peer.port":    {},
	"user_agent.original":  {},
	"url.path":             {},
	"url.full":             {},
	"url.query":            {},
	"http.client_ip":       {},
	"http.user_agent":      {},
	"http.url":             {},
	"http.target":          {},
	"net.peer.ip":          {},
	"net.sock.peer.addr":   {},
	"net.sock.peer.port":   {},
}

// Redact wraps an exporter so the spans it sends carry none of RedactedKeys, on the span or on
// any of its events, and of any URL in the status description or an exception's message only its
// scheme and host (stripURLSecrets).
func Redact(e sdktrace.SpanExporter) sdktrace.SpanExporter { return redactingExporter{e} }

type redactingExporter struct{ sdktrace.SpanExporter }

func (e redactingExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, s := range spans {
		out[i] = redactedSpan{s}
	}
	return e.SpanExporter.ExportSpans(ctx, out)
}

// redactedSpan embeds the SDK's span, which satisfies ReadOnlySpan's unexported method, and
// overrides what an exporter reads that can carry a caller's identity or a secret: the
// attributes, the events and the status.
type redactedSpan struct{ sdktrace.ReadOnlySpan }

func (s redactedSpan) Attributes() []attribute.KeyValue {
	in := s.ReadOnlySpan.Attributes()
	out := make([]attribute.KeyValue, 0, len(in))
	for _, kv := range in {
		if _, drop := RedactedKeys[kv.Key]; !drop {
			out = append(out, validUTF8(kv))
		}
	}
	return out
}

// validUTF8 replaces every invalid UTF-8 sequence in a string or string-slice value with U+FFFD.
// The OTLP exporter marshals attribute strings as proto3 strings, so ONE invalid byte in any
// span's attribute fails the whole export batch (up to 512 spans, healthy ones included), with one
// "traces may be lost" line to show for it.
func validUTF8(kv attribute.KeyValue) attribute.KeyValue {
	switch kv.Value.Type() {
	case attribute.STRING:
		if v := kv.Value.AsString(); !utf8.ValidString(v) {
			return kv.Key.String(strings.ToValidUTF8(v, "\uFFFD"))
		}
	case attribute.STRINGSLICE:
		vs, changed := kv.Value.AsStringSlice(), false
		for i, v := range vs {
			if !utf8.ValidString(v) {
				vs[i], changed = strings.ToValidUTF8(v, "\uFFFD"), true
			}
		}
		if changed {
			return kv.Key.StringSlice(vs)
		}
	}
	return kv
}

// Status keeps the code and cleans the description, where instrumentation puts err.Error():
// otelgin (a handler's c.Error), otelhttp and redisotel, and the uptime checker, whose
// *url.Error names the customer's monitor URL, query string included.
func (s redactedSpan) Status() sdktrace.Status {
	st := s.ReadOnlySpan.Status()
	st.Description = cleanText(st.Description)
	return st
}

// Events drops RedactedKeys from every event and cleans exceptions (span.RecordError):
// exception.message loses its URLs' credentials, queries and fragments as the status does,
// exception.stacktrace is dropped (a span's name and its exception.type say where; a stack is
// large and says what the code looks like), and exception.type is kept.
func (s redactedSpan) Events() []sdktrace.Event {
	in := s.ReadOnlySpan.Events()
	if len(in) == 0 {
		return in
	}
	out := make([]sdktrace.Event, len(in))
	for i, ev := range in {
		attrs := make([]attribute.KeyValue, 0, len(ev.Attributes))
		for _, kv := range ev.Attributes {
			if _, drop := RedactedKeys[kv.Key]; drop || kv.Key == semconv.ExceptionStacktraceKey {
				continue
			}
			if kv.Key == semconv.ExceptionMessageKey && kv.Value.Type() == attribute.STRING {
				kv = semconv.ExceptionMessageKey.String(cleanText(kv.Value.AsString()))
			}
			attrs = append(attrs, validUTF8(kv))
		}
		ev.Attributes = attrs
		out[i] = ev
	}
	return out
}

// cleanText is what a status description or an exception message is exported as: bounded BEFORE
// the URL pass (error text can be as long as whatever a remote server echoed, and the export
// goroutine runs this three times per span: the status is read twice), stripped of URL secrets,
// then capped, valid UTF-8 throughout. The first bound is 8x the cap because stripping shortens
// text; a URL that crosses it is cut before the rest of its query and stripped all the same.
func cleanText(text string) string {
	return capText(stripURLSecrets(capTo(text, 8*attributeValueLimit)))
}

// capText truncates text to attributeValueLimit characters, as valid UTF-8. The SDK's limit applies
// to attribute values only; a status description or an exception message is error text, whose
// length the caller can influence (a URL, a header echoed into an error), so it gets the same bound.
func capText(text string) string { return capTo(text, attributeValueLimit) }

// capTo makes text valid UTF-8 (each invalid sequence becomes U+FFFD: validUTF8 says why) and
// truncates it to n characters, on a character boundary.
func capTo(text string, n int) string {
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "\uFFFD")
	}
	if len(text) <= n {
		return text
	}
	c := 0
	for i := range text {
		if c == n {
			return text[:i]
		}
		c++
	}
	return text
}

// urlInText finds the URLs in free text such as an error message: a Go-quoted one, as a
// *url.Error or a url.Parse error prints it ("https://…", spaces and all), or a bare one, which
// ends at whitespace only: a quote or an angle bracket is legal inside a query, and ending there
// would export the rest of the query as plain text.
var urlInText = regexp.MustCompile(`"[A-Za-z][A-Za-z0-9+.-]*://(?:[^"\\]|\\.)*"|[A-Za-z][A-Za-z0-9+.-]*://\S+`)

// stripURLSecrets keeps only the scheme and host of every URL in text: the userinfo, the query and
// the fragment go, and a path becomes "/…", the rule RedactedKeys applies to attributes (url.path,
// url.full): a path carries whatever a URL's owner put there, and a webhook or ping URL keeps its
// token in the path (an uptime monitor pointed at one would export it on every failed check). So
//
//	Get "https://monitor:***@shop.example/health?api_key=…": dial tcp …
//
// is exported as
//
//	Get "https://shop.example/…": dial tcp …
//
// Punctuation that ends a bare URL's sentence ("…/v1/traces?token=…: 400") is kept after it, and so is
// a closing quote or angle bracket ('…', <…>), the rest of the query being removed with the query.
func stripURLSecrets(text string) string {
	if !strings.Contains(text, "://") {
		return text
	}
	return urlInText.ReplaceAllStringFunc(text, func(m string) string {
		if m[0] != '"' {
			bare := strings.TrimRight(m, ".,:;!)]}'\">")
			return urlWithoutSecrets(bare) + m[len(bare):]
		}
		if inner, err := strconv.Unquote(m); err == nil {
			return strconv.Quote(urlWithoutSecrets(inner))
		}
		return `"` + urlWithoutSecrets(m[1:len(m)-1]) + `"`
	})
}

// urlWithoutSecrets is one URL reduced to its scheme and host, with "/…" where it had a path. A URL
// that does not parse keeps only its scheme: where its secrets end cannot be told.
func urlWithoutSecrets(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		scheme, _, _ := strings.Cut(raw, "://")
		return scheme + "://(unparsable URL removed)"
	}
	hadPath := (u.Path != "" && u.Path != "/") || u.Opaque != ""
	u.User = nil
	u.RawQuery, u.ForceQuery = "", false
	u.Fragment, u.RawFragment = "", ""
	u.Path, u.RawPath, u.Opaque = "", "", ""
	if hadPath {
		return u.String() + "/…"
	}
	return u.String()
}

// EndpointURL validates the collector address and returns the URL spans are posted to. Surrounding
// whitespace is trimmed: a value written to a Secret or a Vault path from a file usually ends in
// a newline, and both pulse-backend and pulse-backend-staging read theirs from one shared path, so
// a stray newline there would otherwise stop both from starting. It must be an absolute http(s)
// URL with a host: a bare "host:port" parses without error as scheme "host" and exports nowhere.
// The error never repeats the value, which can carry a credential.
//
// The address is a BASE URL, as the OTLP specification defines OTEL_EXPORTER_OTLP_ENDPOINT, so
// spans go to /v1/traces under its path, which is how the SDK resolves the variable when it reads
// it itself. The join is made here because otlptracehttp.WithEndpointURL takes a per-signal URL
// and uses its path as given: until v1.47 it still defaulted an empty path to /v1/traces, from
// v1.47 it posts to "/", which Tempo answers 404 (every span the other six services sent was lost
// after their v1.47 update, 30-10-2026).
func EndpointURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("tracing: OTEL_EXPORTER_OTLP_ENDPOINT is not set; set it to the collector " +
			"(e.g. http://tempo.internal.invalid:4318) or set OTEL_SDK_DISABLED=true to run without tracing")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("tracing: OTEL_EXPORTER_OTLP_ENDPOINT is not an http(s) URL with a host " +
			"(e.g. http://tempo.internal.invalid:4318); the value is not repeated here, it may hold a credential")
	}
	u.Path, u.RawPath = path.Join(u.Path, "/v1/traces"), ""
	return u.String(), nil
}

// collectorOrigin is the endpoint as the boot log shows it: scheme://host[:port], never a path,
// a query or a credential.
func collectorOrigin(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "(unparsable)"
	}
	return u.Scheme + "://" + u.Host
}

// Resource names the service and its environment. Schemaless on purpose: merging resources
// that declare different semconv schema URLs is an error, and nothing here needs one.
func Resource(service, environment string) *resource.Resource {
	return resource.NewSchemaless(
		attribute.String("service.name", service),
		EnvironmentKey.String(environment),
	)
}

// ServerMiddleware is pulse-backend's HTTP server tracing, as the two handlers it must be, in
// the order they must run: dropPublicTraceContext, then otelgin with traced as its filter.
// Register it before any middleware that logs trace ids. It replaces the shared Middleware, which
// adopts every caller's trace context and can skip only an exact list of paths.
func ServerMiddleware(service string) []gin.HandlerFunc {
	return []gin.HandlerFunc{
		dropPublicTraceContext,
		otelgin.Middleware(service, otelgin.WithFilter(traced)),
	}
}

// untracedPaths get no span: liveness and readiness probes and the metrics scrape, which would
// otherwise be most of the spans and none of the interest.
var untracedPaths = map[string]struct{}{
	"/health":       {},
	"/health/ready": {},
	"/metrics":      {},
}

// traced is ServerMiddleware's otelgin filter: whether a request gets a server span. Probes and
// scrapes do not (untracedPaths), nor do the anonymous routes whose path carries a bearer token
// (api.IsTokenPublicPath: a report link's, PULSE-133, an install link's and a WordPress connect
// request's id): Redact strips url.path, and this keeps the span from existing at all.
func traced(r *http.Request) bool {
	if _, skip := untracedPaths[r.URL.Path]; skip {
		return false
	}
	return !api.IsTokenPublicPath(r.URL.Path)
}

// callerTraceHeaders are the headers a caller passes trace context in. Init's propagator reads
// only the first two; baggage goes too, so that no later propagator change can start reading a
// public caller's.
var callerTraceHeaders = []string{"traceparent", "tracestate", "baggage"}

// joinsCallerTrace reports whether a request's server span may join its caller's trace: only on
// the internal surface (/internal/...), which estate services call with X-Internal-Secret and
// production's public edge refuses (staging's does not; there the span of an unauthenticated
// /internal/ request is the only one a stranger can steer, and the sampler's draw covers the thin
// routes among them). Anywhere else the caller is the public, and a caller who chooses the trace
// id chooses the sampling decision: TraceIDRatioBased decides on bytes [8:16] of the id, so a
// traceparent ending in eight zero bytes had every beacon sampled (4,000 of 4,000 requests
// against about 1% without the header, measured 27-10-2026), and its tracestate rode along on
// every span and every outbound call.
//
// It reads the ROUTE gin matched (c.FullPath()), never the raw URL path: gin looks a request up by
// its own cleaned path when RemoveExtraSlash or UseRawPath is set, and then /internal/../api/v1/events
// would reach the beacon route with a raw path that starts with /internal/. An unmatched request has
// no route and never joins.
func joinsCallerTrace(route string) bool {
	return strings.HasPrefix(route, "/internal/")
}

// dropPublicTraceContext deletes the caller's trace context from every request joinsCallerTrace
// refuses, before otelgin reads it, so the server span starts a trace with an id this service
// chose. Handlers never see those headers either.
func dropPublicTraceContext(c *gin.Context) {
	if !joinsCallerTrace(c.FullPath()) {
		for _, h := range callerTraceHeaders {
			c.Request.Header.Del(h)
		}
	}
	c.Next()
}

// LogHandler logs SDK errors through slog, at most once per interval, counting the rest.
// Without it the SDK writes them to stderr through the standard logger, unstructured.
type LogHandler struct {
	every      time.Duration
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

// NewLogHandler returns a handler that logs at most once per interval.
func NewLogHandler(every time.Duration) *LogHandler { return &LogHandler{every: every} }

// Handle implements otel.ErrorHandler.
func (h *LogHandler) Handle(err error) {
	h.mu.Lock()
	now := time.Now()
	if !h.last.IsZero() && now.Sub(h.last) < h.every {
		h.suppressed++
		h.mu.Unlock()
		return
	}
	suppressed := h.suppressed
	h.last, h.suppressed = now, 0
	h.mu.Unlock()
	// The SDK's text names the collector URL, path included: cleaned like a span's error text, so a
	// path that carries a credential (some collectors authenticate by path) never reaches the log.
	slog.Error(ErrorMessage, "error", stripURLSecrets(err.Error()), "suppressed_since_last", suppressed)
}

// * INFRA-77: pulse-backend's own ingest traffic (~3,100 ingest requests/min, 99.5% of it)
// * was pushing ~500 spans/s into Tempo at full sampling and OOM-killing it at the 2Gi limit.
// * Raising the limit would just move the spike; the fix is to stop generating spans nobody
// * reads — root-cause, two independent sources, both handled right here:
// *
// *  1. A root span of kind CLIENT (otelsql, redisotel — see routeAttr below) with no parent
// *     is a DB/Redis call whose real caller's context never reached it: a one-span trace
// *     with no context, never useful on its own. Drop it unconditionally.
// *  2. The ingest beacon routes (api.IngestPaths) run far hotter than everything else
// *     combined and a beacon trace says little the Prometheus ingest metrics don't already
// *     say, so they sample at their own, much thinner, ratio. So does a request that matched
// *     no route (27-10-2026, thinRoute): one span each, made by anyone, with nothing in front.
// *
// * Every other root — dashboard reads, the public API, admin, cron/job spans like
// * aggregator.Cycle or uptime.CheckMonitor — keeps OTEL_TRACE_SAMPLE_RATE's unchanged
// * meaning: complete by default. And none of this touches a span whose parent is in this
// * process: a child of a sampled local parent is still recorded in full (ParentBased's own
// * localParentSampled, left at its AlwaysSample default), so a sampled HTTP request keeps every
// * DB/Redis call it actually made. A parent that arrives from ANOTHER process is a separate
// * case, since INFRA-96 installed the W3C propagator: see newTraceSampler.
const (
	// defaultSampleRate is OTEL_TRACE_SAMPLE_RATE's fallback. Unchanged from before INFRA-77:
	// every root that is not on a thin route (thinRoute) is sampled in full by default.
	defaultSampleRate = 1.0

	// defaultBeaconSampleRate is OTEL_TRACE_BEACON_SAMPLE_RATE's fallback — one trace kept per
	// 100 beacon requests is still thousands of traces a day at current volume, enough to catch
	// a shape regression, at roughly 1% of the span cost.
	defaultBeaconSampleRate = 0.01
)

// beaconRoutes is the set of http.route values sampled at OTEL_TRACE_BEACON_SAMPLE_RATE
// instead of OTEL_TRACE_SAMPLE_RATE. Built from api.IngestPaths — internal/api/ingest_paths.go
// is this project's own declared single source of truth for the tracker's ingest routes
// (POST /api/v1/events, the legacy POST /api/v1/metrics, POST /api/v1/engagement) — rather than
// a second literal list here that could silently drift from the router if a beacon route is
// ever added or renamed.
var beaconRoutes = func() map[string]struct{} {
	m := make(map[string]struct{}, len(api.IngestPaths))
	for _, p := range api.IngestPaths {
		m[p] = struct{}{}
	}
	return m
}()

// thinRoute reports whether a span is sampled at OTEL_TRACE_BEACON_SAMPLE_RATE: a server span on
// a beacon route (beaconRoutes), or on no route at all. otelgin records http.route as "" for a
// request that matched none — an unknown path, or a method its path does not take (GET
// /api/v1/events is a 404) — and those are the cheapest spans anyone can make: one per request,
// no authentication or rate limit in front of otelgin, so the full rate traced every request of
// every scanner. A span with no http.route attribute at all (a job, a worker) is not thin.
func thinRoute(attrs []attribute.KeyValue) bool {
	route, ok := routeAttr(attrs)
	if !ok {
		return false
	}
	if route == "" {
		return true
	}
	_, beacon := beaconRoutes[route]
	return beacon
}

// traceSampler is the sampler Init installs: newTraceSampler at the rates the environment sets,
// drawing from math/rand/v2 where a draw decides.
func traceSampler() sdktrace.Sampler {
	rate := sampleRateFromEnv("OTEL_TRACE_SAMPLE_RATE", defaultSampleRate)
	beaconRate := sampleRateFromEnv("OTEL_TRACE_BEACON_SAMPLE_RATE", defaultBeaconSampleRate)
	return newTraceSampler(rate, beaconRate, rand.Float64)
}

// newTraceSampler puts the root sampler under ParentBased and decides what a PARENT's flag is
// worth. Since INFRA-96 installed the W3C propagator, a parent can arrive from another process:
//   - a LOCAL parent (a span in this process) is followed either way: ParentBased's defaults,
//     which keep every child of a sampled root and none of an unsampled one;
//   - a REMOTE parent marked unsampled is decided afresh by the root sampler (INFRA-96): honouring
//     it would let a caller switch tracing off for its own requests;
//   - a REMOTE parent marked sampled is followed, so a call from another traced service joins
//     that service's trace — except on a thin route (a beacon, or no route), which the root
//     sampler decides. No estate service calls one, and honouring a caller's sampled=1 there
//     would let any client lift the beacon ratio for its own requests, putting back the span
//     volume INFRA-77 removed (one address at the ingest rate limit, 3,000 requests/min, is
//     about the whole beacon load that OOM-killed Tempo).
//
// A remote parent's trace id is the caller's choice, and TraceIDRatioBased decides on bytes
// [8:16] of the id, so on a thin route the root sampler never lets it decide: a remote-parented
// thin span is a draw at the beacon rate (draw returns a uniform float in [0,1)). Only
// /internal/... requests have a remote parent at all (ServerMiddleware drops a public caller's
// trace context), so the draw is the second line, not the first.
func newTraceSampler(rate, beaconRate float64, draw func() float64) sdktrace.Sampler {
	root := newRootSampler(rate, beaconRate, draw)
	return sdktrace.ParentBased(root,
		sdktrace.WithRemoteParentNotSampled(root),
		sdktrace.WithRemoteParentSampled(remoteSampledParent{root: root}),
	)
}

// remoteSampledParent decides a span whose parent arrived from another process marked sampled:
// followed, except on a thin route, where the root sampler decides (newTraceSampler).
type remoteSampledParent struct{ root sdktrace.Sampler }

func (s remoteSampledParent) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	if thinRoute(p.Attributes) {
		return s.root.ShouldSample(p)
	}
	return sdktrace.AlwaysSample().ShouldSample(p)
}

func (s remoteSampledParent) Description() string {
	return fmt.Sprintf("FollowRemoteSampledParent{thin routes:%s}", s.root.Description())
}

// sampleRateFromEnv reads a 0..1 sampling ratio from an environment variable. An unset
// variable silently keeps the default (expected, documented behaviour); a SET-but-invalid one
// — unparsable, or outside [0,1] — falls back to the same default but logs doing so. The
// previous version of this function fell back silently either way, which meant a typo'd
// OTEL_TRACE_SAMPLE_RATE (an empty string is NOT a typo; "oen" or "-1" are) gave no signal
// that it was being ignored.
func sampleRateFromEnv(name string, def float64) float64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	parsed, err := strconv.ParseFloat(v, 64)
	if err != nil || parsed < 0 || parsed > 1 {
		slog.Warn("invalid sample rate env var, falling back to default",
			"env", name, "value", v, "default", def)
		return def
	}
	return parsed
}

// rootSampler decides a span with NO valid parent, i.e. a genuine trace root, and (through
// newTraceSampler) a span whose parent arrived from another process unsampled, or sampled on a
// thin route. A span with a LOCAL parent never reaches it: ParentBased dispatches those to
// its own localParentSampled/localParentNotSampled samplers (left at their AlwaysSample/
// NeverSample defaults), which is what keeps every child of a sampled root intact.
type rootSampler struct {
	rate       sdktrace.Sampler
	beaconRate sdktrace.Sampler
	// beacon is beaconRate's fraction, for the draw that decides a thin span under a remote
	// parent; draw returns a uniform float in [0,1).
	beacon float64
	draw   func() float64
}

func newRootSampler(rate, beaconRate float64, draw func() float64) sdktrace.Sampler {
	return &rootSampler{
		rate:       sdktrace.TraceIDRatioBased(rate),
		beaconRate: sdktrace.TraceIDRatioBased(beaconRate),
		beacon:     beaconRate,
		draw:       draw,
	}
}

func (s *rootSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	// otelsql and redisotel both start EVERY span as SpanKindClient — verified in the
	// vendored libraries: vendor/github.com/XSAM/otelsql/utils.go:161
	// (spanKindClientOption = trace.WithSpanKind(trace.SpanKindClient)) and
	// vendor/github.com/redis/go-redis/extra/redisotel/v9/tracing.go's newTracingHook
	// (spanOpts: []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindClient), ...}).
	// A CLIENT span is by definition a sub-operation of something; one reaching the ROOT
	// sampler means that "something" never attached its context, so the span is always
	// orphaned, never the thing worth tracing on its own.
	if p.Kind == oteltrace.SpanKindClient {
		return sdktrace.SamplingResult{Decision: sdktrace.Drop}
	}

	// otelgin sets http.route from c.FullPath() as a span-start attribute BEFORE calling
	// tracer.Start — vendor/go.opentelemetry.io/contrib/.../otelgin/gin.go:
	//   opts := []oteltrace.SpanStartOption{..., oteltrace.WithAttributes(sc.Route(c.FullPath())), ...}
	//   ctx, span := tracer.Start(ctx, spanName, opts...)
	// and the SDK's tracer.Start folds every WithAttributes SpanStartOption into
	// SamplingParameters.Attributes before calling the sampler (vendor/.../sdk/trace/tracer.go
	// newSpan: Attributes: config.Attributes()), so it is present here, exactly as registered
	// (these three routes carry no path parameters, so http.route == the literal path).
	if thinRoute(p.Attributes) {
		// The trace id is this service's own, from the SDK's random generator, unless a parent
		// came from another process: then it is the caller's, and it does not get to decide.
		if parent := oteltrace.SpanContextFromContext(p.ParentContext); parent.IsValid() && parent.IsRemote() {
			return s.drawn(parent)
		}
		return s.beaconRate.ShouldSample(p)
	}

	return s.rate.ShouldSample(p)
}

// drawn decides a thin span under a remote parent with a draw at the beacon rate, keeping the
// parent's tracestate as the SDK's own samplers do.
func (s *rootSampler) drawn(parent oteltrace.SpanContext) sdktrace.SamplingResult {
	decision := sdktrace.Drop
	if s.draw() < s.beacon {
		decision = sdktrace.RecordAndSample
	}
	return sdktrace.SamplingResult{Decision: decision, Tracestate: parent.TraceState()}
}

func (s *rootSampler) Description() string {
	return fmt.Sprintf("CipheraRootSampler{%s,thin routes:%s,thin routes under a remote parent:Draw{%g}}",
		s.rate.Description(), s.beaconRate.Description(), s.beacon)
}

// routeAttr returns the http.route attribute's string value, if present. attribute.Key
// values are plain strings by spec — "http.route" is a long-stable semantic convention name,
// so this reads semconv.HTTPRouteKey (go.opentelemetry.io/otel/semconv/v1.26.0, the version
// the rest of this service already imports, e.g. internal/database's otelsql options) rather
// than importing otelgin's own semconv copy (v1.40.0, and internal to that module) purely to
// compare key names that are identical either way.
func routeAttr(attrs []attribute.KeyValue) (string, bool) {
	for _, a := range attrs {
		if a.Key == semconv.HTTPRouteKey {
			return a.Value.AsString(), true
		}
	}
	return "", false
}
