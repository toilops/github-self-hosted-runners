package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
	"github.com/toilops/github-self-hosted-runners/internal/service"
)

// host is what the service commands read about this machine. Tests
// replace it to cover Linux and macOS, root and non-root, on any CI.
type host struct {
	goos       string
	euid       int
	uid        int
	user       *user.User
	lookup     func(name string) (*user.User, error)
	getenv     func(string) string
	executable func() (string, error)
	cmd        service.Runner
	// binaryCheck is checkNotReplaceable, except in tests.
	binaryCheck func(path string, trusted []uint32) error
	sleep       func(time.Duration)
	kill        func(pid int, sig syscall.Signal) error
	// drainPoll is how often a drain is checked on.
	drainPoll time.Duration
	// drainReport is how often a waiting command says what it waits for.
	drainReport time.Duration
}

func (a *app) hostInfo() (*host, error) {
	if a.host != nil {
		return a.host, nil
	}
	cur, err := user.Current()
	if err != nil {
		return nil, err
	}
	return &host{
		goos: runtime.GOOS, euid: os.Geteuid(), uid: os.Getuid(), user: cur,
		lookup: user.Lookup, getenv: os.Getenv, executable: executable,
		cmd: service.Exec{}, binaryCheck: checkNotReplaceable, kill: syscall.Kill, drainPoll: time.Second, drainReport: time.Minute,
	}, nil
}

type serviceOpts struct {
	system bool
	user   string
	name   string
}

func (o *serviceOpts) flags(cmd *cobra.Command, install bool) {
	f := cmd.Flags()
	f.StringVar(&o.name, "name", service.DefaultName, "service name, to run more than one config")
	help := "Linux: use the system unit (/etc/systemd/system) instead of your user unit"
	if install {
		help = "Linux: install a system unit in /etc/systemd/system (needs root) instead of a user unit"
		f.StringVar(&o.user, "user", "", "Linux: account a system unit runs as, e.g. a dedicated user in the docker group (default: the current user, root under sudo)")
	}
	f.BoolVar(&o.system, "system", false, help)
}

func unitName(name string) string {
	if name == service.DefaultName || strings.HasPrefix(name, "ghsr-") {
		return name
	}
	return "ghsr-" + name
}

// serviceManager works out which unit the command is about. For install
// it builds the spec for this caller; for every other command it reads
// the spec recorded in the installed unit (the user unit, else the system
// one), so what it reports doesn't depend on who runs it or from where.
func (a *app) serviceManager(cmd *cobra.Command, o serviceOpts, install bool) (*service.Manager, error) {
	h, err := a.hostInfo()
	if err != nil {
		return nil, err
	}
	m := &service.Manager{Cmd: h.cmd, UID: h.uid, Sleep: h.sleep}
	spec := service.Spec{Name: unitName(o.name)}

	switch h.goos {
	case "darwin":
		spec.Kind = service.KindLaunchd
		if h.euid == 0 {
			return nil, errors.New("on macOS ghsr runs as a LaunchAgent for your own account: run this without sudo")
		}
		if o.system || o.user != "" {
			return nil, usageError{errors.New("--system and --user are for Linux; on macOS ghsr runs as a LaunchAgent for your own account")}
		}
	case "linux":
		spec.Kind = service.KindSystemdUser
		if o.system || h.euid == 0 {
			spec.Kind = service.KindSystemdSystem
		}
	default:
		return nil, fmt.Errorf("ghsr service supports Linux (systemd) and macOS (launchd), not %s", h.goos)
	}

	switch spec.Kind {
	case service.KindSystemdSystem:
		// Default: whoever runs this (root under sudo), with the config
		// that account would use. --user picks a dedicated account.
		spec.User = o.user
		if spec.User == "" {
			spec.User = h.user.Username
		}
		u, err := h.lookup(spec.User)
		if err != nil {
			return nil, err
		}
		spec.Home = u.HomeDir
	default:
		spec.Home = h.user.HomeDir
		m.Account = h.user.Username
	}

	if !install {
		candidates := []service.Spec{spec}
		if spec.Kind == service.KindSystemdUser {
			sys := spec
			sys.Kind = service.KindSystemdSystem
			candidates = append(candidates, sys)
		}
		for _, c := range candidates {
			if _, err := os.Stat(c.Path()); err != nil {
				continue
			}
			installed, err := service.ReadInstalled(c.Path())
			if err != nil {
				return nil, err
			}
			m.Spec = installed
			return m, nil
		}
		m.Spec = spec // not installed: commands report that
		return m, nil
	}

	spec.Config = a.serviceConfigPath(cmd, h, spec)
	if spec.Binary, err = h.executable(); err != nil {
		return nil, err
	}
	spec.Env = serviceEnv(h, spec)
	if c, err := a.serviceConfig(h, spec); err == nil {
		spec.Credentials = systemdCredentials(c)
	}
	m.Spec = spec
	return m, nil
}

// useServiceConfig switches to the installed service's config, unless the
// caller chose one with -c or $GHSR_CONFIG. It returns the service's
// manager (nil if this machine can't have one) and whether it switched.
func (a *app) useServiceConfig(cmd *cobra.Command) (*service.Manager, bool) {
	m, _ := a.serviceManager(cmd, serviceOpts{name: service.DefaultName}, false)
	explicit := cmd.Flags().Changed("config") || os.Getenv("GHSR_CONFIG") != ""
	if m == nil || explicit || !m.Installed() || m.Spec.Config == "" {
		return m, false
	}
	a.configPath = m.Spec.Config
	return m, true
}

// systemdCredentials are the systemd-creds secrets a config uses.
func systemdCredentials(c *config.Config) []string {
	var names []string
	for _, r := range c.Secrets() {
		if r.Store == secret.Systemd {
			names = append(names, r.Name)
		}
	}
	return names
}

// serviceConfigPath is the config the service will use: the one passed
// with -c, or, for a system unit running as another user, that user's
// default config.
func (a *app) serviceConfigPath(cmd *cobra.Command, h *host, spec service.Spec) string {
	p := a.configPath
	explicit := cmd.Flags().Changed("config") || h.getenv("GHSR_CONFIG") != ""
	if spec.Kind == service.KindSystemdSystem && !explicit && spec.User != "root" && spec.User != h.user.Username {
		p = filepath.Join(spec.Home, ".config", "ghsr", "config.yaml")
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return p
}

// executable is the path the service should run. A symlink on $PATH that
// points at this binary is kept (so a Homebrew or package upgrade that
// moves the real file keeps working); a binary from `go run` is refused.
func executable() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if strings.Contains(self, string(filepath.Separator)+"go-build") {
		return "", errors.New("this ghsr was started with `go run`; install it (go install, or a release archive) and run that")
	}
	if onPath, err := service.LookPath("ghsr"); err == nil {
		if abs, err := filepath.Abs(onPath); err == nil && sameFile(abs, self) {
			return abs, nil
		}
	}
	return self, nil
}

func sameFile(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// serviceEnv is the environment the service needs that the service manager
// won't provide: a PATH that finds docker and, when the service runs as
// you, the Docker endpoint your shell uses.
func serviceEnv(h *host, spec service.Spec) map[string]string {
	env := map[string]string{}
	dirs := []string{}
	if d, err := service.LookPath("docker"); err == nil {
		if abs, err := filepath.Abs(d); err == nil {
			dirs = append(dirs, filepath.Dir(abs))
		}
	}
	std := []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/local/sbin", "/usr/sbin", "/sbin"}
	if spec.Kind == service.KindLaunchd {
		// Homebrew, OrbStack and Docker Desktop put docker in these.
		std = append([]string{"/opt/homebrew/bin", "/usr/local/bin", filepath.Join(spec.Home, ".orbstack", "bin"), "/Applications/Docker.app/Contents/Resources/bin"}, std...)
	}
	seen := map[string]bool{}
	var path []string
	for _, d := range append(dirs, std...) {
		if !seen[d] {
			seen[d] = true
			path = append(path, d)
		}
	}
	env["PATH"] = strings.Join(path, ":")
	if runsAsCaller(h, spec) {
		for _, k := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY"} {
			if v := h.getenv(k); v != "" {
				env[k] = v
			}
		}
	}
	return env
}

// runsAsCaller reports whether the service runs as whoever runs ghsr now.
func runsAsCaller(h *host, spec service.Spec) bool {
	return spec.Kind != service.KindSystemdSystem || spec.User == h.user.Username
}

// serviceConfig loads the config the service will use. Root can't load
// another user's config (ownership check), so then it is only parsed.
func (a *app) serviceConfig(h *host, spec service.Spec) (*config.Config, error) {
	if runsAsCaller(h, spec) {
		c, err := config.Load(spec.Config)
		if errors.Is(err, os.ErrNotExist) {
			return nil, missingConfig(spec.Config, h.euid == 0 && h.getenv("SUDO_USER") != "")
		}
		return c, err
	}
	data, err := os.ReadFile(spec.Config)
	if err != nil {
		return nil, fmt.Errorf("%w\ncreate it as %s (sudo -u %s ghsr config init ...), or pass -c", err, spec.User, spec.User)
	}
	c, err := config.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", spec.Config, err)
	}
	c.Dir = filepath.Dir(spec.Config)
	return c, nil
}

// checkServiceConfig makes sure the service will find a usable config and
// can read its credential.
func (a *app) checkServiceConfig(h *host, spec service.Spec) error {
	c, err := a.serviceConfig(h, spec)
	if err != nil {
		return err
	}
	if c.Auth.Token != nil && c.Auth.Token.Env != "" {
		return fmt.Errorf("auth.token.env: a service doesn't get your shell's $%s; store the token with `ghsr secret import`, or in a file (chmod 600) with auth.token.file", c.Auth.Token.Env)
	}
	for _, r := range c.Secrets() {
		switch {
		case r.Store == secret.Systemd && spec.Kind != service.KindSystemdSystem:
			return fmt.Errorf("%s: systemd credentials need a system unit; run: sudo ghsr service install --system", r)
		case r.Store == secret.Keychain && spec.Kind != service.KindLaunchd:
			return fmt.Errorf("%s: the keychain is macOS only; on Linux use systemd-creds:%s (ghsr secret import)", r, r.Name)
		case r.Store == secret.Systemd:
			if _, err := os.Stat(secret.CredPath(r.Name)); err != nil {
				return fmt.Errorf("%s: %w; import it first: sudo ghsr secret import <file> --name %s", r, err, r.Name)
			}
		}
	}
	if runsAsCaller(h, spec) {
		return nil
	}
	// A system unit for another account: that account must be able to read
	// the config and any key or token file (root, writing them, can).
	u, err := h.lookup(spec.User)
	if err != nil {
		return err
	}
	files := []string{spec.Config}
	if app := c.Auth.GitHubApp; app != nil && app.PrivateKeyFile != "" {
		files = append(files, c.Path(app.PrivateKeyFile))
	}
	if t := c.Auth.Token; t != nil && t.File != "" {
		files = append(files, c.Path(t.File))
	}
	for _, f := range files {
		if err := readableBy(f, u); err != nil {
			return err
		}
	}
	return nil
}

// readableBy checks the owner, group and mode bits of path let u read it.
func readableBy(path string, u *user.User) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || u.Uid == "0" {
		return nil
	}
	mode := fi.Mode().Perm()
	uid := strconv.FormatUint(uint64(st.Uid), 10)
	gid := strconv.FormatUint(uint64(st.Gid), 10)
	groups, _ := u.GroupIds()
	switch {
	case uid == u.Uid && mode&0o400 != 0:
		return nil
	case uid != u.Uid && (slices.Contains(groups, gid) || u.Gid == gid) && mode&0o040 != 0:
		return nil
	case uid != u.Uid && mode&0o004 != 0:
		return nil
	}
	return fmt.Errorf("%s isn't readable by %s, which the service runs as; run: sudo chown %s %s", path, u.Username, u.Username, path)
}

// serviceDrift lists what has changed since the service was installed:
// a moved binary, a process older than the binary, a missing config, or
// credentials that no longer match the config. It compares the installed
// unit's recorded spec with this machine, not with what this caller would
// install.
func (a *app) serviceDrift(h *host, spec service.Spec, st service.State) []string {
	var notes []string
	if old := outdatedProcess(h, spec, st); old != "" {
		notes = append(notes, old)
	}
	if self, err := h.executable(); err == nil && !sameFile(spec.Binary, self) {
		if _, err := os.Stat(spec.Binary); err != nil {
			notes = append(notes, fmt.Sprintf("the unit runs %s, which no longer exists", spec.Binary))
		} else {
			notes = append(notes, fmt.Sprintf("the unit runs %s, not this ghsr (%s)", spec.Binary, self))
		}
	}
	if _, err := os.Stat(spec.Config); errors.Is(err, os.ErrNotExist) {
		notes = append(notes, fmt.Sprintf("its config %s is missing", spec.Config))
	} else if c, err := a.serviceConfig(h, spec); err == nil {
		want := systemdCredentials(c)
		have := append([]string{}, spec.Credentials...)
		slices.Sort(want)
		slices.Sort(have)
		if !slices.Equal(want, have) {
			notes = append(notes, fmt.Sprintf("the config uses systemd credentials %v but the unit loads %v", want, have))
		}
	}
	return notes
}

// poolRunnerName matches the runner names the supervisor registers for a
// pool: <pool>-<8 hex>.
func poolRunnerName(pool string) *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(pool) + `-[0-9a-f]{8}$`)
}

// busyJobs counts jobs the service's runners are running now, asking
// GitHub, and Docker about pools the config no longer has. It is best
// effort: an error means there may be more than it counted.
func (a *app) busyJobs(ctx context.Context, h *host, spec service.Spec) (int, error) {
	c, err := a.serviceConfig(h, spec)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	busy, dockerErr := a.busyDropped(ctx, c, owner(spec.Config))
	clientFor, err := a.clients(c)
	if err != nil {
		return busy, err
	}
	for _, r := range c.Runners {
		list, err := clientFor(r).ListRunners(ctx, r.Scope())
		if err != nil {
			return busy, err
		}
		re := poolRunnerName(r.Name)
		for _, x := range list {
			if x.Busy && re.MatchString(x.Name) {
				busy++
			}
		}
	}
	return busy, dockerErr
}

// busyDropped counts jobs in pools that were removed from the config (or
// renamed, or pointed elsewhere) since the running ghsr read it: it still
// serves them, and a restart cancels their jobs. The config may no longer
// have what it takes to ask GitHub about them, so this looks at the
// containers. One that can't be looked into counts as busy.
func (a *app) busyDropped(ctx context.Context, c *config.Config, own string) (int, error) {
	cs, err := a.docker.ListManaged(ctx)
	if err != nil {
		return 0, err
	}
	busy := 0
	for _, ct := range cs {
		if ct.Labels[docker.LabelOwner] != own || ct.Labels[docker.LabelRole] != "job" || ct.Status != "running" ||
			slices.ContainsFunc(c.Runners, func(r config.Runner) bool {
				return r.Name == ct.Labels[docker.LabelRunner] && r.Scope() == ct.Labels[docker.LabelScope]
			}) {
			continue
		}
		if job, err := a.docker.RunningJob(ctx, ct.Name); job || err != nil {
			busy++
		}
	}
	return busy, nil
}

// guardRestart refuses to stop a service that is running jobs, unless
// force is set. If GitHub can't be asked, it warns and goes ahead.
func (a *app) guardRestart(ctx context.Context, h *host, spec service.Spec, force bool) error {
	if force {
		return nil
	}
	n, err := a.busyJobs(ctx, h, spec)
	if err != nil && n == 0 {
		fmt.Fprintf(a.errOut, "warning: couldn't check for running jobs (%v); any running now will be cancelled\n", err)
		return nil
	}
	if n > 0 {
		return fmt.Errorf("%d job(s) are running and a restart would cancel them; pass --drain to let them finish first, or --force to cancel them", n)
	}
	return nil
}

func kindText(k string) string {
	switch k {
	case service.KindSystemdUser:
		return "systemd user unit"
	case service.KindSystemdSystem:
		return "systemd system unit"
	}
	return "launchd agent"
}

func (a *app) serviceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Run ghsr up in the background, at boot (systemd) or login (launchd)",
		Long: `Installs ghsr up as a background service so it keeps serving jobs without a
terminal, restarts if it stops, and starts again after a reboot.

  Linux   a systemd user unit (~/.config/systemd/user/ghsr.service), with
          lingering turned on so it starts at boot; or, as root or with
          --system, a system unit (optionally for a dedicated account).
  macOS   a LaunchAgent (~/Library/LaunchAgents/dev.ghsr.plist) that starts
          at login; logs go to ~/Library/Logs/ghsr/.

Run install again after upgrading or moving ghsr or the config: it rewrites
the unit, and restarts the service if the unit changed or the running
process is an older ghsr. A restart cancels running jobs, so install and
restart refuse while jobs are running unless you pass --force. Pass --drain
to install, restart or stop to let them finish first. ghsr logs shows its
output.

A system unit needs a ghsr that only root (or the account the unit runs as)
can change, such as one in /usr/local/bin.`,
	}

	var inst serviceOpts
	var noStart, printOnly, restartFlag, force bool
	var installDrain drainOpts
	install := &cobra.Command{
		Use:   "install",
		Short: "Install and start the service for this config",
		Example: `  ghsr service install                 # as you, using ~/.config/ghsr/config.yaml
  ghsr -c ~/staging.yaml service install --name staging
  sudo ghsr service install                         # Linux, as root with /etc/ghsr/config.yaml
  sudo ghsr service install --system --user ghsr   # Linux, dedicated account`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			h, err := a.hostInfo()
			if err != nil {
				return err
			}
			m, err := a.serviceManager(cmd, inst, true)
			if err != nil {
				return err
			}
			if err := installDrain.validate(); err != nil {
				return err
			}
			if err := a.checkServiceConfig(h, m.Spec); err != nil {
				return err
			}
			if err := checkServiceBinary(h, m.Spec); err != nil {
				return fmt.Errorf("not installing a service that runs %s as %s: %w, so another account could replace what the service runs\n"+
					"use a ghsr only root can change, for example in /usr/local/bin: %s", m.Spec.Binary, m.Spec.User, err, installDocs)
			}
			if printOnly {
				data, err := m.Spec.Render()
				if err != nil {
					return err
				}
				fmt.Fprintf(a.out, "# %s\n%s", m.Spec.Path(), data)
				return nil
			}
			if m.Spec.Kind == service.KindSystemdSystem && h.euid != 0 {
				return errors.New("a system unit needs root: run with sudo, or drop --system to install a user unit")
			}
			st, _ := m.State(ctx)
			outdated := outdatedProcess(h, m.Spec, st)
			opts := service.InstallOptions{Start: !noStart, Restart: restartFlag || outdated != ""}
			if !noStart && !st.Running && runsAsCaller(h, m.Spec) {
				if pid, held := lockHolder(owner(m.Spec.Config)); held {
					return fmt.Errorf("ghsr up is already running for this config (pid %d), probably in a terminal: stop it (Ctrl-C), then install the service", pid)
				}
			}
			if restart, err := m.WouldRestart(ctx, opts); err == nil && restart {
				if installDrain.drain {
					err = a.drainService(ctx, h, m, installDrain, "restart")
				} else {
					err = a.guardRestart(ctx, h, m.Spec, force)
				}
				if err != nil {
					return err
				}
			} else if installDrain.drain {
				fmt.Fprintln(a.out, "note: --drain had nothing to do: this doesn't restart a running service")
			}
			switch {
			case outdated != "" && noStart:
				fmt.Fprintf(a.out, "note: %s, until: ghsr service restart\n", outdated)
			case outdated != "":
				fmt.Fprintf(a.out, "note: %s; restarting it\n", outdated)
			}
			notes, err := m.Install(ctx, opts)
			for _, n := range notes {
				fmt.Fprintln(a.out, "note:", n)
			}
			if err != nil {
				return err
			}
			verb := "installed and started"
			if noStart {
				verb = "installed"
			}
			fmt.Fprintf(a.out, "%s %s %s\n  runs:   %s up --config %s\n  file:   %s\n", verb, kindText(m.Spec.Kind), m.Spec.Name, m.Spec.Binary, m.Spec.Config, m.Spec.Path())
			if m.Spec.Kind == service.KindSystemdSystem {
				fmt.Fprintf(a.out, "  as:     %s\n", m.Spec.User)
			}
			fmt.Fprintln(a.out, "logs:    ghsr logs -f"+a.nameFlag(inst.name)+systemFlag(h, m.Spec))
			return nil
		},
	}
	inst.flags(install, true)
	install.Flags().BoolVar(&noStart, "no-start", false, "write and enable the unit without starting, stopping or restarting anything")
	install.Flags().BoolVar(&printOnly, "print", false, "print the unit file instead of installing it")
	install.Flags().BoolVar(&restartFlag, "restart", false, "restart a running service even if the unit is unchanged")
	install.Flags().BoolVar(&force, "force", false, "restart even if jobs are running (they are cancelled)")
	installDrain.flags(install, "restart")
	install.MarkFlagsMutuallyExclusive("drain", "force")

	simple := func(use, short string, run func(*service.Manager, *host, *cobra.Command) error) *cobra.Command {
		var o serviceOpts
		c := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				h, err := a.hostInfo()
				if err != nil {
					return err
				}
				m, err := a.serviceManager(cmd, o, false)
				if err != nil {
					return err
				}
				return run(m, h, cmd)
			},
		}
		o.flags(c, false)
		return c
	}

	var restartForce bool
	var stopDrain, restartDrain drainOpts
	uninstall := simple("uninstall", "Stop the service and remove it", func(m *service.Manager, _ *host, cmd *cobra.Command) error {
		if err := m.Uninstall(cmd.Context()); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "removed %s\n", m.Spec.Path())
		return nil
	})
	start := simple("start", "Start the service", func(m *service.Manager, _ *host, cmd *cobra.Command) error {
		return m.Start(cmd.Context())
	})
	stop := simple("stop", "Stop the service (running jobs are cancelled, unless you pass --drain)", func(m *service.Manager, h *host, cmd *cobra.Command) error {
		if err := a.drainService(cmd.Context(), h, m, stopDrain, "stop"); err != nil {
			return err
		}
		return m.Stop(cmd.Context())
	})
	stopDrain.flags(stop, "stop")
	restart := simple("restart", "Restart the service, for example after upgrading ghsr", func(m *service.Manager, h *host, cmd *cobra.Command) error {
		if restartDrain.drain {
			if err := a.drainService(cmd.Context(), h, m, restartDrain, "restart"); err != nil {
				return err
			}
			return m.Restart(cmd.Context())
		}
		if err := restartDrain.validate(); err != nil {
			return err
		}
		if st, err := m.State(cmd.Context()); err == nil && st.Running {
			if err := a.guardRestart(cmd.Context(), h, m.Spec, restartForce); err != nil {
				return err
			}
		}
		return m.Restart(cmd.Context())
	})
	restart.Flags().BoolVar(&restartForce, "force", false, "restart even if jobs are running (they are cancelled)")
	restartDrain.flags(restart, "restart")
	restart.MarkFlagsMutuallyExclusive("drain", "force")
	status := simple("status", "Show whether the service is installed and running", func(m *service.Manager, h *host, cmd *cobra.Command) error {
		st, err := m.State(cmd.Context())
		if err != nil {
			return err
		}
		fmt.Fprintf(a.out, "service: %s %s\n", kindText(m.Spec.Kind), m.Spec.Name)
		fmt.Fprintf(a.out, "file:    %s\n", m.Spec.Path())
		state := st.Detail
		if st.PID > 0 {
			state += fmt.Sprintf(", pid %d", st.PID)
		}
		fmt.Fprintf(a.out, "state:   %s\n", state)
		if v, known := runningVersion(h, m.Spec, st); known && v != "" {
			fmt.Fprintf(a.out, "version: %s\n", v)
		}
		if !st.Installed {
			fmt.Fprintln(a.out, "install: ghsr service install")
			return nil
		}
		fmt.Fprintf(a.out, "runs:    %s up --config %s\n", m.Spec.Binary, m.Spec.Config)
		if m.Spec.User != "" {
			fmt.Fprintf(a.out, "as:      %s\n", m.Spec.User)
		}
		if err := checkServiceBinary(h, m.Spec); isReplaceable(err) {
			fmt.Fprintf(a.out, "warning: %v, so another account could replace what the service runs as %s; see ghsr doctor\n", err, m.Spec.User)
		}
		for _, d := range a.serviceDrift(h, m.Spec, st) {
			fmt.Fprintf(a.out, "note:    %s; run ghsr service install again\n", d)
		}
		fmt.Fprintln(a.out, "logs:    ghsr logs -f"+a.nameFlag(m.Spec.Name)+systemFlag(h, m.Spec))
		return nil
	})
	cmd.AddCommand(install, uninstall, start, stop, restart, status)
	return cmd
}

func (a *app) nameFlag(name string) string {
	if unitName(name) == service.DefaultName {
		return ""
	}
	return " --name " + strings.TrimPrefix(unitName(name), "ghsr-")
}

func systemFlag(h *host, s service.Spec) string {
	if s.Kind == service.KindSystemdSystem && h.euid != 0 {
		return " --system"
	}
	return ""
}

func (a *app) logsCmd() *cobra.Command {
	var o serviceOpts
	var opts service.LogOptions
	var pool string
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Show the background service's output (ghsr service install)",
		Long: `Shows what ghsr up has logged while running as a service: from the systemd
journal on Linux, or ~/Library/Logs/ghsr/ on macOS. Job output is included.
When you run ghsr up in a terminal, its output goes there instead.

--pool shows one runner pool: its jobs' output and what ghsr logged about
it. Messages that aren't about any one pool, such as image updates, are left
out.`,
		Example: `  ghsr logs -f
  ghsr logs -f --pool my-app
  ghsr logs -n 500 --pool my-app`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := a.serviceManager(cmd, o, false)
			if err != nil {
				return err
			}
			if !m.Installed() {
				return errors.New("ghsr isn't running as a service, so there are no service logs; `ghsr up` prints to its terminal (install the service with: ghsr service install)")
			}
			if cmd.Flags().Changed("pool") {
				if pool == "" {
					return usageError{errors.New("--pool needs a runner pool's name from the config")}
				}
				a.notePoolUnknown(pool, m.Spec)
				opts.Match = poolLines(pool)
			}
			return m.Logs(cmd.Context(), a.out, a.errOut, opts)
		},
	}
	o.flags(cmd, false)
	cmd.Flags().IntVarP(&opts.Lines, "lines", "n", 100, "number of recent lines to show")
	cmd.Flags().BoolVarP(&opts.Follow, "follow", "f", false, "keep printing new lines until Ctrl-C")
	cmd.Flags().StringVar(&pool, "pool", "", "show only this runner pool (a runner's name in the config)")
	return cmd
}

// notePoolUnknown warns about a pool the service's config doesn't have. It
// is only a note: a pool that was removed or renamed still has old logs.
func (a *app) notePoolUnknown(pool string, spec service.Spec) {
	h, err := a.hostInfo()
	if err != nil {
		return
	}
	c, err := a.serviceConfig(h, spec)
	if err != nil {
		return // not readable by this user; the logs may still be
	}
	var names []string
	for _, r := range c.Runners {
		if r.Name == pool {
			return
		}
		names = append(names, r.Name)
	}
	fmt.Fprintf(a.errOut, "note: no runner pool %q in %s (it has %s)\n", pool, spec.Config, strings.Join(names, ", "))
}

var (
	// journalPrefixRE is what journalctl puts before a message: "Jan 02
	// 15:04:05 host ghsr[123]: ". The macOS log file has no prefix.
	journalPrefixRE = regexp.MustCompile(`^\S+ +\d+ [\d:]+ \S+ \S+\[\d+\]: `)
	// outputPrefixRE is what ghsr up puts before a runner's output:
	// "ghsr-<pool>-<slot> | ".
	outputPrefixRE = regexp.MustCompile(`^ghsr-(\S+)-\d+ \| `)
)

// poolLines matches the lines of the service's log that belong to a pool:
// its runners' output, and ghsr's own messages about it.
func poolLines(pool string) func(string) bool {
	// The pool is the first attribute after the message; later ones, such as
	// a job's name, can contain anything.
	own := regexp.MustCompile(`^time=\S+ level=\S+ msg=(?:"(?:[^"\\]|\\.)*"|\S+) runner=` + regexp.QuoteMeta(pool) + `(?: |$)`)
	// When no pool can start, ghsr up exits with one of these per pool, and
	// only the first starts with "ghsr: ".
	fatal := fmt.Sprintf("runner %q: ", pool)
	return func(line string) bool {
		line = line[len(journalPrefixRE.FindString(line)):]
		// Decide a runner's output by its prefix alone: a job can print
		// anything after it, but ghsr up puts it on every line.
		if m := outputPrefixRE.FindStringSubmatch(line); m != nil {
			return m[1] == pool
		}
		return own.MatchString(line) || strings.HasPrefix(strings.TrimPrefix(line, "ghsr: "), fatal)
	}
}
