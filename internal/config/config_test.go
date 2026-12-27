package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const valid = `
auth:
  github_app: {app_id: 1, installation_id: 2, private_key_file: key.pem}
runners:
  - name: ui
    repository: octo/ui
    labels: [myfood]
  - name: org
    organization: octo
    count: 3
    labels: [org]
`

func TestParseDefaults(t *testing.T) {
	c, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if c.APIURL != DefaultAPIURL || c.Image.Name != DefaultImageName || c.Image.AutoUpdate != "daily" || c.Image.MinAgeDuration() != 72*time.Hour {
		t.Errorf("defaults not applied: %+v", c)
	}
	if !c.Network.FirewallEnabled() {
		t.Error("firewall should default on")
	}
	if c.UsesDind() {
		t.Error("docker should default off")
	}
	ui, org := c.Runners[0], c.Runners[1]
	if ui.Count != 1 || ui.Resources.CPUs != "2" || ui.Resources.Memory != "4g" || ui.Resources.PidsLimit != DefaultPidsLimit || ui.Resources.MaxJob() != 6*time.Hour {
		t.Errorf("runner defaults: %+v", ui)
	}
	if ui.Scope() != "repos/octo/ui" || org.Scope() != "orgs/octo" {
		t.Errorf("scopes: %s %s", ui.Scope(), org.Scope())
	}
	if org.RunnerGroup != "Default" || ui.RunnerGroup != "" {
		t.Errorf("runner group: %q %q", org.RunnerGroup, ui.RunnerGroup)
	}
}

func TestPinnedVersionTurnsOffAutoUpdate(t *testing.T) {
	c, err := Parse([]byte(valid + "image: {runner_version: v2.339.1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Image.AutoUpdate != "off" || c.Image.RunnerVersion != "2.339.1" {
		t.Errorf("got %+v", c.Image)
	}
}

func TestParseErrors(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown key":   {valid + "bogus: 1\n", "bogus"},
		"no auth":       {"runners: [{name: a, repository: o/r, labels: [l]}]", "auth: set github_app"},
		"both auths":    {"auth: {github_app: {app_id: 1, installation_id: 1, private_key_file: k}, token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "not both"},
		"token both":    {"auth: {token: {env: X, file: f}}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "exactly one"},
		"no runners":    {"auth: {token: {env: X}}", "at least one runner"},
		"bad repo":      {"auth: {token: {env: X}}\nrunners: [{name: a, repository: nope, labels: [l]}]", "owner/name"},
		"repo and org":  {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, organization: o, labels: [l]}]", "not both"},
		"group on repo": {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, runner_group: g, labels: [l]}]", "runner_group only"},
		"dup names":     {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l]}, {name: a, repository: o/s, labels: [l]}]", "duplicate"},
		"bad name":      {"auth: {token: {env: X}}\nrunners: [{name: A B, repository: o/r, labels: [l]}]", "name must be"},
		"bad label":     {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: ['a b']}]", "label"},
		"count":         {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, count: 99, labels: [l]}]", "count"},
		"http api":      {"api_url: http://x\nauth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "https"},
		"no install id": {"auth: {github_app: {app_id: 1, private_key_file: k}}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "installation_id"},
		"bad update":    {"auth: {token: {env: X}}\nimage: {auto_update: hourly}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "auto_update"},
		"bad dns":       {"auth: {token: {env: X}}\nnetwork: {allow_dns: [dns.local]}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "IPv4"},
		"no own label":  {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [self-hosted, linux]}]", "label of your own"},
		"dot repo":      {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/.., labels: [l]}]", "owner/name"},
		"image name":    {"auth: {token: {env: X}}\nimage: {name: ubuntu}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "image.name"},
		"hub image":     {"auth: {token: {env: X}}\nimage: {name: docker.io/ghsr/runner}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "image.name"},
		"dash image":    {"auth: {token: {env: X}}\nimage: {name: -x/y}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "image.name"},
		"min age":       {"auth: {token: {env: X}}\nimage: {min_age: 3d}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "min_age"},
		"pin + update":  {"auth: {token: {env: X}}\nimage: {runner_version: 2.339.0, auto_update: daily}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "pins the version"},
		"max job":       {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l], resources: {max_job_duration: 5s}}]", "max_job_duration"},
		"disk":          {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l], resources: {disk: big}}]", "disk"},
		"block":         {"auth: {token: {env: X}}\nnetwork: {block: [10.0.0.1]}\nrunners: [{name: a, repository: o/r, labels: [l]}]", "CIDR"},
		"docker":        {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l], docker: socket}]", "off or dind"},
		"docker public": {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l], docker: dind, allow_public: true}]", "allow_public"},
		"docker disk":   {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l], docker: dind, resources: {disk: 20g}}]", "can't be enforced"},
		"bad memory":    {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l], resources: {memory: lots}}]", "memory"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestPerRunnerInstallationID(t *testing.T) {
	_, err := Parse([]byte("auth: {github_app: {app_id: 1, private_key_file: k}}\nrunners: [{name: a, repository: o/r, installation_id: 5, labels: [l]}]"))
	if err != nil {
		t.Fatal(err)
	}
}

func TestConfigFilePermissions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	os.WriteFile(p, []byte("auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: [l]}]\n"), 0o600)
	if _, err := Load(p); err != nil && !strings.Contains(err.Error(), "not owned by root") {
		t.Fatal(err)
	}
	os.Chmod(p, 0o666)
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "writable by other users") {
		t.Errorf("world-writable config accepted: %v", err)
	}
}

func TestPath(t *testing.T) {
	c := &Config{Dir: "/etc/ghsr"}
	if got := c.Path("key.pem"); got != "/etc/ghsr/key.pem" {
		t.Error(got)
	}
	if got := c.Path("/abs/key.pem"); got != "/abs/key.pem" {
		t.Error(got)
	}
	if got := c.Path(""); got != "" {
		t.Error(got)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	c, err := Load("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Runners) != 2 || c.Runners[1].Scope() != "orgs/octo-org" {
		t.Errorf("runners %+v", c.Runners)
	}
}

func TestSecrets(t *testing.T) {
	const runners = "\nrunners: [{name: a, repository: o/r, labels: [x]}]\n"
	c, err := Parse([]byte("auth: {github_app: {app_id: 1, installation_id: 2, private_key_secret: systemd-creds:ghsr-app-key}}" + runners))
	if err != nil {
		t.Fatal(err)
	}
	if s := c.Secrets(); len(s) != 1 || s[0].String() != "systemd-creds:ghsr-app-key" {
		t.Errorf("secrets %v", s)
	}
	c, err = Parse([]byte("auth: {token: {secret: keychain:ghsr-token}}" + runners))
	if err != nil || len(c.Secrets()) != 1 {
		t.Fatalf("%v %v", c, err)
	}
	for _, bad := range []string{
		"auth: {github_app: {app_id: 1, installation_id: 2}}",
		"auth: {github_app: {app_id: 1, installation_id: 2, private_key_file: k, private_key_secret: keychain:k}}",
		"auth: {github_app: {app_id: 1, installation_id: 2, private_key_secret: vault:k}}",
		"auth: {token: {file: t, secret: keychain:t}}",
		"auth: {token: {secret: 'keychain:a b'}}",
	} {
		if _, err := Parse([]byte(bad + runners)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestEffectiveRoundTrips(t *testing.T) {
	for name, in := range map[string]string{
		"defaults": "auth: {token: {env: T}}\nrunners: [{name: a, repository: o/r, labels: [x]}]",
		"everything set": `
auth: {github_app: {app_id: 1, private_key_secret: "keychain:k"}}
image: {runner_version: v2.339.0, extra: ./x.Dockerfile, min_age: 0s}
network: {firewall: false, allow_dns: [10.0.0.1], block: [203.0.113.0/24]}
runners: [{name: a, organization: o, runner_group: "123", installation_id: 5, count: 3, labels: ["1.0", x], allow_public: true, resources: {disk: 20g, cpus: "0.5"}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			c, err := Parse([]byte(in))
			if err != nil {
				t.Fatal(err)
			}
			out, err := c.Effective()
			if err != nil {
				t.Fatal(err)
			}
			again, err := Parse(out)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			firewall := c.Network.FirewallEnabled()
			c.Network.Firewall = &firewall
			if !reflect.DeepEqual(c, again) {
				t.Errorf("got %+v\nwant %+v\n%s", again, c, out)
			}
		})
	}
}

func TestAPIURLWithPassword(t *testing.T) {
	for _, u := range []string{"https://user:s3cret@ghe.example/api/v3", "https://user:s3cret@ghe.example:x/"} {
		_, err := Parse([]byte("api_url: " + u + "\nauth: {token: {env: T}}\nrunners: [{name: a, repository: o/r, labels: [x]}]"))
		if err == nil || !strings.Contains(err.Error(), "api_url") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v", u, err)
		}
	}
}
