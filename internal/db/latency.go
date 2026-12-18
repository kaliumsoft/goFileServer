package db

import (
	"math"
	"sync/atomic"
	"time"
)

// Query times are counted in buckets that grow by a quarter, from 10 µs to about 9 minutes.
const (
	latencyBuckets = 80
	latencyFirst   = 10 * time.Microsecond
	latencyGrowth  = 1.25
)

var latency [latencyBuckets]atomic.Uint64

// Latency is a count of queries per duration bucket.
type Latency [latencyBuckets]uint64

func observe(start time.Time) { latency[bucket(time.Since(start))].Add(1) }

func bucket(d time.Duration) int {
	if d <= latencyFirst {
		return 0
	}
	return min(latencyBuckets-1, int(math.Ceil(math.Log(float64(d)/float64(latencyFirst))/math.Log(latencyGrowth))))
}

// TakeLatency returns the queries counted since the last call and starts again. It has one caller, the sampler.
func TakeLatency() Latency {
	var l Latency
	for i := range latency {
		l[i] = latency[i].Swap(0)
	}
	return l
}

func (l *Latency) Add(o Latency) {
	for i, n := range o {
		l[i] += n
	}
}

func (l Latency) Count() (n uint64) {
	for _, c := range l {
		n += c
	}
	return n
}

// Percentile is the upper edge of the bucket holding the p-th percentile (0 < p <= 1), so up to a quarter high.
func (l Latency) Percentile(p float64) time.Duration {
	want := uint64(math.Ceil(p * float64(l.Count())))
	var seen uint64
	for i, c := range l {
		if seen += c; seen >= want && c > 0 {
			return time.Duration(float64(latencyFirst) * math.Pow(latencyGrowth, float64(i)))
		}
	}
	return 0
}
