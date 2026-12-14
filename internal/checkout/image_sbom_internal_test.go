package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// filesGithost answers File from a map; a path it does not hold is
// githost.ErrNotFound, and down answers every read with an error.
type filesGithost struct {
	Githost
	files map[string]string
	down  bool
}

func (g filesGithost) File(_ context.Context, _, _, p string) (string, error) {
	if g.down {
		return "", errors.New("connection refused")
	}
	c, ok := g.files[p]
	if !ok {
		return "", githost.ErrNotFound
	}
	return c, nil
}

// qits-3934: each image a release builds gets the SBOM of the Dockerfile
// its build lease builds, with the build args that build gets, named as
// release.yml (and qits-maintenance) names the image. An image whose SBOM
// cannot be made is left out, not refused; a githost that does not answer
// is an error, so the step waits rather than lose the SBOM.
func TestImageSbomsAreTheBuiltDockerfiles(t *testing.T) {
	gh := filesGithost{files: map[string]string{
		"docker/Dockerfile":          "FROM golang:1.25 AS build\nFROM alpine:3.20\nCOPY --from=build /x /x\n",
		"docker/Dockerfile.projects": "ARG BASE=registry.qits.${QITS_DOMAIN}/qits/workspace-base:7\nFROM ${BASE}\nFROM ${DAEMON_IMAGE} AS daemon\n",
	}}
	s := &Service{Githost: gh, Platform: Platform{Domain: "example.org"}}
	const version = "2026.1214.1"
	got, err := s.imageSbomsOf(context.Background(), "repo", "sha", version,
		[]string{"qits/project-agent", "qits/projects-daemon"}, "docker")
	if err != nil || len(got) != 2 || got[0].Name != "qits/projects-daemon" || got[1].Name != "qits/project-agent" {
		t.Fatalf("%+v %v", got, err)
	}
	purls := func(doc []byte) []string {
		var d struct {
			Metadata   struct{ Component struct{ Purl string } }
			Components []struct{ Purl string }
		}
		if err := json.Unmarshal(doc, &d); err != nil {
			t.Fatal(err)
		}
		out := []string{d.Metadata.Component.Purl}
		for _, c := range d.Components {
			out = append(out, c.Purl)
		}
		return out
	}
	if p := strings.Join(purls(got[0].Sbom), " "); p != "pkg:docker/qits/projects-daemon@"+version+" pkg:docker/golang@1.25 pkg:docker/alpine@3.20" {
		t.Fatal(p)
	}
	if p := strings.Join(purls(got[1].Sbom), " "); p != "pkg:docker/qits/project-agent@"+version+
		" pkg:docker/registry.qits.example.org/qits/workspace-base@7 pkg:docker/registry.qits.example.org/qits/projects-daemon@"+version {
		t.Fatal(p)
	}
	// No Dockerfile, or one naming no upstream: no SBOM, and no error.
	gh.files = map[string]string{"Dockerfile": "FROM scratch\n"}
	s.Githost = gh
	if got, err := s.imageSbomsOf(context.Background(), "repo", "sha", version, []string{"qits/x", "qits/build-images/y"}, ""); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	gh.down = true
	s.Githost = gh
	if _, err := s.imageSbomsOf(context.Background(), "repo", "sha", version, []string{"qits/x"}, ""); !errors.Is(err, errUnreachable) {
		t.Fatalf("an unreachable githost: %v", err)
	}
}
