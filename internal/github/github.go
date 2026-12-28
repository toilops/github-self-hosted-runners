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
	"strconv"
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
	// RetryAfter is set when GitHub rate-limited the request: how long to
	// wait before trying again.
	RetryAfter time.Duration
}

// RateLimited reports whether err is a GitHub rate limit, and how long to
// wait.
func RateLimited(err error) (time.Duration, bool) {
	var a *APIError
	if errors.As(err, &a) && a.RetryAfter > 0 {
		return a.RetryAfter, true
	}
	return 0, false
}

// rateLimitWait reads GitHub's rate limit headers. Primary limits are a 403
// or 429 with X-RateLimit-Remaining: 0; secondary limits carry Retry-After
// or say so in the message.
func rateLimitWait(resp *http.Response, message string, now time.Time) time.Duration {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			return max(time.Duration(n)*time.Second, time.Second)
		}
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(time.Unix(n, 0).Sub(now), time.Second)
		}
		return time.Minute
	}
	if resp.StatusCode == http.StatusTooManyRequests || strings.Contains(strings.ToLower(message), "rate limit") {
		return time.Minute
	}
	return 0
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
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: e.Message,
			RetryAfter: rateLimitWait(resp, e.Message, time.Now())}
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
	err := c.DeleteIdleRunner(ctx, scope, id)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// DeleteIdleRunner is DeleteRunner for a caller that needs to know whether
// the runner was idle: only nil says so. GitHub answers 422 for a busy
// runner, and 404 not only for a runner that is gone but also when the
// credential has lost access, so a 404 is returned rather than ignored.
func (c *Client) DeleteIdleRunner(ctx context.Context, scope string, id int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/%s/actions/runners/%d", scope, id), nil, nil)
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

// RunnerGroup is an organization runner group.
type RunnerGroup struct {
	ID                       int64  `json:"id"`
	Name                     string `json:"name"`
	Visibility               string `json:"visibility"`
	AllowsPublicRepositories bool   `json:"allows_public_repositories"`
}

// RunnerGroupByName resolves an organization runner group by name.
func (c *Client) RunnerGroupByName(ctx context.Context, org, name string) (*RunnerGroup, error) {
	for page := 1; ; page++ {
		var out struct {
			Groups []RunnerGroup `json:"runner_groups"`
		}
		path := fmt.Sprintf("/orgs/%s/actions/runner-groups?per_page=100&page=%d", url.PathEscape(org), page)
		if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		for _, g := range out.Groups {
			if strings.EqualFold(g.Name, name) {
				return &g, nil
			}
		}
		if len(out.Groups) < 100 {
			return nil, fmt.Errorf("organization %s has no runner group named %q", org, name)
		}
	}
}

// RunnerGroupByID fetches one organization runner group.
func (c *Client) RunnerGroupByID(ctx context.Context, org string, id int64) (*RunnerGroup, error) {
	var g RunnerGroup
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/orgs/%s/actions/runner-groups/%d", url.PathEscape(org), id), nil, &g); err != nil {
		return nil, err
	}
	return &g, nil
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

// Release is a GitHub release.
type Release struct {
	TagName     string    `json:"tag_name"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
}

// ReleaseByTag fetches a release of owner/repo by tag.
func (c *Client) ReleaseByTag(ctx context.Context, repo, tag string) (*Release, error) {
	var r Release
	if err := c.do(ctx, http.MethodGet, "/repos/"+repo+"/releases/tags/"+url.PathEscape(tag), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// LatestRelease fetches owner/repo's newest full release (not a draft or
// pre-release).
func (c *Client) LatestRelease(ctx context.Context, repo string) (*Release, error) {
	var r Release
	if err := c.do(ctx, http.MethodGet, "/repos/"+repo+"/releases/latest", nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// AppTokenSource mints and caches GitHub App installation tokens.
type AppTokenSource struct {
	client         *Client
	appID          int64
	installationID int64
	key            *rsa.PrivateKey
	now            func() time.Time
	// scope narrows each token to these repositories and permissions, so a
	// leaked token can do no more than manage runners where ghsr needs to.
	scope *TokenScope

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

// TokenScope is the body of an installation token request.
type TokenScope struct {
	Repositories []string          `json:"repositories,omitempty"`
	Permissions  map[string]string `json:"permissions"`
}

// ScopeForRepo is the least a token needs to manage one repository's runners.
func ScopeForRepo(repo string) *TokenScope {
	_, name, _ := strings.Cut(repo, "/")
	return &TokenScope{Repositories: []string{name}, Permissions: map[string]string{"administration": "write", "metadata": "read"}}
}

// ScopeForOrg is the least a token needs to manage an organization's runners.
func ScopeForOrg() *TokenScope {
	return &TokenScope{Permissions: map[string]string{"organization_self_hosted_runners": "write"}}
}

// Scoped returns a source for an installation of the same App whose tokens
// are limited to scope.
func (s *AppTokenSource) Scoped(installationID int64, scope *TokenScope) *AppTokenSource {
	return &AppTokenSource{client: s.client, appID: s.appID, installationID: installationID, key: s.key, now: s.now, scope: scope}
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
		var body any
		if s.scope != nil {
			body = s.scope
		}
		lastErr = s.client.doWith(ctx, jwt, http.MethodPost, path, body, &out)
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

// App is the GitHub App a key belongs to.
type App struct {
	ID      int64  `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	Owner   struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"owner"`
}

// App fetches the App with its JWT: it proves the App ID and key match.
func (s *AppTokenSource) App(ctx context.Context) (*App, error) {
	jwt, err := s.JWT()
	if err != nil {
		return nil, err
	}
	var app App
	if err := s.client.doWith(ctx, jwt, http.MethodGet, "/app", nil, &app); err != nil {
		return nil, err
	}
	return &app, nil
}

// ErrNoDate means GitHub answered without a Date header (a proxy, perhaps).
var ErrNoDate = errors.New("no Date header in the response")

// ClockSkew returns how far this machine's clock is from GitHub's (local
// minus GitHub), from the Date header of an unauthenticated request. App
// JWTs are rejected when it is off by more than about a minute.
func (c *Client) ClockSkew(ctx context.Context) (time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "ghsr")
	before := time.Now()
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	after := time.Now()
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return 0, ErrNoDate
	}
	// The header has one-second resolution; compare with the midpoint.
	local := before.Add(after.Sub(before) / 2)
	return local.Sub(date.Add(500 * time.Millisecond)).Round(time.Second), nil
}
