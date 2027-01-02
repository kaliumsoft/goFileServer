package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadYAML(t *testing.T, body string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestTelemetryAndTimeScaleFromYAML(t *testing.T) {
	t.Setenv("KALIUMSTORAGE_SLM_TIME_SCALE", "99")
	c, err := loadYAML(t, `
base_url: "http://localhost:8080"
slm:
  time_scale: 288
telemetry:
  endpoint: "http://otel:4318"
  service_name: "kaliumstorage-vm"
  resource_attributes:
    deployment.environment: "test"
  headers:
    x-token: "abc"
  traces_sampler: "traceidratio"
  traces_sampler_arg: 0.5
`)
	if err != nil {
		t.Fatal(err)
	}
	if c.SLM.TimeScale != 288 {
		t.Errorf("time_scale %v: YAML must win over the environment", c.SLM.TimeScale)
	}
	tel := c.Telemetry
	if tel.Endpoint != "http://otel:4318" || tel.ServiceName != "kaliumstorage-vm" || tel.ResourceAttributes["deployment.environment"] != "test" ||
		tel.Headers["x-token"] != "abc" || tel.TracesSampler != "traceidratio" || *tel.TracesSamplerArg != 0.5 {
		t.Errorf("telemetry not parsed: %+v", tel)
	}
}

func TestTimeScaleFallsBackToEnvironment(t *testing.T) {
	t.Setenv("KALIUMSTORAGE_SLM_TIME_SCALE", "288")
	c, err := loadYAML(t, "base_url: \"http://localhost:8080\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.SLM.TimeScale != 288 {
		t.Errorf("time_scale %v, want 288 from KALIUMSTORAGE_SLM_TIME_SCALE", c.SLM.TimeScale)
	}
}

func TestTelemetryRangesRejected(t *testing.T) {
	if _, err := loadYAML(t, "base_url: \"http://localhost:8080\"\ntelemetry:\n  traces_sampler_arg: 1.5\n"); err == nil {
		t.Error("sampler arg above 1 accepted")
	}
	if _, err := loadYAML(t, "base_url: \"http://localhost:8080\"\nslm:\n  time_scale: -1\n"); err == nil {
		t.Error("negative time_scale accepted")
	}
}
