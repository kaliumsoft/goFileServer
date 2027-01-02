package db_test

import (
	"context"
	"database/sql"
	"testing"

	"kaliumstorage/internal/dbtest"
)

// Connections in use at once must stay open afterwards, or parallel queries reconnect all the time.
func TestPoolKeepsIdleConnections(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	for range 2 {
		var conns [12]*sql.Conn
		for i := range conns {
			c, err := d.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conns[i] = c
			var one int
			if err := c.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range conns {
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if s := d.Stats(); s.MaxIdleClosed != 0 || s.Idle < len(conns) {
			t.Fatalf("idle connections were closed: MaxIdleClosed=%d Idle=%d", s.MaxIdleClosed, s.Idle)
		}
	}
}
