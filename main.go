// Command qits-dns-service owns the platform's DNS records (qits-3256): it
// projects the deployments, the projects and the private edge's tunnel
// address from the event log, keeps the public Hetzner zone (shadow mode by
// default: it reports the diff and never writes), and answers DNS in two
// views, the overlay on port 53 and the tunnel on port 5300.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/api"
	"qits.wohlben.eu/qits-dns-service/internal/config"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/resolve"
	"qits.wohlben.eu/qits-dns-service/internal/responder"
	"qits.wohlben.eu/qits-dns-service/internal/server"
	"qits.wohlben.eu/qits-dns-service/internal/zone"
	"qits.wohlben.eu/qits-dns-service/migrations"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
)

// Publisher names this service on the events it would publish: its
// application name, fixed. It publishes none today.
const Publisher = "qits-dns"

// ZoneLock is the advisory lock a write pass holds, so two processes never
// write the zone together (qits-3256 D6).
const ZoneLock = "qits-dns:zone"

func main() {
	if err := run(); err != nil {
		slog.Error("qits-dns-service stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
	switch {
	case errors.Is(err, telemetry.ErrNoEndpoint):
		shutdown = func(context.Context) error { return nil }
	case err != nil:
		return err
	}
	defer shutdown(context.Background())
	log := telemetry.Logger("qits-dns-service")
	slog.SetDefault(log)

	pool, err := db.OpenFromEnv(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		return err
	}

	eng := &engine.Engine{Config: cfg, VIPs: &resolve.VIPs{Log: log}, Log: log}
	proj := &projection.Projection{DB: pool, Log: log, Changed: eng.Poke}
	eng.Projection = proj

	esCfg, err := db.ConfigFromPrefix("QITS_RESOURCE_EVENTSTREAM")
	if err != nil {
		return err
	}
	esdb, err := db.Open(ctx, esCfg)
	if err != nil {
		return err
	}
	defer esdb.Close()
	esdb.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, esdb, eventstream.Migrations, db.MigrateOptions{}); err != nil {
		return err
	}
	bus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        telemetry.Logger("eventstream"),
		Publisher:     Publisher,
		Listeners:     proj.Listeners(),
	})
	if err != nil {
		return err
	}
	go bus.Run(ctx)
	eng.CaughtUp = bus.Ready

	reconciler := &zone.Reconciler{
		Input: eng.Input,
		Zone: func(context.Context) (zone.Records, error) {
			return &zone.Hetzner{API: cfg.HetznerAPI, Zone: cfg.Domain, Bearer: bearer(cfg, tokens)}, nil
		},
		Write: cfg.ZoneMode == config.Write,
		Lock:  advisoryLock(pool, ZoneLock),
		Log:   log,
	}
	eng.Reconciler = reconciler

	// The projection is read once before anything answers.
	if err := eng.Reload(ctx); err != nil {
		return fmt.Errorf("reading the projection: %w", err)
	}

	upstreams := resolve.Upstreams(cfg.Upstreams, resolve.ResolvConf())
	var bound atomic.Int32
	views := []*responder.Server{
		{View: responder.Overlay, Addr: cfg.OverlayListen, Current: eng.Current, Log: log},
		{View: responder.Tunnel, Addr: cfg.TunnelListen, Current: eng.Current, Upstreams: upstreams, Timeout: cfg.UpstreamTimeout, Log: log},
	}
	for _, v := range views {
		if err := v.Listen(); err != nil {
			return fmt.Errorf("binding the %s view on %s (UDP and TCP): %w", v.View, v.Addr, err)
		}
		bound.Add(1)
		defer v.Shutdown(context.Background())
	}

	go eng.Run(ctx)
	go reconciler.Run(ctx)
	go every(ctx, time.Minute, func() { eng.CompareAnswers(ctx) })

	var probes health.Registry
	sockets := func(context.Context) error {
		if int(bound.Load()) != len(views) {
			return errors.New("the DNS sockets are not bound")
		}
		return nil
	}
	probes.AddLiveness("dns sockets", sockets)
	probes.AddLiveness("projection", eng.Loaded)
	probes.AddReadiness("dns sockets", sockets)
	probes.AddReadiness("projection", eng.Loaded)
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)
	probes.AddReadiness("eventstream catch-up", bus.Ready)

	deps := &api.Deps{
		Engine: eng, Reconciler: reconciler, DB: pool,
		Middleware: auth.NewValidator().Middleware,
		ZoneMode:   cfg.ZoneMode, Log: log,
	}
	srv := &http.Server{Addr: cfg.Addr, Handler: server.New(deps, &probes), ReadHeaderTimeout: 30 * time.Second}
	errs := make(chan error, 1)
	go func() { errs <- srv.ListenAndServe() }()
	log.Info("qits-dns-service listening", "addr", cfg.Addr, "overlay", cfg.OverlayListen, "tunnel", cfg.TunnelListen,
		"zone", cfg.Domain, "zoneMode", cfg.ZoneMode, "upstreams", upstreams)
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(stopCtx)
}

// bearer is the zone calls' bearer: the Hetzner token in
// QITS_DNS_HETZNER_TOKEN_FILE (the seed's direct mode), read on every pass,
// else the service's own idp bearer, which the qits-egress gateway takes.
func bearer(cfg config.Config, tokens *auth.ClientCredentials) func(context.Context) (string, error) {
	if cfg.HetznerTokenFile == "" {
		return tokens.Token
	}
	return func(context.Context) (string, error) {
		raw, err := os.ReadFile(cfg.HetznerTokenFile)
		if err != nil {
			return "", err
		}
		token := strings.TrimSpace(string(raw))
		if token == "" {
			return "", fmt.Errorf("the Hetzner token file %s is empty", cfg.HetznerTokenFile)
		}
		return token, nil
	}
}

// advisoryLock is a postgres advisory lock on the service's database, which
// every process of the service shares.
func advisoryLock(pool *db.Pool, name string) func(context.Context) (func(), bool, error) {
	return func(ctx context.Context) (func(), bool, error) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return nil, false, err
		}
		var ok bool
		if err := conn.QueryRow(ctx, "select pg_try_advisory_lock(hashtext($1))", name).Scan(&ok); err != nil || !ok {
			conn.Release()
			return nil, false, err
		}
		return func() {
			_, _ = conn.Exec(context.Background(), "select pg_advisory_unlock(hashtext($1))", name)
			conn.Release()
		}, true, nil
	}
}

func every(ctx context.Context, interval time.Duration, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}
