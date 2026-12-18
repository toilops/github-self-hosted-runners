package image

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// BaseRepository is GitHub's official runner image.
const BaseRepository = "ghcr.io/actions/actions-runner"

// Registry reads tags and digests of the base image from GHCR anonymously.
// Asking the registry (rather than the actions/runner releases API) means a
// version is only picked once its image is actually published, and it
// needs no GitHub token.
type Registry struct {
	BaseURL string // https://ghcr.io
	Repo    string // actions/actions-runner
	HTTP    *http.Client
}

// NewRegistry returns a client for ghcr.io/actions/actions-runner.
func NewRegistry() *Registry {
	return &Registry{BaseURL: "https://ghcr.io", Repo: "actions/actions-runner", HTTP: &http.Client{Timeout: 30 * time.Second}}
}

func (r *Registry) token(ctx context.Context) (string, error) {
	u := fmt.Sprintf("%s/token?scope=%s", r.BaseURL, url.QueryEscape("repository:"+r.Repo+":pull"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry token: %s", resp.Status)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", err
	}
	return out.Token, nil
}

var (
	semverRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Versions returns the x.y.z tags of the base image.
func (r *Registry) Versions(ctx context.Context) ([]string, error) {
	tok, err := r.token(ctx)
	if err != nil {
		return nil, err
	}
	next := fmt.Sprintf("/v2/%s/tags/list?n=1000", r.Repo)
	var versions []string
	for page := 0; next != "" && page < 50; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.BaseURL+next, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := r.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		var out struct {
			Tags []string `json:"tags"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out)
		link := resp.Header.Get("Link")
		status := resp.Status
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("listing %s tags: %s", r.Repo, status)
		}
		if err != nil {
			return nil, fmt.Errorf("listing %s tags: %w", r.Repo, err)
		}
		for _, t := range out.Tags {
			if semverRE.MatchString(t) {
				versions = append(versions, t)
			}
		}
		next = nextLink(link)
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("no version tags found for %s", r.Repo)
	}
	return versions, nil
}

// nextLink extracts the path of a `Link: <...>; rel="next"` header.
func nextLink(h string) string {
	for _, part := range strings.Split(h, ",") {
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		s, e := strings.Index(part, "<"), strings.Index(part, ">")
		if s < 0 || e < s {
			return ""
		}
		u, err := url.Parse(part[s+1 : e])
		if err != nil {
			return ""
		}
		return u.RequestURI()
	}
	return ""
}

// Digest returns the manifest (index) digest of a tag.
func (r *Registry) Digest(ctx context.Context, tag string) (string, error) {
	tok, err := r.token(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, fmt.Sprintf("%s/v2/%s/manifests/%s", r.BaseURL, r.Repo, url.PathEscape(tag)), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json",
	}, ", "))
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%s:%s does not exist", BaseRepository, tag)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("resolving %s:%s: %s", BaseRepository, tag, resp.Status)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !digestRE.MatchString(d) {
		return "", errors.New("registry returned no usable digest")
	}
	return d, nil
}

// CompareVersions compares two x.y.z versions numerically.
func CompareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(pa) {
			fmt.Sscan(pa[i], &x)
		}
		if i < len(pb) {
			fmt.Sscan(pb[i], &y)
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}
