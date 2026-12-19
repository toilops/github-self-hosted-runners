package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/toilops/github-self-hosted-runners/internal/service"
)

type recCmd struct{ calls []string }

func (r *recCmd) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if name == "systemctl" && len(args) > 1 && args[1] == "show" {
		return "ActiveState=inactive\nSubState=dead\nMainPID=0", nil
	}
	return "", nil
}

func (r *recCmd) Attach(ctx context.Context, _, _ io.Writer, name string, args ...string) error {
	_, err := r.Run(ctx, name, args...)
	return err
}

func serviceApp(t *testing.T) (*app, *recCmd, string, *strings.Builder) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(filepath.Join(dir, "token"), []byte("x"), 0o600)
	rec := &recCmd{}
	var out strings.Builder
	a := &app{out: &out, errOut: &out}
	a.svc = func(o serviceOpts, _ bool) (*service.Manager, error) {
		return &service.Manager{Cmd: rec, Spec: service.Spec{
			Kind: service.KindSystemdUser, Name: unitName(o.name), Binary: "/usr/local/bin/ghsr",
			Config: cfg, Home: dir,
		}}, nil
	}
	return a, rec, cfg, &out
}

func runApp(a *app, args ...string) error {
	cmd := a.root()
	cmd.SetArgs(args)
	return cmd.ExecuteContext(context.Background())
}

func TestServiceInstall(t *testing.T) {
	a, rec, cfg, out := serviceApp(t)
	if err := runApp(a, "-c", cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "ghsr config init") {
		t.Fatalf("install without a config: %v", err)
	}
	if err := runApp(a, "-c", cfg, "config", "init", "--repo", "o/r", "--token-env", "GH_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if err := runApp(a, "-c", cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "auth.token.file") {
		t.Fatalf("install with token.env: %v", err)
	}
	if err := runApp(a, "-c", cfg, "config", "init", "--force", "--repo", "o/r", "--token-file", filepath.Join(filepath.Dir(cfg), "token")); err != nil {
		t.Fatal(err)
	}

	// A foreground ghsr up for the same config holds the lock.
	release, err := lock(owner(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if err := runApp(a, "-c", cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "already running in a terminal") {
		t.Errorf("install while ghsr up runs: %v", err)
	}
	release()

	out.Reset()
	if err := runApp(a, "-c", cfg, "service", "install", "--name", "staging"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "installed and started systemd user unit ghsr-staging") || !strings.Contains(out.String(), "ghsr logs -f --name staging") {
		t.Errorf("output:\n%s", out)
	}
	if got := rec.calls[len(rec.calls)-1]; got != "systemctl --user restart ghsr-staging.service" {
		t.Errorf("last call %q", got)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg), ".config/systemd/user/ghsr-staging.service")); err != nil {
		t.Error(err)
	}

	out.Reset()
	if err := runApp(a, "-c", cfg, "service", "status", "--name", "staging"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "state:   inactive (dead)") {
		t.Errorf("status:\n%s", out)
	}

	out.Reset()
	if err := runApp(a, "-c", cfg, "service", "install", "--print"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `ExecStart="/usr/local/bin/ghsr" up --config "`+cfg+`"`) {
		t.Errorf("print:\n%s", out)
	}
}

func TestLogsWithoutService(t *testing.T) {
	a, _, cfg, _ := serviceApp(t)
	if err := runApp(a, "-c", cfg, "logs"); err == nil || !strings.Contains(err.Error(), "isn't running as a service") {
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

func TestDoctorWithoutConfig(t *testing.T) {
	a, _, cfg, out := serviceApp(t)
	err := runApp(a, "-c", cfg, "doctor")
	if err == nil || !strings.Contains(out.String(), "✗ config") {
		t.Errorf("doctor: %v\n%s", err, out)
	}
}

func TestServiceInstallSecretStoreMismatch(t *testing.T) {
	a, _, cfg, _ := serviceApp(t)
	os.WriteFile(cfg, []byte("auth: {github_app: {app_id: 1, installation_id: 2, private_key_secret: systemd-creds:k}}\nrunners: [{name: a, repository: o/r, labels: [x]}]\n"), 0o600)
	if err := runApp(a, "-c", cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "need a system unit") {
		t.Errorf("user unit with systemd-creds: %v", err)
	}
	os.WriteFile(cfg, []byte("auth: {github_app: {app_id: 1, installation_id: 2, private_key_secret: keychain:k}}\nrunners: [{name: a, repository: o/r, labels: [x]}]\n"), 0o600)
	if err := runApp(a, "-c", cfg, "service", "install"); err == nil || !strings.Contains(err.Error(), "macOS only") {
		t.Errorf("systemd unit with keychain: %v", err)
	}
}
