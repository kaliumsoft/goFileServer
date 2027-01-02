package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCLIErrorOutput(t *testing.T) {
	if os.Getenv("KALIUMSTORAGE_TEST_CLI_ERROR") == "1" {
		args := flag.Args()
		flag.CommandLine = flag.NewFlagSet("kaliumstorage", flag.ExitOnError)
		os.Args = append([]string{"kaliumstorage"}, args...)
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCLIErrorOutput$", "--", "-config", missing, "user", "add")
	cmd.Env = append(os.Environ(), "KALIUMSTORAGE_TEST_CLI_ERROR=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit: %v; stderr: %s", err, &stderr)
	}
	text := stderr.String()
	if !strings.HasPrefix(text, "Error: user add needs a username.\n\nusage:") ||
		!strings.Contains(text, "\n  add <name> [admin]") || strings.Contains(text, `\n`) ||
		strings.Contains(text, "ERROR fatal") || stdout.Len() != 0 {
		t.Fatalf("unreadable CLI error: stdout=%q stderr=%q", &stdout, text)
	}
}

func TestUserArgumentErrorsPrecedeDatabaseAccess(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "Choose a user command."},
		{[]string{"add"}, "user add needs a username."},
		{[]string{"passwd"}, "user passwd needs a username."},
		{[]string{"delete"}, "user delete needs a username."},
		{[]string{"admin", "alice"}, "user admin needs on or off after the username."},
		{[]string{"admin", "alice", "maybe"}, "user admin needs on or off after the username."},
		{[]string{"unknown"}, `Unknown user command "unknown".`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			err := userCmd(filepath.Join(t.TempDir(), "missing.yaml"), tc.args, strings.NewReader(""), io.Discard)
			if err == nil || !strings.HasPrefix(err.Error(), tc.want+"\n\n"+userUsage) {
				t.Fatalf("wanted argument error before opening config/database: %v", err)
			}
		})
	}
}

func TestStartupFileErrorsIdentifyOperation(t *testing.T) {
	for _, entry := range []struct {
		name string
		run  func(string) error
	}{
		{"server", run},
		{"user command", func(path string) error {
			return userCmd(path, []string{"list"}, strings.NewReader(""), io.Discard)
		}},
	} {
		t.Run(entry.name, func(t *testing.T) {
			dir := t.TempDir()
			err := entry.run(filepath.Join(dir, "missing.yaml"))
			var pathErr *os.PathError
			if err == nil || !strings.HasPrefix(err.Error(), "read configuration:") || !errors.As(err, &pathErr) {
				t.Fatalf("configuration error lacks context or cause: %v", err)
			}
			data := filepath.Join(dir, "not-a-folder")
			if err := os.WriteFile(data, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfg, []byte("base_url: http://localhost\ndata_dir: "+strconv.Quote(data)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			err = entry.run(cfg)
			if err == nil || !strings.Contains(err.Error(), "create data folder") ||
				!strings.Contains(err.Error(), data) || !errors.As(err, &pathErr) {
				t.Fatalf("data folder error lacks context or cause: %v", err)
			}
		})
	}
}

func TestServerCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestCLIErrorOutput$", "--"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "KALIUMSTORAGE_TEST_CLI_ERROR=1", "KALIUMSTORAGE_CONFIG=", "KALIUMSTORAGE_ADMIN_USER=admin", "KALIUMSTORAGE_ADMIN_PASSWORD=test-server-password")
		return cmd
	}
	for _, args := range [][]string{nil, {"-config", "missing.yaml"}} {
		if out, err := command(args...).CombinedOutput(); err != nil || !bytes.Contains(out, []byte("server start")) || !bytes.Contains(out, []byte("server stop")) {
			t.Fatalf("help: %v %s", err, out)
		}
	}
	if err := command("server", "typo").Run(); err == nil {
		t.Fatal("invalid command succeeded")
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("base_url: http://localhost\nlisten: 127.0.0.1:0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	server := command("-config", "config.yaml", "server", "start")
	var logs bytes.Buffer
	server.Stderr = &logs
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	for ctx.Err() == nil {
		if _, err := os.Stat(filepath.Join(dir, "data", "kaliumstorage.db")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	out, err := command("-config", "config.yaml", "server", "stop").CombinedOutput()
	if err != nil {
		cancel()
	}
	if waitErr := server.Wait(); err != nil || waitErr != nil || !strings.Contains(logs.String(), "listening") {
		t.Fatalf("stop: %v %s, server: %v %s", err, out, waitErr, logs.String())
	}
}
