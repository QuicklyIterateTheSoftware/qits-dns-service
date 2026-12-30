// Command qits-dns-service owns the platform's DNS records (qits-3256): it
// projects the deployments and the projects from the event log, keeps the public Hetzner zone (shadow mode by
// default: it reports the diff and never writes), and answers DNS in two
// views, the overlay on port 53 and the tunnel on port 5300.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/api"
	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	internalcert "qits.wohlben.eu/qits-dns-service/internal/certificate"
	"qits.wohlben.eu/qits-dns-service/internal/config"
	"qits.wohlben.eu/qits-dns-service/internal/engine"
	"qits.wohlben.eu/qits-dns-service/internal/ingress"
	"qits.wohlben.eu/qits-dns-service/internal/names"
	"qits.wohlben.eu/qits-dns-service/internal/nodescontrol"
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
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
)

// Publisher names this service on the events it would publish: its
// application name, fixed. It publishes none today.
const Publisher = "qits-dns"

// ZoneLock is the advisory lock a write pass holds, so two processes never
// write the zone together (qits-3256 D6).
const ZoneLock = "qits-dns:zone"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, nil)
	stop()
	if err != nil {
		slog.Error("qits-dns-service stopped", "error", err)
		os.Exit(1)
	}
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the HTTP addresses: plain, and TLS (nil without a
// certificate), and the DNS views, both bound.
func run(ctx context.Context, listening func(plain, secure net.Addr, views []*responder.Server)) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	certificate, err := certificateFromEnv(cfg, tokens)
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
	if cfg.NodeAddressSetting == config.OldNodeAddressKey {
		log.Warn("the node address is read from its old setting; set "+config.NodeAddressKey+" on qits-dns and delete "+config.OldNodeAddressKey+": the next release reads only the new name",
			"setting", config.OldNodeAddressKey)
	}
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

	var nodesVIPs *resolve.Nodes
	if cfg.NodesControlURL != "" {
		nodesVIPs = &resolve.Nodes{
			Source: nodescontrol.New(cfg.NodesControlURL, cfg.NodesControlAlias, tokens),
			Log:    log,
		}
	}
	eng := &engine.Engine{Config: cfg, Log: log, VIPs: &resolve.Addresses{Nodes: nodesVIPs, Log: log},
		Hosts: &resolve.Addresses{Network: "ip", MinAge: 30 * time.Second, Log: log}}
	proj := &projection.Projection{DB: pool, Log: log}
	eng.Projection = proj
	// The name sources (qits-4994): the engine serves the lists the reader
	// stored, and never waits for a source itself.
	reader := &names.Reader{Projection: proj, Domain: cfg.Domain, Environment: cfg.Environment, Changed: eng.Poke, Log: log}
	proj.Changed = func() {
		eng.Poke()
		reader.Poke()
	}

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
		Listeners:     listeners(proj, certificate),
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
		Write: cfg.ZoneMode == apigen.ShadowZoneModeWrite,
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
	go reader.Run(ctx)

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
	if certificate != nil {
		probes.AddReadiness("public-certificate", func(context.Context) error {
			if !certificate.Ready() {
				return errors.New("no public certificate yet")
			}
			return nil
		})
	}

	validator := auth.NewValidator()
	deps := &api.Deps{
		Engine: eng, Reconciler: reconciler,
		Middleware: validator.Middleware,
		ZoneMode:   cfg.ZoneMode, Log: log,
	}
	handler := ingress.Wrap(server.New(deps, &probes), ingressOptions(cfg, certificate, validator, tokens, log))
	plain, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	opts := tlsserve.Options{
		PlainListener: plain,
		Log:           log,
		// The drain the service had before tlsserve.
		Linger: 30 * time.Second,
		// Without a certificate the service stops as it did before: no
		// delay. With one, tlsserve's 5 s, so pooled clients move on.
		ShutdownDelay: -1,
	}
	var secure net.Addr
	if certificate != nil {
		tl, err := net.Listen("tcp", cfg.TLSAddr)
		if err != nil {
			plain.Close()
			return err
		}
		opts.Source, opts.TLSListener, opts.ShutdownDelay, secure = certificate, tl, 0, tl.Addr()
	}
	log.Info("qits-dns-service listening", "addr", plain.Addr().String(), "tls", secure != nil,
		"gate", certificate != nil && cfg.Ingress.Gate, "overlay", cfg.OverlayListen, "tunnel", cfg.TunnelListen,
		"zone", cfg.Domain, "zoneMode", cfg.ZoneMode.String(), "upstreams", upstreams)
	if listening != nil {
		listening(plain.Addr(), secure, views)
	}
	return tlsserve.Serve(ctx, handler, opts)
}

// certificateFromEnv holds the certificate in memory (qits-3258): the one
// the deployer hands over for `tls: wildcard` (QITS_TLS_CERT_FILE,
// QITS_TLS_KEY_FILE), then each new one from qits-certificates, fetched with
// the service's bearer. Nil: no file named, or direct ingress turned off with
// QITS_INGRESS_TLS_ENABLED=false. One file without the other, or a pair that
// does not load, refuses to start. The files are enough: on a cold boot this
// service starts before qits-certificates, and the holder retries until it
// answers.
func certificateFromEnv(cfg config.Config, tokens tlscert.TokenSource) (*tlscert.Holder, error) {
	if !cfg.Ingress.TLS {
		return nil, nil
	}
	return internalcert.FromEnv(tlscert.Options{Tokens: tokens})
}

// listeners are the projection's durable listeners and, with a certificate,
// the holder's.
func listeners(proj *projection.Projection, certificate *tlscert.Holder) []eventstream.Listener {
	out := proj.Listeners()
	if certificate != nil {
		out = append(out, internalcert.Listener(certificate))
	}
	return out
}

// ingressOptions: with a certificate, the gate (unless turned off) and CORS
// (unless turned off); without one, nothing, as before qits-3260.
func ingressOptions(cfg config.Config, certificate *tlscert.Holder, validator *auth.Validator,
	tokens *auth.ClientCredentials, log *slog.Logger) ingress.Options {
	if certificate == nil {
		return ingress.Options{}
	}
	o := ingress.Options{CORS: cfg.Ingress.CORS, Domain: cfg.Domain}
	if cfg.Ingress.Gate {
		o.Gate = &auth.Normalizer{Validator: validator, Client: tokens, Domain: cfg.Domain, Log: log}
	}
	return o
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
