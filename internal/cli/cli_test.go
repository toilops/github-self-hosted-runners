package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/toilops/github-self-hosted-runners/internal/config"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	a := &app{out: &out, errOut: &out}
	cmd := a.root()
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func TestConfigInitWritesValidConfig(t *testing.T) {
	dir := t.TempDir()
	creds := filepath.Join(dir, "my creds: #1")
	os.MkdirAll(creds, 0o700)
	os.WriteFile(filepath.Join(creds, "app.pem"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(creds, "token"), []byte("x"), 0o600)
	t.Chdir(creds)
	for name, args := range map[string][]string{
		"app repo":  {"--repo", "octo/my-app", "--labels", "fast, gpu", "--app-id", "1", "--installation-id", "2", "--key", "app.pem"},
		"token org": {"--org", "octo", "--count", "2", "--token-file", "token"},
		"token env": {"--repo", "o/r", "--token-env", "GH_TOKEN"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".yaml")
			if _, err := run(t, append([]string{"config", "init", "-c", path}, args...)...); err != nil {
				t.Fatal(err)
			}
			c, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
				t.Errorf("mode %v", fi.Mode())
			}
			if name == "app repo" {
				if c.Runners[0].Name != "my-app" || strings.Join(c.Runners[0].Labels, ",") != "fast,gpu" {
					t.Errorf("runner %+v", c.Runners[0])
				}
				if want := filepath.Join(creds, "app.pem"); c.Auth.GitHubApp.PrivateKeyFile != want {
					t.Errorf("key path %q, want absolute %q", c.Auth.GitHubApp.PrivateKeyFile, want)
				}
			}
			if name == "token org" && (c.Runners[0].Scope() != "orgs/octo" || c.Runners[0].Count != 2 || strings.Join(c.Runners[0].Labels, ",") != "octo") {
				t.Errorf("runner %+v", c.Runners[0])
			}
			if _, err := run(t, append([]string{"config", "init", "-c", path}, args...)...); err == nil {
				t.Error("overwrote without --force")
			}
		})
	}
}

func TestConfigInitUsage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	for _, args := range [][]string{
		{"--token-env", "X"},
		{"--repo", "o/r"},
		{"--repo", "o/r", "--org", "o", "--token-env", "X"},
		{"--repo", "o/r", "--app-id", "1"},
		{"--repo", "o/r", "--token-env", "X", "--token-file", "f"},
		{"--repo", "o/r", "--token-file", "does-not-exist"},
	} {
		if _, err := run(t, append([]string{"config", "init", "-c", path}, args...)...); err == nil {
			t.Errorf("%v: want usage error", args)
		}
	}
}

func TestRunnerGroupFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yaml")
	if _, err := run(t, "config", "init", "-c", path, "--repo", "o/r", "--runner-group", "g", "--token-env", "X"); err == nil || !strings.Contains(err.Error(), "--org") {
		t.Errorf("--runner-group with --repo: %v", err)
	}
	for group, want := range map[string]string{"": "Default", "Build: fast #1": "Build: fast #1"} {
		if _, err := run(t, "config", "init", "-c", path, "--force", "--org", "octo", "--runner-group", group, "--token-env", "X"); err != nil {
			t.Fatal(err)
		}
		c, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Runners[0].RunnerGroup; got != want {
			t.Errorf("--runner-group %q wrote %q", group, got)
		}
	}
}

func TestVersionFlag(t *testing.T) {
	old := Version
	Version = "1.2.3"
	t.Cleanup(func() { Version = old })
	cmd, err := run(t, "version")
	if err != nil || !strings.HasPrefix(cmd, "ghsr 1.2.3 (") {
		t.Errorf("version: %q %v", cmd, err)
	}
	if flag, err := run(t, "--version"); err != nil || flag != cmd {
		t.Errorf("--version: %q %v, want %q", flag, err, cmd)
	}
}

func TestConfigShow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.yaml")
	os.WriteFile(filepath.Join(dir, "token"), []byte("s3cret"), 0o600)
	os.WriteFile(path, []byte("auth: {token: {file: token}}\nrunners: [{name: app, repository: o/r, labels: [x]}]\n"), 0o600)
	out, err := run(t, "config", "show", "-c", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{path, "file: " + filepath.Join(dir, "token"), "firewall: true", "auto_update: daily", "memory: 4g", "count: 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	for _, not := range []string{"s3cret", "github_app", "runner_group", "null", `""`} {
		if strings.Contains(out, not) {
			t.Errorf("%q in:\n%s", not, out)
		}
	}
}

func TestMissingConfigHint(t *testing.T) {
	_, err := run(t, "status", "-c", filepath.Join(t.TempDir(), "none.yaml"))
	if err == nil || !strings.Contains(err.Error(), "`ghsr init`") || !strings.Contains(err.Error(), "`ghsr config init`") {
		t.Errorf("err = %v", err)
	}
	if os.Geteuid() != 0 {
		// Beside a root service, ghsr init would set up a second App.
		old := systemConfig
		systemConfig = filepath.Join(t.TempDir(), "config.yaml")
		t.Cleanup(func() { systemConfig = old })
		if msg := missingConfig("/home/a/config.yaml", false).Error(); !strings.Contains(msg, "use sudo") {
			t.Errorf("beside a root setup: %s", msg)
		}
	}
	// Under sudo: both running as root and going back to your own config.
	msg := missingConfig("/etc/ghsr/config.yaml", true).Error()
	for _, want := range []string{"/etc/ghsr/config.yaml", "sudo ghsr init", "without sudo"} {
		if !strings.Contains(msg, want) {
			t.Errorf("sudo hint lacks %q:\n%s", want, msg)
		}
	}
}

func TestLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if os.Geteuid() == 0 {
		t.Skip("root locks live in /run/ghsr")
	}
	release, err := lock("abc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock("abc"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("second lock: %v", err)
	}
	if r2, err := lock("other"); err != nil {
		t.Errorf("different config: %v", err)
	} else {
		r2()
	}
	release()
	if r3, err := lock("abc"); err != nil {
		t.Errorf("after release: %v", err)
	} else {
		r3()
	}
}

func TestOwnerStable(t *testing.T) {
	first, again := owner("/etc/ghsr/config.yaml"), owner("/etc/ghsr/config.yaml")
	if first != again || owner("/a") == owner("/b") {
		t.Error("owner must be stable per config path and differ between configs")
	}
}
