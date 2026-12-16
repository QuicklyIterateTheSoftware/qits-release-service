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
	// PreparerExecs bounds the commands one preparer runs at a time
	// (QITS_RELEASE_PREPARER_EXECS, default 4).
	PreparerExecs int
	// OwnImageBuilds runs each image build in its request's own container
	// with rootless BuildKit (qits-3959), and on the node's shared builder
	// only where the container has none (QITS_RELEASE_OWN_IMAGE_BUILDS).
	// Default false, every build on the shared builder, until the runner
	// hands an own builder the node's registry mirrors and an own build is
	// proven live (qits-3959); then the default turns true in code.
	OwnImageBuilds bool
	// OwnImageBuildRepositories are the repositories whose builds run so
	// while OwnImageBuilds is off (QITS_RELEASE_OWN_IMAGE_BUILD_REPOSITORIES,
	// comma-separated names): the bool turns own builds on for every
	// repository, the list for those only. The default names one,
	// qits-public-service, so an own build is proven live (qits-3959)
	// before the bool's default turns true. Set but empty: none.
	OwnImageBuildRepositories []string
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
	if c.PreparerExecs, err = count("QITS_RELEASE_PREPARER_EXECS", 4); err != nil {
		return Config{}, err
	}
	if c.OwnImageBuilds, err = boolean("QITS_RELEASE_OWN_IMAGE_BUILDS", false); err != nil {
		return Config{}, err
	}
	c.OwnImageBuildRepositories = names("QITS_RELEASE_OWN_IMAGE_BUILD_REPOSITORIES", []string{"qits-public-service"})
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

// names reads a comma-separated list, trimmed, empty entries dropped. Unset
// is def; set but empty is none.
func names(name string, def []string) []string {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	out := []string{}
	for _, n := range strings.Split(v, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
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
