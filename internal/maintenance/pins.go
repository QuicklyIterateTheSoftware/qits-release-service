package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// DockerPins is every image of the platform that a manifest pins, a deployed or
// rollback release has, or an open release request would release, as name:version
// (GET /maintenance/api/pins, listDependencyPins). qits-maintenance refuses with 503
// when it cannot say so completely.
func (c *Client) DockerPins(ctx context.Context) ([]string, error) {
	var out struct {
		Pins []struct {
			Ecosystem string `json:"ecosystem"`
			imagePin
		} `json:"pins"`
	}
	if err := c.read(ctx, "/maintenance/api/pins", &out); err != nil {
		return nil, err
	}
	var images []string
	for _, p := range out.Pins {
		if p.Ecosystem == "docker" {
			images = p.add(images)
		}
	}
	return images, nil
}

// PinnedImages is every image of another registry that a manifest pins, or an open
// release request would, as name:version (GET /maintenance/api/pins/images,
// listImagePins), with the same refusal.
func (c *Client) PinnedImages(ctx context.Context) ([]string, error) {
	var out []imagePin
	if err := c.read(ctx, "/maintenance/api/pins/images", &out); err != nil {
		return nil, err
	}
	var images []string
	for _, p := range out {
		images = p.add(images)
	}
	return images, nil
}

type imagePin struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (p imagePin) add(images []string) []string {
	name, version := strings.TrimSpace(p.Name), strings.TrimSpace(p.Version)
	if name == "" || version == "" {
		return images
	}
	at := ":"
	if strings.HasPrefix(version, "sha256:") {
		at = "@"
	}
	return append(images, name+at+version)
}

func (c *Client) read(ctx context.Context, path string, out any) error {
	if c == nil || c.BaseURL == "" {
		return fmt.Errorf("maintenance: no client to read the pins with")
	}
	status, raw, err := c.do(ctx, http.MethodGet, path)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("maintenance: %s answered %d", path, status)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("maintenance: the answer of %s cannot be read: %w", path, err)
	}
	return nil
}
