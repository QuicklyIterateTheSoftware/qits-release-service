package parity

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// source is a githost of one project and the open requests of this
// service, in memory. fail makes the read whose key it names fail.
type source struct {
	repos map[string]string            // name -> id
	tags  map[string][]string          // id -> tags
	files map[string]map[string]string // id@rev -> path -> content
	folds map[string][]Fold
	fail  string
	reads []string
}

func (s *source) err(key string) error {
	s.reads = append(s.reads, key)
	if s.fail != "" && strings.HasPrefix(key, s.fail) {
		return errors.New("githost: connection refused")
	}
	return nil
}

func (s *source) File(_ context.Context, repoID, rev, path string) ([]byte, error) {
	if err := s.err("file " + rev + " " + path); err != nil {
		return nil, err
	}
	c, ok := s.files[repoID+"@"+rev][path]
	if !ok {
		return nil, nil
	}
	return []byte(c), nil
}

func (s *source) Repository(_ context.Context, project, name string) (string, error) {
	if err := s.err("repository " + project + "/" + name); err != nil {
		return "", err
	}
	return s.repos[name], nil
}

func (s *source) Tags(_ context.Context, repoID string) ([]string, error) {
	return s.tags[repoID], s.err("tags " + repoID)
}

func (s *source) OpenFolds(_ context.Context, repoID string) ([]Fold, error) {
	return s.folds[repoID], s.err("folds " + repoID)
}

const (
	foldA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	foldB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// cliSource is the CLI's repository with releases 2026.1123.1 (older) and
// 2026.1201.5, and two open requests: one making getRun under a provider
// its release does not declare, one whose release.yml does not parse.
func cliSource() *source {
	rel := string(declaration(mirrorOf(landingApp, "pact-jvm", ""), "qits-ci-service"))
	return &source{
		repos: map[string]string{cliRepo: "cli-id"},
		tags:  map[string][]string{"cli-id": {"2026.1123.1", "v9", "2026.1201.5", "2026.999.1", "nightly"}},
		files: map[string]map[string]string{
			"cli-id@refs/tags/2026.1201.5": {
				ReleasePath: rel, PactPath(cliRepo, "qits-ci-service"): string(pact("qits-ci-service", "listRuns")),
			},
			"cli-id@" + foldA: {
				ReleasePath:                           string(declaration(mirrorOf(landingApp, "pact-jvm", ""), "qits-ci-service", "qits-idp-service")),
				PactPath(cliRepo, "qits-ci-service"):  string(pact("qits-ci-service", "listRuns", "getRun")),
				PactPath(cliRepo, "qits-idp-service"): string(pact("qits-idp-service", "token")),
			},
			"cli-id@" + foldB: {ReleasePath: "contracts: [unclosed", PactPath(cliRepo, "qits-ci-service"): "{not json"},
		},
		folds: map[string][]Fold{"cli-id": {{"qrels-rr-12", foldA}, {"qrels-rr-13", foldB}, {"qrels-rr-14", "not-a-sha"}}},
	}
}

func gated(t *testing.T) *Contracts {
	return contractsOf(t, declaration(mirrorOf(cliRepo, "pact-js", ""), "qits-ci-service"))
}

// The counterpart is read at its newest release, by version and not by
// text, and its open folds add what they make; an unreadable fold adds
// nothing and fails nothing.
func TestCounterpartReadsTheNewestReleaseAndTheOpenFolds(t *testing.T) {
	src := cliSource()
	s, err := Counterpart(context.Background(), src, "qits", gated(t))
	if err != nil {
		t.Fatal(err)
	}
	if s.Repository != cliRepo || s.At != "release 2026.1201.5" || s.Mirror.Repository != landingApp || len(s.Failures) != 0 ||
		strings.Join(s.Made["qits-ci-service"], ",") != "listRuns" ||
		strings.Join(s.Offered["qits-ci-service"], ",") != "getRun,listRuns" || strings.Join(s.Offered["qits-idp-service"], ",") != "token" ||
		strings.Join(s.Folds, ",") != "qrels-rr-12,qrels-rr-13" {
		t.Fatalf("%+v", s)
	}
	// The gated landing app making getRun is not refused: the open fold makes it.
	v := Check(landing(t, "", map[string][]string{"qits-ci-service": {"getRun", "listRuns"}}), *s)
	if v.Refusal != "" {
		t.Fatal(v.Refusal)
	}
}

func TestACounterpartThatCannotBeComparedIsUnavailable(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*source)
		want   string
	}{
		"no repository": {func(s *source) { s.repos = nil }, cliRepo + " is no repository of this project, so its pacts cannot be read"},
		"no release":    {func(s *source) { s.tags["cli-id"] = []string{"nightly"} }, cliRepo + " has no release, so its pacts cannot be read"},
		"no release.yml": {func(s *source) { delete(s.files["cli-id@refs/tags/2026.1201.5"], ReleasePath) },
			cliRepo + " carries no .config/qits/release.yml at release 2026.1201.5, so it declares no pacts to compare"},
		"a release.yml that does not parse": {func(s *source) { s.files["cli-id@refs/tags/2026.1201.5"][ReleasePath] = "contracts: x\n" },
			cliRepo + "'s .config/qits/release.yml at release 2026.1201.5 does not parse: contracts must be a mapping"},
	} {
		t.Run(name, func(t *testing.T) {
			src := cliSource()
			c.change(src)
			s, err := Counterpart(context.Background(), src, "qits", gated(t))
			if err != nil || s.Unavailable != c.want {
				t.Fatalf("%+v %v", s, err)
			}
		})
	}
}

// A read that cannot be made is an error: nothing was learned, so the
// step waits rather than run without the check.
func TestAReadThatFailsIsAnError(t *testing.T) {
	for _, key := range []string{"repository", "tags", "file refs/tags/2026.1201.5 .config", "file refs/tags/2026.1201.5 pacts",
		"folds", "file " + foldA + " .config", "file " + foldA + " pacts"} {
		src := cliSource()
		src.fail = key
		if _, err := Counterpart(context.Background(), src, "qits", gated(t)); err == nil {
			t.Fatalf("%s: no error", key)
		}
	}
}

func TestNoMirrorReadsNothing(t *testing.T) {
	src := cliSource()
	for _, c := range []*Contracts{nil, {Pacts: []string{"qits-ci-service"}}} {
		if s, err := Counterpart(context.Background(), src, "qits", c); s != nil || err != nil {
			t.Fatalf("%+v %v", s, err)
		}
	}
	if len(src.reads) != 0 {
		t.Fatal(src.reads)
	}
}

func TestNewest(t *testing.T) {
	for tags, want := range map[string]string{
		"2026.1123.1 2026.999.1":     "2026.1123.1",
		"2026.101.120000 2026.101.9": "2026.101.120000",
		"1.2 1.2.1 1.1.9":            "1.2.1",
		"1.2.1 1.2":                  "1.2.1",
		"main v1.0 nightly":          "",
		"":                           "",
	} {
		if got := Newest(strings.Fields(tags)); got != want {
			t.Fatalf("%q: %q, want %q", tags, got, want)
		}
	}
}
