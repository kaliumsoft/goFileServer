package slm

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestFollowPause(t *testing.T) {
	for run, want := range map[time.Duration]time.Duration{
		0: 0, 3 * time.Millisecond: 30 * time.Millisecond, time.Second: 10 * time.Second, time.Hour: time.Minute,
	} {
		if got := followPause(run); got != want {
			t.Errorf("followPause(%v) = %v, want %v", run, got, want)
		}
	}
}

// Signals during the pause lead to one run when it ends; a tick does not wait.
func TestFollowerPausesSignals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		signal, tick := make(chan struct{}, 1), make(chan time.Time)
		start := time.Now()
		var runs []time.Duration
		done := make(chan struct{})
		go func() {
			defer close(done)
			paced(ctx, signal, tick, func() { runs = append(runs, time.Since(start)); time.Sleep(time.Second) }, func() {})
		}()
		notify := func() {
			select {
			case signal <- struct{}{}:
			default:
			}
		}
		notify()
		time.Sleep(2 * time.Second)
		notify()
		notify()
		time.Sleep(time.Minute) // past the second run and its pause
		notify()                // quiet period: at once
		time.Sleep(2 * time.Second)
		tick <- time.Now() // during a pause
		time.Sleep(2 * time.Second)
		cancel() // during a pause
		<-done
		want := []time.Duration{0, 11 * time.Second, 62 * time.Second, 64 * time.Second}
		if len(runs) != len(want) {
			t.Fatalf("runs at %v, want %v", runs, want)
		}
		for i := range want {
			if runs[i] != want[i] {
				t.Fatalf("runs at %v, want %v", runs, want)
			}
		}
	})
}
