package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"kaliumstorage/internal/config"
)

const stopFile = ".kaliumstorage-stop"

func stopServer(cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("read configuration: %w", err)
	}
	path := filepath.Join(cfg.DataDir, stopFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("request shutdown: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	defer os.Remove(path)
	// Also ask a server from before the rename. No O_EXCL: a new server never removes a leftover.
	legacy := filepath.Join(cfg.DataDir, legacyStopFile)
	if err := os.WriteFile(legacy, nil, 0600); err != nil {
		return fmt.Errorf("request shutdown: %w", err)
	}
	defer os.Remove(legacy)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		for _, p := range []string{path, legacy} {
			if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
				return nil
			} else if err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("no server acknowledged shutdown in %s", cfg.DataDir)
}

func watchStop(ctx context.Context, dir string, stop context.CancelFunc) {
	path := filepath.Join(dir, stopFile)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
				stop()
				os.Remove(path)
				return
			}
		}
	}
}
