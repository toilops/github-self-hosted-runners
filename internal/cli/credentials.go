package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
)

// secretTimeout bounds one read from the keychain or systemd-creds.
const secretTimeout = 30 * time.Second

func (a *app) secretStore() *secret.Store {
	if a.secrets == nil {
		a.secrets = &secret.Store{}
	}
	return a.secrets
}

func (a *app) readSecret(ref string) ([]byte, error) {
	r, err := secret.Parse(ref)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), secretTimeout)
	defer cancel()
	return a.secretStore().Read(ctx, r)
}

// appKey returns the GitHub App private key and a description of where it
// came from.
func (a *app) appKey(c *config.Config) ([]byte, string, error) {
	app := c.Auth.GitHubApp
	if app.PrivateKeySecret != "" {
		key, err := a.readSecret(app.PrivateKeySecret)
		return key, app.PrivateKeySecret, err
	}
	keyPath := c.Path(app.PrivateKeyFile)
	if err := github.CheckPrivateFile(keyPath); err != nil {
		return nil, "", err
	}
	key, err := os.ReadFile(keyPath)
	return key, keyPath, err
}

// token returns the personal access token and where it came from.
func (a *app) token(c *config.Config) (github.StaticToken, string, error) {
	t := c.Auth.Token
	switch {
	case t.Env != "":
		tok := github.StaticToken(os.Getenv(t.Env))
		if tok == "" {
			return "", "", fmt.Errorf("auth.token.env: $%s is empty", t.Env)
		}
		return tok, "$" + t.Env, nil
	case t.Secret != "":
		data, err := a.readSecret(t.Secret)
		if err != nil {
			return "", "", err
		}
		tok := strings.TrimSpace(string(data))
		if tok == "" {
			return "", "", fmt.Errorf("auth.token.secret: %s is empty", t.Secret)
		}
		return github.StaticToken(tok), t.Secret, nil
	default:
		tok, err := github.ReadTokenFile(c.Path(t.File))
		return tok, c.Path(t.File), err
	}
}
