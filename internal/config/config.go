// Package config loads and validates ghsr's YAML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/secret"
	"go.yaml.in/yaml/v3"
)

// Defaults.
const (
	DefaultAPIURL = "https://api.github.com"
	// DefaultImageName is under localhost/ so it can never resolve to a
	// Docker Hub repository someone else controls.
	DefaultImageName  = "localhost/ghsr-runner"
	DefaultCPUs       = "2"
	DefaultMemory     = "4g"
	DefaultTmpSize    = "2g"
	DefaultPidsLimit  = 2048
	DefaultAutoUpdate = "daily"
	DefaultMinAge     = "72h"
	DefaultMaxJob     = "6h"
)

// Config is the whole configuration file.
type Config struct {
	// APIURL is the GitHub REST API base URL. Default https://api.github.com.
	APIURL  string   `yaml:"api_url"`
	Auth    Auth     `yaml:"auth"`
	Image   Image    `yaml:"image"`
	Network Network  `yaml:"network"`
	Runners []Runner `yaml:"runners"`

	// Dir is the directory the file was loaded from; relative paths in the
	// file resolve against it.
	Dir string `yaml:"-"`
}

// Auth is how ghsr talks to GitHub. Exactly one of GitHubApp or Token.
type Auth struct {
	GitHubApp *AppAuth   `yaml:"github_app"`
	Token     *TokenAuth `yaml:"token"`
}

// AppAuth is a GitHub App with Administration (repo) or Self-hosted runners
// (org) read and write permission.
type AppAuth struct {
	AppID          int64 `yaml:"app_id"`
	InstallationID int64 `yaml:"installation_id"`
	// PrivateKeyFile is the App's .pem file (chmod 600).
	PrivateKeyFile string `yaml:"private_key_file"`
	// PrivateKeySecret is the key in an encrypted store instead:
	// systemd-creds:<name> (Linux) or keychain:<name> (macOS). See
	// `ghsr secret import`.
	PrivateKeySecret string `yaml:"private_key_secret"`
}

// TokenAuth is a personal access token, read from a file, an environment
// variable or an encrypted store.
type TokenAuth struct {
	File   string `yaml:"file"`
	Env    string `yaml:"env"`
	Secret string `yaml:"secret"`
}

// Secrets lists the encrypted secrets the config uses.
func (c *Config) Secrets() []secret.Ref {
	var refs []secret.Ref
	for _, s := range []string{c.appSecret(), c.tokenSecret()} {
		if r, err := secret.Parse(s); err == nil {
			refs = append(refs, r)
		}
	}
	return refs
}

func (c *Config) appSecret() string {
	if c.Auth.GitHubApp == nil {
		return ""
	}
	return c.Auth.GitHubApp.PrivateKeySecret
}

func (c *Config) tokenSecret() string {
	if c.Auth.Token == nil {
		return ""
	}
	return c.Auth.Token.Secret
}

// Image controls the runner image ghsr builds locally.
type Image struct {
	// Name is the local image repository. Default localhost/ghsr-runner.
	Name string `yaml:"name"`
	// AutoUpdate is off, daily or weekly: how often `ghsr up` checks for a
	// new actions/runner release and rebuilds. Default daily.
	AutoUpdate string `yaml:"auto_update"`
	// MinAge is how long a runner release must have been published before
	// auto-update adopts it (a Go duration, e.g. 72h). Default 72h.
	MinAge string `yaml:"min_age"`
	// RunnerVersion pins the actions/runner version (e.g. 2.339.0) and turns
	// off automatic updates.
	RunnerVersion string `yaml:"runner_version"`
	// Extra is an optional Dockerfile built on top of the ghsr base image.
	// It must start with `ARG GHSR_BASE` and `FROM ${GHSR_BASE}`. Its
	// directory is the build context.
	Extra string `yaml:"extra"`
}

// Network controls job egress.
type Network struct {
	// Firewall blocks job containers from private ranges, link-local
	// (cloud metadata), the host and IPv6. Default true. When it can't be
	// enforced, ghsr refuses to start rather than run without it.
	Firewall *bool `yaml:"firewall"`
	// AllowDNS lists LAN DNS resolvers jobs may reach on port 53.
	AllowDNS []string `yaml:"allow_dns"`
	// Block adds IPv4 ranges (CIDR) jobs may not reach, e.g. corporate
	// networks on public addresses.
	Block []string `yaml:"block"`
}

// FirewallEnabled reports whether the egress firewall is on.
func (n Network) FirewallEnabled() bool { return n.Firewall == nil || *n.Firewall }

// Runner is one pool of identical runners for a repository or organization.
type Runner struct {
	Name         string `yaml:"name"`
	Repository   string `yaml:"repository"`
	Organization string `yaml:"organization"`
	// RunnerGroup is an organization runner group name. Default "Default".
	RunnerGroup string   `yaml:"runner_group"`
	Labels      []string `yaml:"labels"`
	// Count is how many runners to keep waiting for jobs. Default 1.
	Count int `yaml:"count"`
	// InstallationID overrides auth.github_app.installation_id, for when
	// the App is installed on more than one account.
	InstallationID int64     `yaml:"installation_id"`
	Resources      Resources `yaml:"resources"`
	// AllowPublic lets a runner serve a public repository. Anyone who can
	// open a pull request could then run code on this machine.
	AllowPublic bool `yaml:"allow_public"`
	// Docker is off (default) or dind: give each job its own rootless
	// Docker daemon. For trusted repositories only; see docs/security.md.
	Docker string `yaml:"docker"`
}

// DockerDind reports whether jobs get a Docker daemon of their own.
func (r Runner) DockerDind() bool { return r.Docker == "dind" }

// UsesDind reports whether any runner pool has docker: dind.
func (c *Config) UsesDind() bool {
	for _, r := range c.Runners {
		if r.DockerDind() {
			return true
		}
	}
	return false
}

// Resources are per-container limits.
type Resources struct {
	CPUs      string `yaml:"cpus"`
	Memory    string `yaml:"memory"`
	TmpSize   string `yaml:"tmp_size"`
	PidsLimit int    `yaml:"pids_limit"`
	// MaxJobDuration stops a container after this long (Go duration).
	// Default 6h.
	MaxJobDuration string `yaml:"max_job_duration"`
	// Disk caps the container's writable layer (docker --storage-opt
	// size=). Only some storage drivers support it; empty means no cap.
	Disk string `yaml:"disk"`
}

// MaxJob returns MaxJobDuration parsed (validated by Validate).
func (r Resources) MaxJob() time.Duration {
	d, _ := time.ParseDuration(r.MaxJobDuration)
	return d
}

// MinAgeDuration returns MinAge parsed (validated by Validate).
func (i Image) MinAgeDuration() time.Duration {
	d, _ := time.ParseDuration(i.MinAge)
	return d
}

// Scope is where a runner registers: "repos/owner/name" or "orgs/name".
func (r Runner) Scope() string {
	if r.Organization != "" {
		return "orgs/" + r.Organization
	}
	return "repos/" + r.Repository
}

// PermissionHint says which permission the credential needs for a runner.
func (r Runner) PermissionHint() string {
	if r.Organization != "" {
		return fmt.Sprintf(" (the credential needs organization permission \"Self-hosted runners: read and write\" on %s)", r.Organization)
	}
	return fmt.Sprintf(" (the credential needs repository permission \"Administration: read and write\" on %s)", r.Repository)
}

// DefaultPath is $GHSR_CONFIG, or $XDG_CONFIG_HOME/ghsr/config.yaml, or
// ~/.config/ghsr/config.yaml (on macOS too, to match other CLIs).
func DefaultPath() string {
	if p := os.Getenv("GHSR_CONFIG"); p != "" {
		return p
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "ghsr", "config.yaml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return SystemPath
	}
	p := filepath.Join(home, ".config", "ghsr", "config.yaml")
	// root (sudo, a system service) uses /etc/ghsr unless root has its own.
	if os.Geteuid() == 0 {
		if _, err := os.Stat(p); err != nil {
			return SystemPath
		}
	}
	return p
}

// SystemPath is the config file for a system-wide install.
const SystemPath = "/etc/ghsr/config.yaml"

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	if err := checkConfigFile(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	c.Dir = filepath.Dir(abs)
	return c, nil
}

// Parse decodes, defaults and validates config bytes. Unknown keys are
// errors, so a typo doesn't silently fall back to a default.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if c.Image.RunnerVersion != "" && c.Image.AutoUpdate != "" && c.Image.AutoUpdate != "off" {
		return nil, errors.New("image.runner_version pins the version; remove image.auto_update or set it to off")
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.APIURL == "" {
		c.APIURL = DefaultAPIURL
	}
	c.APIURL = strings.TrimRight(c.APIURL, "/")
	if c.Image.Name == "" {
		c.Image.Name = DefaultImageName
	}
	if c.Image.AutoUpdate == "" {
		c.Image.AutoUpdate = DefaultAutoUpdate
	}
	if c.Image.RunnerVersion != "" {
		c.Image.AutoUpdate = "off"
		c.Image.RunnerVersion = strings.TrimPrefix(c.Image.RunnerVersion, "v")
	}
	if c.Image.MinAge == "" {
		c.Image.MinAge = DefaultMinAge
	}
	for i := range c.Runners {
		r := &c.Runners[i]
		if r.Count == 0 {
			r.Count = 1
		}
		if r.Organization != "" && r.RunnerGroup == "" {
			r.RunnerGroup = "Default"
		}
		if r.Resources.CPUs == "" {
			r.Resources.CPUs = DefaultCPUs
		}
		if r.Resources.Memory == "" {
			r.Resources.Memory = DefaultMemory
		}
		if r.Resources.TmpSize == "" {
			r.Resources.TmpSize = DefaultTmpSize
		}
		if r.Resources.PidsLimit == 0 {
			r.Resources.PidsLimit = DefaultPidsLimit
		}
		if r.Resources.MaxJobDuration == "" {
			r.Resources.MaxJobDuration = DefaultMaxJob
		}
	}
}

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,39}$`)
	ownerRE   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	repoRE    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9_.-]{1,100}$`)
	imageRE   = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*$`)
	labelRE   = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,100}$`)
	versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	sizeRE    = regexp.MustCompile(`^\d+[bkmgBKMG]?$`)
	cpusRE    = regexp.MustCompile(`^\d+(\.\d+)?$`)
)

// Validate checks the whole config and reports every problem at once.
func (c *Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if !strings.HasPrefix(c.APIURL, "https://") {
		bad("api_url must be an https:// URL")
	} else if u, err := url.Parse(c.APIURL); err != nil || u.User != nil {
		// Without the URL, or a parse error, which would show the password.
		bad("api_url must be a plain URL without a user name or password")
	}

	switch a := c.Auth; {
	case a.GitHubApp != nil && a.Token != nil:
		bad("auth: set github_app or token, not both")
	case a.GitHubApp != nil:
		if a.GitHubApp.AppID <= 0 {
			bad("auth.github_app.app_id is required")
		}
		if (a.GitHubApp.PrivateKeyFile == "") == (a.GitHubApp.PrivateKeySecret == "") {
			bad("auth.github_app: set private_key_file or private_key_secret")
		} else if a.GitHubApp.PrivateKeySecret != "" {
			if _, err := secret.Parse(a.GitHubApp.PrivateKeySecret); err != nil {
				bad("auth.github_app.private_key_secret: %v", err)
			}
		}
	case a.Token != nil:
		n := 0
		for _, v := range []string{a.Token.File, a.Token.Env, a.Token.Secret} {
			if v != "" {
				n++
			}
		}
		if n != 1 {
			bad("auth.token: set exactly one of file, env or secret")
		} else if a.Token.Secret != "" {
			if _, err := secret.Parse(a.Token.Secret); err != nil {
				bad("auth.token.secret: %v", err)
			}
		}
	default:
		bad("auth: set github_app (recommended) or token")
	}

	switch c.Image.AutoUpdate {
	case "off", "daily", "weekly":
	default:
		bad("image.auto_update must be off, daily or weekly")
	}
	if v := c.Image.RunnerVersion; v != "" && !versionRE.MatchString(strings.TrimPrefix(v, "v")) {
		bad("image.runner_version must look like 2.339.0")
	}
	if !imageRE.MatchString(c.Image.Name) || strings.HasPrefix(c.Image.Name, "docker.io/") || !strings.Contains(c.Image.Name, "/") {
		bad("image.name must be a local repository name such as localhost/ghsr-runner")
	}
	if d, err := time.ParseDuration(c.Image.MinAge); err != nil || d < 0 {
		bad("image.min_age must be a duration such as 72h")
	}

	for _, d := range c.Network.AllowDNS {
		if a, err := netip.ParseAddr(d); err != nil || !a.Is4() {
			bad("network.allow_dns: %q is not an IPv4 address", d)
		}
	}
	for _, b := range c.Network.Block {
		if p, err := netip.ParsePrefix(b); err != nil || !p.Addr().Is4() {
			bad("network.block: %q is not an IPv4 CIDR", b)
		}
	}

	if len(c.Runners) == 0 {
		bad("runners: add at least one runner")
	}
	seen := map[string]bool{}
	for i, r := range c.Runners {
		where := fmt.Sprintf("runners[%d]", i)
		if r.Name != "" {
			where = fmt.Sprintf("runner %q", r.Name)
		}
		if !nameRE.MatchString(r.Name) {
			bad("%s: name must be lower case letters, digits, '-', '_' or '.' (max 40)", where)
		}
		if seen[r.Name] {
			bad("%s: duplicate name", where)
		}
		seen[r.Name] = true
		switch {
		case r.Repository != "" && r.Organization != "":
			bad("%s: set repository or organization, not both", where)
		case r.Repository != "":
			if name := r.Repository[strings.Index(r.Repository, "/")+1:]; !repoRE.MatchString(r.Repository) || name == "." || name == ".." {
				bad("%s: repository must look like owner/name", where)
			}
			if r.RunnerGroup != "" {
				bad("%s: runner_group only applies to organization runners", where)
			}
		case r.Organization != "":
			if !ownerRE.MatchString(r.Organization) {
				bad("%s: organization is not a valid GitHub name", where)
			}
		default:
			bad("%s: set repository or organization", where)
		}
		custom := 0
		for _, l := range r.Labels {
			if !labelRE.MatchString(l) {
				bad("%s: label %q has characters GitHub doesn't allow", where, l)
			}
			switch strings.ToLower(l) {
			case "self-hosted", "linux", "x64", "arm64":
			default:
				custom++
			}
		}
		if custom == 0 {
			bad("%s: add at least one label of your own (e.g. labels: [%s]), so only workflows that ask for these runners get them", where, r.Name)
		}
		if r.Count < 1 || r.Count > 32 {
			bad("%s: count must be between 1 and 32", where)
		}
		if r.InstallationID != 0 && c.Auth.GitHubApp == nil {
			bad("%s: installation_id needs auth.github_app", where)
		}
		if c.Auth.GitHubApp != nil && c.Auth.GitHubApp.InstallationID == 0 && r.InstallationID == 0 {
			bad("%s: set auth.github_app.installation_id or the runner's installation_id", where)
		}
		if !cpusRE.MatchString(r.Resources.CPUs) {
			bad("%s: resources.cpus must be a number", where)
		}
		if !sizeRE.MatchString(r.Resources.Memory) || !sizeRE.MatchString(r.Resources.TmpSize) {
			bad("%s: resources.memory and tmp_size must look like 4g or 512m", where)
		}
		if r.Resources.PidsLimit < 64 {
			bad("%s: resources.pids_limit must be at least 64", where)
		}
		if d, err := time.ParseDuration(r.Resources.MaxJobDuration); err != nil || d < time.Minute {
			bad("%s: resources.max_job_duration must be a duration of at least 1m, such as 6h", where)
		}
		if r.Resources.Disk != "" && !sizeRE.MatchString(r.Resources.Disk) {
			bad("%s: resources.disk must look like 20g", where)
		}
		switch r.Docker {
		case "", "off":
		case "dind":
			if r.AllowPublic {
				bad("%s: docker: dind can't be combined with allow_public: it weakens the sandbox, so it is only for repositories you trust", where)
			}
			if r.Resources.Disk != "" {
				bad("%s: resources.disk can't be enforced with docker: dind (images and the workspace are in volumes); remove one of them", where)
			}
		default:
			bad("%s: docker must be off or dind", where)
		}
	}
	return errors.Join(errs...)
}

// Path resolves a path from the config file against its directory.
func (c *Config) Path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return filepath.Join(c.Dir, p)
}

// Effective renders the config as YAML with its defaults filled in and
// unset settings left out, and paths made absolute, so the result means the
// same wherever it is saved.
// Credentials are never in the config itself, only where to find them.
func (c *Config) Effective() ([]byte, error) {
	e := *c
	firewall := c.Network.FirewallEnabled()
	e.Network.Firewall = &firewall
	if c.Dir != "" {
		if c.Auth.GitHubApp != nil {
			app := *c.Auth.GitHubApp
			app.PrivateKeyFile = c.Path(app.PrivateKeyFile)
			e.Auth.GitHubApp = &app
		}
		if c.Auth.Token != nil {
			tok := *c.Auth.Token
			tok.File = c.Path(tok.File)
			e.Auth.Token = &tok
		}
		e.Image.Extra = c.Path(c.Image.Extra)
	}
	var doc yaml.Node
	if err := doc.Encode(e); err != nil {
		return nil, err
	}
	dropUnset(&doc)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), enc.Close()
}

// dropUnset removes mapping entries that hold null, "", 0 or an empty
// collection. No setting uses those to mean anything but "not set".
func dropUnset(n *yaml.Node) {
	for _, c := range n.Content {
		dropUnset(c)
	}
	if n.Kind != yaml.MappingNode {
		return
	}
	kept := n.Content[:0]
	for i := 0; i+1 < len(n.Content); i += 2 {
		v := n.Content[i+1]
		unset := len(v.Content) == 0
		if v.Kind == yaml.ScalarNode {
			unset = v.Tag == "!!null" || v.Value == "" || v.Tag == "!!int" && v.Value == "0"
		}
		if !unset {
			kept = append(kept, n.Content[i], v)
		}
	}
	n.Content = kept
}
