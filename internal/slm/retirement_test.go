package slm

import (
	"context"
	"testing"

	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestRetireRequiresApprovedPlan(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if err := RetireVerifiedGeneration(ctx, d, fs, 1, 1); err == nil {
		t.Fatal("retired generation without approved plan")
	}
}
