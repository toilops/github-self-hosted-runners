package cli

import (
	"context"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/toilops/github-self-hosted-runners/internal/service"
)

// recCmd records service-manager commands; systemctl show reports the
// state in active.
type recCmd struct {
	calls  []string
	active bool
}

func (r *recCmd) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	for i, a := range args {
		if a == "show" && i+1 < len(args) {
			if r.active {
				return "ActiveState=active\nSubState=running\nMainPID=99", nil
			}
			return "ActiveState=inactive\nSubState=dead\nMainPID=0", nil
		}
	}
	return "", nil
}

func (r *recCmd) Attach(ctx context.Context, _, _ io.Writer, name string, args ...string) error {
	_, err := r.Run(ctx, name, args...)
	return err
}

type testEnv struct {
	dir, cfg, bin string
	rec           *recCmd
	host          *host
	out           *strings.Builder
}

// newTestEnv is a Linux host for user "a" (uid 1000) with its home, a
// ghsr binary and a config path in a temp dir; system units go to the
// temp dir too.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("GHSR_CONFIG", "")
	old := service.SystemUnitDir
	service.SystemUnitDir = filepath.Join(dir, "systemd-system")
	t.Cleanup(func() { service.SystemUnitDir = old })
	bin := filepath.Join(dir, "bin", "ghsr")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "token"), []byte("x"), 0o600)
	e := &testEnv{dir: dir, cfg: filepath.Join(dir, "config.yaml"), bin: bin, rec: &recCmd{}, out: &strings.Builder{}}
	users := map[string]*user.User{
		"a":    {Username: "a", Uid: "1000", Gid: "1000", HomeDir: filepath.Join(dir, "home-a")},
		"root": {Username: "root", Uid: "0", Gid: "0", HomeDir: filepath.Join(dir, "home-root")},
		"ghsr": {Username: "ghsr", Uid: "4242", Gid: "4242", HomeDir: filepath.Join(dir, "home-ghsr")},
	}
	e.host = &host{
		goos: "linux", euid: 1000, uid: 1000, user: users["a"],
		lookup: func(n string) (*user.User, error) {
			if u, ok := users[n]; ok {
				return u, nil
			}
			return nil, user.UnknownUserError(n)
		},
		getenv:     func(k string) string { return map[string]string{"DOCKER_HOST": "unix:///tmp/d.sock"}[k] },
		executable: func() (string, error) { return bin, nil },
		cmd:        e.rec,
	}
	return e
}

func (e *testEnv) as(name string, euid int) {
	u, _ := e.host.lookup(name)
	e.host.user, e.host.euid, e.host.uid = u, euid, euid
}

func (e *testEnv) run(t *testing.T, args ...string) error {
	t.Helper()
	e.out.Reset()
	a := &app{out: e.out, errOut: e.out, host: e.host}
	cmd := a.root()
	cmd.SetArgs(args)
	return cmd.ExecuteContext(context.Background())
}

func (e *testEnv) writeConfig(t *testing.T, auth string) {
	t.Helper()
	if err := os.WriteFile(e.cfg, []byte(auth+"\nrunners: [{name: app, repository: o/r, labels: [x]}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestServiceInstall(t *testing.T) {
	e := newTestEnv(t)
	if err := e.run(t, "-c", e.cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "ghsr config init") {
		t.Fatalf("install without a config: %v", err)
	}
	e.writeConfig(t, "auth: {token: {env: GH_TOKEN}}")
	if err := e.run(t, "-c", e.cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "auth.token.file") {
		t.Fatalf("install with token.env: %v", err)
	}
	e.writeConfig(t, "auth: {token: {file: token}}")

	// A foreground ghsr up for the same config (a live pid in the lock file).
	lp, _ := lockPath(owner(e.cfg))
	os.MkdirAll(filepath.Dir(lp), 0o700)
	os.WriteFile(lp, []byte(strconv.Itoa(os.Getppid())), 0o600)
	if err := e.run(t, "-c", e.cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "already running for this config") {
		t.Errorf("install while ghsr up runs: %v", err)
	}
	os.Remove(lp)

	if err := e.run(t, "-c", e.cfg, "service", "install", "--name", "staging"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "installed and started systemd user unit ghsr-staging") || !strings.Contains(e.out.String(), "ghsr logs -f --name staging") {
		t.Errorf("output:\n%s", e.out)
	}
	if got := e.rec.calls[len(e.rec.calls)-1]; got != "systemctl --user start ghsr-staging.service" {
		t.Errorf("last call %q", got)
	}
	unit := filepath.Join(e.dir, "home-a/.config/systemd/user/ghsr-staging.service")
	data, err := os.ReadFile(unit)
	if err != nil || !strings.Contains(string(data), `Environment="DOCKER_HOST=unix:///tmp/d.sock"`) {
		t.Fatalf("unit: %v\n%s", err, data)
	}

	// Installing again with nothing changed doesn't restart the running service.
	e.rec.active, e.rec.calls = true, nil
	if err := e.run(t, "-c", e.cfg, "service", "install", "--name", "staging"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "not restarted") {
		t.Errorf("output:\n%s", e.out)
	}
	for _, c := range e.rec.calls {
		if strings.Contains(c, "restart") {
			t.Errorf("unchanged install restarted: %q", c)
		}
	}

	if err := e.run(t, "-c", e.cfg, "service", "status", "--name", "staging"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "state:   active (running), pid 99") || strings.Contains(e.out.String(), "note:") {
		t.Errorf("status:\n%s", e.out)
	}

	if err := e.run(t, "-c", e.cfg, "service", "install", "--print"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), `ExecStart="`+e.bin+`" up --config "`+e.cfg+`"`) {
		t.Errorf("print:\n%s", e.out)
	}
}

// Status and drift come from the installed unit, not from whoever asks:
// a root system unit looked at by a normal user, with a different default
// config and environment, shows no drift.
func TestStatusUsesInstalledSpec(t *testing.T) {
	e := newTestEnv(t)
	e.writeConfig(t, "auth: {token: {file: token}}")
	e.as("root", 0)
	if err := e.run(t, "-c", e.cfg, "service", "install"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "as:     root") {
		t.Fatalf("install:\n%s", e.out)
	}
	e.as("a", 1000)
	e.host.getenv = func(string) string { return "" }
	e.rec.active = true
	if err := e.run(t, "service", "status"); err != nil {
		t.Fatal(err)
	}
	out := e.out.String()
	if !strings.Contains(out, "systemd system unit ghsr") || !strings.Contains(out, "as:      root") || !strings.Contains(out, "--config "+e.cfg) || strings.Contains(out, "note:") {
		t.Errorf("status:\n%s", out)
	}
	if !strings.Contains(out, "ghsr logs -f --system") {
		t.Errorf("status should hint --system to a non-root user:\n%s", out)
	}

	// Real drift: the binary is gone.
	os.Remove(e.bin)
	if err := e.run(t, "service", "status"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "no longer exists") {
		t.Errorf("drift not reported:\n%s", e.out)
	}
}

func TestServiceKindDecisions(t *testing.T) {
	e := newTestEnv(t)
	e.writeConfig(t, "auth: {token: {file: token}}")
	ghsrCfg := filepath.Join(e.dir, "home-ghsr/.config/ghsr/config.yaml")

	e.as("root", 0)
	if err := e.run(t, "-c", e.cfg, "service", "install", "--print"); err != nil || !strings.Contains(e.out.String(), "User=root") {
		t.Errorf("root: %v\n%s", err, e.out)
	}
	// --user without -c: that user's default config.
	err := e.run(t, "service", "install", "--print", "--user", "ghsr")
	if err == nil || !strings.Contains(err.Error(), ghsrCfg) {
		t.Errorf("--user ghsr should look for %s: %v", ghsrCfg, err)
	}
	e.host.goos = "darwin"
	if err := e.run(t, "-c", e.cfg, "service", "install", "--print"); err == nil || !strings.Contains(err.Error(), "without sudo") {
		t.Errorf("darwin root: %v", err)
	}
	e.as("a", 1000)
	if err := e.run(t, "-c", e.cfg, "service", "install", "--print"); err != nil || !strings.Contains(e.out.String(), "dev.ghsr.plist") || !strings.Contains(e.out.String(), "--log-file") {
		t.Errorf("darwin: %v\n%s", err, e.out)
	}
	e.host.goos = "freebsd"
	if err := e.run(t, "-c", e.cfg, "service", "install", "--print"); err == nil {
		t.Error("freebsd accepted")
	}
}

// H1: a system unit for another account refuses a config that account
// can't read.
func TestInstallRefusesUnreadableConfig(t *testing.T) {
	e := newTestEnv(t)
	e.writeConfig(t, "auth: {token: {file: token}}")
	e.as("root", 0)
	err := e.run(t, "-c", e.cfg, "service", "install", "--print", "--user", "ghsr")
	if err == nil || !strings.Contains(err.Error(), "sudo chown ghsr "+e.cfg) {
		t.Errorf("unreadable config: %v", err)
	}
	os.Chmod(e.cfg, 0o644)
	err = e.run(t, "-c", e.cfg, "service", "install", "--print", "--user", "ghsr")
	if err == nil || !strings.Contains(err.Error(), filepath.Join(e.dir, "token")) {
		t.Errorf("unreadable token file: %v", err)
	}
	os.Chmod(filepath.Join(e.dir, "token"), 0o644)
	if err := e.run(t, "-c", e.cfg, "service", "install", "--print", "--user", "ghsr"); err != nil {
		t.Errorf("readable: %v", err)
	}
}

func TestServiceInstallSecretStoreMismatch(t *testing.T) {
	e := newTestEnv(t)
	e.writeConfig(t, "auth: {github_app: {app_id: 1, installation_id: 2, private_key_secret: systemd-creds:k}}")
	if err := e.run(t, "-c", e.cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "need a system unit") {
		t.Errorf("user unit with systemd-creds: %v", err)
	}
	e.writeConfig(t, "auth: {github_app: {app_id: 1, installation_id: 2, private_key_secret: keychain:k}}")
	if err := e.run(t, "-c", e.cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "macOS only") {
		t.Errorf("systemd unit with keychain: %v", err)
	}
}

func TestLogsWithoutService(t *testing.T) {
	e := newTestEnv(t)
	if err := e.run(t, "-c", e.cfg, "logs"); err == nil || !strings.Contains(err.Error(), "isn't running as a service") {
		t.Errorf("logs: %v", err)
	}
}

func TestUnitName(t *testing.T) {
	for in, want := range map[string]string{"ghsr": "ghsr", "staging": "ghsr-staging", "ghsr-x": "ghsr-x"} {
		if got := unitName(in); got != want {
			t.Errorf("unitName(%q) = %q", in, got)
		}
	}
}

func TestPoolRunnerName(t *testing.T) {
	re := poolRunnerName("lowcpu")
	for name, want := range map[string]bool{"lowcpu-0a1b2c3d": true, "lowcpu-big-0a1b2c3d": false, "lowcpu-0A1B2C3D": false, "xlowcpu-0a1b2c3d": false} {
		if re.MatchString(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}

func TestDoctorWithoutConfig(t *testing.T) {
	e := newTestEnv(t)
	err := e.run(t, "-c", e.cfg, "doctor")
	if err == nil || !strings.Contains(e.out.String(), "✗ config") {
		t.Errorf("doctor: %v\n%s", err, e.out)
	}
}

func TestLockHolder(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if _, held := lockHolder("x"); held {
		t.Error("held with no file")
	}
	release, err := lock("x")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Our own pid doesn't count (doctor runs in the same process in tests).
	if _, held := lockHolder("x"); held {
		t.Error("own pid counted")
	}
	lp, _ := lockPath("x")
	os.WriteFile(lp, []byte(strconv.Itoa(os.Getppid())), 0o600)
	if pid, held := lockHolder("x"); !held || pid != os.Getppid() {
		t.Errorf("parent pid: %d %v", pid, held)
	}
	os.WriteFile(lp, []byte("999999999"), 0o600)
	if _, held := lockHolder("x"); held {
		t.Error("dead pid counted")
	}
}
