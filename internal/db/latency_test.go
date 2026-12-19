package db

import (
	"testing"
	"time"
)

func TestLatencyPercentiles(t *testing.T) {
	var l Latency
	if l.Percentile(0.99) != 0 {
		t.Fatal("percentile of nothing")
	}
	l[bucket(time.Millisecond)] = 98
	l[bucket(time.Second)] = 2
	for p, want := range map[float64]time.Duration{0.5: time.Millisecond, 0.95: time.Millisecond, 0.99: time.Second} {
		if got := l.Percentile(p); got < want || got > want*5/4 {
			t.Errorf("p%v = %v, want about %v", p*100, got, want)
		}
	}
	if bucket(time.Hour) != latencyBuckets-1 || bucket(0) != 0 {
		t.Fatal("out of range durations")
	}
}
