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
	"io"
	"log/slog"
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
	d   *docker.CLI
	ref string
}

func (i e2eImages) Current() string { return i.ref }
func (i e2eImages) Resolve(ctx context.Context) (string, error) {
	id, _, ok, err := i.d.ImageInspect(ctx, i.ref)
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

// buildE2EImage builds ghsr's embedded Dockerfile on the stand-in base.
func buildE2EImage(t *testing.T, d *docker.CLI) string {
	t.Helper()
	base := "ghsr-e2e/actions-runner:standin"
	if out, err := exec.Command(d.Bin, "build", "-q", "-t", base, "testdata/standin").CombinedOutput(); err != nil {
		t.Fatalf("building stand-in base: %v\n%s", err, out)
	}
	df, err := image.Dockerfile(image.EmbeddedVersion(), "sha256:"+strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	df = regexp.MustCompile(`(?m)^FROM .*$`).ReplaceAll(df, []byte("FROM "+base+" AS ghsr-base"))
	ref := "ghsr-e2e/runner:current"
	cmd := exec.Command(d.Bin, "build", "-q", "-t", ref, "-")
	cmd.Stdin = bytes.NewReader(df)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the ghsr image: %v\n%s", err, out)
	}
	return ref
}

func TestE2E(t *testing.T) {
	d := docker.New()
	if _, err := d.Info(context.Background()); err != nil {
		t.Skipf("no Docker: %v", err)
	}
	ref := buildE2EImage(t, d)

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
		Images:    e2eImages{d: d, ref: ref},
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
