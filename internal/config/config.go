// Package config reads the service's settings from the environment.
package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
)

// Required are the settings the service cannot start without. The deployer
// injects them for the resources in .config/qits/deployments.yml. There is
// no default and no way to switch them off.
var Required = []string{
	"QITS_RESOURCE_DB_URL",
	"QITS_RESOURCE_EVENTSTREAM_URL",
	"QITS_RESOURCE_IDP_CLIENT_ID",
	"QITS_RESOURCE_IDP_CLIENT_SECRET",
}

// Config is every setting the service reads. Load fills it from the
// environment; tests build it directly.
type Config struct {
	// Addr is where the HTTP server listens (QITS_HTTP_ADDR, default :8080).
	Addr string
	// TLSAddr is where the HTTPS server listens when the deployer hands over
	// a certificate (QITS_HTTPS_ADDR, default :443).
	TLSAddr string
	// Ingress says which parts of direct ingress (qits-3260) are on when the
	// deployer hands over a certificate.
	Ingress Ingress
	// DBRetryDeadline is how long a database call waits out a database that
	// is not there yet (QITS_RELEASE_DB_RETRY_DEADLINE, default 15s;
	// "15S" and "PT15S" too).
	DBRetryDeadline time.Duration
	// GithostURL is the githost's origin (QITS_RELEASE_GITHOST_URL, else
	// https://githost.qits.<QITS_DOMAIN>). Without either the start stops.
	GithostURL string
	// ProjectsURL is qits-projects' origin (QITS_RELEASE_PROJECTS_URL, else
	// https://projects.qits.<QITS_DOMAIN>): the work API the review threads
	// file their unattended tickets through (qits-3639).
	ProjectsURL string
	// MaintenanceURL is qits-maintenance's origin (QITS_RELEASE_MAINTENANCE_URL,
	// else https://maintenance.qits.<QITS_DOMAIN>): the downstream dependency
	// closure for the upstream-in-flight gate.
	MaintenanceURL string
	// FoldInterval is how often the folder retries the folds still owed
	// (QITS_RELEASE_FOLD_INTERVAL, default 30s).
	FoldInterval time.Duration
	// EventPrefix goes before the name of every event the service publishes
	// (QITS_EVENTSTREAM_NAME_PREFIX). Unset means ShadowPrefix, so listeners
	// of the Java flow do not act on these events; set but empty means no
	// prefix. The cutover (qits-3381) sets it empty.
	EventPrefix string
	// Domain is QITS_DOMAIN. The standing checkout derives a step's
	// registries and git address from it, and does not start without it.
	Domain string
	// StepInterval is how often the standing checkout follows its volumes
	// and steps (QITS_RELEASE_STEP_INTERVAL, default 10s); a request change
	// makes it pass at once.
	StepInterval time.Duration
	// StepStartTimeout is how long a step's lease may stay granted on a
	// target without starting before it is ended and asked for again
	// (QITS_RELEASE_STEP_START_TIMEOUT, default 900s). A lease that waits in
	// the queue for memory is not limited.
	StepStartTimeout time.Duration
	// CLIPackage and CLIVersion pin the qits CLI the steps may install
	// (QITS_ARTIFACTS_CLI_PACKAGE, QITS_ARTIFACTS_CLI_VERSION); empty: none.
	CLIPackage, CLIVersion string
	// ToolsImage is the step image that carries this service's binary, for
	// the checks that read a worktree (QITS_RELEASE_TOOLS_IMAGE, default
	// DefaultToolsImage): under qits/build-images/, with a tag or a digest.
	// Each request resolves it to a digest once (internal/imagepins), as
	// qits-ci does with its step images, so a moving tag is safe.
	ToolsImage string
	// ShadowTrigger turns on the shadow listener (qits-3380), which mirrors
	// every release request of the Java flow (QITS_RELEASE_SHADOW_TRIGGER:
	// on or off; unset is off).
	ShadowTrigger bool
	// ShadowHold is how long a mirror may build on after its Java request
	// was released, to reach its own verdict, before it is withdrawn all
	// the same (QITS_RELEASE_SHADOW_HOLD, default 2h).
	ShadowHold time.Duration
	// Runner chooses how a fold's steps run (QITS_RELEASE_RUNNER, qits-3601):
	// RunnerLeases (the default) asks qits-system for a lease per step;
	// RunnerPipeline runs them as commands in a target's standing preparer
	// and in one container per request. PreparerExecs bounds the commands
	// one preparer runs at a time (QITS_RELEASE_PREPARER_EXECS, default 4).
	Runner        string
	PreparerExecs int
}

// The runners of QITS_RELEASE_RUNNER.
const (
	RunnerLeases   = "leases"
	RunnerPipeline = "pipeline"
)

// Ingress are the switches of direct ingress (qits-3260). They act only
// when the deployer sets QITS_TLS_CERT_FILE and QITS_TLS_KEY_FILE
// (`tls: wildcard`): without the certificate nothing of direct ingress is on,
// whatever they say. Each is a setting, so it can be turned off without a
// release (`qits deployments settings set`).
type Ingress struct {
	// TLS: false keeps all of direct ingress off, the certificate
	// notwithstanding (QITS_INGRESS_TLS_ENABLED, default true).
	TLS bool
	// Gate: the credential check in front of the service, on both ports
	// (QITS_INGRESS_AUTH_ENABLED, default true).
	Gate bool
	// CORS: the edge's CORS rules (QITS_INGRESS_CORS_ENABLED, default true).
	CORS bool
}

// toolsImageRule is an image under qits/build-images/ with a tag or digest.
// DefaultToolsImage is the tools image when no setting names one: the
// name qits-build-images-oci moves on each release, like every
// qits/build-images/<x>:latest the steps name. A fixed version tag in the
// setting breaks once the registry collects it.
const DefaultToolsImage = "qits/build-images/release-tools:latest"

var toolsImageRule = regexp.MustCompile(`^qits/build-images/[a-z0-9][a-z0-9._-]*(:[A-Za-z0-9_][A-Za-z0-9._-]{0,127}|@sha256:[0-9a-f]{64})$`)

// ShadowPrefix is the event name prefix when QITS_EVENTSTREAM_NAME_PREFIX
// is not set: the service runs in shadow unless told otherwise.
const ShadowPrefix = "shadow."

// Load reads the configuration from the environment. It refuses when a
// required setting is missing, naming every missing one.
func Load() (Config, error) {
	var missing []string
	for _, name := range Required {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	c := Config{Addr: get("QITS_HTTP_ADDR", ":8080"), TLSAddr: get("QITS_HTTPS_ADDR", ":443")}
	var err error
	if c.Ingress.TLS, err = boolean("QITS_INGRESS_TLS_ENABLED", true); err != nil {
		return Config{}, err
	}
	if c.Ingress.Gate, err = boolean("QITS_INGRESS_AUTH_ENABLED", true); err != nil {
		return Config{}, err
	}
	if c.Ingress.CORS, err = boolean("QITS_INGRESS_CORS_ENABLED", true); err != nil {
		return Config{}, err
	}
	if c.DBRetryDeadline, err = duration("QITS_RELEASE_DB_RETRY_DEADLINE", 15*time.Second); err != nil {
		return Config{}, err
	}
	if c.FoldInterval, err = duration("QITS_RELEASE_FOLD_INTERVAL", 30*time.Second); err != nil {
		return Config{}, err
	}
	if c.StepInterval, err = duration("QITS_RELEASE_STEP_INTERVAL", 10*time.Second); err != nil {
		return Config{}, err
	}
	if c.StepStartTimeout, err = duration("QITS_RELEASE_STEP_START_TIMEOUT", 900*time.Second); err != nil {
		return Config{}, err
	}
	if c.ShadowHold, err = duration("QITS_RELEASE_SHADOW_HOLD", 2*time.Hour); err != nil {
		return Config{}, err
	}
	switch c.Runner = get("QITS_RELEASE_RUNNER", RunnerLeases); c.Runner {
	case RunnerLeases, RunnerPipeline:
	default:
		return Config{}, fmt.Errorf("QITS_RELEASE_RUNNER %q is neither %s nor %s", c.Runner, RunnerLeases, RunnerPipeline)
	}
	if c.PreparerExecs, err = count("QITS_RELEASE_PREPARER_EXECS", 4); err != nil {
		return Config{}, err
	}
	c.Domain = get("QITS_DOMAIN", "")
	c.CLIPackage, c.CLIVersion = get("QITS_ARTIFACTS_CLI_PACKAGE", ""), get("QITS_ARTIFACTS_CLI_VERSION", "")
	if c.ToolsImage = get("QITS_RELEASE_TOOLS_IMAGE", DefaultToolsImage); !toolsImageRule.MatchString(c.ToolsImage) {
		return Config{}, fmt.Errorf("QITS_RELEASE_TOOLS_IMAGE %q is no image under qits/build-images/ with a tag or a digest", c.ToolsImage)
	}
	if c.GithostURL, err = origin("QITS_RELEASE_GITHOST_URL", "githost"); err != nil {
		return Config{}, err
	}
	if c.ProjectsURL, err = origin("QITS_RELEASE_PROJECTS_URL", "projects"); err != nil {
		return Config{}, err
	}
	if v := get("QITS_RELEASE_MAINTENANCE_URL", ""); v != "" {
		if c.MaintenanceURL, err = origin("QITS_RELEASE_MAINTENANCE_URL", "maintenance"); err != nil {
			return Config{}, err
		}
	} else if c.Domain != "" {
		if c.MaintenanceURL, err = origin("QITS_RELEASE_MAINTENANCE_URL", "maintenance"); err != nil {
			return Config{}, err
		}
	}
	c.EventPrefix = ShadowPrefix
	if v, set := os.LookupEnv("QITS_EVENTSTREAM_NAME_PREFIX"); set {
		c.EventPrefix = strings.TrimSpace(v)
	}
	if err := events.CheckPrefix(c.EventPrefix); err != nil {
		return Config{}, fmt.Errorf("QITS_EVENTSTREAM_NAME_PREFIX: %w", err)
	}
	switch v := strings.ToLower(get("QITS_RELEASE_SHADOW_TRIGGER", "off")); v {
	case "on":
		c.ShadowTrigger = true
	case "off":
	default:
		return Config{}, fmt.Errorf("QITS_RELEASE_SHADOW_TRIGGER: %q is neither on nor off", v)
	}
	return c, nil
}

// origin is the setting's value, else https://<app>.qits.<QITS_DOMAIN>.
func origin(name, app string) (string, error) {
	if v := get(name, ""); v != "" {
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.User != nil {
			return "", fmt.Errorf("%s: %q is not an http(s) origin", name, v)
		}
		return strings.TrimRight(v, "/"), nil
	}
	domain := get("QITS_DOMAIN", "")
	if domain == "" {
		return "", fmt.Errorf("%s: no address, and no QITS_DOMAIN to derive one from", name)
	}
	return "https://" + app + ".qits." + domain, nil
}

func boolean(name string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("%s: %q is neither true nor false", name, v)
	}
	return b, nil
}

func get(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func duration(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	// Quarkus spells durations 15S or PT15S.
	d, err := time.ParseDuration(strings.TrimPrefix(strings.ToLower(v), "pt"))
	if err != nil || d <= 0 {
		return def, fmt.Errorf("%s: %q is not a positive duration such as 15s or 1m", name, v)
	}
	return d, nil
}

// count reads a positive whole number of at most 64.
func count(name string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 64 {
		return def, fmt.Errorf("%s: %q is not a whole number from 1 to 64", name, v)
	}
	return n, nil
}
