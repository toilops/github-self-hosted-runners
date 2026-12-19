package cli

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
	"github.com/toilops/github-self-hosted-runners/internal/service"
)

type serviceOpts struct {
	system bool
	user   string
	name   string
}

func (o *serviceOpts) flags(cmd *cobra.Command, install bool) {
	f := cmd.Flags()
	f.StringVar(&o.name, "name", service.DefaultName, "service name, to run more than one config")
	if runtime.GOOS == "linux" {
		help := "use the system unit (/etc/systemd/system) instead of your user unit"
		if install {
			help = "install a system unit in /etc/systemd/system (needs root) instead of a user unit"
			f.StringVar(&o.user, "user", "", "account a system unit runs as, e.g. a dedicated user in the docker group (default: the current user, root under sudo)")
		}
		f.BoolVar(&o.system, "system", false, help)
	}
}

func unitName(name string) string {
	if name == service.DefaultName || strings.HasPrefix(name, "ghsr-") {
		return name
	}
	return "ghsr-" + name
}

// serviceManager works out which unit the command is about. For install
// it builds the spec from scratch; for the other commands it finds the
// installed unit (the user unit, else the system one).
func (a *app) serviceManager(cmd *cobra.Command, o serviceOpts, install bool) (*service.Manager, error) {
	if a.svc != nil {
		return a.svc(o, install)
	}
	name := unitName(o.name)
	m := &service.Manager{Cmd: service.Exec{}, UID: os.Getuid()}
	spec := service.Spec{Name: name}

	switch runtime.GOOS {
	case "darwin":
		spec.Kind = service.KindLaunchd
		if os.Geteuid() == 0 {
			return nil, errors.New("on macOS ghsr runs as a LaunchAgent for your own account: run this without sudo")
		}
	case "linux":
		spec.Kind = service.KindSystemdUser
		if o.system || os.Geteuid() == 0 {
			spec.Kind = service.KindSystemdSystem
		}
	default:
		return nil, fmt.Errorf("ghsr service supports Linux (systemd) and macOS (launchd), not %s", runtime.GOOS)
	}

	cur, err := user.Current()
	if err != nil {
		return nil, err
	}
	switch spec.Kind {
	case service.KindSystemdSystem:
		// Default: whoever runs this (root under sudo), with the config
		// that account would use. --user picks a dedicated account.
		spec.User = o.user
		if spec.User == "" {
			spec.User = cur.Username
		}
		u, err := user.Lookup(spec.User)
		if err != nil {
			return nil, err
		}
		spec.Home = u.HomeDir
	default:
		spec.Home, err = os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		m.Account = cur.Username
	}

	if !install && spec.Kind == service.KindSystemdUser && !o.system {
		// Not installed for this user, but there is a system unit: use it.
		sys := spec
		sys.Kind = service.KindSystemdSystem
		if _, err := os.Stat(spec.Path()); err != nil {
			if _, err := os.Stat(sys.Path()); err == nil {
				spec = sys
				spec.User = cur.Username
			}
		}
	}

	spec.Config = a.serviceConfigPath(cmd, spec)
	spec.Binary, err = executable()
	if err != nil {
		return nil, err
	}
	spec.Env = serviceEnv(spec)
	if c, err := a.serviceConfig(spec); err == nil {
		spec.Credentials = systemdCredentials(c)
	}
	m.Spec = spec
	return m, nil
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
func (a *app) serviceConfigPath(cmd *cobra.Command, spec service.Spec) string {
	p := a.configPath
	explicit := cmd.Flags().Changed("config") || os.Getenv("GHSR_CONFIG") != ""
	if spec.Kind == service.KindSystemdSystem && !explicit && spec.User != "root" {
		cur, err := user.Current()
		if err != nil || cur.Username != spec.User {
			p = filepath.Join(spec.Home, ".config", "ghsr", "config.yaml")
		}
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
		if abs, err := filepath.Abs(onPath); err == nil {
			a, errA := os.Stat(abs)
			b, errB := os.Stat(self)
			if errA == nil && errB == nil && os.SameFile(a, b) {
				return abs, nil
			}
		}
	}
	return self, nil
}

// serviceEnv is the environment the service needs that the service manager
// won't provide: a PATH that finds docker and, when the service runs as
// you, the Docker endpoint your shell uses.
func serviceEnv(spec service.Spec) map[string]string {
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
	cur, err := user.Current()
	if spec.Kind != service.KindSystemdSystem || (err == nil && spec.User == cur.Username) {
		for _, k := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY"} {
			if v := os.Getenv(k); v != "" {
				env[k] = v
			}
		}
	}
	return env
}

// serviceConfig loads the config the service will use. Root can't load
// another user's config (ownership check), so then it is only parsed.
func (a *app) serviceConfig(spec service.Spec) (*config.Config, error) {
	cur, _ := user.Current()
	if spec.Kind != service.KindSystemdSystem || (cur != nil && cur.Username == spec.User) {
		c, err := config.Load(spec.Config)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no config at %s; run `ghsr config init` first", spec.Config)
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
	return c, nil
}

// checkServiceConfig makes sure the service will find a usable config and
// can read its credential.
func (a *app) checkServiceConfig(spec service.Spec) error {
	c, err := a.serviceConfig(spec)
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
          lingering turned on so it starts at boot; or, with --system, a
          system unit that runs as a dedicated account.
  macOS   a LaunchAgent (~/Library/LaunchAgents/dev.ghsr.plist) that starts
          at login; logs go to ~/Library/Logs/ghsr/.

Run install again after upgrading or moving ghsr or the config: it rewrites
the unit and restarts the service. ghsr logs shows its output.`,
	}

	var inst serviceOpts
	var noStart, printOnly bool
	install := &cobra.Command{
		Use:   "install",
		Short: "Install and start the service for this config",
		Example: `  ghsr service install                 # as you, using ~/.config/ghsr/config.yaml
  ghsr -c ~/staging.yaml service install --name staging
  sudo ghsr service install --system --user ghsr   # Linux, dedicated account`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := a.serviceManager(cmd, inst, true)
			if err != nil {
				return err
			}
			if err := a.checkServiceConfig(m.Spec); err != nil {
				return err
			}
			if printOnly {
				data, err := m.Spec.Render()
				if err != nil {
					return err
				}
				fmt.Fprintf(a.out, "# %s\n%s", m.Spec.Path(), data)
				return nil
			}
			if m.Spec.Kind == service.KindSystemdSystem && os.Geteuid() != 0 {
				return errors.New("a system unit needs root: run with sudo, or drop --system to install a user unit")
			}
			if !noStart && m.Spec.Kind != service.KindSystemdSystem {
				if st, _ := m.State(cmd.Context()); !st.Running {
					if release, err := lock(owner(m.Spec.Config)); err != nil {
						return errors.New("ghsr up is already running in a terminal for this config: stop it (Ctrl-C), then install the service")
					} else {
						release()
					}
				}
			}
			notes, err := m.Install(cmd.Context(), !noStart)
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
			fmt.Fprintln(a.out, "logs:    ghsr logs -f"+a.nameFlag(inst.name)+systemFlag(m.Spec))
			return nil
		},
	}
	inst.flags(install, true)
	install.Flags().BoolVar(&noStart, "no-start", false, "write and enable the unit without starting it now")
	install.Flags().BoolVar(&printOnly, "print", false, "print the unit file instead of installing it")

	simple := func(use, short string, run func(*service.Manager, *cobra.Command) error) *cobra.Command {
		var o serviceOpts
		c := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				m, err := a.serviceManager(cmd, o, false)
				if err != nil {
					return err
				}
				return run(m, cmd)
			},
		}
		o.flags(c, false)
		return c
	}

	uninstall := simple("uninstall", "Stop the service and remove it", func(m *service.Manager, cmd *cobra.Command) error {
		if err := m.Uninstall(cmd.Context()); err != nil {
			return err
		}
		fmt.Fprintf(a.out, "removed %s\n", m.Spec.Path())
		return nil
	})
	start := simple("start", "Start the service", func(m *service.Manager, cmd *cobra.Command) error {
		return m.Start(cmd.Context())
	})
	stop := simple("stop", "Stop the service (running jobs are cancelled and deregistered)", func(m *service.Manager, cmd *cobra.Command) error {
		return m.Stop(cmd.Context())
	})
	restart := simple("restart", "Restart the service, for example after upgrading ghsr", func(m *service.Manager, cmd *cobra.Command) error {
		return m.Restart(cmd.Context())
	})
	status := simple("status", "Show whether the service is installed and running", func(m *service.Manager, cmd *cobra.Command) error {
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
		if !st.Installed {
			fmt.Fprintln(a.out, "install: ghsr service install")
			return nil
		}
		if ok, err := m.Current(); err == nil && !ok {
			fmt.Fprintln(a.out, "note:    the unit differs from what this ghsr would write (ghsr, the config or the Docker endpoint moved); run: ghsr service install")
		}
		fmt.Fprintln(a.out, "logs:    ghsr logs -f"+a.nameFlag(m.Spec.Name)+systemFlag(m.Spec))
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

func systemFlag(s service.Spec) string {
	if s.Kind == service.KindSystemdSystem && os.Geteuid() != 0 {
		return " --system"
	}
	return ""
}

func (a *app) logsCmd() *cobra.Command {
	var o serviceOpts
	var lines int
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Show the background service's output (ghsr service install)",
		Long: `Shows what ghsr up has logged while running as a service: from the systemd
journal on Linux, or ~/Library/Logs/ghsr/ on macOS. Job output is included.
When you run ghsr up in a terminal, its output goes there instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := a.serviceManager(cmd, o, false)
			if err != nil {
				return err
			}
			if !m.Installed() {
				return errors.New("ghsr isn't running as a service, so there are no service logs; `ghsr up` prints to its terminal (install the service with: ghsr service install)")
			}
			return m.Logs(cmd.Context(), a.out, a.errOut, lines, follow)
		},
	}
	o.flags(cmd, false)
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "number of recent lines to show")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new lines until Ctrl-C")
	return cmd
}
