package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
)

type fakeGitHub struct {
	mu          sync.Mutex
	public      bool
	groupPublic bool
	// visibilityErr fails RepoIsPrivate; checks counts its calls.
	visibilityErr error
	checks        int
	jitErrs       []error // returned in order before succeeding
	requests      []github.JITRequest
	scopes        []string
	deleted       []int64
	nextID        int64
	runners       []github.Runner
	jitPrefix     string
	deleteErrs    map[int64][]error // per runner, returned in order before succeeding
}

func (f *fakeGitHub) GenerateJITConfig(_ context.Context, scope string, r github.JITRequest) (*github.JITRunner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
	f.scopes = append(f.scopes, scope)
	if len(f.jitErrs) > 0 {
		err := f.jitErrs[0]
		f.jitErrs = f.jitErrs[1:]
		return nil, err
	}
	f.nextID++
	return &github.JITRunner{ID: f.nextID, Name: r.Name, JITConfig: f.jitPrefix + "jit-" + r.Name}, nil
}
func (f *fakeGitHub) DeleteRunner(_ context.Context, _ string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if errs := f.deleteErrs[id]; len(errs) > 0 {
		f.deleteErrs[id] = errs[1:]
		return errs[0]
	}
	f.deleted = append(f.deleted, id)
	return nil
}
func (f *fakeGitHub) DeleteIdleRunner(ctx context.Context, scope string, id int64) error {
	return f.DeleteRunner(ctx, scope, id)
}
func (f *fakeGitHub) ListRunners(context.Context, string) ([]github.Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runners, nil
}
func (f *fakeGitHub) RunnerGroupByName(_ context.Context, _, name string) (*github.RunnerGroup, error) {
	if name == "CI" {
		return &github.RunnerGroup{ID: 7, Name: name}, nil
	}
	return &github.RunnerGroup{ID: 1, Name: name}, nil
}
func (f *fakeGitHub) RunnerGroupByID(_ context.Context, _ string, id int64) (*github.RunnerGroup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &github.RunnerGroup{ID: id, Name: "g", AllowsPublicRepositories: f.groupPublic}, nil
}
func (f *fakeGitHub) RepoIsPrivate(context.Context, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks++
	return !f.public, f.visibilityErr
}

type fakeDocker struct {
	mu      sync.Mutex
	runs    []docker.RunSpec
	codes   []int // exit codes in order; then block until ctx is done
	managed []docker.Container
	removed []string
	finish  chan struct{} // when closed, waiting containers exit 0

	sidecars     []docker.SidecarSpec
	sidecarErr   error
	sidecarsGone int
	daemonDies   chan struct{} // closing it ends every sidecar
	volumesOf    []string      // owners whose volumes were cleaned up
}

func (d *fakeDocker) StartSidecar(_ context.Context, s docker.SidecarSpec) (*docker.Sidecar, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sidecarErr != nil {
		return nil, d.sidecarErr
	}
	d.sidecars = append(d.sidecars, s)
	return &docker.Sidecar{
		Volumes: map[string]string{"vol": "/home/runner/_work"},
		Wait: func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return nil
			case <-d.daemonDies:
				return errors.New("out of memory")
			}
		},
		Remove: func() error { d.mu.Lock(); d.sidecarsGone++; d.mu.Unlock(); return nil },
	}, nil
}

func (d *fakeDocker) RemoveVolumes(_ context.Context, owner string) error {
	d.volumesOf = append(d.volumesOf, owner)
	return nil
}

func (d *fakeDocker) EnsureNetwork(context.Context, string, string) (docker.Network, error) {
	return docker.Network{Subnet: "172.30.0.0/16", Gateway: "172.30.0.1"}, nil
}
func (d *fakeDocker) ListManaged(context.Context) ([]docker.Container, error) { return d.managed, nil }
func (d *fakeDocker) RemoveForce(_ context.Context, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removed = append(d.removed, name)
}
func (d *fakeDocker) Run(ctx context.Context, s docker.RunSpec, out io.Writer) (docker.Result, error) {
	d.mu.Lock()
	d.runs = append(d.runs, s)
	code := -1
	if len(d.codes) > 0 {
		code, d.codes = d.codes[0], d.codes[1:]
	}
	d.mu.Unlock()
	io.WriteString(out, "hello from "+s.Name+"\n")
	if code >= 0 {
		return docker.Result{ExitCode: code}, nil
	}
	select {
	case <-ctx.Done():
		return docker.Result{ExitCode: 143}, nil
	case <-d.finish:
		return docker.Result{}, nil
	}
}
func (d *fakeDocker) nRuns() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.runs)
}

type fakeImages struct {
	mu        sync.Mutex
	current   string
	ensureErr error
	latest    string
	pruned    int
}

func (*fakeImages) Current() string { return "localhost/ghsr-runner:current" }
func (f *fakeImages) Resolve(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.current == "" {
		return "", errors.New("runner image missing")
	}
	return "sha256:" + f.current, nil
}
func (f *fakeImages) ResolveDind(ctx context.Context) (string, string, error) {
	id, err := f.Resolve(ctx)
	return id, id + "-dind", err
}
func (f *fakeImages) CurrentVersion(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current, nil
}
func (f *fakeImages) Latest(context.Context, string) (image.Candidate, error) {
	return image.Candidate{Version: f.latest}, nil
}
func (f *fakeImages) Ensure(_ context.Context, v string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ensureErr != nil {
		return false, f.ensureErr
	}
	built := f.current != v
	f.current = v
	return built, nil
}
func (f *fakeImages) Prune(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruned++
	return []string{"old"}, nil
}

type fakeFirewall struct {
	mu      sync.Mutex
	holders []string
	cleaned int
	err     error
}

func (f *fakeFirewall) Secure(_ context.Context, holder, _, _, _ string, _ map[string]string) (string, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", nil, f.err
	}
	f.holders = append(f.holders, holder)
	return "container:" + holder, func() { f.mu.Lock(); f.cleaned++; f.mu.Unlock() }, nil
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(b)
}

func newSupervisor(t *testing.T, yaml string, gh *fakeGitHub, d *fakeDocker) (*Supervisor, *strings.Builder) {
	t.Helper()
	c, err := config.Parse([]byte("auth: {token: {env: X}}\nimage: {auto_update: off}\n" + yaml))
	if err != nil {
		t.Fatal(err)
	}
	out := &strings.Builder{}
	return &Supervisor{
		Config:    c,
		GitHubFor: func(config.Runner) GitHub { return gh },
		Docker:    d,
		Firewall:  &fakeFirewall{},
		Images:    &fakeImages{current: "2.339.0"},
		Arch:      "x64",
		Owner:     "me",
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		JobOutput: &syncWriter{w: out},
		Backoff:   time.Millisecond,
	}, out
}

// runUntil runs the supervisor until cond holds (or a timeout), then stops it.
func runUntil(t *testing.T, s *Supervisor, cond func() bool) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case err := <-done:
			cancel()
			return err
		case <-deadline:
			cancel()
			t.Fatal("timed out")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	return <-done
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func TestJobsLoopAndCleanup(t *testing.T) {
	gh := &fakeGitHub{}
	// Job 1 succeeds (GitHub removes it), job 2 crashes, job 3 is stopped.
	d := &fakeDocker{codes: []int{0, 1}}
	s, out := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [myfood, Linux], resources: {disk: 20g}}]", gh, d)
	fw := s.Firewall.(*fakeFirewall)
	if err := runUntil(t, s, func() bool { return d.nRuns() >= 3 }); err != nil {
		t.Fatal(err)
	}
	if got := len(gh.requests); got != 3 {
		t.Fatalf("%d registrations", got)
	}
	r := gh.requests[0]
	if strings.Join(r.Labels, ",") != "self-hosted,linux,x64,myfood" || r.RunnerGroupID != 1 || !strings.HasPrefix(r.Name, "ui-") {
		t.Errorf("request %+v", r)
	}
	if gh.scopes[0] != "repos/octo/ui" {
		t.Errorf("scope %s", gh.scopes[0])
	}
	names := map[string]bool{}
	for _, r := range gh.requests {
		names[r.Name] = true
	}
	if len(names) != 3 {
		t.Error("runner names reused")
	}
	if fmt.Sprint(gh.deleted) != "[2 3]" {
		t.Errorf("deleted %v", gh.deleted)
	}
	spec := d.runs[0]
	if spec.Env["GHSR_JIT_CONFIG"] != "jit-"+gh.requests[0].Name || spec.Image != "sha256:2.339.0" || spec.Network != "container:ghsr-ui-1-net" {
		t.Errorf("spec %+v", spec)
	}
	if spec.Labels[docker.LabelRunnerID] != "1" || spec.Labels[docker.LabelOwner] != "me" || spec.Labels[docker.LabelRole] != "job" || spec.Disk != "20g" || spec.MaxDuration != 6*time.Hour {
		t.Errorf("spec %+v", spec)
	}
	// preflight + one holder per job, each cleaned up.
	if len(fw.holders) != 4 || fw.holders[0] != "ghsr-ui-preflight" || fw.cleaned != 4 {
		t.Errorf("holders %v cleaned %d", fw.holders, fw.cleaned)
	}
	if !strings.Contains(out.String(), "ghsr-ui-1 | hello from ghsr-ui-1") {
		t.Errorf("output %q", out.String())
	}
}

func TestFirewallFailsClosed(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", gh, d)
	s.Firewall = &fakeFirewall{err: errors.New("no iptables")}
	err := s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "network.firewall: false") {
		t.Fatalf("err = %v", err)
	}
	if len(gh.requests) != 0 || len(d.runs) != 0 {
		t.Error("ran a job without the firewall")
	}
}

func TestFirewallOffStillRuns(t *testing.T) {
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "network: {firewall: false}\nrunners: [{name: ui, repository: octo/ui, labels: [x]}]", &fakeGitHub{}, d)
	s.Firewall = nil
	if err := runUntil(t, s, func() bool { return d.nRuns() >= 1 }); err != nil {
		t.Fatal(err)
	}
	if d.runs[0].Network != "ghsr-ui" {
		t.Errorf("network %q", d.runs[0].Network)
	}
	if len(d.sidecars) != 0 || d.runs[0].Volumes != nil || d.runs[0].DockerHost != "" {
		t.Error("Docker in a pool that didn't ask for it")
	}
}

func TestDockerDind(t *testing.T) {
	const pools = "runners: [{name: ui, repository: octo/ui, labels: [x], docker: dind, resources: {memory: 3g}}]"
	for name, tc := range map[string]struct {
		firewall Firewall
		sidecar  string // network the sidecar joins
		job      string
	}{
		"firewall":    {&fakeFirewall{}, "container:ghsr-ui-1-net", "container:ghsr-ui-1-net"},
		"no firewall": {nil, "ghsr-ui", "container:ghsr-ui-1-docker"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &fakeDocker{codes: []int{0}}
			s, _ := newSupervisor(t, pools, &fakeGitHub{}, d)
			s.Firewall = tc.firewall
			if err := runUntil(t, s, func() bool { return d.nRuns() >= 2 }); err != nil {
				t.Fatal(err)
			}
			if len(d.sidecars) != 2 || d.sidecarsGone != 2 {
				t.Fatalf("%d sidecars for 2 jobs, %d removed", len(d.sidecars), d.sidecarsGone)
			}
			sc, job := d.sidecars[0], d.runs[0]
			if sc.Name != "ghsr-ui-1-docker" || sc.Image != "sha256:2.339.0-dind" || sc.Network != tc.sidecar || sc.Memory != "3g" || sc.Labels[docker.LabelRole] != "docker" || sc.Labels[docker.LabelOwner] != "me" {
				t.Errorf("sidecar %+v", sc)
			}
			if job.Network != tc.job || job.Volumes["vol"] != "/home/runner/_work" || job.DockerHost != docker.SidecarHost || job.Env["DOCKER_HOST"] != "" {
				t.Errorf("job %+v", job)
			}
		})
	}
}

// A runner whose daemon dies while it waits for a job is stopped and
// deregistered, whether or not the container exits cleanly.
func TestDockerDaemonDies(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{daemonDies: make(chan struct{})}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x], docker: dind}]", gh, d)
	p := &pool{runner: s.Config.Runners[0], gh: gh, name: "ghsr-ui"}
	done := make(chan error, 1)
	go func() { done <- s.once(context.Background(), context.Background(), p, "ghsr-ui-1", s.Log) }()
	for d.nRuns() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(d.daemonDies)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "Docker daemon stopped: out of memory") {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the runner outlived its Docker daemon")
	}
	if len(gh.deleted) != 1 || d.sidecarsGone != 1 {
		t.Errorf("deregistered %v, %d sidecars removed", gh.deleted, d.sidecarsGone)
	}
}

func TestNoDockerNoRegistration(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{sidecarErr: errors.New("no user namespaces")}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x], docker: dind}]", gh, d)
	p := &pool{runner: s.Config.Runners[0], gh: gh, name: "ghsr-ui"}
	fw := s.Firewall.(*fakeFirewall)
	if err := s.once(context.Background(), context.Background(), p, "ghsr-ui-1", s.Log); err == nil || !strings.Contains(err.Error(), "no user namespaces") {
		t.Fatalf("err = %v", err)
	}
	if len(gh.requests) != 0 || len(d.runs) != 0 || fw.cleaned != 1 {
		t.Errorf("%d registrations, %d jobs, %d holders cleaned", len(gh.requests), len(d.runs), fw.cleaned)
	}
}

func TestOrgRunnersUseGroupAndCount(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "runners: [{name: org, organization: octo, runner_group: CI, count: 3, labels: [x]}]", gh, d)
	if err := runUntil(t, s, func() bool { return d.nRuns() == 3 }); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, r := range d.runs {
		names[r.Name] = true
	}
	if len(names) != 3 {
		t.Errorf("container names %v", names)
	}
	for i, r := range gh.requests {
		if r.RunnerGroupID != 7 || gh.scopes[i] != "orgs/octo" {
			t.Errorf("request %+v scope %s", r, gh.scopes[i])
		}
	}
}

func TestPublicRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		gh   *fakeGitHub
		yaml string
	}{
		"public repo":         {&fakeGitHub{public: true}, "runners: [{name: ui, repository: octo/ui, labels: [x]}]"},
		"group allows public": {&fakeGitHub{groupPublic: true}, "runners: [{name: org, organization: octo, labels: [x]}]"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newSupervisor(t, tc.yaml, tc.gh, &fakeDocker{})
			if err := s.Run(context.Background()); !errors.Is(err, ErrUnsafe) {
				t.Fatalf("err = %v", err)
			}
			s.Config.Runners[0].AllowPublic = true
			if _, err := s.prepare(context.Background(), s.Config.Runners[0]); err != nil {
				t.Fatalf("allow_public: %v", err)
			}
		})
	}
}

func TestPoolPausesWhilePublic(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{} // runners wait for jobs until cancelled
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", gh, d)
	s.RecheckEvery = 5 * time.Millisecond
	s.UpdateEvery = time.Hour // auto-update on, as by default
	set := func(public bool, err error) {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		gh.public, gh.visibilityErr = public, err
	}
	// checks waits for n more visibility checks.
	checks := func(n int) {
		t.Helper()
		gh.mu.Lock()
		want := gh.checks + n
		gh.mu.Unlock()
		waitFor(t, func() bool { gh.mu.Lock(); defer gh.mu.Unlock(); return gh.checks >= want })
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	waitFor(t, func() bool { return d.nRuns() == 1 })

	// While paused, another machine registers a runner for the same pool.
	gh.mu.Lock()
	gh.runners = []github.Runner{{ID: 99, Name: "ui-0a1b2c3d", Status: "offline"}}
	gh.mu.Unlock()
	set(true, nil)
	waitFor(t, func() bool { gh.mu.Lock(); defer gh.mu.Unlock(); return len(gh.deleted) == 1 })
	checks(3)
	// Not knowing isn't the same as private.
	set(false, errors.New("GitHub is down"))
	checks(3)
	if n := d.nRuns(); n != 1 {
		t.Fatalf("%d runs while paused, want 1", n)
	}

	set(false, nil)
	waitFor(t, func() bool { return d.nRuns() == 2 })
	// An error while serving doesn't pause the pool.
	set(false, errors.New("GitHub is down"))
	checks(3)
	gh.mu.Lock()
	if len(gh.deleted) != 1 {
		t.Errorf("a failed re-check stopped the pool, or resuming deleted another machine's runner: %v", gh.deleted)
	}
	gh.mu.Unlock()

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBadPoolDoesNotStopOthers(t *testing.T) {
	bad, good := &fakeGitHub{public: true}, &fakeGitHub{}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "runners: [{name: bad, repository: octo/bad, labels: [x]}, {name: good, repository: octo/good, labels: [y]}]", good, d)
	s.GitHubFor = func(r config.Runner) GitHub {
		if r.Name == "bad" {
			return bad
		}
		return good
	}
	s.RecheckEvery = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	waitFor(t, func() bool { return d.nRuns() == 1 })
	waitFor(t, func() bool { bad.mu.Lock(); defer bad.mu.Unlock(); return bad.checks >= 3 })
	d.mu.Lock()
	if len(d.runs) != 1 || d.runs[0].Name != "ghsr-good-1" {
		t.Errorf("runs %+v", d.runs)
	}
	d.mu.Unlock()
	// The firewall check used the pool that could start.
	fw := s.Firewall.(*fakeFirewall)
	fw.mu.Lock()
	if fw.holders[0] != "ghsr-good-preflight" {
		t.Errorf("holders %v", fw.holders)
	}
	fw.mu.Unlock()

	bad.mu.Lock()
	bad.public = false
	bad.mu.Unlock()
	waitFor(t, func() bool { return d.nRuns() == 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNoPoolCanStart(t *testing.T) {
	s, _ := newSupervisor(t, "runners: [{name: a, repository: octo/a, labels: [x]}, {name: b, repository: octo/b, labels: [y]}]", &fakeGitHub{public: true}, &fakeDocker{})
	err := s.Run(context.Background())
	if !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), "octo/a") || !strings.Contains(err.Error(), "octo/b") {
		t.Fatalf("err = %v", err)
	}
}

func TestLeftovers(t *testing.T) {
	d := &fakeDocker{managed: []docker.Container{
		{Name: "ghsr-ui-1", Labels: map[string]string{docker.LabelOwner: "me", docker.LabelRunner: "ui"}},
		{Name: "ghsr-other-1", Labels: map[string]string{docker.LabelOwner: "them", docker.LabelRunner: "other"}},
	}}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", &fakeGitHub{}, d)
	if err := s.cleanLeftovers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(d.removed) != "[ghsr-ui-1]" {
		t.Errorf("removed %v", d.removed)
	}
	d.managed = []docker.Container{{Name: "ghsr-ui-1", Labels: map[string]string{docker.LabelOwner: "them", docker.LabelRunner: "ui"}}}
	if err := s.cleanLeftovers(context.Background()); err == nil || !strings.Contains(err.Error(), "another ghsr instance") {
		t.Errorf("err = %v", err)
	}
}

func TestStartupBuildFailureKeepsCurrentImage(t *testing.T) {
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", &fakeGitHub{}, d)
	s.Images = &fakeImages{current: "2.339.0", ensureErr: errors.New("apt mirror down")}
	s.Version = "2.340.0"
	if err := runUntil(t, s, func() bool { return d.nRuns() >= 1 }); err != nil {
		t.Fatalf("should run on the current image: %v", err)
	}

	// The build is retried, with updates off and on.
	for _, every := range []time.Duration{0, time.Hour} {
		imgs := &fakeImages{current: "2.339.0", ensureErr: errors.New("apt mirror down")}
		s.Images, s.UpdateEvery, s.RetryEvery = imgs, every, 5*time.Millisecond
		start := d.nRuns()
		err := runUntil(t, s, func() bool {
			imgs.mu.Lock()
			defer imgs.mu.Unlock()
			if d.nRuns() > start {
				imgs.ensureErr = nil
			}
			return imgs.current == "2.340.0"
		})
		if err != nil {
			t.Fatalf("every %s: %v", every, err)
		}
	}
	s.Images = &fakeImages{ensureErr: errors.New("apt mirror down")}
	if err := s.Run(context.Background()); err == nil {
		t.Error("no image at all, but started")
	}
}

func TestAutoUpdatePrunes(t *testing.T) {
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", &fakeGitHub{}, &fakeDocker{})
	imgs := &fakeImages{current: "2.339.0", latest: "2.340.0"}
	s.Images = imgs
	if err := s.updateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if imgs.current != "2.340.0" || imgs.pruned != 1 {
		t.Errorf("%+v", imgs)
	}
}

func TestRemoveOrphans(t *testing.T) {
	gh := &fakeGitHub{runners: []github.Runner{
		{ID: 1, Name: "ui-0a1b2c3d", Status: "offline"},
		{ID: 2, Name: "ui-0a1b2c3e", Status: "online"},
		{ID: 3, Name: "someone-else", Status: "offline"},
		{ID: 4, Name: "ui-extra-0a1b2c3d", Status: "offline"},
	}}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", gh, &fakeDocker{})
	s.removeOrphans(context.Background(), &pool{runner: s.Config.Runners[0], gh: gh})
	if fmt.Sprint(gh.deleted) != "[1]" {
		t.Errorf("deleted %v", gh.deleted)
	}
}

func TestRegisterRetries(t *testing.T) {
	gh := &fakeGitHub{jitErrs: []error{&github.APIError{Status: 502}, &github.APIError{Status: 502}}}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", gh, &fakeDocker{})
	p := &pool{runner: s.Config.Runners[0], gh: gh, groupID: 1}
	reg, err := s.register(context.Background(), context.Background(), p)
	if err != nil || reg == nil {
		t.Fatalf("register: %v", err)
	}
	if len(gh.requests) != 3 || gh.requests[0].Name == gh.requests[1].Name {
		t.Errorf("want 3 attempts with fresh names: %+v", gh.requests)
	}

	gh = &fakeGitHub{jitErrs: []error{&github.APIError{Status: 403, Message: "Resource not accessible by integration"}}}
	p.gh = gh
	_, err = s.register(context.Background(), context.Background(), p)
	if err == nil || len(gh.requests) != 1 || !strings.Contains(err.Error(), "Administration") {
		t.Errorf("403 should fail fast with a hint: %v (%d attempts)", err, len(gh.requests))
	}

	gh = &fakeGitHub{jitErrs: []error{&github.APIError{Status: 403, Message: "secondary rate limit", RetryAfter: time.Minute}}}
	p.gh = gh
	_, err = s.register(context.Background(), context.Background(), p)
	if d, ok := github.RateLimited(err); !ok || d != time.Minute || strings.Contains(err.Error(), "Administration") {
		t.Errorf("rate limit: %v %v %v", d, ok, err)
	}
}

func TestLabels(t *testing.T) {
	got := Labels("arm64", []string{"gpu", "self-hosted", "GPU", ""})
	if strings.Join(got, ",") != "self-hosted,linux,arm64,gpu" {
		t.Errorf("%v", got)
	}
}
