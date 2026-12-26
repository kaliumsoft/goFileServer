package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// fakeConnector returns errs in turn, then succeeds.
type fakeConnector struct {
	driver.Connector
	errs  []error
	calls int
	after func()
}

func (f *fakeConnector) Connect(context.Context) (driver.Conn, error) {
	f.calls++
	if f.after != nil {
		f.after()
	}
	if f.calls <= len(f.errs) {
		return nil, f.errs[f.calls-1]
	}
	return nil, nil
}

func TestConnectWaitsOnlyForAFreeSlot(t *testing.T) {
	full := fmt.Errorf("connect: %w", &pgconn.PgError{Code: "53300"})
	f := &fakeConnector{errs: []error{full, full}}
	if _, err := (waitConnector{Connector: f}).Connect(context.Background()); err != nil || f.calls != 3 {
		t.Fatalf("after two refusals: %v, %d calls", err, f.calls)
	}
	other := &pgconn.PgError{Code: "28P01"}
	f = &fakeConnector{errs: []error{other}}
	if _, err := (waitConnector{Connector: f}).Connect(context.Background()); !errors.Is(err, other) || f.calls != 1 {
		t.Fatalf("another error: %v, %d calls", err, f.calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f = &fakeConnector{errs: []error{full, full}, after: cancel}
	if _, err := (waitConnector{Connector: f}).Connect(ctx); !errors.Is(err, context.Canceled) || !errors.Is(err, full) || f.calls != 1 {
		t.Fatalf("cancelled: %v, %d calls", err, f.calls)
	}
}
