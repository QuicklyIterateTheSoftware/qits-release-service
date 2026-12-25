// Package config reads the service's settings from the environment.
package config

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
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
	// DeploymentsURL is qits-deployments' origin (QITS_RELEASE_DEPLOYMENTS_URL,
	// else https://deployments.qits.<QITS_DOMAIN>): the live deployment request
	// linked on single-request reads.
	DeploymentsURL string
	// FoldInterval is how often the folder retries the folds still owed
	// (QITS_RELEASE_FOLD_INTERVAL, default 30s).
	FoldInterval time.Duration
	// StallPending, StallReady and StallReleased are how long a request may
	// stand in PENDING or FOLDED, in READY and in RELEASED before its stall
	// is announced once as ReleaseRequestStalled (QITS_RELEASE_STALL_PENDING,
	// default 2h; QITS_RELEASE_STALL_READY and QITS_RELEASE_STALL_RELEASED,
	// default 1h). Zero turns that state's check off.
	StallPending, StallReady, StallReleased time.Duration
	// Domain is QITS_DOMAIN. The standing checkout derives a step's
	// registries and git address from it, and does not start without it.
	Domain string
	// GoModulePrefix is the prefix of the platform's own Go modules
	// (QITS_GO_MODULE_PREFIX, else qits.<QITS_DOMAIN>): what the sources'
	// go.mod files carry, also on a platform of another domain (qits-4823).
	// registry.<prefix> is the registry their package-locks name (qits-4826).
	GoModulePrefix string
	// StepInterval is how often the standing checkout follows its volumes
	// and steps (QITS_RELEASE_STEP_INTERVAL, default 10s); a request change
	// makes it pass at once.
	StepInterval time.Duration
	// StepStartTimeout is how long a step's lease may stay granted on a
	// target without starting before it is ended and asked for again
	// (QITS_RELEASE_STEP_START_TIMEOUT, default 900s). A lease that waits in
	// the queue for memory is not limited.
	StepStartTimeout time.Duration
	// ContainerIdleCap is how long a request's container may idle at the
	// memory floor (at a gate, an upstream wait, between its steps) before
	// it ends (QITS_RELEASE_CONTAINER_IDLE_CAP, default 60m; qits-4250).
	ContainerIdleCap time.Duration
	// ToolsImage is the step image that carries this service's binary, for
	// the checks that read a worktree (QITS_RELEASE_TOOLS_IMAGE, default
	// DefaultToolsImage): under qits/build-images/, with a tag or a digest.
	// Each request resolves it to a digest once (internal/imagepins), as
	// qits-ci does with its step images, so a moving tag is safe.
	ToolsImage string
	// PreparerExecs bounds the commands one preparer runs at a time
	// (QITS_RELEASE_PREPARER_EXECS, default 4).
	PreparerExecs int
	// ConfineGit: the checkout steps have the kernel hold git to the
	// worktree where the node can (QITS_RELEASE_CONFINE_GIT, default true;
	// qits-4252).
	ConfineGit bool
	// StepDaemon puts the step daemon (qits-5338) into every new release
	// container of the tools image and into the standing preparers
	// (QITS_RELEASE_STEP_DAEMON, off or on, default off). It only starts
	// the daemon; StepDaemonTargets says where steps go through it.
	StepDaemon bool
	// StepDaemonTargets are the targets, by id or name, whose steps go
	// through a connected step daemon (QITS_RELEASE_STEP_DAEMON_TARGETS,
	// comma-separated; `*` is every target; default none). Every other
	// step runs as an exec of qits-system, as before.
	StepDaemonTargets []string
	// SealingKey seals the signing key at rest (QITS_RELEASE_SEALING_KEY,
	// 32 bytes in base64; qits-4180), a secret setting of qits-release.
	// Without it the service starts and the signing-key doors answer 503
	// sealing-key-missing; a value that is not 32 bytes of base64 stops it.
	SealingKey []byte
}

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

// goPrefixRule is a prefix QITS_GO_MODULE_PREFIX takes, the rule of
// qits-artifacts: qits.<a domain of two labels or more>, as every source names
// its modules. A public host such as github.com would make foreign modules the
// platform's own.
var goPrefixRule = regexp.MustCompile(`^qits(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?){2,}$`)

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
	if c.StallPending, err = threshold("QITS_RELEASE_STALL_PENDING", 2*time.Hour); err != nil {
		return Config{}, err
	}
	if c.StallReady, err = threshold("QITS_RELEASE_STALL_READY", time.Hour); err != nil {
		return Config{}, err
	}
	if c.StallReleased, err = threshold("QITS_RELEASE_STALL_RELEASED", time.Hour); err != nil {
		return Config{}, err
	}
	if c.StepStartTimeout, err = duration("QITS_RELEASE_STEP_START_TIMEOUT", 900*time.Second); err != nil {
		return Config{}, err
	}
	if c.ContainerIdleCap, err = duration("QITS_RELEASE_CONTAINER_IDLE_CAP", 60*time.Minute); err != nil {
		return Config{}, err
	}
	if c.PreparerExecs, err = count("QITS_RELEASE_PREPARER_EXECS", 4); err != nil {
		return Config{}, err
	}
	if c.ConfineGit, err = boolean("QITS_RELEASE_CONFINE_GIT", true); err != nil {
		return Config{}, err
	}
	if c.StepDaemon, err = onOff("QITS_RELEASE_STEP_DAEMON", false); err != nil {
		return Config{}, err
	}
	if c.StepDaemonTargets, err = targetList("QITS_RELEASE_STEP_DAEMON_TARGETS"); err != nil {
		return Config{}, err
	}
	c.Domain = get("QITS_DOMAIN", "")
	c.GoModulePrefix = "qits." + c.Domain
	// Set but blank is refused too: it is a value that went missing.
	if v, ok := os.LookupEnv("QITS_GO_MODULE_PREFIX"); ok {
		if c.GoModulePrefix = strings.TrimSpace(v); !goPrefixRule.MatchString(c.GoModulePrefix) {
			return Config{}, fmt.Errorf("QITS_GO_MODULE_PREFIX %q is not a module prefix such as qits.example.org", v)
		}
	}
	if c.ToolsImage = get("QITS_RELEASE_TOOLS_IMAGE", DefaultToolsImage); !toolsImageRule.MatchString(c.ToolsImage) {
		return Config{}, fmt.Errorf("QITS_RELEASE_TOOLS_IMAGE %q is no image under qits/build-images/ with a tag or a digest", c.ToolsImage)
	}
	if c.SealingKey, err = sealingKey("QITS_RELEASE_SEALING_KEY"); err != nil {
		return Config{}, err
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
	if v := get("QITS_RELEASE_DEPLOYMENTS_URL", ""); v != "" {
		if c.DeploymentsURL, err = origin("QITS_RELEASE_DEPLOYMENTS_URL", "deployments"); err != nil {
			return Config{}, err
		}
	} else if c.Domain != "" {
		if c.DeploymentsURL, err = origin("QITS_RELEASE_DEPLOYMENTS_URL", "deployments"); err != nil {
			return Config{}, err
		}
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

// sealingKey is the setting's 32 bytes, base64 (padded or not), or nil
// when it is not set.
func sealingKey(name string) ([]byte, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(v)
	}
	if err != nil || len(key) != 32 {
		// The value is a secret: it is never named.
		return nil, fmt.Errorf("%s is not 32 bytes in base64 (make one with `openssl rand -base64 32`)", name)
	}
	return key, nil
}

// onOff reads off or on, in any case.
func onOff(name string, def bool) (bool, error) {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(name))); v {
	case "":
		return def, nil
	case "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return def, fmt.Errorf("%s: %q is neither off nor on", name, v)
	}
}

// targetRule is a target's id or name as qits-system gives them.
var targetRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// targetList reads a comma-separated list of target ids or names, or `*`
// alone; nil when it is not set.
func targetList(name string) ([]string, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return nil, nil
	}
	if v == "*" {
		return []string{"*"}, nil
	}
	var out []string
	for _, e := range strings.Split(v, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !targetRule.MatchString(e) {
			return nil, fmt.Errorf("%s: %q is no target id or name (a list such as workstation,983a0438, or *)", name, e)
		}
		out = append(out, e)
	}
	return out, nil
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

// threshold reads a duration as duration does, and also takes zero: the
// check it sets is off.
func threshold(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if d, err := time.ParseDuration(strings.TrimPrefix(strings.ToLower(v), "pt")); err == nil && d == 0 || v == "0" {
		return 0, nil
	}
	return duration(name, def)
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
