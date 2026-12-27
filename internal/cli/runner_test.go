package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
)

// poolGitHub is an App installed on you (1) and other (2). It can manage
// every repository but you/hidden, and you/open is public.
func poolGitHub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch p := r.URL.Path; {
	case p == "/app/installations":
		fmt.Fprint(w, `[{"id":1,"account":{"login":"You"},"html_url":"https://github.example/settings/installations/1",
				"permissions":{"administration":"write","metadata":"read"}},
			{"id":2,"account":{"login":"other"},"html_url":"https://github.example/settings/installations/2"}]`)
	case p == "/app":
		fmt.Fprint(w, `{"id":42,"slug":"my-ghsr","name":"My ghsr","owner":{"login":"you","type":"User"}}`)
	case strings.HasSuffix(p, "/access_tokens"):
		fmt.Fprintf(w, `{"token":"t","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
	case strings.HasPrefix(p, "/repos/you/hidden"):
		http.Error(w, `{"message":"Not Found"}`, 404)
	case strings.HasSuffix(p, "/actions/runners"):
		fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
	case strings.HasSuffix(p, "/actions/runner-groups"):
		fmt.Fprint(w, `{"total_count":1,"runner_groups":[{"id":3,"name":"ghsr","allows_public_repositories":false}]}`)
	default:
		fmt.Fprintf(w, `{"private":%t}`, p != "/repos/you/open")
	}
}

// poolEnv writes a config using that App and returns its path and a
// function running ghsr on it.
func poolEnv(t *testing.T) (string, func(...string) (string, error)) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	srv := httptest.NewTLSServer(http.HandlerFunc(poolGitHub))
	t.Cleanup(srv.Close)
	old := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "app.pem"), []byte(newKeyPEM(t)), 0o600)
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("# Mine.\napi_url: "+srv.URL+`
auth:
  github_app: {app_id: 42, installation_id: 1, private_key_file: app.pem}
runners:
  - name: app   # the first
    repository: you/app
    labels: [app]
`), 0o600)
	return cfg, func(args ...string) (string, error) {
		var out bytes.Buffer
		err := runApp(&app{out: &out, errOut: &out}, append([]string{"-c", cfg, "runner"}, args...)...)
		return out.String(), err
	}
}

func TestRunnerAddListRemove(t *testing.T) {
	cfg, ghsr := poolEnv(t)
	original, _ := os.ReadFile(cfg)
	for _, args := range [][]string{
		{"add", "--repo", "you/API", "--labels", "api, fast", "--count", "3"},
		{"add", "--org", "other", "--runner-group", "ghsr"},
	} {
		if out, err := ghsr(args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Runners) != 3 {
		t.Fatalf("runners %+v", c.Runners)
	}
	api, org := c.Runners[1], c.Runners[2]
	if api.Name != "api" || api.Repository != "you/API" || strings.Join(api.Labels, ",") != "api,fast" || api.Count != 3 || api.InstallationID != 0 {
		t.Errorf("api %+v", api)
	}
	if org.Name != "other" || org.Organization != "other" || org.RunnerGroup != "ghsr" || org.InstallationID != 2 {
		t.Errorf("another account needs its own installation: %+v", org)
	}
	if data, _ := os.ReadFile(cfg); !bytes.HasPrefix(data, original) {
		t.Errorf("existing text changed:\n%s", data)
	}
	if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}

	out, err := ghsr("list")
	if err != nil || !strings.Contains(out, "you/API") || !strings.Contains(out, "api,fast") || !strings.Contains(out, "ghsr") {
		t.Errorf("list: %v\n%s", err, out)
	}
	for _, name := range []string{"api", "other"} {
		out, err := ghsr("remove", name)
		if err != nil || !strings.Contains(out, "- name: "+name) {
			t.Errorf("remove %s: %v\n%s", name, err, out)
		}
	}
	if data, _ := os.ReadFile(cfg); !bytes.Equal(data, original) {
		t.Errorf("after removing both:\n%s", data)
	}
}

func TestRunnerRefusals(t *testing.T) {
	cfg, ghsr := poolEnv(t)
	original, _ := os.ReadFile(cfg)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"nothing to serve":  {[]string{"add"}, "--repo"},
		"both":              {[]string{"add", "--repo", "a/b", "--org", "c"}, "--repo"},
		"bad repo":          {[]string{"add", "--repo", "api"}, "owner/name"},
		"group for a repo":  {[]string{"add", "--repo", "you/api", "--runner-group", "g"}, "--org"},
		"zero count":        {[]string{"add", "--repo", "you/api", "--count", "0"}, "--count"},
		"name taken":        {[]string{"add", "--repo", "other/app"}, "pass --name"},
		"bad label":         {[]string{"add", "--repo", "you/api", "--labels", "a b"}, "label"},
		"no access":         {[]string{"add", "--repo", "you/hidden"}, "https://github.example/settings/installations/1"},
		"no access, by id":  {[]string{"add", "--repo", "you/hidden", "--installation-id", "2"}, "https://github.example/settings/installations/2"},
		"not installed":     {[]string{"add", "--repo", "stranger/api"}, "/apps/my-ghsr/installations/new"},
		"no permission":     {[]string{"add", "--org", "you"}, "/settings/apps/my-ghsr/permissions"},
		"public":            {[]string{"add", "--repo", "you/open"}, "is public"},
		"unknown group":     {[]string{"add", "--org", "other"}, "Default"},
		"remove unknown":    {[]string{"remove", "nope"}, "it has: app"},
		"remove the only 1": {[]string{"remove", "app"}, "only runner"},
	} {
		out, err := ghsr(tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q\n%s", name, err, tc.want, out)
		}
		if err != nil && strings.Contains(err.Error(), "--no-check") {
			t.Errorf("%s: suggests adding a pool that can't work: %v", name, err)
		}
		if name == "public" && err != nil && strings.Contains(err.Error(), "installations") {
			t.Errorf("a public repository isn't an access problem: %v", err)
		}
	}
	if data, _ := os.ReadFile(cfg); !bytes.Equal(data, original) {
		t.Errorf("a refused command changed the config:\n%s", data)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(cfg), ".config-*")); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

func TestRunnerAddNoCheck(t *testing.T) {
	cfg, ghsr := poolEnv(t)
	os.Remove(filepath.Join(filepath.Dir(cfg), "app.pem")) // unreadable credential
	if _, err := ghsr("add", "--repo", "other/api"); err == nil || !strings.Contains(err.Error(), "--no-check") {
		t.Errorf("without a credential: %v", err)
	}
	if out, err := ghsr("add", "--repo", "third/x", "--no-check"); err != nil || !strings.Contains(out, "needs its own installation_id") {
		t.Errorf("another account: %v\n%s", err, out)
	}
	if _, err := ghsr("remove", "x"); err != nil {
		t.Fatal(err)
	}
	out, err := ghsr("add", "--repo", "other/api", "--installation-id", "2", "--no-check")
	if err != nil || !strings.Contains(out, "ghsr config check") {
		t.Fatalf("%v\n%s", err, out)
	}
	if c, _ := config.Load(cfg); c.Runners[1].InstallationID != 2 {
		t.Errorf("runner %+v", c.Runners[1])
	}
	out, err = ghsr("add", "--repo", "Other/web", "--no-check")
	if err != nil || strings.Contains(out, "warning") {
		t.Fatalf("%v\n%s", err, out)
	}
	if c, _ := config.Load(cfg); c.Runners[2].InstallationID != 2 {
		t.Errorf("same account, different installation: %+v", c.Runners[2])
	}
}

func TestReplaceConfigKeepsConcurrentEdit(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(cfg, []byte("edited"), 0o600)
	if err := replaceConfig(cfg, []byte("read earlier"), []byte("new")); err == nil {
		t.Error("overwrote someone else's edit")
	}
	if data, _ := os.ReadFile(cfg); string(data) != "edited" {
		t.Errorf("config: %s", data)
	}
}

// A pool removed from the config is still served until the restart, so its
// running job must still hold the restart back.
func TestRestartGuardsRemovedPool(t *testing.T) {
	e := newTestEnv(t)
	e.host.sleep = func(time.Duration) {}
	os.WriteFile(e.cfg, []byte("auth: {token: {file: token}}\napi_url: https://127.0.0.1:1\nrunners:\n  - {name: app, repository: o/r, labels: [x]}\n  - {name: busy, repository: o/busy, labels: [y]}\n"), 0o600)
	docker := filepath.Join(e.dir, "docker")
	fake := func(process string) {
		os.WriteFile(docker, []byte(`#!/bin/sh
case "$1" in
ps) echo abc ;;
inspect) echo '{"Name":"/ghsr-busy-1","State":{"Status":"running"},"Config":{"Labels":{"dev.ghsr.owner":"`+owner(e.cfg)+`","dev.ghsr.role":"job","dev.ghsr.runner":"busy","dev.ghsr.scope":"repos/o/busy"}}}' ;;
top) echo "`+process+`" ;;
esac
`), 0o755)
	}
	fake("/home/runner/bin/Runner.Worker spawnclient 1 2")
	t.Setenv("GHSR_DOCKER", docker)
	if err := e.run(t, "-c", e.cfg, "service", "install"); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	e.rec.active = true
	if err := e.run(t, "-c", e.cfg, "runner", "remove", "busy"); err != nil || !strings.Contains(e.out.String(), "ghsr service restart") {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if err := e.run(t, "service", "restart"); err == nil || !strings.Contains(err.Error(), "1 job(s) are running") {
		t.Errorf("restart with a busy removed pool: %v\n%s", err, e.out)
	}
	fake("/home/runner/bin/Runner.Listener run")
	if err := e.run(t, "service", "restart"); err != nil {
		t.Errorf("restart with an idle removed pool: %v", err)
	}
}
