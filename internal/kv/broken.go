package kv

import (
	"context"
	"time"
)

// Broken returns a store whose every call fails with err, as a down Redis would. For tests of callers that must
// behave safely when the store is unavailable.
func Broken(err error) *Store { return &Store{b: brokenBackend{err}} }

type brokenBackend struct{ err error }

func (b brokenBackend) set(context.Context, string, string, time.Duration) error { return b.err }
func (b brokenBackend) get(context.Context, string) (string, error)              { return "", b.err }
func (b brokenBackend) delete(context.Context, string) error                     { return b.err }
func (b brokenBackend) take(context.Context, string) (string, error)             { return "", b.err }
func (b brokenBackend) incr(context.Context, string, time.Duration) (int, error) { return 0, b.err }
func (b brokenBackend) sweep(context.Context) error                              { return b.err }
