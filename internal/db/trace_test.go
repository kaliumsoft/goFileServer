package db_test

import (
	"context"
	"strings"
	"testing"

	"kaliumstorage/internal/dbtest"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestQueriesBecomeSpansWithoutArguments(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	if !ok {
		previous := otel.GetTracerProvider()
		tp = sdktrace.NewTracerProvider()
		otel.SetTracerProvider(tp)
		t.Cleanup(func() {
			otel.SetTracerProvider(previous)
			if err := tp.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	tp.RegisterSpanProcessor(rec)
	t.Cleanup(func() { tp.UnregisterSpanProcessor(rec) })
	d := dbtest.Open(t)
	system := "sqlite"
	if d.PG {
		system = "postgresql"
	}
	ctx := context.Background()
	if _, err := d.Exec(ctx, `CREATE TABLE x (v TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO x (v) VALUES (?)`, "secret-file-name.txt"); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, s := range rec.Ended() {
		var correctSystem, insert bool
		for _, a := range s.Attributes() {
			if strings.Contains(a.Value.Emit(), "secret-file-name") {
				t.Fatalf("argument leaked into span %s: %v", s.Name(), a)
			}
			if a.Key == "db.system" && a.Value.AsString() == system {
				correctSystem = true
			}
			if a.Key == "db.query.text" && strings.HasPrefix(a.Value.AsString(), "INSERT INTO x") {
				insert = true
			}
		}
		if correctSystem && insert {
			found = true
			t.Logf("%s SQL trace: %s", system, s.SpanContext().TraceID())
		}
	}
	if !found {
		t.Fatalf("no %s span among %d spans", system, len(rec.Ended()))
	}
}

func TestMain(m *testing.M) { dbtest.Main(m) }
