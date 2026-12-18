// Package github is the small slice of the GitHub REST API ghsr needs:
// credentials (PAT or GitHub App), just-in-time runner registration,
// runner removal, runner groups and the latest actions/runner release.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// TokenSource returns a token for the GitHub API.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// StaticToken is a personal access token.
type StaticToken string

// Token returns the PAT.
func (t StaticToken) Token(context.Context) (string, error) {
	if strings.TrimSpace(string(t)) == "" {
		return "", errors.New("the token is empty")
	}
	return strings.TrimSpace(string(t)), nil
}

// APIError is a non-2xx response.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Status, msg)
}

// IsStatus reports whether err is an APIError with the given status.
func IsStatus(err error, status int) bool {
	var a *APIError
	return errors.As(err, &a) && a.Status == status
}

// Client calls the GitHub API with tokens from a TokenSource.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	Tokens  TokenSource // nil for anonymous calls
}

// NewClient returns a client for baseURL (e.g. https://api.github.com).
func NewClient(baseURL string, tokens TokenSource) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		Tokens:  tokens,
	}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var token string
	if c.Tokens != nil {
		t, err := c.Tokens.Token(ctx)
		if err != nil {
			return err
		}
		token = t
	}
	return c.doWith(ctx, token, method, path, body, out)
}

func (c *Client) doWith(ctx context.Context, token, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ghsr")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: e.Message}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: decoding response: %w", method, path, err)
		}
	}
	return nil
}

// JITRequest asks for a just-in-time runner configuration.
type JITRequest struct {
	Name          string   `json:"name"`
	RunnerGroupID int64    `json:"runner_group_id"`
	Labels        []string `json:"labels"`
	WorkFolder    string   `json:"work_folder"`
}

// JITRunner is a registered just-in-time runner.
type JITRunner struct {
	ID        int64
	Name      string
	Labels    []string
	JITConfig string
}

// GenerateJITConfig registers an ephemeral runner in scope ("repos/o/r" or
// "orgs/o") and returns its one-job configuration. It creates a runner, so
// callers must not retry it with the same name.
func (c *Client) GenerateJITConfig(ctx context.Context, scope string, r JITRequest) (*JITRunner, error) {
	var out struct {
		Runner struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		} `json:"runner"`
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	if r.WorkFolder == "" {
		r.WorkFolder = "_work"
	}
	if err := c.do(ctx, http.MethodPost, "/"+scope+"/actions/runners/generate-jitconfig", r, &out); err != nil {
		return nil, err
	}
	if out.Runner.ID == 0 || out.EncodedJITConfig == "" {
		return nil, errors.New("generate-jitconfig: response has no runner id or config")
	}
	j := &JITRunner{ID: out.Runner.ID, Name: out.Runner.Name, JITConfig: out.EncodedJITConfig}
	for _, l := range out.Runner.Labels {
		j.Labels = append(j.Labels, l.Name)
	}
	return j, nil
}

// DeleteRunner removes a runner registration. A runner that is already
// gone (404) is not an error.
func (c *Client) DeleteRunner(ctx context.Context, scope string, id int64) error {
	err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/%s/actions/runners/%d", scope, id), nil, nil)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// Runner is a registered runner as the list endpoint reports it.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
}

// ListRunners returns the runners registered in scope.
func (c *Client) ListRunners(ctx context.Context, scope string) ([]Runner, error) {
	var all []Runner
	for page := 1; ; page++ {
		var out struct {
			Runners []Runner `json:"runners"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/%s/actions/runners?per_page=100&page=%d", scope, page), nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runners...)
		if len(out.Runners) < 100 {
			return all, nil
		}
	}
}

// RunnerGroupID resolves an organization runner group by name.
func (c *Client) RunnerGroupID(ctx context.Context, org, name string) (int64, error) {
	for page := 1; ; page++ {
		var out struct {
			Groups []struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"runner_groups"`
		}
		path := fmt.Sprintf("/orgs/%s/actions/runner-groups?per_page=100&page=%d", url.PathEscape(org), page)
		if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
			return 0, err
		}
		for _, g := range out.Groups {
			if strings.EqualFold(g.Name, name) {
				return g.ID, nil
			}
		}
		if len(out.Groups) < 100 {
			return 0, fmt.Errorf("organization %s has no runner group named %q", org, name)
		}
	}
}

// RepoIsPrivate reports whether a repository is private or internal.
func (c *Client) RepoIsPrivate(ctx context.Context, repo string) (bool, error) {
	var out struct {
		Private    bool   `json:"private"`
		Visibility string `json:"visibility"`
	}
	if err := c.do(ctx, http.MethodGet, "/repos/"+repo, nil, &out); err != nil {
		return false, err
	}
	return out.Private || out.Visibility == "internal", nil
}

// AppTokenSource mints and caches GitHub App installation tokens.
type AppTokenSource struct {
	client         *Client
	appID          int64
	installationID int64
	key            *rsa.PrivateKey
	now            func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// NewAppTokenSource returns a TokenSource for one App installation.
// apiURL is the API base URL.
func NewAppTokenSource(apiURL string, appID, installationID int64, keyPEM []byte) (*AppTokenSource, error) {
	key, err := ParsePrivateKey(keyPEM)
	if err != nil {
		return nil, err
	}
	return &AppTokenSource{
		client:         NewClient(apiURL, nil),
		appID:          appID,
		installationID: installationID,
		key:            key,
		now:            time.Now,
	}, nil
}

// ForInstallation returns a source for another installation of the same App.
func (s *AppTokenSource) ForInstallation(id int64) *AppTokenSource {
	return &AppTokenSource{client: s.client, appID: s.appID, installationID: id, key: s.key, now: s.now}
}

// ParsePrivateKey reads an RSA private key in PKCS#1 or PKCS#8 PEM.
func ParsePrivateKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("the GitHub App private key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing the GitHub App private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the GitHub App private key is not RSA")
	}
	return rk, nil
}

// JWT returns a 9-minute App JWT, backdated a minute for clock drift.
func (s *AppTokenSource) JWT() (string, error) {
	now := s.now()
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": fmt.Sprint(s.appID),
	})
	if err != nil {
		return "", err
	}
	unsigned := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + enc.EncodeToString(sig), nil
}

// Token returns a cached installation token, minting a new one when it has
// less than five minutes left.
func (s *AppTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.now().Add(5*time.Minute).Before(s.expires) {
		return s.token, nil
	}
	jwt, err := s.JWT()
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", s.installationID)
	var lastErr error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		lastErr = s.client.doWith(ctx, jwt, http.MethodPost, path, nil, &out)
		var apiErr *APIError
		if lastErr == nil || (errors.As(lastErr, &apiErr) && apiErr.Status < 500) {
			break // success, or a 4xx that retrying won't fix
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("minting a GitHub App installation token: %w", lastErr)
	}
	if out.Token == "" {
		return "", errors.New("GitHub returned an empty installation token")
	}
	s.token, s.expires = out.Token, out.ExpiresAt
	if s.expires.IsZero() {
		s.expires = s.now().Add(time.Hour)
	}
	return s.token, nil
}

// ReadTokenFile reads a PAT from a file, refusing files others can read.
func ReadTokenFile(path string) (StaticToken, error) {
	if err := CheckPrivateFile(path); err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return StaticToken(strings.TrimSpace(string(b))), nil
}

// CheckPrivateFile refuses a credential file that group or others can read
// (on systems with Unix permissions).
func CheckPrivateFile(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("%s is a directory", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 && !windows {
		return fmt.Errorf("%s is readable by other users (mode %04o); run: chmod 600 %s", path, perm, path)
	}
	return nil
}
