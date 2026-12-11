package checkout

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// pin is image named by the digest its tag names (qits-3377). The first
// step of r that names an image asks the registry; every later step of r
// that names it gets the same digest, so one request runs one toolchain
// even when a new image is published while it runs. The digests are kept
// in memory: after a restart the next step of r asks again.
func (s *Service) pin(ctx context.Context, r store.ReleaseRequest, image string) (string, error) {
	if s.Images == nil {
		return image, nil
	}
	s.mu.Lock()
	got, ok := s.pins[r.ID][image]
	s.mu.Unlock()
	if ok {
		return got, nil
	}
	got, err := s.Images.Pin(ctx, image)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pins == nil {
		s.pins = map[string]map[string]string{}
	}
	if s.pins[r.ID] == nil {
		s.pins[r.ID] = map[string]string{}
	}
	if first, ok := s.pins[r.ID][image]; ok {
		return first, nil
	}
	s.pins[r.ID][image] = got
	return got, nil
}

// PinImage resolves image to a pinned digest for requestID, matching step
// pinning (pin).
func (s *Service) PinImage(ctx context.Context, requestID, image string) (string, error) {
	return s.pin(ctx, store.ReleaseRequest{ID: requestID}, image)
}

// forgetPins drops the digests of a request whose volume is gone.
func (s *Service) forgetPins(requestID string) {
	s.mu.Lock()
	delete(s.pins, requestID)
	s.mu.Unlock()
}
