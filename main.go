// Command qits-release-service owns release requests and runs them on a
// standing checkout (epic qits-3367).
//
// It starts, migrates its databases and checks every caller's roles as the
// Java release APIs do. It opens, joins, moves, withdraws and folds release
// requests (qits-3375); every other route answers 501 until its feature
// lands.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-release-service/internal/api"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/config"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/server"
	"qits.wohlben.eu/qits-release-service/migrations"
)

func main() { os.Exit(start()) }

// start runs the service until SIGINT or SIGTERM and returns its exit code.
func start() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, nil)
	stop()
	if err != nil {
		slog.Error("qits-release-service stopped", "error", err)
		return 1
	}
	return 0
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the address the server listens on.
func run(ctx context.Context, listening func(net.Addr)) error {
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
	log := telemetry.Logger("qits-release-service")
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
	gh := githost.New(cfg.GithostURL, tokens)
	rr := &requests.Service{DB: pool, Githost: gh, Log: log}
	bus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        telemetry.Logger("eventstream"),
		Publisher:     Publisher,
		Listeners:     []eventstream.Listener{rr.Listener()},
	})
	if err != nil {
		return err
	}
	rr.Events = &events.Publisher{Bus: bus, Prefix: events.Fixed(cfg.EventPrefix), Log: log}
	if cfg.EventPrefix == "" {
		log.Info("events are published under their real names (QITS_EVENTSTREAM_NAME_PREFIX is empty)")
	} else {
		log.Info("events are published under the prefix "+cfg.EventPrefix+", in shadow", "prefix", cfg.EventPrefix)
	}
	go bus.Run(ctx)
	go rr.Run(ctx, cfg.FoldInterval)

	d := &app.Deps{
		Config:   cfg,
		DB:       pool,
		Auth:     auth.NewValidator(),
		Bus:      bus,
		Log:      log,
		Requests: rr,
	}

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.New(d, &probes, api.Tables...),
		ReadHeaderTimeout: 30 * time.Second,
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	errs := make(chan error, 1)
	go func() { errs <- srv.Serve(ln) }()
	log.Info("qits-release-service listening", "addr", cfg.Addr)
	if listening != nil {
		listening(ln.Addr())
	}
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(stopCtx)
}

// Publisher names this service on every event it publishes, fixed, so its
// events and the Java release flow's can be told apart while both run.
const Publisher = "qits-release-service"
