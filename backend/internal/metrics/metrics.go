package metrics

import (
	"log/slog"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/trace"
)

var (
	HTTPRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total HTTP requests",
		},
		[]string{"method", "path", "status"},
	)

	// * Buckets 1.5 and 2 (13-10-2026): HighLatencyP99 alerts on p99 > 2 s, and with nothing between
	// * 1 and 2.5 s histogram_quantile interpolated any tail inside that bucket to ~2.4 s, so a route
	// * whose slowest 1 % took 1.1 s read "p99 2.43 s" and fired. 2 is the alert's own threshold.
	HTTPRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "HTTP request duration in seconds",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 1.5, 2, 2.5, 5, 10},
		},
		[]string{"method", "path"},
	)

	HTTPRequestsInFlight = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "http_requests_in_flight",
			Help: "Current number of HTTP requests being processed",
		},
	)
)

func Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		HTTPRequestsInFlight.Inc()
		start := time.Now()

		c.Next()

		duration := time.Since(start).Seconds()
		status := strconv.Itoa(c.Writer.Status())
		path := c.FullPath()
		if path == "" {
			path = "unknown"
		}

		span := trace.SpanFromContext(c.Request.Context())
		traceID := span.SpanContext().TraceID()

		HTTPRequestsTotal.WithLabelValues(c.Request.Method, path, status).Inc()

		observer := HTTPRequestDuration.WithLabelValues(c.Request.Method, path)
		if traceID.IsValid() {
			observer.(prometheus.ExemplarObserver).ObserveWithExemplar(duration, prometheus.Labels{"traceID": traceID.String()})
		} else {
			observer.Observe(duration)
		}

		if path != "/health" && path != "/metrics" && path != "unknown" {
			slog.Info("request",
				"method", c.Request.Method,
				"path", path,
				"status", status,
				"duration_ms", int(duration*1000),
				"trace_id", traceID.String(),
				"span_id", span.SpanContext().SpanID().String(),
			)
		}

		HTTPRequestsInFlight.Dec()
	}
}
