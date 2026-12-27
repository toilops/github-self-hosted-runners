//go:build e2e

// End-to-end test against a real Docker daemon: builds ghsr's embedded
// Dockerfile on a stand-in base image (whose run.sh reports what a job can
// see instead of contacting GitHub), then runs real job containers through
// the supervisor with a fake GitHub API.
//
//	go test -tags e2e ./internal/supervisor/   (no root needed)
package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/firewall"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
)

type e2eImages struct {
	d    *docker.CLI
	ref  string
	dind string
}

func (i e2eImages) Current() string                             { return i.ref }
func (i e2eImages) Resolve(ctx context.Context) (string, error) { return i.resolve(ctx, i.ref) }
func (i e2eImages) ResolveDind(ctx context.Context) (runner, sidecar string, err error) {
	runner, err = i.resolve(ctx, i.ref)
	if err == nil {
		sidecar, err = i.resolve(ctx, i.dind)
	}
	return runner, sidecar, err
}
func (i e2eImages) resolve(ctx context.Context, ref string) (string, error) {
	id, _, ok, err := i.d.ImageInspect(ctx, ref)
	if err == nil && !ok {
		err = errors.New("e2e image missing")
	}
	return id, err
}
func (e2eImages) CurrentVersion(context.Context) (string, error) { return "0.0.0", nil }
func (e2eImages) Latest(context.Context, string) (image.Candidate, error) {
	return image.Candidate{}, nil
}
func (e2eImages) Ensure(context.Context, string) (bool, error) { return false, nil }
func (e2eImages) Prune(context.Context) ([]string, error)      { return nil, nil }

// buildE2EImages builds ghsr's embedded Dockerfile on the stand-in base and,
// if dind, the Docker sidecar on top of it.
func buildE2EImages(t *testing.T, d *docker.CLI, dind bool) e2eImages {
	t.Helper()
	df, err := image.DindDockerfile(image.EmbeddedVersion(), "sha256:"+strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	dockerImage := regexp.MustCompile(`(?m)^FROM (docker\.io/library/docker:\S+)`).FindSubmatch(df)
	if dockerImage == nil {
		t.Fatal("no docker image in the sidecar's Dockerfile")
	}
	base := "ghsr-e2e/actions-runner:standin"
	if out, err := exec.Command(d.Bin, "build", "-q", "-t", base, "--build-arg", "DOCKER_IMAGE="+string(dockerImage[1]), "testdata/standin").CombinedOutput(); err != nil {
		t.Fatalf("building stand-in base: %v\n%s", err, out)
	}
	build := func(ref string, dockerfile []byte) {
		dockerfile = regexp.MustCompile(`(?m)^FROM ghcr\.io.*$`).ReplaceAll(dockerfile, []byte("FROM "+base+" AS ghsr-base"))
		cmd := exec.Command(d.Bin, "build", "-q", "-t", ref, "-")
		cmd.Stdin = bytes.NewReader(dockerfile)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("building %s: %v\n%s", ref, err, out)
		}
	}
	imgs := e2eImages{d: d, ref: "ghsr-e2e/runner:current", dind: "ghsr-e2e/runner:current-dind"}
	runner, err := image.Dockerfile(image.EmbeddedVersion(), "sha256:"+strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	build(imgs.ref, runner)
	if dind {
		build(imgs.dind, df)
	}
	return imgs
}

func TestE2E(t *testing.T) {
	d := docker.New()
	if _, err := d.Info(context.Background()); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	imgs := buildE2EImages(t, d, false)

	c, err := config.Parse([]byte(`
auth: {token: {env: X}}
image: {auto_update: off}
network: {allow_dns: [192.168.1.53]}
runners: [{name: e2e, repository: octo/e2e, count: 2, labels: [e2e], resources: {memory: 512m, cpus: 1}}]
`))
	if err != nil {
		t.Fatal(err)
	}
	gh := &fakeGitHub{}
	out := &strings.Builder{}
	var logged bytes.Buffer
	s := &Supervisor{
		Config:    c,
		GitHubFor: func(config.Runner) GitHub { return gh },
		Docker:    d,
		Images:    imgs,
		Firewall:  &firewall.Netns{Docker: d, Policy: firewall.Policy{AllowDNS: c.Network.AllowDNS}},
		Arch:      "x64",
		Owner:     "e2e",
		Log:       slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, &logged), nil)),
		JobOutput: &syncWriter{w: out},
		Backoff:   time.Second,
	}
	t.Cleanup(func() {
		_ = d.RemoveNetwork(context.Background(), NetworkName("e2e"))
	})

	// Two slots, two jobs each.
	jobs := func() int { return strings.Count(syncString(s, out), "fake-runner: job done") }
	if err := runUntilT(t, s, 120*time.Second, func() bool { return jobs() >= 4 }); err != nil {
		t.Fatal(err)
	}
	log := syncString(s, out)
	t.Logf("job output:\n%s", log)
	if !strings.Contains(log, "fake-runner: forge?time=x") {
		t.Error("the forged line is missing or kept its NUL")
	}
	for _, l := range strings.Split(strings.TrimSpace(log), "\n") {
		if !strings.HasPrefix(l, "ghsr-e2e-") {
			t.Errorf("job output without a prefix: %q", l)
		}
	}
	if !regexp.MustCompile(`msg="job finished" .*job="e2e job" .*result=failed took=`).MatchString(logged.String()) {
		t.Errorf("ghsr didn't log the job's result:\n%s", logged.String())
	}
	for _, want := range []string{
		"fake-runner: args=--jitconfig jit-e2e-",
		"fake-runner: uid=1001",
		"fake-runner: jit-env=unset trap=1",
		"fake-runner: CapEff: 0000000000000000",
		"fake-runner: NoNewPrivs: 1",
		"fake-runner: sudo absent",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("job output lacks %q", want)
		}
	}
	if strings.Contains(log, "LEAK") {
		t.Error("a job saw files from the previous job")
	}
	for _, want := range []string{
		"reach 169.254.169.254:80 blocked",
		"reach 10.0.0.1:80 blocked",
		"reach 192.168.1.1:80 blocked",
		"reach [fd00::1]:80 blocked",
		"dns ok",
		"iptables denied",
		"ipv6 off",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("firewall: job output lacks %q", want)
		}
	}
	if regexp.MustCompile(`reach \S+ open`).MatchString(log) {
		t.Error("a job reached a blocked address (LAN, host or metadata)")
	}
	if strings.Contains(log, "gateway=\n") || !strings.Contains(log, "gateway=172.") {
		t.Errorf("unexpected gateway in output")
	}

	// A waiting runner is stopped gracefully and deregistered.
	gh.mu.Lock()
	gh.jitPrefix = "sleep-"
	gh.deleted = nil
	gh.mu.Unlock()
	waiting := func() bool { return strings.Contains(syncString(s, out), "fake-runner: waiting for a job") }
	if err := runUntilT(t, s, 120*time.Second, waiting); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(syncString(s, out), "fake-runner: got SIGTERM") {
		t.Error("runner did not get SIGTERM on stop")
	}
	if len(gh.deleted) != 2 {
		t.Errorf("stopped runners deregistered %d times, want 2", len(gh.deleted))
	}
	if cs, _ := d.ListManaged(context.Background()); len(cs) != 0 {
		t.Errorf("containers left behind: %+v", cs)
	}

	// A drain stops the idle runner and lets the busy one finish its job.
	w := s.JobOutput.(*syncWriter)
	w.mu.Lock()
	out.Reset()
	w.mu.Unlock()
	gh.mu.Lock()
	gh.jitPrefix = "slowjob-"
	gh.deleted = nil
	busy := gh.nextID + 1
	gh.deleteErrs = map[int64][]error{busy: {&github.APIError{Status: 422}}}
	gh.mu.Unlock()
	drain := make(chan struct{})
	s.Drain = drain
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	for strings.Count(syncString(s, out), "fake-runner: working") < 2 && ctx.Err() == nil {
		time.Sleep(100 * time.Millisecond)
	}
	close(drain)
	if err := <-done; err != nil || ctx.Err() != nil {
		t.Fatalf("drain: %v %v", err, ctx.Err())
	}
	log = syncString(s, out)
	if strings.Count(log, "fake-runner: job done") != 1 || strings.Count(log, "fake-runner: got SIGTERM") != 1 {
		t.Errorf("want one job finished and one idle runner stopped:\n%s", log)
	}
	if len(gh.deleted) != 1 || gh.deleted[0] == busy {
		t.Errorf("deleted %v, busy runner is %d", gh.deleted, busy)
	}
	if cs, _ := d.ListManaged(context.Background()); len(cs) != 0 {
		t.Errorf("containers left behind: %+v", cs)
	}
}

// TestE2EDocker runs jobs that use Docker, and try to get out through it,
// in a docker: dind pool. With the firewall off the same probe has to reach
// the host, which proves "blocked" means the firewall and not a dead network.
func TestE2EDocker(t *testing.T) {
	d := docker.New()
	if _, err := d.Info(context.Background()); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	imgs := buildE2EImages(t, d, true)

	dangling := func() int {
		out, _ := exec.Command(d.Bin, "volume", "ls", "-q", "--filter", "dangling=true").Output()
		return len(strings.Fields(string(out)))
	}
	before := dangling()
	t.Cleanup(func() { // runs after the parallel subtests
		if n := dangling() - before; n > 0 {
			t.Errorf("%d volume(s) left behind", n)
		}
	})

	// Something on this host for jobs to (not) reach.
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	port := l.Addr().(*net.TCPAddr).Port

	for name, firewalled := range map[string]bool{"firewall": true, "no-firewall": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := "dind-" + name
			c, err := config.Parse([]byte(fmt.Sprintf(`
auth: {token: {env: X}}
image: {auto_update: off}
network: {firewall: %v}
runners: [{name: %s, repository: octo/e2e, count: 2, labels: [e2e], docker: dind, resources: {memory: 2g, cpus: 1}}]
`, firewalled, pool)))
			if err != nil {
				t.Fatal(err)
			}
			out := &strings.Builder{}
			jobOut := &syncWriter{w: out}
			s := &Supervisor{
				Config:    c,
				GitHubFor: func(config.Runner) GitHub { return &fakeGitHub{jitPrefix: fmt.Sprintf("dockerjob-%d-", port)} },
				Docker:    d,
				Images:    imgs,
				Arch:      "x64",
				Owner:     "e2e-" + pool,
				Log:       slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, jobOut), nil)),
				JobOutput: jobOut,
				Backoff:   time.Second,
			}
			if firewalled {
				s.Firewall = &firewall.Netns{Docker: d}
			}
			t.Cleanup(func() { _ = d.RemoveNetwork(context.Background(), NetworkName(pool)) })

			// Two slots at once, and at least one second job in a slot.
			jobs := func() int { return strings.Count(syncString(s, out), "fake-runner: job done") }
			if err := runUntilT(t, s, 5*time.Minute, func() bool { return jobs() >= 3 || strings.Contains(syncString(s, out), "runner failed") }); err != nil {
				t.Fatal(err)
			}
			if jobs() < 3 {
				t.Fatal("a runner failed")
			}
			log := syncString(s, out)
			t.Logf("job output:\n%s", log)
			want := []string{
				"images=0 containers=0 volumes=0", "work-files=0", "rootless=1",
				"build ok uid=0", "service says hello",
				"externals=node", "socket mounted",
				"container file owner=1001", "container file removable",
				"core_pattern denied", "mknod denied",
				"AF_ALG errno 97", "AF_VSOCK errno 97", "AF_XDP errno 97",
				"bridge dns ok", "build dns ok",
			}
			host := map[bool]string{true: "blocked", false: "open"}[firewalled]
			for _, from := range []string{"build", "bridge", "hostnet", "allcaps", "escaped", "job"} {
				want = append(want, fmt.Sprintf("%s reach 172.", from))
				if !regexp.MustCompile(from + ` reach 172\.\S+ ` + host).MatchString(log) {
					t.Errorf("host from %s: want %s", from, host)
				}
				if firewalled {
					for _, a := range []string{"169.254.169.254", "10.0.0.1", "192.168.1.1"} {
						want = append(want, fmt.Sprintf("%s reach %s:80 blocked", from, a))
					}
				}
				if from != "job" {
					want = append(want, from+" job-localhost blocked")
				}
			}
			for _, w := range want {
				if !strings.Contains(log, "docker-job: "+w) {
					t.Errorf("job output lacks %q", w)
				}
			}
			// Every job, not just the first, starts with nothing.
			if regexp.MustCompile(`images=[^0]|containers=[^0]|volumes=[^0]|work-files=[^0]`).MatchString(log) {
				t.Error("a job saw another job's images, containers, volumes or files")
			}
			if strings.Contains(log, "job-localhost open") {
				t.Error("a container reached the job's localhost")
			}
			if firewalled && regexp.MustCompile(`reach \S+ open`).MatchString(log) {
				t.Error("a blocked address was reached")
			}
			// The job container is as confined as without Docker.
			for _, w := range []string{"CapEff: 0000000000000000", "NoNewPrivs: 1", "uid=1001"} {
				if !strings.Contains(log, "fake-runner: "+w) {
					t.Errorf("job output lacks %q", w)
				}
			}
			cs, _ := d.ListManaged(context.Background())
			for _, c := range cs {
				if c.Labels[docker.LabelRunner] == pool {
					t.Errorf("container left behind: %+v", c)
				}
			}
		})
	}
}

// TestE2EDockerDaemonDies kills the Docker daemon under a waiting runner.
func TestE2EDockerDaemonDies(t *testing.T) {
	d := docker.New()
	if _, err := d.Info(context.Background()); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	c, err := config.Parse([]byte(`
auth: {token: {env: X}}
image: {auto_update: off}
runners: [{name: dind-dies, repository: octo/e2e, labels: [e2e], docker: dind, resources: {memory: 1g, cpus: 1}}]
`))
	if err != nil {
		t.Fatal(err)
	}
	gh := &fakeGitHub{jitPrefix: "sleep-"}
	out := &strings.Builder{}
	jobOut := &syncWriter{w: out}
	s := &Supervisor{
		Config:    c,
		GitHubFor: func(config.Runner) GitHub { return gh },
		Docker:    d,
		Images:    buildE2EImages(t, d, true),
		Firewall:  &firewall.Netns{Docker: d},
		Arch:      "x64",
		Owner:     "e2e-dies",
		Log:       slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, jobOut), nil)),
		JobOutput: jobOut,
		Backoff:   time.Second,
	}
	t.Cleanup(func() { _ = d.RemoveNetwork(context.Background(), NetworkName("dind-dies")) })
	waiting := func() int { return strings.Count(syncString(s, out), "fake-runner: waiting for a job") }
	killed := false
	if err := runUntilT(t, s, 2*time.Minute, func() bool {
		if !killed && waiting() == 1 {
			killed = true
			if out, err := exec.Command(d.Bin, "kill", "ghsr-dind-dies-1-docker").CombinedOutput(); err != nil {
				t.Errorf("docker kill: %v %s", err, out)
			}
		}
		return waiting() == 2 // a new runner with a new daemon
	}); err != nil {
		t.Fatal(err)
	}
	if log := syncString(s, out); !strings.Contains(log, "the job's Docker daemon stopped: exited with status 137") {
		t.Errorf("no reason logged:\n%s", log)
	}
	if len(gh.deleted) != 2 {
		t.Errorf("deregistered %v, want both runners", gh.deleted)
	}
}

func syncString(s *Supervisor, b *strings.Builder) string {
	w := s.JobOutput.(*syncWriter)
	w.mu.Lock()
	defer w.mu.Unlock()
	return b.String()
}

func runUntilT(t *testing.T, s *Supervisor, timeout time.Duration, cond func() bool) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	deadline := time.After(timeout)
	for !cond() {
		select {
		case err := <-done:
			cancel()
			return err
		case <-deadline:
			cancel()
			<-done
			t.Fatal("timed out")
		case <-time.After(100 * time.Millisecond):
		}
	}
	cancel()
	return <-done
}
