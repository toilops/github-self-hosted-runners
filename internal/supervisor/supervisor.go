// Package supervisor keeps a pool of ephemeral runners alive: for each slot
// it registers a just-in-time runner from the host, starts a fresh hardened
// container for exactly one job, and repeats.
package supervisor

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
)

// GitHub is the API surface the supervisor uses.
type GitHub interface {
	GenerateJITConfig(ctx context.Context, scope string, r github.JITRequest) (*github.JITRunner, error)
	DeleteRunner(ctx context.Context, scope string, id int64) error
	DeleteIdleRunner(ctx context.Context, scope string, id int64) error
	ListRunners(ctx context.Context, scope string) ([]github.Runner, error)
	RunnerGroupByName(ctx context.Context, org, name string) (*github.RunnerGroup, error)
	RunnerGroupByID(ctx context.Context, org string, id int64) (*github.RunnerGroup, error)
	RepoIsPrivate(ctx context.Context, repo string) (bool, error)
}

// Docker is the container surface the supervisor uses.
type Docker interface {
	EnsureNetwork(ctx context.Context, name, runner string) (docker.Network, error)
	Run(ctx context.Context, s docker.RunSpec, out io.Writer) (docker.Result, error)
	ListManaged(ctx context.Context) ([]docker.Container, error)
	RemoveForce(ctx context.Context, name string)
	StartSidecar(ctx context.Context, s docker.SidecarSpec) (*docker.Sidecar, error)
	RemoveVolumes(ctx context.Context, owner string) error
}

// Firewall confines one job's network namespace.
type Firewall interface {
	Secure(ctx context.Context, holder, image, network, gateway string, labels map[string]string) (jobNetwork string, cleanup func(), err error)
}

// Images keeps the runner image current.
type Images interface {
	Current() string
	Resolve(ctx context.Context) (string, error)
	ResolveDind(ctx context.Context) (runner, sidecar string, err error)
	CurrentVersion(ctx context.Context) (string, error)
	Latest(ctx context.Context, current string) (image.Candidate, error)
	Ensure(ctx context.Context, version string) (bool, error)
	Prune(ctx context.Context) ([]string, error)
}

// Supervisor runs every runner pool in a config.
type Supervisor struct {
	Config *config.Config
	// GitHubFor returns the API client for a runner (App tokens are scoped
	// per runner).
	GitHubFor func(r config.Runner) GitHub
	Docker    Docker
	Firewall  Firewall // nil only when network.firewall is false
	Images    Images
	Arch      string // x64 or arm64
	// Owner identifies this ghsr installation; it labels every container so
	// leftovers from a crash can be told apart from another instance's.
	Owner     string
	Log       *slog.Logger
	JobOutput io.Writer // each container's output, prefixed by its name

	// Drain, when closed, makes Run finish up without cancelling anything:
	// it registers no new runners, removes idle ones, and returns once the
	// busy ones finish their job. Nil means never.
	Drain <-chan struct{}

	// Version is the runner version to make sure is built at startup.
	Version string
	// Backoff after a failed job start. Tests shorten it.
	Backoff time.Duration
	// UpdateEvery, RetryEvery and RecheckEvery override the timers (tests).
	UpdateEvery  time.Duration
	RetryEvery   time.Duration
	RecheckEvery time.Duration
	// PublicHold overrides publicHold (tests).
	PublicHold time.Duration
	// ReleaseRetry is the first wait between attempts to remove an idle
	// runner while draining (tests).
	ReleaseRetry time.Duration
}

// NetworkName is the Docker network for a runner pool.
func NetworkName(runner string) string { return "ghsr-" + runner }

type pool struct {
	runner  config.Runner
	gh      GitHub
	groupID int64
	labels  []string
	network docker.Network
	name    string // network name
}

// ErrUnsafe means a pool would serve public repositories without
// allow_public.
var ErrUnsafe = errors.New("unsafe to serve")

// errHeld means a pool is safe to serve again, but was public too recently.
var errHeld = errors.New("it was public, so jobs from forks may still be queued for it; to resume now, cancel them on GitHub and restart ghsr")

// maxFailedChecks is how many visibility checks in a row may fail before a
// pool stops taking jobs: about 15 minutes.
const maxFailedChecks = 3

// publicHold is how long a pool that was public stays paused after it is
// first seen private again. A pull request from a fork may have queued a job
// for it meanwhile, and GitHub keeps one waiting for a self-hosted runner
// for up to 24 hours.
const publicHold = 25 * time.Hour

// Run serves every pool until ctx is cancelled, which cancels running jobs,
// or until a drain (see Drain) has finished. A pool that can't be served is
// paused and retried; Run fails if none can start. On return all containers
// are stopped and their registrations removed.
func (s *Supervisor) Run(ctx context.Context) error {
	// accept covers work that only matters while new jobs are wanted: it
	// ends when a drain starts, while ctx keeps running jobs alive.
	accept, stopAccepting := context.WithCancel(ctx)
	defer stopAccepting()
	go func() {
		select {
		case <-s.Drain:
			stopAccepting()
		case <-accept.Done():
		}
	}()
	err := s.run(ctx, accept)
	if err != nil && accept.Err() != nil && ctx.Err() == nil {
		// The drain interrupted startup: there was nothing to finish.
		s.Log.Debug("startup interrupted by a drain", "err", err)
		return nil
	}
	return err
}

func (s *Supervisor) run(ctx, accept context.Context) error {
	if s.Backoff == 0 {
		s.Backoff = 10 * time.Second
	}
	if err := s.cleanLeftovers(accept); err != nil {
		return err
	}
	buildFailed := false
	if s.Version != "" {
		if _, err := s.Images.Ensure(accept, s.Version); err != nil {
			cur, cerr := s.Images.CurrentVersion(accept)
			if cerr != nil || cur == "" {
				return err
			}
			buildFailed = true
			s.Log.Error("building the runner image failed; keeping the current one", "current", cur, "wanted", s.Version, "err", err)
		}
	}
	if _, err := s.Images.Resolve(accept); err != nil {
		return err
	}

	// One pool that can't start doesn't hold up the others: manage retries it.
	pools := make([]*pool, len(s.Config.Runners))
	errs := make([]error, len(s.Config.Runners))
	var preparing sync.WaitGroup
	for i, r := range s.Config.Runners {
		preparing.Go(func() { pools[i], errs[i] = s.prepare(accept, r) })
	}
	preparing.Wait()
	var ready *pool
	for i, p := range pools {
		if errs[i] == nil {
			ready = p
			break
		}
	}
	if ready == nil {
		for i, r := range s.Config.Runners {
			errs[i] = fmt.Errorf("runner %q: %w", r.Name, errs[i])
		}
		return errors.Join(errs...)
	}
	if err := s.preflight(accept, ready); err != nil {
		return err
	}

	var wg sync.WaitGroup
	for i, r := range s.Config.Runners {
		wg.Go(func() { s.manage(ctx, accept, r, pools[i], errs[i]) })
	}
	if every := s.updateInterval(); every > 0 || buildFailed {
		wg.Go(func() { s.autoUpdate(accept, every, buildFailed) })
	}
	wg.Wait()
	return nil
}

// cleanLeftovers removes containers a crashed run of this installation left
// behind, and refuses to start if another installation runs pools with the
// same names on this Docker (their container names would collide).
func (s *Supervisor) cleanLeftovers(ctx context.Context) error {
	cs, err := s.Docker.ListManaged(ctx)
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for _, r := range s.Config.Runners {
		ours[r.Name] = true
	}
	for _, c := range cs {
		switch {
		case c.Labels[docker.LabelOwner] == s.Owner:
			s.Log.Info("removing a container left by an earlier run", "runner", c.Labels[docker.LabelRunner], "container", c.Name)
			s.Docker.RemoveForce(ctx, c.Name)
		case ours[c.Labels[docker.LabelRunner]]:
			return fmt.Errorf("container %s for runner %q belongs to another ghsr instance on this Docker; stop that one first (or rename this runner)", c.Name, c.Labels[docker.LabelRunner])
		}
	}
	if err := s.Docker.RemoveVolumes(ctx, s.Owner); err != nil {
		s.Log.Warn("cleaning up after an earlier run", "err", err)
	}
	return nil
}

// preflight proves the firewall works on this Docker before any job runs:
// a firewall that can't be enforced stops ghsr rather than letting jobs run
// unfiltered.
func (s *Supervisor) preflight(ctx context.Context, p *pool) error {
	if s.Firewall == nil {
		s.Log.Warn("egress firewall is OFF (network.firewall: false): jobs can reach your LAN, this host and cloud metadata")
		return nil
	}
	img, err := s.Images.Resolve(ctx)
	if err != nil {
		return err
	}
	_, cleanup, err := s.Firewall.Secure(ctx, "ghsr-"+p.runner.Name+"-preflight", img, p.name, p.network.Gateway, s.labels(p, "net"))
	if err != nil {
		return fmt.Errorf("the egress firewall can't be applied on this Docker, so ghsr won't start: %w\nset network.firewall: false to run jobs without it (they can then reach your LAN)", err)
	}
	cleanup()
	return nil
}

func (s *Supervisor) updateInterval() time.Duration {
	if s.UpdateEvery > 0 {
		return s.UpdateEvery
	}
	switch s.Config.Image.AutoUpdate {
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	}
	return 0
}

func (s *Supervisor) prepare(ctx context.Context, r config.Runner) (*pool, error) {
	gh := s.GitHubFor(r)
	p := &pool{runner: r, gh: gh, groupID: 1, name: NetworkName(r.Name)}
	if r.Organization != "" {
		g, err := gh.RunnerGroupByName(ctx, r.Organization, r.RunnerGroup)
		if err != nil {
			return nil, err
		}
		p.groupID = g.ID
	}
	if err := s.checkSafe(ctx, p); err != nil {
		return nil, err
	}
	p.labels = Labels(s.Arch, r.Labels)
	n, err := s.Docker.EnsureNetwork(ctx, p.name, r.Name)
	if err != nil {
		return nil, err
	}
	p.network = n
	return p, nil
}

// checkSafe refuses a pool that public repositories could send jobs to,
// unless allow_public is set: anyone who can open a pull request could run
// code on this machine.
func (s *Supervisor) checkSafe(ctx context.Context, p *pool) error {
	if p.runner.AllowPublic {
		return nil
	}
	r := p.runner
	if r.Repository != "" {
		private, err := p.gh.RepoIsPrivate(ctx, r.Repository)
		if err != nil {
			return fmt.Errorf("checking %s: %w", r.Repository, err)
		}
		if !private {
			return fmt.Errorf("%w: %s is public; a pull request from a fork could run code on this machine (set allow_public: true only if you accept that)", ErrUnsafe, r.Repository)
		}
		return nil
	}
	g, err := p.gh.RunnerGroupByID(ctx, r.Organization, p.groupID)
	if err != nil {
		return fmt.Errorf("checking runner group %q: %w", r.RunnerGroup, err)
	}
	if g.AllowsPublicRepositories {
		return fmt.Errorf("%w: runner group %q in %s allows public repositories, so a pull request from a fork could run code on this machine; turn that off in the group's settings (or set allow_public: true)", ErrUnsafe, g.Name, r.Organization)
	}
	return nil
}

// manage serves one pool until ctx is cancelled or accept ends and its jobs
// have finished. While the pool can't be
// served (p is nil and err says why, or it became public) it is paused, and
// prepared again until that succeeds. Preparing includes the visibility
// check, so an error there keeps the pool paused. A pool that was public is
// held for a while longer; see publicHold.
func (s *Supervisor) manage(ctx, accept context.Context, r config.Runner, p *pool, err error) {
	log := s.Log.With("runner", r.Name)
	failures, cleaned := 0, false
	var wasPublic bool
	var heldUntil time.Time // zero until a check passes after wasPublic
	for {
		if err == nil {
			// Only once: a runner another machine has just registered for this
			// pool also looks offline until it connects.
			if !cleaned {
				s.removeOrphans(accept, p)
				cleaned = true
			}
			failures = 0
			err = s.serve(ctx, accept, p)
		}
		if accept.Err() != nil {
			return
		}
		failures++
		wait := s.recheckEvery()
		switch {
		case errors.Is(err, ErrUnsafe):
			wasPublic, heldUntil = true, time.Time{}
			log.Error("runner pool paused: not taking jobs", "err", err, "retry_in", wait)
		case errors.Is(err, errHeld):
			wait = min(wait, time.Until(heldUntil))
			log.Warn("runner pool still paused", "err", err, "resumes", heldUntil.Format(time.RFC3339))
		default:
			wait = s.backoff(failures, err)
			log.Error("runner pool paused: not taking jobs", "err", err, "retry_in", wait)
		}
		select {
		case <-accept.Done():
			return
		case <-time.After(wait):
		}
		p, err = s.prepare(accept, r)
		if err != nil {
			continue
		}
		if wasPublic && heldUntil.IsZero() {
			heldUntil = time.Now().Add(cmp.Or(s.PublicHold, publicHold))
		}
		if time.Now().Before(heldUntil) {
			err = errHeld
			continue
		}
		wasPublic, heldUntil = false, time.Time{}
		log.Info("runner pool resumed")
	}
}

// gate lets a pool's slots take jobs while it is open. Closing it ends the
// context they were given, which releases idle runners and leaves busy ones
// to finish. It closes for good when parent ends.
type gate struct {
	parent context.Context
	mu     sync.Mutex
	accept context.Context // nil while closed
	shut   context.CancelFunc
	opened chan struct{} // closed by the next open
}

func newGate(parent context.Context) *gate {
	g := &gate{parent: parent, opened: make(chan struct{})}
	g.open()
	return g
}

// open reports whether the gate was closed and now isn't.
func (g *gate) open() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.accept != nil || g.parent.Err() != nil {
		return false
	}
	g.accept, g.shut = context.WithCancel(g.parent)
	close(g.opened)
	g.opened = make(chan struct{})
	return true
}

// close reports whether the gate was open.
func (g *gate) close() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.accept == nil {
		return false
	}
	g.shut()
	g.accept = nil
	return true
}

// wait blocks until the gate is open and returns a context that ends when it
// closes, or nil once parent has ended.
func (g *gate) wait() context.Context {
	for g.parent.Err() == nil {
		g.mu.Lock()
		accept, opened := g.accept, g.opened
		g.mu.Unlock()
		if accept != nil {
			return accept
		}
		select {
		case <-g.parent.Done():
		case <-opened:
		}
	}
	return nil
}

// serve runs a pool's slots until ctx is cancelled, the pool becomes unsafe
// or draining ends, and returns once every slot has stopped. The visibility
// check goes on while jobs finish during a drain.
func (s *Supervisor) serve(ctx, draining context.Context, p *pool) error {
	ctx, stop := context.WithCancel(ctx)
	accept, stopAccepting := context.WithCancel(ctx)
	defer context.AfterFunc(draining, stopAccepting)()
	g := newGate(accept)
	defer g.close()
	var wg sync.WaitGroup
	for i := 1; i <= p.runner.Count; i++ {
		wg.Go(func() { s.slot(ctx, g, p, i) })
	}
	go func() {
		wg.Wait()
		stop() // the slots are done, so there is nothing left to watch
	}()
	err := s.watch(ctx, g, p)
	stop()
	wg.Wait()
	return err
}

func (s *Supervisor) recheckEvery() time.Duration {
	if s.RecheckEvery > 0 {
		return s.RecheckEvery
	}
	return 5 * time.Minute
}

// watch re-checks a pool's visibility every few minutes. It returns an
// ErrUnsafe error once the pool became public, or nil when ctx is cancelled.
// When maxFailedChecks in a row fail it closes the gate, because the pool may
// be public by now, and opens it again after a check passes.
func (s *Supervisor) watch(ctx context.Context, g *gate, p *pool) error {
	log := s.Log.With("runner", p.runner.Name)
	failed := 0
	t := time.NewTicker(s.recheckEvery())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		err := s.checkSafe(ctx, p)
		if errors.Is(err, ErrUnsafe) {
			log.Error("stopping runner pool", "err", err)
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			failed = 0
			if g.open() {
				log.Info("runner pool resumed")
			}
			continue
		}
		failed++
		if failed < maxFailedChecks {
			log.Warn("could not re-check visibility", "err", err)
			continue
		}
		g.close()
		log.Error("runner pool paused: taking no new jobs until its visibility can be checked; running jobs finish", "err", err, "failed_checks", failed)
	}
}

// backoff is how long to wait after the nth failure in a row, or as long as
// GitHub asks when err is a rate limit.
func (s *Supervisor) backoff(failures int, err error) time.Duration {
	if d, ok := github.RateLimited(err); ok {
		return min(d, time.Hour)
	}
	return min(s.Backoff*time.Duration(1<<min(failures-1, 5)), 5*time.Minute)
}

// removeOrphans deletes offline registrations of this pool left by a crash
// (a killed ghsr can't deregister). Best effort.
func (s *Supervisor) removeOrphans(ctx context.Context, p *pool) {
	rs, err := p.gh.ListRunners(ctx, p.runner.Scope())
	if err != nil {
		s.Log.Debug("listing runners for cleanup", "runner", p.runner.Name, "err", err)
		return
	}
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(p.runner.Name) + `-[0-9a-f]{8}$`)
	for _, r := range rs {
		if r.Status == "offline" && !r.Busy && re.MatchString(r.Name) {
			if err := p.gh.DeleteRunner(ctx, p.runner.Scope(), r.ID); err == nil {
				s.Log.Info("removed an offline runner left by an earlier run", "runner", p.runner.Name, "name", r.Name)
			}
		}
	}
}

// Labels are the runner's labels: self-hosted, linux, the architecture and
// the configured extras, de-duplicated in order.
func Labels(arch string, extra []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range append([]string{"self-hosted", "linux", arch}, extra...) {
		if k := strings.ToLower(l); l != "" && !seen[k] {
			seen[k] = true
			out = append(out, l)
		}
	}
	return out
}

func (s *Supervisor) labels(p *pool, role string) map[string]string {
	return map[string]string{
		docker.LabelManaged: "true",
		docker.LabelOwner:   s.Owner,
		docker.LabelRunner:  p.runner.Name,
		docker.LabelScope:   p.runner.Scope(),
		docker.LabelRole:    role,
	}
}

// slot runs one runner after another while the gate is open, until it closes
// for good.
func (s *Supervisor) slot(ctx context.Context, g *gate, p *pool, n int) {
	container := fmt.Sprintf("ghsr-%s-%d", p.runner.Name, n)
	log := s.Log.With("runner", p.runner.Name, "slot", n)
	failures := 0
	for {
		accept := g.wait()
		if accept == nil {
			return
		}
		err := s.once(ctx, accept, p, container, log)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			failures = 0
			continue
		}
		if accept.Err() != nil {
			if !errors.Is(err, context.Canceled) {
				log.Error("runner failed", "err", err)
			}
			continue
		}
		failures++
		wait := s.backoff(failures, err)
		log.Error("runner failed", "err", err, "retry_in", wait)
		select {
		case <-accept.Done():
		case <-time.After(wait):
		}
	}
}

// once registers one runner and runs one container to completion. If accept
// ends first, an idle runner is removed and a busy one finishes its job.
func (s *Supervisor) once(ctx, accept context.Context, p *pool, container string, log *slog.Logger) error {
	var img, sidecarImg string
	var err error
	if p.runner.DockerDind() {
		img, sidecarImg, err = s.Images.ResolveDind(ctx)
	} else {
		img, err = s.Images.Resolve(ctx)
	}
	if err != nil {
		return err
	}
	jobNet := p.name
	if s.Firewall != nil {
		n, cleanup, err := s.Firewall.Secure(ctx, container+"-net", img, p.name, p.network.Gateway, s.labels(p, "net"))
		if err != nil {
			return fmt.Errorf("firewall: %w", err)
		}
		defer cleanup()
		jobNet = n
	}
	// Before registering: a runner that can't offer Docker takes no jobs.
	var sidecar *docker.Sidecar
	if p.runner.DockerDind() {
		sidecar, jobNet, err = s.startSidecar(ctx, p, container+"-docker", sidecarImg, jobNet)
		if err != nil {
			return fmt.Errorf("docker: dind: %w", err)
		}
		defer func() {
			if err := sidecar.Remove(); err != nil {
				log.Error("cleaning up the job's Docker daemon", "err", err)
			}
		}()
	}

	if accept.Err() != nil {
		return nil
	}
	reg, err := s.register(ctx, accept, p)
	if err != nil {
		return err
	}
	log.Info("registered ephemeral runner", "name", reg.Name, "id", reg.ID, "labels", strings.Join(p.labels, ","))

	labels := s.labels(p, "job")
	labels[docker.LabelRunnerID] = strconv.FormatInt(reg.ID, 10)
	labels[docker.LabelRunnerName] = reg.Name
	res := p.runner.Resources
	spec := docker.RunSpec{
		Name:        container,
		Image:       img,
		Network:     jobNet,
		Labels:      labels,
		Env:         map[string]string{"GHSR_JIT_CONFIG": reg.JITConfig},
		CPUs:        res.CPUs,
		Memory:      res.Memory,
		TmpSize:     res.TmpSize,
		PidsLimit:   res.PidsLimit,
		Disk:        res.Disk,
		MaxDuration: res.MaxJob(),
	}
	if sidecar != nil {
		spec.Volumes = sidecar.Volumes
		spec.DockerHost = docker.SidecarHost
	}
	var job JobLog
	out := &prefixWriter{w: s.JobOutput, prefix: container + " | ", line: func(l string) {
		if job.Observe(l) {
			log.Info("job started", "name", reg.Name, "id", reg.ID, "job", job.Job)
		}
	}}
	// jobCtx also ends when a drain has removed this runner while idle, or
	// when its Docker daemon died: such a runner must not take a job, or go on
	// with one. The slot then starts again with a new daemon.
	jobCtx, stopJob := context.WithCancelCause(ctx)
	defer stopJob(nil)
	if sidecar != nil {
		go func() {
			if err := sidecar.Wait(jobCtx); err != nil {
				stopJob(fmt.Errorf("the job's Docker daemon stopped: %w", err))
			}
		}()
	}
	released := make(chan bool, 1)
	go func() {
		ok := s.releaseIdle(jobCtx, accept, p, reg.ID, log)
		if ok {
			stopJob(nil)
		}
		released <- ok
	}()
	result, runErr := s.Docker.Run(jobCtx, spec, out)
	out.Flush()
	stopJob(nil) // no effect if the daemon died first
	wasIdle := <-released
	var daemonErr error
	if err := context.Cause(jobCtx); ctx.Err() == nil && !errors.Is(err, context.Canceled) {
		daemonErr = err
	}
	if job.Job != "" {
		log = log.With("job", job.Job)
	}

	// A clean exit means the job ran and GitHub removed the ephemeral
	// registration. Anything else (a crash, a stop, a timeout) may leave it.
	if !wasIdle && (result.ExitCode != 0 || runErr != nil || result.TimedOut || ctx.Err() != nil || daemonErr != nil) {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if err := p.gh.DeleteRunner(dctx, p.runner.Scope(), reg.ID); err != nil && !github.IsStatus(err, http.StatusUnprocessableEntity) {
			log.Warn("could not remove runner registration", "id", reg.ID, "err", err)
		}
		cancel()
	}
	switch {
	case daemonErr != nil:
		err = daemonErr
	case runErr != nil:
		err = fmt.Errorf("container: %w", runErr)
	case wasIdle:
		log.Info("removed idle runner", "id", reg.ID)
		return nil
	case ctx.Err() != nil:
		log.Info("stopped", "id", reg.ID)
		return nil
	case result.TimedOut:
		err = fmt.Errorf("job exceeded resources.max_job_duration (%s) and was stopped", res.MaxJobDuration)
	case result.ExitCode != 0:
		err = fmt.Errorf("container exited with status %d", result.ExitCode)
	}
	if err != nil {
		if job.Job != "" {
			err = fmt.Errorf("job %q on %s: %w", job.Job, reg.Name, err)
		}
		return err
	}
	// The container exits cleanly whether the job passed or failed; only the
	// runner's own output says which.
	attrs := []any{"name", reg.Name, "id", reg.ID}
	if job.Result != "" {
		attrs = append(attrs, "result", job.Result, "took", job.Finished.Sub(job.Started))
	}
	log.Info("job finished", attrs...)
	return nil
}

// startSidecar starts one job's Docker daemon on jobNet and returns the
// network the job must join. The two share a network namespace, so ports
// that containers publish are on the job's localhost, as on GitHub-hosted
// runners. With the firewall on that is the holder's namespace, whose rules
// then apply to everything the daemon and its containers send.
func (s *Supervisor) startSidecar(ctx context.Context, p *pool, name, img, jobNet string) (*docker.Sidecar, string, error) {
	res := p.runner.Resources
	sc, err := s.Docker.StartSidecar(ctx, docker.SidecarSpec{
		Name:      name,
		Image:     img,
		Network:   jobNet,
		Labels:    s.labels(p, "docker"),
		CPUs:      res.CPUs,
		Memory:    res.Memory,
		PidsLimit: res.PidsLimit,

		MaxDuration: res.MaxJob(),
	})
	if err != nil {
		return nil, "", err
	}
	if s.Firewall == nil {
		jobNet = "container:" + name
	}
	return sc, jobNet, nil
}

// releaseIdle waits for a drain, then deletes the runner's registration and
// reports whether it did, so its container can be stopped. GitHub decides:
// it refuses (422) to delete a runner that has a job, so a job assigned
// just as the drain starts is never lost. Until GitHub answers, the runner
// is assumed busy. It returns false when ctx ends (the container exited, or
// a stop).
func (s *Supervisor) releaseIdle(ctx, accept context.Context, p *pool, id int64, log *slog.Logger) bool {
	select {
	case <-ctx.Done():
		return false
	case <-accept.Done():
	}
	wait := s.ReleaseRetry
	if wait == 0 {
		wait = 2 * time.Second
	}
	for ctx.Err() == nil {
		err := p.gh.DeleteIdleRunner(ctx, p.runner.Scope(), id)
		if err == nil {
			return true
		}
		if github.IsStatus(err, http.StatusNotFound) && s.unregistered(ctx, p, id) {
			return true
		}
		if github.IsStatus(err, http.StatusUnprocessableEntity) {
			log.Info("waiting for a running job to finish", "id", id)
			return false
		}
		if ctx.Err() != nil {
			return false
		}
		next := wait
		if d, ok := github.RateLimited(err); ok {
			next = d
		}
		log.Warn("could not tell whether the runner is idle; trying again", "id", id, "err", err, "retry_in", next)
		select {
		case <-ctx.Done():
		case <-time.After(next):
		}
		wait = min(wait*2, time.Minute)
	}
	return false
}

// unregistered reports whether GitHub lists the pool's runners without this
// one. A 404 alone doesn't mean that: it is also the answer when the
// credential can no longer see the repository, while a job may be running.
func (s *Supervisor) unregistered(ctx context.Context, p *pool, id int64) bool {
	rs, err := p.gh.ListRunners(ctx, p.runner.Scope())
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(rs, func(r github.Runner) bool { return r.ID == id })
}

// register asks for a JIT config, with a fresh name per attempt: the call
// creates a runner, so retrying under the same name after a lost response
// would conflict. An orphan from a lost response stays offline until the
// next start removes it, or GitHub does within a day.
func (s *Supervisor) register(ctx, accept context.Context, p *pool) (*github.JITRunner, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		req := github.JITRequest{
			Name:          p.runner.Name + "-" + randomSuffix(),
			RunnerGroupID: p.groupID,
			Labels:        p.labels,
			WorkFolder:    "_work",
		}
		reg, err := p.gh.GenerateJITConfig(ctx, p.runner.Scope(), req)
		if err == nil {
			if reg.Name == "" {
				reg.Name = req.Name
			}
			return reg, nil
		}
		lastErr = err
		if _, ok := github.RateLimited(err); ok {
			return nil, fmt.Errorf("registering a runner in %s: rate limited by GitHub: %w", p.runner.Scope(), err)
		}
		var apiErr *github.APIError
		if errors.As(err, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden || apiErr.Status == http.StatusNotFound) {
			return nil, fmt.Errorf("registering a runner in %s: %w%s", p.runner.Scope(), err, p.runner.PermissionHint())
		}
		select {
		case <-accept.Done():
			return nil, accept.Err()
		case <-time.After(time.Duration(attempt) * s.Backoff / 2):
		}
	}
	return nil, fmt.Errorf("registering a runner in %s: %w", p.runner.Scope(), lastErr)
}

// autoUpdate checks for a newer runner release on a timer (sooner after a
// failure) and rebuilds the image; the next job of every slot starts from
// it, and old images are pruned. With every 0 (updates are off) it only
// retries the failed startup build, until that works.
func (s *Supervisor) autoUpdate(ctx context.Context, every time.Duration, failed bool) {
	retry := s.RetryEvery
	if retry == 0 {
		retry = time.Hour
	}
	update := s.updateOnce
	if every == 0 {
		update = func(ctx context.Context) error { return s.ensure(ctx, s.Version) }
	} else {
		retry = min(every, retry)
	}
	wait := every
	if failed {
		wait = retry
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = every
		if err := update(ctx); err != nil && ctx.Err() == nil {
			wait = retry
			s.Log.Error("runner image update failed; keeping the current image", "err", err, "retry_in", wait)
		} else if every == 0 {
			return
		}
	}
}

func (s *Supervisor) updateOnce(ctx context.Context) error {
	cur, err := s.Images.CurrentVersion(ctx)
	if err != nil {
		return err
	}
	c, err := s.Images.Latest(ctx, cur)
	if err != nil {
		return err
	}
	if c.Note != "" {
		s.Log.Info("runner update check", "note", c.Note)
	}
	// Also when the version is unchanged: an earlier build may have failed,
	// for the version this ghsr ships or for the Docker sidecar.
	v := c.Version
	if v == "" {
		v = cur
	}
	if s.Version != "" && image.CompareVersions(s.Version, v) > 0 {
		v = s.Version
	}
	return s.ensure(ctx, v)
}

func (s *Supervisor) ensure(ctx context.Context, version string) error {
	built, err := s.Images.Ensure(ctx, version)
	if err != nil {
		return err
	}
	if built {
		s.Log.Info("runner image updated; new jobs use it", "version", version)
		if removed, err := s.Images.Prune(ctx); err == nil && len(removed) > 0 {
			s.Log.Info("removed old runner images", "images", strings.Join(removed, ","))
		}
	}
	return nil
}

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
