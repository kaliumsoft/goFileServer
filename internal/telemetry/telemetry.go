// Package telemetry sets up OpenTelemetry traces and metrics. It does nothing unless an OTLP endpoint is
// configured through the standard environment variables (OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_SERVICE_NAME, ...).
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Enabled reports whether the environment asks for OTLP export.
func Enabled() bool {
	for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// Setup installs the global tracer and meter providers and returns the function that flushes them.
// Without an endpoint it installs nothing: the global providers stay no-ops and cost almost nothing.
func Setup(ctx context.Context) (shutdown func(context.Context) error, err error) {
	if !Enabled() {
		return func(context.Context) error { return nil }, nil
	}
	res, err := resource.New(ctx, resource.WithAttributes(attribute.String("service.name", "ncclone")), resource.WithFromEnv(), resource.WithProcess(), resource.WithHost())
	if err != nil {
		return nil, err
	}
	te, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	me, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(te), sdktrace.WithResource(res))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(me)), sdkmetric.WithResource(res))
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return func(ctx context.Context) error { return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx)) }, nil
}

// Middleware traces and measures every request. Span names hold the method and the kind of endpoint, never the
// path, which carries user and file names (and would make a metric label with unlimited values).
func Middleware(h http.Handler) http.Handler {
	// Depth (PROPFIND folder walk) and declared body size tell big-folder and big-upload requests apart.
	annotated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("http.request.depth", r.Header.Get("Depth")),
			attribute.Int64("http.request.body.declared_size", r.ContentLength))
		h.ServeHTTP(w, r)
	})
	return otelhttp.NewHandler(annotated, "ncclone", otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
		return r.Method + " " + endpoint(r.URL.Path)
	}))
}

func endpoint(p string) string {
	switch {
	case strings.HasPrefix(p, "/remote.php/dav/files/"):
		return "dav files"
	case strings.HasPrefix(p, "/remote.php/"):
		return "dav"
	case strings.HasPrefix(p, "/ocs/"):
		return "ocs"
	case strings.HasPrefix(p, "/s/"):
		return "public link"
	case strings.HasPrefix(p, "/static/"):
		return "static"
	}
	if first, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/"); first != "" {
		return "web " + first
	}
	return "web home"
}

// RequestErrorLevel keeps server failures visible even if the client disconnected.
func RequestErrorLevel(ctx context.Context, err error) slog.Level {
	if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
		return slog.LevelDebug
	}
	return slog.LevelError
}
