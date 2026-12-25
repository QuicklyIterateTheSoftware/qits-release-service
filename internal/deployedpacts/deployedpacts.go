// Package deployedpacts fetches the pacts a provider must keep honouring:
// for each consumer version that is deployed or kept as a rollback target,
// the pact package it was built against (qits-4715). qits-maintenance
// names the packages and qits-artifacts serves their jars. It is the Go
// form of `qits artifacts fetch deployed-pacts`, and writes the same files.
//
// It fails closed: a build that verified fewer pacts than are deployed
// would pass for the wrong reason, so a refusal, a failed download and a
// jar without the pact each fail the whole fetch.
package deployedpacts

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The step's command and what platform/deployed-pacts.sh tells it. The
// script is this service's and the binary the tools image's, which may be
// an older or a newer release: keep these names and their meaning.
const (
	// Command fetches with the step's token. It reads nothing from the
	// volume and writes only into EnvOut.
	Command = "fetch-deployed-pacts"
	// EnvProviders are the provider names, separated by spaces.
	EnvProviders = "QITS_DEPLOYED_PACTS_PROVIDERS"
	// EnvOut is the script's directory in the container's /tmp. A pact is
	// written to <out>/<provider>/<consumer>/<pact version>/<file>.
	EnvOut = "QITS_DEPLOYED_PACTS_OUT"
	// CountPrefix starts the lines, each after the step's nonce, that say how
	// many deployed pacts there are (qits-4846). The command prints one for
	// each list that names a pact, before it downloads any, so a failed
	// download does not hide them; the script prints one for all it fetched,
	// also 0, whatever release the command is of.
	CountPrefix = "qits-release-deployed-pacts: "
	// SetPrefix starts the line, after the step's nonce, that says which
	// deployed pacts the step fetched (qits-5294): the SHA-256 of their sorted
	// paths, <provider>/<consumer>/<pact version>/<file>. Only the script
	// prints it, also for no pact at all.
	SetPrefix = "qits-release-deployed-pacts-set: "
)

// ParseCount is the largest count of the CountPrefix lines in log, the step's
// own lines; told is false when there is none.
func ParseCount(log string) (n int, told bool) {
	for _, line := range strings.Split(log, "\n") {
		if rest, ok := strings.CutPrefix(line, CountPrefix); ok {
			if c, err := strconv.Atoi(rest); err == nil && c >= 0 {
				n, told = max(n, c), true
			}
		}
	}
	return n, told
}

var setRule = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ParseSet is the digest of the last SetPrefix line in log, the step's own
// lines; "" when there is none or it is no SHA-256: the set is not known.
func ParseSet(log string) string {
	set := ""
	for _, line := range strings.Split(log, "\n") {
		if rest, ok := strings.CutPrefix(line, SetPrefix); ok {
			set = rest
		}
	}
	if !setRule.MatchString(set) {
		return ""
	}
	return set
}

const (
	// maxAnswer bounds qits-maintenance's list.
	maxAnswer = 8 << 20
	// maxFile bounds a jar and each pact in it: the script takes no larger
	// pact.
	maxFile = 32 << 20
	// maxFiles and maxBytes bound what one provider's pacts unpack to, as
	// the script bounds what it copies.
	maxFiles = 1000
	maxBytes = 32 << 20
	// maxTime is less than the step's 300 s, so the step says why it failed.
	maxTime = 270 * time.Second
)

var (
	outRule    = regexp.MustCompile(`^/[A-Za-z0-9/_.-]*/qits-deployed-pacts\.[A-Za-z0-9]+/out$`)
	domainRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
	// segment is one path segment: no slash, nothing to escape.
	segment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

func plain(s string) bool { return segment.MatchString(s) && !strings.Contains(s, "..") }

// waits are the pauses after a failure that may pass, as the step's
// qits_retry has them. Tests set their own.
var waits = []time.Duration{3 * time.Second, 6 * time.Second, 12 * time.Second, 24 * time.Second, 30 * time.Second, 30 * time.Second}

// newClient is the step's client of the platform at domain. Tests set their
// own.
var newClient = func(domain, token string, log io.Writer) *Client {
	return &Client{Maintenance: "https://maintenance.qits." + domain, Artifacts: "https://registry.qits." + domain,
		Token: token, HTTP: &http.Client{Timeout: time.Minute}, Waits: waits, Log: log}
}

// Main is the command.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	domain, out, token := getenv("QITS_DOMAIN"), getenv(EnvOut), tool.Secret(getenv, "QITS_TOKEN")
	providers := strings.Fields(getenv(EnvProviders))
	if !domainRule.MatchString(domain) || !outRule.MatchString(out) || filepath.Clean(out) != out || token == "" || len(providers) == 0 {
		fmt.Fprintln(stderr, "qits-release: this step was told no domain, no token, no provider or no directory of its own")
		return 2
	}
	for _, p := range providers {
		if !plain(p) {
			fmt.Fprintf(stderr, "qits-release: %q is not a repository name\n", p)
			return 2
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), maxTime)
	defer cancel()
	for _, p := range providers {
		c := newClient(domain, token, stderr)
		c.Bound = tool.Bound(getenv)
		if err := c.Fetch(ctx, p, filepath.Join(out, p), stdout); err != nil {
			fmt.Fprintln(stderr, "qits-release:", err)
			fmt.Fprintf(stderr, "qits-release: could not fetch the deployed consumers' pacts for %s, so its build cannot verify them\n", p)
			return 1
		}
	}
	return 0
}

// Client reads qits-maintenance and qits-artifacts with one token.
type Client struct {
	// Maintenance and Artifacts are the services' origins.
	Maintenance, Artifacts string
	Token                  string
	HTTP                   *http.Client
	// Waits are the pauses before another try, used up by all of the
	// client's requests together.
	Waits []time.Duration
	// Log is told of each new try.
	Log io.Writer
	// Bound is what a CountPrefix line starts with (tool.Bound); without it
	// Fetch prints none.
	Bound string
}

// Pact is one pact package a deployed consumer was built against.
type Pact struct {
	ConsumerRepository string   `json:"consumerRepository"`
	GroupID            string   `json:"groupId"`
	ArtifactID         string   `json:"artifactId"`
	PactVersion        string   `json:"pactVersion"`
	DeployedVersions   []string `json:"deployedVersions"`
}

func (p Pact) coordinate() string { return p.GroupID + ":" + p.ArtifactID + ":" + p.PactVersion }

// Fetch writes provider's deployed pacts into out, which it creates, and a
// line per package to log. No deployed consumer is no error: out is empty.
func (c *Client) Fetch(ctx context.Context, provider, out string, log io.Writer) error {
	pacts, err := c.List(ctx, provider)
	if err != nil {
		return fmt.Errorf("cannot list the deployed consumer pacts of %s, so none was fetched: %w", provider, err)
	}
	if c.Bound != "" && len(pacts) > 0 {
		fmt.Fprintf(log, "%s%s%d\n", c.Bound, CountPrefix, len(pacts))
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	room := &room{files: maxFiles, bytes: maxBytes}
	for _, p := range pacts {
		jar, err := c.Jar(ctx, p)
		if err != nil {
			return fmt.Errorf("cannot download %s: %w", p.coordinate(), err)
		}
		files, err := pactFiles(jar, provider, room)
		if err != nil {
			return fmt.Errorf("%s is not a readable jar: %w", p.coordinate(), err)
		}
		if len(files) == 0 {
			return fmt.Errorf("%s holds no pacts/*_%s.json", p.coordinate(), provider)
		}
		// A consumer version named twice: the later package replaces the
		// earlier one, as the CLI has it.
		dir := filepath.Join(out, p.ConsumerRepository, p.PactVersion)
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		for name, b := range files {
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
				return err
			}
		}
		fmt.Fprintf(log, "fetched %s pact %s for deployed %s\n", p.ConsumerRepository, p.PactVersion, printable(strings.Join(p.DeployedVersions, ", ")))
	}
	if len(pacts) == 0 {
		fmt.Fprintf(log, "no deployed consumer pacts for %s\n", provider)
	}
	return nil
}

// printable is s with nothing that could end or rewrite a line of the log.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)
}

// List is the pact packages qits-maintenance names for provider. A pact's
// coordinate and consumer become a path and an address, so each part must be
// a plain name.
func (c *Client) List(ctx context.Context, provider string) ([]Pact, error) {
	b, err := c.get(ctx, c.Maintenance+"/maintenance/api/deployed-pacts?provider="+url.QueryEscape(provider), "application/json", maxAnswer)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Pacts *[]Pact `json:"pacts"`
	}
	if err := json.Unmarshal(b, &answer); err != nil {
		return nil, fmt.Errorf("qits-maintenance's answer cannot be read: %w", err)
	}
	if answer.Pacts == nil {
		return nil, errors.New("qits-maintenance answered without a pacts list")
	}
	for _, p := range *answer.Pacts {
		fields := [][2]string{{"consumerRepository", p.ConsumerRepository}, {"pactVersion", p.PactVersion}, {"artifactId", p.ArtifactID}}
		for _, part := range strings.Split(p.GroupID, ".") {
			fields = append(fields, [2]string{"groupId", part})
		}
		for _, f := range fields {
			if !plain(f[1]) {
				return nil, fmt.Errorf("qits-maintenance answered a pact whose %s is not a plain name: %q", f[0], f[1])
			}
		}
	}
	return *answer.Pacts, nil
}

// Jar downloads p's jar from qits-artifacts' hosted Maven repository.
func (c *Client) Jar(ctx context.Context, p Pact) ([]byte, error) {
	return c.get(ctx, c.Artifacts+"/artifacts/maven/maven/"+strings.ReplaceAll(p.GroupID, ".", "/")+"/"+p.ArtifactID+"/"+p.PactVersion+
		"/"+p.ArtifactID+"-"+p.PactVersion+".jar", "application/octet-stream", maxFile)
}

// room is what may still be unpacked.
type room struct {
	files int
	bytes int64
}

// pactFiles are the jar's pacts/<consumer>_<provider>.json, by file name. It
// takes their number and size from left.
func pactFiles(jar []byte, provider string, left *room) (map[string][]byte, error) {
	z, err := zip.NewReader(bytes.NewReader(jar), int64(len(jar)))
	if err != nil {
		return nil, err
	}
	files, suffix := map[string][]byte{}, "_"+provider+".json"
	for _, f := range z.File {
		name, ok := strings.CutPrefix(f.Name, "pacts/")
		if !ok || !plain(name) || !strings.HasSuffix(name, suffix) {
			continue
		}
		if left.files--; left.files < 0 {
			return nil, fmt.Errorf("the pacts are more than %d files", maxFiles)
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		b, err := readAll(r, left.bytes)
		_ = r.Close()
		if errors.Is(err, tool.ErrTooLarge) {
			return nil, fmt.Errorf("%s: the pacts unpack to more than %d bytes", name, int64(maxBytes))
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		left.bytes -= int64(len(b))
		files[name] = b
	}
	return files, nil
}

// transient is a failure that may pass: no answer, or a 408, 429 or 5xx.
type transient struct{ error }

// get reads u, and tries again after a transient failure while the client
// has waits left.
func (c *Client) get(ctx context.Context, u, accept string, max int64) ([]byte, error) {
	for {
		b, err := c.once(ctx, u, accept, max)
		if !errors.As(err, new(transient)) || len(c.Waits) == 0 || ctx.Err() != nil {
			return b, err
		}
		wait := c.Waits[0]
		c.Waits = c.Waits[1:]
		fmt.Fprintf(c.Log, "qits-release: %v; trying again in %s\n", err, wait)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

func (c *Client) once(ctx context.Context, u, accept string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "qits-release-service")
	h := *c.HTTP
	// A redirect is a refusal, as for the CLI: the token goes to no other
	// address.
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := h.Do(req)
	if err != nil {
		return nil, transient{err}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		// Not even an answer that repeats the token puts it in the log.
		why := strings.ReplaceAll(string(b), c.Token, "<redacted>")
		err := fmt.Errorf("GET %s answered HTTP %d: %q", u, res.StatusCode, why[:min(len(why), 300)])
		if s := res.StatusCode; s >= 500 || s == http.StatusTooManyRequests || s == http.StatusRequestTimeout {
			return nil, transient{err}
		}
		return nil, err
	}
	b, err := readAll(res.Body, max)
	switch {
	case errors.Is(err, tool.ErrTooLarge):
		return nil, fmt.Errorf("GET %s: %w", u, err)
	case err != nil:
		return nil, transient{fmt.Errorf("GET %s: %w", u, err)}
	}
	return b, nil
}

// readAll reads r, at most max bytes.
func readAll(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err == nil && int64(len(b)) > max {
		err = fmt.Errorf("%w (at most %d bytes)", tool.ErrTooLarge, max)
	}
	return b, err
}
