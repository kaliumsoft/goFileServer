// Package config loads the YAML config file.
package config

import (
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/storage"

	"gopkg.in/yaml.v3"
)

// Thumbnail retry timing used when the config leaves it at 0.
const (
	DefaultThumbRetryHours  = 4
	DefaultThumbGiveUpHours = 24
)

var nextcloudVersion = regexp.MustCompile(`^\d{1,4}(\.\d{1,4}){2,3}$`)

var oidcID = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)

type Logging struct {
	Console struct {
		Enabled bool     `yaml:"enabled"`
		Format  string   `yaml:"format"`
		Level   string   `yaml:"level"`
		Types   []string `yaml:"types"` // app, access, error, auth; empty = all
	} `yaml:"console"`
	File struct {
		Path   string   `yaml:"path"`
		Format string   `yaml:"format"`
		Level  string   `yaml:"level"`
		Types  []string `yaml:"types"`
	} `yaml:"file"`
}

type Config struct {
	Logging Logging `yaml:"logging"`
	Listen  string  `yaml:"listen"`
	BaseURL string  `yaml:"base_url"` // public URL, e.g. https://cloud.example.com
	DataDir string  `yaml:"data_dir"`
	// Name served beside remote.php, default "files".
	FilesPath string `yaml:"files_path"`
	// Nextcloud version reported to clients, 3 or 4 numbers such as 35.0.4; empty = built-in default.
	NextcloudVersion string `yaml:"nextcloud_version"`
	Redis            string `yaml:"redis_url"` // empty = DB-backed kv; may hold a password, never log it
	// Reverse proxies whose X-Forwarded-For is trusted for client IPs (login throttling), e.g. ["10.0.0.0/8"].
	TrustedProxiesRaw []string       `yaml:"trusted_proxies"`
	TrustedProxies    []netip.Prefix `yaml:"-"`
	OIDC              []OIDCProvider `yaml:"oidc"`
	Retention         struct {
		VersionDays int `yaml:"version_days"`
		TrashDays   int `yaml:"trash_days"`
	} `yaml:"retention"`

	// Chunked-upload limits in MiB; 0 = built-in default (1024 per chunk, 20480 staged per user).
	// A thumbnail that fails is retried this many hours after the last attempt, and marked bad when an attempt
	// fails this many hours after the first. 0 = default (4 and 24).
	Thumbnails struct {
		RetryAfterHours  int `yaml:"retry_after_hours"`
		GiveUpAfterHours int `yaml:"give_up_after_hours"`
	}
	// Fsync, when false, skips fsync of stored files: faster uploads, but a file acknowledged before a crash can be lost.
	Fsync *bool `yaml:"fsync"`
	// Activity, when false, stops recording the Activity page events. Existing rows stay.
	Activity *bool `yaml:"activity"`
	SLM      struct {
		Observe bool `yaml:"observe"`
		Worker  bool `yaml:"worker"`
		// Parallel is how many mirror copies are uploaded to object stores at once, 1 to 32. 0 = 4.
		Parallel       Parallel `yaml:"parallel"`
		MirrorStorages []int64  `yaml:"mirror_storages"`
		// TimeScale speeds up policy day counts for tests: one day counts as 1/TimeScale real days. 0 = env NCCLONE_SLM_TIME_SCALE, else 1.
		TimeScale float64 `yaml:"time_scale"`
		// CheckInterval is how often the background mirror check runs. 0 = 1h.
		CheckInterval time.Duration `yaml:"check_interval"`
		// RecheckAfter is the least time between two read-backs of one replica, one value or one per storage kind.
		// 0 or left out = 24h for copies on local storages, 365 days for others.
		RecheckAfter Recheck `yaml:"recheck_after"`
	} `yaml:"slm"`

	// OpenTelemetry export. Each set key overrides its OTEL_* environment variable; unset keys keep the environment.
	Telemetry struct {
		Endpoint           string            `yaml:"endpoint"`            // OTEL_EXPORTER_OTLP_ENDPOINT, base URL
		TracesEndpoint     string            `yaml:"traces_endpoint"`     // OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, full URL
		MetricsEndpoint    string            `yaml:"metrics_endpoint"`    // OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, full URL
		ServiceName        string            `yaml:"service_name"`        // OTEL_SERVICE_NAME
		ResourceAttributes map[string]string `yaml:"resource_attributes"` // OTEL_RESOURCE_ATTRIBUTES
		Headers            map[string]string `yaml:"headers"`             // OTEL_EXPORTER_OTLP_HEADERS; may hold tokens, never log
		TracesSampler      string            `yaml:"traces_sampler"`      // OTEL_TRACES_SAMPLER
		TracesSamplerArg   *float64          `yaml:"traces_sampler_arg"`  // OTEL_TRACES_SAMPLER_ARG
	} `yaml:"telemetry"`
	Uploads struct {
		MaxChunkMB  int64  `yaml:"max_chunk_mb"`
		MaxStagedMB int64  `yaml:"max_staged_mb"`
		TempDir     string `yaml:"temp_dir"` // chunk staging and upload spooling; default <data_dir>/uploads (see UploadTempDir)
	} `yaml:"uploads"`

	Database struct {
		Driver string `yaml:"driver"` // sqlite | postgres
		DSN    string `yaml:"dsn"`
	} `yaml:"database"`
}

// Parallel is the value of slm.parallel.
type Parallel int

func (p *Parallel) UnmarshalYAML(n *yaml.Node) error {
	var v int
	if err := n.Decode(&v); err != nil || n.Tag != "!!int" || v < 0 || v > 32 {
		return fmt.Errorf("slm.parallel: %q is not valid; use a whole number from 1 to 32", n.Value)
	}
	*p = Parallel(v)
	return nil
}

// Recheck holds slm.recheck_after per storage kind; "" is the single value that applies to all kinds. A negative
// time means never.
type Recheck map[string]time.Duration

func (r *Recheck) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		d, err := recheckTime("slm.recheck_after", n)
		*r = Recheck{"": d}
		return err
	}
	var values map[string]yaml.Node
	if err := n.Decode(&values); err != nil {
		return fmt.Errorf("slm.recheck_after: %w", err)
	}
	*r = Recheck{}
	for kind, v := range values {
		if !slices.Contains(storage.Kinds(), kind) {
			return fmt.Errorf("slm.recheck_after: unknown storage kind %q; valid kinds are %s", kind, strings.Join(storage.Kinds(), ", "))
		}
		if v.Tag == "!!null" {
			continue
		}
		d, err := recheckTime("slm.recheck_after."+kind, &v)
		if err != nil {
			return err
		}
		(*r)[kind] = d
	}
	return nil
}

// recheckTime reads never, whole days such as 30d, or a Go duration.
func recheckTime(key string, n *yaml.Node) (time.Duration, error) {
	const day = 24 * time.Hour
	if n.Kind == yaml.ScalarNode {
		if n.Value == "never" {
			return -1, nil
		}
		if days, ok := strings.CutSuffix(n.Value, "d"); ok {
			if v, err := strconv.ParseUint(days, 10, 64); err == nil && v <= uint64(math.MaxInt64/day) {
				return time.Duration(v) * day, nil
			}
		} else if d, err := time.ParseDuration(n.Value); err == nil && d >= 0 {
			return d, nil
		}
	}
	return 0, fmt.Errorf("%s: %q is not valid; use whole days such as 30d, a duration such as 24h, or never", key, n.Value)
}

type OIDCProvider struct {
	ID               string   `yaml:"id"`
	Name             string   `yaml:"name"`
	IssuerURL        string   `yaml:"issuer_url"`
	ClientID         string   `yaml:"client_id"`
	ClientSecret     string   `yaml:"client_secret"`
	Scopes           []string `yaml:"scopes"`
	UsernameClaim    string   `yaml:"username_claim"`
	DisplayNameClaim string   `yaml:"display_name_claim"`
	EmailClaim       string   `yaml:"email_claim"`
	GroupsClaim      string   `yaml:"groups_claim"`
	AdminGroups      []string `yaml:"admin_groups"`
	AdminClaim       string   `yaml:"admin_claim"`
}

// UploadTempDir is where chunked uploads are staged and upload bodies are spooled: uploads.temp_dir, else <data_dir>/uploads.
func (c *Config) UploadTempDir() string {
	d := c.Uploads.TempDir
	if d == "" {
		d = filepath.Join(c.DataDir, "uploads")
	}
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return d
}

// DefaultLogging is the logging setup without a configuration: everything from INFO up as text on the console.
func DefaultLogging() (l Logging) {
	l.Console.Enabled = true
	return l
}

func Load(path string) (*Config, error) {
	c := &Config{Listen: ":8080", DataDir: "./data"}
	c.Logging = DefaultLogging()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(b, c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.BaseURL == "" {
		c.BaseURL = os.Getenv("NCCLONE_BASE_URL")
	}
	if c.FilesPath == "" {
		c.FilesPath = os.Getenv("NCCLONE_FILES_PATH")
	}
	if c.NextcloudVersion == "" {
		c.NextcloudVersion = os.Getenv("NCCLONE_NEXTCLOUD_VERSION")
	}
	if v := c.NextcloudVersion; v != "" && !nextcloudVersion.MatchString(v) {
		return nil, fmt.Errorf("nextcloud_version: %q is not valid; use 3 or 4 numbers separated by dots, such as 35.0.4", v)
	}
	if c.Redis == "" {
		c.Redis = os.Getenv("NCCLONE_REDIS_URL")
	}
	if c.SLM.TimeScale == 0 {
		if v, err := strconv.ParseFloat(os.Getenv("NCCLONE_SLM_TIME_SCALE"), 64); err == nil {
			c.SLM.TimeScale = v
		}
	}
	if c.SLM.Parallel == 0 {
		c.SLM.Parallel = 4
	}
	if c.SLM.CheckInterval < 0 {
		return nil, fmt.Errorf("slm.check_interval must not be negative")
	}
	if c.SLM.TimeScale < 0 {
		return nil, fmt.Errorf("slm.time_scale must not be negative")
	}
	if a := c.Telemetry.TracesSamplerArg; a != nil && (*a < 0 || *a > 1) {
		return nil, fmt.Errorf("telemetry.traces_sampler_arg must be between 0 and 1")
	}
	if c.Uploads.MaxChunkMB < 0 || c.Uploads.MaxStagedMB < 0 || c.Uploads.MaxChunkMB > 1<<30 || c.Uploads.MaxStagedMB > 1<<30 {
		return nil, fmt.Errorf("uploads.max_chunk_mb and uploads.max_staged_mb must be between 0 and %d", 1<<30)
	}
	// The check uses the effective values: with one of them unset, the other must still fit the default of its partner.
	retry, giveUp := c.Thumbnails.RetryAfterHours, c.Thumbnails.GiveUpAfterHours
	if retry == 0 {
		retry = DefaultThumbRetryHours
	}
	if giveUp == 0 {
		giveUp = DefaultThumbGiveUpHours
	}
	if t := c.Thumbnails; t.RetryAfterHours < 0 || t.GiveUpAfterHours < 0 || t.RetryAfterHours > 8760 || t.GiveUpAfterHours > 8760 || giveUp < retry {
		return nil, fmt.Errorf("thumbnails: hours must be between 0 and 8760, and give_up_after_hours at least retry_after_hours")
	}
	if c.BaseURL == "" {
		return nil, fmt.Errorf("base_url is required (config file or NCCLONE_BASE_URL)")
	}
	for _, s := range c.TrustedProxiesRaw {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil {
				return nil, fmt.Errorf("trusted_proxies: %q is not an IP or CIDR", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		c.TrustedProxies = append(c.TrustedProxies, p)
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("base_url must be an absolute http(s) URL")
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.DataDir, err = filepath.Abs(c.DataDir); err != nil {
		return nil, err
	}
	switch c.Database.Driver {
	case "", "sqlite":
		c.Database.Driver = "sqlite"
		if c.Database.DSN == "" {
			c.Database.DSN = filepath.Join(c.DataDir, "ncclone.db")
		}
	case "postgres":
		if c.Database.DSN == "" {
			return nil, fmt.Errorf("database.dsn is required for postgres")
		}
	default:
		return nil, fmt.Errorf("database.driver must be sqlite or postgres")
	}
	seen := map[string]bool{}
	for _, o := range c.OIDC {
		if seen[o.ID] {
			return nil, fmt.Errorf("oidc: duplicate id %q", o.ID)
		}
		seen[o.ID] = true
		if err := o.Validate(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Validate checks a provider the same way for the config file and the admin page.
func (o OIDCProvider) Validate() error {
	if !oidcID.MatchString(o.ID) {
		return fmt.Errorf("oidc: id %q must match [a-z0-9_-]{1,40}", o.ID)
	}
	if u, err := url.Parse(o.IssuerURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return fmt.Errorf("oidc %s: issuer_url must be an https URL", o.ID)
	}
	if o.ClientID == "" {
		return fmt.Errorf("oidc %s: client_id is required", o.ID)
	}
	return nil
}

// Secure reports whether the public URL is https (for cookie flags).
func (c *Config) Secure() bool { return strings.HasPrefix(c.BaseURL, "https://") }

// FsyncOn reports whether stored files are fsynced. Default true.
func (c *Config) FsyncOn() bool { return c.Fsync == nil || *c.Fsync }

// ActivityOn reports whether file events are recorded for the Activity page. Default true.
func (c *Config) ActivityOn() bool { return c.Activity == nil || *c.Activity }
