package supervisor

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/docker"
)

func TestJobLog(t *testing.T) {
	var j JobLog
	for _, l := range []string{"", "√ Connected to GitHub", "2026-01-02 15:04:05Z: Listening for Jobs\r"} {
		if j.Observe(l) {
			t.Errorf("%q started a job", l)
		}
	}
	if !j.Listening || j.Job != "" {
		t.Errorf("waiting: %+v", j)
	}
	if !j.Observe("2026-01-02 15:04:06Z: Running job: build (ubuntu, 1.27)") || j.Result != "" {
		t.Errorf("running: %+v", j)
	}
	// Later lines can't rename the job or finish a different one.
	for _, l := range []string{
		"2026-01-02 15:05:00Z: Running job: other",
		"2026-01-02 15:05:00Z: Job other completed with result: Succeeded",
		"2026-01-02 15:05:00Z: Job build (ubuntu, 1.27) completed with result: not one word",
		"9999-99-99 99:99:99Z: Job build (ubuntu, 1.27) completed with result: Succeeded",
		"Job build (ubuntu, 1.27) completed with result: Succeeded",
	} {
		if j.Observe(l) || j.Job != "build (ubuntu, 1.27)" || j.Result != "" {
			t.Errorf("%q: %+v", l, j)
		}
	}
	j.Observe("2026-01-02 15:08:10Z: Job build (ubuntu, 1.27) completed with result: Failed")
	if j.Result != "failed" || j.Finished.Sub(j.Started) != 4*time.Minute+4*time.Second {
		t.Errorf("finished: %+v", j)
	}
}

func TestJobLogCleansName(t *testing.T) {
	var j JobLog
	j.Observe("2026-01-02 15:04:06Z: Running job: a\x1b[31m\tb" + strings.Repeat("x", 500))
	if !strings.HasPrefix(j.Job, "a?[31m?b") || len([]rune(j.Job)) != maxJobName {
		t.Errorf("job %q", j.Job)
	}
	j.Observe("2026-01-02 15:04:07Z: Job a\x1b[31m\tb" + strings.Repeat("x", 500) + " completed with result: Succeeded")
	if j.Result != "succeeded" {
		t.Errorf("result %q", j.Result)
	}
}

// printDocker prints a script for each job, then waits to be stopped.
type printDocker struct {
	fakeDocker
	outputs []string
}

func (d *printDocker) Run(ctx context.Context, s docker.RunSpec, out io.Writer) (docker.Result, error) {
	d.mu.Lock()
	n := len(d.runs)
	d.mu.Unlock()
	if n < len(d.outputs) {
		io.WriteString(out, d.outputs[n])
	}
	return d.fakeDocker.Run(ctx, s, out)
}

func TestLogsJobAndResult(t *testing.T) {
	d := &printDocker{fakeDocker: fakeDocker{codes: []int{0, 0}}, outputs: []string{
		"2026-01-02 15:04:06Z: Running job: unit tests\n2026-01-02 15:04:36Z: Job unit tests completed with result: Failed\n",
		"a runner that words it differently\n",
	}}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", &fakeGitHub{}, &d.fakeDocker)
	s.Docker = d
	var log bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&syncWriter{w: &log}, nil))
	if err := runUntil(t, s, func() bool { return d.nRuns() >= 3 }); err != nil {
		t.Fatal(err)
	}
	var started, finished []string
	for _, l := range strings.Split(log.String(), "\n") {
		if strings.Contains(l, `msg="job started"`) {
			started = append(started, l)
		}
		if strings.Contains(l, `msg="job finished"`) {
			finished = append(finished, l)
		}
	}
	if len(started) != 1 || !strings.Contains(started[0], `runner=ui`) || !strings.Contains(started[0], `job="unit tests"`) {
		t.Errorf("started %q", started)
	}
	if len(finished) != 2 || !strings.Contains(finished[0], `job="unit tests"`) || !strings.Contains(finished[0], "result=failed took=30s") {
		t.Fatalf("finished %q", finished)
	}
	if strings.Contains(finished[1], "job=") || strings.Contains(finished[1], "result=") {
		t.Errorf("made up a result: %q", finished[1])
	}
	if d.runs[0].Labels[docker.LabelRunnerName] == "" {
		t.Error("container lacks the runner's name")
	}
}

// A job that ends badly is still named in the log.
func TestFailureNamesJob(t *testing.T) {
	d := &printDocker{fakeDocker: fakeDocker{codes: []int{1}}, outputs: []string{"2026-01-02 15:04:06Z: Running job: build\n"}}
	s, _ := newSupervisor(t, "runners: [{name: ui, repository: octo/ui, labels: [x]}]", &fakeGitHub{}, &d.fakeDocker)
	s.Docker = d
	var log bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&syncWriter{w: &log}, nil))
	if err := runUntil(t, s, func() bool { return d.nRuns() >= 2 }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), `err="job \"build\" on ui-`) || !strings.Contains(log.String(), "container exited with status 1") {
		t.Errorf("log:\n%s", log.String())
	}
}
