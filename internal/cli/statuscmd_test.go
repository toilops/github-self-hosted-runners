package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/docker"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/service"
	"github.com/toilops/github-self-hosted-runners/internal/supervisor"
)

func TestRunnerState(t *testing.T) {
	now := time.Now()
	old := docker.Container{Status: "running", Started: now.Add(-time.Hour)}
	young := docker.Container{Status: "running", Started: now.Add(-time.Second)}
	running := supervisor.JobLog{Listening: true, Job: "build"}
	done := supervisor.JobLog{Listening: true, Job: "build", Result: "failed"}
	listening := supervisor.JobLog{Listening: true}
	online, busy, offline := &github.Runner{Status: "online"}, &github.Runner{Status: "online", Busy: true}, &github.Runner{Status: "offline"}
	for _, tc := range []struct {
		name  string
		ct    docker.Container
		job   supervisor.JobLog
		gh    *github.Runner
		asked bool
		want  string
	}{
		{"idle", old, listening, online, true, stateIdle},
		{"busy", old, running, busy, true, stateBusy},
		{"busy, output not understood", old, supervisor.JobLog{}, busy, true, stateBusy},
		{"busy, GitHub lags", old, running, online, true, stateBusy},
		{"faked result, GitHub says busy", old, done, busy, true, stateBusy},
		{"done", old, done, online, true, stateStopping},
		{"done, gone from GitHub", old, done, nil, true, stateStopping},
		{"connecting", young, supervisor.JobLog{}, offline, true, stateStarting},
		{"lost connection", old, listening, offline, true, stateOffline},
		{"deleted on GitHub", old, listening, nil, true, stateOffline},
		{"no GitHub, idle", old, listening, nil, false, stateIdle},
		{"no GitHub, busy", old, running, nil, false, stateBusy},
		{"no GitHub, no idea", old, supervisor.JobLog{}, nil, false, stateUnknown},
		{"created", docker.Container{Status: "created"}, supervisor.JobLog{}, offline, true, stateStarting},
		{"exited", docker.Container{Status: "exited", Started: old.Started}, running, busy, true, stateStopping},
	} {
		if got := runnerState(tc.ct, tc.job, tc.gh, tc.asked, now); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestShortDuration(t *testing.T) {
	for in, want := range map[time.Duration]string{
		0: "0s", 45 * time.Second: "45s", 4*time.Minute + 59*time.Second: "4m",
		2*time.Hour + 5*time.Minute: "2h05m", 76 * time.Hour: "3d4h",
	} {
		if got := shortDuration(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// statusApp is an app whose docker reports a busy, an idle and another
// installation's container, for a config using api as GitHub.
func statusApp(t *testing.T, api string, now time.Time) (*app, *config.Config, *strings.Builder) {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	c, err := config.Parse([]byte("auth: {token: {file: token}}\nrunners: [{name: app, repository: o/r, count: 2, labels: [x]}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	c.Dir, c.APIURL = dir, api
	os.WriteFile(filepath.Join(dir, "token"), []byte("t"), 0o600)

	ct := func(name, own, id, runner string, started time.Time) string {
		b, _ := json.Marshal(map[string]any{
			"Name":  "/" + name,
			"State": map[string]any{"Status": "running", "StartedAt": started},
			"Config": map[string]any{"Labels": map[string]string{
				docker.LabelOwner: own, docker.LabelRole: "job", docker.LabelRunner: "app",
				docker.LabelScope: "repos/o/r", docker.LabelRunnerID: id, docker.LabelRunnerName: runner,
			}},
		})
		return string(b)
	}
	inspect := strings.Join([]string{
		ct("ghsr-app-2", owner(cfg), "2", "app-5e6f7a8b", now.Add(-22*time.Minute)),
		ct("ghsr-app-1", owner(cfg), "1", "app-1a2b3c4d", now.Add(-time.Hour)),
		ct("ghsr-app-9", "someone-else", "9", "app-99999999", now),
	}, "\n")
	os.WriteFile(filepath.Join(dir, "inspect"), []byte(inspect), 0o600)
	stamp := now.Add(-4 * time.Minute).UTC().Format("2006-01-02 15:04:05Z")
	bin := filepath.Join(dir, "docker")
	script := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
"ps "*) echo a b c ;;
"inspect "*) cat %s/inspect ;;
"logs ghsr-app-1") echo "%s: Listening for Jobs"; echo "%s: Running job: build" ;;
"logs ghsr-app-2") echo "%s: Listening for Jobs" ;;
esac
`, dir, stamp, stamp, stamp)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out := &strings.Builder{}
	return &app{out: out, errOut: out, configPath: cfg, docker: &docker.CLI{Bin: bin}}, c, out
}

func TestStatus(t *testing.T) {
	now := time.Now()
	up := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up {
			http.Error(w, `{"message":"no"}`, http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"runners":[{"id":1,"name":"app-1a2b3c4d","status":"online","busy":true},{"id":2,"name":"app-5e6f7a8b","status":"online","busy":false}]}`)
	}))
	defer srv.Close()
	a, c, out := statusApp(t, srv.URL, now)
	const table = `
POOL  RUNNER        STATE  JOB    FOR
app   app-1a2b3c4d  busy   build  4m
app   app-5e6f7a8b  idle   -      22m
`
	for _, up = range []bool{true, false} {
		rep, err := a.status(context.Background(), statusQuery{config: c, now: now})
		if err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := a.printStatus(rep, false); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(out.String(), table) {
			t.Errorf("GitHub up=%v:\n%s", up, out)
		}
		if noted := strings.Contains(out.String(), "couldn't ask GitHub about repos/o/r"); noted == up {
			t.Errorf("GitHub up=%v, note=%v:\n%s", up, noted, out)
		}
	}
}

func TestStatusJSON(t *testing.T) {
	// No containers: lists are empty, not null.
	e := newTestEnv(t)
	e.writeConfig(t, "api_url: https://127.0.0.1:1\nauth: {token: {file: token}}") // nothing listens there
	bin := filepath.Join(e.dir, "docker")
	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("GHSR_DOCKER", bin)

	// The installed service's config is the default.
	if err := e.run(t, "-c", e.cfg, "service", "install"); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, "status", "--json"); err != nil {
		t.Fatal(err)
	}
	var rep statusReport
	if err := json.Unmarshal([]byte(e.out.String()), &rep); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if rep.Config != e.cfg || len(rep.Pools) != 1 || rep.Pools[0].Name != "app" || rep.Pools[0].Scope != "repos/o/r" || rep.Pools[0].Count != 1 {
		t.Errorf("%+v", rep)
	}
	if !strings.Contains(e.out.String(), `"runners": []`) {
		t.Errorf("output:\n%s", e.out)
	}
	if err := e.run(t, "status"); err != nil || !strings.Contains(e.out.String(), e.cfg+" (the service's)") {
		t.Errorf("%v\n%s", err, e.out)
	}
}

func TestPoolLines(t *testing.T) {
	match := poolLines("app")
	for line, want := range map[string]bool{
		"ghsr-app-1 | hello": true,
		"Jan 02 15:04:05 host ghsr[12]: ghsr-app-12 | hello":                              true,
		"Jan  2 15:04:05 host ghsr[12]: time=x level=INFO msg=stopped runner=app slot=1":  true,
		"time=x level=ERROR msg=\"stopping runner pool\" runner=app":                      true,
		"ghsr: runner \"app\": repos/o/r is public":                                       true,
		"runner \"app\": repos/o/r is public":                                             true,
		"time=x level=INFO msg=\"job started\" runner=web slot=1 job=\"x runner=app y\"":  false,
		"time=x level=INFO msg=\"say \\\" runner=app \" runner=web slot=1":                false,
		"msg=\"job finished\" runner=app":                                                 false,
		"ghsr-app-1-1 | the pool app-1":                                                   false,
		"ghsr-web-1 | time=x runner=app slot=1":                                           false,
		"time=x level=INFO msg=stopped runner=app-1 slot=1":                               false,
		"time=x level=INFO msg=\"runner image updated; new jobs use it\" version=2.340.0": false,
		"Jan 02 15:04:05 host systemd[1]: Started ghsr.service":                           false,
	} {
		if match(line) != want {
			t.Errorf("%q: want %v", line, want)
		}
	}
}

func TestLogsPool(t *testing.T) {
	e := newTestEnv(t)
	e.writeConfig(t, "auth: {token: {file: token}}")
	if err := e.run(t, "-c", e.cfg, "service", "install"); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, "logs", "--pool", "app"); err != nil || e.out.String() != "" {
		t.Errorf("%v\n%s", err, e.out)
	}
	if err := e.run(t, "logs", "--pool", "ap"); err != nil || !strings.Contains(e.out.String(), `no runner pool "ap"`) || !strings.Contains(e.out.String(), "it has app") {
		t.Errorf("%v\n%s", err, e.out)
	}
	if err := e.run(t, "logs", "--pool", ""); err == nil {
		t.Error("empty --pool accepted")
	}
}

// A service that runs as another account: root reports on it, without using
// a credential that account's config names.
func TestStatusOtherAccount(t *testing.T) {
	e := newTestEnv(t)
	e.writeConfig(t, "api_url: https://127.0.0.1:1\nauth: {token: {file: token}}")
	os.Chmod(e.cfg, 0o644)
	os.Chmod(filepath.Join(e.dir, "token"), 0o644)
	bin := filepath.Join(e.dir, "docker")
	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("GHSR_DOCKER", bin)
	e.as("root", 0)
	if err := e.run(t, "-c", e.cfg, "service", "install", "--user", "ghsr"); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(e.dir, "token")) // would be reported if it were read
	e.rec.active = true

	path := serviceDrainPaths(e.host, service.Spec{Kind: service.KindSystemdSystem, User: "ghsr", Home: filepath.Join(e.dir, "home-ghsr"), Config: e.cfg})[0]
	os.MkdirAll(filepath.Dir(path), 0o700)
	for state, want := range map[string]bool{drainReady: false, drainRunning: true, drainDone: true} {
		os.WriteFile(path, []byte("99 "+state+"\n"), 0o600)
		if err := e.run(t, "status"); err != nil {
			t.Fatal(err)
		}
		out := e.out.String()
		if !strings.Contains(out, "sudo -u ghsr ghsr status") || strings.Contains(out, "couldn't ask GitHub:") {
			t.Errorf("%s:\n%s", state, out)
		}
		if strings.Contains(out, "draining: taking no new jobs") != want {
			t.Errorf("%s:\n%s", state, out)
		}
	}
}
