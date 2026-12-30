// Command qits-release-service owns release requests and runs them on a
// standing checkout (epic qits-3367).
//
// It starts, migrates its databases and checks every caller's roles as the
// Java release APIs do. It opens, joins, moves, withdraws and folds release
// requests (qits-3375), and keeps each open request's standing checkout:
// its volume, one worktree for the fold and one per automation, and their
// checkout and dependency steps (qits-3376). Every other route answers 501
// until its feature lands.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/queue"

	"github.com/jackc/pgx/v5/pgconn"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/config"
	"qits.wohlben.eu/qits-release-service/internal/consistency"
	"qits.wohlben.eu/qits-release-service/internal/coverage"
	"qits.wohlben.eu/qits-release-service/internal/daemonhost"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/deployedpacts"
	"qits.wohlben.eu/qits-release-service/internal/deployments"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/feed"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/holdings"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
	"qits.wohlben.eu/qits-release-service/internal/ingress"
	"qits.wohlben.eu/qits-release-service/internal/maintenance"
	"qits.wohlben.eu/qits-release-service/internal/mavenpoms"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/origins"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/releasefiles"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/server"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
	"qits.wohlben.eu/qits-release-service/internal/target/systemtarget"
	"qits.wohlben.eu/qits-release-service/internal/tool"
	"qits.wohlben.eu/qits-release-service/migrations"
	"qits.wohlben.eu/qits-system-golib/leases"
)

func main() {
	if code, ok := command(os.Args[1:], os.Getenv); ok {
		os.Exit(code)
	}
	os.Exit(start(nil))
}

// tools are the binary's commands, each a check a release step runs in a
// container with no token (feature qits-3377), by the name dsl.ToolCommand
// gives it.
var tools = map[string]tool.Main{
	origins.Command:                  origins.Main,
	consistency.Command:              consistency.Main,
	parity.Command:                   parity.Main,
	coverage.Command:                 coverage.Main,
	reports.Command:                  reports.Main,
	automations.PublishCommand:       automations.PublishMain,
	automations.StageCommand:         automations.StageMain,
	automations.ReleaseCommitCommand: automations.ReleaseCommitMain,
	automations.CheckCommand:         automations.CheckMain,
	publish.StageCommand:             publish.StageMain,
	publish.PublishCommand:           publish.PublishMain,
	publish.CheckCommand:             publish.CheckMain,
	deployedpacts.Command:            deployedpacts.Main,
}

// command runs the binary's command args names, when it names one. ok says
// it did. A command takes no arguments: it reads its environment.
func command(args []string, getenv func(string) string) (code int, ok bool) {
	if len(args) == 0 {
		return 0, false
	}
	// The step daemon of a release container (qits-5338): it runs until
	// SIGTERM or SIGINT.
	if args[0] == daemonproto.Command {
		if len(args) > 1 {
			fmt.Fprintln(os.Stderr, "qits-release: "+args[0]+" takes no arguments; it reads its environment")
			return 2, true
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return stepdaemon.Main(ctx, getenv), true
	}
	// The socket of a node's image builder (qits-5342), likewise.
	if args[0] == imagebuilder.SocketCommand && len(args) == 1 {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return imagebuilder.SocketMain(ctx, getenv), true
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
// listening, when set, is told the bound addresses.
func start(listening func(plain, secure net.Addr)) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, listening)
	stop()
	if err != nil {
		slog.Error("qits-release-service stopped", "error", err)
		return 1
	}
	return 0
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the addresses the server listens on: plain, and TLS (nil
// without a certificate).
func run(ctx context.Context, listening func(plain, secure net.Addr)) (err error) {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	certificate, err := certificateFromEnv(cfg)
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
	// The reason the process stops is logged here, before telemetry shuts
	// down: start's own log of it comes after, when nothing exports it, so a
	// failed start left no log at all (qrels-rr-244).
	defer func() {
		if err != nil {
			log.Error("qits-release-service stopped", "error", err)
		}
	}()

	poolCfg, err := db.ConfigFromEnv()
	if err != nil {
		return err
	}
	poolCfg.ConnConfig.OnNotice = logPhases(log)
	pool, err := db.Open(ctx, poolCfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.Patience = cfg.DBRetryDeadline
	if err := migrate(ctx, log, "qits_release", pool, migrations.FS); err != nil {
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
	if err := migrate(ctx, log, "qits_release_eventstream", esdb, eventstream.Migrations); err != nil {
		return err
	}
	gh := githost.New(cfg.GithostURL, tokens)
	// The release (qits-3379).
	rr := &requests.Service{DB: pool, Githost: gh, Log: log, Lifetime: ctx, GoModulePrefix: cfg.GoModulePrefix, Releases: gh,
		StallPending: cfg.StallPending, StallReady: cfg.StallReady, StallReleased: cfg.StallReleased}
	credentials := idptokens.New(auth.IdpURL(), tokens.ClientID, tokens.ClientSecret)
	co := &checkout.Service{
		DB: pool, Githost: gh,
		Credentials: credentials, Log: log, Lifetime: ctx,
		StartTimeout: cfg.StepStartTimeout, IdleCap: cfg.ContainerIdleCap, GitUnconfined: !cfg.ConfineGit, SharedBuilders: cfg.SharedBuilders,
	}
	// The review threads (qits-3639): an unattended thread's ticket goes
	// through qits-projects' work API with the service's own client.
	atProjects := projects.New(cfg.ProjectsURL, tokens)
	rr.Work, rr.Projects, co.Tickets = atProjects, atProjects, atProjects
	// Downstream closure (qits-3381): qits-maintenance answers which
	// repositories pin a repository, cached 5 minutes per repository.
	if cfg.MaintenanceURL != "" {
		rr.Downstream = maintenance.New(cfg.MaintenanceURL, tokens)
		// The go and npm artifacts of other projects, which a repository of
		// qits names none of (qits-5177): check lockfile origins is told them.
		co.Artifacts = maintenance.New(cfg.MaintenanceURL, tokens)
	}
	co.Projects = atProjects
	// Live deployment requests on single-request reads (Java DeploymentRequests).
	if cfg.DeploymentsURL != "" {
		atDeployments := deployments.New(cfg.DeploymentsURL, tokens)
		rr.Deployments, rr.Deployer = atDeployments, atDeployments
		// The host check of each fold's deployments.yml (qits-4001).
		co.HostClaims = deployments.New(cfg.DeploymentsURL, tokens)
	}
	listeners := []eventstream.Listener{rr.Listener(), rr.DeploymentsListener(), rr.UnattendedListener(), rr.ReadsGCListener(), rr.RenamesListener()}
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
	keys, err := signingKeys(ctx, cfg, pool, &events.Publisher{Bus: bus, Log: log, Lifetime: ctx}, log)
	if err != nil {
		return err
	}
	platform := checkout.NewPlatform(cfg.Domain)
	platform.GoModulePrefix = cfg.GoModulePrefix
	if err := platform.Check(); err != nil {
		return fmt.Errorf("the standing checkout cannot start: %w", err)
	}
	sys, err := system.New(leases.Options{Tokens: tokens})
	if err != nil {
		return err
	}
	co.Platform, co.System = platform, sys
	// The release worktree's sign step is handed the Android key (qits-4187).
	co.SigningKeys = keys
	// The project-wide step reads name each step's target (qits-3953).
	rr.Queue = &queue.Reader{DB: pool, Targets: sys, Leases: sys, Preparers: sys, Nodes: sys, Log: log}
	co.TargetNames = rr.Queue.TargetNames
	// Every step image and the standing preparer by digest (qits-3377): a
	// runner never pulls a tag it has again, so a lease or preparer naming
	// :latest ran a stale image forever.
	co.Images = imagepins.New("https://registry.qits."+cfg.Domain, tokens)
	co.Holdings = holdings.New("https://registry.qits."+cfg.Domain, tokens)
	// qits-3601: a fold's preparation runs in the target's standing
	// preparer, the rest in one RELEASE lease per request, as commands.
	// The preparer runs the tools image (ci-slot with this binary), pinned
	// to its registry digest and refreshed periodically so targets roll
	// onto each new release-tools image automatically.
	// The registries' addresses are in the spec, so the runner puts its
	// node's in their place (checkout.Platform.Registries).
	// The tools image is the one image a release container runs: it alone
	// carries the step daemon (qits-5338). config.Load defaults it.
	if cfg.ToolsImage == "" {
		return errors.New("QITS_RELEASE_TOOLS_IMAGE names no image: the release containers run the tools image, the one that carries the step daemon")
	}
	preparerTarget := systemtarget.New(sys.Leases, leases.LeaseSpec{Image: platform.Image(cfg.ToolsImage), User: dsl.DefaultUser,
		Env: platform.Registries()})
	preparerTarget.Pin = func(ctx context.Context) (string, error) {
		pinned, err := co.Images.Pin(ctx, cfg.ToolsImage)
		if err != nil {
			return "", err
		}
		return platform.Image(pinned), nil
	}
	preparerTarget.Logger = log
	// The step daemon (qits-5338): every request container (of the tools
	// image) and every preparer runs it first, and every step goes through
	// it; qits-system runs no command in a release container. A daemon that
	// connects wakes the steps that wait for it, and for an exchanged preparer
	// (qits-5451).
	//
	// The containers have two homes (qits-5342): leases of qits-system, and containers of
	// nodes-control on the nodes that are listed. While none is, home hands every call on
	// to qits-system and asks nodes-control nothing.
	atNodes := nodescontrol.New(cfg.NodesURL, tokens)
	home := &nodehome.Service{DB: pool, QitsSystem: sys, Leases: preparerTarget, API: atNodes, Login: imagePullLogin(credentials, "release container"),
		DropLogin: func(ctx context.Context, id string) { credentials.Delete(ctx, id) },
		Subject:   subjectOf(tokens), TypicalMB: rr.Queue.TypicalMB, Kick: co.Kick, Logger: log}
	co.System = home.System()
	rr.Queue.Leases, rr.Queue.Preparers = home.Reads(), home.Reads()
	rr.Queue.Targets, rr.Queue.Nodes = home.Targets(), home.Targets()
	rr.Queue.Containers = &room.Containers{API: atNodes, Service: home.Subject, Placed: home.Placed}
	daemons := &daemonhost.Hub{DB: pool, Preparers: home.Containers().Preparers, Log: log, Lifetime: ctx, OnConnected: co.Kick}
	stepTarget := &daemontarget.Target{Inner: home.Containers(), Hub: daemons, DB: pool, Tokens: credentials, Logger: log,
		ToolsImage: cfg.ToolsImage, URL: "wss://release.qits." + cfg.Domain + daemonproto.Path}
	// The nodes' shared image builders (qits-5760). Without a node that is switched on,
	// every build goes to the runner's as before, and nobody else is asked anything.
	builders := &imagebuilder.Service{DB: pool, Nodes: atNodes, Daemon: stepTarget, Runner: home.Containers(),
		OnRunner: func(node string) bool {
			return slices.Contains(cfg.SharedBuilders, "*") || slices.Contains(cfg.SharedBuilders, node)
		},
		Image: preparerTarget.Pin, Login: imagePullLogin(credentials, "image-builder"),
		Registry: "registry.qits." + cfg.Domain, Names: rr.Queue.TargetNames, Logger: log}
	if cfg.MaintenanceURL != "" {
		builders.Pins = maintenance.New(cfg.MaintenanceURL, tokens)
	}
	stepTarget.Builders, co.HasImageBuilder = builders, builders.Ready
	rr.ImagePublished = builders.Published
	// What a request's container at nodes-control has: its directory, the caches, and the
	// preparer of its node. The builder of such a node makes a socket for them: the tools
	// image has its directory /builder since qits-build-images 2026.1229.104520.
	files := &releasefiles.Service{DB: pool, Containers: atNodes, Daemon: stepTarget, Nodes: home, Builder: builders,
		Image: preparerTarget.Pin, Login: imagePullLogin(credentials, "release container"), Environment: platform.Registries(),
		Registry: "registry.qits." + cfg.Domain, Changed: co.Kick, DropLogin: home.DropLogin, Logger: log}
	home.Files, home.Connected = files, stepTarget.DaemonConnected
	builders.InRelease, builders.WithSocket = files.Socket, files.Used
	co.ContainerBuilder = func(ctx context.Context, containerID, targetID string) (mounts, ready bool) {
		_, mounts, err := files.Socket(ctx, containerID)
		mounts = mounts && err == nil && builders.Wanted(ctx, targetID)
		return mounts, mounts && builders.SocketReady(ctx, targetID)
	}
	go builders.Run(ctx)
	go files.Run(ctx)
	go home.Run(ctx)
	co.UsePipeline(stepTarget, cfg.PreparerExecs)
	go stepTarget.RunSweep(ctx, 10*time.Minute)
	go stepTarget.RunBuildEnds(ctx, 10*time.Second)
	// qits-3545: the release commit is made by a step in the
	// request's object store and pushed from there.
	rr.Committer = co
	co.Gates, co.ToolsImage = rr, cfg.ToolsImage
	// The publish phase (qits-3379) runs in a release worktree of the
	// standing checkout, with docker image builds dispatched as platform-owned
	// IMAGE_BUILD leases in qits-system.
	co.Releases, rr.Publish = gh, co
	co.Builds = &checkout.SystemImageBuilds{
		System: co.System, Credentials: co.Credentials, Platform: co.Platform,
		Image: cfg.ToolsImage, Pin: co.PinImage, Log: log, Holdings: co.Holdings,
		// Each image's outcome survives a restart (qits-3882).
		DB: co.DB,
	}
	// The BOMs a released Maven module imports, read so its published pom
	// names every dependency's version (qits-3888).
	poms := mavenpoms.New(cfg.Domain, tokens)
	poms.Log = log
	co.Poms = poms
	// The automations (qits-3378): decided per fold, run as steps of the
	// standing checkout, folded in by the requests' folder.
	cl := changelogs.New("https://registry.qits."+cfg.Domain, tokens)
	cl.Log = log
	au := &automations.Service{DB: pool, Githost: gh, Runner: co, Folder: rr, States: requests.GateStates, Log: log, Lifetime: ctx,
		Domain: cfg.Domain, GoModulePrefix: cfg.GoModulePrefix, Changelogs: cl}
	// The memory-limit decisions (qits-3831): qits-maintenance answers each
	// application's limit, with the service's own client.
	if cfg.MaintenanceURL != "" {
		au.MemoryLimits = maintenance.New(cfg.MaintenanceURL, tokens)
	}
	co.Automations = au
	rr.KickAutomations = au.Kick
	rr.Automations = requests.StoredAutomations{Service: rr}
	co.Events = &events.Publisher{Bus: bus, Log: log, Lifetime: ctx}
	au.Events = co.Events
	// A request change kicks the standing checkout and automations: a new
	// request gets its volume, a new fold moves its worktrees and decides its
	// automations, at once. Conversely, checkout kicks requests when release
	// work progresses, and automations kick checkout when a fold's preruns settle.
	co.OnWorktreeSettled = au.Kick
	co.OnReleaseProgress = rr.Kick
	au.OnSettled = co.Kick
	rr.Events = &events.Publisher{Bus: checkout.KickingBus{Bus: bus, Checkout: co, Automations: au}, Log: log, Lifetime: ctx}
	go bus.Run(ctx)
	// A step's end wakes the checkout at once, as qits-system's lease events
	// do for the containers.
	daemons.OnEnded = func(string, string) {
		co.Kick()
		au.Kick()
	}
	wake := func() {
		co.Kick()
		au.Kick()
	}
	go events.Watch(ctx, events.WatchOptions{
		Domain:        cfg.Domain,
		Tokens:        tokens,
		OwnerApp:      "qits-release",
		Logger:        log,
		OnWake:        wake,
		OnReleaseWake: rr.Kick,
	})
	// The same from qits-system itself (qits-5566): every state of a lease,
	// while the events are for its outcome.
	go events.FollowLeases(ctx, sys.Leases, events.LeaseOptions{OnWake: wake, OnReleaseWake: rr.Kick, Logger: log})
	// The live streams (qits-5566). They end with ctx, so a deployment waits
	// for no open page.
	streams := feed.New(ctx, pool, rr, co, log)
	rr.OnChange, co.OnChange, au.OnChange = streams.Changed, streams.Changed, streams.Changed
	go streams.Run(ctx)
	go rr.Run(ctx, cfg.FoldInterval)
	go co.Run(ctx, cfg.StepInterval)
	go co.RunFlaky(ctx)
	go co.RunTestCounts(ctx)
	go au.Run(ctx, cfg.StepInterval)

	validator := auth.NewValidator()
	d := &app.Deps{
		Config:   cfg,
		DB:       pool,
		Auth:     validator,
		Bus:      bus,
		Log:      log,
		Requests: rr,
		Checkout: co,
		// The Android signing key (qits-4180).
		SigningKeys: keys,
		Builders:    builders,
		Nodes:       home,
		// The step daemon's door (qits-5338).
		Daemon: daemons,
		Live:   streams,
	}

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)

	handler := ingress.Wrap(server.New(d, &probes), ingressOptions(cfg, certificate, validator, tokens, log))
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
	log.Info("qits-release-service listening", "addr", plain.Addr().String(), "tls", secure != nil,
		"gate", certificate != nil && cfg.Ingress.Gate)
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	return tlsserve.Serve(ctx, handler, opts)
}

// signingKeys is the signing key's keeper (qits-4180). Without a sealing
// key the service starts and its doors answer 503; a sealing key that does
// not open the stored check value stops the start.
func signingKeys(ctx context.Context, cfg config.Config, pool *db.Pool, pub *events.Publisher, log *slog.Logger) (*signingkeys.Service, error) {
	keys := &signingkeys.Service{DB: pool, Events: pub, Domain: cfg.Domain}
	if cfg.SealingKey == nil {
		log.Warn("no sealing key (QITS_RELEASE_SEALING_KEY): the signing-key doors and signing answer 503 sealing-key-missing")
		return keys, nil
	}
	sealer, err := signingkeys.NewSealer(cfg.SealingKey)
	if err != nil {
		return nil, err
	}
	keys.Sealer = sealer
	if err := keys.CheckSealing(ctx); err != nil {
		return nil, err
	}
	return keys, nil
}

// certificateFromEnv is the certificate the deployer hands over for
// `tls: wildcard` (QITS_TLS_CERT_FILE, QITS_TLS_KEY_FILE), or nil: none set,
// or direct ingress turned off with QITS_INGRESS_TLS_ENABLED=false. One file
// without the other, or a pair that does not load, refuses to start.
func certificateFromEnv(cfg config.Config) (*tlsserve.Files, error) {
	if !cfg.Ingress.TLS {
		return nil, nil
	}
	return tlsserve.FileSourceFromEnv()
}

// ingressOptions: with a certificate, the gate (unless turned off) and CORS
// (unless turned off); without one, nothing, as before qits-3260.
func ingressOptions(cfg config.Config, certificate *tlsserve.Files, validator *auth.Validator,
	tokens *auth.ClientCredentials, log *slog.Logger) ingress.Options {
	if certificate == nil {
		return ingress.Options{}
	}
	o := ingress.Options{CORS: cfg.Ingress.CORS}
	if cfg.Ingress.Gate {
		o.Gate = &auth.Normalizer{Validator: validator, Client: tokens, Log: log}
	}
	return o
}

// subjectOf reads the subject of this service's own token, by which nodes-control knows it.
// The token is this service's, so its signature is not looked at.
func subjectOf(tokens httpx.TokenSource) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		token, err := tokens.Token(ctx)
		if err != nil {
			return "", err
		}
		var claims struct {
			Subject string `json:"sub"`
		}
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			return "", errors.New("this service's token is no JWT")
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return "", errors.New("this service's token is not readable")
		}
		if err := json.Unmarshal(raw, &claims); err != nil || claims.Subject == "" {
			return "", errors.New("this service's token names no subject")
		}
		return claims.Subject, nil
	}
}

// imagePullLogin is a login for the platform's registry, for the pull of the image
// of a container at nodes-control, an image builder (qits-5760) or a request's: a token that may do nothing else and ends by itself.
func imagePullLogin(credentials *idptokens.Client, what string) func(context.Context, string) (*nodescontrol.RegistryLogin, error) {
	return func(ctx context.Context, container string) (*nodescontrol.RegistryLogin, error) {
		issued, err := credentials.Commission(ctx, "image-pull", what+" "+container, nil, []string{}, 30*time.Minute)
		if err != nil {
			return nil, err
		}
		return &nodescontrol.RegistryLogin{Username: "token", Password: issued.Token, TokenID: issued.TokenID}, nil
	}
}

// Publisher names this service on every event it publishes.
const Publisher = "qits-release-service"

// migrate applies database's pending migrations from fsys, logging the start
// and the end with the newest version and the time taken, so a start that
// hangs in a migration says so (qrels-rr-244). A failure also logs where
// Postgres was: the statement a foreign key or a function ran, which the
// error alone does not name (qrels-rr-245).
func migrate(ctx context.Context, log *slog.Logger, database string, pool *db.Pool, fsys fs.FS) error {
	var newest int64
	if all, err := db.Load(fsys); err == nil && len(all) > 0 {
		newest = all[len(all)-1].Version
	}
	log.Info("migrating", "database", database, "newest_version", newest)
	started := time.Now()
	applied, err := db.Migrate(ctx, pool, fsys, db.MigrateOptions{})
	took := time.Since(started)
	if err != nil {
		log.Error("migration failed", "database", database, "newest_version", newest, "duration", took.String(), "error", err, "where", where(err))
		return err
	}
	log.Info("migrated", "database", database, "newest_version", newest, "applied", applied, "duration", took.String())
	return nil
}

// where is the context Postgres gave with err, empty when it gave none.
func where(err error) string {
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pe.Where
	}
	return ""
}

// raisedNotice is the SQLSTATE of a script's own raise notice; Postgres's
// own notices ("relation exists, skipping") have others.
const raisedNotice = "00000"

// logPhases logs the notices a migration raises as it goes (V0051 announces
// each phase), as they arrive: the last one before a failure names what
// failed.
func logPhases(log *slog.Logger) pgconn.NoticeHandler {
	return func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if n.Code == raisedNotice {
			log.Info("migration phase", "phase", n.Message)
		}
	}
}
