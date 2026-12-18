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
)

type initOpts struct {
	repo, org      string
	name           string
	labels         string
	count          int
	appID          int64
	installationID int64
	keyFile        string
	tokenFile      string
	tokenEnv       string
	force          bool
}

var starter = template.Must(template.New("config").Parse(`# ghsr configuration. Reference: https://github.com/toilops/github-self-hosted-runners#configuration
auth:
{{- if .AppID }}
  # GitHub App (recommended): short-lived tokens, scoped to where it is installed.
  github_app:
    app_id: {{ .AppID }}
    installation_id: {{ .InstallationID }}
    private_key_file: {{ .KeyFile }}   # chmod 600
{{- else }}
  # Fine-grained personal access token. A GitHub App is better for
  # long-running hosts: see the README, "Credentials".
  token:
{{- if .TokenEnv }}
    env: {{ .TokenEnv }}
{{- else }}
    file: {{ .TokenFile }}   # chmod 600
{{- end }}
{{- end }}

image:
  # How often ghsr up checks for a new actions/runner release: off, daily, weekly.
  auto_update: daily
  # Your own layers on top of the ghsr image (Node, Terraform, browsers...):
  # extra: ./runner.Dockerfile

network:
  # Linux only: block jobs from your LAN, the host and cloud metadata.
  firewall: true
  # LAN DNS resolvers jobs may use, if this host resolves through one.
  allow_dns: []

runners:
  - name: {{ .Name }}
{{- if .Org }}
    organization: {{ .Org }}
    runner_group: Default
{{- else }}
    repository: {{ .Repo }}
{{- end }}
    labels: [{{ .Labels }}]
    count: {{ .Count }}
    resources:
      cpus: 2
      memory: 4g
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
	f.StringVar(&o.name, "name", "", "runner pool name (default: derived from repo or org)")
	f.StringVar(&o.labels, "labels", "", "extra labels, comma-separated")
	f.IntVar(&o.count, "count", 1, "runners to keep waiting for jobs")
	f.Int64Var(&o.appID, "app-id", 0, "GitHub App ID")
	f.Int64Var(&o.installationID, "installation-id", 0, "GitHub App installation ID")
	f.StringVar(&o.keyFile, "key", "", "GitHub App private key file (.pem)")
	f.StringVar(&o.tokenFile, "token-file", "", "file holding a fine-grained PAT")
	f.StringVar(&o.tokenEnv, "token-env", "", "environment variable holding a PAT")
	f.BoolVar(&o.force, "force", false, "overwrite an existing config file")

	check := &cobra.Command{
		Use:   "check",
		Short: "Validate the config and test the credential against GitHub",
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
				gh := clientFor(r)
				if _, err := gh.ListRunners(ctx, r.Scope()); err != nil {
					errs = append(errs, fmt.Errorf("runner %q: %w%s", r.Name, err, r.PermissionHint()))
					continue
				}
				if r.Organization != "" {
					if _, err := gh.RunnerGroupID(ctx, r.Organization, r.RunnerGroup); err != nil {
						errs = append(errs, fmt.Errorf("runner %q: %w", r.Name, err))
						continue
					}
				} else if private, err := gh.RepoIsPrivate(ctx, r.Repository); err == nil && !private && !r.AllowPublic {
					errs = append(errs, fmt.Errorf("runner %q: %s is public; ghsr up will refuse it unless allow_public: true", r.Name, r.Repository))
					continue
				}
				fmt.Fprintf(a.out, "runner %q: can manage runners in %s\n", r.Name, r.Scope())
			}
			return errors.Join(errs...)
		},
	}

	show := &cobra.Command{
		Use:   "path",
		Short: "Print the config file path",
		Args:  cobra.NoArgs,
		Run:   func(*cobra.Command, []string) { fmt.Fprintln(a.out, a.configPath) },
	}
	cmd.AddCommand(initCmd, check, show)
	return cmd
}

func (a *app) configInit(o initOpts) error {
	if (o.repo == "") == (o.org == "") {
		return usageError{errors.New("pass --repo owner/name or --org name")}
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
	if o.appID != 0 && (o.installationID == 0 || o.keyFile == "") {
		return usageError{errors.New("--app-id needs --installation-id and --key")}
	}
	if o.name == "" {
		o.name = o.org
		if o.repo != "" {
			o.name = o.repo[strings.Index(o.repo, "/")+1:]
		}
		o.name = strings.ToLower(o.name)
	}
	var labels []string
	for _, l := range strings.Split(o.labels, ",") {
		if l = strings.TrimSpace(l); l != "" {
			labels = append(labels, l)
		}
	}
	var buf strings.Builder
	if err := starter.Execute(&buf, map[string]any{
		"Repo": o.repo, "Org": o.org, "Name": o.name, "Labels": strings.Join(labels, ", "), "Count": o.count,
		"AppID": o.appID, "InstallationID": o.installationID, "KeyFile": o.keyFile,
		"TokenFile": o.tokenFile, "TokenEnv": o.tokenEnv,
	}); err != nil {
		return err
	}
	if _, err := config.Parse([]byte(buf.String())); err != nil {
		return usageError{err}
	}
	if _, err := os.Stat(a.configPath); err == nil && !o.force {
		return fmt.Errorf("%s already exists (use --force to overwrite)", a.configPath)
	}
	if err := os.MkdirAll(filepath.Dir(a.configPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(a.configPath, []byte(buf.String()), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "wrote %s\nnext: ghsr config check, then ghsr up\n", a.configPath)
	return nil
}
