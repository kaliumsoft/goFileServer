package dbtest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMain(m *testing.M) { Main(m) }

func TestDatabasesAreIsolated(t *testing.T) {
	ctx := context.Background()
	first, second := Open(t), Open(t)
	if _, err := first.Exec(ctx, `CREATE TABLE marker (value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Exec(ctx, `INSERT INTO marker VALUES ('first')`); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Exec(ctx, `CREATE TABLE marker (value TEXT NOT NULL)`); err != nil {
		t.Fatalf("second fixture shares the first fixture's tables: %v", err)
	}
	var count int
	if err := second.QueryRow(ctx, `SELECT COUNT(*) FROM marker`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("second fixture contains first fixture's data: %d, %v", count, err)
	}
	if err := first.QueryRow(ctx, `SELECT COUNT(*) FROM marker`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("first fixture changed: %d, %v", count, err)
	}
}

func TestTraceExportFailureFailsProcess(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			http.Error(w, "forced test export failure", http.StatusBadRequest)
		}
	}))
	defer collector.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestDatabasesAreIsolated$")
	cmd.Env = append(os.Environ(), "KALIUMSTORAGE_TEST_PG=",
		"OTEL_EXPORTER_OTLP_ENDPOINT="+collector.URL,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="+collector.URL+"/v1/traces",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="+collector.URL+"/v1/metrics",
		"OTEL_TRACES_SAMPLER=always_on", "OTEL_EXPORTER_OTLP_TIMEOUT=1000")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "PASS") || !strings.Contains(string(out), "traces export") {
		t.Fatalf("expected successful assertions but failed trace export to exit 1: %v\n%s", err, out)
	}
}
