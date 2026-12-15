package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
