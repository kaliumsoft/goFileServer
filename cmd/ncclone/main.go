// Command ncclone is a Nextcloud-client-compatible file server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"ncclone/internal/auth"
	"ncclone/internal/config"
	"ncclone/internal/dav"
	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/kv"
	"ncclone/internal/logs"
	"ncclone/internal/ocs"
	"ncclone/internal/slm"
	"ncclone/internal/storage"
	"ncclone/internal/telemetry"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
	"ncclone/internal/web"
)

const usage = `usage: ncclone [-config FILE] <command>

  server start    Run the server in the foreground
  server stop     Request graceful shutdown
  user            Manage users
  mount           List or rescan mounts
  scan            Read all files, pick up outside changes and record or check their hashes
  db migrate-sqlite -from PATH [-dry-run]
                  Copy SQLite data to PostgreSQL
  -version        Print version, commit and build time`

func main() {
	flag.Usage = func() { fmt.Fprintln(flag.CommandLine.Output(), usage) }
	cfgPath := flag.String("config", os.Getenv("NCCLONE_CONFIG"), "path to config.yaml")
	showVersion := flag.Bool("version", false, "print version, commit and build time")
	flag.Parse()
	if *showVersion {
		fmt.Print(versionText())
		return
	}
	var err error
	switch flag.Arg(0) {
	case "", "help":
		fmt.Println(usage)
	case "server":
		switch {
		case flag.NArg() == 2 && flag.Arg(1) == "start":
			if run(*cfgPath) != nil {
				os.Exit(1)
			}
		case flag.NArg() == 2 && flag.Arg(1) == "stop":
			err = stopServer(*cfgPath)
		default:
			err = fmt.Errorf("expected server start or server stop.\n\n%s", usage)
		}
	case "user":
		err = userCmd(*cfgPath, flag.Args()[1:], os.Stdin, os.Stdout)
	case "mount":
		err = mountCmd(*cfgPath, flag.Args()[1:], os.Stdout)
	case "scan":
		err = scanCmd(*cfgPath, flag.Args()[1:], os.Stdout)
	case "db":
		err = dbCmd(*cfgPath, flag.Args()[1:], os.Stdout)
	case "slm":
		err = slmCmd(*cfgPath, flag.Args()[1:], os.Stdout)
	default:
		err = fmt.Errorf("unknown command %q.\n\n%s", flag.Arg(0), usage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(cfgPath string) (err error) {
	previous := slog.Default()
	var file *os.File
	defer func() {
		if err != nil {
			slog.Error("server failed", "err", err)
		}
		slog.SetDefault(previous)
		if file != nil {
			if closeErr := file.Close(); closeErr != nil {
				slog.Error("close log file", "err", closeErr)
				err = errors.Join(err, closeErr)
			}
		}
	}()
	// Until the configuration is read, problems go to the console in the default format.
	if early, _, err := serverLogger(config.DefaultLogging(), os.Stderr); err == nil {
		slog.SetDefault(early)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("read configuration: %w", err)
	}
	logger, file, err := serverLogger(cfg.Logging, os.Stderr)
	if err != nil {
		return err
	}
	slog.SetDefault(logger)
	storage.SetFsync(cfg.FsyncOn())
	slm.SetTimeScale(cfg.SLM.TimeScale)
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data folder %q; check data_dir and folder permissions: %w", cfg.DataDir, err)
	}
	unlock, err := lockDataDir(cfg.DataDir, false)
	if err != nil {
		return err
	}
	defer unlock()
	// Discard an abandoned shutdown request from a previous run.
	if err := os.Remove(filepath.Join(cfg.DataDir, stopFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear shutdown request: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	d, err := db.Open(cfg.Database.Driver, cfg.Database.DSN)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := guardPostgresStart(ctx, cfg, d); err != nil {
		return err
	}
	topts := telemetryOptions(cfg)
	shutdownTelemetry, err := telemetry.Setup(ctx, topts)
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() {
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := shutdownTelemetry(fctx); err != nil {
			slog.Warn("telemetry flush", "err", err)
		}
	}()
	ap, err := newServer(ctx, cfg, d)
	if err != nil {
		return err
	}
	defer ap.files.Close()
	h, store := ap.handler, ap.kv
	if topts.Enabled() {
		h = telemetry.Middleware(h)
	}
	uploadDir := cfg.UploadTempDir()
	srv := &http.Server{
		Addr: cfg.Listen, Handler: logRequests(h, ap.clientAddr, ap.basePath),
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	v, c := buildInfo()
	slog.Info("listening", "version", v, "commit", c, "addr", cfg.Listen, "base_url", cfg.BaseURL, "db", cfg.Database.Driver)
	go watchStop(ctx, cfg.DataDir, stop)
	err = serve(ctx, srv, func(ctx context.Context) {
		if cfg.SLM.Worker {
			done := make(chan struct{})
			go func() {
				defer close(done)
				(slm.Worker{Queue: slm.Queue{DB: d}, Files: ap.files, Parallel: int(cfg.SLM.Parallel), CheckInterval: cfg.SLM.CheckInterval, RecheckAfter: cfg.SLM.RecheckAfter}).Run(ctx, ap.files.InstanceID)
			}()
			defer func() { <-done }()
		}
		janitor(ctx, store, uploadDir, cfg.DataDir, ap.prune, ap.files.RetrySkipped)
	})
	if err == nil {
		slog.Info("server stopped")
	}
	return err
}

func serve(ctx context.Context, srv *http.Server, runJanitor func(context.Context)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	janitorDone := make(chan struct{})
	go func() {
		defer close(janitorDone)
		runJanitor(ctx)
	}()
	shutdownDone := make(chan error, 1)
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := srv.Shutdown(sctx)
		if err != nil {
			err = errors.Join(err, srv.Close())
		}
		shutdownDone <- err
	}()
	err := srv.ListenAndServe()
	cancel() // Also stop the janitor when the listener fails to start.
	shutdownErr := <-shutdownDone
	<-janitorDone
	if !errors.Is(err, http.ErrServerClosed) {
		return errors.Join(err, shutdownErr)
	}
	return shutdownErr
}

// newServer migrates the database and returns the full HTTP handler.
type app struct {
	handler http.Handler
	kv      *kv.Store
	files   *files.Service
	// clientAddr and basePath are for the access log.
	clientAddr func(*http.Request) string
	basePath   string
	// prune removes expired trash and old versions per the retention settings (nothing when both are 0).
	prune func(context.Context) error
}

func newServer(ctx context.Context, cfg *config.Config, d *db.DB) (*app, error) {
	if err := d.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	fs, err := files.New(ctx, d, cfg.DataDir)
	if err != nil {
		return nil, err
	}
	fs.Observe = cfg.SLM.Observe
	if cfg.SLM.Worker {
		fs.Changes = make(chan files.Change, 4096)
	}
	if len(cfg.SLM.MirrorStorages) > 0 {
		scheduler := slm.MirrorScheduler{DB: d, Destinations: cfg.SLM.MirrorStorages, PolicyRevision: 1}
		fs.Mirror = scheduler.Schedule
	}
	// Before any request: finish or roll back transfers a crash left behind. A failure is logged, not fatal, so one
	// offline storage does not stop the other users; the unrecovered rows stay for the next start.
	if err := fs.Recover(ctx); err != nil {
		slog.ErrorContext(ctx, "recover interrupted transfers", "err", err)
	}
	us := &users.Service{DB: d, Files: fs}
	if err := bootstrapAdmin(ctx, us); err != nil {
		return nil, err
	}
	store := kv.New(d)
	if cfg.Redis != "" {
		if err := store.ConnectRedis(ctx, cfg.Redis, 30*time.Second); err != nil {
			return nil, err
		}
	}
	a := &auth.Auth{Users: us, KV: store, BaseURL: cfg.BaseURL, Secure: cfg.Secure(), TrustedProxies: cfg.TrustedProxies}
	// An https base_url means a TLS reverse proxy in front. Without trusted_proxies every client would share the
	// proxy's address for throttling, so one attacker could lock out all logins and public links. Refuse to start.
	if strings.HasPrefix(cfg.BaseURL, "https://") && len(cfg.TrustedProxies) == 0 {
		return nil, errors.New("base_url is https but trusted_proxies is empty: list your reverse proxy's address in trusted_proxies (for example 127.0.0.1/32)")
	}
	base, _ := url.Parse(cfg.BaseURL)
	basePath := strings.TrimSuffix(base.Path, "/")

	vfsvc := vfs.New(fs, us) // one instance: its lock serializes every mutation
	// Links stored before tokens were hashed would not resolve; converting them is idempotent, and a no-op once done.
	if err := vfsvc.HashLegacyLinkTokens(ctx); err != nil {
		return nil, fmt.Errorf("convert legacy link tokens: %w", err)
	}
	vfsvc.TempDir = cfg.UploadTempDir()
	vfsvc.NoActivity = !cfg.ActivityOn()
	mux := http.NewServeMux()
	o := &ocs.Handler{Auth: a, Files: fs, FS: vfsvc, BaseURL: cfg.BaseURL, Version: cfg.NextcloudVersion}
	mux.HandleFunc("GET /status.php", o.Status)
	// The Android app holds back uploads and deletes unless this answers 204: its check for a captive portal.
	mux.HandleFunc("GET /index.php/204", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /status", o.Status)
	// For monitors: unlike status.php, which Nextcloud clients read, it fails when the database does not answer.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		var one int
		if err := d.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
			slog.WarnContext(ctx, "health check", "err", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	})
	v, c := buildInfo()
	mux.Handle("/ocs/v1.php/", o)
	mux.Handle("/ocs/v2.php/", o)
	mux.HandleFunc("GET "+ocs.DirectPath+"{token}", o.ServeDirect)
	mux.Handle("GET /api/sync/v1/version", a.Require(versionHandler(v)))
	filesPath := filesAlias(cfg.FilesPath)
	dh := a.Require(&dav.Handler{Files: fs, FS: vfsvc, BasePath: basePath, FilesPath: filesPath, UploadDir: cfg.UploadTempDir(),
		MaxChunk: cfg.Uploads.MaxChunkMB << 20, MaxStaged: cfg.Uploads.MaxStagedMB << 20})
	mux.Handle("/remote.php/dav/", dh)
	// The Android app probes this without the slash and does not follow the redirect the router would send.
	mux.HandleFunc("/remote.php/dav", func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = "/remote.php/dav/", ""
		dh.ServeHTTP(w, r)
	})
	mux.Handle("/remote.php/webdav", dh)
	mux.Handle("/remote.php/webdav/", dh)
	// Clients probe these to discover the DAV root.
	mux.Handle("/.well-known/caldav", http.RedirectHandler(cfg.BaseURL+"/remote.php/dav/", http.StatusMovedPermanently))
	mux.Handle("/.well-known/carddav", http.RedirectHandler(cfg.BaseURL+"/remote.php/dav/", http.StatusMovedPermanently))
	(&web.Handler{Auth: a, KV: store, Files: fs, FS: vfsvc, SLMWorker: cfg.SLM.Worker, OIDC: cfg.OIDC, BaseURL: cfg.BaseURL, Version: v, Commit: c, BuildDate: buildDate,
		ThumbRetryAfter: time.Duration(cfg.Thumbnails.RetryAfterHours) * time.Hour, ThumbGiveUpAfter: time.Duration(cfg.Thumbnails.GiveUpAfterHours) * time.Hour}).Register(mux)

	a2 := &app{handler: aliases(filesPath, limitBodies(a.SessionGate(telemetry.WithRoute(mux)))), kv: store, files: fs, clientAddr: a.ClientAddr, basePath: basePath}
	a2.prune = func(ctx context.Context) error {
		return errors.Join(
			vfsvc.Prune(ctx, time.Duration(cfg.Retention.VersionDays)*24*time.Hour, time.Duration(cfg.Retention.TrashDays)*24*time.Hour),
			fs.SweepStaging(ctx, 24*time.Hour),
			a.SweepSessions(ctx))
	}
	if basePath != "" {
		a2.handler = http.StripPrefix(basePath, a2.handler)
	}
	if cfg.Secure() {
		// Browsers that saw this once use only https for this host name, so a hostile network cannot answer a later
		// http:// visit with a fake sign-in page.
		next := a2.handler
		a2.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
			next.ServeHTTP(w, r)
		})
	}
	return a2, nil
}

// telemetryOptions maps the config file's telemetry section onto the exporter setup.
func telemetryOptions(cfg *config.Config) telemetry.Options {
	t := cfg.Telemetry
	return telemetry.Options{Endpoint: t.Endpoint, TracesEndpoint: t.TracesEndpoint, MetricsEndpoint: t.MetricsEndpoint,
		ServiceName: t.ServiceName, ResourceAttributes: t.ResourceAttributes, Headers: t.Headers,
		TracesSampler: t.TracesSampler, TracesSamplerArg: t.TracesSamplerArg}
}

// bootstrapAdmin creates the first admin from NCCLONE_ADMIN_USER / NCCLONE_ADMIN_PASSWORD when no users exist.
func bootstrapAdmin(ctx context.Context, us *users.Service) error {
	n, err := us.Count(ctx)
	if err != nil || n > 0 {
		return err
	}
	name, pass := os.Getenv("NCCLONE_ADMIN_USER"), os.Getenv("NCCLONE_ADMIN_PASSWORD")
	if name == "" || pass == "" {
		slog.WarnContext(ctx, "no users yet: set NCCLONE_ADMIN_USER and NCCLONE_ADMIN_PASSWORD to create the first admin")
		return nil
	}
	if len(pass) < 10 {
		return errors.New("NCCLONE_ADMIN_PASSWORD must be at least 10 characters")
	}
	_, err = us.Create(ctx, name, "", "", pass, true)
	if err == nil {
		slog.InfoContext(ctx, "created admin user", "username", name)
	}
	return err
}

func janitor(ctx context.Context, store *kv.Store, uploadDir, dataDir string, prune func(context.Context) error, retry func(context.Context)) {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for i := 0; ; i++ {
		janitorTick(ctx, store, uploadDir, dataDir, prune, retry, i)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// janitorTick is one 15-minute round. Every fourth round (hourly) also sweeps thumbnails, which stats every cached
// file, and removes expired trash and versions.
func janitorTick(ctx context.Context, store *kv.Store, uploadDir, dataDir string, prune func(context.Context) error, retry func(context.Context), i int) {
	if err := store.Sweep(ctx); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "kv sweep", "err", err)
	}
	dav.SweepUploads(uploadDir, 24*time.Hour)
	retry(ctx) // unreadable folders, see files.Service.RetrySkipped
	if i%4 != 0 {
		return
	}
	web.SweepThumbs(dataDir, 30*24*time.Hour)
	pctx, cancel := context.WithTimeout(ctx, 10*time.Minute) // what is left waits for the next hour
	defer cancel()
	if err := prune(pctx); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "retention prune", "err", err)
	}
}

// limitBodies caps request bodies of the web UI and OCS at 1 MiB (the avatar upload: web.AvatarBodyLimit) and gives them one minute to arrive; DAV (uploads) is exempt.
func limitBodies(h http.Handler) http.Handler {
	small := http.MaxBytesHandler(h, 1<<20)
	upload := http.MaxBytesHandler(h, web.AvatarBodyLimit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/remote.php/") {
			h.ServeHTTP(w, r)
			return
		}
		// A client that trickles a body must not hold the connection forever (not for DAV: uploads can be slow).
		http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
		if r.URL.Path == "/account/avatar" {
			upload.ServeHTTP(w, r)
			return
		}
		small.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	code  int
	bytes int64
}

func (s *statusWriter) WriteHeader(c int)           { s.code = c; s.ResponseWriter.WriteHeader(c) }
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusWriter) Write(p []byte) (int, error) {
	n, err := s.ResponseWriter.Write(p)
	s.bytes += int64(n)
	return n, err
}

// logRequests writes one access line per request, and an error line when the server failed to answer it.
func logRequests(h http.Handler, clientAddr func(*http.Request) string, basePath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// Read before the handlers run: they can change the request.
		method, p := logs.Clip(r.Method), logs.Clip(logPath(r.URL.Path, basePath))
		ctx, req := logs.WithRequest(r.Context(), clientAddr(r))
		sw := &statusWriter{ResponseWriter: w, code: 200}
		aborted := true
		defer func() { // also when a handler panics, as an aborted download does
			args := []any{"ip", req.IP}
			if req.User != "" {
				args = append(args, "user", req.User)
			}
			args = append(args, "method", method, "path", p, "status", sw.code, "bytes", sw.bytes, "dur", time.Since(start))
			if aborted {
				args = append(args, "aborted", true)
			}
			logs.Log(ctx, logs.Access, slog.LevelInfo, "", args...)
			if sw.code >= 500 && sw.code != http.StatusInsufficientStorage && ctx.Err() == nil {
				slog.ErrorContext(ctx, "request failed", "method", method, "endpoint", telemetry.Endpoint(strings.TrimPrefix(r.URL.Path, basePath)), "status", sw.code)
			}
		}()
		h.ServeHTTP(sw, r.WithContext(ctx))
		aborted = false
	})
}

// logPath is the path as it goes to the log. It hides the tokens in public links and in the sign-in links of desktop
// clients: whoever has such a link can use it.
func logPath(p, basePath string) string {
	p = path.Clean("/" + p) // the router redirects unclean paths, so they can hold a token too
	for _, base := range []string{basePath, ""} {
		// Direct links, under remote.php or the name that stands for it (files_path).
		if first, tail, ok := strings.Cut(strings.TrimPrefix(p, base+"/"), "/"); ok && strings.HasPrefix(p, base+"/") && strings.HasPrefix(tail, "direct/") {
			return base + "/" + first + "/direct/***"
		}
		for _, secret := range []string{"/s/", "/index.php/login/v2/flow/", "/auth/login/v2/flow/"} {
			if rest, ok := strings.CutPrefix(p, base+secret); ok {
				_, after, more := strings.Cut(rest, "/")
				if more {
					after = "/" + after
				}
				return base + secret + "***" + after
			}
		}
	}
	return p
}
