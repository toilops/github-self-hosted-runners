package config

import (
	"strings"
	"testing"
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
`

func TestParseDefaults(t *testing.T) {
	c, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if c.APIURL != DefaultAPIURL || c.Image.Name != DefaultImageName || c.Image.AutoUpdate != "daily" {
		t.Errorf("defaults not applied: %+v", c)
	}
	if !c.Network.FirewallEnabled() {
		t.Error("firewall should default on")
	}
	ui, org := c.Runners[0], c.Runners[1]
	if ui.Count != 1 || ui.Resources.CPUs != "2" || ui.Resources.Memory != "4g" || ui.Resources.PidsLimit != DefaultPidsLimit {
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
		"no auth":       {"runners: [{name: a, repository: o/r}]", "auth: set github_app"},
		"both auths":    {"auth: {github_app: {app_id: 1, installation_id: 1, private_key_file: k}, token: {env: X}}\nrunners: [{name: a, repository: o/r}]", "not both"},
		"token both":    {"auth: {token: {env: X, file: f}}\nrunners: [{name: a, repository: o/r}]", "exactly one"},
		"no runners":    {"auth: {token: {env: X}}", "at least one runner"},
		"bad repo":      {"auth: {token: {env: X}}\nrunners: [{name: a, repository: nope}]", "owner/name"},
		"repo and org":  {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, organization: o}]", "not both"},
		"group on repo": {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, runner_group: g}]", "runner_group only"},
		"dup names":     {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r}, {name: a, repository: o/s}]", "duplicate"},
		"bad name":      {"auth: {token: {env: X}}\nrunners: [{name: A B, repository: o/r}]", "name must be"},
		"bad label":     {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, labels: ['a b']}]", "label"},
		"count":         {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, count: 99}]", "count"},
		"http api":      {"api_url: http://x\nauth: {token: {env: X}}\nrunners: [{name: a, repository: o/r}]", "https"},
		"no install id": {"auth: {github_app: {app_id: 1, private_key_file: k}}\nrunners: [{name: a, repository: o/r}]", "installation_id"},
		"bad update":    {"auth: {token: {env: X}}\nimage: {auto_update: hourly}\nrunners: [{name: a, repository: o/r}]", "auto_update"},
		"bad dns":       {"auth: {token: {env: X}}\nnetwork: {allow_dns: [dns.local]}\nrunners: [{name: a, repository: o/r}]", "IPv4"},
		"bad memory":    {"auth: {token: {env: X}}\nrunners: [{name: a, repository: o/r, resources: {memory: lots}}]", "memory"},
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
	_, err := Parse([]byte("auth: {github_app: {app_id: 1, private_key_file: k}}\nrunners: [{name: a, repository: o/r, installation_id: 5}]"))
	if err != nil {
		t.Fatal(err)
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
	if len(c.Runners) != 2 || c.Runners[1].Scope() != "orgs/toilops" {
		t.Errorf("runners %+v", c.Runners)
	}
}
