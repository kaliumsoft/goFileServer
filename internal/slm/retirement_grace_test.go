package slm

import (
	"testing"
	"time"
)

func TestGraceExpiredAtExactBoundary(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	if !graceExpired(now, now.Add(-14*24*time.Hour), 14) {
		t.Fatal("14-day grace should expire at the boundary")
	}
	if graceExpired(now, now.Add(-14*24*time.Hour+time.Second), 14) {
		t.Fatal("14-day grace expired before the boundary")
	}
	if !graceExpired(now, now.Add(-31*24*time.Hour), 31) {
		t.Fatal("31-day grace should expire at the boundary")
	}
}

func TestGraceExpiredUsesTestTimeScale(t *testing.T) {
	SetTimeScale(288)
	t.Cleanup(func() { SetTimeScale(1) })
	now := time.Date(2026, 12, 16, 0, 5, 0, 0, time.UTC)
	anchor := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	if !graceExpired(now, anchor, 1) {
		t.Fatal("one scaled day should expire after five minutes")
	}
}
