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
	for name, args := range map[string][]string{
		"app repo":  {"--repo", "BondAnthony/myfood-ui", "--labels", "myfood, fast", "--app-id", "1", "--installation-id", "2", "--key", "app.pem"},
		"token org": {"--org", "toilops", "--count", "2", "--token-file", "token"},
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
			if name == "app repo" && (c.Runners[0].Name != "myfood-ui" || strings.Join(c.Runners[0].Labels, ",") != "myfood,fast") {
				t.Errorf("runner %+v", c.Runners[0])
			}
			if name == "token org" && (c.Runners[0].Scope() != "orgs/toilops" || c.Runners[0].Count != 2) {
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
	} {
		if _, err := run(t, append([]string{"config", "init", "-c", path}, args...)...); err == nil {
			t.Errorf("%v: want usage error", args)
		}
	}
}

func TestMissingConfigHint(t *testing.T) {
	_, err := run(t, "status", "-c", filepath.Join(t.TempDir(), "none.yaml"))
	if err == nil || !strings.Contains(err.Error(), "ghsr config init") {
		t.Errorf("err = %v", err)
	}
}
