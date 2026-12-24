package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"ncclone/internal/config"
	"ncclone/internal/logs"
)

const levelTrace = slog.LevelDebug - 4

func logOptions(format, level string) (*slog.HandlerOptions, error) {
	switch format {
	case "", "text", "json":
	default:
		return nil, fmt.Errorf("format must be text or json")
	}
	opts := &slog.HandlerOptions{}
	switch strings.ToLower(level) {
	case "trace":
		opts.Level = levelTrace
		opts.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.LevelKey && a.Value.Any() == levelTrace {
				return slog.String(slog.LevelKey, "TRACE")
			}
			return a
		}
	case "debug", "debugf":
		opts.Level = slog.LevelDebug
	case "", "info":
		opts.Level = slog.LevelInfo
	case "warn":
		opts.Level = slog.LevelWarn
	case "error":
		opts.Level = slog.LevelError
	default:
		return nil, fmt.Errorf("level must be trace, debug, info, warn or error")
	}
	return opts, nil
}

// logHandler writes lines of the given types to w; no types means all.
func logHandler(w io.Writer, format string, opts *slog.HandlerOptions, types []string) (slog.Handler, error) {
	for _, t := range types {
		if !slices.Contains(logs.Types, t) {
			return nil, fmt.Errorf("types: unknown type %q, use %s", t, strings.Join(logs.Types, ", "))
		}
	}
	if len(types) == 0 {
		types = logs.Types
	}
	var mu sync.Mutex // each slog handler only locks for itself, and all of them share w
	h := logs.Handler{}
	for _, t := range types {
		o := *opts
		if t == logs.Access {
			o.ReplaceAttr = accessAttr(format, opts.ReplaceAttr)
		}
		tw := &typeWriter{w: w, mu: &mu}
		if format == "json" {
			tw.prefix, tw.skip = `{"type":"`+t+`",`, 1
			h[t] = slog.NewJSONHandler(tw, &o)
		} else {
			tw.prefix = "type=" + t + " "
			h[t] = slog.NewTextHandler(tw, &o)
		}
	}
	return h, nil
}

// accessAttr drops the empty message of access lines and writes the duration in JSON as milliseconds.
func accessAttr(format string, next func([]string, slog.Attr) slog.Attr) func([]string, slog.Attr) slog.Attr {
	return func(groups []string, a slog.Attr) slog.Attr {
		if a.Key == slog.MessageKey {
			return slog.Attr{}
		}
		if format == "json" && a.Key == "dur" && a.Value.Kind() == slog.KindDuration {
			return slog.Float64("dur_ms", float64(a.Value.Duration().Microseconds())/float64(time.Millisecond/time.Microsecond))
		}
		if next != nil {
			return next(groups, a)
		}
		return a
	}
}

// typeWriter puts the type first on each line. slog writes one line per call and cannot place a field before the time.
type typeWriter struct {
	w      io.Writer
	mu     *sync.Mutex
	prefix string
	skip   int // bytes of the line that prefix replaces
}

func (t *typeWriter) Write(p []byte) (int, error) {
	line := append([]byte(t.prefix), p[t.skip:]...)
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, err := t.w.Write(line); err != nil {
		return 0, err
	}
	return len(p), nil
}

func serverLogger(cfg config.Logging, stderr io.Writer) (*slog.Logger, *os.File, error) {
	consoleOpts, err := logOptions(cfg.Console.Format, cfg.Console.Level)
	if err != nil {
		return nil, nil, fmt.Errorf("logging.console: %w", err)
	}
	fileOpts, err := logOptions(cfg.File.Format, cfg.File.Level)
	if err != nil {
		return nil, nil, fmt.Errorf("logging.file: %w", err)
	}
	console, err := logHandler(stderr, cfg.Console.Format, consoleOpts, cfg.Console.Types)
	if err != nil {
		return nil, nil, fmt.Errorf("logging.console: %w", err)
	}
	var handlers []slog.Handler
	if cfg.Console.Enabled {
		handlers = append(handlers, console)
	}
	var file *os.File
	if cfg.File.Path != "" {
		// Whatever types the console shows, a failing log file must be reported there.
		fallback, err := logHandler(stderr, cfg.Console.Format, consoleOpts, nil)
		if err != nil {
			return nil, nil, err
		}
		w := &logFileWriter{fallback: slog.New(fallback)}
		h, err := logHandler(w, cfg.File.Format, fileOpts, cfg.File.Types)
		if err != nil {
			return nil, nil, fmt.Errorf("logging.file: %w", err)
		}
		file, err = os.OpenFile(cfg.File.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("logging.file.path: %w", err)
		}
		w.file = file
		handlers = append(handlers, h)
	}
	if len(handlers) == 0 {
		return nil, nil, fmt.Errorf("logging: enable console or set logging.file.path")
	}
	return slog.New(slog.NewMultiHandler(handlers...)), file, nil
}

// slog discards handler errors. Report the first failed file write even in file-only mode.
type logFileWriter struct {
	file     *os.File
	fallback *slog.Logger
	once     sync.Once
}

func (w *logFileWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if err != nil {
		w.once.Do(func() { w.fallback.Error("log file write failed", "err", err) })
	}
	return n, err
}
