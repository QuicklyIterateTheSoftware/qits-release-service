package checkout

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The image builds of a release (feature qits-3379; docs/release-dsl.md,
// "Image builds"). An image is not built by a step: a step runs the
// repository's code and must hold no credential. The platform builds it
// in a build lease of qits-system, with BuildKit outside every step, from
// a tar of the tag the platform makes from the githost, and pushes with a
// credential only the builder holds. This service's side is the seam
// below; qits-system and the runner do not offer the lease yet, so the
// standing builder is NoImageBuilds and every image keeps the release
// BLOCKED, with the reason on the request.

// ImageBuild is one image to build: what this service asks of the build
// lease.
type ImageBuild struct {
	// RequestID and Version name the release; WorkKey is the request's
	// volume key, whose memory the build counts against.
	RequestID, WorkKey, Version string
	// Repository is the githost repository id; Sha the release commit,
	// whose tree is the build context.
	Repository, Sha string
	// Name is the image (release.yml's docker name, or the step that
	// builds it); Dockerfile its path in the tree.
	Name, Dockerfile string
	// MemoryMB is what the build asks of the release memory.
	MemoryMB int
}

// The states of an image build.
const (
	ImageUnavailable = "UNAVAILABLE"
	ImageBuilding    = "BUILDING"
	ImageBuilt       = "BUILT"
	ImageFailed      = "FAILED"
)

// ImageState is how one image build stands, and why.
type ImageState struct {
	State, Detail string
}

// ImageBuilds runs the image builds of releases. Build is asked again on
// every pass with the same ImageBuild and answers how it stands; it is
// idempotent per (RequestID, Version, Name).
type ImageBuilds interface {
	Build(ctx context.Context, b ImageBuild) (ImageState, error)
}

// NoImageBuilds is the builder while qits-system offers no build lease:
// every image is unavailable, with the reason.
type NoImageBuilds struct{}

// Build answers unavailable.
func (NoImageBuilds) Build(context.Context, ImageBuild) (ImageState, error) {
	return ImageState{State: ImageUnavailable, Detail: publish.ImageBlocked}, nil
}

func (s *Service) imageBuilds() ImageBuilds {
	if s.Builds == nil {
		return NoImageBuilds{}
	}
	return s.Builds
}

// images asks for the release's image builds. It answers the images
// built, and the reason the phase waits or is blocked ("" when every
// image is built).
func (s *Service) images(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, names []string) (built []publish.Published, state, why string, err error) {
	v, err := s.queries().GetVolume(ctx, r.ID)
	key := ""
	if err == nil {
		key = v.WorkKey
	}
	for _, name := range names {
		st, err := s.imageBuilds().Build(ctx, ImageBuild{RequestID: r.ID, WorkKey: key, Version: rel.Version, Repository: r.RepoID,
			Sha: text(rel.ReleaseSha), Name: name, Dockerfile: "Dockerfile", MemoryMB: 4000})
		if err != nil {
			return nil, "", "", err
		}
		switch st.State {
		case ImageBuilt:
			built = append(built, publish.Published{Type: "docker", Name: name, Version: rel.Version, Outcome: publish.OutcomePublished})
		case ImageBuilding:
			state, why = ImageBuilding, "the image "+name+" is building: "+st.Detail
		case ImageFailed:
			return nil, ImageFailed, "the image " + name + " failed: " + st.Detail, nil
		default:
			return nil, ImageUnavailable, "image " + name + ": " + st.Detail, nil
		}
	}
	return built, state, why, nil
}
