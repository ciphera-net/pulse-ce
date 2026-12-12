package tracing

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// wantsCollector says whether Init refuses to start without a collector: Cloud does (INFRA-96), and the Community
// Edition traces only when its operator names one (Init).
func wantsCollector() bool { return !edition.IsCommunity() }

// TestCommunityTracingNeedsNoCollector runs in both builds. With no OTEL_EXPORTER_OTLP_ENDPOINT, Cloud refuses to
// start and the Community Edition starts with tracing off (nothing installed, one log line saying why); with one
// named, both trace to it.
func TestCommunityTracingNeedsNoCollector(t *testing.T) {
	resetOTelGlobals(t)
	logs := captureSlog(t)
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	stop, err := Init(context.Background(), "svc", "production")
	if wantsCollector() {
		if err == nil {
			t.Fatal("Cloud's Init succeeded with no endpoint: tracing would be silently lost")
		}
	} else {
		if err != nil {
			t.Fatalf("Init = %v with no endpoint; the Community Edition must start with tracing off", err)
		}
		stopNow(t, stop)
		if _, ok := otel.GetTracerProvider().(noop.TracerProvider); !ok {
			t.Errorf("with tracing off a %T was installed", otel.GetTracerProvider())
		}
		if !strings.Contains(logs.String(), "tracing off: OTEL_EXPORTER_OTLP_ENDPOINT is not set") {
			t.Errorf("the boot log does not say why tracing is off:\n%s", logs)
		}
	}

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	stop, err = Init(context.Background(), "svc", "production")
	if err != nil {
		t.Fatalf("Init with a collector named = %v", err)
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Errorf("with a collector named the provider is a %T, not the SDK's", otel.GetTracerProvider())
	}
	stopNow(t, stop)
}
