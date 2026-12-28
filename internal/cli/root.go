// Package cli wires ghsr's cobra commands.
package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/firewall"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
	"github.com/toilops/github-self-hosted-runners/internal/logfile"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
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

// publicAPI is where actions/runner releases are checked, whatever api_url
// says (GitHub Enterprise Server hosts still run github.com's runner).
const publicAPI = "https://api.github.com"

type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

type app struct {
	out, errOut io.Writer
	configPath  string
	verbose     bool
	docker      *docker.CLI
	secrets     *secret.Store
	// host replaces this machine's facts in the service commands' tests.
	host *host
	// guide replaces GitHub, the browser and the terminal in ghsr init's tests.
	guide *guideHooks
	// drain is set while ghsr up runs, the one command that can drain.
	drain atomic.Pointer[drain]
}

// Execute runs ghsr and returns the process exit code. SIGINT and SIGTERM
// on sigs cancel the command; ghsr up can also drain (see handleSignals).
func Execute(ctx context.Context, sigs <-chan os.Signal) int {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	a := &app{out: os.Stdout, errOut: os.Stderr, docker: docker.New()}
	go a.handleSignals(sigs, stop)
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

// Command returns ghsr's command tree without running it, for generating
// the CLI reference (tools/gendocs).
func Command() *cobra.Command {
	return (&app{out: io.Discard, errOut: io.Discard}).root()
}

func (a *app) root() *cobra.Command {
	if a.docker == nil {
		a.docker = docker.New()
	}
	root := &cobra.Command{
		Use:   "ghsr",
		Short: "Hardened, ephemeral GitHub Actions runners in Docker",
		Long: `ghsr runs GitHub Actions self-hosted runners as throwaway Docker containers:
every job gets a brand-new container, registered just in time from this
machine, running as an unprivileged user with no access to your LAN.

Get started:
  ghsr init                 create a GitHub App in your browser and write the config
  ghsr config init          or write a config for a credential you already have
  ghsr config check         check the config, GitHub access and Docker
  ghsr up                   build the image and start serving jobs
  ghsr service install      or run it in the background, at boot
  ghsr doctor               find out why something isn't working`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	root.PersistentFlags().StringVarP(&a.configPath, "config", "c", config.DefaultPath(), "config file: $GHSR_CONFIG, else ~/.config/ghsr/config.yaml ($XDG_CONFIG_HOME is honoured), or /etc/ghsr/config.yaml as root")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "debug logging")
	root.AddCommand(a.initCmd(), a.upCmd(), a.downCmd(), a.statusCmd(), a.imageCmd(), a.configCmd(), a.serviceCmd(), a.logsCmd(), a.secretCmd(), a.doctorCmd(), a.versionCmd())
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
		hint := "run `ghsr config init` to create one"
		if os.Geteuid() == 0 && os.Getenv("SUDO_USER") != "" {
			hint = "ghsr doesn't need sudo: run it as yourself (in the docker group), or pass -c <file>"
		}
		return nil, fmt.Errorf("no config at %s; %s", a.configPath, hint)
	}
	return c, err
}

// clients builds the credential and returns a client per runner. App
// tokens are scoped to the runner's repository or organization and to the
// runner permission only.
func (a *app) clients(c *config.Config) (func(config.Runner) *github.Client, error) {
	if c.Auth.GitHubApp != nil {
		app := c.Auth.GitHubApp
		key, _, err := a.appKey(c)
		if err != nil {
			return nil, err
		}
		src, err := github.NewAppTokenSource(c.APIURL, app.AppID, app.InstallationID, key)
		if err != nil {
			return nil, err
		}
		var mu sync.Mutex // pools ask for their client concurrently
		cache := map[string]*github.Client{}
		return func(r config.Runner) *github.Client {
			mu.Lock()
			defer mu.Unlock()
			id := app.InstallationID
			if r.InstallationID != 0 {
				id = r.InstallationID
			}
			key := fmt.Sprintf("%d/%s", id, r.Scope())
			if cl, ok := cache[key]; ok {
				return cl
			}
			scope := github.ScopeForOrg()
			if r.Repository != "" {
				scope = github.ScopeForRepo(r.Repository)
			}
			cl := github.NewClient(c.APIURL, src.Scoped(id, scope))
			cache[key] = cl
			return cl
		}, nil
	}
	tok, _, err := a.token(c)
	if err != nil {
		return nil, err
	}
	if env := c.Auth.Token.Env; env != "" {
		// Keep the token out of every child process (docker and its plugins).
		os.Unsetenv(env)
	}
	cl := github.NewClient(c.APIURL, tok)
	return func(config.Runner) *github.Client { return cl }, nil
}

func (a *app) images(c *config.Config) *image.Manager {
	return &image.Manager{
		Docker:   a.docker,
		Versions: image.NewRegistry(),
		Releases: github.NewClient(publicAPI, nil),
		Name:     c.Image.Name,
		Extra:    c.Path(c.Image.Extra),
		MinAge:   c.Image.MinAgeDuration(),
		Out:      a.errOut,
	}
}

// targetVersion picks the runner version to run: the pinned one; else the
// newer of the current image and the one this ghsr ships with, moved up to
// the newest eligible release when auto-update is on.
func (a *app) targetVersion(ctx context.Context, c *config.Config, m *image.Manager, log *slog.Logger) string {
	if c.Image.RunnerVersion != "" {
		return c.Image.RunnerVersion
	}
	v := image.EmbeddedVersion()
	if cur, err := m.CurrentVersion(ctx); err == nil && cur != "" && image.CompareVersions(cur, v) > 0 {
		v = cur
	}
	if c.Image.AutoUpdate == "off" {
		return v
	}
	cand, err := m.Latest(ctx, v)
	if err != nil {
		log.Warn("could not check for a newer runner; using what is here", "version", v, "err", err)
		return v
	}
	if cand.Note != "" {
		log.Info("runner update check", "note", cand.Note)
	}
	return cand.Version
}

// owner identifies this installation: the config file on this host. It
// labels containers and names the lock file.
func owner(configPath string) string {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		abs = configPath
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte(host + "\x00" + abs))
	return hex.EncodeToString(sum[:])[:12]
}

// rootStateDir is where ghsr up keeps its state when run as root. Tests
// replace it.
var rootStateDir = "/run/ghsr"

// userStateDir is the default state directory of a user.
func userStateDir(home string) string { return filepath.Join(home, ".local", "state", "ghsr") }

// stateDir is where this process keeps its lock: /run/ghsr for root, else
// the user's state directory (a service running as that user uses the same
// one, through its HOME).
func stateDir() (string, error) {
	if os.Geteuid() == 0 {
		return rootStateDir, nil
	}
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "ghsr"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return userStateDir(home), nil
}

// lockPath is the lock file for this installation.
func lockPath(own string) (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, own+".lock"), nil
}

// lock takes an exclusive, non-blocking lock for this installation so two
// `ghsr up` (or `up` and `down`) can't fight over the same containers.
func lock(own string) (release func(), err error) {
	path, err := lockPath(own)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		pid, _ := os.ReadFile(path)
		f.Close()
		return nil, fmt.Errorf("ghsr up is already running for this config (pid %s); stop it first (Ctrl-C, or ghsr service stop)", string(pid))
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	return func() { f.Close() }, nil
}

// lockHolder reports the pid holding this installation's lock, without
// taking it (which could make a starting `ghsr up` fail): the pid file
// names a live process.
func lockHolder(own string) (int, bool) {
	path, err := lockPath(own)
	if err != nil {
		return 0, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return 0, false
	}
	if err := syscall.Kill(pid, 0); err == nil || errors.Is(err, syscall.EPERM) {
		return pid, true
	}
	return 0, false
}

func (a *app) upCmd() *cobra.Command {
	var logFile string
	cmd := &cobra.Command{
		Use:   "up",
		Short: "Build the image if needed and serve jobs until stopped",
		Long: `Keeps each configured runner pool registered and waiting for jobs. Every
job runs in a new container that is deleted afterwards.

Ctrl-C takes no new jobs, lets running ones finish and then exits; press it
again to cancel them. SIGTERM cancels running jobs straight away. Either way
their registrations are removed. ghsr service restart --drain and stop
--drain do the same for the background service.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if logFile != "" {
				w, err := logfile.Open(logFile, logfile.DefaultMaxBytes, logfile.DefaultKeep)
				if err != nil {
					return err
				}
				a.out, a.errOut = w, w
				cmd.SetErr(w)
			}
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			log := a.logger()
			own := owner(a.configPath)
			release, err := lock(own)
			if err != nil {
				return err
			}
			defer release()
			dr, err := a.startDrain(own, log)
			if err != nil {
				return err
			}
			defer dr.close()
			info, err := a.docker.Info(ctx)
			if err != nil {
				return err
			}
			arch, err := info.RunnerArch()
			if err != nil {
				return err
			}
			clientFor, err := a.clients(c)
			if err != nil {
				return err
			}
			if c.APIURL != config.DefaultAPIURL {
				log.Warn("using a non-default GitHub API; the credential is sent there", "api_url", c.APIURL)
			}
			m := a.images(c)
			s := &supervisor.Supervisor{
				Config:    c,
				GitHubFor: func(r config.Runner) supervisor.GitHub { return clientFor(r) },
				Docker:    a.docker,
				Images:    m,
				Arch:      arch,
				Owner:     own,
				Log:       log,
				JobOutput: a.out,
				Drain:     dr.started,
				Version:   a.targetVersion(ctx, c, m, log),
			}
			if c.Network.FirewallEnabled() {
				s.Firewall = &firewall.Netns{Docker: a.docker, Policy: firewall.Policy{AllowDNS: c.Network.AllowDNS, Block: c.Network.Block}}
			}
			log.Info("starting", "ghsr", Version, "config", a.configPath, "runner", s.Version, "pools", len(c.Runners), "docker", info.OperatingSystem)
			if err := s.Run(ctx); err != nil {
				return err
			}
			dr.finish(ctx)
			return nil
		},
	}
	cmd.Flags().StringVar(&logFile, "log-file", "", "write logs and job output to this file, rotated at 10 MB (keeps 3); the macOS service uses it")
	return cmd
}

func (a *app) downCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "down",
		Short: "Clean up after a crash: stop leftover containers and registrations",
		Long: `Stops this config's ghsr containers (cancelling any job in progress),
removes their registrations from GitHub, and deletes ghsr's networks.
ghsr up does the container and registration part itself when it stops; use down
after a crash, or to remove the networks. It refuses while ghsr up is
running.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			own := owner(a.configPath)
			release, err := lock(own)
			if err != nil {
				return err
			}
			defer release()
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
				if ct.Labels[docker.LabelOwner] != own {
					continue
				}
				fmt.Fprintf(a.out, "removing %s\n", ct.Name)
				if ct.Labels[docker.LabelRole] == "job" && ct.Status == "running" {
					if err := a.docker.Stop(ctx, ct.Name); err != nil {
						fmt.Fprintf(a.errOut, "  %v\n", err)
					}
				}
				a.docker.RemoveForce(ctx, ct.Name)
				r, ok := byName[ct.Labels[docker.LabelRunner]]
				id, _ := strconv.ParseInt(ct.Labels[docker.LabelRunnerID], 10, 64)
				if !ok || id == 0 || ct.Labels[docker.LabelScope] != r.Scope() {
					continue
				}
				if err := clientFor(r).DeleteRunner(ctx, r.Scope(), id); err != nil {
					fmt.Fprintf(a.errOut, "  removing registration %d: %v\n", id, err)
				}
			}
			for _, r := range c.Runners {
				name := supervisor.NetworkName(r.Name)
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
		Long: `Shows the runner image, the firewall setting and the job containers on this
machine. For a runner pool with no containers it asks GitHub whether the pool
can be served, and says why not if ghsr would pause it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := a.loadConfig()
			if err != nil {
				return err
			}
			m := a.images(c)
			info, err := m.CurrentInfo(ctx)
			if err != nil {
				return err
			}
			if info == nil {
				fmt.Fprintf(a.out, "image:    %s (not built yet; ghsr ships runner %s)\n", m.Current(), image.EmbeddedVersion())
			} else {
				fmt.Fprintf(a.out, "image:    %s  runner %s  base %s\n", m.Current(), info[image.LabelRunnerVersion], info[image.LabelBaseDigest])
			}
			fw := "on (inside each job's network namespace)"
			if !c.Network.FirewallEnabled() {
				fw = "OFF: jobs can reach your LAN, this host and cloud metadata"
			}
			fmt.Fprintf(a.out, "firewall: %s\n", fw)
			cs, err := a.docker.ListManaged(ctx)
			if err != nil {
				return err
			}
			own := owner(a.configPath)
			tw := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
			n := 0
			serving := map[string]bool{}
			for _, ct := range cs {
				if ct.Labels[docker.LabelOwner] != own || ct.Labels[docker.LabelRole] != "job" {
					continue
				}
				if n == 0 {
					fmt.Fprintln(tw, "CONTAINER\tRUNNER\tSCOPE\tRUNNER ID\tSTATUS")
				}
				n++
				serving[ct.Labels[docker.LabelRunner]] = true
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", ct.Name, ct.Labels[docker.LabelRunner], ct.Labels[docker.LabelScope], ct.Labels[docker.LabelRunnerID], ct.Status)
			}
			if n == 0 {
				fmt.Fprintln(a.out, "no runner containers running")
			} else if err := tw.Flush(); err != nil {
				return err
			}
			a.statusIdlePools(ctx, c, serving)
			return nil
		},
	}
}

// statusIdlePools explains each pool that has no containers: blocked, with
// the reason, or not running for some other cause.
func (a *app) statusIdlePools(ctx context.Context, c *config.Config, serving map[string]bool) {
	var idle []config.Runner
	for _, r := range c.Runners {
		if !serving[r.Name] {
			idle = append(idle, r)
		}
	}
	if len(idle) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	clientFor, err := a.clients(c)
	for _, r := range idle {
		if err != nil {
			fmt.Fprintf(a.out, "runner %q: no containers; couldn't check why: %v\n", r.Name, err)
		} else if verr := verifyRunner(ctx, clientFor(r), r); verr != nil {
			fmt.Fprintf(a.out, "not serving: %v\n", verr)
		} else {
			fmt.Fprintf(a.out, "runner %q: no containers, but nothing on GitHub blocks it; is ghsr up running? (see ghsr logs)\n", r.Name)
		}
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
		Long: `Looks for the newest actions/runner that has a published (non-pre-release)
GitHub release at least image.min_age old, in the same major version, with
its image on ghcr.io, and rebuilds if it is newer than the current one (or
if ghsr's Dockerfile or your extra Dockerfile changed). Running jobs finish
on the old image; the next job of every runner starts from the new one.`,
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
			cur, err := m.CurrentVersion(ctx)
			if err != nil {
				return err
			}
			base := image.EmbeddedVersion()
			if cur != "" && image.CompareVersions(cur, base) > 0 {
				base = cur
			}
			cand, err := m.Latest(ctx, base)
			if err != nil {
				return err
			}
			if cand.Note != "" {
				fmt.Fprintln(a.out, "note:", cand.Note)
			}
			built, err := m.Ensure(ctx, cand.Version)
			if err != nil {
				return err
			}
			if !built {
				fmt.Fprintf(a.out, "up to date (runner %s)\n", cand.Version)
				return nil
			}
			fmt.Fprintf(a.out, "updated %s to runner %s\n", m.Current(), cand.Version)
			if removed, err := m.Prune(ctx); err == nil && len(removed) > 0 {
				fmt.Fprintf(a.out, "removed old images: %v\n", removed)
			}
			return nil
		},
	}

	prune := &cobra.Command{
		Use:   "prune",
		Short: "Remove old ghsr-built images",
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
