// Command qits-release-service owns release requests and runs them on a
// standing checkout (epic qits-3367).
//
// It starts, migrates its databases and checks every caller's roles as the
// Java release APIs do. It opens, joins, moves, withdraws and folds release
// requests (qits-3375), and keeps each open request's standing checkout:
// its volume, one worktree per fold, source and automation, and their
// checkout and dependency steps (qits-3376). Every other route answers 501
// until its feature lands.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"qits.wohlben.eu/qits-release-service/internal/automations"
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
	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/config"
	"qits.wohlben.eu/qits-release-service/internal/consistency"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
	"qits.wohlben.eu/qits-release-service/internal/origins"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/server"
	"qits.wohlben.eu/qits-release-service/internal/shadow"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/tool"
	"qits.wohlben.eu/qits-release-service/migrations"
	"qits.wohlben.eu/qits-system-golib/leases"
)

func main() {
	if code, ok := command(os.Args[1:], os.Getenv); ok {
		os.Exit(code)
	}
	os.Exit(start())
}

// tools are the binary's commands, each a check a release step runs in a
// container with no token (feature qits-3377), by the name dsl.ToolCommand
// gives it.
var tools = map[string]tool.Main{
	origins.Command:            origins.Main,
	consistency.Command:        consistency.Main,
	parity.Command:             parity.Main,
	reports.Command:            reports.Main,
	automations.PublishCommand: automations.PublishMain,
	automations.StageCommand:   automations.StageMain,
	automations.CheckCommand:   automations.CheckMain,
	publish.StageCommand:       publish.StageMain,
	publish.PublishCommand:     publish.PublishMain,
	publish.CheckCommand:       publish.CheckMain,
}

// command runs the binary's command args names, when it names one. ok says
// it did. A command takes no arguments: it reads its environment.
func command(args []string, getenv func(string) string) (code int, ok bool) {
	if len(args) == 0 {
		return 0, false
	}
	main, ok := tools[args[0]]
	if !ok {
		return 0, false
	}
	if len(args) > 1 {
		fmt.Fprintln(os.Stderr, "qits-release: "+args[0]+" takes no arguments; it reads its environment")
		return 2, true
	}
	return main(getenv, os.Stdout, os.Stderr), true
}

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
	// The release (qits-3379): while the event prefix is set, the service
	// runs in shadow and every release stops before the release commit.
	rr := &requests.Service{DB: pool, Githost: gh, Log: log, Domain: cfg.Domain, Releases: gh, ShadowRun: cfg.EventPrefix != ""}
	if rr.ShadowRun {
		log.Info("releases run in shadow: each is planned and stops before the release commit (QITS_EVENTSTREAM_NAME_PREFIX is set)")
	}
	co := &checkout.Service{
		DB: pool, Githost: gh,
		Credentials: idptokens.New(auth.IdpURL(), tokens.ClientID, tokens.ClientSecret), Log: log,
	}
	listeners := []eventstream.Listener{rr.Listener(), rr.DeploymentsListener()}
	// The shadow trigger (qits-3380): mirror every Java request, only while
	// the setting is on.
	if cfg.ShadowTrigger {
		listeners = append(listeners, (&shadow.Service{DB: pool, Requests: rr, Log: log}).Listener())
		log.Info("the shadow trigger is on: every release request of the Java flow is mirrored (QITS_RELEASE_SHADOW_TRIGGER)", "listener", shadow.ListenerID)
	} else {
		log.Info("the shadow trigger is off: no Java release request is mirrored (QITS_RELEASE_SHADOW_TRIGGER)")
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
		Listeners:     listeners,
	})
	if err != nil {
		return err
	}
	platform := checkout.NewPlatform(cfg.Domain, cfg.CLIPackage, cfg.CLIVersion)
	if err := platform.Check(); err != nil {
		return fmt.Errorf("the standing checkout cannot start: %w", err)
	}
	sys, err := system.New(leases.Options{Tokens: tokens})
	if err != nil {
		return err
	}
	co.Platform, co.System = platform, sys
	co.Gates, co.ToolsImage = rr, cfg.ToolsImage
	// The publish phase (qits-3379) runs in a release worktree of the
	// standing checkout.
	co.Releases, rr.Publish = gh, co
	// Every step image by digest (qits-3377): a runner never pulls a tag
	// it has again, so a lease naming ci-slot:latest ran a stale image.
	co.Images = imagepins.New("https://registry.qits."+cfg.Domain, tokens)
	// The automations (qits-3378): decided per fold, run as steps of the
	// standing checkout, folded in by the requests' folder.
	au := &automations.Service{DB: pool, Githost: gh, Runner: co, Folder: rr, States: requests.FoldStates, Log: log,
		Domain: cfg.Domain, Changelogs: changelogs.New("https://registry.qits."+cfg.Domain, tokens)}
	co.Automations = au
	rr.Automations = requests.StoredAutomations{Service: rr}
	co.Reports = checkout.UnsentReports{EventPrefix: cfg.EventPrefix}
	co.Events = &events.Publisher{Bus: bus, Prefix: events.Fixed(cfg.EventPrefix), Log: log}
	au.Events = co.Events
	// A request change kicks the standing checkout: a new request gets its
	// volume, a new fold moves its worktrees, at once.
	rr.Events = &events.Publisher{Bus: checkout.KickingBus{Bus: bus, Checkout: co}, Prefix: events.Fixed(cfg.EventPrefix), Log: log}
	if cfg.EventPrefix == "" {
		log.Info("events are published under their real names (QITS_EVENTSTREAM_NAME_PREFIX is empty)")
	} else {
		log.Info("events are published under the prefix "+cfg.EventPrefix+", in shadow", "prefix", cfg.EventPrefix)
	}
	go bus.Run(ctx)
	go rr.Run(ctx, cfg.FoldInterval)
	go co.Run(ctx, cfg.StepInterval)
	go au.Run(ctx, cfg.StepInterval)

	d := &app.Deps{
		Config:   cfg,
		DB:       pool,
		Auth:     auth.NewValidator(),
		Bus:      bus,
		Log:      log,
		Requests: rr,
		Checkout: co,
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
// events and the Java release flow's can be told apart while both run. The
// shadow listener skips the events of this publisher.
const Publisher = shadow.Self
