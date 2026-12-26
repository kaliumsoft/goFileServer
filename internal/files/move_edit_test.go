package files

import (
	"context"
	"errors"
	"testing"
)

// A background job releases the storage lock while it copies, so the user can save over the source meanwhile.
func TestSaveDuringBackgroundTransfer(t *testing.T) {
	for _, c := range []struct {
		name, src, file string
		move, edit      bool
	}{
		{"move of an edited file", "a.raw", "a.raw", true, true},
		{"move of a folder with an edited file", "Photos", "Photos/deep/a.raw", true, true},
		{"move without an edit", "Photos", "Photos/deep/a.raw", true, false},
		{"copy of an edited file", "a.raw", "a.raw", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			s, sid, _ := lifecycleService(t)
			if c.src != c.file {
				for _, d := range []string{"Photos", "Photos/deep"} {
					if _, err := s.Mkdir(ctx, sid, d); err != nil {
						t.Fatal(err)
					}
				}
			}
			putText(t, s, sid, c.file, "rating=1")
			src, err := s.Get(ctx, sid, c.src)
			if err != nil {
				t.Fatal(err)
			}
			var other int64
			if err := s.DB.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', ?) RETURNING id`, `{"Root":"`+t.TempDir()+`"}`).Scan(&other); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(ctx, other, ""); err != nil {
				t.Fatal(err)
			}
			gctx := WithGate(ctx, Gate{Release: func() {}, Acquire: func(context.Context) error {
				if c.edit {
					putText(t, s, sid, c.file, "rating=5") // same size, after the bytes were copied
				}
				return nil
			}})
			transfer := s.CopyTo
			if c.move {
				transfer = s.MoveTo
			}
			_, _, err = transfer(gctx, src, other, c.src, false)
			if c.move && c.edit {
				var reason *Reason
				if !errors.As(err, &reason) || reason.Text != "the source changed during the copy; try again" {
					t.Fatalf("got %v, want the source changed error", err)
				}
				if got := readText(t, s, sid, c.file); got != "rating=5" {
					t.Fatalf("source holds %q", got)
				}
				if _, err := s.Get(ctx, other, c.src); !errors.Is(err, ErrNotExist) {
					t.Fatalf("destination left behind: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got := readText(t, s, other, c.file); got != "rating=1" {
					t.Fatalf("destination holds %q", got)
				}
				if _, err := s.Get(ctx, sid, c.src); c.move != errors.Is(err, ErrNotExist) {
					t.Fatalf("source after the transfer: %v", err)
				}
			}
			var journal int
			if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM file_operations`).Scan(&journal); err != nil || journal != 0 {
				t.Fatalf("journal rows %d, %v", journal, err)
			}
		})
	}
}
