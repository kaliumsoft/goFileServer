package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"

	"kaliumstorage/internal/config"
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

func logHandler(w io.Writer, format string, opts *slog.HandlerOptions) slog.Handler {
	if format == "json" {
		return slog.NewJSONHandler(w, opts)
	}
	return slog.NewTextHandler(w, opts)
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
	console := logHandler(stderr, cfg.Console.Format, consoleOpts)
	var handlers []slog.Handler
	if cfg.Console.Enabled {
		handlers = append(handlers, console)
	}
	var file *os.File
	if cfg.File.Path != "" {
		file, err = os.OpenFile(cfg.File.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, nil, fmt.Errorf("logging.file.path: %w", err)
		}
		w := &logFileWriter{file: file, fallback: slog.New(console)}
		handlers = append(handlers, logHandler(w, cfg.File.Format, fileOpts))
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
