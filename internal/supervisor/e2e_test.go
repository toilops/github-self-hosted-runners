//go:build e2e

// End-to-end test against a real Docker daemon: builds ghsr's embedded
// Dockerfile on a stand-in base image (whose run.sh reports what a job can
// see instead of contacting GitHub), then runs real job containers through
// the supervisor with a fake GitHub API.
//
//	go test -tags e2e ./internal/supervisor/            # as root on Linux to include the firewall
package supervisor

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/firewall"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/image"
)

type e2eImages struct{ ref string }

func (i e2eImages) Current() string                            { return i.ref }
func (e2eImages) Latest(context.Context) (string, error)       { return "", nil }
func (e2eImages) Ensure(context.Context, string) (bool, error) { return false, nil }

type sleepyGitHub struct {
	*fakeGitHub
	sleep bool
}

func (g *sleepyGitHub) GenerateJITConfig(ctx context.Context, scope string, r github.JITRequest) (*github.JITRunner, error) {
	j, err := g.fakeGitHub.GenerateJITConfig(ctx, scope, r)
	if err == nil && g.sleep {
		j.JITConfig = "sleep-" + j.JITConfig
	}
	return j, err
}

func buildE2EImage(t *testing.T, d *docker.CLI) string {
	t.Helper()
	ctx := context.Background()
	base := "ghsr-e2e/actions-runner:standin"
	if out, err := exec.Command(d.Bin, "build", "-q", "-t", base, "testdata/standin").CombinedOutput(); err != nil {
		t.Fatalf("building stand-in base: %v\n%s", err, out)
	}
	df, err := image.Dockerfile(image.EmbeddedVersion(), "sha256:"+strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	df = regexp.MustCompile(`(?m)^FROM .*$`).ReplaceAll(df, []byte("FROM "+base))
	dir := t.TempDir()
	entry, err := os.ReadFile("../image/assets/entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "Dockerfile"), df, 0o644)
	os.WriteFile(filepath.Join(dir, "entrypoint.sh"), entry, 0o755)
	ref := "ghsr-e2e/runner:current"
	if err := d.BuildDir(ctx, ref, dir, filepath.Join(dir, "Dockerfile"), nil, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestE2E(t *testing.T) {
	d := docker.New()
	info, err := d.Info(context.Background())
	if err != nil {
		t.Skipf("no Docker: %v", err)
	}
	ref := buildE2EImage(t, d)

	c, err := config.Parse([]byte(`
auth: {token: {env: X}}
image: {auto_update: off}
runners: [{name: e2e, repository: octo/e2e, count: 1, resources: {memory: 512m, cpus: 1}}]
`))
	if err != nil {
		t.Fatal(err)
	}
	withFirewall := runtime.GOOS == "linux" && os.Geteuid() == 0 && !info.Desktop() && !info.Rootless()
	gh := &sleepyGitHub{fakeGitHub: &fakeGitHub{}}
	out := &strings.Builder{}
	s := &Supervisor{
		Config:    c,
		GitHubFor: func(config.Runner) GitHub { return gh },
		Docker:    d,
		Images:    e2eImages{ref: ref},
		Arch:      "x64",
		Log:       slog.New(slog.NewTextHandler(os.Stderr, nil)),
		JobOutput: &syncWriter{w: out},
		Backoff:   time.Second,
	}
	if withFirewall {
		s.Firewall = firewall.New()
	}
	t.Cleanup(func() {
		_ = d.RemoveNetwork(context.Background(), NetworkName("e2e"))
	})

	// Two jobs back to back.
	jobs := func() int { return strings.Count(syncString(s, out), "fake-runner: job done") }
	if err := runUntilT(t, s, 60*time.Second, func() bool { return jobs() >= 2 }); err != nil {
		t.Fatal(err)
	}
	log := syncString(s, out)
	t.Logf("job output:\n%s", log)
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
	if withFirewall {
		for _, want := range []string{"reach 169.254.169.254:80 blocked", "reach 10.0.0.1:80 blocked"} {
			if !strings.Contains(log, want) {
				t.Errorf("firewall: job output lacks %q", want)
			}
		}
	} else {
		t.Log("firewall not tested (needs root on Linux with a local daemon)")
	}

	// A waiting runner is stopped gracefully and deregistered.
	gh.sleep = true
	gh.deleted = nil
	waiting := func() bool { return strings.Contains(syncString(s, out), "fake-runner: waiting for a job") }
	if err := runUntilT(t, s, 60*time.Second, waiting); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(syncString(s, out), "fake-runner: got SIGTERM") {
		t.Error("runner did not get SIGTERM on stop")
	}
	if len(gh.deleted) != 1 {
		t.Errorf("stopped runner deregistered %d times", len(gh.deleted))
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
