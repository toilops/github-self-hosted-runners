package supervisor

import (
	"context"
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
)

type fakeGitHub struct {
	mu       sync.Mutex
	public   bool
	jitErrs  []error // returned in order before succeeding
	requests []github.JITRequest
	scopes   []string
	deleted  []int64
	nextID   int64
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
	return &github.JITRunner{ID: f.nextID, Name: r.Name, JITConfig: "jit-" + r.Name}, nil
}
func (f *fakeGitHub) DeleteRunner(_ context.Context, _ string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return nil
}
func (f *fakeGitHub) RunnerGroupID(_ context.Context, _, name string) (int64, error) {
	if name == "CI" {
		return 7, nil
	}
	return 1, nil
}
func (f *fakeGitHub) RepoIsPrivate(context.Context, string) (bool, error) { return !f.public, nil }

type fakeDocker struct {
	mu    sync.Mutex
	runs  []docker.RunSpec
	codes []int // exit codes in order; then block until ctx is done
}

func (d *fakeDocker) EnsureNetwork(context.Context, string, string) (string, error) {
	return "172.30.0.0/16", nil
}
func (d *fakeDocker) RemoveForce(context.Context, string) {}
func (d *fakeDocker) Run(ctx context.Context, s docker.RunSpec, out io.Writer) (int, error) {
	d.mu.Lock()
	d.runs = append(d.runs, s)
	var code = -1
	if len(d.codes) > 0 {
		code, d.codes = d.codes[0], d.codes[1:]
	}
	d.mu.Unlock()
	io.WriteString(out, "hello from "+s.Name+"\n")
	if code >= 0 {
		return code, nil
	}
	<-ctx.Done()
	return 143, nil
}

type fakeImages struct{}

func (fakeImages) Current() string                              { return "ghsr/runner:current" }
func (fakeImages) Latest(context.Context) (string, error)       { return "2.339.0", nil }
func (fakeImages) Ensure(context.Context, string) (bool, error) { return false, nil }

type fakeFirewall struct{ subnets []string }

func (f *fakeFirewall) Apply(_ context.Context, subnet string, _ []string) error {
	f.subnets = append(f.subnets, subnet)
	return nil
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
		Images:    fakeImages{},
		Arch:      "x64",
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		JobOutput: &syncWriter{w: out},
		Backoff:   time.Millisecond,
	}, out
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

func TestJobsLoopAndCleanup(t *testing.T) {
	gh := &fakeGitHub{}
	// Job 1 succeeds (GitHub removes it), job 2 crashes, job 3 is stopped.
	d := &fakeDocker{codes: []int{0, 1}}
	fw := &fakeFirewall{}
	s, out := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [myfood, Linux]}]", gh, d)
	s.Firewall = fw
	err := runUntil(t, s, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.runs) >= 3
	})
	if err != nil {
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
	// Registration 1 finished cleanly: not deleted. 2 crashed and 3 was stopped: deleted.
	if fmt.Sprint(gh.deleted) != "[2 3]" {
		t.Errorf("deleted %v", gh.deleted)
	}
	spec := d.runs[0]
	if spec.Env["GHSR_JIT_CONFIG"] != "jit-"+gh.requests[0].Name || spec.Image != "ghsr/runner:current" || spec.Network != "ghsr-ui" {
		t.Errorf("spec %+v", spec)
	}
	if spec.Labels[docker.LabelRunnerID] != "1" || spec.Labels[docker.LabelScope] != "repos/octo/ui" {
		t.Errorf("labels %v", spec.Labels)
	}
	if len(fw.subnets) < 3 || fw.subnets[0] != "172.30.0.0/16" {
		t.Errorf("firewall applied %v", fw.subnets)
	}
	if !strings.Contains(out.String(), "ghsr-ui-1 | hello from ghsr-ui-1") {
		t.Errorf("output %q", out.String())
	}
}

func TestOrgRunnersUseGroupAndCount(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "runners: [{name: org, organization: octo, runner_group: CI, count: 3}]", gh, d)
	if err := runUntil(t, s, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.runs) == 3
	}); err != nil {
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

func TestPublicRepoRefused(t *testing.T) {
	gh := &fakeGitHub{public: true}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui}]", gh, &fakeDocker{})
	err := s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "public") {
		t.Fatalf("err = %v", err)
	}
	s, _ = newSupervisor(t, "runners: [{name: ui, repository: octo/ui, allow_public: true}]", gh, &fakeDocker{})
	if _, err := s.prepare(context.Background(), s.Config.Runners[0]); err != nil {
		t.Fatalf("allow_public: %v", err)
	}
}

func TestRegisterRetries(t *testing.T) {
	gh := &fakeGitHub{jitErrs: []error{&github.APIError{Status: 502}, &github.APIError{Status: 502}}}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui}]", gh, &fakeDocker{})
	p := &pool{runner: s.Config.Runners[0], gh: gh, groupID: 1}
	reg, err := s.register(context.Background(), p)
	if err != nil || reg == nil {
		t.Fatalf("register: %v", err)
	}
	if len(gh.requests) != 3 || gh.requests[0].Name == gh.requests[1].Name {
		t.Errorf("want 3 attempts with fresh names: %+v", gh.requests)
	}

	gh = &fakeGitHub{jitErrs: []error{&github.APIError{Status: 403, Message: "Resource not accessible by integration"}}}
	p.gh = gh
	_, err = s.register(context.Background(), p)
	if err == nil || len(gh.requests) != 1 || !strings.Contains(err.Error(), "Administration") {
		t.Errorf("403 should fail fast with a hint: %v (%d attempts)", err, len(gh.requests))
	}
}

func TestLabels(t *testing.T) {
	got := Labels("arm64", []string{"gpu", "self-hosted", "GPU", ""})
	if strings.Join(got, ",") != "self-hosted,linux,arm64,gpu" {
		t.Errorf("%v", got)
	}
}
