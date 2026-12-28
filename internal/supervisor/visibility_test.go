package supervisor

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

const onePool = "runners: [{name: ui, repository: octo/ui, labels: [x]}]"

func (f *fakeGitHub) set(public bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.public, f.visibilityErr = public, err
}

// waitChecks waits for n more visibility checks.
func waitChecks(t *testing.T, gh *fakeGitHub, n int) {
	t.Helper()
	count := func() int { gh.mu.Lock(); defer gh.mu.Unlock(); return gh.checks }
	want := count() + n
	waitFor(t, func() bool { return count() >= want })
}

// A repository could be public while the check fails, so a serving pool
// stops taking jobs after a few failures, and resumes after a good check.
func TestFailedChecksStopNewJobs(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, onePool, gh, d)
	s.RecheckEvery = 5 * time.Millisecond
	_, cancel, done := startRun(t, s)
	waitFor(t, func() bool { return d.nRuns() == 1 })

	gh.set(false, errors.New("GitHub is down"))
	waitFor(t, func() bool { return gh.deletedIDs() == "[1]" })
	waitChecks(t, gh, 5)
	if n := d.nRuns(); n != 1 {
		t.Fatalf("%d runs, want no new ones while checks fail", n)
	}

	gh.set(false, nil)
	waitFor(t, func() bool { return d.nRuns() == 2 })
	cancel()
	waitDone(t, done)
}

// A failure or two is only an outage: nothing stops.
func TestFewFailedChecksChangeNothing(t *testing.T) {
	gh := &fakeGitHub{}
	s, _ := newSupervisor(t, onePool, gh, &fakeDocker{})
	s.RecheckEvery = time.Millisecond
	p, err := s.prepare(t.Context(), s.Config.Runners[0])
	if err != nil {
		t.Fatal(err)
	}
	// Two failures, a good check, two more failures, then the test ends.
	down := errors.New("GitHub is down")
	results := []error{down, down, nil, down, down}
	ctx, cancel := context.WithCancel(t.Context())
	p.gh = &scriptedChecks{fakeGitHub: gh, results: results, done: cancel}
	g := newGate(ctx)
	if err := s.watch(ctx, g, p); err != nil {
		t.Fatal(err)
	}
	if !g.close() { // reports whether it was open
		t.Error("two failed checks in a row stopped the pool")
	}
}

type scriptedChecks struct {
	*fakeGitHub
	results []error
	done    func()
}

func (s *scriptedChecks) RepoIsPrivate(context.Context, string) (bool, error) {
	if len(s.results) == 0 {
		s.done()
		return true, nil
	}
	err := s.results[0]
	s.results = s.results[1:]
	return true, err
}

// While checks fail, a running job finishes and other slots stay idle.
func TestFailedChecksLetJobsFinish(t *testing.T) {
	gh := &fakeGitHub{deleteErrs: map[int64][]error{1: {errBusy}}}
	d := &fakeDocker{finish: make(chan struct{})}
	s, _ := newSupervisor(t, onePool, gh, d)
	s.RecheckEvery = 5 * time.Millisecond
	drain, _, done := startRun(t, s)
	waitFor(t, func() bool { return d.nRuns() == 1 })
	gh.set(false, errors.New("GitHub is down"))
	waitFor(t, func() bool { gh.mu.Lock(); defer gh.mu.Unlock(); return len(gh.deleteErrs[1]) == 0 })
	waitChecks(t, gh, 3)
	if got := gh.deletedIDs(); got != "[]" {
		t.Fatalf("the busy runner was removed: %s", got)
	}
	close(d.finish)
	waitChecks(t, gh, 3)
	if n := d.nRuns(); n != 1 {
		t.Errorf("%d runs, want none after the job while checks fail", n)
	}
	// A drain ends at once: the slot is waiting, not working.
	close(drain)
	waitDone(t, done)
}

// Jobs queued from forks while the repository was public must not run when
// it is private again.
func TestPoolHeldAfterBeingPublic(t *testing.T) {
	gh := &fakeGitHub{}
	d := &fakeDocker{}
	s, _ := newSupervisor(t, onePool, gh, d)
	s.RecheckEvery = 5 * time.Millisecond
	log := &strings.Builder{}
	w := &syncWriter{w: log}
	s.Log = slog.New(slog.NewTextHandler(w, nil))
	logged := func(want string) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return strings.Contains(log.String(), want)
	}
	drain, _, done := startRun(t, s)
	waitFor(t, func() bool { return d.nRuns() == 1 })
	gh.set(true, nil)
	waitFor(t, func() bool { return gh.deletedIDs() == "[1]" })
	gh.set(false, nil)
	waitFor(t, func() bool { return logged("runner pool still paused") })
	waitChecks(t, gh, 5)
	if n := d.nRuns(); n != 1 {
		t.Fatalf("%d runs, want none during the hold", n)
	}
	close(drain)
	waitDone(t, done)
}
