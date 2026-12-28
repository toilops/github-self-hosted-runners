package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	for _, not := range []string{"User=", "docker.service", "multi-user", "network-online", "NoNewPrivileges"} {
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
	for _, want := range []string{"User=ghsr", "Wants=docker.service", "After=docker.service", "WantedBy=multi-user.target", "After=network-online.target", "NoNewPrivileges=yes", "PrivateTmp=yes"} {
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
	for _, want := range []string{"dev.ghsr", "/usr/local/bin/ghsr|up|--config|" + s.Config + "|--log-file|/Users/a/Library/Logs/ghsr/ghsr.log", "/Users/a/Library/Logs/ghsr/ghsr.launchd.log", "120"} {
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
		"systemctl --user show ghsr.service": "ActiveState=inactive\nSubState=dead\nMainPID=0",
	}}
	m := &Manager{Spec: spec(KindSystemdUser, home), Cmd: f, Account: "a"}
	ctx := context.Background()
	notes, err := m.Install(ctx, InstallOptions{Start: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable ghsr.service",
		"loginctl show-user a --property=Linger --value",
		"loginctl enable-linger a",
		"systemctl --user show ghsr.service --property=ActiveState,SubState,MainPID --no-pager",
		"systemctl --user start ghsr.service",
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

	// The recorded spec reads back.
	got, err := ReadInstalled(m.Spec.Path())
	if err != nil || got.Binary != m.Spec.Binary || got.Config != m.Spec.Config || got.Kind != KindSystemdUser || got.Name != "ghsr" {
		t.Errorf("ReadInstalled = %+v, %v", got, err)
	}

	// Running and unchanged: install doesn't restart (it would cancel jobs).
	f.answers["systemctl --user show ghsr.service"] = "ActiveState=active\nSubState=running\nMainPID=4242"
	f.answers["loginctl show-user"] = "yes"
	if changed, _ := m.Changed(); changed {
		t.Error("Changed after install")
	}
	if restart, _ := m.WouldRestart(ctx, InstallOptions{Start: true}); restart {
		t.Error("WouldRestart for an unchanged unit")
	}
	f.calls = nil
	notes, err = m.Install(ctx, InstallOptions{Start: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "restart") || strings.Contains(c, "daemon-reload") {
			t.Errorf("unchanged install ran %q", c)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "not restarted") {
		t.Errorf("notes %q", notes)
	}
	// --restart forces it.
	f.calls = nil
	if _, err := m.Install(ctx, InstallOptions{Start: true, Restart: true}); err != nil {
		t.Fatal(err)
	}
	if f.calls[len(f.calls)-1] != "systemctl --user restart ghsr.service" {
		t.Errorf("forced restart: %q", f.calls)
	}
	// A changed unit restarts.
	m.Spec.Binary = "/opt/ghsr"
	if restart, _ := m.WouldRestart(ctx, InstallOptions{Start: true}); !restart {
		t.Error("WouldRestart false for a changed unit")
	}
	f.calls = nil
	if _, err := m.Install(ctx, InstallOptions{Start: true}); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "systemctl --user daemon-reload" || f.calls[len(f.calls)-1] != "systemctl --user restart ghsr.service" {
		t.Errorf("changed install: %q", f.calls)
	}

	st, err := m.State(ctx)
	if err != nil || !st.Running || st.PID != 4242 || st.Detail != "active (running)" {
		t.Errorf("state %+v %v", st, err)
	}

	f.calls = nil
	if err := m.Logs(ctx, io.Discard, io.Discard, LogOptions{Lines: 50, Follow: true}); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "journalctl --user --unit ghsr.service --lines 50 --no-pager --follow" {
		t.Errorf("logs: %s", f.calls[0])
	}

	f.calls = nil
	if err := m.Uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.calls, "\n") != "systemctl --user disable --now ghsr.service\nsystemctl --user daemon-reload" {
		t.Errorf("uninstall calls %q", f.calls)
	}
	if m.Installed() {
		t.Error("still installed")
	}
	if err := m.Start(ctx); err == nil || !strings.Contains(err.Error(), "ghsr service install") {
		t.Errorf("start when not installed: %v", err)
	}
}

func TestReadInstalledRejectsForeignUnit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ghsr.service")
	os.WriteFile(p, []byte("[Service]\nExecStart=/bin/true\n"), 0o644)
	if _, err := ReadInstalled(p); err == nil {
		t.Error("read a unit without a ghsr-spec line")
	}
}

func TestLingerRefused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	f := &fakeCmd{fail: map[string]bool{"loginctl enable-linger": true}}
	m := &Manager{Spec: spec(KindSystemdUser, t.TempDir()), Cmd: f, Account: "a"}
	notes, err := m.Install(context.Background(), InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "sudo loginctl enable-linger a") {
		t.Errorf("notes %q", notes)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "start") {
			t.Error("started without Start")
		}
	}
}

// fakeLaunchd models launchd: an agent loaded by bootstrap, unloaded by
// bootout some prints later (it is cancelling jobs), a bootstrap that can
// fail with launchd's "5: Input/output error", and enable/disable.
type fakeLaunchd struct {
	calls        []string
	loaded       bool
	disabled     bool
	unloadAfter  int // prints that still show the agent after bootout
	pendingBoot  bool
	bootIOErrors int
}

func (f *fakeLaunchd) Run(_ context.Context, name string, args ...string) (string, error) {
	c := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, c)
	switch args[0] {
	case "print":
		if f.pendingBoot {
			if f.unloadAfter == 0 {
				f.pendingBoot, f.loaded = false, false
			} else {
				f.unloadAfter--
			}
		}
		if !f.loaded {
			return "", errors.New("Could not find service")
		}
		return "\tstate = running\n\tpid = 777\n", nil
	case "bootout":
		f.pendingBoot = true
		return "", nil
	case "enable":
		f.disabled = false
		return "", nil
	case "bootstrap":
		if f.disabled {
			return "", errors.New("Bootstrap failed: 5: Input/output error (service disabled)")
		}
		if f.loaded {
			return "", errors.New("Bootstrap failed: 5: Input/output error")
		}
		if f.bootIOErrors > 0 {
			f.bootIOErrors--
			return "", errors.New("Bootstrap failed: 5: Input/output error")
		}
		f.loaded = true
		return "", nil
	}
	return "", nil
}

func (f *fakeLaunchd) Attach(ctx context.Context, _, _ io.Writer, name string, args ...string) error {
	_, err := f.Run(ctx, name, args...)
	return err
}

func (f *fakeLaunchd) index(prefix string) int {
	for i, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestLaunchdLifecycle(t *testing.T) {
	home := t.TempDir()
	f := &fakeLaunchd{disabled: true}
	var slept int
	m := &Manager{Spec: spec(KindLaunchd, home), Cmd: f, UID: 501, Sleep: func(time.Duration) { slept++ }}
	ctx := context.Background()
	plist := filepath.Join(home, "Library/LaunchAgents/dev.ghsr.plist")

	// First install of a disabled label: enable must come before bootstrap.
	if _, err := m.Install(ctx, InstallOptions{Start: true}); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(f.calls, "\n"))
	}
	if e, b := f.index("launchctl enable"), f.index("launchctl bootstrap gui/501 "+plist); e < 0 || b < 0 || e > b {
		t.Errorf("enable must precede bootstrap:\n%s", strings.Join(f.calls, "\n"))
	}
	if f.index("launchctl bootout") >= 0 {
		t.Error("booted out an agent that wasn't loaded")
	}
	if fi, err := os.Stat(filepath.Join(home, "Library/Logs/ghsr")); err != nil || !fi.IsDir() {
		t.Errorf("log dir: %v", err)
	}
	st, _ := m.State(ctx)
	if !st.Running || st.PID != 777 {
		t.Errorf("state %+v", st)
	}

	// Unchanged and loaded: nothing is reloaded.
	f.calls = nil
	notes, err := m.Install(ctx, InstallOptions{Start: true})
	if err != nil || f.index("launchctl bootout") >= 0 || len(notes) != 1 {
		t.Errorf("unchanged install: %v %q %q", err, notes, f.calls)
	}

	// --no-start with a changed plist leaves the running agent alone.
	m.Spec.Binary = "/opt/ghsr"
	f.calls = nil
	notes, err = m.Install(ctx, InstallOptions{})
	if err != nil || f.index("launchctl bootout") >= 0 || f.index("launchctl bootstrap") >= 0 {
		t.Errorf("--no-start touched the agent: %v %q", err, f.calls)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "keeps its old settings") {
		t.Errorf("notes %q", notes)
	}

	// Re-install while the old agent takes a while to exit, and launchd
	// still says I/O error once after: wait, then retry bootstrap.
	m.Spec.Binary = "/opt/ghsr2"
	f.calls, f.unloadAfter, f.bootIOErrors, slept = nil, 3, 1, 0
	if _, err := m.Install(ctx, InstallOptions{Start: true}); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(f.calls, "\n"))
	}
	bo, bs := f.index("launchctl bootout"), f.index("launchctl bootstrap")
	if bo < 0 || bs < bo {
		t.Errorf("order:\n%s", strings.Join(f.calls, "\n"))
	}
	boots := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "launchctl bootstrap") {
			boots++
		}
	}
	if boots != 2 || !f.loaded || slept < 4 {
		t.Errorf("bootstraps %d, loaded %v, slept %d:\n%s", boots, f.loaded, slept, strings.Join(f.calls, "\n"))
	}

	f.calls = nil
	if err := m.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	if f.calls[len(f.calls)-1] != "launchctl kickstart -k gui/501/dev.ghsr" {
		t.Errorf("restart: %q", f.calls)
	}

	f.calls = nil
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if f.loaded || f.index("launchctl bootout gui/501/dev.ghsr") < 0 {
		t.Errorf("stop: loaded %v %q", f.loaded, f.calls)
	}

	f.calls = nil
	if err := m.Logs(ctx, io.Discard, io.Discard, LogOptions{Lines: 20, Follow: true}); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "tail -n 20 -F "+filepath.Join(home, "Library/Logs/ghsr/ghsr.log") {
		t.Errorf("logs: %q", f.calls)
	}

	// Not loaded: State says so, Start enables and bootstraps.
	st, _ = m.State(ctx)
	if st.Running || !strings.HasPrefix(st.Detail, "not loaded") {
		t.Errorf("state %+v", st)
	}
	f.calls = nil
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.loaded || f.index("launchctl enable") > f.index("launchctl bootstrap") {
		t.Errorf("start: %q", f.calls)
	}
}

func TestLaunchdBootstrapGivesUp(t *testing.T) {
	f := &fakeLaunchd{bootIOErrors: 10}
	m := &Manager{Spec: spec(KindLaunchd, t.TempDir()), Cmd: f, UID: 501, Sleep: func(time.Duration) {}}
	if _, err := m.Install(context.Background(), InstallOptions{Start: true}); err == nil || !strings.Contains(err.Error(), "Input/output error") {
		t.Errorf("err = %v", err)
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

// TestSystemdAnalyzeVerify runs systemd's own unit checker where it exists.
func TestSystemdAnalyzeVerify(t *testing.T) {
	bin, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("no systemd-analyze")
	}
	for _, kind := range []string{KindSystemdUser, KindSystemdSystem} {
		s := spec(kind, t.TempDir())
		s.Binary = "/bin/sh"
		s.User = "root"
		s.Credentials = nil
		if kind == KindSystemdSystem {
			s.Credentials = []string{"ghsr-app-key"}
		}
		data, err := s.Render()
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "ghsr.service")
		os.WriteFile(p, data, 0o644)
		args := []string{"verify", p}
		if kind == KindSystemdUser {
			args = []string{"verify", "--user", p}
		}
		out, err := exec.Command(bin, args...).CombinedOutput()
		// Only problems in our file count; the host may have unrelated noise.
		var ours []string
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, p) {
				ours = append(ours, l)
			}
		}
		if len(ours) > 0 || (err != nil && len(out) == 0) {
			t.Errorf("%s: systemd-analyze verify: %v\n%s", kind, err, out)
		}
	}
}
