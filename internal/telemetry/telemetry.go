// Package telemetry sets up OpenTelemetry traces and metrics. It does nothing unless an OTLP endpoint is
// configured through the standard environment variables (OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_SERVICE_NAME, ...).
package telemetry

import (
	"context"
	"errors"
	"fmt"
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

// Options is the telemetry section of the config file. A set field overrides its OTEL_* environment variable;
// an unset field keeps using the environment.
type Options struct {
	Endpoint           string            // OTLP/HTTP base URL; /v1/traces and /v1/metrics are appended (OTEL_EXPORTER_OTLP_ENDPOINT)
	TracesEndpoint     string            // full traces URL (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT)
	MetricsEndpoint    string            // full metrics URL (OTEL_EXPORTER_OTLP_METRICS_ENDPOINT)
	ServiceName        string            // OTEL_SERVICE_NAME
	ResourceAttributes map[string]string // OTEL_RESOURCE_ATTRIBUTES
	Headers            map[string]string // OTEL_EXPORTER_OTLP_HEADERS
	TracesSampler      string            // OTEL_TRACES_SAMPLER: always_on, always_off, traceidratio, parentbased_* variants
	TracesSamplerArg   *float64          // OTEL_TRACES_SAMPLER_ARG, required by the traceidratio samplers
}

// Enabled reports whether options or the environment ask for OTLP export.
func (o Options) Enabled() bool {
	if o.Endpoint != "" || o.TracesEndpoint != "" || o.MetricsEndpoint != "" {
		return true
	}
	for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// tracesURL and metricsURL return the explicit export URL, or "" to let the SDK read the environment.
func (o Options) tracesURL() string {
	if o.TracesEndpoint != "" {
		return o.TracesEndpoint
	}
	if o.Endpoint != "" {
		return strings.TrimSuffix(o.Endpoint, "/") + "/v1/traces"
	}
	return ""
}

func (o Options) metricsURL() string {
	if o.MetricsEndpoint != "" {
		return o.MetricsEndpoint
	}
	if o.Endpoint != "" {
		return strings.TrimSuffix(o.Endpoint, "/") + "/v1/metrics"
	}
	return ""
}

// sampler returns nil to keep the SDK default, which reads OTEL_TRACES_SAMPLER.
func (o Options) sampler() (sdktrace.Sampler, error) {
	ratio := func() (sdktrace.Sampler, error) {
		if o.TracesSamplerArg == nil || *o.TracesSamplerArg < 0 || *o.TracesSamplerArg > 1 {
			return nil, errors.New("telemetry: traces_sampler_arg must be between 0 and 1 for a traceidratio sampler")
		}
		return sdktrace.TraceIDRatioBased(*o.TracesSamplerArg), nil
	}
	switch o.TracesSampler {
	case "":
		return nil, nil
	case "always_on":
		return sdktrace.AlwaysSample(), nil
	case "always_off":
		return sdktrace.NeverSample(), nil
	case "traceidratio":
		return ratio()
	case "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample()), nil
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample()), nil
	case "parentbased_traceidratio":
		s, err := ratio()
		if err != nil {
			return nil, err
		}
		return sdktrace.ParentBased(s), nil
	}
	return nil, fmt.Errorf("telemetry: unknown traces_sampler %q", o.TracesSampler)
}

// resourceAttributes lists the configured resource keys last, so they win over OTEL_RESOURCE_ATTRIBUTES.
func (o Options) resourceAttributes() []attribute.KeyValue {
	var kvs []attribute.KeyValue
	if o.ServiceName != "" {
		kvs = append(kvs, attribute.String("service.name", o.ServiceName))
	}
	for k, v := range o.ResourceAttributes {
		kvs = append(kvs, attribute.String(k, v))
	}
	return kvs
}

// Setup installs the global tracer and meter providers and returns the function that flushes them.
// Without an endpoint it installs nothing: the global providers stay no-ops and cost almost nothing.
func Setup(ctx context.Context, o Options) (shutdown func(context.Context) error, err error) {
	if !o.Enabled() {
		return func(context.Context) error { return nil }, nil
	}
	sampler, err := o.sampler()
	if err != nil {
		return nil, err
	}
	res, err := resource.New(ctx, resource.WithAttributes(attribute.String("service.name", "kaliumstorage")), resource.WithFromEnv(),
		resource.WithAttributes(o.resourceAttributes()...), resource.WithProcess(), resource.WithHost())
	if err != nil {
		return nil, err
	}
	var traceOpts []otlptracehttp.Option
	if u := o.tracesURL(); u != "" {
		traceOpts = append(traceOpts, otlptracehttp.WithEndpointURL(u))
	}
	if len(o.Headers) > 0 {
		traceOpts = append(traceOpts, otlptracehttp.WithHeaders(o.Headers))
	}
	te, err := otlptracehttp.New(ctx, traceOpts...)
	if err != nil {
		return nil, err
	}
	var metricOpts []otlpmetrichttp.Option
	if u := o.metricsURL(); u != "" {
		metricOpts = append(metricOpts, otlpmetrichttp.WithEndpointURL(u))
	}
	if len(o.Headers) > 0 {
		metricOpts = append(metricOpts, otlpmetrichttp.WithHeaders(o.Headers))
	}
	me, err := otlpmetrichttp.New(ctx, metricOpts...)
	if err != nil {
		return nil, err
	}
	tpOpts := []sdktrace.TracerProviderOption{sdktrace.WithBatcher(te), sdktrace.WithResource(res)}
	if sampler != nil {
		tpOpts = append(tpOpts, sdktrace.WithSampler(sampler))
	}
	tp := sdktrace.NewTracerProvider(tpOpts...)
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
			attribute.Int64("http.request.body.declared_size", r.ContentLength),
			// otelhttp records the raw path, and public and direct links carry their secret in it.
			attribute.String("url.path", Endpoint(r.URL.Path)))
		h.ServeHTTP(w, r)
	})
	return otelhttp.NewHandler(annotated, "kaliumstorage", otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
		return r.Method + " " + Endpoint(r.URL.Path)
	}))
}

// WithRoute records the mux route template (for example "/admin/slm/policies/{id}") as the http.route metric
// label of every request, so each endpoint has its own series. Requests no route matches share "unmatched".
// The route is looked up here, not read from r.Pattern afterwards: wrappers such as StripPrefix copy the request,
// so the mux's own copy is the only one that carries the pattern.
func WithRoute(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		route := "unmatched"
		if _, p, ok := strings.Cut(pattern, " "); ok {
			route = p // drop the method, keep the path template
		} else if pattern != "" {
			route = pattern
		}
		if l, ok := otelhttp.LabelerFromContext(r.Context()); ok {
			l.Add(attribute.String("http.route", route))
		}
		mux.ServeHTTP(w, r)
	})
}

// Endpoint groups requests for traces and logs without including file names or public link tokens.
func Endpoint(p string) string {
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
