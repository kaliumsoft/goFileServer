package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

func TestEndpointHidesNames(t *testing.T) {
	for p, want := range map[string]string{
		"/remote.php/dav/files/alice/secret/plan.txt": "dav files",
		"/remote.php/dav/trashbin/alice/trash":        "dav",
		"/ocs/v2.php/cloud/user":                      "ocs",
		"/s/abc123":                                   "public link",
		"/":                                           "web home",
		"/admin/users/7":                              "web admin",
	} {
		if got := endpoint(p); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}

func TestSetupIsOffWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	shutdown, err := Setup(context.Background(), Options{})
	if err != nil || (Options{}).Enabled() || shutdown(context.Background()) != nil {
		t.Fatalf("enabled without an endpoint: %v", err)
	}
}

func TestMiddlewarePassesRequests(t *testing.T) {
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
	if w.Code != http.StatusTeapot {
		t.Fatalf("status %d", w.Code)
	}
}

func TestRequestErrorLevel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	if RequestErrorLevel(ctx, context.Canceled) != slog.LevelError {
		t.Fatal("internal cancellation hidden")
	}
	cancel()
	if RequestErrorLevel(ctx, fmt.Errorf("list: %w", context.Canceled)) != slog.LevelDebug {
		t.Fatal("request cancellation logged as error")
	}
	if RequestErrorLevel(ctx, context.DeadlineExceeded) != slog.LevelError {
		t.Fatal("deadline hidden")
	}
}

func TestWithRouteLabelsMatchedAndUnmatched(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/slm/policies/{id}", func(w http.ResponseWriter, r *http.Request) {})
	h := WithRoute(mux)
	for req, want := range map[string]string{
		"GET /admin/slm/policies/7":   "/admin/slm/policies/{id}",
		"GET /nope/secret-name-12345": "unmatched",
	} {
		lab := &otelhttp.Labeler{}
		r := httptest.NewRequest(strings.Fields(req)[0], strings.Fields(req)[1], nil).WithContext(otelhttp.ContextWithLabeler(context.Background(), lab))
		h.ServeHTTP(httptest.NewRecorder(), r)
		got := ""
		for _, kv := range lab.Get() {
			if kv.Key == "http.route" {
				got = kv.Value.AsString()
			}
		}
		if got != want {
			t.Errorf("%s: http.route %q, want %q", req, got, want)
		}
	}
}
