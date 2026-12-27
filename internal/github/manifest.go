package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Manifest is a GitHub App manifest: GitHub creates the App it describes
// once someone signed in to the owning account confirms it in the browser.
// https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest
type Manifest struct {
	Name               string            `json:"name,omitempty"`
	URL                string            `json:"url"`
	Description        string            `json:"description,omitempty"`
	HookAttributes     HookAttributes    `json:"hook_attributes"`
	RedirectURL        string            `json:"redirect_url"`
	SetupURL           string            `json:"setup_url,omitempty"`
	Public             bool              `json:"public"`
	DefaultPermissions map[string]string `json:"default_permissions"`
	DefaultEvents      []string          `json:"default_events"`
}

// HookAttributes is the App's webhook. ghsr needs none.
type HookAttributes struct {
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

// RunnerPermissions are the App permissions ghsr needs: only the ones its
// installation tokens are later narrowed to (ScopeForRepo, ScopeForOrg).
func RunnerPermissions(org bool) map[string]string {
	if org {
		return map[string]string{"organization_self_hosted_runners": "write", "metadata": "read"}
	}
	return map[string]string{"administration": "write", "metadata": "read"}
}

// WebURL is the github.com (or GitHub Enterprise Server) web address for
// an API base URL.
func WebURL(apiURL string) string {
	apiURL = strings.TrimRight(apiURL, "/")
	if apiURL == "https://api.github.com" {
		return "https://github.com"
	}
	return strings.TrimSuffix(apiURL, "/api/v3")
}

// ManifestPostURL is where the manifest is posted: the owner's "new GitHub
// App" page, a user's or an organization's.
func ManifestPostURL(webURL, org, state string) string {
	u := strings.TrimRight(webURL, "/") + "/settings/apps/new"
	if org != "" {
		u = strings.TrimRight(webURL, "/") + "/organizations/" + url.PathEscape(org) + "/settings/apps/new"
	}
	return u + "?state=" + url.QueryEscape(state)
}

// AppPermissionsURL is the page where the App's owner changes which
// permissions it asks for.
func AppPermissionsURL(webURL string, app *App) string {
	u := strings.TrimRight(webURL, "/")
	if app.Owner.Type == "Organization" {
		u += "/organizations/" + url.PathEscape(app.Owner.Login)
	}
	return u + "/settings/apps/" + url.PathEscape(app.Slug) + "/permissions"
}

// AppCredentials is a newly created App and its private key.
type AppCredentials struct {
	ID      int64  `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	Owner   struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"owner"`
	PEM string `json:"pem"`
}

// ConvertManifest exchanges the one-time code GitHub redirects to after the
// App is created for its ID and private key. The code is good for an hour
// and needs no credential. (The response also holds a client secret and a
// webhook secret, which ghsr has no use for and drops.)
func (c *Client) ConvertManifest(ctx context.Context, code string) (*AppCredentials, error) {
	var out AppCredentials
	if err := c.doWith(ctx, "", http.MethodPost, "/app-manifests/"+url.PathEscape(code)+"/conversions", nil, &out); err != nil {
		return nil, err
	}
	if out.ID == 0 || out.PEM == "" || out.Slug == "" {
		return nil, errors.New("GitHub's answer for the new App has no ID, slug or private key")
	}
	return &out, nil
}

// AccountType reports whether login is a "User" or an "Organization".
func (c *Client) AccountType(ctx context.Context, login string) (string, error) {
	var out struct {
		Type string `json:"type"`
	}
	if err := c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(login), nil, &out); err != nil {
		return "", err
	}
	if out.Type == "" {
		return "", fmt.Errorf("GitHub didn't say what kind of account %s is", login)
	}
	return out.Type, nil
}

// Installation is one installation of an App on an account.
type Installation struct {
	ID      int64 `json:"id"`
	Account struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"account"`
	RepositorySelection string `json:"repository_selection"`
	// HTMLURL is the installation's settings page: repository access and
	// permissions.
	HTMLURL string `json:"html_url"`
	// Permissions are the ones the account has accepted.
	Permissions map[string]string `json:"permissions"`
}

// Installations lists the App's installations (with its JWT).
func (s *AppTokenSource) Installations(ctx context.Context) ([]Installation, error) {
	jwt, err := s.JWT()
	if err != nil {
		return nil, err
	}
	var out []Installation
	for page := 1; ; page++ {
		var list []Installation
		if err := s.client.doWith(ctx, jwt, http.MethodGet, fmt.Sprintf("/app/installations?per_page=100&page=%d", page), nil, &list); err != nil {
			return nil, err
		}
		out = append(out, list...)
		if len(list) < 100 {
			return out, nil
		}
	}
}
