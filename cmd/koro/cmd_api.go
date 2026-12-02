package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"

	"github.com/gin-gonic/gin"

	"koro/internal/platform/clock"
	"koro/internal/platform/config"
	"koro/internal/platform/errtrack"
	"koro/internal/platform/httpx"
	"koro/internal/platform/obs"
	"koro/internal/platform/queue"
	"koro/internal/platform/ratelimit"
)

// apiVersion is the OpenAPI info.version of the v1 contract. It is not the
// binary version: the generated spec must not change on every commit.
const apiVersion = "1.0.0"

// runAPI runs `koro api`: config → logger → telemetry → DB → Redis →
// wiring → HTTP server (rate limit + Idempotency-Key middlewares) →
// graceful shutdown (05 §10.9).
// Deferred closers run in reverse order after HTTP has drained.
func runAPI(ctx context.Context, stop context.CancelFunc, environ map[string]string, stdout io.Writer) error {
	cfg, err := config.LoadAPI(environ)
	if err != nil {
		return err
	}
	log := obs.NewLogger(stdout, obs.LoggerOptions{
		Level: cfg.LogLevel, Format: cfg.LogFormat, Service: "koro-api", Env: cfg.Env, Version: version,
	})
	warnIgnoredAPIVars(ctx, log, cfg.Common, environ)
	applyAuthz(ctx, log, cfg.Common, cfg.Authz)
	log, errs, err := setupErrorTracking(ctx, cfg.ErrTrack, cfg.Common, "koro-api", log)
	if err != nil {
		return err
	}
	defer errs.Flush(errorFlushTimeout)
	defer errtrack.ReportPanic(errs, errorFlushTimeout)
	tel, err := setupTelemetry(ctx, cfg.Obs, "koro-api", cfg.Env, log)
	if err != nil {
		return err
	}

	clk := clock.Real()
	database, err := openDB(ctx, cfg.Platform.DB, "koro-api", clk, log)
	if err != nil {
		return err
	}
	defer database.Close() // after HTTP has drained (deferred closers run last)
	if err := instrumentDB(tel, database); err != nil {
		return err
	}
	rdb, err := queue.OpenRedis(ctx, cfg.Platform.Queue.RedisURL.Reveal(), cfg.Platform.Queue.RedisPoolSize)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()

	c := newContainer(newInfra(infra{log: log, clock: clk, version: version, cfg: cfg.Modules, db: database}, rdb, cfg.Platform))
	c.identity.passwd = &cfg.Passwd // only the API hashes passwords (BE-014)
	if err := c.build(); err != nil {
		return err
	}
	if err := c.identity.metrics(tel.Metrics); err != nil { // koro_sms_codes_total (BE-181)
		return err
	}
	if err := c.outreach.metrics(tel.Metrics); err != nil { // koro_outreach_count_alarms_total (BE-203)
		return err
	}
	if err := c.ingest.metrics(tel.Metrics); err != nil { // koro_ingest_quick_imports_total, quick import tokens (BE-211)
		return err
	}
	var global []gin.HandlerFunc
	if cfg.RateLimit.Enabled {
		web := ratelimit.NewWebKeys(cfg.RateLimit.WebKeyList())
		if web.Len() == 0 && cfg.ProdLike() {
			log.LogAttrs(ctx, slog.LevelWarn, "RATE_LIMIT_WEB_KEYS is unset: koro-web's cached public reads count against its IP (global_ip)")
		}
		//nolint:contextcheck // the middleware uses each request's context, not ctx
		global = append(global, ratelimit.GlobalIP(c.infra.limiter, log, cfg.HTTP.ProblemTypeBase, web))
	}

	ready := httpx.NewReady(c.readyChecks...)
	//nolint:contextcheck // New installs process-wide error factories once; request contexts come from huma, not from ctx
	app, err := httpx.New(httpx.Deps{
		Log:             log,
		Version:         apiVersion,
		ProblemTypeBase: cfg.HTTP.ProblemTypeBase,
		TrustedOrigins:  cfg.HTTP.TrustedOrigins,
		TrustedProxies:  cfg.HTTP.TrustedProxies,
		RequestTimeout:  cfg.HTTP.RequestTimeout,
		ExposeOpenAPI:   cfg.HTTP.ExposeOpenAPI,
		Actors:          c.actors,
		Ready:           ready,
		Middleware:      global,
		Metrics:         tel.Metrics,
		TracerProvider:  tracerProvider(tel),
		Service:         "koro-api",
	})
	if err != nil {
		return err
	}
	c.apiMiddleware(app.API, cfg.RateLimit.Enabled) //nolint:contextcheck // the middlewares use each request's context, not ctx
	c.registerRoutes(app.V1)

	// Requests keep the signal context's values but not its cancellation;
	// hardStop cancels them only if graceful shutdown times out.
	baseCtx, hardStop := context.WithCancel(context.WithoutCancel(ctx))
	defer hardStop()
	srv := httpx.NewServer(app.Handler(), baseCtx, log)
	for _, f := range c.shutdownHooks {
		srv.RegisterOnShutdown(f)
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.HTTP.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.HTTP.Addr, err)
	}
	log.LogAttrs(ctx, slog.LevelInfo, "api listening", slog.String("addr", ln.Addr().String()))

	err = httpx.Serve(ctx, srv, ln, httpx.ServeOptions{
		Stop:            stop,
		Ready:           ready,
		DrainDelay:      cfg.HTTP.ShutdownDelay,
		ShutdownTimeout: cfg.HTTP.ShutdownTimeout,
		HardStop:        hardStop,
		Log:             log,
	})
	// HTTP has drained: flush telemetry now, then the deferred closers run.
	err = errors.Join(err, shutdownTelemetry(ctx, tel))
	log.LogAttrs(ctx, slog.LevelInfo, "api stopped", slog.Bool("clean", err == nil))
	return err
}

// warnIgnoredAPIVars warns in staging/prod when the API container receives
// variables only the worker uses (the daily root seeds and archive, BE-107):
// the API ignores them and never reads the secret file, but the secret
// should not be distributed to it at all. Only names are logged.
func warnIgnoredAPIVars(ctx context.Context, log *slog.Logger, c config.Common, environ map[string]string) {
	if !c.ProdLike() {
		return // dev shares one .env between api and worker
	}
	for _, name := range config.AuditRootVars {
		if _, ok := environ[name]; ok {
			log.LogAttrs(ctx, slog.LevelWarn, "variable is used only by koro worker; remove it from the api container", slog.String("var", name))
		}
	}
}
