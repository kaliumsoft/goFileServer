package config

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, body string) error {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte("base_url: https://x.test\ndata_dir: "+filepath.ToSlash(t.TempDir())+"\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(p)
	return err
}

func TestOIDCValidation(t *testing.T) {
	ok := "oidc:\n  - {id: authentik, issuer_url: https://a.test/o/x/, client_id: c}\n"
	if err := load(t, ok); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"http issuer": "oidc:\n  - {id: a, issuer_url: http://a.test/, client_id: c}\n",
		"bad id":      "oidc:\n  - {id: 'A b', issuer_url: https://a.test/, client_id: c}\n",
		"no client":   "oidc:\n  - {id: a, issuer_url: https://a.test/}\n",
		"duplicate":   "oidc:\n  - {id: a, issuer_url: https://a.test/, client_id: c}\n  - {id: a, issuer_url: https://b.test/, client_id: c}\n",
	} {
		if err := load(t, body); err == nil || !strings.Contains(err.Error(), "oidc") {
			t.Fatalf("%s accepted (err=%v)", name, err)
		}
	}
}

func TestUploadLimits(t *testing.T) {
	if err := load(t, "uploads:\n  max_chunk_mb: 512\n  max_staged_mb: 102400\n"); err != nil {
		t.Fatalf("valid limits rejected: %v", err)
	}
	if err := load(t, "uploads:\n  max_chunk_mb: -1\n"); err == nil || !strings.Contains(err.Error(), "uploads.max_chunk_mb") {
		t.Fatalf("negative limit accepted: %v", err)
	}
}

func TestThumbnailHours(t *testing.T) {
	if err := load(t, "thumbnails:\n  retry_after_hours: 2\n  give_up_after_hours: 12\n"); err != nil {
		t.Fatalf("valid hours rejected: %v", err)
	}
	for _, body := range []string{"thumbnails:\n  retry_after_hours: -1\n", "thumbnails:\n  retry_after_hours: 10\n  give_up_after_hours: 5\n",
		"thumbnails:\n  retry_after_hours: 30\n", "thumbnails:\n  give_up_after_hours: 2\n"} {
		if err := load(t, body); err == nil || !strings.Contains(err.Error(), "thumbnails") {
			t.Fatalf("%q accepted: %v", body, err)
		}
	}
}

func TestUploadTempDir(t *testing.T) {
	c := &Config{DataDir: filepath.Join(t.TempDir(), "data")}
	if got := c.UploadTempDir(); got != filepath.Join(c.DataDir, "uploads") {
		t.Fatalf("default temp dir: %s", got)
	}
	other := filepath.Join(t.TempDir(), "big")
	c.Uploads.TempDir = other
	if got := c.UploadTempDir(); got != other {
		t.Fatalf("configured temp dir: %s", got)
	}
}

func TestSLMObservation(t *testing.T) {
	if err := load(t, "slm:\n  observe: true\n"); err != nil {
		t.Fatal(err)
	}
}

func TestSLMWorker(t *testing.T) {
	if err := load(t, "slm:\n  worker: true\n"); err != nil {
		t.Fatal(err)
	}
}

func TestSLMRecheckAfter(t *testing.T) {
	const day = 24 * time.Hour
	parse := func(value string) (*Config, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte("base_url: https://x.test\nslm:\n  "+value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	one := func(d time.Duration) Recheck { return Recheck{"": d} }
	for line, want := range map[string]Recheck{
		"worker: true": nil, "recheck_after:": nil,
		"recheck_after: 0": one(0), "recheck_after: 0d": one(0), "recheck_after: 0s": one(0),
		"recheck_after: 30d": one(30 * day), `recheck_after: "365d"`: one(365 * day), "recheck_after: 106751d": one(106751 * day),
		"recheck_after: 24h": one(day), "recheck_after: 720h": one(720 * time.Hour), "recheck_after: 90m": one(90 * time.Minute),
		"recheck_after: never":                  one(-1),
		"recheck_after: {s3: 365d, local: 30d}": {"s3": 365 * day, "local": 30 * day},
		"recheck_after:\n    s3: never":         {"s3": -1},
		"recheck_after: {local: 0, s3: }":       {"local": 0},
		"recheck_after: {}":                     {},
	} {
		c, err := parse(line)
		if err != nil {
			t.Errorf("%s: %v", line, err)
		} else if !maps.Equal(c.SLM.RecheckAfter, want) {
			t.Errorf("%s: %v, want %v", line, c.SLM.RecheckAfter, want)
		}
	}
	for _, value := range []string{"30days", "d", "-1d", "1.5d", "106752d", "99999999999999999999d", "30", "-1h", "Never", "[1d]"} {
		for line, key := range map[string]string{"recheck_after: " + value: "slm.recheck_after:", "recheck_after: {s3: " + value + "}": "slm.recheck_after.s3:"} {
			if _, err := parse(line); err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "30d") {
				t.Errorf("%s: %v", line, err)
			}
		}
	}
	for line, want := range map[string]string{
		"recheck_after: {webdav: never}":  `unknown storage kind "webdav"; valid kinds are local, s3`,
		`recheck_after: {"": 30d}`:        `unknown storage kind ""`,
		"recheck_after: {s3: 1d, s3: 2d}": "slm.recheck_after",
	} {
		if _, err := parse(line); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", line, err)
		}
	}
}

func TestSLMParallel(t *testing.T) {
	parse := func(body string) (*Config, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte("base_url: https://x.test\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	for body, want := range map[string]Parallel{"": 4, "slm:\n  worker: true\n": 4, "slm:\n  parallel:\n": 4, "slm:\n  parallel: 0\n": 4,
		"slm:\n  parallel: 1\n": 1, "slm:\n  parallel: 32\n": 32} {
		if c, err := parse(body); err != nil || c.SLM.Parallel != want {
			t.Errorf("%q: %v, want %d", body, err, want)
		}
	}
	for _, value := range []string{"-1", "33", "two", "1.5", "[2]"} {
		if _, err := parse("slm:\n  parallel: " + value + "\n"); err == nil || !strings.Contains(err.Error(), "slm.parallel") {
			t.Errorf("%s: %v", value, err)
		}
	}
}
