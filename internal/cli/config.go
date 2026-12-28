package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"go.yaml.in/yaml/v3"
)

type initOpts struct {
	repo, org      string
	runnerGroup    string
	name           string
	labels         string
	count          int
	appID          int64
	installationID int64
	keyFile        string
	keySecret      string
	tokenFile      string
	tokenEnv       string
	force          bool
	// apiURL is written when it isn't api.github.com (ghsr init's tests).
	apiURL string
}

var starter = template.Must(template.New("config").Funcs(template.FuncMap{"q": yamlQuote}).Parse(`# ghsr configuration. Every setting: https://toilops.github.io/github-self-hosted-runners/reference/config/
{{- if .APIURL }}
api_url: {{ q .APIURL }}
{{- end }}
auth:
{{- if .AppID }}
  # GitHub App (recommended): short-lived tokens, scoped to where it is installed.
  github_app:
    app_id: {{ .AppID }}
    installation_id: {{ .InstallationID }}
{{- if .KeySecret }}
    private_key_secret: {{ q .KeySecret }}
{{- else }}
    private_key_file: {{ q .KeyFile }}   # chmod 600; or encrypt it: ghsr secret import
{{- end }}
{{- else }}
  # Fine-grained personal access token. A GitHub App is better for
  # long-running hosts: https://toilops.github.io/github-self-hosted-runners/guides/credentials/
  token:
{{- if .TokenEnv }}
    env: {{ q .TokenEnv }}
{{- else }}
    file: {{ q .TokenFile }}   # chmod 600
{{- end }}
{{- end }}

image:
  # How often ghsr up checks for a new actions/runner release: off, daily, weekly.
  # A release is adopted once it is min_age old.
  auto_update: daily
  min_age: 72h
  # Your own layers on top of the ghsr image (Node, Terraform, browsers...):
  # extra: ./runner.Dockerfile

network:
  # Block jobs from your LAN, this host, cloud metadata and IPv6. If it can't
  # be enforced, ghsr refuses to start; false runs jobs without it.
  firewall: true
  # LAN DNS resolvers jobs may use, if this host resolves through one.
  allow_dns: []

runners:
  - name: {{ q .Name }}
{{- if .Org }}
    organization: {{ q .Org }}
    runner_group: {{ q .RunnerGroup }}
{{- else }}
    repository: {{ q .Repo }}
{{- end }}
    labels: [{{ .Labels }}]
    count: {{ .Count }}
    resources:
      cpus: 2
      memory: 4g
      max_job_duration: 6h
`))

func (a *app) configCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Create, check and show the config file"}

	var o initOpts
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Write a starter config file",
		Example: `  # GitHub App for one repository
  ghsr config init --repo octo/app --app-id 123 --installation-id 456 --key ~/.config/ghsr/app.pem

  # Personal access token for an organization
  ghsr config init --org octo --token-file ~/.config/ghsr/token`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return a.configInit(o) },
	}
	f := initCmd.Flags()
	f.StringVar(&o.repo, "repo", "", "repository to serve (owner/name)")
	f.StringVar(&o.org, "org", "", "organization to serve")
	f.StringVar(&o.runnerGroup, "runner-group", "", runnerGroupHelp)
	f.StringVar(&o.name, "name", "", "runner pool name (default: derived from repo or org)")
	f.StringVar(&o.labels, "labels", "", "extra labels, comma-separated")
	f.IntVar(&o.count, "count", 1, "runners to keep waiting for jobs")
	f.Int64Var(&o.appID, "app-id", 0, "GitHub App ID")
	f.Int64Var(&o.installationID, "installation-id", 0, "GitHub App installation ID")
	f.StringVar(&o.keyFile, "key", "", "GitHub App private key file (.pem)")
	f.StringVar(&o.keySecret, "key-secret", "", "GitHub App private key already stored with ghsr secret import (e.g. systemd-creds:ghsr-app-key)")
	f.StringVar(&o.tokenFile, "token-file", "", "file holding a fine-grained PAT")
	f.StringVar(&o.tokenEnv, "token-env", "", "environment variable holding a PAT")
	f.BoolVar(&o.force, "force", false, "overwrite an existing config file")

	check := &cobra.Command{
		Use:   "check",
		Short: "Validate the config, test the credential against GitHub and check Docker",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			fmt.Fprintf(a.out, "%s: valid\n", a.configPath)
			clientFor, err := a.clients(c)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), checkTimeout)
			defer cancel()
			var errs []error
			for _, r := range c.Runners {
				if err := verifyRunner(ctx, clientFor(r), r); err != nil {
					errs = append(errs, err)
					continue
				}
				fmt.Fprintf(a.out, "runner %q: can manage runners in %s\n", r.Name, r.Scope())
			}
			info, err := a.docker.Info(ctx)
			if err != nil {
				errs = append(errs, err)
			} else if _, err := info.RunnerArch(); err != nil {
				errs = append(errs, err)
			} else {
				fmt.Fprintf(a.out, "docker: %s %s (%s)\n", info.OperatingSystem, info.ServerVersion, info.Architecture)
			}
			if v, err := a.images(c).CurrentVersion(ctx); err == nil && v != "" {
				fmt.Fprintf(a.out, "image: runner %s built\n", v)
			} else if err == nil {
				fmt.Fprintln(a.out, "image: not built yet; ghsr up builds it (a few minutes)")
			}
			if !c.Network.FirewallEnabled() {
				fmt.Fprintln(a.out, "firewall: OFF (jobs can reach your LAN); ghsr up checks it can be applied when on")
			}
			return errors.Join(errs...)
		},
	}

	show := &cobra.Command{
		Use:   "show",
		Short: "Print the config with every default filled in",
		Long: `Prints the config ghsr would use: your file with every default filled in
and paths made absolute. It is valid as a config file itself. Credentials aren't printed, only where
they are kept (a file, an environment variable or a secret store).`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			data, err := c.Effective()
			if err != nil {
				return err
			}
			fmt.Fprintf(a.out, "# %s, with defaults filled in\n%s", a.configPath, data)
			return nil
		},
	}

	path := &cobra.Command{
		Use:   "path",
		Short: "Print the config file path",
		Args:  cobra.NoArgs,
		Run:   func(*cobra.Command, []string) { fmt.Fprintln(a.out, a.configPath) },
	}
	cmd.AddCommand(initCmd, check, show, path)
	return cmd
}

func (a *app) configInit(o initOpts) error {
	if err := a.writeStarter(o); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "wrote %s\nnext: ghsr config check, then ghsr up\n", a.configPath)
	return nil
}

const runnerGroupHelp = "organization runner group to join, with --org (default \"Default\")"

func checkRunnerGroup(org, group string) error {
	if group != "" && org == "" {
		return usageError{errors.New("--runner-group needs --org: only organizations have runner groups")}
	}
	return nil
}

// writeStarter validates o and writes the starter config.
func (a *app) writeStarter(o initOpts) error {
	if (o.repo == "") == (o.org == "") {
		return usageError{errors.New("pass --repo owner/name or --org name")}
	}
	if err := checkRunnerGroup(o.org, o.runnerGroup); err != nil {
		return err
	}
	if o.runnerGroup == "" {
		o.runnerGroup = "Default"
	}
	creds := 0
	for _, set := range []bool{o.appID != 0, o.tokenFile != "", o.tokenEnv != ""} {
		if set {
			creds++
		}
	}
	if creds != 1 {
		return usageError{errors.New("pass one credential: --app-id with --installation-id and --key, or --token-file, or --token-env")}
	}
	if o.appID != 0 && (o.installationID == 0 || (o.keyFile == "") == (o.keySecret == "")) {
		return usageError{errors.New("--app-id needs --installation-id and one of --key or --key-secret")}
	}
	if o.name == "" {
		o.name = defaultPoolName(o.repo, o.org)
	}
	var labels []string
	for _, l := range splitLabels(o.labels) {
		labels = append(labels, yamlQuote(l))
	}
	if len(labels) == 0 {
		labels = []string{yamlQuote(o.name)}
	}
	// Paths are written absolute: in the config they would otherwise
	// resolve against the config's directory, not where you ran this.
	for _, p := range []*string{&o.keyFile, &o.tokenFile} {
		if *p == "" {
			continue
		}
		abs, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		if _, err := os.Stat(abs); err != nil {
			return usageError{fmt.Errorf("credential file: %w", err)}
		}
		*p = abs
	}
	var buf strings.Builder
	if err := starter.Execute(&buf, map[string]any{
		"Repo": o.repo, "Org": o.org, "RunnerGroup": o.runnerGroup, "Name": o.name, "Labels": strings.Join(labels, ", "), "Count": o.count,
		"AppID": o.appID, "InstallationID": o.installationID, "KeyFile": o.keyFile, "KeySecret": o.keySecret,
		"TokenFile": o.tokenFile, "TokenEnv": o.tokenEnv, "APIURL": o.apiURL,
	}); err != nil {
		return err
	}
	if _, err := config.Parse([]byte(buf.String())); err != nil {
		return usageError{err}
	}
	if _, err := os.Stat(a.configPath); err == nil && !o.force {
		return fmt.Errorf("%s already exists; to add a runner pool to it use ghsr runner add, or pass --force to overwrite it", a.configPath)
	}
	if err := os.MkdirAll(filepath.Dir(a.configPath), 0o700); err != nil {
		return err
	}
	return os.WriteFile(a.configPath, []byte(buf.String()), 0o600)
}

// verifyRunner checks the credential can manage runners where r serves and
// that ghsr up won't refuse it as public.
func verifyRunner(ctx context.Context, gh *github.Client, r config.Runner) error {
	if _, err := gh.ListRunners(ctx, r.Scope()); err != nil {
		return fmt.Errorf("runner %q: %w%s", r.Name, err, r.PermissionHint())
	}
	if r.Organization != "" {
		g, err := gh.RunnerGroupByName(ctx, r.Organization, r.RunnerGroup)
		if err != nil {
			return fmt.Errorf("runner %q: %w", r.Name, err)
		}
		if g.AllowsPublicRepositories && !r.AllowPublic {
			return fmt.Errorf("runner %q: runner group %q allows public repositories; ghsr won't serve it unless you turn that off or set allow_public: true", r.Name, g.Name)
		}
	} else if !r.AllowPublic {
		private, err := gh.RepoIsPrivate(ctx, r.Repository)
		if err != nil {
			return fmt.Errorf("runner %q: checking %s: %w", r.Name, r.Repository, err)
		}
		if !private {
			return fmt.Errorf("runner %q: %s is public; ghsr won't serve it until it is private, unless allow_public: true", r.Name, r.Repository)
		}
	}
	return nil
}

// yamlQuote renders s as a YAML scalar that is always parsed as the
// string s (paths with ':', '#' or spaces included).
func yamlQuote(s string) string {
	b, _ := yaml.Marshal(s)
	return strings.TrimSpace(string(b))
}
