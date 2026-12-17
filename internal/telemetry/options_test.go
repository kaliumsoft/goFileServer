package telemetry

import "testing"

func TestOptionsURLsFromBaseEndpoint(t *testing.T) {
	o := Options{Endpoint: "http://otel:4318/"}
	if got := o.tracesURL(); got != "http://otel:4318/v1/traces" {
		t.Errorf("traces %q", got)
	}
	if got := o.metricsURL(); got != "http://otel:4318/v1/metrics" {
		t.Errorf("metrics %q", got)
	}
	o.MetricsEndpoint = "http://other:9090/api/v1/otlp/v1/metrics"
	if got := o.metricsURL(); got != "http://other:9090/api/v1/otlp/v1/metrics" {
		t.Errorf("explicit metrics endpoint not used: %q", got)
	}
	if (Options{}).tracesURL() != "" {
		t.Error("unset options must leave the URL to the environment")
	}
}

func TestOptionsEnabledFromConfigOrEnv(t *testing.T) {
	for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"} {
		t.Setenv(k, "")
	}
	if (Options{}).Enabled() {
		t.Fatal("enabled without any endpoint")
	}
	if !(Options{TracesEndpoint: "http://otel:4318/v1/traces"}).Enabled() {
		t.Fatal("config endpoint did not enable export")
	}
}

func TestOptionsSamplers(t *testing.T) {
	one, bad := 1.0, 2.0
	for name, o := range map[string]Options{
		"":                         {},
		"always_on":                {TracesSampler: "always_on"},
		"always_off":               {TracesSampler: "always_off"},
		"traceidratio":             {TracesSampler: "traceidratio", TracesSamplerArg: &one},
		"parentbased_always_on":    {TracesSampler: "parentbased_always_on"},
		"parentbased_always_off":   {TracesSampler: "parentbased_always_off"},
		"parentbased_traceidratio": {TracesSampler: "parentbased_traceidratio", TracesSamplerArg: &one},
	} {
		if _, err := o.sampler(); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	if _, err := (Options{TracesSampler: "traceidratio"}).sampler(); err == nil {
		t.Error("ratio sampler without an argument must fail")
	}
	if _, err := (Options{TracesSampler: "traceidratio", TracesSamplerArg: &bad}).sampler(); err == nil {
		t.Error("ratio above 1 must fail")
	}
	if _, err := (Options{TracesSampler: "sometimes"}).sampler(); err == nil {
		t.Error("unknown sampler must fail")
	}
}
