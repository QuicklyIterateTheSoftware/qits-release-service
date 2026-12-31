package changelogs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TarEpoch matches the platform's deterministic archive timestamp
// (1985-10-26T08:15:00Z, 499162500).
const TarEpoch = 499162500

var deterministicTarTime = time.Unix(TarEpoch, 0).UTC()

// ErrRejected means qits-artifacts permanently refused the changelog upload
// (a non-409 4xx response). Callers log it at ERROR and do not retry.
var ErrRejected = errors.New("changelogs: publish rejected")

// ErrTransient means the upload failed transiently (network/timeout/5xx) and
// should be retried later.
var ErrTransient = errors.New("changelogs: transient publish error")

// Transient wraps err so IsTransient reports true.
func Transient(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrTransient, err)
}

// IsTransient reports whether err represents a transient failure that should
// be retried on a later release pass.
func IsTransient(err error) bool {
	return errors.Is(err, ErrTransient)
}

// PublishMeta holds the X-Artifacts-Meta-* headers sent on changelog uploads.
type PublishMeta struct {
	CommitHash                string
	RepositoryName            string
	ProjectSlug               string
	ReleaseRequestID          string
	ReleaseRequestQualifiedID string
}

// Pack packs markdown as a single CHANGELOG.md entry inside a deterministic
// gzipped USTAR tar archive (TAR_EPOCH = 499162500, mode 0644).
func Pack(markdown string) ([]byte, error) {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	gz.ModTime = time.Time{}
	tw := tar.NewWriter(gz)
	data := []byte(markdown)
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "CHANGELOG.md",
		Size:     int64(len(data)),
		Mode:     0o644,
		Uid:      0,
		Gid:      0,
		Uname:    "",
		Gname:    "",
		ModTime:  deterministicTarTime,
		Format:   tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return nil, fmt.Errorf("changelogs: tar header: %w", err)
	}
	if _, err := tw.Write(data); err != nil {
		return nil, fmt.Errorf("changelogs: tar write: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("changelogs: tar close: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("changelogs: gzip close: %w", err)
	}
	return buf.Bytes(), nil
}

// Publish packs markdown as CHANGELOG.md in a deterministic .tar.gz and
// uploads it to @changelog/<repository>/-/<version> using bearer (a ci-run
// token). 201, 200, and 409 Conflict are treated as success. Transient errors
// (network/timeout/5xx) are retried with Backoff and returned as ErrTransient;
// non-409 4xx responses are returned immediately as ErrRejected.
func (c *Client) Publish(ctx context.Context, repository, version, markdown, bearer string, meta PublishMeta) error {
	tgz, err := Pack(markdown)
	if err != nil {
		return err
	}
	return c.PublishBundle(ctx, "@changelog/"+repository, version, tgz, bearer, meta)
}

// PublishBundle uploads a pre-packed docs .tar.gz bundle to site at version
// using bearer and meta headers.
func (c *Client) PublishBundle(ctx context.Context, site, version string, tgz []byte, bearer string, meta PublishMeta) error {
	p := c.Origin + DocsPath + "/" + escapeSite(site) + "/-/" + url.PathEscape(version)
	headers := meta.headers()
	for attempt := 1; ; attempt++ {
		retry, err := c.put(ctx, p, tgz, bearer, headers)
		if err == nil {
			return nil
		}
		if !retry || attempt > len(Backoff) || ctx.Err() != nil {
			if retry {
				return Transient(err)
			}
			return err
		}
		c.log().Warn("a changelog upload failed transiently; retrying", "url", p, "attempt", attempt, "of", len(Backoff)+1, "cause", err)
		if serr := c.sleep(ctx, Backoff[attempt-1]); serr != nil {
			return Transient(err)
		}
	}
}

// put is one PUT attempt against qits-artifacts' docs store; retry reports
// whether a failure is transient.
func (c *Client) put(ctx context.Context, p string, body []byte, bearer string, headers map[string]string) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, p, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/gzip")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return transient(err), fmt.Errorf("changelogs: PUT %s: %w", p, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	switch {
	case res.StatusCode == http.StatusCreated, res.StatusCode == http.StatusOK, res.StatusCode == http.StatusConflict:
		return false, nil
	case res.StatusCode >= 500 || res.StatusCode == http.StatusRequestTimeout || res.StatusCode == http.StatusTooManyRequests:
		return true, fmt.Errorf("changelogs: PUT %s answered %d: %s", p, res.StatusCode, excerpt(raw))
	default:
		return false, fmt.Errorf("%w: PUT %s answered %d: %s", ErrRejected, p, res.StatusCode, excerpt(raw))
	}
}

func (m PublishMeta) headers() map[string]string {
	h := map[string]string{}
	if m.CommitHash != "" {
		h["X-Artifacts-Meta-git.commit.hash"] = m.CommitHash
	}
	if m.RepositoryName != "" {
		h["X-Artifacts-Meta-git.repository.name"] = m.RepositoryName
	}
	if m.ProjectSlug != "" {
		h["X-Artifacts-Meta-qits.project.slug"] = m.ProjectSlug
	}
	if m.ReleaseRequestID != "" {
		h["X-Artifacts-Meta-release.request.id"] = m.ReleaseRequestID
	}
	if m.ReleaseRequestQualifiedID != "" {
		h["X-Artifacts-Meta-release.request.qualified-id"] = m.ReleaseRequestQualifiedID
	}
	return h
}

func escapeSite(site string) string {
	parts := strings.Split(site, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func excerpt(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
