package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
	"github.com/toilops/github-self-hosted-runners/internal/service"
	"github.com/toilops/github-self-hosted-runners/internal/supervisor"
)

// statusTimeout bounds all the GitHub calls made by one `ghsr status`, which
// falls back to what this machine knows.
const statusTimeout = 20 * time.Second

// startGrace is how long a new runner may take to connect to GitHub before
// status stops calling it "starting".
const startGrace = time.Minute

// What a runner is doing, in `ghsr status`.
const (
	stateStarting = "starting" // not connected to GitHub yet
	stateIdle     = "idle"     // waiting for a job
	stateBusy     = "busy"     // running a job
	stateStopping = "stopping" // its job is done; the container is going away
	stateOffline  = "offline"  // running here, but GitHub can't see it
	stateUnknown  = "unknown"  // GitHub couldn't be asked, and its output doesn't say
)

// What a pool is doing, in `ghsr status`.
const (
	poolServing  = "serving"  // it has runners here
	poolDraining = "draining" // finishing its jobs and taking no new ones
	poolBlocked  = "blocked"  // no runners, and ghsr won't serve it; see reason
	poolDown     = "down"     // no runners, and nothing on GitHub stops them
	poolUnknown  = "unknown"  // no runners, and GitHub couldn't be asked why
)

// statusReport is what `ghsr status --json` prints. Scripts read it: add
// fields, but don't rename or remove them.
type statusReport struct {
	Config   string         `json:"config"`
	Image    statusImage    `json:"image"`
	Firewall bool           `json:"firewall"`
	Draining bool           `json:"draining"` // finishing jobs before a stop or restart
	Pools    []statusPool   `json:"pools"`
	Runners  []statusRunner `json:"runners"`
	// Notes say what couldn't be checked.
	Notes []string `json:"notes,omitempty"`
}

type statusImage struct {
	Ref           string `json:"ref"`
	Built         bool   `json:"built"`
	RunnerVersion string `json:"runner_version,omitempty"`
	Base          string `json:"base,omitempty"`
}

type statusPool struct {
	Name  string `json:"name"`
	Scope string `json:"scope"`
	Count int    `json:"count"` // runners the config asks for
	State string `json:"state"`
	// Reason says why there are no runners, for every state but serving and
	// draining.
	Reason string `json:"reason,omitempty"`
}

type statusRunner struct {
	Pool      string `json:"pool"`
	Name      string `json:"name"`
	ID        int64  `json:"id"`
	Scope     string `json:"scope"`
	Container string `json:"container"`
	State     string `json:"state"`
	Job       string `json:"job,omitempty"`
	// Since is when the job started for a busy runner, and when the
	// container started for any other. Absent if that isn't known.
	Since   *time.Time `json:"since,omitempty"`
	Seconds *int64     `json:"seconds,omitempty"` // from Since until now
}

func (a *app) statusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the runner image, what each runner is doing and why a pool has none",
		Long: `Shows the runner image and, for every runner on this machine, whether it is
idle or busy, which job it has and for how long. GitHub says which runners
are busy; job names come from the runners' own output. If GitHub can't be
reached, that output is all status uses, and it says so.

  starting   not connected to GitHub yet
  idle       waiting for a job
  busy       running a job
  stopping   the job is done and the container is being removed
  offline    running here, but GitHub doesn't see it
  unknown    GitHub couldn't be asked and the runner's output doesn't say

For a runner pool with no runners it asks GitHub whether the pool can be
served, and says why not if ghsr would pause it. During a drain (ghsr service
restart --drain) it says so and how many jobs are left.

With a background service installed, status uses the service's config unless
you pass -c.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			m, fromService := a.useServiceConfig(cmd)
			q := statusQuery{now: time.Now()}
			var err error
			if fromService {
				err = a.serviceStatusQuery(ctx, m, &q)
			} else {
				q.config, err = a.loadConfig()
				q.draining = a.draining()
			}
			if err != nil {
				return err
			}
			rep, err := a.status(ctx, q)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(a.out)
				enc.SetIndent("", "  ")
				enc.SetEscapeHTML(false)
				return enc.Encode(rep)
			}
			return a.printStatus(rep, fromService)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON, for scripts and monitoring")
	return cmd
}

// statusQuery is what `ghsr status` reports on.
type statusQuery struct {
	config   *config.Config
	now      time.Time
	draining bool
	// noGitHub, if set, is why GitHub isn't asked.
	noGitHub string
}

// serviceStatusQuery fills q for the installed service, which may run as
// another account than the caller.
func (a *app) serviceStatusQuery(ctx context.Context, m *service.Manager, q *statusQuery) error {
	h, err := a.hostInfo()
	if err != nil {
		return err
	}
	if runsAsCaller(h, m.Spec) {
		q.config, err = a.loadConfig()
	} else if q.config, err = a.serviceConfig(h, m.Spec); err == nil {
		// The config belongs to that account: it could point root at any
		// file as the credential and at any server to send it to.
		q.noGitHub = fmt.Sprintf("GitHub wasn't asked, because the service runs as %s; for the full picture run: sudo -u %s ghsr status", m.Spec.User, m.Spec.User)
	}
	if err != nil {
		return fmt.Errorf("%w\n(this is the config the installed service uses; pass -c to use another)", err)
	}
	if st, err := m.State(ctx); err == nil && st.Running {
		q.draining = isDraining(serviceDrainPaths(h, m.Spec), st.PID)
	}
	return nil
}

// draining reports whether a `ghsr up` this user started for the current
// config is draining.
func (a *app) draining() bool {
	own := owner(a.configPath)
	dir, err := stateDir()
	if err != nil {
		return false
	}
	pid, held := lockHolder(own)
	return held && isDraining([]string{drainPath(dir, own)}, pid)
}

func isDraining(paths []string, pid int) bool {
	_, state, _ := findDrain(paths, pid) // unreadable: don't know, so no
	return state == drainRunning || state == drainDone
}

// status gathers the report. Only Docker is essential: whatever GitHub or a
// runner's output can't tell becomes a note.
func (a *app) status(ctx context.Context, q statusQuery) (*statusReport, error) {
	c, now := q.config, q.now
	m := a.images(c)
	info, err := m.CurrentInfo(ctx)
	if err != nil {
		return nil, err
	}
	rep := &statusReport{
		Config:   a.configPath,
		Image:    statusImage{Ref: m.Current(), Built: info != nil, RunnerVersion: info[image.LabelRunnerVersion], Base: info[image.LabelBaseDigest]},
		Firewall: c.Network.FirewallEnabled(),
		Draining: q.draining,
		Runners:  []statusRunner{},
	}

	all, err := a.docker.ListManaged(ctx)
	if err != nil {
		return nil, err
	}
	own := owner(a.configPath)
	var cs []docker.Container
	scopes, serving := map[string]bool{}, map[string]bool{}
	for _, ct := range all {
		if ct.Labels[docker.LabelOwner] == own && ct.Labels[docker.LabelRole] == "job" {
			cs = append(cs, ct)
			scopes[ct.Labels[docker.LabelScope]] = true
			serving[ct.Labels[docker.LabelRunner]] = true
		}
	}
	slices.SortFunc(cs, func(x, y docker.Container) int {
		return cmp.Or(cmp.Compare(x.Labels[docker.LabelRunner], y.Labels[docker.LabelRunner]), cmp.Compare(len(x.Name), len(y.Name)), cmp.Compare(x.Name, y.Name))
	})

	// One client and one deadline for everything asked of GitHub.
	ghCtx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	var clientFor func(config.Runner) *github.Client
	if q.noGitHub != "" {
		rep.Notes = append(rep.Notes, q.noGitHub)
	} else if clientFor, err = a.clients(c); err != nil {
		clientFor = nil
		rep.Notes = append(rep.Notes, fmt.Sprintf("couldn't ask GitHub: %v", err))
	}
	var seen map[string]map[int64]github.Runner
	if clientFor != nil {
		var notes []string
		seen, notes = registered(ghCtx, c, clientFor, scopes)
		rep.Notes = append(rep.Notes, notes...)
	}
	for _, r := range c.Runners {
		p := statusPool{Name: r.Name, Scope: r.Scope(), Count: r.Count}
		p.State, p.Reason = poolState(ghCtx, r, clientFor, serving[r.Name], q.draining)
		rep.Pools = append(rep.Pools, p)
	}
	for _, ct := range cs {
		var job supervisor.JobLog
		if ct.Status != "created" {
			// Best effort: the container may have just been removed.
			_ = a.docker.Logs(ctx, ct.Name, func(l string) { job.Observe(l) })
		}
		scope := ct.Labels[docker.LabelScope]
		id, _ := strconv.ParseInt(ct.Labels[docker.LabelRunnerID], 10, 64)
		var gh *github.Runner
		list, asked := seen[scope]
		if r, ok := list[id]; ok {
			gh = &r
		}
		r := statusRunner{
			Pool: ct.Labels[docker.LabelRunner], Name: ct.Labels[docker.LabelRunnerName], ID: id,
			Scope: scope, Container: ct.Name,
			State: runnerState(ct, job, gh, asked, now),
		}
		if r.Name == "" { // started by a ghsr that didn't label it
			r.Name = ct.Name
			if gh != nil {
				r.Name = gh.Name
			}
		}
		since := ct.Started
		if r.State == stateBusy {
			r.Job, since = job.Job, job.Started
		}
		if !since.IsZero() {
			secs := max(0, int64(now.Sub(since).Seconds()))
			r.Since, r.Seconds = &since, &secs
		}
		rep.Runners = append(rep.Runners, r)
	}
	return rep, nil
}

// registered asks GitHub for the runners in each scope that has containers
// here, by ID. A scope that couldn't be asked is missing from the result
// and explained in a note.
func registered(ctx context.Context, c *config.Config, clientFor func(config.Runner) *github.Client, scopes map[string]bool) (map[string]map[int64]github.Runner, []string) {
	seen := map[string]map[int64]github.Runner{}
	var notes []string
	for _, r := range c.Runners {
		scope := r.Scope()
		if !scopes[scope] {
			continue
		}
		delete(scopes, scope) // pools can share one
		list, err := clientFor(r).ListRunners(ctx, scope)
		if err != nil {
			notes = append(notes, fmt.Sprintf("couldn't ask GitHub about %s, so this is what its runners' own output says: %v", scope, err))
			continue
		}
		seen[scope] = map[int64]github.Runner{}
		for _, x := range list {
			seen[scope][x.ID] = x
		}
	}
	return seen, notes
}

// poolState says what a pool is doing. A pool without runners is checked the
// way ghsr up checks it before serving (clientFor is nil if GitHub can't be
// asked), so the reason is the one that keeps it paused.
func poolState(ctx context.Context, r config.Runner, clientFor func(config.Runner) *github.Client, serving, draining bool) (state, reason string) {
	switch {
	case draining:
		return poolDraining, ""
	case serving:
		return poolServing, ""
	case clientFor == nil:
		return poolUnknown, "no runners, and GitHub couldn't be asked why"
	}
	if err := verifyRunner(ctx, clientFor(r), r); err != nil {
		return poolBlocked, strings.TrimPrefix(err.Error(), fmt.Sprintf("runner %q: ", r.Name))
	}
	return poolDown, "no runners, but nothing on GitHub blocks it now; ghsr up isn't running, or it is holding the pool because it was public (see ghsr logs)"
}

// runnerState combines the container, the runner's output and GitHub's view
// of it (gh is nil if GitHub doesn't list it; asked is false if GitHub
// couldn't be asked).
func runnerState(ct docker.Container, job supervisor.JobLog, gh *github.Runner, asked bool, now time.Time) string {
	young := ct.Started.IsZero() || now.Sub(ct.Started) < startGrace
	switch {
	case ct.Status == "created":
		return stateStarting
	case ct.Status != "running":
		return stateStopping
	case gh != nil && gh.Busy, job.Job != "" && job.Result == "":
		// Either is enough: GitHub's view can lag the runner's, and the
		// output may not parse. GitHub comes before the result because a
		// job can print a fake one, and must not look finished while it runs.
		return stateBusy
	case job.Result != "":
		return stateStopping
	case gh != nil && gh.Status == "online", !asked && job.Listening:
		return stateIdle
	case young:
		return stateStarting
	case asked:
		return stateOffline
	}
	return stateUnknown
}

func (a *app) printStatus(rep *statusReport, fromService bool) error {
	if fromService {
		fmt.Fprintf(a.out, "config:   %s (the service's)\n", rep.Config)
	}
	if rep.Image.Built {
		fmt.Fprintf(a.out, "image:    %s  runner %s  base %s\n", rep.Image.Ref, rep.Image.RunnerVersion, rep.Image.Base)
	} else {
		fmt.Fprintf(a.out, "image:    %s (not built yet; ghsr ships runner %s)\n", rep.Image.Ref, image.EmbeddedVersion())
	}
	fw := "on (inside each job's network namespace)"
	if !rep.Firewall {
		fw = "OFF: jobs can reach your LAN, this host and cloud metadata"
	}
	fmt.Fprintf(a.out, "firewall: %s\n", fw)
	for _, n := range rep.Notes {
		fmt.Fprintf(a.out, "note:     %s\n", n)
	}
	if rep.Draining {
		busy := 0
		for _, r := range rep.Runners {
			if r.State == stateBusy {
				busy++
			}
		}
		fmt.Fprintf(a.out, "draining: taking no new jobs; %d job(s) left to finish\n", busy)
	}
	for _, p := range rep.Pools {
		switch p.State {
		case poolBlocked:
			fmt.Fprintf(a.out, "pool %s: not serving: %s\n", p.Name, p.Reason)
		case poolDown, poolUnknown:
			fmt.Fprintf(a.out, "pool %s: %s\n", p.Name, p.Reason)
		}
	}
	if len(rep.Runners) == 0 {
		fmt.Fprintln(a.out, "no runner containers running")
		return nil
	}
	fmt.Fprintln(a.out)
	tw := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "POOL\tRUNNER\tSTATE\tJOB\tFOR")
	for _, r := range rep.Runners {
		age := "-"
		if r.Seconds != nil {
			age = shortDuration(time.Duration(*r.Seconds) * time.Second)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Pool, r.Name, r.State, cmp.Or(r.Job, "-"), age)
	}
	return tw.Flush()
}

// shortDuration is d to a precision worth reading: 45s, 4m, 2h05m, 3d4h.
func shortDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
}
