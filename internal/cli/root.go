// Package cli wires ghsr's cobra commands.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/firewall"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
	"github.com/toilops/github-self-hosted-runners/internal/supervisor"
)

// Version is set at build time with -ldflags "-X github.com/toilops/github-self-hosted-runners/internal/cli.Version=..."
var Version = "dev"

// Exit codes.
const (
	ExitOK    = 0
	ExitError = 1
	ExitUsage = 2
)

type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

type app struct {
	out, errOut io.Writer
	configPath  string
	verbose     bool
	docker      *docker.CLI
}

// Execute runs ghsr and returns the process exit code.
func Execute(ctx context.Context) int {
	a := &app{out: os.Stdout, errOut: os.Stderr, docker: docker.New()}
	cmd := a.root()
	cmd.SetArgs(os.Args[1:])
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return ExitOK
	}
	fmt.Fprintln(a.errOut, "ghsr:", err)
	var u usageError
	if errors.As(err, &u) {
		return ExitUsage
	}
	return ExitError
}

func (a *app) root() *cobra.Command {
	root := &cobra.Command{
		Use:   "ghsr",
		Short: "Hardened, ephemeral GitHub Actions runners in Docker",
		Long: `ghsr runs GitHub Actions self-hosted runners as throwaway Docker containers:
every job gets a brand-new container, registered just in time from this
machine, running as an unprivileged user with no access to your LAN.

Get started:
  ghsr config init          write a starter config file
  ghsr up                   build the image and start serving jobs`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	root.PersistentFlags().StringVarP(&a.configPath, "config", "c", config.DefaultPath(), "config file ($GHSR_CONFIG)")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "debug logging")
	root.AddCommand(a.upCmd(), a.downCmd(), a.statusCmd(), a.imageCmd(), a.configCmd(), a.versionCmd())
	return root
}

func (a *app) logger() *slog.Logger {
	level := slog.LevelInfo
	if a.verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(a.errOut, &slog.HandlerOptions{Level: level}))
}

func (a *app) loadConfig() (*config.Config, error) {
	c, err := config.Load(a.configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no config at %s; run `ghsr config init` to create one", a.configPath)
	}
	return c, err
}

// tokens builds the credential for the config, and per-runner clients.
func (a *app) clients(c *config.Config) (func(config.Runner) *github.Client, error) {
	switch {
	case c.Auth.GitHubApp != nil:
		app := c.Auth.GitHubApp
		keyPath := c.Path(app.PrivateKeyFile)
		if err := github.CheckPrivateFile(keyPath); err != nil {
			return nil, err
		}
		key, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, err
		}
		src, err := github.NewAppTokenSource(c.APIURL, app.AppID, app.InstallationID, key)
		if err != nil {
			return nil, err
		}
		byInst := map[int64]*github.Client{}
		return func(r config.Runner) *github.Client {
			id := app.InstallationID
			if r.InstallationID != 0 {
				id = r.InstallationID
			}
			if cl, ok := byInst[id]; ok {
				return cl
			}
			cl := github.NewClient(c.APIURL, src.ForInstallation(id))
			byInst[id] = cl
			return cl
		}, nil
	default:
		var tok github.StaticToken
		if c.Auth.Token.Env != "" {
			tok = github.StaticToken(os.Getenv(c.Auth.Token.Env))
			if tok == "" {
				return nil, fmt.Errorf("auth.token.env: $%s is empty", c.Auth.Token.Env)
			}
		} else {
			t, err := github.ReadTokenFile(c.Path(c.Auth.Token.File))
			if err != nil {
				return nil, err
			}
			tok = t
		}
		cl := github.NewClient(c.APIURL, tok)
		return func(config.Runner) *github.Client { return cl }, nil
	}
}

func (a *app) images(c *config.Config) *image.Manager {
	return &image.Manager{
		Docker:   a.docker,
		Versions: image.NewRegistry(),
		Name:     c.Image.Name,
		Extra:    c.Path(c.Image.Extra),
		Out:      a.errOut,
	}
}

// targetVersion picks the runner version to run: the pinned one, else the
// latest published (when auto-update is on), else the newer of the current
// image and the one this ghsr release ships with.
func (a *app) targetVersion(ctx context.Context, c *config.Config, m *image.Manager, log *slog.Logger) (string, error) {
	if c.Image.RunnerVersion != "" {
		return c.Image.RunnerVersion, nil
	}
	v := image.EmbeddedVersion()
	if cur, err := m.CurrentVersion(ctx); err == nil && cur != "" && image.CompareVersions(cur, v) > 0 {
		v = cur
	}
	if c.Image.AutoUpdate != "off" {
		latest, err := m.Latest(ctx)
		if err != nil {
			log.Warn("could not check for a newer runner; using what is here", "version", v, "err", err)
		} else if image.CompareVersions(latest, v) > 0 {
			v = latest
		}
	}
	return v, nil
}

func (a *app) upCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "up",
		Short: "Build the image if needed and serve jobs until stopped",
		Long: `Keeps each configured runner pool registered and waiting for jobs. Every
job runs in a new container that is deleted afterwards. Ctrl-C (or SIGTERM)
cancels running jobs gracefully and removes the registrations.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			log := a.logger()
			info, err := a.docker.Info(ctx)
			if err != nil {
				return err
			}
			arch, err := info.RunnerArch()
			if err != nil {
				return err
			}
			fw, err := a.firewallFor(c, info, log)
			if err != nil {
				return err
			}
			clientFor, err := a.clients(c)
			if err != nil {
				return err
			}
			m := a.images(c)
			version, err := a.targetVersion(ctx, c, m, log)
			if err != nil {
				return err
			}
			s := &supervisor.Supervisor{
				Config:    c,
				GitHubFor: func(r config.Runner) supervisor.GitHub { return clientFor(r) },
				Docker:    a.docker,
				Images:    m,
				Arch:      arch,
				Log:       log,
				JobOutput: a.out,
				Version:   version,
			}
			if fw != nil {
				s.Firewall = fw
			}
			log.Info("starting", "version", Version, "runner", version, "pools", len(c.Runners))
			return s.Run(ctx)
		},
	}
}

// firewallFor decides whether the egress firewall can run here.
func (a *app) firewallFor(c *config.Config, info docker.Info, log *slog.Logger) (*firewall.IPTables, error) {
	if !c.Network.FirewallEnabled() {
		log.Warn("egress firewall is off: jobs can reach your LAN, the host and cloud metadata")
		return nil, nil
	}
	switch {
	case runtime.GOOS != "linux" || info.Desktop():
		log.Warn("egress firewall is not available with Docker in a VM (Docker Desktop, OrbStack, Colima): jobs can reach your LAN. Use a Linux host for runners that run untrusted code", "os", runtime.GOOS)
		return nil, nil
	case info.Rootless():
		log.Warn("egress firewall is not available with rootless Docker: jobs can reach your LAN")
		return nil, nil
	case os.Geteuid() != 0:
		return nil, errors.New("the egress firewall needs root on Linux: run ghsr with sudo (or as a system service), or set network.firewall: false to run without it")
	}
	return firewall.New(), nil
}

func (a *app) downCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "down",
		Short: "Stop ghsr containers and remove their runner registrations",
		Long: `Stops every ghsr job container on this machine (cancelling any job in
progress), removes their registrations from GitHub, and deletes ghsr's
networks and firewall rules. Use it after a crash, or when ghsr up isn't
running; Ctrl-C on ghsr up already does all of this.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			clientFor, err := a.clients(c)
			if err != nil {
				return err
			}
			byName := map[string]config.Runner{}
			for _, r := range c.Runners {
				byName[r.Name] = r
			}
			cs, err := a.docker.ListManaged(ctx)
			if err != nil {
				return err
			}
			for _, ct := range cs {
				fmt.Fprintf(a.out, "stopping %s\n", ct.Name)
				if err := a.docker.Stop(ctx, ct.Name); err != nil {
					fmt.Fprintf(a.errOut, "  %v\n", err)
				}
				r, ok := byName[ct.Labels[docker.LabelRunner]]
				id, _ := strconv.ParseInt(ct.Labels[docker.LabelRunnerID], 10, 64)
				if !ok || id == 0 || ct.Labels[docker.LabelScope] != r.Scope() {
					continue
				}
				if err := clientFor(r).DeleteRunner(ctx, r.Scope(), id); err != nil {
					fmt.Fprintf(a.errOut, "  removing registration %d: %v\n", id, err)
				}
			}
			info, _ := a.docker.Info(ctx)
			for _, r := range c.Runners {
				name := supervisor.NetworkName(r.Name)
				if runtime.GOOS == "linux" && !info.Desktop() && os.Geteuid() == 0 {
					if subnet, err := a.docker.EnsureNetwork(ctx, name, r.Name); err == nil {
						firewall.New().Remove(ctx, subnet, c.Network.AllowDNS)
					}
				}
				if err := a.docker.RemoveNetwork(ctx, name); err != nil {
					fmt.Fprintf(a.errOut, "removing network %s: %v\n", name, err)
				}
			}
			return nil
		},
	}
}

func (a *app) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the runner image and the job containers on this machine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			m := a.images(c)
			cur, err := m.CurrentVersion(ctx)
			if err != nil {
				return err
			}
			if cur == "" {
				cur = "(not built yet)"
			}
			fmt.Fprintf(a.out, "image:   %s  runner %s (ghsr ships %s)\n", m.Current(), cur, image.EmbeddedVersion())
			cs, err := a.docker.ListManaged(ctx)
			if err != nil {
				return err
			}
			if len(cs) == 0 {
				fmt.Fprintln(a.out, "no runner containers running")
				return nil
			}
			tw := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "CONTAINER\tRUNNER\tSCOPE\tRUNNER ID\tSTATUS")
			for _, ct := range cs {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", ct.Name, ct.Labels[docker.LabelRunner], ct.Labels[docker.LabelScope], ct.Labels[docker.LabelRunnerID], ct.Status)
			}
			return tw.Flush()
		},
	}
}

func (a *app) imageCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "image", Short: "Build, update and prune the runner image"}

	var version string
	build := &cobra.Command{
		Use:   "build",
		Short: "Build the runner image now (the version in use, or --runner-version)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			m := a.images(c)
			if version == "" {
				version = c.Image.RunnerVersion
			}
			if version == "" {
				if version, err = m.CurrentVersion(ctx); err != nil {
					return err
				}
			}
			if version == "" {
				version = image.EmbeddedVersion()
			}
			if err := m.Build(ctx, version); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "built %s (runner %s)\n", m.Current(), version)
			return nil
		},
	}
	build.Flags().StringVar(&version, "runner-version", "", "actions/runner version to build, e.g. 2.339.1")

	update := &cobra.Command{
		Use:   "update",
		Short: "Rebuild the image if a newer actions/runner is out",
		Long: `Checks ghcr.io/actions/actions-runner for the newest release and rebuilds
the image if it is newer than the current one (or if ghsr's Dockerfile or
your extra Dockerfile changed). Running jobs finish on the old image; the
next job of every runner starts from the new one, no restart needed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			if c.Image.RunnerVersion != "" {
				return fmt.Errorf("image.runner_version pins %s; change it in %s to update", c.Image.RunnerVersion, a.configPath)
			}
			m := a.images(c)
			latest, err := m.Latest(ctx)
			if err != nil {
				return err
			}
			cur, err := m.CurrentVersion(ctx)
			if err != nil {
				return err
			}
			if cur != "" && image.CompareVersions(cur, latest) > 0 {
				latest = cur
			}
			built, err := m.Ensure(ctx, latest)
			if err != nil {
				return err
			}
			if !built {
				fmt.Fprintf(a.out, "up to date (runner %s)\n", latest)
				return nil
			}
			fmt.Fprintf(a.out, "updated %s to runner %s\n", m.Current(), latest)
			if removed, err := m.Prune(ctx); err == nil && len(removed) > 0 {
				fmt.Fprintf(a.out, "removed old images: %v\n", removed)
			}
			return nil
		},
	}

	prune := &cobra.Command{
		Use:   "prune",
		Short: "Remove old ghsr images",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			removed, err := a.images(c).Prune(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintf(a.out, "removed %d image(s)\n", len(removed))
			return nil
		},
	}
	cmd.AddCommand(build, update, prune)
	return cmd
}

func (a *app) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print ghsr's version",
		Args:  cobra.NoArgs,
		Run: func(*cobra.Command, []string) {
			v := Version
			if v == "dev" {
				if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
					v = bi.Main.Version
				}
			}
			fmt.Fprintf(a.out, "ghsr %s (%s/%s, runner image %s)\n", v, runtime.GOOS, runtime.GOARCH, image.EmbeddedVersion())
		},
	}
}

// checkTimeout bounds the GitHub calls made by `config check`.
const checkTimeout = 30 * time.Second
