package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/firewall"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
	"github.com/toilops/github-self-hosted-runners/internal/service"
)

// doctorTimeout bounds the whole of `ghsr doctor`.
const doctorTimeout = 2 * time.Minute

type report struct {
	out      io.Writer
	failures int
	warnings int
}

func (r *report) line(mark, topic, detail, fix string) {
	fmt.Fprintf(r.out, "%s %-11s %s\n", mark, topic, detail)
	if fix != "" {
		for _, l := range strings.Split(fix, "\n") {
			fmt.Fprintf(r.out, "  %-11s → %s\n", "", l)
		}
	}
}
func (r *report) ok(topic, detail string) { r.line("✓", topic, detail, "") }
func (r *report) info(topic, detail string) {
	r.line("·", topic, detail, "")
}
func (r *report) warn(topic, detail, fix string) {
	r.warnings++
	r.line("!", topic, detail, fix)
}
func (r *report) fail(topic, detail, fix string) {
	r.failures++
	r.line("✗", topic, detail, fix)
}

func (a *app) doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check everything ghsr depends on and say how to fix what's wrong",
		Long: `Checks the config, the credential (and this machine's clock, which GitHub
App tokens depend on), each runner pool's access and public-repository
safety, the runners GitHub sees online, Docker, the runner image and whether
it is current, that the egress firewall can be applied, and the background
service. Exits non-zero if anything would stop ghsr from serving jobs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), doctorTimeout)
			defer cancel()
			r := &report{out: a.out}
			a.doctor(ctx, cmd, r)
			fmt.Fprintln(a.out)
			switch {
			case r.failures > 0:
				return fmt.Errorf("%d problem(s) found", r.failures)
			case r.warnings > 0:
				fmt.Fprintf(a.out, "no blocking problems; %d warning(s)\n", r.warnings)
			default:
				fmt.Fprintln(a.out, "all good")
			}
			return nil
		},
	}
}

func (a *app) doctor(ctx context.Context, cmd *cobra.Command, r *report) {
	r.info("ghsr", fmt.Sprintf("%s (%s/%s)", version(), runtime.GOOS, runtime.GOARCH))

	// With a service installed and no -c, check the config the service
	// uses, not this user's default.
	m, _ := a.serviceManager(cmd, serviceOpts{name: service.DefaultName}, false)
	explicit := cmd.Flags().Changed("config") || os.Getenv("GHSR_CONFIG") != ""
	if m != nil && m.Installed() && !explicit && m.Spec.Config != "" {
		a.configPath = m.Spec.Config
		r.info("service", "checking the config the service uses")
	}

	c, cfgErr := a.loadConfig()
	if cfgErr != nil {
		r.fail("config", cfgErr.Error(), "")
	} else {
		r.ok("config", a.configPath)
	}

	// Docker is useful to know about even without a config.
	info, dockerErr := a.docker.Info(ctx)
	if dockerErr != nil {
		r.fail("docker", dockerErr.Error(), dockerFix())
	} else if _, err := info.RunnerArch(); err != nil {
		r.fail("docker", err.Error(), "")
		dockerErr = err
	} else {
		r.ok("docker", fmt.Sprintf("%s %s (%s)", info.OperatingSystem, info.ServerVersion, info.Architecture))
	}

	if c == nil {
		return
	}
	a.doctorGitHub(ctx, c, r)
	if dockerErr == nil {
		a.doctorImage(ctx, c, r)
		a.doctorFirewall(ctx, c, r)
	}
	a.doctorService(ctx, m, r)
}

func dockerFix() string {
	if runtime.GOOS == "darwin" {
		return "start Docker Desktop, OrbStack or Colima, then check `docker info` works in this shell"
	}
	return "start Docker (sudo systemctl start docker) and make sure this user can use it:\nsudo usermod -aG docker $USER, then log in again"
}

func (a *app) doctorGitHub(ctx context.Context, c *config.Config, r *report) {
	api := github.NewClient(c.APIURL, nil)
	if skew, err := api.ClockSkew(ctx); errors.Is(err, github.ErrNoDate) {
		r.warn("github", fmt.Sprintf("%s answered without a Date header, so the clock wasn't checked", c.APIURL), "a proxy may be in the way")
	} else if err != nil {
		r.fail("github", fmt.Sprintf("can't reach %s: %v", c.APIURL, err), "check this machine's network, proxy and DNS")
		return
	} else if skew > 30*time.Second || skew < -30*time.Second {
		fix := "turn on time sync (timedatectl set-ntp true, or System Settings → General → Date & Time)"
		if c.Auth.GitHubApp != nil {
			r.fail("clock", fmt.Sprintf("this machine's clock is %s off GitHub's; App tokens will be refused", skew), fix)
		} else {
			r.warn("clock", fmt.Sprintf("this machine's clock is %s off GitHub's", skew), fix)
		}
	} else {
		r.ok("github", fmt.Sprintf("%s reachable, clock within %s", c.APIURL, skew.Abs()))
	}

	if app := c.Auth.GitHubApp; app != nil {
		key, where, err := a.appKey(c)
		if err != nil {
			r.fail("credential", err.Error(), "")
			return
		}
		src, err := github.NewAppTokenSource(c.APIURL, app.AppID, app.InstallationID, key)
		if err != nil {
			r.fail("credential", err.Error(), "")
			return
		}
		got, err := src.App(ctx)
		if err != nil {
			r.fail("credential", fmt.Sprintf("GitHub App %d: %v", app.AppID, err), "check app_id matches the App the private key was generated for")
			return
		}
		r.ok("credential", fmt.Sprintf("GitHub App %q (id %d, owner %s), key from %s", got.Slug, got.ID, got.Owner.Login, where))
	} else if t := c.Auth.Token; t != nil {
		_, where, err := a.token(c)
		if err != nil {
			r.fail("credential", err.Error(), "")
			return
		}
		if t.Env != "" {
			r.warn("credential", "personal access token in "+where, "the background service can't read your shell's variables; use auth.token.file or auth.token.secret to run it as a service")
		} else {
			r.ok("credential", "personal access token from "+where)
		}
	}
	clientFor, err := a.clients(c)
	if err != nil {
		r.fail("credential", err.Error(), "")
		return
	}
	for _, rn := range c.Runners {
		topic := "runner " + rn.Name
		gh := clientFor(rn)
		if err := verifyRunner(ctx, gh, rn); err != nil {
			r.fail(topic, strings.TrimPrefix(err.Error(), fmt.Sprintf("runner %q: ", rn.Name)), "")
			continue
		}
		online, busy := 0, 0
		re := poolRunnerName(rn.Name)
		if list, err := gh.ListRunners(ctx, rn.Scope()); err == nil {
			for _, x := range list {
				if re.MatchString(x.Name) && x.Status == "online" {
					online++
					if x.Busy {
						busy++
					}
				}
			}
		}
		detail := fmt.Sprintf("%s: access ok, %d of %d runner(s) online, %d busy", rn.Scope(), online, rn.Count, busy)
		if online == 0 {
			r.warn(topic, detail, "no ghsr runners are waiting for jobs: start ghsr up, or see ghsr logs")
		} else {
			r.ok(topic, detail)
		}
	}
}

func (a *app) doctorImage(ctx context.Context, c *config.Config, r *report) {
	m := a.images(c)
	m.Out = io.Discard
	cur, err := m.CurrentVersion(ctx)
	switch {
	case err != nil:
		r.fail("image", err.Error(), "")
		return
	case cur == "":
		r.warn("image", "not built yet", "ghsr up builds it on start (a few minutes), or run: ghsr image build")
		return
	case c.Image.RunnerVersion != "":
		r.ok("image", fmt.Sprintf("runner %s (pinned by image.runner_version)", cur))
		return
	}
	cand, err := m.Latest(ctx, cur)
	if err != nil {
		r.warn("image", fmt.Sprintf("runner %s; couldn't check for a newer one: %v", cur, err), "")
		return
	}
	if image.CompareVersions(cand.Version, cur) > 0 {
		fix := "run: ghsr image update"
		if c.Image.AutoUpdate != "off" {
			fix = "ghsr up adopts it on its next check, or run: ghsr image update"
		}
		r.warn("image", fmt.Sprintf("runner %s; %s is available", cur, cand.Version), fix)
		return
	}
	detail := fmt.Sprintf("runner %s, current", cur)
	if cand.Note != "" {
		detail += " (" + cand.Note + ")"
	}
	r.ok("image", detail)
}

func (a *app) doctorFirewall(ctx context.Context, c *config.Config, r *report) {
	if !c.Network.FirewallEnabled() {
		r.warn("firewall", "OFF: jobs can reach your LAN, this host and cloud metadata", "set network.firewall: true unless every repository served is yours")
		return
	}
	img, err := a.images(c).Resolve(ctx)
	if err != nil {
		r.info("firewall", "on; not tested until the image is built")
		return
	}
	// The same check ghsr up makes before it registers anything.
	own := owner(a.configPath)
	labels := map[string]string{
		docker.LabelManaged: "true",
		docker.LabelOwner:   own,
		docker.LabelRunner:  "ghsr-Doctor",
		docker.LabelRole:    "net",
	}
	// Upper case: pool names are lower case, so this can't be a pool's
	// network. The pid keeps two doctors from sharing (and removing) one.
	netName := fmt.Sprintf("ghsr-Doctor-%d", os.Getpid())
	n, err := a.docker.EnsureNetwork(ctx, netName, "ghsr-Doctor")
	if err != nil {
		r.fail("firewall", "creating a test network: "+err.Error(), "")
		return
	}
	defer a.docker.RemoveNetwork(context.WithoutCancel(ctx), netName)
	fw := &firewall.Netns{Docker: a.docker, Policy: firewall.Policy{AllowDNS: c.Network.AllowDNS, Block: c.Network.Block}}
	_, cleanup, err := fw.Secure(ctx, netName+"-net", img, netName, n.Gateway, labels)
	if err != nil {
		r.fail("firewall", "can't be applied on this Docker: "+err.Error(), "ghsr up will refuse to start; set network.firewall: false to run without it")
		return
	}
	cleanup()
	r.ok("firewall", "rules load in a job's network namespace")
}

func (a *app) doctorService(ctx context.Context, m *service.Manager, r *report) {
	h, err := a.hostInfo()
	if err != nil || m == nil {
		return
	}
	st, err := m.State(ctx)
	if err != nil {
		r.warn("service", err.Error(), "")
		return
	}
	if !st.Installed {
		// No service: is ghsr up running in a terminal? Read the lock's pid
		// rather than take the lock, which could trip a starting ghsr up.
		if pid, held := lockHolder(owner(a.configPath)); held {
			r.ok("ghsr up", fmt.Sprintf("running in a terminal, pid %d (to run it in the background: ghsr service install)", pid))
		} else {
			r.warn("ghsr up", "not running", "start it with ghsr up, or in the background with: ghsr service install")
		}
		return
	}
	desc := fmt.Sprintf("%s %s", kindText(m.Spec.Kind), m.Spec.Name)
	if !st.Running {
		r.warn("service", fmt.Sprintf("%s is %s", desc, st.Detail), "start it: ghsr service start"+systemFlag(h, m.Spec)+"; see why it stopped: ghsr logs"+systemFlag(h, m.Spec))
		return
	}
	if drift := a.serviceDrift(h, m.Spec); len(drift) > 0 {
		r.warn("service", fmt.Sprintf("%s running, but %s", desc, strings.Join(drift, "; ")), "run ghsr service install again (it restarts only if the unit changes)")
		return
	}
	r.ok("service", fmt.Sprintf("%s %s, pid %d", desc, st.Detail, st.PID))
}
