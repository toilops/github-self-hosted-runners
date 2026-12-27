package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/github"
)

var errBusy = &github.APIError{Status: 422, Message: "Runner is currently running a job and cannot be deleted."}

// startRun runs s in the background with a drain the caller can close.
func startRun(t *testing.T, s *Supervisor) (drain chan struct{}, cancel func(), done chan error) {
	t.Helper()
	drain = make(chan struct{})
	s.Drain = drain
	s.ReleaseRetry = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done = make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	return drain, cancel, done
}

func waitDone(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return")
	}
}

func (f *fakeGitHub) deletedIDs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprint(f.deleted)
}

func TestDrain(t *testing.T) {
	gh := &fakeGitHub{deleteErrs: map[int64][]error{2: {errBusy}}}
	d := &fakeDocker{finish: make(chan struct{})}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, count: 2, labels: [x]}]", gh, d)
	s.UpdateEvery = time.Hour // auto-update must not keep it alive
	drain, _, done := startRun(t, s)
	waitFor(t, func() bool { return d.nRuns() == 2 })

	close(drain)
	waitFor(t, func() bool { return gh.deletedIDs() == "[1]" })
	select {
	case err := <-done:
		t.Fatalf("returned while a job was running: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(d.finish)
	waitDone(t, done)
	if got := gh.deletedIDs(); got != "[1]" {
		t.Errorf("deleted %s, want only the idle runner", got)
	}
	if d.nRuns() != 2 {
		t.Errorf("%d containers, want no new ones after the drain", d.nRuns())
	}
}

// When GitHub can't say whether a runner is idle, it is left alone until
// GitHub can.
func TestDrainRetriesUntilGitHubAnswers(t *testing.T) {
	gh := &fakeGitHub{deleteErrs: map[int64][]error{1: {errors.New("network down"), &github.APIError{Status: 502}}}}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", gh, d)
	drain, _, done := startRun(t, s)
	waitFor(t, func() bool { return d.nRuns() == 1 })
	close(drain)
	waitDone(t, done)
	if len(gh.deleteErrs[1]) != 0 || gh.deletedIDs() != "[1]" {
		t.Errorf("errors left %v, deleted %s", gh.deleteErrs, gh.deletedIDs())
	}
}

func TestStopDuringDrainCancelsJobs(t *testing.T) {
	gh := &fakeGitHub{deleteErrs: map[int64][]error{1: {errBusy}}}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", gh, d)
	drain, cancel, done := startRun(t, s)
	waitFor(t, func() bool { return d.nRuns() == 1 })
	close(drain)
	waitFor(t, func() bool {
		gh.mu.Lock()
		defer gh.mu.Unlock()
		return len(gh.deleteErrs[1]) == 0
	})
	cancel()
	waitDone(t, done)
	if gh.deletedIDs() != "[1]" {
		t.Errorf("cancelled job's runner not deregistered: %s", gh.deletedIDs())
	}
}

// A drain ends at once when there is nothing to finish: before startup is
// done, while a slot waits to retry, and while a pool is paused.
func TestDrainWithNothingRunning(t *testing.T) {
	const one = "runners: [{name: ui, repository: octo/ui, labels: [x]}]"
	t.Run("before startup", func(t *testing.T) {
		d := &fakeDocker{}
		s, _ := newSupervisor(t, one, &fakeGitHub{}, d)
		drain := make(chan struct{})
		close(drain)
		s.Drain = drain
		done := make(chan error, 1)
		go func() { done <- s.Run(context.Background()) }()
		waitDone(t, done)
	})
	t.Run("slot backing off", func(t *testing.T) {
		d := &fakeDocker{codes: []int{1}}
		s, _ := newSupervisor(t, one, &fakeGitHub{}, d)
		s.Backoff = time.Hour
		drain, _, done := startRun(t, s)
		waitFor(t, func() bool { return d.nRuns() == 1 })
		close(drain)
		waitDone(t, done)
	})
	t.Run("paused pool", func(t *testing.T) {
		gh := &fakeGitHub{}
		d := &fakeDocker{}
		s, _ := newSupervisor(t, one, gh, d)
		s.RecheckEvery = 20 * time.Millisecond
		drain, _, done := startRun(t, s)
		waitFor(t, func() bool { return d.nRuns() == 1 })
		gh.mu.Lock()
		gh.public = true
		gh.mu.Unlock()
		waitFor(t, func() bool { return gh.deletedIDs() == "[1]" })
		close(drain)
		waitDone(t, done)
		if d.nRuns() != 1 {
			t.Error("paused pool resumed during a drain")
		}
	})
}

// GitHub answers 404 both for a runner that is gone and for a credential
// that lost access. Only the first may stop a container. This uses the real
// client, whose DeleteRunner ignores a 404.
func TestDrainNotFound(t *testing.T) {
	var lostAccess atomic.Bool
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		if r.Method == http.MethodDelete || lostAccess.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"total_count": 1, "runners": [{"id": 7, "name": "other"}]}`)
	}))
	defer srv.Close()
	client := github.NewClient(srv.URL, github.StaticToken("x"))

	run := func(t *testing.T) (d *fakeDocker, drain chan struct{}, done chan error) {
		d = &fakeDocker{finish: make(chan struct{})}
		s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", nil, d)
		s.GitHubFor = func(config.Runner) GitHub { return realRemoval{&fakeGitHub{}, client} }
		drain, _, done = startRun(t, s)
		waitFor(t, func() bool { return d.nRuns() == 1 })
		return d, drain, done
	}
	t.Run("lost access keeps the job", func(t *testing.T) {
		lostAccess.Store(true)
		deletes.Store(0)
		d, drain, done := run(t)
		close(drain)
		waitFor(t, func() bool { return deletes.Load() >= 3 })
		select {
		case <-done:
			t.Fatal("the drain cancelled a job that may be running")
		default:
		}
		close(d.finish)
		waitDone(t, done)
	})
	t.Run("runner gone", func(t *testing.T) {
		lostAccess.Store(false)
		_, drain, done := run(t)
		close(drain)
		waitDone(t, done)
	})
}

// realRemoval removes and lists runners through the real client.
type realRemoval struct {
	*fakeGitHub
	c *github.Client
}

func (r realRemoval) DeleteRunner(ctx context.Context, scope string, id int64) error {
	return r.c.DeleteRunner(ctx, scope, id)
}
func (r realRemoval) DeleteIdleRunner(ctx context.Context, scope string, id int64) error {
	return r.c.DeleteIdleRunner(ctx, scope, id)
}
func (r realRemoval) ListRunners(ctx context.Context, scope string) ([]github.Runner, error) {
	return r.c.ListRunners(ctx, scope)
}
