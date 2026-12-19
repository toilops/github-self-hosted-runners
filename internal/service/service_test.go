package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func spec(kind, home string) Spec {
	return Spec{
		Kind:   kind,
		Name:   DefaultName,
		Binary: "/usr/local/bin/ghsr",
		Config: "/home/a/my 100% $config/config.yaml",
		User:   "ghsr",
		Home:   home,
		Env:    map[string]string{"PATH": "/usr/bin:/bin", "DOCKER_HOST": "unix:///run/user/1000/docker.sock", "ODD": `a$b%c"d`},
	}
}

func TestSystemdUserUnit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	s := spec(KindSystemdUser, "/home/a")
	data, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	unit := string(data)
	for _, want := range []string{
		`ExecStart="/usr/local/bin/ghsr" up --config "/home/a/my 100%% $$config/config.yaml"`,
		`Environment="DOCKER_HOST=unix:///run/user/1000/docker.sock"`,
		`Environment="PATH=/usr/bin:/bin"`,
		`Environment="ODD=a$b%%c\"d"`,
		"Restart=always",
		"KillMode=mixed",
		"TimeoutStopSec=120",
		"StartLimitIntervalSec=0",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want+"\n") {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	for _, not := range []string{"User=", "docker.service", "multi-user"} {
		if strings.Contains(unit, not) {
			t.Errorf("user unit has %q", not)
		}
	}
	if got := s.Path(); got != "/home/a/.config/systemd/user/ghsr.service" {
		t.Errorf("path %s", got)
	}
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got := s.Path(); got != "/xdg/systemd/user/ghsr.service" {
		t.Errorf("path with XDG_CONFIG_HOME %s", got)
	}
}

func TestSystemdSystemUnit(t *testing.T) {
	s := spec(KindSystemdSystem, "/home/ghsr")
	s.Name = "ghsr-staging"
	data, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	unit := string(data)
	for _, want := range []string{"User=ghsr", "Wants=docker.service", "After=docker.service", "WantedBy=multi-user.target"} {
		if !strings.Contains(unit, want+"\n") {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if s.Path() != "/etc/systemd/system/ghsr-staging.service" {
		t.Errorf("path %s", s.Path())
	}
	s.User = ""
	if _, err := s.Render(); err == nil {
		t.Error("system unit without a user rendered")
	}
}

func TestLaunchdPlist(t *testing.T) {
	s := spec(KindLaunchd, "/Users/a")
	s.Config = "/Users/a/<odd> & 'path'.yaml"
	data, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	// Well-formed XML whatever the paths contain.
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	dec.Strict = true
	var strs []string
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("plist is not valid XML: %v\n%s", err, data)
		}
		if cd, ok := tok.(xml.CharData); ok && strings.TrimSpace(string(cd)) != "" {
			strs = append(strs, string(cd))
		}
	}
	joined := strings.Join(strs, "|")
	for _, want := range []string{"dev.ghsr", "/usr/local/bin/ghsr|up|--config|" + s.Config, "/Users/a/Library/Logs/ghsr/ghsr.log", "120"} {
		if !strings.Contains(joined, want) {
			t.Errorf("plist lacks %q: %s", want, joined)
		}
	}
	for _, want := range []string{"<key>KeepAlive</key><true/>", "<key>RunAtLoad</key><true/>"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("plist lacks %s", want)
		}
	}
	if s.Path() != "/Users/a/Library/LaunchAgents/dev.ghsr.plist" {
		t.Errorf("path %s", s.Path())
	}
	s.Name = "ghsr-staging"
	if s.Label() != "dev.ghsr.staging" {
		t.Errorf("label %s", s.Label())
	}
}

func TestValidate(t *testing.T) {
	for name, mut := range map[string]func(*Spec){
		"bad name":        func(s *Spec) { s.Name = "../x" },
		"relative binary": func(s *Spec) { s.Binary = "ghsr" },
		"relative config": func(s *Spec) { s.Config = "config.yaml" },
		"newline":         func(s *Spec) { s.Config = "/a\nExecStartPre=/bin/evil" },
		"env newline":     func(s *Spec) { s.Env["X"] = "a\nb" },
		"env name":        func(s *Spec) { s.Env["A B"] = "x" },
		"kind":            func(s *Spec) { s.Kind = "upstart" },
		"no home":         func(s *Spec) { s.Home = "" },
	} {
		s := spec(KindSystemdUser, "/home/a")
		mut(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: validated", name)
		}
	}
}

// fakeCmd records commands and answers from a table.
type fakeCmd struct {
	calls   []string
	answers map[string]string
	fail    map[string]bool
}

func (f *fakeCmd) Run(_ context.Context, name string, args ...string) (string, error) {
	c := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.calls = append(f.calls, c)
	for prefix := range f.fail {
		if strings.HasPrefix(c, prefix) {
			return "", fmt.Errorf("%s failed", c)
		}
	}
	for prefix, out := range f.answers {
		if strings.HasPrefix(c, prefix) {
			return out, nil
		}
	}
	return "", nil
}

func (f *fakeCmd) Attach(ctx context.Context, _, _ io.Writer, name string, args ...string) error {
	_, err := f.Run(ctx, name, args...)
	return err
}

func TestSystemdUserLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	f := &fakeCmd{answers: map[string]string{
		"loginctl show-user":                 "no",
		"systemctl --user show ghsr.service": "ActiveState=active\nSubState=running\nMainPID=4242",
	}}
	m := &Manager{Spec: spec(KindSystemdUser, home), Cmd: f, Account: "a"}
	notes, err := m.Install(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable ghsr.service",
		"loginctl show-user a --property=Linger --value",
		"loginctl enable-linger a",
		"systemctl --user restart ghsr.service",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "turned on lingering") {
		t.Errorf("notes %q", notes)
	}
	fi, err := os.Stat(filepath.Join(home, ".config/systemd/user/ghsr.service"))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("unit file: %v %v", fi, err)
	}
	if ok, err := m.Current(); err != nil || !ok {
		t.Errorf("Current = %v, %v", ok, err)
	}
	m.Spec.Binary = "/opt/ghsr"
	if ok, _ := m.Current(); ok {
		t.Error("Current after the binary moved")
	}

	st, err := m.State(context.Background())
	if err != nil || !st.Running || st.PID != 4242 || st.Detail != "active (running)" {
		t.Errorf("state %+v %v", st, err)
	}

	f.calls = nil
	if err := m.Logs(context.Background(), io.Discard, io.Discard, 50, true); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "journalctl --user --unit ghsr.service --lines 50 --no-pager --follow" {
		t.Errorf("logs: %s", f.calls[0])
	}

	f.calls = nil
	if err := m.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.calls, "\n") != "systemctl --user disable --now ghsr.service\nsystemctl --user daemon-reload" {
		t.Errorf("uninstall calls %q", f.calls)
	}
	if m.Installed() {
		t.Error("still installed")
	}
	if err := m.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "ghsr service install") {
		t.Errorf("start when not installed: %v", err)
	}
}

func TestLingerRefused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	f := &fakeCmd{fail: map[string]bool{"loginctl enable-linger": true}}
	m := &Manager{Spec: spec(KindSystemdUser, t.TempDir()), Cmd: f, Account: "a"}
	notes, err := m.Install(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "sudo loginctl enable-linger a") {
		t.Errorf("notes %q", notes)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "restart") {
			t.Error("started with start=false")
		}
	}
}

func TestLaunchdLifecycle(t *testing.T) {
	home := t.TempDir()
	f := &fakeCmd{answers: map[string]string{
		"launchctl print gui/501/dev.ghsr": "gui/501/dev.ghsr = {\n\tstate = running\n\tpid = 777\n\tlast exit code = (never exited)\n}",
	}}
	m := &Manager{Spec: spec(KindLaunchd, home), Cmd: f, UID: 501}
	if _, err := m.Install(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(home, "Library/LaunchAgents/dev.ghsr.plist")
	want := []string{
		"launchctl bootout gui/501/dev.ghsr",
		"launchctl bootstrap gui/501 " + plist,
		"launchctl enable gui/501/dev.ghsr",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s", strings.Join(f.calls, "\n"))
	}
	if fi, err := os.Stat(filepath.Join(home, "Library/Logs/ghsr")); err != nil || !fi.IsDir() {
		t.Errorf("log dir: %v", err)
	}
	st, _ := m.State(context.Background())
	if !st.Running || st.PID != 777 {
		t.Errorf("state %+v", st)
	}

	f.calls = nil
	if err := m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.calls[len(f.calls)-1] != "launchctl kickstart -k gui/501/dev.ghsr" {
		t.Errorf("restart: %q", f.calls)
	}

	f.calls = nil
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.calls[len(f.calls)-1] != "launchctl bootout gui/501/dev.ghsr" {
		t.Errorf("stop: %q", f.calls)
	}

	f.calls = nil
	if err := m.Logs(context.Background(), io.Discard, io.Discard, 20, true); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "tail -n 20 -F "+filepath.Join(home, "Library/Logs/ghsr/ghsr.log") {
		t.Errorf("logs: %q", f.calls)
	}

	// Not loaded: State says so, Start bootstraps.
	f.answers = nil
	f.fail = map[string]bool{"launchctl print": true}
	st, _ = m.State(context.Background())
	if st.Running || !strings.HasPrefix(st.Detail, "not loaded") {
		t.Errorf("state %+v", st)
	}
	f.calls = nil
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.calls[len(f.calls)-1] != "launchctl bootstrap gui/501 "+plist {
		t.Errorf("start: %q", f.calls)
	}
}

func TestSystemdCredentials(t *testing.T) {
	s := spec(KindSystemdSystem, "/root")
	s.Credentials = []string{"ghsr-app-key"}
	data, err := s.Render()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\nLoadCredentialEncrypted=ghsr-app-key:/etc/credstore.encrypted/ghsr-app-key\n") {
		t.Errorf("unit:\n%s", data)
	}
	for _, k := range []string{KindSystemdUser, KindLaunchd} {
		s.Kind = k
		if _, err := s.Render(); err == nil {
			t.Errorf("%s with systemd credentials rendered", k)
		}
	}
	s.Kind = KindSystemdSystem
	s.Credentials = []string{"a:b"}
	if _, err := s.Render(); err == nil {
		t.Error("bad credential name rendered")
	}
}
