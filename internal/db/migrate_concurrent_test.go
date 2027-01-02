package db_test

import (
	"context"
	"sync"
	"testing"

	"kaliumstorage/internal/dbtest"
)

// Two nodes starting together must both succeed: on PostgreSQL the migration lock makes the second one wait and then find nothing to do.
func TestConcurrentMigrateSucceeds(t *testing.T) {
	d := dbtest.Open(t)
	if !d.PG {
		t.Skip("PostgreSQL only: the lock is a no-op on SQLite")
	}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = d.Migrate(context.Background())
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("migrate %d: %v", i, err)
		}
	}
}
